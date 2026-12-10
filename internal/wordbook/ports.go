package wordbook

import (
	"context"
	"time"
)

// Replay は同じ所有者の再送を元の結果と有効期限に結び付ける。
type Replay struct {
	Hash      string
	ID        string
	Duplicate bool
	Expires   time.Time
}

// Repository は業務ロジックに、保管方法に依存しない所有者単位のトランザクションを提供する。
type Repository interface {
	InAccount(context.Context, int64, func(AccountData) error) error
	CleanOwner(context.Context, int64) error
	Ready(context.Context) error
}

// AccountData は所有者とリクエストの締切を固定したトランザクション内の操作。
type AccountData interface {
	Get(string) (Entry, error)
	FindPair(Draft, string) (*Entry, error)
	List(*LanguagePair, *Anchor, int) ([]Entry, error)
	Insert(Entry, string) error
	Update(string, int64, Draft, string) error
	Remove(string, int64) error
	FindReplay(string) (*Replay, error)
	RecordReplay(string, Replay, bool) error
}
