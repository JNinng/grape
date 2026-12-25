// dialogue.go 是对话树（可重编辑提问）的运行注入点：树化会话的每次运行
// 必须携带分支 filter key，否则树内事件按默认 key 混流、上下文组装会泄
// 漏兄弟分支。注入由 RunOptionResolver 完成（每次运行必被调用，含 ack
// 恢复续跑）：forwardedProps.dialogue.nodeId 存在时按该节点推导；恢复
// 输入无 forwardedProps，按主线叶提问推导；thread 不在树表（存量会话）
// 不注入，保持框架默认行为。树化会话上节点缺失或不一致一律拒绝运行
// （fail-closed），绝不回落默认 key——空 key 由 invocation 回落 agent
// 名，会成为所有路径的祖先，一条未打标事件即泄漏进全部分支。
//
// 本文件还承载回答行锚定（RunHook）：运行启动后把 runId 异步锚定在提问
// 的 A 行（幂等），使主线快照按运行边界收拢本轮消息——客户端中途离开
// （刷新/断连）不影响该轮进入主线视图，输出经 /dialogue/history 跟流
// 恢复。

package agent

import (
	"context"
	"errors"
	"log/slog"
	"time"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"

	"grape/internal/biz"
)

// anchorWriteTimeout 限定单次锚定写库的时长：锚定是旁路旁注（失败不反
// 噬运行），超时即放弃并记日志。
const anchorWriteTimeout = 10 * time.Second

// dialogueForwardedProp 是前端经 AG-UI forwardedProps 下发的对话树键：
// 形状 {dialogue: {nodeId: <提问节点 ID>}}。
const dialogueForwardedProp = "dialogue"

// dialogueNodeIDFromForwardedProps 解析本次运行的提问节点 ID：非对象、
// 缺键或非字符串视为不存在（树化会话上缺失 nodeId 的运行由树查询路径
// fail-closed 兜底，见 dialogueRunOptionResolver）。
func dialogueNodeIDFromForwardedProps(input *adapter.RunAgentInput) string {
	if input == nil {
		return ""
	}
	props, ok := input.ForwardedProps.(map[string]any)
	if !ok {
		return ""
	}
	raw, ok := props[dialogueForwardedProp]
	if !ok {
		return ""
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	nodeID, _ := obj["nodeId"].(string)
	return nodeID
}

// dialogueRunOptionResolver 在基础解析器之上追加分支 filter key：树化
// 会话按提问节点（或恢复路径的主线叶提问）推导 key 并以
// agent.WithEventFilterKey 注入；非树会话保持框架默认行为。dialogue 为
// nil（测试装配、未启用对话树）时原样透传。推导失败即拒绝本次运行。
func dialogueRunOptionResolver(
	dialogue *biz.DialogueUsecase,
	appName string,
	base func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error),
) func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
	return func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
		if dialogue == nil || input == nil {
			return base(ctx, input)
		}
		auth, ok := biz.IdentityFromContext(ctx)
		if !ok {
			// 身份未成立无法查树：保持框架默认行为。live 路径在
			// resolveUserID 已 fail-closed，恢复路径由网关注入身份，
			// 实际不会在树化会话上走到这里。
			return base(ctx, input)
		}
		if nodeID := dialogueNodeIDFromForwardedProps(input); nodeID != "" {
			key, err := dialogue.ResolveFilterKey(ctx, auth, appName, input.ThreadID, nodeID)
			if err != nil {
				return nil, err
			}
			opts, err := base(ctx, input)
			if err != nil {
				return nil, err
			}
			return append(opts, framework.WithEventFilterKey(key)), nil
		}
		has, err := dialogue.ThreadHasTree(ctx, auth, input.ThreadID)
		if err != nil {
			return nil, err
		}
		if !has {
			return base(ctx, input)
		}
		key, err := dialogue.MainlineFilterKey(ctx, auth, appName, input.ThreadID)
		if err != nil {
			return nil, err
		}
		opts, err := base(ctx, input)
		if err != nil {
			return nil, err
		}
		return append(opts, framework.WithEventFilterKey(key)), nil
	}
}

// dialogueRunAnchorHook 返回回答行锚定 RunHook：运行启动后（框架在
// register 成功、用户消息与 RUN_STARTED 落 track 之后触发）把本次运行
// 的 runId 异步锚定到提问的 A 行，主线快照据此把本轮消息划进主线视图。
// 锚定为旁路旁注：幂等（A 行已存在即成功）、失败只记日志，绝不反噬
// 运行；hook 本身同步返回，写库在独立 goroutine（限时 detached ctx）
// 中执行，不阻塞运行事件循环与终态事件。
func dialogueRunAnchorHook(dialogue *biz.DialogueUsecase, logger *slog.Logger) aguirunner.RunHook {
	return func(ctx context.Context, run *aguirunner.Run) error {
		if run == nil || run.Input() == nil {
			return nil
		}
		anchorDialogueAnswer(dialogue, logger)(ctx, run.Input())
		return nil
	}
}

// anchorDialogueAnswer 是锚定的同步推导与异步写库（RunHook 包装的核心，
// 独立成函数以便直测——框架 Run 句柄不可在包外构造）：推导提问节点与
// resolver 同规则（forwardedProps.dialogue.nodeId 存在即用；否则仅
// user/tool 结尾的恢复路径运行按主线叶推导，外部注入的 assistant 消息
// 运行不是回答不锚定；存量无树会话跳过），身份缺失跳过（运行能到此处
// 说明 resolveUserID 已成功，缺失即装配被绕过，该轮退化为旧形态不进
// 主线视图）。
func anchorDialogueAnswer(dialogue *biz.DialogueUsecase, logger *slog.Logger) func(context.Context, *adapter.RunAgentInput) {
	return func(ctx context.Context, input *adapter.RunAgentInput) {
		if dialogue == nil || logger == nil || input == nil {
			return
		}
		if input.ThreadID == "" || input.RunID == "" {
			return
		}
		auth, ok := biz.IdentityFromContext(ctx)
		if !ok {
			return
		}
		nodeID := dialogueNodeIDFromForwardedProps(input)
		if nodeID == "" {
			if !anchorableInput(input) {
				return
			}
			derived, err := dialogue.MainlineLeafQuestion(ctx, auth, input.ThreadID)
			if err != nil {
				// 存量无树会话（NotFound）是常态路径，静默跳过；其余
				// 失败记日志，不反噬运行。
				if !errors.Is(err, biz.ErrDialogueNodeNotFound) {
					logger.WarnContext(ctx, "agent: resolve mainline leaf question failed",
						"threadId", input.ThreadID, "runId", input.RunID, "error", err)
				}
				return
			}
			nodeID = derived
		}
		threadID, runID := input.ThreadID, input.RunID
		go func() {
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), anchorWriteTimeout)
			defer cancel()
			if err := dialogue.AnchorAnswer(writeCtx, auth, threadID, nodeID, runID); err != nil {
				logger.WarnContext(writeCtx, "agent: anchor dialogue answer failed",
					"threadId", threadID, "nodeId", nodeID, "runId", runID, "error", err)
			}
		}()
	}
}

// anchorableInput 判定运行输入是否可能是某轮提问的回答：以 user/tool
// 结尾的输入（live 提问与 ack 恢复续跑）可锚定；assistant 结尾的外部
// 注入消息不是回答，不锚定。
func anchorableInput(input *adapter.RunAgentInput) bool {
	msgs := input.Messages
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	return last.Role == aguitypes.RoleUser || last.Role == aguitypes.RoleTool
}
