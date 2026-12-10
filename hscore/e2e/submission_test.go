package e2e_test

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hexis-revival/hexagon/common"
	"github.com/hexis-revival/hexagon/hscore"
)

// TestBeatmapSubmissionGenIdConcurrentIdempotent is the A1/A5 probe: 20
// simultaneous identical genid applications from one author must converge on
// exactly one beatmapset/beatmap rows and identical responses, with P95 under
// the 300ms budget on local infrastructure.
func TestBeatmapSubmissionGenIdConcurrentIdempotent(t *testing.T) {
	env := newE2EEnv(t)
	user := seedUser(t, env, "genid_burst")
	seedPendingForum(t, env)

	const concurrency = 20

	type callResult struct {
		status  int
		body    string
		err     error
		latency time.Duration
	}

	results := make([]callResult, concurrency)
	var wg sync.WaitGroup

	fields := user.authFields()
	fields["s"] = "0"
	fields["v"] = "1"

	burstStart := time.Now()

	for i := 0; i < concurrency; i++ {
		wg.Add(1)

		go func(index int) {
			defer wg.Done()

			start := time.Now()
			status, body, err := env.postFormE("/web/bss-genid.php", fields, nil)
			results[index] = callResult{
				status:  status,
				body:    body,
				err:     err,
				latency: time.Since(start),
			}
		}(i)
	}

	wg.Wait()
	burstWall := time.Since(burstStart)

	var sharedSetId int
	var sharedIds []int

	for i, result := range results {
		if result.err != nil {
			t.Fatalf("call %d transport error: %v", i, result.err)
		}

		if result.status != 200 {
			t.Fatalf("call %d HTTP status %d body %q", i, result.status, result.body)
		}

		parsed := parseGenIdBody(t, result.body)
		if parsed.StatusCode != hscore.BssSuccess {
			t.Fatalf("call %d BSS code %d body %q", i, parsed.StatusCode, result.body)
		}

		if sharedSetId == 0 {
			sharedSetId = parsed.SetId
			sharedIds = parsed.BeatmapIds
		} else if parsed.SetId != sharedSetId || !equalInts(parsed.BeatmapIds, sharedIds) {
			t.Fatalf("call %d diverged: set=%d ids=%v vs shared set=%d ids=%v",
				i, parsed.SetId, parsed.BeatmapIds, sharedSetId, sharedIds)
		}
	}

	if sharedSetId <= 0 || len(sharedIds) != 1 {
		t.Fatalf("expected one set with one beatmap, got set=%d ids=%v", sharedSetId, sharedIds)
	}

	if count := countSetsByCreator(t, env, user.Id, common.BeatmapStatusNotSubmitted); count != 1 {
		t.Fatalf("expected exactly 1 active draft in DB, got %d", count)
	}

	beatmaps := fetchBeatmaps(t, env, sharedSetId)
	if len(beatmaps) != 1 || beatmaps[0].Id != sharedIds[0] {
		t.Fatalf("expected exactly beatmap %d, got %+v", sharedIds[0], beatmaps)
	}

	latencies := make([]time.Duration, 0, concurrency)
	for _, result := range results {
		latencies = append(latencies, result.latency)
	}

	p95 := percentileLatency(latencies, 0.95)
	maxLatency := percentileLatency(latencies, 1.0)

	t.Logf("genid burst: wall=%v p95=%v max=%v (budget p95<=300ms)", burstWall, p95, maxLatency)

	if p95 > 300*time.Millisecond {
		t.Errorf("genid P95 %v exceeds 300ms budget", p95)
	}

	// Repeated applications with the returned set id (client retries / double
	// clicks after the first response) must stay idempotent.
	for i := 0; i < 5; i++ {
		result := env.genId(t, user, sharedSetId, strings.Join(sharedIdsStrings(sharedIds), ":"))
		if result.SetId != sharedSetId || !equalInts(result.BeatmapIds, sharedIds) {
			t.Fatalf("sequential re-genid %d diverged: %+v", i, result)
		}
	}

	var retryWg sync.WaitGroup
	retryResults := make([]genIdResult, 5)

	for i := 0; i < 5; i++ {
		retryWg.Add(1)

		go func(index int) {
			defer retryWg.Done()

			fields := user.authFields()
			fields["s"] = strconv.Itoa(sharedSetId)
			fields["v"] = strings.Join(sharedIdsStrings(sharedIds), ":")

			status, body, err := env.postFormE("/web/bss-genid.php", fields, nil)
			if err != nil || status != 200 {
				t.Errorf("concurrent re-genid %d failed: status=%d err=%v body=%q", index, status, err, body)
				return
			}

			retryResults[index] = parseGenIdBody(t, body)
		}(i)
	}

	retryWg.Wait()

	for i, result := range retryResults {
		if result.SetId != sharedSetId || !equalInts(result.BeatmapIds, sharedIds) {
			t.Fatalf("concurrent re-genid %d diverged: %+v", i, result)
		}
	}

	if count := countSetsByCreator(t, env, user.Id, common.BeatmapStatusNotSubmitted); count != 1 {
		t.Fatalf("re-genid storms created extra drafts: %d", count)
	}

	if len(fetchBeatmaps(t, env, sharedSetId)) != 1 {
		t.Fatal("re-genid storms created extra beatmap rows")
	}
}

