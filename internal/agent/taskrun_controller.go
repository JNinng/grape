// taskrun_controller.go 是框架 taskrun 控制面的 grape 包装（实现
// taskrun.Controller，内层是 *inprocess.Service）：Get / Cancel / Wait /
// List / Spawn 校验共用同一分支可见性规则（归属 + 主线分支 key 命中，
// fail-closed，不可见一律 ErrRunNotFound）；Spawn 现场合成子运行事实——
// 分支 key（显式 Metadata 或调用 ctx 的 filter key）、身份 RunContext、
// 走 stack 同一 resolver 链的 RunOptions（ack 策略 / 按租户模型 / 思考
// 强度 / 工具箱覆盖）、超时缺省与 Metadata 三键、id / 子会话 / 请求 id
// 预指派（与框架 markRunning 生成形态同形，Spawn 返回视图当场回填）；带
// 内消费——Get / Wait 读到终态即销回送锚点（父已拿到结果，不再唤醒）。
// Redispatch（按钮端点入口）与 redispatchAwareSpawnTool（对话内
// redispatch_of 重派装饰器）共用 redispatchRequest 构造派生请求。

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"grape/internal/agent/httpapi"
	"grape/internal/agent/identity"
	"grape/internal/biz"

	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// start_task_run 参数名（与框架 tool/taskrun 的常量逐一一致，框架侧未导出）。
const (
	spawnArgTask           = "task"
	spawnArgAgentName      = "agent_name"
	spawnArgTimeoutSeconds = "timeout_seconds"
	// spawnArgRedispatchOf 是装饰器追加的可选参数：对话内重派的原任务 id。
	spawnArgRedispatchOf = "redispatch_of"
)

// childSessionIDPrefix / requestIDPrefix 是框架 markRunning 的子会话与请
// 求 id 生成形态（taskrun:<runID>:<unixnano>，框架侧常量未导出，预指派须
// 与之同形才能无缝替换框架生成）。
const (
	childSessionIDPrefix = "taskrun:"
	requestIDPrefix      = "taskrun:"
)

// inBandConsumer 是带内消费的窄接口：*returnDeliverer 满足。接口化便于
// 测试注入替身。语义：父运行已经直接读到终态结果（wait_task_run / 同步
// 模式 / 终态 get_task_run），销锚点、不唤醒、不发卡片。
type inBandConsumer interface {
	consumeInBand(ctx context.Context, auth biz.Identity, run taskrunruntime.Run)
}

// branchController 是框架控制面的包装。
type branchController struct {
	inner      taskrunruntime.Controller // *inprocess.Service
	dialogue   branchKeySource           // nil = 未启用对话树
	appName    string
	resolve    func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) // stack 的同一 resolver 链；nil 跳过
	runTimeout time.Duration                                                                          // 子运行超时缺省（与主运行同界）
	returns    inBandConsumer                                                                         // 带内消费；nil 跳过
	// newID / nowFunc 生成 id 与预指派时刻；注入替身保证测试确定性。
	newID   func() string
	nowFunc func() time.Time
	logger  *slog.Logger
}

var (
	_ taskrunruntime.Controller = (*branchController)(nil)
	_ inBandConsumer            = (*returnDeliverer)(nil)
	// returnDeliverer 同时满足 httpapi 消费侧声明的 TaskReturner（本包已
	// import httpapi 供 stack 装配，无回边）。
	_ httpapi.TaskReturner = (*returnDeliverer)(nil)
)

// newBranchController 构造控制面包装；logger 为 nil 时回落 slog.Default()。
func newBranchController(
	inner taskrunruntime.Controller,
	dialogue branchKeySource,
	appName string,
	resolve func(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error),
	runTimeout time.Duration,
	returns inBandConsumer,
	logger *slog.Logger,
) *branchController {
	if logger == nil {
		logger = slog.Default()
	}
	if isTypedNil(dialogue) {
		dialogue = nil
	}
	if isTypedNil(returns) {
		returns = nil
	}
	return &branchController{
		inner:      inner,
		dialogue:   dialogue,
		appName:    appName,
		resolve:    resolve,
		runTimeout: runTimeout,
		returns:    returns,
		newID:      uuid.NewString,
		nowFunc:    time.Now,
		logger:     logger,
	}
}

