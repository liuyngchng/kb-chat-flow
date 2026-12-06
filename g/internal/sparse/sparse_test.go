package sparse

import (
	"testing"
)

func TestTokenizerTokenize(t *testing.T) {
	tok, err := NewTokenizer()
	if err != nil {
		t.Fatalf("NewTokenizer 失败: %v", err)
	}

	words := tok.Tokenize("燃气费怎么算，营业时间是几点？")
	if len(words) == 0 {
		t.Fatal("分词结果不应为空")
	}

	// 不应包含纯标点
	for _, w := range words {
		if isPunctOrSpace(w) {
			t.Errorf("不应包含标点 token: %q", w)
		}
	}
}

func TestTokenizerEncode(t *testing.T) {
	tok, err := NewTokenizer()
	if err != nil {
		t.Fatalf("NewTokenizer 失败: %v", err)
	}

	sv := tok.Encode("燃气泄漏 燃气泄漏 报警")
	if len(sv.Indices) == 0 {
		t.Fatal("sparse 向量不应为空")
	}
	if len(sv.Indices) != len(sv.Values) {
		t.Fatalf("Indices 与 Values 长度应一致，实际 %d != %d", len(sv.Indices), len(sv.Values))
	}

	// indices 应升序
	for i := 1; i < len(sv.Indices); i++ {
		if sv.Indices[i] <= sv.Indices[i-1] {
			t.Errorf("indices 应严格升序，位置 %d: %d <= %d", i, sv.Indices[i], sv.Indices[i-1])
		}
	}

	// 词频应体现在 values 上："燃气泄漏"出现 2 次，其权重应为 2
	idx := hashWord("燃气泄漏")
	for i, v := range sv.Indices {
		if v == idx {
			if sv.Values[i] != 2.0 {
				t.Errorf("燃气泄漏词频应为 2，实际 %f", sv.Values[i])
			}
		}
	}
}

func TestTokenizerEmpty(t *testing.T) {
	tok, _ := NewTokenizer()
	if sv := tok.Encode("，，，"); len(sv.Indices) != 0 {
		t.Errorf("纯标点应返回空 sparse，实际 %v", sv)
	}
}