// TestBeatmapSubmissionHappyPath runs the complete client sequence over real
// HTTP and verifies every database and object-store artifact.
func TestBeatmapSubmissionHappyPath(t *testing.T) {
	env := newE2EEnv(t)
	user := seedUser(t, env, "happy_author")
	seedPendingForum(t, env)

	gen := env.genId(t, user, 0, "1")
	setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

	pkg := buildTestPackage(t, packageOptions{
		MapVersionID:   beatmapId,
		Title:          "Happy Song",
		Artist:         "Happy Artist",
		WithAudio:      true,
		WithBackground: true,
	})

	if body := env.uploadPackage(t, user, setId, pkg); body != "0" {
		t.Fatalf("upload expected success marker 0, got %q", body)
	}

	// Database convergence of the upload.
	set := fetchSet(t, env, setId)
	if set.Title != "Happy Song" || set.Artist != "Happy Artist" {
		t.Fatalf("set metadata not updated: %+v", set)
	}

	if set.Status != common.BeatmapStatusPending {
		t.Fatalf("set status = %d, want Pending(%d)", set.Status, common.BeatmapStatusPending)
	}

	if set.Revision != 1 {
		t.Fatalf("revision = %d, want 1", set.Revision)
	}

	if set.PackageChecksum == "" {
		t.Fatal("package_checksum not recorded")
	}

	beatmaps := fetchBeatmaps(t, env, setId)
	if len(beatmaps) != 1 {
		t.Fatalf("expected 1 beatmap, got %d", len(beatmaps))
	}

	bm := beatmaps[0]
	if bm.Filename != "song/[Normal].hbxml" {
		t.Fatalf("beatmap filename = %q", bm.Filename)
	}

	if bm.Status != common.BeatmapStatusPending {
		t.Fatalf("beatmap status = %d", bm.Status)
	}

	expectedChecksum := md5.Sum(mustReadZipEntry(t, pkg, "song/[Normal].hbxml"))
	if bm.Checksum != hex.EncodeToString(expectedChecksum[:]) {
		t.Fatalf("beatmap checksum mismatch: %s vs %s", bm.Checksum, hex.EncodeToString(expectedChecksum[:]))
	}

	// Object storage state.
	if got := readArtifact(t, env, "packages", strconv.Itoa(setId)); !bytes.Equal(got, pkg) {
		t.Fatal("stored package is not byte-identical to the uploaded package")
	}

	hbxmlBytes := mustReadZipEntry(t, pkg, "song/[Normal].hbxml")
	if got := readArtifact(t, env, "beatmaps", strconv.Itoa(beatmapId)); !bytes.Equal(got, hbxmlBytes) {
		t.Fatal("stored beatmap file does not match the package hbxml entry")
	}

	preview := readArtifact(t, env, "previews", strconv.Itoa(setId))
	if len(preview) < 1024 {
		t.Fatalf("preview snippet too small: %d bytes", len(preview))
	}

	largeThumb := readArtifact(t, env, "thumbnails", strconv.Itoa(setId)+"_large")
	smallThumb := readArtifact(t, env, "thumbnails", strconv.Itoa(setId)+"_small")

	largeCfg, _, err := image.DecodeConfig(bytes.NewReader(largeThumb))
	if err != nil {
		t.Fatalf("large thumbnail not a valid image: %v", err)
	}

	smallCfg, _, err := image.DecodeConfig(bytes.NewReader(smallThumb))
	if err != nil {
		t.Fatalf("small thumbnail not a valid image: %v", err)
	}

	if largeCfg.Width != 160 || largeCfg.Height != 120 {
		t.Fatalf("large thumb dimensions = %dx%d, want 160x120", largeCfg.Width, largeCfg.Height)
	}

	if smallCfg.Width != 80 || smallCfg.Height != 60 {
		t.Fatalf("small thumb dimensions = %dx%d, want 80x60", smallCfg.Width, smallCfg.Height)
	}

	// The client downloads the beatmap file through the real GET endpoint.
	downloadURL := env.httpSrv.URL + "/web/hxs-bup.php?b=" + strconv.Itoa(beatmapId) +
		"&s=" + strconv.Itoa(setId) + "&u=" + strconv.Itoa(user.Id)

	status, downloaded := env.getURL(downloadURL)
	if status != http.StatusOK {
		t.Fatalf("hxs-bup status %d", status)
	}

	if !bytes.Equal(downloaded, hbxmlBytes) {
		t.Fatal("downloaded beatmap differs from the committed hbxml")
	}

	// Topic generation: hidden topic + empty first post + set link.
	topicId, _ := env.genTopic(t, user, setId)
	if topicId <= 0 {
		t.Fatalf("gentid returned invalid topic id")
	}

	set = fetchSet(t, env, setId)
	if set.TopicId == nil || *set.TopicId != topicId {
		t.Fatalf("set topic_id = %v, want %d", set.TopicId, topicId)
	}

	topic := fetchTopic(t, env, topicId)
	if !topic.Hidden {
		t.Fatal("new topic should start hidden")
	}

	initialPost := fetchInitialPost(t, env, topicId)
	if initialPost.Content != "" {
		t.Fatalf("initial post should be empty, got %q", initialPost.Content)
	}

	// Final forum post publishes the description.
	postContent := "[quote]Welcome to the submission[/quote]\n----------------\nThis is the converged description body."
	if status := env.postDescription(t, user, setId, postContent); status != http.StatusOK {
		t.Fatalf("bss-post status = %d", status)
	}

	topic = fetchTopic(t, env, topicId)
	if topic.Hidden {
		t.Fatal("topic should be unhidden after post")
	}

	post := fetchInitialPost(t, env, topicId)
	if post.Content != postContent {
		t.Fatalf("initial post content not updated:\nwant %q\n got %q", postContent, post.Content)
	}

	set = fetchSet(t, env, setId)
	if set.Description != "This is the converged description body." {
		t.Fatalf("set description = %q", set.Description)
	}

	// The upload's metadata must survive the post's targeted update.
	if set.Title != "Happy Song" || set.Artist != "Happy Artist" || set.Status != common.BeatmapStatusPending {
		t.Fatalf("upload metadata was clobbered by post: %+v", set)
	}
}

