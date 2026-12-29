package main

// 本套件与 internal/data/pg_sqlc 集成套件都在目标集群创建 grape_u /
// test_u / grape_ops_u 角色（集群级共享对象），二者不得并行运行（-p 1
// 或分次运行）。

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"grape/internal/data/pg_sqlc/deploy"
	"grape/internal/data/pg_sqlc/sqlc/seed"

	"github.com/jackc/pgx/v5"
)

// 存储边界集成测试：以真实 PostgreSQL 验证 dbdeploy 全量部署，使用独立
// 库名 grape_dbdeploy_test，互不干扰。设置 GRAPE_TEST_ADMIN_DSN 后运行，
// 未设置时跳过：
//
//	GRAPE_TEST_ADMIN_DSN=postgres://postgresql:root@127.0.0.1:5432/postgres go test ./cmd/dbdeploy -count=1 -v
//
// 本机 pg_hba 为 trust 认证，「grape_u 以部署口令可连接」属弱断言；口令
// 未被改写以 pg_authid.rolpassword 哈希前后等值断言兜底。

const itDatabase = "grape_dbdeploy_test"

const (
	itGrapeUPassword = "grape_it_secret_pwd"
	itTestUPassword  = "test_it_secret_pwd"
	itOpsUPassword   = "ops_it_secret_pwd"
)

func TestDeploy_fresh_database_deployment_succeeds(t *testing.T) {
	adminDSN := requireAdminDSN(t)
	resetTestDatabase(t, adminDSN)
	opts := itOptions(adminDSN)

	var logs []string
	if err := Deploy(context.Background(), opts, recordingLogf(&logs)); err != nil {
		t.Fatalf("deploy fresh database: %v", err)
	}

	// grape_u 可连接目标库
	conn := connectGrapeU(t, adminDSN)
	defer conn.Close(context.Background())

	// 裸 grape_u 连接不设 app.tenant_id：RLS 默认全拒
	var dictRows int
	if err := conn.QueryRow(context.Background(),
		"SELECT count(*) FROM public.sys_dict_data").Scan(&dictRows); err != nil {
		t.Fatalf("query dict data as grape_u: %v", err)
	}
	if dictRows != 0 {
		t.Fatalf("bare grape_u connection saw %d dict rows, want 0 (RLS must deny)", dictRows)
	}

	// 特供运维角色 grape_ops_u（BYPASSRLS）：不设租户 GUC 也能看到种子
	// 行——行级安全被豁免，但 GRANT 仍生效（ops 槽连接语义）。
	ops := connectOpsU(t, adminDSN)
	defer ops.Close(context.Background())
	var opsDictRows int
	if err := ops.QueryRow(context.Background(),
		"SELECT count(*) FROM public.sys_dict_data").Scan(&opsDictRows); err != nil {
		t.Fatalf("query dict data as grape_ops_u: %v", err)
	}
	if opsDictRows != 10 {
		t.Fatalf("grape_ops_u saw %d dict rows, want 10 (BYPASSRLS must exempt RLS)", opsDictRows)
	}
	var opsSuper bool
	if err := ops.QueryRow(context.Background(), "SELECT rolsuper FROM pg_roles WHERE rolname = 'grape_ops_u'").Scan(&opsSuper); err != nil {
		t.Fatalf("query grape_ops_u rolsuper: %v", err)
	}
	if opsSuper {
		t.Fatal("grape_ops_u must not be a superuser (BYPASSRLS only)")
	}

	// 管理员连接绕过 RLS，核对生产种子只含平台自举数据：演示租户、部门树、
	// basic 矩阵由 test_seed.sql 承载，生产部署不得出现；字典只播种根租户的
	// 模型类别/provider 枚举（120_sys_dict.sql）。
	admin := connectAdmin(t, adminDSN, itDatabase)
	defer admin.Close(context.Background())
	assertSeedCount(t, admin, "tenant rows", "SELECT count(*) FROM public.sys_tenant", 1)
	assertSeedCount(t, admin, "user rows", "SELECT count(*) FROM public.sys_user", 1)
	assertSeedCount(t, admin, "department rows", "SELECT count(*) FROM public.sys_dept", 0)
	assertSeedCount(t, admin, "basic rows", "SELECT count(*) FROM public.basic", 0)
	assertSeedCount(t, admin, "dict type rows", "SELECT count(*) FROM public.sys_dict_type", 2)
	assertSeedCount(t, admin, "dict data rows", "SELECT count(*) FROM public.sys_dict_data", 10)
	assertSeedCount(t, admin, "test demo tenants",
		"SELECT count(*) FROM public.sys_tenant WHERE id LIKE 't-test-%' OR id LIKE 't-demo-%' OR id LIKE 't-dev-%' OR id LIKE 't-stg-%'", 0)

	var tenantID, userName string
	if err := admin.QueryRow(context.Background(), "SELECT id FROM public.sys_tenant").Scan(&tenantID); err != nil {
		t.Fatalf("query production tenant id: %v", err)
	}
	if tenantID != "t-super-01" {
		t.Fatalf("production tenant id = %q, want t-super-01", tenantID)
	}
	if err := admin.QueryRow(context.Background(), "SELECT name FROM public.sys_user").Scan(&userName); err != nil {
		t.Fatalf("query production user name: %v", err)
	}
	if userName != "admin" {
		t.Fatalf("production user name = %q, want admin", userName)
	}

	assertNoPassword(t, logs, nil, opts.GrapeUPassword, opts.TestUPassword, opts.OpsUPassword)
}

