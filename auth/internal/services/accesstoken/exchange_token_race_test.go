package accesstoken

import (
	"context"
	"testing"
	"time"

	"github.com/roledio/roled/auth/internal/configs"
	"github.com/roledio/roled/auth/internal/constants"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/errors"
	"github.com/roledio/roled/auth/internal/models"
	"github.com/roledio/roled/auth/internal/repositories"
	interfacemocks "github.com/roledio/roled/auth/internal/repositories/interfaces/mocks"
	repositorymocks "github.com/roledio/roled/auth/internal/repositories/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"
)

// newAuthCodeExchangeService wires a service with the shared client/project
// lookups used by every authorization-code exchange test.
func newAuthCodeExchangeService(t *testing.T, mockRegistry *repositorymocks.MockRegistry,
	mockClientRepo *interfacemocks.MockClientRepository, mockProjectRepo *interfacemocks.MockProjectRepository) AccessTokenService {
	t.Helper()
	mockRegistry.EXPECT().ClientRepository().Return(mockClientRepo)
	mockRegistry.EXPECT().ProjectRepository().Return(mockProjectRepo)
	mockClientRepo.EXPECT().FindByID(mock.Anything, "test-client").Return(&entities.Client{
		ID:        "test-client",
		ProjectID: "test-project",
		IsActive:  true,
	}, nil)
	mockProjectRepo.EXPECT().FindByID(mock.Anything, "test-project").Return(&entities.Project{
		ID:       "test-project",
		IsActive: true,
	}, nil)
	defaultConfig := configs.DefaultConfig{}
	defaultConfig.JWT.SigningKey = "test-signing-key"
	defaultConfig.JWT.ExpiryDuration = "1h"
	defaultConfig.JWT.RefreshTokenExpiryDuration = "7d"
	defaultConfig.BaseURL = "http://test.com"
	return NewAccessTokenService(&defaultConfig, mockRegistry, nil)
}

func newValidAuthCode() *entities.AuthCode {
	return &entities.AuthCode{
		ID:                  "auth-code-id",
		AccountID:           "test-account",
		ProjectID:           "test-project",
		ClientID:            "test-client",
		UserID:              pointy.String("test-user"),
		CodeHash:            "hash",
		CodeChallenge:       createCodeChallenge("test-verifier"),
		CodeChallengeMethod: "S256",
		RedirectURI:         "http://example.com/callback",
		State:               pointy.String("test-state"),
		ExpiresAt:           time.Now().Add(time.Hour),
	}
}

// TestExchangeToken_AuthorizationCode_LostConsumeRace asserts that when the
// authoritative conditional UPDATE affects zero rows — i.e. a concurrent
// request already consumed the code — the exchange is rejected with the
// "already used" error and no new tokens are emitted.
func TestExchangeToken_AuthorizationCode_LostConsumeRace(t *testing.T) {
	ctx := context.Background()

	mockRegistry := repositorymocks.NewMockRegistry(t)
	mockClientRepo := interfacemocks.NewMockClientRepository(t)
	mockProjectRepo := interfacemocks.NewMockProjectRepository(t)
	mockAuthCodeRepo := interfacemocks.NewMockAuthCodeRepository(t)
	mockRefreshTokenRepo := interfacemocks.NewMockRefreshTokenRepository(t)
	mockAccessTokenRepo := interfacemocks.NewMockAccessTokenRepository(t)

	mockRegistry.EXPECT().AuthCodeRepository().Return(mockAuthCodeRepo)
	service := newAuthCodeExchangeService(t, mockRegistry, mockClientRepo, mockProjectRepo)

	authCode := newValidAuthCode()
	mockAuthCodeRepo.EXPECT().FindByClientIDAndCodeHash(mock.Anything, "test-client", mock.AnythingOfType("string")).Return(authCode, nil)

	// Simulate the race loser: the guarded UPDATE transitions zero rows.
	mockRegistry.EXPECT().Tx(mock.AnythingOfType("func(repositories.Registry) error")).RunAndReturn(func(fn func(repositories.Registry) error) error {
		mockAuthCodeRepo.EXPECT().UpdateUsedAuthCode(mock.Anything, authCode).Return(0, nil)
		return fn(mockRegistry)
	})

	req := &models.ExchangeTokenRequest{
		GrantType:         constants.GrantTypeAuthorizationCode,
		ClientID:          "test-client",
		AuthorizationCode: "test-auth-code",
		RedirectURI:       "http://example.com/callback",
		CodeVerifier:      "test-verifier",
	}

	result, err := service.ExchangeToken(ctx, req)

	require.Error(t, err)
	assert.Equal(t, errors.ErrAuthCodeAlreadyUsed, err)
	assert.Nil(t, result)
	// No tokens must be created by the race loser.
	mockRefreshTokenRepo.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
	mockAccessTokenRepo.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
}

// TestExchangeToken_AuthorizationCode_TxFailureReturnsError asserts that any
// failure inside the transaction propagates as an error (so the registry Tx
// rolls back the used marker together with the partially created tokens).
func TestExchangeToken_AuthorizationCode_TxFailureReturnsError(t *testing.T) {
	ctx := context.Background()

	mockRegistry := repositorymocks.NewMockRegistry(t)
	mockClientRepo := interfacemocks.NewMockClientRepository(t)
	mockProjectRepo := interfacemocks.NewMockProjectRepository(t)
	mockAuthCodeRepo := interfacemocks.NewMockAuthCodeRepository(t)
	mockRefreshTokenRepo := interfacemocks.NewMockRefreshTokenRepository(t)
	mockAccessTokenRepo := interfacemocks.NewMockAccessTokenRepository(t)

	mockRegistry.EXPECT().AuthCodeRepository().Return(mockAuthCodeRepo)
	mockRegistry.EXPECT().RefreshTokenRepository().Return(mockRefreshTokenRepo)
	mockRegistry.EXPECT().AccessTokenRepository().Return(mockAccessTokenRepo)
	service := newAuthCodeExchangeService(t, mockRegistry, mockClientRepo, mockProjectRepo)

	authCode := newValidAuthCode()
	mockAuthCodeRepo.EXPECT().FindByClientIDAndCodeHash(mock.Anything, "test-client", mock.AnythingOfType("string")).Return(authCode, nil)

	createErr := assert.AnError
	mockRegistry.EXPECT().Tx(mock.AnythingOfType("func(repositories.Registry) error")).RunAndReturn(func(fn func(repositories.Registry) error) error {
		mockAuthCodeRepo.EXPECT().UpdateUsedAuthCode(mock.Anything, authCode).Return(1, nil)
		mockRefreshTokenRepo.EXPECT().Create(mock.Anything, mock.AnythingOfType("*entities.RefreshToken")).Return(nil)
		// Access token creation fails -> the closure returns an error -> Tx rolls back.
		mockAccessTokenRepo.EXPECT().Create(mock.Anything, mock.AnythingOfType("*entities.AccessToken")).Return(createErr)
		return fn(mockRegistry)
	})

	req := &models.ExchangeTokenRequest{
		GrantType:         constants.GrantTypeAuthorizationCode,
		ClientID:          "test-client",
		AuthorizationCode: "test-auth-code",
		RedirectURI:       "http://example.com/callback",
		CodeVerifier:      "test-verifier",
	}

	result, err := service.ExchangeToken(ctx, req)

	require.Error(t, err)
	assert.Nil(t, result)
}
