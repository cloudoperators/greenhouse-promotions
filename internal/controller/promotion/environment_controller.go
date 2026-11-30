/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package promotion

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kmeta "github.com/cloudoperators/greenhouse-promotions/api/meta"
	promotionv1alpha1 "github.com/cloudoperators/greenhouse-promotions/api/promotion/v1alpha1"
	"github.com/cloudoperators/greenhouse-promotions/internal/lifecycle"
	greenhouseapis "github.com/cloudoperators/greenhouse/api"
	greenhousev1alpha1 "github.com/cloudoperators/greenhouse/api/v1alpha1"
)

// Condition reasons specific to the Environment controller.
const (
	reasonNoRevision          = "NoRevision"
	reasonRevisionNotReady    = "RevisionNotReady"
	reasonUpstreamNotFound    = "UpstreamNotFound"
	reasonUpstreamNotVerified = "UpstreamNotVerified"
	reasonInvalidSource       = "InvalidSource"
	reasonNoTargetPlugins     = "NoTargetPlugins"
	reasonRolloutPending      = "RolloutPending"
	reasonSoaking             = "Soaking"
	reasonSoakPassed          = "SoakPassed"
	reasonConverged           = "Converged"
)

// EnvironmentReconciler reconciles an Environment object.
type EnvironmentReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// GetEventRecorder implements lifecycle.Reconciler.
func (r *EnvironmentReconciler) GetEventRecorder() events.EventRecorder {
	return r.Recorder
}

// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=environments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=environments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=environments/finalizers,verbs=update
// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=sources,verbs=get;list;watch
// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=rollouts,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=promotion.cloudoperators.dev,resources=revisions,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=greenhouse.sap,resources=plugins,verbs=get;list;watch
// +kubebuilder:rbac:groups=greenhouse.sap,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile delegates to the lifecycle harness (fetch, finalizer, routing, status patch).
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return lifecycle.Reconcile(ctx, r.Client, req.NamespacedName, &promotionv1alpha1.Environment{}, r)
}

// EnsureCreated runs the create/update reconcile chain for an Environment.
func (r *EnvironmentReconciler) EnsureCreated(ctx context.Context, obj lifecycle.RuntimeObject) (ctrl.Result, lifecycle.ReconcileResult, error) {
	env, ok := obj.(*promotionv1alpha1.Environment)
	if !ok {
		return ctrl.Result{}, lifecycle.Failed, fmt.Errorf("expected *Environment, got %T", obj)
	}

	env.Status.ObservedGeneration = env.Generation

	return lifecycle.ExecuteSubRoutine(ctx, []lifecycle.SubRoutine{
		func(ctx context.Context) (lifecycle.Result, error) { return r.resolveTargetRevision(ctx, env) },
		func(ctx context.Context) (lifecycle.Result, error) { return r.pinRevision(ctx, env) },
		func(ctx context.Context) (lifecycle.Result, error) { return r.ensureRollout(ctx, env) },
		func(ctx context.Context) (lifecycle.Result, error) { return r.observeRolloutAndGate(ctx, env) },
		func(ctx context.Context) (lifecycle.Result, error) { return r.resolveHistory(ctx, env) },
	})
}

// EnsureDeleted unpins the target Revision so it can be garbage-collected.
func (r *EnvironmentReconciler) EnsureDeleted(ctx context.Context, obj lifecycle.RuntimeObject) (ctrl.Result, lifecycle.ReconcileResult, error) {
	env, ok := obj.(*promotionv1alpha1.Environment)
	if !ok {
		return ctrl.Result{}, lifecycle.Failed, fmt.Errorf("expected *Environment, got %T", obj)
	}
	if env.Status.CurrentRevision != nil {
		if err := r.unpinRevision(ctx, env, env.Status.CurrentRevision.Name); err != nil {
			return ctrl.Result{}, lifecycle.Failed, err
		}
	}
	return ctrl.Result{}, lifecycle.Success, nil
}