// TestBeatmapSubmissionFailureRollbackAndRecovery covers A2/A4/A7: a storage
// failure during the first upload leaves the genid state untouched; after the
// fault is removed the same package resubmits with 100% success. It also
// covers a failed re-upload (v2) restoring the previously committed v1
// artifacts and database state.
func TestBeatmapSubmissionFailureRollbackAndRecovery(t *testing.T) {
	t.Run("first upload storage failure rolls back and retry succeeds", func(t *testing.T) {
		env := newE2EEnv(t)
		user := seedUser(t, env, "rollback_first")
		seedPendingForum(t, env)

		gen := env.genId(t, user, 0, "1")
		setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

		// Turn the previews directory into a regular file so the journaled
		// artifact swap fails mid-batch (after beatmaps + package were staged).
		blockerPath := filepath.Join(env.dataDir, "previews")
		if err := os.WriteFile(blockerPath, []byte("blocker"), 0o644); err != nil {
			t.Fatalf("create blocker: %v", err)
		}

		pkg := buildTestPackage(t, packageOptions{
			MapVersionID:   beatmapId,
			Title:          "Rollback Title",
			Artist:         "Rollback Artist",
			WithAudio:      true,
			WithBackground: true,
		})

		if body := env.uploadPackage(t, user, setId, pkg); body != "1" {
			t.Fatalf("failed upload should report marker 1, got %q", body)
		}

		// Database must be exactly the pre-upload genid state.
		set := fetchSet(t, env, setId)
		if set.Status != common.BeatmapStatusNotSubmitted {
			t.Fatalf("set status after failed upload = %d, want NotSubmitted", set.Status)
		}

		if set.Title != "" || set.Artist != "" || set.PackageChecksum != "" || set.Revision != 0 {
			t.Fatalf("set metadata mutated by failed upload: %+v", set)
		}

		if set.TopicId != nil {
			t.Fatalf("topic link should remain nil, got %d", *set.TopicId)
		}

		beatmaps := fetchBeatmaps(t, env, setId)
		if len(beatmaps) != 1 {
			t.Fatalf("expected 1 beatmap row, got %d", len(beatmaps))
		}

		bm := beatmaps[0]
		if bm.Filename != "" || bm.Checksum != "" || bm.Status != common.BeatmapStatusUnknown {
			t.Fatalf("beatmap metadata mutated by failed upload: %+v", bm)
		}

		// No artifacts may remain from the failed attempt.
		for _, artifact := range []struct{ folder, key string }{
			{"packages", strconv.Itoa(setId)},
			{"beatmaps", strconv.Itoa(beatmapId)},
			{"previews", strconv.Itoa(setId)},
			{"thumbnails", strconv.Itoa(setId) + "_large"},
			{"thumbnails", strconv.Itoa(setId) + "_small"},
		} {
			if artifactExists(env, artifact.folder, artifact.key) {
				t.Errorf("artifact %s/%s leaked after rollback", artifact.folder, artifact.key)
			}
		}

		if blocker, err := os.ReadFile(blockerPath); err != nil || string(blocker) != "blocker" {
			t.Fatalf("fault blocker was altered: %q err=%v", blocker, err)
		}

		// Remove the fault and resubmit the SAME package: must succeed.
		if err := os.Remove(blockerPath); err != nil {
			t.Fatalf("remove blocker: %v", err)
		}

		if body := env.uploadPackage(t, user, setId, pkg); body != "0" {
			t.Fatalf("recovery resubmit failed with marker %q", body)
		}

		set = fetchSet(t, env, setId)
		if set.Title != "Rollback Title" || set.Status != common.BeatmapStatusPending || set.Revision != 1 {
			t.Fatalf("recovery upload did not commit expected state: %+v", set)
		}

		if got := readArtifact(t, env, "packages", strconv.Itoa(setId)); !bytes.Equal(got, pkg) {
			t.Fatal("recovery package artifact mismatch")
		}
	})

	t.Run("failed v2 restores committed v1", func(t *testing.T) {
		env := newE2EEnv(t)
		user := seedUser(t, env, "rollback_v2")
		seedPendingForum(t, env)

		gen := env.genId(t, user, 0, "1")
		setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

		pkgV1 := buildTestPackage(t, packageOptions{
			MapVersionID:   beatmapId,
			Title:          "Version One",
			Artist:         "First Artist",
			WithAudio:      true,
			WithBackground: true,
		})

		if body := env.uploadPackage(t, user, setId, pkgV1); body != "0" {
			t.Fatalf("v1 upload failed: %q", body)
		}

		v1Pkg := readArtifact(t, env, "packages", strconv.Itoa(setId))
		v1Hbxml := mustReadZipEntry(t, pkgV1, "song/[Normal].hbxml")
		v1BeatmapFile := readArtifact(t, env, "beatmaps", strconv.Itoa(beatmapId))
		v1Preview := readArtifact(t, env, "previews", strconv.Itoa(setId))

		if !bytes.Equal(v1BeatmapFile, v1Hbxml) {
			t.Fatal("v1 beatmap artifact mismatch before fault")
		}

		// Inject a failure during the v2 swap by replacing the large thumbnail
		// target with a directory, so the atomic rename cannot replace it.
		largeThumbPath := filepath.Join(env.dataDir, "thumbnails", strconv.Itoa(setId)+"_large")
		if err := os.Remove(largeThumbPath); err != nil {
			t.Fatalf("remove v1 large thumb: %v", err)
		}

		if err := os.Mkdir(largeThumbPath, 0o755); err != nil {
			t.Fatalf("create obstruction directory: %v", err)
		}

		pkgV2 := buildTestPackage(t, packageOptions{
			MapVersionID:   beatmapId,
			Title:          "Version Two",
			Artist:         "Second Artist",
			WithAudio:      true,
			WithBackground: true,
		})

		if body := env.uploadPackage(t, user, setId, pkgV2); body != "1" {
			t.Fatalf("v2 upload with injected fault should fail, got %q", body)
		}

		// Database must remain at v1.
		set := fetchSet(t, env, setId)
		if set.Title != "Version One" || set.Artist != "First Artist" || set.Revision != 1 {
			t.Fatalf("DB did not roll back to v1: %+v", set)
		}

		v1Checksum := sha256Hex(v1Pkg)
		if set.PackageChecksum != v1Checksum {
			t.Fatalf("package_checksum = %s, want v1 %s", set.PackageChecksum, v1Checksum)
		}

		bm := fetchBeatmaps(t, env, setId)[0]
		if bm.Version != "Normal" || bm.Filename != "song/[Normal].hbxml" {
			t.Fatalf("beatmap row not restored to v1 shape: %+v", bm)
		}

		// Object storage must be restored to the v1 bytes.
		if got := readArtifact(t, env, "packages", strconv.Itoa(setId)); !bytes.Equal(got, v1Pkg) {
			t.Fatal("package artifact was not restored to v1 after failed v2")
		}

		if got := readArtifact(t, env, "beatmaps", strconv.Itoa(beatmapId)); !bytes.Equal(got, v1BeatmapFile) {
			t.Fatal("beatmap artifact was not restored to v1 after failed v2")
		}

		if got := readArtifact(t, env, "previews", strconv.Itoa(setId)); !bytes.Equal(got, v1Preview) {
			t.Fatal("preview artifact was not restored to v1 after failed v2")
		}

		// The large-thumbnail key is the deliberately injected directory
		// obstruction (the test itself removed the v1 file to create it), so
		// the journal could not back it up. The failed swap must leave that
		// obstruction exactly as injected and must not have published a partial
		// v2 thumbnail next to it.
		info, statErr := os.Stat(largeThumbPath)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected injected directory obstruction at %s, stat=%v err=%v", largeThumbPath, info, statErr)
		}

		// Clear the fault and resubmit v2: must converge to the newest content.
		if err := os.RemoveAll(largeThumbPath); err != nil {
			t.Fatalf("remove obstruction: %v", err)
		}

		if body := env.uploadPackage(t, user, setId, pkgV2); body != "0" {
			t.Fatalf("v2 recovery upload failed: %q", body)
		}

		set = fetchSet(t, env, setId)
		if set.Title != "Version Two" || set.Revision != 2 {
			t.Fatalf("v2 recovery state wrong: %+v", set)
		}

		if got := readArtifact(t, env, "packages", strconv.Itoa(setId)); !bytes.Equal(got, pkgV2) {
			t.Fatal("package artifact is not v2 after recovery")
		}

		largeThumb := readArtifact(t, env, "thumbnails", strconv.Itoa(setId)+"_large")
		if _, _, err := image.DecodeConfig(bytes.NewReader(largeThumb)); err != nil {
			t.Fatalf("v2 large thumbnail invalid: %v", err)
		}
	})
}

