package snowflake

import (
	"context"
	"crypto/rsa"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/pkg/errors"
	gosnowflake "github.com/snowflakedb/gosnowflake"
	"github.com/youmark/pkcs8"
	"golang.org/x/crypto/ssh"

	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"

	"github.com/turbot/steampipe-plugin-snowflake/snowflake/session"
)

// cacheKey is the ConnectionCache key (the SDK namespaces it per connection).
const cacheKey = "snowflake"

// connectInflight coalesces concurrent cache misses for the same plugin
// connection so that a burst of first queries creates a single ManagedConnection
// and performs a single initial OAuth token exchange. The Manager itself
// coalesces runtime token refreshes (see session.Manager).
var connectInflight sync.Map // string -> *connectCall

type connectCall struct {
	done chan struct{}
	mgr  *session.Manager
	err  error
}

// openSnowflakeDB is an indirection over sql.Open with the real Snowflake
// driver. Tests override it to inject the hermetic fake driver.
var openSnowflakeDB = func(dsn string) (*sql.DB, error) {
	return sql.Open("snowflake", dsn)
}

// connectionParams is the resolved string/bool form of snowflakeConfig used to
// build DSNs and OAuth requests.
type connectionParams struct {
	account              string
	user                 string
	password             string
	browserAuth          bool
	privateKeyPath       string
	privateKey           string
	privateKeyPassphrase string
	oauthAccessToken     string
	oauthClientID        string
	oauthClientSecret    string
	oauthEndpoint        string
	oauthRedirectURL     string
	oauthRefreshToken    string
	region               string
	role                 string
	database             string
	schema               string
	warehouse            string
}

func resolveConnectionParams(config snowflakeConfig) connectionParams {
	p := connectionParams{}
	if config.Account != nil {
		p.account = *config.Account
	}
	if config.User != nil {
		p.user = *config.User
	}
	if config.Password != nil {
		p.password = *config.Password
	}
	if config.BrowserAuth != nil {
		p.browserAuth = *config.BrowserAuth
	}
	if config.PrivateKeyPath != nil {
		p.privateKeyPath = *config.PrivateKeyPath
	}
	if config.PrivateKey != nil {
		p.privateKey = *config.PrivateKey
	}
	if config.PrivateKeyPassphrase != nil {
		p.privateKeyPassphrase = *config.PrivateKeyPassphrase
	}
	if config.Region != nil {
		p.region = *config.Region
	}
	if config.Role != nil {
		p.role = *config.Role
	}
	if config.OAuthEndpoint != nil {
		p.oauthEndpoint = *config.OAuthEndpoint
	}
	if config.OAuthClientSecret != nil {
		p.oauthClientSecret = *config.OAuthClientSecret
	}
	if config.OAuthClientID != nil {
		p.oauthClientID = *config.OAuthClientID
	}
	if config.OAuthRefreshToken != nil {
		p.oauthRefreshToken = *config.OAuthRefreshToken
	}
	if config.OAuthRedirectURL != nil {
		p.oauthRedirectURL = *config.OAuthRedirectURL
	}
	if config.OAuthAccessToken != nil {
		p.oauthAccessToken = *config.OAuthAccessToken
	}
	// TODO - Required to query general tables through steampipe
	// if config.Database != nil {
	// 	p.database = *config.Database
	// }
	// if config.Schema != nil {
	// 	p.schema = *config.Schema
	// }
	if config.Warehouse != nil {
		p.warehouse = *config.Warehouse
	}
	return p
}

