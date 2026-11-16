-- ============================================================
-- 96_agent_dialogue.sql — Agent 对话树存储
--
-- agent_dialogue_node 表、租户 RLS 策略与运行角色授权。本文件进 sqlc
-- catalog（命名查询见 queries/agent_dialogue.sql），由部署清单
-- （deploy.go DeployFiles）以超级用户/表 owner 连接执行，排在
-- 96_agent_grant.sql 之后（同尾部追加域，只依赖 role.sql 的
-- grape_u/test_u 存在；不改动 public 业务域与 agent 设施域既有对象、
-- 不引用其表/函数）。
--
-- 模型：一个框架会话（thread_id）对应一棵对话树，节点按 Q（提问）→
-- A（回答）交替。分叉点 = 同一 parent_id 下的多个 Q（重编辑产生的
-- 兄弟）；每个 Q 至多一个 A（部分唯一索引）；下一轮 Q 的父是上一轮
-- 的 A，根 Q 的父为 NULL。主线选择（selected）落在各分叉组的 Q 上，
-- 切主线只改 selected，不改写任何已落库事实。分支事件留存于同一框架
-- 会话（agent 设施域），本表只存 Q/A 纯文本正文与运行关联（run_id），
-- 富内容以会话事件流为唯一事实，树表不复制。
--
-- 会话名称（agent_dialogue_thread）是与节点表并列的会话级元数据：名称
-- 归属会话而非节点，随首个根提问与节点同事务写入默认名（ON CONFLICT
-- DO NOTHING，仅在尚无名称行时写入），用户显式改名走 UPDATE，自动生成
-- 不再覆盖。
--
-- RLS 落点口径：与 96_agent_grant.sql 同源——表在 public 业务域、带
-- tenant_id，租户隔离策略随本域文件声明而不进 rls.sql；ENABLE +
-- FORCE 与基线表一致；缺 app.tenant_id 时 current_setting(...,true)
-- 为 NULL，比较恒为假，默认全拒。
--
-- 应用层兜底口径：仓储每条查询显式携带 tenant_id + user_id 参数（取
-- 自认证身份，不取请求侧输入），RLS 被关闭时跨租户、跨用户仍不可见。
--
-- 行生命周期：Q 创建后正文不变；A 由 answer 提交一次写入（run_id 同
-- 批落库）；切主线显式更新 selected 与审计列（updated_by/updated_at
-- 由仓储 UPDATE 显式赋值，不依赖触发器——本域文件自带审计列，不进
-- rls.sql 的兜底触发器挂载清单）。TTL/保留口径见根目录 operations.md。
-- ============================================================

-- agent_dialogue_node — 对话树节点。node_id 在树内唯一（应用层发号、
-- 全局唯一，分支 filter key 以节点 id 链构造，保证无碰撞）；A 行每
-- parent 至多一条（部分唯一索引，防重复提交回答）；根 Q 的 parent_id
-- 为 NULL，分叉组归一由查询侧 COALESCE/IS NOT DISTINCT FROM 承担，
-- 不落空串哨兵列。
CREATE TABLE public.agent_dialogue_node
(
    id            int8                                   NOT NULL,
    tenant_id     varchar(16)                            NOT NULL,
    user_id       int8                                   NOT NULL,
    thread_id     varchar(128)                           NOT NULL,
    node_id       varchar(64)                            NOT NULL,
    parent_id     varchar(64)                            NULL,
    kind          varchar(1)                             NOT NULL,
    content       text             DEFAULT ''            NOT NULL,
    run_id        varchar(128)                           NULL,
    sibling_order int4             DEFAULT 1             NOT NULL,
    selected      boolean          DEFAULT false         NOT NULL,
    created_by    int8                                   NOT NULL,
    created_at    timestamp(0) DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_by    int8                                   NULL,
    updated_at    timestamp(0)                           NULL,
    CONSTRAINT agent_dialogue_node_pkey PRIMARY KEY (id),
    CONSTRAINT agent_dialogue_node_kind_chk CHECK (kind IN ('q', 'a')),
    CONSTRAINT agent_dialogue_node_node_id_chk CHECK (char_length(node_id) > 0),
    CONSTRAINT agent_dialogue_node_thread_id_chk CHECK (char_length(thread_id) > 0),
    CONSTRAINT agent_dialogue_node_run_id_chk CHECK (run_id IS NULL OR char_length(run_id) > 0)
);