// TestBeatmapSubmissionConcurrentUploadAndPost is the A3 cross-module race:
// an upload carrying new metadata and a forum post carrying the description
// run simultaneously against the same set. Both field groups must survive.
func TestBeatmapSubmissionConcurrentUploadAndPost(t *testing.T) {
	env := newE2EEnv(t)
	user := seedUser(t, env, "race_author")
	seedPendingForum(t, env)

	gen := env.genId(t, user, 0, "1")
	setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

	pkgV1 := buildTestPackage(t, packageOptions{
		MapVersionID:   beatmapId,
		Title:          "Race Initial",
		Artist:         "Race Artist",
		WithAudio:      true,
		WithBackground: true,
	})

	if body := env.uploadPackage(t, user, setId, pkgV1); body != "0" {
		t.Fatalf("setup upload failed: %q", body)
	}

	topicId, _ := env.genTopic(t, user, setId)

	pkgV2 := buildTestPackage(t, packageOptions{
		MapVersionID:   beatmapId,
		Title:          "Concurrent New Title",
		Artist:         "Concurrent New Artist",
		WithAudio:      true,
		WithBackground: true,
	})

	postContent := "race intro\n----------------\nConcurrent description body"

	var wg sync.WaitGroup
	var uploadStatus, postStatus int
	var uploadBody string
	var uploadErr, postErr error

	wg.Add(2)

	go func() {
		defer wg.Done()
		fields := user.authFields()
		fields["s"] = strconv.Itoa(setId)
		uploadStatus, uploadBody, uploadErr = env.postFormE("/web/bss-upload.php", fields, &uploadFile{
			Field:    "d",
			Filename: "package.zip",
			Data:     pkgV2,
		})
	}()

	go func() {
		defer wg.Done()
		fields := user.authFields()
		fields["s"] = strconv.Itoa(setId)
		fields["t"] = postContent
		postStatus, _, postErr = env.postFormE("/web/bss-post.php", fields, nil)
	}()

	wg.Wait()

	if uploadErr != nil || uploadStatus != 200 || uploadBody != "0" {
		t.Fatalf("concurrent upload failed: status=%d body=%q err=%v", uploadStatus, uploadBody, uploadErr)
	}

	if postErr != nil || postStatus != http.StatusOK {
		t.Fatalf("concurrent post failed: status=%d err=%v", postStatus, postErr)
	}

	set := fetchSet(t, env, setId)
	if set.Title != "Concurrent New Title" || set.Artist != "Concurrent New Artist" {
		t.Errorf("upload metadata lost under concurrency: %+v", set)
	}

	if set.Description != "Concurrent description body" {
		t.Errorf("post description lost under concurrency: %q", set.Description)
	}

	if set.TopicId == nil || *set.TopicId != topicId {
		t.Errorf("topic link changed: %v want %d", set.TopicId, topicId)
	}

	topic := fetchTopic(t, env, topicId)
	if topic.Hidden {
		t.Error("topic still hidden after concurrent post")
	}

	post := fetchInitialPost(t, env, topicId)
	if post.Content != postContent {
		t.Errorf("initial post content lost under concurrency:\nwant %q\n got %q", postContent, post.Content)
	}

	beatmaps := fetchBeatmaps(t, env, setId)
	if len(beatmaps) != 1 || beatmaps[0].Filename != "song/[Normal].hbxml" {
		t.Errorf("beatmap rows inconsistent after concurrent ops: %+v", beatmaps)
	}
}

