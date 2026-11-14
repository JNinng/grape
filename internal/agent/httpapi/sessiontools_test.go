package httpapi

// SessionTools 直测：GET 用户级状态投影、POST 用户级写与 reset 回落、
// 白名单 400、互斥校验 400 与身份缺失 401。会话级覆盖不经本端点（
// forwardedProps 机制，见 agent 包 toolbox.go），会话存储用框架 inmemory
// 实现仅承担用户级读写。

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"grape/internal/agent/identity"
	"grape/internal/agent/internal/testsupport"
	"grape/internal/agent/toolstate"
	"grape/internal/biz"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// sessionToolsIdentity 是归属者身份（编码为 userKey t-1:7）。
var sessionToolsIdentity = biz.Identity{TenantID: "t-1", UserID: 7}

// encodeIdentityUserKey 把测试身份编码为 userKey（与端点取用同一代码点）。
func encodeIdentityUserKey(id biz.Identity) (string, error) {
	return identity.EncodeUserKey(id.TenantID, id.UserID)
}

// newSessionToolsFixture 组装直测件：真实 inmemory 会话存储 + 端点
// （清单与白名单同源，仅 knowledge）。
func newSessionToolsFixture(t *testing.T) (*SessionTools, session.Service) {
	t.Helper()
	svc, closeSvc, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSvc)
	return NewSessionTools(svc, sessionListTestAppName, []ToolboxView{
		{Name: "knowledge", Description: "internal knowledge base"},
	}), svc
}

// sessionToolsDo 以给定身份（nil = 不注入）执行一次请求。
func sessionToolsDo(t *testing.T, h nethttp.Handler, ident *biz.Identity, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *nethttp.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	if ident != nil {
		req = req.WithContext(biz.WithIdentity(req.Context(), *ident))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeToolboxList 解析 GET 响应体。
func decodeToolboxList(t *testing.T, body string) []toolboxState {
	t.Helper()
	var reply struct {
		Toolboxes []toolboxState `json:"toolboxes"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("parse toolboxes reply %q: %v", body, err)
	}
	return reply.Toolboxes
}

// TestSessionTools_when_identity_missing_returns_401 验证绕过认证中间件
// 的调用 fail-closed 401。
func TestSessionTools_when_identity_missing_returns_401(t *testing.T) {
	h, _ := newSessionToolsFixture(t)
	rec := sessionToolsDo(t, h, nil, nethttp.MethodGet, "/agui/toolboxes", "")
	if rec.Code != nethttp.StatusUnauthorized {
		t.Fatalf("GET without identity: status = %d, want 401", rec.Code)
	}
}

// TestSessionTools_list_returns_user_level_state 验证 GET 的用户级投影：
// 未设置为 null；显式值原样返回；不触碰会话行（无会话也可查询）。
func TestSessionTools_list_returns_user_level_state(t *testing.T) {
	h, svc := newSessionToolsFixture(t)
	ctx := context.Background()
	userKey, _ := encodeIdentityUserKey(sessionToolsIdentity)

	// 未设置：userEnabled null。
	rec := sessionToolsDo(t, h, &sessionToolsIdentity, nethttp.MethodGet, "/agui/toolboxes", "")
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("GET: status = %d, want 200", rec.Code)
	}
	boxes := decodeToolboxList(t, rec.Body.String())
	if len(boxes) != 1 || boxes[0].Name != "knowledge" {
		t.Fatalf("GET: got %v, want single knowledge toolbox", boxes)
	}
	if boxes[0].UserEnabled != nil {
		t.Fatalf("userEnabled = %v, want null", boxes[0].UserEnabled)
	}
	if boxes[0].Description != "internal knowledge base" {
		t.Fatalf("description = %q", boxes[0].Description)
	}

	// 用户级停用：显式 false。
	if err := svc.UpdateUserState(ctx, session.UserKey{AppName: sessionListTestAppName, UserID: userKey},
		session.StateMap{toolstate.Key("knowledge"): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}
	boxes = decodeToolboxList(t, sessionToolsDo(t, h, &sessionToolsIdentity, nethttp.MethodGet, "/agui/toolboxes", "").Body.String())
	if boxes[0].UserEnabled == nil || *boxes[0].UserEnabled {
		t.Fatalf("userEnabled = %v, want false", boxes[0].UserEnabled)
	}
}

// TestSessionTools_post_write_and_reset 验证用户级写与清。
func TestSessionTools_post_write_and_reset(t *testing.T) {
	h, svc := newSessionToolsFixture(t)
	ctx := context.Background()
	userKey, _ := encodeIdentityUserKey(sessionToolsIdentity)

	rec := sessionToolsDo(t, h, &sessionToolsIdentity, nethttp.MethodPost, "/agui/toolboxes",
		`{"toolbox":"knowledge","enabled":false}`)
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("POST: status = %d body = %s", rec.Code, rec.Body.String())
	}
	states, err := svc.ListUserStates(ctx, session.UserKey{AppName: sessionListTestAppName, UserID: userKey})
	if err != nil {
		t.Fatalf("list user states: %v", err)
	}
	if v, ok := toolstate.Parse(states[toolstate.Key("knowledge")]); !ok || v {
		t.Fatalf("persisted user value = %q, want false", states[toolstate.Key("knowledge")])
	}

	// reset=true 清空回落缺省。
	rec = sessionToolsDo(t, h, &sessionToolsIdentity, nethttp.MethodPost, "/agui/toolboxes",
		`{"toolbox":"knowledge","reset":true}`)
	if rec.Code != nethttp.StatusOK {
		t.Fatalf("POST reset: status = %d", rec.Code)
	}
	states, err = svc.ListUserStates(ctx, session.UserKey{AppName: sessionListTestAppName, UserID: userKey})
	if err != nil {
		t.Fatalf("list user states: %v", err)
	}
	if _, ok := toolstate.Parse(states[toolstate.Key("knowledge")]); ok {
		t.Fatalf("user value not cleared: %v", states[toolstate.Key("knowledge")])
	}
}

// TestSessionTools_post_validation_rejects_bad_requests 验证白名单 400、
// reset 与 enabled 互斥 400、非法 body 400。
func TestSessionTools_post_validation_rejects_bad_requests(t *testing.T) {
	h, _ := newSessionToolsFixture(t)

	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"unknown toolbox":   {body: `{"toolbox":"other","enabled":true}`, status: nethttp.StatusBadRequest},
		"reset and enabled": {body: `{"toolbox":"knowledge","enabled":true,"reset":true}`, status: nethttp.StatusBadRequest},
		"malformed body":    {body: `not-json`, status: nethttp.StatusBadRequest},
	} {
		rec := sessionToolsDo(t, h, &sessionToolsIdentity, nethttp.MethodPost, "/agui/toolboxes", tc.body)
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d, want %d", name, rec.Code, tc.status)
		}
	}
}
