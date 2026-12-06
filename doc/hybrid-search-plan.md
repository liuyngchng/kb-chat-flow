# Milvus / Qdrant 混合检索（Hybrid Search）改造方案

> 目标：在 kb-chat-flow 的 Milvus / Qdrant 后端上启用「dense 向量 + sparse 关键词（BM25）混合检索」。
> 现状：三个后端（local / milvus / qdrant）当前都只做 **dense 向量检索**，没有混合检索。

---

## 1. 结论摘要

| 结论 | 说明 |
|------|------|
| **技术可行** | Milvus 与 Qdrant 的产品层都原生支持 hybrid，两个 Go SDK 也都具备所需 API。 |
| **Qdrant 路径最顺** | 当前 SDK v1.17 已内置 `Query` API + sparse vector + 融合，改造量小。 |
| **Milvus 路径需升级 SDK** | 当前 SDK v2.4.2 **没有 BM25 Function**；BM25 自动生成 sparse 是 Milvus 2.5 引入，需要升级 SDK（当前 Go proxy 列表里最新稳定仍停在 v2.4.2，需另行确认 v2.5+ 可用性）。 |
| **核心代价在「中文分词」** | Milvus 的 BM25 依赖内置分词器（中文支持弱），Qdrant 需要自带 sparse 向量（要么用它的 BM25 分词、要么外部模型生成）。中文场景需要一个可靠的 tokenizer。 |
| **必有「重建 collection」操作** | 现有 collection 是纯 dense，要加 sparse 字段必须重建（数据重灌）。 |

---

## 2. 混合检索的本质（统一理解）

混合检索 = dense（语义向量）+ sparse（关键词 BM25），用融合算法排序：

| 后端 | dense | sparse 来源 | 融合方式 |
|------|-------|------------|---------|
| **Qdrant** | 现有 HNSW dense 向量 | ① Qdrant 内置 BM25 分词（`SparseVector`）② 外部 sparse embedding 模型 | `Query` API + RRF 或 DBSF |
| **Milvus** | 现有 HNSW dense 向量 | ① Milvus 2.5 的 BM25 Function ② 外部 sparse embedding 模型 | `HybridSearch` + WeightedRanker / RRFRanker |

> RRF（Reciprocal Rank Fusion）：不看分数绝对值，只看「各列结果里的排名」融合，公式 `Σ 1/(k+rank)`，k=60。适合 dense/sparse 分数分布不一致时。
> WeightedRanker：按权重线性加权，需 dense/sparse 分数归一化到同尺度。

---

## 3. Qdrant 改造方案（推荐先做）

### 3.1 SDK 能力（已确认）

`qdrant/go-client v1.17.0` 已具备：
- `NewVectorSparse(indices, values)` / `NewQuerySparse(...)` — sparse 向量
- `Query(ctx, &QueryPoints{...})` — 混合查询入口
- `NamedVectors` — 一个 collection 里同时挂 dense + sparse

### 3.2 schema 改造（每个知识库一个 collection）

当前（纯 dense）：
```go
// qdrant.go EnsureCollection
VectorsConfig: { Size: dim, Distance: Cosine }
```

改为 **named vectors**：dense（`dense`，dim 维）+ sparse（`sparse`，无需预定义维度）：

```
collection: kb_<vdbID>
  vectors:
    dense:   { size: dim, distance: Cosine }
    sparse:  { }  // sparse 向量，索引 SPARSE
```

### 3.3 入库改造

每个 chunk 除 dense 向量外，额外计算 sparse 向量并写入：

```go
PointStruct{
  Id: ...,
  Vectors: NewNamedVectors(map[string]*Vector{
    "dense":  NewVectorDense(denseVec),
    "sparse": NewVectorSparse(indices, values), // ← 新增
  }),
  Payload: {...},
}
```

sparse 向量生成有两种选择：
- **方案 3.3a（内置，推荐先试）**：用 Qdrant 的 BM25 分词，需要把原始文本存进 payload，Qdrant 用它的分词器生成 sparse。**中文分词能力取决于 Qdrant 版本与配置。**
- **方案 3.3b（外部模型）**：用稀疏 embedding 模型（如 `splade`、`bge-m3` 的 sparse 输出）生成，更可控，但多一路外部调用。

### 3.4 检索改造

把 `SearchPoints` 换成 `Query`：

```go
resp, err := pointsClient.Query(ctx, &QueryPoints{
  CollectionName: coll,
  Prefetch: [
    { Query: NewQueryNearest(denseVec),  Using: "dense",  Limit: retrieveN },
    { Query: NewQuerySparse(indices, values), Using: "sparse", Limit: retrieveN },
  ],
  Query: NewQueryFusion(RRF), // 或 DBSF
  Limit: topK,
  WithPayload: true,
})
```

### 3.5 改动清单

| 文件 | 改动 |
|------|------|
| `internal/vdb/qdrant.go` | EnsureCollection 改 named vectors；Insert 写 sparse；Search 换 Query；新增 sparse 向量生成 |
| `internal/model/types.go` | VectorRecord 增加可选 sparse 字段 |
| `internal/kb/manager.go` | 切分后为 chunk 生成 sparse（调 tokenizer 或存原文） |
| `internal/embedding/` 或新增 `internal/sparse/` | sparse 向量生成逻辑（BM25 分词或外部模型） |
| 中文分词依赖 | 引入 Go tokenizer（见 §5） |

---

## 4. Milvus 改造方案

### 4.1 SDK 能力（已确认，有关键缺口）