// TestBeatmapSubmissionTopicIdempotent storms bss-gentid and asserts one
// topic + one initial post only.
func TestBeatmapSubmissionTopicIdempotent(t *testing.T) {
	env := newE2EEnv(t)
	user := seedUser(t, env, "topic_burst")
	seedPendingForum(t, env)

	gen := env.genId(t, user, 0, "1")
	setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

	pkg := buildTestPackage(t, packageOptions{
		MapVersionID:   beatmapId,
		Title:          "Topic Burst",
		Artist:         "Topic Artist",
		WithAudio:      true,
		WithBackground: true,
	})

	if body := env.uploadPackage(t, user, setId, pkg); body != "0" {
		t.Fatalf("setup upload failed: %q", body)
	}

	const n = 10
	topicIDs := make(chan int, n)
	var wg sync.WaitGroup

	for i := 0; i < n; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			fields := user.authFields()
			fields["s"] = strconv.Itoa(setId)

			status, body, err := env.postFormE("/web/bss-gentid.php", fields, nil)
			if err != nil || status != 200 {
				t.Errorf("gentid call failed: status=%d err=%v body=%q", status, err, body)
				return
			}

			topicID, _, parseErr := parseTopicBody(body)
			if parseErr != nil {
				t.Errorf("parse gentid body %q: %v", body, parseErr)
				return
			}

			topicIDs <- topicID
		}()
	}

	wg.Wait()
	close(topicIDs)

	sharedTopic := 0
	for topicID := range topicIDs {
		if sharedTopic == 0 {
			sharedTopic = topicID
		} else if topicID != sharedTopic {
			t.Fatalf("concurrent gentid returned different topics: %d vs %d", topicID, sharedTopic)
		}
	}

	if sharedTopic <= 0 {
		t.Fatal("no topic id returned")
	}

	var topicCount int64
	if err := env.state.Database.Model(&common.ForumTopic{}).
		Where("creator_id = ? AND title = ?", user.Id, "Topic Artist - Topic Burst").
		Count(&topicCount).Error; err != nil {
		t.Fatalf("count topics: %v", err)
	}

	if topicCount != 1 {
		t.Fatalf("expected exactly 1 topic, got %d", topicCount)
	}

	var postCount int64
	if err := env.state.Database.Model(&common.ForumPost{}).
		Where("topic_id = ?", sharedTopic).Count(&postCount).Error; err != nil {
		t.Fatalf("count posts: %v", err)
	}

	if postCount != 1 {
		t.Fatalf("expected exactly 1 initial post, got %d", postCount)
	}
}

