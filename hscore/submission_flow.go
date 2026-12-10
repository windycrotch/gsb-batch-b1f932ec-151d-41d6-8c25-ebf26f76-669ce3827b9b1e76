package hscore

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hexis-revival/hbxml"
	"github.com/hexis-revival/hexagon/common"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Sentinel errors used by the HTTP handlers to map flow failures onto the
// wire status codes the legacy client understands.
var (
	errSetNotFound    = errors.New("beatmapset not found")
	errTopicNotFound  = errors.New("forum topic or initial post not found")
	errForumNotFound  = errors.New("pending beatmaps forum not found")
	errForbidden      = errors.New("beatmapset is not owned by the user or is not in a submittable state")
	errPackageInvalid = errors.New("package could not be processed")
)

// GenIdOutcome is the convergent result of a bss-genid application.
type GenIdOutcome struct {
	SetId      int
	BeatmapIds []int
	// ReusedDraft is true when the request joined an existing active draft
	// instead of creating a new beatmapset.
	ReusedDraft bool
}

// UploadOutcome reports the result of a bss-upload.
type UploadOutcome struct {
	SetId int
	// Replayed is true when the exact same package was already committed for
	// the set (a retried/double-clicked upload); no mutation was repeated.
	Replayed bool
}

// ApplyGenId converges a bss-genid request into exactly one beatmapset and a
// deterministic set of beatmap rows.
//
//   - request.SetId == 0: a first-time application. Concurrent identical
//     applications from the same author are serialized on the author draft
//     lock and converge on the single active (NotSubmitted) draft, so a 20x
//     burst yields one set and identical id lists.
//   - request.SetId > 0: an application/re-application for an existing set.
//     The set lock plus a row-locked transaction makes beatmap reconciliation
//     idempotent under retries and concurrent calls.
//
// The returned code is the BSS status to write back (BssSuccess on success).
func ApplyGenId(request *BeatmapSubmissionRequest, user *common.User, server *ScoreServer) (*GenIdOutcome, int) {
	if request.SetId > 0 {
		unlock := server.Locks.Lock(submissionLockKey(request.SetId))
		defer unlock()
		return applyExistingGenId(request, user, server)
	}

	unlockDraft := server.Locks.Lock(newDraftLockKey(user.Id))
	defer unlockDraft()

	return applyNewGenId(request, user, server)
}

func applyExistingGenId(request *BeatmapSubmissionRequest, user *common.User, server *ScoreServer) (*GenIdOutcome, int) {
	outcome := &GenIdOutcome{BeatmapIds: []int{}}
	code := BssSuccess

	err := server.State.Database.Transaction(func(tx *gorm.DB) error {
		var set common.Beatmapset
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&set, request.SetId).Error; err != nil {
			return err
		}

		if status := ValidateBeatmapset(&set, user, server); status != BssSuccess {
			code = status
			return errValidationRejected
		}

		ids, err := reconcileBeatmapsTx(tx, &set, request.BeatmapIds, server)
		if err != nil {
			return err
		}

		outcome.SetId = set.Id
		outcome.BeatmapIds = ids
		return nil
	})

	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			server.Logger.Warningf("[Beatmap Submission] genid for unknown set %d by '%s'", request.SetId, user.Name)
			return nil, BssNotAvailable
		}
		if errors.Is(err, errValidationRejected) {
			return outcome, code
		}
		server.Logger.Errorf("[Beatmap Submission] genid update failed: %s", err)
		return nil, BssNotAvailable
	}

	server.Logger.Infof(
		"[Beatmap Submission] genid converged for '%s' set %d with %d beatmaps",
		user.Name, outcome.SetId, len(outcome.BeatmapIds),
	)
	return outcome, BssSuccess
}

var errValidationRejected = errors.New("beatmapset validation rejected")

