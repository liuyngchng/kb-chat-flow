package kb

import (
	"strings"
	"testing"
)

func TestSplitTextSentenceBoundary(t *testing.T) {
	// 一个长段，超过 chunkSize，但句子边界明显，应在句号处断，不应截断句子中间
	text := "这是第一句话，用来测试切分是否尊重句子边界。" +
		"这是第二句话，同样用来测试。" +
		"这是第三句话，继续测试。"

	chunks := splitText(text, 30, 5)

	if len(chunks) == 0 {
		t.Fatal("期望至少一个 chunk")
	}

	// 每个 chunk 不应超过 chunkSize
	for i, c := range chunks {
		if runeLen(c) > 30 {
			t.Errorf("chunk[%d] 长度 %d 超过 chunkSize 30: %q", i, runeLen(c), c)
		}
	}

	// 不应把一句话从中间硬截断：每个 chunk 结尾应是句号（除非是最后一块，但本输入最后也是句号）
	for i, c := range chunks {
		if !strings.HasSuffix(strings.TrimSpace(c), "。") {
			t.Errorf("chunk[%d] 未在句号边界结束: %q", i, c)
		}
	}
}

func TestSplitTextHardSplitOverlap(t *testing.T) {
	// 无语义边界的连续字符（无分隔符），应硬切并保留 overlap
	text := strings.Repeat("字", 100)

	chunkSize := 30
	overlap := 10
	chunks := splitText(text, chunkSize, overlap)

	if len(chunks) < 3 {
		t.Fatalf("期望至少 3 个 chunk，实际 %d", len(chunks))
	}

	for i, c := range chunks {
		if runeLen(c) > chunkSize {
			t.Errorf("chunk[%d] 长度 %d 超过 chunkSize", i, runeLen(c))
		}
	}

	// 相邻块之间应有 overlap：后一块的起始应包含前一块的末尾内容
	if len(chunks) >= 2 {
		prev := []rune(chunks[0])
		next := []rune(chunks[1])
		// 第二块的前 overlap 个字符应等于第一块末尾 overlap 个字符
		if len(prev) >= overlap && len(next) >= overlap {
			prevTail := string(prev[len(prev)-overlap:])
			nextHead := string(next[:overlap])
			if prevTail != nextHead {
				t.Errorf("相邻 chunk 未保留 overlap：prev 尾=%q next 头=%q", prevTail, nextHead)
			}
		}
	}
}

func TestSplitTextEmpty(t *testing.T) {
	if chunks := splitText("", 100, 10); chunks != nil {
		t.Errorf("空输入应返回 nil，实际 %v", chunks)
	}
	if chunks := splitText("   \n  ", 100, 10); chunks != nil {
		t.Errorf("纯空白输入应返回 nil，实际 %v", chunks)
	}
}

func TestSplitTextShortInput(t *testing.T) {
	text := "短文本"
	chunks := splitText(text, 100, 10)
	if len(chunks) != 1 || chunks[0] != "短文本" {
		t.Errorf("短输入应原样返回单个 chunk，实际 %v", chunks)
	}
}

func TestRuneLen(t *testing.T) {
	if runeLen("abc") != 3 {
		t.Errorf("runeLen(abc)=%d, 期望 3", runeLen("abc"))
	}
	if runeLen("中文") != 2 {
		t.Errorf("runeLen(中文)=%d, 期望 2", runeLen("中文"))
	}
}
