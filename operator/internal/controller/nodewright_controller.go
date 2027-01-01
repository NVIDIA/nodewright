/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 *
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	"github.com/NVIDIA/nodewright/operator/internal/dal"
	"github.com/NVIDIA/nodewright/operator/internal/drain"
	"github.com/NVIDIA/nodewright/operator/internal/graph"
	"github.com/NVIDIA/nodewright/operator/internal/version"
	"github.com/NVIDIA/nodewright/operator/internal/wrapper"
	"github.com/go-logr/logr"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/kubernetes/pkg/util/taints"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	readyNodeReadTimeout = 10 * time.Second

	EventsReasonSkyhookApply       = "Apply"
	EventsReasonSkyhookInterrupt   = "Interrupt"
	EventsReasonSkyhookDrain       = "Drain"
	EventsReasonSkyhookStateChange = "State"
	EventsReasonNodeReboot         = "Reboot"
	EventsReasonAutoTaint          = "AutoTaint"
	EventsReasonStatusTooLarge     = "StatusTooLarge"
	EventTypeNormal                = "Normal"
	// EventTypeWarning = "Warning"
	TaintUnschedulable     = corev1.TaintNodeUnschedulable
	InterruptContainerName = "interrupt"
	// interruptLabelValue is the value of the .../interrupt label (capital "True",
	// distinct from the lowercase annotationTrueValue "true" used elsewhere).
	interruptLabelValue = "True"
	// shellBinary is the shell entrypoint for the init-copy step and the exit-0 done container.
	shellBinary = "/bin/sh"

	SkyhookFinalizer = "nodewright.nvidia.com/nodewright"

	// Annotation values used as truthy/falsy strings on Skyhook and Node objects.
	annotationTrueValue  = "true"
	annotationFalseValue = "false"

	// Field selector keys used when filtering pod lists by node.
	fieldSelectorNodeName = "spec.nodeName"

	// Cache-only index names: the apiserver rejects them as field selectors, so pass them
	// only to the manager's cached client, never to an uncached reader or direct client.
	indexPodJobUID = "nodewright.index/pod-job-uid"
	indexJobNode   = "nodewright.index/job-node"

	// Volume + mountpath shared by every package container's host-root mount.
	volumeNameRootMount = "root-mount"
	mountPathRoot       = "/root"

	// Directory inside package containers where the SCR's configMap is projected.
	mountPathConfigMaps = "/skyhook-package/configmaps"

	// Environment variable names propagated into package containers.
	envSkyhookResourceID = "SKYHOOK_RESOURCE_ID"
	envSkyhookNodeOrder  = "SKYHOOK_NODE_ORDER"
	envSkyhookDir        = "SKYHOOK_DIR"

	// globalReconcileName is both the controller's registered name (driving the
	// reconcile metric and log labels) and the .Name of the sentinel request the
	// heavy reconcile path collapses Skyhook and Node events onto. The sentinel
	// value is arbitrary and ignored by Reconcile (which grabs the whole world);
	// it only has to be constant and must not collide with the "pod---" dispatch
	// prefix.
	globalReconcileName = "nodewright"

	// globalReconcileDelay is how long Skyhook and Node events wait before the
	// global key becomes ready. The bulk of coalescing is already free: a burst
	// arriving while a pass is in flight dedups onto one follow-up via the
	// priority queue's locked-key handling. This short window only lets a pass's
	// own writes propagate to the cache and near-simultaneous events land before
	// the follow-up runs. It is kept small on purpose: the interrupt flow
	// advances one stage per Node event, so a larger delay (we started at 500ms)
	// adds up across stages and blows the interrupt e2e timing budget.
	globalReconcileDelay = 50 * time.Millisecond

	// MIGRATION-SHIM: transition-only for the skyhook.nvidia.com -> nodewright.nvidia.com
	// rename. legacyRuntimeRequiredTaint is the pre-rename default runtime-required taint.
	// The operator still tolerates it and removes it on completion, but never applies it.
	//
	// WHY: the taint key is a coordination point with infrastructure the operator cannot
	// see — autoscaler/Karpenter node pools, machine templates, and user tolerations all
	// name it. A cluster whose provisioner still stamps the old key would otherwise bring
	// up nodes carrying a taint nothing removes, leaving them permanently unschedulable.
	// Remove with the legacy group at the removal release.
	legacyRuntimeRequiredTaint = "skyhook.nvidia.com=runtime-required:NoSchedule"
)

type SkyhookOperatorOptions struct {
	Namespace            string        `env:"NAMESPACE, default=nodewright"`
	MaxInterval          time.Duration `env:"DEFAULT_INTERVAL, default=10m"`
	ImagePullSecret      string        `env:"IMAGE_PULL_SECRET"`
	CopyDirRoot          string        `env:"COPY_DIR_ROOT, default=/var/lib/skyhook"`
	ReapplyOnReboot      bool          `env:"REAPPLY_ON_REBOOT, default=false"`
	RuntimeRequiredTaint string        `env:"RUNTIME_REQUIRED_TAINT, default=nodewright.nvidia.com=runtime-required:NoSchedule"`
	AgentImage           string        `env:"AGENT_IMAGE, default=ghcr.io/nvidia/nodewright/agent:latest"` // TODO: pin a released agent version instead of :latest
	AgentLogRoot         string        `env:"AGENT_LOG_ROOT, default=/var/log/skyhook"`
	// NodeMetadataConfigMaps keeps one <nodewright>-<node>-metadata ConfigMap per node and mounts
	// it into package pods at /skyhook-package/node-metadata. Off, the operator writes and mounts
	// none, and deletes the ones it wrote before.
	NodeMetadataConfigMaps bool `env:"NODE_METADATA_CONFIGMAPS, default=false"`
	// MIGRATION-SHIM: transition-only for the skyhook.nvidia.com -> nodewright.nvidia.com
	// rename. LegacyCleanupDelay is how long after a Skyhook finishes migrating the
	// operator keeps its legacy skyhook.nvidia.com node state / pods / ConfigMap labels
	// around (a rollback window) before pruning them. 0 or less prunes immediately (no
	// rollback window). Remove with the legacy group at the removal release.
	LegacyCleanupDelay time.Duration `env:"LEGACY_CLEANUP_DELAY, default=24h"`
	// MIGRATION-SHIM: transition-only for the skyhook.nvidia.com -> nodewright.nvidia.com
	// rename. PublishLegacyMetrics keeps the deprecated skyhook_* metric series exported
	// alongside the current nodewright_* ones so existing dashboards and alerts survive
	// the rename. Setting it false halves the operator's exported series count at the
	// cost of breaking any consumer still querying the legacy names. Remove with the
	// legacy group at the removal release.
	PublishLegacyMetrics bool `env:"PUBLISH_LEGACY_METRICS, default=true"`

	// Embedded rather than a separate field so the Job knobs are one nameable unit for
	// JobReconciler while promotion keeps opts.JobStageTimeout resolving for the eight
	// builder functions that thread SkyhookOperatorOptions, and keeps the env names flat.
	JobOperatorOptions
}

// JobOperatorOptions are the knobs for package-stage Jobs, grouped so JobReconciler can take
// just these rather than the whole operator options struct. A sibling of
// WebhookControllerOptions in shape: per-controller options, parsed from the same flat env set.
type JobOperatorOptions struct {
	// JobTTLSucceeded / JobTTLFailed set ttlSecondsAfterFinished at completion time by
	// outcome so failure logs outlive success logs; JobStageTimeout is the default
	// per-attempt deadline for a package stage Job when the package sets no stageTimeout
	// (0 removes the time bound); JobBackoffLimit is how many *retries* a package stage gets
	// after its first attempt before its Job goes terminal, so the stage runs at most
	// JobBackoffLimit+1 times (0 means a single attempt, no retry). Exhausting the budget is
	// not by itself a timeout: the stage times out as erroring only if a retained attempt genuinely
	// failed, since attempts the kubelet refused to admit spend the budget without ever
	// running the package.
	JobTTLSucceeded time.Duration `env:"JOB_TTL_SUCCEEDED, default=1h"`
	JobTTLFailed    time.Duration `env:"JOB_TTL_FAILED, default=24h"`
	JobStageTimeout time.Duration `env:"JOB_STAGE_TIMEOUT, default=1h"`
	JobBackoffLimit int32         `env:"JOB_BACKOFF_LIMIT, default=3"`
}

func (o *SkyhookOperatorOptions) Validate() error {

	messages := make([]string, 0)
	if o.Namespace == "" {
		messages = append(messages, "namespace must be set")
	}
	if o.CopyDirRoot == "" {
		messages = append(messages, "copy dir root must be set")
	}
	if o.RuntimeRequiredTaint == "" {
		messages = append(messages, "runtime required taint must be set")
	}
	if o.MaxInterval < time.Minute {
		messages = append(messages, "max interval must be at least 1 minute")
	}

	// CopyDirRoot must start with /
	if !strings.HasPrefix(o.CopyDirRoot, "/") {
		messages = append(messages, "copy dir root must start with /")
	}

	// RuntimeRequiredTaint must be parsable and must not be a deletion
	add, delete, err := taints.ParseTaints([]string{o.RuntimeRequiredTaint})
	if err != nil {
		messages = append(messages, fmt.Sprintf("runtime required taint is invalid: %s", err.Error()))
	}
	if len(delete) > 0 {
		messages = append(messages, "runtime required taint must not be a deletion")
	}
	// Its key names the auto-taint marker, so a DNS-prefixed or over-long key would fail every
	// auto-taint write at runtime instead of here. chart/values.schema.json restates this rule
	// (with ParseTaints') as a pattern so helm rejects the value first; change both together.
	for _, taint := range add {
		if errs := validation.IsQualifiedName(autoTaintAnnotationKey(taint.Key)); len(errs) > 0 {
			messages = append(messages, fmt.Sprintf("runtime required taint key %q cannot name the %s annotation (use a key without a DNS prefix, at most 53 characters): %s",
				taint.Key, autoTaintAnnotationKey(taint.Key), strings.Join(errs, "; ")))
		}
	}

	if o.AgentImage == "" {
		messages = append(messages, "agent image must be set")
	}

	if !strings.Contains(o.AgentImage, ":") {
		messages = append(messages, "agent image must contain a tag")
	}

	if o.JobTTLSucceeded < time.Minute {
		messages = append(messages, "job ttl succeeded must be at least 1 minute")
	}

	if o.JobTTLFailed < time.Minute {
		messages = append(messages, "job ttl failed must be at least 1 minute")
	}

	// 0 disables the stage deadline; negatives are meaningless.
	if o.JobStageTimeout < 0 {
		messages = append(messages, "job stage timeout must be greater than or equal to 0")
	}

	// 0 gives a stage a single attempt with no retry; negatives are meaningless.
	if o.JobBackoffLimit < 0 {
		messages = append(messages, "job backoff limit must be greater than or equal to 0")
	}

	if len(messages) > 0 {
		return errors.New(strings.Join(messages, ", "))
	}

	return nil
}

// AgentVersion returns the image tag portion of AgentImage
func (o *SkyhookOperatorOptions) AgentVersion() string {
	parts := strings.Split(o.AgentImage, ":")
	return parts[len(parts)-1]
}

// GetRuntimeRequiredTaint returns the taint the operator APPLIES to nodes, which is
// always the configured one. Use GetRuntimeRequiredTaints for anything that has to
// recognise a taint already on a node.
func (o *SkyhookOperatorOptions) GetRuntimeRequiredTaint() corev1.Taint {
	to_add, _, _ := taints.ParseTaints([]string{o.RuntimeRequiredTaint})
	return to_add[0]
}

// GetRuntimeRequiredTaints returns every runtime-required taint the operator RECOGNISES:
// the configured one, plus the legacy skyhook.nvidia.com taint for the deprecation
// window. The legacy entry is dropped when it is the configured taint, so an operator
// still pinned to the old key does not see it twice.
func (o *SkyhookOperatorOptions) GetRuntimeRequiredTaints() []corev1.Taint {
	configured := o.GetRuntimeRequiredTaint()
	legacy, _, _ := taints.ParseTaints([]string{legacyRuntimeRequiredTaint})
	if configured.MatchTaint(&legacy[0]) {
		return []corev1.Taint{configured}
	}
	return []corev1.Taint{configured, legacy[0]}
}

func (o *SkyhookOperatorOptions) GetRuntimeRequiredTolerations() []corev1.Toleration {
	recognised := o.GetRuntimeRequiredTaints()
	tolerations := make([]corev1.Toleration, 0, len(recognised))
	for _, taint := range recognised {
		tolerations = append(tolerations, corev1.Toleration{
			Key:      taint.Key,
			Operator: corev1.TolerationOpEqual,
			Value:    taint.Value,
			Effect:   taint.Effect,
		})
	}
	return tolerations
}

// hasAnyTaint reports whether node carries any of ts.
func hasAnyTaint(node *corev1.Node, ts []corev1.Taint) bool {
	for i := range ts {
		if taints.TaintExists(node.Spec.Taints, &ts[i]) {
			return true
		}
	}
	return false
}

// force type checking against this interface
var _ reconcile.Reconciler = &SkyhookReconciler{}

func NewSkyhookReconciler(schema *runtime.Scheme, c client.Client, uncached client.Reader, recorder events.EventRecorder, opts SkyhookOperatorOptions) (*SkyhookReconciler, error) {

	err := opts.Validate()
	if err != nil {
		return nil, fmt.Errorf("invalid nodewright operator options: %w", err)
	}

	return &SkyhookReconciler{
		Client:   c,
		uncached: uncached,
		scheme:   schema,
		recorder: recorder,
		opts:     opts,
		dal:      dal.New(c),
	}, nil
}

// SkyhookReconciler reconciles a Skyhook object
type SkyhookReconciler struct {
	client.Client
	// uncached reads straight from the apiserver when a Node patch conflict requires the
	// mutation to be recomputed from current state, and for the package ConfigMap the config-hash
	// stamp is taken from. Nil falls back to the cached client, which is what the fake-client
	// tests use.
	uncached client.Reader
	scheme   *runtime.Scheme
	recorder events.EventRecorder
	opts     SkyhookOperatorOptions
	dal      dal.DAL
	// clock is where the reconciler reads the time, so specs can step it; nil is the real clock.
	clock clock.PassiveClock

	// evictionRefusals records, per node name, when a PodDisruptionBudget last refused an
	// eviction on that node, so DrainNode attempts at most once per drainBlockedEvictionInterval.
	// It is the one scoped exception to the rule against reconciler-owned state: losing it on
	// an operator restart or leader change only reverts to an immediate retry and never
	// changes an outcome, while persisting it would add a write to every blocked Node.
	//
	// The mutex is not load-bearing while MaxConcurrentReconciles is 1, which serialises every
	// pass; it keeps the map safe should that limit be raised, rather than depending on it
	// silently. Both fields are usable at their zero value.
	evictionRefusalsMu sync.Mutex
	evictionRefusals   map[string]time.Time
}

// SetupFieldIndexes registers the cache field indexes the reconcilers list by. Call it once per
// manager, before the manager starts.
func SetupFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &corev1.Pod{}, fieldSelectorNodeName, indexPodByNodeName); err != nil {
		return fmt.Errorf("register Pod field index %q: %w", fieldSelectorNodeName, err)
	}
	if err := indexer.IndexField(ctx, &corev1.Pod{}, indexPodJobUID, indexPodByJobUID); err != nil {
		return fmt.Errorf("register Pod field index %q: %w", indexPodJobUID, err)
	}
	if err := indexer.IndexField(ctx, &batchv1.Job{}, indexJobNode, indexJobByNode); err != nil {
		return fmt.Errorf("register Job field index %q: %w", indexJobNode, err)
	}
	return nil
}

func indexPodByNodeName(o client.Object) []string {
	pod, ok := o.(*corev1.Pod)
	if !ok {
		return nil
	}
	return []string{pod.Spec.NodeName}
}

func indexPodByJobUID(o client.Object) []string {
	if uid := o.GetLabels()[batchControllerUIDLabel]; uid != "" {
		return []string{uid}
	}
	return nil
}

func indexJobByNode(o client.Object) []string {
	if node := o.GetLabels()[jobNodeLabel]; node != "" {
		return []string{node}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SkyhookReconciler) SetupWithManager(mgr ctrl.Manager) error {

	globalHandler := &globalDelayHandler{
		logger: mgr.GetLogger(),
		dal:    dal.New(r.Client),
		delay:  globalReconcileDelay,
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named(globalReconcileName).
		WithOptions(controller.Options{
			// Only one heavy "grab the world" pass may run at a time: it is a
			// centralized scheduler reading across every SCR, Node and Pod, so
			// concurrent passes would race each other's writes. This makes the
			// global key the single in-flight reconcile.
			MaxConcurrentReconciles: 1,
		}).
		// Heavy path: Skyhook and Node events collapse onto the global key.
		Watches(
			&v1alpha1.NodeWright{},
			globalHandler,
		).
		Watches(
			&corev1.Node{},
			globalHandler,
		).
		// Pod and Job events are not watched here: PodReconciler and JobReconciler own them
		// on their own watches and workqueues, and the node-state writes they make are
		// themselves Node events that reach the heavy pass above.
		Complete(r)
}

// CRD Permissions
//+kubebuilder:rbac:groups=skyhook.nvidia.com,resources=skyhooks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=skyhook.nvidia.com,resources=skyhooks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=skyhook.nvidia.com,resources=skyhooks/finalizers,verbs=update
//+kubebuilder:rbac:groups=skyhook.nvidia.com,resources=deploymentpolicies,verbs=get;list;watch

// core permissions
//+kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;update;patch;watch
//+kubebuilder:rbac:groups=core,resources=nodes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=core,resources=pods/eviction,verbs=create
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// The event recorder writes via the events.k8s.io/v1 API (client-go tools/events,
// wired through mgr.GetEventRecorder), so the core rule above is not sufficient on
// its own — without this rule every recorded event is rejected as forbidden.
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// Cluster-wide to match the cluster-wide ConfigMap informer in main.go; the two must move
// together, since a cluster-wide informer under a namespaced Role is rejected at LIST/WATCH.
// Both are candidates for namespacing (see the note at the cache options), held back pending
// the e2e/core investigation.
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete

// Package stages run as batch/v1 Jobs. Jobs are namespace-scoped rather than cluster-wide: every
// Job the operator touches lives in its own namespace (the informer is scoped there in main.go,
// and every list passes client.InNamespace). controller-gen requires a literal namespace, so this
// uses the same `system` placeholder as the rest of config/: the kustomize namespace transformer
// rewrites it, and the chart templates .Release.Namespace.
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete,namespace=system

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.16.3/pkg/reconcile
func (r *SkyhookReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Migration safety interlock: while any legacy skyhook.nvidia.com Skyhook is still
	// mid-rollout, hold this NodeWright reconcile and requeue rather than take over a
	// node the pre-rename operator may still be mutating. Clears once the legacy
	// Skyhooks read complete; fresh clusters and post-migration installs never hold.
	if hold := r.legacyMigrationHold(ctx); hold != nil {
		return *hold, nil
	}

	// get all skyhooks (SCR)
	skyhooks, err := r.dal.GetSkyhooks(ctx)
	if err != nil {
		// error, going to requeue and backoff
		logger.Error(err, "error getting nodewrights")
		return ctrl.Result{}, err
	}

	// if there are no skyhooks, so actually nothing to do, so don't requeue
	if skyhooks == nil || len(skyhooks.Items) == 0 {
		return ctrl.Result{}, r.removeNodeStatusLabels(ctx)
	}

	// get all nodes
	nodes, err := r.dal.GetNodes(ctx)
	if err != nil {
		// error, going to requeue and backoff
		logger.Error(err, "error getting nodes")
		return ctrl.Result{}, err
	}

	// if no nodes, well not work to do either
	if nodes == nil || len(nodes.Items) == 0 {
		// no nodes, so nothing to do
		return ctrl.Result{}, nil
	}

	// get all deployment policies
	deploymentPolicies, err := r.dal.GetDeploymentPolicies(ctx)
	if err != nil {
		logger.Error(err, "error getting deployment policies")
		return ctrl.Result{}, err
	}

	// TODO: this build state could error in a lot of ways, and I think we might want to move towards partial state
	// mean if we cant get on SCR state, great, process that one and error

	// BUILD cluster state from all skyhooks, and all nodes
	// this filters and pairs up nodes to skyhooks, also provides help methods for introspection and mutation
	clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
	if err != nil {
		// error, going to requeue and backoff
		logger.Error(err, "error building cluster state")
		return ctrl.Result{}, err
	}

	r.pruneEvictionRefusals(clusterState)

	// Auto-taint new nodes first: a pass that tainted any requeues, so the rest of the work runs on
	// nodes that carry the taint.
	tainted, retryPending, clusterState, err := r.autoTaintNewNodes(ctx, clusterState, skyhooks, nodes, deploymentPolicies)
	if yes, result, err := shouldReturn(tainted, err); yes {
		return result, err
	}

	if yes, result, err := shouldReturn(r.HandleMigrations(ctx, clusterState)); yes {
		return result, err
	}

	errs := make([]error, 0)

	// Reboot bookkeeping that could not be written is not a reason to stop the pass: the nodes it
	// concerns are left out of selection below and retried soon, as with a node that could not be
	// auto-tainted. Returned, the failure would replace the pass's own requeue with the error
	// backoff. Without an error, a reset that landed requeues so the next pass runs on the
	// persisted state. With one, the pass goes on and holds the reset nodes as well.
	rebooted, rebootPending, unreset, err := r.TrackReboots(ctx, clusterState)
	if err != nil {
		logger.Error(err, "reboot tracking could not persist; continuing the pass without the affected nodes", "nodes", rebootPending)
		retryPending = true
	} else if rebooted {
		return ctrl.Result{RequeueAfter: time.Second * 2}, nil
	}
	retryPending = retryPending || len(rebootPending) > 0

	// node picker is for selecting nodes to do work, tries maintain a prior of nodes between SCRs
	nodePicker := NewNodePicker(logger, r.opts.GetRuntimeRequiredTolerations())
	// A node whose reboot is pending keeps its pre-reboot state until the reset lands, so running its
	// next stage would build on progress the reboot may have undone. The auto-tainting NodeWright still
	// reads complete there, so without this a lower-priority one would re-apply ahead of it, ungated.
	nodePicker.Exclude(rebootPending)

	var result *ctrl.Result

	for _, skyhook := range clusterState.skyhooks {
		if err := r.refreshSkyhookConditions(ctx, clusterState, skyhook); err != nil {
			return ctrl.Result{RequeueAfter: time.Second * 2}, err
		}

		if yes, result, err := shouldReturn(r.HandleFinalizer(ctx, skyhook, clusterState)); yes {
			return result, err
		}

		if skyhook.IsPaused() {
			if yes, result, err := shouldReturn(r.ReportState(ctx, clusterState, skyhook)); yes {
				return result, err
			}
			if err := r.suspendUnfinishedJobs(ctx, skyhook); err != nil {
				return ctrl.Result{RequeueAfter: time.Second * 2}, fmt.Errorf("suspending jobs for paused skyhook %s: %w", skyhook.GetSkyhook().Name, err)
			}
			if yes, result, err := shouldReturn(r.UpdatePauseStatus(ctx, clusterState, skyhook)); yes {
				return result, err
			}
			continue
		}

		if yes, pendingSync, result, err := r.validateAndUpsertSkyhookData(ctx, skyhook, clusterState); yes {
			return result, err
		} else if pendingSync {
			retryPending = true
		}

		// Resume: validation above invalidated any Job whose spec changed while paused; now clear
		// suspend on the survivors. Ordered after validation so no stale-spec attempt launches first.
		//
		// A disabled Skyhook is skipped inside resumeSuspendedJobs; see there for why.
		if err := r.resumeSuspendedJobs(ctx, skyhook, clusterState.rebootCleanupPending[skyhook.GetSkyhook().Name]); err != nil {
			return ctrl.Result{RequeueAfter: time.Second * 2}, fmt.Errorf("resuming suspended jobs for skyhook %s: %w", skyhook.GetSkyhook().Name, err)
		}

		if yes, result, err := shouldReturn(r.introspectAndPersistSkyhook(ctx, clusterState, skyhook)); yes {
			return result, err
		}

		_, err := HandleVersionChange(skyhook)
		if err != nil {
			return ctrl.Result{RequeueAfter: time.Second * 2}, fmt.Errorf("error getting packages to uninstall: %w", err)
		}
	}

	// Process all non-complete, non-disabled skyhooks (in priority order)
	// Each skyhook is processed only for nodes that are ready (all higher-priority skyhooks complete on that node)
	// This enables per-node priority ordering: nodes can progress independently
	result, err = r.processSkyhooksPerNode(ctx, clusterState, nodePicker, logger)
	if err != nil {
		errs = append(errs, err)
	}

	// The full node list on purpose: the stale runtimeRequiredCordon cleanup also covers nodes no
	// NodeWright selects any more, and a node left out of this pass is new, so it has nothing to clean.
	// A node whose reboot reset did not land still reads complete in memory, so its taint, re-applied
	// by TrackReboots, must not be removed on that reading. The node status labels take the same
	// list, so a node no NodeWright selects any more loses its status label. They skip every node
	// whose reboot handling has not landed, whatever NodeWright it is for, since a status published
	// from such a reading, or a bootstrapped marker set on it, would not be true of the node.
	err = errors.Join(
		r.HandleRuntimeRequired(ctx, clusterState, nodes, unreset),
		r.HandleNodeStatusLabels(ctx, clusterState, nodes, slices.Concat(rebootPending, unreset)),
	)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		err := utilerrors.NewAggregate(errs)
		return ctrl.Result{}, err
	}

	return reconcileResult(result, retryPending, r.opts.MaxInterval), nil
}

// reconcileResult picks the requeue for a completed reconcile pass. Active work
// supplies its own (shorter) result, which is returned untouched. When the pass is
// otherwise idle but left something to retry (retryPending), retry after
// pendingRetryInterval instead of the much longer maxInterval. Otherwise fall back
// to maxInterval.
func reconcileResult(result *ctrl.Result, retryPending bool, maxInterval time.Duration) ctrl.Result {
	if result != nil {
		return *result
	}
	if retryPending {
		return ctrl.Result{RequeueAfter: pendingRetryInterval}
	}
	return ctrl.Result{RequeueAfter: maxInterval}
}

// A config-only edit leaves the package version and completed node state intact.
func (r *SkyhookReconciler) configUpdatePending(ctx context.Context, skyhook SkyhookNodes) (bool, error) {
	nw := skyhook.GetSkyhook()
	hasConfig := false
	for _, pkg := range nw.Spec.Packages {
		if len(pkg.ConfigMap) == 0 {
			continue
		}
		// A finished uninstall leaves the ConfigMap behind with no nodes to reset.
		if pkg.IsUninstalling() && !slices.ContainsFunc(skyhook.GetNodes(), func(node wrapper.SkyhookNode) bool {
			_, found := node.PackageStatus(pkg.GetUniqueName())
			return found
		}) {
			continue
		}
		hasConfig = true
		key := client.ObjectKey{Namespace: r.opts.Namespace, Name: packageConfigMapName(nw.Name, pkg.Name, pkg.Version)}
		var cm corev1.ConfigMap
		if err := r.Get(ctx, key, &cm); err != nil {
			if apierrors.IsNotFound(err) {
				continue // A missing ConfigMap is created without resetting nodes.
			}
			return false, fmt.Errorf("reading package ConfigMap %s for Ready: %w", key, err)
		}
		if !maps.Equal(cm.Data, pkg.ConfigMap) {
			return true, nil
		}
	}
	ready := meta.FindStatusCondition(nw.Status.Conditions, wrapper.SkyhookConditionReady)
	if !hasConfig || skyhook.IsPaused() || (ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == nw.Generation) {
		return false, nil
	}

	// The ConfigMap cache can observe the update before the node cache sees
	// the reset. Every completed node is reset before the ConfigMap is written,
	// so check one selected node when transitioning to Ready.
	nodes := skyhook.GetNodes()
	if len(nodes) == 0 {
		return false, nil
	}
	cached := nodes[0].GetNode()
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))
	readCtx, cancel := context.WithTimeout(ctx, readyNodeReadTimeout)
	defer cancel()
	if err := uncachedReader(r.uncached, r.Client).Get(readCtx, client.ObjectKeyFromObject(cached), live); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("checking node %s for Ready: %w", cached.Name, err)
	}
	key := nodeStateAnnotationKey(nw.Name)
	return live.Annotations[key] != cached.Annotations[key], nil
}

