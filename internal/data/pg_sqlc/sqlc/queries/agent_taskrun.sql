-- 子 agent 任务运行与回送锚点的固定查询（agent.agent_task_run /
-- agent.agent_task_return）。带身份的查询经 IdentityTx 在租户事务内执行，
-- 每条显式携带 tenant_id + user_id（取认证身份，不取请求侧输入）作 RLS
-- 关闭时的应用层兜底（与 queries/agent_dialogue.sql 口径一致）；
-- LoadAgentTaskRuns 与 ListPendingAgentTaskReturnsAll 是启动期/重启补投
-- 的设施维护读，走 ops 直连槽、不携带租户条件（归属事实在行内，见
-- permission.md 例外清单）。
--
-- delivered_* 列的空值约定（与 biz.TaskReturn 的 *string 语义对齐）：
-- 未消费行两列为 NULL；认领时落值——带内消费落空串（DeliveredRunID
-- 读回指向空串的指针）、唤醒投递落非空运行 id。列表查询据此区分三态：
-- consumed_at IS NULL 未消费、delivered_run_id = '' 带内已消费、
-- delivered_run_id <> '' 唤醒已投递。

-- 全量加载任务运行（框架启动期重建内存表，ops 槽设施维护读，无租户
-- 条件）：排序与落库时间对齐，保证重启前后视图稳定
-- name: LoadAgentTaskRuns :many
SELECT * FROM agent.agent_task_run
ORDER BY created_at, id;

-- 整行 upsert（框架快照 diff 后的变更行）：同 id 已有行且归属一致时
-- 覆盖可变字段（created_at 保留原值，保留框架时钟语义）；归属不一致
-- （同 id 不同租户/用户）时冲突更新 WHERE 不命中，0 行不变更
-- name: UpsertAgentTaskRun :execrows
INSERT INTO agent.agent_task_run
    (id, tenant_id, user_id, parent_session_id, parent_app_name, app_name,
     child_session_id, request_id, agent_name, task, status, summary,
     result, error, progress, metadata, created_at, updated_at,
     started_at, finished_at)
VALUES (sqlc.arg('id'), sqlc.arg('tenant_id'), sqlc.arg('user_id'),
        sqlc.arg('parent_session_id'), sqlc.arg('parent_app_name'),
        sqlc.arg('app_name'), sqlc.arg('child_session_id'),
        sqlc.arg('request_id'), sqlc.arg('agent_name'), sqlc.arg('task'),
        sqlc.arg('status'), sqlc.arg('summary'), sqlc.arg('result'),
        sqlc.arg('error'), sqlc.narg('progress'), sqlc.arg('metadata'),
        sqlc.arg('created_at'), sqlc.arg('updated_at'),
        sqlc.narg('started_at'), sqlc.narg('finished_at'))
ON CONFLICT (id) DO UPDATE SET
    parent_session_id = excluded.parent_session_id,
    parent_app_name   = excluded.parent_app_name,
    app_name          = excluded.app_name,
    child_session_id  = excluded.child_session_id,
    request_id        = excluded.request_id,
    agent_name        = excluded.agent_name,
    task              = excluded.task,
    status            = excluded.status,
    summary           = excluded.summary,
    result            = excluded.result,
    error             = excluded.error,
    progress          = excluded.progress,
    metadata          = excluded.metadata,
    updated_at        = excluded.updated_at,
    started_at        = excluded.started_at,
    finished_at       = excluded.finished_at
WHERE agent_task_run.tenant_id = excluded.tenant_id
  AND agent_task_run.user_id = excluded.user_id;

-- 幂等落回送锚点（任务终态恒落事实，重复终态通知跳过）：同主键已存在
-- 时 DO NOTHING，0 行即已锚定
-- name: EnsureAgentTaskReturn :execrows
INSERT INTO agent.agent_task_return
    (tenant_id, user_id, parent_session_id, run_id, branch_key, status)
VALUES (sqlc.arg('tenant_id'), sqlc.arg('user_id'),
        sqlc.arg('parent_session_id'), sqlc.arg('run_id'),
        sqlc.arg('branch_key'), sqlc.arg('status'))
ON CONFLICT (tenant_id, user_id, parent_session_id, run_id) DO NOTHING;

-- 认领即消费：原子置 consumed_at 与 delivered_*（恰好命中返回 1 行，
-- 已被消费或不存在含跨租户/跨用户返回 0 行）。delivered_run_id 空串为
-- 带内消费；delivered_* 由调用方成对传入（唤醒投递为运行 id + 注入
-- 时刻主线叶 key）
-- name: ClaimAgentTaskReturn :execrows
UPDATE agent.agent_task_return
SET consumed_at          = CURRENT_TIMESTAMP,
    delivered_run_id     = sqlc.arg('delivered_run_id'),
    delivered_branch_key = sqlc.arg('delivered_branch_key'),
    updated_at           = CURRENT_TIMESTAMP
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND parent_session_id = sqlc.arg('parent_session_id')
  AND run_id = sqlc.arg('run_id')
  AND consumed_at IS NULL;

-- 唤醒失败回退：只退自己认领且 delivered_run_id 与传入凭证相等的行，
-- 置回未消费并清 delivered_*；无匹配（他人认领、带内消费或非该唤醒行）
-- 更新 0 行
-- name: ReleaseAgentTaskReturn :execrows
UPDATE agent.agent_task_return
SET consumed_at          = NULL,
    delivered_run_id     = NULL,
    delivered_branch_key = NULL,
    updated_at           = CURRENT_TIMESTAMP
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND parent_session_id = sqlc.arg('parent_session_id')
  AND run_id = sqlc.arg('run_id')
  AND delivered_run_id = sqlc.arg('delivered_run_id');

-- 按父会话列未消费锚点（回送器投递扫描）：升序与锚定顺序对齐
-- name: ListPendingAgentTaskReturns :many
SELECT * FROM agent.agent_task_return
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND parent_session_id = sqlc.arg('parent_session_id')
  AND consumed_at IS NULL
ORDER BY created_at;

-- 按父会话列已唤醒投递的锚点（历史归属判定数据源）：带内消费不算
-- 投递（delivered_run_id = '' 排除），未消费行两列为 NULL 天然排除
-- name: ListDeliveredAgentTaskReturns :many
SELECT * FROM agent.agent_task_return
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND parent_session_id = sqlc.arg('parent_session_id')
  AND consumed_at IS NOT NULL
  AND delivered_run_id IS NOT NULL
  AND delivered_run_id <> ''
ORDER BY created_at;

-- 全量列未消费锚点（重启补投扫描，ops 槽设施维护读，无租户条件）：
-- 升序与锚定顺序对齐
-- name: ListPendingAgentTaskReturnsAll :many
SELECT * FROM agent.agent_task_return
WHERE consumed_at IS NULL
ORDER BY created_at;
