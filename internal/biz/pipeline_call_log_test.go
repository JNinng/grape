package biz

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jninng/sqlc_gen_dynamic/dynq"
	"go.opentelemetry.io/otel/trace"

	"grape/pkg/redact"
)

// 管线调用日志用例单测：观察面纪律（脱敏截断、身份缺失放弃、旁路失败
// 不反噬、超时预算）与查询侧的身份/协议转发。仓储以替身记录收到的行与
// ctx，行为断言全部落在用例侧。
type pipelineCallFakeRepo struct {
	appended []*PipelineCallEntry
	appendFn func(ctx context.Context, e *PipelineCallEntry) error
	gotAuth  Identity
	gotQuery *dynq.Query
	listErr  error
}

func (r *pipelineCallFakeRepo) Append(ctx context.Context, e *PipelineCallEntry) error {
	if r.appendFn != nil {
		if err := r.appendFn(ctx, e); err != nil {
			return err
		}
	}
	r.appended = append(r.appended, e)
	return nil
}

func (r *pipelineCallFakeRepo) List(_ context.Context, auth Identity, q *dynq.Query) (*PipelineCallLogList, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	r.gotAuth = auth
	r.gotQuery = q
	return &PipelineCallLogList{Items: []*PipelineCallLog{}}, nil
}

func pipelineCallIdentityContext() context.Context {
	return WithIdentity(context.Background(), Identity{TenantID: "t-1", UserID: 9})
}

// pipelineCallEntryOf 是合法写入载体的样板：按用例逐字段覆盖。
func pipelineCallEntryOf() *PipelineCallEntry {
	return &PipelineCallEntry{
		Scenario:      PipelineCallScenarioEmbedDocument,
		ModelKey:      "bge-m1024",
		Endpoint:      "http://embed.example/v1/embeddings",
		InputSummary:  "chunk text",
		OutputSummary: "embedding vector of 1024 dimensions (vector not persisted)",
		InputTokens:   32,
		DurationMS:    18,
		Status:        PipelineCallStatusSuccess,
	}
}