-- 树内节点唯一：同会话同节点 ID 至多一行（租户维度收口）。
CREATE UNIQUE INDEX agent_dialogue_node_tree_un
    ON public.agent_dialogue_node USING btree (tenant_id, thread_id, node_id);

-- 回答唯一：同会话同父（即同一提问）下至多一条 A（防重复提交回答）。
CREATE UNIQUE INDEX agent_dialogue_node_answer_un
    ON public.agent_dialogue_node USING btree (tenant_id, thread_id, parent_id)
    WHERE kind = 'a';

-- 整树读取：按属主 + 会话拉全量节点（树投影与主线推导走它），
-- 排序键（created_at, id）与查询对齐。
CREATE INDEX idx_agent_dialogue_node_tree
    ON public.agent_dialogue_node USING btree (tenant_id, user_id, thread_id, created_at, id);

-- 会话侧栏：按属主列对话树，排序键（created_at DESC）与查询对齐。
CREATE INDEX idx_agent_dialogue_node_threads
    ON public.agent_dialogue_node USING btree (tenant_id, user_id, created_at DESC);

COMMENT ON TABLE public.agent_dialogue_node IS 'Agent 对话树节点：一个框架会话（thread_id）一棵树，节点按 Q→A 交替，分叉点为同 parent 的多个 Q（重编辑兄弟）；每个 Q 至多一个 A（部分唯一索引）；主线选择（selected）只落在 Q 上，切主线不改写已落库事件。树表只存 Q/A 纯文本正文与 run_id 关联，富内容以框架会话事件流为唯一事实。租户隔离 RLS + 应用层 tenant_id/user_id 参数双保险（与 96_agent_grant.sql 口径一致）';

COMMENT ON COLUMN public.agent_dialogue_node.id IS '节点行 ID（应用层发号）';
COMMENT ON COLUMN public.agent_dialogue_node.tenant_id IS '租户 ID：仓储从认证 ctx 提取并显式过滤，不来自请求侧输入';
COMMENT ON COLUMN public.agent_dialogue_node.user_id IS '属主用户 ID（对话树归属，即认证本人；仓储显式过滤作 RLS 关闭时兜底）';
COMMENT ON COLUMN public.agent_dialogue_node.thread_id IS '对话树 ID，即框架会话 ID（AG-UI threadId），全程单轨';
COMMENT ON COLUMN public.agent_dialogue_node.node_id IS '树内节点 ID（应用层发号，全局唯一）：分支 filter key 以根到该节点的主线节点 id 链构造';
COMMENT ON COLUMN public.agent_dialogue_node.parent_id IS '父节点 ID：A 的父是所属 Q，下一轮 Q 的父是上一轮 A，根 Q 为 NULL（分叉组按同 parent 归一）';
COMMENT ON COLUMN public.agent_dialogue_node.kind IS '节点类型：q 提问 / a 回答';
COMMENT ON COLUMN public.agent_dialogue_node.content IS '节点正文：Q 存提问原文（重编辑预填与摘要），A 可空（富内容以会话事件流为唯一事实）';
COMMENT ON COLUMN public.agent_dialogue_node.run_id IS '该 Q 轮次模型运行的 AG-UI runId，answer 提交时落库，供主线快照按运行边界（RUN_STARTED/RUN_FINISHED）过滤 track 事件';
COMMENT ON COLUMN public.agent_dialogue_node.sibling_order IS '同分叉点内从左到右的序号（组内 max+1 递增）';
COMMENT ON COLUMN public.agent_dialogue_node.selected IS '主线选择：该分叉点选中的兄弟（仅 Q 有意义），单事务内组内清零 → 目标置位';
COMMENT ON COLUMN public.agent_dialogue_node.created_by IS '创建操作者（属主本人）';
COMMENT ON COLUMN public.agent_dialogue_node.created_at IS '创建时间（数据库时钟）';
COMMENT ON COLUMN public.agent_dialogue_node.updated_by IS '最后更新操作者（切主线时显式赋值）';
COMMENT ON COLUMN public.agent_dialogue_node.updated_at IS '最后更新时间（切主线时显式赋值，不依赖触发器）';

