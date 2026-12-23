package wordbook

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

// LanguagePair は許可された原文と訳文の組み合わせ。
type LanguagePair struct {
	Source string
	Target string
}

// Draft は保存前に形式と言語方向を確認した表現。
type Draft struct {
	Pair    LanguagePair
	Source  string
	Target  string
	Context *string
	Label   *string
}

// Anchor は一覧の安定順に必要な時刻と項目 ID。
type Anchor struct {
	CreatedAt time.Time
	ID        string
}

type cursorCodec struct {
	key []byte
}

// ParseDraft は文字列と null の公開フィールドを、保存用の下書きに変換する。
// 作成では許可された sourceKind が必須で、全置換では context と sourceLabel の明示が必要になる。
// 不正入力の場合は下書きを返さず、入力エラーを返す。
func ParseDraft(fields map[string]*string, creating bool) (Draft, string, error) {
	// 許可したフィールドだけ受け付け、全置換による出典の上書きを防ぐ。
	if fields == nil {
		return Draft{}, "", invalid
	}
	for name := range fields {
		switch name {
		case "sourceLanguage", "targetLanguage", "sourceText", "targetText", "context", "sourceLabel":
		case "sourceKind":
			if !creating {
				return Draft{}, "", invalid
			}
		default:
			return Draft{}, "", invalid
		}
	}

	// 省略と明示的 null を区別する。全置換では呼び出し側が任意項目の新しい値を明示する。
	_, hasContext := fields["context"]
	_, hasLabel := fields["sourceLabel"]
	if !creating && (!hasContext || !hasLabel) {
		return Draft{}, "", invalid
	}
	pair, err := languageDirection(fields["sourceLanguage"], fields["targetLanguage"], false)
	if err != nil {
		return Draft{}, "", err
	}

	// 表示用テキストにはNFCと両端の空白除去だけを適用する。
	source, okSource := normalize(fields["sourceText"], 200, false)
	target, okTarget := normalize(fields["targetText"], 500, false)
	context, okContext := normalize(fields["context"], 500, true)
	label, okLabel := normalize(fields["sourceLabel"], 80, true)

	// 出典は作成時にだけ受け取り、入力方法を公開列挙値に限定する。
	var kind string
	if creating {
		if fields["sourceKind"] == nil {
			return Draft{}, "", invalid
		}
		kind = *fields["sourceKind"]
		switch kind {
		case "CAMERA_CAPTURE", "SCREENSHOT_PICKER", "SCREENSHOT_SHARE", "NOVEL":
		default:
			return Draft{}, "", invalid
		}
	}

	// 両方の表現と任意項目が上限内のときにだけ、保存できる下書きを返す。
	if !okSource || !okTarget || !okContext || !okLabel {
		return Draft{}, "", invalid
	}
	return Draft{*pair, *source, *target, context, label}, kind, nil
}

