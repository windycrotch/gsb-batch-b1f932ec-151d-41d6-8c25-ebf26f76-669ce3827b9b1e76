// Package e2e contains black-box-ish integration tests for the beatmap
// submission convergence work. They exercise the real HTTP router (via
// httptest over TCP), a real PostgreSQL database (schema migrated by
// common.NewState) and the real file object store under a temporary data
// directory. They are gated behind HEXAGON_E2E=1 so a plain
// `go test ./...` stays fast and database-free.
package e2e_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hexis-revival/hbxml"
	"github.com/hexis-revival/hexagon/common"
	"github.com/hexis-revival/hexagon/hscore"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	e2eDBName   = "hexagon_submission_e2e"
	e2ePassword = "e2e-pass-2026"
)

type e2eUser struct {
	Id            int
	Name          string
	PasswordHex   string
	PasswordPlain string
}

type e2eEnv struct {
	t       testing.TB
	state   *common.State
	server  *hscore.ScoreServer
	httpSrv *httptest.Server
	dataDir string
	client  *http.Client
}

var e2eDBEnsured sync.Once

func e2eEnabled() bool {
	return os.Getenv("HEXAGON_E2E") == "1" || os.Getenv("HEXAGON_E2E_DSN") != ""
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// ensureE2EDatabase creates the dedicated verification database so the suite
// never touches the application's primary database.
func ensureE2EDatabase(t testing.TB) {
	t.Helper()

	e2eDBEnsured.Do(func() {
		adminDSN := fmt.Sprintf(
			"host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable TimeZone=UTC",
			envOr("HEXAGON_E2E_DB_HOST", "127.0.0.1"),
			envOr("HEXAGON_E2E_DB_PORT", "5432"),
			envOr("HEXAGON_E2E_DB_USER", "postgres"),
			envOr("HEXAGON_E2E_DB_PASSWORD", "examplePassword"),
		)

		db, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{
			Logger: gormlogger.Default.LogMode(gormlogger.Silent),
		})
		if err != nil {
			t.Fatalf("open admin postgres: %v", err)
		}

		var exists bool
		if err := db.Raw("SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = ?)", e2eDBName).Scan(&exists).Error; err != nil {
			t.Fatalf("check e2e database: %v", err)
		}

		if !exists {
			if err := db.Exec("CREATE DATABASE " + e2eDBName).Error; err != nil {
				t.Fatalf("create e2e database: %v", err)
			}
		}

		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
}

func newE2EEnv(t testing.TB) *e2eEnv {
	t.Helper()

	if !e2eEnabled() {
		t.Skip("set HEXAGON_E2E=1 to run the real HTTP/Postgres/storage acceptance suite")
	}

	ensureE2EDatabase(t)

	dataDir := t.TempDir()

	cfg := common.NewStateConfiguration()
	cfg.DataPath = dataDir
	cfg.Database.Host = envOr("HEXAGON_E2E_DB_HOST", "127.0.0.1")
	cfg.Database.Port = atoiOr(envOr("HEXAGON_E2E_DB_PORT", "5432"), 5432)
	cfg.Database.Username = envOr("HEXAGON_E2E_DB_USER", "postgres")
	cfg.Database.Password = envOr("HEXAGON_E2E_DB_PASSWORD", "examplePassword")
	cfg.Database.Database = e2eDBName
	cfg.Database.MaxIdle = 10
	cfg.Database.MaxOpen = 50
	cfg.Redis.Host = envOr("HEXAGON_E2E_REDIS_HOST", "127.0.0.1")
	cfg.Redis.Port = atoiOr(envOr("HEXAGON_E2E_REDIS_PORT", "6379"), 6379)

	state, err := common.NewState(cfg)
	if err != nil {
		t.Fatalf("common.NewState failed: %v", err)
	}

	resetE2ETables(t, state)

	server := hscore.NewServer(
		"127.0.0.1", 0,
		common.CreateLogger("e2e", common.DEBUG),
		state,
	)

	httpSrv := httptest.NewServer(server.Handler())
	t.Cleanup(httpSrv.Close)

	return &e2eEnv{
		t:       t,
		state:   state,
		server:  server,
		httpSrv: httpSrv,
		dataDir: dataDir,
		client:  &http.Client{Timeout: 90 * time.Second},
	}
}

func atoiOr(value string, fallback int) int {
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func resetE2ETables(t testing.TB, state *common.State) {
	t.Helper()

	stmts := []string{
		"TRUNCATE forum_posts, forum_topics, forums, beatmaps, beatmapsets, stats, users RESTART IDENTITY CASCADE",
	}
	for _, stmt := range stmts {
		if err := state.Database.Exec(stmt).Error; err != nil {
			t.Fatalf("reset tables: %v", err)
		}
	}
}

func seedUser(t testing.TB, env *e2eEnv, name string) *e2eUser {
	t.Helper()

	hash, err := common.CreatePasswordHash(e2ePassword)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}

	user := &common.User{
		Name:       name,
		Email:      name + "@e2e.example.test",
		Password:   hash,
		Country:    "XX",
		Activated:  true,
		Restricted: false,
	}

	if err := env.state.Database.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}

	if err := env.state.Database.Create(&common.Stats{UserId: user.Id}).Error; err != nil {
		t.Fatalf("create stats: %v", err)
	}

	digest := sha512.Sum512([]byte(e2ePassword))

	return &e2eUser{
		Id:            user.Id,
		Name:          name,
		PasswordPlain: e2ePassword,
		PasswordHex:   hex.EncodeToString(digest[:]),
	}
}

func seedPendingForum(t testing.TB, env *e2eEnv) int {
	t.Helper()

	forum := &common.Forum{
		Name:        "Pending Beatmaps",
		Description: "Pending beatmap submissions",
	}

	if err := env.state.Database.Create(forum).Error; err != nil {
		t.Fatalf("create forum: %v", err)
	}

	return forum.Id
}

func (u *e2eUser) authFields() map[string]string {
	return map[string]string{
		"u": u.Name,
		"p": u.PasswordHex,
		"x": "20261211",
	}
}

type uploadFile struct {
	Field    string
	Filename string
	Data     []byte
}

func (env *e2eEnv) postForm(path string, fields map[string]string, file *uploadFile) (int, string) {
	env.t.Helper()

	status, body, err := env.postFormE(path, fields, file)
	if err != nil {
		env.t.Fatalf("POST %s: %v", path, err)
	}

	return status, body
}

// postFormE is the error-returning variant safe to call from worker
// goroutines in concurrency tests.
func (env *e2eEnv) postFormE(path string, fields map[string]string, file *uploadFile) (int, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		if err := writer.WriteField(key, fields[key]); err != nil {
			return 0, "", err
		}
	}

	if file != nil {
		field := file.Field
		if field == "" {
			field = "d"
		}

		part, err := writer.CreateFormFile(field, file.Filename)
		if err != nil {
			return 0, "", err
		}

		if _, err := io.Copy(part, bytes.NewReader(file.Data)); err != nil {
			return 0, "", err
		}
	}

	if err := writer.Close(); err != nil {
		return 0, "", err
	}

	request, err := http.NewRequest(http.MethodPost, env.httpSrv.URL+path, &body)
	if err != nil {
		return 0, "", err
	}

	request.Header.Set("Content-Type", writer.FormDataContentType())

	response, err := env.client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, "", err
	}

	return response.StatusCode, string(payload), nil
}

