package httpapi

// SessionList 剔除规则的直测：前缀命中只去匹配项、未配置与空串前缀行为
// 不变、剔除后向后补页、扫描上限、补页途中出错原样透传、批大小随
// limit 抬升。补页的页次序用记录型分页替身固定（真实存储的排序依赖
// 时钟精度，不适合断言「第几页返回什么」）。

import (
	"context"
	"errors"
	nethttp "net/http"
	"slices"
	"strconv"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// sessionListPagedSessions 是按 offset 切片的会话存储替身：ids 即全量
// 会话（下标即 offset 顺序），ListSessions 按分页选项切片返回并记录
// 每次调用的 (offset, limit)；failAt 从 0 起，命中该次序的调用返回
// failErr（已计入调用记录）。其余方法经内嵌接口 nil 兜底（直测路径
// 不可达）。
type sessionListPagedSessions struct {
	session.Service
	ids     []string
	offsets []int
	limits  []int
	failAt  int
	failErr error
}

func (s *sessionListPagedSessions) ListSessions(_ context.Context, _ session.UserKey, opts ...session.Option) ([]*session.Session, error) {
	var o session.Options
	for _, opt := range opts {
		opt(&o)
	}
	offset, limit := 0, len(s.ids)
	if o.ListSessionPage != nil {
		offset, limit = o.ListSessionPage.Offset, o.ListSessionPage.Limit
	}
	s.offsets = append(s.offsets, offset)
	s.limits = append(s.limits, limit)
	if s.failErr != nil && len(s.offsets)-1 == s.failAt {
		return nil, s.failErr
	}
	if offset >= len(s.ids) {
		return []*session.Session{}, nil
	}
	end := min(offset+limit, len(s.ids))
	out := make([]*session.Session, 0, end-offset)
	for _, id := range s.ids[offset:end] {
		out = append(out, &session.Session{ID: id})
	}
	return out, nil
}

// sessionListIDsWith 生成 count 个「prefix + 递增序号」的会话 id。
func sessionListIDsWith(prefix string, count int) []string {
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		ids = append(ids, prefix+strconv.Itoa(i))
	}
	return ids
}

// sessionListExcludeIDs 以给定剔除前缀装配列表并直取首页，返回会话 id。
func sessionListExcludeIDs(t *testing.T, store session.Service, limit int, excludes ...string) []string {
	t.Helper()
	metas, err := NewSessionList(store, sessionListTestAppName, nil, excludes...).listSessions(context.Background(), "t-1:7", 0, limit)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	ids := make([]string, 0, len(metas))
	for _, meta := range metas {
		ids = append(ids, meta.ID)
	}
	return ids
}

// TestSessionList_when_exclude_prefix_matches_drops_only_matching_sessions
// 验证剔除规则只去掉命中前缀的会话：真实内存存储播种 thread 与
// taskrun: 两类各两条，配置 taskrun: 后端点恰返回两条 thread。
func TestSessionList_when_exclude_prefix_matches_drops_only_matching_sessions(t *testing.T) {
	_, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "thread", 2)
	seedSessionListSessions(t, memory, "t-1", 7, "taskrun:", 2)
	h := NewSessionList(memory, sessionListTestAppName, nil, "taskrun:")

	rec := sessionListDo(t, h, &sessionListTestIdentity, "?limit=10")

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	ids := sessionListIDs(t, rec.Body.String())
	slices.Sort(ids)
	if want := []string{"thread-0", "thread-1"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
}

// TestSessionList_when_exclude_prefix_unset_keeps_every_session 对照：
// 不配置剔除规则时同一存储两类会话全部返回（存量行为不变）。
func TestSessionList_when_exclude_prefix_unset_keeps_every_session(t *testing.T) {
	_, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "thread", 2)
	seedSessionListSessions(t, memory, "t-1", 7, "taskrun:", 2)

	ids := sessionListExcludeIDs(t, memory, 10)

	if len(ids) != 4 {
		t.Fatalf("ids = %v, want all 4 sessions", ids)
	}
}

// TestSessionList_when_exclude_prefix_empty_matches_nothing 空字符串前缀
// 不匹配任何会话（守卫 HasPrefix 对空前缀恒真的退化）。
func TestSessionList_when_exclude_prefix_empty_matches_nothing(t *testing.T) {
	_, memory := newSessionListFixture(t)
	seedSessionListSessions(t, memory, "t-1", 7, "taskrun:", 3)

	if ids := sessionListExcludeIDs(t, memory, 10, ""); len(ids) != 3 {
		t.Fatalf("ids = %v, want all 3 sessions kept by empty prefix", ids)
	}
}

