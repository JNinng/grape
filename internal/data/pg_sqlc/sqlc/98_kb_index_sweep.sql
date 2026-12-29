-- ============================================================
-- 98_kb_index_sweep.sql — kb_document 索引状态扫尾（介质维护面）：
-- 同步中卡死行的受控复位。
--
-- 背景：条目索引已异步化（事件驱动），kb_document.index_state=1
-- （同步中）由消费侧回写终态。两处路径会让行永久停留在同步中而
-- 没有任何回写者：其一，事件重试达上限时认领侧直接置 failed 终态、
-- 不再调用 handler（业务行收不到失败通知）；其二，事件行越过保留
-- 窗口被清理或发布丢失（outbox 之外的异常）。该判定需要事件设施
-- 侧的全局事实（grape_event.event_claim 的终态），不能由调用方的
-- 可见范围推导。
--
-- 为什么需要 DEFINER：本函数以属主（部署超级用户）身份执行，同时
-- 绕过 kb_document 的 ENABLE+FORCE 租户 RLS（维护任务无租户身份，
-- 应用角色直改恒 0 行）与 grape_event 事件表的跨域关联读取——
-- 与 fn_cleanup_expired_sessions 同款维护面先例。函数只更新
-- index_state / index_error 两列，不构成跨租户扩权写路径。
--
-- 扫尾口径（两条 UPDATE，命中行数求和返回）：
--   1. 终态失败对账：index_event_id 命中的事件其认领行已 failed
--      （consumer_type 固定），以事件侧 last_error 为失败原因回写——
--      精确路径，不受重试时长影响；
--   2. 超时兜底：index_state=1 且 index_requested_at 超过 2 小时
--      （远大于最坏合法处理时长 = 重试上限 × 处理上限 + 退避合计）仍
--      无终态——事件行已丢失类异常的最后防线，写固定英文摘要。
--
-- 部署：尾部独立追加（DeployFiles 清单位于 98_tenant_guard.sql 之后、
-- schema/99_pipeline_call_log.sql 之前），依赖 schema/91_knowledge.sql 与
-- 99_goevent.sql 先行执行；入 sqlc catalog（函数签名），命名查询见
-- queries/kb_document.sql。由介质维护任务经池直连调用（不经租户事务
-- 门面）；updated_at 触发器照常触发（无租户 GUC 依赖）。
-- ============================================================

CREATE OR REPLACE FUNCTION public.fn_sweep_stale_kb_indexing()
    RETURNS bigint
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = public
AS $fn$
DECLARE
    swept  bigint := 0;
    failed bigint;
BEGIN
    -- 终态失败对账：当前事件 ID 的认领行已 failed，按事件侧错误摘要回写
    UPDATE public.kb_document d
    SET index_state = 3,
        index_error = left(COALESCE(c.last_error, 'indexing failed'), 512)
    FROM grape_event.event e
    JOIN grape_event.event_claim c
      ON c.event_id = e.id AND c.consumer_type = 'grape-knowledge-indexer'
    WHERE d.index_event_id = e.id
      AND d.index_state = 1
      AND c.status = 'failed'
      AND d.deleted_at IS NULL;
    GET DIAGNOSTICS failed = ROW_COUNT;
    swept := swept + failed;

    -- 超时兜底：同步中超 2 小时仍无终态（事件行丢失类异常的最后防线）
    UPDATE public.kb_document
    SET index_state = 3,
        index_error = 'indexing did not complete (stale syncing state)'
    WHERE index_state = 1
      AND index_requested_at < CURRENT_TIMESTAMP - interval '2 hours'
      AND deleted_at IS NULL;
    GET DIAGNOSTICS failed = ROW_COUNT;
    swept := swept + failed;

    RETURN swept;
END;
$fn$
;

COMMENT ON FUNCTION public.fn_sweep_stale_kb_indexing() IS '知识条目索引状态扫尾（介质维护面，维护任务专用）：把卡死在同步中（index_state=1）的行复位为索引失败。两条口径求和返回：当前事件认领行已终态 failed 的按事件侧 last_error 回写（精确对账）；同步中超 2 小时仍无终态的写固定超时摘要（事件行丢失的最后防线）。SECURITY DEFINER 以函数属主（部署超级用户）执行，同时绕过 kb_document 的 ENABLE+FORCE 租户 RLS（维护任务无租户身份）与 grape_event 事件表的跨域关联读取；SET search_path = public 防 search_path 劫持。EXECUTE 沿用 PostgreSQL 默认授权 PUBLIC，调用方只能触发固定扫尾条件，不构成跨租户扩权写路径';
