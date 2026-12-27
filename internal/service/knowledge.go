package service

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	knowledgev1 "grape/api/knowledge/v1"
	"grape/internal/biz"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// KnowledgeService 是知识库与条目资源的传输层适配器（LibraryService 与
// DocumentService 共用一个实现）：DTO ↔ DO 转换、动态查询协议转换，委托
// 给 biz 用例，不实现业务规则。
type KnowledgeService struct {
	knowledgev1.UnimplementedLibraryServiceServer
	knowledgev1.UnimplementedDocumentServiceServer
	uc     *biz.KnowledgeUsecase
	search *biz.KnowledgeSearchUsecase
}

// NewKnowledgeService 构造知识库服务。
func NewKnowledgeService(uc *biz.KnowledgeUsecase, search *biz.KnowledgeSearchUsecase) *KnowledgeService {
	return &KnowledgeService{uc: uc, search: search}
}

// CreateLibrary 创建知识库。
func (s *KnowledgeService) CreateLibrary(ctx context.Context, req *knowledgev1.CreateLibraryRequest) (*knowledgev1.CreateLibraryResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetLibrary()
	if in == nil {
		return nil, biz.ErrLibraryInvalidArgument
	}
	out, err := s.uc.CreateLibrary(ctx, auth, &biz.KnowledgeLibrary{
		Status:             normalizeKnowledgeStatus(in.Status),
		Name:               in.GetName(),
		Remark:             optionalString(in.Remark),
		EmbeddingModelKey:  optionalString(in.EmbeddingModelKey),
		ChunkSize:          in.GetChunkSize(),
		ChunkOverlap:       in.GetChunkOverlap(),
		ChunkDelimiter:     in.ChunkDelimiter,
		ContextualChunking: in.GetContextualChunking(),
		ValidFrom:          pbToTimePtr(in.GetValidFrom()),
		ValidTo:            pbToTimePtr(in.GetValidTo()),
	})
	if err != nil {
		return nil, err
	}
	return &knowledgev1.CreateLibraryResponse{Library: toProtoLibrary(out)}, nil
}

// GetLibrary 按 id 查询知识库。
func (s *KnowledgeService) GetLibrary(ctx context.Context, req *knowledgev1.GetLibraryRequest) (*knowledgev1.GetLibraryResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.GetLibrary(ctx, auth, req.GetId())
	if err != nil {
		return nil, err
	}
	return &knowledgev1.GetLibraryResponse{Library: toProtoLibrary(out)}, nil
}

// ListLibraries 按动态查询协议返回一页知识库。
func (s *KnowledgeService) ListLibraries(ctx context.Context, req *knowledgev1.ListLibrariesRequest) (*knowledgev1.ListLibrariesResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	q, err := convertQuery(req.GetQuery(), nil)
	if err != nil {
		return nil, invalidQueryError(biz.ErrLibraryInvalidArgument, err)
	}
	out, err := s.uc.ListLibraries(ctx, auth, q)
	if err != nil {
		return nil, err
	}
	items := make([]*knowledgev1.Library, 0, len(out.Items))
	for _, l := range out.Items {
		items = append(items, toProtoLibrary(l))
	}
	return &knowledgev1.ListLibrariesResponse{
		Items:      items,
		Total:      out.Total,
		HasMore:    out.HasMore,
		NextCursor: out.NextCursor,
		Page:       pageOf(req.GetQuery()),
	}, nil
}

// UpdateLibrary 覆盖知识库可变字段；status 必填。
func (s *KnowledgeService) UpdateLibrary(ctx context.Context, req *knowledgev1.UpdateLibraryRequest) (*knowledgev1.UpdateLibraryResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetLibrary()
	if in == nil || in.Status == nil {
		return nil, biz.ErrLibraryInvalidArgument
	}
	out, err := s.uc.UpdateLibrary(ctx, auth, &biz.KnowledgeLibrary{
		ID:                 in.GetId(),
		Status:             *in.Status,
		Name:               in.GetName(),
		Remark:             optionalString(in.Remark),
		EmbeddingModelKey:  optionalString(in.EmbeddingModelKey),
		ChunkSize:          in.GetChunkSize(),
		ChunkOverlap:       in.GetChunkOverlap(),
		ChunkDelimiter:     in.ChunkDelimiter,
		ContextualChunking: in.GetContextualChunking(),
		ValidFrom:          pbToTimePtr(in.GetValidFrom()),
		ValidTo:            pbToTimePtr(in.GetValidTo()),
	})
	if err != nil {
		return nil, err
	}
	return &knowledgev1.UpdateLibraryResponse{Library: toProtoLibrary(out)}, nil
}

