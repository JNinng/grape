package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	knowledgev1 "grape/api/knowledge/v1"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/jninng/sqlc_gen_dynamic/dynq"
)

var (
	// ErrLibraryNotFound 表示目标知识库不存在或不在调用方数据范围内（含跨
	// 租户不可见）；二者不区分，不泄露存在性。检索指定不可见库同样复用本错误。
	ErrLibraryNotFound = kratoserrors.NotFound(knowledgev1.ErrorReason_ERROR_REASON_LIBRARY_NOT_FOUND.String(), "knowledge library not found")
	// ErrLibraryInvalidArgument 表示知识库请求参数非法。
	ErrLibraryInvalidArgument = kratoserrors.BadRequest(knowledgev1.ErrorReason_ERROR_REASON_LIBRARY_INVALID_ARGUMENT.String(), "invalid knowledge library argument")
	// ErrLibraryAlreadyExists 表示租户内未删除库间名称唯一冲突。
	ErrLibraryAlreadyExists = kratoserrors.Conflict(knowledgev1.ErrorReason_ERROR_REASON_LIBRARY_ALREADY_EXISTS.String(), "knowledge library already exists")
	// ErrLibraryHasDocuments 表示库内仍有未删除条目，禁止删除。
	ErrLibraryHasDocuments = kratoserrors.Conflict(knowledgev1.ErrorReason_ERROR_REASON_LIBRARY_HAS_DOCUMENTS.String(), "knowledge library has documents")
	// ErrDocumentNotFound 表示目标条目不存在、跨租户不可见，或所属库不在
	// 调用方数据范围内；三者不区分，不泄露条目存在性。
	ErrDocumentNotFound = kratoserrors.NotFound(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_NOT_FOUND.String(), "knowledge document not found")
	// ErrDocumentInvalidArgument 表示条目请求参数非法。
	ErrDocumentInvalidArgument = kratoserrors.BadRequest(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_INVALID_ARGUMENT.String(), "invalid knowledge document argument")
	// ErrDocumentKindUnsupported 表示创建接口只接受 text / markdown / file
	// 条目。file 经 kind 门后仍须持有原件事实（file_id / file_name /
	// mime_type），直填正文的创建路径没有这些事实，由入参校验拒绝——
	// 文件条目的唯一摄取入口是上传端点（UploadDocument）。
	ErrDocumentKindUnsupported = kratoserrors.BadRequest(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_KIND_UNSUPPORTED.String(), "only text, markdown and file documents are supported")
	// ErrDocumentIndexFailed 表示摄取/重建索引失败。
	ErrDocumentIndexFailed = kratoserrors.InternalServer(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_INDEX_FAILED.String(), "knowledge document indexing failed")
	// ErrDocumentChunksUnavailable 表示分片查询能力缺失（向量设施未启用）。
	ErrDocumentChunksUnavailable = kratoserrors.ServiceUnavailable(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_CHUNKS_UNAVAILABLE.String(), "knowledge document chunks unavailable")
	// ErrDocumentChunksFailed 表示分片查询执行失败（细节只进服务端日志）。
	ErrDocumentChunksFailed = kratoserrors.InternalServer(knowledgev1.ErrorReason_ERROR_REASON_DOCUMENT_CHUNKS_FAILED.String(), "knowledge document chunks failed")
)

// 知识库与条目状态取值（与存储层 status 对齐）。
const (
	KnowledgeStatusDisabled    int32 = 0
	KnowledgeStatusEnabled     int32 = 1
	KnowledgeStatusUnspecified int32 = -1
)

// 条目 kind 取值（与存储层 kb_document_kind_chk、摄取管线 DocumentKind*
// 对齐）。file 的摄取入口是上传端点（UploadDocument），直填正文创建须
// 自带原件事实。
const (
	DocumentKindText     = "text"
	DocumentKindMarkdown = "markdown"
	DocumentKindFile     = "file"
)

// 有效期缺省边界：无限期失效时间写 253402300799（9999-12-31T23:59:59Z），
// 作为 chunk metadata 有效期的无界哨兵（消费点见 effectiveChunkMetadata）。
const unixInfinite = int64(253402300799)

// KnowledgeLibrary 是知识库领域模型。ChunkDelimiter 是切分区分串：写入
// 侧 nil 表示未设置（创建落缺省区分串、更新保持原值），空串表示关闭
// 区分串切分；读出恒非 nil。ContextualChunking 是上下文检索开关：开启后
// 摄取为每块生成上下文前缀（只影响向量输入），对条目重建索引后生效。
type KnowledgeLibrary struct {
	ID                 int64
	Status             int32
	Name               string
	Remark             *string
	EmbeddingModelKey  *string
	ChunkSize          int32
	ChunkOverlap       int32
	ChunkDelimiter     *string
	ContextualChunking bool
	ValidFrom          *time.Time
	ValidTo            *time.Time
	CreatedBy          int64
	UpdatedBy          int64
	CreatedAt          time.Time
	UpdatedAt          *time.Time
	DeletedAt          *time.Time
}

// KnowledgeLibraryList 是知识库动态列表信封。
type KnowledgeLibraryList struct {
	Items      []*KnowledgeLibrary
	Total      *int64
	HasMore    bool
	NextCursor string
}

// KnowledgeDocument 是知识条目领域模型。Content 在列表响应中可以为空
// （data 层按调用方形态回填；file 条目解析成功前为空），ContentHash 不
// 对外暴露。File* 四件是 kind=file 的原件事实（创建后不变，重解析只改
// 解析产物 content 与 content_hash）：FileName 保留上传原名、MimeType 存
// 内容嗅探结果、FileID 引用本租户介质行（用例校验）、FileSize 为原件
// 字节数。索引事实四件承载异步摄取的进展：IndexState（0 未索引 / 1
// 同步中 / 2 已索引 / 3 失败）、IndexRequestedAt（最近一次请求时刻）、
// IndexError（失败原因）、IndexedAt/IndexedEmbedder（最近一次成功事实）。
type KnowledgeDocument struct {
	ID               int64
	LibraryID        int64
	Kind             string
	Title            string
	Content          *string
	SourceName       *string
	ContentHash      *string
	FileID           *int64
	FileName         *string
	MimeType         *string
	FileSize         *int64
	Status           int32
	ValidFrom        *time.Time
	ValidTo          *time.Time
	IndexedAt        *time.Time
	IndexedEmbedder  *string
	IndexState       int32
	IndexRequestedAt *time.Time
	IndexError       *string
	CreatedBy        int64
	UpdatedBy        int64
	CreatedAt        time.Time
	UpdatedAt        *time.Time
	DeletedAt        *time.Time
}

