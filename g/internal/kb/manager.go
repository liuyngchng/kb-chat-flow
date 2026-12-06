package kb

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"kb-chat-flow/internal/embedding"
	"kb-chat-flow/internal/model"
	redisclient "kb-chat-flow/internal/redis"
	"kb-chat-flow/internal/rerank"
	"kb-chat-flow/internal/store"
	"kb-chat-flow/internal/vdb"
)

const (
	VdbDir           = "./vdb"
	UploadDir        = "./upload_doc"
	FilePollInterval = 5 * time.Second
	workerLockKey    = "worker:file_processor:lock"
	workerLockTTL    = 60 * time.Second // 锁有效期，防止 worker 崩溃后死锁

	// maxProcessWorkers 并发处理文件的最大 goroutine 数。
	// 瓶颈在远程 embedding API 限流而非 CPU，固定小值避免打爆 API。
	maxProcessWorkers = 4
	// maxFileRetries 单个文件处理失败后的最大自动重试次数。
	// 超过后标记为终态放弃，避免坏文件（如扫描件 PDF）每 5s 无限重试。
	maxFileRetries = 3
)

// Manager 知识库管理器
type Manager struct {
	cfg          *model.Config
	store        store.MetaStore
	fileStore    FileStore
	embClient    *embedding.Client
	rerankClient *rerank.Client
	redisClient  *redisclient.Client // nil = 单例模式，非 nil = 集群模式（分布式锁）
	stopCh       chan struct{}
	mu           sync.RWMutex
	stores       map[int64]vdb.VectorStore // key: vdbID -> store

	// processing 正在处理的文件 ID 集合（in-flight 去重，防止下个 tick 重复捞取同一文件）
	processingMu sync.Mutex
	processing   map[int64]bool
	// retryCount 进程内重试计数（文件 ID -> 已失败次数），重启后重置
	retryCountMu sync.Mutex
	retryCount   map[int64]int
}

// NewManager 创建知识库管理器（单例模式）
func NewManager(cfg *model.Config, metaStore store.MetaStore) *Manager {
	return NewManagerWithStore(cfg, metaStore, NewLocalFileStore(), nil)
}

// NewManagerWithStore 创建知识库管理器（指定文件存储和 Redis 客户端）
func NewManagerWithStore(cfg *model.Config, metaStore store.MetaStore, fileStore FileStore, redisClient *redisclient.Client) *Manager {
	embClient := embedding.New(
		cfg.API.EmbeddingAPIURI,
		cfg.API.EmbeddingAPIKey,
		cfg.API.EmbeddingModelName,
	)

	var rerankClient *rerank.Client
	if cfg.API.RerankAPIURI != "" && cfg.API.RerankModelName != "" {
		rerankClient = rerank.New(
			cfg.API.RerankAPIURI,
			cfg.API.RerankAPIKey,
			cfg.API.RerankModelName,
		)
	}

	return &Manager{
		cfg:          cfg,
		store:        metaStore,
		fileStore:    fileStore,
		embClient:    embClient,
		rerankClient: rerankClient,
		redisClient:  redisClient,
		stopCh:       make(chan struct{}),
		stores:       make(map[int64]vdb.VectorStore),
		processing:   make(map[int64]bool),
		retryCount:   make(map[int64]int),
	}
}

// getEmbClient 从当前配置创建 embedding 客户端（共享连接池，开销极低）
func (m *Manager) getEmbClient() *embedding.Client {
	return embedding.New(
		m.cfg.API.EmbeddingAPIURI,
		m.cfg.API.EmbeddingAPIKey,
		m.cfg.API.EmbeddingModelName,
	)
}

// ============================================================
// 知识库 CRUD
// ============================================================