// revisionFinalizer is the per-Environment finalizer placed on a pinned Revision.
func (r *EnvironmentReconciler) revisionFinalizer(env *promotionv1alpha1.Environment) string {
	return promotionv1alpha1.EnvironmentFinalizerPrefix + env.Name
}

// resolveTargetRevision selects the Revision this Environment should run, either directly from Source or via verifiedIn.
func (r *EnvironmentReconciler) resolveTargetRevision(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	fromSource := env.Spec.Environment.RequestFromSource != nil
	verified := env.Spec.Environment.VerifiedIn != nil
	switch {
	case fromSource == verified:
		r.setReadyFalse(env, reasonInvalidSource,
			"exactly one of spec.source.requestFromSource or verifiedIn must be set")
		return lifecycle.Break(), nil
	case fromSource:
		return r.resolveRequestFromSource(ctx, env)
	default:
		return r.resolveVerifiedIn(ctx, env)
	}
}

// resolveRequestFromSource selects the target Revision from the Source's status.revisions.
// Latest tracks the newest ready Revision; Sequential starts at the oldest ready and
// advances one at a time, holding on the current Revision until it is Verified.
func (r *EnvironmentReconciler) resolveRequestFromSource(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	var source promotionv1alpha1.Source
	if err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: env.Spec.SourceRef.Name}, &source); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return lifecycle.Break(), err
		}
		r.setReadyFalse(env, reasonNoRevision,
			fmt.Sprintf("Source %q not found", env.Spec.SourceRef.Name))
		return lifecycle.Requeue(), nil
	}

	// Select from the Source's ready Revisions.
	history := source.Status.Revisions
	if len(history) == 0 {
		r.setReadyFalse(env, reasonNoRevision,
			fmt.Sprintf("Source %q has not produced a Revision yet", env.Spec.SourceRef.Name))
		return lifecycle.Requeue(), nil
	}

	// Latest always tracks the newest ready Revision, including on first adoption.
	if env.Spec.Environment.RequestFromSource.Strategy == promotionv1alpha1.StrategyLatest {
		return r.adoptRevision(env, newestReady(history))
	}

	// Sequential: a fresh Environment starts at the oldest ready Revision.
	if env.Status.CurrentRevision == nil {
		return r.adoptRevision(env, oldestReady(history))
	}

	// Hold on the current Revision until Verified, then step to the next ready entry.
	if !currentIsVerified(env) {
		return lifecycle.Continue(), nil
	}
	return r.adoptRevision(env, nextReady(history, env.Status.CurrentRevision))
}

// adoptRevision sets status.currentRevision to the given Source history entry, or
// holds with an explanatory condition when nil/not ready.
func (r *EnvironmentReconciler) adoptRevision(env *promotionv1alpha1.Environment, rev *promotionv1alpha1.SourceRevision) (lifecycle.Result, error) {
	if rev == nil {
		if env.Status.CurrentRevision == nil {
			r.setReadyFalse(env, reasonNoRevision, "no ready Revision available to roll out")
			return lifecycle.Requeue(), nil
		}
		return lifecycle.Continue(), nil
	}
	if !rev.Ready {
		r.setReadyFalse(env, reasonRevisionNotReady,
			fmt.Sprintf("Revision %q is not ready", rev.Name))
		return lifecycle.Requeue(), nil
	}
	setCurrentRevision(env, rev.Name)
	return lifecycle.Continue(), nil
}