func applyNewGenId(request *BeatmapSubmissionRequest, user *common.User, server *ScoreServer) (*GenIdOutcome, int) {
	outcome := &GenIdOutcome{BeatmapIds: []int{}}
	code := BssSuccess

	err := server.State.Database.Transaction(func(tx *gorm.DB) error {
		// Join the author's single active draft if one exists. The partial
		// unique index uq_beatmapsets_active_draft is the database backstop.
		var draft common.Beatmapset
		findErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("creator_id = ? AND status = ?", user.Id, common.BeatmapStatusNotSubmitted).
			Order("id DESC").
			First(&draft).Error

		if findErr == nil {
			// All mutations for a set take the per-set lock; acquire it after
			// the draft lock to preserve a global draft->set ordering.
			unlockSet := server.Locks.Lock(submissionLockKey(draft.Id))
			defer unlockSet()

			ids, err := reconcileBeatmapsTx(tx, &draft, request.BeatmapIds, server)
			if err != nil {
				return err
			}

			outcome.SetId = draft.Id
			outcome.BeatmapIds = ids
			outcome.ReusedDraft = true
			return nil
		}

		if !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return findErr
		}

		remaining, err := RemainingBeatmapUploads(user, server)
		if err != nil {
			return err
		}

		if remaining <= 0 {
			server.Logger.Warningf("[Beatmap Submission] No remaining uploads for '%s'", user.Name)
			code = BssNotAvailable
			return errQuotaExhausted
		}

		set := &common.Beatmapset{
			Title:       "",
			Artist:      "",
			Source:      "",
			Tags:        []string{},
			CreatorId:   user.Id,
			Status:      common.BeatmapStatusNotSubmitted,
			Description: "",
		}
		if err := tx.Create(set).Error; err != nil {
			return err
		}

		beatmaps := make([]common.Beatmap, 0, len(request.BeatmapIds))
		for range request.BeatmapIds {
			beatmaps = append(beatmaps, common.Beatmap{
				SetId:     set.Id,
				CreatorId: user.Id,
			})
		}

		if len(beatmaps) > 0 {
			if err := tx.Create(&beatmaps).Error; err != nil {
				return err
			}
		}

		ids := make([]int, 0, len(beatmaps))
		for _, beatmap := range beatmaps {
			ids = append(ids, beatmap.Id)
		}

		outcome.SetId = set.Id
		outcome.BeatmapIds = ids
		return nil
	})

	if err != nil {
		if errors.Is(err, errQuotaExhausted) {
			return outcome, code
		}
		server.Logger.Errorf("[Beatmap Submission] genid creation failed: %s", err)
		return nil, BssNotAvailable
	}

	if outcome.ReusedDraft {
		server.Logger.Infof(
			"[Beatmap Submission] Reused active draft %d for '%s' (%d beatmaps)",
			outcome.SetId, user.Name, len(outcome.BeatmapIds),
		)
	} else {
		server.Logger.Infof(
			"[Beatmap Submission] Created beatmapset %d for '%s' with %d beatmaps",
			outcome.SetId, user.Name, len(outcome.BeatmapIds),
		)
	}

	return outcome, BssSuccess
}

var errQuotaExhausted = errors.New("upload quota exhausted")

// reconcileBeatmapsTx makes the beatmap rows of a set match the requested
// number of difficulties. It is idempotent: a repeated call with the same
// list performs no structural change.
func reconcileBeatmapsTx(tx *gorm.DB, set *common.Beatmapset, requestedIds []int, server *ScoreServer) ([]int, error) {
	desired := len(requestedIds)
	if desired <= 0 {
		return nil, errors.New("beatmapIds list is empty")
	}

	var current []common.Beatmap
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("set_id = ?", set.Id).
		Order("id asc").
		Find(&current).Error; err != nil {
		return nil, err
	}

	// Fast path: the requested difficulty count already matches the rows.
	// This is the common retry/burst case and needs no structural change or
	// second query.
	if desired == len(current) {
		ids := make([]int, 0, len(current))
		for _, beatmap := range current {
			ids = append(ids, beatmap.Id)
		}

		return ids, nil
	}

	if desired < len(current) {
		// If the client echoed real beatmap ids, keep exactly those rows.
		requestedSet := make(map[int]bool, len(requestedIds))
		explicitMatches := 0

		for _, requested := range requestedIds {
			if requested <= 0 {
				continue
			}
			for _, beatmap := range current {
				if beatmap.Id == requested {
					requestedSet[requested] = true
					explicitMatches++
					break
				}
			}
		}

		var removed []common.Beatmap

		if explicitMatches == desired && len(requestedSet) == desired {
			for _, beatmap := range current {
				if !requestedSet[beatmap.Id] {
					removed = append(removed, beatmap)
				}
			}
		} else {
			// Placeholder/count-style request: drop the newest extra rows.
			removed = current[desired:]
		}

		for _, beatmap := range removed {
			if err := tx.Delete(&common.Beatmap{}, beatmap.Id).Error; err != nil {
				return nil, err
			}

			// Orphaned per-beatmap artifacts are removed best-effort; the row
			// deletion is the authoritative state change.
			if err := server.State.Storage.RemoveBeatmapFile(beatmap.Id); err != nil {
				server.Logger.Debugf("[Beatmap Submission] Could not remove beatmap file %d: %s", beatmap.Id, err)
			}
		}

		server.Logger.Debugf(
			"[Beatmap Submission] Reconciled set %d: removed %d beatmaps",
			set.Id, len(removed),
		)
	} else if desired > len(current) {
		toCreate := desired - len(current)
		newBeatmaps := make([]common.Beatmap, 0, toCreate)

		for range toCreate {
			newBeatmaps = append(newBeatmaps, common.Beatmap{
				SetId:     set.Id,
				CreatorId: set.CreatorId,
			})
		}

		if err := tx.Create(&newBeatmaps).Error; err != nil {
			return nil, err
		}

		server.Logger.Debugf(
			"[Beatmap Submission] Reconciled set %d: added %d beatmaps",
			set.Id, toCreate,
		)
	}

	var final []common.Beatmap
	if err := tx.Where("set_id = ?", set.Id).Order("id asc").Find(&final).Error; err != nil {
		return nil, err
	}

	ids := make([]int, 0, len(final))
	for _, beatmap := range final {
		ids = append(ids, beatmap.Id)
	}

	return ids, nil
}

