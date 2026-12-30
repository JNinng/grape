// dialogue_history.go 是主线过滤快照端点（POST /dialogue/history）：框架
// 的 /agui/history 快照无分支概念——MESSAGES_SNAPSHOT 读会话全量 track
// 事件后折叠，会把所有分支混排。本端点经公开接口（会话存储的
// GetTrackEvents）取全量 track 事件，以主线各轮次的 run_id（运行启动时
// 由适配层锚定落库在 A 行）为运行边界收集主线消息 ID，并按该 ID 集过滤
// 组装框架快照——SSE 事件形状与 /agui/history 对齐，前端解析复用既有快
// 照管线。
//
// 主线运行集合除树内锚定的 run_id 外，还并入承接主线轮次的续跑运行
// （resumeRunIDsOf）：孤儿确认经网关拉起的续跑换了 runId、锚不进 A 行
// （锚定撞部分唯一索引按幂等吞掉，A 行保留原始 run_id），历史侧按工具
// 调用关联把其消息归属到被承接的那一轮，两段在快照中都可见。
//
// 请求体 {threadId, follow?} 分两种形态：
//
//   - follow 缺省或 false（一次性快照）：属于当前主线的在途运行（track
//     末段无终态且未过陈旧界限的 RUN_STARTED，经在途归属门控判定，见
//     handleHistory）并入主线集合，快照含其已落库的部分内容
//     （RUN_STARTED(dialogue-history) → MESSAGES_SNAPSHOT →
//     RUN_FINISHED(dialogue-history)），随即关流；即使运行在途，也不向
//     外透传任何跟流事件。
//   - follow=true 且有属于主线的在途运行（刷新/断连后重进本页的恢复场
//     景）：快照
//     只含已收口轮次的消息、外加在途这一轮的用户消息（排除在途运行自
//     身的消息），随后自其 RUN_STARTED 起整轮重放该运行的事件并续接其后
//     的实时输出，直到其终态（RUN_FINISHED/RUN_ERROR）即关流；合成
//     RUN_FINISHED 在此形态下抑制，终态由真实运行提供。重放与后续帧出
//     自同一事件源、按序衔接，既不重叠也不遗漏，框架快照何时读取不再影
//     响在途运行。在途输出据此渐进续播，不依赖原 SSE 连接存活（框架运
//     行上下文与客户端断连解耦，运行会继续跑完）。跟流最长持续
//     followTTL（与运行超时对齐）。
//   - follow=true 且无在途运行：与一次性快照相同。
//
// 跟流段的事件源有两路，按序择一（见 followRun）：
//
//   - 进程内中继（relay 包）优先：运行在本实例内存里时，其事件流自
//     RUN_STARTED 起整轮缓冲在内存，跟流直接重放并实时续接，逐条推送，
//     不等落库、不轮询。中继是每实例的内存态，跨实例的 follow 请求、重
//     启后的恢复、缓冲已降级（超出内存上限 / 序列化失败）或保留窗已过
//     的运行都订阅不到。
//   - 回落查库轮询（followLoop）：未命中，或中继在一帧写出前就收走了条
//     目（此时什么都没发出去）；自 track 的 RUN_STARTED 起整轮重放已落
//     库事件，按固定间隔轮询增量直到终态落库，语义与没有中继时完全一致。
//
// 两路互斥、不去重：快照排除了在途运行自身的消息，跟流段是该运行事件
// 的唯一来源——前端对增量是直接追加，同一段转发两次会把文本拼成双份，
// 去重责任全在服务端。已写出部分帧后中继条目才被收走时切不回查库路
// （会重复），以合成的 RUN_ERROR 收口，页面据此知道输出不完整。
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	nethttp "net/http"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/agent/relay"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// aguiTrackName 是 AG-UI track 事件的轨道标识（框架 track.TrackAGUI，
// 常量在其 internal 包内，此处按值对齐）。
const aguiTrackName = session.Track("agui")

// dialogueSnapshotRunID 是合成运行的 runId：快照锚点事件（RUN_STARTED/
// RUN_FINISHED）的占位标识，前端解析不依赖其取值。
const dialogueSnapshotRunID = "dialogue-history"

// followPollInterval 是跟流阶段的增量拉取间隔：每连接每秒一条索引查询，
// 输出延续感与存储压力的平衡点。
const followPollInterval = time.Second

// defaultFollowTTL 是 followTTL 未接线时的兜底（与骨架运行超时缺省对
// 齐）；装配层总是传运行超时，此值仅为装配缺陷兜底。
const defaultFollowTTL = 30 * time.Minute

