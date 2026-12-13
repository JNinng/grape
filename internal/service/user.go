package service

import (
	"context"
	"strconv"
	"strings"
	"time"

	queryv1 "grape/api/query/v1"
	userv1 "grape/api/user/v1"
	"grape/internal/biz"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// UserService 是用户资源的传输层适配器：DTO ↔ DO 转换、动态查询协议
// 转换，委托给 biz 用例，不实现业务规则。
type UserService struct {
	userv1.UnimplementedUserServiceServer
	uc         *biz.UserUsecase
	assignment *biz.AssignmentUsecase
}

// NewUserService 构造用户服务。
func NewUserService(uc *biz.UserUsecase, assignment *biz.AssignmentUsecase) *UserService {
	return &UserService{uc: uc, assignment: assignment}
}

// authOf 读取认证中间件注入的身份事实。受保护端点已由中间件完成令牌
// 校验，缺失即装配错误或绕过中间件的调用，按未认证 fail-closed。
func authOf(ctx context.Context) (biz.Identity, error) {
	auth, ok := biz.IdentityFromContext(ctx)
	if !ok {
		return biz.Identity{}, biz.ErrSessionInvalid
	}
	return auth, nil
}

// CreateUser 创建用户并设置初始密码。
func (s *UserService) CreateUser(ctx context.Context, req *userv1.CreateUserRequest) (*userv1.CreateUserResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetUser()
	if in == nil {
		return nil, biz.ErrUserInvalidArgument
	}
	out, err := s.uc.CreateUser(ctx, auth, &biz.User{
		Status:           normalizeUserStatus(in.Status),
		Name:             in.GetName(),
		Nickname:         in.GetNickname(),
		Password:         req.GetPassword(),
		Email:            optionalString(in.Email),
		Phone:            optionalString(in.Phone),
		Remark:           optionalString(in.Remark),
		Locale:           strings.TrimSpace(in.GetLocale()),
		OwnerUserID:      in.OwnerUserId,
		OwnerDeptID:      in.OwnerDeptId,
		OwnerUserGroupID: in.OwnerUserGroupId,
	})
	if err != nil {
		return nil, err
	}
	return &userv1.CreateUserResponse{User: toProtoUser(out)}, nil
}

// GetUser 按 id 查询用户。
func (s *UserService) GetUser(ctx context.Context, req *userv1.GetUserRequest) (*userv1.GetUserResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.GetUser(ctx, auth, req.GetId())
	if err != nil {
		return nil, err
	}
	return &userv1.GetUserResponse{User: toProtoUser(out)}, nil
}

// GetMyProfile 返回当前认证用户的个人资料；目标恒取认证身份。
func (s *UserService) GetMyProfile(ctx context.Context, _ *userv1.GetMyProfileRequest) (*userv1.GetMyProfileResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.GetMyProfile(ctx, auth)
	if err != nil {
		return nil, err
	}
	return &userv1.GetMyProfileResponse{User: toProtoUser(out)}, nil
}

// UpdateMyProfile 覆盖当前认证用户的可编辑资料（昵称/邮箱/手机号/备注/语言）。
func (s *UserService) UpdateMyProfile(ctx context.Context, req *userv1.UpdateMyProfileRequest) (*userv1.UpdateMyProfileResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.UpdateMyProfile(ctx, auth, &biz.User{
		Nickname: req.GetNickname(),
		Email:    optionalString(req.Email),
		Phone:    optionalString(req.Phone),
		Remark:   optionalString(req.Remark),
		Locale:   strings.TrimSpace(req.GetLocale()),
	})
	if err != nil {
		return nil, err
	}
	return &userv1.UpdateMyProfileResponse{User: toProtoUser(out)}, nil
}

// ChangeMyPassword 校验当前口令后替换为新口令。
func (s *UserService) ChangeMyPassword(ctx context.Context, req *userv1.ChangeMyPasswordRequest) (*userv1.ChangeMyPasswordResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.uc.ChangeMyPassword(ctx, auth, req.GetOldPassword(), req.GetNewPassword()); err != nil {
		return nil, err
	}
	return &userv1.ChangeMyPasswordResponse{}, nil
}

// ListUsers 按动态查询协议返回一页用户；协议非法映射为 INVALID_ARGUMENT。
func (s *UserService) ListUsers(ctx context.Context, req *userv1.ListUsersRequest) (*userv1.ListUsersResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	q, err := convertQuery(req.GetQuery(), nil)
	if err != nil {
		return nil, invalidQueryError(biz.ErrUserInvalidArgument, err)
	}
	out, err := s.uc.ListUsers(ctx, auth, q)
	if err != nil {
		return nil, err
	}
	items := make([]*userv1.User, 0, len(out.Items))
	for _, u := range out.Items {
		items = append(items, toProtoUser(u))
	}
	return &userv1.ListUsersResponse{
		Items:      items,
		Total:      out.Total,
		HasMore:    out.HasMore,
		NextCursor: out.NextCursor,
		Page:       pageOf(req.GetQuery()),
	}, nil
}

// UpdateUser 覆盖可变字段；status 必填（optional 传达禁用语义），
// 归属三元组在输入中被忽略。
func (s *UserService) UpdateUser(ctx context.Context, req *userv1.UpdateUserRequest) (*userv1.UpdateUserResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetUser()
	if in == nil || in.Status == nil {
		return nil, biz.ErrUserInvalidArgument
	}
	out, err := s.uc.UpdateUser(ctx, auth, &biz.User{
		ID:       in.GetId(),
		Status:   *in.Status,
		Name:     in.GetName(),
		Nickname: in.GetNickname(),
		Email:    optionalString(in.Email),
		Phone:    optionalString(in.Phone),
		Remark:   optionalString(in.Remark),
		Locale:   strings.TrimSpace(in.GetLocale()),
	})
	if err != nil {
		return nil, err
	}
	return &userv1.UpdateUserResponse{User: toProtoUser(out)}, nil
}

// SetUserPassword 设置新密码。
func (s *UserService) SetUserPassword(ctx context.Context, req *userv1.SetUserPasswordRequest) (*userv1.SetUserPasswordResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.uc.SetUserPassword(ctx, auth, req.GetId(), req.GetPassword()); err != nil {
		return nil, err
	}
	return &userv1.SetUserPasswordResponse{}, nil
}

// DeleteUser 软删除用户。
func (s *UserService) DeleteUser(ctx context.Context, req *userv1.DeleteUserRequest) (*userv1.DeleteUserResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.uc.DeleteUser(ctx, auth, req.GetId()); err != nil {
		return nil, err
	}
	return &userv1.DeleteUserResponse{}, nil
}

// AssignRoles 批量分配角色。
func (s *UserService) AssignRoles(ctx context.Context, req *userv1.AssignRolesRequest) (*userv1.AssignRolesResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	added, err := s.uc.AssignRoles(ctx, auth, req.GetUserId(), req.GetRoleIds())
	if err != nil {
		return nil, err
	}
	return &userv1.AssignRolesResponse{Added: added}, nil
}

// TransferUserOwner 修改归属三元组。
func (s *UserService) TransferUserOwner(ctx context.Context, req *userv1.TransferUserOwnerRequest) (*userv1.TransferUserOwnerResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.uc.TransferUserOwner(ctx, auth, req.GetId(), biz.OwnerTriple{
		UserID:  req.OwnerUserId,
		DeptID:  req.OwnerDeptId,
		GroupID: req.OwnerUserGroupId,
	})
	if err != nil {
		return nil, err
	}
	return &userv1.TransferUserOwnerResponse{User: toProtoUser(out)}, nil
}

// ListAssignableRoles 返回目标用户可分配且尚未拥有的活跃角色。
func (s *UserService) ListAssignableRoles(ctx context.Context, req *userv1.ListAssignableRolesRequest) (*userv1.ListAssignableRolesResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.assignment.ListAssignableRoles(ctx, auth, req.GetTargetUserId(), optionQueryOf(req.GetQuery()))
	if err != nil {
		return nil, err
	}
	items := protoOptionItems(set.Items)
	return &userv1.ListAssignableRolesResponse{Items: items, HasMore: set.HasMore, Total: set.Total, Page: set.Page}, nil
}

// ListUserRoles 返回目标用户当前可管理角色集合与版本。
func (s *UserService) ListUserRoles(ctx context.Context, req *userv1.ListUserRolesRequest) (*userv1.ListUserRolesResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.assignment.ListUserRoles(ctx, auth, req.GetUserId())
	if err != nil {
		return nil, err
	}
	return toProtoUserRoles(out), nil
}

// SetUserRoles 以「管理范围内整组替换」写入角色集合；版本不一致返回 409。
func (s *UserService) SetUserRoles(ctx context.Context, req *userv1.SetUserRolesRequest) (*userv1.SetUserRolesResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.assignment.SetUserRoles(ctx, auth, biz.SetUserRolesInput{
		UserID:          req.GetUserId(),
		RoleIDs:         req.GetRoleIds(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, err
	}
	list := toProtoUserRoles(out)
	return &userv1.SetUserRolesResponse{
		Items:          list.Items,
		UnmanagedCount: list.UnmanagedCount,
		Version:        list.Version,
	}, nil
}

// ListOwnerUserOptions 返回归属用户候选。
func (s *UserService) ListOwnerUserOptions(ctx context.Context, req *userv1.ListOwnerUserOptionsRequest) (*userv1.ListOwnerUserOptionsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.assignment.ListOwnerUserOptions(ctx, auth, optionQueryOf(req.GetQuery()))
	if err != nil {
		return nil, err
	}
	items := protoOptionItems(set.Items)
	return &userv1.ListOwnerUserOptionsResponse{Items: items, HasMore: set.HasMore, Total: set.Total, Page: set.Page}, nil
}

// ListOwnerDeptOptions 返回归属部门候选。
func (s *UserService) ListOwnerDeptOptions(ctx context.Context, req *userv1.ListOwnerDeptOptionsRequest) (*userv1.ListOwnerDeptOptionsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.assignment.ListOwnerDeptOptions(ctx, auth, optionQueryOf(req.GetQuery()))
	if err != nil {
		return nil, err
	}
	items := protoOptionItems(set.Items)
	return &userv1.ListOwnerDeptOptionsResponse{Items: items, HasMore: set.HasMore, Total: set.Total, Page: set.Page}, nil
}

// ListOwnerGroupOptions 返回归属用户组候选。
func (s *UserService) ListOwnerGroupOptions(ctx context.Context, req *userv1.ListOwnerGroupOptionsRequest) (*userv1.ListOwnerGroupOptionsResponse, error) {
	auth, err := authOf(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.assignment.ListOwnerGroupOptions(ctx, auth, optionQueryOf(req.GetQuery()))
	if err != nil {
		return nil, err
	}
	items := protoOptionItems(set.Items)
	return &userv1.ListOwnerGroupOptionsResponse{Items: items, HasMore: set.HasMore, Total: set.Total, Page: set.Page}, nil
}

// optionQueryOf 把 DTO 选项查询转换为领域入参；未设置即零值（由用例
// 归一化为缺省页码与页大小）。
func optionQueryOf(q *queryv1.OptionQuery) biz.OptionQuery {
	if q == nil {
		return biz.OptionQuery{}
	}
	return biz.OptionQuery{
		Keyword:  q.GetKeyword(),
		Page:     q.GetPage(),
		PageSize: q.GetPageSize(),
	}
}

// protoOptionItems 渲染候选项列表：int64 ID 转十进制字符串（前端不丢精度）。
func protoOptionItems(items []*biz.Option) []*queryv1.Option {
	out := make([]*queryv1.Option, 0, len(items))
	for _, o := range items {
		out = append(out, toProtoOption(o))
	}
	return out
}

// toProtoUserRoles 渲染 ListUserRoles 响应：条目同 Option 口径，
// unmanaged_count 只暴露数量（SetUserRoles 的 Set 变体字段同形，由调用处
// 就地转换）。
func toProtoUserRoles(set *biz.UserRoleSet) *userv1.ListUserRolesResponse {
	return &userv1.ListUserRolesResponse{
		Items:          protoOptionItems(set.Items),
		UnmanagedCount: set.UnmanagedCount,
		Version:        set.Version,
	}
}

// toProtoOption 渲染单个候选项。
func toProtoOption(o *biz.Option) *queryv1.Option {
	return &queryv1.Option{
		Value:    strconv.FormatInt(o.Value, 10),
		Label:    o.Label,
		Enabled:  o.Enabled,
		Reason:   o.Reason,
		Assigned: o.Assigned,
	}
}

// toProtoUser 将领域模型转换为 DTO。Password 不存在于 DO 读取路径，
// 天然不跨越传输层。
func toProtoUser(u *biz.User) *userv1.User {
	return &userv1.User{
		Id:               u.ID,
		Status:           &u.Status,
		Name:             u.Name,
		Nickname:         u.Nickname,
		Email:            u.Email,
		Phone:            u.Phone,
		Remark:           u.Remark,
		Locale:           u.Locale,
		OwnerUserId:      u.OwnerUserID,
		OwnerDeptId:      u.OwnerDeptID,
		OwnerUserGroupId: u.OwnerUserGroupID,
		CreatedBy:        u.CreatedBy,
		UpdatedBy:        u.UpdatedBy,
		CreatedAt:        timestamppb.New(u.CreatedAt),
		UpdatedAt:        tsPBPtr(u.UpdatedAt),
		DeletedAt:        tsPBPtr(u.DeletedAt),
	}
}

// tsPBPtr 渲染可空时间戳；nil 返回 nil。
func tsPBPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

// normalizeUserStatus 归一化创建入参的状态：nil 落未指定哨兵，交由用例
// 缺省启用；显式 0 表示禁用。
func normalizeUserStatus(status *int32) int32 {
	if status == nil {
		return biz.UserStatusUnspecified
	}
	return *status
}

// optionalString 将空串与纯空白归一为未设置（存储 NULL）。
func optionalString(v *string) *string {
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil
	}
	return v
}