// ApplyUpload validates, stages and atomically commits one package upload.
//
// The ordering is deliberately failure-safe:
//  1. the package is parsed and every derived artifact (per-beatmap files,
//     package zip, audio preview, thumbnails) is prepared in memory;
//  2. the artifact batch is published through a journaled file swap that
//     backs up and can restore every replaced file;
//  3. the database transaction updates beatmap/set metadata atomically with
//     row locks and an optimistic revision counter;
//  4. on any database failure the file swap is rolled back, restoring the
//     exact previous object-storage state. Only after the transaction commits
//     are backups discarded and success reported.
func ApplyUpload(request *BeatmapUploadRequest, user *common.User, rawPackage []byte, server *ScoreServer) (*UploadOutcome, error) {
	files, beatmapObjects, err := ProcessUploadPackage(request, server)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errPackageInvalid, err)
	}

	if len(beatmapObjects) == 0 {
		return nil, fmt.Errorf("%w: package contains no .hbxml beatmaps", errPackageInvalid)
	}

	packageSum := sha256.Sum256(rawPackage)
	packageChecksum := hex.EncodeToString(packageSum[:])

	unlock := server.Locks.Lock(submissionLockKey(request.SetId))
	defer unlock()

	set, err := common.FetchBeatmapsetById(request.SetId, server.State)
	if err != nil {
		return nil, err
	}

	if status := ValidateBeatmapset(set, user, server); status != BssSuccess {
		return nil, &submissionCodeError{code: status, message: "beatmapset validation failed"}
	}

	// Idempotent replay of an already-committed identical package (double
	// click, lost response, network retry): report success without touching
	// any state.
	if packageChecksum != "" && set.PackageChecksum == packageChecksum {
		server.Logger.Infof(
			"[Beatmap Submission] Identical package replay for set %d by '%s', skipping re-apply",
			set.Id, user.Name,
		)
		return &UploadOutcome{SetId: set.Id, Replayed: true}, nil
	}

	primaryName := primaryBeatmapFilename(beatmapObjects)
	primary := beatmapObjects[primaryName]

	// Resolve the package entries to database rows before staging so artifact
	// keys are known. The write transaction re-resolves under row locks and
	// verifies the same mapping.
	plannedBeatmaps, err := common.FetchBeatmapsBySetId(set.Id, server.State)
	if err != nil {
		return nil, err
	}

	plannedMapping, err := ResolveBeatmaps(beatmapObjects, plannedBeatmaps)
	if err != nil {
		return nil, err
	}

	changes := make([]common.ArtifactChange, 0, len(beatmapObjects)+4)

	// Per-beatmap .hbxml artifacts, keyed by the authoritative beatmap id.
	for filename := range beatmapObjects {
		beatmapRow := plannedMapping[filename]
		changes = append(changes, common.ArtifactChange{
			Folder: "beatmaps",
			Key:    strconv.Itoa(beatmapRow.Id),
			Data:   files[filename],
		})
	}

	// The package artifact is the exact zip bytes the client uploaded, so a
	// later download is byte-identical to what the author sent.
	changes = append(changes, common.ArtifactChange{
		Folder: "packages",
		Key:    strconv.Itoa(set.Id),
		Data:   rawPackage,
	})

	// Audio preview snippet (ffmpeg). Generated before any state mutation.
	preview, err := buildPreviewArtifact(files, primary.General, server)
	if err != nil {
		return nil, err
	}
	changes = append(changes, common.ArtifactChange{
		Folder: "previews",
		Key:    strconv.Itoa(set.Id),
		Data:   preview,
	})

	// Background thumbnails (pure-Go image scaling).
	largeThumb, smallThumb, hasBackground, err := buildThumbnailArtifacts(files, primary.Events)
	if err != nil {
		return nil, err
	}
	if hasBackground {
		changes = append(changes,
			common.ArtifactChange{
				Folder: "thumbnails",
				Key:    formatThumbnailKey(set.Id, true),
				Data:   largeThumb,
			},
			common.ArtifactChange{
				Folder: "thumbnails",
				Key:    formatThumbnailKey(set.Id, false),
				Data:   smallThumb,
			},
		)
	}

	// Publish the artifact batch with rollback journaling, then commit the
	// database transaction. The journal is provided by the local file store
	// (rename-based backups); any other Storage implementation gets a
	// byte-snapshot journal built on the Storage interface.
	swap := prepareArtifactSwap(server.State.Storage, changes)
	if swap.err != nil {
		return nil, swap.err
	}

	txErr := server.State.Database.Transaction(func(tx *gorm.DB) error {
		return commitUploadTx(tx, set.Id, user.Id, beatmapObjects, files, primary, packageChecksum, plannedMapping)
	})

	if txErr != nil {
		if rollbackErr := swap.journal.Rollback(); rollbackErr != nil {
			server.Logger.Errorf(
				"[Beatmap Submission] Artifact rollback for set %d failed: %s",
				set.Id, rollbackErr,
			)
		}
		return nil, txErr
	}

	swap.journal.Commit()

	server.Logger.Infof(
		"[Beatmap Submission] Beatmapset %d '%s' uploaded by '%s' (%d files, %d artifact changes)",
		set.Id, FormatBeatmapsetName(set), user.Name, len(files), len(changes),
	)

	return &UploadOutcome{SetId: set.Id}, nil
}