// assertSeedCount 以管理员连接断言生产种子行数。
func assertSeedCount(t *testing.T, conn *pgx.Conn, label, query string, want int) {
	t.Helper()
	var got int
	if err := conn.QueryRow(context.Background(), query).Scan(&got); err != nil {
		t.Fatalf("query %s: %v", label, err)
	}
	if got != want {
		t.Fatalf("%s = %d, want %d", label, got, want)
	}
}

func TestDeploy_grape_u_password_with_quotes_deploys(t *testing.T) {
	adminDSN := requireAdminDSN(t)
	resetTestDatabase(t, adminDSN)
	opts := itOptions(adminDSN)
	opts.GrapeUPassword = "grape_it'quoted_pwd"

	var logs []string
	if err := Deploy(context.Background(), opts, recordingLogf(&logs)); err != nil {
		t.Fatalf("deploy with quoted password: %v", err)
	}
	assertNoPassword(t, logs, nil, opts.GrapeUPassword, opts.TestUPassword, opts.OpsUPassword)
}

// TestDeploy_repeated_role_and_seed_apply_on_deployed_database 验证幂等
// 边界中的可重放部分：角色段重放成功且不改写已有口令（pg_authid.rolpassword
// 哈希前后等值；trust 认证下这是「口令未被改写」唯一可验手段），
// 种子重放成功且不覆盖已有行。
func TestDeploy_repeated_role_and_seed_apply_on_deployed_database(t *testing.T) {
	adminDSN := requireAdminDSN(t)
	resetTestDatabase(t, adminDSN)
	if err := Deploy(context.Background(), itOptions(adminDSN), discardLogf); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	ctx := context.Background()
	conn := connectAdmin(t, adminDSN, itDatabase)
	defer conn.Close(ctx)

	// 重放前基线：生产种子只含平台树根租户
	var before int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM public.sys_tenant").Scan(&before); err != nil {
		t.Fatalf("count tenants before replay: %v", err)
	}
	hashesBefore := rolePasswordHashes(ctx, t, conn)

	// 角色段重放成功（DO 块判存，不改写已有口令）
	if err := applyFile(ctx, t, conn, "role.sql"); err != nil {
		t.Fatalf("replay role.sql: %v", err)
	}
	var roles int
	if err := conn.QueryRow(ctx,
		"SELECT count(*) FROM pg_roles WHERE rolname IN ('grape_u', 'test_u', 'grape_ops_u')").Scan(&roles); err != nil {
		t.Fatalf("count roles: %v", err)
	}
	if roles != 3 {
		t.Fatalf("roles after replay = %d, want 3", roles)
	}
	hashesAfter := rolePasswordHashes(ctx, t, conn)
	for _, role := range []string{"grape_u", "test_u", "grape_ops_u"} {
		if hashesBefore[role] == "" {
			t.Fatalf("role %s has no rolpassword entry before replay", role)
		}
		if hashesBefore[role] != hashesAfter[role] {
			t.Fatalf("rolpassword hash of %s changed after replay, want unchanged", role)
		}
	}

	// 种子重放成功且不覆盖已有行（ON CONFLICT DO NOTHING）
	for _, name := range seed.Files {
		if err := applyFile(ctx, t, conn, name); err != nil {
			t.Fatalf("replay %s: %v", name, err)
		}
	}
	var after int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM public.sys_tenant").Scan(&after); err != nil {
		t.Fatalf("count tenants after replay: %v", err)
	}
	if after != before {
		t.Fatalf("tenant rows after seed replay = %d, want unchanged %d", after, before)
	}
}

