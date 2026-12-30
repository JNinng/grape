// dialogue.go 是对话树（可重编辑提问）的运行注入点：树化会话的每次运行
// 必须携带分支 filter key，否则树内事件按默认 key 混流、上下文组装会泄
// 漏兄弟分支。注入由 RunOptionResolver 完成（每次运行必被调用，含 ack
// 恢复续跑）：
//
//   - live 路径：forwardedProps.dialogue.nodeId 存在时按该节点经
//     ResolveFilterKey 推导——节点必须在线上（live 运行只能从主线发起，
//     客户端指到不在主线上的提问即拒绝）；
//   - 恢复路径（ack 恢复续跑，无 forwardedProps、以 user/tool 结尾）：按
//     工具调用归属推导——续跑输入末尾 tool 消息的 ToolCallID 发生于被中
//     断的那轮运行（R1），在树里找 R1 锚定的 A 行、其父提问即被承接的
//     Q，按 Q 的父链构造 key（= 该轮原始运行的 key）。被中断轮可能已被
//     切出主线或不再是主线叶，按主线叶猜会拿到兄弟分支的 key，框架事件
//     过滤的双向前缀匹配下两轮互不可见、已执行工具的结果回填不上；推导
//     不出（track 读不到、找不到该调用、R1 没有 A 行等）回落主线叶推导
//     并记 Warn；
//   - thread 不在树表（存量会话）不注入，保持框架默认行为；
//   - taskrun 唤醒运行（RunID 以 taskresult- 开头，回送器注入的任务结果
//     提示）直接走主线叶推导、锚定跳过——归属推导对它必然失败，先试只
//     会各多记一条 Warn（行为不变，见 isTaskRunWakeInput）。
//
// 树化会话上推导失败一律拒绝运行（fail-closed），绝不回落空 key 或默认
// key——空 key 由 invocation 回落 agent 名，会成为所有路径的祖先，一条未
// 打标事件即泄漏进全部分支。
//
// 本文件还承载回答行锚定（RunHook）：运行启动后把 runId 异步锚定在提问
// 的 A 行（幂等），使主线快照按运行边界收拢本轮消息——客户端中途离开
// （刷新/断连）不影响该轮进入主线视图，输出经 /dialogue/history 跟流
// 恢复。锚定目标与 key 推导同规则：live 锚 forwardedProps 指向的提问；
// 恢复续跑按归属锚到被承接轮次的提问——该轮已有 A 行则撞部分唯一索引按
// 幂等吞掉（A 行保留原始 runId，覆盖会让中断前那段——包括用户批准的那
// 次工具调用——反而消失），续跑段的消息由历史收集侧按工具调用关联归属
// 到该轮（见 httpapi/dialogue_history.go 的 resumeRunIDsOf）；回落路径
// 上主线叶是从未运行的提问（无 A 行）时不锚定——续跑承接的是别的轮次，
// 不可能是这个提问的回答。

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"

	"grape/internal/agent/identity"
	"grape/internal/biz"
)

// anchorWriteTimeout 限定单次锚定写库的时长：锚定是旁路旁注（失败不反
// 噬运行），超时即放弃并记日志。
const anchorWriteTimeout = 10 * time.Second

// dialogueForwardedProp 是前端经 AG-UI forwardedProps 下发的对话树键：
// 形状 {dialogue: {nodeId: <提问节点 ID>}}。
const dialogueForwardedProp = "dialogue"

// aguiTrackName 是 AG-UI track 事件的轨道标识（框架 track.TrackAGUI，
// 常量在其 internal 包内，此处按值对齐）。
const aguiTrackName = session.Track("agui")

// trackEventReader 是会话存储的轨道读取能力（框架 session/postgres 已
// 实现；以本地接口声明，装配期运行时断言，不引入框架 internal 依赖）。
// 与 httpapi 的同名接口同形——子包不反向 import 根包，两包各自声明。
type trackEventReader interface {
	GetTrackEvents(ctx context.Context, key session.Key, track session.Track, opts ...session.Option) (*session.TrackEvents, error)
}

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

