package wordbook

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// TestCursorKeepsScope は再起動時の復号、異なるアカウントや方向、キー切替を検証する。
func TestCursorKeepsScope(t *testing.T) {
	// 同じ位置を維持する署名キーと、旧カーソルを失効させる交換後のキーを用意する。
	signing := cursorCodec{key: bytes.Repeat([]byte{1}, 32)}
	newKey := cursorCodec{key: bytes.Repeat([]byte{2}, 32)}
	pair := &LanguagePair{"ja", "ko"}
	position := Anchor{time.UnixMicro(7000001).UTC(), "aaaaaaaa-aaaa-4aaa-8aaa-000000000001"}

	// 正規の範囲で作成したカーソルから、精度を落とさずページ位置を復元できることを確認する。
	token := signing.encode(17, pair, position)
	got, err := signing.decode(17, pair, &token)
	if err != nil ||
		got == nil ||
		!got.CreatedAt.Equal(position.CreatedAt) ||
		got.ID != position.ID {
		t.Fatalf("cursor round-trip: %v, %v", got, err)
	}

	// 所有者・フィルター・キーのどれかが変わった場合は、保存された位置を使わせない。
	for _, test := range []struct {
		codec cursorCodec
		owner int64
		pair  *LanguagePair
	}{
		{signing, 18, pair},
		{signing, 17, nil},
		{newKey, 17, pair},
	} {
		if pos, err := test.codec.decode(test.owner, test.pair, &token); pos != nil || !errors.Is(err, invalid) {
			t.Fatalf("cursor crossed scope: %v, %v", pos, err)
		}
	}

	// キー交換後も、旧カーソルを渡さない先頭ページから読み直せる。
	if refreshed, err := newKey.decode(17, pair, nil); refreshed != nil || err != nil {
		t.Fatalf("first-page refresh: %v, %v", refreshed, err)
	}
}

// TestWordUnicode_GuardsExistingHashScope は表示のNFCと比較用空白の違いを検証する。
func TestWordUnicode_GuardsExistingHashScope(t *testing.T) {
	// 結合文字と連続空白を持つ表示テキストで、NFC と前後空白の扱いを確認する。
	source, composed := " \u304b\u3099\u2003\u2003\u308a\t", "が り"
	target := "단어"
	display, ok := normalize(&source, 200, false)
	if !ok || *display != "が\u2003\u2003り" {
		t.Fatalf("normalized text: %v", display)
	}

	// 同じ表現として重複を判定しても、再送ハッシュは表示値の違いを区別する。
	a := Draft{Source: *display, Target: target}
	b := Draft{Source: composed, Target: target}
	if a.pairHash() != b.pairHash() ||
		a.requestHash("CAMERA_CAPTURE") == b.requestHash("CAMERA_CAPTURE") {
		t.Fatal("display or pair comparison changed")
	}

	// JSON の孤立サロゲートは拒否し、有効なペアは受け付ける。
	if ValidUnicodeJSON([]byte("\"\\ud900\"")) || !ValidUnicodeJSON([]byte("\"\\ud83d\\ude00\"")) {
		t.Fatal("UTF-16 surrogate check")
	}
}
