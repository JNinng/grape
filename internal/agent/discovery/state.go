package discovery

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"sort"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// loadDiscoveredTools 从会话状态读取已加载工具名；缺失或解析失败返回 nil。
func (idx *Index) loadDiscoveredTools(ctx context.Context, inv *agent.Invocation) []string {
	if inv == nil || inv.Session == nil {
		return nil
	}
	raw, ok := inv.Session.GetState(DiscoveredToolsStateKey)
	if !ok || len(raw) == 0 {
		return nil
	}
	var toolNames []string
	if err := json.Unmarshal(raw, &toolNames); err != nil {
		logWarn(ctx, "[discovery] failed to unmarshal discovered tools: %v", err)
		return nil
	}
	return toolNames
}

// discoveredToolsLock 返回会话对应的分片锁：FNV-1a 哈希 AppName/UserID/
// SessionID，NUL 分隔防字段拼接碰撞。
func (idx *Index) discoveredToolsLock(inv *agent.Invocation) *sync.Mutex {
	if inv == nil || inv.Session == nil {
		return nil
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(inv.Session.AppName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(inv.Session.UserID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(inv.Session.ID))
	return &idx.discoveredLocks[h.Sum32()%discoveredLockShards]
}

// saveDiscoveredTools 双写加载集合：先写本轮内存（后续回调立即可见），
// 再经 SessionService 落库（重启后由 GetSession 还原）。落库失败只记
// warn，不把已成功的 discover_tools 变成硬错误。
func (idx *Index) saveDiscoveredTools(ctx context.Context, inv *agent.Invocation, tools []string) {
	if inv == nil || inv.Session == nil {
		return
	}
	data, err := json.Marshal(tools)
	if err != nil {
		logWarn(ctx, "[discovery] failed to marshal discovered tools: %v", err)
		return
	}
	inv.Session.SetState(DiscoveredToolsStateKey, data)

	if inv.SessionService == nil {
		logWarn(ctx, "[discovery] SessionService is nil, discovered tools only in memory")
		return
	}
	key := session.Key{
		AppName:   inv.Session.AppName,
		UserID:    inv.Session.UserID,
		SessionID: inv.Session.ID,
	}
	if err := inv.SessionService.UpdateSessionState(ctx, key, session.StateMap{
		DiscoveredToolsStateKey: data,
	}); err != nil {
		logWarn(ctx, "[discovery] UpdateSessionState failed: %v", err)
	}
}

// appendDiscoveredTools 在会话分片锁内完成 load-merge-save：并行工具调用
// 共享同一 *session.Session，单键锁只保证单次读写，复合三步须外层持有。
// 新集合为空时不写（无结果无需刷新状态）。
func (idx *Index) appendDiscoveredTools(ctx context.Context, inv *agent.Invocation, newTools []string) {
	if len(newTools) == 0 {
		return
	}
	if mu := idx.discoveredToolsLock(inv); mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	toolSet := toStringSet(idx.loadDiscoveredTools(ctx, inv))
	for _, t := range newTools {
		toolSet[t] = struct{}{}
	}
	merged := make([]string, 0, len(toolSet))
	for t := range toolSet {
		merged = append(merged, t)
	}
	sort.Strings(merged)
	idx.saveDiscoveredTools(ctx, inv, merged)
}
