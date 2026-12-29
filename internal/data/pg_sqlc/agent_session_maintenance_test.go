package pg_sqlc

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"grape/internal/conf"
	"grape/internal/data/pg_sqlc/deploy"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/durationpb"
)

// 框架会话存储清理接管面集成测试：经 ops 槽（grape_ops_u，BYPASSRLS）
// 软删过期行，语义与框架内置清理一致。运行环境见 session_test.go 的
// 说明（GRAPE_TEST_ADMIN_DSN / GRAPE_TEST_DSN，未设置时跳过）。

// setupOpsPool 建立指向当前克隆库的 ops 槽连接池：DSN 用户段改写为
// grape_ops_u（口令与 role.sql 占位替换值一致）。
func setupOpsPool(t *testing.T, dbName string) *OpsData {
	t.Helper()
	u, err := url.Parse(os.Getenv("GRAPE_TEST_DSN"))
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	u.User = url.UserPassword("grape_ops_u", deploy.TestOpsUPassword)
	u.Path = "/" + dbName
	pool, err := pgxpool.New(context.Background(), u.String())
	if err != nil {
		t.Fatalf("connect grape_ops_u: %v", err)
	}
	t.Cleanup(pool.Close)
	return &OpsData{Data: &Data{db: pool}}
}

// insertAgentSessionRow 由 ops 池直插一行会话状态（BYPASSRLS，租户值
// 显式给出——接管面不做租户过滤，跨租户行同轮清理）。
func insertAgentSessionRow(t *testing.T, ctx context.Context, ops *OpsData,
	sessionID, tenant string, expiresAt *time.Time) {
	t.Helper()
	if _, err := ops.db.Exec(ctx, `INSERT INTO agent.agent_session_states
		(app_name, user_id, session_id, tenant_id, expires_at)
		VALUES ('grape-agent', $1, $2, $3, $4)`,
		tenant+":7", sessionID, tenant, expiresAt); err != nil {
		t.Fatalf("insert agent session row %s: %v", sessionID, err)
	}
}

// insertAgentEventRows 由 ops 池直插同一会话的两条事件行，updated_at
// 显式给值（会话粒度判定按 max(updated_at)）。
func insertAgentEventRows(t *testing.T, ctx context.Context, ops *OpsData,
	sessionID, tenant string, updatedAt time.Time) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if _, err := ops.db.Exec(ctx, `INSERT INTO agent.agent_session_events
			(app_name, user_id, session_id, event, tenant_id, created_at, updated_at)
			VALUES ('grape-agent', $1, $2, '{"v":1}'::jsonb, $3, $4, $4)`,
			tenant+":7", sessionID, tenant, updatedAt); err != nil {
			t.Fatalf("insert agent event row %s#%d: %v", sessionID, i, err)
		}
	}
}

// countAgentRows 统计某表（软删判定可过滤 deleted_at）的行数。
func countAgentRows(t *testing.T, ctx context.Context, ops *OpsData,
	table, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := ops.db.QueryRow(ctx,
		"SELECT count(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestAgentSessionMaintenanceCleanup 验证清理路径：过期行软删（跨租户
// 亦然）、未过期行保留、事件表按会话粒度整会话软删；全零 TTL 时整轮
// 跳过；再跑一轮幂等。
func TestAgentSessionMaintenanceCleanup(t *testing.T) {
	t.Parallel()
	setupTestDB(t)
	ctx := context.Background()
	ops := setupOpsPool(t, deploy.DatabaseNameFor(t.Name()))

	now := time.Now().UTC()
	// 按行 expires_at 判定的表取 states 代表：fresh 未过期、stale 已过期
	// （跨租户各一条）。
	stale := now.Add(-time.Hour)
	cross := now.Add(-2 * time.Hour)
	fresh := now.Add(time.Hour)
	insertAgentSessionRow(t, ctx, ops, "maint-keep-fresh", "t-super-01", &fresh)
	insertAgentSessionRow(t, ctx, ops, "maint-del-stale", "t-super-01", &stale)
	insertAgentSessionRow(t, ctx, ops, "maint-del-cross", "t-test-02", &cross)
	// 事件表按会话粒度：old 会话末次更新早于 TTL 窗口（整会话软删），
	// fresh 会话保留。
	insertAgentEventRows(t, ctx, ops, "maint-events-old", "t-super-01", now.Add(-2*time.Hour))
	insertAgentEventRows(t, ctx, ops, "maint-events-fresh", "t-super-01", now.Add(-time.Minute))

	maintainer := NewAgentSessionMaintenance(&conf.Agent{AppName: "grape-agent",
		SessionStorage: &conf.Agent_SessionStorage{
			SessionTtl: durationpb.New(time.Hour),
		}}, ops)
	if got := maintainer.Facility(); got != "agent_session" {
		t.Fatalf("facility = %q, want agent_session", got)
	}

	report, err := maintainer.Maintain(ctx)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if len(report.Actions) == 0 {
		t.Fatal("maintain returned no actions")
	}

	if got := countAgentRows(t, ctx, ops, "agent.agent_session_states",
		"deleted_at IS NULL AND session_id = $1", "maint-keep-fresh"); got != 1 {
		t.Fatalf("fresh session rows kept = %d, want 1", got)
	}
	if got := countAgentRows(t, ctx, ops, "agent.agent_session_states",
		"deleted_at IS NULL AND session_id = ANY($1)",
		[]string{"maint-del-stale", "maint-del-cross"}); got != 0 {
		t.Fatalf("expired session rows (across tenants) kept = %d, want 0", got)
	}
	if got := countAgentRows(t, ctx, ops, "agent.agent_session_events",
		"deleted_at IS NULL AND session_id = $1", "maint-events-old"); got != 0 {
		t.Fatalf("expired session events kept = %d, want 0 (whole-session soft delete)", got)
	}
	if got := countAgentRows(t, ctx, ops, "agent.agent_session_events",
		"deleted_at IS NULL AND session_id = $1", "maint-events-fresh"); got != 2 {
		t.Fatalf("fresh session events kept = %d, want 2", got)
	}

	// 再跑一轮：已无可删行，幂等（Rows 归零，不报错）。
	report, err = maintainer.Maintain(ctx)
	if err != nil {
		t.Fatalf("second maintain: %v", err)
	}
	for _, a := range report.Actions {
		if a.Rows != 0 {
			t.Fatalf("second maintain action %+v rows = %d, want 0", a, a.Rows)
		}
	}

	// 全零 TTL：整轮跳过留痕，不触库。
	idle := NewAgentSessionMaintenance(&conf.Agent{AppName: "grape-agent",
		SessionStorage: &conf.Agent_SessionStorage{}}, ops)
	report, err = idle.Maintain(ctx)
	if err != nil {
		t.Fatalf("idle maintain: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Performed {
		t.Fatalf("idle maintain actions = %+v, want a single skipped action", report.Actions)
	}
}
