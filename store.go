package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"
)

const selectEntry = "SELECT id,source_language,target_language,source_text,target_text,context,source_label," +
	"source_kind,version,created_at,updated_at FROM wordbook_entry WHERE owner_id=? "

type store struct {
	db *sql.DB
}

type replay struct {
	hash      string
	id        string
	duplicate bool
	expires   time.Time
}

// repository は業務ロジックに、保管方法に依存しない所有者単位のトランザクションを提供する。
type repository interface {
	inAccount(context.Context, int64, func(accountData) error) error
	cleanOwner(context.Context, int64) error
	ready(context.Context) error
}

// accountData は所有者とリクエストの締切を固定したトランザクション内の操作。
type accountData interface {
	get(string) (entry, error)
	pair(draft, string) (*entry, error)
	list(*languagePair, *anchor, int) ([]entry, error)
	insert(entry, string) error
	update(string, int64, draft, string) error
	remove(string, int64) error
	findReplay(string) (*replay, error)
	recordReplay(string, replay, bool) error
}

type accountRows struct {
	ctx   context.Context
	tx    *sql.Tx
	owner int64
}

// inAccount はMySQLのロックとトランザクションをサービスの所有者境界に接続する。
func (s store) inAccount(ctx context.Context, owner int64, action func(accountData) error) error {
	return s.accountTx(ctx, owner, false, func(tx *sql.Tx) error {
		return action(accountRows{ctx, tx, owner})
	})
}

