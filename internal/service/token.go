package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"lauth/internal/model"
	"lauth/pkg/redis"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var (
	ErrInvalidToken = errors.New("invalid token")
	ErrTokenExpired = errors.New("token expired")
	ErrTokenRevoked = errors.New("token revoked")
)

// TokenService Token服务接口
type TokenService interface {
	// GenerateTokenPair 生成访问令牌和刷新令牌对，并为指定设备建立会话。
	// deviceID 为空时使用 default 设备维度。
	GenerateTokenPair(ctx context.Context, user *model.User, scope string, deviceID string) (*model.TokenPair, error)

	// ValidateToken 验证令牌
	ValidateToken(ctx context.Context, tokenString string, tokenType model.TokenType) (*model.TokenClaims, error)

	// RefreshToken 刷新访问令牌（原子轮换：旧刷新令牌立即作废）
	RefreshToken(ctx context.Context, refreshToken string) (*model.TokenPair, error)

	// LogoutDevice 登出令牌所属设备：立即作废该设备的访问/刷新令牌并收敛会话。
	LogoutDevice(ctx context.Context, accessToken string) error

	// RevokeToken 吊销单个令牌（保留给 OAuth 等历史调用方）
	RevokeToken(ctx context.Context, tokenString string, tokenType model.TokenType) error
}

// tokenService Token服务实现
type tokenService struct {
	redis         *redis.Client
	sessions      *sessionStore
	jwtSecret     []byte
	accessExpiry  time.Duration
	refreshExpiry time.Duration
}

// NewTokenService 创建Token服务实例
func NewTokenService(redisClient *redis.Client, jwtSecret string, accessExpiry, refreshExpiry time.Duration) TokenService {
	return &tokenService{
		redis:         redisClient,
		sessions:      newSessionStore(redisClient),
		jwtSecret:     []byte(jwtSecret),
		accessExpiry:  accessExpiry,
		refreshExpiry: refreshExpiry,
	}
}

// generateToken 生成JWT令牌。调用方需在 claims 中填好 JTI/DeviceID。
func (s *tokenService) generateToken(claims *model.TokenClaims, expiry time.Duration) (string, error) {
	expiresAt := time.Now().Add(expiry)
	claims.ExpiresAt = expiresAt

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id":    claims.UserID,
		"app_id":     claims.AppID,
		"username":   claims.Username,
		"type":       claims.Type,
		"exp":        expiresAt.Unix(),
		"expires_at": expiresAt,
		"scope":      claims.Scope,
		"jti":        claims.JTI,
		"did":        claims.DeviceID,
	})

	return token.SignedString(s.jwtSecret)
}

// issueTokenPair 仅生成令牌对（含新 jti），不写会话存储。
// 会话持久化由 LoginReplace / Rotate 原子脚本完成，保证“先确定新 jti，
// 再以 CAS 方式提交”，避免先写后签或检查-执行间隙的并发问题。
func (s *tokenService) issueTokenPair(user *model.User, scope, deviceID string) (*model.TokenPair, string, string, error) {
	device := NormalizeDeviceID(deviceID)
	accessJTI := uuid.NewString()
	refreshJTI := uuid.NewString()

	accessClaims := &model.TokenClaims{
		UserID:   user.ID,
		AppID:    user.AppID,
		Username: user.Username,
		Type:     model.AccessToken,
		Scope:    scope,
		JTI:      accessJTI,
		DeviceID: device,
	}
	accessToken, err := s.generateToken(accessClaims, s.accessExpiry)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to generate access token: %w", err)
	}

	refreshClaims := &model.TokenClaims{
		UserID:   user.ID,
		AppID:    user.AppID,
		Username: user.Username,
		Type:     model.RefreshToken,
		Scope:    scope,
		JTI:      refreshJTI,
		DeviceID: device,
	}
	refreshToken, err := s.generateToken(refreshClaims, s.refreshExpiry)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to generate refresh token: %w", err)
	}

	pair := &model.TokenPair{
		AccessToken:          accessToken,
		RefreshToken:         refreshToken,
		AccessTokenExpireIn:  s.accessExpiry,
		RefreshTokenExpireIn: s.refreshExpiry,
	}
	return pair, accessJTI, refreshJTI, nil
}

// GenerateTokenPair 生成访问令牌和刷新令牌对，并按 应用+用户+设备 建立/替换会话。
func (s *tokenService) GenerateTokenPair(ctx context.Context, user *model.User, scope string, deviceID string) (*model.TokenPair, error) {
	pair, accessJTI, refreshJTI, err := s.issueTokenPair(user, scope, deviceID)
	if err != nil {
		return nil, err
	}

	key := SessionKey{
		AppID:    user.AppID,
		UserID:   user.ID,
		DeviceID: NormalizeDeviceID(deviceID),
	}
	if err := s.sessions.LoginReplace(ctx, key, refreshJTI, accessJTI, s.refreshExpiry, s.accessExpiry, time.Now()); err != nil {
		return nil, fmt.Errorf("failed to store device session: %w", err)
	}

	return pair, nil
}