// refreshSkyhookConditions updates and persists the per-Skyhook conditions
// that have to stay accurate regardless of pause / disable / delete state:
//
//   - NodeStateMalformed surfaces unreadable nodeState annotations BEFORE
//     any handler that reads node.State() runs and aborts on parse errors.
//   - DependencyGraphInvalid explains invalid dependencies on resources admitted
//     before graph validation was tightened, even when no nodes match.
//   - Blocked + UninstallInProgress + UninstallFailed mirror node state so
//     paused or disabled Skyhooks (which short-circuit
//     processSkyhooksPerNode) still get current conditions, and so
//     HandleFinalizer's deletion-gating logic stays focused on its own
//     concern instead of duplicating condition-mirroring work.
//
// UpdateBlockedCondition / UpdateUninstallConditions are tolerant to
// per-node state read errors — they skip unreadable nodes and let
// UpdateNodeStateMalformedCondition (set above) be the user-visible signal.
// This keeps HandleFinalizer's malformed-state branch reachable so its
// DeletionBlocked condition + Warning event fire on CR deletion.
func (r *SkyhookReconciler) refreshSkyhookConditions(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes) error {
	nodeWright := skyhook.GetSkyhook()
	if skyhook.IsComplete() {
		pending, err := r.configUpdatePending(ctx, skyhook)
		if err != nil {
			return err
		}
		nodeWright.ConfigUpdatePending = pending
	}
	dependencyGraph, graphErr := nodeWright.Spec.BuildGraph()
	if graphErr == nil {
		graphErr = dependencyGraph.Valid()
	}
	if graphErr != nil {
		message := graphErr.Error()
		// Cap large cycle diagnostics; the CRD itself allows up to 32768 characters.
		const messageLimit = 4096
		if len(message) > messageLimit {
			message = fmt.Sprintf("%.*s...", messageLimit-3, message)
		}
		wrapper.AddSkyhookCondition(nodeWright, metav1.Condition{
			Type:               wrapper.SkyhookConditionDependencyGraphInvalid,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: nodeWright.Generation,
			Reason:             "InvalidDependencies",
			Message:            message,
		})
	} else {
		wrapper.RemoveSkyhookConditionTypes(nodeWright, wrapper.SkyhookConditionDependencyGraphInvalid)
	}
	skyhook.UpdateNodeStateMalformedCondition()
	if _, saveErrs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook); len(saveErrs) > 0 {
		return utilerrors.NewAggregate(saveErrs)
	}
	if err := skyhook.UpdateBlockedCondition(); err != nil {
		return fmt.Errorf("error updating blocked condition: %w", err)
	}
	// DrainBlocked (PDB/unmanaged-pod/emptyDir drain blockers). Distinct from the
	// NonInterruptPodsRunning-flavored Blocked condition r.updateDrainBlockedCondition
	// below maintains — same name prefix, different condition type. Rebuilt from
	// persisted per-node state so it stays correct on paused/disabled/complete/error
	// passes; see cluster_state_v2.go's UpdateDrainBlockedCondition.
	skyhook.UpdateDrainBlockedCondition(ctx, log.FromContext(ctx))
	if err := r.updateDrainBlockedCondition(ctx, skyhook); err != nil {
		return fmt.Errorf("error updating drain blocked condition: %w", err)
	}
	if err := skyhook.UpdateUninstallConditions(); err != nil {
		return fmt.Errorf("error updating uninstall conditions: %w", err)
	}
	if err := r.updateImagePullFailedCondition(ctx, skyhook); err != nil {
		return fmt.Errorf("error updating image pull failed condition: %w", err)
	}
	return nil
}

// updateImagePullFailedCondition sets ImagePullFailed while any of this NodeWright's package pods
// has been waiting on a failed image pull past imagePullGracePeriod, and clears it once none is.
// It is rebuilt from the pods on every pass, so a pull that recovers clears it without any other
// writer. The pull failure is not recorded in node or package state, which other code reads as
// "this stage failed"; see imagePullFailure.
func (r *SkyhookReconciler) updateImagePullFailedCondition(ctx context.Context, skyhook SkyhookNodes) error {
	nodeWright := skyhook.GetSkyhook()
	pods, err := r.dal.GetPods(ctx, client.InNamespace(r.opts.Namespace), client.MatchingLabels{nameLabel: nodeWright.Name})
	if err != nil {
		return fmt.Errorf("listing package pods for nodewright [%s]: %w", nodeWright.Name, err)
	}

	// One failing pod stands for each node, the one with the lowest package name. Pods come back
	// in no fixed order and a node usually has several failing at once, so anything else would
	// rewrite the message, and with it the NodeWright's status, on passes where nothing changed.
	type pullFailure struct {
		pkg, pod string
		pull     imagePullStatus
	}
	failures := map[string]pullFailure{}
	now := time.Now()
	// GetPods returns nil, not an empty list, when the NodeWright has no pods.
	for i := 0; pods != nil && i < len(pods.Items); i++ {
		pull, failed := imagePullFailedPastGrace(&pods.Items[i], now)
		if !failed {
			continue
		}
		candidate := pullFailure{pkg: pods.Items[i].Labels[packageAnnotationKey], pod: pods.Items[i].Name, pull: pull}
		node := pods.Items[i].Spec.NodeName
		if current, ok := failures[node]; !ok || candidate.pkg < current.pkg || (candidate.pkg == current.pkg && candidate.pod < current.pod) {
			failures[node] = candidate
		}
	}

	if len(failures) == 0 {
		wrapper.RemoveSkyhookConditionTypes(nodeWright, wrapper.SkyhookConditionImagePullFailed)
		return nil
	}

	nodeNames := make([]string, 0, len(failures))
	for name := range failures {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)

	// Only the first node's detail is spelled out so the message stays bounded however many nodes fail.
	// The kubelet's reason and message are left out of the condition: they change on every retry
	// (ErrImagePull, then ImagePullBackOff), which would make it a status write each time. They go
	// in the event instead, which is written once.
	first := failures[nodeNames[0]]
	nodeLabel := "node"
	if len(nodeNames) > 1 {
		nodeLabel = "nodes"
	}
	message := fmt.Sprintf("%d %s cannot pull a package image%s; first: package [%s] container [%s]. The kubelet keeps retrying.",
		len(nodeNames), nodeLabel, wrapper.FormatNodeList(nodeNames), first.pkg, first.pull.container)

	existing := meta.FindStatusCondition(nodeWright.Status.Conditions, wrapper.SkyhookConditionImagePullFailed)
	if existing == nil {
		r.recorder.Eventf(nodeWright.NodeWright, nil, corev1.EventTypeWarning, EventsReasonSkyhookApply, "ImagePullFailed",
			"cannot pull a package image on %d %s%s; first: package [%s] container [%s] %s: %s",
			len(nodeNames), nodeLabel, wrapper.FormatNodeList(nodeNames), first.pkg, first.pull.container, first.pull.reason, first.pull.message)
	}

	changed := wrapper.AddSkyhookCondition(nodeWright, metav1.Condition{
		Type:               wrapper.SkyhookConditionImagePullFailed,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: nodeWright.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             "ImagePullFailed",
		Message:            message,
	})
	if changed && len(nodeNames) > wrapper.ReadyConditionNodeListLimit {
		log.FromContext(ctx).V(1).Info("ImagePullFailed condition message truncated", "nodewright", nodeWright.Name, "nodes", nodeNames)
	}
	return nil
}

// nodeNeedsInterruptDrain reports whether the node has a package with an interrupt that is
// currently at the pre-drain apply or uninstall stage, matching ProcessInterrupt's entry gate.
// It considers the packages packagesToRun selects, as RunSkyhookPackages does, with
// uninstallCandidates standing in for the toUninstall HandleUninstallRequests returns.
//
// It returns an error when it cannot tell, which callers must not read as "no drain needed".
// State is read first: IsComplete, RunNext and NextStage answer from the wrapper's cached
// copy, which is empty when the annotation does not parse, so they would describe a node on
// which nothing has run yet.
func nodeNeedsInterruptDrain(node wrapper.SkyhookNode, toUninstall []*v1alpha1.Package, beingDeleted bool) (bool, error) {
	if _, err := node.State(); err != nil {
		return false, fmt.Errorf("reading node state: %w", err)
	}
	// Invalid graphs cannot dispatch interrupt work, so their recorded drain blockers are stale.
	if wrapper.HasTrueSkyhookCondition(node.GetSkyhook(), wrapper.SkyhookConditionDependencyGraphInvalid) {
		return false, nil
	}
	if node.IsComplete() {
		return false, nil
	}
	toRun, err := packagesToRun(node, toUninstall, beingDeleted)
	if err != nil {
		return false, err
	}
	for _, pkg := range toRun {
		if !node.HasInterrupt(*pkg) {
			continue
		}
		// The same gate as ProcessInterrupt's, StageApply default included. NextStage returns
		// nil for a package in its uninstall cycle, so uninstalls reach the gate through that
		// default; NextStage never returns StageUninstall, so that arm is defensive.
		stage := v1alpha1.StageApply
		if nextStage := node.NextStage(pkg); nextStage != nil {
			stage = *nextStage
		}
		if stage == v1alpha1.StageApply || stage == v1alpha1.StageUninstall {
			return true, nil
		}
	}
	return false, nil
}

// packagesToRun returns the packages RunSkyhookPackages hands ProcessInterrupt for the node
// this pass, uninstalls first: toUninstall narrowed by filterUninstallForNode, less this
// node's completed uninstall-interrupt entries, then RunNext's packages as
// filterApplicablePackages filters them. nodeNeedsInterruptDrain selects through it too, so
// the packages a node drains for and the ones it is judged to wait on cannot drift apart.
//
// HandleUninstallRequests removes the completed uninstall-interrupt entries before
// RunSkyhookPackages gets here, so leaving them out matters only to nodeNeedsInterruptDrain,
// which may run on state that still holds them.
//
// A State error is returned rather than read as empty state: IsUninstallCycleInProgress is
// nil-safe, so empty state would let an apply through on a node that may be mid-uninstall.
func packagesToRun(node wrapper.SkyhookNode, toUninstall []*v1alpha1.Package, beingDeleted bool) ([]*v1alpha1.Package, error) {
	nodeState, err := node.State()
	if err != nil {
		return nil, fmt.Errorf("reading node state: %w", err)
	}
	next, err := node.RunNext()
	if err != nil {
		return nil, fmt.Errorf("getting next packages to run: %w", err)
	}
	toRun := make([]*v1alpha1.Package, 0, len(toUninstall)+len(next))
	for _, pkg := range filterUninstallForNode(toUninstall, nodeState) {
		if status := nodeState[pkg.GetUniqueName()]; status.Stage == v1alpha1.StageUninstallInterrupt && status.State == v1alpha1.StateComplete {
			continue
		}
		toRun = append(toRun, pkg)
	}
	return append(toRun, filterApplicablePackages(next, nodeState, beingDeleted)...), nil
}

// uninstallCandidates returns the spec packages in their uninstall cycle on any of the
// NodeWright's nodes — at StageUninstall, or at StageUninstallInterrupt and not yet complete.
// That is the toUninstall HandleUninstallRequests returns once it has started a pass's
// uninstalls, read without calling it: it also starts uninstalls and drops finished ones.
//
// The set is deliberately not per node. RunSkyhookPackages narrows it to each node only by
// presence in that node's state, so a node still drains for a package another node is
// uninstalling even after its own uninstall of it was cancelled. A node whose state cannot be
// read is skipped; nodeNeedsInterruptDrain returns an error for that node itself.
func uninstallCandidates(skyhook SkyhookNodes) []*v1alpha1.Package {
	candidates := make([]*v1alpha1.Package, 0)
	for _, node := range skyhook.GetNodes() {
		nodeState, err := node.State()
		if err != nil {
			continue
		}
		for _, pkg := range skyhook.GetSkyhook().Spec.Packages {
			status, found := nodeState[pkg.GetUniqueName()]
			if !found {
				continue
			}
			if status.Stage == v1alpha1.StageUninstall ||
				(status.Stage == v1alpha1.StageUninstallInterrupt && status.State != v1alpha1.StateComplete) {
				candidates = appendIfNotPresent(candidates, &pkg)
			}
		}
	}
	return candidates
}

// updateDrainBlockedCondition aggregates non-interrupt pod blocking state across all in-scope
// nodes once per reconcile pass. It updates the NodeWright-level Blocked condition and emits a
// Warning event on the NodeWright only on a genuine transition from unblocked to blocked.
func (r *SkyhookReconciler) updateDrainBlockedCondition(ctx context.Context, skyhook SkyhookNodes) error {
	logger := log.FromContext(ctx)

	selector, err := metav1.LabelSelectorAsSelector(&skyhook.GetSkyhook().Spec.PodNonInterruptLabels)
	if err != nil {
		return fmt.Errorf("error creating selector: %w", err)
	}
	if selector.Empty() {
		wrapper.RemoveSkyhookConditionTypeAndReason(skyhook.GetSkyhook(), wrapper.SkyhookConditionBlocked, wrapper.SkyhookReasonNonInterruptPodsRunning)
		return nil
	}

	// Defer NonInterruptPodsRunning if another Blocked reason (e.g. DependencyUninstalled)
	// currently holds the single Blocked condition slot on the NodeWright.
	existing := meta.FindStatusCondition(skyhook.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
	if existing != nil && existing.Reason != wrapper.SkyhookReasonNonInterruptPodsRunning {
		return nil
	}

	beingDeleted := !skyhook.GetSkyhook().DeletionTimestamp.IsZero()
	toUninstall := uninstallCandidates(skyhook)
	var blockedNodes []string
	for _, node := range skyhook.GetNodes() {
		needsDrain, err := nodeNeedsInterruptDrain(node, toUninstall, beingDeleted)
		if err != nil {
			// Skipped rather than returned: returning would end refreshSkyhookConditions before
			// HandleFinalizer's malformed-state branch runs.
			logger.Error(err, "error deciding whether node waits on an interrupt drain", "node", node.GetNode().Name, "nodewright", skyhook.GetSkyhook().Name)
			continue
		}
		if !needsDrain {
			continue
		}

		hasWork, _, err := r.HasNonInterruptWork(ctx, node)
		if err != nil {
			return fmt.Errorf("checking non-interrupt work for node [%s]: %w", node.GetNode().Name, err)
		}
		if hasWork {
			blockedNodes = append(blockedNodes, node.GetNode().Name)
		}
	}

	if len(blockedNodes) > 0 {
		sort.Strings(blockedNodes)

		nodeLabel := "node"
		if len(blockedNodes) > 1 {
			nodeLabel = "nodes"
		}
		message := fmt.Sprintf("%d %s blocked by non-interrupt pods%s. Waiting.",
			len(blockedNodes),
			nodeLabel,
			wrapper.FormatNodeList(blockedNodes),
		)

		if existing == nil {
			r.recorder.Eventf(skyhook.GetSkyhook().NodeWright, nil, corev1.EventTypeWarning, EventsReasonSkyhookDrain, wrapper.SkyhookReasonNonInterruptPodsRunning,
				"drain blocked by non-interrupt pods on %d %s%s",
				len(blockedNodes),
				nodeLabel,
				wrapper.FormatNodeList(blockedNodes),
			)
		}

		changed := wrapper.AddSkyhookCondition(skyhook.GetSkyhook(), metav1.Condition{
			Type:               wrapper.SkyhookConditionBlocked,
			Status:             metav1.ConditionTrue,
			Reason:             wrapper.SkyhookReasonNonInterruptPodsRunning,
			Message:            message,
			ObservedGeneration: skyhook.GetSkyhook().Generation,
			LastTransitionTime: metav1.Now(),
		})
		if changed && len(blockedNodes) > wrapper.ReadyConditionNodeListLimit {
			logger.V(1).Info("Condition message truncated for non-interrupt pods", "nodewright", skyhook.GetSkyhook().Name, "nodes", blockedNodes)
		}
	} else if existing != nil && existing.Reason == wrapper.SkyhookReasonNonInterruptPodsRunning {
		wrapper.RemoveSkyhookConditionTypeAndReason(skyhook.GetSkyhook(), wrapper.SkyhookConditionBlocked, wrapper.SkyhookReasonNonInterruptPodsRunning)
	}

	return nil
}

// processSkyhooksPerNode processes all skyhooks for nodes that are ready (per-node priority ordering).
// A node is ready for a skyhook if all higher-priority skyhooks are complete on that specific node.
func (r *SkyhookReconciler) processSkyhooksPerNode(ctx context.Context, clusterState *clusterState, nodePicker *NodePicker, logger logr.Logger) (*ctrl.Result, error) {
	var result *ctrl.Result
	var errs []error

	for _, skyhook := range clusterState.skyhooks {
		if skyhook.IsDisabled() || skyhook.IsPaused() ||
			wrapper.HasTrueSkyhookCondition(skyhook.GetSkyhook(), wrapper.SkyhookConditionDependencyGraphInvalid) {
			continue
		}
		hasWork, err := skyhook.HasUninstallWork()
		if err != nil {
			errs = append(errs, fmt.Errorf("error checking uninstall work for nodewright %s: %w", skyhook.GetSkyhook().Name, err))
			continue
		}
		if skyhook.IsComplete() && !hasWork {
			continue
		}

		// Check if any nodes are ready for this skyhook
		ready, err := hasReadyNodesForSkyhook(skyhook, clusterState.skyhooks)
		if err != nil {
			errs = append(errs, fmt.Errorf("error checking ready nodes for nodewright %s: %w", skyhook.GetSkyhook().Name, err))
			continue
		}
		if !ready {
			continue
		}

		res, err := r.RunSkyhookPackages(ctx, clusterState, nodePicker, skyhook)
		if err != nil {
			logger.Error(err, "error processing nodewright", "nodewright", skyhook.GetSkyhook().Name)
			errs = append(errs, err)
		}
		result = soonerRequeue(result, res)
	}

	if len(errs) > 0 {
		return result, utilerrors.NewAggregate(errs)
	}
	return result, nil
}

// soonerRequeue folds one NodeWright's result into the pass result, keeping whichever
// requeues sooner so the pass result does not depend on the order NodeWrights are
// processed in. A nil result carries no requeue of its own and is ignored. A result with
// no RequeueAfter asks for no timed requeue, so it never displaces one that has.
func soonerRequeue(current, next *ctrl.Result) *ctrl.Result {
	if next == nil {
		return current
	}
	if current == nil {
		return next
	}
	if next.RequeueAfter <= 0 {
		return current
	}
	if current.RequeueAfter <= 0 || next.RequeueAfter < current.RequeueAfter {
		return next
	}
	return current
}

// hasReadyNodesForSkyhook checks if any nodes are ready to process this skyhook.
// A node is ready if it's not complete and all higher-priority skyhooks are complete on that node.
func hasReadyNodesForSkyhook(skyhook SkyhookNodes, allSkyhooks []SkyhookNodes) (bool, error) {
	pendingUninstall, err := skyhook.HasUninstallWork()
	if err != nil {
		return false, err
	}
	for _, node := range skyhook.GetNodes() {
		if node.IsComplete() && !pendingUninstall {
			continue
		}
		if IsNodeReadyForSkyhook(node.GetNode().Name, skyhook, allSkyhooks) {
			return true, nil
		}
	}
	return false, nil
}

// introspectSkyhook runs IntrospectSkyhook with what the NodeWright's package Jobs say.
func (r *SkyhookReconciler) introspectSkyhook(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes) (bool, error) {
	jobs, err := r.listPackageJobs(ctx, skyhook.GetSkyhook())
	if err != nil {
		return false, fmt.Errorf("introspecting node status: %w", err)
	}
	return IntrospectSkyhook(skyhook, clusterState.skyhooks, r.opts.GetRuntimeRequiredTolerations(), jobs, log.FromContext(ctx)), nil
}

// introspectAndPersistSkyhook introspects the NodeWright, then reports and saves state.
// Status-only bookkeeping is persisted without forcing an early requeue.
func (r *SkyhookReconciler) introspectAndPersistSkyhook(
	ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes,
) (bool, error) {
	changed, err := r.introspectSkyhook(ctx, clusterState, skyhook)
	if err != nil {
		return false, err
	}

	skyhook.ReportState()
	if !changed && !skyhook.GetSkyhook().Updated {
		return false, nil
	}

	_, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook)
	if len(errs) > 0 {
		return false, utilerrors.NewAggregate(errs)
	}
	return changed, nil
}

func shouldReturn(updates bool, err error) (bool, ctrl.Result, error) {
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if updates {
		return true, ctrl.Result{RequeueAfter: time.Second * 2}, nil
	}
	return false, ctrl.Result{}, nil
}

func (r *SkyhookReconciler) HandleMigrations(ctx context.Context, clusterState *clusterState) (bool, error) {

	updates := false

	if version.VERSION == "" {
		// this means the binary was complied without version information
		return false, nil
	}

	logger := log.FromContext(ctx)
	errs := make([]error, 0)
	for _, skyhook := range clusterState.skyhooks {

		err := skyhook.Migrate(logger)
		if err != nil {
			return false, fmt.Errorf("error migrating nodewright [%s]: %w", skyhook.GetSkyhook().Name, err)
		}

		// Let existing cyclic resources reach condition refresh and deletion cleanup.
		// Next still rejects their graph before any packages can be scheduled.
		if err := skyhook.GetSkyhook().NodeWright.Validate(); err != nil && !errors.Is(err, graph.ErrDependencyCycle) {
			return false, fmt.Errorf("error validating nodewright [%s]: %w", skyhook.GetSkyhook().Name, err)
		}

		// MIGRATION-SHIM: rollback-safe legacy cleanup. skyhook.Migrate above adopts
		// legacy node state ADDITIVELY (keeps the skyhook.nvidia.com keys). We only
		// prune those legacy keys/pods/labels once the rollback window has elapsed,
		// tracked by the legacy-migrated-at stamp on the NodeWright. See
		// docs/plans/2026-07-20-legacy-cleanup-ttl-design.md.
		nw := skyhook.GetSkyhook().NodeWright
		prune := legacyCleanupShouldPrune(nw.GetAnnotations()[legacyMigratedAtAnnotation], r.opts.LegacyCleanupDelay, time.Now())

		if prune {
			for _, node := range skyhook.GetNodes() {
				node.PruneLegacyMetadata()
			}
		}

		for _, node := range skyhook.GetNodes() {
			if node.Changed() {
				err := r.Status().Patch(ctx, node.GetNode(), client.MergeFrom(clusterState.tracker.GetOriginal(node.GetNode())))
				if err != nil {
					errs = append(errs, fmt.Errorf("error patching node [%s]: %w", node.GetNode().Name, err))
				}

				// Deliberately NOT optimistic-locked. The pass patches every node from one
				// whole-world snapshot, so a conflict cannot be retried in place: the state the
				// patch was computed from is already stale. Gating it produced a conflict storm
				// in e2e (0 -> 156 conflicts on one lifecycle run) where the pass never
				// converged. JobReconciler's own writes are locked and retried instead, since a
				// single object can be re-read cheaply.
				err = r.Patch(ctx, node.GetNode(), client.MergeFrom(clusterState.tracker.GetOriginal(node.GetNode())))
				if err != nil {
					errs = append(errs, fmt.Errorf("error patching node [%s]: %w", node.GetNode().Name, err))
				}
				updates = true
			}
		}

		// Converge (add nodewright labels, keep legacy pods) or prune (delete legacy
		// pods, drop legacy labels) the workloads the pre-rename operator created under
		// the legacy skyhook.nvidia.com labels.
		hadLegacyWorkloads, workloadsChanged, err := r.reconcileLegacyLabeledWorkloads(ctx, nw, prune)
		if err != nil {
			return false, fmt.Errorf("error reconciling legacy-labeled workloads for nodewright [%s]: %w", skyhook.GetSkyhook().Name, err)
		}
		if workloadsChanged {
			updates = true
		}

		if skyhook.GetSkyhook().Updated {
			statusPatch := client.MergeFrom(clusterState.tracker.GetOriginal(skyhook.GetSkyhook().NodeWright))
			if err = r.patchNodeWrightStatus(ctx, skyhook.GetSkyhook().NodeWright, statusPatch); err != nil {
				return false, fmt.Errorf("error patching during migration nodewright status [%s]: %w", skyhook.GetSkyhook().Name, err)
			}

			// SaveNodesAndSkyhook writes only the status subresource; the version annotation lives on
			// the main object, so it is patched here from a fresh copy.

			// because of conflict issues (409) we need to do things a bit differently here.
			// We might be able to use server side apply in the future, but for now we need to do this
			// https://kubernetes.io/docs/reference/using-api/server-side-apply/
			// https://github.com/kubernetes-sigs/controller-runtime/issues/347

			// work around for now is to grab a new copy of the object, and then patch it

			newskyhook, err := r.dal.GetSkyhook(ctx, skyhook.GetSkyhook().Name)
			if err != nil {
				return false, fmt.Errorf("error getting nodewright to migrate [%s]: %w", skyhook.GetSkyhook().Name, err)
			}
			newPatch := client.MergeFrom(newskyhook.DeepCopy())

			// set version
			wrapper.NewSkyhookWrapper(newskyhook).SetVersion()

			if err = r.Patch(ctx, newskyhook, newPatch); err != nil {
				return false, fmt.Errorf("error updating during migration nodewright [%s]: %w", skyhook.GetSkyhook().Name, err)
			}

			updates = true
		}

		// Manage the rollback-window stamp LAST: it re-gets and patches the NodeWright,
		// bumping its resourceVersion. Running it after the status/version writes above
		// (which submit the in-memory copy) avoids a stale-RV 409 on the first migration
		// reconcile. Set the stamp on the first converge that finds legacy artifacts
		// (unless pruning immediately); clear it once a prune has removed everything.
		if stampChanged, err := r.reconcileLegacyMigratedStamp(ctx, skyhook, prune, hadLegacyWorkloads); err != nil {
			return false, err
		} else if stampChanged {
			updates = true
		}
	}

	if len(errs) > 0 {
		return false, utilerrors.NewAggregate(errs)
	}

	return updates, nil
}

// MIGRATION-SHIM: transition-only for the skyhook.nvidia.com -> nodewright.nvidia.com
// rename. Delete everything tagged MIGRATION-SHIM together with the legacy
// skyhook.nvidia.com group in the removal release (see docs/plans Phase 10).
//
// legacyMetadataPrefix is the metadata prefix the pre-rename operator stamped on
// package pods and per-node metadata ConfigMaps. It is intentionally hardcoded (a
// one-shot migration constant whose value can never change) so the controller keeps
// depending only on the new nodewright api group.
const legacyMetadataPrefix = "skyhook.nvidia.com"

// The full label keys the pre-rename operator stamped, one per kind of object it
// owned: per-node metadata ConfigMaps carry the node-meta key, while package
// ConfigMaps and package pods carry the name key. Frozen historical values, since
// nothing can change what an already-released operator wrote to a cluster.
// MIGRATION-SHIM: remove with the legacy group.
const (
	legacyNodeMetaLabel = legacyMetadataPrefix + "/skyhook-node-meta"
	legacyNameLabel     = legacyMetadataPrefix + "/name"
)

// legacyMigratedAtAnnotation is stamped on a NodeWright (RFC3339) the first time its
// legacy skyhook.nvidia.com artifacts are adopted. The prune of those artifacts is
// deferred until LegacyCleanupDelay has elapsed since this time, giving a rollback
// window. MIGRATION-SHIM: remove with the legacy group.
const legacyMigratedAtAnnotation = v1alpha1.METADATA_PREFIX + "/legacy-migrated-at"

// legacyCleanupShouldPrune reports whether the legacy skyhook.nvidia.com artifacts for
// a NodeWright may be pruned yet. delay <= 0 prunes immediately (no rollback window).
// Otherwise a NodeWright is prunable only once delay has elapsed since its stamp; an
// absent stamp means "not yet adopted, converge first", and an unparseable stamp fails
// toward prune so a corrupt value cannot pin legacy state forever.
func legacyCleanupShouldPrune(stamp string, delay time.Duration, now time.Time) bool {
	if delay <= 0 {
		return true
	}
	if stamp == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return true
	}
	return !now.Before(t.Add(delay))
}

