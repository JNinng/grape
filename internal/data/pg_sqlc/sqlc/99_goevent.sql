-- go_event 事件设施（schema grape_event）：领域低频事件（当前为知识条目
-- 索引请求）的 outbox 投递与认领消费两张表。语句自 go_event v0.3.0 的
-- pgxc.Statements(pgxc.WithSchema("grape_event")) 导出固化（幂等、可重放、
-- 无迁移锁）——单一事实源是 go_event 的 postgresschema 版本计划，随库
-- 升级须重新导出并同步 internal/data/eventbus 的启动自检口径。超级用户
-- 执行面，不入 sqlc catalog；依赖 role.sql 的 grape_u / test_u 先行存在，
-- DML 授权在文件内显式声明（与 93_oss.sql 同款口径：role.sql 的默认权限
-- 只覆盖 public schema）。事件表无租户列，不开 RLS（设施面，应用层隔离）。

CREATE SCHEMA IF NOT EXISTS grape_event;
CREATE TABLE IF NOT EXISTS grape_event.event (
	id          text        NOT NULL,
	type        text        NOT NULL,
	payload     bytea       NOT NULL,
	metadata    jsonb       NOT NULL DEFAULT '{}'::jsonb,
	occurred_at timestamptz NOT NULL,
	position    bigserial   NOT NULL
);
DO $go_event$
BEGIN
	IF NOT EXISTS (
		SELECT 1 FROM pg_constraint
		WHERE conrelid = 'grape_event.event'::regclass AND contype = 'p'
	) THEN
		ALTER TABLE grape_event.event ADD CONSTRAINT event_pk PRIMARY KEY (id);
	END IF;
END
$go_event$;
DO $go_event$
BEGIN
	IF NOT EXISTS (
		SELECT 1
		FROM pg_constraint c
		WHERE c.conrelid = 'grape_event.event'::regclass
		  AND c.contype = 'u'
		  AND (
			SELECT array_agg(a.attname::text ORDER BY k.ord)
			FROM unnest(c.conkey) WITH ORDINALITY k(attnum, ord)
			JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		  ) = ARRAY['type', 'id']::text[]
	) THEN
		ALTER TABLE grape_event.event ADD CONSTRAINT event_type_id_uniq UNIQUE (type, id);
	END IF;
END
$go_event$;
CREATE INDEX IF NOT EXISTS event_type_position_idx ON grape_event.event (type, position);
CREATE TABLE IF NOT EXISTS grape_event.event_claim (
	event_id         text        NOT NULL,
	consumer_type    text        NOT NULL,
	lease_token      text        NOT NULL,
	lease_until      timestamptz NOT NULL,
	claim_count      integer     NOT NULL DEFAULT 0,
	status           text        NOT NULL,
	next_eligible_at timestamptz NOT NULL DEFAULT '-infinity'::timestamptz
);
DO $go_event$
BEGIN
	IF NOT EXISTS (
		SELECT 1 FROM pg_constraint
		WHERE conrelid = 'grape_event.event_claim'::regclass AND contype = 'p'
	) THEN
		ALTER TABLE grape_event.event_claim ADD CONSTRAINT event_claim_pk PRIMARY KEY (event_id, consumer_type);
	END IF;
END
$go_event$;
DO $go_event$
BEGIN
	IF NOT EXISTS (
		SELECT 1
		FROM pg_constraint c
		WHERE c.conrelid = 'grape_event.event_claim'::regclass
		  AND c.contype = 'f'
		  AND c.confrelid = 'grape_event.event'::regclass
		  AND (
			SELECT array_agg(a.attname::text ORDER BY k.ord)
			FROM unnest(c.conkey) WITH ORDINALITY k(attnum, ord)
			JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		  ) = ARRAY['event_id']::text[]
		  AND (
			SELECT array_agg(a.attname::text ORDER BY k.ord)
			FROM unnest(c.confkey) WITH ORDINALITY k(attnum, ord)
			JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.attnum
		  ) = ARRAY['id']::text[]
	) THEN
		ALTER TABLE grape_event.event_claim ADD CONSTRAINT event_claim_event_id_fkey
			FOREIGN KEY (event_id) REFERENCES grape_event.event (id) ON DELETE CASCADE;
	END IF;
END
$go_event$;
CREATE INDEX IF NOT EXISTS event_claim_eligible_idx ON grape_event.event_claim (status, next_eligible_at);
ALTER TABLE grape_event.event_claim ADD COLUMN IF NOT EXISTS last_error text;
ALTER TABLE grape_event.event_claim ADD COLUMN IF NOT EXISTS failed_at timestamptz;
ALTER TABLE grape_event.event ADD COLUMN IF NOT EXISTS deliver_at timestamptz;
ALTER TABLE grape_event.event ADD COLUMN IF NOT EXISTS coalesce_key text;
ALTER TABLE grape_event.event ADD COLUMN IF NOT EXISTS superseded_at timestamptz;
CREATE INDEX IF NOT EXISTS event_type_coalesce_idx ON grape_event.event (type, coalesce_key) WHERE coalesce_key IS NOT NULL;

GRANT USAGE ON SCHEMA grape_event TO grape_u, test_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON grape_event.event TO grape_u, test_u;
GRANT SELECT, INSERT, UPDATE, DELETE ON grape_event.event_claim TO grape_u, test_u;
GRANT USAGE, SELECT ON SEQUENCE grape_event.event_position_seq TO grape_u, test_u;
