package agent

// Agent 会话存储 PG 集成测试：持久、userKey 隔离、TTL、压缩投影、/history
// 与 cancel。套件、环境变量、装载口径与测试夹具依赖说明见 README「测试」。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/agent/identity"
	"grape/internal/biz"
	"grape/internal/conf"
	"grape/internal/data/pg_sqlc/deploy"

	// 进程时区与生产一致（cmd/server 同样空导入）：框架自建池在 Go 侧直接
	// 写 time.Now()，只有进程时区也是 UTC，落库墙钟才与角色级会话时区同口径。
	_ "grape/pkg/utc"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jninng/trpc_agent_go_ack/acktest"
	"google.golang.org/protobuf/types/known/durationpb"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// sessionTestDatabase 是本套件专属测试库；其余测试库绝不触碰。
const sessionTestDatabase = "grape_agent_session_test"

// sessionGrapeUPassword 与 role.sql 占位符替换值：grape_u 的既定测试口令。
const sessionGrapeUPassword = "grape_u_pwd"

// 全栈测试共用的会话键要素：app 名、租户与用户（userKey = t-1:7）。
const (
	sessionAppName = "grape-agent"
	sessionTenant  = "t-1"
	sessionUserID  = int64(7)
)

// sessionSetupDatabase 重建专属测试库并按 TestDeployFiles 全清单部署（清单
// 含 agent_session.sql，框架六表由它预建），返回 grape_u DSN。
func sessionSetupDatabase(t *testing.T) string {
	t.Helper()
	adminDSN := os.Getenv("GRAPE_SESSION_TEST_ADMIN_DSN")
	if adminDSN == "" {
		t.Skip("GRAPE_SESSION_TEST_ADMIN_DSN not set, skip agent session storage integration tests")
	}
	ctx := context.Background()

	cfg, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	// 管理面连接同样固定 UTC 会话：清单装载里的 CURRENT_TIMESTAMP 与模板
	// 克隆路径（deploy.connectAdmin）同口径。
	deploy.ForceSessionUTC(cfg)
	cfg.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+sessionTestDatabase+" WITH (FORCE)"); err != nil {
		t.Fatalf("drop test database: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+sessionTestDatabase); err != nil {
		t.Fatalf("create test database: %v", err)
	}

	// 全清单装载：TestDeployFiles（生产清单 + 测试种子），含
	// agent_session.sql。文件含多语句与 DO 块，走 simple protocol。
	deployDir, err := deploy.DeployDir()
	if err != nil {
		t.Fatalf("locate deploy dir: %v", err)
	}
	if err := deploy.ValidateDeployFiles(deployDir); err != nil {
		t.Fatalf("validate deploy files: %v", err)
	}
	// deployCfg 浅拷贝共享 RuntimeParams，上一句的 UTC 约定一并继承。
	deployCfg := *cfg
	deployCfg.Database = sessionTestDatabase
	deployCfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	deployConn, err := pgx.ConnectConfig(ctx, &deployCfg)
	if err != nil {
		t.Fatalf("connect deploy: %v", err)
	}
	defer deployConn.Close(ctx)
	// role.sql 的角色目录操作是集群级的，跨测试包并发部署必须互斥。
	release, err := deploy.AcquireDeployLock(ctx)
	if err != nil {
		t.Fatalf("acquire deploy lock: %v", err)
	}
	defer release()
	for _, name := range deploy.TestDeployFiles() {
		sql, err := os.ReadFile(deployDir + "/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		deployed := deploy.ResolveDeployPasswords(string(sql), sessionGrapeUPassword, "test_u_pwd", deploy.TestOpsUPassword)
		if _, err := deployConn.Exec(ctx, deployed); err != nil {
			t.Fatalf("deploy %s: %v", name, err)
		}
	}
	// CONNECT 授权依赖库名，由部署方执行（与 deploy_db.md 口径一致）。
	if _, err := deployConn.Exec(ctx, "GRANT CONNECT ON DATABASE "+sessionTestDatabase+" TO grape_u, test_u, grape_ops_u"); err != nil {
		t.Fatalf("grant connect: %v", err)
	}

	dsn, err := sessionGrapeUDSN(adminDSN)
	if err != nil {
		t.Fatalf("build grape_u dsn: %v", err)
	}
	return dsn
}

// sessionGrapeUDSN 把管理员 DSN 改写为 grape_u 连接专属测试库的 DSN。
func sessionGrapeUDSN(adminDSN string) (string, error) {
	u, err := url.Parse(adminDSN)
	if err != nil {
		return "", err
	}
	u.User = url.UserPassword("grape_u", sessionGrapeUPassword)
	u.Path = "/" + sessionTestDatabase
	return u.String(), nil
}

// sessionSvcUnderTest 经生产装配函数构造会话服务（postgres 后端）。
func sessionSvcUnderTest(t *testing.T, grapeUDSN string, sessionTTL time.Duration) (session.Service, func()) {
	t.Helper()
	c := &conf.Agent{
		AppName: sessionAppName,
		SessionStorage: &conf.Agent_SessionStorage{
			SessionTtl: durationpb.New(sessionTTL),
		},
	}
	d := &conf.Data{Database: &conf.Data_Database{Master: &conf.Data_Database_Slot{Source: grapeUDSN}}}
	svc, cleanup, err := NewSessionService(c, d)
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	return svc, cleanup
}

// sessionKey 构造 userKey = tenant_id:user_id 的会话键。
func sessionKey(sessionID string) session.Key {
	return session.Key{AppName: sessionAppName, UserID: "t-1:7", SessionID: sessionID}
}

// sessionIdentityContext 以套件身份（t-1:7）包装 ctx：PG 后端的会话服务
// 经租户感知 Client（session_client.go）从认证 ctx 绑定 app.tenant_id
// （RLS），内存后端不受影响。直调 session.Service 的用例一律经本 helper
// 取 ctx——缺身份即 fail-closed。
func sessionIdentityContext() context.Context {
	return biz.WithIdentity(context.Background(), biz.Identity{TenantID: sessionTenant, UserID: sessionUserID})
}

// sessionIdentityContextFor 以指定会话键的 userKey 现算身份：RLS 的租户
// 边界取 ctx 身份、应用层归属取会话键 user_id，跨租户/跨用户可见性用例
// 按此分离两层口径。
func sessionIdentityContextFor(key session.Key) context.Context {
	tenant, uid, err := identity.DecodeUserKey(key.UserID)
	if err != nil {
		panic("invalid user key in test: " + err.Error())
	}
	return biz.WithIdentity(context.Background(), biz.Identity{TenantID: tenant, UserID: uid})
}

// sessionTenantConn 连接 grape_u 并把套件租户声明到连接级 GUC：RLS 下
// 直查 agent schema 五表必须先绑定 app.tenant_id，否则策略默认全拒。
// 连接是测试私有的，连接级声明不外泄。
func sessionTenantConn(t *testing.T, ctx context.Context, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect grape_u: %v", err)
	}
	if _, err := conn.Exec(ctx,
		"SELECT set_config('app.tenant_id', $1, false)", sessionTenant); err != nil {
		t.Fatalf("bind tenant for direct queries: %v", err)
	}
	return conn
}