// CreateKB 创建知识库
func (m *Manager) CreateKB(name, uid string, isPublic bool) (int64, error) {
	exists, err := m.store.CheckVdbNameExists(name, uid)
	if err != nil {
		return 0, err
	}
	if exists {
		return 0, fmt.Errorf("知识库名称已存在: %s", name)
	}

	id, err := m.store.CreateVdb(name, uid, isPublic)
	if err != nil {
		return 0, err
	}

	// 初始化向量存储
	vs, err := m.getOrCreateStore(id)
	if err != nil {
		return 0, fmt.Errorf("初始化向量存储失败: %w", err)
	}

	// 探测 embedding 维度并初始化 collection
	dim, err := m.getEmbClient().Dimension()
	if err != nil {
		slog.Error("kb_create_dimension_probe_failed",
			"kbName", name,
			"embedURI", m.cfg.API.EmbeddingAPIURI,
			"embedModel", m.cfg.API.EmbeddingModelName,
			"error", err,
		)
		return 0, fmt.Errorf("探测 embedding 维度失败: %w", err)
	}
	if err := vs.EnsureCollection(dim); err != nil {
		return 0, fmt.Errorf("创建向量 collection 失败: %w", err)
	}

	return id, nil
}

// DeleteKB 删除知识库
func (m *Manager) DeleteKB(id int64, uid string) error {
	vdbInfo, err := m.store.GetVdbByID(id)
	if err != nil {
		return err
	}
	if vdbInfo == nil || vdbInfo.UID != uid {
		return fmt.Errorf("无权删除该知识库")
	}

	// 删除向量数据
	m.mu.Lock()
	if vs, ok := m.stores[id]; ok {
		vs.Purge()
		vs.Close()
		delete(m.stores, id)
	}
	m.mu.Unlock()

	// 删除文件记录中的文件
	files, _ := m.store.GetFilesByVdbID(id)
	for _, f := range files {
		m.fileStore.Delete(f.FilePath)
	}

	return m.store.DeleteVdb(id)
}

// GetUserKBs 获取用户的所有知识库
func (m *Manager) GetUserKBs(uid string) ([]model.VdbInfo, error) {
	return m.store.GetUserVdbs(uid)
}

// GetPublicKBs 获取公开知识库
func (m *Manager) GetPublicKBs(uid string) ([]model.VdbInfo, error) {
	return m.store.GetPublicVdbs(uid)
}

// SetDefaultKB 设置默认知识库
func (m *Manager) SetDefaultKB(id int64, uid string) error {
	return m.store.SetDefaultVdb(id, uid)
}

// ============================================================
// 文件管理
// ============================================================

// UploadFile 上传文件到知识库
func (m *Manager) UploadFile(vdbID int64, uid, fileName string, reader io.Reader) (*model.VdbFileInfo, error) {
	// 检查知识库是否存在且属于该用户
	vdbInfo, err := m.store.GetVdbByID(vdbID)
	if err != nil {
		return nil, err
	}
	if vdbInfo == nil || vdbInfo.UID != uid {
		return nil, fmt.Errorf("知识库不存在")
	}

	// 确保上传目录存在
	if err := m.fileStore.MkdirAll(UploadDir); err != nil {
		return nil, err
	}

	taskID := fmt.Sprintf("%d", time.Now().UnixNano())
	savedName := fmt.Sprintf("%s_%s", taskID, fileName)
	savedPath := filepath.Join(UploadDir, savedName)

	// 计算 MD5 同时写入文件存储
	hash := md5.New()
	tee := io.TeeReader(reader, hash)
	if _, err := m.fileStore.Save(savedPath, tee); err != nil {
		return nil, fmt.Errorf("保存文件失败: %w", err)
	}
	fileMD5 := fmt.Sprintf("%x", hash.Sum(nil))

	// 检查重复
	existing, err := m.store.CheckFileMD5Exists(vdbID, fileMD5)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		// 删除旧文件
		m.DeleteFile(existing.ID, uid)
	}

	// 创建数据库记录
	finfo := &model.VdbFileInfo{
		Name:        fileName,
		UID:         uid,
		VdbID:       vdbID,
		TaskID:      taskID,
		FilePath:    savedPath,
		Percent:     0,
		ProcessInfo: "文件已上传，等待处理",
		FileMD5:     fileMD5,
	}

	id, err := m.store.CreateFileInfo(finfo)
	if err != nil {
		m.fileStore.Delete(savedPath)
		return nil, err
	}
	finfo.ID = id

	return finfo, nil
}

