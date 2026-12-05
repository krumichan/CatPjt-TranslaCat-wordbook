-- 単語帳が所有する独立スキーマ。アカウントDBへの参照は持たない。
CREATE TABLE IF NOT EXISTS wordbook_owner_state (
    owner_id BIGINT NOT NULL,
    withdrawn BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (owner_id)
) ENGINE=InnoDB;

-- 現行BEの列、UTC精度、ユニークキー、並び順を維持する。
CREATE TABLE IF NOT EXISTS wordbook_entry (
    id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    owner_id BIGINT NOT NULL,
    source_language VARCHAR(2) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    target_language VARCHAR(2) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    source_text VARCHAR(200) NOT NULL,
    target_text VARCHAR(500) NOT NULL,
    context VARCHAR(500),
    source_label VARCHAR(80),
    source_kind VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    pair_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    version BIGINT NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    CONSTRAINT uk_wordbook_owner_pair UNIQUE (owner_id, source_language, target_language, pair_hash),
    INDEX idx_wordbook_owner_order (owner_id, created_at, id),
    INDEX idx_wordbook_owner_languages_order (owner_id, source_language, target_language, created_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 削除済み項目のIDを再発行しないようentry_idに外部キーを置かない。
CREATE TABLE IF NOT EXISTS wordbook_create_request (
    owner_id BIGINT NOT NULL,
    request_key CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    request_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    entry_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    duplicate_entry BOOLEAN NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (owner_id, request_key),
    INDEX idx_wordbook_create_request_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
