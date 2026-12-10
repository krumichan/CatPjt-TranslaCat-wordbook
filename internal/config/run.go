package config

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/adapters/mysqlstore"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/httpapi"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/wordbook"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

// Run は既存 BE のセッション照合、永続 DB、用途別の署名キーを確認してから待ち受けを始める。
// 終了シグナルは定期クリーンアップに伝播し、受け付けた HTTP 処理の猶予は最大 10 秒とする。
func Run() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 接続先と目的の異なる二つのキーを起動時に確認する。
	sessionURL, err := url.Parse(os.Getenv("TRANSLACAT_SESSION_URL"))
	if err != nil ||
		sessionURL.Hostname() == "" ||
		sessionURL.User != nil ||
		sessionURL.Fragment != "" ||
		sessionURL.RawQuery != "" ||
		(sessionURL.Scheme != "https" && !(sessionURL.Scheme == "http" && loopback(sessionURL.Hostname()))) {
		log.Fatal("TRANSLACAT_SESSION_URL must be an HTTPS URL or loopback HTTP URL")
	}
	cursorKey := readKey("WORDBOOK_CURSOR_KEY")
	cleanupKey := readKey("WORDBOOK_CLEANUP_KEY")
	if subtle.ConstantTimeCompare(cursorKey, cleanupKey) == 1 {
		log.Fatal("wordbook keys must be distinct")
	}

	// リスナーを開く前に、接続設定とアプリが必要とする保存先のスキーマを確認する。
	db, err := mysqlstore.Open(os.Getenv("WORDBOOK_MYSQL_DSN"))
	if err != nil {
		log.Fatal("wordbook database configuration invalid")
	}
	defer db.Close()
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	sqlStore := mysqlstore.New(db)
	err = sqlStore.Ready(startup)
	cancel()
	if err != nil {
		log.Fatal("wordbook database or required schema unavailable")
	}

	// Ginの公開ハンドラを公開セッションに結び付け、脱退コールバックは専用キーに限定する。
	gin.SetMode(gin.ReleaseMode)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	svc := wordbook.New(sqlStore, cursorKey)
	go sqlStore.Purge(ctx)

	// 明示設定が無ければローカルに限定し、読み書きの待ち時間もリスナー側で制限する。
	addr := os.Getenv("WORDBOOK_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8082"
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           httpapi.Routes(svc, httpapi.VerifySession(client, sessionURL.String()), cleanupKey),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	// 親コンテキストは既にキャンセル済みのため、HTTP 終了用には独立した猶予を作る。
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()

	log.Printf("wordbook listening on %s", addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("wordbook listener failed")
	}
	<-shutdownDone
}

// readKey は指定の環境変数から、用途別の 32 バイト Base64URL キーを復号する。
// 未指定や不正な設定では値を表示せず、起動を終了する。
func readKey(name string) []byte {
	key, err := base64.RawURLEncoding.Strict().DecodeString(os.Getenv(name))
	if err != nil || len(key) != 32 {
		log.Fatalf("%s must be a base64url encoded 32-byte key", name)
	}
	return key
}

// loopback はローカル検証の非TLS接続だけを許可する。
func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
