package pg_sqlc

// 对话树会话名称的存储边界集成测试（真实 PostgreSQL，未设 GRAPE_TEST_*
// DSN 时跳过）：默认名随首个根提问同事务写入、重编辑根提问不覆盖改名、
// 改名落库后经新仓储实例仍可见、跨用户/跨租户与无名称行统一 NotFound。

import (
	"context"
	"errors"
	"testing"

	"grape/internal/biz"
)

// dialogueRepoTestThread 返回一个本测试专用的会话 ID（测试库每例独立，
// 同租户内保持唯一即可）。
func dialogueRepoTestThread(name string) string {
	return "dlg-" + name
}

// createDialogueRoot 写入一个根提问。
func createDialogueRoot(t *testing.T, repo biz.DialogueRepo, auth biz.Identity, threadID, nodeID, content, defaultName string) {
	t.Helper()
	node := &biz.DialogueNode{
		ThreadID: threadID,
		NodeID:   nodeID,
		Kind:     biz.DialogueNodeKindQuestion,
		Content:  content,
	}
	if err := repo.CreateQuestion(context.Background(), auth, node, defaultName); err != nil {
		t.Fatalf("create root question %s: %v", nodeID, err)
	}
}

// TestDialogueRepo_default_name_and_rename_persist 覆盖名称主链路：首个
// 根提问写入默认名，改名后重建仓储仍可读到，重编辑根提问不覆盖改后名。
func TestDialogueRepo_default_name_and_rename_persist(t *testing.T) {
	t.Parallel()
	d := setupTestDB(t)
	repo := NewDialogueRepo(d)
	auth := dictAuth(dictTenantSeeded)
	threadID := dialogueRepoTestThread("persist")

	createDialogueRoot(t, repo, auth, threadID, "q-1", "首个提问正文", "首个提问正文")

	threads, err := repo.ListThreads(context.Background(), auth)
	if err != nil {
		t.Fatalf("list threads: %v", err)
	}
	var name string
	for _, thread := range threads {
		if thread.ID == threadID {
			name = thread.Name
		}
	}
	if name != "首个提问正文" {
		t.Fatalf("thread name = %q, want default from first question", name)
	}

	if err := repo.RenameThread(context.Background(), auth, threadID, "用户改名"); err != nil {
		t.Fatalf("rename thread: %v", err)
	}

	// 重建仓储（等效服务重启）后名称仍从库里读出。
	rebuilt := NewDialogueRepo(d)
	names, err := rebuilt.ListThreadNames(context.Background(), auth, []string{threadID, "missing"})
	if err != nil {
		t.Fatalf("list thread names after rebuild: %v", err)
	}
	if names[threadID] != "用户改名" {
		t.Fatalf("name after rebuild = %q, want 用户改名", names[threadID])
	}
	if _, ok := names["missing"]; ok {
		t.Fatalf("missing thread must not appear in names: %v", names)
	}

	// 重编辑根提问（同 parent 新兄弟）带默认名：名称行已存在，不得覆盖。
	createDialogueRoot(t, repo, auth, threadID, "q-2", "重编辑后的提问", "重编辑后的提问")
	names, err = repo.ListThreadNames(context.Background(), auth, []string{threadID})
	if err != nil {
		t.Fatalf("list thread names after root edit: %v", err)
	}
	if names[threadID] != "用户改名" {
		t.Fatalf("name after root edit = %q, want user rename preserved", names[threadID])
	}
}

// TestDialogueRepo_rename_scopes_to_owner 验证改名归属：跨用户、跨租户
// 与无名称行统一 NotFound（不泄露存在性）。
func TestDialogueRepo_rename_scopes_to_owner(t *testing.T) {
	t.Parallel()
	d := setupTestDB(t)
	repo := NewDialogueRepo(d)
	auth := dictAuth(dictTenantSeeded)
	threadID := dialogueRepoTestThread("scope")
	createDialogueRoot(t, repo, auth, threadID, "q-1", "归属校验", "归属校验")

	otherUser := biz.Identity{TenantID: auth.TenantID, UserID: auth.UserID + 1}
	if err := repo.RenameThread(context.Background(), otherUser, threadID, "越权改名"); !errors.Is(err, biz.ErrDialogueThreadNotFound) {
		t.Fatalf("cross-user rename err = %v, want ErrDialogueThreadNotFound", err)
	}

	otherTenant := biz.Identity{TenantID: dictTenantEmpty, UserID: auth.UserID}
	if err := repo.RenameThread(context.Background(), otherTenant, threadID, "跨租户改名"); !errors.Is(err, biz.ErrDialogueThreadNotFound) {
		t.Fatalf("cross-tenant rename err = %v, want ErrDialogueThreadNotFound", err)
	}

	// 存量无树会话没有名称行。
	if err := repo.RenameThread(context.Background(), auth, dialogueRepoTestThread("legacy"), "存量改名"); !errors.Is(err, biz.ErrDialogueThreadNotFound) {
		t.Fatalf("legacy thread rename err = %v, want ErrDialogueThreadNotFound", err)
	}

	// 越权尝试后本人名称未被改动。
	names, err := repo.ListThreadNames(context.Background(), auth, []string{threadID})
	if err != nil {
		t.Fatalf("list thread names: %v", err)
	}
	if names[threadID] != "归属校验" {
		t.Fatalf("name = %q after rejected renames, want unchanged", names[threadID])
	}
}