// resolveVerifiedIn walks the upstream Environment's verified-Revision history in
// order, one at a time, each gated by this Environment's own soak — it never skips
// ahead to the upstream's newest verified Revision.
func (r *EnvironmentReconciler) resolveVerifiedIn(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	upstreamName := env.Spec.Environment.VerifiedIn.Name
	var upstream promotionv1alpha1.Environment
	if err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: upstreamName}, &upstream); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return lifecycle.Break(), err
		}
		r.setReadyFalse(env, reasonUpstreamNotFound,
			fmt.Sprintf("upstream Environment %q not found", upstreamName))
		return lifecycle.Requeue(), nil
	}

	verified := verifiedChain(&upstream)
	if len(verified) == 0 {
		r.setReadyFalse(env, reasonUpstreamNotVerified,
			fmt.Sprintf("upstream Environment %q has not verified a Revision yet", upstreamName))
		return lifecycle.Requeue(), nil
	}

	if env.Status.CurrentRevision == nil {
		setCurrentRevision(env, verified[0])
		return lifecycle.Continue(), nil
	}

	if !currentIsVerified(env) {
		return lifecycle.Continue(), nil
	}
	if next := nextVerified(verified, env.Status.CurrentRevision.Name); next != "" {
		setCurrentRevision(env, next)
	}
	return lifecycle.Continue(), nil
}

// pinRevision adds this Environment's finalizer to the target Revision and
// removes it from any previously-pinned Revision whose target changed.
func (r *EnvironmentReconciler) pinRevision(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	target := env.Status.CurrentRevision
	if target == nil {
		return lifecycle.Continue(), nil
	}

	var rev promotionv1alpha1.Revision
	if err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: target.Name}, &rev); err != nil {
		return lifecycle.Break(), err
	}
	if controllerutil.AddFinalizer(&rev, r.revisionFinalizer(env)) {
		if err := r.Update(ctx, &rev); err != nil {
			return lifecycle.Break(), err
		}
	}
	return lifecycle.Continue(), nil
}

// unpinRevision removes this Environment's finalizer from the named Revision.
func (r *EnvironmentReconciler) unpinRevision(ctx context.Context, env *promotionv1alpha1.Environment, name string) error {
	var rev promotionv1alpha1.Revision
	if err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, &rev); err != nil {
		return client.IgnoreNotFound(err)
	}
	if controllerutil.RemoveFinalizer(&rev, r.revisionFinalizer(env)) {
		return r.Update(ctx, &rev)
	}
	return nil
}

// resolveTargetPlugins resolves spec.clusterSelector -> Clusters -> Plugins labelled
// greenhouse.sap/cluster (a selected cluster) and greenhouse.sap/plugindefinition (the
// Source's definition), as Rollout PluginReferences.
//
// NOTE: the PluginDefinition label is assumed equal to spec.sourceRef.Name for now.
func (r *EnvironmentReconciler) resolveTargetPlugins(ctx context.Context, env *promotionv1alpha1.Environment) ([]promotionv1alpha1.PluginReference, error) {
	sel, err := metav1.LabelSelectorAsSelector(&env.Spec.ClusterSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid clusterSelector: %w", err)
	}

	var clusters greenhousev1alpha1.ClusterList
	if err := r.List(ctx, &clusters,
		client.InNamespace(env.Namespace),
		client.MatchingLabelsSelector{Selector: sel},
	); err != nil {
		return nil, err
	}

	pdName := env.Spec.SourceRef.Name // see NOTE above
	var refs []promotionv1alpha1.PluginReference
	for i := range clusters.Items {
		clusterName := clusters.Items[i].Name
		var plugins greenhousev1alpha1.PluginList
		if err := r.List(ctx, &plugins,
			client.InNamespace(env.Namespace),
			client.MatchingLabels{
				greenhouseapis.LabelKeyCluster:          clusterName,
				greenhouseapis.LabelKeyPluginDefinition: pdName,
			},
		); err != nil {
			return nil, err
		}
		for j := range plugins.Items {
			refs = append(refs, promotionv1alpha1.PluginReference{Name: plugins.Items[j].Name})
		}
	}
	return refs, nil
}

