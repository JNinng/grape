// dialogue_history.go 是主线过滤快照端点（POST /dialogue/history）：框架
// 的 /agui/history 快照无分支概念——MESSAGES_SNAPSHOT 读会话全量 track
// 事件后折叠，会把所有分支混排。本端点经公开接口（会话存储的
// GetTrackEvents）取全量 track 事件，以主线各轮次的 run_id（运行启动时
// 由适配层锚定落库在 A 行）为运行边界收集主线消息 ID，并并入在途运行
// （track 末段无终态的 RUN_STARTED）后取框架快照按该 ID 集过滤组装——
// SSE 事件形状与 /agui/history 对齐（RUN_STARTED → MESSAGES_SNAPSHOT →
// RUN_FINISHED），前端解析复用既有快照管线。
//
// 会话存在在途运行时（刷新/断连后重进本页的恢复场景），快照写出后进入
// 跟流阶段：按固定间隔增量拉取 track 事件，转发在途运行的后续事件直到
// 其终态（RUN_FINISHED/RUN_ERROR）即关流——在途输出据此渐进续播，不依
// 赖原 SSE 连接存活（框架运行上下文与客户端断连解耦，运行会继续跑完）。
// 跟流最长持续 followTTL（与运行超时对齐）；无在途运行时快照后立即关
// 流，与一次性快照形态兼容。
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	nethttp "net/http"
	"time"

	"grape/internal/agent/identity"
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

// trackEventReader 是会话存储的轨道读取能力（框架 session/postgres 已
// 实现；以本地接口断言，不引入框架 internal 依赖）。
type trackEventReader interface {
	GetTrackEvents(ctx context.Context, key session.Key, track session.Track, opts ...session.Option) (*session.TrackEvents, error)
}

// handleHistory 处理 POST /dialogue/history：请求体 {threadId}，响应为
// SSE 主线过滤快照流（有在途运行时快照后跟流至其终态）。非树会话走既
// 有 /agui/history，不在本端点语义内。
func (s *Dialogue) handleHistory(w nethttp.ResponseWriter, r *nethttp.Request) {
	req, ok := decodeDialogueRequest[struct {
		ThreadID string `json:"threadId"`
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
	trackEvents, err := s.trackEvents(r, req.ThreadID, userKey)
	if err != nil {
		slog.ErrorContext(r.Context(), "dialogue history: load track events failed", "error", err)
		writeDialogueJSON(w, nethttp.StatusInternalServerError, map[string]string{"message": "internal error"})
		return
	}
	runIDs := mainlineRunIDsOf(tree)
	// 在途运行并入主线集合：树化会话上的在途运行必为主线构造（resolver
	// 对树化会话 fail-closed 注入主线分支 key），其 runId 尚未落 A 行或
	// 恢复续跑换了 runId 时，快照与跟流仍把本轮消息收进主线视图。
	if active := activeRunIDOf(trackEvents); active != "" {
		runIDs[active] = true
		s.writeSnapshot(w, r, req.ThreadID, collectMainlineMessageIDs(trackEvents, runIDs))
		s.followRun(w, r, req.ThreadID, userKey, active, len(trackEvents))
		return
	}
	s.writeSnapshot(w, r, req.ThreadID, collectMainlineMessageIDs(trackEvents, runIDs))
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

// activeRunIDOf 从 track 事件流推导在途运行：最后一个 RUN_STARTED 之后
// 尚无终态事件（RUN_FINISHED/RUN_ERROR）即该 runId 在途。同一会话的并
// 发运行被框架禁止、事件按单写者有序，运行边界以最近一条 RUN_STARTED
// 划定即可；无在途返回空串。
func activeRunIDOf(events []session.TrackEvent) string {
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
		}
	}
	return current
}

// followRun 是快照后的跟流阶段：按固定间隔增量拉取 track 事件，转发
// runID 运行边界内的后续事件，转发到其终态（RUN_FINISHED/RUN_ERROR）
// 即关流。baseline 是快照时的 track 事件条数（快照已覆盖此前事件，只
// 转发其后增量）；followTTL 与运行超时对齐（≤0 取缺省）。
func (s *Dialogue) followRun(w nethttp.ResponseWriter, r *nethttp.Request, threadID, userKey, runID string, baseline int) {
	flusher, ok := w.(nethttp.Flusher)
	if !ok {
		return
	}
	ttl := s.followTTL
	if ttl <= 0 {
		ttl = defaultFollowTTL
	}
	followLoop(r.Context(), w, flusher, func() ([]session.TrackEvent, error) {
		return s.trackEvents(r, threadID, userKey)
	}, runID, baseline, ttl)
}

// followLoop 是跟流的纯驱动（独立成函数以便直测）：fetch 每次返回全量
// track 事件，转发 baseline 之后 runID 边界内的新事件直到其终态。退出
// 条件：终态转发完成、ttl 到期、客户端断开（ctx 取消）或写失败。每个
// 拉取间隔写一条 SSE 心跳注释保活；单次拉取失败不终结跟流（瞬时存储
// 抖动只影响该轮增量）。同一会话并发运行被框架禁止，边界内事件必属该
// 运行；出现其他运行的 RUN_STARTED 视为状态异常，立即关流（不误转发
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
		timer := time.NewTimer(followPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		events, err := fetch()
		if err != nil {
			slog.WarnContext(ctx, "dialogue history follow: load track events failed", "error", err)
			writeFollowComment(w, flusher)
			continue
		}
		if len(events) <= lastCount {
			writeFollowComment(w, flusher)
			continue
		}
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
				// 快照基线内该运行已开启：边界内不应再出现新的
				// RUN_STARTED（出现即状态异常）。
				if e.RunID() != runID {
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
	}
}

// writeFollowEvent 转发单条事件为 SSE data 帧；写失败（客户端断开）返
// 回 false 结束跟流。
func writeFollowEvent(w nethttp.ResponseWriter, flusher nethttp.Flusher, evt aguievents.Event) bool {
	data, err := json.Marshal(evt)
	if err != nil {
		return true
	}
	if _, err := w.Write([]byte("data: ")); err != nil {
		return false
	}
	if _, err := w.Write(data); err != nil {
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
// 内的文本消息、思考段落、工具结果消息与用户消息都计入。主线运行之外
// （兄弟分支）的事件被排除。
func collectMainlineMessageIDs(events []session.TrackEvent, mainlineRuns map[string]bool) map[string]bool {
	ids := make(map[string]bool)
	if len(mainlineRuns) == 0 || len(events) == 0 {
		return ids
	}
	current := ""
	// pendingUserIDs 暂存「等运行开始」的用户消息 ID：用户消息 CustomEvent
	// 在其所属运行的 RUN_STARTED 之前写入 track（框架 run 启动先记录入站
	// 消息再发 RUN_STARTED），归属要看到下一个 RUN_STARTED 的 runId 才
	// 能判定；非主线运行的 RUN_STARTED 即丢弃暂存。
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
			if mainlineRuns[current] {
				flushPending()
			} else {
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
// 子集。快照顺序保持框架折叠结果（时序），前端解析复用既有管线。
func (s *Dialogue) writeSnapshot(w nethttp.ResponseWriter, r *nethttp.Request, threadID string, messageIDs map[string]bool) {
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
