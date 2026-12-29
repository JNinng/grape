// Package discovery 是业务侧自建的 deferred 工具发现面：把工具藏在固定
// 的两个 preset 入口之后——discover_tools 负责发现并加载，call_tool 负责按名
// 执行。首轮模型上下文只出现工具面本身，deferred 工具名与 schema 一律经
// 发现结果披露，框架 toolsearch 插件因此不参与装配。
//
// 索引由真实工具的 Declaration() 生成（名字、描述、InputSchema、namespace
// 归属），不维护手写 schema 副本；discover_tools 的描述只披露 namespace 目录
// 与显式暴露名单，未在名单内的工具名不出现在任何提示文本里。启停与权限
// 经注入的 PermissionFilter 在发现与调用两处统一生效。
package discovery

import (
	"context"
	"strings"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	// DiscoverToolsToolName 是发现入口的工具名：模型可见、固定出现在工具面上。
	DiscoverToolsToolName = "discover_tools"
	// CallToolToolName 是执行入口的工具名：模型经它调用已加载的 deferred 工具。
	CallToolToolName = "call_tool"
	// DiscoveredToolsStateKey 是已加载工具名集合在会话状态中的键：
	// 前缀为发现入口名，后缀 loaded 表示加载集合。
	DiscoveredToolsStateKey = "discover_tools:loaded"

	// defaultMaxResults 是关键词搜索结果的缺省上限。
	defaultMaxResults = 5
	// maxMaxResults 是模型经 max_results 可请求的硬上限：超出部分转为只带
	// 名字的 additional_candidates，不直接丢弃。
	maxMaxResults = 10
	// exactNameScore 是整名精确命中给出的压倒分，保证多查询合并没有更高分。
	exactNameScore = 1000
	// namespaceBiasFloor 是工具箱描述命中作为同分 tiebreaker 的最低命中词数。
	namespaceBiasFloor = 1
	// discoveredLockShards 是会话状态串行化锁的分片数：按会话键哈希取固定
	// 分片，内存 O(1)，跨会话分片碰撞只增加等待。
	discoveredLockShards = 128
)

// PermissionFilter 报告一批工具名对当前调用方是否可用（true = 放行）。
// 它随调用 ctx 传入，实现可按认证身份与运行状态取值；deferred 工具在发现
// 与调用两处都经它过滤，preset 工具不受控制。
type PermissionFilter func(ctx context.Context, toolNames []string) map[string]bool

// Toolbox 是一组语义相关的 deferred 工具及其 namespace 元数据。
type Toolbox struct {
	// Name 是模型在 discover_tools 的 namespace 参数中使用的值；不能为空。
	Name string
	// Description 是一行领域描述，随 namespace 目录写入 discover_tools 描述。
	Description string
	// Tools 是该 namespace 下的 deferred 工具。
	Tools []tool.Tool
}

// Option 配置发现索引。
type Option func(*options)

type options struct {
	toolboxes        []Toolbox
	permissionFilter PermissionFilter
	blockedObserver  BlockedObserver
	maxResults       int
	exposedToolNames []string
}

// WithToolboxes 注册按 namespace 分组的 deferred 工具。
func WithToolboxes(boxes []Toolbox) Option {
	return func(o *options) { o.toolboxes = append(o.toolboxes, boxes...) }
}

// WithPermissionFilter 注入 deferred 工具的可用性过滤器（启停与权限共用）。
func WithPermissionFilter(filter PermissionFilter) Option {
	return func(o *options) { o.permissionFilter = filter }
}

// WithMaxResults 设置模型未传 max_results 时的缺省上限；非正值忽略。
func WithMaxResults(n int) Option {
	return func(o *options) { o.maxResults = n }
}

// WithExposedToolNames 指定允许写入 discover_tools 描述的工具名白名单。
// 名单只控制描述披露，不控制加载：名单为空时任何提示文本都不含工具名，
// 索引仍可经 queries 发现。配置了权限过滤器时名单不渲染（静态描述无法
// 按调用方判断可用性，避免向未授权方披露名字）。
func WithExposedToolNames(names []string) Option {
	return func(o *options) { o.exposedToolNames = append(o.exposedToolNames, names...) }
}

