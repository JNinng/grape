package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// toolMetadata 是预计算的小写归一化搜索字段。
type toolMetadata struct {
	Parts       []string // 按 CamelCase 与下划线拆分的名字片段
	Full        string   // 片段以空格连接的整名（兜底匹配）
	Description string   // 原始描述（搜索结果披露）
	descLower   string
	nameLower   string
}

// parsedName 是工具名解析结果。
type parsedName struct {
	Parts []string
	Full  string
}

// parseToolName 把工具名拆成可搜索片段：CamelCase 与下划线都作为切词边界。
func parseToolName(name string) parsedName {
	if name == "" {
		return parsedName{Parts: []string{}, Full: ""}
	}
	var sb strings.Builder
	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			prev := rune(name[i-1])
			if prev >= 'a' && prev <= 'z' {
				sb.WriteRune(' ')
			}
		}
		sb.WriteRune(r)
	}
	expanded := strings.ToLower(strings.ReplaceAll(sb.String(), "_", " "))
	parts := make([]string, 0)
	for _, p := range strings.Fields(expanded) {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parsedName{Parts: parts, Full: strings.Join(parts, " ")}
}

// tokenizeQueryPattern 把非 Unicode 字母/数字/下划线/连字符/加号都当作分隔符：
// 中英文标点自然切开。
var tokenizeQueryPattern = regexp.MustCompile(`[^\p{L}\p{N}_\-+]+`)