func TestDeploy_full_manifest_rerun_fails_on_deployed_database(t *testing.T) {
	adminDSN := requireAdminDSN(t)
	resetTestDatabase(t, adminDSN)
	if err := Deploy(context.Background(), itOptions(adminDSN), discardLogf); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// 结构 DDL 为裸创建：全清单重复执行报错（幂等边界声明），
	// 全量重建须先 DROP DATABASE
	var logs []string
	err := Deploy(context.Background(), itOptions(adminDSN), recordingLogf(&logs))
	if err == nil {
		t.Fatal("full manifest rerun on deployed database must fail")
	}
	assertNoPassword(t, logs, err, itGrapeUPassword, itTestUPassword, itOpsUPassword)
}

func itOptions(adminDSN string) *Options {
	return &Options{
		AdminDSN:       adminDSN,
		Database:       itDatabase,
		GrapeUPassword: itGrapeUPassword,
		TestUPassword:  itTestUPassword,
		OpsUPassword:   itOpsUPassword,
	}
}

func requireAdminDSN(t *testing.T) string {
	t.Helper()
	adminDSN := os.Getenv("GRAPE_TEST_ADMIN_DSN")
	if adminDSN == "" {
		t.Skip("GRAPE_TEST_ADMIN_DSN not set, skipping dbdeploy integration tests")
	}
	return adminDSN
}

// resetTestDatabase 重建集成测试专属库，不触碰其他数据库。
func resetTestDatabase(t *testing.T, adminDSN string) {
	t.Helper()
	ctx := context.Background()
	admin := connectAdmin(t, adminDSN, "postgres")
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+itDatabase+" WITH (FORCE)"); err != nil {
		t.Fatalf("drop test database: %v", err)
	}
}

func connectAdmin(t *testing.T, adminDSN, database string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	cfg.Database = database
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect %s: %v", database, err)
	}
	return conn
}

// rolePasswordHashes 读取角色的 pg_authid.rolpassword 哈希（部署管理员
// 为超级用户，可查该目录）。
func rolePasswordHashes(ctx context.Context, t *testing.T, conn *pgx.Conn) map[string]string {
	t.Helper()
	rows, err := conn.Query(ctx,
		"SELECT rolname, rolpassword FROM pg_authid WHERE rolname IN ('grape_u', 'test_u', 'grape_ops_u')")
	if err != nil {
		t.Fatalf("query pg_authid: %v", err)
	}
	defer rows.Close()
	hashes := map[string]string{}
	for rows.Next() {
		var name, hash string
		if err := rows.Scan(&name, &hash); err != nil {
			t.Fatalf("scan pg_authid row: %v", err)
		}
		hashes[name] = hash
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate pg_authid rows: %v", err)
	}
	return hashes
}

// connectGrapeU 以部署后的运行角色连接目标库（模拟应用 DSN）。
func connectGrapeU(t *testing.T, adminDSN string) *pgx.Conn {
	t.Helper()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	u.User = url.UserPassword("grape_u", itGrapeUPassword)
	u.Path = "/" + itDatabase
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		t.Fatalf("parse grape_u dsn: %v", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as grape_u: %v", err)
	}
	return conn
}

// connectOpsU 以部署后的特供运维角色连接目标库（模拟 ops 槽 DSN）。
func connectOpsU(t *testing.T, adminDSN string) *pgx.Conn {
	t.Helper()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	u.User = url.UserPassword("grape_ops_u", itOpsUPassword)
	u.Path = "/" + itDatabase
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		t.Fatalf("parse grape_ops_u dsn: %v", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as grape_ops_u: %v", err)
	}
	return conn
}

// applyFile 对已部署库重放清单中的单个文件（替换口令占位符）。
func applyFile(ctx context.Context, t *testing.T, conn *pgx.Conn, name string) error {
	t.Helper()
	dir, err := deploy.DeployDir()
	if err != nil {
		t.Fatalf("locate deploy dir: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	sql := deploy.ResolveDeployPasswords(string(content), itGrapeUPassword, itTestUPassword, itOpsUPassword)
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("exec %s: %w", name, err)
	}
	return nil
}

func recordingLogf(buf *[]string) func(format string, args ...any) {
	return func(format string, args ...any) {
		*buf = append(*buf, fmt.Sprintf(format, args...))
	}
}

func discardLogf(format string, args ...any) {}

// assertNoPassword 断言口令不出现在任何日志行或错误文本中。
func assertNoPassword(t *testing.T, logs []string, err error, passwords ...string) {
	t.Helper()
	for _, password := range passwords {
		for _, line := range logs {
			if strings.Contains(line, password) {
				t.Fatalf("log line leaks password: %q", line)
			}
		}
		if err != nil && strings.Contains(err.Error(), password) {
			t.Fatalf("error text leaks password: %q", err.Error())
		}
	}
}
