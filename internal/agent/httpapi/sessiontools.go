package httpapi

// SessionTools 是工具箱启停端点（GET/POST {basePath}/toolboxes）的装配
// 物：前端在「会话工具」面板里为当前用户选择工具箱的用户级默认值（作用
// 于该用户全部会话），后端经框架 session.Service 写用户级状态
// （agent_user_states，键名 `tool:<name>:enabled`，见 toolstate 包），
// 运行侧由 toolsearch 权限过滤器实时读取生效。会话级覆盖不经本端点（见
// agent 包 toolbox.go）。装配期随 Stack 构造并挂进外层 ServeMux（方法+
// 路径模式，先于 AG-UI 前缀子树）；清单由骨架注入（装配期已知的注册
// 工具箱，当前仅 knowledge），也是 POST 的白名单——非白名单 400，白名单
// 与清单同源不漂移。

import (
	"context"
	"encoding/json"
	"log/slog"
	nethttp "net/http"

	"grape/internal/agent/identity"
	"grape/internal/agent/toolstate"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// ToolboxView 是工具箱目录视图：骨架装配期注入，名称即启停键中的
// <name>，描述随 GET 原样返回供前端展示。
type ToolboxView struct {
	Name        string
	Description string
}

// SessionTools 是工具箱启停端点的装配物。
type SessionTools struct {
	sessions  session.Service
	appName   string
	toolboxes []ToolboxView
}

// NewSessionTools 构造工具箱启停端点装配物：toolboxes 既是 GET 的清单
// 也是 POST 的白名单（单一事实源）。
func NewSessionTools(sessions session.Service, appName string, toolboxes []ToolboxView) *SessionTools {
	return &SessionTools{sessions: sessions, appName: appName, toolboxes: toolboxes}
}

// toolboxState 是单个工具箱的用户级状态投影：未设置时为 null，前端以此
// 区分「显式停用/启用」与「缺省启用」；会话级覆盖在前端本地合并呈现，
// 不经本端点。
type toolboxState struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	UserEnabled *bool  `json:"userEnabled"`
}

// toolboxListReply 是工具箱清单响应体。toolboxes 恒非 nil，空清单返回
// 空数组。
type toolboxListReply struct {
	Toolboxes []toolboxState `json:"toolboxes"`
}

// toolboxPostRequest 是启停写入请求体：reset=true 时忽略 enabled（两者
// 互斥，同时出现 400）。
type toolboxPostRequest struct {
	Toolbox string `json:"toolbox"`
	Enabled bool   `json:"enabled"`
	Reset   bool   `json:"reset"`
}

// ServeHTTP 分发清单（GET）与用户级启停写入（POST）。身份缺失（绕过
// 认证中间件的调用）fail-closed 401，与会话列表端点的绕过口径一致。
func (h *SessionTools) ServeHTTP(w nethttp.ResponseWriter, r *nethttp.Request) {
	userKey, err := identity.UserKeyFromContext(r.Context())
	if err != nil {
		writeToolboxError(w, nethttp.StatusUnauthorized, err)
		return
	}
	switch r.Method {
	case nethttp.MethodGet:
		h.list(w, r, userKey)
	case nethttp.MethodPost:
		h.write(w, r, userKey)
	default:
		writeToolboxJSON(w, nethttp.StatusMethodNotAllowed, map[string]string{"message": "method not allowed"})
	}
}

// list 处理 GET {basePath}/toolboxes：返回注册工具箱清单与用户级状态。
// 只读用户级，不触碰会话行。
func (h *SessionTools) list(w nethttp.ResponseWriter, r *nethttp.Request, userKey string) {
	userStates, err := h.sessions.ListUserStates(r.Context(), session.UserKey{
		AppName: h.appName, UserID: userKey,
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "toolbox list user states failed", "error", err)
		writeToolboxJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "internal error"})
		return
	}
	reply := toolboxListReply{Toolboxes: make([]toolboxState, 0, len(h.toolboxes))}
	for _, box := range h.toolboxes {
		state := toolboxState{
			Name:        box.Name,
			Description: box.Description,
		}
		if v, hit := toolstate.Parse(userStates[toolstate.Key(box.Name)]); hit {
			state.UserEnabled = &v
		}
		reply.Toolboxes = append(reply.Toolboxes, state)
	}
	writeToolboxJSON(w, nethttp.StatusOK, reply)
}

// write 处理 POST {basePath}/toolboxes：入参校验（白名单、reset/enabled
// 互斥）→ 用户级持久化写/清。
func (h *SessionTools) write(w nethttp.ResponseWriter, r *nethttp.Request, userKey string) {
	var req toolboxPostRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeToolboxJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "malformed request body"})
		return
	}
	view, ok := h.lookup(req.Toolbox)
	if !ok {
		writeToolboxJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "unknown toolbox"})
		return
	}
	if req.Reset && req.Enabled {
		writeToolboxJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "enabled and reset are mutually exclusive"})
		return
	}
	if err := h.writeUser(r, userKey, view.Name, req); err != nil {
		h.writeFailed(r.Context(), w, err)
		return
	}
	writeToolboxJSON(w, nethttp.StatusOK, map[string]any{
		"toolbox": view.Name, "reset": req.Reset, "enabled": req.Enabled,
	})
}

// writeUser 写/清用户级状态：仅需调用者身份（userKey 来自认证 ctx），
// 作用于该用户全部会话的默认值。
func (h *SessionTools) writeUser(r *nethttp.Request, userKey, name string, req toolboxPostRequest) error {
	key := session.UserKey{AppName: h.appName, UserID: userKey}
	if req.Reset {
		return h.sessions.DeleteUserState(r.Context(), key, toolstate.Key(name))
	}
	return h.sessions.UpdateUserState(r.Context(), key,
		session.StateMap{toolstate.Key(name): toolstate.Value(req.Enabled)})
}

// writeFailed 把写入失败映射为 HTTP：内部故障 500 固定文案——错误细节
// 只进服务端日志，不透传给已认证客户端。
func (h *SessionTools) writeFailed(ctx context.Context, w nethttp.ResponseWriter, err error) {
	slog.ErrorContext(ctx, "toolbox write failed", "error", err)
	writeToolboxJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "internal error"})
}

// lookup 按名称查工具箱视图（白名单判定）。
func (h *SessionTools) lookup(name string) (ToolboxView, bool) {
	for _, box := range h.toolboxes {
		if box.Name == name {
			return box, true
		}
	}
	return ToolboxView{}, false
}

// writeToolboxJSON 以 UTF-8 JSON 写出响应（形态对齐会话列表端点）。
func writeToolboxJSON(w nethttp.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeToolboxError 以 JSON 写出错误响应：message 字段与前端 toApiError
// 的取值顺序对齐。
func writeToolboxError(w nethttp.ResponseWriter, status int, err error) {
	writeToolboxJSON(w, status, map[string]string{"message": err.Error()})
}