// commitUploadTx applies the metadata updates inside the authoritative
// transaction, re-locking and re-validating the set and beatmap rows.
func commitUploadTx(
	tx *gorm.DB,
	setId int,
	userId int,
	beatmapObjects map[string]*hbxml.Beatmap,
	files map[string][]byte,
	primary *hbxml.Beatmap,
	packageChecksum string,
	plannedMapping map[string]*common.Beatmap,
) error {
	var lockedSet common.Beatmapset
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		First(&lockedSet, setId).Error; err != nil {
		return err
	}

	if lockedSet.CreatorId != userId {
		return &submissionCodeError{code: BssInvalidOwner, message: "invalid owner"}
	}

	if lockedSet.Status > common.BeatmapStatusPending {
		return &submissionCodeError{code: BssAlreadyRanked, message: "already ranked"}
	}

	if lockedSet.AvailabilityStatus != common.BeatmapHasDownload {
		return &submissionCodeError{code: BssNotAvailable, message: "not available"}
	}

	var lockedBeatmaps []common.Beatmap
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("set_id = ?", setId).
		Order("id asc").
		Find(&lockedBeatmaps).Error; err != nil {
		return err
	}

	if len(beatmapObjects) != len(lockedBeatmaps) {
		return errors.New("beatmap count mismatch")
	}

	mapping, err := ResolveBeatmaps(beatmapObjects, lockedBeatmaps)
	if err != nil {
		return err
	}

	// Verify the staging plan targeted the same authoritative rows.
	for filename, planned := range plannedMapping {
		if mapped := mapping[filename]; mapped == nil || mapped.Id != planned.Id {
			return fmt.Errorf("beatmap mapping changed for %s", filename)
		}
	}

	now := time.Now().UTC()

	for filename, obj := range beatmapObjects {
		beatmapRow := mapping[filename]
		if err := updateBeatmapMetadataTx(tx, beatmapRow.Id, filename, files[filename], obj, now); err != nil {
			return err
		}
	}

	tags := primary.Meta.Tags
	if tags == nil {
		tags = []string{}
	}

	result := tx.Model(&common.Beatmapset{}).Where("id = ?", setId).Updates(map[string]any{
		"title":            primary.Meta.Title,
		"artist":           primary.Meta.Artist,
		"source":           primary.Meta.Source,
		"tags":             pq.StringArray(tags),
		"last_updated":     now,
		"status":           common.BeatmapStatusPending,
		"package_checksum": packageChecksum,
		"revision":         gorm.Expr("revision + 1"),
	})
	if result.Error != nil {
		return result.Error
	}

	return nil
}