func tokenizeQuery(query string) []string {
	parts := tokenizeQueryPattern.Split(strings.ToLower(query), -1)
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseQueryTerms 把 token 分成 required（+ 前缀）与 optional。
func parseQueryTerms(terms []string) (required, optional []string) {
	for _, term := range terms {
		if strings.HasPrefix(term, "+") && len(term) > 1 {
			required = append(required, term[1:])
		} else {
			optional = append(optional, term)
		}
	}
	return
}

// splitRequiredTerm 把 required term 按 `_`/`-` 拆成可匹配名字片段的原子项。
func splitRequiredTerm(termLower string) []string {
	if !strings.ContainsAny(termLower, "_-") {
		return []string{termLower}
	}
	parts := strings.FieldsFunc(termLower, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) == 0 {
		return []string{termLower}
	}
	return parts
}

// buildScoringTerms 合并 required 与 optional：required 先拆原子项再参与打分。
func buildScoringTerms(required, optional []string) []string {
	if len(required) == 0 {
		return optional
	}
	terms := make([]string, 0, len(required)+len(optional))
	for _, t := range required {
		terms = append(terms, splitRequiredTerm(strings.ToLower(t))...)
	}
	return append(terms, optional...)
}

// compileTermPatterns 为 ASCII term 预编译 `\b` 单词边界正则；非 ASCII
// （中文）term 映射为 nil，回退到 strings.Contains——Go 的 `\b` 只在
// ASCII 边界生效。
func compileTermPatterns(terms []string) map[string]*regexp.Regexp {
	patterns := make(map[string]*regexp.Regexp, len(terms))
	for _, term := range terms {
		termLower := strings.ToLower(term)
		if _, exists := patterns[termLower]; exists {
			continue
		}
		if !isASCII(termLower) {
			patterns[termLower] = nil
			continue
		}
		pattern, err := regexp.Compile(`(?i)\b` + regexp.QuoteMeta(termLower) + `\b`)
		if err != nil {
			patterns[termLower] = nil
			continue
		}
		patterns[termLower] = pattern
	}
	return patterns
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return s != ""
}

func matchTermInText(termLower, textLower string, patterns map[string]*regexp.Regexp) bool {
	if pattern, ok := patterns[termLower]; ok && pattern != nil {
		return pattern.MatchString(textLower)
	}
	return strings.Contains(textLower, termLower)
}

// matchesAllRequired 要求每个 required term（拆子项后）命中名字片段或描述。
func matchesAllRequired(meta *toolMetadata, requiredTerms []string, patterns map[string]*regexp.Regexp) bool {
	for _, term := range requiredTerms {
		for _, sub := range splitRequiredTerm(strings.ToLower(term)) {
			if !nameOrDescHasTerm(meta, sub, patterns) {
				return false
			}
		}
	}
	return true
}

func nameOrDescHasTerm(meta *toolMetadata, termLower string, patterns map[string]*regexp.Regexp) bool {
	for _, part := range meta.Parts {
		if part == termLower {
			return true
		}
	}
	return matchTermInText(termLower, meta.descLower, patterns)
}

// scoreToolForQuery 计算工具对一组 term 的累计分：
//   - 复合 term（含 `_`/`-`）子串命中工具名：+10
//   - 名字片段精确命中：+10
//   - 描述词边界命中：+3
//   - 总分仍为 0 时整名兜底：+3
func scoreToolForQuery(meta *toolMetadata, terms []string, patterns map[string]*regexp.Regexp) int {
	totalScore := 0
	toolName := meta.nameLower
	for _, term := range terms {
		termLower := strings.ToLower(term)
		termScore := 0
		if strings.ContainsAny(termLower, "_-") && strings.Contains(toolName, termLower) {
			termScore += 10
		}
		for _, part := range meta.Parts {
			if part == termLower {
				termScore += 10
				break
			}
		}
		if meta.descLower != "" && matchTermInText(termLower, meta.descLower, patterns) {
			termScore += 3
		}
		totalScore += termScore
	}
	if totalScore == 0 {
		for _, term := range terms {
			if matchTermInText(strings.ToLower(term), meta.Full, patterns) {
				totalScore += 3
			}
		}
	}
	return totalScore
}

// searchInput 是 discover_tools 的入参。
type searchInput struct {
	Queries    []string `json:"queries"`
	Namespace  string   `json:"namespace"`
	ToolNames  []string `json:"tool_names"`
	MaxResults int      `json:"max_results"`
}

// searchRequest 是归一化后的内部请求。
type searchRequest struct {
	namespace  string
	toolNames  []string
	queries    []string
	maxResults int
}

func (r searchRequest) isSelect() bool { return len(r.toolNames) > 0 }
func (r searchRequest) hasQuery() bool { return len(r.queries) > 0 }

// newDiscoverToolsTool 构造 discover_tools：发现并加载工具，结果携带 input_schema。
func newDiscoverToolsTool(idx *Index) tool.Tool {
	return function.NewFunctionTool(
		idx.searchTools,
		function.WithName(DiscoverToolsToolName),
		function.WithDescription(idx.discoverToolsDescription()),
		function.WithInputSchema(discoverToolsInputSchema()),
		function.WithOutputSchema(&tool.Schema{
			Type:        "string",
			Description: "JSON search result with status, matched tools (name, description, input_schema, already_loaded) and additional_candidates.",
		}),
	)
}

func discoverToolsInputSchema() *tool.Schema {
	return &tool.Schema{
		Type: "object",
		Properties: map[string]*tool.Schema{
			"queries": {
				Type:        "array",
				Description: "Keyword search terms; each element is one atomic concept (entity or domain noun), OR-combined across elements. Include both Chinese and English for a concept. Prefix '+' to require a term.",
				Items:       &tool.Schema{Type: "string"},
			},
			"namespace": {
				Type:        "string",
				Description: "Namespace of the toolbox to scope a keyword search to. Leave empty to search every toolbox.",
			},
			"tool_names": {
				Type:        "array",
				Description: "Exact fully-qualified tool name(s) to load. Do NOT pass partial names or keywords here.",
				Items:       &tool.Schema{Type: "string"},
			},
			"max_results": {
				Type:        "integer",
				Description: "Cap on keyword-search results (default 5 max 10). Extra matches are returned as name-only additional_candidates.",
			},
		},
	}
}

// searchTools 是 discover_tools 的入口：归一化入参 → 权限过滤 → 选择 →
// 写入会话加载集合 → 格式化结果。
func (idx *Index) searchTools(ctx context.Context, input searchInput) (string, error) {
	maxResults := input.MaxResults
	if maxResults > maxMaxResults {
		maxResults = maxMaxResults
	}
	if maxResults <= 0 {
		maxResults = idx.maxResults
	}
	req := searchRequest{
		namespace:  strings.TrimSpace(input.Namespace),
		toolNames:  trimNonEmpty(input.ToolNames),
		queries:    trimNonEmpty(input.Queries),
		maxResults: maxResults,
	}

	// 权限一次性取全量，供选择阶段过滤；未授权工具不占结果名额。
	allAllowed := idx.allDeferredPermissions(ctx)

	inv, hasInv := agent.InvocationFromContext(ctx)
	if !hasInv || inv == nil {
		// 无 Invocation 即无身份与运行状态上下文：不披露任何发现结果
		// （与 call_tool 的 fail-closed 同口径）。
		return idx.formatSearchResult(nil, nil, nil), nil
	}
	previouslyLoaded := toStringSet(idx.loadDiscoveredTools(ctx, inv))

	var (
		selected, overflow []string
		errPayload         string
	)
	selected, overflow, errPayload = idx.resolveSelection(req, allAllowed)
	if errPayload != "" {
		return errPayload, nil
	}
	idx.appendDiscoveredTools(ctx, inv, selected)
	return idx.formatSearchResult(selected, overflow, previouslyLoaded), nil
}

// resolveSelection 在单次读锁内完成路由：
//   - tool_names → 跨 namespace 精确加载；
//   - namespace + queries → 限定该 namespace 的关键词搜索；
//   - namespace 无 queries → 列出该 namespace（按上限截断）；
//   - queries → 全局关键词搜索，以 description bias 消歧；
//   - 未知 namespace → 结构化错误负载（含 namespace 目录）。
func (idx *Index) resolveSelection(req searchRequest, allAllowed map[string]bool) (selected, overflow []string, errPayload string) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if !req.isSelect() {
		if errPayload := idx.validateNamespace(req.namespace); errPayload != "" {
			return nil, nil, errPayload
		}
	}
	switch {
	case req.isSelect():
		return idx.selectToolsByName(req.toolNames, allAllowed), nil, ""
	case req.namespace != "" && !req.hasQuery():
		sel, of := idx.listNamespaceTools(req.namespace, req.maxResults, allAllowed)
		return sel, of, ""
	default:
		sel, of := idx.searchToolsByQueries(req.namespace, req.queries, req.maxResults, allAllowed)
		return sel, of, ""
	}
}