// dialogueRunOptionResolver 在基础解析器之上追加分支 filter key：树化会
// 话按 live（forwardedProps 节点）或恢复路径（工具调用归属推导，见文件
// 头）推导 key 并以 agent.WithEventFilterKey 注入；非树会话保持框架默认
// 行为。dialogue 为 nil（测试装配、未启用对话树）时原样透传。推导失败
// 即拒绝本次运行。
func dialogueRunOptionResolver(
	dialogue *biz.DialogueUsecase,
	tracks trackEventReader,
	appName string,
	logger *slog.Logger,
	base func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error),
) func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
	return func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
		if dialogue == nil || input == nil {
			return base(ctx, input)
		}
		if logger == nil {
			logger = slog.Default()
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
		// 恢复路径形态（user/tool 结尾）优先按工具调用归属推导；taskrun
		// 唤醒运行（无 forwardedProps、以 user 结尾，形态同恢复续跑但归
		// 属推导必然失败——见 isTaskRunWakeInput）与 assistant 结尾的外部
		// 注入运行直接走主线叶推导（既有行为不变）。推导不出回落主线叶
		// 推导并记 Warn，回落本身失败仍拒绝运行（fail-closed）。
		if !isTaskRunWakeInput(input) && anchorableInput(input) {
			if key, err := resumeBranchKey(ctx, dialogue, tracks, auth, appName, input); err == nil {
				opts, err := base(ctx, input)
				if err != nil {
					return nil, err
				}
				return append(opts, framework.WithEventFilterKey(key)), nil
			} else {
				logger.WarnContext(ctx, "agent: derive resume branch key failed, falling back to mainline leaf",
					"threadId", input.ThreadID, "runId", input.RunID, "error", err)
			}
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

// resumeBranchKey 推导恢复续跑的分支 key：按工具调用归属找到被承接轮次
// 的提问，再按其父链构造 key（与该轮原始运行的 key 一致，见
// biz.ParentChainFilterKey）。
func resumeBranchKey(ctx context.Context, dialogue *biz.DialogueUsecase, tracks trackEventReader, auth biz.Identity, appName string, input *adapter.RunAgentInput) (string, error) {
	qNodeID, err := resumeSourceQuestion(ctx, dialogue, tracks, auth, appName, input.ThreadID, resumeInputToolCallID(input))
	if err != nil {
		return "", err
	}
	return dialogue.ParentChainFilterKey(ctx, auth, appName, input.ThreadID, qNodeID)
}

// resumeSourceQuestion 按工具调用归属推导被承接轮次的提问节点：track 中
// 发出该调用的运行（R1）的 A 行父节点即被承接的提问。任一环节推导不出
// 即错误（调用方回落主线叶推导并记 Warn）。
func resumeSourceQuestion(ctx context.Context, dialogue *biz.DialogueUsecase, tracks trackEventReader, auth biz.Identity, appName, threadID, toolCallID string) (string, error) {
	if toolCallID == "" {
		return "", errors.New("agent: resume input carries no tool call id")
	}
	if tracks == nil {
		return "", errors.New("agent: session store does not expose track events")
	}
	userKey, err := identity.UserKeyFromContext(ctx)
	if err != nil {
		return "", err
	}
	events, err := tracks.GetTrackEvents(ctx, session.Key{AppName: appName, UserID: userKey, SessionID: threadID}, aguiTrackName)
	if err != nil {
		return "", fmt.Errorf("agent: load track events: %w", err)
	}
	runID := resumeSourceRun(events.Events, toolCallID)
	if runID == "" {
		return "", errors.New("agent: tool call not found in track events")
	}
	question, err := dialogue.QuestionByRunID(ctx, auth, threadID, runID)
	if err != nil {
		return "", err
	}
	return question.NodeID, nil
}

// resumeSourceRun 在 track 事件流里找发出 toolCallID 的运行（R1）：按
// RUN_STARTED 与终态事件划分运行段，TOOL_CALL_START 所在段即归属运行；
// 同 id 多次出现取最后一段（与历史侧 resumeRunIDsOf 的归属口径一致）。
// 找不到返回空串。
func resumeSourceRun(events []session.TrackEvent, toolCallID string) string {
	if len(events) == 0 || toolCallID == "" {
		return ""
	}
	owner := ""
	current := ""
	for _, trackEvent := range events {
		if len(trackEvent.Payload) == 0 {
			continue
		}
		evt, err := aguievents.EventFromJSON(trackEvent.Payload)
		if err != nil {
			continue
		}
		switch e := evt.(type) {
		case *aguievents.RunStartedEvent:
			current = e.RunID()
		case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
			current = ""
		case *aguievents.ToolCallStartEvent:
			if current != "" && e.ToolCallID == toolCallID {
				owner = current
			}
		}
	}
	return owner
}

// resumeInputToolCallID 取恢复形态输入末尾 tool 消息的 ToolCallID（ack
// 恢复续跑的确认 ID 即被中断运行里待确认的工具调用 ID，网关不改写）：
// 仅在无 forwardedProps 的分支调用；末尾是 user 或 ToolCallID 为空时返
// 回空串（无可归属的调用，推导不出）。
func resumeInputToolCallID(input *adapter.RunAgentInput) string {
	if input == nil || len(input.Messages) == 0 {
		return ""
	}
	last := input.Messages[len(input.Messages)-1]
	if last.Role != aguitypes.RoleTool {
		return ""
	}
	return last.ToolCallID
}

// dialogueRunAnchorHook 返回回答行锚定 RunHook：运行启动后（框架在
// register 成功、用户消息与 RUN_STARTED 落 track 之后触发）把本次运行
// 的 runId 异步锚定到提问的 A 行，主线快照据此把本轮消息划进主线视图。
// 锚定为旁路旁注：幂等（A 行已存在即成功）、失败只记日志，绝不反噬
// 运行；hook 本身同步返回，写库在独立 goroutine（限时 detached ctx）
// 中执行，不阻塞运行事件循环与终态事件。
func dialogueRunAnchorHook(dialogue *biz.DialogueUsecase, tracks trackEventReader, appName string, logger *slog.Logger) aguirunner.RunHook {
	return func(ctx context.Context, run *aguirunner.Run) error {
		if run == nil || run.Input() == nil {
			return nil
		}
		anchorDialogueAnswer(dialogue, tracks, appName, logger)(ctx, run.Input())
		return nil
	}
}

// anchorDialogueAnswer 是锚定的同步推导与异步写库（RunHook 包装的核心，
// 独立成函数以便直测——框架 Run 句柄不可在包外构造）：推导提问节点与
// resolver 同规则——forwardedProps.dialogue.nodeId 存在即用；恢复路径
// （user/tool 结尾）先按工具调用归属锚到被承接轮次的提问，推导不出回落
// 主线叶推导（叶为未运行的提问时不锚定，见锚定防护），外部注入的
// assistant 消息运行不是回答不锚定；存量无树会话跳过。身份缺失跳过
// （运行能到此处说明 resolveUserID 已成功，缺失即装配被绕过，该轮退化
// 为旧形态不进主线视图）。
func anchorDialogueAnswer(dialogue *biz.DialogueUsecase, tracks trackEventReader, appName string, logger *slog.Logger) func(context.Context, *adapter.RunAgentInput) {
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
		if nodeID := dialogueNodeIDFromForwardedProps(input); nodeID != "" {
			anchorAsync(dialogue, logger, ctx, auth, input.ThreadID, nodeID, input.RunID)
			return
		}
		if !anchorableInput(input) {
			return
		}
		// taskrun 唤醒运行是任务结果提示而非回答：跳过锚定——归属推导对
		// 它必然失败，回落主线叶会把唤醒 runId 错锚在主线叶提问的 A 行上。
		if isTaskRunWakeInput(input) {
			return
		}
		// 存量无树会话没有归属可推导：直接跳过（不增加任何读取）；树查
		// 询故障记日志（与回落路径的查询失败同等可见），不反噬运行。
		has, err := dialogue.ThreadHasTree(ctx, auth, input.ThreadID)
		if err != nil {
			logger.WarnContext(ctx, "agent: resolve dialogue tree presence failed",
				"threadId", input.ThreadID, "runId", input.RunID, "error", err)
			return
		}
		if !has {
			return
		}
		// 恢复路径：按工具调用归属锚到被承接轮次的提问；该轮已有 A 行则
		// 冲突按幂等吞掉。推导不出回落主线叶推导并记 Warn。
		qNodeID, err := resumeSourceQuestion(ctx, dialogue, tracks, auth, appName, input.ThreadID, resumeInputToolCallID(input))
		if err == nil {
			anchorAsync(dialogue, logger, ctx, auth, input.ThreadID, qNodeID, input.RunID)
			return
		}
		logger.WarnContext(ctx, "agent: resolve resume source question failed, falling back to mainline leaf",
			"threadId", input.ThreadID, "runId", input.RunID, "error", err)
		leaf, err := dialogue.MainlineLeaf(ctx, auth, input.ThreadID)
		if err != nil {
			// 树查询失败记日志（NotFound 已被上方 has 树检查排除），不反
			// 噬运行。
			logger.WarnContext(ctx, "agent: resolve mainline leaf question failed",
				"threadId", input.ThreadID, "runId", input.RunID, "error", err)
			return
		}
		if leaf.Kind != biz.DialogueNodeKindAnswer || leaf.ParentID == "" {
			// 锚定防护：主线叶是从未运行的提问（Q 而非 A）时，续跑承接
			// 的是别的轮次、不可能是这个提问的回答，不锚定（避免把续跑
			// 的 runId 写在从未运行轮次的 A 行上）。
			return
		}
		anchorAsync(dialogue, logger, ctx, auth, input.ThreadID, leaf.ParentID, input.RunID)
	}
}

// anchorAsync 异步执行一次锚定写库（限时 detached ctx，失败只记日志）。
func anchorAsync(dialogue *biz.DialogueUsecase, logger *slog.Logger, ctx context.Context, auth biz.Identity, threadID, nodeID, runID string) {
	go func() {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), anchorWriteTimeout)
		defer cancel()
		if err := dialogue.AnchorAnswer(writeCtx, auth, threadID, nodeID, runID); err != nil {
			logger.WarnContext(writeCtx, "agent: anchor dialogue answer failed",
				"threadId", threadID, "nodeId", nodeID, "runId", runID, "error", err)
		}
	}()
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

// isTaskRunWakeInput 判定输入是否为子 agent 任务结果的唤醒运行（回送器
// 注入，RunID 以 taskRunWakeRunIDPrefix 开头，见 taskrun.go 常量契约）：
// 它没有 forwardedProps、以 user 消息结尾，形态与 ack 恢复续跑同形，但
// 不归属任何提问——归属推导对它必然失败，两处先试只会各多记一条 Warn。
func isTaskRunWakeInput(input *adapter.RunAgentInput) bool {
	return input != nil && strings.HasPrefix(input.RunID, taskRunWakeRunIDPrefix)
}
