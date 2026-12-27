package agent

// /agui/history 跟流守卫：track 事件同时间戳时不丢不重。上游以「时间戳
// 严格大于」过滤游标时，同微秒落库的事件整批被跳过；现行框架版本以存储
// 位置续读（接入方式见 operations.md 框架升级检查单第 3 条）。内存后端
// 用例无门控，PG 后端用例的套件与环境变量见 session_pg_test.go。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// sessionFollowSharedAt 是跟流用例全部 track 事件的时刻：带亚微秒分量，
// payload 纳秒值与 created_at 微秒列不等，按时间戳过滤的读取无从区分事件。
var sessionFollowSharedAt = time.Date(2026, 12, 26, 12, 0, 0, 600, time.UTC)

// sessionFollowWait 是等待单帧与关流的宽限：跟流按框架 flush 间隔（默认
// 1s）轮询，两批增量各占一个 tick。
const sessionFollowWait = 5 * time.Second

// TestStack_when_track_events_share_timestamp_in_memory_follow_streams_each_once
// 验证内存会话后端上 /agui/history 跟流对同时间戳事件不丢不重：内存后端
// 追加即编号，跟流按位置续读。
func TestStack_when_track_events_share_timestamp_in_memory_follow_streams_each_once(t *testing.T) {
	svc, cleanupSvc, err := NewMemorySessionService()
	if err != nil {
		t.Fatalf("memory session service: %v", err)
	}
	defer cleanupSvc()
	sessionAssertHistoryFollowStreamsTailOnce(t, sessionFollowStoreOf(t, svc))
}

// TestPGSession_when_track_events_share_timestamp_follow_streams_each_once
// 验证 PG 会话后端上同一场景：带位置读取按 (created_at, id) 续读，同微秒
// 落库的尾事件全部进入跟流。
func TestPGSession_when_track_events_share_timestamp_follow_streams_each_once(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc()
	sessionAssertHistoryFollowStreamsTailOnce(t, sessionFollowStoreOf(t, svc))
}

// sessionFollowStore 是跟流用例直接写 track 所需的会话后端能力：会话服务
// 加 track 追加（框架 session.TrackService，内存与 PG 后端都实现）。
type sessionFollowStore interface {
	session.Service
	session.TrackService
}

