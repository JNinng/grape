package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// callToolDescription 只声明用途，不出现任何具体 deferred 工具名。
const callToolDescription = "Invoke a deferred tool that discover_tools has already loaded. " +
	"Pass its exact tool_name (as returned by discover_tools) and a params object matching that tool input_schema. " +
	"If the tool is not loaded yet, call discover_tools first."

const unloadedToolErrorTemplate = `Tool %[1]q is not loaded yet. Call discover_tools with tool_names=["%[1]s"] first, then retry this call.`

// callToolInput 是 call_tool 的入参。
type callToolInput struct {
	ToolName string         `json:"tool_name"`
	Params   map[string]any `json:"params"`
}

// BlockedCall 描述一次在权限或已加载校验阶段被拒绝的 deferred 工具调用：
// 目标工具未执行，调用 ID 取自本次 call_tool 的框架执行 ctx。
type BlockedCall struct {
	ToolName   string
	ToolCallID string // 本次 call_tool 的框架工具调用 ID
	Arguments  string // 目标工具参数的 JSON 文本
	Message    string // 返回给模型的拒绝文案
}

// BlockedObserver 接收被拒绝的目标工具调用，供装配层写 status=error 的
// 工具调用终态审计行。
type BlockedObserver func(ctx context.Context, call BlockedCall)

// newCallTool 构造 call_tool：入参 schema 手写（params 是自由对象），出参
// schema 手写（真实工具结果透传，any 无法自动推导）。
func newCallTool(idx *Index) tool.Tool {
	return function.NewFunctionTool(
		idx.callTool,
		function.WithName(CallToolToolName),
		function.WithDescription(callToolDescription),
		function.WithInputSchema(&tool.Schema{
			Type:     "object",
			Required: []string{"tool_name", "params"},
			Properties: map[string]*tool.Schema{
				"tool_name": {
					Type:        "string",
					Description: "The exact name of the deferred tool to execute (as returned by discover_tools).",
				},
				"params": {
					Type:                 "object",
					Description:          "Parameters for the target tool. Must match the input_schema returned by discover_tools.",
					AdditionalProperties: true,
				},
			},
		}),
		function.WithOutputSchema(&tool.Schema{
			Type:        "object",
			Description: "Result returned by the invoked tool.",
		}),
	)
}

// callTool 按名解析已加载工具并转发参数：名字存在 → 权限允许 → 已加载。
// 拒绝文案与框架一致：未知名字与未加载含 tool_names 引导，权限拒绝不含
// （不向无权调用方透露「先加载」的线索），不新增中文工具面文案。
func (idx *Index) callTool(ctx context.Context, input callToolInput) (any, error) {
	name := strings.TrimSpace(input.ToolName)
	if name == "" {
		return map[string]any{"status": "error", "message": "tool_name is required."}, nil
	}

	target, canonical, isDeferred, errResp := idx.resolveCallToolTarget(name)
	if errResp != nil {
		return errResp, nil
	}
	if errResp := idx.checkCallToolGuardrails(ctx, canonical, isDeferred); errResp != nil {
		idx.reportBlocked(ctx, canonical, input.Params, errResp)
		return errResp, nil
	}
	return idx.invokeResolvedTool(ctx, target, canonical, input.Params)
}

// reportBlocked 把被拒绝的目标工具调用交给观察面（未配置即跳过）。参数
// 序列化失败按空对象留痕：拒绝原因与工具名已足以构成终态行。
func (idx *Index) reportBlocked(ctx context.Context, toolName string, params map[string]any, errResp map[string]any) {
	if idx.blockedObserver == nil {
		return
	}
	message, _ := errResp["message"].(string)
	rawArgs, err := json.Marshal(params)
	if err != nil || params == nil {
		rawArgs = []byte("{}")
	}
	callID, _ := tool.ToolCallIDFromContext(ctx)
	idx.blockedObserver(ctx, BlockedCall{
		ToolName:   toolName,
		ToolCallID: callID,
		Arguments:  string(rawArgs),
		Message:    message,
	})
}

// resolveCallToolTarget 把调用方名字解析为索引中的规范名与工具实例。
func (idx *Index) resolveCallToolTarget(name string) (tool.Tool, string, bool, map[string]any) {
	idx.mu.RLock()
	canonical, known := idx.nameByLower[strings.ToLower(name)]
	var target tool.Tool
	if known {
		target = idx.toolsByName[canonical]
	}
	_, isDeferred := idx.deferredNames[canonical]
	idx.mu.RUnlock()
	if !known || target == nil {
		return nil, "", false, map[string]any{
			"status":  "error",
			"message": fmt.Sprintf("Unknown tool %q. Use discover_tools to find the correct tool name.", name),
		}
	}
	return target, canonical, isDeferred, nil
}

// checkCallToolGuardrails 执行权限与已加载校验。preset 工具跳过两者（它们
// 本就直连下发）。
func (idx *Index) checkCallToolGuardrails(ctx context.Context, canonical string, isDeferred bool) map[string]any {
	if !isDeferred {
		return nil
	}
	// 权限先于已加载校验：不向无权调用方透露「先加载」的线索。
	if idx.permissionFilter != nil {
		if allowed := idx.permissionFilter(ctx, []string{canonical}); !allowed[canonical] {
			logWarn(ctx, "[discovery] call_tool blocked due to permission: %s", canonical)
			return map[string]any{
				"status":  "error",
				"message": fmt.Sprintf("You do not have permission to use the %q tool.", canonical),
			}
		}
	}
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil {
		return map[string]any{
			"status":  "error",
			"message": fmt.Sprintf(unloadedToolErrorTemplate, canonical),
		}
	}
	for _, n := range idx.loadDiscoveredTools(ctx, inv) {
		if n == canonical {
			return nil
		}
	}
	logWarn(ctx, "[discovery] call_tool on unloaded deferred tool: %s", canonical)
	return map[string]any{
		"status":  "error",
		"message": fmt.Sprintf(unloadedToolErrorTemplate, canonical),
	}
}

// invokeResolvedTool 把 params 序列化后交给 CallableTool 执行；真实工具结果
// 原样透传（审计 wrapper 也在 CallableTool 形状内）。
func (idx *Index) invokeResolvedTool(ctx context.Context, target tool.Tool, canonical string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	rawArgs, err := json.Marshal(params)
	if err != nil {
		return map[string]any{
			"status":  "error",
			"message": fmt.Sprintf("Failed to encode params: %v", err),
		}, nil
	}
	callable, ok := target.(tool.CallableTool)
	if !ok {
		return map[string]any{
			"status":  "error",
			"message": fmt.Sprintf("Tool %q is not callable.", canonical),
		}, nil
	}
	return callable.Call(ctx, rawArgs)
}
