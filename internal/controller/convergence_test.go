package controller_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/lenaxia/k8s-mechanic/api/v1alpha1"
	"github.com/lenaxia/k8s-mechanic/internal/config"
	"github.com/lenaxia/k8s-mechanic/internal/controller"
	"github.com/lenaxia/k8s-mechanic/internal/correlator"
	"github.com/lenaxia/k8s-mechanic/internal/domain"
)

// fakeClock is a manually-advanced Clock used to make every window/grace
// decision deterministic and instant — no real sleeps are needed.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{now: start} }
func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}
func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

// newClockReconciler wires a reconciler with the fake clock.
func newClockReconciler(t *testing.T, c client.Client, jb *fakeJobBuilder, cfg config.Config, corr *correlator.Correlator, clk *fakeClock) *controller.RemediationJobReconciler {
	t.Helper()
	return &controller.RemediationJobReconciler{
		Client:     c,
		Scheme:     newTestScheme(t),
		Log:        zap.NewNop(),
		JobBuilder: jb,
		Cfg:        cfg,
		Correlator: corr,
		Clock:      clk,
	}
}

// failedOwnedJob builds a terminal-failed batch/v1 Job owned by rjob.
func failedOwnedJob(rjob *v1alpha1.RemediationJob, name, uid string) *batchv1.Job {
	backoff := int32(1)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: rjob.Namespace,
			UID:       types.UID(uid),
			Labels:    map[string]string{"remediation.mechanic.io/remediation-job": rjob.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "remediation.mechanic.io/v1alpha1",
				Kind:       "RemediationJob",
				Name:       rjob.Name,
				UID:        rjob.UID,
				Controller: ptr(true),
			}},
		},
		Spec:   batchv1.JobSpec{BackoffLimit: &backoff},
		Status: batchv1.JobStatus{Failed: backoff + 1},
	}
}

// getRJob re-reads a RemediationJob by name.
func getRJob(t *testing.T, c client.Client, name string) v1alpha1.RemediationJob {
	t.Helper()
	var got v1alpha1.RemediationJob
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, &got); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return got
}