func updateBeatmapMetadataTx(tx *gorm.DB, beatmapId int, filename string, file []byte, beatmapObject *hbxml.Beatmap, now time.Time) error {
	checksumBytes := md5.Sum(file)
	stats := collectBeatmapStats(beatmapObject)

	updates := map[string]any{
		"filename":       filename,
		"status":         common.BeatmapStatusPending,
		"checksum":       hex.EncodeToString(checksumBytes[:]),
		"version":        beatmapObject.Meta.Version,
		"total_length":   stats.totalLength,
		"drain_length":   stats.drainLength,
		"total_circles":  stats.circles,
		"total_sliders":  stats.sliders,
		"total_spinners": stats.spinners,
		"total_holds":    stats.holds,
		"max_combo":      stats.maxCombo,
		"median_bpm":     stats.medianBpm,
		"highest_bpm":    stats.highestBpm,
		"lowest_bpm":     stats.lowestBpm,
		"cs":             beatmapObject.Difficulty.CircleSize,
		"hp":             beatmapObject.Difficulty.HPDrainRate,
		"od":             beatmapObject.Difficulty.OverallDifficulty,
		"ar":             beatmapObject.Difficulty.ApproachRate,
		"last_updated":   now,
	}

	return tx.Model(&common.Beatmap{}).Where("id = ?", beatmapId).Updates(updates).Error
}

// beatmapStats is the set of derived numeric fields persisted for a beatmap.
type beatmapStats struct {
	totalLength int
	drainLength int
	circles     int
	sliders     int
	spinners    int
	holds       int
	maxCombo    int
	medianBpm   float64
	highestBpm  float64
	lowestBpm   float64
}

// collectBeatmapStats computes the hbxml derived metrics defensively. The
// upstream library indexes slices without empty checks (for example
// TotalLength reads HitObjects[len-1] and slider combo math reads
// TimingPoints[0]); a minimal or malformed package must produce zeroed stats
// rather than panicking the HTTP handler.
func collectBeatmapStats(beatmap *hbxml.Beatmap) (stats beatmapStats) {
	defer func() {
		_ = recover()
	}()

	if beatmap == nil {
		return stats
	}

	if len(beatmap.HitObjects) > 0 {
		stats.totalLength = int(beatmap.TotalLength())
		stats.drainLength = int(beatmap.DrainLength())
	}

	stats.circles = beatmap.TotalCircles()
	stats.sliders = beatmap.TotalSliders()
	stats.spinners = beatmap.TotalSpinners()
	stats.holds = beatmap.TotalHolds()
	stats.maxCombo = beatmap.ComputeMaxCombo()
	stats.medianBpm = beatmap.MedianBPM()
	stats.highestBpm = beatmap.HighestBPM()
	stats.lowestBpm = beatmap.LowestBPM()

	return stats
}

// safeDrainLength returns the drain length in seconds without panicking on a
// package that has no hit objects.
func safeDrainLength(beatmap *hbxml.Beatmap) int {
	if beatmap == nil || len(beatmap.HitObjects) == 0 {
		return 0
	}

	defer func() {
		_ = recover()
	}()

	return int(beatmap.DrainLength())
}

func buildPreviewArtifact(files map[string][]byte, general hbxml.General, server *ScoreServer) ([]byte, error) {
	offset := general.PreviewOffset / 1000
	if offset < 0 {
		return nil, errors.New("invalid preview offset")
	}

	audio, ok := files[general.AudioFilename]
	if !ok {
		return nil, errors.New("audio file not found")
	}

	return common.ExtractAudioSnippet(audio, offset, 10, 64, server.State.Storage)
}