// MIGRATION-SHIM (see legacyMetadataPrefix): remove with the legacy group.
// reconcileLegacyLabeledWorkloads converges or prunes the workloads the pre-rename
// operator created under the legacy skyhook.nvidia.com labels for the named skyhook.
// Converge (prune=false) adds the nodewright label to the per-node metadata ConfigMaps
// alongside the legacy one and leaves the legacy package pods in place, so a rolled-back
// pre-rename operator still owns its workloads. Prune (prune=true) graceful-deletes the
// legacy package pods and drops the legacy ConfigMap label. Returns whether any legacy
// artifact was found and whether anything was written. Level-triggered and idempotent.
func (r *SkyhookReconciler) reconcileLegacyLabeledWorkloads(ctx context.Context, nodewright *v1alpha1.NodeWright, prune bool) (bool, bool, error) {
	skyhookName := nodewright.Name
	hadLegacy := false
	changed := false

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{legacyNameLabel: skyhookName}); err != nil {
		return false, false, fmt.Errorf("listing legacy-labeled pods for nodewright [%s]: %w", skyhookName, err)
	}
	if len(pods.Items) > 0 {
		hadLegacy = true
	}
	if prune {
		for i := range pods.Items {
			// Graceful delete: honor the pod's terminationGracePeriodSeconds. Single-writer
			// safety comes from the migration hold (the legacy Skyhook is complete, so its
			// pods are no longer mutating the host), not from the grace period.
			if err := r.Delete(ctx, &pods.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return false, false, fmt.Errorf("deleting legacy-labeled pod [%s]: %w", pods.Items[i].Name, err)
			}
			changed = true
		}
	}

	// Missing either of these label keys wedges the upgrade permanently, so both are
	// swept: UpsertConfigmaps lists package ConfigMaps by the NEW <nodewright>/name
	// label, so an unconverged legacy package ConfigMap is invisible to it, it falls
	// through to Create, and the reconcile fails on AlreadyExists forever. The
	// pre-rename operator used a different key per kind of ConfigMap: per-node metadata
	// carries <legacy>/skyhook-node-meta, package ConfigMaps carry <legacy>/name.
	//
	// Two Lists rather than one: MatchingLabels ANDs its terms, so a single selector
	// cannot express OR across two different keys.
	legacyConfigMapLabelKeys := []string{
		legacyNodeMetaLabel,
		legacyNameLabel,
	}

	// A ConfigMap could carry both keys; dedupe so it is not updated twice.
	seenConfigMaps := make(map[client.ObjectKey]struct{})
	for _, labelKey := range legacyConfigMapLabelKeys {
		cms := &corev1.ConfigMapList{}
		if err := r.List(ctx, cms, client.InNamespace(r.opts.Namespace),
			client.MatchingLabels{labelKey: skyhookName}); err != nil {
			return false, false, fmt.Errorf("listing legacy-labeled configmaps by [%s] for nodewright [%s]: %w", labelKey, skyhookName, err)
		}
		for i := range cms.Items {
			cm := &cms.Items[i]
			key := client.ObjectKeyFromObject(cm)
			if _, dup := seenConfigMaps[key]; dup {
				continue
			}
			seenConfigMaps[key] = struct{}{}
			hadLegacy = true

			// Re-parent on BOTH paths, not just converge. With LegacyCleanupDelay
			// set to 0 (a documented "no rollback window" setting)
			// legacyCleanupShouldPrune is true on the very first reconcile, so the
			// prune branch runs without any converge ever having happened. Leaving
			// the legacy ownerReference in place there would keep these ConfigMaps
			// cascade-delete bait for the guide's own "delete the old CRs" step.
			reparented, err := reparentToNodeWright(ctx, cm, nodewright, r.scheme)
			if err != nil {
				return false, false, err
			}

			var mutated bool
			if prune {
				mutated = relabelLegacyMetadataPrefix(cm.Labels)
			} else {
				mutated = addNodeWrightMetaLabel(cm.Labels)
			}
			mutated = mutated || reparented
			if mutated {
				if err := r.Update(ctx, cm); err != nil {
					return false, false, fmt.Errorf("updating legacy configmap labels [%s]: %w", cm.Name, err)
				}
				changed = true
			}
		}
	}

	return hadLegacy, changed, nil
}

// MIGRATION-SHIM (see legacyMetadataPrefix): remove with the legacy group.
// reparentToNodeWright moves a ConfigMap the pre-rename operator owned onto the
// NodeWright, dropping any ownerReference back to the legacy skyhook.nvidia.com
// group. Returns whether it changed anything.
//
// WHY: the pre-rename operator set the legacy Skyhook as controller owner. The
// migration guide tells users to delete that Skyhook once the NodeWright is live,
// and without this the delete cascades and garbage-collects the package and per-node
// metadata ConfigMaps out from under the running NodeWright. The operator recreates
// them, but a package pod scheduled in that window sees a missing ConfigMap.
func reparentToNodeWright(ctx context.Context, cm *corev1.ConfigMap, nodewright *v1alpha1.NodeWright, scheme *runtime.Scheme) (bool, error) {
	kept := make([]metav1.OwnerReference, 0, len(cm.OwnerReferences))
	dropped := false
	for _, ref := range cm.OwnerReferences {
		if strings.HasPrefix(ref.APIVersion, legacyMetadataPrefix+"/") {
			dropped = true
			continue
		}
		kept = append(kept, ref)
	}
	cm.OwnerReferences = kept

	if !dropped && metav1.IsControlledBy(cm, nodewright) {
		return false, nil
	}
	if err := ctrl.SetControllerReference(nodewright, cm, scheme); err != nil {
		// A ConfigMap some OTHER controller owns is not ours to take. Skip it loudly
		// rather than returning: this error would propagate out of HandleMigrations and
		// wedge the migration for EVERY NodeWright, which is the same blast radius as
		// the AlreadyExists wedge this shim exists to prevent. Dropping the legacy owner
		// ref is still worth persisting, so report whether that happened.
		var alreadyOwned *controllerutil.AlreadyOwnedError
		if errors.As(err, &alreadyOwned) {
			log.FromContext(ctx).Info("not re-parenting a configmap owned by another controller; it keeps its current owner and will not be adopted",
				"configmap", cm.Name, "ownerKind", alreadyOwned.Owner.Kind, "ownerName", alreadyOwned.Owner.Name, "nodewright", nodewright.Name)
			return dropped, nil
		}
		return false, fmt.Errorf("re-parenting configmap [%s] onto NodeWright [%s]: %w", cm.Name, nodewright.Name, err)
	}
	return true, nil
}

// MIGRATION-SHIM (see legacyMetadataPrefix): remove with the legacy group.
// reconcileLegacyMigratedStamp stamps the NodeWright's legacy-migrated-at annotation
// the first time a converge finds legacy artifacts (starting the rollback window), and
// clears it once a prune has removed everything legacy. Returns whether it wrote.
func (r *SkyhookReconciler) reconcileLegacyMigratedStamp(ctx context.Context, skyhook SkyhookNodes, prune, hadLegacyWorkloads bool) (bool, error) {
	nw := skyhook.GetSkyhook().NodeWright
	stamp := nw.GetAnnotations()[legacyMigratedAtAnnotation]
	name := skyhook.GetSkyhook().Name

	if prune {
		if stamp != "" && !hadLegacyWorkloads && !anyNodeHasLegacyMetadata(skyhook.GetNodes(), name) {
			return true, r.patchLegacyMigratedStamp(ctx, name, "", true)
		}
		return false, nil
	}

	if stamp == "" && (hadLegacyWorkloads || anyNodeHasLegacyMetadata(skyhook.GetNodes(), name)) {
		return true, r.patchLegacyMigratedStamp(ctx, name, time.Now().Format(time.RFC3339), false)
	}
	return false, nil
}

// patchLegacyMigratedStamp sets or removes the legacy-migrated-at annotation on the
// NodeWright with a focused merge patch (re-read then patch, to avoid clobbering other
// concurrent writers and the annotation-nilling gotcha of a full update).
func (r *SkyhookReconciler) patchLegacyMigratedStamp(ctx context.Context, name, value string, remove bool) error {
	nw, err := r.dal.GetSkyhook(ctx, name)
	if err != nil {
		return fmt.Errorf("getting nodewright to update legacy-migrated-at stamp [%s]: %w", name, err)
	}
	before := nw.DeepCopy()
	annotations := nw.GetAnnotations()
	if remove {
		if annotations == nil {
			return nil
		}
		delete(annotations, legacyMigratedAtAnnotation)
	} else {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[legacyMigratedAtAnnotation] = value
	}
	nw.SetAnnotations(annotations)
	if err := r.Patch(ctx, nw, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("patching legacy-migrated-at stamp on [%s]: %w", name, err)
	}
	return nil
}

// anyNodeHasLegacyMetadata reports whether any node still carries legacy
// skyhook.nvidia.com metadata that the operator owns for the named skyhook.
//
// Ownership is decided by wrapper.HasOperatorOwnedLegacyMetadata rather than a
// prefix match here, so the rule lives next to the migration that applies it. A
// whole-prefix scan answers the wrong question on two counts: the prune deliberately
// preserves a user's own skyhook.nvidia.com/* keys, so the stamp could never clear,
// and it would also count another skyhook's keys on a shared node against this one.
func anyNodeHasLegacyMetadata(nodes []wrapper.SkyhookNode, skyhookName string) bool {
	for _, node := range nodes {
		if wrapper.HasOperatorOwnedLegacyMetadata(node.GetNode(), skyhookName) {
			return true
		}
	}
	return false
}

// addNodeWrightMetaLabel adds a nodewright.nvidia.com-prefixed copy of each legacy
// skyhook.nvidia.com label, keeping the legacy label. Returns true if it added any.
func addNodeWrightMetaLabel(labels map[string]string) bool {
	changed := false
	var legacy []string
	for k := range labels {
		if strings.HasPrefix(k, legacyMetadataPrefix+"/") {
			legacy = append(legacy, k)
		}
	}
	for _, k := range legacy {
		suffix := strings.TrimPrefix(k, legacyMetadataPrefix+"/")
		newKey := fmt.Sprintf("%s/%s", v1alpha1.METADATA_PREFIX, suffix)
		if _, exists := labels[newKey]; !exists {
			labels[newKey] = labels[k]
			changed = true
		}
	}
	return changed
}

// MIGRATION-SHIM (see legacyMetadataPrefix): remove with the legacy group.
// relabelLegacyMetadataPrefix rewrites, in place, any label key under the legacy
// skyhook.nvidia.com prefix to the current nodewright.nvidia.com prefix, preserving
// the value. It returns true if it changed anything. Safe to mutate the map during
// the range: rewritten keys carry the new prefix, so CutPrefix skips them if the
// iteration happens to visit them.
func relabelLegacyMetadataPrefix(labels map[string]string) bool {
	changed := false
	for k, v := range labels {
		suffix, ok := strings.CutPrefix(k, legacyMetadataPrefix+"/")
		if !ok {
			continue
		}
		delete(labels, k)
		labels[fmt.Sprintf("%s/%s", v1alpha1.METADATA_PREFIX, suffix)] = v
		changed = true
	}
	return changed
}

// ReportState computes and puts important information into the skyhook status so that monitoring tools such as k9s
// can see the information at a glance. For example, the number of completed nodes and the list of packages in the skyhook.
func (r *SkyhookReconciler) ReportState(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes) (bool, error) {

	// save updated state to skyhook status
	skyhook.ReportState()

	if skyhook.GetSkyhook().Updated {
		_, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook)
		if len(errs) > 0 {
			return false, utilerrors.NewAggregate(errs)
		}
		return true, nil
	}

	return false, nil
}

func (r *SkyhookReconciler) UpdatePauseStatus(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes) (bool, error) {
	changed := UpdateSkyhookPauseStatus(skyhook, log.FromContext(ctx))

	if changed {
		_, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook)
		if len(errs) > 0 {
			return false, utilerrors.NewAggregate(errs)
		}
		return true, nil
	}

	return false, nil
}

// suspendUnfinishedJobs gives the Emergency Stop teeth: while a Skyhook is paused every one of its
// unfinished Jobs is set spec.suspend=true, so the Job controller SIGTERMs the running pod (honoring
// terminationGracePeriodSeconds) and starts nothing until resume. Idempotent; already-suspended Jobs
// and invalid ones (mid-reap) are skipped. The killed pod carries a DeletionTimestamp, so
// erroring-evidence guard (c) keeps node state at in_progress. A pre-rename raw pod has no Job and
// so cannot be suspended, but pause never has one of its own to stop: this change ships with the
// nodewright rename, so legacyMigrationHold keeps the two execution models from running side by
// side. See the design doc's Upgrade section.
func (r *SkyhookReconciler) suspendUnfinishedJobs(ctx context.Context, skyhook SkyhookNodes) error {
	return r.setSuspendOnUnfinishedJobs(ctx, skyhook, true, nil)
}

// resumeSuspendedJobs clears spec.suspend on a non-paused Skyhook's surviving unfinished Jobs. It
// must run AFTER validation (ValidateRunningPackages), which invalidates any Job whose spec changed
// while paused — clearing suspend first could launch one stale-spec attempt before validation caught
// it. On resume the Job controller starts a fresh pod that re-runs the interrupted stage (the same
// recovery shape as an eviction mid-stage), and because suspension cleared the Job's start time the
// stage deadline restarts from full.
//
// A disabled Skyhook is never resumed. Disable does not claim to stop work already in flight, but it
// must never RESTART work that pause stopped: clearing the pause annotation and setting disable in
// one edit would otherwise un-suspend everything pause had suspended, so disabling a paused Skyhook
// would resume it — making disable strictly weaker than pause. Re-enabling resumes them.
//
// The guard lives here rather than at the call site so it holds for every caller.
func (r *SkyhookReconciler) resumeSuspendedJobs(ctx context.Context, skyhook SkyhookNodes, cleanupPending []string) error {
	// An invalid graph cannot restart suspended work, but must not stop other rollouts.
	if skyhook.IsDisabled() || wrapper.HasTrueSkyhookCondition(skyhook.GetSkyhook(), wrapper.SkyhookConditionDependencyGraphInvalid) {
		return nil
	}
	return r.setSuspendOnUnfinishedJobs(ctx, skyhook, false, cleanupPending)
}

// setSuspendOnUnfinishedJobs sets spec.suspend to the given value on every unfinished, valid Job of
// the Skyhook, skipping Jobs already in the desired state. suspend is a mutable Job field, so a
// write touching only it is accepted where a full spec write would be rejected as immutable.
//
// Merge-patched rather than Updated, and deliberately without an optimistic lock: these Jobs come
// from a cached list, and the Job controller rewrites Job status constantly — flipping suspend
// itself deletes the pod and produces more status writes — so a full Update would carry a
// resourceVersion that is already stale and 409 for no reason. The operator is the only writer of
// spec.suspend and sets it to an absolute value rather than a read-modify-write, so last-write-wins
// is the correct semantic here. Same tradeoff the Node patches document in TrackReboots below.
func (r *SkyhookReconciler) setSuspendOnUnfinishedJobs(ctx context.Context, skyhook SkyhookNodes, suspend bool, cleanupPending []string) error {
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{
			fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.GetSkyhook().Name,
		},
	)
	if err != nil {
		return fmt.Errorf("listing jobs to set suspend=%t for skyhook %s: %w", suspend, skyhook.GetSkyhook().Name, err)
	}
	if jobs == nil {
		return nil
	}

	for i := range jobs.Items {
		job := &jobs.Items[i]
		if jobFinished(job) || slices.Contains(cleanupPending, jobNodeName(job)) {
			continue
		}
		// An invalid Job is already being foreground-deleted; neither suspend nor resume it.
		invalid, err := IsInvalidPackage(job)
		if err != nil {
			return fmt.Errorf("checking invalid marker on job %s: %w", job.Name, err)
		}
		if invalid {
			continue
		}
		current := job.Spec.Suspend != nil && *job.Spec.Suspend
		if current == suspend {
			continue
		}
		patch := client.MergeFrom(job.DeepCopy())
		job.Spec.Suspend = ptr(suspend)
		if err := r.Patch(ctx, job, patch); err != nil {
			return fmt.Errorf("setting suspend=%t on job %s: %w", suspend, job.Name, err)
		}
	}
	return nil
}

// TrackReboots records each node's boot ID and, with ReapplyOnReboot, resets a rebooted node so its
// packages are re-applied. It reports whether it wrote anything, then two node lists. The first
// names the nodes to hold from selection: a reboot whose taint re-apply, reset, or Job cleanup
// could not be written, and, in a pass with any such error, the resets that did land. A disabled
// NodeWright holds nothing, since it starts no work. The second names the nodes whose reset did
// not land for a runtime-required NodeWright, disabled or not: in memory they still read complete,
// so their re-applied runtime-required taint must not be removed on that reading.
func (r *SkyhookReconciler) TrackReboots(ctx context.Context, clusterState *clusterState) (bool, []string, []string, error) {
	clusterState.rebootCleanupPending = make(map[string][]string)

	updates := false
	var pending []string
	var unreset []string
	var landed []string
	// Nodes whose taint re-apply failed this pass: one attempt and one event per node per pass.
	retaintDenied := make(map[string]bool)
	errs := make([]error, 0)

	for _, skyhook := range clusterState.skyhooks {
		if skyhook.GetSkyhook().Status.NodeBootIds == nil {
			skyhook.GetSkyhook().Status.NodeBootIds = make(map[string]string)
		}
		// Taken before the first change, so a failed status write can be rolled back whole: the
		// reset of a node also edits the status mirror and the node's own wrapper flag.
		var statusBefore *v1alpha1.NodeWrightStatus
		var updatedBefore bool
		var nodeUpdatedBefore map[string]bool
		snapshot := func() {
			if statusBefore != nil {
				return
			}
			statusBefore = skyhook.GetSkyhook().Status.DeepCopy()
			updatedBefore = skyhook.GetSkyhook().Updated
			nodeUpdatedBefore = make(map[string]bool, len(skyhook.GetNodes()))
			for _, node := range skyhook.GetNodes() {
				nodeUpdatedBefore[node.GetNode().Name] = node.GetSkyhook().Updated
			}
		}
		hold := func(name string) {
			if !skyhook.IsDisabled() && !slices.Contains(pending, name) {
				pending = append(pending, name)
			}
		}
		// Only a runtime-required NodeWright has a say in the taint, so only its unreset node
		// needs protecting from HandleRuntimeRequired.
		keepTaint := func(name string) {
			if skyhook.GetSkyhook().Spec.RuntimeRequired && !slices.Contains(unreset, name) {
				unreset = append(unreset, name)
			}
		}
		reset := func(name string) {
			if !skyhook.IsDisabled() && !slices.Contains(landed, name) {
				landed = append(landed, name)
			}
		}

		for _, node := range skyhook.GetNodes() {
			id, ok := skyhook.GetSkyhook().Status.NodeBootIds[node.GetNode().Name]

			if !ok { // new node
				snapshot()
				skyhook.GetSkyhook().Status.NodeBootIds[node.GetNode().Name] = node.GetNode().Status.NodeInfo.BootID
				skyhook.GetSkyhook().Updated = true
			}

			if id != "" && id != node.GetNode().Status.NodeInfo.BootID { // node rebooted
				snapshot()
				if r.opts.ReapplyOnReboot {
					// Re-apply the runtime-required taint so workloads cannot schedule on the
					// rebooted node until Skyhook finishes re-applying. It goes first so a failure
					// leaves the node unreset and the reboot pending, and both are retried together.
					// The node is not marked auto-tainted: one pre-tainted at provisioning never was.
					if !r.retaintAfterReboot(ctx, skyhook, node, retaintDenied) {
						// A disabled NodeWright starts nothing, so the missing taint has nothing to gate
						// for it yet: its reboot stays pending without holding the node from the others.
						hold(node.GetNode().Name)
						keepTaint(node.GetNode().Name)
						continue
					}

					// The reset is written from a scratch copy first. The in-memory node changes only once
					// the write landed, so a denied write leaves nothing for the save path to retry and
					// the pass can go on without this node.
					scratch := node.GetNode().DeepCopy()
					probe, err := wrapper.NewSkyhookNode(scratch, &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: skyhook.GetSkyhook().Name}, Spec: skyhook.GetSkyhook().Spec})
					if err != nil {
						errs = append(errs, fmt.Errorf("error preparing reboot reset for node [%s]: %w", node.GetNode().Name, err))
						hold(node.GetNode().Name)
						keepTaint(node.GetNode().Name)
						continue
					}
					probe.Reset()
					if rebootResetAlreadyApplied(node) {
						// The reset landed in an earlier pass whose boot-id write did not: the node has no
						// state left to clear and does not read complete. Writing the reset again would only
						// remove the version stamp migration restored in between and the status marker the
						// pass rewrites anyway. Each node write wakes this controller through its node watch,
						// so the reset and the stamp would alternate at event speed for as long as the boot-id
						// write fails. The node is as a landed reset leaves it, so it counts as one for the
						// hold below, and the pass goes on to its Jobs and boot id.
						reset(node.GetNode().Name)
					} else {
						// Deliberately NOT optimistic-locked: the reboot reset must land on a busy
						// node whose resourceVersion moved under other controllers. Losing the reset
						// strands a stale "complete" and the package is never reapplied, which is
						// worse than the narrow chance of overwriting a concurrent state write.
						patch := client.StrategicMergeFrom(clusterState.tracker.GetOriginal(node.GetNode()))
						if err := r.Patch(ctx, scratch, patch); err != nil {
							errs = append(errs, fmt.Errorf("error patching node after reboot [%s]: %w", node.GetNode().Name, err))
							nodewrightPassWriteErrors.WithLabelValues(skyhook.GetSkyhook().Name, writeRebootReset).Inc()
							hold(node.GetNode().Name)
							keepTaint(node.GetNode().Name)
							continue
						}
						updates = true

						r.recorder.Eventf(skyhook.GetSkyhook().NodeWright, nil, EventTypeNormal, EventsReasonNodeReboot, "ResetNodeState", "detected reboot, resetting node [%s] to be reapplied", node.GetNode().Name)
						r.recorder.Eventf(node.GetNode(), nil, EventTypeNormal, EventsReasonNodeReboot, "ResetNodeState", "detected reboot, resetting node for [%s] to be reapplied", node.GetSkyhook().Name)
						node.Reset()
						reset(node.GetNode().Name)
					}

					// A completion from a previous boot must not land on freshly-reset state (the
					// postcondition guard cannot distinguish it), so clear this node's Jobs for the
					// Skyhook regardless of status, including unprocessed Complete ones.
					if err := r.deleteNodeJobs(ctx, skyhook.GetSkyhook().Name, node.GetNode().Name); err != nil {
						name := skyhook.GetSkyhook().Name
						clusterState.rebootCleanupPending[name] = append(clusterState.rebootCleanupPending[name], node.GetNode().Name)
						errs = append(errs, fmt.Errorf("error clearing jobs after reboot on node %s: %w", node.GetNode().Name, err))
						nodewrightPassWriteErrors.WithLabelValues(skyhook.GetSkyhook().Name, writeRebootCleanup).Inc()
						hold(node.GetNode().Name)
						continue
					}
				}
				skyhook.GetSkyhook().Status.NodeBootIds[node.GetNode().Name] = node.GetNode().Status.NodeInfo.BootID
				skyhook.GetSkyhook().Updated = true
			}
		}
		if skyhook.GetSkyhook().Updated { // update
			// Patch only the status fields changed by reboot tracking. A full status update
			// carries the snapshot of every status field for this NodeWright, so a reconcile
			// for another NodeWright can lose a resource-version race and abort the whole pass.
			patch := client.MergeFrom(clusterState.tracker.GetOriginal(skyhook.GetSkyhook().NodeWright))
			err := r.patchNodeWrightStatus(ctx, skyhook.GetSkyhook().NodeWright, patch)
			if err != nil {
				errs = append(errs, fmt.Errorf("error patching nodewright status after reboot [%s]: %w", skyhook.GetSkyhook().Name, err))
				nodewrightPassWriteErrors.WithLabelValues(skyhook.GetSkyhook().Name, writeRebootBootID).Inc()
				// The boot ids were not recorded. Put the in-memory status back, whole, so no later
				// NodeWright status write of this pass carries them or the mirror of a landed reset:
				// that reset also removed its node from the mirror and set the node's own wrapper
				// flag, which the save path copies up. The node itself is reset on the apiserver, and
				// the save path may write that node again, to no effect; the next pass sees the reboot
				// again and writes the mirror then. Until that, the reset nodes are held below.
				skyhook.GetSkyhook().Status = *statusBefore
				skyhook.GetSkyhook().Updated = updatedBefore
				for _, node := range skyhook.GetNodes() {
					node.GetSkyhook().Updated = nodeUpdatedBefore[node.GetNode().Name]
				}
			} else {
				updates = true
			}
		}
	}

	// Without an error the caller requeues, so a reset that landed runs on the persisted state next
	// pass. With an error the caller continues instead, so those nodes are left out of this pass:
	// their version stamp is gone and their previous-boot Jobs were only just sent for deletion.
	if len(errs) > 0 {
		for _, name := range landed {
			if !slices.Contains(pending, name) {
				pending = append(pending, name)
			}
		}
	}

	return updates, pending, unreset, utilerrors.NewAggregate(errs)
}

func rebootResetAlreadyApplied(node wrapper.SkyhookNode) bool {
	if node.Status() == v1alpha1.StatusComplete {
		return false
	}
	name := node.GetSkyhook().Name
	for _, key := range []string{
		nodeStateAnnotationKey(name),
		v1alpha1.DrainStartAnnotationKey(name),
		v1alpha1.DrainBlockedAnnotationKey(name),
	} {
		if _, exists := node.GetNode().Annotations[key]; exists {
			return false
		}
	}
	return true
}

// retaintAfterReboot re-applies the runtime-required taint to a rebooted node of an auto-tainting
// NodeWright, once per node per pass, and reports whether reboot handling can continue. A denial is
// reported rather than returned: a returned error would end the pass for every NodeWright, on
// every pass while the denial lasts.
func (r *SkyhookReconciler) retaintAfterReboot(ctx context.Context, skyhook SkyhookNodes, node wrapper.SkyhookNode, retaintDenied map[string]bool) bool {
	nw := skyhook.GetSkyhook().NodeWright
	if !nw.Spec.RuntimeRequired || !nw.Spec.AutoTaintNewNodes || releasedOnDeletion(nw) {
		return true
	}
	nodeName := node.GetNode().Name
	if !retaintDenied[nodeName] {
		added, err := r.addRuntimeRequiredTaint(ctx, nodeName, false)
		if err != nil {
			log.FromContext(ctx).Error(err, "leaving a reboot pending until the runtime-required taint can be re-applied", "node", nodeName)
			r.recorder.Eventf(node.GetNode(), nil, corev1.EventTypeWarning, EventsReasonAutoTaint, "TaintFailed",
				"could not re-apply the runtime-required taint to node [%s] after a reboot, its packages are re-applied once it lands: %v", nodeName, err)
			retaintDenied[nodeName] = true
		} else if added {
			log.FromContext(ctx).Info("re-applied runtime-required taint after reboot", "node", nodeName)
		}
	}
	return !retaintDenied[nodeName]
}

// saveThenWrap persists any in-memory node mutations (for example SetDrainBlocked) before an
// early error return, so they reach the apiserver instead of being dropped when the next
// pass rebuilds cluster state. Save failures are aggregated with the original error.
func (r *SkyhookReconciler) saveThenWrap(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes, err error) error {
	if _, saveErrs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook); len(saveErrs) > 0 {
		return utilerrors.NewAggregate(append(saveErrs, err))
	}
	return err
}

