package discovery

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// TestDiscoverTools_when_exact_tool_names_load_returns_schema_and_loaded_flag
// 验证精确名加载：结果带 input_schema，首次 already_loaded=false，二次为
// true，且加载集合写入会话状态。
func TestDiscoverTools_when_exact_tool_names_load_returns_schema_and_loaded_flag(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "search docs"),
		newFakeTool("list_knowledge_libraries", "list libraries"),
	)}))
	out := f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)
	if len(out.Tools) != 1 || out.Tools[0].Name != "search_internal_docs" {
		t.Fatalf("selected = %v, want [search_internal_docs]", out.toolNames())
	}
	if out.Tools[0].InputSchema == nil {
		t.Fatal("selected tool must carry input_schema")
	}
	if out.Tools[0].AlreadyLoaded {
		t.Fatal("first load must not be marked already_loaded")
	}
	if got := f.loadedNames(t); !slices.Contains(got, "search_internal_docs") {
		t.Fatalf("session loaded set = %v, want search_internal_docs", got)
	}

	again := f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)
	if len(again.Tools) != 1 || !again.Tools[0].AlreadyLoaded {
		t.Fatalf("second load already_loaded = %+v, want true", again.Tools)
	}
}

// TestDiscoverTools_when_ascii_term_respects_word_boundary 验证 ASCII 词边界：
// get 不命中 target 内部的子串。
func TestDiscoverTools_when_ascii_term_respects_word_boundary(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("get_time", "return current time"),
		newFakeTool("target_tool", "operate on target"),
	)}))
	out := f.callSearch(t, `{"queries":["get"]}`)
	if got := out.toolNames(); !slices.Equal(got, []string{"get_time"}) {
		t.Fatalf("query get matched %v, want [get_time]", got)
	}
}

// TestDiscoverTools_when_chinese_term_matches_by_substring 验证中文 term 回退
// 子串匹配：文档 命中描述中的 知识库文档。
func TestDiscoverTools_when_chinese_term_matches_by_substring(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "搜索内部知识库文档"),
		newFakeTool("other_tool", "unrelated capability"),
	)}))
	out := f.callSearch(t, `{"queries":["文档"]}`)
	if got := out.toolNames(); !slices.Equal(got, []string{"search_internal_docs"}) {
		t.Fatalf("query 文档 matched %v, want [search_internal_docs]", got)
	}
}

// TestDiscoverTools_when_required_term_absent_excludes_tool 验证 + 前缀 AND
// 门控：required term 未命中即排除，命中则召回。
func TestDiscoverTools_when_required_term_absent_excludes_tool(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("get_time", "return current time"),
	)}))
	if got := f.callSearch(t, `{"queries":["+docs"]}`).toolNames(); len(got) != 0 {
		t.Fatalf("required term docs matched %v, want none", got)
	}
	if got := f.callSearch(t, `{"queries":["+time"]}`).toolNames(); !slices.Equal(got, []string{"get_time"}) {
		t.Fatalf("required term time matched %v, want [get_time]", got)
	}
}

// TestDiscoverTools_when_namespace_given_scopes_candidates 验证 namespace 限定
// 候选集；未知 namespace 返回目录错误负载。
func TestDiscoverTools_when_namespace_given_scopes_candidates(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{
		{Name: "knowledge", Description: "internal knowledge base", Tools: []tool.Tool{
			newFakeTool("alpha_lookup", "lookup records"),
		}},
		{Name: "ops", Description: "operations metrics", Tools: []tool.Tool{
			newFakeTool("beta_lookup", "lookup records"),
		}},
	}))
	out := f.callSearch(t, `{"queries":["lookup"],"namespace":"knowledge"}`)
	if got := out.toolNames(); !slices.Equal(got, []string{"alpha_lookup"}) {
		t.Fatalf("namespace knowledge matched %v, want [alpha_lookup]", got)
	}

	bad := f.callSearch(t, `{"queries":["lookup"],"namespace":"missing"}`)
	if bad.Status != "unknown_namespace" {
		t.Fatalf("status = %q, want unknown_namespace", bad.Status)
	}
	if len(bad.Tools) != 0 {
		t.Fatalf("unknown namespace returned tools %v", bad.toolNames())
	}
}

// TestDiscoverTools_when_namespace_only_lists_tools 验证无查询时列出 namespace
// 全部可用工具（按名排序）。
func TestDiscoverTools_when_namespace_only_lists_tools(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("list_knowledge_libraries", "list libraries"),
		newFakeTool("search_internal_docs", "search docs"),
	)}))
	out := f.callSearch(t, `{"namespace":"knowledge"}`)
	if got := out.toolNames(); !slices.Equal(got, []string{"list_knowledge_libraries", "search_internal_docs"}) {
		t.Fatalf("namespace listing = %v", got)
	}
}

