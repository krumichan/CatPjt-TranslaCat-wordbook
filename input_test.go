package main

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// TestCursorKeepsScope は再起動時の復号、異なるアカウントや方向、キー切替を検証する。
func TestCursorKeepsScope(t *testing.T) {
	signing := cursorCodec{key: bytes.Repeat([]byte{1}, 32)}
	newKey := cursorCodec{key: bytes.Repeat([]byte{2}, 32)}
	pair := &languagePair{"ja", "ko"}
	position := anchor{time.UnixMicro(7000001).UTC(), "aaaaaaaa-aaaa-4aaa-8aaa-000000000001"}

	token := signing.encode(17, pair, position)
	got, err := signing.decode(17, pair, &token)
	if err != nil || got == nil || !got.createdAt.Equal(position.createdAt) || got.id != position.id {
		t.Fatalf("cursor round-trip: %v, %v", got, err)
	}

	for _, test := range []struct {
		codec cursorCodec
		owner int64
		pair  *languagePair
	}{
		{signing, 18, pair},
		{signing, 17, nil},
		{newKey, 17, pair},
	} {
		if pos, err := test.codec.decode(test.owner, test.pair, &token); pos != nil || !errors.Is(err, invalid) {
			t.Fatalf("cursor crossed scope: %v, %v", pos, err)
		}
	}
	if refreshed, err := newKey.decode(17, pair, nil); refreshed != nil || err != nil {
		t.Fatalf("first-page refresh: %v, %v", refreshed, err)
	}
}

// TestWordUnicode_GuardsExistingHashScope は表示のNFCと比較用空白の違いを検証する。
func TestWordUnicode_GuardsExistingHashScope(t *testing.T) {
	source, composed := " \u304b\u3099\u2003\u2003\u308a\t", "が り"
	target := "단어"
	display, ok := normalize(&source, 200, false)
	if !ok || *display != "が\u2003\u2003り" {
		t.Fatalf("normalized text: %v", display)
	}

	a := draft{source: *display, target: target}
	b := draft{source: composed, target: target}
	if a.pairHash() != b.pairHash() || a.requestHash("CAMERA_CAPTURE") == b.requestHash("CAMERA_CAPTURE") {
		t.Fatal("display or pair comparison changed")
	}
	if validUnicodeJSON([]byte("\"\\ud900\"")) || !validUnicodeJSON([]byte("\"\\ud83d\\ude00\"")) {
		t.Fatal("UTF-16 surrogate check")
	}
}
