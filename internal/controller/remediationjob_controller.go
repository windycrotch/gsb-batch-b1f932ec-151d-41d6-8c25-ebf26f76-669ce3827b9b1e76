package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/lenaxia/k8s-mechanic/api/v1alpha1"
	"github.com/lenaxia/k8s-mechanic/internal/config"
	"github.com/lenaxia/k8s-mechanic/internal/correlator"
	"github.com/lenaxia/k8s-mechanic/internal/domain"
	"github.com/lenaxia/k8s-mechanic/internal/metrics"
)

//+kubebuilder:rbac:groups=remediation.mechanic.io,resources=remediationjobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=remediation.mechanic.io,resources=remediationjobs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;delete,namespace=agent

// Clock is the minimal time interface used by the reconciler. Production wires
// a RealClock; tests and repeatable local scenarios inject a fake clock so that
// window/grace timing is fully deterministic and fast (no real sleeps).
type Clock interface {
	Now() time.Time
}

// RealClock delegates to time.Now.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// RemediationJobReconciler watches RemediationJob objects and drives the Job lifecycle.
// It is provider-agnostic — it acts on all RemediationJob objects regardless of source.
type RemediationJobReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	Log        *zap.Logger
	JobBuilder domain.JobBuilder
	// Cfg holds operator-wide configuration. MaxConcurrentJobs == 0 means unlimited.
	Cfg      config.Config
	Recorder record.EventRecorder
	// APIReader bypasses the controller-runtime informer cache for direct API server reads.
	// Used by fetchDryRunReport to avoid a race where the ConfigMap written by the agent
	// has not yet propagated to the local cache by the time the reconciler runs.
	// If nil, falls back to r.Client (cache-backed) — acceptable in test environments.
	APIReader client.Reader
	// Correlator holds jobs for the correlation window before dispatching.
	// nil disables correlation entirely (escape hatch).
	Correlator *correlator.Correlator
	// Clock is used for every time-based decision (window holds, recovery
	// deadlines, staleness, completion timestamps). nil means RealClock.
	Clock Clock
}

// now returns the injected time, falling back to the real wall clock.
func (r *RemediationJobReconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock.Now()
	}
	return time.Now()
}

// Timing constants for the bounded correlation-recovery protocol. They are
// independent of the configured correlation window so the acceptance budget
// (peer recovery within 90s of the primary disappearing) always holds, even
// when the window itself is 30s.
const (
	// correlationPollInterval bounds how long a non-primary Pending job or a
	// Suppressed peer waits between liveness checks of its primary.
	correlationPollInterval = 10 * time.Second
	// pendingPrimaryGrace is how long a Pending non-primary waits for its
	// primary to (re)appear before giving up and dispatching independently.
	pendingPrimaryGrace = 30 * time.Second
	// suppressedPrimaryGrace is how long a Suppressed peer waits after
	// suppression before a missing primary entitles it to recover. Anchored on
	// the persisted suppression timestamp, so it survives controller restarts.
	// poll interval + grace = at most ~55s from primary disappearance, well
	// inside the 90s acceptance budget.
	suppressedPrimaryGrace = 45 * time.Second
)

// errRequeueRequested is an internal sentinel returned by dispatch when it has
// performed side effects (e.g. deleted a phantom Job) and needs the reconcile
// to run again immediately. It is translated to ctrl.Result{Requeue: true} at
// the dispatch call sites and never surfaces to the controller-runtime error
// machinery.
var errRequeueRequested = errors.New("requeue requested")

