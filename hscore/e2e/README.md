# Beatmap submission convergence — integration tests

The tests in this package exercise the four submission HTTP endpoints
(`/web/bss-genid.php`, `/web/bss-upload.php`, `/web/bss-gentid.php`,
`/web/bss-post.php`) through the real router over TCP (`httptest`), against a
real PostgreSQL database (schema is created/migrated by
`common.NewState`) and the real filesystem object store under a temporary data
directory.

They are **opt-in** so a plain `go test ./...` stays database-free:

```sh
# 1. Start PostgreSQL (any recent version; the suite creates its own
#    `hexagon_submission_e2e` database on the configured server).
# 2. Run the suite:
HEXAGON_E2E=1 \
HEXAGON_E2E_DB_HOST=127.0.0.1 \
HEXAGON_E2E_DB_PORT=5432 \
HEXAGON_E2E_DB_USER=postgres \
HEXAGON_E2E_DB_PASSWORD=postgres \
go test ./hscore/e2e/ -run TestBeatmapSubmission -count=1 -v

# Repeatability probe used by the task verification:
go test ./hscore/... -run TestBeatmapSubmission -count=5
```

`ffmpeg` must be available on `PATH` (or at
`~/.local/bin/ffmpeg[.exe]` / `HEXAGON_FFMPEG`) for the audio-preview step of
the upload tests; packages without an audio entry are rejected by design,
matching the production flow.

Coverage:

- `TestBeatmapSubmissionGenIdConcurrentIdempotent` — 20 concurrent identical
  genid applications converge on one set/one beatmap and identical responses;
  P95 budget check (300 ms).
- `TestBeatmapSubmissionHappyPath` — genid → 5MB-class package upload →
  topic → post, with database rows, package/beatmap/preview/thumbnail
  artifacts and the `hxs-bup` download all verified.
- `TestBeatmapSubmissionFailureRollbackAndRecovery` — injected storage fault
  mid-swap rolls the database and every artifact back to the pre-upload state;
  clearing the fault and resubmitting the same package succeeds. Also covers a
  failed v2 upload restoring the committed v1 artifacts.
- `TestBeatmapSubmissionConcurrentUploadAndPost` — concurrent upload edit and
  forum post against one set; both field groups survive (no lost update).
- `TestBeatmapSubmissionTopicIdempotent` — 10 concurrent gentid calls create
  exactly one topic and one initial post.
- `TestBeatmapSubmissionUploadReplay` — 10 concurrent identical uploads are
  acknowledged as replays without bumping the revision.
- `TestBeatmapSubmissionPerformanceBudgets` / `BenchmarkBeatmapUpload5MB` —
  20-way genid P95 ≤ 300 ms and ~5 MB upload P95 ≤ 2 s.