// connect returns the cached resilient session manager for the connection,
// creating it on first use. All table hydrates call this and then invoke
// Manager.QueryContext; the manager handles token-expiry recovery, refresh
// deduplication and cancellation-safe pooling.
func connect(ctx context.Context, d *plugin.QueryData) (*session.Manager, error) {
	// Have we already created and cached the session?
	if cachedData, ok := d.ConnectionCache.Get(ctx, cacheKey); ok {
		if mgr, ok := cachedData.(*session.Manager); ok {
			return mgr, nil
		}
		// Unexpected cached value (e.g. from an older plugin version); drop it
		// and rebuild rather than type-asserting blindly.
		d.ConnectionCache.Delete(ctx, cacheKey)
	}

	flightKey := cacheKey
	if d.Connection != nil && d.Connection.Name != "" {
		flightKey = d.Connection.Name + "/" + cacheKey
	}

	for {
		actual, loaded := connectInflight.LoadOrStore(flightKey, &connectCall{done: make(chan struct{})})
		call := actual.(*connectCall)
		if loaded {
			select {
			case <-call.done:
				if call.err != nil {
					return nil, call.err
				}
				return call.mgr, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// We are the leader for this connection's cold start.
		mgr, err := buildManagedConnection(ctx, d)
		call.mgr = mgr
		call.err = err
		close(call.done)
		connectInflight.Delete(flightKey)
		return mgr, err
	}
}

// buildManagedConnection resolves config, performs the initial OAuth token
// exchange when a refresh token is configured, constructs the resilient
// manager and stores it in the connection cache.
func buildManagedConnection(ctx context.Context, d *plugin.QueryData) (*session.Manager, error) {
	config := GetConfig(d.Connection)
	p := resolveConnectionParams(config)

	initialToken := p.oauthAccessToken
	var refresher session.TokenRefresher

	// Preserve the historical behavior: when an OAuth refresh token is
	// configured, exchange it once up front so a bad refresh credential fails
	// connection setup (and is not cached) instead of failing every query.
	if config.OAuthRefreshToken != nil {
		accessToken, err := GetOauthAccessTokenWithContext(ctx, p.oauthEndpoint, p.oauthClientID, p.oauthClientSecret, GetOauthData(p.oauthRefreshToken, p.oauthRedirectURL))
		if err != nil {
			return nil, fmt.Errorf("could not retreive access token from refresh token: %w", err)
		}
		initialToken = accessToken

		endpoint := p.oauthEndpoint
		clientID := p.oauthClientID
		clientSecret := p.oauthClientSecret
		refreshData := GetOauthData(p.oauthRefreshToken, p.oauthRedirectURL)
		refresher = func(refreshCtx context.Context) (string, error) {
			return GetOauthAccessTokenWithContext(refreshCtx, endpoint, clientID, clientSecret, refreshData)
		}
	}

	establish := func(establishCtx context.Context, accessToken string) (session.QueryExecutor, error) {
		dsn, err := DSN(establishCtx,
			p.account,
			p.user,
			p.password,
			p.browserAuth,
			p.privateKeyPath,
			p.privateKey,
			p.privateKeyPassphrase,
			accessToken,
			p.region,
			p.role,
			p.database,
			p.schema,
			p.warehouse,
		)
		if err != nil {
			plugin.Logger(ctx).Error("DSN", "could not build DSN for snowflake connection", err)
			return nil, fmt.Errorf("could not build DSN for snowflake connection: %w", err)
		}

		db, err := openSnowflakeDB(dsn)
		if err != nil {
			return nil, fmt.Errorf("could not open snowflake database: %w", err)
		}
		return db, nil
	}

	mgr := session.New(establish,
		session.WithInitialToken(initialToken),
		session.WithTokenRefresher(refresher),
		session.WithAuthClassifier(classifySnowflakeAuthError),
		// Bound the shared recovery so a hung OAuth endpoint returns an
		// explicit error instead of pinning queries indefinitely.
		session.WithRecoveryTimeout(15*time.Second),
	)

	if err := d.ConnectionCache.Set(ctx, cacheKey, mgr); err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("could not cache snowflake connection: %w", err)
	}
	return mgr, nil
}

func DSN(ctx context.Context, account, user,
	password string,
	browserAuth bool,
	privateKeyPath,
	privateKey,
	privateKeyPassphrase,
	oauthAccessToken,
	region,
	role, database, schema, warehouse string) (string, error) {

	// us-west-2 is their default region for snowflake instance, if it is mentioned in the connection config
	// don't add it into connection string
	if region == "us-west-2" {
		region = ""
	}

	config := gosnowflake.Config{
		Account:   account,
		User:      user,
		Region:    region,
		Role:      role,
		Database:  database,
		Schema:    schema,
		Warehouse: warehouse,
	}

	if privateKeyPath != "" {
		privateKeyBytes, err := ReadPrivateKeyFile(privateKeyPath)
		if err != nil {
			return "", fmt.Errorf("private key file could not be read: %w", err)
		}
		rsaPrivateKey, err := ParsePrivateKey(privateKeyBytes, []byte(privateKeyPassphrase))
		if err != nil {
			return "", fmt.Errorf("private key could not be parsed: %w", err)
		}
		config.PrivateKey = rsaPrivateKey
		config.Authenticator = gosnowflake.AuthTypeJwt
	} else if privateKey != "" {
		rsaPrivateKey, err := ParsePrivateKey([]byte(privateKey), []byte(privateKeyPassphrase))
		if err != nil {
			return "", fmt.Errorf("private key could not be parsed: %w", err)
		}
		config.PrivateKey = rsaPrivateKey
		config.Authenticator = gosnowflake.AuthTypeJwt
	} else if browserAuth {
		config.Authenticator = gosnowflake.AuthTypeExternalBrowser
	} else if oauthAccessToken != "" {
		config.Authenticator = gosnowflake.AuthTypeOAuth
		config.Token = oauthAccessToken
	} else if password != "" {
		config.Password = password
	} else {
		return "", errors.New("no authentication method provided")
	}

	return gosnowflake.DSN(&config)
}

func ReadPrivateKeyFile(privateKeyPath string) ([]byte, error) {
	expandedPrivateKeyPath, err := homedir.Expand(privateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("invalid path to private key: %w", err)
	}

	privateKeyBytes, err := os.ReadFile(expandedPrivateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("could not read private key: %w", err)
	}

	if len(privateKeyBytes) == 0 {
		return nil, errors.New("Private key is empty")
	}

	return privateKeyBytes, nil
}

func ParsePrivateKey(privateKeyBytes []byte, passhrase []byte) (*rsa.PrivateKey, error) {
	privateKeyBlock, _ := pem.Decode(privateKeyBytes)
	if privateKeyBlock == nil {
		return nil, fmt.Errorf("could not parse private key, key is not in PEM format")
	}

	if privateKeyBlock.Type == "ENCRYPTED PRIVATE KEY" {
		if len(passhrase) == 0 {
			return nil, fmt.Errorf("private key requires a passphrase, but private_key_passphrase was not supplied")
		}
		privateKey, err := pkcs8.ParsePKCS8PrivateKeyRSA(privateKeyBlock.Bytes, passhrase)
		if err != nil {
			return nil, fmt.Errorf(
				"could not parse encrypted private key with passphrase, only ciphers aes-128-cbc, aes-128-gcm, aes-192-cbc, aes-192-gcm, aes-256-cbc, aes-256-gcm, and des-ede3-cbc are supported: %w", err)
		}
		return privateKey, nil
	}

	privateKey, err := ssh.ParseRawPrivateKey(privateKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("could not parse private key: %w", err)
	}

	rsaPrivateKey, ok := privateKey.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("privateKey not of type RSA")
	}
	return rsaPrivateKey, nil
}

