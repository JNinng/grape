package service

import (
	"context"
	"errors"
	"testing"
	"time"

	agentv1 "grape/api/agent/v1"
	queryv1 "grape/api/query/v1"
	"grape/internal/biz"

	"github.com/jninng/sqlc_gen_dynamic/dynq"
)

// fakePipelineCallLogRepo 捕获用例转发的查询，供断言身份与查询协议透传。
type fakePipelineCallLogRepo struct {
	biz.PipelineCallLogRepo

	gotAuth  biz.Identity
	gotQuery *dynq.Query
	list     *biz.PipelineCallLogList
	listErr  error
}

func (f *fakePipelineCallLogRepo) List(_ context.Context, auth biz.Identity, q *dynq.Query) (*biz.PipelineCallLogList, error) {
	f.gotAuth = auth
	f.gotQuery = q
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.list, nil
}

// pipelineCallLogRowOf 是落库已脱敏形态的样板行：按用例逐字段覆盖。
func pipelineCallLogRowOf() *biz.PipelineCallLog {
	return &biz.PipelineCallLog{
		ID:            9,
		UserID:        7,
		TraceID:       "0123456789abcdef0123456789abcdef",
		Scenario:      biz.PipelineCallScenarioIngestSummary,
		ModelKey:      "glm-4",
		Endpoint:      "http://llm.example/v1/chat/completions",
		DocumentID:    42,
		InputSummary:  "summarize prompt",
		OutputSummary: "document summary",
		InputTokens:   128,
		OutputTokens:  64,
		DurationMS:    350,
		Status:        biz.PipelineCallStatusSuccess,
		CreatedBy:     7,
		CreatedAt:     time.Unix(1700000000, 0).UTC(),
	}
}

func TestAgentPipelineCallListReturnsEnvelopeAndDTO(t *testing.T) {
	total := int64(1)
	repo := &fakePipelineCallLogRepo{list: &biz.PipelineCallLogList{
		Items: []*biz.PipelineCallLog{pipelineCallLogRowOf()},
		Total: &total, HasMore: false, NextCursor: "",
	}}
	svc := NewAgentPipelineCallService(biz.NewPipelineCallLogUsecase(repo, nil))
	auth := biz.Identity{TenantID: "t-1", UserID: 7}
	page := int32(2)

	out, err := svc.ListPipelineCalls(biz.WithIdentity(context.Background(), auth), &agentv1.ListPipelineCallsRequest{
		Query: &queryv1.Query{Pagination: &queryv1.Pagination{Page: &page}},
	})
	if err != nil {
		t.Fatalf("list pipeline calls: %v", err)
	}
	row := out.GetItems()[0]
	switch {
	case row.GetId() != 9 || row.GetUserId() != 7 || row.GetCreatedBy() != 7:
		t.Fatalf("row ids = (%d, %d, %d), want (9, 7, 7)", row.GetId(), row.GetUserId(), row.GetCreatedBy())
	case row.GetScenario() != biz.PipelineCallScenarioIngestSummary || row.GetStatus() != biz.PipelineCallStatusSuccess:
		t.Fatalf("row = (%s/%s), want ingest_summary/success", row.GetScenario(), row.GetStatus())
	case row.GetModelKey() != "glm-4" || row.GetEndpoint() == "" || row.GetTraceId() == "":
		t.Fatalf("row facts = (%q, %q, %q), want model key/endpoint/trace present", row.GetModelKey(), row.GetEndpoint(), row.GetTraceId())
	case row.GetDocumentId() != 42 || row.GetInputTokens() != 128 || row.GetOutputTokens() != 64 || row.GetDurationMs() != 350:
		t.Fatalf("row metrics = (%d, %d, %d, %d), want (42, 128, 64, 350)", row.GetDocumentId(), row.GetInputTokens(), row.GetOutputTokens(), row.GetDurationMs())
	case row.GetCreatedAt().AsTime() != time.Unix(1700000000, 0).UTC():
		t.Fatalf("created_at = %v, want UTC RFC3339 of the stored fact", row.GetCreatedAt().AsTime())
	case out.GetTotal() != 1 || out.GetPage() != 2 || out.GetHasMore():
		t.Fatalf("envelope = (%d, %d, %v), want (1, 2, false)", out.GetTotal(), out.GetPage(), out.GetHasMore())
	}
	if repo.gotAuth != auth {
		t.Fatalf("repo auth = %+v, want %+v", repo.gotAuth, auth)
	}
}

