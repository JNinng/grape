package httpapi

// 对话树手写端点的直测：会话列表（threads）投影名称与改名端点（rename）
// 的身份、校验与错误语义；树/快照端点由既有历史测试与 server 守卫覆盖。

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
)

// dialogueTestRepo 是 DialogueRepo 的内存替身：只保留会话名称映射，
// 节点相关方法按空树返回（本文件只测侧栏与改名端点）。
type dialogueTestRepo struct {
	names map[string]string
}

func (r *dialogueTestRepo) CreateQuestion(context.Context, biz.Identity, *biz.DialogueNode, string) error {
	return nil
}

func (r *dialogueTestRepo) SubmitAnswer(context.Context, biz.Identity, *biz.DialogueNode) error {
	return nil
}

func (r *dialogueTestRepo) FindNode(context.Context, biz.Identity, string) (*biz.DialogueNode, error) {
	return nil, biz.ErrDialogueNodeNotFound
}

func (r *dialogueTestRepo) ListThread(context.Context, biz.Identity, string) ([]*biz.DialogueNode, error) {
	return nil, nil
}

func (r *dialogueTestRepo) ListThreads(context.Context, biz.Identity) ([]*biz.DialogueThread, error) {
	out := make([]*biz.DialogueThread, 0, len(r.names))
	for id, name := range r.names {
		out = append(out, &biz.DialogueThread{
			ID:        id,
			Name:      name,
			CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
		})
	}
	return out, nil
}

func (r *dialogueTestRepo) ListThreadNames(context.Context, biz.Identity, []string) (map[string]string, error) {
	return r.names, nil
}

func (r *dialogueTestRepo) RenameThread(_ context.Context, _ biz.Identity, threadID, name string) error {
	if _, ok := r.names[threadID]; !ok {
		return biz.ErrDialogueThreadNotFound
	}
	r.names[threadID] = name
	return nil
}

func (r *dialogueTestRepo) SwitchMainline(context.Context, biz.Identity, string, string) error {
	return nil
}

// dialogueTestSnapshotter 是 MessagesSnapshot 能力的空替身：本文件端点
// 不触快照，构造期断言经此满足。
type dialogueTestSnapshotter struct{}

func (dialogueTestSnapshotter) MessagesSnapshot(context.Context, *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	return nil, errors.New("not used")
}

// newDialogueTestHandler 组装直测件并返回名称替身。
func newDialogueTestHandler(t *testing.T) (nethttp.Handler, *dialogueTestRepo) {
	t.Helper()
	repo := &dialogueTestRepo{names: map[string]string{"thread-1": "季度复盘"}}
	uc := biz.NewDialogueUsecase(repo)
	h, err := NewDialogue(uc, nil, dialogueTestSnapshotter{}, "grape-agent", 0, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}
	return h, repo
}

// dialogueDo 以给定身份（nil = 不注入）执行一次端点请求。
func dialogueDo(t *testing.T, h nethttp.Handler, method, path, body string, identity *biz.Identity) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if identity != nil {
		req = req.WithContext(biz.WithIdentity(req.Context(), *identity))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestDialogueThreads_projects_toolbox_name 验证侧栏元数据带 name 字段。
func TestDialogueThreads_projects_toolbox_name(t *testing.T) {
	h, _ := newDialogueTestHandler(t)
	rec := dialogueDo(t, h, nethttp.MethodGet, "/agui/dialogue/threads", "", &biz.Identity{TenantID: "t-1", UserID: 7})
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("threads status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	var reply struct {
		Threads []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"threads"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("parse threads reply: %v", err)
	}
	if len(reply.Threads) != 1 || reply.Threads[0].ID != "thread-1" || reply.Threads[0].Name != "季度复盘" {
		t.Fatalf("threads = %+v, want thread-1 季度复盘", reply.Threads)
	}
}

// TestDialogueRename_updates_name 验证改名成功并去空白。
func TestDialogueRename_updates_name(t *testing.T) {
	h, repo := newDialogueTestHandler(t)
	rec := dialogueDo(t, h, nethttp.MethodPost, "/agui/dialogue/rename",
		`{"threadId":"thread-1","name":"  新名字  "}`, &biz.Identity{TenantID: "t-1", UserID: 7})
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("rename status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if repo.names["thread-1"] != "新名字" {
		t.Fatalf("name = %q, want trimmed 新名字", repo.names["thread-1"])
	}
}

// TestDialogueRename_rejects_invalid_or_unknown 验证 400/404 语义。
func TestDialogueRename_rejects_invalid_or_unknown(t *testing.T) {
	h, _ := newDialogueTestHandler(t)
	auth := &biz.Identity{TenantID: "t-1", UserID: 7}

	rec := dialogueDo(t, h, nethttp.MethodPost, "/agui/dialogue/rename",
		`{"threadId":"thread-1","name":"   "}`, auth)
	if rec.Code != nethttp.StatusBadRequest {
		t.Fatalf("blank name status = %d, want 400\n%s", rec.Code, rec.Body.String())
	}

	rec = dialogueDo(t, h, nethttp.MethodPost, "/agui/dialogue/rename",
		`{"threadId":"missing","name":"任意"}`, auth)
	if rec.Code != nethttp.StatusNotFound {
		t.Fatalf("unknown thread status = %d, want 404\n%s", rec.Code, rec.Body.String())
	}
}

// TestDialogueRename_without_identity_is_401 验证身份缺失 fail-closed。
func TestDialogueRename_without_identity_is_401(t *testing.T) {
	h, repo := newDialogueTestHandler(t)
	rec := dialogueDo(t, h, nethttp.MethodPost, "/agui/dialogue/rename",
		`{"threadId":"thread-1","name":"新名字"}`, nil)
	if rec.Code != nethttp.StatusUnauthorized {
		t.Fatalf("missing identity status = %d, want 401", rec.Code)
	}
	if repo.names["thread-1"] != "季度复盘" {
		t.Fatalf("name = %q, want unchanged on unauthenticated request", repo.names["thread-1"])
	}
}