// ensureRollout drives the single Rollout owned by this Environment (named after it)
// toward the current target Revision via CreateOrUpdate, recomputing revisionRef and
// pluginRefs each pass so a new target or a changed fleet is reconciled in place
// (idempotent and crash-safe).
//
// With no resolved Plugins it keeps an existing Rollout (tolerating a momentary empty
// resolution) and only holds at NoTargetPlugins when there is no Rollout at all.
func (r *EnvironmentReconciler) ensureRollout(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	target := env.Status.CurrentRevision
	if target == nil {
		return lifecycle.Continue(), nil
	}

	pluginRefs, err := r.resolveTargetPlugins(ctx, env)
	if err != nil {
		return lifecycle.Break(), err
	}
	if len(pluginRefs) == 0 {
		// No target Plugins resolved. Keep an existing Rollout (a Plugin/Cluster change
		// re-triggers reconcile); only hold when there is none — an empty pluginRefs
		// would violate the CRD's MinItems=1, so we never write one.
		var existing promotionv1alpha1.Rollout
		switch err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: rolloutName(env)}, &existing); {
		case err == nil:
			return lifecycle.Continue(), nil
		case client.IgnoreNotFound(err) != nil:
			return lifecycle.Break(), err
		default:
			r.setReadyFalse(env, reasonNoTargetPlugins,
				"clusterSelector resolved no target Plugins for the Source's definition")
			return lifecycle.Requeue(), nil
		}
	}

	rollout := &promotionv1alpha1.Rollout{
		ObjectMeta: metav1.ObjectMeta{Name: rolloutName(env), Namespace: env.Namespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, rollout, func() error {
		rollout.Spec.RevisionRef = promotionv1alpha1.RevisionReference{Name: target.Name}
		rollout.Spec.PluginRefs = pluginRefs
		return controllerutil.SetControllerReference(env, rollout, r.Scheme)
	}); err != nil {
		return lifecycle.Break(), err
	}
	return lifecycle.Continue(), nil
}

// observeRolloutAndGate reflects the owned Rollout's readiness into status.targets
// and runs the soak gate: once the Rollout's Ready condition has held for
// spec.gate.soak, it sets Healthy + Verified + verifiedRevision.
func (r *EnvironmentReconciler) observeRolloutAndGate(ctx context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	target := env.Status.CurrentRevision
	if target == nil {
		return lifecycle.Continue(), nil
	}

	var rollout promotionv1alpha1.Rollout
	if err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: rolloutName(env)}, &rollout); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return lifecycle.Break(), err
		}
		r.setReadyFalse(env, reasonRolloutPending, "Rollout has not been created yet")
		return lifecycle.Requeue(), nil
	}

	if rollout.Status.Targets != nil {
		env.Status.Targets = promotionv1alpha1.EnvironmentTargets{
			Total: rollout.Status.Targets.Selected,
			Ready: rollout.Status.Targets.Converged,
		}
	}

	// The Rollout is shared across Revisions (mutated in place); it only counts toward
	// this target's health once its spec names the current Revision.
	readyCond := kmeta.GetConditionByType(rollout.Status.Conditions, promotionv1alpha1.RolloutReadyCondition)
	converged := rollout.Spec.RevisionRef.Name == target.Name &&
		readyCond != nil && readyCond.Status == metav1.ConditionTrue
	if !converged {
		// Not converged -> not Healthy, and Ready=False too so a prior Ready=True does
		// not go stale when the target advances or the Rollout degrades.
		env.SetCondition(metav1.Condition{
			Type: promotionv1alpha1.ConditionHealthy, Status: metav1.ConditionFalse,
			Reason: reasonRolloutPending, Message: "Rollout has not converged on the current Revision",
		})
		r.setReadyFalse(env, reasonRolloutPending, "cohort has not converged onto the current Revision")
		return lifecycle.Requeue(), nil
	}

	// Converged and healthy. Ready is Healthy AND Verified, so set Healthy but hold
	// Ready=False until the soak passes below.
	env.SetCondition(metav1.Condition{
		Type: promotionv1alpha1.ConditionHealthy, Status: metav1.ConditionTrue,
		Reason: reasonConverged, Message: "Rollout converged and is ready",
	})

	// Soak is anchored to when this Environment adopted the current Revision (history
	// tail's enteredAt), not the Rollout's Ready transition — the latter may never flip
	// when a new target's Plugins are already healthy, which would verify instantly.
	since := enteredAt(env, target.Name)
	elapsed := time.Since(since)
	soak := env.Spec.Gate.Soak.Duration
	if elapsed < soak {
		env.SetCondition(metav1.Condition{
			Type: promotionv1alpha1.ConditionVerified, Status: metav1.ConditionFalse,
			Reason:  reasonSoaking,
			Message: fmt.Sprintf("soaking: %s of %s elapsed", elapsed.Round(time.Second), soak),
		})
		// Healthy but not yet Verified -> not Ready.
		r.setReadyFalse(env, reasonSoaking,
			fmt.Sprintf("converged; soaking %s of %s before Verified", elapsed.Round(time.Second), soak))
		return lifecycle.RequeueAfter(soak - elapsed), nil
	}

	env.Status.VerifiedRevision = &promotionv1alpha1.RevisionReference{Name: target.Name}
	env.SetCondition(metav1.Condition{
		Type: promotionv1alpha1.ConditionVerified, Status: metav1.ConditionTrue,
		Reason:  reasonSoakPassed,
		Message: fmt.Sprintf("healthy through %s soak; Revision %q verified", soak, target.Name),
	})
	env.SetCondition(metav1.Condition{
		Type: promotionv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason:  reasonSoakPassed,
		Message: fmt.Sprintf("Revision %q converged and verified", target.Name),
	})
	return lifecycle.Continue(), nil
}