// DeleteLibrary 软删除知识库。
func (s *KnowledgeService) DeleteLibrary(ctx context.Context, req *knowledgev1.DeleteLibraryRequest) (*knowledgev1.DeleteLibraryResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.uc.DeleteLibrary(ctx, auth, req.GetId()); err != nil {
		return nil, err
	}
	return &knowledgev1.DeleteLibraryResponse{}, nil
}

// ListModelOptions 返回知识库可用的模型选项。
func (s *KnowledgeService) ListModelOptions(ctx context.Context, req *knowledgev1.ListModelOptionsRequest) (*knowledgev1.ListModelOptionsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.ListModelOptions(ctx, auth, req.GetKind())
	if err != nil {
		return nil, err
	}
	items := make([]*knowledgev1.ModelOption, 0, len(out))
	for _, m := range out {
		var dimension int32
		if m.Dimension != nil {
			dimension = *m.Dimension
		}
		items = append(items, &knowledgev1.ModelOption{
			ModelKey:  m.ModelKey,
			Name:      m.Name,
			Kind:      m.Kind,
			Dimension: dimension,
			Platform:  m.Platform,
		})
	}
	return &knowledgev1.ListModelOptionsResponse{Items: items}, nil
}

// CreateDocument 创建条目并摄取。
func (s *KnowledgeService) CreateDocument(ctx context.Context, req *knowledgev1.CreateDocumentRequest) (*knowledgev1.CreateDocumentResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetDocument()
	if in == nil {
		return nil, biz.ErrDocumentInvalidArgument
	}
	out, err := s.uc.CreateDocument(ctx, auth, &biz.KnowledgeDocument{
		LibraryID:  in.GetLibraryId(),
		Kind:       in.GetKind(),
		Title:      in.GetTitle(),
		Content:    optionalString(in.Content),
		SourceName: optionalString(in.SourceName),
		Status:     normalizeKnowledgeStatus(in.Status),
		ValidFrom:  pbToTimePtr(in.GetValidFrom()),
		ValidTo:    pbToTimePtr(in.GetValidTo()),
	})
	if err != nil {
		return nil, err
	}
	return &knowledgev1.CreateDocumentResponse{Document: toProtoDocument(out)}, nil
}

// ListDocumentChunks 返回条目的实际分片（按分片序，不分页）。
func (s *KnowledgeService) ListDocumentChunks(ctx context.Context, req *knowledgev1.ListDocumentChunksRequest) (*knowledgev1.ListDocumentChunksResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	chunks, err := s.uc.ListDocumentChunks(ctx, auth, req.GetId())
	if err != nil {
		return nil, documentChunksError(ctx, err)
	}
	items := make([]*knowledgev1.DocumentChunk, 0, len(chunks))
	for _, c := range chunks {
		items = append(items, &knowledgev1.DocumentChunk{
			Index:         int32(c.Index),
			ChunkId:       c.ID,
			Anchor:        c.Anchor,
			Content:       c.Content,
			Embedder:      c.Embedder,
			ContextPrefix: c.ContextPrefix,
		})
	}
	return &knowledgev1.ListDocumentChunksResponse{Items: items, Total: int32(len(items))}, nil
}

// GetDocumentChunk 按切片 ID 反查分片原文与所属条目摘要（条目正文省略，
// 避免大字段重复）。
func (s *KnowledgeService) GetDocumentChunk(ctx context.Context, req *knowledgev1.GetDocumentChunkRequest) (*knowledgev1.GetDocumentChunkResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.GetDocumentChunk(ctx, auth, req.GetChunkId())
	if err != nil {
		return nil, documentChunksError(ctx, err)
	}
	return &knowledgev1.GetDocumentChunkResponse{
		Chunk: &knowledgev1.DocumentChunk{
			Index:         int32(out.Chunk.Index),
			ChunkId:       out.Chunk.ID,
			Anchor:        out.Chunk.Anchor,
			Content:       out.Chunk.Content,
			Embedder:      out.Chunk.Embedder,
			ContextPrefix: out.Chunk.ContextPrefix,
		},
		Document:     toProtoDocumentLite(out.Document),
		SupersededAt: out.SupersededAt,
	}, nil
}

// documentChunksError 映射分片查询错误：已成型的领域错误原样透传；向量
// 设施未启用映射为能力缺失；其余执行故障对外只给固定文案，细节进服务端
// 日志（与知识检索同一口径）。
func documentChunksError(ctx context.Context, err error) error {
	var domain *kratoserrors.Error
	switch {
	case errors.As(err, &domain):
		return err
	case errors.Is(err, biz.ErrVectorStoreDisabled):
		return biz.ErrDocumentChunksUnavailable
	default:
		slog.WarnContext(ctx, "knowledge document chunks failed", slog.Any("error", err))
		return biz.ErrDocumentChunksFailed
	}
}

