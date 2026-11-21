package pg_sqlc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"grape/internal/biz"

	"github.com/jackc/pgx/v5"
	go_event "github.com/jninng/go_event"
	"github.com/jninng/go_event/pgxc"
)

// 知识条目异步摄取的存储边界集成测试（真实 PostgreSQL，未设 GRAPE_TEST_*
// 时跳过）：outbox 复合事务的原子性、消费侧幂等 CAS 与终态回写。索引事件
// 走 go_event 的事务性入队（与生产同一条写路径，schema grape_event 由部署
// 清单 99_goevent.sql 建表）；认领与重试语义由事件库契约测试保证，本层只
// 验证「事件行 + 目录行」的事务边界与 CAS 条件。

// testIndexAppender 是集成测试的索引事件追加面：与生产 eventbus.AppendDocumentIndexEvent
// 同构（go_event TransactionalAppender + 合并键），事件 ID 逐次随机生成。
type testIndexAppender struct {
	store *pgxc.Store
}

func newTestIndexAppender(d *Data) *testIndexAppender {
	return &testIndexAppender{store: pgxc.NewStore(d.Pool(),
		pgxc.WithSchema("grape_event"),
		pgxc.WithMigrateMode(go_event.MigrateVerify),
	)}
}

func (a *testIndexAppender) AppendDocumentIndexEvent(ctx context.Context, tx pgx.Tx, tenantID string, userID, documentID int64) (string, time.Time, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, err
	}
	id := hex.EncodeToString(b[:])
	occurred := time.Now().UTC()
	payload, err := json.Marshal(map[string]any{"tenant_id": tenantID, "user_id": userID, "document_id": documentID})
	if err != nil {
		return "", time.Time{}, err
	}
	if err := a.store.TransactionalAppender.AppendTx(ctx, tx, go_event.RawEnvelope{
		ID:          id,
		Type:        "kb_document.index_requested",
		Payload:     payload,
		Metadata:    map[string]string{"tenant_id": tenantID},
		OccurredAt:  occurred,
		CoalesceKey: "kb_index:" + tenantID + ":" + strconv.FormatInt(documentID, 10),
	}); err != nil {
		return "", time.Time{}, err
	}
	return id, occurred, nil
}

// newTestKnowledgeRepo 构造带真实事件追加面的知识仓储（集成测试共用）。
func newTestKnowledgeRepo(t *testing.T, d *Data) biz.KnowledgeRepo {
	t.Helper()
	return NewKnowledgeRepo(d, newTestIndexAppender(d))
}

// kbIndexFacts 读取目录行的索引事实（事件 ID 与请求时间为 gen 侧原值，
// 测试 CAS 条件用）。
func kbIndexFacts(t *testing.T, d *Data, auth biz.Identity, id int64) (string, time.Time) {
	t.Helper()
	var eventID string
	var requestedAt time.Time
	err := d.IdentityTx(context.Background(), pgAuth(auth), func(s *IdentityTx) error {
		row, err := s.Q().GetKbDocumentByID(context.Background(), id)
		if err != nil {
			return err
		}
		if row.IndexEventID == nil || !row.IndexRequestedAt.Valid {
			t.Fatalf("document %d lacks index facts: %+v", id, row)
		}
		eventID = *row.IndexEventID
		requestedAt = row.IndexRequestedAt.Time
		return nil
	})
	if err != nil {
		t.Fatalf("load index facts: %v", err)
	}
	return eventID, requestedAt
}

