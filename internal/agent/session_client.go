package agent

// 自实现框架 PostgreSQL Client：agent schema 五张表纳入租户 RLS 后，
// 框架 session/postgres 的语句必须携带 app.tenant_id 会话变量才能读写
// （缺省全拒）。框架 SQL 固定、不改框架无 fork，租户绑定只能落在
// Client 层——经 storage.SetClientBuilder（进程级全局注册点）替换默认
// Client，实现三条纪律：
//
//  1. ctx 身份绑 GUC：租户取自认证 ctx（biz.IdentityFromContext，与
//     AG-UI / ack / 端点共用同一取用点），事务入口 set_config 局部绑定；
//  2. 逐语句包事务：框架的 ExecContext / Query 是池上裸语句，RLS 会话
//     变量须事务内声明，故每条语句包进「set_config + 语句」单事务
//     （事务级 GUC 只能在事务开启时刻绑定，见 internal/data/README.md
//     「事务门面」）；
//  3. 缺身份 fail-closed：ctx 无认证身份即拒绝语句，禁止回落框架默认
//     用户 "user"——那会把跨租户会话混进同一命名空间。
//
// agent_app_states 是 RLS 豁免表（设施面例外），但其语句同经本 Client，
// 身份要求一视同仁：grape 的全部 session.Service 调用路径（AG-UI 运行、
// ack 确认与恢复续跑、手写端点）都在带身份的 ctx 上发起。框架内置
// 清理任务用 context.Background()，在身份校验处失败——框架清理不启用，
// 由 grape 定期任务经 ops 槽（BYPASSRLS）接管，见 pg_sqlc 的
// agentSessionMaintenance 与 operations.md「保留期与归档统一口径」。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"grape/internal/agent/identity"
	"grape/internal/biz"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql 的 pgx 驱动（与框架默认 Client 同源）
	"trpc.group/trpc-go/trpc-agent-go/storage/postgres"
)

// tenantGUCName 是租户 RLS 会话变量名：与业务池 IdentityTx 绑定同一
// GUC，策略侧 current_setting('app.tenant_id', true) 按它取值。
const tenantGUCName = "app.tenant_id"

// registerTenantScopedClientBuilder 把租户感知 Client 注册为框架
// storage/postgres 的全局构建器。重复注册安全（直接覆盖，进程内只有
// session/postgres 一个消费方）；连接建立与默认 Client 同形——pgx
// 驱动 + Ping 验证，仅包一层租户绑定。
func registerTenantScopedClientBuilder() {
	postgres.SetClientBuilder(func(ctx context.Context, opts ...postgres.ClientBuilderOpt) (postgres.Client, error) {
		o := &postgres.ClientBuilderOpts{}
		for _, opt := range opts {
			opt(o)
		}
		if o.ConnString == "" {
			return nil, errors.New("agent: postgres connection string is empty")
		}
		db, err := sql.Open("pgx", o.ConnString)
		if err != nil {
			return nil, fmt.Errorf("agent: open connection: %w", err)
		}
		if err := db.PingContext(ctx); err != nil {
			db.Close()
			return nil, fmt.Errorf("agent: ping database: %w", err)
		}
		return &tenantScopedClient{db: db}, nil
	})
}

// tenantScopedClient 实现 storage.postgres.Client：所有语句路径先经
// bindTenantTx 开事务并绑定租户 GUC，语句在事务内执行后提交。
type tenantScopedClient struct {
	db *sql.DB
}

// bindTenantTx 开启事务并在事务内声明租户 GUC（local=true：随事务结束
// 失效，连接归还连接池时不残留）。身份缺失返回 ErrMissingIdentity，
// 语句不执行（fail-closed）。
func (c *tenantScopedClient) bindTenantTx(ctx context.Context) (*sql.Tx, error) {
	id, ok := biz.IdentityFromContext(ctx)
	if !ok {
		return nil, identity.ErrMissingIdentity
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("agent: begin transaction: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"SELECT set_config($1, $2, true)", tenantGUCName, id.TenantID); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("agent: bind %s: %w", tenantGUCName, err)
	}
	return tx, nil
}

// ExecContext 执行单条无结果语句：包进「绑租户 + 语句」单事务。
func (c *tenantScopedClient) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx, err := c.bindTenantTx(ctx)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("agent: exec: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("agent: commit: %w", err)
	}
	return res, nil
}

// Query 执行查询并在事务内把行交给 handler（rows 生命周期随事务：
// handler 必须在回调内完成扫描，返回后事务提交、行随之关闭）。
func (c *tenantScopedClient) Query(ctx context.Context, handler postgres.HandlerFunc, query string, args ...any) error {
	tx, err := c.bindTenantTx(ctx)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("agent: query: %w", err)
	}
	qerr := func() error {
		defer rows.Close()
		if err := handler(rows); err != nil {
			return err
		}
		return rows.Err()
	}()
	if qerr != nil {
		_ = tx.Rollback()
		return qerr
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("agent: commit: %w", err)
	}
	return nil
}

// Transaction 执行框架传入的事务函数：事务先绑租户 GUC，函数体直接
// 拿到 *sql.Tx（与默认 Client 契约一致）；提交/回滚与 panic 保护同
// 框架默认实现。
func (c *tenantScopedClient) Transaction(ctx context.Context, fn postgres.TxFunc) error {
	tx, err := c.bindTenantTx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("agent: commit transaction: %w", err)
	}
	return nil
}

// Close 关闭底层连接池。
func (c *tenantScopedClient) Close() error { return c.db.Close() }