// 条目索引状态取值（与存储层 kb_document_index_state_chk 对齐）。
const (
	// DocumentIndexNone 表示未索引（历史行与摄取前状态）。
	DocumentIndexNone int32 = 0
	// DocumentIndexSyncing 表示同步中（索引事件已登记，待消费或消费中）。
	DocumentIndexSyncing int32 = 1
	// DocumentIndexIndexed 表示已索引（最近一次摄取成功）。
	DocumentIndexIndexed int32 = 2
	// DocumentIndexFailed 表示索引失败（原因在 IndexError）。
	DocumentIndexFailed int32 = 3
)

// KnowledgeDocumentList 是条目动态列表信封。
type KnowledgeDocumentList struct {
	Items      []*KnowledgeDocument
	Total      *int64
	HasMore    bool
	NextCursor string
}

// KnowledgeDocumentPage 是库内条目固定分页结果。
type KnowledgeDocumentPage struct {
	Items []*KnowledgeDocument
	Total int64
}

// KnowledgeRepo 是知识库与条目的仓储接口。两者都是租户表，租户边界由
// RLS 承担，kb_library 的租户内可见性由 @scope / 单行判定强制；动态 List
// 消费 dynq 协议。更新路径先锁定目标行再写入。索引已异步化：CreateDocument
// 在同一事务内登记首摄事件（outbox），UpdateDocumentAndQueueIndex /
// RequestDocumentReindex 为「业务写 + 事件登记」复合事务，消费侧三方法
// （BeginDocumentIndex / MarkDocumentIndexed / MarkDocumentIndexFailed）
// 以事件 ID 为幂等 CAS 键。
type KnowledgeRepo interface {
	GetLibrary(ctx context.Context, auth Identity, id int64) (*KnowledgeLibrary, error)
	// GetLibraryByID 租户内直读库行（不做库级可见性判定）：消费侧以载荷
	// 身份取库配置（切分参数/嵌入模型键）专用——可见性判定在请求现场
	// 已完成，消费重判会让失去可见性的历史请求永久重试。
	GetLibraryByID(ctx context.Context, auth Identity, id int64) (*KnowledgeLibrary, error)
	ListLibraries(ctx context.Context, auth Identity, q *dynq.Query) (*KnowledgeLibraryList, error)
	ListVisibleLibraries(ctx context.Context, auth Identity) ([]*KnowledgeLibrary, error)
	CreateLibrary(ctx context.Context, auth Identity, l *KnowledgeLibrary) (*KnowledgeLibrary, error)
	UpdateLibrary(ctx context.Context, auth Identity, l *KnowledgeLibrary) (*KnowledgeLibrary, error)
	SoftDeleteLibrary(ctx context.Context, auth Identity, id int64) error
	CountDocumentsByLibrary(ctx context.Context, auth Identity, libraryID int64) (int64, error)

	GetDocument(ctx context.Context, auth Identity, id int64) (*KnowledgeDocument, error)
	ListDocuments(ctx context.Context, auth Identity, q *dynq.Query) (*KnowledgeDocumentList, error)
	ListDocumentsByLibrary(ctx context.Context, auth Identity, libraryID int64, limit, offset int32) (*KnowledgeDocumentPage, error)
	// CreateDocument 插入条目并在同一事务登记首摄事件（outbox 原子）。
	CreateDocument(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error)
	UpdateDocument(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error)
	// UpdateDocumentAndQueueIndex 覆盖条目并在同一事务登记重摄事件
	// （正文变更路径）。
	UpdateDocumentAndQueueIndex(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error)
	// RequestDocumentReindex 登记重建事件并置同步中状态（复合事务）。
	RequestDocumentReindex(ctx context.Context, auth Identity, id int64) (*KnowledgeDocument, error)
	// BeginDocumentIndex 消费侧幂等登记：条目仍存在且未被更新事件占位时
	// 命中返回 true；旧事件（已被更新事件占位）与已删除条目返回 false，
	// 调用方静默放弃。
	BeginDocumentIndex(ctx context.Context, auth Identity, id int64, eventID string, requestedAt time.Time) (bool, error)
	// MarkDocumentIndexed 回写最近一次成功摄取事实并置已索引；CAS 不命中
	// （已被更新事件占位）返回 ErrDocumentIndexStale。
	MarkDocumentIndexed(ctx context.Context, auth Identity, id int64, embedder string, eventID string) (*KnowledgeDocument, error)
	// MarkDocumentIndexFailed 回写索引失败状态与原因（按事件 ID CAS）；
	// CAS 不命中静默返回（新事件接管终态回写）。
	MarkDocumentIndexFailed(ctx context.Context, auth Identity, id int64, eventID string, message string) error
	SoftDeleteDocument(ctx context.Context, auth Identity, id int64) error
}

// ErrDocumentIndexStale 表示索引终态回写的幂等 CAS 未命中（行已被更新的
// 事件占位或已删除）：迟到的回写静默放弃，不视为错误。
var ErrDocumentIndexStale = errors.New("biz: document index writeback superseded")

// KnowledgeUsecase 是知识库与条目用例：目录校验、切分/向量化编排、
// 状态与有效期同步进 chunk metadata、删除清理。files / objects / parser
// 是文件摄取（kind=file）依赖：text / markdown 链路不触达，可为 nil
// （文件路径运行时 fail-closed），生产装配恒齐备。
type KnowledgeUsecase struct {
	repo    KnowledgeRepo
	models  ModelRepo
	store   VectorStore
	ingest  *DocumentUsecase
	files   KnowledgeFileRepo
	objects ObjectStore
	parser  FileParser
}

// NewKnowledgeUsecase 构造知识库用例。files / objects / parser 为文件摄取
// 依赖（介质仓储、对象存储、解析器），见结构注释。
func NewKnowledgeUsecase(repo KnowledgeRepo, models ModelRepo, store VectorStore, ingest *DocumentUsecase, files KnowledgeFileRepo, objects ObjectStore, parser FileParser) *KnowledgeUsecase {
	return &KnowledgeUsecase{repo: repo, models: models, store: store, ingest: ingest, files: files, objects: objects, parser: parser}
}

