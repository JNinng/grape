// taskrun_return.go 是子 agent taskrun 的回送器（实现框架
// taskrun.Observer）：任务到达终态时幂等落回送锚点（outbox），再按主线
// 分支 key 集判定可见性决定投递形态——父会话有在途运行只推任务结果卡片
// （不消费，留给运行收尾补投），空闲才认领锚点并注入唤醒运行（id 以
// taskresult- 为前缀，经主 AG-UI runner 走完整 resolver 链并入中继）；
// 跨分支任务只落锚点，切回分支 / 打开会话时补投。重启后由
// redeliverAfterRestart 走同一通道补投（中断任务取 normalize 后视图 +
// 未消费锚点全量扫描）。
//
// 终止性：每次唤醒至少消费一个锚点，认领原子（ClaimReturn 即消费），唤醒
// 失败按凭证回退只退自己认领的行，链必然收敛。同线程投递取锁串行，并发
// 触发（终态通知、运行收尾、切分支、打开会话）在锁上合并为一次投递。唤
// 醒运行的事件通道必须持续排空——中继 tee 的发送阻塞在其上，弃读会让运
// 行永久卡死。

package agent

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"

	"github.com/google/uuid"

	"grape/internal/agent/identity"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

// branchKeySource 是对话树分支 key 的数据源抽象：*biz.DialogueUsecase 满
// 足，测试注入替身，controller 与回送器共用。nil 表示未启用对话树——
// MainlineFilterKeys 视为空集且不报错，branch_key 空的锚点恒可见、非空
// 不可见（无树会话无分支维度）。
type branchKeySource interface {
	MainlineFilterKeys(ctx context.Context, auth biz.Identity, appName, threadID string) (map[string]bool, error)
	MainlineFilterKey(ctx context.Context, auth biz.Identity, appName, threadID string) (string, error)
}

// visibleOnMainline 是任务锚点在主线上的可见性规则（Controller 与回送器
// 共用同一规则）：branch_key 为空只在无树会话（key 集为空）可见；非空按
// key 集命中判定。
func visibleOnMainline(branchKey string, keys map[string]bool) bool {
	if branchKey == "" {
		return len(keys) == 0
	}
	return keys[branchKey]
}

// runTracker 是回送器视角的父运行登记表窄接口：*runRegistry 满足。接口化
// 的原因：框架 *aguirunner.Run 的字段与构造器均不导出，包内测试无法构造
// 出可成功 Emit 的句柄，「在途推卡片成功」路径只能经替身覆盖。
type runTracker interface {
	get(userKey, threadID string) (*aguirunner.Run, bool)
	emit(ctx context.Context, userKey, threadID string, evt aguievents.Event) error
}

// returnDeliverer 实现框架 taskrun.Observer 并承担全部补投触发面。
type returnDeliverer struct {
	uc       *biz.TaskRunUsecase
	dialogue branchKeySource
	reg      runTracker // 父运行在途登记表；nil 视作永不在途
	gate     *runGate   // 可为 nil（未启用并发门控）
	appName  string
	logger   *slog.Logger
	// newID 生成 uuid（唤醒运行 id 与唤醒消息 id）；注入替身保证测试确定性。
	newID func() string

	runnerMu sync.Mutex
	runner   aguirunner.Runner // 晚绑定（bind），唤醒经主 AG-UI runner

	wakeMu sync.Mutex
	wakes  map[string]string // 唤醒 runID → userKey（运行收尾释放 gate 用）

	cardMu sync.Mutex
	cards  map[string]TaskRunCard // 任务 runID → 最近一次终态卡片（锚点消费后删除，有界）

	locks sync.Map // threadKey（userKey \x00 threadID）→ *sync.Mutex，同线程串行
}

var (
	_ taskrunruntime.Observer = (*returnDeliverer)(nil)
	_ runTracker              = (*runRegistry)(nil)
)

// newReturnDeliverer 构造回送器；runner 由 bind 晚绑定，logger 为 nil 时
// 回落 slog.Default()。
func newReturnDeliverer(uc *biz.TaskRunUsecase, dialogue branchKeySource, reg runTracker, gate *runGate, appName string, logger *slog.Logger) *returnDeliverer {
	if logger == nil {
		logger = slog.Default()
	}
	if isTypedNil(dialogue) {
		dialogue = nil
	}
	if isTypedNil(reg) {
		reg = nil
	}
	return &returnDeliverer{
		uc:       uc,
		dialogue: dialogue,
		reg:      reg,
		gate:     gate,
		appName:  appName,
		logger:   logger,
		newID:    uuid.NewString,
		wakes:    make(map[string]string),
		cards:    make(map[string]TaskRunCard),
	}
}

