import { authFetch } from './http'
import { toApiError } from './toApiError'
import type { DynamicQuery } from './query'

// LibraryService / DocumentService 各端点（api/knowledge/v1/knowledge.proto）
// 的前端客户端。序列化口径与后端 jsoncodec（protojson 覆盖）一致：字段
// 小驼峰、int64 为字符串、时间为 RFC3339、optional 未设置时省略。

export interface LibraryDTO {
  id: string
  status?: number
  name: string
  remark?: string
  embeddingModelKey?: string
  chunkSize: number
  chunkOverlap: number
  // 切分区分串：空串表示不按区分串切分；缺省（未返回）视为 "\n\n"。
  chunkDelimiter?: string
  // 上下文检索开关：开启后摄取为每块生成上下文前缀（只影响向量输入）。
  contextualChunking?: boolean
  validFrom?: string
  validTo?: string
  createdBy: string
  updatedBy: string
  createdAt: string
  updatedAt?: string
  deletedAt?: string
}

export interface LibrarySetDTO {
  items: LibraryDTO[]
  total?: string
  hasMore: boolean
  nextCursor: string
  page: number
}

export interface DocumentDTO {
  id: string
  libraryId: string
  kind: string
  title: string
  content?: string
  sourceName?: string
  status?: number
  validFrom?: string
  validTo?: string
  indexedAt?: string
  indexedEmbedder?: string
  // 索引状态：0 未索引、1 同步中（摄取由后台完成）、2 已索引、3 失败。
  indexState?: number
  // 最近一次重建/摄取请求时间（同步中/失败状态的起点）。
  indexRequestedAt?: string
  // 最近一次索引失败原因（成功摄取后清空）。
  indexError?: string
  createdBy: string
  updatedBy: string
  createdAt: string
  updatedAt?: string
  deletedAt?: string
}

export interface DocumentSetDTO {
  items: DocumentDTO[]
  total?: string
  hasMore: boolean
  nextCursor: string
  page: number
}

export interface ModelOptionDTO {
  modelKey: string
  name: string
  kind: string
  dimension: number
  platform: boolean
}

export interface ModelOptionSetDTO {
  items: ModelOptionDTO[]
}

export interface CreateLibraryInput {
  status?: number
  name: string
  remark?: string
  embeddingModelKey?: string
  chunkSize?: number
  chunkOverlap?: number
  // 省略取服务端缺省区分串 "\n\n"；空串关闭区分串切分。
  chunkDelimiter?: string
  // 省略关闭上下文检索开关。
  contextualChunking?: boolean
  validFrom?: string
  validTo?: string
}

export interface UpdateLibraryInput {
  id: string
  status: number
  name: string
  remark?: string
  embeddingModelKey?: string
  chunkSize: number
  chunkOverlap: number
  // 省略保持原值；空串关闭区分串切分。
  chunkDelimiter?: string
  // 更新按请求值覆盖（省略视为关闭）。
  contextualChunking?: boolean
  validFrom?: string
  validTo?: string
}

// 知识条目 kind：text 按区分串/固定窗口切分，markdown 按标题层级切分；
// file 仅经后端上传端点摄取，本客户端不承载其创建。创建可省略（缺省
// text），创建后不可变。
export type DocumentKind = 'text' | 'markdown'

export interface CreateDocumentInput {
  libraryId: string
  kind?: DocumentKind
  title: string
  content: string
  sourceName?: string
  status?: number
  validFrom?: string
  validTo?: string
}

export interface UpdateDocumentInput {
  id: string
  status: number
  title: string
  content?: string
  sourceName?: string
  validFrom?: string
  validTo?: string
}

export interface SearchDocumentsInput {
  query: string
  libraryId?: string
  topK?: number
}

// SearchHitDTO 是单条检索命中：chunkId 为切片 ID，sourceId 为来源条目
// ID（可经 getDocument 查看条目原文）；content 为不可信原文，只按文本渲染。
export interface SearchHitDTO {
  chunkId: string
  sourceId: string
  sourceName: string
  anchor: string
  score: number
  content: string
}

export interface SearchDocumentsResultDTO {
  items: SearchHitDTO[]
  total: number
}

