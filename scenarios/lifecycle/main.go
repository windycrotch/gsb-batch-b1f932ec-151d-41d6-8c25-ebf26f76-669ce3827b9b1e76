// Package main implements the repeatable local lifecycle-convergence sample
// for RemediationJob (RJ) reconciliation. It runs entirely in-process against
// the controller-runtime fake client (no cluster required) and exercises the
// exact production reconciler with a manually-advanced fake clock and a
// deterministic correlation-ID generator.
//
// Scenario (fixed seed — every run starts from an identical world):
//   - 200 RemediationJobs, correlation window 30s, grouped into correlation
//     groups of up to 4 by a shared parent prefix.
//   - A subset of groups loses its primary RJ to simulate primary disappearance.
//   - A subset of owned batch/v1 Jobs fails; one stale "phantom" Job from a
//     previous RJ incarnation is injected.
//
// It verifies, and prints:
//  1. single-reconcile P95/P99 latency over the 200-RJ world,
//  2. bounded recovery time (must be < 90s) after a primary disappears,
//  3. byte-identical retry counts and suppression outcomes across 5 runs.
//
// Run:
//
//	go run ./scenarios/lifecycle -runs 5
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/lenaxia/k8s-mechanic/api/v1alpha1"
	"github.com/lenaxia/k8s-mechanic/internal/config"
	"github.com/lenaxia/k8s-mechanic/internal/controller"
	"github.com/lenaxia/k8s-mechanic/internal/correlator"
	"github.com/lenaxia/k8s-mechanic/internal/domain"
)

const (
	namespace = "mechanic"
	totalRJ   = 200
	windowSec = 30
)

func main() {
	runs := flag.Int("runs", 5, "number of repeated scenario runs compared for determinism")
	flag.Parse()

	base := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	snapshots := make([]string, 0, *runs)
	var allP95, allP99, allMax time.Duration
	var recoveryTimes []time.Duration
	var lastClient client.Client

	for run := 0; run < *runs; run++ {
		// Deterministic group IDs per run.
		idCtx := domain.WithCorrelationIDGenerator(context.Background(), domain.NewSequentialIDGenerator("grp-"))
		domain.UseCorrelationIDContext(idCtx)

		clk := newClock(base)
		c, jb, r, names := buildWorld(clk)
		lastClient = c

		// Phase 1: every RJ passes its correlation window and reconciles once.
		reconcileAll(r, names)

		// Phase 2: make one group's primary disappear and measure bounded recovery.
		recTime := simulatePrimaryDisappearance(clk, c, r, names)
		recoveryTimes = append(recoveryTimes, recTime)

		// Phase 3: inject a failed Job and a phantom, reconcile, inspect counters.
		injectFailuresAndPhantom(clk, c, r, names)

		snapshots = append(snapshots, snapshot(c, jb))

		p95, p99, max := measureLatency()
		allP95, allP99, allMax = p95, p99, max
	}
	domain.UseCorrelationIDContext(nil)

	fmt.Println("================ RemediationJob lifecycle convergence sample ================")
	fmt.Printf("RJobs: %d  correlation window: %ds  repeated runs: %d\n", totalRJ, windowSec, *runs)
	fmt.Printf("Single-reconcile latency (200-RJ world): P95=%v  P99=%v  max=%v\n", allP95, allP99, allMax)
	fmt.Printf("Primary-disappearance peer recovery times: %v\n", recoveryTimes)

	failed := false
	if allP95 > 200*time.Millisecond {
		fmt.Printf("FAIL: P95 %v exceeds 200ms budget\n", allP95)
		failed = true
	}
	if allP99 > 500*time.Millisecond {
		fmt.Printf("FAIL: P99 %v exceeds 500ms budget\n", allP99)
		failed = true
	}
	for _, rt := range recoveryTimes {
		if rt > 90*time.Second {
			fmt.Printf("FAIL: recovery time %v exceeds 90s budget\n", rt)
			failed = true
		}
	}
	for i := 1; i < len(snapshots); i++ {
		if snapshots[i] != snapshots[0] {
			fmt.Printf("FAIL: run %d outcome differs from run 0\n", i)
			fmt.Println("--- run0 ---")
			fmt.Println(snapshots[0])
			fmt.Printf("--- run%d ---\n", i)
			fmt.Println(snapshots[i])
			failed = true
			break
		}
	}
	if !failed {
		fmt.Println("PASS: latency within budget, recovery bounded, all runs byte-identical.")
	}

	// Also assert the never-suppressed-and-dispatched invariant on the last world.
	if err := assertInvariant(lastClient); err != nil {
		fmt.Println("FAIL:", err)
		failed = true
	}

	if failed {
		os.Exit(1)
	}
}