// sessionAssertHistoryFollowStreamsTailOnce 在给定会话后端上验证 /agui/history
// 跟流不丢不重：先以「提问 + 进行中的回答」建 track（无终态，快照尾部进入
// 跟流），首份快照与首帧增量可见后各追加一批同刻事件——第一批与游标事件
// 同刻（边界），第二批三条同刻（批内），两批由不同 tick 读到。断言流内
// 事件恰为快照头加按写入序的四个尾事件，各一次，以 RUN_FINISHED 收口；
// 按时间戳过滤的存储在首帧前即丢光增量，用例以等待超时判负。
func sessionAssertHistoryFollowStreamsTailOnce(t *testing.T, svc sessionFollowStore) {
	t.Helper()
	stack, err := NewStackWithOptions(sessionStackConf(nil), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil)
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	defer stack.Close()

	const threadID = "thread-follow-same-timestamp"
	sess, err := svc.CreateSession(context.Background(), sessionKey(threadID), session.StateMap{})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionAppendTrackAt(t, svc, sess, sessionFollowSharedAt,
		sessionUserMessageTrackEvent("u-1", "续写这轮回答"),
		aguievents.NewRunStartedEvent(threadID, "run-live"),
		aguievents.NewTextMessageStartEvent("a-1", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("a-1", "seed"),
	)

	// 请求在后台跟流到终态；用例判负时请求仍未闭合，随 ctx 取消收尾。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &lockedRecorder{rec: httptest.NewRecorder()}
	served := make(chan struct{})
	go func() {
		defer close(served)
		body := `{"threadId":"` + threadID + `","runId":"snap-follow","messages":[]}`
		req := httptest.NewRequest(http.MethodPost, "/agui/history", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		sessionIdentityHandler(stack.Handler()).ServeHTTP(rec, req)
	}()

	// 帧可见即游标已越过该事件，此后追加的增量由后续 tick 读取。
	sessionWaitHistoryFrame(t, rec, served, "MESSAGES_SNAPSHOT")
	sessionAppendTrackAt(t, svc, sess, sessionFollowSharedAt,
		aguievents.NewTextMessageContentEvent("a-1", "tail-1"),
	)
	sessionWaitHistoryFrame(t, rec, served, "TEXT_MESSAGE_CONTENT:tail-1")
	sessionAppendTrackAt(t, svc, sess, sessionFollowSharedAt,
		aguievents.NewTextMessageContentEvent("a-1", "tail-2"),
		aguievents.NewTextMessageEndEvent("a-1"),
		aguievents.NewRunFinishedEvent(threadID, "run-live"),
	)

	select {
	case <-served:
	case <-time.After(sessionFollowWait):
		_, body := rec.snapshot()
		t.Fatalf("follow stream not closed by the terminal event:\n%s", body)
	}
	code, body := rec.snapshot()
	if code != http.StatusOK {
		t.Fatalf("history status = %d, want 200\n%s", code, body)
	}
	want := []string{
		"RUN_STARTED", "MESSAGES_SNAPSHOT",
		"TEXT_MESSAGE_CONTENT:tail-1",
		"TEXT_MESSAGE_CONTENT:tail-2", "TEXT_MESSAGE_END", "RUN_FINISHED",
	}
	if got := sessionEventKeys(t, body); !slices.Equal(got, want) {
		t.Fatalf("history stream events = %v, want %v", got, want)
	}
}

// sessionFollowStoreOf 断言会话服务可直接追加 track 事件。
func sessionFollowStoreOf(t *testing.T, svc session.Service) sessionFollowStore {
	t.Helper()
	store, ok := svc.(sessionFollowStore)
	if !ok {
		t.Fatalf("session service %T cannot append track events", svc)
	}
	return store
}

// sessionAppendTrackAt 把事件以同一时刻追加进会话 track。
func sessionAppendTrackAt(t *testing.T, svc sessionFollowStore, sess *session.Session, at time.Time, events ...aguievents.Event) {
	t.Helper()
	for _, evt := range events {
		payload, err := evt.ToJSON()
		if err != nil {
			t.Fatalf("encode track event: %v", err)
		}
		err = svc.AppendTrackEvent(context.Background(), sess, &session.TrackEvent{
			Track:     aguiTrackName,
			Payload:   payload,
			Timestamp: at,
		})
		if err != nil {
			t.Fatalf("append track event: %v", err)
		}
	}
}

// sessionUserMessageTrackEvent 按快照归约校验形态构造用户消息事件（role
// 必须为 user）：快照自此起算，跟流随之成立。
func sessionUserMessageTrackEvent(id, content string) aguievents.Event {
	return aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Content string `json:"content"`
	}{ID: id, Role: "user", Content: content}))
}

// sessionWaitHistoryFrame 等待在途 /history 响应体出现指定事件键；流在
// 帧出现前闭合或超出宽限即判负，并倾倒已写响应体。
func sessionWaitHistoryFrame(t *testing.T, rec *lockedRecorder, served <-chan struct{}, want string) {
	t.Helper()
	deadline := time.Now().Add(sessionFollowWait)
	for {
		if _, body := rec.snapshot(); slices.Contains(sessionEventKeys(t, body), want) {
			return
		}
		select {
		case <-served:
			_, body := rec.snapshot()
			t.Fatalf("history stream closed before %q:\n%s", want, body)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_, body := rec.snapshot()
			t.Fatalf("history stream missing %q within %v:\n%s", want, sessionFollowWait, body)
		}
	}
}