// Spawn 实现 Controller：先按可见性规则补齐并校验请求，再透传内层，最后
// 把预指派的子会话 / 请求 id 回填进返回视图（框架视图在 markRunning 之前，
// 这两字段尚未落值）。
func (c *branchController) Spawn(ctx context.Context, req taskrunruntime.SpawnRequest) (taskrunruntime.Run, error) {
	if err := c.enrichSpawn(ctx, &req); err != nil {
		return taskrunruntime.Run{}, err
	}
	run, err := c.inner.Spawn(ctx, req)
	if err != nil {
		return taskrunruntime.Run{}, err
	}
	run.ChildSessionID = req.ChildSessionID
	run.RequestID = req.RequestID
	return run, nil
}

// List 实现 Controller：内层全量后按可见性过滤（每条独立判定归属与分支
// 命中，同父会话的 key 集缓存一次查询）；身份缺失 fail-closed，key 集查
// 询失败错误透传。
func (c *branchController) List(ctx context.Context, filter taskrunruntime.ListFilter) ([]taskrunruntime.Run, error) {
	runs, err := c.inner.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	auth, userKey, err := c.ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]taskrunruntime.Run, 0, len(runs))
	keysCache := make(map[string]map[string]bool)
	for i := range runs {
		run := &runs[i]
		if run.OwnerUserID != userKey {
			continue
		}
		keys, cached := keysCache[run.ParentSessionID]
		if !cached {
			keys, err = c.keysFor(ctx, auth, run.ParentSessionID)
			if err != nil {
				return nil, err
			}
			keysCache[run.ParentSessionID] = keys
		}
		if visibleOnMainline(run.Metadata[taskRunMetadataBranchKey], keys) {
			out = append(out, *run)
		}
	}
	return out, nil
}

// Get 实现 Controller：内层读取 → 可见性 → 终态带内消费。所有 id 查询
// 类工具（get / cancel / wait / transcript）都先经 controller.Get，可见
// 性在此一处收口。
func (c *branchController) Get(ctx context.Context, runID string) (*taskrunruntime.Run, error) {
	run, err := c.inner.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	auth, ok, err := c.visible(ctx, run)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, taskrunruntime.ErrRunNotFound
	}
	c.consumeIfTerminal(ctx, auth, run)
	return run, nil
}

// Cancel 实现 Controller：可见性先行，不消费（取消后的终态由 Observer 正
// 常回送）。
func (c *branchController) Cancel(ctx context.Context, runID string) (*taskrunruntime.Run, bool, error) {
	run, err := c.inner.Get(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	ok, err := c.checkVisible(ctx, run)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, taskrunruntime.ErrRunNotFound
	}
	return c.inner.Cancel(ctx, runID)
}

// Wait 实现 Controller：可见性先行，阻塞到终态返回后带内消费。
func (c *branchController) Wait(ctx context.Context, runID string) (*taskrunruntime.Run, error) {
	run, err := c.inner.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	auth, ok, err := c.visible(ctx, run)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, taskrunruntime.ErrRunNotFound
	}
	final, err := c.inner.Wait(ctx, runID)
	if err != nil {
		return nil, err
	}
	c.consumeIfTerminal(ctx, auth, final)
	return final, nil
}

// Redispatch 是按钮重派端点的入口：以传入身份成立后走 Get（可见性 + 终
// 态带内消费——重派即取代原任务的回送），非终态与不可见同形
// ErrRunNotFound（端点统一 404，不泄露状态），再以 redispatchRequest 构
// 造派生请求走 Spawn（enrichSpawn 现场重建子会话 / RunOptions / RunContext）。
func (c *branchController) Redispatch(ctx context.Context, auth biz.Identity, runID string) (taskrunruntime.Run, error) {
	ctx = biz.WithIdentity(ctx, auth)
	original, err := c.Get(ctx, runID)
	if err != nil {
		return taskrunruntime.Run{}, err
	}
	if !original.Status.IsTerminal() {
		return taskrunruntime.Run{}, taskrunruntime.ErrRunNotFound
	}
	return c.Spawn(ctx, c.redispatchRequest(*original))
}