// ValidateToken 验证令牌
func (s *tokenService) ValidateToken(ctx context.Context, tokenString string, tokenType model.TokenType) (*model.TokenClaims, error) {
	// 解析JWT令牌；显式校验签名方法，防止 alg 混淆。
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return s.jwtSecret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Name}))

	if err != nil {
		// 把 jwt 库错误归一化为服务层哨兵错误，HTTP 层据此返回 401 而非 500。
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, ErrTokenExpired
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	// 验证令牌声明
	claimsMap, ok := token.Claims.(jwt.MapClaims)
	if !ok || !token.Valid {
		return nil, ErrInvalidToken
	}

	// 安全读取类型并校验
	rawType, _ := claimsMap["type"].(string)
	if model.TokenType(rawType) != tokenType {
		return nil, ErrInvalidToken
	}

	// 安全读取过期时间
	expFloat, ok := claimsMap["exp"].(float64)
	if !ok {
		return nil, ErrInvalidToken
	}
	expiresAt := time.Unix(int64(expFloat), 0)
	if time.Now().After(expiresAt) {
		return nil, ErrTokenExpired
	}

	userID, _ := claimsMap["user_id"].(string)
	appID, _ := claimsMap["app_id"].(string)
	username, _ := claimsMap["username"].(string)
	scope, _ := claimsMap["scope"].(string)
	jti, _ := claimsMap["jti"].(string)
	deviceID, _ := claimsMap["did"].(string)

	claims := &model.TokenClaims{
		UserID:    userID,
		AppID:     appID,
		Username:  username,
		Type:      tokenType,
		ExpiresAt: expiresAt,
		Scope:     scope,
		JTI:       jti,
		DeviceID:  deviceID,
	}

	// 1) 新机制：按 jti 检查即时吊销标记（刷新轮换 / 设备登出 / 同设备换登）。
	if jti != "" {
		revoked, err := s.sessions.IsJTIRevoked(ctx, jti)
		if err != nil {
			return nil, fmt.Errorf("failed to check token revocation: %w", err)
		}
		if revoked {
			return nil, ErrTokenRevoked
		}
	}

	// 2) 兼容旧机制：按完整令牌字符串检查吊销键。
	legacyRevoked, err := s.sessions.IsLegacyTokenRevoked(ctx, tokenString)
	if err != nil {
		return nil, fmt.Errorf("failed to check token revocation: %w", err)
	}
	if legacyRevoked {
		return nil, ErrTokenRevoked
	}

	return claims, nil
}

// RefreshToken 刷新访问令牌。
//
// 并发安全保证：旧刷新令牌的校验与会话 CAS 轮换在 Redis Lua 脚本中原子完成。
// 同一旧令牌的并发刷新只有一个请求成功并获得新令牌对；其余请求得到
// ErrInvalidToken/ErrTokenRevoked 且不会产生任何新会话状态。
func (s *tokenService) RefreshToken(ctx context.Context, refreshToken string) (*model.TokenPair, error) {
	// 验证刷新令牌（签名、过期、类型、jti 吊销）
	claims, err := s.ValidateToken(ctx, refreshToken, model.RefreshToken)
	if err != nil {
		return nil, err
	}
	if claims.JTI == "" {
		// 无 jti 的历史令牌无法参与设备会话 CAS，按无效处理，
		// 客户端重新登录即可获得新体系令牌。
		return nil, ErrInvalidToken
	}

	// 预签新令牌对（此时尚未写任何状态）
	user := &model.User{
		ID:       claims.UserID,
		AppID:    claims.AppID,
		Username: claims.Username,
	}
	pair, accessJTI, newRefreshJTI, err := s.issueTokenPair(user, claims.Scope, claims.DeviceID)
	if err != nil {
		return nil, err
	}

	key := SessionKeyFromClaims(claims)
	outcome, err := s.sessions.Rotate(
		ctx, key,
		claims.JTI, newRefreshJTI, accessJTI,
		s.refreshExpiry, s.accessExpiry,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to rotate refresh token: %w", err)
	}

	switch outcome {
	case RotateOK:
		return pair, nil
	case RotateNoSession:
		// 会话已被登出收敛或已过期：不得“复活”，按已吊销处理。
		return nil, ErrTokenRevoked
	case RotateStale:
		// 旧刷新令牌重放 / 并发落败：拒绝且不产生新令牌。
		return nil, ErrInvalidToken
	default:
		return nil, ErrInvalidToken
	}
}

// LogoutDevice 登出令牌所属设备，使该设备的访问令牌与刷新令牌立即失效。
func (s *tokenService) LogoutDevice(ctx context.Context, accessToken string) error {
	// 先完整校验访问令牌；已登出/已吊销的令牌重放会在这里得到 ErrTokenRevoked。
	claims, err := s.ValidateToken(ctx, accessToken, model.AccessToken)
	if err != nil {
		return err
	}

	key := SessionKeyFromClaims(claims)
	if _, err := s.sessions.Logout(ctx, key, s.refreshExpiry, s.accessExpiry); err != nil {
		return err
	}

	// 兜底：确保提交的访问令牌 jti 与旧版完整令牌键都被吊销，
	// 覆盖该 jti 未登记在访问集合中的边界情况。
	if claims.JTI != "" {
		_ = s.sessions.RevokeJTI(ctx, claims.JTI, s.accessExpiry)
	}
	_ = s.sessions.RevokeLegacyToken(ctx, accessToken, s.accessExpiry)

	return nil
}

// RevokeToken 吊销令牌（兼容接口）。
func (s *tokenService) RevokeToken(ctx context.Context, tokenString string, tokenType model.TokenType) error {
	claims, err := s.ValidateToken(ctx, tokenString, tokenType)
	if err != nil {
		return err
	}

	ttl := s.accessExpiry
	if tokenType == model.RefreshToken {
		ttl = s.refreshExpiry
	}

	if claims.JTI != "" {
		if err := s.sessions.RevokeJTI(ctx, claims.JTI, ttl); err != nil {
			return fmt.Errorf("failed to revoke token: %w", err)
		}
	}
	if err := s.sessions.RevokeLegacyToken(ctx, tokenString, ttl); err != nil {
		return fmt.Errorf("failed to revoke token: %w", err)
	}
	return nil
}