// TestConvergence_ExactlyOnceRetry_CountedOncePerJob drives the same failed
// owned Job through many reconciles (simulating retried patches, restart
// requeues and duplicate events). The failure must be counted exactly once.
func TestConvergence_ExactlyOnceRetry_CountedOncePerJob(t *testing.T) {
	const fp = "1111222233334444555566667777888811112222333344445555666677778888"
	rjob := newRJob("exactly-once", fp)
	rjob.Status.Phase = v1alpha1.PhasePending
	rjob.Spec.MaxRetries = 3

	job := failedOwnedJob(rjob, "mechanic-agent-"+fp[:12], "job-uid-1")
	c := newFakeClient(t, rjob, job)
	jb := &fakeJobBuilder{}
	r := newReconciler(t, c, jb, defaultCfg())

	for i := 0; i < 10; i++ {
		if _, err := r.Reconcile(context.Background(), rjobReqFor("exactly-once")); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	got := getRJob(t, c, "exactly-once")
	if got.Status.RetryCount != 1 {
		t.Fatalf("RetryCount = %d after 10 reconciles of one failed Job, want 1", got.Status.RetryCount)
	}
	if got.Status.LastFailedJobUID != "job-uid-1" {
		t.Fatalf("LastFailedJobUID = %q, want job-uid-1", got.Status.LastFailedJobUID)
	}
	if got.Status.Phase != v1alpha1.PhaseFailed {
		t.Fatalf("Phase = %q, want Failed (below cap of 3)", got.Status.Phase)
	}
}

// TestConvergence_RetryCapReachedOnlyAfterDistinctFailures verifies that only
// distinct failed Jobs advance the counter and the permanent-failure
// transition happens at the cap — not on the first failure.
func TestConvergence_RetryCapReachedOnlyAfterDistinctFailures(t *testing.T) {
	const fp = "aaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccdddd"
	rjob := newRJob("cap-retry", fp)
	rjob.Status.Phase = v1alpha1.PhasePending
	rjob.Spec.MaxRetries = 3
	c := newFakeClient(t, rjob)
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(rjob)}
	r := newReconciler(t, c, jb, defaultCfg())

	jobName := "mechanic-agent-" + fp[:12]
	for attempt := 1; attempt <= 3; attempt++ {
		failed := failedOwnedJob(rjob, jobName, fmt.Sprintf("job-uid-%d", attempt))
		if err := c.Create(context.Background(), failed); err != nil {
			t.Fatalf("create failed job attempt %d: %v", attempt, err)
		}
		if _, err := r.Reconcile(context.Background(), rjobReqFor("cap-retry")); err != nil {
			t.Fatalf("reconcile attempt %d: %v", attempt, err)
		}
		got := getRJob(t, c, "cap-retry")
		if got.Status.RetryCount != int32(attempt) {
			t.Fatalf("after attempt %d: RetryCount = %d, want %d", attempt, got.Status.RetryCount, attempt)
		}
		if attempt < 3 && got.Status.Phase != v1alpha1.PhaseFailed {
			t.Fatalf("after attempt %d: Phase = %q, want Failed", attempt, got.Status.Phase)
		}
		if err := c.Delete(context.Background(), failed); err != nil {
			t.Fatalf("delete failed job: %v", err)
		}
		if attempt < 3 {
			base := got.DeepCopyObject().(*v1alpha1.RemediationJob)
			got.Status.Phase = v1alpha1.PhasePending
			if err := c.Status().Patch(context.Background(), &got, client.MergeFrom(base)); err != nil {
				t.Fatalf("reset to pending: %v", err)
			}
		}
	}
	got := getRJob(t, c, "cap-retry")
	if got.Status.Phase != v1alpha1.PhasePermanentlyFailed {
		t.Fatalf("Phase = %q after 3 distinct failures, want PermanentlyFailed", got.Status.Phase)
	}
}

// TestConvergence_PhantomJob_NotAdoptedNotCounted verifies that a
// label-matching Job owned by a different (deleted) RemediationJob
// incarnation is deleted and never inflates RetryCount.
func TestConvergence_PhantomJob_NotAdoptedNotCounted(t *testing.T) {
	const fp = "ddddccccbbbbaaaaddddccccbbbbaaaaddddccccbbbbaaaaddddccccbbbbaaaa"
	rjob := newRJob("phantom-rjob", fp)
	rjob.Status.Phase = v1alpha1.PhasePending
	rjob.Spec.MaxRetries = 3

	phantom := failedOwnedJob(rjob, "mechanic-agent-"+fp[:12], "phantom-job-uid")
	phantom.OwnerReferences[0].UID = "some-deleted-rjob-uid"
	c := newFakeClient(t, rjob, phantom)
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(rjob)}
	r := newReconciler(t, c, jb, defaultCfg())

	if _, err := r.Reconcile(context.Background(), rjobReqFor("phantom-rjob")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := getRJob(t, c, "phantom-rjob")
	if got.Status.RetryCount != 0 {
		t.Fatalf("RetryCount = %d, want 0 (phantom failure must not count)", got.Status.RetryCount)
	}
	if got.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("Phase = %q, want Pending (phantom must not be adopted)", got.Status.Phase)
	}
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace(testNamespace)); err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("expected phantom Job to be deleted, found %d jobs", len(jobs.Items))
	}
}

