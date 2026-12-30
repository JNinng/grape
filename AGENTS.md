# Grape

Go 后端（Kratos v3 + Wire + sqlc/pgx + buf），多租户 RBAC 数据权限体系，
内嵌 React 前端与 Agent 运行时适配。文档、注释与提交信息用中文；代码内
硬编码字符串（错误信息、日志文本、测试名与断言文案等）用英文。

## 仓库结构

- `cmd/server` — 唯一服务入口（Wire 装配），子命令 `version` /
  `configinit` / `secretctl` 随同一二进制分发，实现收在 `internal/cmd/`
  各子目录；`cmd/dbdeploy` 是独立的数据库部署工具
- `api/` — proto 契约与生成代码；`internal/` — 业务实现（`service` / `task`
  入口 → `biz` → `data`，`agent` 为框架适配层）
- `internal/data/pg_sqlc/` — 存储侧：`sqlc/` 为单一事实源，`gen/` 为生成产物，
  其余为仓储实现
- `web/` — Vite + React 前端，构建产物 `web/dist` 经 `go:embed` 收进二进制
- 根目录 `*.md` 为权威文档，入口见下方「改前必读」

## 常用命令

- `make api` / `make config` — 从 proto 生成 `api/` 契约代码与根目录
  `openapi.yaml`、生成 `internal/conf/conf.pb.go`
- `make sqlc` — 生成存储代码；改了 sqlc 输入（`schema/`、`rls/operate/expose`、
  `96_agent_grant.sql`、`96_agent_dialogue.sql`、`96_agent_taskrun.sql`、
  `98_*` 函数声明文件、`queries/`）后必须执行并连同产物提交
- `make generate`（含 wire + tidy）— 改依赖注入后必须重跑以刷新
  `cmd/server/wire_gen.go`
- `make all` — 上述全部
- `make build` — 构建二进制到 `bin/`
- `make dbdeploy ARGS="--database <库名>"` — 按 [deploy_db.md](deploy_db.md)
  清单一键部署 PostgreSQL；`make config-init ARGS=...` 生成初始配置
- `make web` — 构建前端到 `web/dist`（交付前必须执行）
- `go vet ./...` 与 `go test ./...` — 交付前检查；集成测试由
  `GRAPE_TEST_ADMIN_DSN` / `GRAPE_TEST_DSN` 门控，未设置时自动跳过
- `cd web && npm test` / `npm run lint` — 前端 Vitest / ESLint
  （`npm run build` = `tsc --noEmit` + `vite build`）
- 运行（仓库根）：`go run ./cmd/server -conf configs`，DSN 走
  `KRATOS_DATABASE_SOURCE` 环境变量（env source 仅识别 `KRATOS_` 前缀，未
  设置时回落配置占位内的默认 DSN）

## 前端

- `go:embed` 在编译期收录 `web/dist`，构建顺序固定：先 `make web` 再
  `go build`。只改 Go 不必重跑 npm；只改前端必须重新编译二进制。
- `web/dist/index.html` 是唯一入库的占位页，npm 构建会覆盖它；提交前用
  `git checkout -- web/dist/index.html` 恢复，其余构建产物不入库。
- 开发期 `npm run dev` 由 Vite 把 `/v1`、`/agui` 代理到 `127.0.0.1:8000`。
- 前端约束（protojson 序列化口径、不可信文本不走 `innerHTML`、旧内核 CSS
  限制）见 [web/README.md](web/README.md)。

## 测试

测试与被测代码同目录（`*_test.go` / `*.test.ts`），按层隔离：`service` 用假
仓储隔离传输适配，`biz` mock 仓储接口只验证用例，`data` 以真实 PostgreSQL
集成测试验证存储边界。测试库机制、环境变量与运行命令见 [test.md](test.md)；
覆盖主题见各层 README 的「测试」一节。

## 生成物禁止手改

`api/**/*.pb.go`、`internal/conf/conf.pb.go`、
`internal/data/pg_sqlc/gen/`、`cmd/server/wire_gen.go`、`openapi.yaml` 一律
经 make 目标再生成。`internal/data/pg_sqlc/sqlc/`（schema +
`rls/operate/expose` + `96_agent_grant.sql`、`96_agent_dialogue.sql`、
`96_agent_taskrun.sql` + `98_*` 函数声明文件 + `queries/`）是单一事实源，
动态查询能力由列注释 DSL
（`@dynamic` / `@scope` 等）声明。

## 分层

service/task → biz → data 单向依赖；跨界对象 DTO/Query/DO/PO 各归其主，同一
DO 贯穿全程禁止中途换形。各层允许的 import 方向与新增资源速查见
[internal/README.md](internal/README.md)。

## 关键约束

- 应用以非超级用户 `grape_u` 连接（超级用户绕过 RLS）；业务事务每事务
  `set_config('app.tenant_id', ..., true)`，漏设默认全拒。身份成立前的令牌
  事务与介质维护是文档化例外，完整清单见 [permission.md](permission.md) 与
  [internal/data/README.md](internal/data/README.md#事务门面)。
- 有权限的领域方法默认按权限处理（Scope/RLS 强制生效），无需额外标注；只有
  身份已成立但接口有意绕过租户/数据范围约束时才在方法名带 `super`。身份
  成立前的凭据/令牌查询、设施维护面、已授权事务内的内部回读属文档化例外，
  不使用 `super`（见 [permission.md](permission.md)）。
- Agent 审计写入面与关联键语义以 [replay.md](replay.md) 为准，适配层只留
  装配事实（见 [internal/agent/README.md](internal/agent/README.md)）。
- 全库无时区 `timestamp` 列承载 UTC 墙钟，pgx 绑定时丢弃时区：写入值与
  时间过滤值一律传 UTC 定位的时刻（`.UTC()` / RFC3339 `Z` 形态），带偏移
  的值会整体平移一个时区。会话时区由 role.sql 角色级默认与
  `deploy.ForceSessionUTC` 强制，进程时区由空导入 `pkg/utc` 固定；用户
  时区只在出口处理（展示、本地日界换算）。口径见
  [internal/data/README.md](internal/data/README.md#时间口径)。

## 改前必读（按变更选读）

- [internal/README.md](internal/README.md) — 分层规则、import 白名单、手写
  端点归属、能力目录接入规范、新增资源速查、测试约定
- [permission.md](permission.md) — 权限约束落点（租户边界/行级数据范围/
  功能权限码）、super 双语义、读写形态与错误语义
- [internal/data/pg_sqlc/sqlc/README.md](internal/data/pg_sqlc/sqlc/README.md)
  — SQL 对象索引与 schema 注释 DSL（函数签名/属性/三态返回值/受控写口径）
- [deploy_db.md](deploy_db.md) — 数据库部署执行顺序与幂等边界

## 按需选读

- 运维、部署与升级改动 → [operations.md](operations.md)（SSE/超时、粘性、
  优雅停机、保留期、框架升级检查单）
- Agent 审计、复现与证据面 → [replay.md](replay.md)
- 前端改动 → [web/README.md](web/README.md)（构建、令牌策略、管理页）
- 指标与设施诊断 → [internal/data/pg_sqlc/diagnostics.md](internal/data/pg_sqlc/diagnostics.md)

## 变更收尾同步文档

- 增删文件同步所在子目录 README 的「关键文件导览」表；改 SQL 对象或命名
  查询同步 [sqlc/README.md](internal/data/pg_sqlc/sqlc/README.md) 索引表；
  上层文档仅当变更触及其内容时更新，不逐级联动；与代码同批提交。