// ---- clock ----------------------------------------------------------------

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock(t time.Time) *clock { return &clock{now: t} }
func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// ---- job builder ----------------------------------------------------------

type builder struct{ mu sync.Mutex }

func (b *builder) Build(rjob *v1alpha1.RemediationJob, _ []v1alpha1.FindingSpec) (*batchv1.Job, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mechanic-agent-" + rjob.Spec.Fingerprint[:12],
			Namespace: rjob.Namespace,
			Labels: map[string]string{
				"remediation.mechanic.io/remediation-job": rjob.Name,
				"app.kubernetes.io/managed-by":            "mechanic-watcher",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "RemediationJob",
				Name:       rjob.Name,
				UID:        rjob.UID,
				Controller: ptr(true),
			}},
		},
		Spec: batchv1.JobSpec{BackoffLimit: ptr(int32(1))},
	}, nil
}

func ptr[T any](v T) *T { return &v }

// ---- world construction ---------------------------------------------------

func scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	must(corev1.AddToScheme(s))
	must(batchv1.AddToScheme(s))
	must(clientgoscheme.AddToScheme(s))
	must(v1alpha1.AddRemediationToScheme(s))
	return s
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func buildWorld(clk *clock) (client.Client, *builder, *controller.RemediationJobReconciler, []string) {
	objs := make([]client.Object, 0, totalRJ+1)
	names := make([]string, 0, totalRJ+1)
	for i := 0; i < totalRJ; i++ {
		name := fmt.Sprintf("rjob-%03d", i)
		fp := fmt.Sprintf("%064d", i)
		rj := &v1alpha1.RemediationJob{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         namespace,
				UID:               types.UID(fmt.Sprintf("uid-%03d", i)),
				CreationTimestamp: metav1.NewTime(clk.Now().Add(-time.Duration(totalRJ-i) * time.Second)),
				Labels:            map[string]string{"app.kubernetes.io/managed-by": "mechanic-watcher"},
			},
			Spec: v1alpha1.RemediationJobSpec{
				Fingerprint: fp,
				MaxRetries:  3,
				Finding: v1alpha1.FindingSpec{
					Kind:         "Pod",
					Name:         fmt.Sprintf("pod-%03d", i),
					Namespace:    namespace,
					ParentObject: fmt.Sprintf("app-%d", i/4),
				},
			},
			Status: v1alpha1.RemediationJobStatus{Phase: v1alpha1.PhasePending},
		}
		objs = append(objs, rj)
		names = append(names, name)
	}
	// A guaranteed-solo RJ with a unique parent: it never enters a correlation
	// group, so after reconcileAll it is independently dispatched and serves as
	// the deterministic target for phantom/failure injection.
	solo := &v1alpha1.RemediationJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "rjob-solo",
			Namespace:         namespace,
			UID:               "uid-solo",
			CreationTimestamp: metav1.NewTime(clk.Now().Add(-time.Duration(totalRJ) * time.Second)),
			Labels:            map[string]string{"app.kubernetes.io/managed-by": "mechanic-watcher"},
		},
		Spec: v1alpha1.RemediationJobSpec{
			Fingerprint: strings.Repeat("9", 64),
			MaxRetries:  3,
			Finding: v1alpha1.FindingSpec{
				Kind:         "Pod",
				Name:         "pod-solo",
				Namespace:    namespace,
				ParentObject: "app-solo-unique",
			},
		},
		Status: v1alpha1.RemediationJobStatus{Phase: v1alpha1.PhasePending},
	}
	objs = append(objs, solo)
	names = append(names, solo.Name)
	c := fake.NewClientBuilder().
		WithScheme(scheme()).
		WithStatusSubresource(&v1alpha1.RemediationJob{}).
		WithObjects(objs...).
		Build()
	jb := &builder{}
	cfg := config.Config{
		AgentNamespace:           namespace,
		MaxConcurrentJobs:        0,
		CorrelationWindowSeconds: windowSec,
		RemediationJobTTLSeconds: 604800,
	}
	corr := &correlator.Correlator{Rules: []domain.CorrelationRule{correlator.SameNamespaceParentRule{}}}
	r := &controller.RemediationJobReconciler{
		Client:     c,
		Scheme:     scheme(),
		JobBuilder: jb,
		Cfg:        cfg,
		Correlator: corr,
		Clock:      clk,
	}
	return c, jb, r, names
}