// relayInterruptedMessage 是中继截断的合成终态文案：恢复流在运行结束前
// 被中继收走（缓冲超出内存上限 / 序列化失败 / 条目被替换），已转发的帧
// 不能重发，后续事件须经刷新后由查库路补齐。
const relayInterruptedMessage = "output recovery interrupted before the run finished; reload to refresh"

// trackEventReader 是会话存储的轨道读取能力（框架 session/postgres 已
// 实现；以本地接口断言，不引入框架 internal 依赖）。
type trackEventReader interface {
	GetTrackEvents(ctx context.Context, key session.Key, track session.Track, opts ...session.Option) (*session.TrackEvents, error)
}

// handleHistory 处理 POST /dialogue/history：请求体 {threadId, follow?}，
// 响应为 SSE 主线过滤快照流（follow=true 且有在途运行时快照后跟流至其
// 终态）。非树会话走既有 /agui/history，不在本端点语义内。
func (s *Dialogue) handleHistory(w nethttp.ResponseWriter, r *nethttp.Request) {
	req, ok := decodeDialogueRequest[struct {
		ThreadID string `json:"threadId"`
		Follow   bool   `json:"follow"`
	}](w, r)
	if !ok {
		return
	}
	if req.ThreadID == "" {
		writeDialogueJSON(w, nethttp.StatusBadRequest, map[string]string{"message": "threadId is required"})
		return
	}
	auth, ok := biz.IdentityFromContext(r.Context())
	if !ok {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	tree, err := s.dialogue.Tree(r.Context(), auth, req.ThreadID)
	if err != nil {
		writeDialogueError(r.Context(), w, err)
		return
	}
	userKey, err := identity.UserKeyFromContext(r.Context())
	if err != nil {
		writeDialogueJSON(w, nethttp.StatusUnauthorized, map[string]string{"message": "unauthenticated"})
		return
	}
	// 打开即投递（任务结果回送）：父会话有未消费锚点且父运行空闲时，回
	// 送器在此注入唤醒运行，返回本次唤醒的 runId。取快照前调用——唤醒
	// 轮的 RUN_STARTED 异步落库尚未可见，在途检测据此补一路（见下）；唤
	// 醒轮的历史归属由已投递锚点并入主线集合（见下）。nil 即未启用回送
	// （得空串），行为与注入前一致。
	wakeRunID := ""
	if s.returns != nil {
		wakeRunID = s.returns.DeliverOnOpen(r.Context(), auth, req.ThreadID)
	}
	trackEvents, err := s.trackEvents(r, req.ThreadID, userKey)
	if err != nil {
		slog.ErrorContext(r.Context(), "dialogue history: load track events failed", "error", err)
		writeDialogueJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "internal error"})
		return
	}
	runIDs := mainlineRunIDsOf(tree)
	// 与主线轮次同属一轮的续跑关系按工具调用关联并入主线集合（判据见
	// resumeRunIDsOf）：续跑的 runId 锚不进 A 行，或原始运行锚定失败、
	// A 行记的是续跑——不并入则另一段的消息会被快照永久过滤。
	for runID := range resumeRunIDsOf(trackEvents, runIDs) {
		runIDs[runID] = true
	}
	// 已投递锚点并入主线集合：唤醒运行不锚进 A 行（注入输入无
	// forwardedProps，锚定撞 A 行唯一索引按幂等吞掉）、也没有续跑的工具
	// 调用关联——两路既有归属都不命中，不并入则唤醒轮的消息刷新后被永
	// 久过滤。可见性按注入时刻的主线叶 key 判定（切到兄弟分支后该轮按叶
	// key 自然消失）；无树会话（keys 空）没有分支维度，整体跳过。两步查
	// 询失败都只记日志：历史可见性的旁路数据源，不得反噬 history。
	if s.returns != nil {
		keys, err := biz.DialogueMainlineFilterKeys(s.appName, tree.Nodes)
		if err != nil {
			slog.WarnContext(r.Context(), "dialogue history: derive mainline filter keys failed", "error", err)
		} else if len(keys) > 0 {
			delivered, err := s.returns.DeliveredReturns(r.Context(), auth, req.ThreadID)
			if err != nil {
				slog.WarnContext(r.Context(), "dialogue history: list delivered task returns failed", "error", err)
			}
			for _, ret := range delivered {
				if ret == nil {
					continue
				}
				// DeliveredBranchKey 为 nil 即带内消费（无唤醒运行），不参与
				// 历史归属；DeliveredRunID 恒非空串。
				if ret.DeliveredBranchKey != nil && ret.DeliveredRunID != nil && keys[*ret.DeliveredBranchKey] {
					runIDs[*ret.DeliveredRunID] = true
				}
			}
		}
	}
	active, inflight := activeRunOf(trackEvents, time.Now(), s.followLimit())
	// 在途检测补一路（RUN_STARTED 落库前的窗口）：track 查无在途时，本次
	// 打开注入的唤醒运行（wakeRunID 非空优先）或中继里同键的在途条目即
	// 正在输出——track 落库是异步批量，唤醒注入与运行启动不等落库，紧随
	// 唤醒的刷新会落到本路。index 取该运行的 RUN_STARTED 下标，事件序列
	// 尚无该运行时取 len(trackEvents)（跟流查库路以此为基线只轮询增量，
	// 不重放不存在的段）；startedAt 记当下，补一路的命中没有陈旧问题。
	if !inflight {
		id, hit := "", false
		if wakeRunID != "" {
			id, hit = wakeRunID, true
		} else if s.relay != nil {
			id, hit = s.relay.Active(userKey, req.ThreadID)
		}
		if hit && runIDs[id] {
			active = activeRun{runID: id, index: runStartIndexOf(trackEvents, id), startedAt: time.Now()}
			inflight = true
		}
	}
	// 在途归属门控（单点，一次性并入与跟流两路共用）：在途运行不属于当
	// 前主线即视同无在途。在途检测读的是会话级 track，事件不携带分支
	// key；会话级并发限制下，切主线后在途的只可能是切出前发起的存量运行
	// ——「在途必为主线构造」只在运行发起时成立，之后切主线即破，跨分
	// 支并入或跟流都是可见性破口。归属从树反推，恰为 runIDs 的三路来源：
	// ① 已锚定运行——A 行 RunID 命中且其父提问在主线序列
	// （mainlineRunIDsOf）；② 在途续跑（换 runId 永不锚定）——经
	// resumeRunIDsOf 的承接关系归属到被承接轮次所在分支；③ 任务唤醒轮
	// ——经已投递锚点的主线叶 key 并入（上文）。三样证据皆无（锚定异步
	// 写尚未落库的毫秒级窗口、锚定失败不重试）按保守排除处理即视同无在
	// 途：破口彻底封死，代价是窗口内刷新主线页暂看不到新这一轮（锚定落
	// 库后刷新即恢复；锚定失败的轮次收口后本就不进主线视图，在途期与其
	// 保持一致）。门控通过即 runIDs 已含在途运行，一次性形态无需再并入。
	if inflight && !runIDs[active.runID] {
		inflight = false
	}
	if !req.Follow || !inflight {
		// 一次性形态：主线在途运行已由归属门控收进主线集合，快照含其已
		// 落库的部分内容，随后立即关流；不属于主线的在途运行已视同无在
		// 途，其消息按分支归属被过滤，不向外透传任何跟流事件。
		s.writeSnapshot(w, r, req.ThreadID, collectMainlineMessageIDs(trackEvents, runIDs, nil), true)
		return
	}
	// 跟流形态：快照排除在途运行自身的消息（只保留这一轮的用户消息，
	// 经 flushOnlyRuns 在其 RUN_STARTED 处收敛）。其 runId 可能已被锚进
	// A 行（anchor hook 在 RUN_STARTED 落 track 后即触发，主线集合含
	// 它），也可能刚被续跑归属并入主线集合（恢复场景的在途运行即续跑）
	// ——收集主线消息 ID 时必须剔除，自身消息只由重放段提供，否则快照
	// 与重放重叠；重放段自 RUN_STARTED 起与快照严丝合缝，合成终态抑制，
	// 由真实运行提供终态。
	delete(runIDs, active.runID)
	s.writeSnapshot(w, r, req.ThreadID,
		collectMainlineMessageIDs(trackEvents, runIDs, map[string]bool{active.runID: true}), false)
	s.followRun(w, r, req.ThreadID, userKey, active)
}

