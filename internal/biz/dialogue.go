package biz

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
)

// 对话树的错误语义：
//   - ErrDialogueInvalidArgument：入参非法（空正文、未知方向、目标无该
//     方向兄弟等）；
//   - ErrDialogueNodeNotFound：节点不存在、跨租户/跨用户不可见或 thread
//     与节点归属不一致——统一 NotFound，不泄露存在性；
//   - ErrDialogueAnswerExists：同一提问的回答已提交（A 行部分唯一索引
//     命中），重复提交以冲突拒绝。
var (
	ErrDialogueInvalidArgument = kratoserrors.BadRequest("AGENT_DIALOGUE_INVALID_ARGUMENT", "invalid agent dialogue argument")
	ErrDialogueNodeNotFound    = kratoserrors.NotFound("AGENT_DIALOGUE_NODE_NOT_FOUND", "agent dialogue node not found")
	ErrDialogueThreadNotFound  = kratoserrors.NotFound("AGENT_DIALOGUE_THREAD_NOT_FOUND", "agent dialogue thread not found")
	ErrDialogueAnswerExists    = kratoserrors.Conflict("AGENT_DIALOGUE_ANSWER_EXISTS", "agent dialogue answer already exists")
)

// 会话名称约束：默认名按 rune 截断到 30 字（超长加省略号），用户改名上限
// 128 字符（与表列 varchar(128) 一致）。
const (
	dialogueThreadNameLimit    = 30
	dialogueThreadNameMaxRunes = 128
)

// 节点类型封闭词表：q 提问 / a 回答（与表 CHECK 约束一致）。
const (
	DialogueNodeKindQuestion = "q"
	DialogueNodeKindAnswer   = "a"
)

// DialogueNode 是对话树节点的领域模型：Q 存提问原文、A 存运行关联
// （run_id），分叉与主线选择随节点落库。ParentID 空串即根（表内为
// NULL，仓储层换形）。RunID 是该轮运行的 AG-UI runId：运行启动时由
// 适配层锚定落库在 A 行（Q 创建先于运行启动，创建时运行 ID 尚不存在）。
type DialogueNode struct {
	ThreadID string
	NodeID   string
	ParentID string
	Kind     string
	Content  string
	RunID    string
	// SiblingOrder 是同分叉点内从左到右的序号；Selected 标出该分叉点
	// 的主线选择（仅 Q 有意义）。
	SiblingOrder int32
	Selected     bool
	CreatedAt    time.Time
}

// DialogueThread 是对话树的侧栏元数据（id/name/createdAt/updatedAt）。
// Name 为空串表示该会话尚无业务名称（本功能上线前的会话没有名称行），
// 展示层回退短 ID。
type DialogueThread struct {
	ID        string
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DialogueTree 是整树投影：Nodes 为全量节点，Mainline 为主线 nodeId
// 序列（根→叶），前端据此渲染 ‹ i/n › 切换控件与重编辑预填。
type DialogueTree struct {
	ThreadID string
	Nodes    []*DialogueNode
	Mainline []string
}

// DialogueRepo 是对话树仓储接口。全部实现必须经存储层会话门面在租户
// 事务内执行（RLS），且每条查询显式携带认证租户 + 属主过滤（RLS 关闭
// 场景的应用层兜底，与授权存储口径一致）。
type DialogueRepo interface {
	// CreateQuestion 写入一个提问节点：单事务内「分叉组内清零 selected →
	// 组内 max+1 定序 → 插入并置 selected」，重编辑与普通继续统一走它；
	// defaultName 非空时同事务补写会话默认名（已有名称行则跳过）。
	CreateQuestion(ctx context.Context, auth Identity, node *DialogueNode, defaultName string) error
	// SubmitAnswer 写入一个回答节点（父为提问、run_id 落库）：A 行部分
	// 唯一索引防重复，命中冲突返回 ErrDialogueAnswerExists（用例层的
	// AnchorAnswer 以幂等语义消费它）。
	SubmitAnswer(ctx context.Context, auth Identity, node *DialogueNode) error
	// FindNode 按属主取节点；不存在/跨租户/跨用户返回
	// ErrDialogueNodeNotFound。
	FindNode(ctx context.Context, auth Identity, nodeID string) (*DialogueNode, error)
	// ListThread 拉取属主下某会话的全量节点（created_at, id 序）；树
	// 投影与主线推导在用例层完成。
	ListThread(ctx context.Context, auth Identity, threadID string) ([]*DialogueNode, error)
	// ListThreads 按属主列对话树元数据（活动时间降序），供会话侧栏。
	ListThreads(ctx context.Context, auth Identity) ([]*DialogueThread, error)
	// ListThreadNames 按属主批量取会话名称（缺行即无业务名）。
	ListThreadNames(ctx context.Context, auth Identity, threadIDs []string) (map[string]string, error)
	// RenameThread 显式改名：行不存在（含跨租户/跨用户）返回
	// ErrDialogueThreadNotFound。
	RenameThread(ctx context.Context, auth Identity, threadID, name string) error
	// SwitchMainline 切换主线：单事务内「目标分叉组内清零 → 目标置位」。
	SwitchMainline(ctx context.Context, auth Identity, threadID, nodeID string) error
}

// DialogueUsecase 是对话树用例：question/answer/switch/树投影的领域
// 入口与分支 filter key 推导（运行模型注入用）。分支 key 只在内存推导，
// 不落库；主线切换不改写任何已落库事件。
type DialogueUsecase struct {
	repo DialogueRepo
}

// NewDialogueUsecase 构造对话树用例。
func NewDialogueUsecase(repo DialogueRepo) *DialogueUsecase {
	return &DialogueUsecase{repo: repo}
}

// newDialogueNodeID 生成树内节点 ID：16 字节 crypto/rand 十六进制（128
// 位熵）。节点 ID 全局唯一是分支 key 无碰撞的前提，且不经数据库发号
// （创建 Q 与运行启动之间不能引入额外往返失败面）。
func newDialogueNodeID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败即拒绝创建（不回退弱源）。
		return ""
	}
	return hex.EncodeToString(b[:])
}