func reconcileAll(r *controller.RemediationJobReconciler, names []string) {
	for _, n := range names {
		if _, err := r.Reconcile(context.Background(), req(n)); err != nil {
			panic(err)
		}
	}
}

func req(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}
}

// measureLatency builds fresh 200-RJ worlds and times one Pending reconcile each.
func measureLatency() (p95, p99, max time.Duration) {
	const samples = 50
	durations := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		clk := newClock(time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second))
		c, _, r, names := buildWorld(clk)
		start := time.Now()
		_, err := r.Reconcile(context.Background(), req(names[100]))
		if err != nil {
			panic(err)
		}
		durations = append(durations, time.Since(start))
		_ = c
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return durations[int(float64(samples)*0.95)], durations[int(float64(samples)*0.99)], durations[samples-1]
}

// simulatePrimaryDisappearance deletes a primary RJ and advances the fake clock
// until its suppressed peer revives and dispatches independently. It returns the
// simulated elapsed time from disappearance to independent dispatch.
func simulatePrimaryDisappearance(clk *clock, c client.Client, r *controller.RemediationJobReconciler, names []string) time.Duration {
	ctx := context.Background()
	// names[0] is the primary of the first 4-job group; names[1] is its peer.
	primaryName, peerName := names[0], names[1]

	var primary v1alpha1.RemediationJob
	must(c.Get(ctx, types.NamespacedName{Name: primaryName, Namespace: namespace}, &primary))
	disappearAt := clk.Now()
	must(c.Delete(ctx, &primary))

	// Tick the clock in 5s steps; reconcile the peer until it dispatches.
	deadline := disappearAt.Add(3 * time.Minute)
	for clk.Now().Before(deadline) {
		clk.advance(5 * time.Second)
		if _, err := r.Reconcile(ctx, req(peerName)); err != nil {
			panic(err)
		}
		var peer v1alpha1.RemediationJob
		must(c.Get(ctx, types.NamespacedName{Name: peerName, Namespace: namespace}, &peer))
		if peer.Status.Phase == v1alpha1.PhaseDispatched {
			return clk.Now().Sub(disappearAt)
		}
	}
	panic("peer did not recover within simulated deadline")
}