type Result struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

func GetOauthData(refreshToken, redirectUrl string) url.Values {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("redirect_uri", redirectUrl)
	return data
}

func GetOauthRequest(dataContent io.Reader, endPoint, clientId, clientSecret string) (*http.Request, error) {
	request, err := http.NewRequest("POST", endPoint, dataContent)
	if err != nil {
		return nil, fmt.Errorf("request to the endpoint could not be completed: %w", err)
	}
	request.SetBasicAuth(clientId, clientSecret)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	return request, nil

}

// GetOauthAccessToken exchanges a refresh token for an access token using a
// background context and a bounded HTTP client. It preserves the original
// exported signature; new callers (and the recovery path) should use
// GetOauthAccessTokenWithContext.
func GetOauthAccessToken(
	endPoint,
	client_id,
	client_secret string,
	data url.Values) (string, error) {

	return GetOauthAccessTokenWithContext(context.Background(), endPoint, client_id, client_secret, data)
}

// GetOauthAccessTokenWithContext performs the OAuth refresh-token exchange
// honoring ctx. The HTTP client has a 30s overall timeout as a backstop even
// if the caller context is unbounded.
func GetOauthAccessTokenWithContext(
	ctx context.Context,
	endPoint,
	clientID,
	clientSecret string,
	data url.Values) (string, error) {

	if ctx == nil {
		ctx = context.Background()
	}
	request, err := GetOauthRequest(strings.NewReader(data.Encode()), endPoint, clientID, clientSecret)
	if err != nil {
		return "", fmt.Errorf("oauth request returned error: %w", err)
	}
	request = request.WithContext(ctx)

	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("response status returned error: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != 200 {
		return "", fmt.Errorf("response status code: %s: %s", strconv.Itoa(response.StatusCode), http.StatusText(response.StatusCode))
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("response body was not able to be parsed: %w", err)
	}
	var result Result
	err = json.Unmarshal(body, &result)
	if err != nil {
		return "", fmt.Errorf("error parsing JSON from Snowflake: %w", err)
	}
	return result.AccessToken, nil
}