// CreateQuestion 创建提问节点：editOf 为空即普通继续（父为主线叶，树为
// 空时为根 Q）；非空即重编辑（在 editOf 的分叉组内生成兄弟并接管主线
// 选择）。返回新节点（调用方以 nodeId 发起运行）。
func (uc *DialogueUsecase) CreateQuestion(ctx context.Context, auth Identity, threadID, content, editOf string) (*DialogueNode, error) {
	if threadID == "" || strings.TrimSpace(content) == "" {
		return nil, ErrDialogueInvalidArgument
	}
	nodeID := newDialogueNodeID()
	if nodeID == "" {
		return nil, ErrDialogueInvalidArgument
	}
	parent := ""
	if editOf != "" {
		edit, err := uc.repo.FindNode(ctx, auth, editOf)
		if err != nil {
			return nil, err
		}
		if edit.Kind != DialogueNodeKindQuestion {
			return nil, ErrDialogueInvalidArgument
		}
		parent = edit.ParentID
	} else {
		nodes, err := uc.repo.ListThread(ctx, auth, threadID)
		if err != nil {
			return nil, err
		}
		if len(nodes) > 0 {
			mainline := DialogueMainline(nodes)
			parent = mainline[len(mainline)-1].NodeID
		}
	}
	node := &DialogueNode{
		ThreadID: threadID,
		NodeID:   nodeID,
		ParentID: parent,
		Kind:     DialogueNodeKindQuestion,
		Content:  content,
	}
	// 根提问（parent 为空）是会话首个提问：同事务补写默认名；重编辑根
	// 提问时名称行已存在，仓储的 ON CONFLICT DO NOTHING 保证不覆盖用户
	// 改名。
	defaultName := ""
	if parent == "" {
		defaultName = defaultDialogueThreadName(content)
	}
	if err := uc.repo.CreateQuestion(ctx, auth, node, defaultName); err != nil {
		return nil, err
	}
	return node, nil
}

// defaultDialogueThreadName 由首个提问正文生成默认会话名：换行与连续
// 空白归一为单个空格，按 rune 截断到 dialogueThreadNameLimit，超长加
// 省略号；提问正文本身保持原样落库。
func defaultDialogueThreadName(content string) string {
	normalized := strings.Join(strings.Fields(content), " ")
	runes := []rune(normalized)
	if len(runes) <= dialogueThreadNameLimit {
		return normalized
	}
	return string(runes[:dialogueThreadNameLimit]) + "…"
}