// GetLibrary 按 id 查询知识库。
func (uc *KnowledgeUsecase) GetLibrary(ctx context.Context, auth Identity, id int64) (*KnowledgeLibrary, error) {
	if id <= 0 {
		return nil, ErrLibraryInvalidArgument
	}
	return uc.repo.GetLibrary(ctx, auth, id)
}

// ListLibraries 动态列出租户内知识库。
func (uc *KnowledgeUsecase) ListLibraries(ctx context.Context, auth Identity, q *dynq.Query) (*KnowledgeLibraryList, error) {
	return uc.repo.ListLibraries(ctx, auth, q)
}

// VisibleLibraries 返回调用方数据范围内可见的未软删知识库（不分页）。
// 这是可见库集合的单一解析点：检索用例按检索现场调用（结果不缓存，
// 权限运行时可变），agent 列库工具与检索过滤共用同一结果。
func (uc *KnowledgeUsecase) VisibleLibraries(ctx context.Context, auth Identity) ([]*KnowledgeLibrary, error) {
	return uc.repo.ListVisibleLibraries(ctx, auth)
}

// ListModelOptions 返回知识库可用的模型选项（权限码由入口层把守）。
func (uc *KnowledgeUsecase) ListModelOptions(ctx context.Context, auth Identity, kind string) ([]*ModelCfg, error) {
	kind = strings.TrimSpace(kind)
	if kind != "" && kind != ModelKindText && kind != ModelKindEmbedding {
		return nil, kratoserrors.BadRequest(knowledgev1.ErrorReason_ERROR_REASON_MODEL_OPTION_INVALID_ARGUMENT.String(), "invalid model option kind")
	}
	return uc.models.ListModelOptions(ctx, auth, kind)
}

// CreateLibrary 创建知识库：校验名称/切分参数/有效期/嵌入模型键。
func (uc *KnowledgeUsecase) CreateLibrary(ctx context.Context, auth Identity, l *KnowledgeLibrary) (*KnowledgeLibrary, error) {
	if err := uc.validateLibrary(ctx, auth, l, false); err != nil {
		return nil, err
	}
	if l.Status == KnowledgeStatusUnspecified {
		l.Status = KnowledgeStatusEnabled
	}
	normalizeChunking(l)
	return uc.repo.CreateLibrary(ctx, auth, l)
}

// UpdateLibrary 覆盖知识库可变字段，并把新状态/有效期同步到库内全部
// 条目的 chunk metadata（不重新嵌入）。同步失败使本次更新失败。未携带
// 区分串时保持原值（不隐式改变存量库的切分行为）。可见性判定前置：
// 不可见库不得进入任何副作用（chunk metadata 同步），与「不可见即 404」
// 同一语义。
func (uc *KnowledgeUsecase) UpdateLibrary(ctx context.Context, auth Identity, l *KnowledgeLibrary) (*KnowledgeLibrary, error) {
	if l == nil || l.ID <= 0 {
		return nil, ErrLibraryInvalidArgument
	}
	if err := uc.validateLibrary(ctx, auth, l, true); err != nil {
		return nil, err
	}
	// 先判可见（不可见与不存在统一 404），再做 chunk 同步等副作用；
	// 仓储 UpdateLibrary 的写前锁定保留为并发防线。
	existing, err := uc.repo.GetLibrary(ctx, auth, l.ID)
	if err != nil {
		return nil, err
	}
	if l.ChunkDelimiter == nil {
		l.ChunkDelimiter = existing.ChunkDelimiter
	}
	normalizeChunking(l)
	if err := uc.syncLibraryChunks(ctx, auth, l); err != nil {
		return nil, err
	}
	return uc.repo.UpdateLibrary(ctx, auth, l)
}

// DeleteLibrary 软删除知识库：存在未删除条目时拒绝；无条目时清理库内
// 全部 chunk（含残留）后软删。可见性判定前置：不可见库的计数与清理都不
// 执行，避免用 409/404 差异探测存在性、也避免越权清理 chunk。
func (uc *KnowledgeUsecase) DeleteLibrary(ctx context.Context, auth Identity, id int64) error {
	if id <= 0 {
		return ErrLibraryInvalidArgument
	}
	if _, err := uc.repo.GetLibrary(ctx, auth, id); err != nil {
		return err
	}
	count, err := uc.repo.CountDocumentsByLibrary(ctx, auth, id)
	if err != nil {
		return err
	}
	if count > 0 {
		return ErrLibraryHasDocuments
	}
	if _, err := uc.store.DeleteByFilter(ctx, &VectorFilter{Conditions: []MetadataCondition{
		{Key: "kb_id", Op: VectorMetadataEq, Values: []any{idString(id)}},
	}}); err != nil {
		return fmt.Errorf("biz: clear chunks of library %d: %w", id, err)
	}
	return uc.repo.SoftDeleteLibrary(ctx, auth, id)
}

// KnowledgeChunk 是条目在向量存储中的一个实际分片：Index 为原文顺序，
// Anchor 与 Content 取自切片元数据与正文，Embedder 是落库时的嵌入空间，
// ContextPrefix 是摄取时拼入该块向量输入并随 metadata 落库的上下文前缀
// （未开启/生成降级/重建前的存量分片为空）。
type KnowledgeChunk struct {
	ID            string
	Index         int
	Anchor        string
	Content       string
	Embedder      string
	ContextPrefix string
}