// Reconcile implements ctrl.Reconciler.
func (r *RemediationJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var rjob v1alpha1.RemediationJob
	if err := r.Get(ctx, req.NamespacedName, &rjob); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Detect SinkRef.URL becoming non-empty for the first time on any reconcile
	// path. The agent writes SinkRef via kubectl patch which triggers a reconcile.
	// ConditionPRRecorded is used as an idempotency gate so the counter is
	// incremented exactly once per RemediationJob.
	if rjob.Status.SinkRef.URL != "" && !apimeta.IsStatusConditionTrue(rjob.Status.Conditions, v1alpha1.ConditionPRRecorded) {
		metrics.RecordPROpened()
		rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
		apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionPRRecorded,
			Status:             metav1.ConditionTrue,
			Reason:             "SinkRefObserved",
			Message:            "SinkRef.URL observed; prs_opened_total incremented",
			LastTransitionTime: metav1.Now(),
		})
		if patchErr := r.Status().Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); patchErr != nil {
			// Non-fatal: metric was already incremented; log and continue.
			// On the next reconcile the condition will still be absent and the
			// metric will fire again, so there is a narrow double-count window
			// if the controller restarts before this patch succeeds. This is an
			// accepted limitation of in-memory Prometheus counters: they reset on
			// restart regardless, so at-least-once semantics are the best we can do.
			if r.Log != nil {
				r.Log.Warn("failed to patch PRRecorded condition; metric already incremented",
					zap.String("remediationJob", rjob.Name),
					zap.Error(patchErr),
				)
			}
		}
	}

	// Initialise phase: a freshly-created object arrives with Phase=="". Transition
	// to Pending immediately so the phase is never blank in kubectl output, and so
	// the rest of the reconcile logic can rely on only named phase constants.
	if rjob.Status.Phase == "" {
		rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
		rjob.Status.Phase = v1alpha1.PhasePending
		if err := r.Status().Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	ttl := time.Duration(r.Cfg.RemediationJobTTLSeconds) * time.Second
	shortTTL := time.Duration(r.Cfg.RemediationJobShortTTLSeconds) * time.Second
	if shortTTL == 0 {
		shortTTL = 24 * time.Hour
	}

	switch rjob.Status.Phase {
	case v1alpha1.PhaseSucceeded:
		if rjob.Status.CompletedAt == nil {
			// Safety net: CompletedAt was never set (e.g. status patch was lost on a
			// prior reconcile, or the object was externally mutated). Set it now so the
			// TTL path can run correctly on the next reconcile.  Without this guard the
			// object would live forever in etcd and the dedup fingerprint would be
			// permanently suppressed.
			now := metav1.Now()
			rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
			rjobCopy.Status.CompletedAt = &now
			if err := r.Status().Patch(ctx, rjobCopy, client.MergeFrom(&rjob)); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		// Choose TTL and clock-start based on PR merge state:
		//   PRMerged=true  → long TTL from PRMergedAt (or CompletedAt if PRMergedAt unset)
		//   PRMerged=false → short TTL from CompletedAt
		var deadline time.Time
		if rjob.Status.PRMerged {
			clockStart := rjob.Status.CompletedAt.Time
			if rjob.Status.PRMergedAt != nil {
				clockStart = rjob.Status.PRMergedAt.Time
			}
			deadline = clockStart.Add(ttl)
		} else {
			deadline = rjob.Status.CompletedAt.Time.Add(shortTTL)
		}
		if r.now().Before(deadline) {
			return ctrl.Result{RequeueAfter: deadline.Sub(r.now())}, nil
		}
		if err := r.Delete(ctx, &rjob); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if r.Log != nil {
			r.Log.Info("RemediationJob deleted by TTL",
				zap.Bool("audit", true),
				zap.String("event", "remediationjob.deleted_ttl"),
				zap.String("remediationJob", rjob.Name),
				zap.String("namespace", rjob.Namespace),
				zap.String("prRef", rjob.Status.PRRef),
				zap.Bool("prMerged", rjob.Status.PRMerged),
			)
		}
		// CompletedAt is nil — the terminal status-patch for this job failed in a
		// prior reconcile (the owned-jobs sync set Phase=Succeeded but couldn't write
		// CompletedAt). Patch it now so the TTL clock can start on the next reconcile.
		rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
		now := metav1.Now()
		rjob.Status.CompletedAt = &now
		if err := r.Status().Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil

	case v1alpha1.PhaseFailed:
		return ctrl.Result{}, nil

	case v1alpha1.PhasePermanentlyFailed:
		return ctrl.Result{}, nil

	case v1alpha1.PhaseCancelled:
		return ctrl.Result{}, nil

	case v1alpha1.PhaseSuppressed:
		// A suppressed peer never dispatches its own Job while its primary is
		// alive. If the primary has disappeared, recovery is bounded: after the
		// suppressed grace period the peer is revived to Pending for independent
		// dispatch. The deadline is anchored on a persisted annotation, so the
		// wait is finite even across controller restarts.
		return r.recoverSuppressed(ctx, &rjob)

	case v1alpha1.PhaseDispatched, v1alpha1.PhaseRunning:
		// Fall through to Step 3 (owned-jobs sync). If the owned batch/v1 Job still
		// exists, Step 3 updates the phase from it and returns. If the owned job has
		// been GC'd, Step 3 finds no jobs and returns; the explicit guard below Step 3
		// then returns ctrl.Result{} to prevent double-dispatch.
	}

	// Step 3: list owned Jobs by label. This must run before the correlation block so
	// that jobs that already have an owned batch/v1 Job (e.g. dispatched, running, or
	// completed) are synced from that job's status immediately, without waiting for the
	// correlation window to elapse.
	var ownedJobs batchv1.JobList
	if err := r.List(ctx, &ownedJobs,
		client.InNamespace(r.Cfg.AgentNamespace),
		client.MatchingLabels{"remediation.mechanic.io/remediation-job": rjob.Name},
	); err != nil {
		return ctrl.Result{}, err
	}

	// Split label matches into genuine owned Jobs and stale "phantom" Jobs.
	// A phantom is a Job created by a previous incarnation of an
	// identically-named RemediationJob (same fingerprint-derived name,
	// different RemediationJob UID) whose object was deleted while the Job had
	// not yet been garbage collected. Adopting it would make this incarnation
	// inherit a failure it never caused — the source of phantom retry-count
	// jumps and one-failure permanent failures. Phantoms are deleted, never
	// adopted and never counted.
	//
	// Jobs created by older controller builds carry no controller owner
	// reference at all; in the absence of conflicting owners they are treated as
	// owned for backward compatibility.
	var job *batchv1.Job
	var phantoms []batchv1.Job
	for i := range ownedJobs.Items {
		j := &ownedJobs.Items[i]
		if r.isOwnedJob(&rjob, j) {
			if job == nil {
				job = j
			}
			continue
		}
		phantoms = append(phantoms, *j)
	}
	for i := range phantoms {
		p := phantoms[i]
		if r.Log != nil {
			r.Log.Warn("removing stale batch/v1 Job owned by a previous RemediationJob incarnation",
				zap.String("remediationJob", rjob.Name),
				zap.String("job", p.Name),
				zap.String("jobUID", string(p.UID)),
			)
		}
		if err := r.Delete(ctx, &p); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("deleting stale phantom Job: %w", err)
		}
	}

	if job != nil {
		newPhase := syncPhaseFromJob(job)
		rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
		rjob.Status.Phase = newPhase
		var effectiveMaxRetries int32
		if newPhase == v1alpha1.PhaseSucceeded || newPhase == v1alpha1.PhaseFailed {
			if newPhase == v1alpha1.PhaseFailed {
				// Exactly-once retry accounting. A failure is counted only when:
				//   1. this rjob has not already recorded a failure for this Job
				//      (LastFailedJobUID differs), and
				//   2. the rjob is not already in a Failed/PermanentlyFailed
				//      phase from a prior counted failure.
				// Both guards are persisted in the status subresource, so the
				// guarantee holds under concurrent reconciles, retried status
				// patches and controller restarts: one physical Job failure can
				// increment RetryCount at most once.
				alreadyCounted := rjob.Status.LastFailedJobUID == string(job.UID) ||
					rjobCopy.Status.Phase == v1alpha1.PhaseFailed ||
					rjobCopy.Status.Phase == v1alpha1.PhasePermanentlyFailed
				if !alreadyCounted {
					rjob.Status.RetryCount++
					rjob.Status.LastFailedJobUID = string(job.UID)
				}
				maxRetries := rjob.Spec.MaxRetries
				if maxRetries <= 0 {
					maxRetries = 3
				}
				effectiveMaxRetries = maxRetries
				if rjob.Status.RetryCount >= maxRetries {
					rjob.Status.Phase = v1alpha1.PhasePermanentlyFailed
					apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
						Type:               v1alpha1.ConditionPermanentlyFailed,
						Status:             metav1.ConditionTrue,
						Reason:             "RetryCapReached",
						Message:            fmt.Sprintf("RetryCount %d reached MaxRetries %d", rjob.Status.RetryCount, maxRetries),
						LastTransitionTime: metav1.NewTime(r.now()),
					})
				} else if !alreadyCounted {
					apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
						Type:               v1alpha1.ConditionJobFailed,
						Status:             metav1.ConditionTrue,
						Reason:             string(newPhase),
						LastTransitionTime: metav1.NewTime(r.now()),
					})
				}
			} else {
				apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
					Type:               v1alpha1.ConditionJobComplete,
					Status:             metav1.ConditionTrue,
					Reason:             string(newPhase),
					LastTransitionTime: metav1.NewTime(r.now()),
				})
			}

			if rjob.Status.CompletedAt == nil {
				now := metav1.NewTime(r.now())
				rjob.Status.CompletedAt = &now
			}
			// Emit job duration metric on terminal transitions (first time only,
			// while CompletedAt is being set for the first time this reconcile).
			// rjobCopy.Status.CompletedAt == nil means we just set it above.
			if rjobCopy.Status.CompletedAt == nil && rjob.Status.DispatchedAt != nil {
				outcome := metrics.OutcomeSucceeded
				if rjob.Status.Phase == v1alpha1.PhasePermanentlyFailed {
					outcome = metrics.OutcomePermanentlyFailed
				} else if newPhase == v1alpha1.PhaseFailed {
					outcome = metrics.OutcomeFailed
				}
				fp12 := ""
				if len(rjob.Spec.Fingerprint) >= 12 {
					fp12 = rjob.Spec.Fingerprint[:12]
				}
				metrics.ObserveJobDuration(fp12, outcome,
					rjob.Status.DispatchedAt.Time,
					rjob.Status.CompletedAt.Time,
				)
			}
		}
		if rjob.Status.JobRef == "" {
			rjob.Status.JobRef = job.Name
		}
		if rjob.Status.LastAttemptJobUID == "" {
			rjob.Status.LastAttemptJobUID = string(job.UID)
		}
		if newPhase == v1alpha1.PhaseSucceeded &&
			job.Annotations["mechanic.io/dry-run"] == "true" &&
			rjob.Status.Message == "" {
			rjob.Status.Message = r.fetchDryRunReport(ctx, &rjob)
		}
		if err := r.Status().Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); err != nil {
			return ctrl.Result{}, err
		}
		if r.Log != nil && (newPhase == v1alpha1.PhaseSucceeded || newPhase == v1alpha1.PhaseFailed) {
			switch {
			case newPhase == v1alpha1.PhaseSucceeded:
				r.Log.Info("agent job terminal",
					zap.Bool("audit", true),
					zap.String("event", "job.succeeded"),
					zap.String("remediationJob", rjob.Name),
					zap.String("job", job.Name),
					zap.String("namespace", rjob.Namespace),
					zap.String("prRef", rjob.Status.PRRef),
				)
			case rjob.Status.Phase == v1alpha1.PhasePermanentlyFailed:
				r.Log.Info("agent job permanently failed",
					zap.Bool("audit", true),
					zap.String("event", "job.permanently_failed"),
					zap.String("remediationJob", rjob.Name),
					zap.String("job", job.Name),
					zap.String("namespace", rjob.Namespace),
					zap.Int32("retryCount", rjob.Status.RetryCount),
					zap.Int32("maxRetries", effectiveMaxRetries),
				)
			case newPhase == v1alpha1.PhaseFailed:
				r.Log.Info("agent job terminal",
					zap.Bool("audit", true),
					zap.String("event", "job.failed"),
					zap.String("remediationJob", rjob.Name),
					zap.String("job", job.Name),
					zap.String("namespace", rjob.Namespace),
					zap.String("prRef", rjob.Status.PRRef),
				)
			}
		}
		if r.Recorder != nil {
			switch newPhase {
			case v1alpha1.PhaseSucceeded:
				prRef := rjob.Status.PRRef
				if prRef != "" {
					r.Recorder.Eventf(&rjob, corev1.EventTypeNormal, "JobSucceeded",
						"Agent Job completed; PR: %s", prRef)
				} else {
					r.Recorder.Event(&rjob, corev1.EventTypeNormal, "JobSucceeded",
						"Agent Job completed")
				}
			case v1alpha1.PhaseFailed:
				if rjob.Status.Phase == v1alpha1.PhasePermanentlyFailed {
					r.Recorder.Eventf(&rjob, corev1.EventTypeWarning, "JobPermanentlyFailed",
						"Agent Job permanently failed after %d attempt(s); no further retries", rjob.Status.RetryCount)
				} else {
					r.Recorder.Eventf(&rjob, corev1.EventTypeWarning, "JobFailed",
						"Agent Job failed after %d attempt(s)", job.Status.Failed)
				}
			}
		}
		return ctrl.Result{}, nil
	}

	// Guard: PhaseDispatched / PhaseRunning jobs whose owned batch/v1 Job has been
	// GC'd must NOT dispatch a second Job. There is nothing left to do until a new
	// finding triggers a fresh Pending → Dispatched cycle.
	if rjob.Status.Phase == v1alpha1.PhaseDispatched || rjob.Status.Phase == v1alpha1.PhaseRunning {
		return ctrl.Result{}, nil
	}

	// Correlation window hold: if correlation is enabled, optionally hold jobs for
	// CorrelationWindowSeconds to allow peer findings to appear, then run
	// the correlator before dispatching. When window==0 the hold is skipped but
	// the correlator still runs. This block runs AFTER the owned-jobs sync above
	// so that jobs with an existing batch/v1 Job are not blocked by the window hold.
	if r.Correlator != nil {
		window := time.Duration(r.Cfg.CorrelationWindowSeconds) * time.Second
		if window > 0 {
			age := r.now().Sub(rjob.CreationTimestamp.Time)
			if age < window {
				return ctrl.Result{RequeueAfter: window - age}, nil
			}
		}
		peers, peersErr := r.pendingPeers(ctx, &rjob)
		if peersErr != nil {
			return ctrl.Result{}, fmt.Errorf("listing pending peers: %w", peersErr)
		}
		group, found, err := r.Correlator.Evaluate(ctx, &rjob, peers, r.Client)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("correlator evaluate: %w", err)
		}
		if found {
			if group.PrimaryUID != rjob.UID {
				// Non-primary candidate. It must never suppress or dispatch itself
				// while the group can still form: it simply waits. The wait is
				// bounded by pendingPrimaryGrace measured from creation, so a
				// primary that disappears before suppression cannot strand this
				// job in Pending forever.
				primaryGone := r.primaryGone(ctx, group.PrimaryUID)
				waitedLongEnough := r.now().Sub(rjob.CreationTimestamp.Time) > pendingPrimaryGrace
				if primaryGone && waitedLongEnough {
					if r.Log != nil {
						r.Log.Warn("correlation: primary absent past grace period; falling back to solo dispatch",
							zap.String("remediationJob", rjob.Name),
							zap.String("expectedPrimaryUID", string(group.PrimaryUID)),
						)
					}
				} else {
					return ctrl.Result{RequeueAfter: correlationPollInterval}, nil
				}
			}

			if group.PrimaryUID == rjob.UID {
				if existing := rjob.Status.CorrelationGroupID; existing != "" {
					group.GroupID = existing
				} else if existing := rjob.Labels[domain.CorrelationGroupIDLabel]; existing != "" {
					group.GroupID = existing
				}
				// Suppress all correlated peers BEFORE dispatching this primary.
				// Suppression is conflict-retried on a fresh object, and every
				// transition is conditional on the peer still being Pending, so a
				// peer that raced ahead to dispatch is never overwritten.
				if err := r.suppressCorrelatedPeers(ctx, peers, group); err != nil {
					return ctrl.Result{}, err
				}
				rjobStatusCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
				rjob.Status.CorrelationGroupID = group.GroupID
				if err := r.Status().Patch(ctx, &rjob, client.MergeFrom(rjobStatusCopy)); err != nil {
					return ctrl.Result{}, err
				}
				rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
				if rjob.Labels == nil {
					rjob.Labels = make(map[string]string)
				}
				rjob.Labels[domain.CorrelationGroupIDLabel] = group.GroupID
				rjob.Labels[domain.CorrelationGroupRoleLabel] = domain.CorrelationRolePrimary
				if err := r.Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); err != nil {
					return ctrl.Result{}, err
				}
				if r.Log != nil {
					r.Log.Info("dispatching correlated primary",
						zap.String("remediationJob", rjob.Name),
						zap.String("rule", group.Rule),
						zap.String("groupID", group.GroupID),
						zap.Int("correlatedPeers", len(group.CorrelatedUIDs)),
					)
				}
				// Re-read immediately before dispatch and refuse to dispatch
				// unless still Pending. This closes the suppress/dispatch race:
				// if another reconciler suppressed this object in the meantime,
				// the two states (suppressed AND dispatched) can never coexist.
				latest, err := r.ensureDispatchable(ctx, &rjob)
				if err != nil {
					return ctrl.Result{}, err
				}
				if latest == nil {
					return ctrl.Result{Requeue: true}, nil
				}
				return r.dispatchResult(ctx, latest, group.AllFindings)
			}
		}

		if rjob.Status.CorrelationGroupID != "" && rjob.Status.Phase == v1alpha1.PhasePending {
			var allPeers v1alpha1.RemediationJobList
			if listErr := r.List(ctx, &allPeers,
				client.InNamespace(r.Cfg.AgentNamespace),
				client.MatchingLabels{"app.kubernetes.io/managed-by": "mechanic-watcher"},
			); listErr != nil {
				return ctrl.Result{}, fmt.Errorf("listing peers for correlation recovery: %w", listErr)
			}
			var recoveredFindings []v1alpha1.FindingSpec
			for i := range allPeers.Items {
				p := &allPeers.Items[i]
				if p.UID == rjob.UID {
					continue
				}
				if p.Status.CorrelationGroupID == rjob.Status.CorrelationGroupID &&
					p.Status.Phase == v1alpha1.PhaseSuppressed {
					recoveredFindings = append(recoveredFindings, p.Spec.Finding)
				}
			}
			if len(recoveredFindings) == 0 && r.Log != nil {
				r.Log.Warn("correlation recovery: no suppressed peers found for group; dispatching primary as solo",
					zap.String("remediationJob", rjob.Name),
					zap.String("groupID", rjob.Status.CorrelationGroupID),
				)
			}
			if rjob.Labels[domain.CorrelationGroupIDLabel] == "" {
				rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
				if rjob.Labels == nil {
					rjob.Labels = make(map[string]string)
				}
				rjob.Labels[domain.CorrelationGroupIDLabel] = rjob.Status.CorrelationGroupID
				rjob.Labels[domain.CorrelationGroupRoleLabel] = domain.CorrelationRolePrimary
				if err := r.Patch(ctx, &rjob, client.MergeFrom(rjobCopy)); err != nil {
					return ctrl.Result{}, err
				}
			}
			if limited, result, err := r.concurrencyGate(ctx); err != nil {
				return ctrl.Result{}, err
			} else if limited {
				return result, nil
			}
			latest, err := r.ensureDispatchable(ctx, &rjob)
			if err != nil {
				return ctrl.Result{}, err
			}
			if latest == nil {
				return ctrl.Result{Requeue: true}, nil
			}
			return r.dispatchResult(ctx, latest, recoveredFindings)
		}
	}

	// Step 4: check MAX_CONCURRENT_JOBS.
	if limited, result, err := r.concurrencyGate(ctx); err != nil {
		return ctrl.Result{}, err
	} else if limited {
		return result, nil
	}

	// Final pre-dispatch fence: re-read and dispatch only while still Pending.
	// Together with the injection check and concurrency gate above, this keeps
	// the invariant that a RemediationJob is never both suppressed and
	// dispatched.
	latest, err := r.ensureDispatchable(ctx, &rjob)
	if err != nil {
		return ctrl.Result{}, err
	}
	if latest == nil {
		return ctrl.Result{Requeue: true}, nil
	}

	// Step 5+6+7: build, create, and dispatch the Job with no correlated findings.
	return r.dispatchResult(ctx, latest, nil)
}