// TestConvergence_SuppressedPeer_NeverDispatchesWhilePrimaryAlive verifies the
// core suppression invariant: no Job is ever built for a suppressed peer while
// its primary exists, regardless of how many times it reconciles.
func TestConvergence_SuppressedPeer_NeverDispatchesWhilePrimaryAlive(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	const fpPeer = "eeeeffff00001111eeeeffff00001111eeeeffff00001111eeeeffff00001111"
	peer := newRJobCreatedAt("suppressed-peer", fpPeer, clk.Now().Add(-60*time.Second))
	peer.UID = "uid-peer"
	peer.Status.Phase = v1alpha1.PhaseSuppressed
	peer.Status.CorrelationGroupID = "grp-1"
	peer.Annotations = map[string]string{
		domain.CorrelationPrimaryUIDAnnotation:   "uid-primary",
		domain.CorrelationSuppressedAtAnnotation: clk.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
	}
	primary := newRJobCreatedAt("primary-alive", "0000111122223333000011112222333300001111222233330000111122223333", clk.Now().Add(-70*time.Second))
	primary.UID = "uid-primary"
	primary.Status.Phase = v1alpha1.PhaseRunning

	c := newFakeClient(t, peer, primary)
	jb := &fakeJobBuilder{}
	cfg := correlationWindowCfg()
	r := newClockReconciler(t, c, jb, cfg, nil, clk)

	for i := 0; i < 12; i++ {
		clk.Advance(10 * time.Second)
		result, err := r.Reconcile(context.Background(), rjobReqFor("suppressed-peer"))
		if err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if result.RequeueAfter != 10*time.Second {
			t.Fatalf("reconcile %d: RequeueAfter = %v, want 10s poll", i, result.RequeueAfter)
		}
	}
	if len(jb.calls) != 0 {
		t.Fatalf("suppressed peer built %d Jobs while primary alive, want 0", len(jb.calls))
	}
	got := getRJob(t, c, "suppressed-peer")
	if got.Status.Phase != v1alpha1.PhaseSuppressed {
		t.Fatalf("Phase = %q, want Suppressed", got.Status.Phase)
	}
}

// TestConvergence_SuppressedPeer_RecoversBoundedAfterPrimaryGone verifies the
// peer does not wait forever: once the primary is gone and the grace period
// elapses, it revives to Pending and subsequently dispatches independently.
func TestConvergence_SuppressedPeer_RecoversBoundedAfterPrimaryGone(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)
	suppressedAt := start.Add(-30 * time.Second)

	const fpPeer = "aaaa0000bbbb1111aaaa0000bbbb1111aaaa0000bbbb1111aaaa0000bbbb1111"
	peer := newRJobCreatedAt("orphan-peer", fpPeer, start.Add(-90*time.Second))
	peer.UID = "uid-orphan-peer"
	peer.Status.Phase = v1alpha1.PhaseSuppressed
	peer.Status.CorrelationGroupID = "grp-gone"
	peer.Annotations = map[string]string{
		domain.CorrelationPrimaryUIDAnnotation:   "uid-vanished-primary",
		domain.CorrelationSuppressedAtAnnotation: suppressedAt.UTC().Format(time.RFC3339),
	}
	c := newFakeClient(t, peer)
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(peer)}
	cfg := correlationWindowCfg()
	cfg.MaxConcurrentJobs = 10
	r := newClockReconciler(t, c, jb, cfg, nil, clk)

	// Recovery deadline is suppressedAt + suppressedPrimaryGrace(45s) = start+15s.
	clk.Advance(15 * time.Second)
	result, err := r.Reconcile(context.Background(), rjobReqFor("orphan-peer"))
	if err != nil {
		t.Fatalf("recovery reconcile: %v", err)
	}
	if !result.Requeue {
		t.Fatalf("expected Requeue after revival, got %+v", result)
	}
	got := getRJob(t, c, "orphan-peer")
	if got.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("Phase = %q, want Pending after bounded recovery", got.Status.Phase)
	}

	clk.Advance(time.Second)
	if _, err := r.Reconcile(context.Background(), rjobReqFor("orphan-peer")); err != nil {
		t.Fatalf("post-recovery reconcile: %v", err)
	}
	got = getRJob(t, c, "orphan-peer")
	if got.Status.Phase != v1alpha1.PhaseDispatched {
		t.Fatalf("Phase = %q, want Dispatched (independent dispatch after revival)", got.Status.Phase)
	}
	if len(jb.calls) != 1 {
		t.Fatalf("expected exactly 1 Build() call after revival, got %d", len(jb.calls))
	}
}

