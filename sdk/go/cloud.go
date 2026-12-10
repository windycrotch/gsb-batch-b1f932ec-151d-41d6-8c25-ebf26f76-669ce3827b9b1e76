package rizzbase

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultCloudURL = "https://api.rizzbase.tech"

// Cloudflare refuses unsigned script signatures at the edge, so the SDK
// always introduces itself properly.
const cloudUserAgent = "rizzbase-go/1.3.0"

var cloudServerCodes = map[string]ErrorCode{
	"MISSING_API_KEY":       CodeMissingAPIKey,
	"INVALID_API_KEY":       CodeInvalidAPIKey,
	"NOT_FOUND":             CodeNotFound,
	"VERSION_CONFLICT":      CodeVersionConflict,
	"PROJECT_LIMIT_REACHED": CodeProjectLimitReached,
	"STORAGE_LIMIT_REACHED": CodeStorageLimitReached,
	"VALIDATION_FAILED":     CodeValidationFailed,
}

// CloudProject is one project record as the cloud knows it. The file itself
// stays local or in cloud storage; this is only the record.
type CloudProject struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	Version   int    `json:"version"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// CloudKey is one API key record. The plain key exists only on the value
// CreateKey returns, in the moment it is created, and never again.
type CloudKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	APIKey    string `json:"apiKey"`
	CreatedAt string `json:"createdAt"`
}

type cloudConfig struct {
	baseURL string
	timeout time.Duration
}

// CloudOption configures a CloudClient.
type CloudOption func(*cloudConfig) error

// WithCloudBaseURL overrides the API base URL. It takes precedence over the
// RIZZBASE_CLOUD_URL environment variable.
func WithCloudBaseURL(url string) CloudOption {
	return func(c *cloudConfig) error {
		if strings.TrimSpace(url) == "" {
			return invalid("baseUrl must not be empty.")
		}
		c.baseURL = url
		return nil
	}
}

// WithCloudTimeout sets the per request timeout. Default: 60 seconds.
func WithCloudTimeout(timeout time.Duration) CloudOption {
	return func(c *cloudConfig) error {
		if timeout <= 0 {
			return invalid("timeout must be positive.")
		}
		c.timeout = timeout
		return nil
	}
}

// CloudClient is a client for the Mini Cloud API. One client acts for one
// account, using one API key. Cloud mode moves the encrypted Project file
// between the local machine and the cloud, nothing more: pull the file down,
// work on it with the local engine exactly as before, then push it back. The
// server only ever holds ciphertext, and every push carries the version the
// writer started from, so a stale copy can never overwrite fresh work.
type CloudClient struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// NewCloud builds a CloudClient. An empty apiKey falls back to the
// RIZZBASE_CLOUD_API_KEY environment variable.
func NewCloud(apiKey string, options ...CloudOption) (*CloudClient, error) {
	key := apiKey
	if key == "" {
		key = os.Getenv("RIZZBASE_CLOUD_API_KEY")
	}
	if key == "" {
		return nil, &Error{
			Code:    CodeMissingAPIKey,
			Message: "No cloud API key. Pass apiKey or set the RIZZBASE_CLOUD_API_KEY environment variable.",
		}
	}
	cfg := cloudConfig{baseURL: os.Getenv("RIZZBASE_CLOUD_URL"), timeout: 60 * time.Second}
	if cfg.baseURL == "" {
		cfg.baseURL = defaultCloudURL
	}
	for _, option := range options {
		if err := option(&cfg); err != nil {
			return nil, err
		}
	}
	return &CloudClient{
		apiKey:  key,
		baseURL: strings.TrimRight(cfg.baseURL, "/"),
		http:    &http.Client{Timeout: cfg.timeout},
	}, nil
}

func (c *CloudClient) request(ctx context.Context, method, path string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, sdkError(CodeCloudUnreachable, "The cloud request could not be built.", err)
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("User-Agent", cloudUserAgent)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, sdkError(CodeCloudUnreachable, "The cloud could not be reached.", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		return nil, cloudHTTPError(resp)
	}
	return resp, nil
}

func cloudHTTPError(resp *http.Response) error {
	code := CodeCloudHTTPError
	message := fmt.Sprintf("The cloud answered with status %d.", resp.StatusCode)
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err == nil {
		if json.Unmarshal(raw, &payload) == nil {
			if known, ok := cloudServerCodes[payload.Error.Code]; ok {
				code = known
			}
			if payload.Error.Message != "" {
				message = payload.Error.Message
			}
		}
	}
	return &Error{Code: code, Message: message, Context: map[string]any{"status": resp.StatusCode}}
}

func (c *CloudClient) json(ctx context.Context, method, path string, body any, headers map[string]string, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return sdkError(CodeInvalidArgument, "The request body could not be encoded.", err)
		}
		reader = bytes.NewReader(raw)
		if headers == nil {
			headers = map[string]string{}
		}
		headers["Content-Type"] = "application/json"
	}
	resp, err := c.request(ctx, method, path, reader, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ListProjects returns the account projects, newest update first.
func (c *CloudClient) ListProjects(ctx context.Context) ([]CloudProject, error) {
	var payload struct {
		Projects []CloudProject `json:"projects"`
	}
	if err := c.json(ctx, http.MethodGet, "/projects", nil, nil, &payload); err != nil {
		return nil, err
	}
	return payload.Projects, nil
}

// CreateProject creates an empty cloud project at version 1, ready for its
// first push with expected version 1.
func (c *CloudClient) CreateProject(ctx context.Context, name string) (CloudProject, error) {
	if strings.TrimSpace(name) == "" {
		return CloudProject{}, invalid("A project name must be a non empty string.")
	}
	var payload struct {
		Project CloudProject `json:"project"`
	}
	err := c.json(ctx, http.MethodPost, "/projects", map[string]string{"name": name}, nil, &payload)
	return payload.Project, err
}

// Pull downloads the encrypted project file to destination and returns the
// version pulled. The write lands through a temp file in the same folder,
// so a failed pull never truncates a good local copy.
func (c *CloudClient) Pull(ctx context.Context, projectID, destination string) (int, error) {
	resp, err := c.request(ctx, http.MethodGet, "/projects/"+projectID+"/file", nil, nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	versionHeader := resp.Header.Get("X-Project-Version")
	if versionHeader == "" {
		return 0, &Error{Code: CodeCloudHTTPError, Message: "The cloud answered without a project version."}
	}
	version, err := strconv.Atoi(versionHeader)
	if err != nil {
		return 0, &Error{Code: CodeCloudHTTPError, Message: "The cloud answered with an unreadable project version."}
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, sdkError(CodeCloudUnreachable, "The download broke partway.", err)
	}
	target, err := filepath.Abs(destination)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	temp, err := os.CreateTemp(dir, filepath.Base(target)+".*.part")
	if err != nil {
		return 0, err
	}
	tempName := temp.Name()
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		os.Remove(tempName)
		return 0, err
	}
	if err := temp.Close(); err != nil {
		os.Remove(tempName)
		return 0, err
	}
	if err := os.Rename(tempName, target); err != nil {
		os.Remove(tempName)
		return 0, err
	}
	return version, nil
}

// Push uploads the encrypted project file from source. expectedVersion is
// the version the work started from, normally the one Pull returned. It
// returns the new version. A stale start fails with CodeVersionConflict and
// nothing is written on the server.
func (c *CloudClient) Push(ctx context.Context, projectID, source string, expectedVersion int) (int, error) {
	if expectedVersion < 1 {
		return 0, invalid("expectedVersion must be the integer version the work started from.")
	}
	data, err := os.ReadFile(source)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, &Error{Code: CodeFileNotFound, Message: fmt.Sprintf("There is no file to push at %s.", source), Cause: err}
		}
		return 0, err
	}
	resp, err := c.request(ctx, http.MethodPut, "/projects/"+projectID+"/file", bytes.NewReader(data), map[string]string{
		"X-Expected-Version": strconv.Itoa(expectedVersion),
	})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var payload struct {
		Project struct {
			Version int `json:"version"`
		} `json:"project"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, sdkError(CodeCloudHTTPError, "The cloud answered with an unreadable push result.", err)
	}
	return payload.Project.Version, nil
}

// CreateKey creates a new API key on the account. The plain key rides on
// the returned value once and is never shown again.
func (c *CloudClient) CreateKey(ctx context.Context, name string) (CloudKey, error) {
	body := map[string]string{}
	if name != "" {
		body["name"] = name
	}
	var payload struct {
		Key CloudKey `json:"key"`
	}
	err := c.json(ctx, http.MethodPost, "/keys", body, nil, &payload)
	return payload.Key, err
}

// RevokeKey revokes one of the account keys. Revoking takes effect at once.
func (c *CloudClient) RevokeKey(ctx context.Context, keyID string) error {
	return c.json(ctx, http.MethodDelete, "/keys/"+keyID, nil, nil, nil)
}