// DryRunCMName returns the name of the ConfigMap written by the agent at the
// end of a dry-run job. The name mirrors the Job name (mechanic-agent-<fp12>)
// so the controller can derive it directly from the RJob fingerprint.
// Exported so tests can derive the expected name without duplicating the logic.
func DryRunCMName(fingerprint string) string {
	if len(fingerprint) > 12 {
		fingerprint = fingerprint[:12]
	}
	return "mechanic-dryrun-" + fingerprint
}

// fetchDryRunReport reads the dry-run report ConfigMap written by the agent,
// assembles the report+patch content, then deletes the ConfigMap.
// The ConfigMap name is derived from rjob.Spec.Fingerprint.
//
// The Get uses APIReader (direct API server read) to bypass the controller-runtime
// informer cache. The agent writes the ConfigMap just before the pod exits; the
// reconciler fires almost immediately on Job status change. If we used the cached
// client, there is a window where the informer has not yet synced the new CM and
// returns NotFound. Combined with the idempotency guard on rjob.Status.Message,
// that would permanently lose the report for that run.
func (r *RemediationJobReconciler) fetchDryRunReport(ctx context.Context, rjob *v1alpha1.RemediationJob) string {
	cmName := DryRunCMName(rjob.Spec.Fingerprint)

	// Prefer the direct API reader; fall back to the cached client only in
	// environments (e.g. unit tests) where APIReader is not wired up.
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	var cm corev1.ConfigMap
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: r.Cfg.AgentNamespace,
		Name:      cmName,
	}, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("dry-run report unavailable: ConfigMap %s/%s not found (agent may have crashed before writing it)", r.Cfg.AgentNamespace, cmName)
		}
		return fmt.Sprintf("dry-run report unavailable: get ConfigMap: %v", err)
	}

	report := cm.Data["report"]
	patch := cm.Data["patch"]

	var sb strings.Builder
	sb.WriteString(report)
	if patch != "" {
		sb.WriteString("\n\n=== PROPOSED PATCH ===\n")
		sb.WriteString(patch)
		sb.WriteString("\n=== END PATCH ===")
	}

	// Best-effort delete — if this fails the CM is orphaned but harmless;
	// the idempotency guard on rjob.Status.Message prevents re-reading it.
	_ = r.Delete(ctx, &cm)

	return strings.TrimSpace(sb.String())
}