// selectToolsByName 解析精确工具名：去空白、未知、重复与未授权项；预置
// 工具通过（不受过滤器控制）。
func (idx *Index) selectToolsByName(names []string, allAllowed map[string]bool) []string {
	seen := make(map[string]struct{}, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		canonical, ok := idx.nameByLower[strings.ToLower(name)]
		if !ok {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		if allAllowed != nil {
			if _, deferred := idx.deferredNames[canonical]; deferred && !allAllowed[canonical] {
				continue
			}
		}
		seen[canonical] = struct{}{}
		result = append(result, canonical)
	}
	return result
}

// listNamespaceTools 列出 namespace 下可用工具，按名排序后按上限切分。
func (idx *Index) listNamespaceTools(namespace string, maxResults int, allAllowed map[string]bool) (selected, overflow []string) {
	box, ok := idx.toolboxByName[namespace]
	if !ok || box == nil {
		return nil, nil
	}
	names := make([]string, 0, len(box.toolNames))
	for name := range box.toolNames {
		if allAllowed != nil && !allAllowed[name] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return splitByCap(names, maxResults)
}

// splitByCap 把有序名单切成前 maxResults（selected）与其余（overflow）；
// 非正上限表示不切分。
func splitByCap(names []string, maxResults int) (selected, overflow []string) {
	if maxResults > 0 && len(names) > maxResults {
		return names[:maxResults], names[maxResults:]
	}
	return names, nil
}

// searchToolsByQueries 为每个 query 独立打分并取每工具最高分，排序后按
// 上限切分；namespace 为空时加 toolbox description bias 作同分 tiebreaker。
func (idx *Index) searchToolsByQueries(namespace string, queries []string, maxResults int, allAllowed map[string]bool) (selected, overflow []string) {
	candidatesSet, namespaceBias := idx.candidateSetWithBias(namespace, queries)
	if candidatesSet == nil {
		return nil, nil
	}
	if allAllowed != nil {
		filtered := make(map[string]struct{}, len(candidatesSet))
		for name := range candidatesSet {
			if allAllowed[name] {
				filtered[name] = struct{}{}
			}
		}
		candidatesSet = filtered
	}
	if len(candidatesSet) == 0 {
		return nil, nil
	}

	best := make(map[string]int, len(candidatesSet))
	for _, q := range queries {
		idx.scoreQueryInto(candidatesSet, q, best)
	}
	if len(best) == 0 {
		return nil, nil
	}
	if len(namespaceBias) > 0 {
		for name, raw := range best {
			if ns, ok := idx.namespaceByTool[name]; ok {
				if bonus := namespaceBias[ns]; bonus > 0 {
					best[name] = raw + bonus
				}
			}
		}
	}

	type candidate struct {
		name     string
		score    int
		partsLen int
	}
	candidates := make([]candidate, 0, len(best))
	for name, score := range best {
		partsLen := 0
		if meta := idx.metaByName[name]; meta != nil {
			partsLen = len(meta.Parts)
		}
		candidates = append(candidates, candidate{name: name, score: score, partsLen: partsLen})
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.partsLen != b.partsLen {
			return a.partsLen < b.partsLen
		}
		return a.name < b.name
	})
	ranked := make([]string, len(candidates))
	for i := range ranked {
		ranked[i] = candidates[i].name
	}
	return splitByCap(ranked, maxResults)
}

// candidateSetWithBias 解析关键词搜索候选集；namespace 为空时候选集为全部
// deferred 工具并返回 toolbox description bias。
func (idx *Index) candidateSetWithBias(namespace string, queries []string) (map[string]struct{}, map[string]int) {
	if namespace != "" {
		if box, ok := idx.toolboxByName[namespace]; ok {
			return box.toolNames, nil
		}
		return nil, nil
	}
	return idx.deferredNames, idx.scoreNamespacesByQueries(queries)
}

// scoreNamespacesByQueries 统计每个 toolbox 描述命中的 query term 数，低于
// namespaceBiasFloor 的不记分。
func (idx *Index) scoreNamespacesByQueries(queries []string) map[string]int {
	if len(queries) == 0 || len(idx.toolboxes) == 0 {
		return nil
	}
	termSet := make(map[string]struct{})
	for _, q := range queries {
		for _, tok := range tokenizeQuery(q) {
			if strings.HasPrefix(tok, "+") && len(tok) > 1 {
				tok = tok[1:]
			}
			if tok != "" {
				termSet[tok] = struct{}{}
			}
		}
	}
	if len(termSet) == 0 {
		return nil
	}
	terms := make([]string, 0, len(termSet))
	for t := range termSet {
		terms = append(terms, t)
	}
	patterns := compileTermPatterns(terms)
	scores := make(map[string]int, len(idx.toolboxes))
	for _, box := range idx.toolboxes {
		if box.description == "" {
			continue
		}
		descLower := strings.ToLower(box.description)
		hits := 0
		for _, term := range terms {
			if matchTermInText(term, descLower, patterns) {
				hits++
			}
		}
		if hits >= namespaceBiasFloor {
			scores[box.name] = hits
		}
	}
	return scores
}

// scoreQueryInto 对单个 query 打分并合并进 best（取最高分）。
func (idx *Index) scoreQueryInto(candidatesSet map[string]struct{}, query string, best map[string]int) {
	query = strings.TrimSpace(query)
	if query == "" {
		return
	}
	if canonical, ok := idx.nameByLower[strings.ToLower(query)]; ok {
		if _, inScope := candidatesSet[canonical]; inScope {
			if cur, ok := best[canonical]; !ok || exactNameScore > cur {
				best[canonical] = exactNameScore
			}
			return
		}
	}
	tokens := tokenizeQuery(query)
	if len(tokens) == 0 {
		return
	}
	requiredTerms, optionalTerms := parseQueryTerms(tokens)
	scoringTerms := buildScoringTerms(requiredTerms, optionalTerms)
	patterns := compileTermPatterns(scoringTerms)
	for name := range candidatesSet {
		meta := idx.metaByName[name]
		if meta == nil {
			continue
		}
		if len(requiredTerms) > 0 && !matchesAllRequired(meta, requiredTerms, patterns) {
			continue
		}
		if score := scoreToolForQuery(meta, scoringTerms, patterns); score > 0 {
			if cur, ok := best[name]; !ok || score > cur {
				best[name] = score
			}
		}
	}
}

// toolSummary 是单条命中：模型拿 input_schema 才能构造 call_tool 的 params。
type toolSummary struct {
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	InputSchema   *tool.Schema `json:"input_schema,omitempty"`
	AlreadyLoaded bool         `json:"already_loaded,omitempty"`
}

// formatSearchResult 输出 {status, tools, additional_candidates}。
func (idx *Index) formatSearchResult(tools, overflow []string, previouslyLoaded map[string]struct{}) string {
	summaries := make([]toolSummary, 0, len(tools))
	allAlreadyLoaded := len(tools) > 0
	anyAlreadyLoaded := false
	idx.mu.RLock()
	for _, name := range tools {
		desc := ""
		if meta, ok := idx.metaByName[name]; ok {
			desc = meta.Description
		}
		_, loaded := previouslyLoaded[name]
		if loaded {
			anyAlreadyLoaded = true
		} else {
			allAlreadyLoaded = false
		}
		summary := toolSummary{Name: name, Description: desc, AlreadyLoaded: loaded}
		if t, ok := idx.toolsByName[name]; ok && t != nil {
			if decl := t.Declaration(); decl != nil {
				summary.InputSchema = decl.InputSchema
			}
		}
		summaries = append(summaries, summary)
	}
	idx.mu.RUnlock()

	var status string
	switch {
	case len(tools) == 0:
		status = "No matches. Try different keywords, another namespace, or tool_names."
	case allAlreadyLoaded:
		status = "All matches were loaded earlier — invoke them with call_tool using their input_schema."
	case anyAlreadyLoaded:
		status = "Tools loaded. Invoke each with call_tool (tool_name + params matching its input_schema); entries with already_loaded=true were loaded earlier."
	default:
		status = "Tools loaded — invoke each with call_tool (tool_name + params matching its input_schema)."
	}
	if len(overflow) > 0 {
		status += " More matches in additional_candidates; load one with tool_names instead of re-searching."
	}
	return formatJSON(struct {
		Status               string        `json:"status"`
		Tools                []toolSummary `json:"tools"`
		AdditionalCandidates []string      `json:"additional_candidates,omitempty"`
	}{Status: status, Tools: summaries, AdditionalCandidates: overflow})
}

// allDeferredPermissions 一次取全量 deferred 权限；无过滤器时返回 nil（全放行）。
func (idx *Index) allDeferredPermissions(ctx context.Context) map[string]bool {
	if idx.permissionFilter == nil {
		return nil
	}
	idx.mu.RLock()
	names := make([]string, 0, len(idx.deferredNames))
	for name := range idx.deferredNames {
		names = append(names, name)
	}
	idx.mu.RUnlock()
	return idx.permissionFilter(ctx, names)
}

func trimNonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func toStringSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item] = struct{}{}
	}
	return set
}

func formatJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"status":"error","message":%q}`, err.Error())
	}
	return string(data)
}

// logWarn 统一日志出口：写框架日志门面（生产经 telemetry 桥接到 slog）。
func logWarn(ctx context.Context, msg string, args ...any) {
	log.WarnfContext(ctx, msg, args...)
}
