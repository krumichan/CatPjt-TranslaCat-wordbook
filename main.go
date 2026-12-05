// Package main は独立DBで学習用の個人単語帳を提供する。
package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
)

// main は既存セッション・永続DB・独立した署名キーを確認して起動する。
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 接続先と目的の異なる二つのキーを起動時に確認する。
	sessionURL, err := url.Parse(os.Getenv("TRANSLACAT_SESSION_URL"))
	if err != nil || sessionURL.Hostname() == "" || sessionURL.User != nil || sessionURL.Fragment != "" ||
		sessionURL.RawQuery != "" || (sessionURL.Scheme != "https" &&
		!(sessionURL.Scheme == "http" && loopback(sessionURL.Hostname()))) {
		log.Fatal("TRANSLACAT_SESSION_URL must be an HTTPS URL or loopback HTTP URL")
	}
	cursorKey := readKey("WORDBOOK_CURSOR_KEY")
	cleanupKey := readKey("WORDBOOK_CLEANUP_KEY")
	if subtle.ConstantTimeCompare(cursorKey, cleanupKey) == 1 {
		log.Fatal("wordbook keys must be distinct")
	}
	db, err := openDB(os.Getenv("WORDBOOK_MYSQL_DSN"))
	if err != nil {
		log.Fatal("wordbook database configuration invalid")
	}
	defer db.Close()
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = (store{db: db}).ready(startup)
	cancel()
	if err != nil {
		log.Fatal("wordbook database or required schema unavailable")
	}

	// Ginの公開ハンドラを公開セッションに結び付け、脱退コールバックは専用キーに限定する。
	gin.SetMode(gin.ReleaseMode)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	sqlStore := store{db: db}
	svc := service{store: sqlStore, cursor: cursorCodec{key: cursorKey}}
	go sqlStore.purge(ctx)
	addr := os.Getenv("WORDBOOK_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8082"
	}
	server := &http.Server{
		Addr: addr, Handler: svc.routes(verifySession(client, sessionURL.String()), cleanupKey),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
	}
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

// readKey は用途ごとに生成した32バイトのBase64URLキーを読み取る。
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

// openDB は日時を既存のDATETIME(6)と同じUTCで扱う。
func openDB(dsn string) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("database name required")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.Timeout = 3 * time.Second
	cfg.WriteTimeout = 5 * time.Second
	cfg.ReadTimeout = 5 * time.Second

	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(4 * time.Minute)
	return db, nil
}

type verifier func(*http.Request) (int64, error)

// verifySession は既存BEでアクセストークンを照合し、公開プロフィールのアカウントIDを受け取る。
func verifySession(client *http.Client, endpoint string) verifier {
	return func(in *http.Request) (int64, error) {
		authorization := in.Header.Get("Authorization")
		if authorization == "" {
			return 0, authRequired
		}
		ctx, cancel := context.WithTimeout(in.Context(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, unavailable
		}
		req.Header.Set("Authorization", authorization)
		resp, err := client.Do(req)
		if err != nil {
			return 0, unavailable
		}
		defer resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return 0, authRequired
		}

		var session struct {
			ResultCode int `json:"resultCode"`
			Body       struct {
				ID int64 `json:"userId"`
			} `json:"body"`
		}
		if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&session) != nil {
			return 0, unavailable
		}
		if session.ResultCode != 200 || session.Body.ID <= 0 {
			return 0, authRequired
		}
		return session.Body.ID, nil
	}
}
