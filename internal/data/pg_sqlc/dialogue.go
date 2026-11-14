package pg_sqlc

import (
	"context"
	"errors"

	"grape/internal/biz"
	"grape/internal/data/pg_sqlc/gen"

	"github.com/jackc/pgx/v5"
)

// dialogueRepo 是 biz.DialogueRepo 的 PostgreSQL 实现
// （public.agent_dialogue_node）。全部操作经会话门面在租户事务内执行
// （RLS）；数据行查询每条显式携带认证租户 + 属主过滤——参数取自认证
// 身份而非请求侧输入，RLS 被关闭时跨租户、跨用户仍不可见（应用层兜底，
// 与授权存储口径一致）。
type dialogueRepo struct {
	data *Data
}

// NewDialogueRepo 构造对话树仓储。
func NewDialogueRepo(data *Data) biz.DialogueRepo {
	return &dialogueRepo{data: data}
}

// toBizDialogueNode 将持久化行转换为领域模型（列与 biz.DialogueNode
// 一一对应，同一 DO 贯穿全程；parent_id/run_id 的 NULL 以空串呈现，
// 根节点与无运行关联共用「空 = 无」语义）。
func toBizDialogueNode(po *gen.AgentDialogueNode) *biz.DialogueNode {
	node := &biz.DialogueNode{
		ThreadID:     po.ThreadID,
		NodeID:       po.NodeID,
		ParentID:     "",
		Kind:         po.Kind,
		Content:      po.Content,
		RunID:        "",
		SiblingOrder: po.SiblingOrder,
		Selected:     po.Selected,
		CreatedAt:    tsToTime(po.CreatedAt),
	}
	if po.ParentID != nil {
		node.ParentID = *po.ParentID
	}
	if po.RunID != nil {
		node.RunID = *po.RunID
	}
	return node
}

// dialogueParentArg 归一根组 parent：空串回 NULL，配合 IS NOT DISTINCT
// FROM 的组归一比较（不落空串哨兵列）。
func dialogueParentArg(parentID string) *string {
	if parentID == "" {
		return nil
	}
	return &parentID
}

// CreateQuestion 写入提问节点：单事务内「分叉组内清零 selected → 组内
// max+1 定序 → 插入并置 selected」。清零对普通继续（新组为空）命中 0
// 行，与重编辑共用同一形态。
func (r *dialogueRepo) CreateQuestion(ctx context.Context, auth biz.Identity, node *biz.DialogueNode) error {
	return r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		if _, err := s.Q().ClearAgentDialogueForkSelection(ctx, gen.ClearAgentDialogueForkSelectionParams{
			UpdatedBy: &auth.UserID,
			TenantID:  auth.TenantID,
			UserID:    auth.UserID,
			ThreadID:  node.ThreadID,
			ParentID:  dialogueParentArg(node.ParentID),
		}); err != nil {
			return err
		}
		maxOrder, err := s.Q().GetAgentDialogueMaxSiblingOrder(ctx, gen.GetAgentDialogueMaxSiblingOrderParams{
			TenantID: auth.TenantID,
			UserID:   auth.UserID,
			ThreadID: node.ThreadID,
			ParentID: dialogueParentArg(node.ParentID),
		})
		if err != nil {
			return err
		}
		_, err = s.Q().InsertAgentDialogueNode(ctx, gen.InsertAgentDialogueNodeParams{
			ID:           newID(),
			TenantID:     auth.TenantID,
			UserID:       auth.UserID,
			ThreadID:     node.ThreadID,
			NodeID:       node.NodeID,
			ParentID:     dialogueParentArg(node.ParentID),
			Kind:         node.Kind,
			Content:      node.Content,
			RunID:        nil,
			SiblingOrder: maxOrder + 1,
			Selected:     true,
			CreatedBy:    auth.UserID,
		})
		return err
	})
}