// sessionUserTextEvent 构造带原文的用户消息事件（会话事件流的原料）。
func sessionUserTextEvent(content string) *event.Event {
	evt := event.New("b2-invocation", "user")
	evt.Response = &model.Response{
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.Message{Role: model.RoleUser, Content: content},
		}},
	}
	return evt
}

// TestPGSession_when_service_rebuilt_same_userkey_sees_persisted_events
// 验证跨请求持久与重启语义：同一 userKey 下写入的会话与事件，在服务
// 关闭、连接池重建（模拟进程重启）后仍完整可读，事件原文逐字保留。
func TestPGSession_when_service_rebuilt_same_userkey_sees_persisted_events(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()
	const rawText = "b2-raw-payload-persistent-marker"
	const sessID = "sess-persist"

	svc, cleanup := sessionSvcUnderTest(t, dsn, 0)
	sess, err := svc.CreateSession(ctx, sessionKey(sessID), nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := svc.AppendEvent(ctx, sess, sessionUserTextEvent(rawText)); err != nil {
		t.Fatalf("append event: %v", err)
	}
	cleanup()

	// 重建服务（新连接池）：等价于进程重启后的首查。
	svc2, cleanup2 := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup2()
	got, err := svc2.GetSession(ctx, sessionKey(sessID))
	if err != nil {
		t.Fatalf("get session after rebuild: %v", err)
	}
	if got == nil || got.ID != sessID {
		t.Fatalf("session after rebuild = %+v, want id %s", got, sessID)
	}
	var found string
	for _, evt := range got.Events {
		for _, choice := range evt.Response.Choices {
			found += choice.Message.Content
		}
	}
	if !strings.Contains(found, rawText) {
		t.Fatalf("persisted events lost raw content %q, got %q", rawText, found)
	}
}

// TestPGSession_when_other_userkey_reads_finds_nothing 验证跨用户
// userKey 隔离：会话归属锚定在 userKey 编码上，同租户其他用户与跨
// 租户用户都读不到该会话。
func TestPGSession_when_other_userkey_reads_finds_nothing(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()
	const sessID = "sess-isolated"

	svc, cleanup := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup()
	if _, err := svc.CreateSession(ctx, sessionKey(sessID), nil); err != nil {
		t.Fatalf("create session: %v", err)
	}

	for _, other := range []session.Key{
		{AppName: sessionAppName, UserID: "t-1:8", SessionID: sessID}, // 同租户其他用户
		{AppName: sessionAppName, UserID: "t-2:7", SessionID: sessID}, // 跨租户同编号用户
	} {
		// 读取方按其 userKey 现算身份：同租户用户 RLS 放行、应用层
		// user_id 过滤兜底；跨租户用户在 RLS 即被拒。
		got, err := svc.GetSession(sessionIdentityContextFor(other), other)
		if err != nil {
			t.Fatalf("get session as %s: %v", other.UserID, err)
		}
		if got != nil {
			t.Fatalf("user %s must not read user t-1:7 session", other.UserID)
		}
		list, err := svc.ListSessions(sessionIdentityContextFor(other),
			session.UserKey{AppName: sessionAppName, UserID: other.UserID})
		if err != nil {
			t.Fatalf("list sessions as %s: %v", other.UserID, err)
		}
		if len(list) != 0 {
			t.Fatalf("user %s listed %d foreign sessions, want 0", other.UserID, len(list))
		}
	}
}

// TestPGSession_when_ttl_configured_sets_expires_at 验证 TTL 配置生效
// 面：session_ttl 配置后写入行的 expires_at 落库（能设进框架即算，
// 不等过期），未配置时保持 NULL（永不过期）。
func TestPGSession_when_ttl_configured_sets_expires_at(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()

	svc, cleanup := sessionSvcUnderTest(t, dsn, time.Hour)
	defer cleanup()
	if _, err := svc.CreateSession(ctx, sessionKey("sess-ttl"), nil); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 对照组：未配置 TTL（0 = 永不过期）时 expires_at 保持 NULL。
	svc0, cleanup0 := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup0()
	if _, err := svc0.CreateSession(ctx, sessionKey("sess-ttl-zero"), nil); err != nil {
		t.Fatalf("create zero-ttl session: %v", err)
	}

	pool := sessionTenantConn(t, ctx, dsn)
	defer pool.Close(ctx)
	var zeroExpires *time.Time
	if err := pool.QueryRow(ctx,
		"SELECT expires_at FROM agent.agent_session_states WHERE session_id = $1", "sess-ttl-zero",
	).Scan(&zeroExpires); err != nil {
		t.Fatalf("query zero-ttl expires_at: %v", err)
	}
	if zeroExpires != nil {
		t.Fatalf("zero-ttl expires_at = %v, want NULL", zeroExpires)
	}
	// 以 expires_at - created_at 的库内差值断言：两列同由框架写入，差值
	// 不受任何一侧时区解释的影响。
	var seconds float64
	if err := pool.QueryRow(ctx,
		"SELECT EXTRACT(EPOCH FROM (expires_at - created_at)) FROM agent.agent_session_states WHERE session_id = $1",
		"sess-ttl",
	).Scan(&seconds); err != nil {
		if err == pgx.ErrNoRows {
			t.Fatal("ttl session row missing")
		}
		t.Fatalf("query ttl diff: %v", err)
	}
	if seconds != 3600 {
		t.Fatalf("expires_at - created_at = %vs, want 3600s (session_ttl=1h)", seconds)
	}
}

// TestPGSession_when_persisted_track_rows_carry_utc_wall_clock 验证框架
// 自建池写入的时间列与业务池同口径（UTC 墙钟）：grape_u 会话时区为 UTC
// （role.sql 角色级默认，兜住 SQL 侧 CURRENT_TIMESTAMP），track 事件行的
// created_at 与事件 payload 时刻（带偏移的真实时刻）换算到 UTC 后一致
// （兜住 Go 侧 time.Now()，依赖进程时区 UTC）。任一侧缺失都相差一个时区
// 偏移——pgx 按 UTC 读回，API 下发的会话与事件时间随之整体偏移。
func TestPGSession_when_persisted_track_rows_carry_utc_wall_clock(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()

	pool := sessionTenantConn(t, ctx, dsn)
	defer pool.Close(ctx)
	var tz string
	if err := pool.QueryRow(ctx, "SHOW timezone").Scan(&tz); err != nil {
		t.Fatalf("show timezone: %v", err)
	}
	if tz != "UTC" {
		t.Fatalf("grape_u session timezone = %q, want UTC (role-level default)", tz)
	}

	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc()
	stack, err := NewStackWithOptions(sessionStackConf(nil), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil,
		WithModelOverride(acktest.NewScriptedModel("utc-script", acktest.Step{Text: "wall clock noted"})))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	defer stack.Close()
	const sessID = "sess-utc-wall-clock"
	sessionHasEvent(t, sessionEventTypes(t, sessionRunChat(t, sessionIdentityHandler(stack.Handler()), sessID, "run-utc", "hi")), "RUN_FINISHED")

	// track 事件在运行收尾期落库：轮询到行出现为止，逐行比对墙钟。
	deadline := time.Now().Add(3 * time.Second)
	for {
		var total, skewed int
		err := pool.QueryRow(ctx, `
			SELECT count(*),
			       count(*) FILTER (WHERE abs(EXTRACT(EPOCH FROM (
			           created_at - ((event->>'timestamp')::timestamptz AT TIME ZONE 'UTC')))) > 1)
			FROM agent.agent_session_track_events WHERE session_id = $1`, sessID).Scan(&total, &skewed)
		if err != nil {
			t.Fatalf("query track rows: %v", err)
		}
		if total > 0 {
			if skewed != 0 {
				t.Fatalf("%d of %d track rows carry a wall clock off from the payload instant", skewed, total)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("track events not persisted within polling window")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// capturingModel 包装脚本化模型，记录每次送入的模型请求：压缩断言的
// 观察点（投影副本改写了什么，session 事件流留了什么）。
type capturingModel struct {
	inner    model.Model
	mu       sync.Mutex
	requests []*model.Request
}

func (m *capturingModel) Info() model.Info { return m.inner.Info() }

func (m *capturingModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	return m.inner.GenerateContent(ctx, req)
}

func (m *capturingModel) snapshot() []*model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*model.Request, len(m.requests))
	copy(out, m.requests)
	return out
}

// callScriptModel 按模型调用序数回放脚本：第 N 次 GenerateContent 返回
// 第 N 步。与 acktest.ScriptedModel（按请求历史中工具消息数推进）不同，
// 它不受历史内容影响，可精确编排跨运行的多轮工具调用；脚本耗尽后重复
// 最后一步。
type callScriptModel struct {
	mu    sync.Mutex
	steps []acktest.Step
	calls int
}

func newCallScriptModel(steps ...acktest.Step) *callScriptModel {
	return &callScriptModel{steps: steps}
}

func (m *callScriptModel) Info() model.Info { return model.Info{Name: "call-script"} }

func (m *callScriptModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	idx := m.calls
	if idx >= len(m.steps) {
		idx = len(m.steps) - 1
	}
	step := m.steps[idx]
	m.calls++
	m.mu.Unlock()

	msg := model.Message{Role: model.RoleAssistant, Content: step.Text}
	finish := "stop"
	if len(step.ToolCalls) > 0 {
		finish = "tool_calls"
		for _, tc := range step.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      tc.Name,
					Arguments: []byte(tc.Args),
				},
			})
		}
	}
	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		ID: "call-script", Object: model.ObjectTypeChatCompletion, Done: true,
		Choices: []model.Choice{{Index: 0, Message: msg, FinishReason: &finish}},
	}
	close(ch)
	return ch, nil
}