// TestBeatmapSubmissionUploadReplay storms identical uploads after a commit;
// the content-checksum idempotency path must acknowledge all of them without
// bumping the revision or duplicating artifacts.
func TestBeatmapSubmissionUploadReplay(t *testing.T) {
	env := newE2EEnv(t)
	user := seedUser(t, env, "replay_author")
	seedPendingForum(t, env)

	gen := env.genId(t, user, 0, "1")
	setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

	pkg := buildTestPackage(t, packageOptions{
		MapVersionID:   beatmapId,
		Title:          "Replay Song",
		Artist:         "Replay Artist",
		WithAudio:      true,
		WithBackground: true,
	})

	if body := env.uploadPackage(t, user, setId, pkg); body != "0" {
		t.Fatalf("initial upload failed: %q", body)
	}

	const n = 10
	var wg sync.WaitGroup
	bodies := make([]string, n)
	statuses := make([]int, n)
	errs := make([]error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)

		go func(index int) {
			defer wg.Done()

			fields := user.authFields()
			fields["s"] = strconv.Itoa(setId)

			statuses[index], bodies[index], errs[index] = env.postFormE(
				"/web/bss-upload.php", fields,
				&uploadFile{Field: "d", Filename: "package.zip", Data: pkg},
			)
		}(i)
	}

	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil || statuses[i] != 200 || bodies[i] != "0" {
			t.Fatalf("replay %d failed: status=%d body=%q err=%v", i, statuses[i], bodies[i], errs[i])
		}
	}

	set := fetchSet(t, env, setId)
	if set.Revision != 1 {
		t.Fatalf("replays bumped revision to %d", set.Revision)
	}

	if got := readArtifact(t, env, "packages", strconv.Itoa(setId)); !bytes.Equal(got, pkg) {
		t.Fatal("package artifact changed during replay storm")
	}
}