// TestConvergence_PendingNonPrimary_BoundedWaitWhenPrimaryVanishes verifies a
// Pending non-primary whose primary never exists falls through to solo
// dispatch after pendingPrimaryGrace rather than requeueing forever.
func TestConvergence_PendingNonPrimary_BoundedWaitWhenPrimaryVanishes(t *testing.T) {
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	secondary := newRJobCreatedAt("wait-secondary", "cccc2222dddd3333cccc2222dddd3333cccc2222dddd3333cccc2222dddd3333", start)
	secondary.UID = "uid-secondary"
	secondary.Status.Phase = v1alpha1.PhasePending
	secondary.Spec.Finding = v1alpha1.FindingSpec{Kind: "Pod", Name: "pod-s", Namespace: testNamespace}

	c := newFakeClient(t, secondary)
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(secondary)}
	matchResult := domain.CorrelationResult{
		Matched:    true,
		GroupID:    "grp-vanish",
		PrimaryUID: "uid-primary-never-exists",
		Reason:     "test-match",
	}
	corr := &correlator.Correlator{Rules: []domain.CorrelationRule{fakeCorrelatorRule{name: "rule", result: matchResult}}}
	cfg := correlationWindowCfg()
	cfg.MaxConcurrentJobs = 10
	r := newClockReconciler(t, c, jb, cfg, corr, clk)

	clk.Advance(31 * time.Second) // window elapsed, age 31s
	result, err := r.Reconcile(context.Background(), rjobReqFor("wait-secondary"))
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if result.RequeueAfter != 10*time.Second {
		t.Fatalf("RequeueAfter = %v, want 10s poll while inside grace", result.RequeueAfter)
	}
	if getRJob(t, c, "wait-secondary").Status.Phase != v1alpha1.PhasePending {
		t.Fatal("secondary must remain Pending inside grace window")
	}

	clk.Advance(10 * time.Second) // age 41s > 30s grace
	if _, err := r.Reconcile(context.Background(), rjobReqFor("wait-secondary")); err != nil {
		t.Fatalf("fallback reconcile: %v", err)
	}
	got := getRJob(t, c, "wait-secondary")
	if got.Status.Phase != v1alpha1.PhaseDispatched {
		t.Fatalf("Phase = %q, want Dispatched after bounded wait", got.Status.Phase)
	}
}

// TestConvergence_NoSuppressedAndDispatchedState is the direct invariant test:
// an object suppressed before the dispatch fence must never get an owned Job.
func TestConvergence_NoSuppressedAndDispatchedState(t *testing.T) {
	start := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	primary := newRJobCreatedAt("fenced-primary", "eeee5555ffff6666eeee5555ffff6666eeee5555ffff6666eeee5555ffff6666", start.Add(-60*time.Second))
	primary.UID = "uid-fenced-primary"
	primary.Status.Phase = v1alpha1.PhasePending
	primary.Spec.Finding = v1alpha1.FindingSpec{Kind: "Pod", Name: "pod-f", Namespace: testNamespace}
	c := newFakeClient(t, primary)
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(primary)}
	cfg := correlationWindowCfg()
	cfg.MaxConcurrentJobs = 10
	r := newClockReconciler(t, c, jb, cfg, nil, clk)

	base := primary.DeepCopyObject().(*v1alpha1.RemediationJob)
	primary.Status.Phase = v1alpha1.PhaseSuppressed
	if err := c.Status().Patch(context.Background(), primary, client.MergeFrom(base)); err != nil {
		t.Fatalf("pre-suppress: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), rjobReqFor("fenced-primary")); err != nil {
		t.Fatalf("fenced reconcile: %v", err)
	}
	if len(jb.calls) != 0 {
		t.Fatalf("Build() called %d times on a Suppressed rjob, want 0", len(jb.calls))
	}
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace(testNamespace)); err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("Suppressed rjob has %d owned Jobs — invariant violated", len(jobs.Items))
	}
}