// blockingModel 阻塞直到运行 ctx 被取消：cancel 生效验证的替身模型。
// started 在 GenerateContent 被调用时关闭，供用例确认运行真正进入
// 模型调用后再发取消，不靠固定延时竞速。
type blockingModel struct {
	block   time.Duration
	started chan struct{}
}

func newBlockingModel(block time.Duration) *blockingModel {
	return &blockingModel{block: block, started: make(chan struct{})}
}

func (*blockingModel) Info() model.Info { return model.Info{Name: "blocking"} }

func (m *blockingModel) GenerateContent(ctx context.Context, _ *model.Request) (<-chan *model.Response, error) {
	close(m.started)
	ch := make(chan *model.Response, 1)
	go func() {
		defer close(ch)
		select {
		case <-ctx.Done():
		case <-time.After(m.block):
		}
	}()
	return ch, nil
}

// sessionStackConf 组装全栈测试的骨架配置。
func sessionStackConf(comp *conf.Agent_Compression) *conf.Agent {
	return &conf.Agent{
		AppName:     sessionAppName,
		Llm:         &conf.Agent_LLM{Model: "stub"},
		Compression: comp,
		Agui: &conf.Agent_AGUI{
			BasePath:          "/agui",
			Timeout:           durationpb.New(30 * time.Second),
			HeartbeatInterval: durationpb.New(100 * time.Millisecond),
		},
	}
}