// TestBeatmapSubmissionPerformanceBudgets measures the two contractual
// budgets on the real HTTP + Postgres + storage stack: 20 concurrent genid
// P95 <= 300ms and 5MB package upload P95 <= 2s.
func TestBeatmapSubmissionPerformanceBudgets(t *testing.T) {
	env := newE2EEnv(t)

	// --- genid budget with a fresh author ---
	genUser := seedUser(t, env, "perf_genid")
	seedPendingForum(t, env)

	const genConcurrency = 20
	genLatencies := make([]time.Duration, genConcurrency)
	var wg sync.WaitGroup

	genFields := genUser.authFields()
	genFields["s"] = "0"
	genFields["v"] = "1"

	for i := 0; i < genConcurrency; i++ {
		wg.Add(1)

		go func(index int) {
			defer wg.Done()

			start := time.Now()
			status, body, err := env.postFormE("/web/bss-genid.php", genFields, nil)
			genLatencies[index] = time.Since(start)

			if err != nil || status != 200 {
				t.Errorf("perf genid %d failed: status=%d err=%v body=%q", index, status, err, body)
				return
			}

			parsed := parseGenIdBody(t, body)
			if parsed.StatusCode != hscore.BssSuccess {
				t.Errorf("perf genid %d BSS code %d", index, parsed.StatusCode)
			}
		}(i)
	}

	wg.Wait()

	genP95 := percentileLatency(genLatencies, 0.95)
	t.Logf("PERF genid 20 concurrent P95=%v max=%v", genP95, percentileLatency(genLatencies, 1.0))

	if genP95 > 300*time.Millisecond {
		t.Errorf("genid P95 %v > 300ms", genP95)
	}

	// --- 5MB upload budget on repeated full uploads to one set ---
	upUser := seedUser(t, env, "perf_upload")

	gen := env.genId(t, upUser, 0, "1")
	setId, beatmapId := gen.SetId, gen.BeatmapIds[0]

	const uploadRuns = 10
	uploadLatencies := make([]time.Duration, uploadRuns)

	for i := 0; i < uploadRuns; i++ {
		// Distinct bytes per run so each call is a real apply (not a replay),
		// while keeping the wire package at ~5MB.
		pkg := buildTestPackage(t, packageOptions{
			MapVersionID:   beatmapId,
			Title:          "Perf Upload " + strconv.Itoa(i),
			Artist:         "Perf Artist",
			WithAudio:      true,
			WithBackground: true,
			BlobSize:       5 << 20,
		})

		if len(pkg) < (5<<20)-256*1024 {
			t.Fatalf("package size %d is not ~5MB", len(pkg))
		}

		start := time.Now()
		body := env.uploadPackage(t, upUser, setId, pkg)
		uploadLatencies[i] = time.Since(start)

		if body != "0" {
			t.Fatalf("perf upload run %d failed: marker %q", i, body)
		}
	}

	upP95 := percentileLatency(uploadLatencies, 0.95)
	t.Logf("PERF 5MB uploads n=%d sizes~5MB P95=%v max=%v",
		uploadRuns, upP95, percentileLatency(uploadLatencies, 1.0))

	if upP95 > 2*time.Second {
		t.Errorf("5MB upload P95 %v > 2s", upP95)
	}
}