// setCurrentRevision sets status.currentRevision and maintains the oldest-first
// history: on a target change it appends an InProgress entry (the current Revision is
// always the tail), marks a still-InProgress previous tail Superseded, and trims the
// oldest entries past spec.maxHistory. A no-op when the target is unchanged.
func setCurrentRevision(env *promotionv1alpha1.Environment, name string) {
	if env.Status.CurrentRevision != nil && env.Status.CurrentRevision.Name == name {
		return
	}
	env.Status.CurrentRevision = &promotionv1alpha1.RevisionReference{Name: name}

	// Replace a previous in-flight Revision that never verified.
	if n := len(env.Status.History); n > 0 && env.Status.History[n-1].Result == promotionv1alpha1.HistoryResultInProgress {
		env.Status.History[n-1].Result = promotionv1alpha1.HistoryResultSuperseded
	}

	now := metav1.Now()
	entry := promotionv1alpha1.HistoryEntry{
		Revision:  &promotionv1alpha1.RevisionReference{Name: name},
		EnteredAt: now,
		Result:    promotionv1alpha1.HistoryResultInProgress,
	}
	env.Status.History = append(env.Status.History, entry)
	if max := int(env.Spec.MaxHistory); max > 0 && len(env.Status.History) > max {
		env.Status.History = env.Status.History[len(env.Status.History)-max:]
	}
}

// resolveHistory marks the current Revision's history entry Verified once the gate
// has passed (status.verifiedRevision set). The entry was created InProgress when the
// Revision was adopted; here we stamp verifiedAt and flip the result. Idempotent.
func (r *EnvironmentReconciler) resolveHistory(_ context.Context, env *promotionv1alpha1.Environment) (lifecycle.Result, error) {
	if env.Status.VerifiedRevision == nil || len(env.Status.History) == 0 {
		return lifecycle.Continue(), nil
	}
	// History is oldest-first; the current Revision's entry is the tail.
	tail := &env.Status.History[len(env.Status.History)-1]
	if tail.Revision == nil || tail.Revision.Name != env.Status.VerifiedRevision.Name {
		return lifecycle.Continue(), nil
	}
	if tail.Result == promotionv1alpha1.HistoryResultVerified {
		return lifecycle.Continue(), nil // already resolved
	}

	tail.Result = promotionv1alpha1.HistoryResultVerified
	verifiedAt := metav1.Now()
	if c := kmeta.GetConditionByType(env.Status.Conditions, promotionv1alpha1.ConditionVerified); c != nil && !c.LastTransitionTime.IsZero() {
		verifiedAt = c.LastTransitionTime
	}
	tail.VerifiedAt = &verifiedAt
	return lifecycle.Continue(), nil
}

