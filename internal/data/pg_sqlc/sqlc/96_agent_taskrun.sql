-- ============================================================
-- 96_agent_taskrun.sql — 子 agent 任务运行存储（taskrun）
--
-- agent.agent_task_run 任务运行表、agent.agent_task_return 回送锚点表
-- （outbox 形态）、租户 RLS 策略与运行角色授权。本文件进 sqlc catalog
-- （命名查询见 queries/agent_taskrun.sql），由部署清单（deploy.go
-- DeployFiles）以超级用户/表 owner 连接执行，排在 96_agent_dialogue.sql
-- 之后（同尾部追加域；表落 agent 设施域、与框架会话六表同 schema，故
-- 依赖 agent_session.sql 先建 schema 与 agent 域授权、role.sql 的
-- grape_u/test_u 存在；不改动既有对象、不引用其表/函数）。
--
-- 模型：框架 taskrun 以整体快照调存储（Load 全量 / Save 只收 diff 后的
-- 变更行），任务运行表逐行镜像框架 Run 的持久化字段；归属（tenant_id +
-- user_id）随行走——Save 每行以自身归属构造身份开事务，同 id 不同归属
-- 的 upsert 0 行不变更（uuid 主键下不应发生，防御性兜底）。回送锚点表
-- 是「任务已终态且父会话尚未消费该结果」的事实依据：任务到达终态恒落
-- 一行（幂等），消费侧按主线分支 key 集判定是否投递，认领即消费
--（consumed_at 置时刻），唤醒失败可凭 delivered_run_id 凭证回退。
--
-- 时间口径：无时区 timestamp 承载 UTC 墙钟（与 agent schema 一致），
-- 运行表的 created_at/updated_at/started_at/finished_at 由框架时钟随行
-- 携带、写入方显式赋值；锚点表的 created_at/updated_at 与消费时刻取
-- 数据库时钟（CURRENT_TIMESTAMP，角色级会话时区 UTC 兜底）。
--
-- RLS 落点口径：与 96_agent_grant.sql 同源——租户隔离策略随本域文件
-- 声明而不进 rls.sql；ENABLE + FORCE 与基线表一致；缺 app.tenant_id 时
-- current_setting(...,true) 为 NULL，比较恒为假，默认全拒。启动期全量
-- 加载与重启补投扫描是无租户身份的设施维护读，经 ops 槽（grape_ops_u，
-- BYPASSRLS）执行，属文档化例外（见 permission.md）；归属事实在行内，
-- 由消费方按行 user_id 解码。
--
-- 应用层兜底口径：仓储带身份的每条查询显式携带 tenant_id + user_id
-- 参数（取自认证身份，不取请求侧输入），RLS 被关闭时跨租户、跨用户仍
-- 不可见；upsert 的冲突更新以 excluded 归属一致性为前置条件，跨归属
-- 0 行不覆盖。
-- ============================================================

CREATE SCHEMA IF NOT EXISTS agent;

-- agent_task_run — 子 agent 任务运行。id 为框架 run id（uuid，应用层
-- 生成）；状态七态由 CHECK 收口（queued/running/finalizing/canceling
-- 在途，completed/failed/canceled 终态）；progress 为框架过程进度
-- （可空），metadata 为框架保留键值（branch_key / redispatched_from /
-- timeout_seconds 等约定键）。
CREATE TABLE agent.agent_task_run
(
    id                varchar(64)                            NOT NULL,
    tenant_id         varchar(16) DEFAULT current_setting('app.tenant_id', true) NOT NULL,
    user_id           int8                                   NOT NULL,
    parent_session_id varchar(255)                           NOT NULL,
    parent_app_name   varchar(255) DEFAULT ''                NOT NULL,
    app_name          varchar(255) DEFAULT ''                NOT NULL,
    child_session_id  varchar(255) DEFAULT ''                NOT NULL,
    request_id        varchar(255) DEFAULT ''                NOT NULL,
    agent_name        varchar(255) DEFAULT ''                NOT NULL,
    task              text                                   NOT NULL,
    status            varchar(16)                            NOT NULL,
    summary           text         DEFAULT ''                NOT NULL,
    result            text         DEFAULT ''                NOT NULL,
    error             text         DEFAULT ''                NOT NULL,
    progress          jsonb                                  NULL,
    metadata          jsonb        DEFAULT '{}'::jsonb       NOT NULL,
    created_at        timestamp                              NOT NULL,
    updated_at        timestamp                              NOT NULL,
    started_at        timestamp                              NULL,
    finished_at       timestamp                              NULL,
    CONSTRAINT agent_task_run_pkey PRIMARY KEY (id),
    CONSTRAINT agent_task_run_status_chk CHECK (status IN
        ('queued', 'running', 'finalizing', 'canceling', 'completed', 'failed', 'canceled')),
    CONSTRAINT agent_task_run_id_chk CHECK (char_length(id) > 0),
    CONSTRAINT agent_task_run_parent_session_id_chk CHECK (char_length(parent_session_id) > 0)
);