// injectFailuresAndPhantom drives a failed owned Job (retry must count once)
// and a phantom Job from a foreign incarnation (must be purged, not counted).
// It provisions its own fresh Pending RJ so the checks are independent of which
// world RJs were correlated or dispatched.
func injectFailuresAndPhantom(clk *clock, c client.Client, r *controller.RemediationJobReconciler, _ []string) {
	ctx := context.Background()
	targetName := "rjob-inject"
	target := &v1alpha1.RemediationJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:              targetName,
			Namespace:         namespace,
			UID:               "uid-inject",
			CreationTimestamp: metav1.NewTime(clk.Now().Add(-time.Minute)),
			Labels:            map[string]string{"app.kubernetes.io/managed-by": "mechanic-watcher"},
		},
		Spec: v1alpha1.RemediationJobSpec{
			Fingerprint: strings.Repeat("7", 64),
			MaxRetries:  3,
			Finding: v1alpha1.FindingSpec{
				Kind:         "Pod",
				Name:         "pod-inject",
				Namespace:    namespace,
				ParentObject: "app-inject-unique",
			},
		},
		Status: v1alpha1.RemediationJobStatus{Phase: v1alpha1.PhasePending},
	}
	must(c.Create(ctx, target))
	backoff := int32(1)

	// Phantom: same derived name, foreign controller UID, already failed.
	phantom := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mechanic-agent-" + target.Spec.Fingerprint[:12],
			Namespace: namespace,
			UID:       "phantom-uid",
			Labels:    map[string]string{"remediation.mechanic.io/remediation-job": targetName},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "RemediationJob",
				Name:       targetName,
				UID:        "foreign-deleted-rj-uid",
				Controller: ptr(true),
			}},
		},
		Spec:   batchv1.JobSpec{BackoffLimit: &backoff},
		Status: batchv1.JobStatus{Failed: backoff + 1},
	}
	must(c.Create(ctx, phantom))
	// First reconcile purges the phantom and requeues; subsequent reconciles
	// confirm no retry was counted for a stranger's failure.
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req(targetName)); err != nil {
			panic(err)
		}
	}
	var after v1alpha1.RemediationJob
	must(c.Get(ctx, types.NamespacedName{Name: targetName, Namespace: namespace}, &after))
	if after.Status.RetryCount != 0 {
		panic(fmt.Sprintf("phantom inflated RetryCount to %d for %s", after.Status.RetryCount, targetName))
	}
	var jobs batchv1.JobList
	must(c.List(ctx, &jobs, client.InNamespace(namespace),
		client.MatchingLabels{"remediation.mechanic.io/remediation-job": targetName}))
	if len(jobs.Items) != 0 {
		panic(fmt.Sprintf("phantom Job was not purged: %d jobs remain", len(jobs.Items)))
	}

	// Now a genuine owned Job fails: count exactly once across 3 reconciles.
	owned := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mechanic-agent-real-" + target.Spec.Fingerprint[:12],
			Namespace: namespace,
			UID:       "real-failed-uid",
			Labels:    map[string]string{"remediation.mechanic.io/remediation-job": targetName},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "RemediationJob",
				Name:       targetName,
				UID:        target.UID,
				Controller: ptr(true),
			}},
		},
		Spec:   batchv1.JobSpec{BackoffLimit: &backoff},
		Status: batchv1.JobStatus{Failed: backoff + 1},
	}
	must(c.Create(ctx, owned))
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, req(targetName)); err != nil {
			panic(err)
		}
	}
	must(c.Get(ctx, types.NamespacedName{Name: targetName, Namespace: namespace}, &after))
	if after.Status.RetryCount != 1 || after.Status.LastFailedJobUID != "real-failed-uid" {
		panic(fmt.Sprintf("exactly-once failed: retries=%d lastFailed=%s", after.Status.RetryCount, after.Status.LastFailedJobUID))
	}
}

// snapshot renders the comparable per-RJ outcome.
func snapshot(c client.Client, _ *builder) string {
	var list v1alpha1.RemediationJobList
	must(c.List(context.Background(), &list, client.InNamespace(namespace)))
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	var sb strings.Builder
	for i := range list.Items {
		it := &list.Items[i]
		fmt.Fprintf(&sb, "%s|phase=%s|retries=%d|group=%s|role=%s|lastFailed=%s\n",
			it.Name, it.Status.Phase, it.Status.RetryCount, it.Status.CorrelationGroupID,
			it.Labels[domain.CorrelationGroupRoleLabel], it.Status.LastFailedJobUID)
	}
	return sb.String()
}

// assertInvariant proves no RJ is both Suppressed and the owner of a dispatched
// batch/v1 Job, and that no Suppressed RJ carries a retry count.
func assertInvariant(c client.Client) error {
	ctx := context.Background()
	var rjobs v1alpha1.RemediationJobList
	if err := c.List(ctx, &rjobs, client.InNamespace(namespace)); err != nil {
		return err
	}
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, client.InNamespace(namespace)); err != nil {
		return err
	}
	jobsByRJ := map[string]int{}
	for i := range jobs.Items {
		jobsByRJ[jobs.Items[i].Labels["remediation.mechanic.io/remediation-job"]]++
	}
	for i := range rjobs.Items {
		it := &rjobs.Items[i]
		if it.Status.Phase == v1alpha1.PhaseSuppressed {
			if jobsByRJ[it.Name] > 0 {
				return fmt.Errorf("%s is Suppressed but owns %d Job(s)", it.Name, jobsByRJ[it.Name])
			}
			if it.Status.RetryCount != 0 {
				return fmt.Errorf("suppressed %s has RetryCount %d, want 0", it.Name, it.Status.RetryCount)
			}
		}
	}
	return nil
}
