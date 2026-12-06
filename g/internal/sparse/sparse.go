package sparse

import (
	"hash/fnv"
	"sort"
	"strings"

	"github.com/go-ego/gse"
)

// SparseVector 稀疏向量：Indices 为词哈希（uint32），Values 为对应词权重。
type SparseVector struct {
	Indices []uint32
	Values  []float32
}

// Tokenizer 中文分词 + sparse 向量生成器。
// 用 gse（纯 Go、无 cgo）做中文分词，词项用 FNV-1a 哈希映射到固定 32 位空间，
// 权重采用词频（TF）。Qdrant 的 sparse 索引会按倒排打分，values 只需表达
// 「该词在本 chunk 里出现了几次」的相对权重。
type Tokenizer struct {
	seg gse.Segmenter
}

// NewTokenizer 创建分词器（使用 gse 内置词典，纯 Go 无 cgo）。
func NewTokenizer() (*Tokenizer, error) {
	seg, err := gse.NewEmbed()
	if err != nil {
		return nil, err
	}
	return &Tokenizer{seg: seg}, nil
}

// Tokenize 中文分词（精确模式 + HMM）。
func (t *Tokenizer) Tokenize(text string) []string {
	words := t.seg.Cut(text, true)
	out := make([]string, 0, len(words))
	for _, w := range words {
		w = strings.TrimSpace(w)
		if w == "" || isPunctOrSpace(w) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// Encode 将文本转为 sparse 向量：分词 → 词频统计 → 哈希到 indices（按 indices 升序）。
func (t *Tokenizer) Encode(text string) SparseVector {
	words := t.Tokenize(text)
	if len(words) == 0 {
		return SparseVector{}
	}

	freq := make(map[uint32]float32, len(words))
	for _, w := range words {
		freq[hashWord(w)]++
	}

	indices := make([]uint32, 0, len(freq))
	for idx := range freq {
		indices = append(indices, idx)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })

	values := make([]float32, len(indices))
	for i, idx := range indices {
		values[i] = freq[idx]
	}

	return SparseVector{Indices: indices, Values: values}
}

// hashWord 将词哈希到 uint32（FNV-1a）。
func hashWord(w string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(w))
	return h.Sum32()
}

// isPunctOrSpace 判断是否纯标点/空白（不含任何汉字、字母、数字）。
func isPunctOrSpace(s string) bool {
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= 0x4e00 && r <= 0x9fff) {
			return false
		}
	}
	return true
}