// GetDocument 按 id 查询条目（含正文）。
func (s *KnowledgeService) GetDocument(ctx context.Context, req *knowledgev1.GetDocumentRequest) (*knowledgev1.GetDocumentResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.GetDocument(ctx, auth, req.GetId())
	if err != nil {
		return nil, err
	}
	return &knowledgev1.GetDocumentResponse{Document: toProtoDocument(out)}, nil
}

// ListDocuments 按动态查询协议返回一页条目（不返回正文）。
func (s *KnowledgeService) ListDocuments(ctx context.Context, req *knowledgev1.ListDocumentsRequest) (*knowledgev1.ListDocumentsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	q, err := convertQuery(req.GetQuery(), nil)
	if err != nil {
		return nil, invalidQueryError(biz.ErrDocumentInvalidArgument, err)
	}
	out, err := s.uc.ListDocuments(ctx, auth, q)
	if err != nil {
		return nil, err
	}
	items := make([]*knowledgev1.Document, 0, len(out.Items))
	for _, d := range out.Items {
		items = append(items, toProtoDocumentLite(d))
	}
	return &knowledgev1.ListDocumentsResponse{
		Items:      items,
		Total:      out.Total,
		HasMore:    out.HasMore,
		NextCursor: out.NextCursor,
		Page:       pageOf(req.GetQuery()),
	}, nil
}

// ListLibraryDocuments 固定分页列出库内条目（不返回正文）。
func (s *KnowledgeService) ListLibraryDocuments(ctx context.Context, req *knowledgev1.ListLibraryDocumentsRequest) (*knowledgev1.ListLibraryDocumentsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	page, pageSize := normalizePage(req.GetPage(), req.GetPageSize())
	offset := int32((page - 1) * pageSize)
	out, err := s.uc.ListDocumentsByLibrary(ctx, auth, req.GetId(), pageSize, offset)
	if err != nil {
		return nil, err
	}
	items := make([]*knowledgev1.Document, 0, len(out.Items))
	for _, d := range out.Items {
		items = append(items, toProtoDocumentLite(d))
	}
	hasMore := int64(offset+int32(len(items))) < out.Total
	return &knowledgev1.ListLibraryDocumentsResponse{
		Items:   items,
		Total:   &out.Total,
		HasMore: hasMore,
		Page:    page,
	}, nil
}

// UpdateDocument 覆盖条目可变字段；正文变更时重新摄取。
func (s *KnowledgeService) UpdateDocument(ctx context.Context, req *knowledgev1.UpdateDocumentRequest) (*knowledgev1.UpdateDocumentResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetDocument()
	if in == nil || in.Status == nil {
		return nil, biz.ErrDocumentInvalidArgument
	}
	out, err := s.uc.UpdateDocument(ctx, auth, &biz.KnowledgeDocument{
		ID:         in.GetId(),
		LibraryID:  in.GetLibraryId(),
		Kind:       in.GetKind(),
		Title:      in.GetTitle(),
		Content:    optionalString(in.Content),
		SourceName: optionalString(in.SourceName),
		Status:     *in.Status,
		ValidFrom:  pbToTimePtr(in.GetValidFrom()),
		ValidTo:    pbToTimePtr(in.GetValidTo()),
	})
	if err != nil {
		return nil, err
	}
	return &knowledgev1.UpdateDocumentResponse{Document: toProtoDocument(out)}, nil
}

// DeleteDocument 软删除条目并清理 chunk。
func (s *KnowledgeService) DeleteDocument(ctx context.Context, req *knowledgev1.DeleteDocumentRequest) (*knowledgev1.DeleteDocumentResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.uc.DeleteDocument(ctx, auth, req.GetId()); err != nil {
		return nil, err
	}
	return &knowledgev1.DeleteDocumentResponse{}, nil
}

// ReindexDocument 重建条目向量。
func (s *KnowledgeService) ReindexDocument(ctx context.Context, req *knowledgev1.ReindexDocumentRequest) (*knowledgev1.ReindexDocumentResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.ReindexDocument(ctx, auth, req.GetId())
	if err != nil {
		return nil, err
	}
	return &knowledgev1.ReindexDocumentResponse{Document: toProtoDocument(out)}, nil
}