// savePicks persists the nodes this pass picked. It runs before the pass acts on them: a pick lost
// after its Job started would be made again with another node order, and two nodes could both run as
// the first one. It writes only the ordering fields, so the rest of the status still waits for the
// node changes it describes.
func (r *SkyhookReconciler) savePicks(ctx context.Context, clusterState *clusterState, skyhook *wrapper.Skyhook) error {
	original, ok := clusterState.tracker.GetOriginal(skyhook.NodeWright).(*v1alpha1.NodeWright)
	if !ok {
		return fmt.Errorf("saving picked nodes for nodewright %s: no original to compare with", skyhook.Name)
	}
	saved := true
	for name := range skyhook.Status.NodePriority {
		if _, ok := original.Status.NodePriority[name]; !ok {
			saved = false
			break
		}
	}
	if saved {
		return nil
	}

	ordering := func(nw *v1alpha1.NodeWright) *v1alpha1.NodeWright {
		return &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: nw.Name, UID: nw.UID},
			Status: v1alpha1.NodeWrightStatus{
				NodePriority:      maps.Clone(nw.Status.NodePriority),
				NodeOrderOffset:   nw.Status.NodeOrderOffset,
				NodeOrderFinished: nw.Status.NodeOrderFinished,
			},
		}
	}
	picks := ordering(skyhook.NodeWright)
	// Only in one side of the diff, so it is sent as a precondition: over a reset or an earlier save
	// this pass did not read, the picks would get numbers that change on the next pass.
	picks.ResourceVersion = skyhook.ResourceVersion
	if err := r.patchNodeWrightStatus(ctx, picks, client.MergeFrom(ordering(original))); err != nil {
		return fmt.Errorf("saving picked nodes for nodewright %s: %w", skyhook.Name, err)
	}

	// The save at the end of the pass is a diff against the original. Without these, a node picked
	// and removed in this pass is in neither side of that diff and would stay picked.
	original.Status.NodePriority = maps.Clone(skyhook.Status.NodePriority)
	original.Status.NodeOrderOffset = skyhook.Status.NodeOrderOffset
	original.Status.NodeOrderFinished = skyhook.Status.NodeOrderFinished
	// After an earlier write in this pass that diff holds a resourceVersion precondition too, so it
	// has to be the version this write produced.
	if skyhook.ResourceVersion != original.ResourceVersion {
		skyhook.ResourceVersion = picks.ResourceVersion
	}
	return nil
}

// patchNodeWrightStatus patches a NodeWright's status, and records an event when the write failed
// because the NodeWright is too large to store. A condition cannot carry that, since it would be
// part of the status that is too large.
func (r *SkyhookReconciler) patchNodeWrightStatus(ctx context.Context, nw *v1alpha1.NodeWright, patch client.Patch) error {
	err := r.Status().Patch(ctx, nw, patch)
	if err != nil && isTooLargeToStore(err) {
		r.recorder.Eventf(nw, nil, corev1.EventTypeWarning, EventsReasonStatusTooLarge, "SaveFailed",
			"NodeWright [%s] is too large to store in etcd, so its rollout cannot finish and other NodeWrights can stop too. Split it into NodeWrights with fewer nodes or packages.", nw.Name)
	}
	return err
}

// isTooLargeToStore reports whether a write failed on the size of the object. Only the apiserver's
// own limit has a status reason; etcd's limit and its client's arrive as a plain 500, so those are
// recognized by their text.
func isTooLargeToStore(err error) bool {
	return apierrors.IsRequestEntityTooLargeError(err) ||
		strings.Contains(err.Error(), "etcdserver: request is too large") ||
		strings.Contains(err.Error(), "trying to send message larger than max")
}

// filterApplicablePackages drops packages whose uninstall is in progress or already
// completed on this node. See shouldSkipApplyForUninstall for the exact rule.
func filterApplicablePackages(toRun []*v1alpha1.Package, nodeState v1alpha1.NodeState, beingDeleted bool) []*v1alpha1.Package {
	filtered := make([]*v1alpha1.Package, 0, len(toRun))
	for _, pkg := range toRun {
		if shouldSkipApplyForUninstall(pkg, nodeState, beingDeleted) {
			continue
		}
		filtered = append(filtered, pkg)
	}
	return filtered
}

// RunSkyhookPackages runs all skyhook packages then saves and requeues if changes were made
func (r *SkyhookReconciler) RunSkyhookPackages(ctx context.Context, clusterState *clusterState, nodePicker *NodePicker, skyhook SkyhookNodes) (*ctrl.Result, error) {

	logger := log.FromContext(ctx)
	requeue := false
	beingDeleted := !skyhook.GetSkyhook().DeletionTimestamp.IsZero()

	toExplicitUninstall, err := HandleUninstallRequests(skyhook)
	if err != nil {
		return nil, fmt.Errorf("error handling uninstall requests: %w", err)
	}

	err = HandleCancelledUninstalls(skyhook)
	if err != nil {
		return nil, fmt.Errorf("error handling cancelled uninstalls: %w", err)
	}

	toUninstall, err := HandleVersionChange(skyhook)
	if err != nil {
		return nil, fmt.Errorf("error getting packages to uninstall: %w", err)
	}

	toUninstall = append(toExplicitUninstall, toUninstall...)

	// UpdateBlockedCondition / UpdateUninstallConditions run at the top of
	// Reconcile (before the pause/disable short-circuit) so paused and
	// disabled Skyhooks get the same conditions as running ones.

	changed, err := r.introspectSkyhook(ctx, clusterState, skyhook)
	if err != nil {
		return nil, err
	}
	if !changed && skyhook.IsComplete() {
		return nil, nil
	}

	launched, err := r.nodesWithUnfinishedJobs(ctx, skyhook.GetSkyhook())
	if err != nil {
		return nil, err
	}
	selectedNode := nodePicker.SelectNodes(skyhook, clusterState.skyhooks, launched)
	if err := r.savePicks(ctx, clusterState, skyhook.GetSkyhook()); apierrors.IsConflict(err) {
		logger.Info("nodewright changed since this pass read it, picking nodes again", "nodewright", skyhook.GetSkyhook().Name)
		return &ctrl.Result{RequeueAfter: time.Second * 2}, nil
	} else if err != nil {
		return nil, err
	}

	for _, node := range selectedNode {
		// Skip nodes that are waiting on higher-priority skyhooks
		// This enables per-node priority ordering
		if !IsNodeReadyForSkyhook(node.GetNode().Name, skyhook, clusterState.skyhooks) {
			continue
		}

		if node.IsComplete() && !node.Changed() {
			continue
		}

		// The stale-annotation clear for nodes with no interrupt-requiring package
		// waiting on a drain now lives in UpdateDrainBlockedCondition (see
		// cluster_state_v2.go), which runs on every pass — paused, disabled, complete,
		// and error exits included — rather than only the passes that reach this loop.

		toRun, err := packagesToRun(node, toUninstall, beingDeleted)
		if err != nil {
			return nil, fmt.Errorf("node %s: selecting packages to run: %w", node.GetNode().Name, err)
		}

		interrupt, pack := nodeInterrupt(node, toRun, skyhook.GetSkyhook())

		for _, f := range toRun {

			owner := interrupt != nil && f.Name == pack
			ok, err := r.ProcessInterrupt(ctx, node, f, interrupt, owner, toRun)
			if err != nil {
				// ProcessInterrupt may have already recorded drain blockers in memory before
				// erroring; saveThenWrap persists them so they are not lost.
				return nil, r.saveThenWrap(ctx, clusterState, skyhook,
					fmt.Errorf("error processing if we should interrupt [%s:%s]: %w", f.Name, f.Version, err))
			}
			if !ok {
				requeue = true
				// Serial holds the node while this package waits on its drain or interrupt. A
				// package waiting on other packages instead runs nothing meanwhile, so move on to
				// them: holding the node on it would leave them never started.
				if skyhook.GetSkyhook().Spec.Serial && !waitsOnOtherPackages(node, toRun, f, owner) {
					break
				}
				continue
			}

			err = r.ApplyPackage(ctx, logger, clusterState, node, f, owner)
			if err != nil {
				return nil, r.saveThenWrap(ctx, clusterState, skyhook,
					fmt.Errorf("error applying package [%s:%s]: %w", f.Name, f.Version, err))
			}

			// serial applies one package per node per pass; the requeue picks up the next.
			if skyhook.GetSkyhook().Spec.Serial {
				requeue = true
				break
			}
		}
	}

	// Re-run here too (also done unconditionally in refreshSkyhookConditions) so the
	// condition reflects this pass's fresh findings immediately rather than waiting one
	// more reconcile for refreshSkyhookConditions to pick them up. Rebuilt from persisted
	// per-node state (see UpdateDrainBlockedCondition), including its own truncation-log
	// line, rather than from a local slice — that is what keeps it correct for nodes this
	// pass skipped or never reached.
	skyhook.UpdateDrainBlockedCondition(ctx, logger)

	saved, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook)
	if len(errs) > 0 {
		return &ctrl.Result{}, utilerrors.NewAggregate(errs)
	}
	if saved {
		requeue = true
	}

	if !skyhook.IsComplete() || requeue {
		return &ctrl.Result{RequeueAfter: time.Second * 2}, nil // not sure this is better then just requeue bool
	}

	return nil, utilerrors.NewAggregate(errs)
}

// nodeStateAnnotationKey is the single annotation holding every package's status for one
// NodeWright on one node.
func nodeStateAnnotationKey(skyhookName string) string {
	return v1alpha1.NodeStateAnnotationKey(skyhookName)
}

// nodeStateDelta is the set of package entries one heavy pass changed, derived by diffing the
// pass's starting snapshot against the state it ended up with. A nil value marks a removal.
//
// This exists because the pass cannot write the value it computed. Its result was built from a
// snapshot taken at cluster-state build time, and JobReconciler/PodReconciler write the same
// annotation concurrently; writing the whole value back would revert a completion recorded in
// between. Only the entries the pass actually touched are its to apply.
type nodeStateDelta map[string]*v1alpha1.PackageStatus

// computeNodeStateDelta diffs before against after. Entries equal in both are omitted: the pass
// did not change them, so it has no opinion to impose on whatever the annotation holds now.
func computeNodeStateDelta(before, after v1alpha1.NodeState) nodeStateDelta {
	delta := make(nodeStateDelta)
	for key, afterStatus := range after {
		beforeStatus, existed := before[key]
		if !existed || beforeStatus != afterStatus {
			status := afterStatus
			delta[key] = &status
		}
	}
	for key := range before {
		if _, stillThere := after[key]; !stillThere {
			delta[key] = nil
		}
	}
	return delta
}

// apply lays the delta over whatever state is current, leaving every untouched entry alone.
func (d nodeStateDelta) apply(current v1alpha1.NodeState) v1alpha1.NodeState {
	merged := make(v1alpha1.NodeState, len(current)+len(d))
	for key, status := range current {
		merged[key] = status
	}
	for key, status := range d {
		if status == nil {
			delete(merged, key)
			continue
		}
		merged[key] = *status
	}
	return merged
}

// parseNodeState reads a node-state annotation. An absent key is an empty state, not an error.
func parseNodeState(node *corev1.Node, key string) (v1alpha1.NodeState, error) {
	raw, ok := node.Annotations[key]
	if !ok || raw == "" {
		return v1alpha1.NodeState{}, nil
	}
	state := v1alpha1.NodeState{}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, fmt.Errorf("unmarshalling node state from %s: %w", key, err)
	}
	return state, nil
}

// saveNodeChanges persists one node's changes from this pass under an optimistic lock, re-merging
// the contended node-state annotation against whatever the annotation holds at write time.
//
// The heavy pass, JobReconciler and PodReconciler are three separate controllers with three
// workqueues, all writing nodewright.nvidia.com/nodeState_<name> — one annotation whose value is a
// single JSON document covering every package. Before the Job and Pod watches became their own
// controllers, pod events rode this controller's queue at MaxConcurrentReconciles 1 and could not
// interleave; now they can, and an unconditional patch of a snapshot-derived value silently
// reverts a completion recorded mid-pass. The Job is already marked state-recorded by then, so
// nothing re-records it; the divergence is only cleared by shouldDeleteFinishedJob tearing the
// finished Job down so the stage runs a second time.
//
// Locking the write alone would not fix that. The value is computed long before the write, so a
// lock would just serialize a stale value into place. What closes it is replacing that one value
// with this pass's delta applied on top of what the annotation holds now.
//
// Only that one value is re-derived. Everything else the pass changed stays an ordinary diff
// against the pass's own snapshot, which is what keeps the patch from mentioning any label,
// annotation, taint or cordon this pass did not touch.
func (r *SkyhookReconciler) saveNodeChanges(ctx context.Context, original *corev1.Node, node wrapper.SkyhookNode, skyhookName string) error {
	if original == nil {
		// Unreachable: BuildState tracks and adds a node in the same step, so every node in
		// GetNodes() has a snapshot. Say so instead of guessing at a delta — the old fallback
		// here diffed the object against a copy of itself, which is an empty patch, so a broken
		// invariant would have silently dropped the write rather than surfacing.
		return fmt.Errorf("no tracked snapshot for node %s; cannot derive its node-state delta", node.GetNode().Name)
	}

	key := nodeStateAnnotationKey(skyhookName)
	before, err := parseNodeState(original, key)
	if err != nil {
		return fmt.Errorf("reading the pass's starting node state for %s: %w", node.GetNode().Name, err)
	}
	after, err := parseNodeState(node.GetNode(), key)
	if err != nil {
		return fmt.Errorf("reading the pass's resulting node state for %s: %w", node.GetNode().Name, err)
	}
	delta := computeNodeStateDelta(before, after)

	// A pass that deleted the annotation outright (Reset) means it, and the plain diff below
	// carries that deletion. Re-merging would resurrect the key it just wiped.
	_, passKeptState := node.GetNode().Annotations[key]

	attempt := 0
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := readForPatch(ctx, func() (*corev1.Node, error) { return r.dal.GetNode(ctx, node.GetNode().Name) },
			r.uncached, types.NamespacedName{Name: node.GetNode().Name}, attempt)
		attempt++
		if err != nil {
			return fmt.Errorf("re-reading node %s before patching: %w", node.GetNode().Name, err)
		}
		if fresh == nil {
			return nil // node went away mid-pass; its state is not ours to resurrect
		}

		if passKeptState && len(delta) > 0 {
			current, err := parseNodeState(fresh, key)
			if err != nil {
				return fmt.Errorf("reading current node state for %s: %w", node.GetNode().Name, err)
			}
			raw, err := json.Marshal(delta.apply(current))
			if err != nil {
				return fmt.Errorf("marshalling merged node state for %s: %w", node.GetNode().Name, err)
			}
			node.GetNode().Annotations[key] = string(raw)
		}

		// The base does two jobs, and they want different objects. It is the left-hand side of the
		// diff, where the pass's own snapshot is what keeps the patch to the keys this pass
		// actually changed — a key another writer added since is in neither side, so the diff
		// cannot mention it. It is also where MergeFromWithOptimisticLock reads the
		// resourceVersion, and that has to be the read we just merged against, or the precondition
		// is stale before it is sent and every attempt loses.
		base := original.DeepCopy()
		base.SetResourceVersion(fresh.GetResourceVersion())

		patch := client.StrategicMergeFrom(base, client.MergeFromWithOptimisticLock{})
		// Wrapped with %w deliberately: RetryOnConflict decides via apierrors.IsConflict, which
		// unwraps, so the retry keeps working. The conflict-retry spec fails if that ever stops
		// being true.
		if err := r.Patch(ctx, node.GetNode(), patch); err != nil {
			return fmt.Errorf("patching node %s: %w", node.GetNode().Name, err)
		}
		// The wrapper caches a parsed copy of node state and the accessors read that cache
		// directly, so the merged annotation has to be re-read into it — otherwise
		// IsComplete/NextStage/UpdateCondition keep answering from the pass's pre-merge map.
		// Re-seeded, never nilled — see ReloadState for why a nil cache stalls the rollout.
		if err := node.ReloadState(); err != nil {
			return fmt.Errorf("reloading node state for %s after merge: %w", node.GetNode().Name, err)
		}
		return nil
	})
}

// setsNodeConditions reports whether the NodeWright's node conditions may still be set. Deletion
// cleanup removes them just before it releases the finalizer, but the cache can go on showing the
// NodeWright with the finalizer for a moment after that, and without it for as long as another
// controller's finalizer keeps it. Setting them again then would leave them on the node for good,
// so a NodeWright being deleted is read from the apiserver.
func (r *SkyhookReconciler) setsNodeConditions(ctx context.Context, nw *v1alpha1.NodeWright) (bool, error) {
	if nw.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if releasedOnDeletion(nw) {
		return false, nil
	}
	live := &v1alpha1.NodeWright{}
	if err := uncachedReader(r.uncached, r.Client).Get(ctx, client.ObjectKeyFromObject(nw), live); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading NodeWright %s before setting its node conditions: %w", nw.Name, err)
	}
	return !releasedOnDeletion(live), nil
}

// SaveNodesAndSkyhook saves nodes and skyhook and will update the events if the skyhook status changes
func (r *SkyhookReconciler) SaveNodesAndSkyhook(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes) (bool, []error) {
	saved := false
	errs := make([]error, 0)
	logger := log.FromContext(ctx)

	// Persist the reset before any upgrade markers. If this fails, nodes still expose the
	// old versions on the next reconcile, so HandleVersionChange requests the reset again.
	// Saving nodes first can consume that trigger while leaving ShouldStop persisted.
	if skyhook.GetSkyhook().VersionChangeResetPending {
		patch := client.MergeFrom(clusterState.tracker.GetOriginal(skyhook.GetSkyhook().NodeWright))
		if err := r.patchNodeWrightStatus(ctx, skyhook.GetSkyhook().NodeWright, patch); err != nil {
			return false, []error{fmt.Errorf("persisting version-change batch reset: %w", err)}
		}
		skyhook.GetSkyhook().VersionChangeResetPending = false
		saved = true
	}

	setConditions, err := r.setsNodeConditions(ctx, skyhook.GetSkyhook().NodeWright)
	if err != nil {
		errs = append(errs, err)
	}

	for _, node := range skyhook.GetNodes() {
		if node.Changed() {
			originalNode, _ := clusterState.tracker.GetOriginal(node.GetNode()).(*corev1.Node)
			err := r.saveNodeChanges(ctx, originalNode, node, skyhook.GetSkyhook().Name)
			if err != nil {
				errs = append(errs, fmt.Errorf("error patching node [%s]: %w", node.GetNode().Name, err))
			}
			saved = true

			err = r.UpsertNodeLabelsAnnotationsPackages(ctx, skyhook.GetSkyhook(), node.GetNode())
			if err != nil {
				errs = append(errs, fmt.Errorf("error upserting labels, annotations, and packages config map for node [%s]: %w", node.GetNode().Name, err))
			}

			if node.IsComplete() {
				r.recorder.Eventf(node.GetNode(), nil, EventTypeNormal, EventsReasonSkyhookStateChange, "MarkComplete", "NodeWright [%s] complete.", skyhook.GetSkyhook().Name)

				// since node is complete remove from priority
				skyhook.GetSkyhook().RemoveNodePriority(node.GetNode().Name)
			}
		}

		// updates node's condition
		//
		// The base is snapshotted here, after saveNodeChanges has replaced the object with the one
		// the apiserver returned, so the diff is exactly the conditions UpdateCondition touches.
		// Basing it on the pass's original snapshot instead would re-send whatever the kubelet
		// changed to .status in the meantime, and would carry that snapshot's resourceVersion into
		// the patch body, where the apiserver reads it as a precondition — turning every
		// concurrent write into a 409 that suppresses the whole Skyhook's status update.
		statusBase := node.GetNode().DeepCopy()
		if setConditions {
			node.UpdateCondition()
		}
		if node.Changed() {
			// conditions are in status
			err := r.Status().Patch(ctx, node.GetNode(), client.StrategicMergeFrom(statusBase))
			if err != nil {
				errs = append(errs, fmt.Errorf("error patching node status [%s]: %w", node.GetNode().Name, err))
			}
			saved = true
		}

		if node.GetSkyhook() != nil && node.GetSkyhook().Updated {
			skyhook.GetSkyhook().Updated = true
		}
	}

	if len(errs) == 0 {
		skyhook.UpdateCondition(logger)
	}

	if len(errs) == 0 && skyhook.GetSkyhook().Updated {
		patch := client.MergeFrom(clusterState.tracker.GetOriginal(skyhook.GetSkyhook().NodeWright))
		err := r.patchNodeWrightStatus(ctx, skyhook.GetSkyhook().NodeWright, patch)
		if err != nil {
			errs = append(errs, err)
		}
		saved = true

		if skyhook.GetPriorStatus() != "" && skyhook.GetPriorStatus() != skyhook.Status() {
			// we transitioned, fire event
			r.recorder.Eventf(skyhook.GetSkyhook(), nil, EventTypeNormal, EventsReasonSkyhookStateChange, "Transition", "NodeWright transitioned [%s] -> [%s]", skyhook.GetPriorStatus(), skyhook.Status())
		}
	}

	if len(errs) > 0 {
		saved = false
	}
	return saved, errs
}

// HandleUninstallRequests checks for packages that need uninstall and triggers
// StageUninstall on nodes where the package is at a complete install stage. Returns the
// list of packages that need uninstall pods created.
// A package needs uninstall when:
//   - IsUninstalling()==true (explicit: user set apply=true), OR
//   - UninstallEnabled()==true and the CR is being deleted (finalizer-driven)
func HandleUninstallRequests(skyhook SkyhookNodes) ([]*v1alpha1.Package, error) {
	toUninstall := make([]*v1alpha1.Package, 0)
	beingDeleted := !skyhook.GetSkyhook().DeletionTimestamp.IsZero()
	for _, node := range skyhook.GetNodes() {
		nodeState, err := node.State()
		if err != nil {
			return nil, fmt.Errorf("node %s: reading state in HandleUninstallRequests: %w",
				node.GetNode().Name, err)
		}
		for name, pkg := range skyhook.GetSkyhook().Spec.Packages {
			status, exists := nodeState[pkg.GetUniqueName()]
			if !exists {
				continue // already uninstalled on this node (absent = done)
			}

			needsUninstall := pkg.IsUninstalling() || (beingDeleted && pkg.UninstallEnabled())
			if !needsUninstall && !nodeState.IsUninstallCycleInProgress(pkg.GetUniqueName()) {
				continue
			}

			// Handle packages progressing through the uninstall cycle.
			switch status.Stage {
			case v1alpha1.StageUninstall:
				// All states re-add so ApplyPackage / ProcessInterrupt sees the
				// package. StageUninstall/Complete is not used under the new rules
				// (HandleCompletePod transitions directly to either
				// StageUninstallInterrupt/InProgress or RemoveState), but we re-add
				// it defensively.
				p := skyhook.GetSkyhook().Spec.Packages[name]
				toUninstall = appendIfNotPresent(toUninstall, &p)
				continue

			case v1alpha1.StageUninstallInterrupt:
				if status.State == v1alpha1.StateComplete {
					if err := node.RemoveState(pkg.PackageRef); err != nil {
						return nil, fmt.Errorf("error removing state after uninstall interrupt for %s: %w", name, err)
					}
					zeroOutSkyhookPackageMetrics(skyhook.GetSkyhook().Name, pkg.Name, pkg.Version)
					node.SetStatus(v1alpha1.StatusInProgress)
				} else {
					p := skyhook.GetSkyhook().Spec.Packages[name]
					toUninstall = appendIfNotPresent(toUninstall, &p)
				}
				continue
			}

			// Install-cycle stages (Apply, Config, Interrupt, PostInterrupt, Upgrade):
			// only kick off uninstall from a terminal Complete state. Don't interrupt
			// an install mid-flight — wait for it.
			if status.State != v1alpha1.StateComplete {
				continue
			}
			if err := node.Upsert(pkg.PackageRef, pkg.Image,
				v1alpha1.StateInProgress, v1alpha1.StageUninstall, 0, pkg.ContainerSHA); err != nil {
				return nil, fmt.Errorf("error triggering uninstall for %s: %w", name, err)
			}
			node.SetStatus(v1alpha1.StatusInProgress)
			p := skyhook.GetSkyhook().Spec.Packages[name]
			toUninstall = appendIfNotPresent(toUninstall, &p)
		}
	}
	return toUninstall, nil
}

// HandleCancelledUninstalls resets packages at StageUninstall back to the install pipeline
// when uninstall.apply has been set to false (cancel). For packages where uninstall already
// completed (absent from node state), RunNext will naturally re-apply them.
// Skips cancellation during CR deletion — the finalizer drives uninstall via
// HandleUninstallRequests and must not be interfered with.
func HandleCancelledUninstalls(skyhook SkyhookNodes) error {
	// During CR deletion, the finalizer drives uninstall for enabled packages.
	// Do not cancel those — they must complete for the finalizer to proceed.
	beingDeleted := !skyhook.GetSkyhook().DeletionTimestamp.IsZero()

	for _, node := range skyhook.GetNodes() {
		nodeState, err := node.State()
		if err != nil {
			return fmt.Errorf("node %s: reading state in HandleCancelledUninstalls: %w",
				node.GetNode().Name, err)
		}
		for _, status := range nodeState {
			if status.Stage != v1alpha1.StageUninstall {
				continue
			}
			pkg, exists := skyhook.GetSkyhook().Spec.Packages[status.Name]
			if !exists {
				continue // removed from spec — HandleVersionChange handles
			}
			if pkg.IsUninstalling() {
				continue // still actively uninstalling — not cancelled
			}
			if beingDeleted && pkg.UninstallEnabled() {
				continue // finalizer-driven uninstall — do not cancel
			}
			// Package is at StageUninstall but apply is false → cancelled
			if status.IsActive() {
				// Reset to re-enter install pipeline
				err := node.Upsert(pkg.PackageRef, pkg.Image,
					v1alpha1.StateInProgress, v1alpha1.StageApply, 0, pkg.ContainerSHA)
				if err != nil {
					return fmt.Errorf("error resetting cancelled uninstall for %s: %w", status.Name, err)
				}
				node.SetStatus(v1alpha1.StatusInProgress)
			}
		}
	}
	return nil
}

// appendIfNotPresent appends a package to the list if not already present (by name+version).
func appendIfNotPresent(list []*v1alpha1.Package, pkg *v1alpha1.Package) []*v1alpha1.Package {
	for _, existing := range list {
		if existing.Name == pkg.Name && existing.Version == pkg.Version {
			return list
		}
	}
	return append(list, pkg)
}

// filterUninstallForNode keeps only the packages from toUninstall that are
// still tracked in nodeState. HandleUninstallRequests and HandleVersionChange
// build toUninstall globally across all of a Skyhook's nodes, so a package
// may be pending uninstall on one node while already absent on another;
// feeding those absent entries into ApplyPackage would fall through to
// StageApply and re-install a package the user explicitly uninstalled.
func filterUninstallForNode(toUninstall []*v1alpha1.Package, nodeState v1alpha1.NodeState) []*v1alpha1.Package {
	filtered := make([]*v1alpha1.Package, 0, len(toUninstall))
	for _, pkg := range toUninstall {
		if _, inState := nodeState[pkg.GetUniqueName()]; !inState {
			continue
		}
		filtered = append(filtered, pkg)
	}
	return filtered
}

// shouldSkipApplyForUninstall reports whether a package should be filtered
// out of a node's runnable set because uninstall is either in progress on
// this node or has already completed. Mirrors HandleUninstallRequests'
// needsUninstall predicate: a finalizer-driven delete (beingDeleted &&
// UninstallEnabled) counts as "uninstall requested" even when the spec's
// Uninstall.Apply is false, which IsUninstalling alone would miss.
func shouldSkipApplyForUninstall(pkg *v1alpha1.Package, nodeState v1alpha1.NodeState, beingDeleted bool) bool {
	if nodeState.IsUninstallCycleInProgress(pkg.GetUniqueName()) {
		return true
	}
	uninstallRequested := pkg.IsUninstalling() || (beingDeleted && pkg.UninstallEnabled())
	return uninstallRequested && nodeState.IsUninstalled(pkg.GetUniqueName())
}

