-- 知识条目固定 CRUD（kb_document）。条目是租户内资源：表无 @scope，
-- 租户边界由 RLS 承担；动态查询能力由 schema/91_knowledge.sql 的列注释
-- DSL 声明。库内条目列表走固定 offset 分页（宿主 id 在路径参数，规避
-- 动态协议整型过滤值的 JSON number 精度限制）。

-- 按 id 读取未软删条目（租户边界由 RLS 承担）
-- name: GetKbDocumentByID :one
SELECT * FROM public.kb_document
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- 按 id 锁定未软删条目（更新/删除/重摄取路径先锁后写）
-- name: LockKbDocumentByID :one
SELECT * FROM public.kb_document
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
FOR UPDATE;

-- 插入知识条目；租户取会话 app.tenant_id。file_id / file_name /
-- mime_type / file_size 仅 kind=file 非空（原件事实，创建后不变，重解析
-- 不改写——变更的只有解析产物 content 与 content_hash）
-- name: InsertKbDocument :one
INSERT INTO public.kb_document (id, tenant_id, library_id, kind, title, content, source_name,
                                content_hash, file_id, file_name, mime_type, file_size,
                                status, valid_from, valid_to,
                                indexed_at, indexed_embedder, created_by, updated_by)
VALUES (sqlc.arg('id'), current_setting('app.tenant_id'), sqlc.arg('library_id'), sqlc.arg('kind'),
        sqlc.arg('title'), sqlc.narg('content'), sqlc.narg('source_name'),
        sqlc.narg('content_hash'), sqlc.narg('file_id'), sqlc.narg('file_name'),
        sqlc.narg('mime_type'), sqlc.narg('file_size')::bigint,
        sqlc.arg('status'), sqlc.narg('valid_from'), sqlc.narg('valid_to'),
        sqlc.narg('indexed_at'), sqlc.narg('indexed_embedder'),
        sqlc.arg('created_by'), sqlc.arg('updated_by'))
RETURNING *;

-- 更新可变字段（title/content/source_name/content_hash/status/valid_from/
-- valid_to/indexed_at/indexed_embedder）；library_id 与 kind 创建后不变，
-- updated_at 由触发器刷新
-- name: UpdateKbDocument :one
UPDATE public.kb_document
SET title            = sqlc.arg('title'),
    content          = sqlc.narg('content'),
    source_name      = sqlc.narg('source_name'),
    content_hash     = sqlc.narg('content_hash'),
    status           = sqlc.arg('status'),
    valid_from       = sqlc.narg('valid_from'),
    valid_to         = sqlc.narg('valid_to'),
    indexed_at       = sqlc.narg('indexed_at'),
    indexed_embedder = sqlc.narg('indexed_embedder'),
    updated_by       = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- 更新条目的状态与有效期（不重嵌，只影响检索过滤与 chunk metadata 同步）
-- name: UpdateKbDocumentStatus :one
UPDATE public.kb_document
SET status     = sqlc.arg('status'),
    valid_from = sqlc.narg('valid_from'),
    valid_to   = sqlc.narg('valid_to'),
    updated_by = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- 分页列出指定库下的未删除条目（管理面子列表：固定 offset 分页，
-- updated_at 倒序、同秒 id 倒序稳定排序）
-- name: ListKbDocumentsByLibrary :many
SELECT * FROM public.kb_document
WHERE library_id = sqlc.arg('library_id')
  AND deleted_at IS NULL
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- 与 ListKbDocumentsByLibrary 同条件计数
-- name: CountKbDocumentsByLibraryList :one
SELECT count(*)
FROM public.kb_document
WHERE library_id = sqlc.arg('library_id')
  AND deleted_at IS NULL;

-- 置位 deleted_at 软删除条目（chunk 清理由用例经向量存储完成）
-- name: SoftDeleteKbDocument :execrows
UPDATE public.kb_document
SET deleted_at = CURRENT_TIMESTAMP, updated_by = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- 记录最近一次成功摄取的时间与空间键（摄取完成后回写）：同时置索引状态
-- 为已索引并清空失败原因。index_event_id 为幂等 CAS：事件 ID 匹配才生效，
-- 迟到的完成回写不覆盖已被更新事件占位的行（narg 为空时不做 CAS，供无
-- 事件事实的调用方复用）；CAS 不命中返回零行（ErrNoRows）。
-- name: MarkKbDocumentIndexed :one
UPDATE public.kb_document
SET indexed_at       = CURRENT_TIMESTAMP,
    indexed_embedder = sqlc.arg('indexed_embedder'),
    index_state      = 2,
    index_error      = NULL,
    updated_by       = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
  AND (sqlc.narg('index_event_id')::varchar IS NULL OR index_event_id = sqlc.narg('index_event_id')::varchar)
RETURNING *;

-- 发布侧登记索引事件（outbox 复合事务内调用）：置同步中并写入幂等/时间
-- 字段。发布是权威事实，不做新旧 CAS——新事件必须赢；deleted_at 守卫
-- 防已删行被登记。
-- name: QueueKbDocumentIndex :one
UPDATE public.kb_document
SET index_state       = 1,
    index_event_id    = sqlc.arg('index_event_id'),
    index_requested_at = sqlc.arg('index_requested_at'),
    updated_by        = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- 消费侧开始处理索引事件（幂等 CAS）：仅当行未被更新的事件占位时命中——
-- 同事件重试/首消费（publish 已写入同一事件 ID）命中；已被更新事件占位
-- （index_event_id 不同且请求时间不更早）不命中返回零行，旧事件静默放弃。
-- 同秒发布的排序盲区由事件 ID 相等分支兜底（同事件重试恒命中）。
-- name: BeginKbDocumentIndexing :one
UPDATE public.kb_document
SET index_state = 1,
    updated_by  = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
  AND (index_event_id = sqlc.arg('index_event_id')
       OR index_requested_at IS NULL
       OR index_requested_at < sqlc.arg('index_requested_at'))
RETURNING id;

-- 消费侧回写索引失败：置失败状态与原因（按事件 ID CAS，迟到的失败不
-- 覆盖新事件占位）。返回受影响行数供日志留痕。
-- name: MarkKbDocumentIndexFailed :execrows
UPDATE public.kb_document
SET index_state = 3,
    index_error = sqlc.arg('index_error'),
    updated_by  = sqlc.arg('updated_by')
WHERE id = sqlc.arg('id')
  AND index_event_id = sqlc.arg('index_event_id')
  AND deleted_at IS NULL;

-- 索引状态扫尾（介质维护面）：池直连调用 SECURITY DEFINER 函数，不经
-- 租户事务门面（函数语义见 98_kb_index_sweep.sql）
-- name: SweepStaleKbDocumentIndexing :one
SELECT public.fn_sweep_stale_kb_indexing() AS swept;