// GetFiles 获取知识库下的所有文件
func (m *Manager) GetFiles(vdbID int64) ([]model.VdbFileInfo, error) {
	return m.store.GetFilesByVdbID(vdbID)
}

// GetFileChunks 获取文件的所有 chunk（从向量数据库中按 source 查询）
func (m *Manager) GetFileChunks(fileID int64) ([]model.SearchResult, error) {
	finfo, err := m.store.GetFileByID(fileID)
	if err != nil {
		return nil, fmt.Errorf("获取文件信息失败: %w", err)
	}
	if finfo == nil {
		return nil, fmt.Errorf("文件不存在")
	}

	vs, err := m.getOrCreateStore(finfo.VdbID)
	if err != nil {
		return nil, fmt.Errorf("获取向量存储失败: %w", err)
	}

	absPath, err := filepath.Abs(finfo.FilePath)
	if err != nil {
		absPath = finfo.FilePath
	}

	chunks, err := vs.ListBySource(absPath)
	if err != nil {
		return nil, fmt.Errorf("查询 chunks 失败: %w", err)
	}
	return chunks, nil
}

// DeleteFile 删除文件
func (m *Manager) DeleteFile(fileID int64, uid string) error {
	finfo, err := m.store.GetFileByID(fileID)
	if err != nil {
		return err
	}
	if finfo == nil || finfo.UID != uid {
		return fmt.Errorf("文件不存在")
	}

	// 从向量库删除
	absPath, _ := filepath.Abs(finfo.FilePath)
	m.deleteVectorsBySource(finfo.VdbID, absPath)

	// 删除文件
	m.fileStore.Delete(finfo.FilePath)

	return m.store.DeleteFile(fileID)
}

// ============================================================
// 检索
// ============================================================

// RerankAvailable 返回 rerank 是否已配置（开放检索接口依赖它，未配置时必须报错）。
func (m *Manager) RerankAvailable() bool {
	return m.rerankClient != nil
}