// visible 是统一可见性判定：返回通过校验的身份（带内消费要用）与是否可
// 见。身份缺失 fail-closed；key 集查询失败错误透传；归属不符与分支不可
// 见一律 ErrRunNotFound（不区分不存在与不可见）。
func (c *branchController) visible(ctx context.Context, run *taskrunruntime.Run) (biz.Identity, bool, error) {
	auth, userKey, err := c.ownerOf(ctx)
	if err != nil {
		return biz.Identity{}, false, err
	}
	if run == nil || run.OwnerUserID != userKey {
		return auth, false, taskrunruntime.ErrRunNotFound
	}
	keys, err := c.keysFor(ctx, auth, run.ParentSessionID)
	if err != nil {
		return biz.Identity{}, false, err
	}
	if !visibleOnMainline(run.Metadata[taskRunMetadataBranchKey], keys) {
		return auth, false, taskrunruntime.ErrRunNotFound
	}
	return auth, true, nil
}

// checkVisible 是只判定不取身份的可见性校验（Cancel 用）。
func (c *branchController) checkVisible(ctx context.Context, run *taskrunruntime.Run) (bool, error) {
	_, ok, err := c.visible(ctx, run)
	return ok, err
}

// ownerOf 取调用身份并编码为 userKey；身份缺失 fail-closed
// ErrRunNotFound，编码失败错误透传。
func (c *branchController) ownerOf(ctx context.Context) (biz.Identity, string, error) {
	auth, ok := biz.IdentityFromContext(ctx)
	if !ok {
		return biz.Identity{}, "", taskrunruntime.ErrRunNotFound
	}
	userKey, err := identity.EncodeUserKey(auth.TenantID, auth.UserID)
	if err != nil {
		return biz.Identity{}, "", fmt.Errorf("agent: encode taskrun owner: %w", err)
	}
	return auth, userKey, nil
}

// keysFor 取父会话的主线分支 key 集：dialogue 为 nil（未启用对话树）视为
// 空集且不报错，查询失败原样透传。
func (c *branchController) keysFor(ctx context.Context, auth biz.Identity, parentSessionID string) (map[string]bool, error) {
	if c.dialogue == nil {
		return map[string]bool{}, nil
	}
	return c.dialogue.MainlineFilterKeys(ctx, auth, c.appName, parentSessionID)
}

// consumeIfTerminal 在终态视图上执行带内消费（returns 未装配或非终态跳
// 过；重复消费由锚点认领的原子性幂等吸收）。
func (c *branchController) consumeIfTerminal(ctx context.Context, auth biz.Identity, run *taskrunruntime.Run) {
	if c.returns == nil || run == nil || !run.Status.IsTerminal() {
		return
	}
	c.returns.consumeInBand(ctx, auth, *run)
}