// syncPhaseFromJob maps the current state of a batch/v1 Job to a RemediationJobPhase.
func syncPhaseFromJob(job *batchv1.Job) v1alpha1.RemediationJobPhase {
	if job.Status.Succeeded > 0 {
		return v1alpha1.PhaseSucceeded
	}
	var backoffLimit int32 = 6
	if job.Spec.BackoffLimit != nil {
		backoffLimit = *job.Spec.BackoffLimit
	}
	if job.Status.Failed >= backoffLimit+1 {
		return v1alpha1.PhaseFailed
	}
	if job.Status.Active > 0 {
		return v1alpha1.PhaseRunning
	}
	return v1alpha1.PhaseDispatched
}

// isOwnedJob reports whether the batch/v1 Job legitimately belongs to this
// RemediationJob incarnation. A Job is owned when its controller owner
// reference points at rjob's UID. Jobs that predate owner references (older
// builds) have no controller owner; they are treated as owned only when no
// controller reference to a different UID exists, which keeps label-based
// backward compatibility while rejecting Jobs whose controller is another,
// deleted RemediationJob (the phantom-incarnation case).
func (r *RemediationJobReconciler) isOwnedJob(rjob *v1alpha1.RemediationJob, job *batchv1.Job) bool {
	controllerRef := metav1.GetControllerOf(job)
	if controllerRef == nil {
		// Legacy Job without a controller owner: accept unless this rjob already
		// tracks a different attempt, in which case an unowned Job cannot belong
		// to the current incarnation.
		return rjob.Status.LastAttemptJobUID == "" || rjob.Status.LastAttemptJobUID == string(job.UID)
	}
	if controllerRef.Kind != "RemediationJob" {
		return false
	}
	return controllerRef.UID == rjob.UID
}

