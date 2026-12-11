package accesstoken_test

// This file holds an end-to-end acceptance + performance test for the token
// exchange invariants. It is intentionally gated behind environment variables
// so the regular `go test ./...` run (and CI, which uses testcontainers per
// package) is unaffected:
//
//	ROLED_ACCEPTANCE_DB_DSN   e.g. "roled:pass@tcp(127.0.0.1:13306)/roled_test?parseTime=true"
//	ROLED_ACCEPTANCE_REDIS    e.g. "127.0.0.1:16399"
//
// When either is unset the test is skipped. When set, it runs against real
// MariaDB/MySQL + Redis and asserts:
//   - exactly one of N concurrent exchanges of the same credential succeeds,
//   - the rest fail with the "already used" error,
//   - p95 latency of all N requests stays under the budget,
//   - an expired/revoked credential never succeeds,
//   - the main flow still works with Redis unavailable (DB is authoritative).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/roledio/roled/auth/internal/configs"
	"github.com/roledio/roled/auth/internal/constants"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/models"
	"github.com/roledio/roled/auth/internal/repositories"
	"github.com/roledio/roled/auth/internal/services/accesstoken"
	"github.com/roledio/roled/auth/pkg/databases"
	pkgerrors "github.com/roledio/roled/auth/pkg/errors"
	pkgredis "github.com/roledio/roled/auth/pkg/redis"
	"github.com/roledio/roled/auth/pkg/utils/idutil"
	"github.com/shomali11/util/xhashes"
	"github.com/stretchr/testify/require"

	// Register Go migrations (e.g. seed data) so goose can run them.
	_ "github.com/roledio/roled/auth/migrations"
)

const acceptanceMigrationPath = "../../../migrations"

type acceptanceEnv struct {
	db     *sqlx.DB
	redis  pkgredis.Service
	config *configs.DefaultConfig
	reg    repositories.Registry
	svc    accesstoken.AccessTokenService
}

func migrationPath() string {
	if p := os.Getenv("ROLED_ACCEPTANCE_MIGRATIONS"); p != "" {
		return p
	}
	return acceptanceMigrationPath
}

func setupAcceptanceEnv(t *testing.T) *acceptanceEnv {
	t.Helper()
	dsn := os.Getenv("ROLED_ACCEPTANCE_DB_DSN")
	redisAddr := os.Getenv("ROLED_ACCEPTANCE_REDIS")
	if dsn == "" || redisAddr == "" {
		t.Skip("ROLED_ACCEPTANCE_DB_DSN / ROLED_ACCEPTANCE_REDIS not set; skipping acceptance test")
	}

	_ = os.Setenv("BASE_URL", "http://localhost:8080")
	_ = os.Setenv("CONSOLE_BASE_URL", "http://localhost:4000")
	_ = os.Setenv("ENCRYPTION_MASTER_KEY", idutil.NanoID(32))

	db, err := sqlx.Connect("mysql", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(20)
	require.NoError(t, databases.Migrate(db.DB, databases.DialectMySQL, migrationPath()))
	t.Cleanup(func() { _ = db.Close() })

	host, portStr := splitHostPort(redisAddr)
	port, _ := strconv.Atoi(portStr)
	redisSvc := pkgredis.NewService(&pkgredis.Config{Host: host, Port: port, Prefix: "roledacc" + idutil.NanoID(6)})
	t.Cleanup(func() { _ = redisSvc.Reset(); _ = redisSvc.Close() })

	cfg := &configs.DefaultConfig{}
	cfg.JWT.SigningKey = "acceptance-signing-key"
	cfg.JWT.ExpiryDuration = "1h"
	cfg.JWT.RefreshTokenExpiryDuration = "7d"
	cfg.JWT.AuthCodeExpiryDuration = "2m"
	cfg.BaseURL = "http://test.com"
	cfg.CacheDefaultTTLDuration = 5 * time.Minute

	reg := repositories.NewRegistry(cfg, db, redisSvc)
	svc := accesstoken.NewAccessTokenService(cfg, reg, redisSvc)

	return &acceptanceEnv{db: db, redis: redisSvc, config: cfg, reg: reg, svc: svc}
}

func splitHostPort(addr string) (string, string) {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i], addr[i+1:]
		}
	}
	return addr, ""
}

