-- ============================================================
-- agent_session.sql — Agent 会话存储（trpc-agent-go session/postgres）
--
-- 来源基线：trpc-agent-go v1.11.2 session/postgres 的运行期建表模板
-- （internal/session/sqldb 表名 + session/postgres/init.go 的表/索引
-- DDL；包内 schema.sql 缺 session_track_events 表，属上游文档滞后，
-- 以 init.go 为准）。框架表共六张，经 WithTablePrefix("agent_") +
-- WithSchema("agent") 定位为 agent.agent_*；表结构须与框架
-- verifySchema 的期望逐列一致，勿擅自加列/改型。
--
-- 升级义务：框架版本升级时，以新版本 session/postgres 的建表模板
-- diff 本文件并同步修正（表、索引名规则 idx_{schema}_{前缀表}_{后缀}
-- 由框架内部 builder 计算，改名即断）；历史库的升级 diff 另行出迁移
-- 脚本，本文件只描述全新部署的终态。
--
-- 执行面与隔离模型：
--   - 超级用户执行面（CREATE SCHEMA + 建表授权），进 DeployFiles
--     单事务清单。幂等边界与向量文件（agent_vector.sql）同口径：
--     CREATE SCHEMA IF NOT EXISTS 幂等沿用，与本域另一建表文件谁先
--     执行无关、不因顺序互斥；表/索引沿用框架基线的 IF NOT EXISTS
--     文本以便 diff 对照，重复执行不报错、但也不修正已存在的结构，
--     框架升级的结构变更须按头注义务出迁移脚本，本文件只描述全新
--     部署的终态。
--   - 不加入 sqlc.yaml 输入：这是框架自管表，grape 侧无仓储与命名
--     查询（应用经 session.Service 接口读写）。
--   - 租户隔离「RLS + 应用层」双保险（99_goevent.sql 的 ADD COLUMN
--     IF NOT EXISTS 幂等升级同款）：五张表加 tenant_id 列，缺省值取
--     GUC（框架 INSERT 不带该列，由列缺省在插入时从 app.tenant_id
--     取值；适配层自实现 Client 逐语句包事务并先 set_config 绑定，
--     缺身份 fail-closed）+ RLS 策略，存量行按 user_id 前缀回填
--     （userKey = tenant_id:user_id 编码，见 identity 包）。应用层
--     兜底不变：框架查询按 user_id 过滤，隔离正确性不押在数据库
--     策略上。agent_app_states 豁免：应用级 state，grape 不在此存
--     租户业务数据（仅框架内部机制），无 user_id 可回填，不加列、
--     不建策略，维持设施面例外。
--   - 授权放 grape_u（应用运行角色）与 grape_ops_u（ops 槽特供运维
--     角色，BYPASSRLS 豁免行级安全，供框架清理接管等无租户身份的
--     维护任务）；test_u 与其他角色不自动放行，需要时显式 GRANT
--     （与 role.sql「其他角色所建表不自动放行」口径一致）。
-- ============================================================

-- agent schema 是 agent 域设施的独立命名空间（向量检索表亦落此处）。
-- IF NOT EXISTS：schema 已存在即幂等沿用，本文件与 agent_vector.sql
-- 谁先执行无关；幂等边界仅及于此。
CREATE SCHEMA IF NOT EXISTS agent;

-- agent.agent_session_states — 会话元数据与状态
-- ack 的未决确认指针（pending map）持久化在 state JSONB 内。
-- tenant_id：租户隔离列，框架 INSERT 不带该列，由缺省值取
-- app.tenant_id GUC（RLS + 应用层双保险，见文件头）。
CREATE TABLE IF NOT EXISTS agent.agent_session_states (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    user_id    VARCHAR(255) NOT NULL,
    session_id VARCHAR(255) NOT NULL,
    state      JSONB DEFAULT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL,
    tenant_id  VARCHAR(16) NOT NULL DEFAULT current_setting('app.tenant_id', true)
);

-- 软删感知的唯一约束：同 app+user 只允许一个活跃同 ID 会话
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_agent_session_states_unique_active
ON agent.agent_session_states(app_name, user_id, session_id)
WHERE deleted_at IS NULL;

-- TTL 清理索引：仅覆盖设置了过期时间的行
CREATE INDEX IF NOT EXISTS idx_agent_agent_session_states_expires
ON agent.agent_session_states(expires_at)
WHERE expires_at IS NOT NULL;

-- agent.agent_session_events — 会话事件流（压缩投影前的原文留档）
CREATE TABLE IF NOT EXISTS agent.agent_session_events (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    user_id    VARCHAR(255) NOT NULL,
    session_id VARCHAR(255) NOT NULL,
    event      JSONB NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL,
    tenant_id  VARCHAR(16) NOT NULL DEFAULT current_setting('app.tenant_id', true)
);

CREATE INDEX IF NOT EXISTS idx_agent_agent_session_events_lookup
ON agent.agent_session_events(app_name, user_id, session_id, created_at);

