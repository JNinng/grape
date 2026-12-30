// dialogue.go 是对话树的手写 HTTP 面（端点清单见 agent README 的 httpapi
// 行）：会话侧栏（threads）、整树投影（tree）、提问创建（question）、
// 会话改名（rename）与主线切换（switch）。全部经
// Kratos 中间件链入站，身份一律从认证 ctx 取（biz.IdentityFromContext），
// 归属参数不来自请求侧输入；错误语义对齐既有手写端点——入参非法 400、
// 不可见/不存在 404、其余内部故障 500 固定文案。装配随
// Stack 构造，路由以方法+路径模式在骨架 mux 内先于 AG-UI 前缀挂载。

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	nethttp "net/http"
	"strings"
	"time"

	"grape/internal/agent/relay"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// MessagesSnapshotter 是 AG-UI 快照能力（主线快照的折叠来源）：框架
// runner 的可选能力接口，不在 Runner 接口内，构造期经运行时断言确认。
type MessagesSnapshotter interface {
	MessagesSnapshot(ctx context.Context, input *adapter.RunAgentInput) (<-chan aguievents.Event, error)
}

// RunRelay 是在途运行事件中继的订阅能力（relay 包实现；以消费侧的本地
// 接口表述，本包不依赖装配侧）：按 userKey、threadID、runID 三元组订阅
// 本实例内存里的在途运行，未命中返回 false；Active 报告该会话当前的在
// 途运行（RUN_STARTED 尚未落库的窗口里 track 查无在途，据此补一路，未
// 命中得空串与 false）。
type RunRelay interface {
	Subscribe(userKey, threadID, runID string) (*relay.Subscription, bool)
	Active(userKey, threadID string) (string, bool)
}

// TaskReturner 是任务结果回送器的消费面（实现在 agent 根包的回送器，
// 以消费侧的本地接口表述，本包不依赖根包）：DeliverOnOpen 在 history
// 打开会话时投递未消费锚点并返回本次唤醒的 runId（无投递得空串）；
// DeliveredReturns 列已投递锚点（唤醒轮的历史归属数据源）；OnBranchChanged
// 在主线切换成功后同步补投（切回的分支可能有切出期间完成的任务）。
type TaskReturner interface {
	DeliverOnOpen(ctx context.Context, auth biz.Identity, threadID string) string
	DeliveredReturns(ctx context.Context, auth biz.Identity, threadID string) ([]*biz.TaskReturn, error)
	OnBranchChanged(ctx context.Context, auth biz.Identity, threadID string)
}

// DialogueOption 定制对话树端点装配：可选依赖经函数式选项注入（既有
// 位置参数保持不动，存量调用点不受影响）。
type DialogueOption func(*Dialogue)

// WithTaskReturner 注入任务结果回送器：history 打开即投递、已投递锚点
// 归属与 switch 后补投都经它。缺省 nil = 未启用回送（测试装配与未接入
// taskrun 的存量行为不变）。
func WithTaskReturner(returns TaskReturner) DialogueOption {
	return func(s *Dialogue) { s.returns = returns }
}

// Dialogue 是对话树端点的装配物：消费对话树用例、骨架既有的框架会话
// 存储（track 事件读取，见 dialogue_history.go）与 AG-UI 快照器（内置
// 跟流关闭的专用实例，见 stack.go）。作为单一 http.Handler 挂载
// （ServeHTTP 内部分发六个端点）。followTTL 是主线过滤快照跟流阶段的
// 最长持续时长，也是在途检测的陈旧界限（与运行超时对齐，≤0 取缺省）；
// relay 是在途运行的事件中继（跟流的首选事件源），nil 即纯查库轮询。
type Dialogue struct {
	dialogue    *biz.DialogueUsecase
	sessions    session.Service
	snapshotter MessagesSnapshotter
	appName     string
	followTTL   time.Duration
	relay       RunRelay
	// returns 是任务结果回送器（taskrun 接入，见 WithTaskReturner）：
	// nil 即未启用，history 与 switch 的相关路径全部短路。
	returns TaskReturner
}