// enrichSpawn 按 grape 口径补齐并校验 SpawnRequest（req 为调用方副本，
// 原地改写）：① 身份必须成立；② 分支 key 取显式 Metadata（按钮 / 重派
// 路径）或调用 ctx 的 filter key，都没有即拒绝，随后按可见性规则校验该
// key 对父会话可见（端点过滤不被信任为唯一防线）；③ 预指派 id / 子会话 /
// 请求 id（与框架 markRunning 生成形态同形，子会话 ack 策略得以预建）；
// ④ RunContext 种身份（框架会话存储每条语句要求身份成立）；⑤ 以父运行
// 的 forwardedProps（去掉 dialogue 键、不改原 map）合成子运行输入走
// stack 同一 resolver 链，结果追加在调用方 RunOptions 之后；⑥ 超时缺省
// 落 runTimeout，Metadata 保证非 nil 并写 branch_key / timeout_seconds /
// redispatched_from（血缘已有显式值则保留）；⑦ OwnerUserID 兜底补齐。
func (c *branchController) enrichSpawn(ctx context.Context, req *taskrunruntime.SpawnRequest) error {
	auth, ok := biz.IdentityFromContext(ctx)
	if !ok {
		return fmt.Errorf("agent: spawn task run: %w", identity.ErrMissingIdentity)
	}
	userKey, err := identity.EncodeUserKey(auth.TenantID, auth.UserID)
	if err != nil {
		return fmt.Errorf("agent: encode taskrun owner: %w", err)
	}

	key := strings.TrimSpace(req.Metadata[taskRunMetadataBranchKey])
	if key == "" {
		if inv, invOK := framework.InvocationFromContext(ctx); invOK && inv != nil {
			key = strings.TrimSpace(inv.GetEventFilterKey())
		}
	}
	if key == "" {
		return errors.New("agent: spawn task run: no branch key available")
	}
	keys, err := c.keysFor(ctx, auth, req.ParentSessionID)
	if err != nil {
		return err
	}
	if !visibleOnMainline(key, keys) {
		return taskrunruntime.ErrRunNotFound
	}

	if strings.TrimSpace(req.ID) == "" {
		req.ID = c.newID()
	} else {
		req.ID = strings.TrimSpace(req.ID)
	}
	now := c.nowFunc()
	if strings.TrimSpace(req.ChildSessionID) == "" {
		req.ChildSessionID = fmt.Sprintf("%s%s:%d", childSessionIDPrefix, req.ID, now.UnixNano())
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = fmt.Sprintf("%s%s:%d", requestIDPrefix, req.ID, now.UnixNano())
	}

	if req.RunContext != nil {
		prev := req.RunContext
		req.RunContext = func(child context.Context) context.Context {
			return biz.WithIdentity(prev(child), auth)
		}
	} else {
		req.RunContext = func(child context.Context) context.Context {
			return biz.WithIdentity(child, auth)
		}
	}

	if c.resolve != nil {
		in := &adapter.RunAgentInput{ThreadID: req.ChildSessionID}
		// props 单独赋值：typed-nil map 直接塞进 any 会变成非 nil 接口。
		if props := childPropsOfInput(runInputOf(ctx)); props != nil {
			in.ForwardedProps = props
		}
		opts, err := c.resolve(ctx, in)
		if err != nil {
			return err
		}
		req.RunOptions = append(req.RunOptions, opts...)
	}

	if req.Timeout <= 0 {
		req.Timeout = c.runTimeout
	}
	if req.Metadata == nil {
		req.Metadata = make(map[string]string)
	}
	req.Metadata[taskRunMetadataBranchKey] = key
	req.Metadata[taskRunMetadataTimeoutSeconds] = strconv.FormatInt(int64(req.Timeout/time.Second), 10)
	if _, exists := req.Metadata[taskRunMetadataRedispatchedFrom]; !exists {
		if lineage := taskRunLineageFromContext(ctx); lineage != "" {
			req.Metadata[taskRunMetadataRedispatchedFrom] = lineage
		}
	}
	if strings.TrimSpace(req.OwnerUserID) == "" {
		req.OwnerUserID = userKey
	}
	return nil
}

// runInputOf 取父运行（aguirunner.RunFromContext 命中时）的输入；无运行
// 时返回 nil。
func runInputOf(ctx context.Context) *adapter.RunAgentInput {
	run, ok := aguirunner.RunFromContext(ctx)
	if !ok || run == nil {
		return nil
	}
	return run.Input()
}

// childPropsOfInput 取运行输入的 forwardedProps 副本并去掉 dialogue 键
// （对话树分支只在父会话成立，子会话由 resolver 按自身会话判定；绝不改
// 写原 map）。无输入或无对象形态 props 返回 nil。独立成纯函数：框架 Run
// 句柄不可在包外构造出带输入的实例，直测落在这一层。
func childPropsOfInput(input *adapter.RunAgentInput) map[string]any {
	if input == nil {
		return nil
	}
	src, ok := input.ForwardedProps.(map[string]any)
	if !ok {
		return nil
	}
	props := make(map[string]any, len(src))
	for k, v := range src {
		if k == dialogueForwardedProp {
			continue
		}
		props[k] = v
	}
	if len(props) == 0 {
		return nil
	}
	return props
}