-- 按父会话取任务列表的前缀：按归属 + 父会话拉运行，最近更新在前
--（排序键与消费侧口径对齐）。
CREATE INDEX idx_agent_task_run_parent
    ON agent.agent_task_run USING btree (tenant_id, user_id, parent_session_id, updated_at DESC);

COMMENT ON TABLE agent.agent_task_run IS '子 agent 任务运行：框架 taskrun Run 的持久化镜像，一次委派一行；框架以整体快照调存储（Load 全量 / Save 只写 diff 后的变更行），归属（tenant_id + user_id）随行走、Save 每行以自身归属开事务。租户隔离 RLS + 应用层 tenant_id/user_id 参数双保险；启动期全量加载走 ops 槽（设施维护例外，归属事实在行内）';

COMMENT ON COLUMN agent.agent_task_run.id IS '框架 run id（uuid，应用层生成）';
COMMENT ON COLUMN agent.agent_task_run.tenant_id IS '租户 ID：仓储按行归属显式过滤，不来自请求侧输入；列缺省取 app.tenant_id GUC 兜底';
COMMENT ON COLUMN agent.agent_task_run.user_id IS '属主用户 ID（数值 ID，非框架 userKey；Save 的事务身份来源）';
COMMENT ON COLUMN agent.agent_task_run.parent_session_id IS '发起委派的父会话 ID（框架会话 ID）';
COMMENT ON COLUMN agent.agent_task_run.parent_app_name IS '父运行的应用名（框架 WithParentAppNamePropagation 传播，缺省空串）';
COMMENT ON COLUMN agent.agent_task_run.app_name IS '子运行的应用名';
COMMENT ON COLUMN agent.agent_task_run.child_session_id IS '子会话 ID（框架 taskrun:<runId>:<unixnano> 或 Spawn 预指派）';
COMMENT ON COLUMN agent.agent_task_run.request_id IS '关联的 AG-UI 请求 ID（同子会话生成形）';
COMMENT ON COLUMN agent.agent_task_run.agent_name IS '执行任务的 agent 名';
COMMENT ON COLUMN agent.agent_task_run.task IS '委派的任务正文';
COMMENT ON COLUMN agent.agent_task_run.status IS '运行状态七态：queued/running/finalizing/canceling 在途，completed/failed/canceled 终态（CHECK 收口）';
COMMENT ON COLUMN agent.agent_task_run.summary IS '终态摘要（失败任务取自 error，框架口径）';
COMMENT ON COLUMN agent.agent_task_run.result IS '终态结果正文';
COMMENT ON COLUMN agent.agent_task_run.error IS '失败原因';
COMMENT ON COLUMN agent.agent_task_run.progress IS '框架上报的过程进度（jsonb，可空：NULL 即无进度）';
COMMENT ON COLUMN agent.agent_task_run.metadata IS '框架保留键值（jsonb）：branch_key / redispatched_from / timeout_seconds 等约定键，空对象即无键值';
COMMENT ON COLUMN agent.agent_task_run.created_at IS '创建时间（框架时钟随行携带，写入方显式赋值；冲突更新保留原值）';
COMMENT ON COLUMN agent.agent_task_run.updated_at IS '最后更新时间（框架时钟随行携带，写入方显式赋值）';
COMMENT ON COLUMN agent.agent_task_run.started_at IS '开始执行时刻；NULL 即未开始';
COMMENT ON COLUMN agent.agent_task_run.finished_at IS '到达终态时刻；NULL 即未结束';

-- agent_task_return — 任务结果回送锚点（outbox 形态）。任务到达终态恒
-- 落一行（ON CONFLICT DO NOTHING 幂等），作为「父会话尚未消费该结果」
-- 的事实依据；是否投递由消费侧按主线分支 key 集对 branch_key 判定，
-- 跨分支只落锚点不投递。认领即消费（consumed_at 置时刻并落 delivered_*）：
-- delivered_run_id 空串为带内消费（父运行已直接读到结果，无唤醒运行）、
-- 非空为唤醒运行 id，delivered_branch_key 为注入时刻的主线叶 key
-- （历史归属判定）；唤醒失败凭 delivered_run_id 凭证回退（只退自己
-- 认领的）。
CREATE TABLE agent.agent_task_return
(
    tenant_id            varchar(16) DEFAULT current_setting('app.tenant_id', true) NOT NULL,
    user_id              int8                                   NOT NULL,
    parent_session_id    varchar(255)                           NOT NULL,
    run_id               varchar(64)                            NOT NULL,
    branch_key           text                                   NOT NULL,
    status               varchar(16)                            NOT NULL,
    consumed_at          timestamp                              NULL,
    delivered_run_id     varchar(128)                           NULL,
    delivered_branch_key text                                   NULL,
    created_at           timestamp DEFAULT CURRENT_TIMESTAMP    NOT NULL,
    updated_at           timestamp DEFAULT CURRENT_TIMESTAMP    NOT NULL,
    CONSTRAINT agent_task_return_pkey PRIMARY KEY (tenant_id, user_id, parent_session_id, run_id),
    CONSTRAINT agent_task_return_parent_session_id_chk CHECK (char_length(parent_session_id) > 0),
    CONSTRAINT agent_task_return_run_id_chk CHECK (char_length(run_id) > 0)
);