func TestAgentPipelineCallListRendersUnreportedAsUnset(t *testing.T) {
	row := pipelineCallLogRowOf()
	row.TraceID = ""
	row.ModelKey = ""
	row.Endpoint = ""
	row.DocumentID = 0
	row.InputSummary = ""
	row.OutputSummary = ""
	row.InputTokens = 0
	row.OutputTokens = 0
	row.DurationMS = 0
	row.Error = ""
	repo := &fakePipelineCallLogRepo{list: &biz.PipelineCallLogList{Items: []*biz.PipelineCallLog{row}}}
	svc := NewAgentPipelineCallService(biz.NewPipelineCallLogUsecase(repo, nil))
	auth := biz.Identity{TenantID: "t-1", UserID: 7}

	out, err := svc.ListPipelineCalls(biz.WithIdentity(context.Background(), auth), &agentv1.ListPipelineCallsRequest{})
	if err != nil {
		t.Fatalf("list pipeline calls: %v", err)
	}
	got := out.GetItems()[0]
	if got.TraceId != nil || got.ModelKey != nil || got.Endpoint != nil || got.DocumentId != nil ||
		got.InputSummary != nil || got.OutputSummary != nil || got.InputTokens != nil ||
		got.OutputTokens != nil || got.DurationMs != nil || got.Error != nil {
		t.Fatalf("optional fields = %+v, want all unset (0/empty means NULL: unreported facts must not masquerade as 0)", got)
	}
	if got.GetScenario() == "" || got.GetStatus() == "" {
		t.Fatalf("row = (%q/%q), want scenario and status present", got.GetScenario(), got.GetStatus())
	}
}

func TestAgentPipelineCallListFailsClosedWithoutIdentity(t *testing.T) {
	repo := &fakePipelineCallLogRepo{}
	svc := NewAgentPipelineCallService(biz.NewPipelineCallLogUsecase(repo, nil))

	_, err := svc.ListPipelineCalls(context.Background(), &agentv1.ListPipelineCallsRequest{})
	if !errors.Is(err, biz.ErrSessionInvalid) {
		t.Fatalf("err = %v, want ErrSessionInvalid", err)
	}
}

func TestAgentPipelineCallListRejectsInvalidQuery(t *testing.T) {
	repo := &fakePipelineCallLogRepo{}
	svc := NewAgentPipelineCallService(biz.NewPipelineCallLogUsecase(repo, nil))
	auth := biz.Identity{TenantID: "t-1", UserID: 7}
	page := int32(1)
	after := "cur"

	_, err := svc.ListPipelineCalls(biz.WithIdentity(context.Background(), auth), &agentv1.ListPipelineCallsRequest{
		Query: &queryv1.Query{Pagination: &queryv1.Pagination{Page: &page, After: &after}},
	})
	if !errors.Is(err, biz.ErrPipelineCallInvalidArgument) {
		t.Fatalf("err = %v, want ErrPipelineCallInvalidArgument", err)
	}
	if repo.gotQuery != nil {
		t.Fatalf("repo got query %+v, want none", repo.gotQuery)
	}
}

func TestAgentPipelineCallListPropagatesRepoError(t *testing.T) {
	repoErr := errors.New("agent pipeline call log storage down")
	repo := &fakePipelineCallLogRepo{listErr: repoErr}
	svc := NewAgentPipelineCallService(biz.NewPipelineCallLogUsecase(repo, nil))
	auth := biz.Identity{TenantID: "t-1", UserID: 7}

	_, err := svc.ListPipelineCalls(biz.WithIdentity(context.Background(), auth), &agentv1.ListPipelineCallsRequest{})
	if !errors.Is(err, repoErr) {
		t.Fatalf("err = %v, want repo error propagated", err)
	}
}