// WithBlockedObserver 注入被拒绝调用的观察面：call_tool 在权限或已加载
// 校验阶段拦截目标工具时回调，供装配层写终态审计（工具未执行，留痕只
// 证明调用尝试与拒绝原因）。
func WithBlockedObserver(fn BlockedObserver) Option {
	return func(o *options) { o.blockedObserver = fn }
}

// Index 是发现索引与两个入口工具的持有者；单个实例在运行期被并发共享。
type Index struct {
	mu sync.RWMutex
	// toolsByName / metaByName / nameByLower 覆盖 preset 与 deferred 工具，
	// 供 tool_names 跨 namespace 精确加载与 call_tool 名字解析。
	toolsByName     map[string]tool.Tool
	metaByName      map[string]*toolMetadata
	nameByLower     map[string]string
	deferredNames   map[string]struct{}
	toolboxes       []*toolboxIndex
	toolboxByName   map[string]*toolboxIndex
	namespaceByTool map[string]string

	discoverToolsTool tool.Tool
	callToolEntry  tool.Tool

	maxResults       int
	permissionFilter PermissionFilter
	blockedObserver  BlockedObserver
	exposedToolNames []string

	// discoveredLocks 把同一会话的 load-merge-save 串行化：并行工具调用经
	// Invocation.Clone 共享同一 *session.Session，单键读写锁只保证单次读写，
	// 复合三步必须外层持锁。
	discoveredLocks [discoveredLockShards]sync.Mutex
}

// toolboxIndex 是单个 namespace 的目录元数据与成员集合。
type toolboxIndex struct {
	name        string
	description string
	toolNames   map[string]struct{}
}

// New 构建发现索引并持有两个入口工具。
//
// presetTools 只进入名字索引（tool_names 精确加载可达），不进入关键词搜索
// 候选集；deferred 工具经 WithToolboxes 注册，是 queries 搜索的唯一来源。
func New(presetTools []tool.Tool, opts ...Option) *Index {
	o := &options{maxResults: defaultMaxResults}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	if o.maxResults <= 0 {
		o.maxResults = defaultMaxResults
	}

	idx := &Index{
		toolsByName:      make(map[string]tool.Tool),
		metaByName:       make(map[string]*toolMetadata),
		nameByLower:      make(map[string]string),
		deferredNames:    make(map[string]struct{}),
		toolboxByName:    make(map[string]*toolboxIndex),
		namespaceByTool:  make(map[string]string),
		maxResults:       o.maxResults,
		permissionFilter: o.permissionFilter,
		blockedObserver:  o.blockedObserver,
	}
	for _, t := range presetTools {
		if t == nil || t.Declaration() == nil {
			continue
		}
		idx.indexTool(t)
	}
	for _, box := range o.toolboxes {
		name := strings.TrimSpace(box.Name)
		if name == "" {
			continue
		}
		idx.registerToolbox(name, box.Description, box.Tools)
	}
	idx.exposedToolNames = idx.resolveExposedNames(o.exposedToolNames)
	idx.discoverToolsTool = newDiscoverToolsTool(idx)
	idx.callToolEntry = newCallTool(idx)
	return idx
}

// Tools 返回固定的两个入口工具：discover_tools 与 call_tool。它们作为 preset
// 经 llmagent.WithTools 下发，deferred 工具不进入该列表。
func (idx *Index) Tools() []tool.Tool {
	return []tool.Tool{idx.discoverToolsTool, idx.callToolEntry}
}

// indexTool 把工具登记进按名字索引并预计算搜索元数据；不标记 deferred，
// 因此 preset 工具不会被 queries 检索到。
func (idx *Index) indexTool(t tool.Tool) {
	decl := t.Declaration()
	name := decl.Name
	parsed := parseToolName(name)
	idx.toolsByName[name] = t
	idx.metaByName[name] = &toolMetadata{
		Parts:       parsed.Parts,
		Full:        parsed.Full,
		Description: decl.Description,
		descLower:   strings.ToLower(decl.Description),
		nameLower:   strings.ToLower(name),
	}
	idx.nameByLower[strings.ToLower(name)] = name
}