// TestDiscoverTools_when_description_bias_breaks_tie 验证全局搜索的同分
// tiebreaker：命中工具箱描述的 namespace 加分后改变排序；无 bias 时按名字
// 排序（alpha 在前）。
func TestDiscoverTools_when_description_bias_breaks_tie(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{
		{Name: "knowledge", Description: "knowledge base", Tools: []tool.Tool{
			newFakeTool("zeta_lookup", "lookup records"),
		}},
		{Name: "ops", Description: "operations metrics", Tools: []tool.Tool{
			newFakeTool("alpha_lookup", "lookup records"),
		}},
	}))
	// lookup 不命中任何 toolbox 描述：同分按名字排序 → alpha。
	if got := f.callSearch(t, `{"queries":["lookup"],"max_results":1}`).toolNames(); !slices.Equal(got, []string{"alpha_lookup"}) {
		t.Fatalf("no-bias tiebreak = %v, want [alpha_lookup]", got)
	}
	// knowledge 命中 knowledge 工具箱描述：bias 让 zeta 反超。
	if got := f.callSearch(t, `{"queries":["lookup knowledge"],"max_results":1}`).toolNames(); !slices.Equal(got, []string{"zeta_lookup"}) {
		t.Fatalf("description bias tiebreak = %v, want [zeta_lookup]", got)
	}
}

// TestDiscoverTools_when_results_exceed_cap_splits_candidates 验证 max_results
// 切分：selected 带 schema，overflow 只给名字；缺省 5、模型上限 10。
func TestDiscoverTools_when_results_exceed_cap_splits_candidates(t *testing.T) {
	tools := make([]tool.Tool, 0, 12)
	for i := 1; i <= 12; i++ {
		tools = append(tools, newFakeTool(fmt.Sprintf("tool_%02d", i), "generic tool"))
	}
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(tools...)}))

	def := f.callSearch(t, `{"queries":["tool"]}`)
	if len(def.Tools) != 5 || len(def.AdditionalCandidates) != 7 {
		t.Fatalf("default split = %d selected / %d candidates, want 5 / 7",
			len(def.Tools), len(def.AdditionalCandidates))
	}
	for _, cand := range def.AdditionalCandidates {
		if slices.Contains(def.toolNames(), cand) {
			t.Fatalf("candidate %q must not also be selected", cand)
		}
	}

	capped := f.callSearch(t, `{"queries":["tool"],"max_results":100}`)
	if len(capped.Tools) != maxMaxResults || len(capped.AdditionalCandidates) != 2 {
		t.Fatalf("max_results=100 split = %d selected / %d candidates, want %d / 2",
			len(capped.Tools), len(capped.AdditionalCandidates), maxMaxResults)
	}

	small := f.callSearch(t, `{"queries":["tool"],"max_results":2}`)
	if len(small.Tools) != 2 || len(small.AdditionalCandidates) != 10 {
		t.Fatalf("max_results=2 split = %d selected / %d candidates, want 2 / 10",
			len(small.Tools), len(small.AdditionalCandidates))
	}
}

// TestDiscoverTools_when_permission_denied_excluded_before_cap 验证权限过滤先于
// 切分：被拒的高分工具不占名额，放行工具填满 max_results。
func TestDiscoverTools_when_permission_denied_excluded_before_cap(t *testing.T) {
	tools := make([]tool.Tool, 0, 7)
	for _, prefix := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		tools = append(tools, newFakeTool(prefix+"_tool", "generic tool"))
	}
	denied := map[string]bool{"a_tool": true, "b_tool": true}
	filter := func(_ context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, name := range names {
			out[name] = !denied[name]
		}
		return out
	}
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(tools...)}),
		WithPermissionFilter(filter),
	)
	out := f.callSearch(t, `{"queries":["tool"],"max_results":3}`)
	if got := out.toolNames(); !slices.Equal(got, []string{"c_tool", "d_tool", "e_tool"}) {
		t.Fatalf("permission-filtered selection = %v, want [c_tool d_tool e_tool]", got)
	}
	if len(out.AdditionalCandidates) != 2 {
		t.Fatalf("candidates = %v, want 2 remaining allowed tools", out.AdditionalCandidates)
	}
}

// TestDiscoverTools_when_invocation_missing_fails_closed 验证取不到 Invocation
// 时不披露任何发现结果（与 call_tool 的 fail-closed 同口径）。
func TestDiscoverTools_when_invocation_missing_fails_closed(t *testing.T) {
	idx := New(nil, WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}))
	out := callSearch(t, context.Background(), idx, `{"queries":["docs"]}`)
	if len(out.Tools) != 0 || len(out.AdditionalCandidates) != 0 {
		t.Fatalf("no-invocation search returned tools %v / candidates %v", out.toolNames(), out.AdditionalCandidates)
	}
}

// TestDiscoverTools_when_all_tools_denied_reports_no_matches 验证权限全拒时
// 搜索没有结果（停用工具箱的发现侧语义）。
func TestDiscoverTools_when_all_tools_denied_reports_no_matches(t *testing.T) {
	filter := func(_ context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, name := range names {
			out[name] = false
		}
		return out
	}
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithPermissionFilter(filter),
	)
	out := f.callSearch(t, `{"queries":["docs"]}`)
	if len(out.Tools) != 0 || len(out.AdditionalCandidates) != 0 {
		t.Fatalf("denied search returned tools %v / candidates %v", out.toolNames(), out.AdditionalCandidates)
	}
}
