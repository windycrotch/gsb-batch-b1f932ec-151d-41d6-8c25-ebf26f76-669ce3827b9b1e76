package accesstoken

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3/log"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/errors"
	"github.com/roledio/roled/auth/internal/models"
	"github.com/roledio/roled/auth/internal/repositories"
	"github.com/roledio/roled/auth/internal/services/shared"
	pkgerrors "github.com/roledio/roled/auth/pkg/errors"
	"github.com/roledio/roled/auth/pkg/utils/pkceutil"
	"github.com/shomali11/util/xhashes"
)

func (s *accessTokenService) handleAuthorizationCode(ctx context.Context, req *models.ExchangeTokenRequest, client *entities.Client,
	project *entities.Project) (*models.ExchangeTokenResponse, error) {
	authCodeRepo := s.registry.AuthCodeRepository()
	codeHash := xhashes.SHA256(req.AuthorizationCode)
	authCode, err := authCodeRepo.FindByClientIDAndCodeHash(ctx, client.ID, codeHash)
	if err != nil {
		log.WithContext(ctx).Errorw("Failed to find auth code by client ID and code hash", "error", err)
		return nil, pkgerrors.ErrSystemError.WithError(err)
	}
	if authCode == nil {
		log.WithContext(ctx).Errorw("Authorization code not found", "code", req.AuthorizationCode)
		return nil, errors.ErrInvalidAuthorizationCode
	}
	if authCode.ClientID != req.ClientID {
		log.WithContext(ctx).Errorw("Client ID mismatch", "expected", authCode.ClientID, "got", req.ClientID)
		return nil, errors.ErrInvalidAuthorizationCode
	}
	if authCode.RedirectURI != req.RedirectURI {
		log.WithContext(ctx).Errorw("Redirect URI mismatch", "expected", authCode.RedirectURI, "got", req.RedirectURI)
		return nil, errors.ErrDifferentAuthorizeRedirectURI
	}
	now := time.Now()
	if authCode.ExpiresAt.Before(now) {
		log.WithContext(ctx).Errorw("Authorization code is expired", "code", req.AuthorizationCode)
		return nil, errors.ErrAuthCodeExpired
	}
	if authCode.UsedAt != nil {
		log.WithContext(ctx).Errorw("Authorization code has been used", "code", req.AuthorizationCode)
		return nil, errors.ErrAuthCodeAlreadyUsed
	}
	// Verify PKCE
	if !pkceutil.VerifyCodeChallenge(req.CodeVerifier, authCode.CodeChallenge, authCode.CodeChallengeMethod) {
		log.WithContext(ctx).Errorw("Code challenge verification failed", "code_verifier", req.CodeVerifier)
		return nil, errors.ErrInvalidCodeVerifier
	}

	// Pre-build the new tokens and JWT *before* opening the transaction. These
	// steps are pure in-memory work (ID generation, hashing, signing) and moving
	// them out keeps the row-lock window inside the transaction as short as
	// possible, which keeps the p95 latency of a 50-way concurrent exchange
	// burst low. Building them here is safe: nothing is persisted until the
	// transaction commits, so a rollback simply discards them.
	newRefreshToken, refreshTokenPlain := s.buildRefreshToken(ctx, client, project, authCode.AccountID, authCode.UserID)
	newAccessToken := s.buildAccessToken(ctx, req.GrantType, client, project, authCode.AccountID, authCode.UserID)
	newAccessToken.RefreshTokenID = &newRefreshToken.ID
	newAccessToken.AuthCodeID = &authCode.ID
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

	// consumeFailed records whether the authorization code could not be
	// transitioned to "used" (i.e. another concurrent request won the race).
	// In that case we still purge the cache so the stale "unused" entry is
	// dropped and subsequent reads observe the committed used state.
	consumeFailed := false
	err = s.registry.Tx(func(registry repositories.Registry) error {
		// Atomically consume the authorization code. The UPDATE is guarded by
		// `used_at IS NULL` (and `expires_at > UTC_TIMESTAMP(4)`) in the
		// repository, so at most one concurrent transaction can affect a row. A
		// zero row count means the code was already consumed or has expired —
		// reject the exchange instead of issuing a second set of tokens.
		affected, err := registry.AuthCodeRepository().UpdateUsedAuthCode(ctx, authCode)
		if err != nil {
			log.WithContext(ctx).Errorw("Failed to mark auth code as used", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		if affected == 0 {
			log.WithContext(ctx).Warnw("Authorization code could not be consumed, already used or expired", "auth_code_id", authCode.ID)
			consumeFailed = true
			return errors.ErrAuthCodeAlreadyUsed
		}
		// Create a new refresh token. Part of the same transaction, so it rolls
		// back together with the used marker on any later failure.
		if err := registry.RefreshTokenRepository().Create(ctx, newRefreshToken); err != nil {
			log.WithContext(ctx).Errorw("Failed to create new refresh token", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		// Create a new access token linked to the new refresh token and the
		// consumed auth code.
		if err := registry.AccessTokenRepository().Create(ctx, newAccessToken); err != nil {
			log.WithContext(ctx).Errorw("Failed to create new access token", "error", err)
			return pkgerrors.ErrSystemError.WithError(err)
		}
		return nil
	})

	if err != nil {
		if consumeFailed {
			// Drop any stale "unused" cache entry so a subsequent read is served
			// from the DB and observes the committed used state.
			shared.InvalidateAuthCodeCache(ctx, s.redisService, client.ID, codeHash)
		}
		return nil, err
	}

	// Invalidate the used auth code cache after successful exchange so later
	// requests cannot be served a stale "unused" view of the credential.
	shared.InvalidateAuthCodeCache(ctx, s.redisService, client.ID, codeHash)

	return result, nil
}