// AnchorAnswer 服务端锚定回答行：运行启动时由适配层把 runId 写在 A 行
// （父为提问），主线快照据此把本轮消息划进主线视图——锚定先于输出，
// 客户端中途离开（刷新/断连）不影响该轮进入主线。幂等：A 行部分唯一
// 索引命中（该提问已有回答行）即成功返回——恢复续跑（换了 runId 的
// 重入运行）有意借此不复锚，A 行保留原始 runId，续跑段的消息由历史收
// 集侧按工具调用关联归属到该轮（见 internal/agent 的锚定说明）；
// thread 与提问归属不一致以 NotFound 拒绝（不泄露存在性）。
func (uc *DialogueUsecase) AnchorAnswer(ctx context.Context, auth Identity, threadID, qNodeID, runID string) error {
	if threadID == "" || qNodeID == "" || runID == "" {
		return ErrDialogueInvalidArgument
	}
	q, err := uc.repo.FindNode(ctx, auth, qNodeID)
	if err != nil {
		return err
	}
	if q.ThreadID != threadID {
		return ErrDialogueNodeNotFound
	}
	if q.Kind != DialogueNodeKindQuestion {
		return ErrDialogueInvalidArgument
	}
	err = uc.repo.SubmitAnswer(ctx, auth, &DialogueNode{
		ThreadID: threadID,
		NodeID:   newDialogueNodeID(),
		ParentID: qNodeID,
		Kind:     DialogueNodeKindAnswer,
		RunID:    runID,
	})
	if errors.Is(err, ErrDialogueAnswerExists) {
		return nil
	}
	return err
}

// Tree 返回整树投影（全量节点 + 主线 nodeId 序列）。
func (uc *DialogueUsecase) Tree(ctx context.Context, auth Identity, threadID string) (*DialogueTree, error) {
	if threadID == "" {
		return nil, ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return nil, err
	}
	mainline := DialogueMainline(nodes)
	ids := make([]string, 0, len(mainline))
	for _, node := range mainline {
		ids = append(ids, node.NodeID)
	}
	return &DialogueTree{ThreadID: threadID, Nodes: nodes, Mainline: ids}, nil
}

// Switch 按 direction 在 nodeID 所在分叉组内移动主线选择：left/right
// 出界或目标缺失即 ErrDialogueInvalidArgument。只改 selected，不重跑
// 模型、不改写已落库事件。
func (uc *DialogueUsecase) Switch(ctx context.Context, auth Identity, nodeID, direction string) error {
	if nodeID == "" || (direction != "left" && direction != "right") {
		return ErrDialogueInvalidArgument
	}
	node, err := uc.repo.FindNode(ctx, auth, nodeID)
	if err != nil {
		return err
	}
	if node.Kind != DialogueNodeKindQuestion {
		return ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, node.ThreadID)
	if err != nil {
		return err
	}
	siblings := DialogueForkGroup(nodes, node.ParentID)
	index := -1
	for i, sib := range siblings {
		if sib.NodeID == nodeID {
			index = i
			break
		}
	}
	if index < 0 {
		return ErrDialogueNodeNotFound
	}
	target := index - 1
	if direction == "right" {
		target = index + 1
	}
	if target < 0 || target >= len(siblings) {
		return ErrDialogueInvalidArgument
	}
	return uc.repo.SwitchMainline(ctx, auth, node.ThreadID, siblings[target].NodeID)
}

// ResolveFilterKey 推导某轮提问的分支 filter key（运行选项注入用）：
// threadId 与节点归属不一致、节点缺失即 ErrDialogueNodeNotFound（
// fail-closed，绝不回落默认 key——空/默认 key 会成为所有路径的祖先，
// 事件将泄漏进全部分支）。nodeID 允许指向 A（回落其所属 Q）。
func (uc *DialogueUsecase) ResolveFilterKey(ctx context.Context, auth Identity, appName, threadID, nodeID string) (string, error) {
	if appName == "" || threadID == "" || nodeID == "" {
		return "", ErrDialogueInvalidArgument
	}
	node, err := uc.repo.FindNode(ctx, auth, nodeID)
	if err != nil {
		return "", err
	}
	if node.ThreadID != threadID {
		return "", ErrDialogueNodeNotFound
	}
	qNodeID := node.NodeID
	if node.Kind == DialogueNodeKindAnswer {
		if node.ParentID == "" {
			return "", ErrDialogueInvalidArgument
		}
		qNodeID = node.ParentID
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return "", err
	}
	key, err := DialogueFilterKey(appName, nodes, qNodeID)
	if err != nil {
		return "", errors.Join(ErrDialogueInvalidArgument, err)
	}
	return key, nil
}