// sessionIdentityHandler 用注入身份的 ctx 包装 Stack handler：等价认证
// 中间件命中后的形态（agent 层测试不经过 Kratos 挂载，链上治理由
// internal/server 套件守卫）。
func sessionIdentityHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := biz.WithIdentity(r.Context(), biz.Identity{TenantID: sessionTenant, UserID: sessionUserID})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sessionPost 执行一次带身份的 POST 并返回响应记录。
func sessionPost(t *testing.T, h http.Handler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// sessionDataFrames 抽出 SSE 响应体的全部 data 帧。
func sessionDataFrames(body string) []string {
	var frames []string
	for _, line := range strings.Split(body, "\n") {
		if frame, ok := strings.CutPrefix(line, "data: "); ok {
			frames = append(frames, frame)
		}
	}
	return frames
}

// sessionEventTypes 解析 SSE 响应体中的事件类型序列。
func sessionEventTypes(t *testing.T, body string) []string {
	t.Helper()
	var types []string
	for _, frame := range sessionDataFrames(body) {
		var evt struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(frame), &evt); err != nil {
			t.Fatalf("parse sse event %q: %v", frame, err)
		}
		types = append(types, evt.Type)
	}
	return types
}

// sessionEventKeys 把 SSE 响应体的 data 帧折叠为「事件类型」序列，文本
// 增量事件带上增量（TEXT_MESSAGE_CONTENT:<delta>）：跟流断言据此逐帧比对
// 顺序、内容与重复。
func sessionEventKeys(t *testing.T, body string) []string {
	t.Helper()
	var keys []string
	for _, frame := range sessionDataFrames(body) {
		var evt struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal([]byte(frame), &evt); err != nil {
			t.Fatalf("parse sse event %q: %v", frame, err)
		}
		if evt.Type == "TEXT_MESSAGE_CONTENT" {
			keys = append(keys, evt.Type+":"+evt.Delta)
			continue
		}
		keys = append(keys, evt.Type)
	}
	return keys
}