// SearchInKB 在单个知识库中检索（返回拼接后的文本上下文，供 chat 内部使用）
func (m *Manager) SearchInKB(query string, vdbID int64, uid string, topK int, scoreThreshold float64) (string, error) {
	results, _, err := m.retrieveInKB(query, vdbID, topK, scoreThreshold, m.cfg.KB.RerankEnabled, false)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	for _, r := range results {
		content := strings.ReplaceAll(r.Content, "\n", "")
		if strings.Contains(content, ".......................") {
			continue
		}
		sb.WriteString(content)
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

// RetrieveInKB 在单个知识库中结构化检索，返回带知识库归属与分数的 chunk 列表（开放接口）。
// 重排序（rerank）为必须步骤：未配置或失败均直接报错。
func (m *Manager) RetrieveInKB(query string, vdbID int64, topK int, scoreThreshold float64) ([]model.RetrievalChunk, error) {
	results, reranked, err := m.retrieveInKB(query, vdbID, topK, scoreThreshold, true, true)
	if err != nil {
		return nil, err
	}

	vdbInfo, _ := m.store.GetVdbByID(vdbID)
	kbName := fmt.Sprintf("KB_%d", vdbID)
	if vdbInfo != nil {
		kbName = vdbInfo.Name
	}

	scoreType := "dense_cosine"
	if reranked {
		scoreType = "rerank"
	}

	chunks := make([]model.RetrievalChunk, 0, len(results))
	for _, r := range results {
		chunks = append(chunks, model.RetrievalChunk{
			SearchResult: r,
			VdbID:        vdbID,
			VdbName:      kbName,
			ScoreType:    scoreType,
		})
	}
	return chunks, nil
}

// RetrieveInKBs 在指定的多个知识库中结构化检索，返回带知识库归属的 chunk 列表（开放接口）。
// vdb_ids 是调用方显式指定的，任一个失败都直接返回错误，避免静默返回部分结果。
func (m *Manager) RetrieveInKBs(query string, vdbIDs []int64, topK int, scoreThreshold float64) ([]model.RetrievalChunk, error) {
	var out []model.RetrievalChunk
	for _, vdbID := range vdbIDs {
		chunks, err := m.RetrieveInKB(query, vdbID, topK, scoreThreshold)
		if err != nil {
			return nil, fmt.Errorf("检索知识库 %d 失败: %w", vdbID, err)
		}
		out = append(out, chunks...)
	}
	return out, nil
}

// RetrieveAllKBs 在用户所有可访问知识库（我的 + 公开）中结构化检索（开放接口）。
// 单个知识库失败仅记日志并跳过；但 rerank 未配置属于全局性错误，由调用方（handler）预先校验。
func (m *Manager) RetrieveAllKBs(query string, uid string, topK int, scoreThreshold float64) []model.RetrievalChunk {
	myKBs, err := m.store.GetUserVdbs(uid)
	if err != nil {
		slog.Error("kb_retrieve_get_my_kbs_failed", "error", err)
	}
	pubKBs, err := m.store.GetPublicVdbs(uid)
	if err != nil {
		slog.Error("kb_retrieve_get_public_kbs_failed", "error", err)
	}

	// 去重：我的知识库优先，公开库排除已拥有的
	seen := make(map[int64]bool)
	var kbs []model.VdbInfo
	for _, kb := range myKBs {
		seen[kb.ID] = true
		kbs = append(kbs, kb)
	}
	for _, kb := range pubKBs {
		if !seen[kb.ID] {
			kbs = append(kbs, kb)
		}
	}

	var out []model.RetrievalChunk
	for _, kb := range kbs {
		chunks, err := m.RetrieveInKB(query, kb.ID, topK, scoreThreshold)
		if err != nil {
			slog.Error("kb_retrieve_all_kbs_failed", "kb", kb.Name, "error", err)
			continue
		}
		out = append(out, chunks...)
	}
	return out
}

// retrieveInKB 核心检索：embedding → dense/sparse 混合检索 → 可选 rerank → 截断 topK。
// 返回 (results, reranked, error)；reranked 表示本次检索是否真正执行了 rerank（且结果 score 为 rerank 分数）。
// requireRerank=true 时：rerank 未配置或调用失败都会直接返回错误，而不是降级。
func (m *Manager) retrieveInKB(query string, vdbID int64, topK int, scoreThreshold float64, useRerank, requireRerank bool) ([]model.SearchResult, bool, error) {
	vs, err := m.getOrCreateStore(vdbID)
	if err != nil {
		return nil, false, err
	}

	// 计算 query 向量
	queryVec, err := m.getEmbClient().EmbedSingle(query)
	if err != nil {
		return nil, false, fmt.Errorf("query embedding 失败: %w", err)
	}

	// 是否真正执行 rerank
	doRerank := useRerank
	if useRerank && m.rerankClient == nil {
		if requireRerank {
			return nil, false, fmt.Errorf("rerank 未配置（需设置 api.rerank_api_uri 与 api.rerank_model_name）")
		}
		doRerank = false
	}

	// 确定检索条数：启用 rerank 时先多检索一些
	retrieveN := topK
	if doRerank {
		retrieveN = m.cfg.KB.RerankRetrieveN
		if retrieveN <= topK {
			retrieveN = topK * 3
		}
		if retrieveN > 50 {
			retrieveN = 50 // 上限 50 条
		}
	}

	// 优先走混合检索（Qdrant 后端），否则纯 dense 检索
	var results []model.SearchResult
	if hs, ok := vs.(vdb.HybridSearcher); ok {
		results, err = hs.SearchHybrid(query, queryVec, retrieveN, scoreThreshold)
	} else {
		results, err = vs.Search(queryVec, retrieveN, scoreThreshold)
	}
	if err != nil {
		return nil, false, err
	}

	// Rerank 重排序
	reranked := false
	if doRerank && len(results) > 0 {
		// 提取文档内容列表
		docs := make([]string, len(results))
		for i, r := range results {
			docs[i] = r.Content
		}

		rerankResults, err := m.rerankClient.Rerank(query, docs, topK)
		if err != nil {
			if requireRerank {
				return nil, false, fmt.Errorf("rerank 调用失败: %w", err)
			}
			slog.Warn("kb_rerank_failed_fallback", "error", err)
			if len(results) > topK {
				results = results[:topK]
			}
			return results, false, nil
		}

		// 按 rerank 结果重新排序，并用 rerank 分数覆盖原始 score
		reordered := make([]model.SearchResult, 0, len(rerankResults))
		for _, rr := range rerankResults {
			if rr.Index >= 0 && rr.Index < len(results) {
				r := results[rr.Index]
				r.Score = rr.RelevanceScore
				reordered = append(reordered, r)
			}
		}
		results = reordered
		reranked = true
	} else if len(results) > topK {
		results = results[:topK]
	}

	return results, reranked, nil
}

// SearchInKBs 在指定的多个知识库中检索
func (m *Manager) SearchInKBs(query string, vdbIDs []int64, uid string, topK int, scoreThreshold float64) (string, error) {
	var allContext strings.Builder
	for _, vdbID := range vdbIDs {
		ctx, err := m.SearchInKB(query, vdbID, uid, topK, scoreThreshold)
		if err != nil {
			slog.Error("kb_search_in_kb_failed", "vdb_id", vdbID, "error", err)
			continue
		}
		if ctx != "" {
			// 获取知识库名称
			vdbInfo, _ := m.store.GetVdbByID(vdbID)
			kbName := fmt.Sprintf("KB_%d", vdbID)
			if vdbInfo != nil {
				kbName = vdbInfo.Name
			}
			allContext.WriteString(fmt.Sprintf("[%s]\n", kbName))
			allContext.WriteString(ctx)
		}
	}
	return allContext.String(), nil
}

// SearchAllKBs 在用户所有知识库中检索
func (m *Manager) SearchAllKBs(query string, uid string, topK int, scoreThreshold float64) string {
	kbList, err := m.store.GetUserVdbs(uid)
	if err != nil {
		slog.Error("kb_get_list_failed", "error", err)
		return ""
	}

	var allContext strings.Builder
	for _, kb := range kbList {
		ctx, err := m.SearchInKB(query, kb.ID, uid, topK, scoreThreshold)
		if err != nil {
			slog.Error("kb_search_all_kbs_failed", "kb", kb.Name, "error", err)
			continue
		}
		if ctx != "" {
			allContext.WriteString(fmt.Sprintf("[%s]\n", kb.Name))
			allContext.WriteString(ctx)
		}
	}

	return allContext.String()
}

// ============================================================
// 文档处理 Worker
// ============================================================

// StartFileWorker 启动后台文件处理。
// 单例模式：直接轮询处理。
// 集群模式：通过 Redis 分布式锁确保同一时间只有一个节点处理。
func (m *Manager) StartFileWorker() {
	slog.Info("kb_file_worker_started", "cluster_mode", m.redisClient != nil)
	ticker := time.NewTicker(FilePollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			slog.Info("kb_file_worker_stopped")
			return
		case <-ticker.C:
			// 集群模式：获取分布式锁
			if m.redisClient != nil {
				if !m.tryAcquireWorkerLock() {
					continue // 其他节点正在处理，跳过
				}
				m.processPendingFiles()
				m.releaseWorkerLock()
			} else {
				m.processPendingFiles()
			}
		}
	}
}

// tryAcquireWorkerLock 尝试获取文件处理分布式锁。
func (m *Manager) tryAcquireWorkerLock() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ok, err := m.redisClient.SetNX(ctx, workerLockKey, hostname(), workerLockTTL)
	if err != nil {
		slog.Warn("kb_worker_lock_acquire_failed", "error", err)
		return false
	}
	return ok
}

