package wordbook

import "testing"

// TestNovelEntry は両方の訳語を許可し、未定義の出典・言語は拒否する。
func TestNovelEntry(t *testing.T) {
	// 表現・用例・出典を同じ入力で検証する。
	source, target, kind := "ja", "en", "NOVEL"
	word, meaning, sentence := "振り返る", "look back", "彼は振り返った。"
	fields := map[string]*string{
		"sourceLanguage": &source, "targetLanguage": &target, "sourceKind": &kind,
		"sourceText": &word, "targetText": &meaning, "context": &sentence,
	}

	// 英訳・韓訳で同じ出典と文脈を保持する。
	for _, target = range []string{"en", "ko"} {
		d, origin, err := ParseDraft(fields, true)
		if err != nil || origin != kind || d.Context == nil || *d.Context != sentence {
			t.Fatalf("novel %s: %v", target, err)
		}
	}

	// 未知の値を既存のカメラ出典に読み替えない。
	kind = "UNKNOWN"
	if _, _, err := ParseDraft(fields, true); err == nil {
		t.Fatal("accepted unknown source")
	}
	kind, target = "NOVEL", "fr"
	if _, _, err := ParseDraft(fields, true); err == nil {
		t.Fatal("accepted unsupported language")
	}
}
