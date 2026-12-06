package vdb

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"

	"kb-chat-flow/internal/model"
	"kb-chat-flow/internal/sparse"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	qdrant "github.com/qdrant/go-client/qdrant"
)

const (
	qdrantCollectionPrefix = "kb_"
	// named vector 名称：dense 语义向量 + sparse 关键词向量
	denseVectorName  = "dense"
	sparseVectorName = "sparse"
)

// QdrantStore Qdrant 向量存储（支持 dense + sparse 混合检索）
type QdrantStore struct {
	ctx               context.Context
	conn              *grpc.ClientConn
	pointsClient      qdrant.PointsClient
	collectionsClient qdrant.CollectionsClient
	collectionName    string
	vdbID             int64

	tokenizer *sparse.Tokenizer // 中文分词，用于生成 sparse 向量；nil 表示降级为纯 dense
}

// NewQdrantStore 创建 Qdrant 向量存储连接
func NewQdrantStore(host string, port int, apiKey string, useTLS bool, vdbID int64) (*QdrantStore, error) {
	ctx := context.Background()
	addr := fmt.Sprintf("%s:%d", host, port)

	var opts []grpc.DialOption
	if useTLS {
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(nil, "")))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	// 如果有 API Key，添加拦截器
	if apiKey != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			md := metadata.Pairs("api-key", apiKey)
			ctx = metadata.NewOutgoingContext(ctx, md)
			return invoker(ctx, method, req, reply, cc, opts...)
		}))
	}

	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("连接 Qdrant 失败: %w", err)
	}

	collectionName := fmt.Sprintf("%s%d", qdrantCollectionPrefix, vdbID)

	// 初始化中文分词器（用于 sparse 向量）。失败则降级为纯 dense，不阻断创建。
	tokenizer, err := sparse.NewTokenizer()
	if err != nil {
		slog.Warn("vdb_qdrant_tokenizer_init_failed_fallback_dense", "error", err)
		tokenizer = nil
	}

	return &QdrantStore{
		ctx:               ctx,
		conn:              conn,
		pointsClient:      qdrant.NewPointsClient(conn),
		collectionsClient: qdrant.NewCollectionsClient(conn),
		collectionName:    collectionName,
		vdbID:             vdbID,
		tokenizer:         tokenizer,
	}, nil
}