// redispatchRequest 从原任务构造派生请求：新 id、沿用归属 / 会话 / 任务
// 事实，Timeout 取原 Metadata 的 timeout_seconds（缺省 0 → enrich 时落
// runTimeout），Metadata 恰两键（branch_key 沿用 + redispatched_from 指
// 向原任务）；不指定 ChildSessionID（默认开新子会话），RunOptions /
// RunContext 由 enrichSpawn 现场重建——端点与对话内装饰器两条入口共用。
func (c *branchController) redispatchRequest(original taskrunruntime.Run) taskrunruntime.SpawnRequest {
	return taskrunruntime.SpawnRequest{
		ID:              c.newID(),
		OwnerUserID:     original.OwnerUserID,
		ParentSessionID: original.ParentSessionID,
		ParentAppName:   original.ParentAppName,
		AppName:         original.AppName,
		AgentName:       original.AgentName,
		Task:            original.Task,
		Timeout:         time.Duration(metadataTimeoutSeconds(original.Metadata)) * time.Second,
		Metadata: map[string]string{
			taskRunMetadataBranchKey:        original.Metadata[taskRunMetadataBranchKey],
			taskRunMetadataRedispatchedFrom: original.ID,
		},
	}
}

// metadataTimeoutSeconds 解析 Metadata 的 timeout_seconds（int 秒）；缺
// 失、非正数或非法值返回 0（调用方按缺省超时处理）。
func metadataTimeoutSeconds(metadata map[string]string) int {
	raw := strings.TrimSpace(metadata[taskRunMetadataTimeoutSeconds])
	if raw == "" {
		return 0
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return 0
	}
	return secs
}

// redispatchAwareSpawnTool 是框架 start_task_run 的薄装饰器：声明上追
// 加可选 redispatch_of（required 列表不动），调用上把「重派」折叠为对框
// 架工具的补参调用——可见性经包装 Controller 收口，缺省字段从原任务补
// 齐（task 框架必填必须补），血缘经 ctx 传给 enrichSpawn 落
// Metadata.redispatched_from。无 redispatch_of 的调用逐字节原样委托。
type redispatchAwareSpawnTool struct {
	inner  tool.CallableTool
	ctrl   taskrunruntime.Controller
	logger *slog.Logger
}

var _ tool.CallableTool = (*redispatchAwareSpawnTool)(nil)

// newRedispatchAwareSpawnTool 构造装饰器；内层不是 CallableTool 形状时
// 原样透传（框架六件均为 CallableTool，该分支只作装配防御）。
func newRedispatchAwareSpawnTool(inner tool.Tool, ctrl taskrunruntime.Controller, logger *slog.Logger) tool.Tool {
	callable, ok := inner.(tool.CallableTool)
	if !ok {
		return inner
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &redispatchAwareSpawnTool{inner: callable, ctrl: ctrl, logger: logger}
}

// Declaration 克隆框架声明并追加可选 redispatch_of；required 列表保持
// 不变（task 仍必填——装饰器在 Call 中按原任务补齐）。深拷贝避免与内层
// 共享 schema 节点。
func (t *redispatchAwareSpawnTool) Declaration() *tool.Declaration {
	decl := cloneToolDeclaration(t.inner.Declaration())
	if decl == nil {
		return nil
	}
	if decl.InputSchema == nil {
		decl.InputSchema = &tool.Schema{Type: "object"}
	}
	if decl.InputSchema.Properties == nil {
		decl.InputSchema.Properties = make(map[string]*tool.Schema)
	}
	decl.InputSchema.Properties[spawnArgRedispatchOf] = &tool.Schema{
		Type:        "string",
		Description: "Original task id; when set, reuse its task/agent/timeout and record derivation.",
	}
	return decl
}

// setController 晚绑定控制面（装配层先以 nil controller 构造装饰器进入
// 工具清单——顺序上必须早于 audit wrapper 才能进 preset 与 ack 静态工具
// 集——controller 就绪后回填，见 stack.go 装配序）。调用期判定 nil 并
// 拒绝重派，绑定前普通委派不受影响。
func (t *redispatchAwareSpawnTool) setController(ctrl taskrunruntime.Controller) {
	if t == nil {
		return
	}
	t.ctrl = ctrl
}

// Call 无 redispatch_of（缺失、空串或参数不是 JSON 对象）逐字节原样委
// 托；有则先经 Controller.Get 校验可见性（错误原样透传）、要求原任务已
// 终态，从原任务补齐调用方未提供的缺省字段，剥掉 redispatch_of，把原任
// 务 id 种进 ctx 血缘后委托——框架工具照常构造 SpawnRequest，血缘由
// enrichSpawn 从 ctx 读取。
func (t *redispatchAwareSpawnTool) Call(ctx context.Context, args []byte) (any, error) {
	var in map[string]any
	if err := json.Unmarshal(args, &in); err != nil || in == nil {
		return t.inner.Call(ctx, args)
	}
	originalID := ""
	if s, ok := in[spawnArgRedispatchOf].(string); ok {
		originalID = strings.TrimSpace(s)
	}
	if originalID == "" {
		return t.inner.Call(ctx, args)
	}
	if t.ctrl == nil {
		return nil, errors.New("taskrun: controller unavailable")
	}
	original, err := t.ctrl.Get(ctx, originalID)
	if err != nil {
		return nil, err
	}
	if !original.Status.IsTerminal() {
		return nil, fmt.Errorf(
			"taskrun: redispatch requires a terminal task, %s is %s",
			original.ID, original.Status,
		)
	}
	fillRedispatchDefaults(in, original)
	delete(in, spawnArgRedispatchOf)
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("agent: encode redispatch spawn args: %w", err)
	}
	return t.inner.Call(withTaskRunLineage(ctx, original.ID), body)
}