func (env *e2eEnv) getURL(rawURL string) (int, []byte) {
	env.t.Helper()

	response, err := env.client.Get(rawURL)
	if err != nil {
		env.t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer response.Body.Close()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		env.t.Fatalf("read get response: %v", err)
	}

	return response.StatusCode, payload
}

type genIdResult struct {
	StatusCode int
	SetId      int
	BeatmapIds []int
}

func parseGenIdBody(t testing.TB, body string) genIdResult {
	t.Helper()

	parts := strings.Split(strings.TrimSpace(body), ",")
	if len(parts) < 2 {
		t.Fatalf("unexpected genid body %q", body)
	}

	code, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("parse status code from %q: %v", body, err)
	}

	setId, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatalf("parse set id from %q: %v", body, err)
	}

	result := genIdResult{StatusCode: code, SetId: setId, BeatmapIds: []int{}}

	if len(parts) >= 3 && parts[2] != "" {
		for _, raw := range strings.Split(parts[2], ":") {
			id, err := strconv.Atoi(raw)
			if err != nil {
				t.Fatalf("parse beatmap id %q: %v", raw, err)
			}
			result.BeatmapIds = append(result.BeatmapIds, id)
		}
	}

	return result
}

func (env *e2eEnv) genId(t testing.TB, user *e2eUser, setId int, versionList string) genIdResult {
	t.Helper()

	fields := user.authFields()
	fields["s"] = strconv.Itoa(setId)
	fields["v"] = versionList

	status, body := env.postForm("/web/bss-genid.php", fields, nil)
	if status != http.StatusOK {
		t.Fatalf("genid HTTP status %d body %q", status, body)
	}

	result := parseGenIdBody(t, body)
	if result.StatusCode != hscore.BssSuccess {
		t.Fatalf("genid BSS status %d body %q", result.StatusCode, body)
	}

	return result
}