// isTypedNil 报告接口值是否持有 nil 指针（typed-nil）：装配层可能把
// (*biz.DialogueUsecase)(nil) / (*runRegistry)(nil) 这类非 nil 接口值传
// 进来，仅判 != nil 会漏，nil 指针方法调用会在查询时 panic。
func isTypedNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// OnRunUpdate 实现 taskrun.Observer：只处理终态。框架以 Background ctx 调
// 用，身份从 run.OwnerUserID 解码；卡片快照写入 cards，锚点幂等落库（恒
// 落、不看分支——跨分支任务的可见性由投递侧按主线 key 集判定），随后异
// 步投递。错误只记日志，不反噬框架的通知链路；锚点未落成即不投递。
func (d *returnDeliverer) OnRunUpdate(ctx context.Context, run taskrunruntime.Run) {
	if !run.Status.IsTerminal() {
		return
	}
	tenant, user, err := identity.DecodeUserKey(run.OwnerUserID)
	if err != nil {
		d.logger.WarnContext(ctx, "agent: decode taskrun owner failed", "runId", run.ID, "error", err)
		return
	}
	auth := biz.Identity{TenantID: tenant, UserID: user}
	d.putCard(taskRunCardFromRun(run))
	if err := d.uc.EnsureReturn(ctx, auth, run.ParentSessionID, run.ID, run.Metadata[taskRunMetadataBranchKey], biz.TaskRunStatus(run.Status)); err != nil {
		d.logger.WarnContext(ctx, "agent: ensure task return failed", "runId", run.ID, "threadId", run.ParentSessionID, "error", err)
		return
	}
	go d.deliverThread(context.Background(), auth, run.ParentSessionID)
}

// deliverThread 投递一个父会话的全部可见未消费锚点，返回本次唤醒运行的
// id（未唤醒返回空串）。
func (d *returnDeliverer) deliverThread(ctx context.Context, auth biz.Identity, threadID string) string {
	userKey, err := identity.EncodeUserKey(auth.TenantID, auth.UserID)
	if err != nil {
		d.logger.WarnContext(ctx, "agent: encode taskrun deliver owner failed", "error", err)
		return ""
	}
	mu := d.threadLock(userKey, threadID)
	mu.Lock()
	defer mu.Unlock()

	pendings, err := d.uc.ListPendingReturns(ctx, auth, threadID)
	if err != nil {
		d.logger.WarnContext(ctx, "agent: list pending task returns failed", "threadId", threadID, "error", err)
		return ""
	}
	if len(pendings) == 0 {
		return ""
	}
	keys, err := d.mainlineKeys(ctx, auth, threadID)
	if err != nil {
		d.logger.WarnContext(ctx, "agent: load mainline filter keys failed", "threadId", threadID, "error", err)
		return ""
	}
	visible := make([]*biz.TaskReturn, 0, len(pendings))
	for _, ret := range pendings {
		if ret != nil && visibleOnMainline(ret.BranchKey, keys) {
			visible = append(visible, ret)
		}
	}
	if len(visible) == 0 {
		return ""
	}
	// 父运行在途：只推卡片、不消费（best-effort），锚点留给运行收尾补投；
	// emit 报不在途（登记刚结束）视同未命中，继续唤醒。
	if d.parentInFlight(ctx, userKey, threadID, visible) {
		return ""
	}
	if d.gate != nil && !d.gate.acquire(userKey) {
		return ""
	}
	runID := taskRunWakeRunIDPrefix + d.newID()
	leafKey := ""
	if d.dialogue != nil && len(keys) > 0 {
		leafKey, err = d.dialogue.MainlineFilterKey(ctx, auth, d.appName, threadID)
		if err != nil {
			d.logger.WarnContext(ctx, "agent: derive mainline leaf key failed", "threadId", threadID, "error", err)
			d.releaseGate(userKey)
			return ""
		}
	}
	claimed := make([]*biz.TaskReturn, 0, len(visible))
	for _, ret := range visible {
		ok, err := d.uc.ClaimReturn(ctx, auth, threadID, ret.RunID, runID, leafKey)
		if err != nil {
			d.logger.WarnContext(ctx, "agent: claim task return failed", "runId", ret.RunID, "threadId", threadID, "error", err)
			continue
		}
		if ok {
			claimed = append(claimed, ret)
		}
	}
	if len(claimed) == 0 {
		d.releaseGate(userKey)
		return ""
	}

	cards := make([]TaskRunCard, 0, len(claimed))
	lines := make([]string, 0, len(claimed))
	claimedIDs := make([]string, 0, len(claimed))
	for _, ret := range claimed {
		card := d.cardFor(ret)
		cards = append(cards, card)
		lines = append(lines, taskRunWakeMessage(card))
		claimedIDs = append(claimedIDs, ret.RunID)
	}
	input := &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    runID,
		ForwardedProps: map[string]any{
			taskRunForwardedProp: cards,
		},
		Messages: []aguitypes.Message{{
			ID:      d.newID(),
			Role:    aguitypes.RoleUser,
			Name:    messageNameTaskRun,
			Content: strings.Join(lines, "\n"),
		}},
	}
	runner := d.wakeRunner()
	if runner == nil {
		d.logger.WarnContext(ctx, "agent: taskrun wake runner not bound", "runId", runID, "threadId", threadID)
		d.rollbackClaims(ctx, auth, threadID, claimed, runID)
		d.releaseGate(userKey)
		return ""
	}
	ch, err := runner.Run(biz.WithIdentity(ctx, auth), input)
	if err != nil || ch == nil {
		// 含同会话并发竞争（ErrRunAlreadyExists）：认领回退、gate 释放，
		// 留给下一次触发（运行收尾 / 切分支 / 打开会话）。
		d.logger.WarnContext(ctx, "agent: start taskrun wake run failed", "runId", runID, "threadId", threadID, "error", err)
		d.rollbackClaims(ctx, auth, threadID, claimed, runID)
		d.releaseGate(userKey)
		return ""
	}
	d.setWake(runID, userKey)
	d.deleteCards(claimedIDs)
	go func() {
		for range ch { // 通道必须排空：中继 tee 的发送阻塞在其上
		}
	}()
	return runID
}