// accountTx は単語帳が所有する行で脱退コールバックと読み書きを直列化する。
func (s store) accountTx(ctx context.Context, owner int64, cleanup bool, action func(*sql.Tx) error) error {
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
	if !cleanup {
		var withdrawn bool
		err = tx.QueryRowContext(ctx, "SELECT withdrawn FROM wordbook_owner_state WHERE owner_id=? FOR UPDATE", owner).Scan(&withdrawn)
		if err != nil {
			return err
		}
		if withdrawn {
			return authRequired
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
func scanEntry(row scanner) (entry, error) {
	var e entry
	err := row.Scan(&e.ID, &e.Source, &e.Target, &e.SourceText, &e.TargetText, &e.Context,
		&e.Label, &e.Kind, &e.Version, &e.CreatedAt, &e.UpdatedAt)
	return e, err
}

// get は呼び出し元のアカウント行をロックした同一トランザクションで取得する。
func (q accountRows) get(id string) (entry, error) {
	result, err := scanEntry(q.tx.QueryRowContext(q.ctx, selectEntry+"AND id=?", q.owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = missing
	}
	return result, err
}

// pair は同じ比較ハッシュの表現を取得し、原文が異なる場合は安全に失敗する。
func (q accountRows) pair(d draft, hash string) (*entry, error) {
	query := selectEntry + "AND source_language=? AND target_language=? AND pair_hash=?"
	e, err := scanEntry(q.tx.QueryRowContext(q.ctx, query, q.owner, d.pair.source, d.pair.target, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if compareText(e.SourceText) != compareText(d.source) || compareText(e.TargetText) != compareText(d.target) {
		return nil, unavailable
	}
	return &e, nil
}

// list は保存時刻・IDの降順で、アンカーの直後から取得する。
func (q accountRows) list(pair *languagePair, position *anchor, limit int) ([]entry, error) {
	query := selectEntry
	args := []any{q.owner}
	if pair != nil {
		query += "AND source_language=? AND target_language=? "
		args = append(args, pair.source, pair.target)
	}
	if position != nil {
		query += "AND (created_at<? OR (created_at=? AND id<?)) "
		args = append(args, position.createdAt, position.createdAt, position.id)
	}
	query += "ORDER BY created_at DESC,id DESC LIMIT ?"
	args = append(args, limit)

	// SQLの識別子は固定で、所有者、位置、検索条件をパラメータとして渡す。
	rows, err := q.tx.QueryContext(q.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]entry, 0, limit)
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// insert は既存テーブルへ比較ハッシュと一緒に初期バージョンを保存する。
func (q accountRows) insert(e entry, hash string) error {
	_, err := q.tx.ExecContext(q.ctx, "INSERT INTO wordbook_entry "+
		"(id,owner_id,source_language,target_language,source_text,target_text,context,source_label,source_kind,"+
		"version,created_at,updated_at,pair_hash) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
		e.ID, q.owner, e.Source, e.Target, e.SourceText, e.TargetText, e.Context, e.Label, e.Kind, e.Version,
		e.CreatedAt, e.UpdatedAt, hash)
	return err
}

// update は最初の出典と作成時刻を保ちながら所有者とバージョンを条件に更新する。
func (q accountRows) update(id string, version int64, d draft, hash string) error {
	result, err := q.tx.ExecContext(q.ctx, "UPDATE wordbook_entry SET source_language=?,target_language=?,source_text=?,"+
		"target_text=?,context=?,source_label=?,pair_hash=?,version=version+1,updated_at=? WHERE owner_id=? AND id=? AND version=?",
		d.pair.source, d.pair.target, d.source, d.target, d.context, d.label, hash, now(), q.owner, id, version)
	return requireOne(result, err)
}

// remove は再送記録を残し、同じキーから削除済みのIDが再作成されることを防ぐ。
func (q accountRows) remove(id string, version int64) error {
	result, err := q.tx.ExecContext(q.ctx, "DELETE FROM wordbook_entry WHERE owner_id=? AND id=? AND version=?", q.owner, id, version)
	return requireOne(result, err)
}

// requireOne は条件付き変更が競合したときに既存の412エラーを返す。
func requireOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed != 1 {
		err = stale
	}
	return err
}

// findReplay は作成リクエストの元の結果と失効時刻を読み取る。
func (q accountRows) findReplay(key string) (*replay, error) {
	var row replay
	query := "SELECT request_hash,entry_id,duplicate_entry,expires_at FROM wordbook_create_request WHERE owner_id=? AND request_key=?"
	err := q.tx.QueryRowContext(q.ctx, query, q.owner, key).Scan(&row.hash, &row.id, &row.duplicate, &row.expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &row, err
}

// recordReplay は既存の期限切れキーを同じトランザクションで置き換える。
func (q accountRows) recordReplay(key string, value replay, replace bool) error {
	if replace {
		if _, err := q.tx.ExecContext(q.ctx, "DELETE FROM wordbook_create_request WHERE owner_id=? AND request_key=?", q.owner, key); err != nil {
			return err
		}
	}
	_, err := q.tx.ExecContext(q.ctx, "INSERT INTO wordbook_create_request "+
		"(owner_id,request_key,request_hash,entry_id,duplicate_entry,expires_at) VALUES (?,?,?,?,?,?)",
		q.owner, key, value.hash, value.id, value.duplicate, value.expires)
	return err
}

// cleanOwner は信頼した脱退通知を適用し、遅い認証済みリクエストからの再作成を防ぐ。
func (s store) cleanOwner(ctx context.Context, owner int64) error {
	return s.accountTx(ctx, owner, true, func(tx *sql.Tx) error {
		// 恒久識別子の停止フラグ、再送記録、エントリの削除を同時に確定させる。
		if _, err := tx.ExecContext(ctx, "UPDATE wordbook_owner_state SET withdrawn=TRUE WHERE owner_id=?", owner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM wordbook_create_request WHERE owner_id=?", owner); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM wordbook_entry WHERE owner_id=?", owner)
		return err
	})
}

// ready は単語帳の所有する表と必要列の到達性を調べる。DDLは実行しない。
func (s store) ready(ctx context.Context) error {
	for _, query := range []string{
		"SELECT owner_id,withdrawn FROM wordbook_owner_state WHERE 1=0",
		selectEntry + "LIMIT 0",
		"SELECT owner_id,request_key,request_hash,entry_id,duplicate_entry,expires_at FROM wordbook_create_request WHERE 1=0",
	} {
		args := []any(nil)
		if query == selectEntry+"LIMIT 0" {
			args = append(args, int64(0))
		}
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

// purge は論理失効済みの作成キーを少量ずつ削除し、永続エントリには触れない。
func (s store) purge(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case instant := <-ticker.C:
			batch, stop := context.WithTimeout(ctx, 5*time.Second)
			_, err := s.db.ExecContext(batch, "DELETE FROM wordbook_create_request WHERE expires_at<=? LIMIT 1000", instant.UTC())
			stop()
			if err != nil && ctx.Err() == nil {
				log.Print("wordbook replay cleanup failed")
			}
		}
	}
}
