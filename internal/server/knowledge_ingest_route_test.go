package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"grape/internal/biz"
	"grape/internal/conf"
	entrymw "grape/internal/middleware"
	"grape/internal/ops"
	"grape/internal/service"

	kratoshttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/types/known/durationpb"
)

// 知识条目摄取的异步化回归：条目新建不再同步调用嵌入端点（摄取已移交
// 事件消费侧），嵌入端点再慢也不占用请求预算——完整 HTTP 链（真实路由
// 超时 + 认证）内创建立即返回同步中状态，向量存储零写入。

const (
	ingestRouteRequestTimeout = 40 * time.Millisecond
	ingestRouteEmbedLatency   = 3 * ingestRouteRequestTimeout
)

// ingestRouteSlowEmbedder 模拟冷启动的嵌入端点：每次调用耗时固定，且像真实
// HTTP 调用一样在 ctx 截止时提前失败。
type ingestRouteSlowEmbedder struct{}

func (ingestRouteSlowEmbedder) Embed(ctx context.Context, _ string, _ string) ([]float32, error) {
	select {
	case <-time.After(ingestRouteEmbedLatency):
		return []float32{1, 0}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (ingestRouteSlowEmbedder) Dimension(string) (int, error) { return 2, nil }

type ingestRouteResolver struct{}

func (ingestRouteResolver) ResolveDefaultEmbedder(context.Context) (string, int, error) {
	return "space@v1", 2, nil
}

func (ingestRouteResolver) ResolveEmbeddingSpace(context.Context, string) (biz.EmbeddingSpace, error) {
	return biz.EmbeddingSpace{Key: "space@v1", Dimension: 2}, nil
}

// ingestRouteStore 只承接摄取写路径（差量对账：新增/刷新/退役）。
type ingestRouteStore struct {
	biz.VectorStore
	added int
}

func (s *ingestRouteStore) DeleteByFilter(context.Context, *biz.VectorFilter) (int64, error) {
	return 0, nil
}

// GetMetadata 返回空集合：首次摄取没有现存切片，差量对账只走 Add 分支。
func (s *ingestRouteStore) GetMetadata(context.Context, *biz.VectorFilter) (map[string]map[string]any, error) {
	return map[string]map[string]any{}, nil
}

func (s *ingestRouteStore) Add(context.Context, *biz.VectorDocument) error {
	s.added++
	return nil
}

// ingestRouteRepo 承接新建条目的目录读写。
type ingestRouteRepo struct {
	biz.KnowledgeRepo
}

func (ingestRouteRepo) GetLibrary(context.Context, biz.Identity, int64) (*biz.KnowledgeLibrary, error) {
	delimiter := "\n\n"
	return &biz.KnowledgeLibrary{ID: 1, Status: biz.KnowledgeStatusEnabled, ChunkSize: 800, ChunkOverlap: 100, ChunkDelimiter: &delimiter}, nil
}

func (ingestRouteRepo) CreateDocument(_ context.Context, _ biz.Identity, d *biz.KnowledgeDocument) (*biz.KnowledgeDocument, error) {
	d.ID = 2
	// 复合事务的目录行回填事实（真实仓储在事件登记后置同步中）。
	d.IndexState = biz.DocumentIndexSyncing
	return d, nil
}

func (ingestRouteRepo) MarkDocumentIndexed(_ context.Context, _ biz.Identity, id int64, _ string, _ string) (*biz.KnowledgeDocument, error) {
	content := "refund policy"
	return &biz.KnowledgeDocument{ID: id, LibraryID: 1, Kind: "text", Title: "refund", Content: &content, Status: biz.KnowledgeStatusEnabled}, nil
}

// newIngestRouteTestServer 装配含知识库路由的 HTTP 服务器：真实 trace / auth /
// 路由级超时中间件链，request_timeout 取小值、embedding_request_timeout 由
// 用例给定（0 表示未配置）。
func newIngestRouteTestServer(t *testing.T, embeddingTimeout time.Duration, store biz.VectorStore) *kratoshttp.Server {
	t.Helper()
	confServer := &conf.Server{Http: &conf.Server_HTTP{RequestTimeout: durationpb.New(ingestRouteRequestTimeout)}}
	if embeddingTimeout > 0 {
		confServer.Http.EmbeddingRequestTimeout = durationpb.New(embeddingTimeout)
	}
	traceMiddleware, err := entrymw.NewTraceMiddleware(confServer)
	if err != nil {
		t.Fatalf("build trace middleware: %v", err)
	}
	ingest, err := biz.NewDocumentUsecase(store, ingestRouteSlowEmbedder{}, ingestRouteResolver{}, nil)
	if err != nil {
		t.Fatalf("build ingest usecase: %v", err)
	}
	knowledge := service.NewKnowledgeService(biz.NewKnowledgeUsecase(ingestRouteRepo{}, nil, store, ingest, nil, nil, nil), nil)
	srv, err := NewHTTPServer(
		confServer,
		nil,
		traceMiddleware,
		NewRouteTimeoutMiddleware(confServer, nil),
		entrymw.NewAuthMiddleware(biz.NewSessionUsecase(&agentFakeSessionRepo{})), nil,
		permStubMiddleware(),
		ops.NewMetricsHandler(nil, nil),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, // AgentPipelineCallService（本文件用例不触达，传 nil）,
		knowledge,
		nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("build http server: %v", err)
	}
	return srv
}

const ingestRouteCreateBody = `{"document":{"libraryId":"1","kind":"text","title":"refund","content":"refund policy"}}`

func TestCreateDocumentRoute_returns_syncing_state_without_synchronous_ingest(t *testing.T) {
	store := &ingestRouteStore{}
	srv := newIngestRouteTestServer(t, time.Minute, store)

	rec := agentDo(t, srv, http.MethodPost, "/v1/knowledge/documents/create", "any-token", ingestRouteCreateBody)
	if rec.Code != http.StatusOK || store.added != 0 {
		t.Fatalf("status = %d, chunks added = %d; want 200 with no synchronous ingest\n%s", rec.Code, store.added, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"indexState":1`) {
		t.Fatalf("body missing syncing index state:\n%s", body)
	}
}