// parentInFlight 报告父会话是否有在途运行并就地推卡片：登记命中即对每个
// 可见锚点 emit（单张失败只记日志、继续其余），返回 true——锚点不消费；
// emit 返回 ErrRunNotInFlight（登记刚结束）视同未命中返回 false。
func (d *returnDeliverer) parentInFlight(ctx context.Context, userKey, threadID string, visible []*biz.TaskReturn) bool {
	if d.reg == nil {
		return false
	}
	if _, ok := d.reg.get(userKey, threadID); !ok {
		return false
	}
	for _, ret := range visible {
		if err := d.reg.emit(ctx, userKey, threadID, taskRunCardEvent(d.cardFor(ret))); err != nil {
			if errors.Is(err, ErrRunNotInFlight) {
				return false
			}
			d.logger.WarnContext(ctx, "agent: emit task run card failed", "runId", ret.RunID, "threadId", threadID, "error", err)
		}
	}
	return true
}

// rollbackClaims 回退唤醒失败前的认领：ReleaseReturn 只退 deliveredRunID
// 凭证相符的行，失败只记日志（凭证不匹配即已被并发消费，锚点事实仍在）。
func (d *returnDeliverer) rollbackClaims(ctx context.Context, auth biz.Identity, threadID string, claimed []*biz.TaskReturn, runID string) {
	for _, ret := range claimed {
		if _, err := d.uc.ReleaseReturn(ctx, auth, threadID, ret.RunID, runID); err != nil {
			d.logger.WarnContext(ctx, "agent: release task return failed", "runId", ret.RunID, "threadId", threadID, "error", err)
		}
	}
}

// onRunEnded 是运行收尾回调（中继装饰器在事件通道关闭后异步触发）：唤醒
// 运行结束释放其占用的 gate 槽；随后补投——「运行中只推卡片」的锚点在此
// 落地为唤醒。非唤醒运行（用户对话轮）只补投、不动 gate。
func (d *returnDeliverer) onRunEnded(userKey, threadID, runID string) {
	if userKey == "" || threadID == "" {
		return
	}
	if woken, ok := d.takeWake(runID); ok && d.gate != nil {
		d.gate.release(woken)
	}
	tenant, user, err := identity.DecodeUserKey(userKey)
	if err != nil {
		d.logger.WarnContext(context.Background(), "agent: decode ended run owner failed", "runId", runID, "error", err)
		return
	}
	go d.deliverThread(context.Background(), biz.Identity{TenantID: tenant, UserID: user}, threadID)
}

