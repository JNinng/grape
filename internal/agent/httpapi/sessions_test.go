package httpapi

// SessionList 直测：分页边界、身份 fail-closed 与 userKey 归属过滤；注册
// 顺序与认证链语义由 internal/server 的守卫测试覆盖。

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/agent/internal/testsupport"
	"grape/internal/biz"

	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// sessionListTestAppName 是直测装配的 app 名：只需与播种用的框架 Key
// 一致，不依赖配置。
const sessionListTestAppName = "grape-agent"

// sessionListTestIdentity 是归属者身份（编码为 userKey t-1:7）。
var sessionListTestIdentity = biz.Identity{TenantID: "t-1", UserID: 7}

// sessionListErrorSessions 是 ListSessions 恒出错的会话存储替身：端点只
// 调 ListSessions，其余方法经内嵌接口 nil 兜底（直测路径不可达）。
type sessionListErrorSessions struct {
	session.Service
}

func (sessionListErrorSessions) ListSessions(context.Context, session.UserKey, ...session.Option) ([]*session.Session, error) {
	return nil, errors.New("storage unavailable")
}

// newSessionListFixture 组装直测件：真实 inmemory 会话存储 + 列表装配物。
func newSessionListFixture(t *testing.T) (*SessionList, *inmemory.SessionService) {
	t.Helper()
	svc, closeSvc, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSvc)
	memory, ok := svc.(*inmemory.SessionService)
	if !ok {
		t.Fatalf("session service type = %T, want *inmemory.SessionService", svc)
	}
	return NewSessionList(memory, sessionListTestAppName, nil), memory
}

// seedSessionListSessions 以指定 userKey 播种 n 个会话；userKey 经
// identity.EncodeUserKey 产出，与端点的归属编码共用同一代码点。
func seedSessionListSessions(t *testing.T, memory *inmemory.SessionService, tenant string, userID int64, prefix string, n int) {
	t.Helper()
	userKey, err := identity.EncodeUserKey(tenant, userID)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}
	for i := 0; i < n; i++ {
		sess, err := memory.CreateSession(context.Background(), session.Key{
			AppName:   sessionListTestAppName,
			UserID:    userKey,
			SessionID: prefix + "-" + strconv.Itoa(i),
		}, nil)
		if err != nil {
			t.Fatalf("seed session %s-%d for %s: %v", prefix, i, userKey, err)
		}
		if sess == nil {
			t.Fatalf("seed session %s-%d for %s: nil session", prefix, i, userKey)
		}
	}
}