// seedTenant creates an account/project/client and returns the client ID.
func (e *acceptanceEnv) seedTenant(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	accID := "acc_" + idutil.NanoID(12)
	projID := "proj_" + idutil.NanoID(12)
	clientID := "cli_" + idutil.NanoID(12)
	now := time.Now().UTC().Truncate(time.Millisecond)

	_, err := e.db.ExecContext(ctx, `INSERT INTO accounts (id,name,is_active,is_system,created_at,updated_at) VALUES (?,?,?,?,?,?)`,
		accID, prefix+" acct", true, false, now, now)
	require.NoError(t, err)
	_, err = e.db.ExecContext(ctx, `INSERT INTO projects (id,account_id,name,is_active,is_system,created_at,updated_at) VALUES (?,?,?,?,?,?,?)`,
		projID, accID, prefix+" proj", true, false, now, now)
	require.NoError(t, err)
	_, err = e.db.ExecContext(ctx, `INSERT INTO clients (id,account_id,project_id,name,secret_encrypted,is_active,is_default,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		clientID, accID, projID, prefix+" client", "secret", true, false, now, now)
	require.NoError(t, err)
	return clientID
}

func (e *acceptanceEnv) seedAuthCode(t *testing.T, clientID, plainCode, verifier string, expiresAt time.Time) *entities.AuthCode {
	t.Helper()
	ctx := context.Background()
	// Look up the project/account for the client.
	var accountID, projectID string
	require.NoError(t, e.db.QueryRowxContext(ctx, `SELECT account_id, project_id FROM clients WHERE id = ?`, clientID).Scan(&accountID, &projectID))
	now := time.Now().UTC().Truncate(time.Millisecond)
	code := &entities.AuthCode{
		ID:                  "code_" + idutil.NanoID(12),
		AccountID:           accountID,
		ProjectID:           projectID,
		ClientID:            clientID,
		CodeHash:            xhashes.SHA256(plainCode),
		CodeChallenge:       codeChallenge(verifier),
		CodeChallengeMethod: "S256",
		RedirectURI:         "http://example.com/callback",
		ExpiresAt:           expiresAt.UTC(),
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	_, err := e.db.NamedExecContext(ctx, `INSERT INTO auth_codes (id,account_id,project_id,client_id,code_hash,code_challenge,code_challenge_method,redirect_uri,expires_at,created_at,updated_at)
		VALUES (:id,:account_id,:project_id,:client_id,:code_hash,:code_challenge,:code_challenge_method,:redirect_uri,:expires_at,:created_at,:updated_at)`, code)
	require.NoError(t, err)
	return code
}

func (e *acceptanceEnv) seedRefreshToken(t *testing.T, clientID, plainToken string, status string, issuedAt time.Time, expiresIn int) *entities.RefreshToken {
	t.Helper()
	ctx := context.Background()
	var accountID, projectID string
	require.NoError(t, e.db.QueryRowxContext(ctx, `SELECT account_id, project_id FROM clients WHERE id = ?`, clientID).Scan(&accountID, &projectID))
	now := time.Now().UTC().Truncate(time.Millisecond)
	rt := &entities.RefreshToken{
		ID:               "rt_" + idutil.NanoID(12),
		AccountID:        accountID,
		ProjectID:        projectID,
		ClientID:         clientID,
		RefreshTokenHash: xhashes.SHA256(plainToken),
		Status:           status,
		ExpiresIn:        &expiresIn,
		IssuedAt:         &issuedAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	_, err := e.db.NamedExecContext(ctx, `INSERT INTO refresh_tokens (id,account_id,project_id,client_id,refresh_token_hash,status,expires_in,issued_at,created_at,updated_at)
		VALUES (:id,:account_id,:project_id,:client_id,:refresh_token_hash,:status,:expires_in,:issued_at,:created_at,:updated_at)`, rt)
	require.NoError(t, err)
	return rt
}

func codeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// runConcurrent performs n concurrent exchanges and returns success count,
// already-used count, other errors, and per-request latencies.
type burstResult struct {
	successes    int
	alreadyUsed  int
	otherErrs    []error
	latencies    []time.Duration
	totalSeconds int
}

func runBurst(svc accesstoken.AccessTokenService, req *models.ExchangeTokenRequest, n int) burstResult {
	var wg sync.WaitGroup
	var mu sync.Mutex
	res := burstResult{latencies: make([]time.Duration, 0, n)}
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			begin := time.Now()
			_, err := svc.ExchangeToken(context.Background(), req)
			elapsed := time.Since(begin)
			mu.Lock()
			res.latencies = append(res.latencies, elapsed)
			if err == nil {
				res.successes++
			} else if isAlreadyUsed(err) {
				res.alreadyUsed++
			} else {
				res.otherErrs = append(res.otherErrs, err)
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	sort.Slice(res.latencies, func(i, j int) bool { return res.latencies[i] < res.latencies[j] })
	return res
}

func isAlreadyUsed(err error) bool {
	return errorsIs(err, "auth_code_already_used") || errorsIs(err, "refresh_token_already_used")
}

func percentile(latencies []time.Duration, p float64) time.Duration {
	if len(latencies) == 0 {
		return 0
	}
	idx := int(float64(len(latencies)-1) * p)
	return latencies[idx]
}

func TestAcceptance_AuthorizationCode_ConcurrentSingleSuccess(t *testing.T) {
	env := setupAcceptanceEnv(t)
	clientID := env.seedTenant(t, "authcode")

	// Warm up the DB connection pool and prepared-statement cache with one
	// throwaway burst so the measured rounds reflect steady-state latency rather
	// than first-request cold-start cost.
	warmCode := "code_" + idutil.NanoID(24)
	warmVerifier := "verifier_" + idutil.NanoID(20)
	env.seedAuthCode(t, clientID, warmCode, warmVerifier, time.Now().Add(2*time.Minute))
	_ = runBurst(env.svc, &models.ExchangeTokenRequest{
		GrantType:         constants.GrantTypeAuthorizationCode,
		ClientID:          clientID,
		AuthorizationCode: warmCode,
		RedirectURI:       "http://example.com/callback",
		CodeVerifier:      warmVerifier,
	}, 50)

	for round := 1; round <= 5; round++ {
		plainCode := "code_" + idutil.NanoID(24)
		verifier := "verifier_" + idutil.NanoID(20)
		env.seedAuthCode(t, clientID, plainCode, verifier, time.Now().Add(2*time.Minute))

		req := &models.ExchangeTokenRequest{
			GrantType:         constants.GrantTypeAuthorizationCode,
			ClientID:          clientID,
			AuthorizationCode: plainCode,
			RedirectURI:       "http://example.com/callback",
			CodeVerifier:      verifier,
		}
		res := runBurst(env.svc, req, 50)
		p95 := percentile(res.latencies, 0.95)
		t.Logf("round %d: success=%d alreadyUsed=%d other=%d p95=%s", round, res.successes, res.alreadyUsed, len(res.otherErrs), p95)
		require.Emptyf(t, res.otherErrs, "unexpected errors: %v", res.otherErrs)
		require.Equal(t, 1, res.successes, "exactly one exchange must succeed")
		require.Equal(t, 49, res.alreadyUsed, "all losers must get already-used")
		require.LessOrEqual(t, p95.Milliseconds(), int64(300), "p95 must stay within 300ms budget")
	}
}

func TestAcceptance_RefreshToken_ConcurrentSingleSuccess(t *testing.T) {
	env := setupAcceptanceEnv(t)
	clientID := env.seedTenant(t, "refresh")

	// Warm-up burst (see the auth-code test above).
	warmToken := "rt_" + idutil.NanoID(40)
	env.seedRefreshToken(t, clientID, warmToken, constants.RefreshTokenStatusIssued, time.Now().Add(-time.Minute), 3600)
	_ = runBurst(env.svc, &models.ExchangeTokenRequest{
		GrantType:    constants.GrantTypeRefreshToken,
		ClientID:     clientID,
		RefreshToken: warmToken,
	}, 50)

	for round := 1; round <= 5; round++ {
		plainToken := "rt_" + idutil.NanoID(40)
		env.seedRefreshToken(t, clientID, plainToken, constants.RefreshTokenStatusIssued, time.Now().Add(-time.Minute), 3600)
		req := &models.ExchangeTokenRequest{
			GrantType:    constants.GrantTypeRefreshToken,
			ClientID:     clientID,
			RefreshToken: plainToken,
		}
		res := runBurst(env.svc, req, 50)
		p95 := percentile(res.latencies, 0.95)
		t.Logf("round %d: success=%d alreadyUsed=%d other=%d p95=%s", round, res.successes, res.alreadyUsed, len(res.otherErrs), p95)
		require.Emptyf(t, res.otherErrs, "unexpected errors: %v", res.otherErrs)
		require.Equal(t, 1, res.successes, "exactly one exchange must succeed")
		require.Equal(t, 49, res.alreadyUsed, "all losers must get already-used")
		require.LessOrEqual(t, p95.Milliseconds(), int64(300), "p95 must stay within 300ms budget")
	}
}

func TestAcceptance_ExpiredAuthCodeNeverSucceeds(t *testing.T) {
	env := setupAcceptanceEnv(t)
	clientID := env.seedTenant(t, "expired")
	plainCode := "code_" + idutil.NanoID(24)
	verifier := "verifier_" + idutil.NanoID(20)
	env.seedAuthCode(t, clientID, plainCode, verifier, time.Now().Add(-time.Minute))
	req := &models.ExchangeTokenRequest{
		GrantType:         constants.GrantTypeAuthorizationCode,
		ClientID:          clientID,
		AuthorizationCode: plainCode,
		RedirectURI:       "http://example.com/callback",
		CodeVerifier:      verifier,
	}
	res := runBurst(env.svc, req, 10)
	require.Zero(t, res.successes, "an expired code must never be exchanged")
}

func TestAcceptance_RevokedRefreshTokenNeverSucceeds(t *testing.T) {
	env := setupAcceptanceEnv(t)
	clientID := env.seedTenant(t, "revoked")
	plainToken := "rt_" + idutil.NanoID(40)
	env.seedRefreshToken(t, clientID, plainToken, constants.RefreshTokenStatusRevoked, time.Now().Add(-time.Minute), 3600)
	req := &models.ExchangeTokenRequest{
		GrantType:    constants.GrantTypeRefreshToken,
		ClientID:     clientID,
		RefreshToken: plainToken,
	}
	res := runBurst(env.svc, req, 10)
	require.Zero(t, res.successes, "a revoked refresh token must never be exchanged")
}

// TestAcceptance_RedisUnavailableStillSingleUse proves the main flow remains
// single-use when Redis is unavailable. Redis is constructed against the live
// server and then immediately closed, so every cache operation from that point
// on fails; the exchange path must fall back to the DB and the DB must remain
// the sole arbiter of single-use.
func TestAcceptance_RedisUnavailableStillSingleUse(t *testing.T) {
	dsn := os.Getenv("ROLED_ACCEPTANCE_DB_DSN")
	if dsn == "" {
		t.Skip("ROLED_ACCEPTANCE_DB_DSN not set; skipping")
	}
	env := setupAcceptanceEnv(t)
	redisAddr := os.Getenv("ROLED_ACCEPTANCE_REDIS")
	host, portStr := splitHostPort(redisAddr)
	port, _ := strconv.Atoi(portStr)
	deadRedis := pkgredis.NewService(&pkgredis.Config{Host: host, Port: port, Prefix: "dead" + idutil.NanoID(6)})
	// Closing the storage makes every subsequent cache call fail, simulating an
	// unreachable/erroring Redis without panicking in the constructor.
	require.NoError(t, deadRedis.Close())
	deadReg := repositories.NewRegistry(env.config, env.db, deadRedis)
	deadSvc := accesstoken.NewAccessTokenService(env.config, deadReg, deadRedis)

	clientID := env.seedTenant(t, "nosredis")
	plainCode := "code_" + idutil.NanoID(24)
	verifier := "verifier_" + idutil.NanoID(20)
	env.seedAuthCode(t, clientID, plainCode, verifier, time.Now().Add(2*time.Minute))
	req := &models.ExchangeTokenRequest{
		GrantType:         constants.GrantTypeAuthorizationCode,
		ClientID:          clientID,
		AuthorizationCode: plainCode,
		RedirectURI:       "http://example.com/callback",
		CodeVerifier:      verifier,
	}
	res := runBurst(deadSvc, req, 50)
	t.Logf("redis-down: success=%d alreadyUsed=%d other=%d", res.successes, res.alreadyUsed, len(res.otherErrs))
	require.Emptyf(t, res.otherErrs, "unexpected errors: %v", res.otherErrs)
	require.Equal(t, 1, res.successes, "DB must remain the single arbiter when Redis is down")
	require.Equal(t, 49, res.alreadyUsed)
}

func errorsIs(err error, code string) bool {
	var ce pkgerrors.CustomError
	if errorsAS(err, &ce) {
		return ce.Code == code
	}
	return false
}

func errorsAS(err error, target *pkgerrors.CustomError) bool {
	for err != nil {
		if c, ok := err.(pkgerrors.CustomError); ok {
			*target = c
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