// OnBranchChanged 在 switch 成功后同步触发（切回主线时唤醒已启动，前端
// 随后拉 history 能命中在途唤醒轮）；结果丢弃。
func (d *returnDeliverer) OnBranchChanged(ctx context.Context, auth biz.Identity, threadID string) {
	_ = d.deliverThread(ctx, auth, threadID)
}

// DeliverOnOpen 在打开会话（history）时投递，返回本次唤醒的运行 id（空串
// 即未唤醒），供 history 直接跟流。
func (d *returnDeliverer) DeliverOnOpen(ctx context.Context, auth biz.Identity, threadID string) string {
	return d.deliverThread(ctx, auth, threadID)
}

// DeliveredReturns 透传父会话已唤醒投递的锚点（历史归属判定数据源）。
func (d *returnDeliverer) DeliveredReturns(ctx context.Context, auth biz.Identity, threadID string) ([]*biz.TaskReturn, error) {
	return d.uc.ListDeliveredReturns(ctx, auth, threadID)
}

// consumeInBand 是带内消费：父运行已经通过 wait_task_run / 同步模式 / 终
// 态 get_task_run 读到结果，销锚点、不唤醒、不发卡片（重复唤醒会让模型
// 对同一结果二次应答）。未命中（并发已消费 / 跨分支不可见）静默忽略。
func (d *returnDeliverer) consumeInBand(ctx context.Context, auth biz.Identity, run taskrunruntime.Run) {
	claimed, err := d.uc.ClaimReturn(ctx, auth, run.ParentSessionID, run.ID, "", "")
	if err != nil {
		d.logger.WarnContext(ctx, "agent: consume task return in band failed", "runId", run.ID, "error", err)
		return
	}
	if claimed {
		d.deleteCards([]string{run.ID})
	}
}

// redeliverAfterRestart 是重启补投入口（装配尾部调用一次）：① 全量加载
// 预热卡片快照（与 Store 同级开销；重启前已终态的运行不再有 OnRunUpdate，
// 其锚点的完整卡片只能来自预热）；② 中断任务经 Controller 取 normalize
// 后视图补走 OnRunUpdate 同一通道（其内部自起 goroutine 投递）；③ 未消费
// 锚点按归属分组异步投递。整体不得 panic，错误只记日志。
func (d *returnDeliverer) redeliverAfterRestart(ctx context.Context, interrupted []taskrunruntime.Run, ctrl taskrunruntime.Controller) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.ErrorContext(ctx, "agent: taskrun redeliver after restart panicked", "panic", r)
		}
	}()

	if rows, err := d.uc.LoadRuns(ctx); err != nil {
		d.logger.WarnContext(ctx, "agent: prewarm taskrun cards failed", "error", err)
	} else {
		for _, row := range rows {
			if row == nil || !row.Status.IsTerminal() {
				continue
			}
			d.putCard(taskRunCardFromDO(row))
		}
	}

	for _, run := range interrupted {
		if ctrl != nil {
			if view, err := ctrl.Get(ctx, run.ID); err == nil && view != nil {
				run = *view
			} else if err != nil {
				d.logger.WarnContext(ctx, "agent: reload interrupted task run failed", "runId", run.ID, "error", err)
			}
		}
		d.OnRunUpdate(ctx, run)
	}

	pendings, err := d.uc.ListPendingReturnsAll(ctx)
	if err != nil {
		d.logger.WarnContext(ctx, "agent: list pending task returns for redelivery failed", "error", err)
		return
	}
	type threadOwner struct {
		tenant   string
		user     int64
		threadID string
	}
	groups := make(map[threadOwner]biz.Identity)
	for _, ret := range pendings {
		if ret == nil {
			continue
		}
		key := threadOwner{ret.TenantID, ret.UserID, ret.ParentSessionID}
		if _, ok := groups[key]; !ok {
			groups[key] = biz.Identity{TenantID: ret.TenantID, UserID: ret.UserID}
		}
	}
	for key, auth := range groups {
		go d.deliverThread(ctx, auth, key.threadID)
	}
}