func buildThumbnailArtifacts(files map[string][]byte, events hbxml.Events) (large []byte, small []byte, hasBackground bool, err error) {
	if events.Backgrounds == nil || len(events.Backgrounds) == 0 {
		return nil, nil, false, nil
	}

	background := events.Backgrounds[0]
	imageData, ok := files[background.Filename]
	if !ok {
		return nil, nil, false, errors.New("background file not found")
	}

	// NewImageGenerator defaults to 300x300 and ignores the dimension fields
	// of the config, so the target sizes must be assigned after construction
	// (as the original upload path did).
	generator := common.NewImageGenerator(common.ImageGenerator{
		Scaler: "CatmullRom",
	})
	generator.Width = 160
	generator.Height = 120

	image, err := generator.NewImageFromByteArray(imageData)
	if err != nil {
		return nil, nil, false, err
	}

	largeImage, err := generator.CreateThumbnail(image)
	if err != nil {
		return nil, nil, false, err
	}

	generator.Width = 80
	generator.Height = 60

	smallImage, err := generator.CreateThumbnail(image)
	if err != nil {
		return nil, nil, false, err
	}

	return largeImage, smallImage, true, nil
}

// EnsureBeatmapTopic idempotently creates the hidden forum topic and its empty
// first post for a beatmapset and links them. The topic, post and set link
// are committed in one transaction with the set row locked, so concurrent
// gentid retries produce exactly one topic and one initial post.
func EnsureBeatmapTopic(setId int, user *common.User, server *ScoreServer) (*common.Beatmapset, int, error) {
	unlock := server.Locks.Lock(submissionLockKey(setId))
	defer unlock()

	var resultSet *common.Beatmapset
	topicId := 0

	err := server.State.Database.Transaction(func(tx *gorm.DB) error {
		var set common.Beatmapset
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&set, setId).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errSetNotFound
			}
			return err
		}

		if status := ValidateBeatmapset(&set, user, server); status != BssSuccess {
			return fmt.Errorf("%w (bss code %d)", errForbidden, status)
		}

		if set.TopicId != nil {
			var topic common.ForumTopic
			if err := tx.First(&topic, *set.TopicId).Error; err == nil {
				topicId = topic.Id
				resultSet = &set
				return nil
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			// Dangling link: fall through and create a fresh topic.
		}

		var forum common.Forum
		if err := tx.First(&forum, "name = ?", "Pending Beatmaps").Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errForumNotFound
			}
			return err
		}

		topic := common.ForumTopic{
			ForumId:   forum.Id,
			CreatorId: user.Id,
			Hidden:    true,
			Title:     FormatBeatmapsetName(&set),
		}

		if err := tx.Create(&topic).Error; err != nil {
			return err
		}

		post := common.ForumPost{
			TopicId: topic.Id,
			ForumId: forum.Id,
			UserId:  user.Id,
			Content: "",
		}

		if err := tx.Create(&post).Error; err != nil {
			return err
		}

		if err := tx.Model(&common.Beatmapset{}).Where("id = ?", set.Id).
			Updates(map[string]any{"topic_id": topic.Id}).Error; err != nil {
			return err
		}

		set.TopicId = &topic.Id
		topicId = topic.Id
		resultSet = &set
		return nil
	})

	if err != nil {
		return nil, 0, err
	}

	server.Logger.Infof(
		"[Beatmap Submission] Topic %d ensured for beatmapset %d by '%s'",
		topicId, setId, user.Name,
	)

	return resultSet, topicId, nil
}

// SubmitBeatmapPost publishes the forum first post and the beatmapset
// description atomically: the topic is unhidden, the initial post content is
// replaced and the description (the text after the client's separator) is
// updated in the same transaction. Targeted column updates mean a concurrent
// upload's metadata can never be clobbered by a stale full-row save.
func SubmitBeatmapPost(setId int, user *common.User, content string, server *ScoreServer) error {
	description := ""
	if parts := strings.SplitN(content, "----------------", 2); len(parts) == 2 {
		description = strings.TrimSpace(parts[1])
	}

	unlock := server.Locks.Lock(submissionLockKey(setId))
	defer unlock()

	return server.State.Database.Transaction(func(tx *gorm.DB) error {
		var set common.Beatmapset
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&set, setId).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errSetNotFound
			}
			return err
		}

		if status := ValidateBeatmapset(&set, user, server); status != BssSuccess {
			return fmt.Errorf("%w (bss code %d)", errForbidden, status)
		}

		if set.TopicId == nil {
			return errTopicNotFound
		}

		var topic common.ForumTopic
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&topic, *set.TopicId).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errTopicNotFound
			}
			return err
		}

		if topic.Hidden {
			if err := tx.Model(&common.ForumTopic{}).Where("id = ?", topic.Id).
				Updates(map[string]any{
					"hidden":       false,
					"last_post_at": time.Now().UTC(),
				}).Error; err != nil {
				return err
			}
			topic.Hidden = false
		}

		var post common.ForumPost
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("topic_id = ?", topic.Id).
			Order("id asc").
			First(&post).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errTopicNotFound
			}
			return err
		}

		if err := tx.Model(&common.ForumPost{}).Where("id = ?", post.Id).
			Updates(map[string]any{
				"content":   content,
				"edit_time": time.Now().UTC(),
			}).Error; err != nil {
			return err
		}

		if err := tx.Model(&common.Beatmapset{}).Where("id = ?", set.Id).
			Updates(map[string]any{"description": description}).Error; err != nil {
			return err
		}

		return nil
	})
}