// SearchDocuments 在调用方可见的知识库内做向量检索（可见库集合与检索条件
// 由检索用例现场解析；指定不可见库按 404 拒绝）。检索用例返回聚合回包单
// 元（整节/窗口/整文档聚合是 agent 工具面语义），本端点展平各单元的命中
// 块——条目集合即命中切片集合（不含聚合进来的兄弟块），按分数降序稳定排
// 序后逐条映射，形状与聚合前一致；条目集合受回包聚合的来源上限与 token
// 预算约束，可能少于 top_k。
func (s *KnowledgeService) SearchDocuments(ctx context.Context, req *knowledgev1.SearchDocumentsRequest) (*knowledgev1.SearchDocumentsResponse, error) {
	if _, err := authOf(ctx); err != nil {
		return nil, err
	}
	units, err := s.search.Search(ctx, &biz.KnowledgeSearchQuery{
		Query:     req.GetQuery(),
		LibraryID: req.GetLibraryId(),
		TopK:      int(req.GetTopK()),
	})
	if err != nil {
		return nil, knowledgeSearchError(ctx, err)
	}
	hits := make([]*biz.KnowledgeSearchHit, 0, len(units))
	for _, u := range units {
		if u == nil {
			continue
		}
		hits = append(hits, u.Hits...)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	items := make([]*knowledgev1.SearchHit, 0, len(hits))
	for _, h := range hits {
		items = append(items, &knowledgev1.SearchHit{
			ChunkId:    h.DocumentID,
			SourceId:   h.SourceID,
			SourceName: h.SourceName,
			Anchor:     h.Anchor,
			Score:      h.Score,
			Content:    h.Content,
		})
	}
	return &knowledgev1.SearchDocumentsResponse{Items: items, Total: int32(len(items))}, nil
}

// knowledgeSearchError 映射检索错误：已成型的领域错误（入参非法、身份
// 失效）原样透传；嵌入/向量设施未启用映射为能力缺失；其余执行故障对外
// 只给固定文案，底层原因只进服务端日志。
func knowledgeSearchError(ctx context.Context, err error) error {
	var domain *kratoserrors.Error
	switch {
	case errors.As(err, &domain):
		return err
	case errors.Is(err, biz.ErrEmbedderDisabled), errors.Is(err, biz.ErrVectorStoreDisabled):
		return biz.ErrKnowledgeSearchUnavailable
	default:
		slog.WarnContext(ctx, "knowledge search failed", slog.Any("error", err))
		return biz.ErrKnowledgeSearchFailed
	}
}

func toProtoLibrary(l *biz.KnowledgeLibrary) *knowledgev1.Library {
	return &knowledgev1.Library{
		Id:                 l.ID,
		Status:             &l.Status,
		Name:               l.Name,
		Remark:             l.Remark,
		EmbeddingModelKey:  l.EmbeddingModelKey,
		ChunkSize:          l.ChunkSize,
		ChunkOverlap:       l.ChunkOverlap,
		ChunkDelimiter:     l.ChunkDelimiter,
		ContextualChunking: l.ContextualChunking,
		ValidFrom:          tsPBPtr(l.ValidFrom),
		ValidTo:            tsPBPtr(l.ValidTo),
		CreatedBy:          l.CreatedBy,
		UpdatedBy:          l.UpdatedBy,
		CreatedAt:          timestamppb.New(l.CreatedAt),
		UpdatedAt:          tsPBPtr(l.UpdatedAt),
		DeletedAt:          tsPBPtr(l.DeletedAt),
	}
}

func toProtoDocument(d *biz.KnowledgeDocument) *knowledgev1.Document {
	out := toProtoDocumentLite(d)
	out.Content = d.Content
	return out
}

func toProtoDocumentLite(d *biz.KnowledgeDocument) *knowledgev1.Document {
	return &knowledgev1.Document{
		Id:               d.ID,
		LibraryId:        d.LibraryID,
		Kind:             d.Kind,
		Title:            d.Title,
		SourceName:       d.SourceName,
		FileName:         d.FileName,
		MimeType:         d.MimeType,
		FileSize:         d.FileSize,
		Status:           &d.Status,
		ValidFrom:        tsPBPtr(d.ValidFrom),
		ValidTo:          tsPBPtr(d.ValidTo),
		IndexedAt:        tsPBPtr(d.IndexedAt),
		IndexedEmbedder:  d.IndexedEmbedder,
		IndexState:       d.IndexState,
		IndexRequestedAt: tsPBPtr(d.IndexRequestedAt),
		IndexError:       d.IndexError,
		CreatedBy:        d.CreatedBy,
		UpdatedBy:        d.UpdatedBy,
		CreatedAt:        timestamppb.New(d.CreatedAt),
		UpdatedAt:        tsPBPtr(d.UpdatedAt),
		DeletedAt:        tsPBPtr(d.DeletedAt),
	}
}

// normalizeKnowledgeStatus 归一化创建入参状态：optional 缺失映射为未指定
// 哨兵（用例落缺省启用）；显式 0=禁用原样透传。
func normalizeKnowledgeStatus(status *int32) int32 {
	if status == nil {
		return biz.KnowledgeStatusUnspecified
	}
	return *status
}

// pbToTimePtr 转换可空 protobuf 时间戳。
func pbToTimePtr(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}

// normalizePage 归一化固定分页参数：页码缺省 1，页大小缺省 20、上限 200。
func normalizePage(page, pageSize int32) (int32, int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	return page, pageSize
}
