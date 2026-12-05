package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var (
	uuidPattern    = regexp.MustCompile("(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")
	versionPattern = regexp.MustCompile("^\"[1-9][0-9]{0,18}\"$")
	sizePattern    = regexp.MustCompile("^[0-9]{1,2}$")
	whitespace     = regexp.MustCompile("[\\x{0009}-\\x{000d}\\x{0020}\\x{0085}\\x{00a0}\\x{1680}\\x{2000}-\\x{200a}\\x{2028}\\x{2029}\\x{202f}\\x{205f}\\x{3000}]+")
)

type languagePair struct {
	source string
	target string
}

type draft struct {
	pair    languagePair
	source  string
	target  string
	context *string
	label   *string
}

type anchor struct {
	createdAt time.Time
	id        string
}

type cursorCodec struct {
	key []byte
}

// draftFrom は公開フィールドの集合、明示的nullと入力サイズを検証する。
func draftFrom(fields map[string]*string, creating bool) (draft, string, error) {
	if fields == nil {
		return draft{}, "", invalid
	}
	for name := range fields {
		switch name {
		case "sourceLanguage", "targetLanguage", "sourceText", "targetText", "context", "sourceLabel":
		case "sourceKind":
			if !creating {
				return draft{}, "", invalid
			}
		default:
			return draft{}, "", invalid
		}
	}
	_, hasContext := fields["context"]
	_, hasLabel := fields["sourceLabel"]
	if !creating && (!hasContext || !hasLabel) {
		return draft{}, "", invalid
	}
	pair, err := languageDirection(fields["sourceLanguage"], fields["targetLanguage"], false)
	if err != nil {
		return draft{}, "", err
	}

	// 表示用テキストにはNFCと両端の空白除去だけを適用する。
	source, okSource := normalize(fields["sourceText"], 200, false)
	target, okTarget := normalize(fields["targetText"], 500, false)
	context, okContext := normalize(fields["context"], 500, true)
	label, okLabel := normalize(fields["sourceLabel"], 80, true)
	var kind string
	if creating {
		if fields["sourceKind"] == nil {
			return draft{}, "", invalid
		}
		kind = *fields["sourceKind"]
		switch kind {
		case "CAMERA_CAPTURE", "SCREENSHOT_PICKER", "SCREENSHOT_SHARE":
		default:
			return draft{}, "", invalid
		}
	}
	if !okSource || !okTarget || !okContext || !okLabel {
		return draft{}, "", invalid
	}
	return draft{*pair, *source, *target, context, label}, kind, nil
}

// listParams はページサイズ、言語方向、任意のカーソルを読み取る。
func listParams(query url.Values) (*languagePair, int, *string, error) {
	first := func(key string) *string {
		values := query[key]
		if len(values) == 0 {
			return nil
		}
		return &values[0]
	}
	pair, err := languageDirection(first("sourceLanguage"), first("targetLanguage"), true)
	if err != nil {
		return nil, 0, nil, err
	}
	limit := 20
	if value := first("limit"); value != nil {
		if !sizePattern.MatchString(*value) {
			return nil, 0, nil, invalid
		}
		limit, _ = strconv.Atoi(*value)
		if limit < 1 || limit > 50 {
			return nil, 0, nil, invalid
		}
	}
	return pair, limit, first("cursor"), nil
}

// languageDirection は既存の三つの学習方向を検証する。
func languageDirection(source, target *string, optional bool) (*languagePair, error) {
	if source == nil && target == nil && optional {
		return nil, nil
	}
	if source == nil || target == nil {
		return nil, invalid
	}
	pair := &languagePair{*source, *target}
	switch *source + ">" + *target {
	case "ja>ko", "ko>ja", "en>ko":
		return pair, nil
	default:
		return nil, invalid
	}
}

// normalize はnullable値を保持し、Java実装と同じコードポイント上限を適用する。
func normalize(value *string, maximum int, nullable bool) (*string, bool) {
	if value == nil {
		return nil, nullable
	}
	clean := strings.TrimFunc(norm.NFC.String(*value), unicode.IsSpace)
	return &clean, clean != "" && utf8.RuneCountInString(clean) <= maximum
}

