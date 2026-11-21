package pg_sqlc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"grape/internal/biz"
	"grape/internal/data/pg_sqlc/gen"

	"github.com/jackc/pgx/v5"
)

// IndexEventAppender 在既有业务事务内追加知识条目索引事件（outbox 形态，
// ADR 0012 语义）：事件 INSERT 与业务写共享调用方事务，随事务原子提交/
// 回滚——提交前事件对外不可见，崩溃即整体消失，不存在「目录行已置同步中
// 而事件丢失」的中间态。事件 ID 由实现生成并返回（合并投递要求每次发布
// 新 ID），目录行的幂等/时间字段与事件行同源。实现由 internal/data/eventbus
// （go_event 封装层）提供，经 wire 绑定注入；pgx.Tx 是本包既有基础依赖，
// 不外泄到 biz。
type IndexEventAppender interface {
	AppendDocumentIndexEvent(ctx context.Context, tx pgx.Tx, tenantID string, userID, documentID int64) (eventID string, occurredAt time.Time, err error)
}

// queueIndexEvent 在事务内登记索引事件并回填目录行的同步中状态与幂等/
// 时间字段（发布是权威事实，不做新旧 CAS——新事件必须赢）。
func (r *knowledgeRepo) queueIndexEvent(ctx context.Context, s *IdentityTx, auth biz.Identity, documentID int64) (*gen.KbDocument, error) {
	eventID, occurredAt, err := r.index.AppendDocumentIndexEvent(ctx, s.Tx(), auth.TenantID, auth.UserID, documentID)
	if err != nil {
		return nil, fmt.Errorf("pg_sqlc: append document index event %d: %w", documentID, err)
	}
	row, err := s.Q().QueueKbDocumentIndex(ctx, gen.QueueKbDocumentIndexParams{
		IndexEventID:     &eventID,
		IndexRequestedAt: timeToTS(&occurredAt),
		UpdatedBy:        auth.UserID,
		ID:               documentID,
	})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateDocument 创建条目并在同一事务登记首摄事件：目录行、事件行与
// 同步中状态原子同生，消费侧（biz.HandleDocumentIndex）完成摄取并回写
// 终态。file 条目的原件事实随目录行一次落库，创建后不变——重解析只经
// UpdateDocument 更新解析产物 content 与 content_hash。
func (r *knowledgeRepo) CreateDocument(ctx context.Context, auth biz.Identity, d *biz.KnowledgeDocument) (*biz.KnowledgeDocument, error) {
	var out *biz.KnowledgeDocument
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		row, err := s.Q().InsertKbDocument(ctx, gen.InsertKbDocumentParams{
			ID:          newID(),
			LibraryID:   d.LibraryID,
			Kind:        d.Kind,
			Title:       d.Title,
			Content:     d.Content,
			SourceName:  d.SourceName,
			ContentHash: d.ContentHash,
			FileID:      d.FileID,
			FileName:    d.FileName,
			MimeType:    d.MimeType,
			FileSize:    d.FileSize,
			Status:      int16(d.Status),
			ValidFrom:   timeToTS(d.ValidFrom),
			ValidTo:     timeToTS(d.ValidTo),
			CreatedBy:   auth.UserID,
			UpdatedBy:   auth.UserID,
		})
		if err != nil {
			return err
		}
		queued, err := r.queueIndexEvent(ctx, s, auth, row.ID)
		if err != nil {
			return err
		}
		out = toBizDocument(queued)
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err, biz.ErrDocumentNotFound, biz.ErrDocumentInvalidArgument, biz.ErrDocumentInvalidArgument)
	}
	return out, nil
}

// UpdateDocumentAndQueueIndex 覆盖可变字段并在同一事务登记重摄事件
// （正文变更路径）：先锁目标行，沿用其索引事实（indexed_at/indexed_embedder
// 不经本路径变更，由 MarkDocumentIndexed 单独回写），事件登记后置同步中。
func (r *knowledgeRepo) UpdateDocumentAndQueueIndex(ctx context.Context, auth biz.Identity, d *biz.KnowledgeDocument) (*biz.KnowledgeDocument, error) {
	var out *biz.KnowledgeDocument
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		current, err := s.Q().LockKbDocumentByID(ctx, d.ID)
		if err != nil {
			return err
		}
		if _, err := s.Q().UpdateKbDocument(ctx, gen.UpdateKbDocumentParams{
			Title:           d.Title,
			Content:         d.Content,
			SourceName:      d.SourceName,
			ContentHash:     d.ContentHash,
			Status:          int16(d.Status),
			ValidFrom:       timeToTS(d.ValidFrom),
			ValidTo:         timeToTS(d.ValidTo),
			IndexedAt:       current.IndexedAt,
			IndexedEmbedder: current.IndexedEmbedder,
			UpdatedBy:       auth.UserID,
			ID:              d.ID,
		}); err != nil {
			return err
		}
		queued, err := r.queueIndexEvent(ctx, s, auth, d.ID)
		if err != nil {
			return err
		}
		out = toBizDocument(queued)
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err, biz.ErrDocumentNotFound, biz.ErrDocumentInvalidArgument, biz.ErrDocumentInvalidArgument)
	}
	return out, nil
}