// primaryGone reports whether a RemediationJob with primaryUID still exists in
// the agent namespace, across ALL phases. A primary that merely left the
// Pending peer set (e.g. it dispatched) is NOT gone. A list error is treated as
// "not gone" so a transient API failure can never trigger premature solo
// dispatch; the bounded requeue will re-check on the next reconcile.
func (r *RemediationJobReconciler) primaryGone(ctx context.Context, primaryUID types.UID) bool {
	var allInNS v1alpha1.RemediationJobList
	if err := r.List(ctx, &allInNS,
		client.InNamespace(r.Cfg.AgentNamespace),
		client.MatchingLabels{"app.kubernetes.io/managed-by": "mechanic-watcher"},
	); err != nil {
		return false
	}
	for i := range allInNS.Items {
		if allInNS.Items[i].UID == primaryUID {
			return false
		}
	}
	return true
}

// ensureDispatchable re-reads the RemediationJob immediately before a dispatch
// and returns the fresh object only while it is still in a dispatchable state
// (Pending, no owned Job reference). It is the final serialization fence that
// prevents the "suppressed AND dispatched" state:
//
//   - If the object was suppressed, cancelled or otherwise moved out of
//     Pending between the correlation decision and dispatch, it returns
//     (nil, nil) and the caller requeues instead of creating a Job.
//   - A NotFound means the object was deleted; (nil, nil) likewise stops the
//     dispatch.
//   - A conflict/transient error is returned for the standard reconcile retry.
func (r *RemediationJobReconciler) ensureDispatchable(ctx context.Context, rjob *v1alpha1.RemediationJob) (*v1alpha1.RemediationJob, error) {
	var fresh v1alpha1.RemediationJob
	if err := r.Get(ctx, client.ObjectKeyFromObject(rjob), &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if fresh.Status.Phase != v1alpha1.PhasePending {
		if r.Log != nil {
			r.Log.Info("dispatch aborted: RemediationJob no longer Pending",
				zap.String("remediationJob", rjob.Name),
				zap.String("phase", string(fresh.Status.Phase)),
			)
		}
		return nil, nil
	}
	return &fresh, nil
}

// reviveToPending moves a Suppressed RemediationJob back to Pending and strips
// its correlation role so it can be independently dispatched on a subsequent
// reconcile. It is conflict-retried against a fresh server object: if the peer
// already left Suppressed (e.g. the primary reappeared and re-evaluated it),
// the transition is skipped.
func (r *RemediationJobReconciler) reviveToPending(ctx context.Context, rjob *v1alpha1.RemediationJob) error {
	return r.retryOnConflict(func() error {
		var fresh v1alpha1.RemediationJob
		if err := r.Get(ctx, client.ObjectKeyFromObject(rjob), &fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if fresh.Status.Phase != v1alpha1.PhaseSuppressed {
			return nil
		}
		base := fresh.DeepCopyObject().(*v1alpha1.RemediationJob)
		fresh.Status.Phase = v1alpha1.PhasePending
		apimeta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionCorrelationSuppressed,
			Status:             metav1.ConditionFalse,
			Reason:             "PrimaryLost",
			Message:            "correlation primary disappeared past grace period; reviving for independent dispatch",
			LastTransitionTime: metav1.NewTime(r.now()),
		})
		if err := r.Status().Patch(ctx, &fresh, client.MergeFrom(base)); err != nil {
			return err
		}
		if fresh.Labels != nil {
			if _, ok := fresh.Labels[domain.CorrelationGroupRoleLabel]; !ok {
				return nil
			}
			labelBase := fresh.DeepCopyObject().(*v1alpha1.RemediationJob)
			delete(fresh.Labels, domain.CorrelationGroupRoleLabel)
			if err := r.Patch(ctx, &fresh, client.MergeFrom(labelBase)); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	})
}

// recoverSuppressed implements bounded recovery for a Suppressed peer. While
// the named primary still exists the peer stays Suppressed and re-polls at
// correlationPollInterval, so it can never dispatch its own Job concurrently
// with the primary. Once the primary is gone:
//
//   - before suppressedPrimaryGrace elapses (anchored on the persisted
//     suppression timestamp), keep polling;
//   - afterwards, revive the peer to Pending for independent dispatch.
//
// If the primary UID annotation is missing (older object written before this
// annotation existed), the peer falls back to the window-based deadline so it
// still recovers in finite time. The maximum time from primary disappearance
// to revival is suppressedPrimaryGrace + correlationPollInterval (~55s),
// inside the required 90s budget.
func (r *RemediationJobReconciler) recoverSuppressed(ctx context.Context, rjob *v1alpha1.RemediationJob) (ctrl.Result, error) {
	primaryUID := types.UID(rjob.Annotations[domain.CorrelationPrimaryUIDAnnotation])
	if primaryUID != "" && !r.primaryGone(ctx, primaryUID) {
		// Primary alive: stay suppressed, re-check on the poll interval.
		return ctrl.Result{RequeueAfter: correlationPollInterval}, nil
	}

	suppressedAt := r.suppressedSince(rjob)
	deadline := suppressedAt.Add(suppressedPrimaryGrace)
	if r.now().Before(deadline) {
		// Primary is gone but the grace window is still open; keep waiting so a
		// briefly-restarting primary does not cause duplicate investigations.
		return ctrl.Result{RequeueAfter: correlationPollInterval}, nil
	}

	if r.Log != nil {
		r.Log.Warn("correlation: suppressed peer recovering after primary loss",
			zap.String("remediationJob", rjob.Name),
			zap.String("groupID", rjob.Status.CorrelationGroupID),
			zap.String("expectedPrimaryUID", string(primaryUID)),
		)
	}
	// Primary gone past the grace period: this peer becomes an independent
	// investigation. Revival returns it to Pending; the next reconcile runs the
	// normal window/dispatch path.
	if err := r.reviveToPending(ctx, rjob); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// suppressedSince returns the timestamp at which the rjob was suppressed,
// falling back to the object creation time when the annotation is absent or
// unparseable (objects produced by older controller builds).
func (r *RemediationJobReconciler) suppressedSince(rjob *v1alpha1.RemediationJob) time.Time {
	if raw := rjob.Annotations[domain.CorrelationSuppressedAtAnnotation]; raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t
		}
	}
	return rjob.CreationTimestamp.Time
}