// validUnicodeJSON はGoが置換する孤立したUTF-16エスケープを事前に拒否する。
func validUnicodeJSON(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for index := 0; index < len(raw)-1; index++ {
		if raw[index] != '\\' {
			continue
		}
		index++
		if raw[index] != 'u' {
			continue
		}
		if index+4 >= len(raw) {
			return false
		}
		code, err := strconv.ParseUint(string(raw[index+1:index+5]), 16, 16)
		index += 4
		if err != nil || (code >= 0xdc00 && code <= 0xdfff) {
			return false
		}
		if code >= 0xd800 && code <= 0xdbff {
			if index+6 >= len(raw) || raw[index+1] != '\\' || raw[index+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(raw[index+3:index+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}

// compareText は既存DBの表現ハッシュと同じUnicode空白を畳む。
func compareText(value string) string {
	return whitespace.ReplaceAllString(value, " ")
}

// pairHash は既存のユニークキーと互換の比較用ハッシュを作る。
func (d draft) pairHash() string {
	source, target := compareText(d.source), compareText(d.target)
	return digest(&source, &target)
}

// requestHash は既存BEが保存した再送ハッシュをそのまま評価できる。
func (d draft) requestHash(kind string) string {
	return digest(&d.pair.source, &d.pair.target, &d.source, &d.target, d.context, d.label, &kind)
}

// digest はフィールド境界とnullable値を維持する長さ付きUTF-8のSHA-256。
func digest(fields ...*string) string {
	hasher := sha256.New()
	var prefix [4]byte
	for _, field := range fields {
		if field == nil {
			binary.BigEndian.PutUint32(prefix[:], 0xffffffff)
			_, _ = hasher.Write(prefix[:])
			continue
		}
		value := []byte(*field)
		binary.BigEndian.PutUint32(prefix[:], uint32(len(value)))
		_, _ = hasher.Write(prefix[:])
		_, _ = hasher.Write(value)
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// parseVersion は強い単一のIf-Matchのみを受け付ける。
func parseVersion(headers []string) (int64, error) {
	if len(headers) == 0 {
		return 0, problem{428, "VERSION_REQUIRED", ""}
	}
	if len(headers) != 1 || !versionPattern.MatchString(headers[0]) {
		return 0, invalid
	}
	version, err := strconv.ParseInt(strings.Trim(headers[0], "\""), 10, 64)
	if err != nil {
		return 0, invalid
	}
	return version, nil
}

// encode はv2の専用キーで所有者、言語方向、ページ位置を署名する。
func (c cursorCodec) encode(owner int64, pair *languagePair, position anchor) string {
	data := []byte(position.createdAt.UTC().Format(time.RFC3339Nano) + "|" + position.id)
	b64 := base64.RawURLEncoding
	return "v2." + b64.EncodeToString(data) + "." + b64.EncodeToString(c.signature(owner, pair, data))
}

// decode は旧カーソルや異なる範囲の署名を入力エラーにし、先頭位置はカーソルの省略で指定する。
func (c cursorCodec) decode(owner int64, pair *languagePair, cursor *string) (*anchor, error) {
	if cursor == nil {
		return nil, nil
	}
	if len(*cursor) > 512 {
		return nil, invalid
	}
	parts := strings.Split(*cursor, ".")
	if len(parts) != 3 || parts[0] != "v2" {
		return nil, invalid
	}
	b64 := base64.RawURLEncoding.Strict()
	data, err := b64.DecodeString(parts[1])
	signed, signatureErr := b64.DecodeString(parts[2])
	if err != nil || signatureErr != nil || !hmac.Equal(c.signature(owner, pair, data), signed) {
		return nil, invalid
	}
	date, id, found := strings.Cut(string(data), "|")
	createdAt, err := time.Parse(time.RFC3339Nano, date)
	if !found || err != nil || !uuidPattern.MatchString(id) {
		return nil, invalid
	}
	return &anchor{createdAt.UTC(), strings.ToLower(id)}, nil
}

// signature は用途ラベルと所有者・フィルタを暗号化入力に含める。
func (c cursorCodec) signature(owner int64, pair *languagePair, data []byte) []byte {
	filter := "*"
	if pair != nil {
		filter = pair.source + ">" + pair.target
	}
	mac := hmac.New(sha256.New, c.key)
	_, _ = fmt.Fprintf(mac, "wordbook-cursor/v2|%d|%s|", owner, filter)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// newID は正準形式のランダムUUIDを生成する。
func newID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	bytes[6] = (bytes[6] & 15) | 64
	bytes[8] = (bytes[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", bytes[:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:]), nil
}