func (env *e2eEnv) uploadPackage(t testing.TB, user *e2eUser, setId int, pkg []byte) string {
	t.Helper()

	fields := user.authFields()
	fields["s"] = strconv.Itoa(setId)

	status, body := env.postForm("/web/bss-upload.php", fields, &uploadFile{
		Field:    "d",
		Filename: "package.zip",
		Data:     pkg,
	})

	if status != http.StatusOK {
		t.Fatalf("upload HTTP status %d body %q", status, body)
	}

	return strings.TrimSpace(body)
}

func (env *e2eEnv) genTopic(t testing.TB, user *e2eUser, setId int) (int, string) {
	t.Helper()

	fields := user.authFields()
	fields["s"] = strconv.Itoa(setId)

	status, body := env.postForm("/web/bss-gentid.php", fields, nil)
	if status != http.StatusOK {
		t.Fatalf("gentid HTTP status %d body %q", status, body)
	}

	parts := strings.SplitN(strings.TrimSpace(body), ",", 2)
	topicId, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("parse topic id from %q: %v", body, err)
	}

	content := ""
	if len(parts) == 2 {
		content = parts[1]
	}

	return topicId, content
}

func (env *e2eEnv) postDescription(t testing.TB, user *e2eUser, setId int, content string) int {
	t.Helper()

	fields := user.authFields()
	fields["s"] = strconv.Itoa(setId)
	fields["t"] = content

	status, _ := env.postForm("/web/bss-post.php", fields, nil)
	return status
}

// --- Package construction ---

type packageOptions struct {
	MapVersionID   int
	Title          string
	Artist         string
	WithAudio      bool
	WithBackground bool
	BlobSize       int
	BlobEntryName  string
	AudioSeconds   int
	HBXMLName      string
}

