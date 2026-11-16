-- 对话树节点的固定查询（public.agent_dialogue_node）。租户与身份取认证
-- ctx（IdentityTx 注入），每条查询显式携带 tenant_id + user_id 作 RLS
-- 关闭时的应用层兜底（与 96_agent_grant.sql 口径一致）。

-- 写入一个树节点（Q 或 A）：ID 应用层发号；A 行命中
-- agent_dialogue_node_answer_un 部分唯一索引（重复提交回答）时 ON
-- CONFLICT DO NOTHING，返回实际写入行数（0 = 已存在回答）
-- name: InsertAgentDialogueNode :execrows
INSERT INTO public.agent_dialogue_node (id, tenant_id, user_id, thread_id, node_id, parent_id, kind, content, run_id, sibling_order, selected, created_by)
VALUES (sqlc.arg('id'), sqlc.arg('tenant_id'), sqlc.arg('user_id'), sqlc.arg('thread_id'),
        sqlc.arg('node_id'), sqlc.narg('parent_id'), sqlc.arg('kind'), sqlc.arg('content'),
        sqlc.narg('run_id'), sqlc.arg('sibling_order'), sqlc.arg('selected'), sqlc.arg('created_by'))
ON CONFLICT DO NOTHING;

-- 按租户内节点 ID 取节点（node_id 全局唯一）：跨租户、跨用户或不存在
-- 统一 miss（pgx.ErrNoRows），不泄露存在性
-- name: GetAgentDialogueNode :one
SELECT * FROM public.agent_dialogue_node
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND node_id = sqlc.arg('node_id');

-- 整树读取：按属主 + 会话拉全量节点，树投影与主线推导在用例层完成；
-- 排序键（created_at, id）与索引 idx_agent_dialogue_node_tree 对齐
-- name: ListAgentDialogueNodesByThread :many
SELECT * FROM public.agent_dialogue_node
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = sqlc.arg('thread_id')
ORDER BY created_at, id;

-- 会话侧栏：按属主列对话树，每组取首行时间作创建时间、最后活动时间作
-- 更新时间；name 取会话级元数据（本功能上线前的会话没有名称行，空串即
-- 「无业务名」）。排序与索引 idx_agent_dialogue_node_threads 对齐（活动
-- 时间降序，同秒以最大行 ID 决序）
-- name: ListAgentDialogueThreads :many
SELECT n.thread_id,
       MIN(n.created_at)::timestamp             AS created_at,
       MAX(COALESCE(n.updated_at, n.created_at))::timestamp AS updated_at,
       MAX(n.id)::int8                          AS last_id,
       COALESCE(t.name, '')                     AS name
FROM public.agent_dialogue_node n
LEFT JOIN public.agent_dialogue_thread t
       ON t.tenant_id = n.tenant_id
      AND t.user_id = n.user_id
      AND t.thread_id = n.thread_id
WHERE n.tenant_id = sqlc.arg('tenant_id')
  AND n.user_id = sqlc.arg('user_id')
GROUP BY n.thread_id, t.name
ORDER BY MAX(COALESCE(n.updated_at, n.created_at)) DESC, MAX(n.id) DESC;

-- 首个根提问落库时的默认命名：只在会话尚无名称行时插入（ON CONFLICT
-- DO NOTHING），用户改名后不再覆盖；与节点写入同事务执行
-- name: EnsureAgentDialogueThreadName :execrows
INSERT INTO public.agent_dialogue_thread (tenant_id, user_id, thread_id, name, created_by)
VALUES (sqlc.arg('tenant_id'), sqlc.arg('user_id'), sqlc.arg('thread_id'),
        sqlc.arg('name'), sqlc.arg('created_by'))
ON CONFLICT (tenant_id, user_id, thread_id) DO NOTHING;

-- 用户显式改名：只更新名称与审计列；行不存在（本功能上线前没有名称行的
-- 会话、跨租户或跨用户）更新 0 行，由仓储映射 NotFound，不泄露存在性
-- name: RenameAgentDialogueThread :execrows
UPDATE public.agent_dialogue_thread
SET name = sqlc.arg('name'),
    updated_by = sqlc.arg('updated_by'),
    updated_at = CURRENT_TIMESTAMP
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = sqlc.arg('thread_id');

-- 会话列表带名：按给定会话 ID 批量取名称（框架侧会话列表只有元数据，
-- 名称从对话树侧投影；无行的会话不出现在结果里即「无业务名」）
-- name: ListAgentDialogueThreadNames :many
SELECT thread_id, name
FROM public.agent_dialogue_thread
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = ANY (sqlc.arg('thread_ids')::varchar[]);

-- 分叉组内兄弟序号上限：新 Q 的 sibling_order = 组内 max + 1；根组
-- （parent_id IS NULL）以 IS NOT DISTINCT FROM 归一比较
-- name: GetAgentDialogueMaxSiblingOrder :one
SELECT COALESCE(MAX(sibling_order), 0)::int4 AS max_order
FROM public.agent_dialogue_node
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = sqlc.arg('thread_id')
  AND kind = 'q'
  AND parent_id IS NOT DISTINCT FROM sqlc.narg('parent_id');

-- 分叉组内清零主线选择：重编辑与切主线的「组内清零」半步，与目标置位
-- 同事务执行；parent_id 归一口径同上
-- name: ClearAgentDialogueForkSelection :execrows
UPDATE public.agent_dialogue_node
SET selected = false,
    updated_by = sqlc.arg('updated_by'),
    updated_at = CURRENT_TIMESTAMP
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = sqlc.arg('thread_id')
  AND kind = 'q'
  AND selected
  AND parent_id IS NOT DISTINCT FROM sqlc.narg('parent_id');

-- 置位主线选择：「目标置位」半步，目标不存在或非 Q 更新 0 行
-- name: SelectAgentDialogueNode :execrows
UPDATE public.agent_dialogue_node
SET selected = true,
    updated_by = sqlc.arg('updated_by'),
    updated_at = CURRENT_TIMESTAMP
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
  AND thread_id = sqlc.arg('thread_id')
  AND node_id = sqlc.arg('node_id')
  AND kind = 'q';