CREATE INDEX IF NOT EXISTS idx_agent_agent_session_events_expires
ON agent.agent_session_events(expires_at)
WHERE expires_at IS NOT NULL;

-- agent.agent_session_track_events — AG-UI 协议事件（/history 快照流）
CREATE TABLE IF NOT EXISTS agent.agent_session_track_events (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    user_id    VARCHAR(255) NOT NULL,
    session_id VARCHAR(255) NOT NULL,
    track      VARCHAR(255) NOT NULL,
    event      JSONB NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL,
    tenant_id  VARCHAR(16) NOT NULL DEFAULT current_setting('app.tenant_id', true)
);

CREATE INDEX IF NOT EXISTS idx_agent_agent_session_track_events_lookup
ON agent.agent_session_track_events(app_name, user_id, session_id, track, created_at);

CREATE INDEX IF NOT EXISTS idx_agent_agent_session_track_events_expires
ON agent.agent_session_track_events(expires_at)
WHERE expires_at IS NOT NULL;

-- agent.agent_session_summaries — 会话摘要（支持分支摘要；当前未启用，
-- 表仍须预建：框架服务启动校验要求六表齐全）
CREATE TABLE IF NOT EXISTS agent.agent_session_summaries (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    user_id    VARCHAR(255) NOT NULL,
    session_id VARCHAR(255) NOT NULL,
    filter_key VARCHAR(255) NOT NULL DEFAULT '',
    summary    JSONB DEFAULT NULL,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL,
    tenant_id  VARCHAR(16) NOT NULL DEFAULT current_setting('app.tenant_id', true)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_agent_session_summaries_unique_active
ON agent.agent_session_summaries(app_name, user_id, session_id, filter_key)
WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_agent_agent_session_summaries_expires
ON agent.agent_session_summaries(expires_at)
WHERE expires_at IS NOT NULL;

-- agent.agent_app_states — 应用级 state（grape 不存租户业务数据，
-- 仅框架内部机制；CreateSession 路径会无条件读该表，表必须存在）
CREATE TABLE IF NOT EXISTS agent.agent_app_states (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    key        VARCHAR(255) NOT NULL,
    value      TEXT DEFAULT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_agent_app_states_unique_active
ON agent.agent_app_states(app_name, key)
WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_agent_agent_app_states_expires
ON agent.agent_app_states(expires_at)
WHERE expires_at IS NOT NULL;

-- agent.agent_user_states — 用户级 state
CREATE TABLE IF NOT EXISTS agent.agent_user_states (
    id         BIGSERIAL PRIMARY KEY,
    app_name   VARCHAR(255) NOT NULL,
    user_id    VARCHAR(255) NOT NULL,
    key        VARCHAR(255) NOT NULL,
    value      TEXT DEFAULT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP DEFAULT NULL,
    deleted_at TIMESTAMP DEFAULT NULL,
    tenant_id  VARCHAR(16) NOT NULL DEFAULT current_setting('app.tenant_id', true)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_agent_user_states_unique_active
ON agent.agent_user_states(app_name, user_id, key)
WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_agent_agent_user_states_expires
ON agent.agent_user_states(expires_at)
WHERE expires_at IS NOT NULL;

-- ============================================================
-- 租户隔离升级与 RLS（五表；agent_app_states 豁免，见文件头）
-- ============================================================
--
-- 存量升级（ADD COLUMN IF NOT EXISTS 幂等序列，全新部署为 no-op）：
-- 先加可空列（不带 NOT NULL，避免缺省表达式 current_setting 在部署
-- 连接无 GUC 时对存量行求值为 NULL 触发约束失败）→ 按 user_id 前缀
-- 回填（userKey = tenant_id:user_id 编码）→ 再补缺省与 NOT NULL。
-- 回填后仍存在 NULL 行（user_id 不含租户前缀的历史脏数据）时
-- SET NOT NULL 失败、部署中止，属 fail-closed：须人工修正脏行后重放。

ALTER TABLE agent.agent_session_states
    ADD COLUMN IF NOT EXISTS tenant_id VARCHAR(16);
UPDATE agent.agent_session_states
    SET tenant_id = split_part(user_id, ':', 1)
    WHERE tenant_id IS NULL;
ALTER TABLE agent.agent_session_states
    ALTER COLUMN tenant_id SET DEFAULT current_setting('app.tenant_id', true),
    ALTER COLUMN tenant_id SET NOT NULL;

ALTER TABLE agent.agent_session_events
    ADD COLUMN IF NOT EXISTS tenant_id VARCHAR(16);
UPDATE agent.agent_session_events
    SET tenant_id = split_part(user_id, ':', 1)
    WHERE tenant_id IS NULL;
ALTER TABLE agent.agent_session_events
    ALTER COLUMN tenant_id SET DEFAULT current_setting('app.tenant_id', true),
    ALTER COLUMN tenant_id SET NOT NULL;

ALTER TABLE agent.agent_session_track_events
    ADD COLUMN IF NOT EXISTS tenant_id VARCHAR(16);
UPDATE agent.agent_session_track_events
    SET tenant_id = split_part(user_id, ':', 1)
    WHERE tenant_id IS NULL;
ALTER TABLE agent.agent_session_track_events
    ALTER COLUMN tenant_id SET DEFAULT current_setting('app.tenant_id', true),
    ALTER COLUMN tenant_id SET NOT NULL;

ALTER TABLE agent.agent_session_summaries
    ADD COLUMN IF NOT EXISTS tenant_id VARCHAR(16);
UPDATE agent.agent_session_summaries
    SET tenant_id = split_part(user_id, ':', 1)
    WHERE tenant_id IS NULL;
ALTER TABLE agent.agent_session_summaries
    ALTER COLUMN tenant_id SET DEFAULT current_setting('app.tenant_id', true),
    ALTER COLUMN tenant_id SET NOT NULL;

ALTER TABLE agent.agent_user_states
    ADD COLUMN IF NOT EXISTS tenant_id VARCHAR(16);
UPDATE agent.agent_user_states
    SET tenant_id = split_part(user_id, ':', 1)
    WHERE tenant_id IS NULL;
ALTER TABLE agent.agent_user_states
    ALTER COLUMN tenant_id SET DEFAULT current_setting('app.tenant_id', true),
    ALTER COLUMN tenant_id SET NOT NULL;

-- 租户隔离策略：与 96_agent_grant.sql 同一条规则（ENABLE + FORCE，
-- 缺 app.tenant_id 时 current_setting(...,true) 为 NULL，比较恒为假，
-- 默认全拒）。策略不可重复创建，DO 块判存保证清单重放幂等。
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policies
                   WHERE schemaname = 'agent' AND tablename = 'agent_session_states'
                     AND policyname = 'agent_session_states_tenant_isolation') THEN
        CREATE POLICY agent_session_states_tenant_isolation
            ON agent.agent_session_states
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policies
                   WHERE schemaname = 'agent' AND tablename = 'agent_session_events'
                     AND policyname = 'agent_session_events_tenant_isolation') THEN
        CREATE POLICY agent_session_events_tenant_isolation
            ON agent.agent_session_events
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policies
                   WHERE schemaname = 'agent' AND tablename = 'agent_session_track_events'
                     AND policyname = 'agent_session_track_events_tenant_isolation') THEN
        CREATE POLICY agent_session_track_events_tenant_isolation
            ON agent.agent_session_track_events
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policies
                   WHERE schemaname = 'agent' AND tablename = 'agent_session_summaries'
                     AND policyname = 'agent_session_summaries_tenant_isolation') THEN
        CREATE POLICY agent_session_summaries_tenant_isolation
            ON agent.agent_session_summaries
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policies
                   WHERE schemaname = 'agent' AND tablename = 'agent_user_states'
                     AND policyname = 'agent_user_states_tenant_isolation') THEN
        CREATE POLICY agent_user_states_tenant_isolation
            ON agent.agent_user_states
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    END IF;
END
$$;