// sessionListDo 以给定身份（nil = 不注入，模拟绕过认证中间件）执行一次
// 列表请求。
func sessionListDo(t *testing.T, h nethttp.Handler, identity *biz.Identity, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(nethttp.MethodGet, "/agui/sessions"+query, nil)
	if identity != nil {
		req = req.WithContext(biz.WithIdentity(req.Context(), *identity))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// sessionListIDs 解析列表响应体并返回会话 ID 集合；顺带守卫时间戳的
// UTC RFC3339 渲染契约。
func sessionListIDs(t *testing.T, body string) []string {
	t.Helper()
	var reply struct {
		Sessions []struct {
			ID        string `json:"id"`
			CreatedAt string `json:"createdAt"`
			UpdatedAt string `json:"updatedAt"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("parse sessions reply %q: %v", body, err)
	}
	ids := make([]string, 0, len(reply.Sessions))
	for _, item := range reply.Sessions {
		ids = append(ids, item.ID)
		if _, err := time.Parse(time.RFC3339, item.CreatedAt); err != nil {
			t.Fatalf("createdAt %q is not RFC3339: %v", item.CreatedAt, err)
		}
		if _, err := time.Parse(time.RFC3339, item.UpdatedAt); err != nil {
			t.Fatalf("updatedAt %q is not RFC3339: %v", item.UpdatedAt, err)
		}
	}
	return ids
}

// TestSessionList_when_pagination_invalid_returns_400 验证分页参数校验：
// 负 offset、非正 limit、超上限、非数字一律 400（fail-closed，不裁剪）；
// 超上限文案单独断言以区分「拒绝」而非「裁剪」。
func TestSessionList_when_pagination_invalid_returns_400(t *testing.T) {
	h, _ := newSessionListFixture(t)
	for _, query := range []string{"?offset=-1", "?limit=0", "?limit=-2", "?limit=101", "?offset=abc"} {
		rec := sessionListDo(t, h, &sessionListTestIdentity, query)
		if rec.Code != nethttp.StatusBadRequest {
			t.Fatalf("sessions%s status = %d, want 400\n%s", query, rec.Code, rec.Body.String())
		}
	}
	rec := sessionListDo(t, h, &sessionListTestIdentity, "?limit=101")
	if body := rec.Body.String(); !strings.Contains(body, "limit exceeds maximum") {
		t.Fatalf("over-limit body = %q, want limit exceeds maximum", body)
	}
}

// TestSessionList_when_query_unset_applies_default_limit 验证缺省分页：
// 不带查询参数时按默认 limit 截断（播种 25 条只回 20，与「不限制」「上
// 限 100」均可区分），offset 缺省 0。
func TestSessionList_when_query_unset_applies_default_limit(t *testing.T) {
	h, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "default", 25)
	rec := sessionListDo(t, h, &sessionListTestIdentity, "")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("default query status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if ids := sessionListIDs(t, rec.Body.String()); len(ids) != sessionListDefaultLimit {
		t.Fatalf("default query count = %d, want %d", len(ids), sessionListDefaultLimit)
	}
}

// TestSessionList_when_offset_pagination_applies_bounds 验证 offset 分页
// 边界：limit 截断、offset 跳过、offset 越界返回空列表而非错误。
func TestSessionList_when_offset_pagination_applies_bounds(t *testing.T) {
	h, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "page", 3)

	rec := sessionListDo(t, h, &sessionListTestIdentity, "?limit=2")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("limit=2 status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if ids := sessionListIDs(t, rec.Body.String()); len(ids) != 2 {
		t.Fatalf("limit=2 count = %d, want 2", len(ids))
	}

	rec = sessionListDo(t, h, &sessionListTestIdentity, "?offset=1&limit=10")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("offset=1 status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if ids := sessionListIDs(t, rec.Body.String()); len(ids) != 2 {
		t.Fatalf("offset=1 count = %d, want 2", len(ids))
	}

	rec = sessionListDo(t, h, &sessionListTestIdentity, "?offset=99")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("offset=99 status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if ids := sessionListIDs(t, rec.Body.String()); len(ids) != 0 {
		t.Fatalf("offset=99 count = %d, want 0", len(ids))
	}
}

// TestSessionList_when_caller_identity_scopes_userkey_visibility 验证
// userKey 编码消费：归属过滤以认证身份经 identity.EncodeUserKey 编码的 userKey
// 为唯一来源——播种即用同一编码产出 key，调用者只看到自己名下的会话，
// 其他用户的会话绝不出现。
func TestSessionList_when_caller_identity_scopes_userkey_visibility(t *testing.T) {
	h, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "mine", 2)
	seedSessionListSessions(t, memory, "t-1", 8, "theirs", 1)

	rec := sessionListDo(t, h, &sessionListTestIdentity, "")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("sessions status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	ids := sessionListIDs(t, rec.Body.String())
	if len(ids) != 2 {
		t.Fatalf("session count = %d (%v), want 2 caller-owned sessions", len(ids), ids)
	}
	for _, id := range ids {
		if strings.Contains(id, "theirs") {
			t.Fatalf("sessions %v leak another user's session %q", ids, id)
		}
	}
}

// TestSessionList_when_identity_missing_fails_closed_401 验证身份缺失
// （绕过认证中间件的调用）fail-closed：401 且不触会话存储。
func TestSessionList_when_identity_missing_fails_closed_401(t *testing.T) {
	h, _ := newSessionListFixture(t)
	rec := sessionListDo(t, h, nil, "")
	if rec.Code != nethttp.StatusUnauthorized {
		t.Fatalf("missing identity status = %d, want 401", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, identity.ErrMissingIdentity.Error()) {
		t.Fatalf("missing identity body = %q, want %q", body, identity.ErrMissingIdentity.Error())
	}
}

// TestSessionList_when_userkey_unencodable_returns_401 验证编码失败分支：
// 身份存在但 identity.EncodeUserKey 拒绝（非正数用户 ID）时按未认证处理。
func TestSessionList_when_userkey_unencodable_returns_401(t *testing.T) {
	h, _ := newSessionListFixture(t)
	rec := sessionListDo(t, h, &biz.Identity{TenantID: "t-1", UserID: 0}, "")
	if rec.Code != nethttp.StatusUnauthorized {
		t.Fatalf("unencodable identity status = %d, want 401", rec.Code)
	}
}

// TestSessionList_when_storage_errors_returns_internal_error 验证存储
// 故障分支：错误细节只进日志，响应为 500 固定文案。
func TestSessionList_when_storage_errors_returns_internal_error(t *testing.T) {
	h := NewSessionList(sessionListErrorSessions{}, sessionListTestAppName, nil)
	rec := sessionListDo(t, h, &sessionListTestIdentity, "")
	if rec.Code != nethttp.StatusInternalServerError {
		t.Fatalf("storage error status = %d, want 500", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "internal error") {
		t.Fatalf("storage error body = %q, want fixed internal error message", body)
	}
}

// sessionListNamer 是会话名称投影替身：按给定映射返回名称并记录入参
// 身份与会话 ID 集。
type sessionListNamer struct {
	names  map[string]string
	err    error
	gotIDs []string
	gotID  biz.Identity
}

func (n *sessionListNamer) ListThreadNames(_ context.Context, auth biz.Identity, threadIDs []string) (map[string]string, error) {
	n.gotID = auth
	n.gotIDs = append([]string(nil), threadIDs...)
	if n.err != nil {
		return nil, n.err
	}
	out := make(map[string]string, len(threadIDs))
	for _, id := range threadIDs {
		if name, ok := n.names[id]; ok {
			out[id] = name
		}
	}
	return out, nil
}

// sessionListNames 解析列表响应体并返回 id → name 映射（守卫 name 字段
// 恒出现、未知会话为空串）。
func sessionListNames(t *testing.T, body string) map[string]string {
	t.Helper()
	var reply struct {
		Sessions []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("parse sessions reply %q: %v", body, err)
	}
	out := make(map[string]string, len(reply.Sessions))
	for _, item := range reply.Sessions {
		out[item.ID] = item.Name
	}
	return out
}

// TestSessionList_projects_thread_names_for_caller 验证名称投影：按认证
// 身份批量取本页会话名称，已知会话带业务名、无名称行的会话为空串。
func TestSessionList_projects_thread_names_for_caller(t *testing.T) {
	svc, closeSvc, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSvc)
	memory := svc.(*inmemory.SessionService)
	namer := &sessionListNamer{names: map[string]string{"named-0": "季度复盘"}}
	h := NewSessionList(memory, sessionListTestAppName, namer)
	seedSessionListSessions(t, memory, "t-1", 7, "named", 1)
	seedSessionListSessions(t, memory, "t-1", 7, "plain", 1)

	rec := sessionListDo(t, h, &sessionListTestIdentity, "")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("sessions status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	names := sessionListNames(t, rec.Body.String())
	if names["named-0"] != "季度复盘" {
		t.Fatalf("named-0 name = %q, want 季度复盘 (all=%v)", names["named-0"], names)
	}
	if names["plain-0"] != "" {
		t.Fatalf("plain-0 name = %q, want empty for session without thread row", names["plain-0"])
	}
	if namer.gotID.TenantID != "t-1" || namer.gotID.UserID != 7 {
		t.Fatalf("namer identity = %+v, want caller identity", namer.gotID)
	}
	if len(namer.gotIDs) != 2 {
		t.Fatalf("namer ids = %v, want the page's two sessions", namer.gotIDs)
	}
}

// TestSessionList_when_name_lookup_fails_keeps_list 验证名称查询失败不
// 阻塞列表：记 warn 后按无业务名返回 200。
func TestSessionList_when_name_lookup_fails_keeps_list(t *testing.T) {
	svc, closeSvc, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSvc)
	memory := svc.(*inmemory.SessionService)
	h := NewSessionList(memory, sessionListTestAppName, &sessionListNamer{err: errors.New("name lookup down")})
	seedSessionListSessions(t, memory, "t-1", 7, "named", 1)

	rec := sessionListDo(t, h, &sessionListTestIdentity, "")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("name lookup failure status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if names := sessionListNames(t, rec.Body.String()); names["named-0"] != "" {
		t.Fatalf("named-0 name = %q, want empty when lookup fails", names["named-0"])
	}
}
