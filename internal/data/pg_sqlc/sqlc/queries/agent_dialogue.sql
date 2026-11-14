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
-- 更新时间；排序与索引 idx_agent_dialogue_node_threads 对齐（活动时间
-- 降序，同秒以最大行 ID 决序）
-- name: ListAgentDialogueThreads :many
SELECT thread_id,
       MIN(created_at)::timestamp             AS created_at,
       MAX(COALESCE(updated_at, created_at))::timestamp AS updated_at,
       MAX(id)::int8                          AS last_id
FROM public.agent_dialogue_node
WHERE tenant_id = sqlc.arg('tenant_id')
  AND user_id = sqlc.arg('user_id')
GROUP BY thread_id
ORDER BY MAX(COALESCE(updated_at, created_at)) DESC, MAX(id) DESC;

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
