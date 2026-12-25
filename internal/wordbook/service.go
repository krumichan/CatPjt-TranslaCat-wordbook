package wordbook

import (
	"context"
	"time"
)

// Service は所有者境界のトランザクションで単語帳の仕事を実行する。
type Service struct {
	store  Repository
	cursor cursorCodec
}

// Create は所有者、検証済みの再送キー、入力、出典を受け取り、保存した項目と重複の有無を返す。
// 有効な同じキーの再送は結果を再利用する。異なる入力での再利用は 409 で拒否する。
// 項目と再送結果は同じ所有者トランザクションで確定する。
func (s Service) Create(ctx context.Context, owner int64, key string, d Draft, kind string) (Creation, error) {
	var result Creation
	err := s.store.InAccount(ctx, owner, func(tx AccountData) error {
		// Java版が保存したハッシュと有効期限を再送の判定に使う。
		instant, requestHash := MutationTime(), d.requestHash(kind)
		previous, err := tx.FindReplay(key)
		if err != nil {
			return err
		}

		// 新規行を探す前に有効な再送を解決し、後から状態が変わっても同じ作成結果を再現する。
		if previous != nil && previous.Expires.After(instant) {
			if previous.Hash != requestHash {
				return Failure{Code: "IDEMPOTENCY_CONFLICT"}
			}
			saved, err := tx.Get(previous.ID)
			result = Creation{saved, previous.Duplicate}
			return err
		}

		// 既存表現の内容を保ち、新規行と再送情報は同時に確定させる。
		pairHash := d.pairHash()
		existing, err := tx.FindPair(d, pairHash)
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
			result.Entry = Entry{
				ID:         id,
				Source:     d.Pair.Source,
				Target:     d.Pair.Target,
				SourceText: d.Source,
				TargetText: d.Target,
				Context:    d.Context,
				Label:      d.Label,
				Kind:       kind,
				Version:    1,
				CreatedAt:  instant,
				UpdatedAt:  instant,
			}
			if err := tx.Insert(result.Entry, pairHash); err != nil {
				return err
			}
		}

		// 採用した項目の ID と重複判定を記録し、24 時間の再送期間を開始する。
		return tx.RecordReplay(key,
			Replay{requestHash, result.Entry.ID, result.Duplicate, instant.Add(24 * time.Hour)}, previous != nil)
	})
	return result, err
}

// List は所有者と言語方向に束縛されたカーソルから最大 limit 件を返す。
// cursor の省略は先頭ページを表し、件数が残っている場合にだけ次のカーソルを返す。
func (s Service) List(ctx context.Context, owner int64, pair *LanguagePair, cursor *string, limit int) (Page, error) {
	var result Page
	err := s.store.ReadAccount(ctx, owner, func(tx AccountReader) error {
		// カーソルの署名と範囲を検証し、他の一覧の位置を SQL へ渡さないようにする。
		position, err := s.cursor.decode(owner, pair, cursor)
		if err != nil {
			return err
		}

		// 追加で 1 件だけ取得して次ページの有無を調べ、件数集計を必要としない。
		items, err := tx.List(pair, position, limit+1)
		if err != nil {
			return err
		}
		if len(items) <= limit {
			result = Page{Items: items}
			return nil
		}

		// 表示したページの最後の行に署名する。判定用の余分な 1 件は次回取得する。
		last := items[limit-1]
		nextCursor := s.cursor.encode(owner, pair, Anchor{last.CreatedAt, last.ID})
		result = Page{Items: items[:limit], Cursor: &nextCursor}
		return nil
	})
	return result, err
}

// Get は脱退状態を確認した時点の所有者本人の項目だけを取得する。
func (s Service) Get(ctx context.Context, owner int64, id string) (Entry, error) {
	var result Entry
	err := s.store.ReadAccount(ctx, owner, func(tx AccountReader) error {
		var err error
		result, err = tx.Get(id)
		return err
	})
	return result, err
}

// Replace は id と現在の version が一致する項目を全置換し、更新後の内容を返す。
// バージョン違いは stale、同じ表現を別の項目が持つ場合は 409 になる。
func (s Service) Replace(ctx context.Context, owner int64, id string, version int64, d Draft) (Entry, error) {
	var result Entry
	err := s.store.InAccount(ctx, owner, func(tx AccountData) error {
		// 衝突相手を検索する前に現在のバージョンを確認する。
		current, err := tx.Get(id)
		if err != nil {
			return err
		}
		if current.Version != version {
			return stale
		}

		// 現在の項目自身は重複としない。別の項目が同じ表現を持つ場合は更新前に拒否する。
		hash := d.pairHash()
		other, err := tx.FindPair(d, hash)
		if err != nil {
			return err
		}
		if other != nil && other.ID != id {
			return Failure{Code: "DUPLICATE_ENTRY", ExistingEntryID: other.ID}
		}

		// 条件付き更新後に、コミット予定の完全な項目を読み戻す。
		if err := tx.Update(id, version, d, hash); err != nil {
			return err
		}
		result, err = tx.Get(id)
		return err
	})
	return result, err
}

// Remove は所有者の項目を、指定された version のままである場合に削除する。
// 未取得または古いバージョンでは削除せず、ストアのエラーまたは stale を返す。
func (s Service) Remove(ctx context.Context, owner int64, id string, version int64) error {
	return s.store.InAccount(ctx, owner, func(tx AccountData) error {
		// 同じロックの中で現在値を確認し、利用者が見たバージョンだけを削除する。
		current, err := tx.Get(id)
		if err != nil {
			return err
		}
		if current.Version != version {
			return stale
		}

		return tx.Remove(id, version)
	})
}

// MutationTime は既存DBのDATETIME(6)精度と同じ時刻を返す。
func MutationTime() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// New は単語帳保管と個人スコープのカーソル署名を設定する。
func New(store Repository, cursorKey []byte) Service {
	return Service{store: store, cursor: cursorCodec{key: cursorKey}}
}

// Ready は単語帳が使う保存先の準備を確認する。
func (s Service) Ready(ctx context.Context) error { return s.store.Ready(ctx) }

// CleanOwner は受理した所有者の退会を、単語と再送記録の一つの取引で完了する。
func (s Service) CleanOwner(ctx context.Context, owner int64) error {
	return s.store.CleanOwner(ctx, owner)
}