// ListDocumentChunks 返回条目的实际分片（按分片序），供管理页核对切分
// 结果。条目不存在或所属库不可见按 NotFound 拒绝；分片只经 VectorStore
// 枚举——切分实现与存量数据可能不一致（改过区分串/切分参数而未重建），
// 回放切分算法得到的不是「实际」分片。设施未启用的错误原样透传，不降级
// 为空列表。
func (uc *KnowledgeUsecase) ListDocumentChunks(ctx context.Context, auth Identity, id int64) ([]*KnowledgeChunk, error) {
	if id <= 0 {
		return nil, ErrDocumentInvalidArgument
	}
	if _, err := uc.GetDocument(ctx, auth, id); err != nil {
		return nil, err
	}
	// 管理页只核对现行分片：重摄淘汰的历史行（superseded）在保留期内仍
	// 可经留痕行反查，但不属于「实际切分结果」。
	docs, err := uc.store.List(ctx, &VectorFilter{Conditions: []MetadataCondition{
		{Key: "document_id", Op: VectorMetadataEq, Values: []any{idString(id)}},
		{Key: VectorMetadataSupersededAt, Op: VectorMetadataIsNull},
	}})
	if err != nil {
		return nil, fmt.Errorf("biz: list chunks of document %d: %w", id, err)
	}
	chunks := make([]*KnowledgeChunk, 0, len(docs))
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		chunks = append(chunks, &KnowledgeChunk{
			ID:            doc.ID,
			Index:         chunkIndexOf(doc.ID, doc.Metadata),
			Anchor:        metadataText(doc.Metadata, "anchor"),
			Content:       doc.Content,
			Embedder:      doc.Embedder,
			ContextPrefix: metadataText(doc.Metadata, "context_prefix"),
		})
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		if chunks[i].Index != chunks[j].Index {
			return chunks[i].Index < chunks[j].Index
		}
		return chunks[i].ID < chunks[j].ID
	})
	return chunks, nil
}

// KnowledgeDocumentChunkDetail 是单个分片反查的结果：分片明细（原文/
// 序号/锚点/嵌入空间）、所属条目摘要与退役标记（RFC3339，空为现行）。
type KnowledgeDocumentChunkDetail struct {
	Chunk        *KnowledgeChunk
	Document     *KnowledgeDocument
	SupersededAt string
}

// GetDocumentChunk 按切片 ID 反查分片原文与所属条目摘要。分片可能已被重摄
// 淘汰（保留期内仍可反查），走 store.Get 点查而非现行分片枚举；鉴权沿用
// 条目读口径——先以 GetDocument 判来源条目可见性，再校验切片 metadata 的
// document_id 与解析来源一致（防越权）；不一致统一 NotFound，设施未启用
// 原样透传（入口层映射为能力缺失）。
func (uc *KnowledgeUsecase) GetDocumentChunk(ctx context.Context, auth Identity, chunkID string) (*KnowledgeDocumentChunkDetail, error) {
	chunkID = strings.TrimSpace(chunkID)
	sourceID, err := chunkSourceID(chunkID)
	if err != nil {
		return nil, ErrDocumentInvalidArgument
	}
	doc, err := uc.GetDocument(ctx, auth, sourceID)
	if err != nil {
		return nil, err
	}
	stored, err := uc.store.Get(ctx, chunkID)
	if err != nil {
		if errors.Is(err, ErrVectorDocNotFound) {
			return nil, ErrDocumentNotFound
		}
		return nil, fmt.Errorf("biz: get chunk %q: %w", chunkID, err)
	}
	if stored == nil || metadataText(stored.Metadata, "document_id") != idString(sourceID) {
		return nil, ErrDocumentNotFound
	}
	return &KnowledgeDocumentChunkDetail{
		Chunk: &KnowledgeChunk{
			ID:            stored.ID,
			Index:         chunkIndexOf(stored.ID, stored.Metadata),
			Anchor:        metadataText(stored.Metadata, "anchor"),
			Content:       stored.Content,
			Embedder:      stored.Embedder,
			ContextPrefix: metadataText(stored.Metadata, "context_prefix"),
		},
		Document:     doc,
		SupersededAt: metadataText(stored.Metadata, VectorMetadataSupersededAt),
	}, nil
}

// chunkSourceID 从切片 ID 解析来源条目 ID：支持现行形态
// "<source_id>#<index>#<hash8>" 与历史形态 "<source_id>#<index>"。来源必须
// 是正整数，序号必须是非负整数，现行形态的哈希段必须是 8 位十六进制；
// 形状不符返回错误（调用方映射为 ErrDocumentInvalidArgument）。
func chunkSourceID(chunkID string) (int64, error) {
	at := strings.IndexByte(chunkID, '#')
	if at <= 0 {
		return 0, fmt.Errorf("biz: chunk id %q lacks source segment", chunkID)
	}
	source, err := strconv.ParseInt(chunkID[:at], 10, 64)
	if err != nil || source <= 0 {
		return 0, fmt.Errorf("biz: chunk id %q has invalid source segment", chunkID)
	}
	rest := chunkID[at+1:]
	indexPart := rest
	if sep := strings.IndexByte(rest, '#'); sep >= 0 {
		indexPart = rest[:sep]
		if !isChunkHash(rest[sep+1:]) {
			return 0, fmt.Errorf("biz: chunk id %q has invalid hash segment", chunkID)
		}
	}
	if index, err := strconv.Atoi(indexPart); err != nil || index < 0 {
		return 0, fmt.Errorf("biz: chunk id %q has invalid index segment", chunkID)
	}
	return source, nil
}

// chunkIndexOf 取分片序号：切片 ID 是摄取侧确定性派生的结果，优先采用。
// 现行形态 "<sourceID>#<index>#<hash8>"（末段是 8 位十六进制哈希）取倒数
// 第二段，历史形态 "<sourceID>#<index>" 取末段；形状不符时回落 metadata
// 的 chunk_index。
func chunkIndexOf(id string, metadata map[string]any) int {
	if at := strings.LastIndex(id, "#"); at >= 0 {
		suffix := id[at+1:]
		if isChunkHash(suffix) {
			if prev := strings.LastIndex(id[:at], "#"); prev >= 0 {
				if index, err := strconv.Atoi(id[prev+1 : at]); err == nil {
					return index
				}
			}
		} else if index, err := strconv.Atoi(suffix); err == nil {
			return index
		}
	}
	switch v := metadata["chunk_index"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if index, err := strconv.Atoi(v); err == nil {
			return index
		}
	}
	return 0
}