// SubmitAnswer 写入回答节点：A 行命中部分唯一索引（重复提交回答）时
// ON CONFLICT 跳过，0 行以 ErrDialogueAnswerExists 拒绝。
func (r *dialogueRepo) SubmitAnswer(ctx context.Context, auth biz.Identity, node *biz.DialogueNode) error {
	return r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().InsertAgentDialogueNode(ctx, gen.InsertAgentDialogueNodeParams{
			ID:           newID(),
			TenantID:     auth.TenantID,
			UserID:       auth.UserID,
			ThreadID:     node.ThreadID,
			NodeID:       node.NodeID,
			ParentID:     dialogueParentArg(node.ParentID),
			Kind:         node.Kind,
			Content:      node.Content,
			RunID:        &node.RunID,
			SiblingOrder: 1,
			Selected:     false,
			CreatedBy:    auth.UserID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return biz.ErrDialogueAnswerExists
		}
		return nil
	})
}

// FindNode 按属主取节点；不存在、跨租户或跨用户统一 NotFound（不泄露
// 存在性）。
func (r *dialogueRepo) FindNode(ctx context.Context, auth biz.Identity, nodeID string) (*biz.DialogueNode, error) {
	var out *biz.DialogueNode
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		row, err := s.Q().GetAgentDialogueNode(ctx, gen.GetAgentDialogueNodeParams{
			TenantID: auth.TenantID,
			UserID:   auth.UserID,
			NodeID:   nodeID,
		})
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return biz.ErrDialogueNodeNotFound
		}
		out = toBizDialogueNode(&row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListThread 拉取属主下某会话的全量节点（created_at, id 序）。
func (r *dialogueRepo) ListThread(ctx context.Context, auth biz.Identity, threadID string) ([]*biz.DialogueNode, error) {
	var out []*biz.DialogueNode
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ListAgentDialogueNodesByThread(ctx, gen.ListAgentDialogueNodesByThreadParams{
			TenantID: auth.TenantID,
			UserID:   auth.UserID,
			ThreadID: threadID,
		})
		if err != nil {
			return err
		}
		out = make([]*biz.DialogueNode, 0, len(rows))
		for i := range rows {
			out = append(out, toBizDialogueNode(&rows[i]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListThreads 按属主列对话树元数据（活动时间降序），供会话侧栏。
func (r *dialogueRepo) ListThreads(ctx context.Context, auth biz.Identity) ([]*biz.DialogueThread, error) {
	var out []*biz.DialogueThread
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ListAgentDialogueThreads(ctx, gen.ListAgentDialogueThreadsParams{
			TenantID: auth.TenantID,
			UserID:   auth.UserID,
		})
		if err != nil {
			return err
		}
		out = make([]*biz.DialogueThread, 0, len(rows))
		for i := range rows {
			out = append(out, &biz.DialogueThread{
				ID:        rows[i].ThreadID,
				CreatedAt: tsToTime(rows[i].CreatedAt),
				UpdatedAt: tsToTime(rows[i].UpdatedAt),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SwitchMainline 切换主线：单事务内「目标分叉组内清零 → 目标置位」，
// 目标不存在或非 Q 更新 0 行即 NotFound。
func (r *dialogueRepo) SwitchMainline(ctx context.Context, auth biz.Identity, threadID, nodeID string) error {
	return r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		node, err := s.Q().GetAgentDialogueNode(ctx, gen.GetAgentDialogueNodeParams{
			TenantID: auth.TenantID,
			UserID:   auth.UserID,
			NodeID:   nodeID,
		})
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return biz.ErrDialogueNodeNotFound
		}
		if node.Kind != biz.DialogueNodeKindQuestion {
			return biz.ErrDialogueInvalidArgument
		}
		if _, err := s.Q().ClearAgentDialogueForkSelection(ctx, gen.ClearAgentDialogueForkSelectionParams{
			UpdatedBy: &auth.UserID,
			TenantID:  auth.TenantID,
			UserID:    auth.UserID,
			ThreadID:  threadID,
			ParentID:  node.ParentID,
		}); err != nil {
			return err
		}
		rows, err := s.Q().SelectAgentDialogueNode(ctx, gen.SelectAgentDialogueNodeParams{
			UpdatedBy: &auth.UserID,
			TenantID:  auth.TenantID,
			UserID:    auth.UserID,
			ThreadID:  threadID,
			NodeID:    nodeID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return biz.ErrDialogueNodeNotFound
		}
		return nil
	})
}