// releaseWorkerLock 释放文件处理分布式锁。
func (m *Manager) releaseWorkerLock() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := m.redisClient.Del(ctx, workerLockKey); err != nil {
		slog.Warn("kb_worker_lock_release_failed", "error", err)
	}
}

// hostname 返回主机名（用于分布式锁标识）
func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

// StopFileWorker 停止 worker
func (m *Manager) StopFileWorker() {
	close(m.stopCh)
}

// processPendingFiles 处理待处理的文件。
// 并发 worker 池限流；in-flight 去重避免下个 tick 重复捞取正在处理的文件；
// 单文件失败有重试上限，超过后标记为终态放弃。
func (m *Manager) processPendingFiles() {
	files, err := m.store.GetUnprocessedFiles()
	if err != nil {
		slog.Error("kb_get_pending_files_failed", "error", err)
		return
	}

	// 过滤出当前没有在处理中的文件
	type job struct {
		f  model.VdbFileInfo
		ok bool
	}
	var jobs []job
	for _, f := range files {
		if m.markProcessing(f.ID) {
			jobs = append(jobs, job{f: f, ok: true})
		}
	}
	if len(jobs) == 0 {
		return
	}

	// 并发处理
	sem := make(chan struct{}, maxProcessWorkers)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer m.unmarkProcessing(j.f.ID)
			sem <- struct{}{}
			defer func() { <-sem }()

			if err := m.processFile(&j.f); err != nil {
				slog.Error("kb_process_file_failed", "file", j.f.Name, "id", j.f.ID, "error", err)
				m.handleFileFailure(j.f.ID, err)
			} else {
				// 成功则清除该文件的重试计数
				m.clearRetry(j.f.ID)
			}
		}(j)
	}
	wg.Wait()
}