// mainlineRunIDsOf 提取主线各轮次的运行 ID 集合（快照过滤边界）：run_id
// 由适配层在运行启动时锚定落库在 A 行（Q 创建先于运行启动，创建时运行
// ID 尚不存在），主线序列内 runId 非空的节点即一轮主线运行。
func mainlineRunIDsOf(tree *biz.DialogueTree) map[string]bool {
	byID := make(map[string]*biz.DialogueNode, len(tree.Nodes))
	for _, node := range tree.Nodes {
		byID[node.NodeID] = node
	}
	runIDs := make(map[string]bool)
	for _, nodeID := range tree.Mainline {
		if node := byID[nodeID]; node != nil && node.RunID != "" {
			runIDs[node.RunID] = true
		}
	}
	return runIDs
}

// resumeRunIDsOf 判定与主线轮次同属一轮、runId 却不在主线 A 行上的运行，
// 返回其 ID 集（不含 mainlineRuns 已有成员）。典型是孤儿确认经网关拉起
// 的续跑（RunID 为新值）锚不进 A 行：历史收集侧按工具调用关联归属——
// 一个运行在其 RUN_STARTED 之后的工具结果事件（TOOL_CALL_RESULT）若引
// 用了另一个运行发出的工具调用（该运行段内 TOOL_CALL_START 的
// toolCallId），即认定前者承接后者、同属一轮，消息按主线收集。判据成立
// 的事实：ack 恢复续跑以 tool 角色消息为
// 输入，其 ToolCallID 就是被中断运行里待确认的工具调用 ID（确认 ID 即
// 工具调用 ID，网关不改写），框架对该输入先发 RUN_STARTED、随即原样
// emit TOOL_CALL_RESULT。
//
// 归属沿承接关系闭包到不动点，两个方向都成立。正向：承接了已归属运行
// 的续跑归属该轮，且可传递（R1→R2→R3 链）。反向：续跑已归属而被承接
// 的运行未归属时（原始运行启动时锚定失败，A 行记成了续跑的 runId），
// 被承接的运行同样归属，中断前那段不至于从视图消失。引用自身工具调用
// 的普通新一轮不产生承接关系；兄弟分支上承接未归属运行的续跑、
// assistant 注入运行（无工具结果关联）两个方向都不归属。末段无终态
// （在途运行）同样参与判定。
func resumeRunIDsOf(events []session.TrackEvent, mainlineRuns map[string]bool) map[string]bool {
	if len(events) == 0 || len(mainlineRuns) == 0 {
		return nil
	}
	// toolOwner 记录工具调用 ID 的发出运行（TOOL_CALL_START 所在运行段）；
	// resumedBy 记录承接关系（被承接运行 → 承接它的运行集）。工具结果只
	// 回指更早运行发出的调用，单次顺序扫描即可收齐全部关系。
	toolOwner := make(map[string]string)
	resumedBy := make(map[string]map[string]bool)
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
			if current != "" && e.ToolCallID != "" {
				toolOwner[e.ToolCallID] = current
			}
		case *aguievents.ToolCallResultEvent:
			owner := toolOwner[e.ToolCallID]
			// 引用自身段内调用的普通运行不产生承接关系。
			if current == "" || e.ToolCallID == "" || owner == "" || owner == current {
				continue
			}
			if resumedBy[owner] == nil {
				resumedBy[owner] = make(map[string]bool)
			}
			resumedBy[owner][current] = true
		}
	}
	attributed := make(map[string]bool, len(mainlineRuns))
	for runID := range mainlineRuns {
		attributed[runID] = true
	}
	// 每轮至少新归属一个运行才会继续；运行数有限，必然收敛。
	for changed := true; changed; {
		changed = false
		for owner, resumes := range resumedBy {
			// 正向：被承接的运行已归属，承接它的续跑随之归属。
			if attributed[owner] {
				for resume := range resumes {
					if !attributed[resume] {
						attributed[resume] = true
						changed = true
					}
				}
			}
			// 反向：续跑已归属而被承接的运行未归属。
			for resume := range resumes {
				if attributed[resume] && !attributed[owner] {
					attributed[owner] = true
					changed = true
				}
			}
		}
	}
	resumes := make(map[string]bool)
	for runID := range attributed {
		if !mainlineRuns[runID] {
			resumes[runID] = true
		}
	}
	return resumes
}

