package main

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type problem struct {
	status   int
	code     string
	existing string
}

// Error はHTTP契約に対応するエラーコードを返す。
func (p problem) Error() string {
	return p.code
}

var (
	invalid      = problem{400, "INVALID_INPUT", ""}
	authRequired = problem{401, "AUTH_REQUIRED", ""}
	missing      = problem{404, "NOT_FOUND", ""}
	stale        = problem{412, "STALE_VERSION", ""}
	unavailable  = problem{503, "TEMPORARILY_UNAVAILABLE", ""}
)

// routes は公開RESTと内部脱退受付を別のGinルートに登録する。
func (s service) routes(auth verifier, cleanupKey []byte) http.Handler {
	router := gin.New()
	router.RedirectTrailingSlash = false
	router.HandleMethodNotAllowed = true
	_ = router.SetTrustedProxies(nil)
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		c.Abort()
		fail(c, unavailable)
	}))
	router.GET("/healthz", s.health)
	router.DELETE("/internal/v1/wordbook/owners/:owner", withDeadline, s.cleanup(cleanupKey))

	public := router.Group("/api/v1/wordbook", withDeadline, requireSession(auth))
	public.POST("/entries", s.createEntry)
	public.GET("/entries", s.listEntries)
	public.GET("/entries/:id", s.getEntry)
	public.PUT("/entries/:id", s.replaceEntry)
	public.DELETE("/entries/:id", s.deleteEntry)
	return router
}