// isChunkHash 判定切片 ID 末段是否为现行形态的 8 位十六进制内容哈希
// （chunkID 取 sha256 前 4 字节的 %x 渲染）。
func isChunkHash(suffix string) bool {
	if len(suffix) != 8 {
		return false
	}
	for _, r := range suffix {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// GetDocument 按 id 查询条目；条目不存在或所属库不在调用方数据范围内统一
// 返回 ErrDocumentNotFound（不泄露条目存在性）。
func (uc *KnowledgeUsecase) GetDocument(ctx context.Context, auth Identity, id int64) (*KnowledgeDocument, error) {
	if id <= 0 {
		return nil, ErrDocumentInvalidArgument
	}
	doc, err := uc.repo.GetDocument(ctx, auth, id)
	if err != nil {
		return nil, err
	}
	if _, err := uc.documentLibrary(ctx, auth, doc.LibraryID); err != nil {
		return nil, err
	}
	return doc, nil
}

// documentLibrary 读取条目所属库，并把「库不可见」统一映射为
// ErrDocumentNotFound：条目读面不区分「条目不存在」与「所属库不可见」，
// 避免用条目 ID 探测不可见库。
func (uc *KnowledgeUsecase) documentLibrary(ctx context.Context, auth Identity, libraryID int64) (*KnowledgeLibrary, error) {
	lib, err := uc.repo.GetLibrary(ctx, auth, libraryID)
	if err != nil {
		if errors.Is(err, ErrLibraryNotFound) {
			return nil, ErrDocumentNotFound
		}
		return nil, err
	}
	return lib, nil
}

// ListDocuments 动态列出租户内条目（列表形态不返回正文）。
func (uc *KnowledgeUsecase) ListDocuments(ctx context.Context, auth Identity, q *dynq.Query) (*KnowledgeDocumentList, error) {
	return uc.repo.ListDocuments(ctx, auth, q)
}

// ListDocumentsByLibrary 固定分页列出库内条目。
func (uc *KnowledgeUsecase) ListDocumentsByLibrary(ctx context.Context, auth Identity, libraryID int64, limit, offset int32) (*KnowledgeDocumentPage, error) {
	if libraryID <= 0 {
		return nil, ErrDocumentInvalidArgument
	}
	if _, err := uc.repo.GetLibrary(ctx, auth, libraryID); err != nil {
		return nil, err
	}
	return uc.repo.ListDocumentsByLibrary(ctx, auth, libraryID, limit, offset)
}

// CreateDocument 创建条目并登记首摄事件：目录行与索引事件在同一事务内
// 原子落库（outbox），返回的条目处于同步中状态；摄取由事件消费侧完成，
// 完成后回写 indexed_at/indexed_embedder 与已索引状态，失败回写失败原因
// （事件重试由事件设施承担）。摄取失败时目录行保留，管理页可重建索引。
// kind 缺省 text；file 经上传端点摄取（UploadDocument），直填正文的创建
// 因无原件事实被入参校验拒绝。
func (uc *KnowledgeUsecase) CreateDocument(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error) {
	if d == nil {
		return nil, ErrDocumentInvalidArgument
	}
	switch d.Kind {
	case "", DocumentKindText, DocumentKindMarkdown, DocumentKindFile:
	default:
		return nil, ErrDocumentKindUnsupported
	}
	if d.Kind == "" {
		d.Kind = DocumentKindText
	}
	_, created, err := uc.createDocumentRow(ctx, auth, d)
	if err != nil {
		return nil, err
	}
	return created, nil
}

// createDocumentRow 落目录行：入参校验、库可见性判定、状态缺省、正文
// 摘要与插入。file 条目的 Content 允许为空（解析成功前留痕）。
func (uc *KnowledgeUsecase) createDocumentRow(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeLibrary, *KnowledgeDocument, error) {
	if err := validateDocument(d, false); err != nil {
		return nil, nil, err
	}
	lib, err := uc.repo.GetLibrary(ctx, auth, d.LibraryID)
	if err != nil {
		return nil, nil, err
	}
	created, err := uc.insertDocumentRow(ctx, auth, d)
	if err != nil {
		return nil, nil, err
	}
	return lib, created, nil
}

// insertDocumentRow 插入已校验的目录行：状态缺省、正文摘要与插入。
// UploadDocument 在介质成立前已完成同一入参校验与库可见性判定（失败
// 不留任何落库副作用），经本入口复用插入面，不重复调用 validateDocument
// 与 GetLibrary。
func (uc *KnowledgeUsecase) insertDocumentRow(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error) {
	if d.Status == KnowledgeStatusUnspecified {
		d.Status = KnowledgeStatusEnabled
	}
	d.ContentHash = hashContent(d.Content)
	return uc.repo.CreateDocument(ctx, auth, d)
}

// UpdateDocument 覆盖条目可变字段：正文变更时重新摄取；仅状态/有效期
// 变更时同步 chunk metadata（不重嵌）。library_id 与 kind 不可变。可见性
// 判定紧跟取行：不可见库统一 ErrDocumentNotFound，先于请求字段校验，
// 避免用 400/404 差异探测不可见库中的条目。
func (uc *KnowledgeUsecase) UpdateDocument(ctx context.Context, auth Identity, d *KnowledgeDocument) (*KnowledgeDocument, error) {
	if d == nil || d.ID <= 0 {
		return nil, ErrDocumentInvalidArgument
	}
	existing, err := uc.repo.GetDocument(ctx, auth, d.ID)
	if err != nil {
		return nil, err
	}
	lib, err := uc.documentLibrary(ctx, auth, existing.LibraryID)
	if err != nil {
		return nil, err
	}
	if d.LibraryID == 0 {
		d.LibraryID = existing.LibraryID
	}
	if d.LibraryID != existing.LibraryID {
		return nil, ErrDocumentInvalidArgument
	}
	if d.Kind != "" && d.Kind != existing.Kind {
		return nil, ErrDocumentInvalidArgument
	}
	d.Kind = existing.Kind
	// 未携带正文/标题时按不变处理（状态/有效期变更不要求重传正文）。
	if d.Content == nil {
		d.Content = existing.Content
	}
	if strings.TrimSpace(d.Title) == "" {
		d.Title = existing.Title
	}
	// 原件事实随 kind 不可变：更新入参不携带时从现存行回填（file 条目的
	// 重解析只经本路径更新解析产物 content 与 content_hash）。
	if d.FileID == nil {
		d.FileID = existing.FileID
	}
	if d.FileName == nil {
		d.FileName = existing.FileName
	}
	if d.MimeType == nil {
		d.MimeType = existing.MimeType
	}
	if d.FileSize == nil {
		d.FileSize = existing.FileSize
	}
	if err := validateDocument(d, true); err != nil {
		return nil, err
	}
	newHash := hashContent(d.Content)
	contentChanged := contentChanged(existing.ContentHash, newHash)
	d.ContentHash = newHash

	if contentChanged {
		// 正文变更即重新摄取（异步）：覆盖目录行并在同一事务登记重摄事件，
		// 摄取由事件消费侧完成。kind=file 的重摄走重解析（消费侧按 kind
		// 分派），与原同步链路的 reindex 分派一致。
		return uc.repo.UpdateDocumentAndQueueIndex(ctx, auth, d)
	}

	// 仅状态/有效期变更：先把新值同步进 chunk metadata，再写目录行；
	// 同步失败使本次更新失败，避免「目录停用但检索仍命中」。
	patch := effectiveChunkMetadata(lib, d)
	if _, err := uc.store.UpdateMetadata(ctx, &VectorFilter{Conditions: []MetadataCondition{
		{Key: "document_id", Op: VectorMetadataEq, Values: []any{idString(d.ID)}},
	}}, patch); err != nil {
		return nil, fmt.Errorf("biz: sync chunk metadata of document %d: %w", d.ID, err)
	}
	return uc.repo.UpdateDocument(ctx, auth, d)
}

// DeleteDocument 软删除条目并清理其 chunk（chunk 先删，避免残留可检索行）；
// 条目不存在或所属库不可见统一 NotFound。file 条目随宿主软删介质行并
// 尽力删除 OSS 对象：宿主已下线，介质清理失败只记日志，不影响删除结论
// （悬挂介质行与对象由运维清理）。
func (uc *KnowledgeUsecase) DeleteDocument(ctx context.Context, auth Identity, id int64) error {
	if id <= 0 {
		return ErrDocumentInvalidArgument
	}
	doc, err := uc.GetDocument(ctx, auth, id)
	if err != nil {
		return err
	}
	if _, err := uc.store.DeleteByFilter(ctx, &VectorFilter{Conditions: []MetadataCondition{
		{Key: "document_id", Op: VectorMetadataEq, Values: []any{idString(id)}},
	}}); err != nil {
		return fmt.Errorf("biz: clear chunks of document %d: %w", id, err)
	}
	if err := uc.repo.SoftDeleteDocument(ctx, auth, id); err != nil {
		return err
	}
	if doc.FileID != nil && uc.files != nil {
		if file, err := uc.files.GetFile(ctx, auth, *doc.FileID); err != nil {
			slog.WarnContext(ctx, "knowledge file media lookup failed on document delete",
				slog.Int64("document_id", id),
				slog.Int64("file_id", *doc.FileID),
				slog.Any("error", err))
		} else {
			uc.cleanupMedia(ctx, auth, file, "document deleted")
		}
	}
	return nil
}

// ReindexDocument 重建条目向量（异步）：校验可见性与正文事实后登记重建
// 事件并置同步中状态，摄取由事件消费侧按当前正文与库配置完成。校验保留
// 同步语义：条目不存在或所属库不可见统一 ErrDocumentNotFound，text/markdown
// 空正文按入参非法拒绝——发布现场即拒绝，不让坏请求流到消费侧重试。
func (uc *KnowledgeUsecase) ReindexDocument(ctx context.Context, auth Identity, id int64) (*KnowledgeDocument, error) {
	if id <= 0 {
		return nil, ErrDocumentInvalidArgument
	}
	doc, err := uc.repo.GetDocument(ctx, auth, id)
	if err != nil {
		return nil, err
	}
	if _, err := uc.documentLibrary(ctx, auth, doc.LibraryID); err != nil {
		return nil, err
	}
	if doc.Kind != DocumentKindFile && (doc.Content == nil || strings.TrimSpace(*doc.Content) == "") {
		return nil, ErrDocumentInvalidArgument
	}
	return uc.repo.RequestDocumentReindex(ctx, auth, id)
}

// HandleDocumentIndex 消费知识条目索引请求（DocumentIndexHandler）：以事件
// 载荷重建操作者身份，幂等登记后执行摄取管线并回写终态。旧事件（已被更新
// 事件占位）与已删除条目静默放弃；失败回写 index_error 后返回错误，由事件
// 设施按订阅重试策略重投。kind=file 的摄取走重解析（原件现场解析产正文
// 后摄取，上传与重建共用该语义），text/markdown 直接摄取现行正文。
func (uc *KnowledgeUsecase) HandleDocumentIndex(ctx context.Context, req DocumentIndexRequest) error {
	auth := Identity{TenantID: req.TenantID, UserID: req.UserID}
	// 载荷身份注入 ctx：摄取管线（Ingest fail-closed 读 ctx 身份）与模型
	// 调用留痕观察面都从 ctx 取操作者——事件消费循环的 ctx 不经认证中间件，
	// 身份只能来自事件载荷。仓储方法以参数形式携带身份，不受此注入影响。
	ctx = WithIdentity(ctx, auth)
	begun, err := uc.repo.BeginDocumentIndex(ctx, auth, req.DocumentID, req.EventID, req.RequestedAt)
	if err != nil {
		return fmt.Errorf("biz: begin document index %d: %w", req.DocumentID, err)
	}
	if !begun {
		slog.InfoContext(ctx, "knowledge document index request skipped as stale",
			slog.String("event_id", req.EventID),
			slog.Int64("document_id", req.DocumentID))
		return nil
	}
	doc, err := uc.repo.GetDocument(ctx, auth, req.DocumentID)
	if err != nil {
		if errors.Is(err, ErrDocumentNotFound) {
			// 幂等登记与取行之间条目被删除：摄取未开始，删除路径已清 chunk。
			slog.InfoContext(ctx, "knowledge document index request skipped; document deleted",
				slog.String("event_id", req.EventID),
				slog.Int64("document_id", req.DocumentID))
			return nil
		}
		return fmt.Errorf("biz: load document %d for index: %w", req.DocumentID, err)
	}
	// 消费侧直读库配置：可见性判定在请求现场已完成，消费重判会让失去
	// 可见性的历史请求永久重试。
	lib, err := uc.repo.GetLibraryByID(ctx, auth, doc.LibraryID)
	if err != nil {
		return uc.failDocumentIndex(ctx, auth, req, err)
	}
	if doc.Kind == DocumentKindFile {
		_, err = uc.reparseDocument(ctx, auth, lib, doc, req.EventID)
	} else {
		_, err = uc.ingestDocument(ctx, auth, lib, doc, doc.Kind, req.EventID)
	}
	if err != nil {
		return uc.failDocumentIndex(ctx, auth, req, err)
	}
	// 删除竞态守卫：摄取期间条目被删除时，删除路径的 chunk 清理已被本次
	// 摄取的部分写入绕过，须再次清理（目录行已不在，按成功结束——回写
	// 终态的 CAS 亦不会命中）。
	if _, err := uc.repo.GetDocument(ctx, auth, doc.ID); err != nil {
		if errors.Is(err, ErrDocumentNotFound) {
			if _, cerr := uc.store.DeleteByFilter(ctx, &VectorFilter{Conditions: []MetadataCondition{
				{Key: "document_id", Op: VectorMetadataEq, Values: []any{idString(doc.ID)}},
			}}); cerr != nil {
				return fmt.Errorf("biz: clear chunks of deleted document %d: %w", doc.ID, cerr)
			}
			return nil
		}
		return fmt.Errorf("biz: verify document %d after index: %w", doc.ID, err)
	}
	return nil
}

// failDocumentIndex 回写索引失败原因（尽力而为）并返回包装后的原始错误
// 触发事件重试：回写 CAS 不命中（已被更新事件占位）静默跳过，新事件的
// 处理会覆盖本事件的终态。
func (uc *KnowledgeUsecase) failDocumentIndex(ctx context.Context, auth Identity, req DocumentIndexRequest, cause error) error {
	if err := uc.repo.MarkDocumentIndexFailed(ctx, auth, req.DocumentID, req.EventID, indexErrorSummary(cause)); err != nil {
		slog.WarnContext(ctx, "knowledge document index failure writeback failed",
			slog.String("event_id", req.EventID),
			slog.Int64("document_id", req.DocumentID),
			slog.Any("error", err))
	}
	return fmt.Errorf("%w: document %d: %v", ErrDocumentIndexFailed, req.DocumentID, cause)
}

// indexErrorSummary 截断失败原因到 512 rune（index_error 列上限）。
func indexErrorSummary(cause error) string {
	msg := cause.Error()
	if utf8.RuneCountInString(msg) <= indexErrorMaxRunes {
		return msg
	}
	return string([]rune(msg)[:indexErrorMaxRunes])
}

// indexErrorMaxRunes 与 kb_document.index_error 的 varchar(512) 对齐：
// Postgres varchar 计字符数，超限写入会直接报错，须在应用侧截断。
const indexErrorMaxRunes = 512

// ingestDocument 摄取条目正文并回写索引事实：组装 chunk metadata 与来源
// 名、按给定切分 kind 调摄取管线、回写 indexed_at/indexed_embedder 与已
// 索引状态（按事件 ID CAS，迟到完成静默放弃）。底层原因（解析/嵌入端点
// 不可用、维度漂移、向量设施未启用等）落服务日志；错误原样上抛，由
// HandleDocumentIndex 统一包装并回写失败原因。
func (uc *KnowledgeUsecase) ingestDocument(ctx context.Context, auth Identity, lib *KnowledgeLibrary, doc *KnowledgeDocument, kind string, eventID string) (*KnowledgeDocument, error) {
	metadata := effectiveChunkMetadata(lib, doc)
	sourceName := doc.Title
	if doc.SourceName != nil && strings.TrimSpace(*doc.SourceName) != "" {
		sourceName = *doc.SourceName
	}
	// 管线调用日志的作用文档事实在此注入（kb_document.id）：摄取管线的
	// 向量化调用与文档解析调用都经 ctx 载体读取（PipelineCallDocument），
	// 管线直调（无 kb 行）缺失落 NULL，不伪造归属。
	ctx = WithPipelineCallDocument(ctx, doc.ID)
	result, err := uc.ingest.Ingest(ctx, &Document{
		ID:             idString(doc.ID),
		Kind:           kind,
		Name:           sourceName,
		Content:        *doc.Content,
		Metadata:       metadata,
		Embedder:       stringOrEmpty(lib.EmbeddingModelKey),
		ChunkSize:      int(lib.ChunkSize),
		ChunkOverlap:   int(lib.ChunkOverlap),
		ChunkDelimiter: lib.ChunkDelimiter,
		Contextual:     lib.ContextualChunking,
	})
	if err != nil {
		slog.WarnContext(ctx, "knowledge document indexing failed",
			slog.Int64("document_id", doc.ID),
			slog.Int64("library_id", doc.LibraryID),
			slog.String("embedder", stringOrEmpty(lib.EmbeddingModelKey)),
			slog.Any("error", err))
		return nil, fmt.Errorf("ingest document %d: %w", doc.ID, err)
	}
	indexed, err := uc.repo.MarkDocumentIndexed(ctx, auth, doc.ID, result.Embedder, eventID)
	if err != nil {
		if errors.Is(err, ErrDocumentIndexStale) {
			slog.InfoContext(ctx, "knowledge document index completion superseded by newer request",
				slog.String("event_id", eventID),
				slog.Int64("document_id", doc.ID))
			return nil, nil
		}
		return nil, err
	}
	return indexed, nil
}

// syncLibraryChunks 把库的新状态/有效期同步进库内全部条目的 chunk
// metadata：逐条按「库 AND 条目」计算生效状态与有效期交集。
func (uc *KnowledgeUsecase) syncLibraryChunks(ctx context.Context, auth Identity, lib *KnowledgeLibrary) error {
	const pageSize int32 = 200
	var offset int32
	for {
		page, err := uc.repo.ListDocumentsByLibrary(ctx, auth, lib.ID, pageSize, offset)
		if err != nil {
			return err
		}
		for _, doc := range page.Items {
			patch := effectiveChunkMetadata(lib, doc)
			if _, err := uc.store.UpdateMetadata(ctx, &VectorFilter{Conditions: []MetadataCondition{
				{Key: "document_id", Op: VectorMetadataEq, Values: []any{idString(doc.ID)}},
			}}, patch); err != nil {
				return fmt.Errorf("biz: sync chunk metadata of document %d: %w", doc.ID, err)
			}
		}
		if int32(len(page.Items)) < pageSize {
			return nil
		}
		offset += pageSize
	}
}

// validateLibrary 校验知识库可变字段并校验嵌入模型键可见（非空时）。
func (uc *KnowledgeUsecase) validateLibrary(ctx context.Context, auth Identity, l *KnowledgeLibrary, update bool) error {
	if l == nil {
		return ErrLibraryInvalidArgument
	}
	if strings.TrimSpace(l.Name) == "" || utf8.RuneCountInString(strings.TrimSpace(l.Name)) > 128 {
		return ErrLibraryInvalidArgument
	}
	if l.Remark != nil && utf8.RuneCountInString(*l.Remark) > 512 {
		return ErrLibraryInvalidArgument
	}
	if l.ChunkDelimiter != nil && utf8.RuneCountInString(*l.ChunkDelimiter) > maxChunkDelimiterRunes {
		return ErrLibraryInvalidArgument
	}
	if !update {
		if l.ChunkSize < 0 || l.ChunkOverlap < 0 {
			return ErrLibraryInvalidArgument
		}
	} else {
		if l.ChunkSize <= 0 {
			return ErrLibraryInvalidArgument
		}
	}
	if l.ValidFrom != nil && l.ValidTo != nil && !l.ValidTo.After(*l.ValidFrom) {
		return ErrLibraryInvalidArgument
	}
	switch {
	case update:
		if l.Status != KnowledgeStatusDisabled && l.Status != KnowledgeStatusEnabled {
			return ErrLibraryInvalidArgument
		}
	case l.Status != KnowledgeStatusUnspecified && l.Status != KnowledgeStatusDisabled && l.Status != KnowledgeStatusEnabled:
		return ErrLibraryInvalidArgument
	}
	key := strings.TrimSpace(stringOrEmpty(l.EmbeddingModelKey))
	if key != "" {
		if err := uc.validateEmbeddingKey(ctx, auth, key); err != nil {
			return err
		}
		l.EmbeddingModelKey = &key
	}
	return nil
}

// validateEmbeddingKey 校验知识库选中的嵌入模型键在可见且启用的模型选项里。
func (uc *KnowledgeUsecase) validateEmbeddingKey(ctx context.Context, auth Identity, key string) error {
	options, err := uc.models.ListModelOptions(ctx, auth, ModelKindEmbedding)
	if err != nil {
		return err
	}
	for _, option := range options {
		if option.ModelKey == key {
			return nil
		}
	}
	return ErrLibraryInvalidArgument
}

// normalizeChunking 归一化切分参数：创建时两者皆 0 取缺省 800/100；
// 仅 chunk_size 为 0 取 800；重叠不小于块大小时视为非法（由调用方判定）；
// 区分串未设置取缺省区分串（显式空串保留，表示关闭区分串切分）。
func normalizeChunking(l *KnowledgeLibrary) {
	if l.ChunkSize == 0 {
		l.ChunkSize = 800
		if l.ChunkOverlap == 0 {
			l.ChunkOverlap = 100
		}
	}
	if l.ChunkDelimiter == nil {
		delimiter := defaultChunkDelimiter
		l.ChunkDelimiter = &delimiter
	}
}

// validateDocument 校验条目可变字段：标题、正文（按 kind 分支）、原件
// 事实、有效期、状态。file 条目在解析成功前 content 可空（解析失败留痕
// 可重解析），但原件事实必须齐备——file_id / file_name / mime_type 只能
// 来自上传端点的识别结论，直填正文的创建路径没有这些事实。
func validateDocument(d *KnowledgeDocument, update bool) error {
	if strings.TrimSpace(d.Title) == "" || utf8.RuneCountInString(strings.TrimSpace(d.Title)) > 256 {
		return ErrDocumentInvalidArgument
	}
	if d.SourceName != nil && utf8.RuneCountInString(*d.SourceName) > 512 {
		return ErrDocumentInvalidArgument
	}
	if d.Kind == DocumentKindFile {
		if d.FileName == nil || strings.TrimSpace(*d.FileName) == "" || utf8.RuneCountInString(*d.FileName) > 256 {
			return ErrDocumentInvalidArgument
		}
		if d.MimeType == nil || strings.TrimSpace(*d.MimeType) == "" || utf8.RuneCountInString(*d.MimeType) > 128 {
			return ErrDocumentInvalidArgument
		}
	} else if d.Content == nil || strings.TrimSpace(*d.Content) == "" {
		return ErrDocumentInvalidArgument
	}
	if d.ValidFrom != nil && d.ValidTo != nil && !d.ValidTo.After(*d.ValidFrom) {
		return ErrDocumentInvalidArgument
	}
	switch {
	case update:
		if d.Status != KnowledgeStatusDisabled && d.Status != KnowledgeStatusEnabled {
			return ErrDocumentInvalidArgument
		}
	case d.Status != KnowledgeStatusUnspecified && d.Status != KnowledgeStatusDisabled && d.Status != KnowledgeStatusEnabled:
		return ErrDocumentInvalidArgument
	}
	return nil
}

// effectiveChunkMetadata 计算 chunk 的检索过滤事实：库与条目状态取与，
// 有效期取交集（NULL 视为无界）。
func effectiveChunkMetadata(lib *KnowledgeLibrary, doc *KnowledgeDocument) map[string]any {
	status := 0
	if lib.Status == KnowledgeStatusEnabled && doc.Status == KnowledgeStatusEnabled {
		status = 1
	}
	from := int64(0)
	if lib.ValidFrom != nil {
		from = lib.ValidFrom.Unix()
	}
	if doc.ValidFrom != nil && doc.ValidFrom.Unix() > from {
		from = doc.ValidFrom.Unix()
	}
	to := unixInfinite
	if lib.ValidTo != nil {
		to = lib.ValidTo.Unix()
	}
	if doc.ValidTo != nil && doc.ValidTo.Unix() < to {
		to = doc.ValidTo.Unix()
	}
	return map[string]any{
		"kb_id":           idString(lib.ID),
		"document_id":     idString(doc.ID),
		"doc_status":      status,
		"valid_from_unix": from,
		"valid_to_unix":   to,
	}
}

// hashContent 计算正文摘要（hex sha256）；nil 返回 nil。
func hashContent(content *string) *string {
	if content == nil {
		return nil
	}
	sum := sha256.Sum256([]byte(*content))
	hash := hex.EncodeToString(sum[:])
	return &hash
}

// contentChanged 判断正文摘要是否变化；两边都空视为未变化。
func contentChanged(oldHash, newHash *string) bool {
	if oldHash == nil || newHash == nil {
		return oldHash != nil || newHash != nil
	}
	return *oldHash != *newHash
}

// idString 把 int64 主键转为十进制字符串（chunk metadata 契约）。
func idString(id int64) string {
	return fmt.Sprintf("%d", id)
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
