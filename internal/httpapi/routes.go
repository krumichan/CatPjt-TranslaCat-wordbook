package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/wordbook"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type routes struct{ service wordbook.Service }

// Routes は公開単語帳と専用脱退ルートを分け、確認した所有者だけをサービスへ渡す。
func Routes(service wordbook.Service, auth Verifier, cleanupKey []byte) http.Handler {
	s := routes{service: service}
	// 既存のルーティング動作を保ち、想定外のパニックにも公開エラー形式を使う。
	router := gin.New()
	router.RedirectTrailingSlash = false
	router.HandleMethodNotAllowed = true
	_ = router.SetTrustedProxies(nil)
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		c.Abort()
		fail(c, wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"})
	}))

	// ヘルスチェックと内部脱退受付を、利用者セッションを要求するグループの外に置く。
	router.GET("/healthz", s.health)
	router.DELETE("/internal/v1/wordbook/owners/:owner", withDeadline, s.cleanup(cleanupKey))

	// 認証から保存終了まで、公開 API の処理を同じリクエスト期限に含める。
	public := router.Group("/api/v1/wordbook", withDeadline, requireSession(auth))
	public.POST("/entries", s.createEntry)
	public.GET("/entries", s.listEntries)
	public.GET("/entries/:id", s.getEntry)
	public.PUT("/entries/:id", s.replaceEntry)
	public.DELETE("/entries/:id", s.deleteEntry)
	return router
}

// withDeadline は接続のキャンセルを引き継ぎ、後続処理に最大 10 秒の期限を渡す。
// 後続処理から戻った時点でコンテキストのタイマーを解放する。
func withDeadline(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	// 後続の認証と DB 処理が同じ取消を受け取れるよう、ハンドラーを進める前に差し替える。
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

// requireSession は外部入力の所有者IDから独立した認証主体をGinに設定する。
func requireSession(auth Verifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 認証エラーでは後続処理を中断し、所有者情報が未確定のまま DB に進まないようにする。
		owner, err := auth(c.Request)
		if err != nil {
			c.Abort()
			fail(c, err)
			return
		}

		c.Set("owner", owner)
		c.Next()
	}
}

// health は必要な DB 列を最大 1 秒で確認し、成功時に本文のない 204 を返す。
func (s routes) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()

	if err := s.service.Ready(ctx); err != nil {
		fail(c, err)
		return
	}
	respond(c, 204, "", nil)
}

// createEntry は認証済みの所有者に単語を保存する。
// UUID の Idempotency-Key が必須で、新規作成は 201、重複した表現は 200 を返す。
// どちらの成功応答にも、その項目のバージョンを強い ETag として付ける。
func (s routes) createEntry(c *gin.Context) {
	// 受付キーが不正な場合は本文を読まず、再送を追跡できる入力だけを受け付ける。
	key := c.GetHeader("Idempotency-Key")
	if !wordbook.ValidID(key) {
		fail(c, wordbook.Failure{Code: "INVALID_INPUT"})
		return
	}

	// 作成専用の出典を含む入力を検証してから、確定した認証主体で保存する。
	d, kind, err := readDraft(c, true)
	if err != nil {
		fail(c, err)
		return
	}
	result, err := s.service.Create(
		c.Request.Context(),
		c.GetInt64("owner"),
		strings.ToLower(key),
		d,
		kind,
	)
	if err != nil {
		fail(c, err)
		return
	}

	// 保存が成功した場合だけ、重複の有無と確定したバージョンを応答に反映する。
	status := 201
	if result.Duplicate {
		status = 200
	}
	c.Header("ETag", etag(result.Entry))
	respond(c, status, "", result)
}

// listEntries は認証済みの所有者の 1 ページを返す。
// 言語フィルターとカーソルは省略できる。不正な形式や範囲のカーソルは入力エラーになる。
func (s routes) listEntries(c *gin.Context) {
	// URL エスケープとページ条件を確認し、不正なクエリでは検索を実行しない。
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		fail(c, wordbook.Failure{Code: "INVALID_INPUT"})
		return
	}
	pair, limit, cursor, err := wordbook.ParseList(query)
	if err != nil {
		fail(c, err)
		return
	}

	// 入力の所有者 ID ではなく、認証で確定した範囲内だけを検索する。
	result, err := s.service.List(c.Request.Context(), c.GetInt64("owner"), pair, cursor, limit)
	if err != nil {
		fail(c, err)
		return
	}
	respond(c, 200, "", result)
}