// buildScenarioWorld creates 200 rjobs: groups of up to 4 share a parent
// prefix so SameNamespaceParentRule deterministically forms correlation groups.
// Creation timestamps and UIDs are fixed, so every run starts identically.
func buildScenarioWorld(t *testing.T, clk *fakeClock) (client.Client, *countingBuilder, config.Config, []string) {
	t.Helper()
	const total = 200
	objs := make([]client.Object, 0, total)
	names := make([]string, 0, total)

	for i := 0; i < total; i++ {
		name := fmt.Sprintf("rjob-%03d", i)
		fp := fmt.Sprintf("%064d", i)
		rj := newRJobCreatedAt(name, fp, clk.Now().Add(-time.Duration(total-i)*time.Second))
		rj.UID = types.UID(fmt.Sprintf("uid-%03d", i))
		rj.Status.Phase = v1alpha1.PhasePending
		rj.Spec.Finding = v1alpha1.FindingSpec{
			Kind:         "Pod",
			Name:         fmt.Sprintf("pod-%03d", i),
			Namespace:    testNamespace,
			ParentObject: fmt.Sprintf("app-%d", i/4),
		}
		rj.Spec.MaxRetries = 3
		objs = append(objs, rj)
		names = append(names, name)
	}
	c := newFakeClient(t, objs...)
	jb := newCountingBuilder()
	cfg := correlationWindowCfg()
	cfg.MaxConcurrentJobs = 0 // unlimited: isolate lifecycle correctness from the gate
	return c, jb, cfg, names
}

// countingBuilder records Build calls and returns valid jobs per rjob.
type countingBuilder struct {
	mu    sync.Mutex
	built []string
}

func newCountingBuilder() *countingBuilder { return &countingBuilder{} }
func (b *countingBuilder) Build(rjob *v1alpha1.RemediationJob, _ []v1alpha1.FindingSpec) (*batchv1.Job, error) {
	b.mu.Lock()
	b.built = append(b.built, rjob.Name)
	b.mu.Unlock()
	return defaultFakeJob(rjob), nil
}
func (b *countingBuilder) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.built)
}