func buildTestPackage(t testing.TB, opts packageOptions) []byte {
	t.Helper()

	var buffer bytes.Buffer
	zipWriter := zip.NewWriter(&buffer)

	hbxmlName := opts.HBXMLName
	if hbxmlName == "" {
		hbxmlName = "song/[Normal].hbxml"
	}

	audioName := "audio.wav"
	if opts.AudioSeconds <= 0 {
		opts.AudioSeconds = 30
	}

	beatmap := &hbxml.Beatmap{
		Meta: hbxml.Meta{
			Title:        opts.Title,
			Artist:       opts.Artist,
			Creator:      "E2E Author",
			Version:      "Normal",
			Source:       "E2E Source",
			MapSetID:     0,
			MapVersionID: opts.MapVersionID,
			Tags:         []string{"e2e", "convergence"},
		},
		General: hbxml.General{
			AudioFilename: audioName,
			PreviewOffset: 5000,
			SampleSet:     "Normal",
		},
		Difficulty: hbxml.Difficulty{
			HPDrainRate:       5,
			CircleSize:        4,
			OverallDifficulty: 6,
			ApproachRate:      5,
			SliderMultiplier:  1,
			SliderTickRate:    1,
		},
		Events: hbxml.Events{},
		TimingPoints: []hbxml.TimingPoint{
			{Inherited: false, Offset: 0, BPM: 120, TimeSignature: 4, SampleSet: 1, Volume: 80},
			{Inherited: true, Offset: 0, SliderMultiplier: 1.0},
		},
		HitObjects: []hbxml.HitObject{
			{Type: hbxml.HitCircle, StartOffset: 1000, X: 120, Y: 160},
			{Type: hbxml.HitCircle, StartOffset: 2000, X: 240, Y: 160},
			{Type: hbxml.HitCircle, StartOffset: 3000, X: 360, Y: 160},
		},
	}

	if opts.WithBackground {
		beatmap.Events.Backgrounds = []hbxml.Background{{
			Offset:   0,
			Filename: "bg.png",
		}}
	}

	var xmlBuffer bytes.Buffer
	if err := beatmap.Serialize(&xmlBuffer); err != nil {
		t.Fatalf("serialize hbxml: %v", err)
	}

	addZipEntry(t, zipWriter, hbxmlName, xmlBuffer.Bytes())

	if opts.WithAudio {
		addZipEntry(t, zipWriter, audioName, buildWAV(opts.AudioSeconds))
	}

	if opts.WithBackground {
		addZipEntry(t, zipWriter, "bg.png", buildPNG(320, 240))
	}

	if opts.BlobSize > 0 {
		name := opts.BlobEntryName
		if name == "" {
			name = "data/blob.bin"
		}

		// Deterministic incompressible payload so the zip/multipart body is
		// actually ~BlobSize bytes on the wire.
		payload := make([]byte, opts.BlobSize)
		seed := uint64(0x9e3779b97f4a7c15)
		for i := range payload {
			seed = seed*6364136223846793005 + 1442695040888963407
			payload[i] = byte(seed >> 56)
		}

		addZipEntry(t, zipWriter, name, payload)
	}

	if err := zipWriter.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	return buffer.Bytes()
}

func addZipEntry(t testing.TB, zw *zip.Writer, name string, data []byte) {
	t.Helper()

	writer, err := zw.Create(name)
	if err != nil {
		t.Fatalf("create zip entry %s: %v", name, err)
	}

	if _, err := writer.Write(data); err != nil {
		t.Fatalf("write zip entry %s: %v", name, err)
	}
}

// buildWAV creates a valid 16-bit PCM mono WAV with a sine tone.
func buildWAV(seconds int) []byte {
	sampleRate := 8000
	numSamples := sampleRate * seconds
	dataSize := numSamples * 2

	var buffer bytes.Buffer
	buffer.Grow(44 + dataSize)

	_ = binary.Write(&buffer, binary.LittleEndian, []byte("RIFF"))
	_ = binary.Write(&buffer, binary.LittleEndian, uint32(36+dataSize))
	_ = binary.Write(&buffer, binary.LittleEndian, []byte("WAVE"))
	_ = binary.Write(&buffer, binary.LittleEndian, []byte("fmt "))
	_ = binary.Write(&buffer, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buffer, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buffer, binary.LittleEndian, uint16(1)) // mono
	_ = binary.Write(&buffer, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buffer, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buffer, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buffer, binary.LittleEndian, uint16(16))
	_ = binary.Write(&buffer, binary.LittleEndian, []byte("data"))
	_ = binary.Write(&buffer, binary.LittleEndian, uint32(dataSize))

	for i := 0; i < numSamples; i++ {
		// 440 Hz sine, quiet amplitude.
		value := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		_ = binary.Write(&buffer, binary.LittleEndian, value)
	}

	return buffer.Bytes()
}