// withDeadline は認証からトランザクション終了まで一つの時間上限を設定する。
func withDeadline(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

// requireSession は外部入力の所有者IDから独立した認証主体をGinに設定する。
func requireSession(auth verifier) gin.HandlerFunc {
	return func(c *gin.Context) {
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

// health は隔離DBと必要な列を読み取りで確認する。
func (s service) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	if err := s.store.ready(ctx); err != nil {
		fail(c, err)
		return
	}
	respond(c, 204, "", nil)
}

// createEntry は公開の再送キーと初回保存・重複結果をHTTPへ対応付ける。
func (s service) createEntry(c *gin.Context) {
	key := c.GetHeader("Idempotency-Key")
	if !uuidPattern.MatchString(key) {
		fail(c, invalid)
		return
	}
	d, kind, err := readDraft(c, true)
	if err != nil {
		fail(c, err)
		return
	}
	result, err := s.create(c.Request.Context(), c.GetInt64("owner"), strings.ToLower(key), d, kind)
	if err != nil {
		fail(c, err)
		return
	}
	status := 201
	if result.Duplicate {
		status = 200
	}
	c.Header("ETag", etag(result.Entry))
	respond(c, status, "", result)
}

// listEntries は認証済み一覧の絞り込みとカーソルをHTTPで受け取る。
func (s service) listEntries(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		fail(c, invalid)
		return
	}
	pair, limit, cursor, err := listParams(query)
	if err != nil {
		fail(c, err)
		return
	}
	result, err := s.list(c.Request.Context(), c.GetInt64("owner"), pair, cursor, limit)
	if err != nil {
		fail(c, err)
		return
	}
	respond(c, 200, "", result)
}

// getEntry は単件を最新バージョンの強いETagとともに返す。
func (s service) getEntry(c *gin.Context) {
	id := c.Param("id")
	if !uuidPattern.MatchString(id) {
		fail(c, invalid)
		return
	}
	result, err := s.get(c.Request.Context(), c.GetInt64("owner"), strings.ToLower(id))
	writeEntry(c, result, err)
}

// replaceEntry は公開If-Matchと全置換用フィールドを検証する。
func (s service) replaceEntry(c *gin.Context) {
	id, version, err := editTarget(c)
	if err != nil {
		fail(c, err)
		return
	}
	d, _, err := readDraft(c, false)
	if err != nil {
		fail(c, err)
		return
	}
	result, err := s.replace(c.Request.Context(), c.GetInt64("owner"), id, version, d)
	writeEntry(c, result, err)
}

// deleteEntry はバージョン付きの削除を確認し、本文のない204を返す。
func (s service) deleteEntry(c *gin.Context) {
	id, version, err := editTarget(c)
	if err != nil {
		fail(c, err)
		return
	}
	if err := s.remove(c.Request.Context(), c.GetInt64("owner"), id, version); err != nil {
		fail(c, err)
		return
	}
	respond(c, 204, "", nil)
}

// cleanup は専用認証を適用し、状態確認を含む冪等な脱退処理を実行する。
func (s service) cleanup(key []byte) gin.HandlerFunc {
	return func(c *gin.Context) {
		token, found := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
		if !found || err != nil || subtle.ConstantTimeCompare(decoded, key) != 1 {
			fail(c, authRequired)
			return
		}
		owner, err := strconv.ParseInt(c.Param("owner"), 10, 64)
		if err != nil || owner <= 0 {
			fail(c, invalid)
			return
		}
		if err := s.store.cleanOwner(c.Request.Context(), owner); err != nil {
			fail(c, err)
			return
		}
		respond(c, 204, "", nil)
	}
}

// readDraft はJSONの型を強制変換せず、正しいUnicodeのオブジェクトを受け取る。
func readDraft(c *gin.Context, creating bool) (draft, string, error) {
	media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "application/json" {
		return draft{}, "", problem{415, "UNSUPPORTED_MEDIA_TYPE", ""}
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	var fields map[string]*string
	if c.ShouldBindWith(&fields, draftBinding{}) != nil {
		return draft{}, "", invalid
	}
	return draftFrom(fields, creating)
}

type draftBinding struct{}

// Name はGinの本文バインダーを識別する。
func (draftBinding) Name() string {
	return "wordbook-draft-json"
}

// Bind はJSONの型とUTF-16の妥当性を検証してターゲットを設定する。
func (draftBinding) Bind(r *http.Request, target any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if !validUnicodeJSON(raw) {
		return invalid
	}
	return json.Unmarshal(raw, target)
}

// editTarget は編集と削除で同じID・ETagの検証を行う。
func editTarget(c *gin.Context) (string, int64, error) {
	id := c.Param("id")
	if !uuidPattern.MatchString(id) {
		return "", 0, invalid
	}
	version, err := parseVersion(c.Request.Header.Values("If-Match"))
	return strings.ToLower(id), version, err
}

// etag は入出力で使う強いバージョン値を組み立てる。
func etag(value entry) string {
	return strconv.Quote(strconv.FormatInt(value.Version, 10))
}

// writeEntry は読取・編集結果のヘッダーと本文を同じ規約に揃える。
func writeEntry(c *gin.Context, result entry, err error) {
	if err != nil {
		fail(c, err)
		return
	}
	c.Header("ETag", etag(result))
	respond(c, 200, "", result)
}

// respond はBEの公開エンベロープとno-storeを返す。
func respond(c *gin.Context, status int, message string, body any) {
	c.Header("Cache-Control", "no-store")
	if status == 204 {
		c.Status(status)
		return
	}
	if message == "" {
		message = http.StatusText(status)
	}
	c.JSON(status, gin.H{
		"resultCode": status, "message": message, "body": body,
		"createDate": time.Now().In(time.FixedZone("JST", 9*3600)).Format("2006-01-02 15:04:05"),
	})
}

// fail はSQL文・個人データ・内部エラーを公開せず安定したコードで返す。
func fail(c *gin.Context, err error) {
	// 呼び出し元が切断済みなら結果を追記しない。稼働中の依存障害は業務コードで返す。
	if errors.Is(err, context.Canceled) && errors.Is(c.Request.Context().Err(), context.Canceled) {
		return
	}
	var failure problem
	if !errors.As(err, &failure) {
		failure = unavailable
	}
	body := gin.H{"errorCode": failure.code}
	if failure.existing != "" {
		body["existingEntryId"] = failure.existing
	}
	respond(c, failure.status, failure.code, body)
}