// HandleVersionChange updates the state for the node or skyhook if a version is changed on a package
func HandleVersionChange(skyhook SkyhookNodes) ([]*v1alpha1.Package, error) {
	toUninstall := make([]*v1alpha1.Package, 0)
	versionChangeDetected := false

	for _, node := range skyhook.GetNodes() {
		nodeState, err := node.State()
		if err != nil {
			return nil, fmt.Errorf("node %s: reading state in HandleVersionChange: %w",
				node.GetNode().Name, err)
		}

		for _, packageStatus := range nodeState {
			_package, exists := skyhook.GetSkyhook().Spec.Packages[packageStatus.Name]

			// Skip packages where uninstall has started on this node — handled by HandleUninstallRequests.
			// Uses node annotation (StageUninstall) as source of truth, not the spec's apply flag.
			if exists && nodeState.IsUninstallCycleInProgress(_package.GetUniqueName()) {
				continue
			}

			if exists && _package.Version == packageStatus.Version {
				continue // no uninstall needed for package
			}

			if !exists {
				// Package removed from spec. The webhook blocks removal of
				// enabled=true packages unless the package is already fully
				// uninstalled on all nodes, so if we reach here the package
				// was enabled=false (or unset). Per D2 semantics, leave the
				// node state entry in place — non-absent signals to the user
				// that the package's files are still on the node (no
				// uninstall.sh ran). The operator no longer tracks it; any
				// future spec changes are what would clean it up.
				skyhook.GetSkyhook().RemoveConfigUpdates(packageStatus.Name)
				continue
			} else if exists && _package.Version != packageStatus.Version {
				comparison := version.Compare(_package.Version, packageStatus.Version)
				if comparison == -2 {
					return nil, errors.New("error comparing package versions: invalid version string provided enabling webhooks validates versions before being applied")
				}

				if comparison == 1 {
					// Upgrade path.
					_packageStatus, found := node.PackageStatus(_package.GetUniqueName())
					if found && _packageStatus.Stage == v1alpha1.StageUpgrade {
						continue
					}

					// start upgrade of package
					err := node.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateInProgress, v1alpha1.StageUpgrade, 0, _package.ContainerSHA)
					if err != nil {
						return nil, fmt.Errorf("error updating node status: %w", err)
					}
					// Only a pass that records an upgrade counts as a version change. A node keeps its
					// old entry until its upgrade Job completes, so later passes see it again; resetting
					// on those would restart the batch sequence and the failure count every pass.
					versionChangeDetected = true
				} else {
					// Downgrade: no-op. Webhook rejects downgrades of enabled=true packages
					// unless the package is already fully uninstalled. For enabled=false
					// packages, the old-version state stays in node state per D2 semantics
					// (non-absent = "not cleanly uninstalled, just superseded").
					continue
				}
			}

			// remove all config updates for the package since it's being uninstalled or
			// upgraded. NOTE: The config updates must be removed whenever the version changes
			// or else the package interrupt may be skipped if there is one.
			// Use packageStatus.Name (from node state) since _package may be zero-value when
			// the package has been removed from spec.
			skyhook.GetSkyhook().RemoveConfigUpdates(packageStatus.Name)

			// Only a node already InProgress stays InProgress. Batch selection counts every
			// InProgress node as admitted and caps only the sticky rest, so promoting any other
			// node would put it in the batch past the interruption budget. A picked node left
			// Waiting stays in the batch through NodePriority; the rest wait for createNewBatch.
			if node.Status() != v1alpha1.StatusInProgress {
				node.SetStatus(v1alpha1.StatusWaiting)
			}
		}
	}

	// Auto-reset batch state when version changes are detected (if configured)
	if versionChangeDetected && skyhook.GetSkyhook().ShouldResetBatchStateOnCompletion(skyhook.GetDeploymentPolicy()) {
		resetSkyhookBatchState(skyhook)
		skyhook.GetSkyhook().VersionChangeResetPending = true
	}

	return toUninstall, nil
}

// helper for get a point to a ref
func ptr[E any](e E) *E {
	return &e
}

// generateSafeName generates a consistent name for Kubernetes resources that is unique
// while staying within the specified character limit
func generateSafeName(maxLen int, nameParts ...string) string {
	name := strings.Join(nameParts, "-")
	// Replace dots with dashes as they're not allowed in resource names
	name = strings.ReplaceAll(name, ".", "-")

	unique := sha256.Sum256([]byte(name))
	uniqueStr := hex.EncodeToString(unique[:])[:8]

	maxlen := maxLen - len(uniqueStr) - 1
	if len(name) > maxlen {
		name = name[:maxlen]
	}

	return strings.ToLower(fmt.Sprintf("%s-%s", name, uniqueStr))
}

func (r *SkyhookReconciler) UpsertNodeLabelsAnnotationsPackages(ctx context.Context, skyhook *wrapper.Skyhook, node *corev1.Node) error {
	if !r.opts.NodeMetadataConfigMaps {
		return nil
	}

	// No work to do if there is no labels or annotations for node
	if len(node.Labels) == 0 && len(node.Annotations) == 0 {
		return nil
	}

	annotations, err := json.Marshal(node.Annotations)
	if err != nil {
		return fmt.Errorf("error converting annotations into byte array: %w", err)
	}

	labels, err := json.Marshal(node.Labels)
	if err != nil {
		return fmt.Errorf("error converting labels into byte array: %w", err)
	}

	// marshal intermediary package metadata for the agent
	metadata := NewSkyhookMetadata(r.opts, skyhook)
	packages, err := metadata.Marshal()
	if err != nil {
		return fmt.Errorf("error converting packages into byte array: %w", err)
	}

	configMapName := generateSafeName(253, skyhook.Name, node.Name, "metadata")
	newCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: r.opts.Namespace,
			Labels: map[string]string{
				fmt.Sprintf("%s/skyhook-node-meta", v1alpha1.METADATA_PREFIX): skyhook.Name,
			},
			Annotations: map[string]string{
				fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX):      skyhook.Name,
				fmt.Sprintf("%s/Node.name", v1alpha1.METADATA_PREFIX): node.Name,
			},
		},
		Data: map[string]string{
			"annotations.json": string(annotations),
			"labels.json":      string(labels),
			"packages.json":    string(packages),
		},
	}

	if err := ctrl.SetControllerReference(skyhook.NodeWright, newCM, r.scheme); err != nil {
		return fmt.Errorf("error setting ownership: %w", err)
	}

	existingConfigMap := &corev1.ConfigMap{}
	err = r.Get(ctx, client.ObjectKey{Namespace: r.opts.Namespace, Name: configMapName}, existingConfigMap)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// create
			err := r.Create(ctx, newCM)
			if err != nil {
				return fmt.Errorf("error creating config map [%s]: %w", newCM.Name, err)
			}
		} else {
			return fmt.Errorf("error getting config map: %w", err)
		}
	} else {
		if !reflect.DeepEqual(existingConfigMap.Data, newCM.Data) {
			// update
			err := r.Update(ctx, newCM)
			if err != nil {
				return fmt.Errorf("error updating config map [%s]: %w", newCM.Name, err)
			}
		}
	}

	return nil
}

// pendingRetryInterval is the requeue delay for an otherwise idle pass that left
// something to retry: a ConfigMap diff HandleConfigUpdates cannot yet apply because
// the completedNodes gate is closed (issue #245), or a node whose runtime-required
// taint could not be applied. Without it the only fallback is the 10m MaxInterval
// requeue, which leaves an owned ConfigMap diverged from spec, or a node untainted,
// for minutes. Short enough to heal quickly, long enough not to spin the
// grab-the-world reconcile while a node works through an interrupt cycle or a denial
// persists. A pass with work in flight requeues sooner, and a rebooted node waiting
// on its taint usually leaves a NodeWright incomplete, so its taint is retried at
// that pace instead.
const pendingRetryInterval = 30 * time.Second

// drainBlockedEvictionInterval is how long DrainNode waits after a PodDisruptionBudget
// refuses an eviction on a node before it evicts on that node again. A refusal is a wait
// state rather than a reconcile error, so nothing backs it off, and without this the 2s
// reconcile cadence re-attempts the eviction on every pass for as long as the budget holds
// (issue #632). It throttles the attempt, not the pass, so other nodes and NodeWrights keep
// the 2s cadence. Short enough to pick up a budget that regains headroom promptly, long
// enough not to load the eviction API while it has none.
const drainBlockedEvictionInterval = 30 * time.Second

// HandleConfigUpdates checks whether the configMap on a package was updated and if it was the configmap will
// be updated and the package will be put into config mode once every node is complete or one is erroring
// at config, interrupt or post-interrupt. Then every node at config, interrupt, post-interrupt or complete
// is reset to config; nodes at uninstall, apply or upgrade, or without the package, are left alone.
//
// The second return value (pendingSync) reports that a ConfigMap diff was observed
// but could not be applied this reconcile because the completedNodes gate was
// closed; the caller should requeue so the write is retried once the gate opens.
func (r *SkyhookReconciler) HandleConfigUpdates(ctx context.Context, clusterState *clusterState, skyhook SkyhookNodes, _package v1alpha1.Package, oldConfigMap, newConfigMap *corev1.ConfigMap) (bool, bool, error) {
	completedNodes, nodeCount := 0, len(skyhook.GetNodes())
	erroringNode := false
	// nodes moved back to config: every node at config, interrupt or post-interrupt, plus complete
	// ones. Nodes missing the package or at uninstall, apply or upgrade are left alone: they are
	// earlier in the lifecycle and reach config on their own with the new ConfigMap.
	resettable := make(map[string]struct{}, nodeCount)

	// if configmap changed
	if !reflect.DeepEqual(oldConfigMap.Data, newConfigMap.Data) {
		for _, node := range skyhook.GetNodes() {
			exists, err := r.JobExists(ctx, node.GetNode().Name, skyhook.GetSkyhook().Name, &_package)
			if err != nil {
				return false, false, fmt.Errorf("checking package pod existence on node %s for package %s: %w",
					node.GetNode().Name, _package.GetUniqueName(), err)
			}

			if !exists && node.IsPackageComplete(_package) {
				completedNodes++
			}

			packageStatus, found := node.PackageStatus(_package.GetUniqueName())
			if found {
				switch packageStatus.Stage {
				case v1alpha1.StageConfig, v1alpha1.StageInterrupt, v1alpha1.StagePostInterrupt:
					resettable[node.GetNode().Name] = struct{}{}
					// an erroring node in config, interrupt or post-interrupt opens the gate
					if packageStatus.State == v1alpha1.StateErroring {
						erroringNode = true
					}
				}
			}
			if node.IsPackageComplete(_package) {
				resettable[node.GetNode().Name] = struct{}{}
			}
		}

		// if the update is complete or there is an erroring node put the package back into
		// the config mode and update the config map
		if completedNodes == nodeCount || erroringNode {
			// get the keys in the configmap that changed
			newConfigUpdates := make([]string, 0)
			for key, new_val := range newConfigMap.Data {
				if old_val, exists := oldConfigMap.Data[key]; !exists || old_val != new_val {
					newConfigUpdates = append(newConfigUpdates, key)
				}
			}

			// if updates completed then clear out old config updates as they are finished
			if completedNodes == nodeCount {
				skyhook.GetSkyhook().RemoveConfigUpdates(_package.Name)
			}

			// Add the new changed keys to the config updates
			skyhook.GetSkyhook().AddConfigUpdates(_package.Name, newConfigUpdates...)

			for _, node := range skyhook.GetNodes() {
				if _, ok := resettable[node.GetNode().Name]; !ok {
					continue
				}

				// clear unfinished or timed-out executors still running on the old ConfigMap so the
				// config stage re-runs with the new one
				if err := r.deleteConfigUpdateExecutors(ctx, node, skyhook.GetSkyhook().Name, &_package); err != nil {
					return false, false, err
				}

				err := node.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateInProgress, v1alpha1.StageConfig, 0, _package.ContainerSHA)
				if err != nil {
					return false, false, fmt.Errorf("error upserting node status [%s]: %w", node.GetNode().Name, err)
				}

				node.SetStatus(v1alpha1.StatusInProgress)
			}

			_, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook)
			if len(errs) > 0 {
				return false, false, utilerrors.NewAggregate(errs)
			}

			// update config map
			err := r.Update(ctx, newConfigMap)
			if err != nil {
				return false, false, fmt.Errorf("error updating config map [%s]: %w", newConfigMap.Name, err)
			}

			// A node already at (config, in_progress) is unchanged by the reset above, so nothing was
			// written for it, and a completion JobReconciler recorded after this pass read the node
			// would stand on the old data. Now that the ConfigMap is replaced, any later completion
			// fails the config-hash check, so rewriting from a fresh read closes the rest.
			// Try every node: the next pass sees no diff, so a node skipped here is not retried.
			var restartErrs []error
			for name := range resettable {
				if err := r.restartConfigStage(ctx, name, skyhook.GetSkyhook().Name, &_package); err != nil {
					restartErrs = append(restartErrs, err)
				}
			}
			if len(restartErrs) > 0 {
				return false, false, utilerrors.NewAggregate(restartErrs)
			}

			return true, false, nil
		}

		// Diff observed but the gate is closed (no node has completed the package
		// and none is erroring). Defer the CM write and ask the caller to requeue
		// so we retry once the gate opens, rather than relying on the 10m fallback.
		return false, true, nil
	}

	return false, false, nil
}

// restartConfigStage puts the package back at (config, in_progress) on a node from a fresh read, if a
// concurrent writer moved it on from the reset HandleConfigUpdates made. An entry that is gone, or at
// a stage the reset does not own (uninstall, apply, upgrade), is left alone. It reads uncached: a
// completion the cache has not seen yet would otherwise look like (config, in_progress) and be kept.
func (r *SkyhookReconciler) restartConfigStage(ctx context.Context, nodeName, skyhookName string, _package *v1alpha1.Package) error {
	return patchNodeStateUncached(ctx, r.dal, r.uncached, r.Client, nodeName, func(node *corev1.Node) (bool, error) {
		skyhookNode, err := wrapper.NewSkyhookNodeOnly(node, skyhookName)
		if err != nil {
			return false, fmt.Errorf("creating node wrapper for %s: %w", nodeName, err)
		}
		status, found := skyhookNode.PackageStatus(_package.GetUniqueName())
		if !found {
			return false, nil
		}
		switch status.Stage {
		case v1alpha1.StageConfig, v1alpha1.StageInterrupt, v1alpha1.StagePostInterrupt:
		default:
			return false, nil
		}
		if status.Stage == v1alpha1.StageConfig && status.State == v1alpha1.StateInProgress {
			return false, nil
		}
		if err := skyhookNode.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateInProgress, v1alpha1.StageConfig, 0, _package.ContainerSHA); err != nil {
			return false, fmt.Errorf("restarting config stage on node %s: %w", nodeName, err)
		}
		return true, nil
	})
}

func (r *SkyhookReconciler) UpsertConfigmaps(ctx context.Context, skyhook SkyhookNodes, clusterState *clusterState) (bool, bool, error) {
	updated := false
	pendingSync := false

	var list corev1.ConfigMapList
	err := r.List(ctx, &list, client.InNamespace(r.opts.Namespace), client.MatchingLabels{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.GetSkyhook().Name})
	if err != nil {
		return false, false, fmt.Errorf("error listing config maps while upserting: %w", err)
	}

	existingCMs := make(map[string]corev1.ConfigMap)
	for _, cm := range list.Items {
		existingCMs[cm.Name] = cm
	}

	// clean up from an update
	shouldExist := make(map[string]struct{})
	for _, _package := range skyhook.GetSkyhook().Spec.Packages {
		shouldExist[packageConfigMapName(skyhook.GetSkyhook().Name, _package.Name, _package.Version)] = struct{}{}
	}

	for k, v := range existingCMs {
		if _, ok := shouldExist[k]; !ok {
			// delete
			err := r.Delete(ctx, &v)
			if err != nil {
				return false, false, fmt.Errorf("error deleting existing config map [%s] while upserting: %w", v.Name, err)
			}
		}
	}

	// Build set of packages that are being uninstalled on any node (source of truth).
	// A failed state read on any node must propagate: if we silently skip an
	// unreadable node, we might miss a package mid-uninstall on that node and
	// then blow away its ConfigMap in the loop below, interfering with the
	// in-progress uninstall. Surface the error so the reconcile requeues and
	// the user-visible NodeStateMalformed condition (set at the top of
	// Reconcile) stays accurate.
	uninstallingPkgs := make(map[string]bool)
	for _, node := range skyhook.GetNodes() {
		ns, err := node.State()
		if err != nil {
			return false, false, fmt.Errorf("node %s: reading state while upserting configmaps: %w",
				node.GetNode().Name, err)
		}
		for _, _package := range skyhook.GetSkyhook().Spec.Packages {
			if ns.IsUninstallCycleInProgress(_package.GetUniqueName()) {
				uninstallingPkgs[_package.Name] = true
			}
		}
	}

	for _, _package := range skyhook.GetSkyhook().Spec.Packages {
		if uninstallingPkgs[_package.Name] {
			continue // config changes should not interfere with an in-progress uninstall
		}
		if len(_package.ConfigMap) > 0 {

			newCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      packageConfigMapName(skyhook.GetSkyhook().Name, _package.Name, _package.Version),
					Namespace: r.opts.Namespace,
					Labels: map[string]string{
						fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.GetSkyhook().Name,
					},
					Annotations: map[string]string{
						fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX):            skyhook.GetSkyhook().Name,
						fmt.Sprintf("%s/Package.Name", v1alpha1.METADATA_PREFIX):    _package.Name,
						fmt.Sprintf("%s/Package.Version", v1alpha1.METADATA_PREFIX): _package.Version,
					},
				},
				Data: _package.ConfigMap,
			}
			// set owner of CM to the SCR, which will clean up the CM in delete of the SCR
			if err := ctrl.SetControllerReference(skyhook.GetSkyhook().NodeWright, newCM, r.scheme); err != nil {
				return false, false, fmt.Errorf("error setting ownership of cm: %w", err)
			}

			if existingCM, ok := existingCMs[packageConfigMapName(skyhook.GetSkyhook().Name, _package.Name, _package.Version)]; ok {
				updatedConfigMap, pendingConfigSync, err := r.HandleConfigUpdates(ctx, clusterState, skyhook, _package, &existingCM, newCM)
				if err != nil {
					return false, false, fmt.Errorf("error updating config map [%s]: %w", newCM.Name, err)
				}
				if updatedConfigMap {
					updated = true
				}
				if pendingConfigSync {
					pendingSync = true
				}
			} else {
				// create
				err := r.Create(ctx, newCM)
				if err != nil {
					return false, false, fmt.Errorf("error creating config map [%s]: %w", newCM.Name, err)
				}
			}
		}
	}

	return updated, pendingSync, nil
}

func (r *SkyhookReconciler) IsDrained(ctx context.Context, skyhookNode wrapper.SkyhookNode) (bool, error) {

	pods, err := r.dal.GetPods(ctx, client.MatchingFields{
		fieldSelectorNodeName: skyhookNode.GetNode().Name,
	})
	if err != nil {
		return false, err
	}

	if pods == nil || len(pods.Items) == 0 {
		return true, nil
	}

	options := drain.OptionsFromConfig(skyhookNode.GetSkyhook().Spec.DrainConfig)
	options.PackageNamespace = r.opts.Namespace
	for _, pod := range pods.Items {
		if drain.DecidePod(&pod, options).BlocksDrain() {
			return false, nil
		}
	}

	return true, nil
}

// HandleFinalizer returns true only if we container is deleted and we handled it completely, else false.
// For Skyhooks with UninstallEnabled packages, this uses a multi-reconcile flow:
// Phase 1: trigger uninstall for enabled packages, return false to requeue
// Phase 2: check completion, requeue if still in progress
// Phase 3: cleanup (zero metrics, remove node conditions, uncordon, remove SCR metadata, remove finalizer)
func (r *SkyhookReconciler) HandleFinalizer(ctx context.Context, skyhook SkyhookNodes, clusterState *clusterState) (bool, error) {
	if skyhook.GetSkyhook().DeletionTimestamp.IsZero() { // if not deleted, and does not have our finalizer, add it
		if !controllerutil.ContainsFinalizer(skyhook.GetSkyhook().NodeWright, SkyhookFinalizer) {
			patch := client.MergeFromWithOptions(
				skyhook.GetSkyhook().NodeWright.DeepCopy(),
				client.MergeFromWithOptimisticLock{},
			)
			controllerutil.AddFinalizer(skyhook.GetSkyhook().NodeWright, SkyhookFinalizer)

			if err := r.Patch(ctx, skyhook.GetSkyhook().NodeWright, patch); err != nil {
				return false, fmt.Errorf("error patching nodewright to add finalizer: %w", err)
			}
		}
	} else { // being deleted
		if controllerutil.ContainsFinalizer(skyhook.GetSkyhook().NodeWright, SkyhookFinalizer) {

			// Phase 2: scan uninstall-enabled packages across all nodes to
			// decide whether to block, wait, or proceed to Phase 3. Capture
			// both a state-read error (if any) and whether any uninstall-
			// enabled package is still tracked in nodeState.
			var stateErr error
			hasPendingUninstall := false
			for _, pkg := range skyhook.GetSkyhook().Spec.Packages {
				if !pkg.UninstallEnabled() {
					continue
				}
				for _, node := range skyhook.GetNodes() {
					nodeState, err := node.State()
					if err != nil {
						stateErr = fmt.Errorf(
							"error reading node state for finalizer on node %s: %w",
							node.GetNode().Name, err,
						)
						break
					}
					if _, inState := nodeState[pkg.GetUniqueName()]; inState {
						hasPendingUninstall = true
					}
				}
				if stateErr != nil {
					break
				}
			}

			switch {
			case stateErr != nil:
				// Malformed nodeState: we can't safely decide what to
				// preserve or what still needs uninstalling. NodeStateMalformed
				// is set separately at the top of reconcile; surface
				// DeletionBlocked too so the impact on deletion is explicit.
				// Return the error so controller-runtime retries with backoff —
				// the user must repair the annotation to proceed.
				wrapper.AddSkyhookCondition(skyhook.GetSkyhook(), metav1.Condition{
					Type:               wrapper.SkyhookConditionDeletionBlocked,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: skyhook.GetSkyhook().Generation,
					LastTransitionTime: metav1.Now(),
					Reason:             "MalformedNodeState",
					Message: "Cannot safely delete NodeWright: malformed nodeState on one or more nodes. " +
						"Repair the nodeState annotation before deletion.",
				})
				r.recorder.Eventf(
					skyhook.GetSkyhook().NodeWright,
					nil,
					corev1.EventTypeWarning,
					"DeletionBlocked",
					"BlockDelete",
					"Cannot delete NodeWright %s: malformed nodeState. Repair and retry.",
					skyhook.GetSkyhook().Name,
				)
				if _, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook); len(errs) > 0 {
					return false, utilerrors.NewAggregate(errs)
				}
				return false, stateErr

			case skyhook.IsPaused() && hasPendingUninstall:
				// Paused Skyhooks cannot drive uninstall (processSkyhooksPerNode
				// short-circuits). Block deletion so the user unpauses and
				// lets uninstall run rather than silently leaving host-side
				// remnants — pause is a temporary "resume later" signal.
				wrapper.AddSkyhookCondition(skyhook.GetSkyhook(), metav1.Condition{
					Type:               wrapper.SkyhookConditionDeletionBlocked,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: skyhook.GetSkyhook().Generation,
					LastTransitionTime: metav1.Now(),
					Reason:             "PausedWithPendingUninstall",
					Message: "NodeWright is paused with uninstall-enabled packages still tracked in nodeState. " +
						"Unpause to let uninstall complete before deletion.",
				})
				r.recorder.Eventf(
					skyhook.GetSkyhook().NodeWright,
					nil,
					corev1.EventTypeWarning,
					"DeletionBlocked",
					"BlockDelete",
					"Cannot delete NodeWright %s: paused with uninstall work pending. Unpause to proceed.",
					skyhook.GetSkyhook().Name,
				)
				if _, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook); len(errs) > 0 {
					return false, utilerrors.NewAggregate(errs)
				}
				return false, nil

			case skyhook.IsDisabled() && hasPendingUninstall:
				// Disabled Skyhooks also can't drive uninstall
				// (processSkyhooksPerNode short-circuits on disable).
				// uninstall.enabled=true packages are an explicit request to
				// run uninstall scripts before the CR goes away; allowing
				// deletion here would silently leave host-side state that
				// should have been cleaned up. Block and require the user
				// to re-enable the Skyhook so the uninstall flow can run.
				wrapper.AddSkyhookCondition(skyhook.GetSkyhook(), metav1.Condition{
					Type:               wrapper.SkyhookConditionDeletionBlocked,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: skyhook.GetSkyhook().Generation,
					LastTransitionTime: metav1.Now(),
					Reason:             "DisabledWithPendingUninstall",
					Message: "NodeWright is disabled with uninstall-enabled packages still tracked in nodeState. " +
						"Re-enable the NodeWright to let uninstall complete before deletion.",
				})
				r.recorder.Eventf(
					skyhook.GetSkyhook().NodeWright,
					nil,
					corev1.EventTypeWarning,
					"DeletionBlocked",
					"BlockDelete",
					"Cannot delete NodeWright %s: disabled with uninstall work pending. Re-enable to proceed.",
					skyhook.GetSkyhook().Name,
				)
				if _, errs := r.SaveNodesAndSkyhook(ctx, clusterState, skyhook); len(errs) > 0 {
					return false, utilerrors.NewAggregate(errs)
				}
				return false, nil

			case hasPendingUninstall:
				// Normal path: wait for the main reconcile to drive packages
				// out of nodeState via the uninstall flow
				// (processSkyhooksPerNode → RunSkyhookPackages →
				// HandleUninstallRequests → ApplyPackage). The finalizer only
				// gates cleanup.
				wrapper.RemoveSkyhookConditionTypes(skyhook.GetSkyhook(), wrapper.SkyhookConditionDeletionBlocked)
				return false, nil

			default:
				// No pending uninstall — proceed to Phase 3.
				wrapper.RemoveSkyhookConditionTypes(skyhook.GetSkyhook(), wrapper.SkyhookConditionDeletionBlocked)
			}

			// Phase 3: All enabled packages uninstalled (or none exist). Cleanup.
			errs := make([]error, 0)
			nw := skyhook.GetSkyhook().NodeWright
			var taintCandidates []corev1.ObjectReference

			// zero out all the metrics related to this skyhook both skyhook and packages
			zeroOutSkyhookMetrics(skyhook)

			for _, node := range skyhook.GetNodes() {
				current := node.GetNode()
				if nw.Spec.RuntimeRequired {
					// A metadata patch can refresh the object with a replacement node's UID.
					taintCandidates = append(taintCandidates, corev1.ObjectReference{Name: current.Name, UID: current.UID})
				}
				if err := r.cleanupNodeOnDelete(ctx, node); err != nil {
					errs = append(errs, err)
				}
			}

			// The completion path only considers nodes some runtime-required NodeWright still
			// selects, so a node this one leaves gated would otherwise stay NoSchedule for good.
			// No cordon follows: runtimeRequiredCordonAfter hands off a node that completed.
			taintsToRemove := r.opts.GetRuntimeRequiredTaints()
			for _, node := range taintCandidates {
				if err := r.removeRuntimeRequiredTaints(ctx, node.Name, node.UID, taintsToRemove, false, nw); err != nil {
					errs = append(errs, fmt.Errorf("error removing runtime-required taints from node [%s] in finalizer: %w", node.Name, err))
				}
			}

			if len(errs) > 0 { // we errored, so we need to return error, otherwise we would release the skyhook when we didnt finish
				return false, utilerrors.NewAggregate(errs)
			}

			// Write status BEFORE removing the finalizer:
			// removing the last finalizer lets the apiserver delete the object
			// immediately, so a status update afterward would race that deletion into a
			// spurious NotFound.
			statusPatch := client.MergeFrom(clusterState.tracker.GetOriginal(skyhook.GetSkyhook().NodeWright))
			if err := r.patchNodeWrightStatus(ctx, skyhook.GetSkyhook().NodeWright, statusPatch); err != nil {
				return false, fmt.Errorf("error patching nodewright status: %w", err)
			}

			patch := client.MergeFromWithOptions(
				skyhook.GetSkyhook().NodeWright.DeepCopy(),
				client.MergeFromWithOptimisticLock{},
			)
			controllerutil.RemoveFinalizer(skyhook.GetSkyhook().NodeWright, SkyhookFinalizer)
			if err := r.Patch(ctx, skyhook.GetSkyhook().NodeWright, patch); err != nil {
				return false, fmt.Errorf("error patching nodewright removing finalizer: %w", err)
			}

			return true, nil
		}
	}
	return false, nil
}

// cleanupNodeOnDelete removes the deleted NodeWright's node conditions, cordon and metadata from
// the node. The conditions go first: if that write fails, the node is left as the NodeWright
// selected it, so the next pass retries all of it.
func (r *SkyhookReconciler) cleanupNodeOnDelete(ctx context.Context, node wrapper.SkyhookNode) error {
	if owned := node.ConditionTypes(); len(owned) > 0 {
		patch, err := removeConditionsPatch(owned)
		if err != nil {
			return fmt.Errorf("error building the condition removal for node [%s] in finalizer: %w", node.GetNode().Name, err)
		}
		if err := r.Status().Patch(ctx, node.GetNode(), patch); err != nil {
			return fmt.Errorf("error removing conditions from node [%s] in finalizer: %w", node.GetNode().Name, err)
		}
	}

	patch := client.StrategicMergeFrom(node.GetNode().DeepCopy())

	node.Uncordon()
	node.CleanupSCRMetadata()

	// if this doesn't change the node then don't patch
	if node.Changed() {
		if err := r.Patch(ctx, node.GetNode(), patch); err != nil {
			return fmt.Errorf("error patching node [%s] in finalizer: %w", node.GetNode().Name, err)
		}
	}
	return nil
}

