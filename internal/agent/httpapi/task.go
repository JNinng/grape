// task.go 是子 agent 任务的手写 HTTP 面（任务重派端点，POST
// {base}/tasks/{id}/redispatch）：重派经根包的 controller（可见性校验、
// 终态校验与新任务构造收在那里），本文件只做 HTTP 适配——身份从认证 ctx
// 取（biz.IdentityFromContext），归属参数只来自路径；错误语义对齐既有
// 手写端点的存在性不敏感口径——不存在、不可见、非终态与领域故障统一
// 404 同形响应，不泄露区分点。重派不是 chat 入口，不经运行并发门控
// （runGate 不包此端点）；装配随 Stack 构造，路由以方法+路径模式在骨架
// mux 内先于 AG-UI 前缀通配挂载（挂载模式见 Pattern）。审计写一条工具
// 调用行（与对话内 start_task_run 的 redispatch_of 重派同一委派语义，
// 口径见 replay.md），hook 缺省 nil 即不审计。

package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	nethttp "net/http"

	"grape/internal/agent/audit"
	"grape/internal/biz"

	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
)

// taskrun 端点的本地常量：根包常量的值对齐（httpapi 不反向 import 根包，
// 以本地声明消费），键名漂移由根包的常量契约测试兜住。
const (
	// taskRedispatchedFromKey 是 Run.Metadata 里的重派血缘键（原任务 id）。
	taskRedispatchedFromKey = "redispatched_from"
	// taskStartToolName 是重派审计行记的工具名：重派与 start_task_run 是
	// 同一委派语义，血缘落在参数摘要里。
	taskStartToolName = "start_task_run"
	// taskRedispatchCallIDPrefix 是重派审计行工具调用 ID 的派生前缀：
	// 模型没有为本端点生成调用 ID，以新任务 id 派生一个租户内唯一值。
	taskRedispatchCallIDPrefix = "redispatch:"
	// taskRedispatchOfArgument 是参数摘要里的血缘参数名（与对话内重派的
	// start_task_run 可选参数同名，对账两侧同形）。
	taskRedispatchOfArgument = "redispatch_of"
)

// TaskRedispatcher 是任务重派的消费面（实现在 agent 根包的 controller，
// 消费侧本地声明接口，本包不依赖根包）：按可见性与终态校验重派原任务，
// 返回新任务视图。不存在、不可见与非终态统一 taskrun.ErrRunNotFound
// （可见性边界的存在性不敏感语义在实现侧收口）。
type TaskRedispatcher interface {
	Redispatch(ctx context.Context, auth biz.Identity, runID string) (taskrunruntime.Run, error)
}

// taskRedispatchReply 是重派成功的响应体：新任务视图（status 为新任务
// 初始状态；redispatchedFrom 为空串即无血缘——按钮重派自原任务发起时
// 必有值）。
type taskRedispatchReply struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	ChildSessionID   string `json:"childSessionId"`
	ParentSessionID  string `json:"parentSessionId"`
	RedispatchedFrom string `json:"redispatchedFrom"`
}

// TaskAdmin 是任务重派端点的装配物。
type TaskAdmin struct {
	redispatcher TaskRedispatcher
	hook         audit.Hook
	logger       *slog.Logger
}

// NewTaskAdmin 构造任务重派端点装配物：hook 为 nil 即不审计；logger 为
// nil 时审计写入纪律回落默认日志器。
func NewTaskAdmin(redispatcher TaskRedispatcher, hook audit.Hook, logger *slog.Logger) *TaskAdmin {
	if logger == nil {
		logger = slog.Default()
	}
	return &TaskAdmin{redispatcher: redispatcher, hook: hook, logger: logger}
}

// Pattern 返回端点的子路径挂载模式：{id} 为原任务 run id 的路径参数。
// ServeMux 模式是「方法 + 空格 + 路径」，装配侧以
// nethttp.MethodPost + " " + basePath + Pattern() 注册（先于 {base}/
// 通配命中；方法与 basePath 归装配侧拼接）。
func (h *TaskAdmin) Pattern() string {
	return "/tasks/{id}/redispatch"
}

// taskRedispatchNotFoundReply 是 404 的固定响应体：不存在、不可见、非终
// 态与领域故障同形，不泄露区分点。
func taskRedispatchNotFoundReply() map[string]string {
	return map[string]string{"message": "task not found"}
}

// ServeHTTP 处理 POST {base}/tasks/{id}/redispatch：身份缺失 401
// （fail-closed，认证链正常时不可达，属挂载被绕过的防御形态）；重派失
// 败一律 404 同形（错误细节只进服务端日志）；成功 200 返回新任务视图，
// 并经 WriteAudit 的旁路纪律补一条工具调用审计行（独立短超时预算，不
// 反噬响应）。
func (h *TaskAdmin) ServeHTTP(w nethttp.ResponseWriter, r *nethttp.Request) {
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	runID := r.PathValue("id")
	if runID == "" {
		writeDialogueJSON(w, nethttp.StatusNotFound, taskRedispatchNotFoundReply())
		return
	}
	run, err := h.redispatcher.Redispatch(r.Context(), auth, runID)
	if err != nil {
		// 不区分失败点：可见性与终态校验（含存在性不敏感的错误归一）在
		// controller 收口，端点只保留「不可得即 404 同形」的响应纪律。
		h.logger.WarnContext(r.Context(), "task redispatch rejected",
			"run_id", runID, "error", err)
		writeDialogueJSON(w, nethttp.StatusNotFound, taskRedispatchNotFoundReply())
		return
	}
	if h.hook != nil {
		h.recordRedispatch(r.Context(), runID, run)
	}
	writeDialogueJSON(w, nethttp.StatusOK, taskRedispatchReply{
		ID:               run.ID,
		Status:           string(run.Status),
		ChildSessionID:   run.ChildSessionID,
		ParentSessionID:  run.ParentSessionID,
		RedispatchedFrom: run.Metadata[taskRedispatchedFromKey],
	})
}

// recordRedispatch 写重派的工具调用审计行：ToolCallID 以新任务 id 派生
// （redispatch:<newID>），会话记原任务的父会话（重派作用于父会话的对话
// 面），参数摘要记血缘（与对话内重派同形），结果摘要记新任务 id 与其
// 初始状态。写入失败只记日志，不反噬端点响应。
func (h *TaskAdmin) recordRedispatch(ctx context.Context, originalID string, run taskrunruntime.Run) {
	args, err := json.Marshal(map[string]string{taskRedispatchOfArgument: originalID})
	if err != nil {
		// 字符串 map 的序列化不会失败；防御性兜底退化为纯文本，不丢审计行。
		args = []byte(`{"` + taskRedispatchOfArgument + `":"` + originalID + `"}`)
	}
	in := &biz.ToolCallRecordInput{
		SessionID:        run.ParentSessionID,
		ToolCallID:       taskRedispatchCallIDPrefix + run.ID,
		ToolName:         taskStartToolName,
		ArgumentsSummary: string(args),
		ResultSummary:    run.ID + "/" + string(run.Status),
		Status:           biz.ToolCallStatusSuccess,
	}
	audit.WriteAudit(ctx, h.logger, "record task redispatch", func(wctx context.Context) error {
		return h.hook.RecordToolCall(wctx, in)
	})
}