// snapshot captures the full lifecycle outcome in a stable, comparable string.
func snapshot(t *testing.T, c client.Client, jb *countingBuilder) string {
	t.Helper()
	var list v1alpha1.RemediationJobList
	if err := c.List(context.Background(), &list, client.InNamespace(testNamespace)); err != nil {
		t.Fatalf("list: %v", err)
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	var sb strings.Builder
	for i := range list.Items {
		it := &list.Items[i]
		fmt.Fprintf(&sb, "%s|phase=%s|retries=%d|group=%s|role=%s\n",
			it.Name, it.Status.Phase, it.Status.RetryCount,
			it.Status.CorrelationGroupID, it.Labels[domain.CorrelationGroupRoleLabel])
	}
	fmt.Fprintf(&sb, "dispatches=%d\n", jb.count())
	return sb.String()
}

// installDeterministicIDs makes correlation group IDs reproducible across runs.
func installDeterministicIDs() func() {
	ctx := domain.WithCorrelationIDGenerator(context.Background(), domain.NewSequentialIDGenerator("grp-"))
	domain.UseCorrelationIDContext(ctx)
	return func() { domain.UseCorrelationIDContext(nil) }
}

// reconcileAll reconciles every named rjob once in name order.
func reconcileAll(t *testing.T, r *controller.RemediationJobReconciler, names []string) {
	t.Helper()
	for _, n := range names {
		if _, err := r.Reconcile(context.Background(), rjobReqFor(n)); err != nil {
			t.Fatalf("reconcile %s: %v", n, err)
		}
	}
}

// TestConvergence_Scenario_200RJ_DeterministicAcrossRuns runs the full
// 200-RJob scenario 5 times and asserts byte-identical lifecycle outcomes.
func TestConvergence_Scenario_200RJ_DeterministicAcrossRuns(t *testing.T) {
	restore := installDeterministicIDs()
	defer restore()

	var snapshots []string
	for run := 0; run < 5; run++ {
		clk := newFakeClock(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))
		c, jb, cfg, names := buildScenarioWorld(t, clk)
		corr := &correlator.Correlator{Rules: []domain.CorrelationRule{correlator.SameNamespaceParentRule{}}}
		r := newClockReconciler(t, c, jb, cfg, corr, clk)

		reconcileAll(t, r, names)

		var list v1alpha1.RemediationJobList
		if err := c.List(context.Background(), &list, client.InNamespace(testNamespace)); err != nil {
			t.Fatalf("list: %v", err)
		}
		var jobList batchv1.JobList
		if err := c.List(context.Background(), &jobList, client.InNamespace(testNamespace)); err != nil {
			t.Fatalf("list jobs: %v", err)
		}
		jobsByRJ := map[string]int{}
		for i := range jobList.Items {
			jobsByRJ[jobList.Items[i].Labels["remediation.mechanic.io/remediation-job"]]++
		}
		for i := range list.Items {
			it := &list.Items[i]
			if it.Status.Phase == v1alpha1.PhaseSuppressed && jobsByRJ[it.Name] > 0 {
				t.Fatalf("run %d: %s is Suppressed but owns %d Job(s)", run, it.Name, jobsByRJ[it.Name])
			}
			if it.Status.Phase == v1alpha1.PhaseSuppressed && it.Status.RetryCount != 0 {
				t.Fatalf("run %d: suppressed %s has RetryCount %d, want 0", run, it.Name, it.Status.RetryCount)
			}
		}
		snapshots = append(snapshots, snapshot(t, c, jb))
	}
	for i := 1; i < len(snapshots); i++ {
		if snapshots[i] != snapshots[0] {
			t.Fatalf("run %d snapshot differs from run 0\n--- run0 ---\n%s\n--- run%d ---\n%s", i, snapshots[0], i, snapshots[i])
		}
	}
}

// TestConvergence_Scenario_200RJ_ReconcileLatency measures single-reconcile
// cost over the 200-RJob world against the P95/P99 acceptance budget. A fresh
// 200-object world is built per sample so every measurement is a genuine
// Pending reconcile (window hold, O(N) peer list, rule evaluation), not a
// terminal-phase no-op. The in-memory fake client measures controller logic
// cost and guards against accidental O(N^2) hot-path regressions.
func TestConvergence_Scenario_200RJ_ReconcileLatency(t *testing.T) {
	restore := installDeterministicIDs()
	defer restore()

	const samples = 200
	durations := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		clk := newFakeClock(time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second))
		c, jb, cfg, names := buildScenarioWorld(t, clk)
		corr := &correlator.Correlator{Rules: []domain.CorrelationRule{correlator.SameNamespaceParentRule{}}}
		r := newClockReconciler(t, c, jb, cfg, corr, clk)

		start := time.Now()
		_, err := r.Reconcile(context.Background(), rjobReqFor(names[100]))
		durations = append(durations, time.Since(start))
		if err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[int(float64(samples)*0.95)]
	p99 := durations[int(float64(samples)*0.99)]
	t.Logf("200-RJob single reconcile: P95=%v P99=%v (max=%v)", p95, p99, durations[samples-1])
	if p95 > 200*time.Millisecond {
		t.Fatalf("P95 = %v, budget 200ms", p95)
	}
	if p99 > 500*time.Millisecond {
		t.Fatalf("P99 = %v, budget 500ms", p99)
	}
}

