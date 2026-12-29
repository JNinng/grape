package discovery

import (
	"context"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// TestNew_when_exposure_empty_description_has_no_tool_names 验证空暴露名单：
// 描述披露 namespace 但不含任何 deferred 工具名。
func TestNew_when_exposure_empty_description_has_no_tool_names(t *testing.T) {
	idx := New(nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "search docs"),
		newFakeTool("list_knowledge_libraries", "list libraries"),
	)}))
	desc := idx.discoverToolsTool.Declaration().Description
	if !strings.Contains(desc, "knowledge") {
		t.Fatalf("discover_tools description must list the namespace:\n%s", desc)
	}
	for _, name := range []string{"search_internal_docs", "list_knowledge_libraries"} {
		if strings.Contains(desc, name) {
			t.Fatalf("discover_tools description leaks deferred tool %q:\n%s", name, desc)
		}
	}
	if callDesc := idx.callToolEntry.Declaration().Description; strings.Contains(callDesc, "search_internal_docs") {
		t.Fatalf("call_tool description leaks deferred tool name:\n%s", callDesc)
	}
}

// TestNew_when_exposed_names_renders_only_deferred_names 验证暴露名单：
// 名单内 deferred 名可写入描述；preset 与未知名字被忽略。
func TestNew_when_exposed_names_renders_only_deferred_names(t *testing.T) {
	preset := newFakeTool("echo", "echo text")
	idx := New([]tool.Tool{preset},
		WithToolboxes([]Toolbox{knowledgeBox(
			newFakeTool("search_internal_docs", "search docs"),
			newFakeTool("list_knowledge_libraries", "list libraries"),
		)}),
		WithExposedToolNames([]string{"search_internal_docs", "echo", "missing_tool"}),
	)
	desc := idx.discoverToolsTool.Declaration().Description
	if !strings.Contains(desc, "search_internal_docs") {
		t.Fatalf("exposed deferred name must be rendered:\n%s", desc)
	}
	if strings.Contains(desc, "list_knowledge_libraries") {
		t.Fatalf("unlisted deferred name must stay hidden:\n%s", desc)
	}
	if strings.Contains(desc, "echo") {
		t.Fatalf("preset name must not be rendered as a known deferred tool:\n%s", desc)
	}
	if strings.Contains(desc, "missing_tool") {
		t.Fatalf("unknown name must not be rendered:\n%s", desc)
	}
}

// TestNew_when_permission_filter_set_exposure_names_hidden 验证配置了权限
// 过滤器时静态描述不渲染暴露名单（无法按调用方判断可用性，宁可不披露）。
func TestNew_when_permission_filter_set_exposure_names_hidden(t *testing.T) {
	allowed := func(_ context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	idx := New(nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithPermissionFilter(allowed),
		WithExposedToolNames([]string{"search_internal_docs"}),
	)
	if desc := idx.discoverToolsTool.Declaration().Description; strings.Contains(desc, "search_internal_docs") {
		t.Fatalf("exposure list must not render with a permission filter:\n%s", desc)
	}
}

// TestTools_when_built_exposes_exactly_two_entries 验证工具面恒定两个入口。
func TestTools_when_built_exposes_exactly_two_entries(t *testing.T) {
	idx := New(nil, WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}))
	tools := idx.Tools()
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(tools))
	}
	if tools[0].Declaration().Name != DiscoverToolsToolName {
		t.Fatalf("first tool = %q, want %q", tools[0].Declaration().Name, DiscoverToolsToolName)
	}
	if tools[1].Declaration().Name != CallToolToolName {
		t.Fatalf("second tool = %q, want %q", tools[1].Declaration().Name, CallToolToolName)
	}
}

// TestNew_when_preset_registered_in_toolbox_stays_preset 验证 preset 不会被
// 藏进发现面：它不参与 queries 搜索，但仍可经 tool_names 精确加载。
func TestNew_when_preset_registered_in_toolbox_stays_preset(t *testing.T) {
	preset := newFakeTool("echo", "echo text")
	idx := New([]tool.Tool{preset}, WithToolboxes([]Toolbox{{Name: "misc", Tools: []tool.Tool{preset}}}))
	if _, deferred := idx.deferredNames["echo"]; deferred {
		t.Fatal("preset tool must not be registered as deferred")
	}
}