// buildPNG creates a colored PNG of the given dimensions.
func buildPNG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))

	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			shade := uint8((x + y) % 256)
			img.Set(x, y, color.RGBA{R: shade, G: 40, B: 120, A: 255})
		}
	}

	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		panic(err)
	}

	return buffer.Bytes()
}

// --- DB / FS assertions ---

func fetchSet(t testing.TB, env *e2eEnv, setId int) common.Beatmapset {
	t.Helper()

	var set common.Beatmapset
	if err := env.state.Database.First(&set, setId).Error; err != nil {
		t.Fatalf("fetch beatmapset %d: %v", setId, err)
	}

	return set
}

func fetchBeatmaps(t testing.TB, env *e2eEnv, setId int) []common.Beatmap {
	t.Helper()

	var beatmaps []common.Beatmap
	if err := env.state.Database.Where("set_id = ?", setId).Order("id asc").Find(&beatmaps).Error; err != nil {
		t.Fatalf("fetch beatmaps for set %d: %v", setId, err)
	}

	return beatmaps
}

func countSetsByCreator(t testing.TB, env *e2eEnv, userId int, status common.BeatmapStatus) int64 {
	t.Helper()

	var count int64
	query := env.state.Database.Model(&common.Beatmapset{}).Where("creator_id = ?", userId)
	if status >= 0 {
		query = query.Where("status = ?", status)
	}

	if err := query.Count(&count).Error; err != nil {
		t.Fatalf("count sets: %v", err)
	}

	return count
}

func fetchTopic(t testing.TB, env *e2eEnv, topicId int) common.ForumTopic {
	t.Helper()

	var topic common.ForumTopic
	if err := env.state.Database.First(&topic, topicId).Error; err != nil {
		t.Fatalf("fetch topic %d: %v", topicId, err)
	}

	return topic
}

func fetchInitialPost(t testing.TB, env *e2eEnv, topicId int) common.ForumPost {
	t.Helper()

	var post common.ForumPost
	if err := env.state.Database.Where("topic_id = ?", topicId).Order("id asc").First(&post).Error; err != nil {
		t.Fatalf("fetch initial post for topic %d: %v", topicId, err)
	}

	return post
}

func readArtifact(t testing.TB, env *e2eEnv, folder, key string) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(env.dataDir, folder, key))
	if err != nil {
		t.Fatalf("read artifact %s/%s: %v", folder, key, err)
	}

	return data
}

func artifactExists(env *e2eEnv, folder, key string) bool {
	_, err := os.Stat(filepath.Join(env.dataDir, folder, key))
	return err == nil
}

// mustReadZipEntry extracts one named entry from an in-memory zip.
func mustReadZipEntry(t testing.TB, zipData []byte, name string) []byte {
	t.Helper()

	reader, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		t.Fatalf("open fixture zip: %v", err)
	}

	for _, entry := range reader.File {
		if entry.Name != name {
			continue
		}

		file, err := entry.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", name, err)
		}
		defer file.Close()

		data, err := io.ReadAll(file)
		if err != nil {
			t.Fatalf("read zip entry %s: %v", name, err)
		}

		return data
	}

	t.Fatalf("zip entry %s not found", name)
	return nil
}

func percentileLatency(latencies []time.Duration, percentile float64) time.Duration {
	sorted := make([]time.Duration, len(latencies))
	copy(sorted, latencies)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	index := int(float64(len(sorted)-1) * percentile)
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}

	return sorted[index]
}
