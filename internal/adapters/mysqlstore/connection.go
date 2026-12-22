package mysqlstore

import (
	"database/sql"
	"errors"
	"github.com/go-sql-driver/mysql"
	"time"
)

// Open は必須の DB 名を検証し、UTC の時刻と接続制限を使うプールを作る。
// この段階ではスキーマを検査しない。呼び出し元が ready と Close を担当する。
func Open(dsn string) (*sql.DB, error) {
	// DB 名を明示させ、保存先を未指定のデフォルトへ委ねない。
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("database name required")
	}

	// サーバー側の UTC 時刻を復元し、アプリの接続で不要な複数文やローカルファイル許可を無効化する。
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.Timeout = 3 * time.Second
	cfg.WriteTimeout = 5 * time.Second
	cfg.ReadTimeout = 5 * time.Second

	// OCI の専用証明書が指定された場合は接続前に信頼設定を確認する。
	if err := configureOCITLS(cfg); err != nil {
		return nil, err
	}

	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}

	// 起動のたびに設定した上限で共有プールを作り、利用者リクエストごとにプールを作らない。
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(4 * time.Minute)
	return db, nil
}
