package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// TestLoadedToolsStateKey_matches_framework_key 验证会话状态键与框架同名，
// 存量会话的加载集合可直接沿用。
func TestLoadedToolsStateKey_matches_framework_key(t *testing.T) {
	if DiscoveredToolsStateKey != "tool_search:discovered_tools" {
		t.Fatalf("state key = %q, want tool_search:discovered_tools", DiscoveredToolsStateKey)
	}
}

// TestToolSearch_when_loaded_persists_to_session_service 验证双写的落库侧：
// 加载集合经 UpdateSessionState 写入会话存储。
func TestToolSearch_when_loaded_persists_to_session_service(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "search docs"),
	)}))
	f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)

	got, err := f.svc.GetSession(context.Background(),
		session.Key{AppName: testAppName, UserID: testUserID, SessionID: testSessionID})
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	raw, ok := got.GetState(DiscoveredToolsStateKey)
	if !ok {
		t.Fatal("persisted session state missing loaded set")
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		t.Fatalf("unmarshal persisted state: %v", err)
	}
	if !slices.Contains(names, "search_internal_docs") {
		t.Fatalf("persisted loaded set = %v", names)
	}
}

// TestToolSearch_when_concurrent_loads_merge_without_loss 验证按会话分片锁：
// 并发加载不同工具后集合完整，无互相覆盖。
func TestToolSearch_when_concurrent_loads_merge_without_loss(t *testing.T) {
	const n = 20
	tools := make([]tool.Tool, 0, n)
	names := make([]string, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("tool_%02d", i)
		names = append(names, name)
		tools = append(tools, newFakeTool(name, "generic tool"))
	}
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(tools...)}))

	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			args := fmt.Appendf(nil, `{"tool_names":[%q]}`, name)
			if _, err := f.index.Tools()[0].(tool.CallableTool).Call(f.ctx, args); err != nil {
				t.Errorf("concurrent tool_search %s: %v", name, err)
			}
		}(name)
	}
	wg.Wait()

	got := f.loadedNames(t)
	if len(got) != n {
		t.Fatalf("loaded set size = %d, want %d: %v", len(got), n, got)
	}
	for _, name := range names {
		if !slices.Contains(got, name) {
			t.Fatalf("loaded set missing %q: %v", name, got)
		}
	}
}

// failingUpdateService 让落库失败：验证 UpdateSessionState 失败只记 warn，
// 不反噬本轮内存态与 tool_search 成功。
type failingUpdateService struct {
	session.Service
}

func (failingUpdateService) UpdateSessionState(context.Context, session.Key, session.StateMap) error {
	return errors.New("update failed")
}

// TestToolSearch_when_update_fails_keeps_in_memory_state 验证落库失败时
// 内存态仍然写入且调用成功。
func TestToolSearch_when_update_fails_keeps_in_memory_state(t *testing.T) {
	svc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = svc.Close() })
	ctx := context.Background()
	sess, err := svc.CreateSession(ctx,
		session.Key{AppName: testAppName, UserID: testUserID, SessionID: testSessionID}, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	inv := &agent.Invocation{Session: sess, SessionService: failingUpdateService{svc}}
	execCtx := agent.NewInvocationContext(ctx, inv)
	idx := New(nil, WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}))

	out := callSearch(t, execCtx, idx, `{"tool_names":["search_internal_docs"]}`)
	if len(out.Tools) != 1 {
		t.Fatalf("search result = %+v, want one loaded tool", out)
	}
	if raw, ok := sess.GetState(DiscoveredToolsStateKey); !ok || len(raw) == 0 {
		t.Fatal("in-memory loaded set not written after persistence failure")
	}
}

// TestToolSearch_when_state_corrupt_treats_as_empty 验证损坏状态按空集合
// 处理，不阻断发现。
func TestToolSearch_when_state_corrupt_treats_as_empty(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "search docs"),
	)}))
	f.sess.SetState(DiscoveredToolsStateKey, []byte("not-json"))

	out := f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)
	if len(out.Tools) != 1 || out.Tools[0].Name != "search_internal_docs" {
		t.Fatalf("search result = %+v, want recovered tool", out)
	}
}