// activeRun 是在途运行的检测结果：runID 为运行标识；index 是其
// RUN_STARTED 在本次读取事件序列中的下标（跟流重放段的条数基线）；
// startedAt 是该 RUN_STARTED 落 track 的时间戳（陈旧判定依据）。
type activeRun struct {
	runID     string
	index     int
	startedAt time.Time
}

// activeRunOf 从 track 事件流推导在途运行：最后一个 RUN_STARTED 之后尚
// 无终态事件（RUN_FINISHED/RUN_ERROR）即该 runId 在途。同一会话的并发
// 运行被框架禁止、事件按单写者有序，运行边界以最近一条 RUN_STARTED 划
// 定。陈旧界限：RUN_STARTED 早于 now-ttl 仍无终态的视为崩溃遗留（进程
// 重启后不会有任何后续事件），不算在途——否则每次打开会话都空转跟流
// 到超时。now 由参数传入以便测试；无在途返回零值与 false。
func activeRunOf(events []session.TrackEvent, now time.Time, ttl time.Duration) (activeRun, bool) {
	var found activeRun
	for i, trackEvent := range events {
		if len(trackEvent.Payload) == 0 {
			continue
		}
		evt, err := aguievents.EventFromJSON(trackEvent.Payload)
		if err != nil {
			continue
		}
		switch e := evt.(type) {
		case *aguievents.RunStartedEvent:
			found = activeRun{runID: e.RunID(), index: i, startedAt: trackEvent.Timestamp}
		case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
			found = activeRun{}
		}
	}
	if found.runID == "" || found.startedAt.Before(now.Add(-ttl)) {
		return activeRun{}, false
	}
	return found, true
}