// bind 晚绑定主 AG-UI runner（唤醒运行经它走完整 resolver 链并入中继）。
func (d *returnDeliverer) bind(runner aguirunner.Runner) {
	d.runnerMu.Lock()
	defer d.runnerMu.Unlock()
	d.runner = runner
}

// wakeRunner 读取绑定的主 runner（未绑定返回 nil）。
func (d *returnDeliverer) wakeRunner() aguirunner.Runner {
	d.runnerMu.Lock()
	defer d.runnerMu.Unlock()
	return d.runner
}

// mainlineKeys 取主线分支 key 集：dialogue 为 nil（未启用对话树）视为空
// 集且不报错——branch_key 空的锚点恒可见。
func (d *returnDeliverer) mainlineKeys(ctx context.Context, auth biz.Identity, threadID string) (map[string]bool, error) {
	if d.dialogue == nil {
		return map[string]bool{}, nil
	}
	return d.dialogue.MainlineFilterKeys(ctx, auth, d.appName, threadID)
}

// threadLock 取线程粒度互斥锁（sync.Map 惰性建锁；键数以活跃会话为界）。
func (d *returnDeliverer) threadLock(userKey, threadID string) *sync.Mutex {
	key := userKey + "\x00" + threadID
	v, _ := d.locks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// releaseGate 释放该身份的运行槽（gate 未启用时为空操作）。
func (d *returnDeliverer) releaseGate(userKey string) {
	if d.gate != nil {
		d.gate.release(userKey)
	}
}

// setWake 登记唤醒运行（收尾释放 gate 的依据）。
func (d *returnDeliverer) setWake(runID, userKey string) {
	d.wakeMu.Lock()
	defer d.wakeMu.Unlock()
	d.wakes[runID] = userKey
}

// takeWake 取出并移除唤醒登记（一次性）。
func (d *returnDeliverer) takeWake(runID string) (string, bool) {
	d.wakeMu.Lock()
	defer d.wakeMu.Unlock()
	userKey, ok := d.wakes[runID]
	if ok {
		delete(d.wakes, runID)
	}
	return userKey, ok
}

// putCard 写入任务卡片快照（OnRunUpdate 终态视图 / 重启预热）。
func (d *returnDeliverer) putCard(card TaskRunCard) {
	d.cardMu.Lock()
	defer d.cardMu.Unlock()
	d.cards[card.RunID] = card
}

// deleteCards 删除已被消费锚点的卡片快照（有界：条目数 ≈ 未消费锚点数）。
func (d *returnDeliverer) deleteCards(runIDs []string) {
	d.cardMu.Lock()
	defer d.cardMu.Unlock()
	for _, id := range runIDs {
		delete(d.cards, id)
	}
}

// cardFor 取锚点对应的卡片：优先 OnRunUpdate / 重启预热写入的快照（含
// ChildSessionID 与 Summary），缺失回落锚点行自身字段。
func (d *returnDeliverer) cardFor(ret *biz.TaskReturn) TaskRunCard {
	d.cardMu.Lock()
	card, ok := d.cards[ret.RunID]
	d.cardMu.Unlock()
	if ok {
		return card
	}
	return TaskRunCard{
		Origin: taskRunEventOrigin,
		TaskID: ret.RunID,
		RunID:  ret.RunID,
		Status: string(ret.Status),
	}
}

// taskRunCardFromRun 从框架 Run 终态视图构造任务卡片。
func taskRunCardFromRun(run taskrunruntime.Run) TaskRunCard {
	return TaskRunCard{
		Origin:         taskRunEventOrigin,
		TaskID:         run.ID,
		RunID:          run.ID,
		ChildSessionID: run.ChildSessionID,
		Status:         string(run.Status),
		Summary:        run.Summary,
	}
}

// taskRunCardFromDO 从 biz.TaskRun DO 构造任务卡片（重启预热用，字段映
// 射与 taskRunCardFromRun 同形）。
func taskRunCardFromDO(row *biz.TaskRun) TaskRunCard {
	return TaskRunCard{
		Origin:         taskRunEventOrigin,
		TaskID:         row.ID,
		RunID:          row.ID,
		ChildSessionID: row.ChildSessionID,
		Status:         string(row.Status),
		Summary:        row.Summary,
	}
}