-- 未消费锚点的投递扫描前缀：按归属 + 父会话列未消费行（部分索引只
-- 覆盖在途事实，消费后行退出索引）。
CREATE INDEX idx_agent_task_return_pending
    ON agent.agent_task_return USING btree (tenant_id, user_id, parent_session_id)
    WHERE consumed_at IS NULL;

-- 重启补投的全量扫描前缀：ops 槽按创建时间列全部未消费锚点（部分
-- 索引，升序与投递顺序对齐）。
CREATE INDEX idx_agent_task_return_pending_all
    ON agent.agent_task_return USING btree (created_at)
    WHERE consumed_at IS NULL;

COMMENT ON TABLE agent.agent_task_return IS '任务结果回送锚点（outbox）：任务到达终态恒落一行（幂等），作为「父会话尚未消费该结果」的事实依据；消费侧按主线分支 key 集判定投递，认领即消费（consumed_at 置时刻），唤醒失败凭 delivered_run_id 凭证回退。租户隔离 RLS + 应用层 tenant_id/user_id 参数双保险；重启补投的全量扫描走 ops 槽（设施维护例外，归属事实在行内）';

COMMENT ON COLUMN agent.agent_task_return.tenant_id IS '租户 ID：仓储按行归属显式过滤，不来自请求侧输入；列缺省取 app.tenant_id GUC 兜底';
COMMENT ON COLUMN agent.agent_task_return.user_id IS '属主用户 ID（数值 ID；ops 全量扫描后由消费方按行解码归属）';
COMMENT ON COLUMN agent.agent_task_return.parent_session_id IS '父会话 ID（锚点归属维度，与 tenant_id/user_id/run_id 共同构成主键）';
COMMENT ON COLUMN agent.agent_task_return.run_id IS '任务运行 ID（agent.agent_task_run.id）';
COMMENT ON COLUMN agent.agent_task_return.branch_key IS '任务发起轮的分支 filter key（可见性判定）；空串即无树会话的存量任务（无分支维度，恒可见）';
COMMENT ON COLUMN agent.agent_task_return.status IS '锚定时的任务终态（completed/failed/canceled，只落终态）';
COMMENT ON COLUMN agent.agent_task_return.consumed_at IS '消费时刻；NULL 即未消费';
COMMENT ON COLUMN agent.agent_task_return.delivered_run_id IS '唤醒运行 id；空串为带内消费（父运行已直接读到结果），NULL 即未消费（认领时落值）';
COMMENT ON COLUMN agent.agent_task_return.delivered_branch_key IS '注入时刻的主线叶 key（唤醒轮历史归属判定）；带内消费随 delivered_run_id 一并落空串';
COMMENT ON COLUMN agent.agent_task_return.created_at IS '锚点落库时间（数据库时钟）';
COMMENT ON COLUMN agent.agent_task_return.updated_at IS '最后更新时间（数据库时钟，认领/回退时刷新）';

-- 租户隔离策略：与基线租户表同一条规则（口径说明见文件头）。
ALTER TABLE agent.agent_task_run ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_task_run FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_task_run_tenant_isolation
    ON agent.agent_task_run
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE agent.agent_task_return ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent.agent_task_return FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_task_return_tenant_isolation
    ON agent.agent_task_return
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- 运行角色授权：agent_session.sql 只对执行时尚不存在的表授了 agent
-- schema 的 USAGE 与 DML，本文件新建的两表不在其 ALL TABLES 覆盖内，
-- 此处显式声明使授权面自文档化（GRANT 幂等可重复）。test_u 另补 schema
-- 使用权；grape_ops_u 同形态放行（ops 槽设施维护读：LoadRuns 启动期
-- 全量加载与 ListPendingReturnsAll 重启补投扫描，BYPASSRLS 豁免两表
-- 策略，GRANT 不豁免）。
GRANT USAGE ON SCHEMA agent TO test_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON agent.agent_task_run TO grape_u, test_u, grape_ops_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON agent.agent_task_return TO grape_u, test_u, grape_ops_u;