func TestPipelineCallObserver_redacts_truncates_and_fills_context_facts(t *testing.T) {
	repo := &pipelineCallFakeRepo{}
	uc := NewPipelineCallLogUsecase(repo, newPipelineCallTestRegistry())

	entry := pipelineCallEntryOf()
	entry.InputSummary = strings.Repeat("grape", 1200) // 6000 rune，超 4096 上限
	// pipeline_call 类别的语义是 4096 rune 截断（对齐审计摘要口径）：限内
	// 文本按注册表输出原样保留（本测试断言截断上限与已登记放行路径）。
	entry.OutputSummary = "completion text within limit"
	entry.Error = ""
	// 链路事实与场景载体：trace 从 SpanContext 取，会话 ID 经载体注入。
	ctx := pipelineCallIdentityContext()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    [16]byte{0xdc, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		SpanID:     [8]byte{8, 8, 8, 8, 8, 8, 8, 8},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx = trace.ContextWithSpanContext(ctx, sc)
	ctx = WithSessionID(ctx, "sess-pipeline-call")
	uc.ObservePipelineCall(ctx, entry)

	if len(repo.appended) != 1 {
		t.Fatalf("appended = %d rows, want 1", len(repo.appended))
	}
	got := repo.appended[0]
	switch {
	case got.TraceID == "" || got.SessionID != "sess-pipeline-call":
		t.Fatalf("facts = (trace %q, session %q), want trace id and session filled from ctx", got.TraceID, got.SessionID)
	case utf8.RuneCountInString(got.InputSummary) > PipelineCallSummaryMaxRunes+len("...(truncated)"):
		t.Fatalf("input summary = %d runes, want truncated at %d", utf8.RuneCountInString(got.InputSummary), PipelineCallSummaryMaxRunes)
	case !strings.HasSuffix(got.InputSummary, "...(truncated)"):
		t.Fatalf("input summary = %q, want truncation marker", got.InputSummary)
	case got.OutputSummary != "completion text within limit":
		t.Fatalf("output summary = %q, want verbatim within limit (registered category)", got.OutputSummary)
	case got.Scenario != PipelineCallScenarioEmbedDocument || got.Status != PipelineCallStatusSuccess:
		t.Fatalf("row = (%s/%s), want embed_document/success", got.Scenario, got.Status)
	case got.InputTokens != 32 || got.DurationMS != 18 || got.DocumentID != 0:
		t.Fatalf("row fields = (tokens %d, duration %d, document %d), want passthrough and NULL document", got.InputTokens, got.DurationMS, got.DocumentID)
	}
}

func TestPipelineCallObserver_truncates_error_summary_to_512(t *testing.T) {
	repo := &pipelineCallFakeRepo{}
	uc := NewPipelineCallLogUsecase(repo, nil)

	entry := pipelineCallEntryOf()
	entry.Status = PipelineCallStatusError
	entry.Error = strings.Repeat("e", 900)
	uc.ObservePipelineCall(pipelineCallIdentityContext(), entry)

	got := repo.appended[0]
	if utf8.RuneCountInString(got.Error) > PipelineCallErrorMaxRunes+len("...(truncated)") {
		t.Fatalf("error = %d runes, want capped at %d", utf8.RuneCountInString(got.Error), PipelineCallErrorMaxRunes)
	}
	if !strings.HasSuffix(got.Error, "...(truncated)") {
		t.Fatalf("error = %q, want truncation marker", got.Error)
	}
}

func TestPipelineCallObserver_drops_rows_without_identity(t *testing.T) {
	repo := &pipelineCallFakeRepo{}
	uc := NewPipelineCallLogUsecase(repo, nil)

	uc.ObservePipelineCall(context.Background(), pipelineCallEntryOf())
	if len(repo.appended) != 0 {
		t.Fatalf("appended = %d rows, want 0 (fail-closed: no row without identity)", len(repo.appended))
	}
}

func TestPipelineCallObserver_drops_rows_with_unknown_scenario_or_status(t *testing.T) {
	repo := &pipelineCallFakeRepo{}
	uc := NewPipelineCallLogUsecase(repo, nil)
	ctx := pipelineCallIdentityContext()

	bad := pipelineCallEntryOf()
	bad.Scenario = "unknown_scene" // 词表外场景：放弃该行，不伪造
	uc.ObservePipelineCall(ctx, bad)
	if len(repo.appended) != 0 {
		t.Fatalf("unknown scenario appended, want drop")
	}

	badStatus := pipelineCallEntryOf()
	badStatus.Status = "timeout"
	uc.ObservePipelineCall(ctx, badStatus)
	if len(repo.appended) != 0 {
		t.Fatalf("unknown status appended, want drop")
	}

	uc.ObservePipelineCall(ctx, nil)
	if len(repo.appended) != 0 {
		t.Fatalf("nil entry appended, want no-op")
	}
}

func TestPipelineCallObserver_bypass_failure_does_not_propagate(t *testing.T) {
	repo := &pipelineCallFakeRepo{appendFn: func(context.Context, *PipelineCallEntry) error {
		return errors.New("pipeline call log storage down")
	}}
	uc := NewPipelineCallLogUsecase(repo, nil)

	// 存储故障不得向调用方传播（观察面无返回值），也不 panic。
	uc.ObservePipelineCall(pipelineCallIdentityContext(), pipelineCallEntryOf())
}

func TestPipelineCallObserver_write_runs_under_short_timeout_budget(t *testing.T) {
	// 仓储阻塞至写入 ctx 被取消：预算（测试注入 50ms）到点后放弃该行，
	// ObservePipelineCall 不得阻塞超过预算的量级。
	budget := 50 * time.Millisecond
	prev := pipelineCallWriteTimeout
	pipelineCallWriteTimeout = budget
	t.Cleanup(func() { pipelineCallWriteTimeout = prev })

	blocked := make(chan struct{})
	repo := &pipelineCallFakeRepo{appendFn: func(ctx context.Context, _ *PipelineCallEntry) error {
		close(blocked)
		<-ctx.Done()
		return ctx.Err()
	}}
	uc := NewPipelineCallLogUsecase(repo, nil)

	done := make(chan struct{})
	go func() {
		uc.ObservePipelineCall(pipelineCallIdentityContext(), pipelineCallEntryOf())
		close(done)
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatalf("repo append never started")
	}
	select {
	case <-done:
	case <-time.After(10 * budget):
		t.Fatalf("observer blocked %v, want release around the %v budget", 10*budget, budget)
	}
}

func TestPipelineCallObserver_write_survives_parent_context_cancellation(t *testing.T) {
	// WithoutCancel 语义：写入 ctx 脱离请求生命周期——存储悬挂期间父 ctx
	//（请求侧）取消，已起飞的留痕写入仍按自身预算完成落行，不随请求取消
	// 丢弃证据。预算注入 50ms 控制测试时长（同形于超时预算用例）。
	budget := 50 * time.Millisecond
	prev := pipelineCallWriteTimeout
	pipelineCallWriteTimeout = budget
	t.Cleanup(func() { pipelineCallWriteTimeout = prev })

	parent, cancel := context.WithCancel(pipelineCallIdentityContext())
	started := make(chan struct{})
	parentCancelled := make(chan struct{})
	repo := &pipelineCallFakeRepo{appendFn: func(ctx context.Context, _ *PipelineCallEntry) error {
		close(started)
		<-parentCancelled
		// 写入 ctx 若被父取消连带取消，此处返回错误 → 行放弃 → 落行断言失败。
		return ctx.Err()
	}}
	uc := NewPipelineCallLogUsecase(repo, nil)

	done := make(chan struct{})
	go func() {
		uc.ObservePipelineCall(parent, pipelineCallEntryOf())
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("repo append never started")
	}
	cancel() // 请求生命周期终止
	close(parentCancelled)
	select {
	case <-done:
	case <-time.After(10 * budget):
		t.Fatalf("write did not complete within %v of parent cancellation", 10*budget)
	}
	if len(repo.appended) != 1 {
		t.Fatalf("appended = %d rows, want 1 (row lands despite parent cancellation)", len(repo.appended))
	}
}

func TestPipelineCallObserver_recovers_from_repo_panic(t *testing.T) {
	repo := &pipelineCallFakeRepo{appendFn: func(context.Context, *PipelineCallEntry) error {
		panic("pipeline call log storage exploded")
	}}
	uc := NewPipelineCallLogUsecase(repo, nil)

	// panic 只记日志，不得向上传播反噬调用方。
	uc.ObservePipelineCall(pipelineCallIdentityContext(), pipelineCallEntryOf())
}

func TestPipelineCallUsecase_list_forwards_identity_and_query(t *testing.T) {
	repo := &pipelineCallFakeRepo{}
	uc := NewPipelineCallLogUsecase(repo, nil)
	auth := Identity{TenantID: "t-1", UserID: 9}
	q := &dynq.Query{Fields: []string{"id", "scenario"}}

	if _, err := uc.List(context.Background(), auth, q); err != nil {
		t.Fatalf("list: %v", err)
	}
	if repo.gotAuth != auth || repo.gotQuery != q {
		t.Fatalf("repo got (auth %+v, query %+v), want identity and query forwarded as-is", repo.gotAuth, repo.gotQuery)
	}
}

func TestValidPipelineCallScenario_vocabulary(t *testing.T) {
	for _, ok := range []string{
		PipelineCallScenarioIngestSummary, PipelineCallScenarioIngestPrefix,
		PipelineCallScenarioEmbedDocument, PipelineCallScenarioEmbedQuery,
		PipelineCallScenarioParseDocument, PipelineCallScenarioRerank,
	} {
		if !ValidPipelineCallScenario(ok) {
			t.Fatalf("scenario %q = false, want in vocabulary", ok)
		}
	}
	if ValidPipelineCallScenario("") || ValidPipelineCallScenario("unknown_scene") {
		t.Fatalf("empty/unknown scenario accepted, want rejected")
	}
}

// newPipelineCallTestRegistry 构造标准注册表（与生产 wire 装配同一默认值）。
func newPipelineCallTestRegistry() *redact.Registry {
	return NewRedactRegistry()
}
