package vdb

import (
	"math"
	"testing"

	"kb-chat-flow/internal/model"
)

func TestCosineSimilarity32(t *testing.T) {
	a := []float32{1, 0, 0}
	b := []float32{1, 0, 0}
	if s := cosineSimilarity32(a, b); math.Abs(s-1.0) > 1e-6 {
		t.Errorf("相同向量相似度应为 1，实际 %f", s)
	}

	c := []float32{0, 1, 0}
	if s := cosineSimilarity32(a, c); math.Abs(s-0.0) > 1e-6 {
		t.Errorf("正交向量相似度应为 0，实际 %f", s)
	}

	// 不同维度应返回 0
	if s := cosineSimilarity32(a, []float32{1, 0}); s != 0 {
		t.Errorf("维度不一致应返回 0，实际 %f", s)
	}
	// 零向量应返回 0
	if s := cosineSimilarity32([]float32{0, 0}, []float32{0, 0}); s != 0 {
		t.Errorf("零向量应返回 0，实际 %f", s)
	}
}

func TestLocalStoreInsertAndSearch(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir, 1)
	if err != nil {
		t.Fatalf("NewLocalStore 失败: %v", err)
	}
	defer store.Close()

	records := []model.VectorRecord{
		{ID: "a", Vector: []float64{1, 0, 0}, Content: "苹果", Meta: map[string]string{"source": "s1"}},
		{ID: "b", Vector: []float64{0, 1, 0}, Content: "香蕉", Meta: map[string]string{"source": "s1"}},
		{ID: "c", Vector: []float64{0.9, 0.1, 0}, Content: "苹果味", Meta: map[string]string{"source": "s2"}},
	}
	if err := store.Insert(records); err != nil {
		t.Fatalf("Insert 失败: %v", err)
	}

	// 查询向量 [1,0,0]，应命中最相似的两条
	results, err := store.Search([]float64{1, 0, 0}, 2, 0.0)
	if err != nil {
		t.Fatalf("Search 失败: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("期望 2 条结果，实际 %d", len(results))
	}
	if results[0].ID != "a" {
		t.Errorf("最相似应为 a，实际 %s", results[0].ID)
	}
	if results[0].Score <= results[1].Score {
		t.Errorf("结果应按分数降序，实际 %f <= %f", results[0].Score, results[1].Score)
	}

	// topK 超过结果数应截断
	results, _ = store.Search([]float64{1, 0, 0}, 10, 0.0)
	if len(results) != 3 {
		t.Errorf("topK 超量应返回全部 3 条，实际 %d", len(results))
	}

	// 阈值过滤：设置高于 c 相似度(≈0.994)的阈值，应只命中 a
	results, _ = store.Search([]float64{1, 0, 0}, 3, 0.999)
	if len(results) != 1 || results[0].ID != "a" {
		t.Errorf("阈值 0.999 应只命中 a，实际 %d 条: %v", len(results), results)
	}
}

func TestLocalStoreDeleteBySource(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir, 2)
	if err != nil {
		t.Fatalf("NewLocalStore 失败: %v", err)
	}
	defer store.Close()

	records := []model.VectorRecord{
		{ID: "a", Vector: []float64{1, 0}, Content: "A", Meta: map[string]string{"source": "s1"}},
		{ID: "b", Vector: []float64{0, 1}, Content: "B", Meta: map[string]string{"source": "s2"}},
	}
	if err := store.Insert(records); err != nil {
		t.Fatalf("Insert 失败: %v", err)
	}

	if err := store.DeleteBySource("s1"); err != nil {
		t.Fatalf("DeleteBySource 失败: %v", err)
	}

	results, _ := store.Search([]float64{1, 0}, 10, 0.0)
	if len(results) != 1 || results[0].ID != "b" {
		t.Errorf("删除 s1 后应只剩 b，实际 %v", results)
	}
}