// NewDialogue 构造对话树端点装配物：会话存储与快照器取自骨架（与
// AG-UI 同实例、同命名空间与 userKey 编码）；snapshotter 为框架 runner
// 时经运行时断言取其 MessagesSnapshot 能力，缺失即装配错误；followTTL
// 传运行超时（跟流不比运行先死）；relay 传骨架的进程内中继，nil 即关闭
// 实时推送、跟流只走查库轮询。可选项见 DialogueOption。
func NewDialogue(dialogue *biz.DialogueUsecase, sessions session.Service, snapshotter any, appName string, followTTL time.Duration, relay RunRelay, opts ...DialogueOption) (*Dialogue, error) {
	snap, ok := snapshotter.(MessagesSnapshotter)
	if !ok {
		return nil, errors.New("httpapi: runner does not implement MessagesSnapshot")
	}
	s := &Dialogue{dialogue: dialogue, sessions: sessions, snapshotter: snap, appName: appName, followTTL: followTTL, relay: relay}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// dialogueNodeDTO 是树节点的响应投影：parentId 为空串即根节点；runId
// 仅回答节点有值（随回答提交落库，主线快照按运行边界过滤的关联键）。
type dialogueNodeDTO struct {
	NodeID       string `json:"nodeId"`
	ParentID     string `json:"parentId"`
	Kind         string `json:"kind"`
	Content      string `json:"content"`
	RunID        string `json:"runId,omitempty"`
	SiblingOrder int32  `json:"siblingOrder"`
	Selected     bool   `json:"selected"`
	CreatedAt    string `json:"createdAt"`
}

// dialogueTreeDTO 是整树投影响应：mainline 为主线 nodeId 序列（根→叶），
// 前端据此渲染 ‹ i/n › 切换控件与重编辑预填。
type dialogueTreeDTO struct {
	ThreadID string            `json:"threadId"`
	Nodes    []dialogueNodeDTO `json:"nodes"`
	Mainline []string          `json:"mainline"`
}

// dialogueThreadDTO 是侧栏对话树元数据（name 为空串即尚无业务名，
// 前端回退短 ID 展示）。
type dialogueThreadDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// dialogueQuestionRequest 是提问创建的请求体（POST，JSON）。
type dialogueQuestionRequest struct {
	ThreadID string `json:"threadId"`
	Content  string `json:"content"`
	EditOf   string `json:"editOf,omitempty"`
}

// 其余端点的请求体（POST，JSON）。
type (
	dialogueSwitchRequest struct {
		ThreadID  string `json:"threadId"`
		NodeID    string `json:"nodeId"`
		Direction string `json:"direction"`
	}
	dialogueRenameRequest struct {
		ThreadID string `json:"threadId"`
		Name     string `json:"name"`
	}
)

// ServeHTTP 按 method+path 分发六个端点：路由注册在骨架 mux 内以精确
// 模式命中（GET threads/tree、POST history/question/rename/switch），
// 本方法只做内部分发。
func (s *Dialogue) ServeHTTP(w nethttp.ResponseWriter, r *nethttp.Request) {
	switch {
	case r.Method == nethttp.MethodGet && strings.HasSuffix(r.URL.Path, "/dialogue/threads"):
		s.handleThreads(w, r)
	case r.Method == nethttp.MethodGet && strings.HasSuffix(r.URL.Path, "/dialogue"):
		s.handleTree(w, r)
	case r.Method == nethttp.MethodPost && strings.HasSuffix(r.URL.Path, "/dialogue/history"):
		s.handleHistory(w, r)
	case r.Method == nethttp.MethodPost && strings.HasSuffix(r.URL.Path, "/dialogue/question"):
		s.handleQuestion(w, r)
	case r.Method == nethttp.MethodPost && strings.HasSuffix(r.URL.Path, "/dialogue/rename"):
		s.handleRename(w, r)
	case r.Method == nethttp.MethodPost && strings.HasSuffix(r.URL.Path, "/dialogue/switch"):
		s.handleSwitch(w, r)
	default:
		writeDialogueJSON(w, nethttp.StatusNotFound, map[string]string{"message": "not found"})
	}
}

// handleThreads 处理 GET /dialogue/threads：按本人列对话树元数据。
func (s *Dialogue) handleThreads(w nethttp.ResponseWriter, r *nethttp.Request) {
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	threads, err := s.dialogue.ListThreads(r.Context(), auth)
	if err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	items := make([]dialogueThreadDTO, 0, len(threads))
	for _, t := range threads {
		items = append(items, dialogueThreadDTO{
			ID:        t.ID,
			Name:      t.Name,
			CreatedAt: t.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt: t.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	writeDialogueJSON(w, nethttp.StatusOK, map[string]any{"threads": items})
}

// handleTree 处理 GET /dialogue?threadId=：返回整树节点 + 主线序列。
func (s *Dialogue) handleTree(w nethttp.ResponseWriter, r *nethttp.Request) {
	threadID := strings.TrimSpace(r.URL.Query().Get("threadId"))
	if threadID == "" {
		writeDialogueJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "threadId is required"})
		return
	}
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	tree, err := s.dialogue.Tree(r.Context(), auth, threadID)
	if err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	writeDialogueJSON(w, nethttp.StatusOK, dialogueTreeDTOOf(tree))
}

// handleQuestion 处理 POST /dialogue/question：创建提问节点（普通继续或
// 重编辑），返回 nodeId 供本次运行以 forwardedProps.dialogue 下发。
func (s *Dialogue) handleQuestion(w nethttp.ResponseWriter, r *nethttp.Request) {
	req, ok := decodeDialogueRequest[dialogueQuestionRequest](w, r)
	if !ok {
		return
	}
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	node, err := s.dialogue.CreateQuestion(r.Context(), auth, req.ThreadID, req.Content, req.EditOf)
	if err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	writeDialogueJSON(w, nethttp.StatusOK, map[string]string{"nodeId": node.NodeID})
}

// handleRename 处理 POST /dialogue/rename：显式改会话名（trim 空白、
// 上限 128 字符），只改名称字段；尚无名称行的会话与跨租户/跨用户同为 404。
func (s *Dialogue) handleRename(w nethttp.ResponseWriter, r *nethttp.Request) {
	req, ok := decodeDialogueRequest[dialogueRenameRequest](w, r)
	if !ok {
		return
	}
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	if err := s.dialogue.RenameThread(r.Context(), auth, req.ThreadID, req.Name); err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	writeDialogueJSON(w, nethttp.StatusOK, map[string]any{})
}

// handleSwitch 处理 POST /dialogue/switch：在同分叉组内移动主线选择，
// 返回切换后的整树投影（前端只重投影、不重跑模型）。
func (s *Dialogue) handleSwitch(w nethttp.ResponseWriter, r *nethttp.Request) {
	req, ok := decodeDialogueRequest[dialogueSwitchRequest](w, r)
	if !ok {
		return
	}
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	if err := s.dialogue.Switch(r.Context(), auth, req.NodeID, req.Direction); err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	// 主线切换成功即通知回送器：切回的分支可能有切出期间完成的任务（锚
	// 点只落不投），在此同步补投。取树前调用，切换与补投对后续请求原子
	// 生效；nil 即未启用回送。
	if s.returns != nil {
		s.returns.OnBranchChanged(r.Context(), auth, req.ThreadID)
	}
	tree, err := s.dialogue.Tree(r.Context(), auth, req.ThreadID)
	if err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	writeDialogueJSON(w, nethttp.StatusOK, dialogueTreeDTOOf(tree))
}

// dialogueTreeDTOOf 领域树 → 响应投影。
func dialogueTreeDTOOf(tree *biz.DialogueTree) dialogueTreeDTO {
	nodes := make([]dialogueNodeDTO, 0, len(tree.Nodes))
	for _, node := range tree.Nodes {
		nodes = append(nodes, dialogueNodeDTO{
			NodeID:       node.NodeID,
			ParentID:     node.ParentID,
			Kind:         node.Kind,
			Content:      node.Content,
			RunID:        node.RunID,
			SiblingOrder: node.SiblingOrder,
			Selected:     node.Selected,
			CreatedAt:    node.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	mainline := tree.Mainline
	if mainline == nil {
		mainline = []string{}
	}
	return dialogueTreeDTO{ThreadID: tree.ThreadID, Nodes: nodes, Mainline: mainline}
}

// decodeDialogueRequest 解码 JSON 请求体（泛型封装六个端点的共同形态）：
// 缺体、非 JSON 或超限一律 400。
func decodeDialogueRequest[T any](w nethttp.ResponseWriter, r *nethttp.Request) (T, bool) {
	var req T
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(body) == 0 {
		writeDialogueJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "request body is required"})
		return req, false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeDialogueJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "malformed JSON body"})
		return req, false
	}
	return req, true
}

// writeDialogueJSON 以 UTF-8 JSON 写出响应（形态对齐既有手写端点）。
func writeDialogueJSON(w nethttp.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeDialogueError 把 biz 错误映射为 HTTP 状态（口径与授权管理端点
// 一致）：kratos 错误自带 HTTP 码，其余按内部故障 500 固定文案——错误
// 细节（驱动/SQL 文本）只进服务端日志，不透传给已认证客户端。
func writeDialogueError(ctx context.Context, w nethttp.ResponseWriter, err error) {
	var kerr *kratoserrors.Error
	if errors.As(err, &kerr) {
		writeDialogueJSON(w, int(kerr.Code), map[string]string{"message": kerr.Message})
		return
	}
	slog.ErrorContext(ctx, "dialogue endpoint failed", "error", err)
	writeDialogueJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "internal error"})
}