// MainlineLeaf 返回主线叶节点（Q 或 A，服务端恢复路径用）：树不存在即
// ErrDialogueNodeNotFound。调用方可用叶节点种类区分「已收口的轮次（A，
// 其提问经 ParentID 回落）」与「从未运行的提问（Q）」。
func (uc *DialogueUsecase) MainlineLeaf(ctx context.Context, auth Identity, threadID string) (*DialogueNode, error) {
	if threadID == "" {
		return nil, ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, ErrDialogueNodeNotFound
	}
	mainline := DialogueMainline(nodes)
	// 全孤儿树（无任何根节点，存储异常）主线为空：fail-closed 拒绝而非
	// 越界。
	if len(mainline) == 0 {
		return nil, ErrDialogueNodeNotFound
	}
	return mainline[len(mainline)-1], nil
}

// MainlineLeafQuestion 返回主线叶提问的 nodeID（服务端运行锚定用，恢复
// 输入无 forwardedProps 的回落推导）：树不存在即 ErrDialogueNodeNotFound，
// 叶为 A 时回落其所属 Q（该轮运行的事件归属以 Q 为末段）。
func (uc *DialogueUsecase) MainlineLeafQuestion(ctx context.Context, auth Identity, threadID string) (string, error) {
	leaf, err := uc.MainlineLeaf(ctx, auth, threadID)
	if err != nil {
		return "", err
	}
	if leaf.Kind == DialogueNodeKindAnswer {
		if leaf.ParentID == "" {
			return "", ErrDialogueInvalidArgument
		}
		return leaf.ParentID, nil
	}
	return leaf.NodeID, nil
}

// MainlineFilterKey 推导主线叶提问的分支 filter key（ack 恢复续跑归属
// 推导不出时的回落，恢复输入无 forwardedProps）：树不存在即
// ErrDialogueNodeNotFound，叶为 A 时回落其所属 Q（该轮运行的 key 以 Q
// 为末段）。
func (uc *DialogueUsecase) MainlineFilterKey(ctx context.Context, auth Identity, appName, threadID string) (string, error) {
	if appName == "" || threadID == "" {
		return "", ErrDialogueInvalidArgument
	}
	qNodeID, err := uc.MainlineLeafQuestion(ctx, auth, threadID)
	if err != nil {
		return "", err
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return "", err
	}
	key, err := DialogueFilterKey(appName, nodes, qNodeID)
	if err != nil {
		return "", errors.Join(ErrDialogueInvalidArgument, err)
	}
	return key, nil
}

// MainlineFilterKeys 返回主线上全部提问的分支 filter key 集合（子任务
// 可见性判定与唤醒历史归属判定的共用数据源）：每个提问的 key 与单点推导
// 同构造（agent 名 + 根到该 Q 的父链），叶提问的 key 即 MainlineFilterKey
// 的结果。无树会话返回空集——调用方据此关闭分支维度；仓储错误透传。
func (uc *DialogueUsecase) MainlineFilterKeys(ctx context.Context, auth Identity, appName, threadID string) (map[string]bool, error) {
	if appName == "" || threadID == "" {
		return nil, ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return nil, err
	}
	return DialogueMainlineFilterKeys(appName, nodes)
}

// QuestionByRunID 按运行 ID 找其回答行所属的提问（ack 恢复续跑的归属推
// 导用）：ListThread 全量扫描，命中 run_id 的 A 行即返回其父提问。运行
// 未锚定（A 行缺失）、A 行父节点异常或 run_id 不属于该会话统一
// ErrDialogueNodeNotFound（调用方回落主线叶推导）；同 run_id 多行时取
// created_at 序最先者。
func (uc *DialogueUsecase) QuestionByRunID(ctx context.Context, auth Identity, threadID, runID string) (*DialogueNode, error) {
	if threadID == "" || runID == "" {
		return nil, ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*DialogueNode, len(nodes))
	for _, node := range nodes {
		byID[node.NodeID] = node
	}
	for _, node := range nodes {
		if node.Kind != DialogueNodeKindAnswer || node.RunID != runID {
			continue
		}
		if q := byID[node.ParentID]; q != nil && q.Kind == DialogueNodeKindQuestion {
			return q, nil
		}
		return nil, ErrDialogueNodeNotFound
	}
	return nil, ErrDialogueNodeNotFound
}

