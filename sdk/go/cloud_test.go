package rizzbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const cloudSeedKey = "rzb_seed_test_key"

// An in memory stand in for the Mini Cloud API, faithful to the contract in
// cloud/API.md: key auth, version guarded uploads, one time keys.
type fakeCloud struct {
	mu            sync.Mutex
	keys          map[string]*fakeKey
	projects      map[string]*fakeProject
	files         map[string][]byte
	counter       int
	lastUserAgent string
}

type fakeKey struct {
	user    string
	plain   string
	revoked bool
}

type fakeProject struct {
	id      string
	user    string
	name    string
	version int
}

func newFakeCloud() *fakeCloud {
	return &fakeCloud{
		keys:     map[string]*fakeKey{"key-seed": {user: "user-1", plain: cloudSeedKey}},
		projects: map[string]*fakeProject{},
		files:    map[string][]byte{},
	}
}

func (f *fakeCloud) nextID(prefix string) string {
	f.counter++
	return fmt.Sprintf("%s-%d", prefix, f.counter)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, _ := json.Marshal(payload)
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	w.Write(raw)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (f *fakeCloud) projectJSON(p *fakeProject) map[string]any {
	return map[string]any{
		"id": p.id, "name": p.name, "sizeBytes": len(f.files[p.id]),
		"version": p.version, "createdAt": "2026-12-02 00:00:00", "updatedAt": "2026-12-02 00:00:00",
	}
}

func (f *fakeCloud) auth(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.Header.Get("X-Api-Key")
	if key == "" {
		writeError(w, 401, "MISSING_API_KEY", "Send your API key in the X-Api-Key header.")
		return "", false
	}
	for _, record := range f.keys {
		if record.plain == key && !record.revoked {
			return record.user, true
		}
	}
	writeError(w, 401, "INVALID_API_KEY", "That API key is not active.")
	return "", false
}

func (f *fakeCloud) owned(user, id string) *fakeProject {
	p := f.projects[id]
	if p == nil || p.user != user {
		return nil
	}
	return p
}

func (f *fakeCloud) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/projects", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			f.lastUserAgent = r.Header.Get("User-Agent")
			user, ok := f.auth(w, r)
			if !ok {
				return
			}
			list := []map[string]any{}
			for _, p := range f.projects {
				if p.user == user {
					list = append(list, f.projectJSON(p))
				}
			}
			writeJSON(w, 200, map[string]any{"projects": list})
		case http.MethodPost:
			user, ok := f.auth(w, r)
			if !ok {
				return
			}
			var body struct {
				Name string `json:"name"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			p := &fakeProject{id: f.nextID("project"), user: user, name: body.Name, version: 1}
			f.projects[p.id] = p
			writeJSON(w, 201, map[string]any{"project": f.projectJSON(p)})
		default:
			writeError(w, 404, "NOT_FOUND", "No route matches that path.")
		}
	})
	mux.HandleFunc("/projects/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		user, ok := f.auth(w, r)
		if !ok {
			return
		}
		if len(parts) == 3 && parts[2] == "file" && r.Method == http.MethodGet {
			p := f.owned(user, parts[1])
			data, has := f.files[parts[1]]
			if p == nil || !has {
				writeError(w, 404, "NOT_FOUND", "That project does not exist.")
				return
			}
			w.Header().Set("X-Project-Version", strconv.Itoa(p.version))
			w.WriteHeader(200)
			w.Write(data)
			return
		}
		if len(parts) == 3 && parts[2] == "file" && r.Method == http.MethodPut {
			p := f.owned(user, parts[1])
			if p == nil {
				writeError(w, 404, "NOT_FOUND", "That project does not exist.")
				return
			}
			expected, err := strconv.Atoi(r.Header.Get("X-Expected-Version"))
			if err != nil {
				writeError(w, 400, "VALIDATION_FAILED", "Send the version you started from.")
				return
			}
			if expected != p.version {
				writeError(w, 409, "VERSION_CONFLICT", "The project changed since you pulled it.")
				return
			}
			data, _ := io.ReadAll(r.Body)
			f.files[p.id] = data
			p.version++
			writeJSON(w, 200, map[string]any{"project": map[string]any{"id": p.id, "version": p.version, "sizeBytes": len(data)}})
			return
		}
		writeError(w, 404, "NOT_FOUND", "No route matches that path.")
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodPost {
			writeError(w, 404, "NOT_FOUND", "No route matches that path.")
			return
		}
		user, ok := f.auth(w, r)
		if !ok {
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		plain := "rzb_" + f.nextID("plain")
		keyID := f.nextID("key")
		f.keys[keyID] = &fakeKey{user: user, plain: plain}
		name := body.Name
		if name == "" {
			name = "Untitled key"
		}
		writeJSON(w, 201, map[string]any{"key": map[string]any{"id": keyID, "name": name, "apiKey": plain, "createdAt": "2026-12-02 00:00:00"}})
	})
	mux.HandleFunc("/keys/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodDelete {
			writeError(w, 404, "NOT_FOUND", "No route matches that path.")
			return
		}
		user, ok := f.auth(w, r)
		if !ok {
			return
		}
		keyID := strings.TrimPrefix(r.URL.Path, "/keys/")
		record := f.keys[keyID]
		if record == nil || record.user != user {
			writeError(w, 404, "NOT_FOUND", "That API key does not exist.")
			return
		}
		record.revoked = true
		writeJSON(w, 200, map[string]any{"key": map[string]any{"id": keyID, "revoked": true}})
	})
	return mux
}

func cloudTestClient(t *testing.T) (*CloudClient, *fakeCloud) {
	t.Helper()
	fake := newFakeCloud()
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	client, err := NewCloud(cloudSeedKey, WithCloudBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewCloud: %v", err)
	}
	return client, fake
}

func expectCloudCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", code)
	}
	var sdkErr *Error
	if !errors.As(err, &sdkErr) {
		t.Fatalf("expected *Error, got %T: %v", err, err)
	}
	if sdkErr.Code != code {
		t.Fatalf("expected code %s, got %s (%v)", code, sdkErr.Code, err)
	}
}

func TestCloudMissingKeyIsACleanError(t *testing.T) {
	t.Setenv("RIZZBASE_CLOUD_API_KEY", "")
	_, err := NewCloud("")
	expectCloudCode(t, err, CodeMissingAPIKey)
}

func TestCloudKeyCanComeFromTheEnvironment(t *testing.T) {
	fake := newFakeCloud()
	server := httptest.NewServer(fake.handler())
	defer server.Close()
	t.Setenv("RIZZBASE_CLOUD_API_KEY", cloudSeedKey)
	client, err := NewCloud("", WithCloudBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewCloud: %v", err)
	}
	if _, err := client.ListProjects(context.Background()); err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
}

func TestCloudSendsAnSDKUserAgent(t *testing.T) {
	client, fake := cloudTestClient(t)
	if _, err := client.ListProjects(context.Background()); err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if !strings.HasPrefix(fake.lastUserAgent, "rizzbase-go") {
		t.Fatalf("user agent = %q", fake.lastUserAgent)
	}
}

func TestCloudWrongKeyMapsToInvalidAPIKey(t *testing.T) {
	_, fake := cloudTestClient(t)
	_ = fake
	server := httptest.NewServer(fake.handler())
	defer server.Close()
	bad, err := NewCloud("rzb_nope", WithCloudBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewCloud: %v", err)
	}
	_, err = bad.ListProjects(context.Background())
	expectCloudCode(t, err, CodeInvalidAPIKey)
}

func TestCloudUnreachableMapsToCloudUnreachable(t *testing.T) {
	client, err := NewCloud(cloudSeedKey, WithCloudBaseURL("http://127.0.0.1:1"))
	if err != nil {
		t.Fatalf("NewCloud: %v", err)
	}
	_, err = client.ListProjects(context.Background())
	expectCloudCode(t, err, CodeCloudUnreachable)
}

func TestCloudRoundTrip(t *testing.T) {
	ctx := context.Background()
	client, _ := cloudTestClient(t)
	dir := t.TempDir()
	local := filepath.Join(dir, "notes.rizz")

	project, err := client.CreateProject(ctx, "Field Notes")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if project.Version != 1 {
		t.Fatalf("version = %d, want 1", project.Version)
	}
	list, err := client.ListProjects(ctx)
	if err != nil || len(list) != 1 || list[0].ID != project.ID {
		t.Fatalf("ListProjects = %v, %v", list, err)
	}

	_, err = client.Pull(ctx, project.ID, local)
	expectCloudCode(t, err, CodeNotFound)

	if err := os.WriteFile(local, []byte("encrypted-bytes-one"), 0o600); err != nil {
		t.Fatal(err)
	}
	version, err := client.Push(ctx, project.ID, local, 1)
	if err != nil || version != 2 {
		t.Fatalf("Push = %d, %v", version, err)
	}

	pulled := filepath.Join(dir, "pulled.rizz")
	version, err = client.Pull(ctx, project.ID, pulled)
	if err != nil || version != 2 {
		t.Fatalf("Pull = %d, %v", version, err)
	}
	data, _ := os.ReadFile(pulled)
	if string(data) != "encrypted-bytes-one" {
		t.Fatalf("pulled bytes = %q", data)
	}
}

func TestCloudStalePushConflicts(t *testing.T) {
	ctx := context.Background()
	client, _ := cloudTestClient(t)
	dir := t.TempDir()
	local := filepath.Join(dir, "draft.rizz")

	project, err := client.CreateProject(ctx, "Shared Draft")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	os.WriteFile(local, []byte("draft-one"), 0o600)
	if version, err := client.Push(ctx, project.ID, local, 1); err != nil || version != 2 {
		t.Fatalf("Push = %d, %v", version, err)
	}
	os.WriteFile(local, []byte("draft-two-from-a-stale-copy"), 0o600)
	_, err = client.Push(ctx, project.ID, local, 1)
	expectCloudCode(t, err, CodeVersionConflict)

	version, err := client.Pull(ctx, project.ID, local)
	if err != nil || version != 2 {
		t.Fatalf("Pull = %d, %v", version, err)
	}
	data, _ := os.ReadFile(local)
	if string(data) != "draft-one" {
		t.Fatalf("local after pull = %q", data)
	}
	os.WriteFile(local, []byte("draft-two"), 0o600)
	if version, err := client.Push(ctx, project.ID, local, 2); err != nil || version != 3 {
		t.Fatalf("Push = %d, %v", version, err)
	}
}

func TestCloudPushMissingFile(t *testing.T) {
	ctx := context.Background()
	client, _ := cloudTestClient(t)
	project, err := client.CreateProject(ctx, "Ghost")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	_, err = client.Push(ctx, project.ID, filepath.Join(t.TempDir(), "nope.rizz"), 1)
	expectCloudCode(t, err, CodeFileNotFound)
}

func TestCloudKeyCreateAndRevoke(t *testing.T) {
	ctx := context.Background()
	client, fake := cloudTestClient(t)
	server := httptest.NewServer(fake.handler())
	defer server.Close()
	owner, err := NewCloud(cloudSeedKey, WithCloudBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewCloud: %v", err)
	}
	_ = client
	created, err := owner.CreateKey(ctx, "laptop")
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !strings.HasPrefix(created.APIKey, "rzb_") {
		t.Fatalf("plain key = %q", created.APIKey)
	}
	other, err := NewCloud(created.APIKey, WithCloudBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewCloud other: %v", err)
	}
	if _, err := other.ListProjects(ctx); err != nil {
		t.Fatalf("ListProjects with new key: %v", err)
	}
	if err := owner.RevokeKey(ctx, created.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	_, err = other.ListProjects(ctx)
	expectCloudCode(t, err, CodeInvalidAPIKey)
}
