// toolbox.go 是工具箱（deferred 工具组）运行时启停的单一实现点。启停呈
// 「运行覆盖 > 用户级 > 缺省（启用）」三级：运行覆盖经 AG-UI forwardedProps
// （键 toolboxes，形状 {<name>: bool}）随每次运行下发，由运行选项解析器
// 写入 Invocation RuntimeState（不落库，恢复路径续跑不带 forwardedProps，
// 与思考强度同口径）；用户级经框架 session.Service 持久化
// （agent_user_states，键契约见 toolstate 包），HTTP 启停端点共用同一键值
// 契约（httpapi.SessionTools）。权限过滤器把生效值翻译成插件的目录隐去与
// 调用拦截。机制正文见 README「工具箱（deferred 工具）与启停」。
package agent

import (
	"context"

	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/plugin/toolsearch"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/session"

	"grape/internal/agent/toolstate"
)

// knowledgeToolboxName / knowledgeToolboxDescription 是知识库工具箱的
// 目录元数据：名称即启停状态键中的 <name>，描述由插件渲染进工具箱目录，
// 并随 httpapi.ToolboxView 进启停端点的清单。
const (
	knowledgeToolboxName        = "knowledge"
	knowledgeToolboxDescription = "internal knowledge base: search docs / list libraries"
)

// toolboxOverridesForwardedProp 是前端经 forwardedProps 下发的会话级覆盖
// 键，取值形状 {<name>: bool}：缺键、非对象或非布尔值视为未指定。
const toolboxOverridesForwardedProp = "toolboxes"

// toolboxOverridesRuntimeKey 是运行覆盖在 Invocation RuntimeState 中的键：
// 运行选项解析器把 forwardedProps 解析结果写入此处，权限过滤器现场读取。
// WithRuntimeState 对 RuntimeState 整体替换（非合并），链上仅本机制一处
// 使用该选项，无覆盖冲突。
const toolboxOverridesRuntimeKey = "toolbox_overrides"

// toolboxOverridesFromForwardedProps 解析本次运行的会话级覆盖：只接受
// 布尔值（未知工具名无害——过滤器只对查询名单取值），无可解析覆盖时
// 返回 nil。
func toolboxOverridesFromForwardedProps(input *adapter.RunAgentInput) map[string]bool {
	if input == nil {
		return nil
	}
	props, ok := input.ForwardedProps.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := props[toolboxOverridesForwardedProp]
	if !ok {
		return nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]bool, len(obj))
	for name, value := range obj {
		if enabled, ok := value.(bool); ok {
			out[name] = enabled
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// toolboxRunOptionResolver 在基础解析器之上追加运行覆盖：forwardedProps
// 的启停覆盖写入 RuntimeState，供权限过滤器按运行读取。base 失败原样
// 透传；无覆盖时不追加选项（RuntimeState 保持为 nil）。
func toolboxRunOptionResolver(
	base func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error),
) func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
	return func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
		opts, err := base(ctx, input)
		if err != nil {
			return nil, err
		}
		if overrides := toolboxOverridesFromForwardedProps(input); overrides != nil {
			opts = append(opts,
				framework.WithRuntimeState(map[string]any{toolboxOverridesRuntimeKey: overrides}))
		}
		return opts, nil
	}
}

// toolboxControl 是工具箱启停的读取面与用户级写面：持有骨架既有的框架
// 会话服务与 app 名（与 AG-UI / ack 同一命名空间）。
type toolboxControl struct {
	sessions session.Service
	appName  string
}

// resolveToolboxEnabled 按读取优先级解析生效值：运行覆盖（RuntimeState，
// 来自 forwardedProps）> 用户级（ListUserStates 现场读）> 缺省 true。
// 返回命中来源与是否命中（false = 均未设置，走缺省）。
func (c *toolboxControl) resolveToolboxEnabled(ctx context.Context, inv *framework.Invocation, name string) (enabled bool, source string, found bool) {
	if inv != nil {
		if overrides, ok := framework.GetRuntimeStateValue[map[string]bool](&inv.RunOptions, toolboxOverridesRuntimeKey); ok {
			if v, hit := overrides[name]; hit {
				return v, "run", true
			}
		}
		if c.sessions != nil && inv.Session != nil && inv.Session.AppName != "" && inv.Session.UserID != "" {
			states, err := c.sessions.ListUserStates(ctx, session.UserKey{
				AppName: inv.Session.AppName, UserID: inv.Session.UserID,
			})
			if err == nil {
				if v, hit := toolstate.Parse(states[toolstate.Key(name)]); hit {
					return v, "user", true
				}
			}
		}
	}
	return true, "", false
}

// setUserToolboxEnabled 写用户级启停值（无内存镜像，仅持久化）。
func (c *toolboxControl) setUserToolboxEnabled(ctx context.Context, userKey, name string, enabled bool) error {
	return c.sessions.UpdateUserState(ctx,
		session.UserKey{AppName: c.appName, UserID: userKey},
		session.StateMap{toolstate.Key(name): toolstate.Value(enabled)})
}

// resetUserToolboxEnabled 清用户级键（回落运行覆盖/缺省）。
func (c *toolboxControl) resetUserToolboxEnabled(ctx context.Context, userKey, name string) error {
	return c.sessions.DeleteUserState(ctx,
		session.UserKey{AppName: c.appName, UserID: userKey},
		toolstate.Key(name))
}

// filter 产出 toolsearch 的权限过滤器：名单内的 deferred 工具按三级解析
// 放行/拦截；名单外（preset 等不受过滤器控制的工具）恒放行。取不到
// Invocation 时 fail-closed=false（收紧，避免启停面被绕过）。
func (c *toolboxControl) filter(toolboxName string, toolNames []string) toolsearch.ToolPermissionFilter {
	deferred := make(map[string]struct{}, len(toolNames))
	for _, n := range toolNames {
		deferred[n] = struct{}{}
	}
	return func(ctx context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		inv, ok := framework.InvocationFromContext(ctx)
		for _, n := range names {
			if _, isDeferred := deferred[n]; !isDeferred {
				out[n] = true
				continue
			}
			if !ok || inv == nil {
				out[n] = false
				continue
			}
			enabled, _, _ := c.resolveToolboxEnabled(ctx, inv, toolboxName)
			out[n] = enabled
		}
		return out
	}
}