// TestKnowledgeRepo_create_document_queues_index_event 验证 outbox 复合
// 事务：目录行与事件行原子同生，目录行进入同步中并写入幂等/时间字段；
// 事件行在提交后可被事件库认领（payload/类型/合并键与载荷事实一致）。
func TestKnowledgeRepo_create_document_queues_index_event(t *testing.T) {
	t.Parallel()
	d := setupTestDB(t)
	repo := newTestKnowledgeRepo(t, d)
	auth := biz.Identity{TenantID: "t-test-01", UserID: 11}
	ctx := context.Background()

	lib, err := repo.CreateLibrary(ctx, auth, knowledgeTestLibrary("outbox 库"))
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	doc, err := repo.CreateDocument(ctx, auth, knowledgeTestDocument(lib.ID, "outbox 条目"))
	if err != nil {
		t.Fatalf("create document: %v", err)
	}
	if doc.IndexState != biz.DocumentIndexSyncing {
		t.Fatalf("fresh document index state = %d, want syncing", doc.IndexState)
	}
	if doc.IndexRequestedAt == nil {
		t.Fatalf("fresh document lacks index_requested_at")
	}

	// 事件行已提交且可认领：类型与合并键按载荷事实落库。
	store := pgxc.NewStore(d.Pool(), pgxc.WithSchema("grape_event"), pgxc.WithMigrateMode(go_event.MigrateVerify))
	result, err := store.Driver.Claim(ctx, go_event.ClaimQuery{
		Type:         "kb_document.index_requested",
		ConsumerType: "grape-knowledge-indexer",
		Lease:        30 * time.Second,
		Limit:        10,
		RetryLimit:   5,
		Now:          time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("claim index events: %v", err)
	}
	coalesce := "kb_index:" + auth.TenantID + ":" + strconv.FormatInt(doc.ID, 10)
	found := false
	for _, lease := range result.Leases {
		if lease.Envelope.CoalesceKey != coalesce {
			continue
		}
		found = true
		var payload struct {
			TenantID   string `json:"tenant_id"`
			UserID     int64  `json:"user_id"`
			DocumentID int64  `json:"document_id"`
		}
		if err := json.Unmarshal(lease.Envelope.Payload, &payload); err != nil {
			t.Fatalf("unmarshal claimed payload: %v", err)
		}
		if payload.TenantID != auth.TenantID || payload.UserID != auth.UserID || payload.DocumentID != doc.ID {
			t.Fatalf("claimed payload = %+v, want operator and document facts", payload)
		}
	}
	if !found {
		t.Fatalf("claimed %d leases, none carries the queued document event", len(result.Leases))
	}
}

// TestKnowledgeRepo_consume_index_cas 验证消费侧幂等 CAS：同事件重试命中、
// 已被更新事件占位的旧事件不命中、成功/失败回写按事件 ID 条件生效。
func TestKnowledgeRepo_consume_index_cas(t *testing.T) {
	t.Parallel()
	d := setupTestDB(t)
	repo := newTestKnowledgeRepo(t, d)
	auth := biz.Identity{TenantID: "t-test-01", UserID: 11}
	ctx := context.Background()

	lib, err := repo.CreateLibrary(ctx, auth, knowledgeTestLibrary("消费 CAS 库"))
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	doc, err := repo.CreateDocument(ctx, auth, knowledgeTestDocument(lib.ID, "消费 CAS 条目"))
	if err != nil {
		t.Fatalf("create document: %v", err)
	}
	eventID, requestedAt := kbIndexFacts(t, d, auth, doc.ID)

	// 同事件重试（Publish 已写入同一事件 ID）：命中。
	begun, err := repo.BeginDocumentIndex(ctx, auth, doc.ID, eventID, requestedAt)
	if err != nil || !begun {
		t.Fatalf("begin with matching event = (%v, %v), want hit", begun, err)
	}

	// 旧事件（不同事件 ID 且请求时间更早）：不命中。
	begun, err = repo.BeginDocumentIndex(ctx, auth, doc.ID, "evt-stale", requestedAt.Add(-time.Second))
	if err != nil {
		t.Fatalf("begin with stale event: %v", err)
	}
	if begun {
		t.Fatalf("stale event begin = true, want miss")
	}

	// 成功回写按事件 ID CAS：同事件命中，置已索引并清空失败原因。
	indexed, err := repo.MarkDocumentIndexed(ctx, auth, doc.ID, "space@v1", eventID)
	if err != nil {
		t.Fatalf("mark indexed: %v", err)
	}
	if indexed.IndexState != biz.DocumentIndexIndexed || indexed.IndexedEmbedder == nil || indexed.IndexError != nil {
		t.Fatalf("indexed document = %+v, want state indexed with error cleared", indexed)
	}

	// 失败回写 CAS：事件 ID 不命中时静默（返回 nil 不报错）。
	if err := repo.MarkDocumentIndexFailed(ctx, auth, doc.ID, "evt-unknown", "boom"); err != nil {
		t.Fatalf("mark failed with stale event = %v, want silent nil", err)
	}

	// 成功后再登记更新事件 → 旧事件的成功回写 CAS 不命中（迟到完成放弃）。
	if _, err := repo.RequestDocumentReindex(ctx, auth, doc.ID); err != nil {
		t.Fatalf("request reindex: %v", err)
	}
	if _, err := repo.MarkDocumentIndexed(ctx, auth, doc.ID, "space@v1", eventID); !errors.Is(err, biz.ErrDocumentIndexStale) {
		t.Fatalf("late mark indexed = %v, want ErrDocumentIndexStale", err)
	}
}