func (r *EnvironmentReconciler) setReadyFalse(env *promotionv1alpha1.Environment, reason, msg string) {
	env.SetCondition(metav1.Condition{
		Type:    promotionv1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: msg,
	})
}

// rolloutName derives the stable Rollout name (one Rollout per Environment).
func rolloutName(env *promotionv1alpha1.Environment) string {
	return env.Name
}

// Source.status.revisions is ordered oldest-first (newest last); the helpers below
// index against that contract.

// newestReady returns the newest ready entry, or nil if none.
func newestReady(history []promotionv1alpha1.SourceRevision) *promotionv1alpha1.SourceRevision {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Ready {
			return &history[i]
		}
	}
	return nil
}

// oldestReady returns the oldest ready entry, or nil if none.
func oldestReady(history []promotionv1alpha1.SourceRevision) *promotionv1alpha1.SourceRevision {
	for i := range history {
		if history[i].Ready {
			return &history[i]
		}
	}
	return nil
}

// nextReady returns the nearest ready entry strictly newer than current (oldest-first:
// a higher index), the oldest ready when cur is nil, or nil when none qualifies
// (already newest, or cur aged out of the window).
func nextReady(history []promotionv1alpha1.SourceRevision, cur *promotionv1alpha1.RevisionReference) *promotionv1alpha1.SourceRevision {
	if cur == nil {
		return oldestReady(history)
	}
	curIdx := -1
	for i := range history {
		if history[i].Name == cur.Name {
			curIdx = i
			break
		}
	}
	if curIdx < 0 {
		return nil
	}
	for i := curIdx + 1; i < len(history); i++ {
		if history[i].Ready {
			return &history[i]
		}
	}
	return nil
}

// currentIsVerified reports whether the Environment's current Revision has been
// verified by its gate (status.verifiedRevision matches status.currentRevision).
func currentIsVerified(env *promotionv1alpha1.Environment) bool {
	return env.Status.CurrentRevision != nil &&
		env.Status.VerifiedRevision != nil &&
		env.Status.VerifiedRevision.Name == env.Status.CurrentRevision.Name
}

// enteredAt returns when the Environment adopted the named Revision (its history
// entry's enteredAt), the per-Revision soak anchor. Falls back to now when no entry
// exists (e.g. maxHistory=0), restarting the soak rather than crediting stale time.
func enteredAt(env *promotionv1alpha1.Environment, name string) time.Time {
	for i := len(env.Status.History) - 1; i >= 0; i-- {
		e := env.Status.History[i]
		if e.Revision != nil && e.Revision.Name == name {
			return e.EnteredAt.Time
		}
	}
	return time.Now()
}

// verifiedChain returns the Revisions the upstream Environment verified, oldest-first,
// from its history — the chain a downstream verifiedIn Environment walks.
func verifiedChain(upstream *promotionv1alpha1.Environment) []string {
	var chain []string
	for i := range upstream.Status.History {
		e := upstream.Status.History[i]
		if e.Result == promotionv1alpha1.HistoryResultVerified && e.Revision != nil {
			chain = append(chain, e.Revision.Name)
		}
	}
	return chain
}

// nextVerified returns the entry after cur in the chain, or "" when cur is last
// (caught up) or absent.
func nextVerified(chain []string, cur string) string {
	for i, name := range chain {
		if name == cur && i+1 < len(chain) {
			return chain[i+1]
		}
	}
	return ""
}