// ParseList は言語方向、ページサイズ、カーソルを公開クエリから取り出す。
// 言語方向は両方省略できる。ページサイズは省略時 20 件、指定時 1–50 件とする。
func ParseList(query url.Values) (*LanguagePair, int, *string, error) {
	first := func(key string) *string {
		values := query[key]
		if len(values) == 0 {
			return nil
		}
		return &values[0]
	}

	// 既存クエリ契約に従い、繰り返された項目は先頭の値で方向とページ条件を判定する。
	pair, err := languageDirection(first("sourceLanguage"), first("targetLanguage"), true)
	if err != nil {
		return nil, 0, nil, err
	}

	// ページサイズだけを確定する。カーソルの署名と範囲は所有者を得た後の検索で検証する。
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

// languageDirection は小説の英訳を含む学習方向を検証する。
func languageDirection(source, target *string, optional bool) (*LanguagePair, error) {
	// 全件検索で両方が省略された場合だけ、方向指定なしとして成功させる。
	if source == nil && target == nil && optional {
		return nil, nil
	}
	if source == nil || target == nil {
		return nil, invalid
	}

	// 両方が入力された後、既存 API が扱う向きだけ許可する。
	pair := &LanguagePair{*source, *target}
	switch *source + ">" + *target {
	case "ja>ko", "ja>en", "ko>ja", "en>ko":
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

	// 保存する文字列を確定してから数え、結合文字の表現差や前後空白で上限判定を変えない。
	clean := strings.TrimFunc(norm.NFC.String(*value), unicode.IsSpace)
	return &clean, clean != "" && utf8.RuneCountInString(clean) <= maximum
}

// ValidUnicodeJSON は UTF-8 と Unicode エスケープの妥当性を確認する。
// Go の JSON デコーダーが置き換え得る孤立サロゲートを拒否する。JSON 構文の解析は呼び出し元が行う。
func ValidUnicodeJSON(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}

	// Unicode エスケープだけを検査し、通常のエスケープは後続の JSON 解析に任せる。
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

		// 上位サロゲートの直後に下位があれば、同じペアの一部として読み飛ばす。
		if code >= 0xd800 && code <= 0xdbff {
			if index+6 >= len(raw) ||
				raw[index+1] != '\\' ||
				raw[index+2] != 'u' {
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

// CompareText は既存DBの表現ハッシュと同じUnicode空白を畳む。
func CompareText(value string) string {
	return whitespace.ReplaceAllString(value, " ")
}

// pairHash は既存のユニークキーと互換の比較用ハッシュを作る。
func (d Draft) pairHash() string {
	source, target := CompareText(d.Source), CompareText(d.Target)
	return digest(&source, &target)
}

// requestHash は既存BEが保存した再送ハッシュをそのまま評価できる。
func (d Draft) requestHash(kind string) string {
	return digest(&d.Pair.Source, &d.Pair.Target, &d.Source, &d.Target, d.Context, d.Label, &kind)
}

// digest はフィールドの順序に従い、既存 BE と同じ長さ付き UTF-8 の SHA-256 を返す。
// null は特別な長さを使うため、空文字とは異なるハッシュ入力になる。
func digest(fields ...*string) string {
	hasher := sha256.New()
	var prefix [4]byte
	for _, field := range fields {
		if field == nil {
			binary.BigEndian.PutUint32(prefix[:], 0xffffffff)
			_, _ = hasher.Write(prefix[:])
			continue
		}

		// 各フィールドをバイト長と値の組にし、隣接する値が同じ入力へ連結されないようにする。
		value := []byte(*field)
		binary.BigEndian.PutUint32(prefix[:], uint32(len(value)))
		_, _ = hasher.Write(prefix[:])
		_, _ = hasher.Write(value)
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// ParseVersion は単一の強い If-Match を正の整数バージョンに変換する。
// 値の省略は 428、複数・形式不正・整数の上限超過は入力エラーを返す。
func ParseVersion(headers []string) (int64, error) {
	if len(headers) == 0 {
		return 0, Failure{Code: "VERSION_REQUIRED"}
	}

	if len(headers) != 1 || !versionPattern.MatchString(headers[0]) {
		return 0, invalid
	}

	// ETag の引用形式が正しくても int64 に収まらなければ保存比較には使えない。
	version, err := strconv.ParseInt(strings.Trim(headers[0], "\""), 10, 64)
	if err != nil {
		return 0, invalid
	}
	return version, nil
}

// encode は v2 カーソルにページ位置を格納して返す。署名は owner とフィルターにも結び付ける。
// decode は署名と位置を検査するため、呼び出し元は保存結果を正準化済みの anchor で渡す。
func (c cursorCodec) encode(owner int64, pair *LanguagePair, position Anchor) string {
	// 並び順で使う時刻の精度を維持し、ID と共に署名対象のバイト列へ変換する。
	data := []byte(position.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + position.ID)
	b64 := base64.RawURLEncoding
	return "v2." + b64.EncodeToString(data) + "." +
		b64.EncodeToString(c.signature(owner, pair, data))
}

// decode は owner と言語方向に属する v2 カーソルをページ位置に戻す。
// cursor が nil の場合は先頭ページを表す。形式、署名、ページ位置のどれかが
// 不正な場合は invalid を返す。
func (c cursorCodec) decode(owner int64, pair *LanguagePair, cursor *string) (*Anchor, error) {
	// カーソルの省略は、署名検証が不要な先頭ページの要求として扱う。
	if cursor == nil {
		return nil, nil
	}

	// 上限とバージョンを入口で確認し、対応する v2 形式だけをデコードする。
	if len(*cursor) > 512 {
		return nil, invalid
	}
	parts := strings.Split(*cursor, ".")
	if len(parts) != 3 || parts[0] != "v2" {
		return nil, invalid
	}

	// 署名を所有者・言語方向に結び付け、検証済みの値だけをページ位置として解釈する。
	b64 := base64.RawURLEncoding.Strict()
	data, err := b64.DecodeString(parts[1])
	signed, signatureErr := b64.DecodeString(parts[2])
	if err != nil || signatureErr != nil ||
		!hmac.Equal(c.signature(owner, pair, data), signed) {
		return nil, invalid
	}

	// ページ位置として使用できる日時と ID を確認し、既存の比較形式に正規化する。
	date, id, found := strings.Cut(string(data), "|")
	createdAt, err := time.Parse(time.RFC3339Nano, date)
	if !found || err != nil || !uuidPattern.MatchString(id) {
		return nil, invalid
	}
	return &Anchor{createdAt.UTC(), strings.ToLower(id)}, nil
}

// signature は用途ラベルと所有者・言語方向・ページ位置を HMAC に含める。
// nil の言語方向は全件一覧を表し、絞り込み済みの一覧とは署名範囲が異なる。
func (c cursorCodec) signature(owner int64, pair *LanguagePair, data []byte) []byte {
	filter := "*"
	if pair != nil {
		filter = pair.Source + ">" + pair.Target
	}

	// 画面に渡す位置だけでなく一覧の範囲も署名し、別の一覧での再利用を防ぐ。
	mac := hmac.New(sha256.New, c.key)
	_, _ = fmt.Fprintf(mac, "wordbook-cursor/v2|%d|%s|", owner, filter)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// newID は乱数源から UUID v4 を生成し、小文字のハイフン付き文字列を返す。
// 乱数が取得できなければ ID は生成せず、そのエラーを返す。
func newID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}

	// ランダム部分を保ちつつ、バージョンとバリアントのビットを UUID v4 の形式へ揃える。
	bytes[6] = (bytes[6] & 15) | 64
	bytes[8] = (bytes[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", bytes[:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:]), nil
}

// ValidID は正規の UUID 文字列表現だけを受け付ける。
func ValidID(value string) bool { return uuidPattern.MatchString(value) }