// markProcessing 原子地将文件标记为处理中；若已在处理中返回 false。
func (m *Manager) markProcessing(fileID int64) bool {
	m.processingMu.Lock()
	defer m.processingMu.Unlock()
	if m.processing[fileID] {
		return false
	}
	m.processing[fileID] = true
	return true
}

// unmarkProcessing 移除处理中标记。
func (m *Manager) unmarkProcessing(fileID int64) {
	m.processingMu.Lock()
	delete(m.processing, fileID)
	m.processingMu.Unlock()
}

// handleFileFailure 处理文件处理失败：累加重试计数，超过上限则标记为放弃。
func (m *Manager) handleFileFailure(fileID int64, err error) {
	m.retryCountMu.Lock()
	m.retryCount[fileID]++
	count := m.retryCount[fileID]
	m.retryCountMu.Unlock()

	if count >= maxFileRetries {
		slog.Error("kb_file_abandoned_after_retries", "file_id", fileID, "retries", count, "error", err)
		m.store.UpdateFileProgress(fileID, -1, fmt.Sprintf("处理失败(已重试%d次放弃): %v", count, err))
		return
	}

	// 未达上限：进度回 0，等待下个 tick 重试
	m.store.UpdateFileProgress(fileID, 0, fmt.Sprintf("处理失败(第%d/%d次)，将自动重试: %v", count, maxFileRetries, err))
}

// clearRetry 清除文件的重试计数。
func (m *Manager) clearRetry(fileID int64) {
	m.retryCountMu.Lock()
	delete(m.retryCount, fileID)
	m.retryCountMu.Unlock()
}