// runStartIndexOf 返回 runID 的 RUN_STARTED 在 track 事件序列中的下标：
// 事件序列尚无该运行（异步落库未可见，在途检测补一路的常态）时返回
// len(events)，跟流查库路以此为基线只轮询该运行其后的事件。
func runStartIndexOf(events []session.TrackEvent, runID string) int {
	for i, trackEvent := range events {
		if len(trackEvent.Payload) == 0 {
			continue
		}
		evt, err := aguievents.EventFromJSON(trackEvent.Payload)
		if err != nil {
			continue
		}
		if e, ok := evt.(*aguievents.RunStartedEvent); ok && e.RunID() == runID {
			return i
		}
	}
	return len(events)
}

// followLimit 是跟流上限的归一化取值（装配层传运行超时，≤0 取缺省）：
// 跟流时长与在途陈旧界限共用同一界限——超过它仍无终态的运行不可能再
// 产生后续事件。
func (s *Dialogue) followLimit() time.Duration {
	if s.followTTL > 0 {
		return s.followTTL
	}
	return defaultFollowTTL
}

// followRun 是快照后的跟流阶段，事件源两路择一。中继优先：本实例内存
// 里有该在途运行（userKey + threadID + runID 全等）即由 relayFollowLoop
// 整轮重放并实时续接；中继在一帧写出前就收走了条目（relayOutcomeEmpty）
// 则切回查库路——此时什么都没发出去，不会重复。未命中（未装配中继、跨
// 实例 / 重启、缓冲已降级或清理、runId 不符）同样回落查库路：自
// active.runID 的 RUN_STARTED（本次快照读取中的下标 active.index）起整轮
// 重放已落库事件，再按固定间隔轮询增量——行为与没有中继时一致。已写出
// 部分帧才被中继收走（relayOutcomeCut）不能切回（已转发的帧会再重放一
// 遍），以合成的 RUN_ERROR 显式收口：页面据此知道输出不完整，而不是把
// 截断的回答当成完整。
func (s *Dialogue) followRun(w nethttp.ResponseWriter, r *nethttp.Request, threadID, userKey string, active activeRun) {
	flusher, ok := w.(nethttp.Flusher)
	if !ok {
		return
	}
	if s.relay != nil {
		if sub, hit := s.relay.Subscribe(userKey, threadID, active.runID); hit {
			switch relayFollowLoop(r.Context(), w, flusher, sub, followPollInterval, s.followLimit()) {
			case relayOutcomeEmpty:
				s.followTrack(r, w, flusher, threadID, userKey, active)
			case relayOutcomeCut:
				writeFollowEvent(w, flusher, aguievents.NewRunErrorEvent(relayInterruptedMessage, aguievents.WithRunID(active.runID)))
			}
			return
		}
	}
	s.followTrack(r, w, flusher, threadID, userKey, active)
}

// followTrack 是查库路的跟流（未命中中继、或中继在一帧写出前收走条目
// 时走）：自 active.runID 的 RUN_STARTED 起整轮重放已落库事件，按固定间
// 隔轮询增量到其终态。
func (s *Dialogue) followTrack(r *nethttp.Request, w nethttp.ResponseWriter, flusher nethttp.Flusher, threadID, userKey string, active activeRun) {
	followLoop(r.Context(), w, flusher, func() ([]session.TrackEvent, error) {
		return s.trackEvents(r, threadID, userKey)
	}, active.runID, active.index, s.followLimit())
}

// relayOutcome 是中继跟流的收尾形态，决定调用方能否切回查库路。
type relayOutcome int

const (
	// relayOutcomeTerminal：真实终态帧已写出，整轮完整交付。
	relayOutcomeTerminal relayOutcome = iota
	// relayOutcomeEmpty：一帧未写就跟流结束（订阅被中继收走或截止到
	// 期），切回查库路不会重复。
	relayOutcomeEmpty
	// relayOutcomeCut：已写出部分帧但没有终态——切回查库会把已转发的
	// 帧再重放一遍。
	relayOutcomeCut
	// relayOutcomeGone：客户端断开或写失败，无从续写。
	relayOutcomeGone
)

