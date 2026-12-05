package main

import (
	"context"
	"time"
)

type entry struct {
	ID         string    `json:"id"`
	Source     string    `json:"sourceLanguage"`
	Target     string    `json:"targetLanguage"`
	SourceText string    `json:"sourceText"`
	TargetText string    `json:"targetText"`
	Context    *string   `json:"context"`
	Label      *string   `json:"sourceLabel"`
	Kind       string    `json:"sourceKind"`
	Version    int64     `json:"version"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type creation struct {
	Entry     entry `json:"entry"`
	Duplicate bool  `json:"duplicate"`
}

type page struct {
	Items  []entry `json:"items"`
	Cursor *string `json:"nextCursor"`
}

type service struct {
	store  repository
	cursor cursorCodec
}

// create は同じ要求の再送、既存表現、新規表現をロックした一つのトランザクションで処理する。
func (s service) create(ctx context.Context, owner int64, key string, d draft, kind string) (creation, error) {
	var result creation
	err := s.store.inAccount(ctx, owner, func(tx accountData) error {
		// Java版が保存したハッシュと有効期限を再送の判定に使う。
		instant, requestHash := now(), d.requestHash(kind)
		previous, err := tx.findReplay(key)
		if err != nil {
			return err
		}
		if previous != nil && previous.expires.After(instant) {
			if previous.hash != requestHash {
				return problem{409, "IDEMPOTENCY_CONFLICT", ""}
			}
			saved, err := tx.get(previous.id)
			result = creation{saved, previous.duplicate}
			return err
		}

		// 既存表現の内容を保ち、新規行と再送情報は同時に確定させる。
		pairHash := d.pairHash()
		existing, err := tx.pair(d, pairHash)
		if err != nil {
			return err
		}
		result.Duplicate = existing != nil
		if existing != nil {
			result.Entry = *existing
		} else {
			id, err := newID()
			if err != nil {
				return err
			}
			result.Entry = entry{ID: id, Source: d.pair.source, Target: d.pair.target, SourceText: d.source,
				TargetText: d.target, Context: d.context, Label: d.label, Kind: kind,
				Version: 1, CreatedAt: instant, UpdatedAt: instant}
			if err := tx.insert(result.Entry, pairHash); err != nil {
				return err
			}
		}
		return tx.recordReplay(key,
			replay{requestHash, result.Entry.ID, result.Duplicate, instant.Add(24 * time.Hour)}, previous != nil)
	})
	return result, err
}

// list は所有者とフィルタに束縛されたカーソルから次のページを返す。
func (s service) list(ctx context.Context, owner int64, pair *languagePair, cursor *string, limit int) (page, error) {
	var result page
	err := s.store.inAccount(ctx, owner, func(tx accountData) error {
		position, err := s.cursor.decode(owner, pair, cursor)
		if err != nil {
			return err
		}
		items, err := tx.list(pair, position, limit+1)
		if err != nil {
			return err
		}
		if len(items) <= limit {
			result = page{Items: items}
			return nil
		}
		last := items[limit-1]
		nextCursor := s.cursor.encode(owner, pair, anchor{last.CreatedAt, last.ID})
		result = page{Items: items[:limit], Cursor: &nextCursor}
		return nil
	})
	return result, err
}

// get は脱退受付と直列化し、所有者本人の項目だけを取得する。
func (s service) get(ctx context.Context, owner int64, id string) (entry, error) {
	var result entry
	err := s.store.inAccount(ctx, owner, func(tx accountData) error {
		var err error
		result, err = tx.get(id)
		return err
	})
	return result, err
}

// replace は強いETagと一意制約に沿って編集可能な項目を全置換する。
func (s service) replace(ctx context.Context, owner int64, id string, version int64, d draft) (entry, error) {
	var result entry
	err := s.store.inAccount(ctx, owner, func(tx accountData) error {
		// 衝突相手を検索する前に現在のバージョンを確認する。
		current, err := tx.get(id)
		if err != nil {
			return err
		}
		if current.Version != version {
			return stale
		}
		hash := d.pairHash()
		other, err := tx.pair(d, hash)
		if err != nil {
			return err
		}
		if other != nil && other.ID != id {
			return problem{409, "DUPLICATE_ENTRY", other.ID}
		}

		// 条件付き更新後に、コミット予定の完全な項目を読み戻す。
		if err := tx.update(id, version, d, hash); err != nil {
			return err
		}
		result, err = tx.get(id)
		return err
	})
	return result, err
}

// remove は現在のバージョンで本人の項目を削除する。
func (s service) remove(ctx context.Context, owner int64, id string, version int64) error {
	return s.store.inAccount(ctx, owner, func(tx accountData) error {
		current, err := tx.get(id)
		if err != nil {
			return err
		}
		if current.Version != version {
			return stale
		}
		return tx.remove(id, version)
	})
}

// now は既存DBのDATETIME(6)精度と同じ時刻を返す。
func now() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}