// removeConditionsPatch deletes each of the given node conditions by type and leaves every other
// condition as the apiserver has it. A diff against the node as read would send a list the removal
// left empty as null, which clears every condition, including any the kubelet added since the read.
func removeConditionsPatch(conditionTypes []corev1.NodeConditionType) (client.Patch, error) {
	deletes := make([]map[string]string, 0, len(conditionTypes))
	for _, t := range conditionTypes {
		deletes = append(deletes, map[string]string{"type": string(t), "$patch": "delete"})
	}
	data, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": deletes}})
	if err != nil {
		return nil, err
	}
	return client.RawPatch(types.StrategicMergePatchType, data), nil
}

// HasNonInterruptWork returns true and the list of running or pending pod names if pods are running on the node that match the SCR selector
func (r *SkyhookReconciler) HasNonInterruptWork(ctx context.Context, skyhookNode wrapper.SkyhookNode) (bool, []string, error) {

	selector, err := metav1.LabelSelectorAsSelector(&skyhookNode.GetSkyhook().Spec.PodNonInterruptLabels)
	if err != nil {
		return false, nil, fmt.Errorf("error creating selector: %w", err)
	}

	if selector.Empty() { // when selector is empty it does not do any selecting, ie will return all pods on node.
		return false, nil, nil
	}

	pods, err := r.dal.GetPods(ctx,
		client.MatchingLabelsSelector{Selector: selector},
		client.MatchingFields{
			fieldSelectorNodeName: skyhookNode.GetNode().Name,
		},
	)
	if err != nil {
		return false, nil, fmt.Errorf("error getting pods: %w", err)
	}

	if pods == nil || len(pods.Items) == 0 {
		return false, nil, nil
	}

	var podNames []string
	for _, pod := range pods.Items {
		switch pod.Status.Phase {
		case corev1.PodRunning, corev1.PodPending:
			podName := pod.Name
			if pod.Namespace != "" {
				podName = fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
			}
			podNames = append(podNames, podName)
		}
	}

	if len(podNames) > 0 {
		sort.Strings(podNames)
		return true, podNames, nil
	}

	return false, nil, nil
}

func (r *SkyhookReconciler) HasRunningPackages(ctx context.Context, skyhookNode wrapper.SkyhookNode) (bool, error) {
	nodeName := skyhookNode.GetNode().Name

	// Any unfinished Job for any package/skyhook on this node counts as running work that an
	// interrupt must wait out (a retained Succeeded Job must not hold the interrupt hostage).
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingFields{indexJobNode: nodeLabelValue(nodeName)},
		client.HasLabels{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX)},
		client.MatchingLabels{jobNodeLabel: nodeLabelValue(nodeName)},
	)
	if err != nil {
		return false, fmt.Errorf("error getting jobs: %w", err)
	}
	if jobs != nil {
		for i := range jobs.Items {
			if !jobFinished(&jobs.Items[i]) {
				return true, nil
			}
		}
	}

	return false, nil
}

func (r *SkyhookReconciler) DrainNode(ctx context.Context, skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package) (drain.DrainResult, error) {
	nodeName := skyhookNode.GetNode().Name
	drained, err := r.IsDrained(ctx, skyhookNode)
	if err != nil {
		return drain.DrainResult{}, err
	}
	if drained {
		skyhookNode.ClearDrainStart()
		r.forgetEvictionRefusal(nodeName)
		return drain.DrainResult{Ready: true}, nil
	}

	drainStartedAt, err := skyhookNode.DrainStartedAt()
	if err != nil {
		return drain.DrainResult{}, fmt.Errorf("error reading drain start for node [%s]: %w", skyhookNode.GetNode().Name, err)
	}

	drainConfig := skyhookNode.GetSkyhook().Spec.DrainConfig
	now := r.now()
	if drainStartedAt == nil {
		skyhookNode.StartDrain(metav1.NewTime(now))
		skyhookNode.SetStatus(v1alpha1.StatusInProgress)
	} else if drainConfig != nil && drain.TimedOut(drainStartedAt, drainConfig.Timeout, now) {
		r.recorder.Eventf(skyhookNode.GetNode(), nil, corev1.EventTypeWarning, EventsReasonSkyhookDrain, "DrainTimeout",
			"drain timed out after [%s] for node [%s] package [%s:%s] from [nodewright:%s]",
			drainConfig.Timeout.Duration,
			skyhookNode.GetNode().Name,
			_package.Name,
			_package.Version,
			skyhookNode.GetSkyhook().Name,
		)
		r.recorder.Eventf(skyhookNode.GetSkyhook().NodeWright, nil, corev1.EventTypeWarning, EventsReasonSkyhookDrain, "DrainTimeout",
			"drain timed out after [%s] for node [%s] package [%s:%s]",
			drainConfig.Timeout.Duration,
			skyhookNode.GetNode().Name,
			_package.Name,
			_package.Version,
		)
		skyhookNode.SetStatus(v1alpha1.StatusErroring)
		// Preserve whatever blockers were last recorded rather than clearing them: this is
		// the moment a stuck drain becomes a user-visible DrainTimeout error, so the
		// condition should keep explaining what was blocking it, not go silent.
		lastBlocked, blockedErr := skyhookNode.DrainBlocked()
		if blockedErr != nil {
			// Report no blockers rather than the error: the caller keeps the recorded value
			// on an error with a nil Blocked, so returning it here would leave the unreadable
			// annotation in place and fail this node on every pass until it is removed by hand.
			// A nil error lets the caller's SetDrainBlocked clear it.
			log.FromContext(ctx).Error(blockedErr, "clearing unreadable drain blockers on a timed-out drain", "node", nodeName, "nodewright", skyhookNode.GetSkyhook().Name)
			return drain.DrainResult{}, nil
		}
		return drain.DrainResult{Blocked: lastBlocked}, nil
	}

	pods, err := r.dal.GetPods(ctx, client.MatchingFields{
		fieldSelectorNodeName: skyhookNode.GetNode().Name,
	})
	if err != nil {
		return drain.DrainResult{}, err
	}

	if pods == nil || len(pods.Items) == 0 {
		return drain.DrainResult{Ready: true}, nil
	}

	options := drain.OptionsFromConfig(skyhookNode.GetSkyhook().Spec.DrainConfig)
	options.PackageNamespace = r.opts.Namespace

	if r.evictionThrottled(nodeName, now) {
		// The throttle is per node, but the blockers a skipped attempt reports are this
		// NodeWright's own, and the caller persists whatever this returns. So skip only while
		// a recorded blocker's pod is still blocking. With none recorded (another NodeWright's
		// attempt was the refused one, or this one's annotation has since been cleared or is
		// unreadable) or none still blocking (the pods left, finished, or began terminating), a
		// skipped pass would report nothing, or pods that no longer block, for up to 30s, so
		// attempt the eviction instead.
		lastBlocked, err := skyhookNode.DrainBlocked()
		if err != nil {
			// Treat it as none recorded rather than returning the error: the caller keeps the
			// recorded value on an error with a nil Blocked, and another NodeWright's refusals
			// can keep the throttle armed, so this node would fail every pass until the
			// annotation is removed by hand. The attempt below overwrites it.
			log.FromContext(ctx).Error(err, "attempting the eviction over unreadable drain blockers", "node", nodeName, "nodewright", skyhookNode.GetSkyhook().Name)
		} else if stillBlocked := blockersStillPending(lastBlocked, pods.Items, options); len(stillBlocked) > 0 {
			return drain.DrainResult{Blocked: stillBlocked}, nil
		}
	}

	r.recorder.Eventf(skyhookNode.GetNode(), nil, EventTypeNormal, EventsReasonSkyhookDrain, "DrainNode",
		"draining node [%s] package [%s:%s] from [nodewright:%s]",
		skyhookNode.GetNode().Name,
		_package.Name,
		_package.Version,
		skyhookNode.GetSkyhook().Name,
	)

	errs := make([]error, 0)
	blocked := make([]drain.BlockedPod, 0)
	waitingForPods := false
	for _, pod := range pods.Items {
		decision := drain.DecidePod(&pod, options)
		switch decision.Action {
		case drain.ActionBlock:
			waitingForPods = true
			if reason, ok := blockReasonFromDrainReason(decision.Reason); ok {
				blocked = append(blocked, drain.BlockedPod{
					Namespace: pod.Namespace,
					Name:      pod.Name,
					Reason:    reason,
				})
			}
		case drain.ActionEvict:
			waitingForPods = true
			eviction := policyv1.Eviction{DeleteOptions: options.EvictionDeleteOptions()}
			err := r.Client.SubResource("eviction").Create(ctx, &pod, &eviction)
			if err != nil {
				if reason, detail, ok := classifyEvictionRejection(err); ok {
					// Timed at the refusal, not the pass's start, so a slow pass does not
					// shorten the window.
					r.recordEvictionRefusal(nodeName, r.now())
					blocked = append(blocked, drain.BlockedPod{
						Namespace: pod.Namespace,
						Name:      pod.Name,
						Reason:    reason,
						Detail:    detail,
					})
				} else {
					errs = append(errs, fmt.Errorf("error evicting pod [%s:%s]: %w", pod.Namespace, pod.Name, err))
				}
			}
		case drain.ActionDelete:
			waitingForPods = true
			err := r.Delete(ctx, &pod, options.DeleteOptions()...)
			if err != nil {
				errs = append(errs, fmt.Errorf("error deleting pod [%s:%s]: %w", pod.Namespace, pod.Name, err))
			}
		}
	}

	if len(errs) > 0 {
		return drain.DrainResult{Blocked: blocked}, utilerrors.NewAggregate(errs)
	}

	return drain.DrainResult{Ready: !waitingForPods, Blocked: blocked}, nil
}

// blockersStillPending returns the recorded blockers whose pods are still on the node and
// still need the drain to evict, delete, or wait on them, in their recorded order. A pod that
// has left the node, finished, or begun terminating is dropped, as an attempt would not report
// it either.
func blockersStillPending(recorded []drain.BlockedPod, pods []corev1.Pod, options drain.Options) []drain.BlockedPod {
	pending := make(map[types.NamespacedName]struct{}, len(pods))
	for i := range pods {
		decision := drain.DecidePod(&pods[i], options)
		if !decision.BlocksDrain() || decision.Reason == drain.ReasonTerminating {
			continue
		}
		pending[types.NamespacedName{Namespace: pods[i].Namespace, Name: pods[i].Name}] = struct{}{}
	}

	stillBlocked := make([]drain.BlockedPod, 0, len(recorded))
	for _, blocked := range recorded {
		if _, ok := pending[types.NamespacedName{Namespace: blocked.Namespace, Name: blocked.Name}]; ok {
			stillBlocked = append(stillBlocked, blocked)
		}
	}
	return stillBlocked
}

func (r *SkyhookReconciler) now() time.Time {
	if r.clock == nil {
		return time.Now()
	}
	return r.clock.Now()
}

// evictionThrottled reports whether a PodDisruptionBudget refused an eviction on nodeName
// less than drainBlockedEvictionInterval before now.
func (r *SkyhookReconciler) evictionThrottled(nodeName string, now time.Time) bool {
	r.evictionRefusalsMu.Lock()
	defer r.evictionRefusalsMu.Unlock()
	refusedAt, ok := r.evictionRefusals[nodeName]
	return ok && now.Sub(refusedAt) < drainBlockedEvictionInterval
}

func (r *SkyhookReconciler) recordEvictionRefusal(nodeName string, now time.Time) {
	r.evictionRefusalsMu.Lock()
	defer r.evictionRefusalsMu.Unlock()
	if r.evictionRefusals == nil {
		r.evictionRefusals = make(map[string]time.Time)
	}
	r.evictionRefusals[nodeName] = now
}

func (r *SkyhookReconciler) forgetEvictionRefusal(nodeName string) {
	r.evictionRefusalsMu.Lock()
	defer r.evictionRefusalsMu.Unlock()
	delete(r.evictionRefusals, nodeName)
}

// pruneEvictionRefusals drops the entries for nodes that no NodeWright in clusterState
// selects, so the map only ever holds nodes the operator may still drain.
func (r *SkyhookReconciler) pruneEvictionRefusals(clusterState *clusterState) {
	selected := make(map[string]struct{})
	for _, skyhook := range clusterState.skyhooks {
		for _, node := range skyhook.GetNodes() {
			selected[node.GetNode().Name] = struct{}{}
		}
	}

	r.evictionRefusalsMu.Lock()
	defer r.evictionRefusalsMu.Unlock()
	for nodeName := range r.evictionRefusals {
		if _, ok := selected[nodeName]; !ok {
			delete(r.evictionRefusals, nodeName)
		}
	}
}

// classifyEvictionRejection inspects a failed eviction create and reports whether it is a
// PodDisruptionBudget rejection (a self-resolving wait state) rather than a genuine error.
// The PDB cause message is copied verbatim — apiserver-generated prose, not a stable contract.
func classifyEvictionRejection(err error) (drain.BlockReason, string, bool) {
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) || !apierrors.IsTooManyRequests(statusErr) {
		return "", "", false
	}
	details := statusErr.ErrStatus.Details
	if details == nil {
		return "", "", false
	}
	for _, cause := range details.Causes {
		if cause.Type == policyv1.DisruptionBudgetCause {
			return drain.BlockReasonPodDisruptionBudget, cause.Message, true
		}
	}
	return "", "", false
}

// blockReasonFromDrainReason maps a drain.Decision reason to the DrainBlocked condition's
// taxonomy. ReasonTerminating is deliberately excluded: an already-terminating pod is not a
// blocker to report, just one drain is still waiting to finish evicting.
func blockReasonFromDrainReason(reason string) (drain.BlockReason, bool) {
	switch reason {
	case drain.ReasonUnmanaged:
		return drain.BlockReasonUnmanagedPod, true
	case drain.ReasonEmptyDir:
		return drain.BlockReasonEmptyDirData, true
	default:
		return "", false
	}
}

// Interrupt should not be called unless safe to do so, IE already cordoned and drained
func (r *SkyhookReconciler) Interrupt(ctx context.Context, skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package, _interrupt *v1alpha1.Interrupt, stage v1alpha1.Stage) error {

	hasPackagesRunning, err := r.HasRunningPackages(ctx, skyhookNode)
	if err != nil {
		return err
	}

	if hasPackagesRunning { // keep waiting...
		return nil
	}

	exists, err := r.JobExists(ctx, skyhookNode.GetNode().Name, skyhookNode.GetSkyhook().Name, _package)
	if err != nil {
		return err
	}
	if exists {
		// nothing to do here, already running
		return nil
	}

	// Ensure the node metadata configmap exists before creating the pod
	// This prevents a race where the pod starts before its required configmap is created
	if err := r.UpsertNodeLabelsAnnotationsPackages(ctx, skyhookNode.GetSkyhook(), skyhookNode.GetNode()); err != nil {
		return fmt.Errorf("error upserting node metadata configmap: %w", err)
	}

	argEncode, err := _interrupt.ToArgs()
	if err != nil {
		return fmt.Errorf("error creating interrupt args: %w", err)
	}

	job := createInterruptJobFromPackage(r.opts, _interrupt, argEncode, _package, skyhookNode.GetSkyhook(), skyhookNode.GetNode().Name, stage)

	if err := setJobPackage(job, skyhookNode.GetSkyhook().NodeWright, _package.Image, stage, _package); err != nil {
		return fmt.Errorf("error setting package on interrupt: %w", err)
	}

	if err := ctrl.SetControllerReference(skyhookNode.GetSkyhook().NodeWright, job, r.scheme); err != nil {
		return fmt.Errorf("error setting ownership: %w", err)
	}

	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return r.handleExistingJob(ctx, job, _package, skyhookNode, stage)
		}
		return fmt.Errorf("error creating interruption job: %w", err)
	}

	if err := skyhookNode.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateInProgress, stage, 0, _package.ContainerSHA); err != nil {
		return fmt.Errorf("error upserting interrupt package: %w", err)
	}

	r.recorder.Eventf(skyhookNode.GetSkyhook().NodeWright, nil, EventTypeNormal, EventsReasonSkyhookInterrupt, "InterruptNode",
		"Interrupting node [%s] package [%s:%s] from [nodewright:%s]",
		skyhookNode.GetNode().Name,
		_package.Name,
		_package.Version,
		skyhookNode.GetSkyhook().Name)

	return nil
}

// nodeInterrupt picks the interrupt to run on a node for the packages about to run, counting a
// package's own interrupt only where that node still owes it.
func nodeInterrupt(node wrapper.SkyhookNode, toRun []*v1alpha1.Package, skyhook *wrapper.Skyhook) (*v1alpha1.Interrupt, string) {
	return fudgeInterruptWithPriority(toRun, skyhook.GetConfigUpdates(), skyhook.GetConfigInterrupts(), node.OwesOwnInterrupt)
}

// interruptContributorsPending reports whether a package in toRun other than owner has an
// interrupt but has not yet reached its interrupt stage. The merged interrupt stands in for each
// of those packages' own, and each is skipped once it gets there. Fired before one of them
// arrives, it lands in the middle of that package's apply or config: the rest of that package's
// work runs after the interrupt, and the package is then either skipped against an interrupt
// that already ran or interrupts the node a second time. HasRunningPackages does not catch this:
// nothing is running between one package's apply and config Jobs.
//
// A package that has finished its config still holds the interrupt until a pass marks it
// skipped. On a serial node the pass stops at the owner once its interrupt fires, so a package
// left at (config, complete) would never be skipped and would interrupt the node again later.
//
// An erroring package does not hold the interrupt, or one failed package would hold every other
// package's interrupt until it is reset. Nor does a package mid-uninstall, whose
// uninstall-interrupt runs without waiting for the others.
func interruptContributorsPending(node wrapper.SkyhookNode, toRun []*v1alpha1.Package, owner *v1alpha1.Package) bool {
	for _, pkg := range toRun {
		if pkg.Name == owner.Name || !node.HasInterrupt(*pkg) {
			continue
		}
		status, found := node.PackageStatus(pkg.GetUniqueName())
		if !found {
			return true
		}
		if status.State == v1alpha1.StateErroring {
			continue
		}
		switch status.Stage {
		case v1alpha1.StageApply, v1alpha1.StageUpgrade, v1alpha1.StageConfig:
			return true
		}
	}
	return false
}

// waitsOnOtherPackages reports whether pkg, held back by ProcessInterrupt, is waiting on other
// packages rather than on its own drain or interrupt: skipped in favour of another package's
// interrupt, or owning the merged interrupt and held at its interrupt stage until the other
// packages sharing it reach theirs (see interruptContributorsPending).
func waitsOnOtherPackages(node wrapper.SkyhookNode, toRun []*v1alpha1.Package, pkg *v1alpha1.Package, owner bool) bool {
	if status, found := node.PackageStatus(pkg.GetUniqueName()); found && status.IsSkipped() {
		return true
	}
	next := node.NextStage(pkg)
	return owner && next != nil && *next == v1alpha1.StageInterrupt && interruptContributorsPending(node, toRun, pkg)
}

// fudgeInterruptWithPriority takes a list of packages, interrupts, and configUpdates and returns the correct merged interrupt to run to handle all the packages
func fudgeInterruptWithPriority(next []*v1alpha1.Package, configUpdates map[string][]string, interrupts map[string][]*v1alpha1.Interrupt, owesOwn func(*v1alpha1.Package) bool) (*v1alpha1.Interrupt, string) {
	var ret *v1alpha1.Interrupt
	var pack string

	// map interrupt to priority
	// A lower priority value means a higher priority and will be used in favor of anything with a higher value
	var priorities = map[v1alpha1.InterruptType]int{
		v1alpha1.REBOOT:               0,
		v1alpha1.RESTART_ALL_SERVICES: 1,
		v1alpha1.SERVICE:              2,
		v1alpha1.NOOP:                 3,
	}

	for _, _package := range next {

		if len(configUpdates[_package.Name]) == 0 {
			interrupts[_package.Name] = []*v1alpha1.Interrupt{}
			if _package.HasInterrupt() {
				interrupts[_package.Name] = append(interrupts[_package.Name], _package.Interrupt)
			}
		} else if owesOwn != nil && owesOwn(_package) {
			// a config change only brings the interrupts its keys match; a package whose own
			// interrupt never ran on this node still owes it
			interrupts[_package.Name] = append(interrupts[_package.Name], _package.Interrupt)
		}
	}

	packageNames := make([]string, 0, len(next))
	for _, pkg := range next {
		packageNames = append(packageNames, pkg.Name)
	}
	sort.Strings(packageNames)

	for _, _package := range packageNames {
		_interrupts, ok := interrupts[_package]
		if !ok {
			continue
		}

		for _, interrupt := range _interrupts {
			// ret is a copy because mergeInterrupt edits it in place, and the interrupts come from
			// the spec shared by every node in the pass: merging into one would leak this node's
			// services into the next node's interrupt.
			if ret == nil { // prime ret, base case
				ret = interrupt.DeepCopy()
				pack = _package
			}

			// short circuit, reboot has highest priority
			switch interrupt.Type {
			case v1alpha1.REBOOT:
				return interrupt, _package
			}

			// check if interrupt is higher priority using the priority_order
			// A lower priority value means a higher priority
			if priorities[interrupt.Type] < priorities[ret.Type] {
				ret = interrupt.DeepCopy()
				pack = _package
			} else if priorities[interrupt.Type] == priorities[ret.Type] {
				mergeInterrupt(ret, interrupt)
			}
		}
	}

	return ret, pack // return merged interrupt and package
}

func mergeInterrupt(left, right *v1alpha1.Interrupt) {

	// make sure both are of type service
	if left.Type != v1alpha1.SERVICE || right.Type != v1alpha1.SERVICE {
		return
	}

	left.Services = merge(left.Services, right.Services)
}

func merge[T cmp.Ordered](left, right []T) []T {
	for _, r := range right {
		if !slices.Contains(left, r) {
			left = append(left, r)
		}
	}
	slices.Sort(left)
	return left
}

// ValidateNodeConfigmaps validates that there are no orphaned or stale config maps for a node
func (r *SkyhookReconciler) ValidateNodeConfigmaps(ctx context.Context, skyhookName string, nodes []wrapper.SkyhookNode) (bool, error) {
	var list corev1.ConfigMapList
	err := r.List(ctx, &list, client.InNamespace(r.opts.Namespace), client.MatchingLabels{fmt.Sprintf("%s/skyhook-node-meta", v1alpha1.METADATA_PREFIX): skyhookName})
	if err != nil {
		return false, fmt.Errorf("error listing config maps: %w", err)
	}

	// No configmaps created by this skyhook, no work needs to be done
	if len(list.Items) == 0 {
		return false, nil
	}

	if !r.opts.NodeMetadataConfigMaps {
		return r.deleteNodeMetadataConfigMaps(ctx, skyhookName, list.Items)
	}

	existingCMs := make(map[string]corev1.ConfigMap)
	for _, cm := range list.Items {
		existingCMs[cm.Name] = cm
	}

	shouldExist := make(map[string]struct{})
	for _, node := range nodes {
		shouldExist[generateSafeName(253, skyhookName, node.GetNode().Name, "metadata")] = struct{}{}
	}

	update := false
	errs := make([]error, 0)
	for k, v := range existingCMs {
		// One already terminating (another controller's finalizer holds it) is not deleted again:
		// the delete would succeed on every pass and cut each reconcile short.
		if _, ok := shouldExist[k]; !ok && v.DeletionTimestamp.IsZero() {
			update = true
			err := r.Delete(ctx, &v)
			if err != nil {
				errs = append(errs, fmt.Errorf("error deleting existing config map [%s]: %w", v.Name, err))
			}
		}
	}

	// Ensure packages.json is present and up-to-date for expected configmaps
	skyhookCR, err := r.dal.GetSkyhook(ctx, skyhookName)
	if err != nil {
		return update, fmt.Errorf("error getting nodewright for metadata validation: %w", err)
	}
	skyhookWrapper := wrapper.NewSkyhookWrapper(skyhookCR)
	metadata := NewSkyhookMetadata(r.opts, skyhookWrapper)
	expectedBytes, err := metadata.Marshal()
	if err != nil {
		return update, fmt.Errorf("error marshalling metadata for validation: %w", err)
	}
	expected := string(expectedBytes)

	for i := range list.Items {
		cm := &list.Items[i]
		if _, ok := shouldExist[cm.Name]; !ok {
			continue
		}
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		if cm.Data["packages.json"] != expected {
			cm.Data["packages.json"] = expected
			if err := r.Update(ctx, cm); err != nil {
				errs = append(errs, fmt.Errorf("error updating packages.json on config map [%s]: %w", cm.Name, err))
			} else {
				update = true
			}
		}
	}

	return update, utilerrors.NewAggregate(errs)
}

// deleteNodeMetadataConfigMaps deletes a NodeWright's per-node metadata ConfigMaps once they are
// turned off, except any that an unfinished Job's pod template still names. Such a Job was built
// while they were on, and a package pod mounts the volume without optional, so the next pod the Job
// starts would sit in ContainerCreating until its deadline. They are deleted on a pass after it finishes.
// A labelled ConfigMap the NodeWright does not control is left alone: it is not the operator's.
func (r *SkyhookReconciler) deleteNodeMetadataConfigMaps(ctx context.Context, skyhookName string, configMaps []corev1.ConfigMap) (bool, error) {
	nodewright, err := r.dal.GetSkyhook(ctx, skyhookName)
	if err != nil {
		return false, fmt.Errorf("getting nodewright %s for node metadata cleanup: %w", skyhookName, err)
	}
	// Already gone: garbage collection removes the ConfigMaps it controlled.
	if nodewright == nil {
		return false, nil
	}

	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhookName},
	)
	if err != nil {
		return false, fmt.Errorf("listing jobs for nodewright %s: %w", skyhookName, err)
	}
	inUse := make(map[string]struct{})
	if jobs != nil {
		for i := range jobs.Items {
			if jobFinished(&jobs.Items[i]) {
				continue
			}
			for _, volume := range jobs.Items[i].Spec.Template.Spec.Volumes {
				if volume.ConfigMap != nil {
					inUse[volume.ConfigMap.Name] = struct{}{}
				}
			}
		}
	}

	deleted := false
	failed := make([]error, 0)
	for i := range configMaps {
		cm := &configMaps[i]
		// One already terminating is skipped like a held one: deleting it again would succeed on
		// every pass, and each success cuts the reconcile short for every NodeWright.
		if _, ok := inUse[cm.Name]; ok || !metav1.IsControlledBy(cm, nodewright) || !cm.DeletionTimestamp.IsZero() {
			continue
		}
		// The UID precondition binds the delete to the ConfigMap checked above: a same-name one
		// created since the list was read is refused (Conflict) instead of deleted unchecked.
		err := r.Delete(ctx, cm, client.Preconditions{UID: &cm.UID})
		switch {
		case err == nil:
			deleted = true
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		default:
			failed = append(failed, fmt.Errorf("deleting node metadata config map [%s]: %w", cm.Name, err))
		}
	}

	// Logged rather than returned: an error ends the whole reconcile pass, so a ConfigMap that cannot
	// be deleted would stall every NodeWright's rollout for a cleanup. The next pass retries.
	if len(failed) > 0 {
		log.FromContext(ctx).Error(failed[0], "could not delete node metadata ConfigMaps; retrying on the next pass",
			"nodewright", skyhookName, "failed", len(failed))
	}

	return deleted, nil
}

// JobExists reports whether an unfinished stage Job for this package still runs on the node. A
// finished Job does not count, so a stage re-runs after its retained Job is cleaned up.
//
// Deliberately not stage-scoped: two executors for one package on a node share the same hostPath
// copy dir, so an apply Job must not start beside a live config Job.
func (r *SkyhookReconciler) JobExists(ctx context.Context, nodeName, skyhookName string, _package *v1alpha1.Package) (bool, error) {
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingFields{indexJobNode: nodeLabelValue(nodeName)},
		client.MatchingLabels{
			fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX):    skyhookName,
			fmt.Sprintf("%s/package", v1alpha1.METADATA_PREFIX): fmt.Sprintf("%s-%s", _package.Name, _package.Version),
			jobNodeLabel: nodeLabelValue(nodeName),
		},
	)
	if err != nil {
		return false, fmt.Errorf("error checking existing jobs: %w", err)
	}
	if jobs != nil {
		for i := range jobs.Items {
			if !jobFinished(&jobs.Items[i]) {
				return true, nil
			}
		}
	}

	return false, nil
}