// processFile 处理单个文件（向量化入库）
func (m *Manager) processFile(finfo *model.VdbFileInfo) error {
	slog.Info("kb_process_file_start", "name", finfo.Name, "id", finfo.ID)
	m.store.UpdateFileProgress(finfo.ID, 1, "开始处理文档")

	// 集群模式（S3）：先下载到本地临时文件，处理完后清理
	localPath := finfo.FilePath
	var cleanup func()
	if _, isS3 := m.fileStore.(*S3FileStore); isS3 {
		tmpPath, cleanFn, err := m.fileStore.(*S3FileStore).DownloadToTemp(finfo.FilePath)
		if err != nil {
			return fmt.Errorf("下载文件到本地失败: %w", err)
		}
		localPath = tmpPath
		cleanup = cleanFn
		defer cleanup()
	}

	// 根据后缀提取文本：pdf/docx/xlsx 需要解析，txt/md 直接读
	ext := strings.ToLower(filepath.Ext(localPath))
	var text string
	var err error
	switch ext {
	case ".pdf", ".docx", ".xlsx", ".xls":
		text, err = extractAndSaveText(localPath, m.fileStore, finfo.FilePath)
		if err != nil {
			return fmt.Errorf("提取文本失败: %w", err)
		}
	default:
		content, err := m.fileStore.ReadAll(finfo.FilePath)
		if err != nil {
			return fmt.Errorf("读取文件失败: %w", err)
		}
		text = string(content)
	}
	if strings.TrimSpace(text) == "" {
		m.store.UpdateFileProgress(finfo.ID, 100, "文件内容为空")
		return nil
	}

	// 文本切分
	chunks := splitText(text, m.cfg.KB.ChunkSize, m.cfg.KB.ChunkOverlap)
	if len(chunks) == 0 {
		m.store.UpdateFileProgress(finfo.ID, 100, "无可切分的文本内容")
		return nil
	}

	slog.Info("kb_file_chunked", "name", finfo.Name, "chunks", len(chunks))
	m.store.UpdateFileProgress(finfo.ID, 5, fmt.Sprintf("已切分为 %d 个文本块，开始向量化", len(chunks)))

	// 初始化向量存储
	vs, err := m.getOrCreateStore(finfo.VdbID)
	if err != nil {
		return fmt.Errorf("获取向量存储失败: %w", err)
	}

	dim, err := m.getEmbClient().Dimension()
	if err != nil {
		slog.Error("kb_process_file_dimension_probe_failed",
			"file", finfo.Name,
			"embedURI", m.cfg.API.EmbeddingAPIURI,
			"embedModel", m.cfg.API.EmbeddingModelName,
			"error", err,
		)
		return fmt.Errorf("探测 embedding 维度失败: %w", err)
	}
	if err := vs.EnsureCollection(dim); err != nil {
		return fmt.Errorf("初始化 collection 失败: %w", err)
	}

	// 批量向量化并插入
	batchSize := 10
	fileName := filepath.Base(finfo.FilePath)
	absPath, _ := filepath.Abs(finfo.FilePath)
	totalChunks := len(chunks)

	// 进度日志节流：每处理 25% 记一次，避免并发下刷屏
	lastLoggedPercent := 0

	for i := 0; i < totalChunks; i += batchSize {
		end := i + batchSize
		if end > totalChunks {
			end = totalChunks
		}

		batch := chunks[i:end]
		batchTexts := make([]string, len(batch))
		for j, c := range batch {
			batchTexts[j] = c
		}

		// 批量 embedding
		embeddings, err := m.getEmbClient().Embed(batchTexts)
		if err != nil {
			return fmt.Errorf("embedding 失败 (batch %d-%d): %w", i, end, err)
		}

		// 构建记录
		records := make([]model.VectorRecord, len(batch))
		for j := range batch {
			records[j] = model.VectorRecord{
				ID:      fmt.Sprintf("%s_chunk_%d", fileName, i+j),
				Vector:  embeddings[j],
				Content: batchTexts[j],
				Meta:    map[string]string{"source": absPath},
			}
		}

		// 插入向量存储
		if err := vs.Insert(records); err != nil {
			return fmt.Errorf("插入向量失败: %w", err)
		}

		// 更新进度
		percent := float64(end) / float64(totalChunks) * 100
		if percent > 99 {
			percent = 99
		}
		m.store.UpdateFileProgress(finfo.ID, percent,
			fmt.Sprintf("已处理 %d/%d 个文本块", end, totalChunks))

		// 每推进 25% 记一条日志
		if int(percent) >= lastLoggedPercent+25 {
			lastLoggedPercent = int(percent)
			slog.Info("kb_file_progress", "name", finfo.Name, "percent", percent, "chunks", fmt.Sprintf("%d/%d", end, totalChunks))
		}
	}

	m.store.UpdateFileProgress(finfo.ID, 100, fmt.Sprintf("处理完成，共 %d 个文本块", totalChunks))
	slog.Info("kb_process_file_done", "name", finfo.Name)
	return nil
}

// ============================================================
// 内部方法
// ============================================================