// relayFollowLoop 是中继命中的跟流驱动（独立成函数以便直测）：自序号 0
// 起重放订阅的全部已缓冲帧，再按序号续接实时帧——帧载荷已是事件 JSON，
// 原样写成 SSE data 帧，不再重新序列化。退出条件：终态帧（RUN_FINISHED /
// RUN_ERROR）写出即返回（其后的缓冲帧不再续写）、运行结束且缓冲读尽、
// 订阅被中继关闭（条目脱离：超限降级 / 被替换 / 中继关闭）、ttl 到期、
// 客户端断开（ctx 取消）或写失败；任何出口都退订。无新帧的空闲等待每满
// idle 写一条 SSE 心跳注释保活（与 followLoop 同节奏）。
func relayFollowLoop(ctx context.Context, w nethttp.ResponseWriter, flusher nethttp.Flusher, sub *relay.Subscription, idle time.Duration, ttl time.Duration) relayOutcome {
	defer sub.Close()
	deadline := time.NewTimer(ttl)
	defer deadline.Stop()
	written := 0
	// ended 是中继侧先行收尾（订阅终结、截止到期）时的收口形态：客户端
	// 还在才谈得上切回或补写终态。
	ended := func() relayOutcome {
		switch {
		case ctx.Err() != nil:
			return relayOutcomeGone
		case written == 0:
			return relayOutcomeEmpty
		default:
			return relayOutcomeCut
		}
	}
	for {
		frames, ok := sub.Pending()
		if !ok {
			return ended()
		}
		if len(frames) > 0 {
			for _, frame := range frames {
				if ctx.Err() != nil {
					return relayOutcomeGone
				}
				if !writeFollowPayload(w, flusher, frame.Payload) {
					return relayOutcomeGone
				}
				written++
				if frame.Terminal {
					return relayOutcomeTerminal
				}
			}
			continue
		}
		idleTimer := time.NewTimer(idle)
		select {
		case <-ctx.Done():
			idleTimer.Stop()
			return relayOutcomeGone
		case <-sub.Notify():
			idleTimer.Stop()
		case <-idleTimer.C:
			writeFollowComment(w, flusher)
		case <-deadline.C:
			idleTimer.Stop()
			return ended()
		}
	}
}

