// dialogue.go 是对话树（可重编辑提问）的运行注入点：树化会话的每次运行
// 必须携带分支 filter key，否则树内事件按默认 key 混流、上下文组装会泄
// 漏兄弟分支。注入由 RunOptionResolver 完成（每次运行必被调用，含 ack
// 恢复续跑）：forwardedProps.dialogue.nodeId 存在时按该节点推导；恢复
// 输入无 forwardedProps，按主线叶提问推导；thread 不在树表（存量会话）
// 不注入，保持框架默认行为。树化会话上节点缺失或不一致一律拒绝运行
// （fail-closed），绝不回落默认 key——空 key 由 invocation 回落 agent
// 名，会成为所有路径的祖先，一条未打标事件即泄漏进全部分支。

package agent

import (
	"context"

	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"

	"grape/internal/biz"
)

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