// ParentChainFilterKey 推导某轮提问按父链的分支 filter key（ack 恢复续跑
// 注入用，只被恢复路径调用）：与 ResolveFilterKey 的差异是不要求节点在
// 当前主线上——续跑承接的轮次可能已被切出主线，key 必须按节点自身的父
// 链（即其原始运行的 key）构造，否则续跑与被承接轮次的事件在框架的双向
// 前缀匹配下互不可见、工具结果回填不上。归属校验与 ResolveFilterKey 同
// 口径：节点缺失/跨租户/跨用户、thread 与节点归属不一致即
// ErrDialogueNodeNotFound；nodeID 允许指向 A（回落其所属 Q）。父链断裂
// 或成环一律错误（fail-closed）。
func (uc *DialogueUsecase) ParentChainFilterKey(ctx context.Context, auth Identity, appName, threadID, nodeID string) (string, error) {
	if appName == "" || threadID == "" || nodeID == "" {
		return "", ErrDialogueInvalidArgument
	}
	node, err := uc.repo.FindNode(ctx, auth, nodeID)
	if err != nil {
		return "", err
	}
	if node.ThreadID != threadID {
		return "", ErrDialogueNodeNotFound
	}
	qNodeID := node.NodeID
	if node.Kind == DialogueNodeKindAnswer {
		if node.ParentID == "" {
			return "", ErrDialogueInvalidArgument
		}
		qNodeID = node.ParentID
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return "", err
	}
	chain, err := dialogueParentChainPath(nodes, qNodeID)
	if err != nil {
		return "", errors.Join(ErrDialogueInvalidArgument, err)
	}
	return dialogueFilterKeyOf(appName, chain), nil
}

// ThreadHasTree 报告会话是否已建树（存量无树会话判据）：无任何节点即
// false，resolver 不注入、快照沿用既有端点。
func (uc *DialogueUsecase) ThreadHasTree(ctx context.Context, auth Identity, threadID string) (bool, error) {
	if threadID == "" {
		return false, ErrDialogueInvalidArgument
	}
	nodes, err := uc.repo.ListThread(ctx, auth, threadID)
	if err != nil {
		return false, err
	}
	return len(nodes) > 0, nil
}

// ListThreads 按本人列对话树元数据，供会话侧栏。
func (uc *DialogueUsecase) ListThreads(ctx context.Context, auth Identity) ([]*DialogueThread, error) {
	return uc.repo.ListThreads(ctx, auth)
}

// ListThreadNames 按本人批量取会话名称（框架会话列表补名用；缺行即无
// 业务名，调用方回退短 ID）。
func (uc *DialogueUsecase) ListThreadNames(ctx context.Context, auth Identity, threadIDs []string) (map[string]string, error) {
	return uc.repo.ListThreadNames(ctx, auth, threadIDs)
}

// RenameThread 显式改名：trim 空白，空名或超过 128 字符拒绝；尚无名称行
// 的会话（本功能上线前的历史会话）与跨租户/跨用户同为
// ErrDialogueThreadNotFound。
func (uc *DialogueUsecase) RenameThread(ctx context.Context, auth Identity, threadID, name string) error {
	threadID = strings.TrimSpace(threadID)
	name = strings.TrimSpace(name)
	if threadID == "" || name == "" || len([]rune(name)) > dialogueThreadNameMaxRunes {
		return ErrDialogueInvalidArgument
	}
	return uc.repo.RenameThread(ctx, auth, threadID, name)
}

// DialogueMainline 返回根→叶的主线节点序列（biz 层纯函数）：自根逐层
// 下行，每个分叉组取 selected 命中者，未标定时取 sibling_order 最小者
// （组内首个插入）。nodes 为全量节点（任意顺序）。
func DialogueMainline(nodes []*DialogueNode) []*DialogueNode {
	children := make(map[string][]*DialogueNode)
	for _, node := range nodes {
		if node.Kind != DialogueNodeKindQuestion && node.Kind != DialogueNodeKindAnswer {
			continue
		}
		children[node.ParentID] = append(children[node.ParentID], node)
	}
	for _, group := range children {
		sort.SliceStable(group, func(i, j int) bool {
			if group[i].SiblingOrder != group[j].SiblingOrder {
				return group[i].SiblingOrder < group[j].SiblingOrder
			}
			return group[i].NodeID < group[j].NodeID
		})
	}
	var out []*DialogueNode
	parent := ""
	for {
		group := children[parent]
		if len(group) == 0 {
			return out
		}
		pick := group[0]
		for _, node := range group {
			if node.Selected {
				pick = node
				break
			}
		}
		out = append(out, pick)
		parent = pick.NodeID
	}
}