// RequestDocumentReindex 登记重建事件并置同步中状态：存在性锁定（并发
// 防线）后复合「事件登记 + 目录行回填」，返回同步中状态的目录行。
func (r *knowledgeRepo) RequestDocumentReindex(ctx context.Context, auth biz.Identity, id int64) (*biz.KnowledgeDocument, error) {
	var out *biz.KnowledgeDocument
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		if _, err := s.Q().LockKbDocumentByID(ctx, id); err != nil {
			return err
		}
		queued, err := r.queueIndexEvent(ctx, s, auth, id)
		if err != nil {
			return err
		}
		out = toBizDocument(queued)
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err, biz.ErrDocumentNotFound, biz.ErrDocumentInvalidArgument, biz.ErrDocumentInvalidArgument)
	}
	return out, nil
}

// BeginDocumentIndex 消费侧幂等登记：条目仍存在且未被更新事件占位时命中
// （返回 true，目录行置同步中）；旧事件与已删除条目不命中（返回 false，
// 调用方静默放弃）。
func (r *knowledgeRepo) BeginDocumentIndex(ctx context.Context, auth biz.Identity, id int64, eventID string, requestedAt time.Time) (bool, error) {
	var begun bool
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		_, err := s.Q().BeginKbDocumentIndexing(ctx, gen.BeginKbDocumentIndexingParams{
			UpdatedBy:        auth.UserID,
			ID:               id,
			IndexEventID:     &eventID,
			IndexRequestedAt: timeToTS(&requestedAt),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			begun = false
			return nil
		}
		if err != nil {
			return err
		}
		begun = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return begun, nil
}

// MarkDocumentIndexFailed 回写索引失败状态与原因（按事件 ID CAS）：CAS
// 不命中（已被更新事件占位或已删除）静默返回——新事件的处理会覆盖本
// 事件的终态。
func (r *knowledgeRepo) MarkDocumentIndexFailed(ctx context.Context, auth biz.Identity, id int64, eventID string, message string) error {
	return r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		_, err := s.Q().MarkKbDocumentIndexFailed(ctx, gen.MarkKbDocumentIndexFailedParams{
			IndexError:   &message,
			IndexEventID: &eventID,
			UpdatedBy:    auth.UserID,
			ID:           id,
		})
		return err
	})
}

// MarkDocumentIndexed 回写最近一次成功摄取的时间与空间键，并置已索引、
// 清空失败原因。index_event_id 为幂等 CAS：事件 ID 匹配才生效，CAS 不命中
// （已被更新事件占位或已删除）映射 ErrDocumentIndexStale，迟到的完成回写
// 静默放弃。
func (r *knowledgeRepo) MarkDocumentIndexed(ctx context.Context, auth biz.Identity, id int64, embedder string, eventID string) (*biz.KnowledgeDocument, error) {
	var out *biz.KnowledgeDocument
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		row, err := s.Q().MarkKbDocumentIndexed(ctx, gen.MarkKbDocumentIndexedParams{
			IndexedEmbedder: &embedder,
			IndexEventID:    &eventID,
			UpdatedBy:       auth.UserID,
			ID:              id,
		})
		if err != nil {
			return err
		}
		out = toBizDocument(&row)
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, biz.ErrDocumentIndexStale
		}
		return nil, mapStorageError(err, biz.ErrDocumentNotFound, biz.ErrDocumentInvalidArgument, biz.ErrDocumentInvalidArgument)
	}
	return out, nil
}

// GetLibraryByID 租户内直读库行（无库级可见性判定）：事件消费侧取库配置
// 专用，可见性判定在请求现场已完成。
func (r *knowledgeRepo) GetLibraryByID(ctx context.Context, auth biz.Identity, id int64) (*biz.KnowledgeLibrary, error) {
	var out *biz.KnowledgeLibrary
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		row, err := s.Q().GetKbLibraryByID(ctx, id)
		if err != nil {
			return err
		}
		out = toBizLibrary(&row)
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err, biz.ErrLibraryNotFound, biz.ErrLibraryInvalidArgument, biz.ErrLibraryAlreadyExists)
	}
	return out, nil
}

// knowledgeIndexMaintenance 实现 biz.FacilityMaintenance：同步中卡死行的
// 扫尾（事件终态对账 + 超时兜底）。判定与例外见 98_kb_index_sweep.sql
// 文件头——SECURITY DEFINER 函数池直连调用（维护无租户身份，不经事务
// 门面），与会话介质维护同款口径。构造器返回具体类型（wire 聚合点以
// 具体类型区分两个同接口维护面）。
type knowledgeIndexMaintenance struct {
	data *Data
}

var _ biz.FacilityMaintenance = (*knowledgeIndexMaintenance)(nil)

// NewKnowledgeIndexMaintenance 构造知识条目索引状态的维护面。与仓储共享
// 连接池、独立实例。
func NewKnowledgeIndexMaintenance(d *Data) *knowledgeIndexMaintenance {
	return &knowledgeIndexMaintenance{data: d}
}

// Facility 返回设施名。
func (*knowledgeIndexMaintenance) Facility() string { return "postgres" }

// Maintain 执行一轮索引状态扫尾。
func (m *knowledgeIndexMaintenance) Maintain(ctx context.Context) (biz.MaintenanceReport, error) {
	swept, err := gen.New(m.data.db).SweepStaleKbDocumentIndexing(ctx)
	if err != nil {
		return biz.MaintenanceReport{}, fmt.Errorf("pg_sqlc: sweep stale kb document indexing: %w", err)
	}
	report := biz.MaintenanceReport{}
	if swept > 0 {
		report.Actions = append(report.Actions, biz.MaintenanceAction{
			Kind:      "sweep_stale_indexing",
			Target:    "public.kb_document",
			Rows:      swept,
			Performed: true,
		})
	}
	return report, nil
}
