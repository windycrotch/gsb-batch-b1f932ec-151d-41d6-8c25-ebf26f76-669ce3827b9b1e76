package mariadb

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/roledio/roled/auth/internal/constants"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/repositories/mariadb/testutil"
	"github.com/stretchr/testify/require"
)

// TestAuthCodeConsumeExactlyOnce_Concurrent is the integration-level proof of
// the authorization-code single-use invariant. It fires N concurrent
// UpdateUsedAuthCode calls against the same code and asserts that exactly one
// of them affects a row — the DB, not the cache, is the arbiter.
func TestAuthCodeConsumeExactlyOnce_Concurrent(t *testing.T) {
	ctx := context.Background()
	db := testSuite.GetDB()
	testSuite.CleanTables(t, "auth_codes", "access_tokens", "refresh_tokens", "projects", "clients", "users", "accounts")

	_, err := testutil.CreateAccount(ctx, db, testutil.AccountFixture{ID: "acc_code", Name: "Acc", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateProject(ctx, db, testutil.ProjectFixture{ID: "proj_code", AccountID: "acc_code", Name: "Proj", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateClient(ctx, db, testutil.ClientFixture{ID: "client_code", AccountID: "acc_code", ProjectID: "proj_code", Name: "Client", IsActive: true})
	require.NoError(t, err)

	authCode := &entities.AuthCode{
		ID:                  "code_concurrent_01",
		AccountID:           "acc_code",
		ProjectID:           "proj_code",
		ClientID:            "client_code",
		UserID:              nil,
		CodeHash:            "hash_concurrent",
		CodeChallenge:       "challenge",
		CodeChallengeMethod: "S256",
		RedirectURI:         "http://example.com/cb",
		State:               nil,
		ExpiresAt:           time.Now().Add(time.Hour),
		UsedAt:              nil,
	}
	repo := NewAuthCodeRepository(db)
	require.NoError(t, repo.Create(ctx, authCode))

	const concurrency = 50
	var wg sync.WaitGroup
	results := make([]int, concurrency)
	errs := make([]error, concurrency)
	start := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			affected, err := repo.UpdateUsedAuthCode(ctx, authCode)
			results[idx] = affected
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	successes := 0
	for i := 0; i < concurrency; i++ {
		require.NoError(t, errs[i])
		if results[i] == 1 {
			successes++
		} else {
			require.Equal(t, 0, results[i])
		}
	}
	require.Equal(t, 1, successes, "exactly one concurrent consume must win")
}

// TestAuthCodeConsume_ExpiredRejected asserts an expired code can never be
// consumed, even though the caller already read it as "unused".
func TestAuthCodeConsume_ExpiredRejected(t *testing.T) {
	ctx := context.Background()
	db := testSuite.GetDB()
	testSuite.CleanTables(t, "auth_codes", "access_tokens", "refresh_tokens", "projects", "clients", "users", "accounts")

	_, err := testutil.CreateAccount(ctx, db, testutil.AccountFixture{ID: "acc_exp", Name: "Acc", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateProject(ctx, db, testutil.ProjectFixture{ID: "proj_exp", AccountID: "acc_exp", Name: "Proj", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateClient(ctx, db, testutil.ClientFixture{ID: "client_exp", AccountID: "acc_exp", ProjectID: "proj_exp", Name: "Client", IsActive: true})
	require.NoError(t, err)

	authCode := &entities.AuthCode{
		ID:                  "code_expired_01",
		AccountID:           "acc_exp",
		ProjectID:           "proj_exp",
		ClientID:            "client_exp",
		CodeHash:            "hash_expired",
		CodeChallenge:       "challenge",
		CodeChallengeMethod: "S256",
		RedirectURI:         "http://example.com/cb",
		ExpiresAt:           time.Now().Add(-time.Minute),
	}
	repo := NewAuthCodeRepository(db)
	require.NoError(t, repo.Create(ctx, authCode))

	affected, err := repo.UpdateUsedAuthCode(ctx, authCode)
	require.NoError(t, err)
	require.Equal(t, 0, affected, "an expired code must not be consumable")
}

// TestRefreshTokenConsumeExactlyOnce_Concurrent is the integration-level proof
// of the refresh-token single-use invariant under concurrency.
func TestRefreshTokenConsumeExactlyOnce_Concurrent(t *testing.T) {
	ctx := context.Background()
	db := testSuite.GetDB()
	testSuite.CleanTables(t, "refresh_tokens", "access_tokens", "projects", "clients", "users", "accounts")

	_, err := testutil.CreateAccount(ctx, db, testutil.AccountFixture{ID: "acc_rt", Name: "Acc", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateProject(ctx, db, testutil.ProjectFixture{ID: "proj_rt", AccountID: "acc_rt", Name: "Proj", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateClient(ctx, db, testutil.ClientFixture{ID: "client_rt", AccountID: "acc_rt", ProjectID: "proj_rt", Name: "Client", IsActive: true})
	require.NoError(t, err)

	expiresIn := 3600
	issuedAt := time.Now().Add(-time.Minute)
	refreshToken := &entities.RefreshToken{
		ID:               "rt_concurrent_01",
		AccountID:        "acc_rt",
		ProjectID:        "proj_rt",
		ClientID:         "client_rt",
		RefreshTokenHash: "hash_concurrent_rt",
		Status:           constants.RefreshTokenStatusIssued,
		ExpiresIn:        &expiresIn,
		IssuedAt:         &issuedAt,
	}
	repo := NewRefreshTokenRepository(db)
	require.NoError(t, repo.Create(ctx, refreshToken))

	const concurrency = 50
	var wg sync.WaitGroup
	results := make([]int, concurrency)
	errs := make([]error, concurrency)
	start := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			affected, err := repo.UpdateUsedRefreshToken(ctx, refreshToken)
			results[idx] = affected
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	successes := 0
	for i := 0; i < concurrency; i++ {
		require.NoError(t, errs[i])
		if results[i] == 1 {
			successes++
		} else {
			require.Equal(t, 0, results[i])
		}
	}
	require.Equal(t, 1, successes, "exactly one concurrent consume must win")
}

// TestRefreshTokenConsume_RevokedRejected asserts a revoked token can never be
// consumed, even if the caller read it as "issued" from a stale cache.
func TestRefreshTokenConsume_RevokedRejected(t *testing.T) {
	ctx := context.Background()
	db := testSuite.GetDB()
	testSuite.CleanTables(t, "refresh_tokens", "access_tokens", "projects", "clients", "users", "accounts")

	_, err := testutil.CreateAccount(ctx, db, testutil.AccountFixture{ID: "acc_rev", Name: "Acc", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateProject(ctx, db, testutil.ProjectFixture{ID: "proj_rev", AccountID: "acc_rev", Name: "Proj", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateClient(ctx, db, testutil.ClientFixture{ID: "client_rev", AccountID: "acc_rev", ProjectID: "proj_rev", Name: "Client", IsActive: true})
	require.NoError(t, err)

	expiresIn := 3600
	issuedAt := time.Now().Add(-time.Minute)
	refreshToken := &entities.RefreshToken{
		ID:               "rt_revoked_01",
		AccountID:        "acc_rev",
		ProjectID:        "proj_rev",
		ClientID:         "client_rev",
		RefreshTokenHash: "hash_revoked_rt",
		Status:           constants.RefreshTokenStatusRevoked,
		ExpiresIn:        &expiresIn,
		IssuedAt:         &issuedAt,
	}
	repo := NewRefreshTokenRepository(db)
	require.NoError(t, repo.Create(ctx, refreshToken))

	affected, err := repo.UpdateUsedRefreshToken(ctx, refreshToken)
	require.NoError(t, err)
	require.Equal(t, 0, affected, "a revoked token must not be consumable")
}

// TestAuthCodeConsumeRollbackThenRetry asserts that when the transaction that
// consumes the code rolls back, the used marker is rolled back with it and a
// retry with the same code succeeds. This is the "failure recovery" invariant:
// the used marker and the newly created tokens commit or roll back together.
func TestAuthCodeConsumeRollbackThenRetry(t *testing.T) {
	ctx := context.Background()
	db := testSuite.GetDB()
	testSuite.CleanTables(t, "auth_codes", "access_tokens", "refresh_tokens", "projects", "clients", "users", "accounts")

	_, err := testutil.CreateAccount(ctx, db, testutil.AccountFixture{ID: "acc_rb", Name: "Acc", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateProject(ctx, db, testutil.ProjectFixture{ID: "proj_rb", AccountID: "acc_rb", Name: "Proj", IsActive: true})
	require.NoError(t, err)
	_, err = testutil.CreateClient(ctx, db, testutil.ClientFixture{ID: "client_rb", AccountID: "acc_rb", ProjectID: "proj_rb", Name: "Client", IsActive: true})
	require.NoError(t, err)

	authCode := &entities.AuthCode{
		ID:                  "code_rollback_01",
		AccountID:           "acc_rb",
		ProjectID:           "proj_rb",
		ClientID:            "client_rb",
		CodeHash:            "hash_rollback",
		CodeChallenge:       "challenge",
		CodeChallengeMethod: "S256",
		RedirectURI:         "http://example.com/cb",
		ExpiresAt:           time.Now().Add(time.Hour),
	}
	repo := NewAuthCodeRepository(db)
	require.NoError(t, repo.Create(ctx, authCode))

	// Consume inside a transaction, then roll it back.
	tx, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	txRepo := NewAuthCodeRepository(tx)
	affected, err := txRepo.UpdateUsedAuthCode(ctx, authCode)
	require.NoError(t, err)
	require.Equal(t, 1, affected)
	require.NoError(t, tx.Rollback())

	// After rollback the code must still be consumable.
	affected, err = repo.UpdateUsedAuthCode(ctx, authCode)
	require.NoError(t, err)
	require.Equal(t, 1, affected, "a rolled-back consume must leave the code reusable")

	// After a committed consume a retry must fail.
	affected, err = repo.UpdateUsedAuthCode(ctx, authCode)
	require.NoError(t, err)
	require.Equal(t, 0, affected, "a committed consume must make the code single-use")
}
