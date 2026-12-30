package agent

// taskrun 装配对会话列表的影响（真库）：postgres 会话存储的 SQL
// LIMIT/OFFSET 分页下，装配 taskrun 的栈剔除 taskrun: 子会话并向后补
// 页——首批整页被子会话占满时仍凑足 limit 的主会话。由
// GRAPE_SESSION_TEST_ADMIN_DSN 门控，未设置即跳过（见 session_pg_test.go
// 的套件说明）。

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jninng/trpc_agent_go_ack/acktest"
)

// TestStackPG_when_taskRunEnabled_session_list_excludes_children_and_refills
// 同一 userKey 下 3 条主会话与 55 条 taskrun: 子会话（子会话后建、排在列
// 表前部）：limit=2 时首批 50 条几乎全为子会话，剔除后须补页凑足 2 条主
// 会话；limit=10 时返回全部 3 条主会话且不含任何子会话。
func TestStackPG_when_taskRunEnabled_session_list_excludes_children_and_refills(t *testing.T) {
	grapeUDSN := sessionSetupDatabase(t)
	svc, cleanup := sessionSvcUnderTest(t, grapeUDSN, time.Hour)
	t.Cleanup(cleanup)
	ctx := sessionIdentityContext()
	mains := []string{"thread-a", "thread-b", "thread-c"}
	for _, id := range mains {
		if _, err := svc.CreateSession(ctx, sessionKey(id), nil); err != nil {
			t.Fatalf("create main session %s: %v", id, err)
		}
	}
	for i := 0; i < 55; i++ {
		id := "taskrun:child-" + strconv.Itoa(i)
		if _, err := svc.CreateSession(ctx, sessionKey(id), nil); err != nil {
			t.Fatalf("create child session %s: %v", id, err)
		}
	}
	st, _ := newTaskRunTestStack(t, svc, acktest.NewScriptedModel("idle"), newStackTaskRunRepo())

	two := stackSessionListIDs(t, st.sessions, "?limit=2")

	if len(two) != 2 {
		t.Fatalf("limit=2 ids = %v, want exactly 2 main sessions after refill", two)
	}
	for _, id := range two {
		if !strings.HasPrefix(id, "thread-") {
			t.Fatalf("limit=2 ids = %v, child session %q leaked", two, id)
		}
	}

	all := stackSessionListIDs(t, st.sessions, "?limit=10")

	if want := []string{"thread-a", "thread-b", "thread-c"}; !slices.Equal(all, want) {
		t.Fatalf("limit=10 ids = %v, want %v (no child sessions)", all, want)
	}
}
