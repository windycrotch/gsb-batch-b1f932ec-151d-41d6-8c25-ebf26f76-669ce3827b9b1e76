package service

import (
	"context"

	"lauth/internal/model"
	"lauth/internal/repository"
)

// authTokenService 令牌管理服务
type authTokenService struct {
	userRepo     repository.UserRepository
	tokenService TokenService
	profileCache *userProfileCache
}

// newAuthTokenService 创建令牌管理服务实例
func newAuthTokenService(
	userRepo repository.UserRepository,
	tokenService TokenService,
	profileCache *userProfileCache,
) *authTokenService {
	return &authTokenService{
		userRepo:     userRepo,
		tokenService: tokenService,
		profileCache: profileCache,
	}
}

// loadUserForRefresh 优先读登录预热的短 TTL 档案缓存，未命中回源数据库并回填。
func (s *authTokenService) loadUserForRefresh(ctx context.Context, userID string) (*model.User, error) {
	if u := s.profileCache.Get(userID); u != nil {
		return u, nil
	}
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user != nil {
		s.profileCache.Set(user)
	}
	return user, nil
}

// RefreshToken 刷新访问令牌
func (s *authTokenService) RefreshToken(ctx context.Context, refreshToken string) (*model.ExtendedLoginResponse, error) {
	// 使用TokenService刷新令牌（原子轮换 + 设备会话 CAS）
	tokenPair, err := s.tokenService.RefreshToken(ctx, refreshToken)
	if err != nil {
		return nil, err
	}

	// 获取用户信息（用新刷新令牌的声明，其设备维度与原会话一致）
	claims, err := s.tokenService.ValidateToken(ctx, tokenPair.RefreshToken, model.RefreshToken)
	if err != nil {
		return nil, err
	}

	user, err := s.loadUserForRefresh(ctx, claims.UserID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, ErrUserNotFound
	}

	// 检查用户状态
	if user.Status == model.UserStatusDisabled {
		return nil, ErrUserDisabled
	}

	// 构造响应
	return &model.ExtendedLoginResponse{
		User: model.UserResponse{
			ID:        user.ID,
			AppID:     user.AppID,
			Username:  user.Username,
			Nickname:  user.Nickname,
			Email:     user.Email,
			Phone:     user.Phone,
			Status:    user.Status,
			CreatedAt: user.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
			UpdatedAt: user.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
		},
		AccessToken:  tokenPair.AccessToken,
		RefreshToken: tokenPair.RefreshToken,
		ExpiresIn:    int64(tokenPair.AccessTokenExpireIn.Seconds()),
		AuthStatus:   model.PluginStatusCompleted,
	}, nil
}

// Logout 用户登出：按访问令牌中的“应用+用户+设备”定位会话，
// 原子作废该设备的访问令牌与刷新令牌，并收敛刷新/登出并发状态。
func (s *authTokenService) Logout(ctx context.Context, accessToken string) error {
	return s.tokenService.LogoutDevice(ctx, accessToken)
}