// BenchmarkBeatmapUpload5MB drives the real HTTP stack with ~5MB packages and
// a fresh set per iteration so every iteration exercises the full pipeline.
func BenchmarkBeatmapUpload5MB(b *testing.B) {
	if !e2eEnabled() {
		b.Skip("set HEXAGON_E2E=1 to run the real-stack benchmark")
	}

	env := newE2EEnv(b)
	user := seedUser(b, env, "bench_upload")
	seedPendingForum(b, env)

	pkg := buildTestPackage(b, packageOptions{
		MapVersionID:   0, // order fallback maps the single hbxml to the new row
		Title:          "Benchmark Upload",
		Artist:         "Benchmark Artist",
		WithAudio:      true,
		WithBackground: true,
		BlobSize:       5 << 20,
	})

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		// Fresh set per iteration: the same 5MB bytes are a real apply for
		// every new set (no checksum replay).
		b.StopTimer()
		gen := env.genId(b, user, 0, "1")
		b.StartTimer()

		fields := user.authFields()
		fields["s"] = strconv.Itoa(gen.SetId)

		status, body, err := env.postFormE("/web/bss-upload.php", fields, &uploadFile{
			Field:    "d",
			Filename: "package.zip",
			Data:     pkg,
		})

		if err != nil || status != 200 || body != "0" {
			b.Fatalf("bench upload iteration %d failed: status=%d body=%q err=%v", i, status, body, err)
		}
	}
}

// --- small local helpers ---

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func sharedIdsStrings(values []int) []string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value)
	}

	return parts
}

func parseTopicBody(body string) (int, string, error) {
	parts := strings.SplitN(strings.TrimSpace(body), ",", 2)
	if len(parts) == 0 || parts[0] == "" {
		return 0, "", strconv.ErrSyntax
	}

	topicID, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, "", err
	}

	content := ""
	if len(parts) == 2 {
		content = parts[1]
	}

	return topicID, content, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