- SDK v2.4.2 已有：`HybridSearch`、`NewRRFReranker`、`NewWeightedReranker`、`SparseEmbedding`（`NewSliceSparseEmbedding`）。
- **SDK v2.4.2 没有 BM25 Function**（自动从 content 生成 sparse 的能力，Milvus 2.5 才引入）。

### 4.2 两条路线

**路线 A：升级 SDK 到 v2.5+，用 Milvus 内置 BM25 Function**

- 优点：入库时不用自己算 sparse，Milvus 自动从 content 生成。
- 代价：
  1. 需要 Milvus 服务端 ≥ 2.5；
  2. SDK 需升级（当前 go proxy 列表里最新稳定是 v2.4.2，v2.5+ 要确认是否已发布或需 `@master`）；
  3. **中文分词依赖 Milvus 内置分词器**，中文效果可能不理想。

**路线 B：不升级 SDK，用外部 sparse 向量 + 手动 hybrid**

- 保持 SDK v2.4.2，用 `HybridSearch` + `NewSliceSparseEmbedding`。
- 入库时自己算 sparse（外部 sparse 模型或本地 BM25），以 sparse 向量字段写入。
- 优点：不升级 SDK、不依赖 Milvus 版本、中文可控。
- 代价：要自己维护 sparse 生成。

> 推荐 **路线 B**：不动 SDK、不赌 Milvus 版本、中文可控，且和 Qdrant 的 sparse 生成逻辑能复用。

### 4.3 schema / 入库 / 检索改造

- schema 加一个 `FieldTypeSparseVector` 字段（`sparse_vec`）。
- 索引：`SPARSE_INVERTED_INDEX`（BM25 或 IP 度量）。
- 入库：`NewColumnSparseVectors`。
- 检索：`HybridSearch`，`reqs=[dense AnnSearchRequest, sparse AnnSearchRequest]`，`ranker=NewRRFReranker()`。

---

## 5. 中文分词的落地（核心难点）

混合检索里 sparse 向量需要把中文文本切成词。三个选择：

| 方案 | 依赖 | 纯 Go 无 cgo | 中文质量 | 建议 |
|------|------|------------|---------|------|
| **A. `github.com/go-ego/gse`** | 内置词典 + 可加载 jieba 词典 | ✅ 纯 Go | 中上，词典驱动 | **推荐**（可复用 llm-agent 的 jieba 词典） |
| **B. `github.com/yanyiwu/gojieba`** | jieba 的 cgo 绑定 | ❌ cgo | 最好（与 llm-agent 一致） | 若接受 cgo 用这个 |
| **C. Milvus/Qdrant 内置分词** | 服务端内置 | — | 中文弱 | 仅英文场景可接受 |

> 若追求与 llm-agent（Python jieba）一致的 tokenizer 效果，选 B（gojieba），代价是引入 cgo；若坚持纯 Go 无 cgo，选 A（gse），词典一致性能接近。

---

## 6. 改造工作量与风险

| 项 | 工作量 | 风险 |
|----|--------|------|
| Qdrant hybrid（内置分词） | 中 | 中文分词效果需验证 |
| Qdrant hybrid（外部 sparse） | 中高 | 多一路模型调用 |
| Milvus 路线 B（外部 sparse） | 中高 | 与 Qdrant 复用 sparse 逻辑 |
| Milvus 路线 A（升级 SDK + BM25 Function） | 高 | SDK/服务端版本匹配、中文弱 |
| **重建 collection** | 低（一次性脚本） | 停机或双写迁移 |
| 中文分词依赖 | 中 | 词典体积、启动加载 |

---

## 7. 建议的实施顺序

1. **先做 Qdrant（方案 3.3a 内置分词）**：改动最小、能快速验证 hybrid 对召回的实际提升。
2. **中文分词选型**：先试 Qdrant 内置，效果不达标再换 gse/gojieba。
3. **sparse 生成抽象**：把「文本 → sparse 向量」抽成接口，Qdrant/Milvus 共用。
4. **Milvus 路线 B**：用外部 sparse + 现有 `HybridSearch`，避免 SDK 升级。
5. **迁移脚本**：老 collection 重建，重灌数据（dense 已有，sparse 重新生成）。

---

## 8. 需要你拍板的两个决策

1. **中文分词库**：纯 Go `gse`（无 cgo，推荐）还是 `gojieba`（cgo，效果最好）？
2. **sparse 来源**：Qdrant/Milvus 内置分词（简单但中文弱），还是外部 sparse embedding 模型（可控但要接模型）？

> 我的建议：**纯 Go `gse` 分词 + Qdrant 先上**，验证 hybrid 收益后再决定 Milvus 是否跟进、是否换外部模型。这样第一版改动最小、不引入 cgo、不赌服务端版本。

---

## 9. 附录：关键事实核查记录

| 项 | 结果 |
|----|------|
| Qdrant SDK v1.17 | ✅ 支持 `Query` hybrid、`NewVectorSparse`、`NamedVectors`、RRF/DBSF |
| Milvus SDK v2.4.2 | ✅ 支持 `HybridSearch`、`RRFReranker`、`SparseEmbedding` |
| Milvus SDK v2.4.2 BM25 Function | ❌ 无（需 v2.5+） |
| go proxy 上 milvus SDK 最新稳定 | v2.4.2（v2.5+ 未在列表，需另行确认） |
| gse（纯 Go 分词） | ✅ v1.3.3 可用 |
| gojieba（jieba cgo） | ✅ v1.4.7 可用 |
| 当前代码三个后端 | 均纯 dense，无 hybrid |
