package agent

// taskrun 装配对会话列表的影响：装配 taskrun 的栈把 taskrun: 子会话剔
// 出 GET /agui/sessions（剔除规则随装配注入，端点自身不知道子会话）；
// 未装配的栈面对同一存储两类会话都返回。会话存储为内存替身。

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"grape/internal/agent/identity"
	"grape/internal/agent/internal/testsupport"
	"grape/internal/biz"

	"github.com/jninng/trpc_agent_go_ack/acktest"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// stackSessionListIDs 以归属者身份直取栈的会话列表端点（query 为原样
// 拼接的查询串，如 "?limit=2"），返回排序后的会话 id。
func stackSessionListIDs(t *testing.T, h nethttp.Handler, query string) []string {
	t.Helper()
	req := httptest.NewRequest(nethttp.MethodGet, "/agui/sessions"+query, nil)
	req = req.WithContext(biz.WithIdentity(req.Context(), biz.Identity{TenantID: testsupport.Tenant, UserID: testsupport.OwnerID}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var reply struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("parse sessions reply %q: %v", rec.Body.String(), err)
	}
	ids := make([]string, 0, len(reply.Sessions))
	for _, item := range reply.Sessions {
		ids = append(ids, item.ID)
	}
	slices.Sort(ids)
	return ids
}

// seedStackSessions 以归属者 userKey 在内存存储里播种给定 id 的会话。
func seedStackSessions(t *testing.T, memory *inmemory.SessionService, appName string, ids ...string) {
	t.Helper()
	userKey, err := identity.EncodeUserKey(testsupport.Tenant, testsupport.OwnerID)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}
	for _, id := range ids {
		if _, err := memory.CreateSession(context.Background(), session.Key{AppName: appName, UserID: userKey, SessionID: id}, nil); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
	}
}

// newStackSessionMemory 建内存会话存储并断言为 *inmemory.SessionService。
func newStackSessionMemory(t *testing.T) (*inmemory.SessionService, func()) {
	t.Helper()
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	memory, ok := svc.(*inmemory.SessionService)
	if !ok {
		closeSessions()
		t.Fatalf("session service type = %T, want *inmemory.SessionService", svc)
	}
	return memory, closeSessions
}

// TestStack_when_taskRunEnabled_session_list_excludes_child_sessions
// 装配了 taskrun 的栈：同一 userKey 下一条主会话与一条 taskrun: 子会
// 话，会话列表端点只返回主会话。
func TestStack_when_taskRunEnabled_session_list_excludes_child_sessions(t *testing.T) {
	memory, closeSessions := newStackSessionMemory(t)
	defer closeSessions()
	seedStackSessions(t, memory, testsupport.StackConf().GetAppName(), "thread-main", "taskrun:child")
	st, _ := newTaskRunTestStack(t, memory, acktest.NewScriptedModel("idle"), newStackTaskRunRepo())

	ids := stackSessionListIDs(t, st.sessions, "?limit=10")

	if want := []string{"thread-main"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v (child session must be excluded)", ids, want)
	}
}

// TestStack_when_taskRunDisabled_session_list_keeps_every_session 对照：
// 未装配 taskrun 的栈面对同一存储两条都返回（剔除规则随装配注入）。
func TestStack_when_taskRunDisabled_session_list_keeps_every_session(t *testing.T) {
	memory, closeSessions := newStackSessionMemory(t)
	defer closeSessions()
	seedStackSessions(t, memory, testsupport.StackConf().GetAppName(), "thread-main", "taskrun:child")
	st, err := NewStackWithOptions(testsupport.StackConf(), nil, memory, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(acktest.NewScriptedModel("idle")))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(st.Close)

	ids := stackSessionListIDs(t, st.sessions, "?limit=10")

	if want := []string{"taskrun:child", "thread-main"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v (no exclusion without taskrun)", ids, want)
	}
}