ALTER TABLE agent.agent_session_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_states FORCE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_events FORCE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_track_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_track_events FORCE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_summaries ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_session_summaries FORCE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_user_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_user_states FORCE ROW LEVEL SECURITY;

COMMENT ON COLUMN agent.agent_session_states.tenant_id IS
    '租户 ID：框架 INSERT 不带该列，由列缺省取 app.tenant_id GUC（适配层自实现 Client 逐语句绑定）；存量行按 user_id 前缀回填';
COMMENT ON COLUMN agent.agent_session_events.tenant_id IS
    '租户 ID：框架 INSERT 不带该列，由列缺省取 app.tenant_id GUC（适配层自实现 Client 逐语句绑定）；存量行按 user_id 前缀回填';
COMMENT ON COLUMN agent.agent_session_track_events.tenant_id IS
    '租户 ID：框架 INSERT 不带该列，由列缺省取 app.tenant_id GUC（适配层自实现 Client 逐语句绑定）；存量行按 user_id 前缀回填';
COMMENT ON COLUMN agent.agent_session_summaries.tenant_id IS
    '租户 ID：框架 INSERT 不带该列，由列缺省取 app.tenant_id GUC（适配层自实现 Client 逐语句绑定）；存量行按 user_id 前缀回填';
COMMENT ON COLUMN agent.agent_user_states.tenant_id IS
    '租户 ID：框架 INSERT 不带该列，由列缺省取 app.tenant_id GUC（适配层自实现 Client 逐语句绑定）；存量行按 user_id 前缀回填';

-- 运行授权：grape_u 对 agent schema 的使用与全套 DML/序列权限
-- （框架运行期含 TTL 清理删除路径，DELETE 必须放行）；grape_ops_u
-- 同形态放行（ops 槽维护面，框架清理接管等无租户身份任务，BYPASSRLS
-- 豁免五表策略）。
GRANT USAGE ON SCHEMA agent TO grape_u, grape_ops_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA agent TO grape_u, grape_ops_u;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA agent TO grape_u, grape_ops_u;