// sessionHasEvent 断言事件序列包含指定类型。
func sessionHasEvent(t *testing.T, types []string, want string) {
	t.Helper()
	for _, typ := range types {
		if typ == want {
			return
		}
	}
	t.Fatalf("event types %v do not contain %q", types, want)
}

// sessionHasAnyEvent 断言事件序列包含任一给定类型。
func sessionHasAnyEvent(t *testing.T, types []string, want ...string) {
	t.Helper()
	for _, typ := range types {
		for _, w := range want {
			if typ == w {
				return
			}
		}
	}
	t.Fatalf("event types %v contain none of %v", types, want)
}

// sessionRunChat 走一次完整 AG-UI chat 并返回 SSE 响应体。
func sessionRunChat(t *testing.T, h http.Handler, threadID, runID, message string) string {
	t.Helper()
	body := `{"threadId":"` + threadID + `","runId":"` + runID + `","messages":[{"id":"m-` + runID + `","role":"user","content":"` + message + `"}]}`
	rec := sessionPost(t, h, "/agui/", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// sessionRunHistory 请求 /history 快照并返回 SSE 响应体。
func sessionRunHistory(t *testing.T, h http.Handler, threadID string) string {
	t.Helper()
	rec := sessionPost(t, h, "/agui/history", `{"threadId":"`+threadID+`","runId":"snap-1","messages":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("history status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// sessionWaitHistoryPoll 轮询 /history 直到快照包含期望文本：track 事件在
// 运行收尾期持久化，chat 流关闭与其落库之间存在窄窗口，轮询消除竞态
// （此处只做快照形态验证，跟流增量完整性由 session_follow_test.go 守卫）。
func sessionWaitHistoryPoll(t *testing.T, h http.Handler, threadID, wantContains string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		body := sessionRunHistory(t, h, threadID)
		if strings.Contains(body, wantContains) {
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("history snapshot missing %q after polling:\n%s", wantContains, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestPGSession_when_compaction_enabled_projection_placeholders_and_events_raw
// 验证压缩投影与事件原文的分野：第三次运行的模型请求里，首次运行的工具
// 结果（超阈值且在保护窗口外）被替换为携带 event_id 的占位符；事件流保留
// 全文，按 event_id 经 GetEventWindow 可取回原文。压缩单元按运行归属，故
// 必须跨运行构造历史。
func TestPGSession_when_compaction_enabled_projection_placeholders_and_events_raw(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()
	const (
		sessID    = "sess-compact"
		markerOne = "AGENT-MARKER-ONE-oversized-tool-result"
		markerTwo = "AGENT-MARKER-TWO-second-tool-result"
	)

	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc()

	scripted := newCallScriptModel(
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{ID: "call-1", Name: "echo",
			Args: `{"text":"` + markerOne + ` ` + strings.Repeat("x", 512) + `"}`}}},
		acktest.Step{Text: "first done"},
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{ID: "call-2", Name: "echo",
			Args: `{"text":"` + markerTwo + `"}`}}},
		acktest.Step{Text: "second done"},
		acktest.Step{Text: "third done"},
	)
	llm := &capturingModel{inner: scripted}
	stack, err := NewStackWithOptions(sessionStackConf(&conf.Agent_Compression{
		Enabled:             true,
		ToolResultMaxTokens: 1, // 阈值调到最小：任何非空结果都命中 Pass 1
	}), nil, svc, NewVectorStore(nil), biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(llm))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	defer stack.Close()
	h := sessionIdentityHandler(stack.Handler())

	// 三次运行同会话：run-1 产出 markerOne、run-2 产出 markerTwo、
	// run-3 纯文本。投影断言取 run-3 的模型请求。
	sessionHasEvent(t, sessionEventTypes(t, sessionRunChat(t, h, sessID, "run-1", "hi-one")), "RUN_FINISHED")
	sessionHasEvent(t, sessionEventTypes(t, sessionRunChat(t, h, sessID, "run-2", "hi-two")), "RUN_FINISHED")
	sessionHasEvent(t, sessionEventTypes(t, sessionRunChat(t, h, sessID, "run-3", "hi-three")), "RUN_FINISHED")

	// 事件流原文完整：两次工具结果都在 session 事件里（压缩只作用于
	// 请求投影副本）。
	got, err := svc.GetSession(ctx, sessionKey(sessID))
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	var sessionRaw strings.Builder
	for _, evt := range got.Events {
		if evt.Response == nil {
			continue
		}
		for _, choice := range evt.Response.Choices {
			sessionRaw.WriteString(choice.Message.Content)
		}
	}
	if !strings.Contains(sessionRaw.String(), markerOne) || !strings.Contains(sessionRaw.String(), markerTwo) {
		t.Fatalf("session events lost raw tool results:\n%s", sessionRaw.String())
	}

	// 库内事件表原文完整（grape_u 直读，排除内存视图假象）。
	pool := sessionTenantConn(t, ctx, dsn)
	defer pool.Close(ctx)
	var eventCount int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM agent.agent_session_events WHERE session_id = $1 AND event::text LIKE $2",
		sessID, "%"+markerOne+"%",
	).Scan(&eventCount); err != nil {
		t.Fatalf("query raw events: %v", err)
	}
	if eventCount == 0 {
		t.Fatal("raw tool result missing from agent_session_events table")
	}

	// 会话归属锚定 userKey 编码而非框架默认 "user"。
	var userID string
	if err := pool.QueryRow(ctx,
		"SELECT user_id FROM agent.agent_session_states WHERE session_id = $1", sessID,
	).Scan(&userID); err != nil {
		t.Fatalf("query session owner: %v", err)
	}
	if userID != "t-1:7" {
		t.Fatalf("session owner user_id = %q, want t-1:7", userID)
	}

	// run-3 的请求中 run-1 的工具结果（在保护窗口外）被占位符替换，
	// run-2（最近完成请求，受 keep_recent_requests=1 保护）保持原文。
	requests := llm.snapshot()
	if len(requests) < 5 {
		t.Fatalf("model saw %d requests, want >= 5", len(requests))
	}
	final := requests[len(requests)-1]
	var projected strings.Builder
	for _, msg := range final.Messages {
		projected.WriteString(msg.Content)
	}
	if strings.Contains(projected.String(), markerOne) {
		t.Fatalf("oversized historical tool result not compacted in projection:\n%s", projected.String())
	}
	if !strings.Contains(projected.String(), "event_id:") {
		t.Fatalf("projection placeholder missing event_id reference:\n%s", projected.String())
	}
	if !strings.Contains(projected.String(), markerTwo) {
		t.Fatal("recent protected tool result must stay intact in projection")
	}

	// 按占位符携带的 event_id 取回原文（WindowService 路径）；占位符
	// 的引用行是 event_id: <uuid> 形式。
	ref := regexp.MustCompile(`event_id:\s*([A-Za-z0-9-]+)`).FindStringSubmatch(projected.String())
	if ref == nil {
		t.Fatalf("cannot parse event_id from projection:\n%s", projected.String())
	}
	window, err := svc.(session.WindowService).GetEventWindow(ctx, session.EventWindowRequest{
		Key:           sessionKey(sessID),
		AnchorEventID: ref[1],
		Before:        0,
		After:         0,
	})
	if err != nil {
		t.Fatalf("get event window for %s: %v", ref[1], err)
	}
	var recovered strings.Builder
	for _, entry := range window.Entries {
		if entry.Event.Response == nil {
			continue
		}
		for _, choice := range entry.Event.Response.Choices {
			recovered.WriteString(choice.Message.Content)
		}
	}
	if !strings.Contains(recovered.String(), markerOne) {
		t.Fatalf("event window lost raw content for %s:\n%s", ref[1], recovered.String())
	}
}

// TestPGSession_when_history_requested_snapshot_replays_and_survives_restart
// 验证 /history 快照回放与重启持久：chat 运行结束后按 threadId 取快照
// 含完整对话；关闭服务并重建（模拟重启）后快照仍在。
func TestPGSession_when_history_requested_snapshot_replays_and_survives_restart(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	const (
		threadID = "thread-history"
		reply    = "history-replay-reply"
	)

	newStack := func(s session.Service) *Stack {
		st, err := NewStackWithOptions(sessionStackConf(nil), nil, s, NewVectorStore(nil),
			biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(acktest.NewScriptedModel("stub", acktest.Step{Text: reply})))
		if err != nil {
			t.Fatalf("build stack: %v", err)
		}
		return st
	}

	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	stack := newStack(svc)
	h := sessionIdentityHandler(stack.Handler())
	sessionRunChat(t, h, threadID, "run-hist", "hi")
	snapshot := sessionWaitHistoryPoll(t, h, threadID, reply)
	sessionHasEvent(t, sessionEventTypes(t, snapshot), "MESSAGES_SNAPSHOT")
	stack.Close()
	cleanupSvc()

	// 重启：重建池与服务后，快照仍可回放且对话完整。
	svc2, cleanupSvc2 := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc2()
	stack2 := newStack(svc2)
	defer stack2.Close()
	history2 := sessionWaitHistoryPoll(t, sessionIdentityHandler(stack2.Handler()), threadID, reply)
	sessionHasEvent(t, sessionEventTypes(t, history2), "MESSAGES_SNAPSHOT")
	if !strings.Contains(history2, "hi") {
		t.Fatalf("history snapshot lost user message after restart:\n%s", history2)
	}
}

// TestPGSession_when_history_requested_snapshot_carries_source_timestamps
// 验证快照源时间：/history 快照的 rawEvent.messages / rawEvent.toolCalls
// 按 messageId / toolCallId 索引事件起始时间（毫秒整数），复现视图据此
// 呈现每条消息与每次工具调用的起点。时间来自持久化的 AG-UI track 事件，
// 不依赖实时流。
func TestPGSession_when_history_requested_snapshot_carries_source_timestamps(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	const (
		threadID = "thread-history-src-ts"
		reply    = "source-ts-reply"
		toolCall = "call-ts-1"
	)

	scripted := acktest.NewScriptedModel("stub",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{ID: toolCall, Name: "echo", Args: `{"text":"hi"}`}}},
		acktest.Step{Text: reply},
	)
	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc()
	stack, err := NewStackWithOptions(sessionStackConf(nil), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(scripted))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	defer stack.Close()
	h := sessionIdentityHandler(stack.Handler())

	sessionHasEvent(t, sessionEventTypes(t, sessionRunChat(t, h, threadID, "run-src-ts", "hi")), "RUN_FINISHED")
	snapshot := sessionWaitHistoryPoll(t, h, threadID, reply)

	raw := sessionReadSnapshotRawEvent(t, snapshot)
	call, ok := raw.ToolCalls[toolCall]
	if !ok || call.Timestamp == nil || *call.Timestamp <= 0 {
		t.Fatalf("snapshot rawEvent.toolCalls[%s] timestamp missing: %+v", toolCall, raw.ToolCalls)
	}
	stamped := 0
	for _, meta := range raw.Messages {
		if meta.Timestamp != nil && *meta.Timestamp > 0 {
			stamped++
		}
	}
	if stamped == 0 {
		t.Fatalf("snapshot rawEvent.messages carry no timestamps: %+v", raw.Messages)
	}
}

// sessionSourceTimestamp 是快照 rawEvent 索引项中复现视图依赖的时间字段。
type sessionSourceTimestamp struct {
	Timestamp *int64 `json:"timestamp"`
}

// sessionSnapshotRawEvent 是快照 rawEvent 的字段子集：按消息 ID 与工具
// 调用 ID 索引的事件事实。
type sessionSnapshotRawEvent struct {
	Messages  map[string]sessionSourceTimestamp `json:"messages"`
	ToolCalls map[string]sessionSourceTimestamp `json:"toolCalls"`
}

// sessionReadSnapshotRawEvent 取 SSE 响应内首个 MESSAGES_SNAPSHOT 事件的
// rawEvent 索引。
func sessionReadSnapshotRawEvent(t *testing.T, body string) sessionSnapshotRawEvent {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var evt struct {
			Type     string                   `json:"type"`
			RawEvent *sessionSnapshotRawEvent `json:"rawEvent"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt); err != nil {
			t.Fatalf("parse sse event %q: %v", line, err)
		}
		if evt.Type != "MESSAGES_SNAPSHOT" {
			continue
		}
		if evt.RawEvent == nil {
			t.Fatalf("snapshot event carries no rawEvent source metadata:\n%s", body)
		}
		return *evt.RawEvent
	}
	t.Fatalf("history snapshot contains no MESSAGES_SNAPSHOT event:\n%s", body)
	return sessionSnapshotRawEvent{}
}

// TestPGSession_when_cancel_requested_blocked_run_terminates 验证 cancel
// 生效：阻塞中的运行收到 /agui/cancel 后及时终止并落终态事件，不挂死
// 到模型超时（框架对显式取消以 RUN_FINISHED 结算，异常路径为
// RUN_ERROR，二者都证明运行已终止）。
func TestPGSession_when_cancel_requested_blocked_run_terminates(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	const threadID = "thread-cancel"

	svc, cleanupSvc := sessionSvcUnderTest(t, dsn, 0)
	defer cleanupSvc()
	blocking := newBlockingModel(time.Minute)
	stack, err := NewStackWithOptions(sessionStackConf(nil), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo()), testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(blocking))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	defer stack.Close()
	h := sessionIdentityHandler(stack.Handler())

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body := `{"threadId":"` + threadID + `","runId":"run-1","messages":[{"id":"m-1","role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/agui/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec
	}()
	// 等模型真正开始阻塞（运行已注册可取消）再发取消请求，不靠固定
	// 延时与调度器竞速。
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked run never reached the model within 5s")
	}
	rec := sessionPost(t, h, "/agui/cancel", `{"threadId":"`+threadID+`","runId":"run-1","messages":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}

	select {
	case chatRec := <-done:
		if chatRec.Code != http.StatusOK {
			t.Fatalf("chat status = %d, want 200\n%s", chatRec.Code, chatRec.Body.String())
		}
		sessionHasAnyEvent(t, sessionEventTypes(t, chatRec.Body.String()), "RUN_FINISHED", "RUN_ERROR")
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled run did not terminate within 10s")
	}
}