// DialogueForkGroup 返回分叉组（同 parent 的 Q 节点，根组 parentID 为
// 空串），按 sibling_order 从左到右排序。
func DialogueForkGroup(nodes []*DialogueNode, parentID string) []*DialogueNode {
	var group []*DialogueNode
	for _, node := range nodes {
		if node.Kind == DialogueNodeKindQuestion && node.ParentID == parentID {
			group = append(group, node)
		}
	}
	sort.SliceStable(group, func(i, j int) bool {
		if group[i].SiblingOrder != group[j].SiblingOrder {
			return group[i].SiblingOrder < group[j].SiblingOrder
		}
		return group[i].NodeID < group[j].NodeID
	})
	return group
}

// DialogueFilterKey 推导某轮提问的分支过滤 key（biz 层纯函数）：运行
// agent 名基段 + 根到该 Q 的节点 id 链（含自身，途经 A），段间以
// 框架 EventFilterKeyDelimiter（"/"）分隔。前置条件不变：qNodeID 必须
// 在当前主线上（live 运行只能从主线发起，客户端经 forwardedProps 指到
// 不在主线上的提问仍然拒绝）；路径构造与恢复路径的 ParentChainFilterKey
// 共用父链函数——主线上节点的两条构造逐字节一致（见
// dialogueParentChainPath）。主线切换不改写任何已落库事件的 key——切换
// 改变的是后续提问的推导链；qNodeID 不在主线上（含树为空）即错误。
func DialogueFilterKey(appName string, nodes []*DialogueNode, qNodeID string) (string, error) {
	if appName == "" || qNodeID == "" {
		return "", errors.New("dialogue: empty app name or node id")
	}
	onMainline := false
	for _, node := range DialogueMainline(nodes) {
		if node.NodeID == qNodeID {
			onMainline = true
			break
		}
	}
	if !onMainline {
		return "", errors.New("dialogue: node not on mainline")
	}
	chain, err := dialogueParentChainPath(nodes, qNodeID)
	if err != nil {
		return "", err
	}
	return dialogueFilterKeyOf(appName, chain), nil
}

// DialogueMainlineFilterKeys 返回主线上每个提问节点的分支 filter key 集
// 合（biz 层纯函数）：主线投影上逐个提问经父链构造 key（与
// DialogueFilterKey 共用同一构造出口），叶提问的 key 与 MainlineFilterKey
// 的结果一致。空树返回空集——父链不达根的孤儿树主线同为空，亦得空集
// （无主线提问即无分支维度；单点推导对此返回 NotFound，语义分界在此）；
// appName 为空或链构造出错一律错误（fail-closed）。
func DialogueMainlineFilterKeys(appName string, nodes []*DialogueNode) (map[string]bool, error) {
	if appName == "" {
		return nil, errors.New("dialogue: empty app name")
	}
	keys := make(map[string]bool)
	if len(nodes) == 0 {
		return keys, nil
	}
	for _, node := range DialogueMainline(nodes) {
		if node.Kind != DialogueNodeKindQuestion {
			continue
		}
		chain, err := dialogueParentChainPath(nodes, node.NodeID)
		if err != nil {
			return nil, err
		}
		keys[dialogueFilterKeyOf(appName, chain)] = true
	}
	return keys, nil
}

// dialogueParentChainPath 返回根到目标节点的父链 id 序列（含自身，途经
// A 行）：自 nodeID 沿 ParentID 上行至根再倒序。与主线前缀同形——主线
// 本就沿父指针下行，主线上节点的两条构造逐字节一致；不在主线上的节点
// （如已被切出主线的轮次）得到其自身历史链，即该轮原始运行持有的 key。
// 父链断裂（父节点缺失）或成环一律错误（fail-closed）。
func dialogueParentChainPath(nodes []*DialogueNode, nodeID string) ([]string, error) {
	byID := make(map[string]*DialogueNode, len(nodes))
	for _, node := range nodes {
		if node.Kind != DialogueNodeKindQuestion && node.Kind != DialogueNodeKindAnswer {
			continue
		}
		byID[node.NodeID] = node
	}
	chain := make([]string, 0, 8)
	seen := make(map[string]bool, len(chain))
	for cur := nodeID; cur != ""; {
		if seen[cur] {
			return nil, errors.New("dialogue: parent chain cycle")
		}
		seen[cur] = true
		node, ok := byID[cur]
		if !ok {
			return nil, errors.New("dialogue: broken parent chain")
		}
		chain = append(chain, cur)
		cur = node.ParentID
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// dialogueFilterKeyOf 拼接运行 agent 名基段与节点 id 链（两条 key 推导
// 的共用出口，保证形状一致）。
func dialogueFilterKeyOf(appName string, chain []string) string {
	return appName + "/" + strings.Join(chain, "/")
}