function compact(body: object): string {
  return JSON.stringify(body)
}

export async function createLibrary(library: CreateLibraryInput): Promise<LibraryDTO> {
  const res = await authFetch('/v1/knowledge/libraries/create', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: compact({ library }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { library: LibraryDTO }).library
}

export async function getLibrary(id: string): Promise<LibraryDTO> {
  const res = await authFetch(`/v1/knowledge/libraries/${encodeURIComponent(id)}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { library: LibraryDTO }).library
}

export async function listLibraries(query?: DynamicQuery): Promise<LibrarySetDTO> {
  const res = await authFetch('/v1/knowledge/libraries/list', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: compact(query ?? {}),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as LibrarySetDTO
  return { ...set, items: set.items ?? [] }
}

export async function updateLibrary(library: UpdateLibraryInput): Promise<LibraryDTO> {
  const res = await authFetch('/v1/knowledge/libraries/update', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: compact(library),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { library: LibraryDTO }).library
}

export async function deleteLibrary(id: string): Promise<void> {
  const res = await authFetch(`/v1/knowledge/libraries/${encodeURIComponent(id)}`, { method: 'DELETE' })
  if (!res.ok) {
    throw await toApiError(res)
  }
}

export async function listModelOptions(kind?: 'text' | 'embedding' | 'rerank'): Promise<ModelOptionSetDTO> {
  const search = kind ? `?kind=${encodeURIComponent(kind)}` : ''
  const res = await authFetch(`/v1/knowledge/model-options${search}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as ModelOptionSetDTO
  return { items: set.items ?? [] }
}

export async function createDocument(document: CreateDocumentInput): Promise<DocumentDTO> {
  const res = await authFetch('/v1/knowledge/documents/create', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: compact({ document }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { document: DocumentDTO }).document
}

export async function getDocument(id: string): Promise<DocumentDTO> {
  const res = await authFetch(`/v1/knowledge/documents/${encodeURIComponent(id)}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { document: DocumentDTO }).document
}

export async function listDocuments(query?: DynamicQuery): Promise<DocumentSetDTO> {
  const res = await authFetch('/v1/knowledge/documents/list', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: compact(query ?? {}),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as DocumentSetDTO
  return { ...set, items: set.items ?? [] }
}

export async function listLibraryDocuments(
  libraryId: string,
  page: number,
  pageSize: number,
): Promise<DocumentSetDTO> {
  const search = new URLSearchParams({ page: String(page), pageSize: String(pageSize) })
  const res = await authFetch(`/v1/knowledge/libraries/${encodeURIComponent(libraryId)}/documents?${search}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as DocumentSetDTO
  return { ...set, items: set.items ?? [] }
}

export async function updateDocument(document: UpdateDocumentInput): Promise<DocumentDTO> {
  const res = await authFetch('/v1/knowledge/documents/update', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: compact(document),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { document: DocumentDTO }).document
}

export async function deleteDocument(id: string): Promise<void> {
  const res = await authFetch(`/v1/knowledge/documents/${encodeURIComponent(id)}`, { method: 'DELETE' })
  if (!res.ok) {
    throw await toApiError(res)
  }
}

export async function reindexDocument(id: string): Promise<DocumentDTO> {
  const res = await authFetch(`/v1/knowledge/documents/${encodeURIComponent(id)}/reindex`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: '{}',
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  return ((await res.json()) as { document: DocumentDTO }).document
}

// searchDocuments 检索租户内知识库。protojson 省略零值字段，命中缺省
// 键在此补齐为空串/0，空结果的 items/total 同样补齐。
export async function searchDocuments(input: SearchDocumentsInput): Promise<SearchDocumentsResultDTO> {
  const res = await authFetch('/v1/knowledge/documents/search', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: compact(input),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const reply = (await res.json()) as { items?: Partial<SearchHitDTO>[]; total?: number }
  const items = (reply.items ?? []).map((hit) => ({
    chunkId: hit.chunkId ?? '',
    sourceId: hit.sourceId ?? '',
    sourceName: hit.sourceName ?? '',
    anchor: hit.anchor ?? '',
    score: hit.score ?? 0,
    content: hit.content ?? '',
  }))
  return { items, total: reply.total ?? 0 }
}

// KnowledgeChunkDTO 是条目的一个实际分片：chunkId 为
// "<source_id>#<chunk_index>#<hash8>"（hash8 取嵌入空间键 + 切片内容经
// sha256 的前 8 位十六进制），content 与 contextPrefix 为不可信原文，只按
// 文本渲染；contextPrefix 是摄取时拼入该块向量输入并落库的上下文前缀，
// 库未开启上下文检索、生成降级或重建前的存量分片为空串。
export interface KnowledgeChunkDTO {
  index: number
  chunkId: string
  anchor: string
  content: string
  embedder: string
  contextPrefix: string
}

export interface KnowledgeChunkSetDTO {
  items: KnowledgeChunkDTO[]
  total: number
}

// DocumentChunkDetailDTO 是单个分片的反查结果：chunk 含原文，document 为
// 所属条目摘要（不含正文），supersededAt 非空表示已被重摄淘汰（保留期内
// 仍可反查）。
export interface DocumentChunkDetailDTO {
  chunk: KnowledgeChunkDTO
  document: DocumentDTO
  supersededAt: string
}

function normalizeDocument(partial: Partial<DocumentDTO> | undefined): DocumentDTO {
  return {
    id: partial?.id ?? '',
    libraryId: partial?.libraryId ?? '',
    kind: partial?.kind ?? '',
    title: partial?.title ?? '',
    content: partial?.content,
    sourceName: partial?.sourceName,
    status: partial?.status,
    validFrom: partial?.validFrom,
    validTo: partial?.validTo,
    indexedAt: partial?.indexedAt,
    indexedEmbedder: partial?.indexedEmbedder,
    indexState: partial?.indexState,
    indexRequestedAt: partial?.indexRequestedAt,
    indexError: partial?.indexError,
    createdBy: partial?.createdBy ?? '',
    updatedBy: partial?.updatedBy ?? '',
    createdAt: partial?.createdAt ?? '',
    updatedAt: partial?.updatedAt,
    deletedAt: partial?.deletedAt,
  }
}

function normalizeChunk(partial: Partial<KnowledgeChunkDTO> | undefined): KnowledgeChunkDTO {
  return {
    index: partial?.index ?? 0,
    chunkId: partial?.chunkId ?? '',
    anchor: partial?.anchor ?? '',
    content: partial?.content ?? '',
    embedder: partial?.embedder ?? '',
    contextPrefix: partial?.contextPrefix ?? '',
  }
}

// getDocumentChunk 按切片 ID 反查分片原文与所属条目摘要（含退役标记）。
// protojson 省略零值字段，命中缺省键在此补齐。
export async function getDocumentChunk(chunkId: string): Promise<DocumentChunkDetailDTO> {
  const res = await authFetch(`/v1/knowledge/documents/chunks/${encodeURIComponent(chunkId)}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const detail = (await res.json()) as {
    chunk?: Partial<KnowledgeChunkDTO>
    document?: Partial<DocumentDTO>
    supersededAt?: string
  }
  return {
    chunk: normalizeChunk(detail.chunk),
    document: normalizeDocument(detail.document),
    supersededAt: detail.supersededAt ?? '',
  }
}

// listDocumentChunks 读取条目在向量存储中的实际分片（按分片序）。
// protojson 省略零值字段，命中缺省键在此补齐。
export async function listDocumentChunks(documentId: string): Promise<KnowledgeChunkSetDTO> {
  const res = await authFetch(`/v1/knowledge/documents/${encodeURIComponent(documentId)}/chunks`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as { items?: Partial<KnowledgeChunkDTO>[]; total?: number }
  const items = (set.items ?? []).map((item) => ({
    index: item.index ?? 0,
    chunkId: item.chunkId ?? '',
    anchor: item.anchor ?? '',
    content: item.content ?? '',
    embedder: item.embedder ?? '',
    contextPrefix: item.contextPrefix ?? '',
  }))
  return { items, total: set.total ?? 0 }
}