// EnsureCollection 确保 collection 存在，不存在则创建（dense + sparse named vectors）
func (s *QdrantStore) EnsureCollection(dimension int) error {
	// 检查 collection 是否存在
	info, err := s.collectionsClient.Get(s.ctx, &qdrant.GetCollectionInfoRequest{
		CollectionName: s.collectionName,
	})
	if err == nil {
		// 已存在：检测是否为旧版纯 dense schema（无 sparse），是则提示重建
		if info.GetResult() != nil && info.GetResult().GetConfig() != nil {
			params := info.GetResult().GetConfig().GetParams()
			if params == nil || params.GetSparseVectorsConfig() == nil {
				return fmt.Errorf(
					"Qdrant collection %s 为旧版纯向量 schema（无 sparse 字段），不支持混合检索。"+
						"请删除该 collection 后重新创建（数据会重新入库）", s.collectionName,
				)
			}
		}
		slog.Info("vdb_qdrant_collection_exists_hybrid", "name", s.collectionName)
		return nil
	}

	// 创建 collection：dense（HNSW 余弦）+ sparse（倒排索引）
	_, err = s.collectionsClient.Create(s.ctx, &qdrant.CreateCollection{
		CollectionName: s.collectionName,
		VectorsConfig: &qdrant.VectorsConfig{
			Config: &qdrant.VectorsConfig_ParamsMap{
				ParamsMap: &qdrant.VectorParamsMap{
					Map: map[string]*qdrant.VectorParams{
						denseVectorName: {
							Size:     uint64(dimension),
							Distance: qdrant.Distance_Cosine,
						},
					},
				},
			},
		},
		SparseVectorsConfig: &qdrant.SparseVectorConfig{
			Map: map[string]*qdrant.SparseVectorParams{
				sparseVectorName: {
					Index: &qdrant.SparseIndexConfig{
						// 默认：<1000 向量全量扫描，超过则用倒排索引
						FullScanThreshold: uint64Ptr(1000),
					},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("创建 Qdrant collection 失败: %w", err)
	}

	slog.Info("vdb_qdrant_collection_created_hybrid", "name", s.collectionName, "dim", dimension)
	return nil
}

// Insert 批量插入向量
func (s *QdrantStore) Insert(records []model.VectorRecord) error {
	if len(records) == 0 {
		return nil
	}

	points := make([]*qdrant.PointStruct, len(records))
	for i, r := range records {
		// r.ID 是全局唯一的 chunk ID（如 "<文件名>_chunk_<n>"）。
		// 之前用 uint64(i+1) 作为 pointID，而 i 是批次内索引，导致每批 10 条
		// 都复用 1..10，Upsert 语义下同 ID 互相覆盖，最终 collection 只剩最后一批。
		// Qdrant 的 UUID point ID 要求合法 UUID，r.ID 是任意字符串，不能直接用，
		// 因此用 FNV-1a 64 位哈希确定性映射为数值 point ID；r.ID 原样保留在 doc_id payload 中。
		pointID := qdrant.NewIDNum(hashPointID(r.ID))

		source := ""
		if r.Meta != nil {
			source = r.Meta["source"]
		}

		points[i] = &qdrant.PointStruct{
			Id: pointID,
			Vectors: qdrant.NewVectorsMap(map[string]*qdrant.Vector{
				denseVectorName:  qdrant.NewVectorDense(float64ToFloat32(r.Vector)),
				sparseVectorName: s.sparseVectorFor(r.Content),
			}),
			Payload: map[string]*qdrant.Value{
				"doc_id":  qdrant.NewValueString(r.ID),
				"content": qdrant.NewValueString(r.Content),
				"source":  qdrant.NewValueString(source),
			},
		}
	}

	_, err := s.pointsClient.Upsert(s.ctx, &qdrant.UpsertPoints{
		CollectionName: s.collectionName,
		Points:         points,
	})
	if err != nil {
		return fmt.Errorf("Qdrant 插入向量失败: %w", err)
	}

	return nil
}

// Search 向量检索（纯 dense，作为降级路径）
func (s *QdrantStore) Search(queryVector []float64, topK int, scoreThreshold float64) ([]model.SearchResult, error) {
	if topK <= 0 {
		topK = 3
	}

	limit := uint64(topK)
	threshold := float32(scoreThreshold)

	resp, err := s.pointsClient.Search(s.ctx, &qdrant.SearchPoints{
		CollectionName: s.collectionName,
		Vector:         float64ToFloat32(queryVector),
		Limit:          limit,
		WithPayload: &qdrant.WithPayloadSelector{
			SelectorOptions: &qdrant.WithPayloadSelector_Enable{Enable: true},
		},
		ScoreThreshold: &threshold,
	})
	if err != nil {
		return nil, fmt.Errorf("Qdrant 检索失败: %w", err)
	}

	var results []model.SearchResult
	for _, scoredPoint := range resp.Result {
		payload := scoredPoint.Payload

		docID := getPayloadString(payload, "doc_id")
		content := getPayloadString(payload, "content")
		source := getPayloadString(payload, "source")

		results = append(results, model.SearchResult{
			ID:      docID,
			Content: content,
			Meta:    map[string]string{"source": source},
			Score:   float64(scoredPoint.Score),
		})
	}

	return results, nil
}

// SearchHybrid 混合检索：dense + sparse，RRF 融合。
// 若分词器不可用（tokenizer==nil），降级为纯 dense。
func (s *QdrantStore) SearchHybrid(query string, queryVector []float64, topK int, scoreThreshold float64) ([]model.SearchResult, error) {
	if topK <= 0 {
		topK = 3
	}

	// 无分词器：降级纯 dense
	if s.tokenizer == nil {
		return s.Search(queryVector, topK, scoreThreshold)
	}

	sv := s.tokenizer.Encode(query)
	if len(sv.Indices) == 0 {
		// 查询无有效词（纯标点等），降级纯 dense
		return s.Search(queryVector, topK, scoreThreshold)
	}

	limit := uint64(topK)

	resp, err := s.pointsClient.Query(s.ctx, &qdrant.QueryPoints{
		CollectionName: s.collectionName,
		Prefetch: []*qdrant.PrefetchQuery{
			{
				Query: qdrant.NewQueryNearest(qdrant.NewVectorInputDense(float64ToFloat32(queryVector))),
				Using: strPtr(denseVectorName),
				Limit: &limit,
			},
			{
				Query: qdrant.NewQuerySparse(sv.Indices, sv.Values),
				Using: strPtr(sparseVectorName),
				Limit: &limit,
			},
		},
		Query: qdrant.NewQueryFusion(qdrant.Fusion_RRF),
		Limit: &limit,
		WithPayload: &qdrant.WithPayloadSelector{
			SelectorOptions: &qdrant.WithPayloadSelector_Enable{Enable: true},
		},
	})
	if err != nil {
		slog.Warn("vdb_qdrant_hybrid_search_failed_fallback_dense", "error", err)
		return s.Search(queryVector, topK, scoreThreshold)
	}

	var results []model.SearchResult
	for _, scoredPoint := range resp.Result {
		payload := scoredPoint.Payload

		docID := getPayloadString(payload, "doc_id")
		content := getPayloadString(payload, "content")
		source := getPayloadString(payload, "source")

		results = append(results, model.SearchResult{
			ID:      docID,
			Content: content,
			Meta:    map[string]string{"source": source},
			Score:   float64(scoredPoint.Score),
		})
	}

	return results, nil
}

// sparseVectorFor 为 chunk 文本生成 sparse 向量；分词器不可用时返回零值（Qdrant 接受空 sparse）。
func (s *QdrantStore) sparseVectorFor(content string) *qdrant.Vector {
	if s.tokenizer == nil {
		return qdrant.NewVectorSparse(nil, nil)
	}
	sv := s.tokenizer.Encode(content)
	return qdrant.NewVectorSparse(sv.Indices, sv.Values)
}

// DeleteByIDs 根据 ID 列表删除（通过 payload doc_id 匹配）
func (s *QdrantStore) DeleteByIDs(ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	matchConditions := make([]*qdrant.Condition, len(ids))
	for i, id := range ids {
		matchConditions[i] = newMatchCondition("doc_id", id)
	}

	_, err := s.pointsClient.Delete(s.ctx, &qdrant.DeletePoints{
		CollectionName: s.collectionName,
		Points: qdrant.NewPointsSelectorFilter(&qdrant.Filter{
			Should: matchConditions,
		}),
	})
	if err != nil {
		return fmt.Errorf("Qdrant 删除向量失败: %w", err)
	}

	return nil
}

// DeleteBySource 根据 source 字段删除
func (s *QdrantStore) DeleteBySource(source string) error {
	_, err := s.pointsClient.Delete(s.ctx, &qdrant.DeletePoints{
		CollectionName: s.collectionName,
		Points: qdrant.NewPointsSelectorFilter(&qdrant.Filter{
			Must: []*qdrant.Condition{
				newMatchCondition("source", source),
			},
		}),
	})
	if err != nil {
		return fmt.Errorf("Qdrant 按 source 删除失败: %w", err)
	}

	return nil
}

// ListBySource 根据 source 列出所有 chunks（Qdrant 暂不支持，待后续实现）
func (s *QdrantStore) ListBySource(source string) ([]model.SearchResult, error) {
	return nil, nil
}

// Purge 清空当前 store 的所有数据
func (s *QdrantStore) Purge() error {
	_, err := s.collectionsClient.Delete(s.ctx, &qdrant.DeleteCollection{
		CollectionName: s.collectionName,
	})
	if err != nil {
		slog.Warn("vdb_qdrant_delete_collection_failed", "name", s.collectionName, "error", err)
	}
	return nil
}

// Close 关闭连接
func (s *QdrantStore) Close() error {
	return s.conn.Close()
}

// ============================================================
// 辅助函数
// ============================================================

// newMatchCondition 构建一个 Field 匹配条件（keyword match on payload）
func newMatchCondition(field, value string) *qdrant.Condition {
	return &qdrant.Condition{
		ConditionOneOf: &qdrant.Condition_Field{
			Field: &qdrant.FieldCondition{
				Key: field,
				Match: &qdrant.Match{
					MatchValue: &qdrant.Match_Keyword{Keyword: value},
				},
			},
		},
	}
}

func float64ToFloat32(f []float64) []float32 {
	v := make([]float32, len(f))
	for i, val := range f {
		v[i] = float32(val)
	}
	return v
}

// hashPointID 将任意字符串 chunk ID 确定性映射为 64 位数值 point ID。
// 用 FNV-1a：分布均匀、无碰撞放大风险（单个知识库内 chunk 数量远小于 2^64）。
func hashPointID(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func getPayloadString(payload map[string]*qdrant.Value, key string) string {
	if v, ok := payload[key]; ok {
		if sv := v.GetStringValue(); sv != "" {
			return sv
		}
	}
	return ""
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

func strPtr(v string) *string {
	return &v
}
