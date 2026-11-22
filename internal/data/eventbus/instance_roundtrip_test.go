package eventbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jninng/go_event/pgxc"

	"grape/internal/biz"
	"grape/internal/conf"
)

// 进程启动事件往返集成测试（真实 PostgreSQL，未设 GRAPE_TEST_ADMIN_DSN 时
// 跳过）：直接发布 → 广播/认领两路订阅的完整往返，验证 Bus 上
// PublishInstanceStarted / SubscribeInstanceStarted* 的可用性与两种消费
// 模式的投递差异。独立临时库自建事件 schema（pgxc.Migrate，不经部署清单
// ——本测试只验证事件设施自身，不依赖业务表）。

// testAdminPool 建立管理员连接（建库/删库用）。
func testAdminPool(ctx context.Context, t *testing.T, adminDSN string) *pgxpool.Pool {
	t.Helper()
	adminPool, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(adminPool.Close)
	return adminPool
}

// testTempDatabase 创建独立临时库并在测试结束删除（PG 13+ FORCE 删库），
// 返回指向该库的连接池配置（库段已改写，其余沿用管理员 DSN）。
func testTempDatabase(ctx context.Context, t *testing.T, adminDSN string, adminPool *pgxpool.Pool) *pgxpool.Config {
	t.Helper()
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate db suffix: %v", err)
	}
	dbName := "grape_t_eventbus_" + hex.EncodeToString(raw[:])
	if _, err := adminPool.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", dbName)); err != nil {
		t.Fatalf("create temp database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := adminPool.Exec(ctx, fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", dbName)); err != nil {
			t.Logf("drop temp database %s: %v", dbName, err)
		}
	})
	cfg, err := pgxpool.ParseConfig(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	cfg.ConnConfig.Database = dbName
	return cfg
}

// TestBus_instance_started_roundtrip 验证进程启动事件的发布投递往返：一次
// 发布，广播与认领两路订阅各收到同一条消息（信封事实与载荷身份折叠进
// 领域消息）。
func TestBus_instance_started_roundtrip(t *testing.T) {
	adminDSN := os.Getenv("GRAPE_TEST_ADMIN_DSN")
	if adminDSN == "" {
		t.Skip("GRAPE_TEST_ADMIN_DSN not set; skipping eventbus roundtrip integration test")
	}
	ctx := context.Background()

	adminPool := testAdminPool(ctx, t, adminDSN)
	cfg := testTempDatabase(ctx, t, adminDSN, adminPool)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect temp database: %v", err)
	}
	t.Cleanup(pool.Close)

	// 自建事件 schema（缺省迁移模式幂等应用计划全量），Bus 启动自检
	//（Verify）据此通过
	if err := pgxc.Migrate(ctx, pool, pgxc.WithSchema("grape_event")); err != nil {
		t.Fatalf("migrate event schema: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	bus, cleanup, err := NewBus(pool, &conf.Event{Schema: "grape_event"}, logger)
	if err != nil {
		t.Fatalf("new bus: %v", err)
	}
	t.Cleanup(cleanup)

	broadcastGot := make(chan biz.InstanceStarted, 1)
	claimGot := make(chan biz.InstanceStarted, 1)
	broadcast := instanceRecordHandler{fn: func(started biz.InstanceStarted) error {
		broadcastGot <- started
		return nil
	}}
	claim := instanceRecordHandler{fn: func(started biz.InstanceStarted) error {
		claimGot <- started
		return nil
	}}
	if err := bus.SubscribeInstanceStartedBroadcast(broadcast); err != nil {
		t.Fatalf("subscribe broadcast: %v", err)
	}
	if err := bus.SubscribeInstanceStartedClaim(claim); err != nil {
		t.Fatalf("subscribe claim: %v", err)
	}
	if err := bus.Start(ctx); err != nil {
		t.Fatalf("start bus: %v", err)
	}
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(func() { _ = bus.Stop(stopCtx); cancelStop() })

	const (
		wantInstanceID = "10.0.0.5-12345"
		wantAppID      = "node-1"
	)
	startedAt := time.Now().UTC().Truncate(time.Second)
	if err := bus.PublishInstanceStarted(ctx, wantInstanceID, wantAppID, startedAt); err != nil {
		t.Fatalf("publish instance started: %v", err)
	}

	for name, ch := range map[string]chan biz.InstanceStarted{"broadcast": broadcastGot, "claim": claimGot} {
		select {
		case started := <-ch:
			if started.InstanceID != wantInstanceID || started.AppID != wantAppID || !started.StartedAt.Equal(startedAt) {
				t.Fatalf("%s payload = %+v, want identity and started-at folded in", name, started)
			}
			if started.EventID == "" || started.OccurredAt.Before(startedAt) {
				t.Fatalf("%s facts = %+v, want envelope id and occurred-at folded in", name, started)
			}
			t.Logf("%s delivered: id=%s instance=%s app=%s", name, started.EventID, started.InstanceID, started.AppID)
		case <-time.After(15 * time.Second):
			t.Fatalf("%s delivery timed out", name)
		}
	}
}