// fillRedispatchDefaults 从原任务补齐调用方未提供的缺省字段：task 框架
// 必填必须补；agent_name 与 timeout_seconds 仅在原任务有值且调用方未给
// 出有效值时补——调用方显式给出的取值原样保留。
func fillRedispatchDefaults(in map[string]any, original *taskrunruntime.Run) {
	if s, _ := in[spawnArgTask].(string); strings.TrimSpace(s) == "" {
		in[spawnArgTask] = original.Task
	}
	if agent, _ := in[spawnArgAgentName].(string); strings.TrimSpace(agent) == "" &&
		strings.TrimSpace(original.AgentName) != "" {
		in[spawnArgAgentName] = original.AgentName
	}
	if n, _ := in[spawnArgTimeoutSeconds].(float64); n <= 0 {
		if secs := metadataTimeoutSeconds(original.Metadata); secs > 0 {
			in[spawnArgTimeoutSeconds] = secs
		}
	}
}

// cloneToolDeclaration 深拷贝工具声明（含 InputSchema / OutputSchema 全
// 部嵌套 schema 节点）。
func cloneToolDeclaration(d *tool.Declaration) *tool.Declaration {
	if d == nil {
		return nil
	}
	out := *d
	out.InputSchema = cloneToolSchema(d.InputSchema)
	if d.OutputSchema != nil {
		out.OutputSchema = cloneToolSchema(d.OutputSchema)
	}
	return &out
}

// cloneToolSchema 深拷贝单个 schema 节点。
func cloneToolSchema(s *tool.Schema) *tool.Schema {
	if s == nil {
		return nil
	}
	out := *s
	if s.Required != nil {
		out.Required = append([]string(nil), s.Required...)
	}
	if s.Properties != nil {
		out.Properties = make(map[string]*tool.Schema, len(s.Properties))
		for k, v := range s.Properties {
			out.Properties[k] = cloneToolSchema(v)
		}
	}
	if s.AnyOf != nil {
		out.AnyOf = make([]*tool.Schema, len(s.AnyOf))
		for i, v := range s.AnyOf {
			out.AnyOf[i] = cloneToolSchema(v)
		}
	}
	if s.Items != nil {
		out.Items = cloneToolSchema(s.Items)
	}
	if s.Defs != nil {
		out.Defs = make(map[string]*tool.Schema, len(s.Defs))
		for k, v := range s.Defs {
			out.Defs[k] = cloneToolSchema(v)
		}
	}
	if s.Enum != nil {
		out.Enum = append([]any(nil), s.Enum...)
	}
	return &out
}
