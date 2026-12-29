package pg_sqlc

// agentSessionMaintenance 实现 biz.FacilityMaintenance：框架
// trpc-agent-go session/postgres 内置 TTL 清理任务的接管面。框架清理
// 任务不启用——它以 context.Background() 发语句，租户 RLS 下必然在
// 适配层 Client 的身份校验处失败（见 internal/agent/session_client.go）；
// 过期数据的清理由本实现经 ops 槽（grape_ops_u，BYPASSRLS 豁免行级
// 安全）承担，语义与框架内置清理一致（软删默认形态）。
//
// TTL 语义取自 conf agent.session_storage 四项（与框架逐项对应，0 =
// 永不过期即该表无清理对象）；track 事件 TTL 未设置时沿用 session TTL
// （框架 effectiveTrackEventTTL 同款）。事件表按会话粒度判定：会话
// 末次更新早于 TTL 窗口时整会话软删（框架 softDeleteExpiredTableInTx
// 的 events 特例同款）；其余表按行 expires_at 判定。
//
// 保留期口径与执行归属见根目录 operations.md「保留期与归档统一口径」。

import (
	"context"
	"fmt"
	"time"

	"grape/internal/biz"
	"grape/internal/conf"
)

// agentSessionMaintenance 持运维句柄与 TTL 配置：独立于业务主库句柄，
// 与会话存取路径互不感知。
type agentSessionMaintenance struct {
	ops *OpsData
	ttl agentSessionTTLs
}

// agentSessionTTLs 是框架清理语义的 TTL 集（0 = 该表无过期数据）。
type agentSessionTTLs struct {
	session    time.Duration // session states / events / summaries
	trackEvent time.Duration // track events（0 = 沿用 session）
	appState   time.Duration // app states（RLS 豁免表，清理同框架一并承担）
	userState  time.Duration // user states
}

// NewAgentSessionMaintenance 构造框架清理接管面：TTL 翻译自
// conf agent.session_storage，与框架 provider.go 的翻译同口径
// （track 事件 0 值不显式生效，沿用 session TTL）。返回具体类型而非
// 契约接口：wire 按类型装配，同型双接口提供者无法区分，聚合点
// （NewPgsqlcFacilityMaintenances）负责转成契约切片。
func NewAgentSessionMaintenance(c *conf.Agent, ops *OpsData) *agentSessionMaintenance {
	ss := c.GetSessionStorage()
	ttl := agentSessionTTLs{
		session:   ss.GetSessionTtl().AsDuration(),
		appState:  ss.GetAppStateTtl().AsDuration(),
		userState: ss.GetUserStateTtl().AsDuration(),
	}
	if t := ss.GetTrackEventTtl().AsDuration(); t > 0 {
		ttl.trackEvent = t
	} else {
		ttl.trackEvent = ttl.session
	}
	return &agentSessionMaintenance{ops: ops, ttl: ttl}
}

// Facility 返回设施名。
func (*agentSessionMaintenance) Facility() string { return "agent_session" }

// agentSessionTables 是清理对象清单（表名 + 生效 TTL）：与框架
// cleanupExpiredData 的 tasks 一致。事件表在本清单内但 ttl 置 0，
// 由 Maintain 的会话粒度特判处理（见 softDeleteExpiredEvents）。
func (m *agentSessionMaintenance) agentSessionTables() []struct {
	table string
	ttl   time.Duration
} {
	return []struct {
		table string
		ttl   time.Duration
	}{
		{"agent.agent_session_states", m.ttl.session},
		{"agent.agent_session_events", 0}, // 会话粒度特判，见 softDeleteExpiredEvents
		{"agent.agent_session_track_events", m.ttl.trackEvent},
		{"agent.agent_session_summaries", m.ttl.session},
		{"agent.agent_app_states", m.ttl.appState},
		{"agent.agent_user_states", m.ttl.userState},
	}
}

// Maintain 执行一轮过期清理：软删过期行（deleted_at 置位，与框架
// 软删默认形态一致，证据行保留供对账）。动作先判后删，全零 TTL 即
// 整轮跳过（Performed=false 留痕）。跨租户资格由 ops 角色 BYPASSRLS
// 承担，无租户上下文是文档化的设施维护面例外。
func (m *agentSessionMaintenance) Maintain(ctx context.Context) (biz.MaintenanceReport, error) {
	report := biz.MaintenanceReport{}
	if m.ttl.session <= 0 && m.ttl.trackEvent <= 0 && m.ttl.appState <= 0 && m.ttl.userState <= 0 {
		report.Actions = append(report.Actions, biz.MaintenanceAction{
			Kind: "soft_delete_expired", Target: "agent.agent_session_*",
			Note: "all TTLs are zero, nothing expires",
		})
		return report, nil
	}

	// 与框架清理同时钟口径：进程时间（pkg/utc 固定 UTC）。
	now := time.Now().UTC()

	for _, t := range m.agentSessionTables() {
		if t.table == "agent.agent_session_events" {
			action, err := m.softDeleteExpiredEvents(ctx, now)
			if err != nil {
				return report, err
			}
			report.Actions = append(report.Actions, action)
			continue
		}
		if t.ttl <= 0 {
			continue
		}
		tag, err := m.ops.db.Exec(ctx,
			`UPDATE `+t.table+` SET deleted_at = $1
			 WHERE expires_at IS NOT NULL AND expires_at <= $1 AND deleted_at IS NULL`, now)
		if err != nil {
			return report, fmt.Errorf("pg_sqlc: soft delete expired %s: %w", t.table, err)
		}
		report.Actions = append(report.Actions, biz.MaintenanceAction{
			Kind: "soft_delete_expired", Target: t.table,
			Rows: tag.RowsAffected(), Performed: tag.RowsAffected() > 0,
		})
	}
	return report, nil
}

// softDeleteExpiredEvents 按会话粒度软删过期事件：会话末次更新（含
// 未过期行）早于 TTL 窗口时，该会话全部行一并置 deleted_at（框架
// events 特判同款：事件与会话同生命周期，逐行 expires_at 不作判定）。
// session TTL 为 0 时无过期会话，跳过留痕。
func (m *agentSessionMaintenance) softDeleteExpiredEvents(ctx context.Context, now time.Time) (biz.MaintenanceAction, error) {
	action := biz.MaintenanceAction{Kind: "soft_delete_expired_sessions",
		Target: "agent.agent_session_events"}
	if m.ttl.session <= 0 {
		action.Note = "session ttl is zero"
		return action, nil
	}
	cutoff := now.Add(-m.ttl.session)
	tag, err := m.ops.db.Exec(ctx, `
		UPDATE agent.agent_session_events e SET deleted_at = $1
		WHERE deleted_at IS NULL AND (app_name, user_id, session_id) IN (
			SELECT app_name, user_id, session_id FROM agent.agent_session_events
			WHERE deleted_at IS NULL
			GROUP BY app_name, user_id, session_id
			HAVING max(updated_at) < $2)`, now, cutoff)
	if err != nil {
		return action, fmt.Errorf("pg_sqlc: soft delete expired sessions in %s: %w", action.Target, err)
	}
	action.Rows = tag.RowsAffected()
	action.Performed = tag.RowsAffected() > 0
	return action, nil
}