// TestPGSession_when_identity_missing_tenant_rls_enforced 验证五表租户
// RLS 的两条边界：缺身份 fail-closed（租户感知 Client 拒绝执行语句），
// 与租户边界在库内强制（跨租户 grape_u 直查不可见、写入缺 GUC 被拒），
// 且正常路径 tenant_id 由列缺省取 GUC 落值。
func TestPGSession_when_identity_missing_tenant_rls_enforced(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()

	svc, cleanup := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup()
	if _, err := svc.CreateSession(ctx, sessionKey("sess-rls"), nil); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 缺身份：会话服务任何语句都拒绝，错误为 ErrMissingIdentity。
	if _, err := svc.GetSession(context.Background(), sessionKey("sess-rls")); !errors.Is(err, identity.ErrMissingIdentity) {
		t.Fatalf("get session without identity err = %v, want ErrMissingIdentity", err)
	}
	if err := svc.DeleteSession(context.Background(), sessionKey("sess-rls")); !errors.Is(err, identity.ErrMissingIdentity) {
		t.Fatalf("delete session without identity err = %v, want ErrMissingIdentity", err)
	}

	// 库内租户边界：绑定租户的 grape_u 可见本租户行且 tenant_id 已由
	// 列缺省取 GUC 落值。
	pool := sessionTenantConn(t, ctx, dsn)
	defer pool.Close(ctx)
	var tenant string
	if err := pool.QueryRow(ctx,
		"SELECT tenant_id FROM agent.agent_session_states WHERE session_id = $1", "sess-rls",
	).Scan(&tenant); err != nil {
		t.Fatalf("query tenant_id as bound tenant: %v", err)
	}
	if tenant != sessionTenant {
		t.Fatalf("tenant_id = %q, want %q (column default takes the GUC)", tenant, sessionTenant)
	}

	// 跨租户：绑定他租户的连接读不到该行（RLS USING 过滤）。
	other, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect grape_u: %v", err)
	}
	defer other.Close(ctx)
	if _, err := other.Exec(ctx,
		"SELECT set_config('app.tenant_id', 't-2', false)"); err != nil {
		t.Fatalf("bind other tenant: %v", err)
	}
	var n int
	if err := other.QueryRow(ctx,
		"SELECT count(*) FROM agent.agent_session_states WHERE session_id = $1", "sess-rls",
	).Scan(&n); err != nil {
		t.Fatalf("query as other tenant: %v", err)
	}
	if n != 0 {
		t.Fatal("rows of tenant t-1 must be invisible to tenant t-2 under RLS")
	}

	// 写入缺 GUC：tenant_id 列缺省对无 GUC 连接求值为 NULL，NOT NULL
	// 约束拒绝插入（fail-closed 的库内侧）。
	unbound, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect grape_u: %v", err)
	}
	defer unbound.Close(ctx)
	_, err = unbound.Exec(ctx,
		`INSERT INTO agent.agent_session_states (app_name, user_id, session_id)
		 VALUES ('grape-agent', 't-1:7', 'sess-no-guc')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("insert without tenant GUC err = %v, want a constraint violation", err)
	}
}