func (r *EnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Client = mgr.GetClient()
	r.Scheme = mgr.GetScheme()
	r.Recorder = mgr.GetEventRecorder("promotion-environment")

	return ctrl.NewControllerManagedBy(mgr).
		Named("promotion-environment").
		For(&promotionv1alpha1.Environment{}, builder.WithPredicates(lifecycle.IgnoreStatusUpdatePredicate())).
		Owns(&promotionv1alpha1.Rollout{}).
		Watches(&promotionv1alpha1.Source{}, handler.EnqueueRequestsFromMapFunc(r.environmentsForSource)).
		Watches(&promotionv1alpha1.Environment{}, handler.EnqueueRequestsFromMapFunc(r.downstreamsForEnvironment)).
		// A Cluster entering/leaving the selector or a Plugin appearing/disappearing
		// changes the resolved target Plugins, so re-enqueue the owning Environments.
		Watches(&greenhousev1alpha1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.environmentsForCluster)).
		Watches(&greenhousev1alpha1.Plugin{}, handler.EnqueueRequestsFromMapFunc(r.environmentsForPlugin)).
		Complete(r)
}

// environmentsForSource enqueues head-of-chain Environments that reference the changed Source.
func (r *EnvironmentReconciler) environmentsForSource(ctx context.Context, obj client.Object) []reconcile.Request {
	var envs promotionv1alpha1.EnvironmentList
	if err := r.List(ctx, &envs, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Environments for Source", "source", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range envs.Items {
		e := &envs.Items[i]
		if e.Spec.Environment.RequestFromSource != nil && e.Spec.SourceRef.Name == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e)})
		}
	}
	return reqs
}

// downstreamsForEnvironment enqueues Environments gated behind the changed (upstream) Environment via verifiedIn.
func (r *EnvironmentReconciler) downstreamsForEnvironment(ctx context.Context, obj client.Object) []reconcile.Request {
	var envs promotionv1alpha1.EnvironmentList
	if err := r.List(ctx, &envs, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Environments for upstream", "upstream", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range envs.Items {
		e := &envs.Items[i]
		if e.Spec.Environment.VerifiedIn != nil && e.Spec.Environment.VerifiedIn.Name == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e)})
		}
	}
	return reqs
}

// environmentsForCluster enqueues every Environment whose clusterSelector matches the changed Cluster's labels.
func (r *EnvironmentReconciler) environmentsForCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	var envs promotionv1alpha1.EnvironmentList
	if err := r.List(ctx, &envs, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Environments for Cluster", "cluster", obj.GetName())
		return nil
	}
	clusterLabels := labels.Set(obj.GetLabels())
	var reqs []reconcile.Request
	for i := range envs.Items {
		e := &envs.Items[i]
		sel, err := metav1.LabelSelectorAsSelector(&e.Spec.ClusterSelector)
		if err != nil {
			continue
		}
		if sel.Matches(clusterLabels) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e)})
		}
	}
	return reqs
}

// environmentsForPlugin enqueues Environments whose sourceRef matches the changed
// Plugin's PluginDefinition label; resolveTargetPlugins re-checks the cluster match.
//
// NOTE: assumes the PluginDefinition label equals spec.sourceRef.Name for now.
func (r *EnvironmentReconciler) environmentsForPlugin(ctx context.Context, obj client.Object) []reconcile.Request {
	pdName := obj.GetLabels()[greenhouseapis.LabelKeyPluginDefinition]
	if pdName == "" {
		return nil
	}
	var envs promotionv1alpha1.EnvironmentList
	if err := r.List(ctx, &envs, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Environments for Plugin", "plugin", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range envs.Items {
		e := &envs.Items[i]
		if e.Spec.SourceRef.Name == pdName {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e)})
		}
	}
	return reqs
}