// getEntry は認証済みの所有者に指定 UUID の項目を返し、最新バージョンを強い ETag に入れる。
// ID の形式が不正なら入力エラーにし、照会には所有者の範囲を渡す。
func (s routes) getEntry(c *gin.Context) {
	id := c.Param("id")
	if !wordbook.ValidID(id) {
		fail(c, wordbook.Failure{Code: "INVALID_INPUT"})
		return
	}

	// 認証済みの所有者と正規化した ID で絞り、要求の期限を照会に伝える。
	result, err := s.service.Get(c.Request.Context(), c.GetInt64("owner"), strings.ToLower(id))
	writeEntry(c, result, err)
}

// replaceEntry は単一の強い If-Match と本文を使って項目を全置換する。
// 保存前のバージョンと一致した場合に更新し、成功時は新しい ETag を返す。
func (s routes) replaceEntry(c *gin.Context) {
	// ID と前提バージョンを入口で確認し、不正なら本文の処理へ進まない。
	id, version, err := editTarget(c)
	if err != nil {
		fail(c, err)
		return
	}

	// 作成後に固定された出典を除き、置換可能な本文だけを保存処理へ渡す。
	d, _, err := readDraft(c, false)
	if err != nil {
		fail(c, err)
		return
	}

	result, err := s.service.Replace(c.Request.Context(), c.GetInt64("owner"), id, version, d)
	writeEntry(c, result, err)
}

// deleteEntry は正しい If-Match を持つ所有者の削除要求を受け付ける。
// 現在のバージョンが削除できた場合だけ、本文のない 204 を返す。
func (s routes) deleteEntry(c *gin.Context) {
	// 所有者とバージョンが確定した削除だけをストアへ渡す。
	id, version, err := editTarget(c)
	if err != nil {
		fail(c, err)
		return
	}

	if err := s.service.Remove(c.Request.Context(), c.GetInt64("owner"), id, version); err != nil {
		fail(c, err)
		return
	}
	respond(c, 204, "", nil)
}

// cleanup は専用の Bearer キーで保護された脱退受付を返す。
// 認証後に正の所有者 ID を受け取り、書き込みの停止と既存行の削除が確定すると 204 を返す。
func (s routes) cleanup(key []byte) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 専用資格を確認するまで所有者 ID を処理せず、保存先にもアクセスしない。
		token, found := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
		if !found || err != nil ||
			subtle.ConstantTimeCompare(decoded, key) != 1 {
			fail(c, wordbook.Failure{Code: "AUTH_REQUIRED"})
			return
		}

		// 同じ所有者の通知を繰り返しても、ストアが同じ削除状態を確定させる。
		owner, err := strconv.ParseInt(c.Param("owner"), 10, 64)
		if err != nil || owner <= 0 {
			fail(c, wordbook.Failure{Code: "INVALID_INPUT"})
			return
		}

		if err := s.service.CleanOwner(c.Request.Context(), owner); err != nil {
			fail(c, err)
			return
		}
		respond(c, 204, "", nil)
	}
}

// readDraft は JSON の型を変換せず、作成または全置換用の項目を読み取る。
// JSON 以外の媒体型は 415、本文やフィールドの不正は入力エラーとして返す。
func readDraft(c *gin.Context, creating bool) (wordbook.Draft, string, error) {
	media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "application/json" {
		return wordbook.Draft{}, "", wordbook.Failure{Code: "UNSUPPORTED_MEDIA_TYPE"}
	}

	// バインダーが本文をまとめて読む前に、32 KiB の上限を設定する。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	var fields map[string]*string
	if c.ShouldBindWith(&fields, draftBinding{}) != nil {
		return wordbook.Draft{}, "", wordbook.Failure{Code: "INVALID_INPUT"}
	}
	return wordbook.ParseDraft(fields, creating)
}

type draftBinding struct{}