// registerToolbox 登记一个 namespace：已归属其它 namespace 的工具保持首次
// 归属，已是 preset 的工具保持 preset 语义（始终可见，不被藏进发现面）。
func (idx *Index) registerToolbox(name, description string, tools []tool.Tool) {
	box, ok := idx.toolboxByName[name]
	if !ok {
		box = &toolboxIndex{name: name, description: description, toolNames: make(map[string]struct{}, len(tools))}
		idx.toolboxByName[name] = box
		idx.toolboxes = append(idx.toolboxes, box)
	} else if description != "" && box.description == "" {
		box.description = description
	}
	for _, t := range tools {
		if t == nil || t.Declaration() == nil {
			continue
		}
		toolName := t.Declaration().Name
		if _, dup := idx.namespaceByTool[toolName]; dup {
			continue
		}
		if _, isPreset := idx.toolsByName[toolName]; isPreset {
			continue
		}
		idx.indexTool(t)
		idx.deferredNames[toolName] = struct{}{}
		idx.namespaceByTool[toolName] = name
		box.toolNames[toolName] = struct{}{}
	}
}

// resolveExposedNames 把暴露名单收敛到真实存在的 deferred 工具：名单中的
// preset 名字不值得披露（本就可见），未知名字忽略。
func (idx *Index) resolveExposedNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		canonical, ok := idx.nameByLower[strings.ToLower(name)]
		if !ok {
			continue
		}
		if _, deferred := idx.deferredNames[canonical]; !deferred {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	return out
}

// discoverToolsDescription 生成 discover_tools 的静态描述：基础指引 + 由 toolbox
// 元数据渲染的 namespace 目录（namespace 名与描述不属于「具体工具名」），
// 以及可选的暴露名单。名单在配置了权限过滤器时不渲染——静态描述无法按
// 调用方判断名字是否可用，宁可不披露。
func (idx *Index) discoverToolsDescription() string {
	var sb strings.Builder
	sb.WriteString("Search the deferred tools available in this session and load matches for execution with call_tool. " +
		"Loaded tools are invoked through call_tool (tool_name + params); never search for the same tool again.\n\n" +
		"- Known exact name: pass \"tool_names\" (cross-namespace).\n" +
		"- Unknown name: pass \"queries\" (keywords; include both Chinese and English for a concept) and optionally \"namespace\" to scope the search.\n" +
		"- Each result carries the tool input_schema used to build call_tool params.")
	if len(idx.toolboxes) > 0 {
		sb.WriteString("\n\nNamespaces (pass one as \"namespace\", or leave it empty to search all):")
		for _, box := range idx.toolboxes {
			sb.WriteString("\n- ")
			sb.WriteString(box.name)
			if strings.TrimSpace(box.description) != "" {
				sb.WriteString(": ")
				sb.WriteString(strings.TrimSpace(box.description))
			}
		}
	}
	if idx.permissionFilter == nil && len(idx.exposedToolNames) > 0 {
		sb.WriteString("\n\nKnown tools (load by exact name): ")
		sb.WriteString(strings.Join(idx.exposedToolNames, ", "))
	}
	return sb.String()
}

// validateNamespace 在非空 namespace 不存在时返回结构化错误负载（含目录）；
// 空值、无 namespace 或已知 namespace 返回空串。调用方需持读锁。
func (idx *Index) validateNamespace(namespace string) string {
	if namespace == "" || len(idx.toolboxes) == 0 {
		return ""
	}
	if _, ok := idx.toolboxByName[namespace]; ok {
		return ""
	}
	type catalogEntry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	catalog := make([]catalogEntry, 0, len(idx.toolboxes))
	for _, box := range idx.toolboxes {
		catalog = append(catalog, catalogEntry{Name: box.name, Description: box.description})
	}
	return formatJSON(struct {
		Status    string         `json:"status"`
		Message   string         `json:"message"`
		Namespace string         `json:"namespace,omitempty"`
		Catalog   []catalogEntry `json:"catalog"`
	}{
		Status:    "unknown_namespace",
		Message:   "Namespace " + namespace + " is not in the toolbox catalog.",
		Namespace: namespace,
		Catalog:   catalog,
	})
}