// retryOnConflict runs fn, retrying from scratch on API conflict errors a
// bounded number of times. Every read-modify-write transition that must
// converge under concurrent reconcilers goes through this helper.
func (r *RemediationJobReconciler) retryOnConflict(fn func() error) error {
	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !apierrors.IsConflict(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

// pendingPeers lists all Pending RemediationJob objects in AgentNamespace,
// excluding the candidate itself. Returns an error if the API server is unavailable
// so the caller can requeue rather than silently treating the cluster as having zero peers.
// The managed-by label selector restricts the list to mechanic-owned objects, preventing
// O(N) full-namespace scans from amplifying into O(N²) API-server load on every reconcile.
//
// Contract: this function only returns jobs that carry app.kubernetes.io/managed-by=mechanic-watcher.
// RemediationJobs created without this label (e.g. manually) are invisible to correlation.
// SourceProviderReconciler always sets this label at creation time — see provider.go.
func (r *RemediationJobReconciler) pendingPeers(ctx context.Context, candidate *v1alpha1.RemediationJob) ([]*v1alpha1.RemediationJob, error) {
	var list v1alpha1.RemediationJobList
	if err := r.List(ctx, &list,
		client.InNamespace(r.Cfg.AgentNamespace),
		client.MatchingLabels{"app.kubernetes.io/managed-by": "mechanic-watcher"},
	); err != nil {
		return nil, err
	}
	peers := make([]*v1alpha1.RemediationJob, 0, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		if p.UID == candidate.UID {
			continue
		}
		if p.Status.Phase != v1alpha1.PhasePending {
			continue
		}
		peers = append(peers, p)
	}
	return peers, nil
}

// suppressCorrelatedPeers calls transitionSuppressed on every peer whose UID
// appears in group.CorrelatedUIDs. It is called by the primary job's reconcile
// to suppress all non-primary members of the group before the primary dispatches,
// ensuring they cannot dispatch independently.
func (r *RemediationJobReconciler) suppressCorrelatedPeers(
	ctx context.Context,
	peers []*v1alpha1.RemediationJob,
	group correlator.CorrelationGroup,
) error {
	correlated := make(map[types.UID]struct{}, len(group.CorrelatedUIDs))
	for _, uid := range group.CorrelatedUIDs {
		correlated[uid] = struct{}{}
	}
	for _, peer := range peers {
		if _, ok := correlated[peer.UID]; !ok {
			continue
		}
		if err := r.transitionSuppressed(ctx, peer, group.GroupID, group.PrimaryUID); err != nil {
			return err
		}
	}
	return nil
}

// dispatchResult runs dispatch and maps the internal errRequeueRequested
// sentinel to an immediate requeue Result. All other errors propagate normally.
func (r *RemediationJobReconciler) dispatchResult(
	ctx context.Context,
	rjob *v1alpha1.RemediationJob,
	correlatedFindings []v1alpha1.FindingSpec,
) (ctrl.Result, error) {
	if err := r.dispatch(ctx, rjob, correlatedFindings); err != nil {
		if errors.Is(err, errRequeueRequested) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// dispatch builds and creates the batch/v1 Job, then patches the RemediationJob
// status to Dispatched. correlatedFindings is non-nil when this is a correlated
// primary job; nil means single-finding dispatch.
//
// The injection check and concurrency gate run in the caller before this point
// and are preserved unchanged. This function additionally refuses to create a
// Job for anything that is no longer Pending, and records the created Job's UID
// in LastAttemptJobUID so a later incarnation of an identically-named
// RemediationJob can detect and purge the stale Job instead of adopting it.
func (r *RemediationJobReconciler) dispatch(
	ctx context.Context,
	rjob *v1alpha1.RemediationJob,
	correlatedFindings []v1alpha1.FindingSpec,
) error {
	// Invariant fence: never build or create a Job unless the object is still
	// Pending at the moment of dispatch. Callers re-read via
	// ensureDispatchable; this guard is the last line of defence against a
	// concurrent suppression landing in between.
	if rjob.Status.Phase != v1alpha1.PhasePending {
		if r.Log != nil {
			r.Log.Info("dispatch skipped: RemediationJob is not Pending",
				zap.String("remediationJob", rjob.Name),
				zap.String("phase", string(rjob.Status.Phase)),
			)
		}
		return nil
	}
	if domain.DetectInjection(rjob.Spec.Finding.Errors) || domain.DetectInjection(rjob.Spec.Finding.Details) {
		if r.Log != nil {
			r.Log.Warn("injection detected in RemediationJob spec — suppressing dispatch",
				zap.Bool("audit", true),
				zap.String("event", "finding.injection_detected"),
				zap.String("source", "controller"),
				zap.String("remediationJob", rjob.Name),
				zap.String("namespace", rjob.Namespace),
			)
		}
		if r.Cfg.InjectionDetectionAction == "suppress" {
			rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
			rjob.Status.Phase = v1alpha1.PhasePermanentlyFailed
			apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
				Type:               v1alpha1.ConditionPermanentlyFailed,
				Status:             metav1.ConditionTrue,
				Reason:             "InjectionDetected",
				Message:            "injection pattern detected in finding; dispatch suppressed",
				LastTransitionTime: metav1.NewTime(r.now()),
			})
			return r.Status().Patch(ctx, rjob, client.MergeFrom(rjobCopy))
		}
	}

	job, err := r.JobBuilder.Build(rjob, correlatedFindings)
	if err != nil {
		return fmt.Errorf("building Job: %w", err)
	}

	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			var existing batchv1.Job
			if getErr := r.Get(ctx, client.ObjectKeyFromObject(job), &existing); getErr != nil {
				return getErr
			}
			// A same-named Job that belongs to a previous RemediationJob
			// incarnation is a phantom: delete it and requeue so a fresh Job is
			// created on the next reconcile rather than adopting a stranger's
			// state (which would corrupt retry accounting).
			if !r.isOwnedJob(rjob, &existing) {
				if delErr := r.Delete(ctx, &existing); delErr != nil && !apierrors.IsNotFound(delErr) {
					return fmt.Errorf("deleting pre-existing phantom Job: %w", delErr)
				}
				// Phantom removed; request an immediate requeue so the next
				// reconcile creates the genuine owned Job.
				return errRequeueRequested
			}
			rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
			rjob.Status.Phase = syncPhaseFromJob(&existing)
			if rjob.Status.JobRef == "" {
				rjob.Status.JobRef = existing.Name
			}
			if rjob.Status.LastAttemptJobUID == "" {
				rjob.Status.LastAttemptJobUID = string(existing.UID)
			}
			if patchErr := r.Status().Patch(ctx, rjob, client.MergeFrom(rjobCopy)); patchErr != nil {
				return patchErr
			}
			if r.Recorder != nil {
				r.Recorder.Eventf(rjob, corev1.EventTypeNormal, "JobDispatched",
					"Created agent Job %s", job.Name)
			}
			return nil
		}
		return fmt.Errorf("creating Job: %w", err)
	}

	rjobCopy := rjob.DeepCopyObject().(*v1alpha1.RemediationJob)
	now := metav1.NewTime(r.now())
	rjob.Status.Phase = v1alpha1.PhaseDispatched
	rjob.Status.JobRef = job.Name
	rjob.Status.LastAttemptJobUID = string(job.UID)
	rjob.Status.DispatchedAt = &now
	apimeta.SetStatusCondition(&rjob.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionJobDispatched,
		Status:             metav1.ConditionTrue,
		Reason:             "JobCreated",
		LastTransitionTime: now,
	})
	if err := r.Status().Patch(ctx, rjob, client.MergeFrom(rjobCopy)); err != nil {
		return err
	}

	if r.Log != nil {
		r.Log.Info("dispatched agent job",
			zap.Bool("audit", true),
			zap.String("event", "job.dispatched"),
			zap.String("remediationJob", rjob.Name),
			zap.String("job", job.Name),
			zap.String("namespace", job.Namespace),
		)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(rjob, corev1.EventTypeNormal, "JobDispatched",
			"Created agent Job %s", job.Name)
	}
	return nil
}