// TestConvergence_SuppressedPeer_RecoverySurvivesRestart proves the bounded
// recovery protocol relies only on persisted state (annotations + phase), not
// in-memory timers: a brand-new reconciler instance ("controller restart")
// still revives the peer within the grace budget after its primary vanishes.
func TestConvergence_SuppressedPeer_RecoverySurvivesRestart(t *testing.T) {
	start := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)
	suppressedAt := start.Add(-50 * time.Second) // already past the 45s grace

	const fpPeer = "bbbb1111aaaa2222bbbb1111aaaa2222bbbb1111aaaa2222bbbb1111aaaa2222"
	peer := newRJobCreatedAt("restart-peer", fpPeer, start.Add(-120*time.Second))
	peer.UID = "uid-restart-peer"
	peer.Status.Phase = v1alpha1.PhaseSuppressed
	peer.Status.CorrelationGroupID = "grp-restart"
	peer.Annotations = map[string]string{
		domain.CorrelationPrimaryUIDAnnotation:   "uid-gone-after-restart",
		domain.CorrelationSuppressedAtAnnotation: suppressedAt.UTC().Format(time.RFC3339),
	}
	c := newFakeClient(t, peer) // primary absent
	jb := &fakeJobBuilder{returnJob: defaultFakeJob(peer)}
	cfg := correlationWindowCfg()
	cfg.MaxConcurrentJobs = 10

	// "Restart": construct a fresh reconciler over the same persisted store.
	r := newClockReconciler(t, c, jb, cfg, nil, clk)

	if _, err := r.Reconcile(context.Background(), rjobReqFor("restart-peer")); err != nil {
		t.Fatalf("post-restart reconcile: %v", err)
	}
	got := getRJob(t, c, "restart-peer")
	if got.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("Phase = %q, want Pending (recovery must survive restart)", got.Status.Phase)
	}
	if _, err := r.Reconcile(context.Background(), rjobReqFor("restart-peer")); err != nil {
		t.Fatalf("dispatch reconcile: %v", err)
	}
	got = getRJob(t, c, "restart-peer")
	if got.Status.Phase != v1alpha1.PhaseDispatched {
		t.Fatalf("Phase = %q, want Dispatched after restart recovery", got.Status.Phase)
	}
}

// TestConvergence_ConcurrentReconciles_SingleFailureCountsOnce hammers one
// failing rjob from multiple goroutines to prove the persisted exactly-once
// guard converges under concurrency (run with -race).
func TestConvergence_ConcurrentReconciles_SingleFailureCountsOnce(t *testing.T) {
	const fp = "beefcafe00001111beefcafe00001111beefcafe00001111beefcafe00001111"
	rjob := newRJob("concurrent-once", fp)
	rjob.Status.Phase = v1alpha1.PhasePending
	rjob.Spec.MaxRetries = 3
	job := failedOwnedJob(rjob, "mechanic-agent-"+fp[:12], "concurrent-job-uid")
	c := newFakeClient(t, rjob, job)
	jb := &fakeJobBuilder{}
	r := newReconciler(t, c, jb, defaultCfg())

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 5; k++ {
				_, _ = r.Reconcile(context.Background(), rjobReqFor("concurrent-once"))
			}
		}()
	}
	wg.Wait()

	got := getRJob(t, c, "concurrent-once")
	if got.Status.RetryCount != 1 {
		t.Fatalf("RetryCount = %d after concurrent reconciles of one failure, want 1", got.Status.RetryCount)
	}
	if got.Status.LastFailedJobUID != "concurrent-job-uid" {
		t.Fatalf("LastFailedJobUID = %q, want concurrent-job-uid", got.Status.LastFailedJobUID)
	}
}
