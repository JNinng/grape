// taskrun.go 是子 agent 委派（taskrun）在 agent 层的常量契约：六件任务
// 工具名、Run.Metadata 约定键、卡片事件名与 origin、唤醒运行 id 前缀、
// forwardedProps 键、唤醒消息 Name 与卡片结构。框架自身不写任何保留
// Metadata 键（branch_key / redispatched_from 等都由 grape 定义），工具
// 名以框架 tool/taskrun 的实际字符串为基准，controller / deliverer /
// stack 装配各文件只能引用这里的名字。本文件只增不改。

package agent

import "context"

// 六件任务工具名（与框架 tool/taskrun/tool.go 的常量逐一一致）。
const (
	taskRunToolStart      = "start_task_run"
	taskRunToolList       = "list_task_runs"
	taskRunToolGet        = "get_task_run"
	taskRunToolCancel     = "cancel_task_run"
	taskRunToolWait       = "wait_task_run"
	taskRunToolTranscript = "read_task_run_transcript"
)

// Run.Metadata 的 grape 保留键：branch_key 是任务发起轮的分支 filter key
// （可见性判定）；redispatched_from 是重派血缘（原任务 run id）；
// timeout_seconds 是委派时生效的子运行超时（重派沿用的缺省依据）。
const (
	taskRunMetadataBranchKey        = "branch_key"
	taskRunMetadataRedispatchedFrom = "redispatched_from"
	taskRunMetadataTimeoutSeconds   = "timeout_seconds"
)

// 卡片事件与唤醒运行的约定：taskRunEventName 是任务结果卡片的 Custom
// 事件名（经父运行 RunHook 的 Emit 进 SSE 与 track）；taskRunEventOrigin
// 是卡片的 Origin 取值；taskRunWakeRunIDPrefix 是回送器唤醒运行 id 前缀
// （/dialogue/history 侧据此识别唤醒轮）；taskRunForwardedProp 是唤醒输
// 入 forwardedProps 里携带卡片载荷的键。
const (
	taskRunEventName       = "task_run_result"
	taskRunEventOrigin     = "taskrun"
	taskRunWakeRunIDPrefix = "taskresult-"
	taskRunForwardedProp   = "taskrun"
)

// 唤醒消息 Name 约定（AG-UI RunAgentInput.Messages[].Name）：框架 model
// 消息没有 Name 字段，该值随用户消息 CustomEvent 持久化并在快照折叠时保
// 留，前端按 role=user 且 name=taskrun 把消息渲染为任务提示框；存量用户
// 消息的 name 为 userKey 或空，不受影响。
const (
	messageNameUser    = "user"
	messageNameTaskRun = "taskrun"
)

// TaskRunCard 是投进父会话事件流的任务结果卡片（taskRunEventName 的
// Custom 事件 Value，经 json tag 出协议）：前端据此渲染任务提示框。
type TaskRunCard struct {
	// Origin 恒为 taskRunEventOrigin，前端据它识别卡片来源。
	Origin string `json:"origin"`
	// TaskID 是任务运行 id（框架 Run.ID）。
	TaskID string `json:"taskId"`
	// RunID 与 ChildSessionID 是任务运行的子会话事实。
	RunID          string `json:"runId"`
	ChildSessionID string `json:"childSessionId"`
	// Status 是任务终态（框架 Status 字符串，只投终态卡片）。
	Status string `json:"status"`
	// Summary 是任务摘要（失败任务由框架取自 Error）。
	Summary string `json:"summary"`
}

// taskRunWakeMessage 渲染一行唤醒消息正文（英文一行一锚点）：回送器注入
// 父会话的 user 消息（Name=messageNameTaskRun），模型据此得知任务结果，
// 前端按 name 识别为任务提示框。
func taskRunWakeMessage(card TaskRunCard) string {
	return "[taskrun] Background task " + card.TaskID + " finished: " + card.Status +
		". Summary: " + card.Summary + ". Child session " + card.ChildSessionID +
		"; use " + taskRunToolTranscript + " for details."
}

// lineageKey 是对话内重派（redispatch_of）血缘的上下文键：start_task_run
// 装饰器把原任务 id 种入工具调用 ctx，controller 的 enrichSpawn 从中读取
// 并落进 Metadata[taskRunMetadataRedispatchedFrom]。
type lineageKey struct{}

// withTaskRunLineage 把重派血缘（原任务 id）注入 ctx。
func withTaskRunLineage(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, lineageKey{}, runID)
}

// taskRunLineageFromContext 读取 ctx 里的重派血缘；无血缘返回空串。
func taskRunLineageFromContext(ctx context.Context) string {
	runID, _ := ctx.Value(lineageKey{}).(string)
	return runID
}