// Name はGinの本文バインダーを識別する。
func (draftBinding) Name() string {
	return "wordbook-draft-json"
}

// Bind は呼び出し元が長さを制限した本文を target に展開する。
// JSON デコーダーが置換文字に変換し得る Unicode の不正は、展開より先に拒否する。
func (draftBinding) Bind(r *http.Request, target any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}

	if !wordbook.ValidUnicodeJSON(raw) {
		return wordbook.Failure{Code: "INVALID_INPUT"}
	}
	return json.Unmarshal(raw, target)
}

// editTarget は編集と削除に必要な UUID と If-Match を検査し、小文字の ID と単一の強いバージョンを返す。
// どちらかが無効なら呼び出し側は本文の処理や保存を開始しない。
func editTarget(c *gin.Context) (string, int64, error) {
	id := c.Param("id")
	if !wordbook.ValidID(id) {
		return "", 0, wordbook.Failure{Code: "INVALID_INPUT"}
	}

	// すべてのヘッダー値を渡し、複数の前提条件を黙って一つに絞らない。
	version, err := wordbook.ParseVersion(c.Request.Header.Values("If-Match"))
	return strings.ToLower(id), version, err
}

// etag は入出力で使う強いバージョン値を組み立てる。
func etag(value wordbook.Entry) string {
	return strconv.Quote(strconv.FormatInt(value.Version, 10))
}

// writeEntry は取得や更新に成功した項目を 200 と強い ETag で返す。
// 失敗した場合は既存の公開エラーだけを送る。
func writeEntry(c *gin.Context, result wordbook.Entry, err error) {
	if err != nil {
		fail(c, err)
		return
	}

	// 本文と同じバージョンをヘッダーへ付け、次の編集がその版を前提にできるようにする。
	c.Header("ETag", etag(result))
	respond(c, 200, "", result)
}

// respond は BE 互換の日時と公開エンベロープを返し、レスポンスをキャッシュさせない。
// 204 は既存契約に従い、JSON を出力しない。
func respond(c *gin.Context, status int, message string, body any) {
	c.Header("Cache-Control", "no-store")
	if status == 204 {
		c.Status(status)
		return
	}

	// メッセージの省略時には標準 HTTP 文言を使い、表示時刻は既存の JST 形式に揃える。
	if message == "" {
		message = http.StatusText(status)
	}
	c.JSON(status, gin.H{
		"resultCode": status,
		"message":    message,
		"body":       body,
		"createDate": time.Now().In(time.FixedZone("JST", 9*3600)).Format("2006-01-02 15:04:05"),
	})
}

// fail はSQL文・個人データ・内部エラーを公開せず安定したコードで返す。
func fail(c *gin.Context, err error) {
	// 呼び出し元が切断済みなら結果を追記しない。稼働中の依存障害は業務コードで返す。
	if errors.Is(err, context.Canceled) && errors.Is(c.Request.Context().Err(), context.Canceled) {
		return
	}

	// 想定外のエラーを共通コードに置き換え、内部の DB エラーを公開しない。
	var failure wordbook.Failure
	if !errors.As(err, &failure) {
		failure = wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"}
	}
	body := gin.H{"errorCode": failure.Code}
	if failure.ExistingEntryID != "" {
		body["existingEntryId"] = failure.ExistingEntryID
	}
	respond(c, statusFor(failure.Code), failure.Code, body)
}

// statusFor は業務の失敗理由を既存の REST ステータスへ変換する。
func statusFor(code string) int {
	switch code {
	case "INVALID_INPUT":
		return http.StatusBadRequest
	case "AUTH_REQUIRED":
		return http.StatusUnauthorized
	case "NOT_FOUND":
		return http.StatusNotFound
	case "DUPLICATE_ENTRY", "IDEMPOTENCY_CONFLICT":
		return http.StatusConflict
	case "STALE_VERSION":
		return http.StatusPreconditionFailed
	case "UNSUPPORTED_MEDIA_TYPE":
		return http.StatusUnsupportedMediaType
	case "VERSION_REQUIRED":
		return http.StatusPreconditionRequired
	default:
		return http.StatusServiceUnavailable
	}
}