// TestSessionList_when_first_pages_all_excluded_refills_from_later_pages
// 补页：前 55 条全被剔除、其后 5 条保留，limit=2 时首批（50 条）全部
// 剔除、第二批补足 2 条即停——恰两次调用，offset 依次 0、50。
func TestSessionList_when_first_pages_all_excluded_refills_from_later_pages(t *testing.T) {
	store := &sessionListPagedSessions{ids: append(sessionListIDsWith("taskrun:", 55), sessionListIDsWith("thread", 5)...)}

	ids := sessionListExcludeIDs(t, store, 2, "taskrun:")

	if want := []string{"thread0", "thread1"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if !slices.Equal(store.offsets, []int{0, 50}) {
		t.Fatalf("offsets = %v, want [0 50]", store.offsets)
	}
	if !slices.Equal(store.limits, []int{50, 50}) {
		t.Fatalf("limits = %v, want [50 50]", store.limits)
	}
}

// TestSessionList_when_limit_exceeds_scan_page_uses_limit_as_batch_size
// limit 大于扫描批下限时以 limit 为批大小：limit=80、前 80 条全被剔除
// → 每批 80、第二批返回余下 3 条并因不足一批而停止。
func TestSessionList_when_limit_exceeds_scan_page_uses_limit_as_batch_size(t *testing.T) {
	store := &sessionListPagedSessions{ids: append(sessionListIDsWith("taskrun:", 80), sessionListIDsWith("thread", 3)...)}

	ids := sessionListExcludeIDs(t, store, 80, "taskrun:")

	if want := []string{"thread0", "thread1", "thread2"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if !slices.Equal(store.offsets, []int{0, 80}) || !slices.Equal(store.limits, []int{80, 80}) {
		t.Fatalf("calls = %v/%v, want offsets [0 80] limits [80 80]", store.offsets, store.limits)
	}
}

// TestSessionList_when_every_scanned_page_excluded_stops_at_scan_limit
// 扫描上限：2000 条全被剔除、limit=5 时扫满 20 批（每批 50）即停，返回
// 空且不出错——宁少返回，不无限扫描。
func TestSessionList_when_every_scanned_page_excluded_stops_at_scan_limit(t *testing.T) {
	store := &sessionListPagedSessions{ids: sessionListIDsWith("taskrun:", 2000)}

	ids := sessionListExcludeIDs(t, store, 5, "taskrun:")

	if len(ids) != 0 {
		t.Fatalf("ids = %v, want empty", ids)
	}
	if len(store.offsets) != sessionListMaxScanPages {
		t.Fatalf("calls = %d, want %d", len(store.offsets), sessionListMaxScanPages)
	}
	if last := store.offsets[len(store.offsets)-1]; last != (sessionListMaxScanPages-1)*sessionListScanPage {
		t.Fatalf("last offset = %d, want %d", last, (sessionListMaxScanPages-1)*sessionListScanPage)
	}
}

// TestSessionList_when_refill_page_errors_propagates_error 补页途中存储
// 出错：第二批失败时错误原样透传，不吞成首批的部分结果。
func TestSessionList_when_refill_page_errors_propagates_error(t *testing.T) {
	boom := errors.New("boom")
	store := &sessionListPagedSessions{ids: sessionListIDsWith("taskrun:", 100), failAt: 1, failErr: boom}

	ids, err := NewSessionList(store, sessionListTestAppName, nil, "taskrun:").listSessions(context.Background(), "t-1:7", 0, 3)

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if ids != nil {
		t.Fatalf("ids = %v, want nil on error", ids)
	}
	if len(store.offsets) != 2 {
		t.Fatalf("calls = %d, want 2 (second fails)", len(store.offsets))
	}
}

// TestSessionList_when_storage_drained_before_limit_returns_rest 扫完仍有
// 不足 limit：只返回已凑到的保留项，不报错。
func TestSessionList_when_storage_drained_before_limit_returns_rest(t *testing.T) {
	store := &sessionListPagedSessions{ids: append(sessionListIDsWith("taskrun:", 10), "thread0")}

	ids := sessionListExcludeIDs(t, store, 20, "taskrun:")

	if want := []string{"thread0"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if len(store.offsets) != 1 {
		t.Fatalf("calls = %d, want 1 (11 rows < batch 50, no further page)", len(store.offsets))
	}
}