// followLoop 是跟流的纯驱动（独立成函数以便直测）：fetch 每次返回全量
// track 事件，首次拉取立即执行（重放段不等轮询间隔），其后转发 baseline
// （在途运行 RUN_STARTED 下标）之后 runID 边界内的事件直到其终态。退出
// 条件：终态转发完成、ttl 到期、客户端断开（ctx 取消）或写失败。无新增
// 事件的轮次写一条 SSE 心跳注释保活；单次拉取失败不终结跟流（瞬时存储
// 抖动只影响该轮增量）。同一会话并发运行被框架禁止，边界内事件必属该
// 运行：同 runId 的 RUN_STARTED 属重放段（快照已排除在途运行自身事件），
// 照常转发；其他运行的 RUN_STARTED 视为状态异常，立即关流（不误转发
// 他人的事件）。
func followLoop(ctx context.Context, w nethttp.ResponseWriter, flusher nethttp.Flusher, fetch func() ([]session.TrackEvent, error), runID string, baseline int, ttl time.Duration) {
	deadline := time.Now().Add(ttl)
	lastCount := baseline
	for {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		events, err := fetch()
		if err != nil {
			slog.WarnContext(ctx, "dialogue history follow: load track events failed", "error", err)
			writeFollowComment(w, flusher)
		} else if len(events) > lastCount {
			for _, trackEvent := range events[lastCount:] {
				if len(trackEvent.Payload) == 0 {
					continue
				}
				evt, err := aguievents.EventFromJSON(trackEvent.Payload)
				if err != nil {
					continue
				}
				switch e := evt.(type) {
				case *aguievents.RunStartedEvent:
					if e.RunID() != runID {
						return
					}
					if !writeFollowEvent(w, flusher, evt) {
						return
					}
				case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
					if !writeFollowEvent(w, flusher, evt) {
						return
					}
					return
				default:
					if !writeFollowEvent(w, flusher, evt) {
						return
					}
				}
			}
			lastCount = len(events)
		} else {
			writeFollowComment(w, flusher)
		}
		timer := time.NewTimer(followPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// writeFollowEvent 转发单条事件为 SSE data 帧；写失败（客户端断开）返
// 回 false 结束跟流。
func writeFollowEvent(w nethttp.ResponseWriter, flusher nethttp.Flusher, evt aguievents.Event) bool {
	data, err := json.Marshal(evt)
	if err != nil {
		return true
	}
	return writeFollowPayload(w, flusher, data)
}

// writeFollowPayload 把已是事件 JSON 的载荷原样写成 SSE data 帧（跟流两
// 路共用的帧写出面：查库路经 json.Marshal，中继路的载荷在缓冲时已序列
// 化）；写失败（客户端断开）返回 false 结束跟流。
func writeFollowPayload(w nethttp.ResponseWriter, flusher nethttp.Flusher, payload []byte) bool {
	if _, err := w.Write([]byte("data: ")); err != nil {
		return false
	}
	if _, err := w.Write(payload); err != nil {
		return false
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// writeFollowComment 写一条 SSE 心跳注释保活；写失败由下一轮循环的
// r.Context().Err() 或写路径错误收束。
func writeFollowComment(w nethttp.ResponseWriter, flusher nethttp.Flusher) {
	_, _ = w.Write([]byte(": ping\n\n"))
	flusher.Flush()
}

// trackEvents 取全量 AG-UI track 事件：优先走会话存储的轨道读取接口
// （不整会话载入），否则回落 GetSession + 会话内轨道快照。无轨道记录
// （存量会话/空会话）按空集处理。
func (s *Dialogue) trackEvents(r *nethttp.Request, threadID, userKey string) ([]session.TrackEvent, error) {
	key := session.Key{AppName: s.appName, UserID: userKey, SessionID: threadID}
	if reader, ok := s.sessions.(trackEventReader); ok {
		events, err := reader.GetTrackEvents(r.Context(), key, aguiTrackName)
		if err != nil {
			if isEmptyTrackEvents(err) {
				return nil, nil
			}
			return nil, err
		}
		return events.Events, nil
	}
	sess, err := s.sessions.GetSession(r.Context(), key)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, nil
	}
	events, err := sess.GetTrackEvents(aguiTrackName)
	if err != nil {
		if isEmptyTrackEvents(err) {
			return nil, nil
		}
		return nil, err
	}
	return events.Events, nil
}

// isEmptyTrackEvents 判定「无轨道记录」类错误：视为空集而非故障。
func isEmptyTrackEvents(err error) bool {
	return errors.Is(err, session.ErrTracksEmpty) || errors.Is(err, session.ErrTrackEventsNotFound)
}

// collectMainlineMessageIDs 收集主线各运行的全部消息 ID：逐条解码 track
// 载荷，以 RUN_STARTED(runId) → RUN_FINISHED/RUN_ERROR 划运行边界，边界
// 内的文本消息、思考段落、工具结果消息与用户消息都计入。mainlineRuns
// 为运行归属边界（树内锚定的主线 run_id 与经 resumeRunIDsOf 归属进来的
// 续跑运行），边界之外（兄弟分支）的事件被排除。flushOnlyRuns 中的运行
// 只收敛其 RUN_STARTED 处暂存的用户消息（在途这一轮的用户消息要进快
// 照），自身消息不计入——跟流形态下在途运行的全部消息由重放段提供，
// 计入快照会重叠。
func collectMainlineMessageIDs(events []session.TrackEvent, mainlineRuns, flushOnlyRuns map[string]bool) map[string]bool {
	ids := make(map[string]bool)
	if len(events) == 0 || (len(mainlineRuns) == 0 && len(flushOnlyRuns) == 0) {
		return ids
	}
	current := ""
	// pendingUserIDs 暂存「等运行开始」的用户消息 ID：用户消息 CustomEvent
	// 在其所属运行的 RUN_STARTED 之前写入 track（框架 run 启动先记录入站
	// 消息再发 RUN_STARTED），归属要看到下一个 RUN_STARTED 的 runId 才
	// 能判定；非主线/在途运行的 RUN_STARTED 即丢弃暂存。
	var pendingUserIDs []string
	inMainline := func() bool { return current != "" && mainlineRuns[current] }
	flushPending := func() {
		for _, id := range pendingUserIDs {
			ids[id] = true
		}
		pendingUserIDs = pendingUserIDs[:0]
	}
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
			switch {
			case mainlineRuns[current] || flushOnlyRuns[current]:
				flushPending()
			default:
				pendingUserIDs = pendingUserIDs[:0]
			}
		case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
			current = ""
		case *aguievents.TextMessageStartEvent:
			if inMainline() && e.MessageID != "" {
				ids[e.MessageID] = true
			}
		case *aguievents.TextMessageChunkEvent:
			if inMainline() && e.MessageID != nil && *e.MessageID != "" {
				ids[*e.MessageID] = true
			}
		case *aguievents.ReasoningMessageStartEvent:
			if inMainline() && e.MessageID != "" {
				ids[e.MessageID] = true
			}
		case *aguievents.ReasoningMessageChunkEvent:
			if inMainline() && e.MessageID != nil && *e.MessageID != "" {
				ids[*e.MessageID] = true
			}
		case *aguievents.ToolCallResultEvent:
			if inMainline() && e.MessageID != "" {
				ids[e.MessageID] = true
			}
		case *aguievents.ToolCallStartEvent:
			// 纯工具调用轮没有文本消息事件（只有 TOOL_CALL_START/ARGS/END），
			// 助手消息只能按 parentMessageId 收集；漏收会让快照只剩工具结果
			// 消息，前端折叠成名称未知的孤儿工具项。
			if inMainline() && e.ParentMessageID != nil && *e.ParentMessageID != "" {
				ids[*e.ParentMessageID] = true
			}
		case *aguievents.CustomEvent:
			// 用户消息以自定义事件持久化进 track（载荷即消息本体，记录
			// 在所属运行 RUN_STARTED 之前）；其名称常量在框架 internal
			// 包内，按载荷形状识别。
			if e.Value == nil {
				continue
			}
			var msg struct {
				ID string `json:"id"`
			}
			if data, err := json.Marshal(e.Value); err != nil || json.Unmarshal(data, &msg) != nil || msg.ID == "" {
				continue
			}
			switch {
			case current == "":
				pendingUserIDs = append(pendingUserIDs, msg.ID)
			case mainlineRuns[current]:
				ids[msg.ID] = true
			}
		}
	}
	return ids
}

// writeSnapshot 取框架快照流并按主线消息 ID 过滤后写出：逐事件透传
// （RUN_STARTED / RUN_FINISHED 原样），MESSAGES_SNAPSHOT 改写为其主线
// 子集。keepSyntheticTerminal 为 false（跟流形态）时抑制合成终态
// RUN_FINISHED/RUN_ERROR(dialogue-history)——该形态的终态由真实运行提
// 供，合成终态会让前端把跟流段误判为已收口。快照顺序保持框架折叠结果
// （时序），前端解析复用既有管线。
func (s *Dialogue) writeSnapshot(w nethttp.ResponseWriter, r *nethttp.Request, threadID string, messageIDs map[string]bool, keepSyntheticTerminal bool) {
	flusher, ok := w.(nethttp.Flusher)
	if !ok {
		writeDialogueJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(nethttp.StatusOK)

	stream, err := s.snapshotter.MessagesSnapshot(r.Context(), &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    dialogueSnapshotRunID,
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "dialogue history: snapshot failed", "error", err)
		return
	}
	for evt := range stream {
		payload := evt
		if snapshot, isSnapshot := evt.(*aguievents.MessagesSnapshotEvent); isSnapshot {
			payload = filterSnapshotMessages(snapshot, messageIDs)
		} else if !keepSyntheticTerminal && isSyntheticTerminal(evt) {
			continue
		}
		data, err := json.Marshal(payload)
		if err != nil {
			continue
		}
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(data)
		_, _ = w.Write([]byte("\n\n"))
		flusher.Flush()
	}
}

// isSyntheticTerminal 判定事件是否为快照合成运行（dialogue-history）的
// 终态事件：跟流形态下予以抑制。
func isSyntheticTerminal(evt aguievents.Event) bool {
	switch e := evt.(type) {
	case *aguievents.RunFinishedEvent:
		return e.RunID() == dialogueSnapshotRunID
	case *aguievents.RunErrorEvent:
		return e.RunID() == dialogueSnapshotRunID
	default:
		return false
	}
}

// filterSnapshotMessages 以主线消息 ID 集过滤快照消息：不在集合内的
// 消息（兄弟分支、活动占位等）剔除，顺序保持折叠结果。
func filterSnapshotMessages(snapshot *aguievents.MessagesSnapshotEvent, messageIDs map[string]bool) *aguievents.MessagesSnapshotEvent {
	if snapshot == nil {
		return nil
	}
	messages := make([]aguievents.Message, 0, len(snapshot.Messages))
	for _, message := range snapshot.Messages {
		if messageIDs[message.ID] {
			messages = append(messages, message)
		}
	}
	return aguievents.NewMessagesSnapshotEvent(messages)
}