func (m *Manager) getOrCreateStore(vdbID int64) (vdb.VectorStore, error) {
	m.mu.RLock()
	vs, ok := m.stores[vdbID]
	m.mu.RUnlock()

	if ok {
		return vs, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// 双重检查
	if vs, ok = m.stores[vdbID]; ok {
		return vs, nil
	}

	// 确保 vdb 目录存在
	os.MkdirAll(VdbDir, 0755)

	vs, err := vdb.New(m.cfg, vdbID)
	if err != nil {
		return nil, err
	}

	m.stores[vdbID] = vs
	return vs, nil
}

func (m *Manager) deleteVectorsBySource(vdbID int64, source string) {
	m.mu.RLock()
	vs, ok := m.stores[vdbID]
	m.mu.RUnlock()

	if ok {
		vs.DeleteBySource(source)
	}
}

// ============================================================
// 文本切分
// ============================================================

// splitText 文本切分：按语义边界递归切分，优先在句子/段落边界断句，
// 仅在无更细边界时才对超长文本按固定步长硬切（保留 overlap）。
func splitText(text string, chunkSize, chunkOverlap int) []string {
	if chunkSize <= 0 {
		chunkSize = 300
	}
	// 防止 chunkOverlap >= chunkSize 导致切分步长 <= 0 死循环
	if chunkOverlap >= chunkSize {
		chunkOverlap = chunkSize / 3
	}
	if chunkOverlap < 0 {
		chunkOverlap = 0
	}

	// 归一化换行
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	// 分隔符层级：从粗到细，最后用字符级硬切
	separators := []string{
		"\n\n", // 段落
		"\n",   // 行
		"。",    // 中文句子
		"！",
		"？",
		"；",
		". ", // 英文句子
		"! ",
		"? ",
		"，", // 逗号/顿号
		",",
		"、",
		" ",  // 空格
		"\t", // 制表符
	}

	return splitRecursive(text, separators, chunkSize, chunkOverlap)
}

// splitRecursive 用当前分隔符切分；超过 chunkSize 的片段用下一级分隔符继续切分。
func splitRecursive(text string, separators []string, chunkSize, chunkOverlap int) []string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if runeLen(trimmed) <= chunkSize {
		return []string{trimmed}
	}

	// 无更细分隔符可用，硬切
	if len(separators) == 0 {
		return hardSplit(trimmed, chunkSize, chunkOverlap)
	}

	sep := separators[0]
	// 用 SplitAfter 而非 Split，保留分隔符（句号等）在片段末尾，
	// 否则切分会把句子结尾的标点丢掉，破坏语义完整性。
	splits := strings.SplitAfter(trimmed, sep)

	// 先按当前分隔符合并小片段，形成接近 chunkSize 的块
	var chunks []string
	var current strings.Builder
	flush := func() {
		if s := strings.TrimSpace(current.String()); s != "" {
			chunks = append(chunks, s)
		}
		current.Reset()
	}
	for _, s := range splits {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if current.Len() == 0 {
			current.WriteString(s)
		} else if runeLen(current.String())+runeLen(s) <= chunkSize {
			current.WriteString(s)
		} else {
			flush()
			current.WriteString(s)
		}
	}
	flush()

	// 对仍然超长的块，用下一级分隔符递归切分
	var result []string
	for _, c := range chunks {
		if runeLen(c) > chunkSize {
			result = append(result, splitRecursive(c, separators[1:], chunkSize, chunkOverlap)...)
		} else {
			result = append(result, c)
		}
	}
	return result
}

// hardSplit 对无语义边界的超长文本按固定步长硬切，相邻块保留 chunkOverlap 重叠。
func hardSplit(text string, chunkSize, chunkOverlap int) []string {
	runes := []rune(text)
	step := chunkSize - chunkOverlap
	if step <= 0 {
		step = chunkSize
	}

	var chunks []string
	for i := 0; i < len(runes); i += step {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[i:end]))
		if end == len(runes) {
			break
		}
	}
	return chunks
}

// runeLen 返回字符串的字符（rune）数，而非字节数。
func runeLen(s string) int {
	return len([]rune(s))
}
