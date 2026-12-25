package mysqlstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/wordbook"
	"github.com/go-sql-driver/mysql"
)

var withdrawalDenied = wordbook.Failure{Code: "AUTH_REQUIRED"}

type readProbe struct {
	wordbook.Repository
	owners []int64
}

// ReadAccount は脱退した所有者の参照を再現する。更新経路の呼び出しは許可しない。
func (p *readProbe) ReadAccount(_ context.Context, owner int64, _ func(wordbook.AccountReader) error) error {
	p.owners = append(p.owners, owner)
	return withdrawalDenied
}

// TestReadBoundary は DB なしでも両 GET が所有者を渡し、拒否時に項目を返さないことを確認する。
func TestReadBoundary(t *testing.T) {
	probe := &readProbe{}
	s := wordbook.New(probe, nil)

	// カーソルや項目 ID を処理する前に脱退状態を確認する。
	bad := "invalid"
	page, listErr := s.List(t.Context(), 21, nil, &bad, 10)
	item, getErr := s.Get(t.Context(), 22, "missing")

	// エラー種別を変えず、認証された各所有者をそのまま渡す。
	if !errors.Is(listErr, withdrawalDenied) || !errors.Is(getErr, withdrawalDenied) ||
		len(page.Items) != 0 || item.ID != "" || len(probe.owners) != 2 ||
		probe.owners[0] != 21 || probe.owners[1] != 22 {
		t.Fatalf("read boundary: %v %v %v", listErr, getErr, probe.owners)
	}
}

// TestSnapshotMySQL は共用ワーカーの使い捨て DB だけで所有者ロックとの競合を再現する。
// 既存の運用設定は使わず、認可・項目・再送の全状態を合成アカウントに限定する。
func TestSnapshotMySQL(t *testing.T) {
	dsn := os.Getenv("VERIFY_WORDBOOK_DSN")
	if dsn == "" {
		t.Skip("requires disposable wordbook_fixture")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.Net != "tcp" || cfg.Addr != "127.0.0.1:43818" ||
		cfg.User != "wordbook_fixture" || cfg.DBName != "wordbook_fixture" {
		t.Fatal("expected isolated loopback fixture")
	}
	db, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 所有者行をまだ持たない利用者の初回参照では書き込みを発生させない。
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	const owner = 8251225
	st := Store{db: db}
	s := wordbook.New(st, nil)
	if page, err := s.List(ctx, owner, nil, nil, 1); err != nil || len(page.Items) != 0 {
		t.Fatalf("first read: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM wordbook_owner_state WHERE owner_id=?", owner).Scan(&n); err != nil || n != 0 {
		t.Fatalf("read created owner: %d %v", n, err)
	}

	// 作成と再送が同一行を返すことを確かめ、別接続で未確定の脱退と項目削除を保持する。
	const key = "99999999-9999-4999-8999-999999999999"
	d := wordbook.Draft{
		Pair:   wordbook.LanguagePair{Source: "ja", Target: "ko"},
		Source: "猫",
		Target: "고양이",
	}
	saved, err := s.Create(ctx, owner, key, d, "CAMERA_CAPTURE")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.Create(ctx, owner, key, d, "CAMERA_CAPTURE")
	if err != nil || replay.Entry.ID != saved.Entry.ID {
		t.Fatalf("replay: %v", err)
	}
	held, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	if _, err := held.ExecContext(ctx, "UPDATE wordbook_owner_state SET withdrawn=TRUE WHERE owner_id=?", owner); err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, "DELETE FROM wordbook_entry WHERE owner_id=?", owner); err != nil {
		t.Fatal(err)
	}

	// ロックを解放する前に全読み取りを完了させ、未確定の脱退が見えないことを確認する。
	readCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	start := time.Now()
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			item, err := s.Get(readCtx, owner, saved.Entry.ID)
			if err != nil || item.ID != saved.Entry.ID {
				results <- fmt.Errorf("locked get: %v", err)
				return
			}
			page, err := s.List(readCtx, owner, nil, nil, 5)
			if err != nil || len(page.Items) != 1 || page.Items[0].ID != item.ID {
				results <- fmt.Errorf("locked list: %v", err)
				return
			}
			results <- nil
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	t.Logf("8 parallel get+list under owner and entry lock: %s", time.Since(start))
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}

	// 両 SELECT の間に実際の脱退を確定し、進行中の参照だけが以前の世代を読めることを確認する。
	err = st.ReadAccount(ctx, owner, func(reader wordbook.AccountReader) error {
		if err := st.CleanOwner(ctx, owner); err != nil {
			return err
		}
		item, err := reader.Get(saved.Entry.ID)
		if err != nil || item.ID != saved.Entry.ID {
			return fmt.Errorf("inconsistent snapshot: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 脱退の再送を許可しても、遅れて到着した読み取りと作成は再開できない。
	if err := st.CleanOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	_, getErr := s.Get(ctx, owner, saved.Entry.ID)
	_, listErr := s.List(ctx, owner, nil, nil, 1)
	_, writeErr := s.Create(ctx, owner, key, d, "CAMERA_CAPTURE")
	if !errors.Is(getErr, withdrawalDenied) || !errors.Is(listErr, withdrawalDenied) || !errors.Is(writeErr, withdrawalDenied) {
		t.Fatalf("after withdrawal: %v %v %v", getErr, listErr, writeErr)
	}
	query := "SELECT (SELECT COUNT(*) FROM wordbook_entry WHERE owner_id=?) + " +
		"(SELECT COUNT(*) FROM wordbook_create_request WHERE owner_id=?)"
	if err := db.QueryRowContext(ctx, query, owner, owner).Scan(&n); err != nil || n != 0 {
		t.Fatalf("withdrawal left %d records: %v", n, err)
	}
}