-- agent_dialogue_thread — 会话级元数据（当前只有名称）。按属主三维主键，
-- 一行对应一个会话；行随首个根提问创建（默认名），之后仅改名更新。本功能
-- 上线前的会话没有名称行，侧栏回退短 ID 展示（名称缺失即「无业务名」）。
CREATE TABLE public.agent_dialogue_thread
(
    tenant_id  varchar(16)                            NOT NULL,
    user_id    int8                                   NOT NULL,
    thread_id  varchar(128)                           NOT NULL,
    name       varchar(128)                           NOT NULL,
    created_by int8                                   NOT NULL,
    created_at timestamp(0) DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_by int8                                   NULL,
    updated_at timestamp(0)                           NULL,
    CONSTRAINT agent_dialogue_thread_pkey PRIMARY KEY (tenant_id, user_id, thread_id),
    CONSTRAINT agent_dialogue_thread_thread_id_chk CHECK (char_length(thread_id) > 0),
    CONSTRAINT agent_dialogue_thread_name_chk CHECK (char_length(name) BETWEEN 1 AND 128)
);

COMMENT ON TABLE public.agent_dialogue_thread IS 'Agent 会话级元数据：一行一个框架会话（thread_id），当前只承载展示名称；首个根提问落库时与节点同事务写入默认名（ON CONFLICT DO NOTHING，仅在尚无名称行时写入），用户改名走 UPDATE。本功能上线前的会话没有名称行，前端回退短 ID 展示';
COMMENT ON COLUMN public.agent_dialogue_thread.tenant_id IS '租户 ID：仓储从认证 ctx 提取并显式过滤，不来自请求侧输入';
COMMENT ON COLUMN public.agent_dialogue_thread.user_id IS '属主用户 ID（与对话树节点同口径，仓储显式过滤作 RLS 关闭时兜底）';
COMMENT ON COLUMN public.agent_dialogue_thread.thread_id IS '对话树 ID，即框架会话 ID（AG-UI threadId）';
COMMENT ON COLUMN public.agent_dialogue_thread.name IS '会话展示名称：首个根提问截断生成的默认名或用户显式改名（1–128 字符）';
COMMENT ON COLUMN public.agent_dialogue_thread.created_by IS '创建操作者（属主本人）';
COMMENT ON COLUMN public.agent_dialogue_thread.created_at IS '创建时间（数据库时钟）';
COMMENT ON COLUMN public.agent_dialogue_thread.updated_by IS '最后更新操作者（改名时显式赋值）';
COMMENT ON COLUMN public.agent_dialogue_thread.updated_at IS '最后更新时间（改名时显式赋值，不依赖触发器）';

-- 租户隔离策略：与基线租户表同一条规则（口径说明见文件头）。
ALTER TABLE public.agent_dialogue_node ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_dialogue_node FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_dialogue_node_tenant_isolation
    ON public.agent_dialogue_node
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE public.agent_dialogue_thread ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_dialogue_thread FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_dialogue_thread_tenant_isolation
    ON public.agent_dialogue_thread
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- 运行角色授权：与 96_agent_grant.sql 同口径——role.sql 的默认权限对
-- 本文件所建表同样生效，此处显式声明一份使授权面自文档化。
GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_dialogue_node TO grape_u, test_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_dialogue_thread TO grape_u, test_u;
