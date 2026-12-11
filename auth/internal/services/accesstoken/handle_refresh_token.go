package accesstoken

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3/log"
	"github.com/roledio/roled/auth/internal/constants"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/errors"
	"github.com/roledio/roled/auth/internal/models"
	"github.com/roledio/roled/auth/internal/repositories"
	"github.com/roledio/roled/auth/internal/services/shared"
	pkgerrors "github.com/roledio/roled/auth/pkg/errors"
	"github.com/shomali11/util/xhashes"
)

func (s *accessTokenService) handleRefreshToken(ctx context.Context, req *models.ExchangeTokenRequest, client *entities.Client,
	project *entities.Project) (*models.ExchangeTokenResponse, error) {
	refreshTokenRepo := s.registry.RefreshTokenRepository()
	refreshTokenHash := xhashes.SHA256(req.RefreshToken)
	refreshToken, err := refreshTokenRepo.FindByClientIDAndRefreshTokenHash(ctx, client.ID, refreshTokenHash)
	if err != nil {
		log.WithContext(ctx).Errorw("Failed to find refresh token by client ID and refresh token hash", "error", err)
		return nil, pkgerrors.ErrSystemError.WithError(err)
	}
	if refreshToken == nil {
		log.WithContext(ctx).Errorw("Refresh token not found by client ID and refresh token hash", "client_id", client.ID)
		return nil, errors.ErrInvalidRefreshToken
	}
	if refreshToken.Status == constants.RefreshTokenStatusUsed {
		// A concurrent exchange (or a prior one) already consumed this token.
		// Report it as "already used" rather than "invalid" so the caller gets a
		// clear, non-retryable signal.
		log.WithContext(ctx).Errorw("Refresh token has been used", "refresh_token_id", refreshToken.ID)
		return nil, errors.ErrRefreshTokenAlreadyUsed
	}
	if refreshToken.Status != constants.RefreshTokenStatusIssued {
		log.WithContext(ctx).Errorw("Refresh token is not in issued status", "refresh_token_id", refreshToken.ID, "status", refreshToken.Status)
		return nil, errors.ErrInvalidRefreshToken
	}
	now := time.Now()
	expiredAt := refreshToken.IssuedAt.Add(time.Duration(*refreshToken.ExpiresIn) * time.Second)
	if expiredAt.Before(now) {
		log.WithContext(ctx).Errorw("Refresh token is expired", "refresh_token_id", refreshToken.ID)
		return nil, errors.ErrRefreshTokenExpired
	}
	if refreshToken.UsedAt != nil {
		log.WithContext(ctx).Errorw("Refresh token has been used", "refresh_token_id", refreshToken.ID)
		return nil, errors.ErrRefreshTokenAlreadyUsed
	}

	// Pre-build the new tokens and JWT *before* opening the transaction. These
	// are pure in-memory operations, and keeping them out of the transaction
	// minimises the row-lock window so a concurrent burst stays within the p95
	// budget. Nothing is persisted until commit, so a rollback discards them.
	newRefreshToken, refreshTokenPlain := s.buildRefreshToken(ctx, client, project, refreshToken.AccountID, refreshToken.UserID)
	newAccessToken := s.buildAccessToken(ctx, req.GrantType, client, project, refreshToken.AccountID, refreshToken.UserID)
	newAccessToken.RefreshTokenID = &newRefreshToken.ID
	jwt, err := s.buildJWT(ctx, newAccessToken)
	if err != nil {
		return nil, err
	}
	result := &models.ExchangeTokenResponse{
		AccessToken:           jwt,
		TokenType:             tokenTypeBearer,
		ExpiresIn:             *newAccessToken.ExpiresIn,
		RefreshToken:          refreshTokenPlain,
		RefreshTokenExpiresIn: *newRefreshToken.ExpiresIn,
	}

	// consumeFailed records whether the refresh token could not be transitioned
	// to "used" (i.e. another concurrent request won the race). In that case we
	// still purge the cache so the stale "issued" entry is dropped and later
	// reads observe the committed used state.
	consumeFailed := false
	err = s.registry.Tx(func(registry repositories.Registry) error {
		// Atomically consume the refresh token. The UPDATE is guarded by
		// `status = 'issued' AND used_at IS NULL` (plus an expiry predicate) in
		// the repository, so at most one concurrent transaction can affect a
		// row. A zero row count means the token was already consumed, revoked,
		// or has expired — reject the exchange instead of issuing a second set
		// of tokens.
		affected, err := registry.RefreshTokenRepository().UpdateUsedRefreshToken(ctx, refreshToken)
		if err != nil {
			log.WithContext(ctx).Errorw("Failed to update refresh token as used", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		if affected == 0 {
			log.WithContext(ctx).Warnw("Refresh token could not be consumed, already used, revoked, or expired", "refresh_token_id", refreshToken.ID)
			consumeFailed = true
			return errors.ErrRefreshTokenAlreadyUsed
		}
		// Create a new refresh token. Part of the same transaction, so it rolls
		// back together with the used marker on any later failure.
		if err := registry.RefreshTokenRepository().Create(ctx, newRefreshToken); err != nil {
			log.WithContext(ctx).Errorw("Failed to create new refresh token", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		// Create a new access token linked to the new refresh token.
		if err := registry.AccessTokenRepository().Create(ctx, newAccessToken); err != nil {
			log.WithContext(ctx).Errorw("Failed to create new access token", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		return nil
	})

	if err != nil {
		if consumeFailed {
			// Drop any stale "issued" cache entry so a subsequent read is served
			// from the DB and observes the committed used state.
			shared.InvalidateRefreshTokenCache(ctx, s.redisService, client.ID, refreshTokenHash)
		}
		return nil, err
	}

	// Invalidate the used refresh token cache after successful exchange so
	// later requests cannot be served a stale "issued" view of the credential.
	shared.InvalidateRefreshTokenCache(ctx, s.redisService, client.ID, refreshTokenHash)

	return result, nil
}