type submissionCodeError struct {
	code    int
	message string
}

func (e *submissionCodeError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func primaryBeatmapFilename(beatmapObjects map[string]*hbxml.Beatmap) string {
	names := make([]string, 0, len(beatmapObjects))
	for name := range beatmapObjects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names[0]
}

func formatThumbnailKey(setId int, large bool) string {
	if large {
		return strconv.Itoa(setId) + "_large"
	}
	return strconv.Itoa(setId) + "_small"
}

// artifactJournal is the rollback/commit handle for a published artifact
// batch.
type artifactJournal interface {
	Rollback() error
	Commit()
}

// preparedSwap bundles a journal with a preparation error (the constructor
// returns the handle only when publication succeeded).
type preparedSwap struct {
	journal artifactJournal
	err     error
}

// artifactSwapStorage is implemented by the local file store and provides
// rename-journaled multi-file replacement with rollback.
type artifactSwapStorage interface {
	PrepareArtifactSwap(changes []common.ArtifactChange) (*common.ArtifactSwap, error)
}

// prepareArtifactSwap publishes all changes and returns a journal that can
// restore the previous state. The *common.FileStorage uses its atomic
// rename/backup journal; any other Storage (including fault-injecting test
// wrappers) uses a byte-snapshot journal over the Storage interface.
func prepareArtifactSwap(storage common.Storage, changes []common.ArtifactChange) preparedSwap {
	if swapStorage, ok := storage.(artifactSwapStorage); ok {
		swap, err := swapStorage.PrepareArtifactSwap(changes)
		if err != nil {
			return preparedSwap{err: err}
		}

		return preparedSwap{journal: swap}
	}

	journal, err := newGenericArtifactJournal(storage, changes)
	if err != nil {
		return preparedSwap{err: err}
	}

	return preparedSwap{journal: journal}
}

// genericArtifactJournal snapshots existing object bytes before overwriting
// them through the Storage interface, enabling rollback for arbitrary stores.
type genericArtifactJournal struct {
	storage common.Storage
	entries []genericJournalEntry
	done    bool
}

type genericJournalEntry struct {
	folder  string
	key     string
	existed bool
	old     []byte
}

func newGenericArtifactJournal(storage common.Storage, changes []common.ArtifactChange) (*genericArtifactJournal, error) {
	journal := &genericArtifactJournal{storage: storage}

	for _, change := range changes {
		entry := genericJournalEntry{folder: change.Folder, key: change.Key}

		if old, err := storage.Read(change.Key, change.Folder); err == nil {
			entry.existed = true
			entry.old = old
		}

		if err := storage.Save(change.Key, change.Folder, change.Data); err != nil {
			_ = journal.Rollback()
			return nil, err
		}

		journal.entries = append(journal.entries, entry)
	}

	return journal, nil
}

func (journal *genericArtifactJournal) Rollback() error {
	if journal == nil || journal.done {
		return nil
	}

	journal.done = true

	var firstErr error

	for i := len(journal.entries) - 1; i >= 0; i-- {
		entry := journal.entries[i]

		if entry.existed {
			if err := journal.storage.Save(entry.key, entry.folder, entry.old); err != nil {
				firstErr = err
			}
		} else if err := journal.storage.Remove(entry.key, entry.folder); err != nil {
			firstErr = err
		}
	}

	return firstErr
}

func (journal *genericArtifactJournal) Commit() {
	if journal == nil {
		return
	}

	journal.done = true
	// Snapshots live only in memory; nothing to discard.
	journal.entries = nil
}
