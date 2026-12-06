package kb

import (
	"strings"
	"sync"
	"testing"

	"kb-chat-flow/internal/store"
)

// fakeUpdateStore 只覆盖 UpdateFileProgress，其余方法由嵌入的 store.MetaStore 接口占位
// （测试中不调用，若调用会 panic 从而暴露问题）。
type fakeUpdateStore struct {
	store.MetaStore // 嵌入接口，自动满足 MetaStore
	mu              sync.Mutex
	calls           []struct {
		id      int64
		percent float64
		info    string
	}
}

func (f *fakeUpdateStore) UpdateFileProgress(id int64, percent float64, info string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, struct {
		id      int64
		percent float64
		info    string
	}{id, percent, info})
	return nil
}

func newTestManager() (*Manager, *fakeUpdateStore) {
	fs := &fakeUpdateStore{}
	m := &Manager{
		processing: make(map[int64]bool),
		retryCount: make(map[int64]int),
		store:      fs,
	}
	return m, fs
}

func TestMarkProcessingDedup(t *testing.T) {
	m, _ := newTestManager()

	if !m.markProcessing(1) {
		t.Fatal("首次 markProcessing(1) 应返回 true")
	}
	if m.markProcessing(1) {
		t.Fatal("重复 markProcessing(1) 应返回 false（in-flight 去重）")
	}
	if !m.markProcessing(2) {
		t.Fatal("markProcessing(2) 应返回 true")
	}

	m.unmarkProcessing(1)
	if !m.markProcessing(1) {
		t.Fatal("unmark 后 markProcessing(1) 应再次返回 true")
	}
}

func TestHandleFileFailureRetryLimit(t *testing.T) {
	m, fs := newTestManager()
	fileID := int64(42)

	// 前 maxFileRetries-1 次：回 0，自动重试
	for i := 0; i < maxFileRetries-1; i++ {
		m.handleFileFailure(fileID, errDummy())
	}
	if m.retryCount[fileID] != maxFileRetries-1 {
		t.Fatalf("重试计数应为 %d，实际 %d", maxFileRetries-1, m.retryCount[fileID])
	}

	// 第 maxFileRetries 次：标记放弃 percent=-1
	m.handleFileFailure(fileID, errDummy())
	if m.retryCount[fileID] != maxFileRetries {
		t.Fatalf("重试计数应为 %d，实际 %d", maxFileRetries, m.retryCount[fileID])
	}

	// 最后一次调用应写入 percent=-1（放弃）
	last := fs.calls[len(fs.calls)-1]
	if last.percent != -1 {
		t.Errorf("超过重试上限应标记 percent=-1，实际 %f", last.percent)
	}
	if !strings.Contains(last.info, "放弃") {
		t.Errorf("放弃信息应包含'放弃'，实际 %q", last.info)
	}
}

func TestClearRetry(t *testing.T) {
	m, _ := newTestManager()
	m.retryCount[7] = 2
	m.clearRetry(7)
	if _, ok := m.retryCount[7]; ok {
		t.Error("clearRetry 后计数应被删除")
	}
}

func errDummy() error {
	return &dummyErr{}
}

type dummyErr struct{}

func (d *dummyErr) Error() string { return "dummy error" }