// transitionSuppressed patches the RemediationJob to PhaseSuppressed, sets
// CorrelationGroupID, appends the ConditionCorrelationSuppressed condition,
// labels the object with its correlation group role, and records the primary
// UID plus suppression timestamp used by the bounded-recovery path.
//
// It is safe under concurrency: every attempt operates on a freshly re-read
// object and only Pending jobs are transitioned, so a job that raced ahead and
// dispatched itself is never overwritten (no "suppressed AND dispatched"
// state). Conflicts are retried on the fresh object. Repeated calls for an
// already-Suppressed job are no-ops, avoiding condition churn.
func (r *RemediationJobReconciler) transitionSuppressed(
	ctx context.Context,
	rjob *v1alpha1.RemediationJob,
	groupID string,
	primaryUID types.UID,
) error {
	return r.retryOnConflict(func() error {
		var fresh v1alpha1.RemediationJob
		if err := r.Get(ctx, client.ObjectKeyFromObject(rjob), &fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		// Idempotency guard: skip if already suppressed.
		if fresh.Status.Phase == v1alpha1.PhaseSuppressed {
			return nil
		}
		// Phase guard: only suppress Pending jobs. If the job transitioned out of
		// Pending between pendingPeers() and this call (e.g. it dispatched on
		// another worker), do not touch it.
		if fresh.Status.Phase != v1alpha1.PhasePending {
			return nil
		}

		statusBase := fresh.DeepCopyObject().(*v1alpha1.RemediationJob)
		fresh.Status.Phase = v1alpha1.PhaseSuppressed
		fresh.Status.CorrelationGroupID = groupID
		apimeta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionCorrelationSuppressed,
			Status:             metav1.ConditionTrue,
			Reason:             "CorrelatedGroupFound",
			Message:            fmt.Sprintf("suppressed: primary job UID %s handles investigation", string(primaryUID)),
			LastTransitionTime: metav1.NewTime(r.now()),
		})
		if err := r.Status().Patch(ctx, &fresh, client.MergeFrom(statusBase)); err != nil {
			return err
		}

		labelBase := fresh.DeepCopyObject().(*v1alpha1.RemediationJob)
		if fresh.Labels == nil {
			fresh.Labels = make(map[string]string)
		}
		fresh.Labels[domain.CorrelationGroupIDLabel] = groupID
		fresh.Labels[domain.CorrelationGroupRoleLabel] = domain.CorrelationRoleCorrelated
		if fresh.Annotations == nil {
			fresh.Annotations = make(map[string]string)
		}
		fresh.Annotations[domain.CorrelationPrimaryUIDAnnotation] = string(primaryUID)
		fresh.Annotations[domain.CorrelationSuppressedAtAnnotation] = r.now().UTC().Format(time.RFC3339)
		if err := r.Patch(ctx, &fresh, client.MergeFrom(labelBase)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		metrics.RecordSuppressed(metrics.ReasonCorrelationSuppressed)
		return nil
	})
}