// nodesWithUnfinishedJobs returns the nodes on which the NodeWright has a Job still running for the
// current version of one of its packages.
func (r *SkyhookReconciler) nodesWithUnfinishedJobs(ctx context.Context, skyhook *wrapper.Skyhook) (map[string]bool, error) {
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.Name},
	)
	if err != nil {
		return nil, fmt.Errorf("listing jobs for nodewright %s: %w", skyhook.Name, err)
	}
	current := make(map[string]bool, len(skyhook.Spec.Packages))
	for _, pkg := range skyhook.Spec.Packages {
		current[fmt.Sprintf("%s-%s", pkg.Name, pkg.Version)] = true
	}
	launched := make(map[string]bool)
	if jobs != nil {
		for i := range jobs.Items {
			if current[jobs.Items[i].Labels[fmt.Sprintf("%s/package", v1alpha1.METADATA_PREFIX)]] && !jobFinished(&jobs.Items[i]) {
				launched[jobNodeName(&jobs.Items[i])] = true
			}
		}
	}
	return launched, nil
}

// listPackageJobs returns, by node, what the NodeWright's package Jobs say about their stages'
// entries. Only Jobs this NodeWright controls count: one left by an earlier NodeWright of the same
// name, or made by hand with its labels, says nothing about this one's packages.
func (r *SkyhookReconciler) listPackageJobs(ctx context.Context, skyhook *wrapper.Skyhook) (packageJobs, error) {
	list, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{nameLabel: skyhook.Name},
	)
	if err != nil {
		return nil, fmt.Errorf("listing jobs for nodewright %s: %w", skyhook.Name, err)
	}
	jobs := packageJobs{}
	if list == nil {
		return jobs, nil
	}
	for i := range list.Items {
		job := &list.Items[i]
		if owner := metav1.GetControllerOfNoCopy(job); owner == nil || owner.UID != skyhook.UID {
			continue
		}
		nodeName := jobNodeName(job)
		pkg := job.Labels[fmt.Sprintf("%s/package", v1alpha1.METADATA_PREFIX)]
		stage := v1alpha1.Stage(job.Labels[fmt.Sprintf("%s/stage", v1alpha1.METADATA_PREFIX)])
		switch {
		case jobProcessed(job) && hasJobCondition(job, batchv1.JobComplete):
			jobs.add(nodeName, pkg, stage, jobSucceeded)
		case jobProcessed(job) || failureTargetStale(job):
			// A processed failure is already the node's erroring entry. A Job stuck at FailureTarget
			// past the grace window is the unreachable-node case: it never goes terminal, so the
			// failure the entry shows is its outcome. A fresh FailureTarget is still resolving and
			// stays in flight until the Job controller records it.
		default:
			jobs.add(nodeName, pkg, stage, jobInFlight)
		}
	}
	return jobs, nil
}

// handleExistingJob resolves an AlreadyExists on create against the deterministic Job name. It
// never records in_progress (the create did not happen this pass): an unfinished Job that matches
// is a benign race won by another pass; a timed-out Job whose entry sits erroring is
// left in place to absorb the recreate; an unprocessed completion is left for JobReconcile; and a
// stale-spec unfinished Job or a processed finished Job is foreground-deleted so the stage can
// re-run next pass, unless the live Node shows this pass's view of the package is stale.
func (r *SkyhookReconciler) handleExistingJob(ctx context.Context, want *batchv1.Job, _package *v1alpha1.Package, skyhookNode wrapper.SkyhookNode, stage v1alpha1.Stage) error {
	existing, err := r.dal.GetJob(ctx, want.Namespace, want.Name)
	if err != nil {
		return fmt.Errorf("error getting existing job %s: %w", want.Name, err)
	}
	if existing == nil {
		return nil // vanished between create and get; the next pass recreates
	}

	if !jobFinished(existing) {
		if jobMatchesPackage(r.opts, _package, *existing, skyhookNode.GetSkyhook(), stage) {
			return nil // another pass won the race with a matching Job
		}
		return deleteJobForeground(ctx, r.Client, existing, "unfinished job no longer matches the package spec")
	}

	// Any finished Job JobReconcile has not processed yet is left alone, the same rule
	// shouldDeleteFinishedJob applies: a Complete one holds an unrecorded completion, and a
	// Failed one has not yet had its chance to write erroring. Deleting the Failed case here
	// would take its retained attempts with it and restart the stage on a fresh budget, and
	// this path is reachable in exactly that window — a finished Job does not satisfy
	// JobExists, so the next pass tries to create over its deterministic name.
	if !jobProcessed(existing) {
		return nil
	}

	// Timed out and still the current spec: the finished Job is doing its job, absorb this
	// recreate attempt. The spec condition is what lets an edit to what the Job runs clear a
	// timed-out stage — mirrors shouldDeleteFinishedJob, which the two must agree with for the
	// same Job.
	if jobFailedTerminally(existing) && r.entryErroringAtStage(skyhookNode, _package, stage) &&
		jobMatchesPackage(r.opts, _package, *existing, skyhookNode.GetSkyhook(), stage) {
		return nil
	}

	// This pass's Node can predate the completion recorded when the Job was processed, and deleting
	// on it would drop a Job whose stage is already done. Leave the call to a pass that sees the
	// live entry.
	stale, err := r.packageEntryStale(ctx, skyhookNode, _package.PackageRef)
	if err != nil {
		return err
	}
	if stale {
		return nil
	}
	return deleteJobForeground(ctx, r.Client, existing, "finished job superseded by a recreate attempt")
}

// packageEntryStale reports whether the package's entry on the live Node differs from this pass's.
func (r *SkyhookReconciler) packageEntryStale(ctx context.Context, skyhookNode wrapper.SkyhookNode, _package v1alpha1.PackageRef) (bool, error) {
	node := &corev1.Node{}
	if err := uncachedReader(r.uncached, r.Client).Get(ctx, types.NamespacedName{Name: skyhookNode.GetNode().Name}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("error getting live node %s: %w", skyhookNode.GetNode().Name, err)
	}
	live, err := wrapper.NewSkyhookNodeOnly(node, skyhookNode.GetSkyhook().Name)
	if err != nil {
		return false, fmt.Errorf("error wrapping node %s: %w", node.Name, err)
	}
	want, wantFound := skyhookNode.PackageStatus(_package.GetUniqueName())
	got, gotFound := live.PackageStatus(_package.GetUniqueName())
	stale := wantFound != gotFound || (wantFound && (want.Stage != got.Stage || want.State != got.State))
	if stale {
		log.FromContext(ctx).Info("keeping finished job: this pass's package entry differs from the live node",
			"node", node.Name, "package", _package.GetUniqueName(), "pass", want, "live", got)
	}
	return stale, nil
}

// entryErroringAtStage reports whether this package's node-state entry sits at (stage, erroring),
// the timed-out state a terminally Failed Job represents.
func (r *SkyhookReconciler) entryErroringAtStage(skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package, stage v1alpha1.Stage) bool {
	status, found := skyhookNode.PackageStatus(_package.GetUniqueName())
	return found && status.Stage == stage && status.State == v1alpha1.StateErroring
}

// unrecordedConfigCompletion reports a config Job that finished successfully before its completion
// was recorded. After the reset it would be recorded as the new config run's completion, since the
// entry is back at config, so the node would finish on the old ConfigMap.
func unrecordedConfigCompletion(job *batchv1.Job) bool {
	if !hasJobCondition(job, batchv1.JobComplete) || jobProcessed(job) {
		return false
	}
	pkg, err := GetPackage(job)
	return err == nil && pkg != nil && pkg.Stage == v1alpha1.StageConfig
}

// deleteConfigUpdateExecutors clears a package's in-flight work on a node so a config change
// re-runs it: its unfinished or timed-out (terminally Failed) Jobs, and a config Job whose
// success is not yet recorded. Retained successful Jobs for other stages are left in place — a literal port of the old delete-all-matching loop would gut
// retention on every config update.
func (r *SkyhookReconciler) deleteConfigUpdateExecutors(ctx context.Context, node wrapper.SkyhookNode, skyhookName string, _package *v1alpha1.Package) error {
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingFields{indexJobNode: nodeLabelValue(node.GetNode().Name)},
		client.MatchingLabels{
			fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX):    skyhookName,
			fmt.Sprintf("%s/package", v1alpha1.METADATA_PREFIX): fmt.Sprintf("%s-%s", _package.Name, _package.Version),
			jobNodeLabel: nodeLabelValue(node.GetNode().Name),
		},
	)
	if err != nil {
		return fmt.Errorf("listing package jobs on node %s for package %s: %w", node.GetNode().Name, _package.GetUniqueName(), err)
	}
	if jobs != nil {
		for i := range jobs.Items {
			job := &jobs.Items[i]
			if !jobFinished(job) || jobFailedTerminally(job) || unrecordedConfigCompletion(job) {
				if err := deleteJobForeground(ctx, r.Client, job, "clearing an unfinished, failed or unrecorded config stage"); err != nil {
					return fmt.Errorf("deleting erroring job %s on node %s: %w", job.Name, node.GetNode().Name, err)
				}
			}
		}
	}

	return nil
}

// deleteNodeJobs foreground-deletes every one of a Skyhook's Jobs on a node, regardless of status.
// Used by the reboot-reset path, where a retained or unprocessed-Complete Job from a previous boot
// must not survive to land its completion on freshly-reset node state.
func (r *SkyhookReconciler) deleteNodeJobs(ctx context.Context, skyhookName, nodeName string) error {
	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingFields{indexJobNode: nodeLabelValue(nodeName)},
		client.MatchingLabels{
			fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhookName,
			jobNodeLabel: nodeLabelValue(nodeName),
		},
	)
	if err != nil {
		return fmt.Errorf("listing jobs on node %s: %w", nodeName, err)
	}
	if jobs == nil {
		return nil
	}
	for i := range jobs.Items {
		if err := deleteJobForeground(ctx, r.Client, &jobs.Items[i], "removing all jobs on the node"); err != nil {
			return fmt.Errorf("deleting job %s on node %s: %w", jobs.Items[i].Name, nodeName, err)
		}
	}
	return nil
}

func trunstr(str string, length int) string {
	if len(str) > length {
		return str[:length]
	}
	return str
}

func getAgentImage(opts SkyhookOperatorOptions, _package *v1alpha1.Package) string {
	if _package.AgentImageOverride != "" {
		return _package.AgentImageOverride
	}
	return opts.AgentImage
}

// getPackageImage returns the full image reference for a package, using the digest if specified
func getPackageImage(_package *v1alpha1.Package) string {
	if _package.ContainerSHA != "" {
		// When containerSHA is specified, use it instead of the version tag for immutable image reference
		return fmt.Sprintf("%s@%s", _package.Image, _package.ContainerSHA)
	}
	// Fall back to version tag
	return fmt.Sprintf("%s:%s", _package.Image, _package.Version)
}

func getAgentConfigEnvVars(opts SkyhookOperatorOptions, packageName string, packageVersion string, resourceID string, skyhookName string, nodeOrder int) []corev1.EnvVar {
	return []corev1.EnvVar{
		{
			Name:  "SKYHOOK_LOG_DIR",
			Value: fmt.Sprintf("%s/%s", opts.AgentLogRoot, skyhookName),
		},
		{
			Name:  "SKYHOOK_ROOT_DIR",
			Value: fmt.Sprintf("%s/%s", opts.CopyDirRoot, skyhookName),
		},
		{
			Name:  "COPY_RESOLV",
			Value: annotationFalseValue,
		},
		{
			Name:  envSkyhookResourceID,
			Value: fmt.Sprintf("%s_%s_%s", resourceID, packageName, packageVersion),
		},
		{
			Name:  envSkyhookNodeOrder,
			Value: strconv.Itoa(nodeOrder),
		},
	}
}

// FilterEnv removes the environment variables passed into exlude
func FilterEnv(envs []corev1.EnvVar, exclude ...string) []corev1.EnvVar {
	var filteredEnv []corev1.EnvVar

	// build map of exclude strings for faster lookup
	excludeMap := make(map[string]struct{})
	for _, name := range exclude {
		excludeMap[name] = struct{}{}
	}

	// If the environment variable name is in the exclude list, skip it
	// otherwise append it to the final list
	for _, env := range envs {
		if _, found := excludeMap[env.Name]; !found {
			filteredEnv = append(filteredEnv, env)
		}
	}

	return filteredEnv
}

// ValidateRunningPackages reconciles a Skyhook's package executor Jobs against spec and node
// state: it sweeps Jobs whose node is gone, deletes processed finished Jobs once their stage
// should re-run (leaving a timed-out Job and any unprocessed finished Job in place), and
// invalidates unfinished Jobs whose spec or stage no longer matches. Jobs only, deliberately:
// this change ships with the nodewright rename, so legacyMigrationHold stops a NodeWright
// reconcile while any pre-rename Skyhook is still rolling out, and the two execution models never
// run side by side. See the design doc's Upgrade section.
func (r *SkyhookReconciler) ValidateRunningPackages(ctx context.Context, skyhook SkyhookNodes, cleanupPending []string) (bool, error) {

	update := false
	errs := make([]error, 0)

	jobs, err := r.dal.GetJobs(ctx,
		client.InNamespace(r.opts.Namespace),
		client.MatchingLabels{
			fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.GetSkyhook().Name,
		},
	)
	if err != nil {
		return false, fmt.Errorf("error getting jobs while validating packages: %w", err)
	}

	nodesByName := make(map[string]wrapper.SkyhookNode)
	for _, node := range skyhook.GetNodes() {
		nodesByName[node.GetNode().Name] = node
	}

	if jobs != nil {
		for i := range jobs.Items {
			job := &jobs.Items[i]
			if slices.Contains(cleanupPending, jobNodeName(job)) {
				continue
			}

			pkg, err := GetPackage(job)
			if err != nil {
				errs = append(errs, fmt.Errorf("error getting package from job %s: %w", job.Name, err))
				continue
			}
			if pkg == nil {
				continue
			}

			// Orphaned-node sweep: the node this Job pins to no longer exists. Delete regardless of
			// status — an unfinished one churns PodGC<->replacement forever against a missing node,
			// and a finished one has no node state left to claim it.
			node, nodeExists := nodesByName[jobNodeName(job)]
			if !nodeExists {
				if err := deleteJobForeground(ctx, r.Client, job, "node no longer exists"); err != nil {
					errs = append(errs, fmt.Errorf("error deleting orphaned-node job %s: %w", job.Name, err))
				} else {
					update = true
				}
				continue
			}

			nodeState, err := node.State()
			if err != nil {
				errs = append(errs, fmt.Errorf("node %s: reading state while validating jobs: %w", node.GetNode().Name, err))
				continue
			}

			if jobFinished(job) {
				rerun, err := r.finishedJobNeedsDelete(ctx, job, pkg, node, nodeState, skyhook)
				if err != nil {
					errs = append(errs, fmt.Errorf("error checking finished job %s: %w", job.Name, err))
				} else if rerun {
					if err := deleteJobForeground(ctx, r.Client, job, "finished job no longer recorded as done in node state"); err != nil {
						errs = append(errs, fmt.Errorf("error deleting finished job %s: %w", job.Name, err))
					} else {
						update = true
					}
				}
				continue
			}

			// Unfinished Job whose spec or stage no longer matches → invalidate; JobReconcile reaps it.
			if r.jobIsStale(job, pkg, nodeState, skyhook) {
				update = true
				// A Job already marked invalid is waiting on JobReconcile to delete it; patching it
				// again only races that delete. update stays true so the pass still holds until the
				// Job is gone and its deterministic name is free.
				if pkg.Invalid {
					continue
				}
				if err := r.InvalidPackage(ctx, job); err != nil {
					errs = append(errs, fmt.Errorf("error invalidating job %s: %w", job.Name, err))
				}
			}
		}
	}

	return update, utilerrors.NewAggregate(errs)
}

// finishedJobNeedsDelete is shouldDeleteFinishedJob confirmed against the live Node. This pass's
// Node can predate the outcome the Job controller recorded when it processed the Job, and deleting
// on it would drop a Job whose stage is done. A later pass whose Node is still that old would then
// read the erroring entry with no Job beside it as a failure, so leave the call to a pass that sees
// the live entry, as handleExistingJob does.
func (r *SkyhookReconciler) finishedJobNeedsDelete(ctx context.Context, job *batchv1.Job, pkg *PackageSkyhook, node wrapper.SkyhookNode, nodeState v1alpha1.NodeState, skyhook SkyhookNodes) (bool, error) {
	if !r.shouldDeleteFinishedJob(job, pkg, nodeState, skyhook) {
		return false, nil
	}
	stale, err := r.packageEntryStale(ctx, node, pkg.PackageRef)
	if err != nil {
		return false, err
	}
	return !stale, nil
}

// shouldDeleteFinishedJob is the rerun predicate: a state-recorded finished Job is deleted once
// node state no longer records its stage as done, so a reset or config change re-runs the stage.
// Two carve-outs: a finished Job JobReconcile has not processed yet is left alone, and a
// timed-out Job stays while its entry sits (stage, erroring) — that pair is what keeps the stage
// from churning. A change to what the Job runs overrides the second carve-out.
func (r *SkyhookReconciler) shouldDeleteFinishedJob(job *batchv1.Job, pkg *PackageSkyhook, nodeState v1alpha1.NodeState, skyhook SkyhookNodes) bool {
	// Both outcomes wait for the marker. A Complete Job holds an unrecorded completion; a Failed
	// one has not yet had its chance to write erroring, and a finite backoffLimit can take a Job
	// from first failure to terminal in about a minute — well inside one pass of this sweep — so
	// deleting first would race the timeout into a fresh, equally doomed attempt.
	if !jobProcessed(job) {
		return false
	}

	status, found := nodeState[pkg.GetUniqueName()]

	// The timed-out carve-out holds only while the Job still reflects the current spec. Spec-drift
	// invalidation covers unfinished Jobs only, so without that last condition a stage that has
	// spent its retries sits behind its terminal Job until the failure TTL — editing the package to
	// fix exactly what broke it would do nothing, which is the opposite of what an edit means.
	// Deleting puts the stage where any other erroring package is: entry at (stage, erroring), no
	// executor, so the next pass builds a fresh Job from the new spec.
	if jobFailedTerminally(job) && found && status.Stage == pkg.Stage && status.State == v1alpha1.StateErroring &&
		r.jobSpecMatchesPackage(job, pkg, skyhook) {
		return false
	}

	// A successful uninstall removes its node-state entry by design. Keep the processed Job
	// until its success TTL expires so the uninstall's logs remain available for inspection.
	if pkg.Stage == v1alpha1.StageUninstall && !found && hasJobCondition(job, batchv1.JobComplete) {
		return false
	}

	// "recorded done" = the entry still reflects this stage having run: present, and not sitting
	// at this stage awaiting a fresh (in_progress/erroring) attempt. Absent, or reset to this stage
	// not-complete, means the stage should re-run — so the finished Job is cleared.
	recordedDone := found && (status.Stage != pkg.Stage || status.State == v1alpha1.StateComplete)
	return !recordedDone
}

// jobSpecMatchesPackage reports whether a Job still corresponds to a package in the current spec,
// built from the same config. Shared by the unfinished-Job staleness check and the finished-Job
// rerun predicate so a spec change means the same thing to both.
func (r *SkyhookReconciler) jobSpecMatchesPackage(job *batchv1.Job, pkg *PackageSkyhook, skyhook SkyhookNodes) bool {
	for _, v := range skyhook.GetSkyhook().Spec.Packages {
		if jobMatchesPackage(r.opts, &v, *job, skyhook.GetSkyhook(), pkg.Stage) {
			return true
		}
	}

	// Uninstall legacy special-case: a downgrade/removed-from-spec uninstall can't be validated
	// against a spec that no longer has it, so treat it as matched; an explicit uninstall (still in
	// spec, same version) is left to jobMatchesPackage.
	if pkg.Stage == v1alpha1.StageUninstall {
		specPkg, inSpec := skyhook.GetSkyhook().Spec.Packages[pkg.Name]
		if !inSpec || specPkg.Version != pkg.Version {
			return true
		}
	}

	return false
}

// jobIsStale reports whether an unfinished Job no longer matches the current spec or node state:
// its package left the spec (or what the Job runs changed), or node state doesn't record it at
// this stage.
func (r *SkyhookReconciler) jobIsStale(job *batchv1.Job, pkg *PackageSkyhook, nodeState v1alpha1.NodeState, skyhook SkyhookNodes) bool {
	if !r.jobSpecMatchesPackage(job, pkg, skyhook) {
		return true
	}

	status, exists := nodeState[pkg.GetUniqueName()]
	if !exists {
		return true
	}
	return status.Stage != pkg.Stage
}

// InvalidPackage marks a package executor invalid and persists it, which triggers JobReconcile to
// delete the Job foreground. Takes client.Object rather than *batchv1.Job because the callers hold
// the executor as an Object and the mark itself is kind-agnostic.
func (r *SkyhookReconciler) InvalidPackage(ctx context.Context, obj client.Object) error {
	// Patch, not Update: the mark is a metadata-only change, but the executor is a cached
	// object whose spec.suspend the pause path writes concurrently. Sending the whole object
	// back would revert a suspend that landed after this copy was read.
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	if err := InvalidatePackage(obj); err != nil {
		return fmt.Errorf("error invalidating package: %w", err)
	}

	if err := r.Patch(ctx, obj, patch); err != nil {
		return fmt.Errorf("error patching executor %s: %w", obj.GetName(), err)
	}

	return nil
}

// ProcessInterrupt will check and do the interrupt if need, and returns
// false means we are waiting
// true means we are good to proceed
// toRun is the node's packages this pass, which the merged interrupt waits on (see interruptContributorsPending).
func (r *SkyhookReconciler) ProcessInterrupt(ctx context.Context, skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package, interrupt *v1alpha1.Interrupt, runInterrupt bool, toRun []*v1alpha1.Package) (bool, error) {

	if !skyhookNode.HasInterrupt(*_package) {
		return true, nil
	}

	// default starting stage
	stage := v1alpha1.StageApply
	nextStage := skyhookNode.NextStage(_package)
	if nextStage != nil {
		stage = *nextStage
	}

	// wait tell this is done if its happening
	status, found := skyhookNode.PackageStatus(_package.GetUniqueName())
	if found && status.IsSkipped() {
		// Level-triggered backstop. This package was skipped because a higher-priority
		// interrupt won the node's single interrupt slot (e.g. a reboot that also satisfies
		// it). The pod controller promotes skipped packages when that interrupt pod completes,
		// but a skipped package has no pod of its own, so if that edge is missed (the pod is
		// already GC'd, or the skip was written after it completed) nothing else ever promotes
		// it and the node never finishes. runInterrupt is true only once this is the highest-
		// priority interrupt left to run, meaning the preempting interrupt has completed and
		// left the runnable set: promote then, so the reconcile converges on its own rather
		// than depending on a pod event that may never arrive. While a higher-priority
		// interrupt is still pending (runInterrupt false) the package keeps waiting.
		if runInterrupt {
			if err := skyhookNode.ProgressSkipped(); err != nil {
				return false, fmt.Errorf("error progressing skipped package [%s]: %w", _package.GetUniqueName(), err)
			}
		}
		return false, nil
	}

	// Theres is a race condition when a node reboots and api cleans up the interrupt pod
	// so we need to check if the pod exists and if it does, we need to recreate it
	if status != nil && status.IsActive() && status.IsInterruptStage() {
		// call interrupt to recreate the pod if missing
		err := r.Interrupt(ctx, skyhookNode, _package, interrupt, status.Stage)
		if err != nil {
			return false, err
		}
	}

	// drain and cordon node before applying package that has an interrupt
	if stage == v1alpha1.StageApply || stage == v1alpha1.StageUninstall {
		ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, _package)
		if err != nil {
			return false, err
		}

		if !ready {
			return false, nil
		}
	}

	// time to interrupt (once the other packages sharing it have reached theirs)
	if stage == v1alpha1.StageInterrupt && runInterrupt {
		if interruptContributorsPending(skyhookNode, toRun, _package) {
			return false, nil
		}
		err := r.Interrupt(ctx, skyhookNode, _package, interrupt, v1alpha1.StageInterrupt)
		if err != nil {
			return false, err
		}

		return false, nil
	}

	//skipping
	if stage == v1alpha1.StageInterrupt && !runInterrupt {
		err := skyhookNode.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateSkipped, stage, 0, _package.ContainerSHA)
		if err != nil {
			return false, fmt.Errorf("error upserting to skip interrupt: %w", err)
		}
		return false, nil
	}

	// Uninstall-cycle interrupt: HandleCompletePod set StageUninstallInterrupt/InProgress;
	// fire the interrupt pod (idempotent — r.Interrupt bails if pod exists).
	// Always runs — once uninstall has started, the interrupt must run to completion.
	if status != nil && status.Stage == v1alpha1.StageUninstallInterrupt && status.State != v1alpha1.StateComplete {
		err := r.Interrupt(ctx, skyhookNode, _package, interrupt, v1alpha1.StageUninstallInterrupt)
		if err != nil {
			return false, err
		}
		return false, nil
	}

	// wait tell this is done if its happening
	if status != nil && status.IsInterruptStage() && status.State != v1alpha1.StateComplete {
		return false, nil
	}

	return true, nil
}

func (r *SkyhookReconciler) EnsureNodeIsReadyForInterrupt(ctx context.Context, skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package) (bool, error) {
	// Cordon is an in-memory mutation; SaveNodesAndSkyhook patches it at the end of this
	// pass, after every selected node has been visited. Draining in the same pass that
	// first cordons the node would evict while spec.unschedulable is still only local, so
	// the scheduler could put the replacement pod straight back on a node we are about to
	// interrupt. Defer the drain one reconcile, until the cordon is durable.
	//
	// This costs one pass per drain cycle, not one per node: the caller's loop keeps going
	// after a false return, so a single pass still cordons every node it selected.
	if skyhookNode.Cordon() {
		return false, nil
	}

	hasWork, podNames, err := r.HasNonInterruptWork(ctx, skyhookNode)
	if err != nil {
		return false, err
	}
	if hasWork { // keep waiting...
		displayPods := podNames
		if len(podNames) > wrapper.ReadyConditionNodeListLimit {
			logger := log.FromContext(ctx)
			logger.V(1).Info("Event message truncated for non-interrupt pods", "node", skyhookNode.GetNode().Name, "nodewright", skyhookNode.GetSkyhook().Name, "pods", podNames)
			displayPods = podNames[:wrapper.ReadyConditionNodeListLimit]
		}
		// Condition and NodeWright-level event are managed once per reconcile pass by
		// updateDrainBlockedCondition. Here we emit a supplementary event on the Node itself
		// (matching DrainTimeout behavior) so node inspection reflects why drain is waiting.
		r.recorder.Eventf(skyhookNode.GetNode(), nil, corev1.EventTypeWarning, EventsReasonSkyhookDrain, wrapper.SkyhookReasonNonInterruptPodsRunning,
			"drain blocked by non-interrupt pods [%s] for package [%s:%s] from [nodewright:%s]",
			strings.Join(displayPods, ", "),
			_package.Name,
			_package.Version,
			skyhookNode.GetSkyhook().Name,
		)
		// We have not reached DrainNode this pass, so we don't know whether any
		// previously-recorded PDB/unmanaged/emptyDir blockers still apply. A stale
		// blocker naming a pod that no longer holds the drain is worse than reporting
		// none — non-interrupt work has its own accurate signal in
		// updateDrainBlockedCondition's Blocked/NonInterruptPodsRunning condition.
		if err := skyhookNode.SetDrainBlocked(nil); err != nil {
			return false, err
		}
		return false, nil
	}

	result, err := r.DrainNode(ctx, skyhookNode, _package)
	// Record the result even alongside an error: this is what makes DrainBlocked
	// level-triggered rather than dependent on this pass reaching UpdateDrainBlockedCondition
	// later. See SetDrainBlocked's doc comment. The exception is an error with a nil Blocked,
	// where DrainNode failed before evaluating any pod (see DrainResult.Blocked): recording it
	// would clear the blockers last recorded while the drain is still stuck. An error after
	// every pod was evaluated still records what that pass found, even when nothing blocked.
	// The mutation only reaches the apiserver once SaveNodesAndSkyhook runs — see
	// RunSkyhookPackages' error-path handling for why callers here must not simply return
	// before that happens.
	if err == nil || result.Blocked != nil {
		if setErr := skyhookNode.SetDrainBlocked(result.Blocked); setErr != nil && err == nil {
			err = setErr
		}
	}
	if err != nil {
		return false, fmt.Errorf("error draining node [%s]: %w", skyhookNode.GetNode().Name, err)
	}

	return result.Ready, nil
}

