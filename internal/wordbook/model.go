// Package wordbook は所有者単位の単語帳操作、入力とページングを管理する。
package wordbook

import "time"

// Entry は所有者の表現、出典と更新時刻を表す。
type Entry struct {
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

// Creation は登録結果と表現の重複判定を返す。
type Creation struct {
	Entry     Entry `json:"entry"`
	Duplicate bool  `json:"duplicate"`
}

// Page は安定順の表示項目と、必要な場合だけ次のカーソルを返す。
type Page struct {
	Items  []Entry `json:"items"`
	Cursor *string `json:"nextCursor"`
}

// Failure はドメインの失敗理由を保持する。HTTP のステータスは呼び出し側で選ぶ。
type Failure struct {
	Code            string
	ExistingEntryID string
}

// Error は公開可能な失敗コードを返す。
func (p Failure) Error() string { return p.Code }

var (
	invalid = Failure{Code: "INVALID_INPUT"}
	stale   = Failure{Code: "STALE_VERSION"}
)