// jobStalenessTimeout is the maximum age a batch/v1 Job may have with no active
// pods, no successful pods, and no recorded failure before the concurrency gate
// stops counting it as active. This guards against Jobs that are stuck in an
// unknown intermediate state (e.g. node failure between pod scheduling and pod
// start) from permanently blocking new dispatch.
const jobStalenessTimeout = 30 * time.Minute

// isJobActive returns true when a batch/v1 Job should count against the
// MaxConcurrentJobs limit. A job is considered inactive (terminal) when any of
// the following hold:
//
//   - It has at least one succeeded pod (job completed successfully).
//   - It has exhausted its backoffLimit: status.Failed >= backoffLimit+1.
//     Kubernetes does not always set CompletionTime in this case, so testing
//     CompletionTime alone produces false negatives.
//   - It is older than jobStalenessTimeout with no active, succeeded, or failed
//     pods — it is stuck in an unknown intermediate state and should not hold a slot.
func (r *RemediationJobReconciler) isJobActive(j *batchv1.Job) bool {
	if j.Status.Succeeded > 0 {
		return false
	}
	var backoffLimit int32 = 6
	if j.Spec.BackoffLimit != nil {
		backoffLimit = *j.Spec.BackoffLimit
	}
	if j.Status.Failed >= backoffLimit+1 {
		return false
	}
	if j.Status.Active == 0 && j.Status.Failed == 0 &&
		r.now().Sub(j.CreationTimestamp.Time) > jobStalenessTimeout {
		return false
	}
	return true
}

// concurrencyGate checks whether the current number of active batch/v1 Jobs
// has reached MaxConcurrentJobs. When MaxConcurrentJobs==0 the gate is always open.
// Returns (true, result, nil) when limited; (false, {}, nil) when the gate is open;
// (false, {}, err) on a list error.
func (r *RemediationJobReconciler) concurrencyGate(ctx context.Context) (bool, ctrl.Result, error) {
	if r.Cfg.MaxConcurrentJobs == 0 {
		return false, ctrl.Result{}, nil
	}
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs,
		client.InNamespace(r.Cfg.AgentNamespace),
		client.MatchingLabels{"app.kubernetes.io/managed-by": "mechanic-watcher"},
	); err != nil {
		return false, ctrl.Result{}, err
	}
	activeCount := 0
	for i := range jobs.Items {
		if r.isJobActive(&jobs.Items[i]) {
			activeCount++
		}
	}
	// Update active jobs gauge. Always set regardless of gate outcome so
	// the metric reflects the true count even when the gate is not triggered.
	metrics.SetActiveJobs(activeCount)

	// Count Pending RemediationJobs so operators can detect slot exhaustion.
	var pendingJobs v1alpha1.RemediationJobList
	if err := r.List(ctx, &pendingJobs,
		client.InNamespace(r.Cfg.AgentNamespace),
		client.MatchingLabels{"app.kubernetes.io/managed-by": "mechanic-watcher"},
	); err == nil {
		pendingCount := 0
		for i := range pendingJobs.Items {
			if pendingJobs.Items[i].Status.Phase == v1alpha1.PhasePending {
				pendingCount++
			}
		}
		metrics.SetPendingJobs(pendingCount)
	}

	if activeCount >= r.Cfg.MaxConcurrentJobs {
		return true, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return false, ctrl.Result{}, nil
}

// SetupWithManager registers the reconciler with the controller manager.
func (r *RemediationJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.RemediationJob{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}
