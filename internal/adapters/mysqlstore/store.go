package mysqlstore

import (
	"context"
	"database/sql"
	"errors"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/wordbook"
	"log"
	"time"
)

const selectEntry = "SELECT id,source_language,target_language,source_text,target_text,context,source_label," +
	"source_kind,version,created_at,updated_at FROM wordbook_entry WHERE owner_id=? "

// Store は所有者のロックと単語帳の SQL を管理する。
type Store struct {
	db *sql.DB
}

type accountRows struct {
	ctx   context.Context
	tx    *sql.Tx
	owner int64
}

// ReadAccount は脱退状態と項目を同じ確定済みスナップショットから読む。
// 脱退確定後に開始した参照は拒否する。先に開始した参照は確定前の内容を返し得る。
func (s Store) ReadAccount(ctx context.Context, owner int64, action func(wordbook.AccountReader) error) error {
	// 通常の SELECT だけを使い、同じ所有者の書き込みが保持する排他ロックを待たない。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 移行済みの項目には所有者行がない場合がある。未登録だけを許容し、参照中に行を作らない。
	var withdrawn bool
	err = tx.QueryRowContext(ctx, "SELECT withdrawn FROM wordbook_owner_state WHERE owner_id=?", owner).Scan(&withdrawn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if withdrawn {
		return wordbook.Failure{Code: "AUTH_REQUIRED"}
	}

	// 認可時点と異なる世代の項目を混ぜず、終了時の通信エラーも呼び出し元へ返す。
	if err := action(accountRows{ctx, tx, owner}); err != nil {
		return err
	}
	return tx.Commit()
}

// InAccount はMySQLのロックとトランザクションをサービスの所有者境界に接続する。
func (s Store) InAccount(ctx context.Context, owner int64, action func(wordbook.AccountData) error) error {
	return s.accountTx(ctx, owner, false, func(tx *sql.Tx) error {
		return action(accountRows{ctx, tx, owner})
	})
}

// accountTx は同じ所有者の更新操作と脱退処理を、単語帳が所有する MySQL 行で直列化する。
// cleanup 以外は脱退済みなら action を実行しない。action の成功後にコミットを行い、
// 開始・操作・コミットの失敗は呼び出し元へ伝える。
func (s Store) accountTx(ctx context.Context, owner int64, cleanup bool, action func(*sql.Tx) error) error {
	// TiDBのトランザクション開始時スナップショットでは、ロック待ち中に完了した再送を読めない。
	// Read Committedで所有者行のロック取得後に他テーブルの最新コミットを読む。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 初回操作と脱退通知は同じ一意キーを取り、他システムのアカウント表には接続しない。
	_, err = tx.ExecContext(ctx, "INSERT INTO wordbook_owner_state (owner_id) VALUES (?) ON DUPLICATE KEY UPDATE owner_id=owner_id", owner)
	if err != nil {
		return err
	}

	// 通常操作では閉鎖済みの所有者を拒否する。同じ脱退が再送された場合は後続の削除へ進める。
	if !cleanup {
		var withdrawn bool
		err = tx.QueryRowContext(ctx, "SELECT withdrawn FROM wordbook_owner_state WHERE owner_id=? FOR UPDATE", owner).Scan(&withdrawn)
		if err != nil {
			return err
		}
		if withdrawn {
			return wordbook.Failure{Code: "AUTH_REQUIRED"}
		}
	}

	// 成功レスポンスはロック範囲のSQLがすべて確定した後に返す。
	if err := action(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type scanner interface {
	Scan(...any) error
}

// scanEntry は既存行のnullable列・バージョン・UTC時刻を復元する。
func scanEntry(row scanner) (wordbook.Entry, error) {
	var e wordbook.Entry
	err := row.Scan(&e.ID, &e.Source, &e.Target, &e.SourceText, &e.TargetText, &e.Context,
		&e.Label, &e.Kind, &e.Version, &e.CreatedAt, &e.UpdatedAt)
	return e, err
}

// Get は所有者を確認済みのトランザクションから、指定 ID の項目を返す。
// 該当する行がなければ missing、その他の SQL エラーは呼び出し側へ返す。
func (q accountRows) Get(id string) (wordbook.Entry, error) {
	result, err := scanEntry(q.tx.QueryRowContext(q.ctx, selectEntry+"AND id=?", q.owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = wordbook.Failure{Code: "NOT_FOUND"}
	}
	return result, err
}

// FindPair は言語方向と比較ハッシュに対応する所有者の項目を返す。
// 一致する行がなければ nil、ハッシュだけが一致して比較用文字列が違う場合は unavailable を返す。
func (q accountRows) FindPair(d wordbook.Draft, hash string) (*wordbook.Entry, error) {
	query := selectEntry + "AND source_language=? AND target_language=? AND pair_hash=?"
	e, err := scanEntry(q.tx.QueryRowContext(q.ctx, query, q.owner, d.Pair.Source, d.Pair.Target, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// ハッシュだけを根拠に別の表現を重複とみなさず、比較用の正規化値も確認する。
	if wordbook.CompareText(e.SourceText) != wordbook.CompareText(d.Source) ||
		wordbook.CompareText(e.TargetText) != wordbook.CompareText(d.Target) {
		return nil, wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"}
	}
	return &e, nil
}

// List は所有者の行を保存時刻・ID の降順で最大 limit 件返す。
// nil のアンカーは先頭を表す。クエリ、スキャン、行の反復で失敗するとエラーを返す。
func (q accountRows) List(pair *wordbook.LanguagePair, position *wordbook.Anchor, limit int) ([]wordbook.Entry, error) {
	query := selectEntry
	args := []any{q.owner}
	if pair != nil {
		query += "AND source_language=? AND target_language=? "
		args = append(args, pair.Source, pair.Target)
	}

	// 同一時刻の行が複数あっても抜けや重複が起きないよう、ID を第2の順序キーにする。
	if position != nil {
		query += "AND (created_at<? OR (created_at=? AND id<?)) "
		args = append(args, position.CreatedAt, position.CreatedAt, position.ID)
	}
	query += "ORDER BY created_at DESC,id DESC LIMIT ?"
	args = append(args, limit)

	// SQLの識別子は固定で、所有者、位置、検索条件をパラメータとして渡す。
	rows, err := q.tx.QueryContext(q.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 一部だけ読めた結果を正常なページにせず、反復終了時の DB エラーも返す。
	entries := make([]wordbook.Entry, 0, limit)
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// Insert は既存テーブルへ比較ハッシュと一緒に初期バージョンを保存する。
func (q accountRows) Insert(e wordbook.Entry, hash string) error {
	_, err := q.tx.ExecContext(q.ctx, "INSERT INTO wordbook_entry "+
		"(id,owner_id,source_language,target_language,source_text,target_text,context,source_label,source_kind,"+
		"version,created_at,updated_at,pair_hash) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
		e.ID, q.owner, e.Source, e.Target, e.SourceText, e.TargetText, e.Context, e.Label, e.Kind, e.Version,
		e.CreatedAt, e.UpdatedAt, hash)
	return err
}

// Update は最初の出典と作成時刻を保ちながら所有者とバージョンを条件に更新する。
func (q accountRows) Update(id string, version int64, d wordbook.Draft, hash string) error {
	result, err := q.tx.ExecContext(q.ctx, "UPDATE wordbook_entry SET source_language=?,target_language=?,source_text=?,"+
		"target_text=?,context=?,source_label=?,pair_hash=?,version=version+1,updated_at=? WHERE owner_id=? AND id=? AND version=?",
		d.Pair.Source, d.Pair.Target, d.Source, d.Target, d.Context, d.Label, hash, wordbook.MutationTime(), q.owner, id, version)
	return requireOne(result, err)
}

// Remove は再送記録を残し、同じキーから削除済みのIDが再作成されることを防ぐ。
func (q accountRows) Remove(id string, version int64) error {
	result, err := q.tx.ExecContext(q.ctx, "DELETE FROM wordbook_entry WHERE owner_id=? AND id=? AND version=?", q.owner, id, version)
	return requireOne(result, err)
}

// requireOne は SQL 実行の失敗を先に返し、成功時は変更行数が 1 件であることを要求する。
// 実行できたのに変更が 1 件でない場合、呼び出し元は stale として扱う。
func requireOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed != 1 {
		err = wordbook.Failure{Code: "STALE_VERSION"}
	}
	return err
}

// FindReplay は所有者と再送キーから元の作成結果と有効期限を返す。
// 未登録なら nil とし、呼び出し元が現在時刻と要求ハッシュを照合する。
func (q accountRows) FindReplay(key string) (*wordbook.Replay, error) {
	var row wordbook.Replay
	query := "SELECT request_hash,entry_id,duplicate_entry,expires_at FROM wordbook_create_request WHERE owner_id=? AND request_key=?"
	err := q.tx.QueryRowContext(q.ctx, query, q.owner, key).
		Scan(&row.Hash, &row.ID, &row.Duplicate, &row.Expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &row, err
}

// RecordReplay は作成結果を保存し、replace が true の時は同じキーの旧行を先に削除する。
// 操作は呼び出し元のトランザクション内で実行し、どちらかの SQL が失敗したらエラーを返す。
func (q accountRows) RecordReplay(key string, value wordbook.Replay, replace bool) error {
	if replace {
		if _, err := q.tx.ExecContext(q.ctx, "DELETE FROM wordbook_create_request WHERE owner_id=? AND request_key=?", q.owner, key); err != nil {
			return err
		}
	}

	// 旧キーの削除が済んだ場合だけ保存する。保持期間はサービスで確定した値を使う。
	_, err := q.tx.ExecContext(q.ctx, "INSERT INTO wordbook_create_request "+
		"(owner_id,request_key,request_hash,entry_id,duplicate_entry,expires_at) VALUES (?,?,?,?,?,?)",
		q.owner, key, value.Hash, value.ID, value.Duplicate, value.Expires)
	return err
}

// CleanOwner は信頼した脱退通知を適用し、遅い認証済みリクエストからの再作成を防ぐ。
func (s Store) CleanOwner(ctx context.Context, owner int64) error {
	return s.accountTx(ctx, owner, true, func(tx *sql.Tx) error {
		// 恒久識別子の停止フラグ、再送記録、エントリの削除を同時に確定させる。
		if _, err := tx.ExecContext(ctx, "UPDATE wordbook_owner_state SET withdrawn=TRUE WHERE owner_id=?", owner); err != nil {
			return err
		}

		// 同じ所有者ロックを保持したまま再送情報を消してから項目を消す。この間に古い作成結果を復元させない。
		if _, err := tx.ExecContext(ctx, "DELETE FROM wordbook_create_request WHERE owner_id=?", owner); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM wordbook_entry WHERE owner_id=?", owner)
		return err
	})
}

// Ready は単語帳で参照する表と列を確認する。クエリまたは行の解放に失敗したらエラーを返す。
// 行は取得せず、スキーマと保存データは変更しない。
func (s Store) Ready(ctx context.Context) error {
	// 利用するスキーマの列を空の結果で検査する。健全性照会が利用者の項目を取得しないようにする。
	for _, query := range []string{
		"SELECT owner_id,withdrawn FROM wordbook_owner_state WHERE 1=0",
		selectEntry + "LIMIT 0",
		"SELECT owner_id,request_key,request_hash,entry_id,duplicate_entry,expires_at FROM wordbook_create_request WHERE 1=0",
	} {
		args := []any(nil)
		if query == selectEntry+"LIMIT 0" {
			args = append(args, int64(0))
		}

		// 読み取れることを確認した結果は直ちに閉じ、次の表の接続確認へ進む。
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// Purge はサービスの ctx が終了するまで、期限切れの作成キーを毎分最大 1000 件減らす。
// 1 回の削除は 5 秒に制限し、その回の失敗で次の定期削除を止めない。
func (s Store) Purge(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case instant := <-ticker.C:
			// バッチ専用の期限を使い、重い削除で次の定期処理を無期限に遅らせない。
			batch, stop := context.WithTimeout(ctx, 5*time.Second)
			_, err := s.db.ExecContext(batch, "DELETE FROM wordbook_create_request WHERE expires_at<=? LIMIT 1000", instant.UTC())
			stop()
			if err != nil && ctx.Err() == nil {
				log.Print("wordbook replay cleanup failed")
			}
		}
	}
}

// New は起動時に準備した共有プールを単語帳ストアへ接続する。
func New(db *sql.DB) Store { return Store{db: db} }