// ApplyPackage starts a pod on node for the package
func (r *SkyhookReconciler) ApplyPackage(ctx context.Context, logger logr.Logger, clusterState *clusterState, skyhookNode wrapper.SkyhookNode, _package *v1alpha1.Package, runInterrupt bool) error {

	if _package == nil {
		return errors.New("can not apply nil package")
	}

	// default starting stage
	stage := v1alpha1.StageApply

	// These modes don't have anything that comes before them so we must specify them as the
	// starting point. The next stage function will return nil until these modes complete.
	// Config is a special case as sometimes apply will come before it and other times it wont
	// which is why it needs to be here as well
	if packageStatus, found := skyhookNode.PackageStatus(_package.GetUniqueName()); found {
		switch packageStatus.Stage {
		case v1alpha1.StageConfig, v1alpha1.StageUpgrade, v1alpha1.StageUninstall,
			v1alpha1.StageUninstallInterrupt:
			stage = packageStatus.Stage
		}
	}

	// if stage != v1alpha1.StageApply {
	// 	// If a node gets rest by a user, the about method will return the wrong node state. Above sources it from the skyhook status.
	// 	// check if the node has nothing, reset it then apply the package.
	// 	nodeState, err := skyhookNode.State()
	// 	if err != nil {
	// 		return fmt.Errorf("error getting node state: %w", err)
	// 	}

	// 	_, found := nodeState[_package.GetUniqueName()]
	// 	if !found {
	// 		stage = v1alpha1.StageApply
	// 	}
	// }

	nextStage := skyhookNode.NextStage(_package)
	if nextStage != nil {
		stage = *nextStage
	}

	// Uninstall-cycle interrupt pods are controller-created by ProcessInterrupt via
	// r.Interrupt (type-based pod, not a stage-script pod). ApplyPackage has no
	// work to do here.
	if stage == v1alpha1.StageUninstallInterrupt {
		return nil
	}

	// test if an executor already exists for this stage, if so, bailout
	exists, err := r.JobExists(ctx, skyhookNode.GetNode().Name, skyhookNode.GetSkyhook().Name, _package)
	if err != nil {
		return err
	}

	// wait tell this is done if its happening
	status, found := skyhookNode.PackageStatus(_package.GetUniqueName())

	if found && status.IsSkipped() { // skipped, so nothing to do
		return nil
	}

	if found && status.State == v1alpha1.StateInProgress { // running, so do nothing atm
		if exists {
			return nil
		}
	}

	if exists {
		// nothing to do here, already running
		return nil
	}

	// Ensure the node metadata configmap exists before creating the pod
	// This prevents a race where the pod starts before its required configmap is created
	if err := r.UpsertNodeLabelsAnnotationsPackages(ctx, skyhookNode.GetSkyhook(), skyhookNode.GetNode()); err != nil {
		return fmt.Errorf("error upserting node metadata configmap: %w", err)
	}

	job := createJobFromPackage(r.opts, _package, skyhookNode.GetSkyhook(), skyhookNode.GetNode().Name, stage)

	if err := setJobPackage(job, skyhookNode.GetSkyhook().NodeWright, _package.Image, stage, _package); err != nil {
		return fmt.Errorf("error setting package on job: %w", err)
	}

	// Stamp the data the config pod will mount, so a completion that outlives a later config change
	// is not recorded as the new data's (see JobReconciler.configSuperseded).
	if stage == v1alpha1.StageConfig && len(_package.ConfigMap) > 0 {
		cm := &corev1.ConfigMap{}
		key := client.ObjectKey{Namespace: r.opts.Namespace, Name: packageConfigMapName(skyhookNode.GetSkyhook().Name, _package.Name, _package.Version)}
		// uncached: a stale cache could stamp old data or miss the ConfigMap, skipping the check later
		if err := uncachedReader(r.uncached, r.Client).Get(ctx, key, cm); err == nil {
			job.Annotations[annotationConfigHash] = configDataHash(cm.Data)
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("error getting config map %s for job: %w", key.Name, err)
		}
	}

	// setup ownership of the job we created so it and its child pods GC with the Skyhook CR
	if err := ctrl.SetControllerReference(skyhookNode.GetSkyhook().NodeWright, job, r.scheme); err != nil {
		return fmt.Errorf("error setting ownership: %w", err)
	}

	if err := r.Create(ctx, job); err != nil {
		// Deterministic names make Create idempotent, but AlreadyExists is not blindly benign:
		// a retained, timed-out, or mismatched Job with our name needs GET-and-decide, and must not
		// record an in_progress that isn't happening.
		if apierrors.IsAlreadyExists(err) {
			return r.handleExistingJob(ctx, job, _package, skyhookNode, stage)
		}
		return fmt.Errorf("error creating job: %w", err)
	}

	if err = skyhookNode.Upsert(_package.PackageRef, _package.Image, v1alpha1.StateInProgress, stage, 0, _package.ContainerSHA); err != nil {
		err = fmt.Errorf("error upserting package: %w", err) // want to keep going in this case, but don't want to lose the err
	}

	skyhookNode.SetStatus(v1alpha1.StatusInProgress)

	wrapper.AddSkyhookConditionWithLegacy(skyhookNode.GetSkyhook(), metav1.Condition{
		Type:               wrapper.SkyhookConditionApplyPackage,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: skyhookNode.GetSkyhook().Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             "ApplyPackage",
		Message:            fmt.Sprintf("Applying package [%s:%s] to node [%s]", _package.Name, _package.Version, skyhookNode.GetNode().Name),
	})

	r.recorder.Eventf(skyhookNode.GetNode(), nil, EventTypeNormal, EventsReasonSkyhookApply, "ApplyPackage", "Applying package [%s:%s] from [nodewright:%s] stage [%s]", _package.Name, _package.Version, skyhookNode.GetSkyhook().Name, stage)
	r.recorder.Eventf(skyhookNode.GetSkyhook(), nil, EventTypeNormal, EventsReasonSkyhookApply, "ApplyPackage", "Applying package [%s:%s] to node [%s] stage [%s]", _package.Name, _package.Version, skyhookNode.GetNode().Name, stage)

	skyhookNode.GetSkyhook().Updated = true

	return err
}

// HandleRuntimeRequired removes the runtime-required taint from nodes on which every
// runtime-required NodeWright is complete, except the nodes named in keep: their in-memory state
// predates a reboot whose reset has not landed, so completion there is not a reading to act on.
func (r *SkyhookReconciler) HandleRuntimeRequired(ctx context.Context, clusterState *clusterState, nodes *corev1.NodeList, keep []string) error {
	node_to_skyhooks, skyhook_node_map := groupSkyhooksByNode(clusterState)
	gating := withoutReleased(node_to_skyhooks)
	to_remove := slices.DeleteFunc(getRuntimeRequiredTaintCompleteNodes(gating, skyhook_node_map), func(node *corev1.Node) bool {
		return slices.Contains(keep, node.Name)
	})
	// Remove every recognised runtime-required taint, not just the configured one: a node
	// provisioned by infrastructure still stamping the legacy skyhook.nvidia.com key would
	// otherwise stay unschedulable forever, since nothing else removes it.
	taints_to_remove := r.opts.GetRuntimeRequiredTaints()
	errs := make([]error, 0)
	for _, node := range to_remove {
		cordonAfter := runtimeRequiredCordonAfterEnabled(gating[node.UID])
		if err := r.removeRuntimeRequiredTaints(ctx, node.Name, node.UID, taints_to_remove, cordonAfter, nil); err != nil {
			errs = append(errs, fmt.Errorf("removing runtime-required taints from node %s: %w", node.Name, err))
		}
	}

	// Remove any stale runtimeRequiredCordon annotation from nodes which were originally cordoned via a
	// runtimeRequiredCordonAfter NodeWright but were externally uncordoned without removing the corresponding
	// annotation.
	for i := range nodes.Items {
		node := &nodes.Items[i]
		_, annotated := node.Annotations[v1alpha1.RuntimeRequiredCordonAnnotation]
		if !node.Spec.Unschedulable && annotated {
			if err := r.removeStaleRuntimeRequiredCordonAnnotation(ctx, node.Name); err != nil {
				errs = append(errs, fmt.Errorf("removing runtime-required cordon annotation from node %s: %w", node.Name, err))
			}
		}
	}

	if len(errs) > 0 {
		return utilerrors.NewAggregate(errs)
	}
	return nil
}

// removeStaleRuntimeRequiredCordonAnnotation goes through patchNodeState, which re-reads the
// node inside each conflict retry, and re-checks staleness on that read: the snapshot that
// flagged the node may predate another writer removing the annotation or cordoning the node
// again, and the annotation on a cordoned node is not stale.
func (r *SkyhookReconciler) removeStaleRuntimeRequiredCordonAnnotation(ctx context.Context, nodeName string) error {
	return patchNodeState(ctx, r.dal, r.uncached, r.Client, nodeName, func(node *corev1.Node) (bool, error) {
		if _, annotated := node.Annotations[v1alpha1.RuntimeRequiredCordonAnnotation]; !annotated || node.Spec.Unschedulable {
			return false, nil
		}
		delete(node.Annotations, v1alpha1.RuntimeRequiredCordonAnnotation)
		return true, nil
	})
}

// removeRuntimeRequiredTaints re-reads and recomputes the mutation inside each conflict
// retry to preserve concurrent taint changes. During deletion, the finalizer checks the
// current labels and selectors before every write because a new match can make the taint necessary.
func (r *SkyhookReconciler) removeRuntimeRequiredTaints(ctx context.Context, nodeName string, nodeUID types.UID, taintsToRemove []corev1.Taint, cordonAfter bool, deleting *v1alpha1.NodeWright) error {
	attempt := 0
	if deleting != nil {
		// Deletion uses the live node even on the first attempt.
		attempt = 1
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node, err := readForPatch(ctx, func() (*corev1.Node, error) { return r.dal.GetNode(ctx, nodeName) },
			r.uncached, types.NamespacedName{Name: nodeName}, attempt)
		attempt++
		if err != nil {
			return fmt.Errorf("re-reading node before patching: %w", err)
		}
		if node == nil || node.UID != nodeUID {
			return nil
		}

		patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
		current, changed := node, false
		for i := range taintsToRemove {
			// RemoveTaint always returns a nil error.
			next, updated, _ := taints.RemoveTaint(current, &taintsToRemove[i])
			if updated {
				current, changed = next, true
			}
		}
		if !changed {
			return nil
		}
		if deleting != nil {
			if allowed, err := r.canRemoveRuntimeRequiredTaintsOnDeletion(ctx, node, deleting); err != nil || !allowed {
				return err
			}
		}

		// Apply the persistent cordon in the same write that removes the taint so the
		// node never loses its scheduling gate between the two operations.
		if cordonAfter {
			if current.Annotations == nil {
				current.Annotations = make(map[string]string)
			}
			current.Annotations[v1alpha1.RuntimeRequiredCordonAnnotation] = annotationTrueValue
			current.Spec.Unschedulable = true
		}

		if err := r.Patch(ctx, current, patch); err != nil {
			return fmt.Errorf("patching node: %w", err)
		}
		return nil
	})
}

func runtimeRequiredCordonAfterEnabled(skyhooks []SkyhookNodes) bool {
	for _, skyhook := range skyhooks {
		spec := skyhook.GetSkyhook().Spec
		if spec.RuntimeRequired && spec.RuntimeRequiredCordonAfter {
			return true
		}
	}
	return false
}

// Group Skyhooks by what node they target
func groupSkyhooksByNode(clusterState *clusterState) (map[types.UID][]SkyhookNodes, map[types.UID]*corev1.Node) {
	node_to_skyhooks := make(map[types.UID][]SkyhookNodes)
	nodes := make(map[types.UID]*corev1.Node)
	for _, skyhook := range clusterState.skyhooks {
		// Ignore skyhooks that don't have runtime required
		if !skyhook.GetSkyhook().Spec.RuntimeRequired {
			continue
		}
		for _, node := range skyhook.GetNodes() {
			if _, ok := node_to_skyhooks[node.GetNode().UID]; !ok {
				node_to_skyhooks[node.GetNode().UID] = make([]SkyhookNodes, 0)
				nodes[node.GetNode().UID] = node.GetNode()
			}
			node_to_skyhooks[node.GetNode().UID] = append(node_to_skyhooks[node.GetNode().UID], skyhook)
		}

	}
	return node_to_skyhooks, nodes
}

// releasedOnDeletion reports whether a NodeWright being deleted has already released the
// finalizer. Its cleanup has run and it will never complete, so it no longer gates its nodes,
// although another controller's finalizer can keep it listed for a while.
func releasedOnDeletion(nw *v1alpha1.NodeWright) bool {
	return !nw.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(nw, SkyhookFinalizer)
}

func (r *SkyhookReconciler) canRemoveRuntimeRequiredTaintsOnDeletion(ctx context.Context, node *corev1.Node, deleting *v1alpha1.NodeWright) (bool, error) {
	var nodeWrights v1alpha1.NodeWrightList
	if err := uncachedReader(r.uncached, r.Client).List(ctx, &nodeWrights); err != nil {
		return false, fmt.Errorf("listing current NodeWrights: %w", err)
	}
	nodeLabels := labels.Set(node.Labels)
	for i := range nodeWrights.Items {
		other := &nodeWrights.Items[i]
		if !other.Spec.RuntimeRequired || releasedOnDeletion(other) || (other.Name == deleting.Name && other.UID == deleting.UID) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&other.Spec.NodeSelector)
		if err != nil {
			return false, fmt.Errorf("reading node selector for NodeWright %s: %w", other.Name, err)
		}
		if selector.Matches(nodeLabels) {
			return false, nil
		}
	}
	return true, nil
}

// withoutReleased leaves the NodeWrights released on deletion out of each node's list, and drops a
// node only they still select, so it reads as one no runtime-required NodeWright selects.
func withoutReleased(node_to_skyhooks map[types.UID][]SkyhookNodes) map[types.UID][]SkyhookNodes {
	gating := make(map[types.UID][]SkyhookNodes, len(node_to_skyhooks))
	for node_uid, skyhooks := range node_to_skyhooks {
		live := slices.DeleteFunc(slices.Clone(skyhooks), func(skyhook SkyhookNodes) bool {
			return releasedOnDeletion(skyhook.GetSkyhook().NodeWright)
		})
		if len(live) > 0 {
			gating[node_uid] = live
		}
	}
	return gating
}

// Get the nodes to remove runtime required taint from node that all skyhooks targeting that node have completed
// Note: This checks per-node completion, not skyhook-level completion. A node's taint is removed when all
// runtime-required skyhooks are complete ON THAT SPECIFIC NODE, regardless of other nodes' completion status.
func getRuntimeRequiredTaintCompleteNodes(node_to_skyhooks map[types.UID][]SkyhookNodes, nodes map[types.UID]*corev1.Node) []*corev1.Node {
	to_remove := make([]*corev1.Node, 0)
	for node_uid, skyhooks := range node_to_skyhooks {
		node := nodes[node_uid]
		all_complete := true
		for _, skyhook := range skyhooks {
			// Check if THIS specific node is complete for this skyhook (not all nodes)
			_, nodeWrapper := skyhook.GetNode(node.Name)
			if nodeWrapper == nil || !nodeWrapper.IsComplete() {
				all_complete = false
				break
			}
		}
		if all_complete {
			to_remove = append(to_remove, node)
		}
	}
	return to_remove
}

// nodeStatusPrecedence orders the Statuses a node can read from the NodeWrights that select it.
// Unless every one is complete, the node takes the first of these that any of them reports:
// statuses that need someone to act come first, then work in flight, then work that is held.
var nodeStatusPrecedence = []v1alpha1.Status{
	v1alpha1.StatusErroring,
	v1alpha1.StatusBlocked,
	v1alpha1.StatusInProgress,
	v1alpha1.StatusPaused,
	v1alpha1.StatusWaiting,
}

// aggregateNodeStatus is a node's Status across the Statuses of the NodeWrights that count on it.
// It reports false when none counts, and the node then carries no status label.
func aggregateNodeStatus(statuses []v1alpha1.Status) (v1alpha1.Status, bool) {
	if len(statuses) == 0 {
		return "", false
	}
	if !slices.ContainsFunc(statuses, func(status v1alpha1.Status) bool { return status != v1alpha1.StatusComplete }) {
		return v1alpha1.StatusComplete, true
	}
	for _, status := range nodeStatusPrecedence {
		if slices.Contains(statuses, status) {
			return status, true
		}
	}
	return v1alpha1.StatusUnknown, true
}

// countedNodeStatuses collects, per node name, the Status of every NodeWright that selects the
// node. A disabled NodeWright does no work, so it neither holds a node back nor counts toward it.
func countedNodeStatuses(clusterState *clusterState) map[string][]v1alpha1.Status {
	statuses := make(map[string][]v1alpha1.Status)
	for _, skyhook := range clusterState.skyhooks {
		if skyhook.IsDisabled() {
			continue
		}
		for _, node := range skyhook.GetNodes() {
			name := node.GetNode().Name
			statuses[name] = append(statuses[name], node.Status())
		}
	}
	return statuses
}

// setNodeStatusLabels sets node's status label to status, or removes it when no NodeWright counts
// on the node, and marks the node bootstrapped the first time status is complete. It reports
// whether it changed anything. The bootstrapped label and its timestamp are never removed or
// rewritten, so later work on the node does not make it look new.
func setNodeStatusLabels(node *corev1.Node, status v1alpha1.Status, counted bool, now time.Time) bool {
	if !counted {
		if _, labeled := node.Labels[v1alpha1.NodeStatusLabel]; !labeled {
			return false
		}
		delete(node.Labels, v1alpha1.NodeStatusLabel)
		return true
	}

	changed := false
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	if node.Labels[v1alpha1.NodeStatusLabel] != string(status) {
		node.Labels[v1alpha1.NodeStatusLabel] = string(status)
		changed = true
	}
	if _, bootstrapped := node.Labels[v1alpha1.BootstrappedLabel]; status == v1alpha1.StatusComplete && !bootstrapped {
		node.Labels[v1alpha1.BootstrappedLabel] = annotationTrueValue
		if _, stamped := node.Annotations[v1alpha1.BootstrappedAtAnnotation]; !stamped {
			if node.Annotations == nil {
				node.Annotations = make(map[string]string)
			}
			node.Annotations[v1alpha1.BootstrappedAtAnnotation] = now.UTC().Format(time.RFC3339)
		}
		changed = true
	}
	return changed
}

// HandleNodeStatusLabels publishes each node's Status across the NodeWrights that select it, and
// marks a node bootstrapped the first time that Status is complete. Nodes named in keep are left
// as they are: their in-memory state predates a reboot whose reset has not landed.
func (r *SkyhookReconciler) HandleNodeStatusLabels(ctx context.Context, clusterState *clusterState, nodes *corev1.NodeList, keep []string) error {
	if nodes == nil {
		return nil
	}
	statuses := countedNodeStatuses(clusterState)
	now := r.now()
	errs := make([]error, 0)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if slices.Contains(keep, node.Name) {
			continue
		}
		status, counted := aggregateNodeStatus(statuses[node.Name])
		// Probe on copies of the maps alone: almost every node is already current, and the
		// fresh read and patch below are only worth paying for one that is not.
		probe := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(node.Labels), Annotations: maps.Clone(node.Annotations)}}
		if !setNodeStatusLabels(probe, status, counted, now) {
			continue
		}
		uid := node.UID
		err := patchNodeState(ctx, r.dal, r.uncached, r.Client, node.Name, func(fresh *corev1.Node) (bool, error) {
			// The fresh read goes by name, and a node that joined under it since the pass listed the
			// nodes would otherwise get a status, and a bootstrapped marker, worked out for another.
			if fresh.UID != uid {
				return false, nil
			}
			return setNodeStatusLabels(fresh, status, counted, now), nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("setting status labels on node %s: %w", node.Name, err))
		}
	}
	return utilerrors.NewAggregate(errs)
}

// removeNodeStatusLabels takes the status label off every node, for a cluster with no NodeWright
// left: the nodes the last one selected still carry it.
func (r *SkyhookReconciler) removeNodeStatusLabels(ctx context.Context) error {
	nodes, err := r.dal.GetNodes(ctx)
	if err != nil {
		return fmt.Errorf("getting nodes to remove their status label: %w", err)
	}
	return r.HandleNodeStatusLabels(ctx, &clusterState{}, nodes, nil)
}

// autoTaintNewNodes auto-taints new nodes, reporting whether it tainted any and whether it left
// any out. A node it could not taint is left out of the returned cluster state instead of stopping
// every NodeWright: processing it would annotate it, and an annotated node is no longer new, so its
// taint would never be retried. Left out, it stays new and the next pass tries again.
func (r *SkyhookReconciler) autoTaintNewNodes(ctx context.Context, clusterState *clusterState, skyhooks *v1alpha1.NodeWrightList, nodes *corev1.NodeList, deploymentPolicies *v1alpha1.DeploymentPolicyList) (bool, bool, *clusterState, error) {
	tainted, untainted, err := r.HandleAutoTaint(ctx, clusterState)
	if err != nil {
		// Logged rather than returned: a returned error would replace the pass's own requeue with the
		// error backoff, and the pass requeues within pendingRetryInterval while a node is left out.
		log.FromContext(ctx).Error(err, "leaving nodes that could not be auto-tainted out of this pass", "nodes", untainted)
	}
	if tainted || len(untainted) == 0 {
		return tainted, false, clusterState, nil
	}
	nodes = &corev1.NodeList{Items: slices.DeleteFunc(slices.Clone(nodes.Items), func(node corev1.Node) bool {
		return slices.Contains(untainted, node.Name)
	})}
	clusterState, err = BuildState(skyhooks, nodes, deploymentPolicies)
	if err != nil {
		return false, true, nil, fmt.Errorf("building cluster state without nodes that could not be auto-tainted: %w", err)
	}
	return false, true, clusterState, nil
}

// HandleAutoTaint applies the runtime-required taint to new nodes matching runtime-required
// Skyhooks that have AutoTaintNewNodes enabled. Only the configured taint is ever applied;
// the legacy key is recognised on the way in and removed on completion, never stamped.
// It reports whether it tainted any node and names the nodes it could not taint.
func (r *SkyhookReconciler) HandleAutoTaint(ctx context.Context, clusterState *clusterState) (bool, []string, error) {
	errs := make([]error, 0)
	changed := false
	var untainted []string
	for _, node := range clusterState.getAutoTaintNodes(r.opts.GetRuntimeRequiredTaints()) {
		added, err := r.addRuntimeRequiredTaint(ctx, node.Name, true)
		if err != nil {
			errs = append(errs, err)
			untainted = append(untainted, node.Name)
			r.recorder.Eventf(node, nil, corev1.EventTypeWarning, EventsReasonAutoTaint, "TaintFailed",
				"could not apply the runtime-required taint to node [%s], left out of reconciliation until it lands: %v", node.Name, err)
		}
		if added {
			nodewrightReconcileAutoTaints.Inc()
		}
		changed = changed || added
	}
	return changed, untainted, utilerrors.NewAggregate(errs)
}

// addRuntimeRequiredTaint applies the runtime-required taint to a node that carries no
// recognised one, optionally marking the node as auto-tainted, and reports whether its patch
// landed. It re-reads the node inside each conflict retry: spec.taints is an atomic list, so a
// patch built from the pass's snapshot replaces the whole list, dropping taints other controllers
// added since and restoring ones they removed.
func (r *SkyhookReconciler) addRuntimeRequiredTaint(ctx context.Context, nodeName string, markAutoTainted bool) (bool, error) {
	taint := r.opts.GetRuntimeRequiredTaint()
	added, err := patchNodeStateFrom(ctx, r.dal, r.uncached, r.Client, nodeName, 0, func(node *corev1.Node) (bool, error) {
		if hasAnyTaint(node, r.opts.GetRuntimeRequiredTaints()) {
			return false, nil
		}
		node.Spec.Taints = append(node.Spec.Taints, taint)
		if markAutoTainted {
			if node.Annotations == nil {
				node.Annotations = make(map[string]string)
			}
			node.Annotations[autoTaintAnnotationKey(taint.Key)] = annotationTrueValue
		}
		return true, nil
	})
	if err != nil {
		return false, fmt.Errorf("adding runtime-required taint to node %s: %w", nodeName, err)
	}
	return added, nil
}

// setPodResources sets resources for all containers and init containers in the pod if override is set, else leaves empty for LimitRange
func setPodResources(pod *corev1.Pod, res *v1alpha1.ResourceRequirements) {
	if res == nil {
		return
	}
	if !res.CPURequest.IsZero() || !res.CPULimit.IsZero() || !res.MemoryRequest.IsZero() || !res.MemoryLimit.IsZero() {
		for i := range pod.Spec.InitContainers {
			pod.Spec.InitContainers[i].Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    res.CPULimit,
					corev1.ResourceMemory: res.MemoryLimit,
				},
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    res.CPURequest,
					corev1.ResourceMemory: res.MemoryRequest,
				},
			}
		}
	}
}

// PartitionNodesIntoCompartments partitions nodes for each skyhook that uses deployment policies.
func partitionNodesIntoCompartments(clusterState *clusterState) error {
	for _, skyhook := range clusterState.skyhooks {
		// Skip skyhooks without a deployment policy (they use the default compartment created in BuildState)
		if skyhook.GetSkyhook().Spec.DeploymentPolicy == "" {
			continue
		}

		// Skip if no compartments exist (e.g., deployment policy not found)
		// The webhook should prevent this at admission time, and the controller sets a condition at runtime,
		// but we guard here to prevent panics if the policy goes missing
		if len(skyhook.GetCompartments()) == 0 {
			continue
		}

		// Clear all compartments before reassigning nodes to prevent stale nodes
		// This ensures nodes are only in their current compartment based on current labels
		for _, compartment := range skyhook.GetCompartments() {
			compartment.ClearNodes()
		}

		for _, node := range skyhook.GetNodes() {
			compartmentName, err := skyhook.AssignNodeToCompartment(node)
			if err != nil {
				return fmt.Errorf("error assigning node %s: %w", node.GetNode().Name, err)
			}
			if err := skyhook.AddCompartmentNode(compartmentName, node); err != nil {
				return fmt.Errorf("error adding node %s to compartment %s: %w", node.GetNode().Name, compartmentName, err)
			}
		}
	}

	return nil
}

// validateAndUpsertSkyhookData performs validation and configmap operations for a skyhook.
//
// The second return value (pendingSync) reports that an owned ConfigMap diverged from
// spec but the write was deferred because the completedNodes gate was closed. It is
// deliberately decoupled from the first (shouldReturn): a deferred sync must NOT
// short-circuit the reconcile, because progression toward the gate opening happens in
// processSkyhooksPerNode. The caller uses pendingSync only to shorten the otherwise
// MaxInterval idle requeue so the deferred write is retried promptly (issue #245).
func (r *SkyhookReconciler) validateAndUpsertSkyhookData(ctx context.Context, skyhook SkyhookNodes, clusterState *clusterState) (bool, bool, ctrl.Result, error) {
	if yes, result, err := shouldReturn(r.ValidateRunningPackages(ctx, skyhook, clusterState.rebootCleanupPending[skyhook.GetSkyhook().Name])); yes {
		return yes, false, result, err
	}

	if yes, result, err := shouldReturn(r.ValidateNodeConfigmaps(ctx, skyhook.GetSkyhook().Name, skyhook.GetNodes())); yes {
		return yes, false, result, err
	}

	updated, pendingSync, err := r.UpsertConfigmaps(ctx, skyhook, clusterState)
	if err != nil {
		return true, false, ctrl.Result{}, err
	}
	if updated {
		return true, false, ctrl.Result{RequeueAfter: time.Second * 2}, nil
	}

	return false, pendingSync, ctrl.Result{}, nil
}
