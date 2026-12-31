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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	skyhookv1 "github.com/NVIDIA/nodewright/operator/api/v1alpha1"
	skyhookNodesMock "github.com/NVIDIA/nodewright/operator/internal/controller/mock"
	"github.com/NVIDIA/nodewright/operator/internal/dal"
	dalMock "github.com/NVIDIA/nodewright/operator/internal/dal/mock"
	"github.com/NVIDIA/nodewright/operator/internal/drain"
	"github.com/NVIDIA/nodewright/operator/internal/version"
	"github.com/NVIDIA/nodewright/operator/internal/wrapper"
	wrapperMock "github.com/NVIDIA/nodewright/operator/internal/wrapper/mock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/mock"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	testingclock "k8s.io/utils/clock/testing"
	kptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("Ready with pending package config", func() {
	type scenario struct {
		data                                    string
		paused, uninstalled, reset, gone, empty bool
		reads                                   int
	}
	DescribeTable("refreshes the condition before resetting nodes", func(tc scenario, want metav1.ConditionStatus) {
		pkg := v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "driver", Version: "1.0.0"},
			Image:      "example/driver",
			ConfigMap:  map[string]string{"config.sh": tc.data},
		}
		if tc.uninstalled {
			pkg.Uninstall = &v1alpha1.Uninstall{Enabled: true, Apply: true}
		}
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "config-edit", Generation: 2},
			Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{pkg.Name: pkg}},
		}
		if tc.paused {
			nw.Annotations = map[string]string{v1alpha1.METADATA_PREFIX + "/pause": "true"}
		}
		nw.Status.Status = v1alpha1.StatusComplete
		nw.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "NodesConverged"}}
		ns := v1alpha1.NodeState{}
		if !tc.uninstalled {
			ns.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")
		}
		raw, err := json.Marshal(ns)
		Expect(err).NotTo(HaveOccurred())
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Annotations: map[string]string{nodeStateAnnotationKey(nw.Name): string(raw)}}}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: packageConfigMapName(nw.Name, pkg.Name, pkg.Version), Namespace: opts.Namespace},
			Data:       map[string]string{"config.sh": "old"},
		}
		scheme := k8sClient.Scheme()
		c := newFakeClientBuilder().WithScheme(scheme).WithObjects(nw, node, cm).
			WithStatusSubresource(nw, node).Build()
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(10), opts)
		Expect(err).NotTo(HaveOccurred())
		nodes := &corev1.NodeList{}
		if !tc.empty {
			nodes.Items = append(nodes.Items, *node)
		}
		cs, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}}, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		skyhook := cs.skyhooks[0]
		Expect(skyhook.IsComplete()).To(BeTrue())
		if tc.reset {
			// The ConfigMap has caught up, but the node snapshot predates the reset.
			ns.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateInProgress, v1alpha1.StageConfig, 0, "")
			raw, err := json.Marshal(ns)
			Expect(err).NotTo(HaveOccurred())
			node = node.DeepCopy()
			node.Annotations[nodeStateAnnotationKey(nw.Name)] = string(raw)
		}
		live := newFakeClientBuilder().WithScheme(scheme)
		if !tc.gone {
			live.WithObjects(node)
		}
		reads := 0
		r.uncached = interceptor.NewClient(live.Build(), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*metav1.PartialObjectMetadata); ok {
					reads++
					Expect(key.Name).To(Equal(node.Name))
					deadline, ok := ctx.Deadline()
					Expect(ok).To(BeTrue())
					Expect(time.Until(deadline)).To(BeNumerically("<=", readyNodeReadTimeout))
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		Expect(r.refreshSkyhookConditions(ctx, cs, skyhook)).To(Succeed())
		Expect(reads).To(Equal(tc.reads))
		Expect(skyhook.IsComplete()).To(BeTrue())

		Expect(c.Get(ctx, client.ObjectKeyFromObject(nw), nw)).To(Succeed())
		for _, conditionType := range []string{"Ready", v1alpha1.METADATA_PREFIX + "/Ready"} {
			ready := meta.FindStatusCondition(nw.Status.Conditions, conditionType)
			Expect(ready).NotTo(BeNil())
			Expect(ready.ObservedGeneration).To(Equal(nw.Generation))
			Expect(ready.Status).To(Equal(want))
			if want == metav1.ConditionFalse {
				Expect(ready.Reason).To(Equal(wrapper.SkyhookReadyConditionReason(v1alpha1.StatusInProgress)))
			}
		}
		Expect(nw.Status.Status).To(Equal(v1alpha1.StatusComplete))
		transition := meta.FindStatusCondition(nw.Status.Conditions, wrapper.LegacySkyhookConditionTransition)
		Expect(transition).NotTo(BeNil())
		if tc.paused {
			Expect(transition.Status).To(Equal(metav1.ConditionFalse))
		} else {
			Expect(transition.Status).To(Equal(metav1.ConditionTrue))
		}
	},
		Entry("after a config-only edit", scenario{data: "new"}, metav1.ConditionFalse),
		Entry("after a config-only edit while paused", scenario{data: "new", paused: true}, metav1.ConditionFalse),
		Entry("after uninstall on every node", scenario{data: "new", uninstalled: true}, metav1.ConditionTrue),
		Entry("with a stale node snapshot after reset", scenario{data: "old", reset: true, reads: 1}, metav1.ConditionFalse),
		Entry("when the selected node disappeared", scenario{data: "old", gone: true, reads: 1}, metav1.ConditionFalse),
		Entry("with no nodes selected", scenario{data: "old", empty: true}, metav1.ConditionTrue),
		Entry("with matching config", scenario{data: "old", reads: 1}, metav1.ConditionTrue),
	)
})

var _ = Describe("Dependency graph validation for existing NodeWrights", func() {
	var r *SkyhookReconciler
	var c client.Client
	var nw *v1alpha1.NodeWright

	BeforeEach(func() {
		nw = &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-cycle", Generation: 1, Finalizers: []string{SkyhookFinalizer}, Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version": version.VERSION}},
			Spec: v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{
				"pkg-a": {PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.2.3"}, Image: "example/a", DependsOn: map[string]string{"pkg-b": "2.1.4"}},
				"pkg-b": {PackageRef: v1alpha1.PackageRef{Name: "pkg-b", Version: "2.1.4"}, Image: "example/b", DependsOn: map[string]string{"pkg-a": "1.2.3"}},
			}},
		}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cycle-node", Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + nw.Name: version.VERSION}}}
		c = newFakeClientBuilder().WithScheme(scheme).WithObjects(nw, node).
			WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string { return []string{obj.(*corev1.Pod).Spec.NodeName} }).Build()
		var err error
		r, err = NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())
	})

	refresh := func() *clusterState {
		GinkgoHelper()
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		cs, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}}, &corev1.NodeList{}, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		Expect(r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])).To(Succeed())
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		return cs
	}

	It("persists a stable diagnostic without matching nodes and clears it after correction", func() {
		refresh()
		condition := meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.ObservedGeneration).To(Equal(nw.Generation))
		Expect(condition.Message).To(ContainSubstring("dependency cycle: pkg-a|1.2.3 -> pkg-b|2.1.4 -> pkg-a|1.2.3"))
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "nodewright.nvidia.com/DependencyGraphInvalid")).To(BeNil())
		previous := *condition
		refresh()
		Expect(*meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).To(Equal(previous))

		delete(nw.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
		nw.Generation++
		Expect(c.Update(ctx, nw)).To(Succeed())
		refresh()
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeNil())
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "corrected-node"}}, nw)
		Expect(err).ToNot(HaveOccurred())
		next, err := node.RunNext()
		Expect(err).ToNot(HaveOccurred())
		Expect(next).To(HaveLen(1))
		Expect(next[0].Name).To(Equal("pkg-b"))
	})

	It("requeues an invalid graph normally without scheduling packages", func() {
		var result reconcile.Result
		for range 12 {
			var err error
			result, err = r.Reconcile(ctx, globalReconcileKey)
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: r.opts.MaxInterval}))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nw), nw)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeTrue())
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
	})

	It("clears persisted drain blockers for a cyclic graph without logging drain errors", func() {
		pkg := nw.Spec.Packages["pkg-a"]
		pkg.Interrupt = &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}
		nw.Spec.Packages["pkg-a"] = pkg
		nw.Spec.PodNonInterruptLabels.MatchLabels = map[string]string{"workload": "protected"}
		Expect(c.Update(ctx, nw)).To(Succeed())
		for _, condition := range []metav1.Condition{
			{Type: wrapper.SkyhookConditionDrainBlocked, Reason: string(drain.BlockReasonPodDisruptionBudget)},
			{Type: wrapper.SkyhookConditionBlocked, Reason: wrapper.SkyhookReasonNonInterruptPodsRunning},
		} {
			condition.Status = metav1.ConditionTrue
			condition.LastTransitionTime = metav1.Now()
			nw.Status.Conditions = append(nw.Status.Conditions, condition)
		}
		Expect(c.Status().Update(ctx, nw)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "cycle-node"}, node)).To(Succeed())
		blocked, err := json.Marshal([]drain.BlockedPod{{Namespace: "default", Name: "protected", Reason: drain.BlockReasonPodDisruptionBudget}})
		Expect(err).ToNot(HaveOccurred())
		blockedKey := v1alpha1.METADATA_PREFIX + "/drainBlocked_" + nw.Name
		node.Annotations[blockedKey] = string(blocked)
		Expect(c.Update(ctx, node)).To(Succeed())
		var output bytes.Buffer
		logger := zap.New(zap.WriteTo(&output))
		for range 3 {
			_, err := r.Reconcile(log.IntoContext(ctx, logger), globalReconcileKey)
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(output.String()).ToNot(ContainSubstring("error deciding whether node waits on an interrupt drain"))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		Expect(node.Annotations).ToNot(HaveKey(blockedKey))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nw), nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, wrapper.SkyhookConditionDrainBlocked)).To(BeNil())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, wrapper.SkyhookConditionBlocked)).To(BeNil())
		Expect(meta.IsStatusConditionTrue(nw.Status.Conditions, wrapper.SkyhookConditionDependencyGraphInvalid)).To(BeTrue())
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())

		delete(nw.Spec.Packages["pkg-a"].DependsOn, "pkg-b")
		Expect(c.Update(ctx, nw)).To(Succeed())
		refresh()
		wrapped, err := wrapper.NewSkyhookNode(node, nw)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeNeedsInterruptDrain(wrapped, nil, false)).To(BeTrue())
	})

	It("keeps malformed node state visible even with an invalid graph", func() {
		refresh()
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "malformed-cycle-node",
			Annotations: map[string]string{
				nodeStateAnnotationKey(nw.Name): "{not-json",
			},
		}}, nw)
		Expect(err).ToNot(HaveOccurred())
		_, err = nodeNeedsInterruptDrain(node, nil, false)
		Expect(err).To(MatchError(ContainSubstring("reading node state")))
	})

	DescribeTable("reports the cycle without scheduling later-ordered work on the same node", func(samePriority bool) {
		later := nw.DeepCopy()
		later.Name = "later-work"
		later.ResourceVersion = ""
		later.Spec.Priority = nw.Spec.Priority + 1
		if samePriority {
			later.Spec.Priority = nw.Spec.Priority
		}
		delete(later.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
		Expect(c.Create(ctx, later)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "cycle-node"}, node)).To(Succeed())
		node.Annotations[v1alpha1.METADATA_PREFIX+"/version_"+later.Name] = version.VERSION
		Expect(c.Update(ctx, node)).To(Succeed())
		var result reconcile.Result
		for range 12 {
			var err error
			result, err = r.Reconcile(ctx, globalReconcileKey)
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: r.opts.MaxInterval}))
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).ToNot(BeNil())
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())

		delete(nw.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
		nw.Generation++
		Expect(c.Update(ctx, nw)).To(Succeed())
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: nw.Name}})
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeNil())
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).ToNot(BeEmpty())
		for _, job := range jobs.Items {
			Expect(job.Labels[nameLabel]).To(Equal(nw.Name))
		}
	}, Entry("later priority", false), Entry("same priority, later name", true))

	DescribeTable("preserves scheduling and operational errors alongside an invalid graph", func(disjoint, global, failJob bool) {
		nw.Spec.NodeSelector = metav1.LabelSelector{MatchLabels: map[string]string{"pool": "cycle"}}
		if global {
			nw.Spec.Sequencing = v1alpha1.SequencingAll
		}
		Expect(c.Update(ctx, nw)).To(Succeed())
		healthy := nw.DeepCopy()
		healthy.Name = "healthy-work"
		healthy.ResourceVersion = ""
		healthy.Spec.Priority--
		delete(healthy.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "cycle-node"}, node)).To(Succeed())
		node.Labels = map[string]string{"pool": "cycle"}
		if disjoint {
			healthy.Spec.Priority = nw.Spec.Priority + 1
			healthy.Spec.NodeSelector = metav1.LabelSelector{MatchLabels: map[string]string{"pool": "healthy"}}
			Expect(c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "healthy-node", Labels: map[string]string{"pool": "healthy"},
				Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + healthy.Name: version.VERSION},
			}})).To(Succeed())
		} else {
			node.Annotations[v1alpha1.METADATA_PREFIX+"/version_"+healthy.Name] = version.VERSION
		}
		Expect(c.Update(ctx, node)).To(Succeed())
		Expect(c.Create(ctx, healthy)).To(Succeed())
		if failJob {
			c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, options ...client.CreateOption) error {
					if _, ok := obj.(*batchv1.Job); ok {
						return errors.New("job creation failed")
					}
					return c.Create(ctx, obj, options...)
				},
			})
			var err error
			r, err = NewSkyhookReconciler(c.Scheme(), c, c, events.NewFakeRecorder(100), opts)
			Expect(err).ToNot(HaveOccurred())
		}
		var result reconcile.Result
		failures := 0
		for range 12 {
			var err error
			result, err = r.Reconcile(ctx, globalReconcileKey)
			if err != nil && failJob {
				Expect(err).To(MatchError(ContainSubstring("job creation failed")))
				Expect(err.Error()).ToNot(ContainSubstring("dependency cycle"))
				failures++
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		}
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).ToNot(BeNil())
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		if global || failJob {
			Expect(jobs.Items).To(BeEmpty())
			if failJob {
				Expect(failures).To(BeNumerically(">", 0))
			} else {
				Expect(result).To(Equal(reconcile.Result{RequeueAfter: r.opts.MaxInterval}))
			}
			return
		}
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: 2 * time.Second}))
		Expect(jobs.Items).ToNot(BeEmpty())
		for _, job := range jobs.Items {
			Expect(job.Labels[nameLabel]).To(Equal(healthy.Name))
		}
	}, Entry("higher-priority predecessor on the same node", false, false, false),
		Entry("lower-priority rollout on a separate node", true, false, false),
		Entry("global predecessor still blocks a separate node", true, true, false),
		Entry("healthy Job creation errors still reach the queue", true, false, true))

	DescribeTable("keeps the diagnostic while processing is suspended", func(annotation string) {
		nw.Annotations = map[string]string{v1alpha1.METADATA_PREFIX + "/" + annotation: "true"}
		Expect(c.Update(ctx, nw)).To(Succeed())
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: nw.Name}})
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).ToNot(BeNil())
	}, Entry("paused", "pause"), Entry("disabled", "disable"))

	It("does not prevent deletion when no packages need uninstalling", func() {
		Expect(c.Delete(ctx, nw)).To(Succeed())
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: nw.Name}})
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw))).To(BeTrue())
	})

	It("keeps deletion pending while a cyclic graph has installed uninstall-enabled packages", func() {
		pkg := nw.Spec.Packages["pkg-a"]
		pkg.Uninstall = &v1alpha1.Uninstall{Enabled: true}
		nw.Spec.Packages["pkg-a"] = pkg
		Expect(c.Update(ctx, nw)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "cycle-node"}, node)).To(Succeed())
		sn, err := wrapper.NewSkyhookNode(node, nw)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		Expect(c.Update(ctx, sn.GetNode())).To(Succeed())
		Expect(c.Delete(ctx, nw)).To(Succeed())
		for range 12 {
			_, err := r.Reconcile(ctx, globalReconcileKey)
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nw), nw)).To(Succeed())
		Expect(nw.DeletionTimestamp).ToNot(BeNil())
		Expect(nw.Finalizers).To(ContainElement(SkyhookFinalizer))
		Expect(meta.IsStatusConditionTrue(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeTrue())
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		sn, err = wrapper.NewSkyhookNode(node, nw)
		Expect(err).ToNot(HaveOccurred())
		state, err := sn.State()
		Expect(err).ToNot(HaveOccurred())
		Expect(state).To(HaveKey(pkg.GetUniqueName()))
	})

	It("does not resume an existing suspended Job while the dependency graph is invalid", func() {
		pkg := nw.Spec.Packages["pkg-a"]
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "cycle-node"}, node)).To(Succeed())
		sn, err := wrapper.NewSkyhookNode(node, nw)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
		Expect(c.Update(ctx, sn.GetNode())).To(Succeed())
		cs, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}}, &corev1.NodeList{Items: []corev1.Node{*sn.GetNode()}}, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		job := createJobFromPackage(r.opts, &pkg, cs.skyhooks[0].GetSkyhook(), node.Name, v1alpha1.StageApply)
		job.Spec.Suspend = ptr(true)
		Expect(SetPackages(job, nw, pkg.Image, v1alpha1.StageApply, &pkg)).To(Succeed())
		state, err := sn.State()
		Expect(err).ToNot(HaveOccurred())
		jobPackage, err := GetPackage(job)
		Expect(err).ToNot(HaveOccurred())
		Expect(jobPackage).ToNot(BeNil())
		Expect(r.jobIsStale(job, jobPackage, state, cs.skyhooks[0])).To(BeFalse())
		Expect(c.Create(ctx, job)).To(Succeed())
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: nw.Name}})
			Expect(err).ToNot(HaveOccurred())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(job), job)).To(Succeed())
			Expect(job.Spec.Suspend).To(HaveValue(BeTrue()))
			jobPackage, err = GetPackage(job)
			Expect(err).ToNot(HaveOccurred())
			Expect(jobPackage.Invalid).To(BeFalse())
		}
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeTrue())

		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		delete(nw.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
		nw.Generation++
		Expect(c.Update(ctx, nw)).To(Succeed())
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: nw.Name}})
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(job), job)).To(Succeed())
		Expect(job.Spec.Suspend).To(HaveValue(BeFalse()))
		Expect(c.Get(ctx, types.NamespacedName{Name: nw.Name}, nw)).To(Succeed())
		Expect(meta.FindStatusCondition(nw.Status.Conditions, "DependencyGraphInvalid")).To(BeNil())
	})

	It("persists a bounded diagnostic for a large cycle through the API server", func() {
		large := nw.DeepCopy()
		large.Name = "large-dependency-cycle"
		large.ResourceVersion = ""
		large.Spec.InterruptionBudget.Percent = ptr(25)
		large.Spec.Packages = v1alpha1.Packages{}
		for i := range 700 {
			name := fmt.Sprintf("package-%034da", i)
			parent := fmt.Sprintf("package-%034da", (i+1)%700)
			large.Spec.Packages[name] = v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: name, Version: "1.2.3"}, Image: "example/package", DependsOn: map[string]string{parent: "1.2.3"}}
		}
		// This suite's API server has no admission webhook, representing a pre-existing CR.
		Expect(k8sClient.Create(ctx, large)).To(Succeed())
		DeferCleanup(func() {
			large.Finalizers = nil
			Expect(k8sClient.Update(ctx, large)).To(Succeed())
			Expect(k8sClient.Delete(ctx, large)).To(Succeed())
		})
		cs, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*large}}, &corev1.NodeList{}, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		r.dal = dal.New(k8sClient)
		// Save through the API client, not the fake, so schema limits are enforced.
		r.Client = k8sClient
		Expect(r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(large), large)).To(Succeed())
		condition := meta.FindStatusCondition(large.Status.Conditions, "DependencyGraphInvalid")
		Expect(condition).ToNot(BeNil())
		Expect(condition.Message).To(HaveLen(4096))
		Expect(condition.Message).To(HaveSuffix("..."))
	})
})

var _ = Describe("skyhook controller tests", func() {

	var logger = log.FromContext(ctx)

	DescribeTable("should queue only package pods in the operator namespace", func(namespace string, podLabels map[string]string, want bool) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Labels: podLabels}}
		filter := ownedPod("nodewright")
		Expect(filter.Create(event.CreateEvent{Object: pod})).To(Equal(want))
		Expect(filter.Update(event.UpdateEvent{ObjectNew: pod})).To(Equal(want))
		Expect(filter.Delete(event.DeleteEvent{Object: pod})).To(Equal(want))
		Expect(filter.Generic(event.GenericEvent{Object: pod})).To(Equal(want))
	},
		Entry("both labels in the operator namespace", "nodewright", map[string]string{
			nameLabel: "foobar", v1alpha1.METADATA_PREFIX + "/package": "tuning-1.0.0",
		}, true),
		Entry("copied labels in another namespace", "workloads", map[string]string{
			nameLabel: "foobar", v1alpha1.METADATA_PREFIX + "/package": "tuning-1.0.0",
		}, false),
		Entry("name label alone", "nodewright", map[string]string{nameLabel: "foobar"}, false),
		Entry("package label alone", "nodewright", map[string]string{
			v1alpha1.METADATA_PREFIX + "/package": "tuning-1.0.0",
		}, false),
		Entry("no labels", "nodewright", nil, false),
	)

	It("should use the configured namespace for legacy and custom installs", func() {
		for _, namespace := range []string{"skyhook", "custom-operator"} {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Labels: map[string]string{
					nameLabel: "foobar", v1alpha1.METADATA_PREFIX + "/package": "tuning-1.0.0",
				},
			}}
			Expect(ownedPod(namespace).Create(event.CreateEvent{Object: pod})).To(BeTrue())
			pod.Namespace = "nodewright"
			Expect(ownedPod(namespace).Create(event.CreateEvent{Object: pod})).To(BeFalse())
		}
	})

	It("should not return if there are no skyhooks", func() {

		r, err := operator.Reconcile(context.TODO(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "foo", Namespace: ""}})
		Expect(err).ToNot(HaveOccurred())
		Expect(r.RequeueAfter).To(BeEquivalentTo(0))
	})

	Context("cluster state", func() {
		It("should pick the correct number of nodes by percent", func() {

			testfunc := func(percent, count, expected int) {
				skyhooks := &v1alpha1.NodeWrightList{
					Items: []v1alpha1.NodeWright{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "skyhook1",
							},
							Spec: v1alpha1.NodeWrightSpec{
								InterruptionBudget: v1alpha1.InterruptionBudget{
									Percent: ptr[int](percent),
								},
								Packages: v1alpha1.Packages{
									"test-package": v1alpha1.Package{
										PackageRef: v1alpha1.PackageRef{
											Name:    "test-package",
											Version: "1.0.0",
										},
									},
								},
							},
						},
					},
				}

				nodes := &corev1.NodeList{
					Items: make([]corev1.Node, 0),
				}
				for i := 0; i < count; i++ {
					nodes.Items = append(nodes.Items,
						corev1.Node{
							ObjectMeta: metav1.ObjectMeta{
								Name: fmt.Sprintf("node_%d", i),
								// Annotations: map[string]string{
								// 	"nodewright.nvidia.com/state": string(v1alpha1.ENABLED),
								// },
							},
						})
				}
				deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
				clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
				Expect(err).ToNot(HaveOccurred())

				for _, skyhook := range clusterState.skyhooks {
					picker := NewNodePicker(logger, opts.GetRuntimeRequiredTolerations())
					pick := picker.SelectNodes(skyhook, nil, nil)
					Expect(pick).To(HaveLen(expected))
				}
			}

			testfunc(20, 2, 1)
			testfunc(20, 6, 1)
			testfunc(20, 10, 2)
			testfunc(20, 15, 3)
			testfunc(0, 15, 1)

		})

		It("should pick the correct number of nodes by count", func() {

			testfunc := func(count, nodeCode, expected int) {
				skyhooks := &v1alpha1.NodeWrightList{
					Items: []v1alpha1.NodeWright{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "skyhook1",
							},
							Spec: v1alpha1.NodeWrightSpec{
								InterruptionBudget: v1alpha1.InterruptionBudget{
									Count: ptr[int](count),
								},
								Packages: v1alpha1.Packages{
									"test-package": v1alpha1.Package{
										PackageRef: v1alpha1.PackageRef{
											Name:    "test-package",
											Version: "1.0.0",
										},
									},
								},
							},
						},
					},
				}

				nodes := &corev1.NodeList{
					Items: make([]corev1.Node, 0),
				}
				for i := 0; i < nodeCode; i++ {
					nodes.Items = append(nodes.Items,
						corev1.Node{
							ObjectMeta: metav1.ObjectMeta{
								Name: fmt.Sprintf("node_%d", i),
								// Annotations: map[string]string{
								// 	"nodewright.nvidia.com/state": string(v1alpha1.ENABLED),
								// },
							},
						})
				}

				deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
				clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
				Expect(err).ToNot(HaveOccurred())

				for _, skyhook := range clusterState.skyhooks {
					picker := NewNodePicker(logger, opts.GetRuntimeRequiredTolerations())
					pick := picker.SelectNodes(skyhook, nil, nil)
					Expect(pick).To(HaveLen(expected))
				}
			}

			testfunc(1, 2, 1)
			testfunc(2, 6, 2)
			testfunc(0, 10, 1)
		})
	})

	It("should add a package's own interrupt on a config change only where this node still owes it", func() {
		reboot := &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}
		packages := []*v1alpha1.Package{
			{PackageRef: v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}, Interrupt: reboot},
			{PackageRef: v1alpha1.PackageRef{Name: "bar", Version: "1.0.0"}, Interrupt: reboot},
		}
		// keys on both packages, and none of them match a configInterrupts entry
		configUpdates := map[string][]string{"foo": {"a.conf"}, "bar": {"b.conf"}}
		owesFoo := func(p *v1alpha1.Package) bool { return p.Name == "foo" }

		interrupt, pack := fudgeInterruptWithPriority(packages, configUpdates, map[string][]*v1alpha1.Interrupt{}, owesFoo)
		Expect(interrupt).To(Equal(reboot))
		Expect(pack).To(Equal("foo"))

		interrupt, pack = fudgeInterruptWithPriority(packages, configUpdates, map[string][]*v1alpha1.Interrupt{}, func(*v1alpha1.Package) bool { return false })
		Expect(interrupt).To(BeNil())
		Expect(pack).To(BeEmpty())
	})

	It("should pick a package's own interrupt for a real node only while that node owes it", func() {
		reboot := &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}
		pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}, Interrupt: reboot}
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "sk"},
			Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{"foo": pkg}},
			Status:     v1alpha1.NodeWrightStatus{ConfigUpdates: map[string][]string{"foo": {"a.conf"}}}, // matches no configInterrupts
		}
		nodeWith := func(pending bool) wrapper.SkyhookNode {
			raw, err := json.Marshal(v1alpha1.NodeState{"foo|1.0.0": {Name: "foo", Version: "1.0.0", Stage: v1alpha1.StageConfig, State: v1alpha1.StateInProgress, InterruptPending: pending}})
			Expect(err).ToNot(HaveOccurred())
			node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "n1",
				Annotations: map[string]string{fmt.Sprintf("%s/nodeState_%s", v1alpha1.METADATA_PREFIX, skyhook.Name): string(raw)},
			}}, skyhook)
			Expect(err).ToNot(HaveOccurred())
			return node
		}

		interrupt, pack := nodeInterrupt(nodeWith(true), []*v1alpha1.Package{&pkg}, wrapper.NewSkyhookWrapper(skyhook))
		Expect(interrupt).To(Equal(reboot))
		Expect(pack).To(Equal("foo"))

		interrupt, pack = nodeInterrupt(nodeWith(false), []*v1alpha1.Package{&pkg}, wrapper.NewSkyhookWrapper(skyhook))
		Expect(interrupt).To(BeNil())
		Expect(pack).To(BeEmpty())
	})

	DescribeTable("should hold the merged interrupt until every other package with an interrupt reaches its interrupt stage",
		func(otherInterrupt *v1alpha1.Interrupt, otherStage v1alpha1.Stage, otherState v1alpha1.State, pending bool) {
			owner := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "a-kernel", Version: "1.0.0"}, Interrupt: &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}}
			other := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "b-tuned", Version: "1.0.0"}, Interrupt: otherInterrupt}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "sk"},
				Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{owner.Name: owner, other.Name: other}},
			}
			node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}, skyhook)
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Upsert(owner.PackageRef, "", v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
			if otherStage != "" {
				Expect(node.Upsert(other.PackageRef, "", otherState, otherStage, 0, "")).To(Succeed())
			}

			Expect(interruptContributorsPending(node, []*v1alpha1.Package{&owner, &other}, &owner)).To(Equal(pending))
		},
		Entry("not started yet", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.Stage(""), v1alpha1.State(""), true),
		Entry("applying", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageApply, v1alpha1.StateInProgress, true),
		Entry("between its apply and config", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageApply, v1alpha1.StateComplete, true),
		Entry("between its upgrade and config", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageUpgrade, v1alpha1.StateComplete, true),
		Entry("configuring", &v1alpha1.Interrupt{Type: v1alpha1.SERVICE, Services: []string{"tuned"}}, v1alpha1.StageConfig, v1alpha1.StateInProgress, true),
		Entry("done with config but not yet skipped", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageConfig, v1alpha1.StateComplete, true),
		Entry("skipped at its interrupt", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageInterrupt, v1alpha1.StateSkipped, false),
		Entry("past its interrupt", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StagePostInterrupt, v1alpha1.StateInProgress, false),
		Entry("erroring before its interrupt", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageApply, v1alpha1.StateErroring, false),
		Entry("mid-uninstall", &v1alpha1.Interrupt{Type: v1alpha1.REBOOT}, v1alpha1.StageUninstall, v1alpha1.StateInProgress, false),
		Entry("without an interrupt", nil, v1alpha1.StageApply, v1alpha1.StateComplete, false),
	)

	It("should merge interrupts", func() {
		packages := []*v1alpha1.Package{
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "foo",
					Version: "1.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "bar"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "bar",
					Version: "3.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"ducks", "kittens"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "buz",
					Version: "2.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "log"},
				},
			},
		}

		// this faulty interrupt should not even be considered
		// as it's not in the packages
		interrupts := map[string][]*v1alpha1.Interrupt{
			"bogus": {
				{
					Type: v1alpha1.REBOOT,
				},
			},
		}
		configUpdates := make(map[string][]string)
		interrupt, _package := fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(interrupt.Services).To(BeEquivalentTo([]string{"bar", "ducks", "foo", "kittens", "log"}))
		Expect(_package).To(BeEquivalentTo("bar"))

		packages = []*v1alpha1.Package{
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "foo",
					Version: "1.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "bar"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "bar",
					Version: "3.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"ducks", "kittens"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "buz",
					Version: "2.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "log"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name: "omg", Version: "1.2.3"},
				Interrupt: &v1alpha1.Interrupt{
					Type: v1alpha1.REBOOT,
				},
			},
		}

		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("omg"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.REBOOT))
		Expect(interrupt.Services).To(BeEmpty())

		packages = []*v1alpha1.Package{
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "foo",
					Version: "1.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "bar"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "bar",
					Version: "3.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"ducks", "kittens"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "buz",
					Version: "2.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "log"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name: "omg", Version: "1.2.3"},
				Interrupt: &v1alpha1.Interrupt{
					Type: v1alpha1.REBOOT,
				},
			},
		}

		interrupts = map[string][]*v1alpha1.Interrupt{
			"foo": {
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"dogs"},
				},
			},
			"buz": {
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"cows"},
				},
			},
		}

		configUpdates = map[string][]string{
			"buz": {
				"foo",
			},
			"omg": {
				"bar",
			},
		}

		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("bar"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.SERVICE))
		Expect(interrupt.Services).To(BeEquivalentTo([]string{"bar", "cows", "ducks", "foo", "kittens"}))

		packages = []*v1alpha1.Package{
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "foo",
					Version: "1.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "bar"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "bar",
					Version: "3.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"ducks", "kittens"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "buz",
					Version: "2.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type:     v1alpha1.SERVICE,
					Services: []string{"foo", "log"},
				},
			},
			{
				PackageRef: v1alpha1.PackageRef{
					Name: "omg", Version: "1.2.3"},
				Interrupt: &v1alpha1.Interrupt{
					Type: v1alpha1.REBOOT,
				},
			},
		}

		interrupts = map[string][]*v1alpha1.Interrupt{
			"foo": {
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"dogs"},
				},
			},
			"buz": {
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"cows"},
				},
			},
		}

		configUpdates = map[string][]string{
			"foo": {
				"foo",
			},
			"omg": {
				"bar",
			},
		}

		// configUpdate matches package so config interrupts are now added but not package interrupts
		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("bar"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.SERVICE))
		Expect(interrupt.Services).To(BeEquivalentTo([]string{"dogs", "ducks", "foo", "kittens", "log"}))
	})

	It("should merge interrupts without changing the packages' own interrupts", func() {
		// Every node's packages point at the same spec interrupts, and one pass merges for each
		// node in turn, so a merge on one node must not leak into the next node's interrupt.
		pkgA := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.0.0"},
			Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.SERVICE, Services: []string{"svc-a"}},
		}
		pkgB := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "pkg-b", Version: "1.0.0"},
			Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.SERVICE, Services: []string{"svc-b"}},
		}
		configUpdates := map[string][]string{}

		interrupt, pack := fudgeInterruptWithPriority([]*v1alpha1.Package{pkgA, pkgB}, configUpdates, map[string][]*v1alpha1.Interrupt{}, nil)
		Expect(pack).To(Equal("pkg-a"))
		Expect(interrupt.Services).To(Equal([]string{"svc-a", "svc-b"}))
		Expect(pkgA.Interrupt.Services).To(Equal([]string{"svc-a"}))
		Expect(pkgB.Interrupt.Services).To(Equal([]string{"svc-b"}))

		interrupt, pack = fudgeInterruptWithPriority([]*v1alpha1.Package{pkgA}, configUpdates, map[string][]*v1alpha1.Interrupt{}, nil)
		Expect(pack).To(Equal("pkg-a"))
		Expect(interrupt.Services).To(Equal([]string{"svc-a"}))

		// A higher-priority interrupt replaces a lower one, and later interrupts of the same
		// type merge into that replacement, so it must be a copy as well.
		pkgNoop := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "pkg-0", Version: "1.0.0"},
			Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.NOOP},
		}
		interrupt, pack = fudgeInterruptWithPriority([]*v1alpha1.Package{pkgNoop, pkgA, pkgB}, configUpdates, map[string][]*v1alpha1.Interrupt{}, nil)
		Expect(pack).To(Equal("pkg-a"))
		Expect(interrupt.Services).To(Equal([]string{"svc-a", "svc-b"}))
		Expect(pkgA.Interrupt.Services).To(Equal([]string{"svc-a"}))
		Expect(pkgB.Interrupt.Services).To(Equal([]string{"svc-b"}))
		Expect(pkgNoop.Interrupt.Services).To(BeEmpty())
	})

	It("Should filter envs correctly", func() {
		envs := []corev1.EnvVar{
			{
				Name:  "DOGS",
				Value: "foobar",
			},
			{
				Name:  "CATS",
				Value: "foobar",
			},
			{
				Name:  "DUCKS",
				Value: "foobar",
			},
		}

		Expect(FilterEnv(envs, "NOTEXIST")).To(BeEquivalentTo([]corev1.EnvVar{
			{
				Name:  "DOGS",
				Value: "foobar",
			},
			{
				Name:  "CATS",
				Value: "foobar",
			},
			{
				Name:  "DUCKS",
				Value: "foobar",
			},
		}))

		Expect(FilterEnv(envs, "CATS")).To(BeEquivalentTo([]corev1.EnvVar{
			{
				Name:  "DOGS",
				Value: "foobar",
			},
			{
				Name:  "DUCKS",
				Value: "foobar",
			},
		}))

		Expect(FilterEnv(envs, "CATS", "DUCKS")).To(BeEquivalentTo([]corev1.EnvVar{
			{
				Name:  "DOGS",
				Value: "foobar",
			},
		}))

		Expect(FilterEnv(envs, "CATS", "DUCKS", "DOGS")).To(BeNil())
	})

	It("Ensure all the config env vars are set", func() {
		opts := SkyhookOperatorOptions{
			Namespace:            "skyhook",
			MaxInterval:          time.Second * 61,
			ImagePullSecret:      "foo",
			CopyDirRoot:          "/tmp",
			ReapplyOnReboot:      true,
			RuntimeRequiredTaint: "skyhook.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "foo:bar",
			AgentLogRoot:         "/log",
			JobOperatorOptions: JobOperatorOptions{
				JobTTLSucceeded: time.Hour,
				JobTTLFailed:    24 * time.Hour,
			},
		}
		Expect(opts.Validate()).To(BeNil())

		envs := getAgentConfigEnvVars(opts, "package", "version", "id", "skyhook_name", 0)
		expected := []corev1.EnvVar{
			{
				Name:  "SKYHOOK_LOG_DIR",
				Value: "/log/skyhook_name",
			},
			{
				Name:  "SKYHOOK_ROOT_DIR",
				Value: "/tmp/skyhook_name",
			},
			{
				Name:  "COPY_RESOLV",
				Value: "false",
			},
			{
				Name:  "SKYHOOK_RESOURCE_ID",
				Value: "id_package_version",
			},
			{
				Name:  "SKYHOOK_NODE_ORDER",
				Value: "0",
			},
		}
		Expect(envs).To(BeEquivalentTo(expected))
	})

	Context("DrainNode", func() {
		fakeDrainClient := func(objects ...client.Object) client.WithWatch {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

			return newFakeClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
					pod, ok := obj.(*corev1.Pod)
					if !ok {
						return nil
					}
					return []string{pod.Spec.NodeName}
				}).
				Build()
		}

		It("should delete pods directly when disableEviction is true", func() {
			gracePeriodSeconds := int64(-1)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			baseClient := fakeDrainClient(pod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteOptions := &client.DeleteOptions{}
					deleteOptions.ApplyOptions(opts)
					if deleteOptions.GracePeriodSeconds != nil {
						gracePeriodSeconds = *deleteOptions.GracePeriodSeconds
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-delete"},
				Spec: v1alpha1.NodeWrightSpec{
					DrainConfig: &v1alpha1.DrainConfig{
						DisableEviction: ptr(true),
						GracePeriod:     &metav1.Duration{Duration: 7 * time.Second},
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			result, err := r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(gracePeriodSeconds).To(Equal(int64(7)))

			deletedPod := &corev1.Pod{}
			err = testClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "workload"}, deletedPod)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			result, err = r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeTrue())
		})

		It("should not report drained while an evicted pod is still terminating", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload",
					Namespace: "default",
					// The finalizer stands in for a pod that has accepted its eviction but has
					// not finished terminating, which is what drain now has to wait out.
					Finalizers: []string{"nodewright.nvidia.com/test-hold"},
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "workload-rs",
							Controller: ptr(true),
						},
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			deleteCount := 0
			baseClient := fakeDrainClient(pod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCount++
					return c.Delete(ctx, obj, opts...)
				},
			})

			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-terminating"},
				Spec: v1alpha1.NodeWrightSpec{
					DrainConfig: &v1alpha1.DrainConfig{
						DisableEviction: ptr(true),
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			_package := &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			}

			result, err := r.DrainNode(ctx, skyhookNode, _package)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(deleteCount).To(Equal(1))

			terminating := &corev1.Pod{}
			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "workload"}, terminating)).To(Succeed())
			Expect(terminating.DeletionTimestamp).ToNot(BeNil())

			isDrained, err := r.IsDrained(ctx, skyhookNode)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrained).To(BeFalse())

			result, err = r.DrainNode(ctx, skyhookNode, _package)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(deleteCount).To(Equal(1))

			terminating.Finalizers = nil
			Expect(testClient.Update(ctx, terminating)).To(Succeed())
			Expect(apierrors.IsNotFound(testClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "workload"}, &corev1.Pod{}))).To(BeTrue())

			result, err = r.DrainNode(ctx, skyhookNode, _package)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeTrue())
		})

		It("should wait without deleting unmanaged pods when force is false", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			deleteCalled := false
			evictCalled := false
			baseClient := fakeDrainClient(pod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalled = true
					return c.Delete(ctx, obj, opts...)
				},
				SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
					evictCalled = true
					return nil
				},
			})

			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
			Expect(err).ToNot(HaveOccurred())

			force := false
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-block"},
				Spec: v1alpha1.NodeWrightSpec{
					DrainConfig: &v1alpha1.DrainConfig{
						Force: &force,
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			result, err := r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(result.Blocked).To(ConsistOf(drain.BlockedPod{Namespace: "default", Name: "workload", Reason: drain.BlockReasonUnmanagedPod}))
			Expect(deleteCalled).To(BeFalse())
			Expect(evictCalled).To(BeFalse())
			Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusInProgress))
		})

		pdbCause := metav1.StatusCause{
			Type:    policyv1.DisruptionBudgetCause,
			Message: "The disruption budget web-pdb needs 2 healthy pods and has 2 currently",
		}
		tooManyRequests := func() *apierrors.StatusError {
			return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
		}
		withCauses := func(err *apierrors.StatusError, causes ...metav1.StatusCause) *apierrors.StatusError {
			if err.ErrStatus.Details == nil {
				err.ErrStatus.Details = &metav1.StatusDetails{}
			}
			err.ErrStatus.Details.Causes = causes
			return err
		}
		withoutDetails := func(err *apierrors.StatusError) *apierrors.StatusError {
			err.ErrStatus.Details = nil
			return err
		}

		// The 500 and 403 carry a DisruptionBudget cause too, so only their status code sets them apart.
		DescribeTable("classifyEvictionRejection", func(err error, isPDB bool) {
			reason, detail, ok := classifyEvictionRejection(err)

			Expect(ok).To(Equal(isPDB))
			if isPDB {
				Expect(reason).To(Equal(drain.BlockReasonPodDisruptionBudget))
				Expect(detail).To(Equal(pdbCause.Message))
			} else {
				Expect(reason).To(BeEmpty())
				Expect(detail).To(BeEmpty())
			}
		},
			Entry("a 429 with a DisruptionBudget cause", withCauses(tooManyRequests(), pdbCause), true),
			Entry("a 429 with other causes", withCauses(tooManyRequests(),
				metav1.StatusCause{Type: metav1.CauseTypeUnexpectedServerResponse, Message: pdbCause.Message}), false),
			Entry("a 429 with no causes", tooManyRequests(), false),
			Entry("a 429 with nil details", withoutDetails(tooManyRequests()), false),
			Entry("a 500", withCauses(apierrors.NewInternalError(errors.New("etcdserver: request timed out")), pdbCause), false),
			Entry("a 403", withCauses(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "web-0", errors.New("eviction denied")), pdbCause), false),
			Entry("an error that is not a StatusError", errors.New(pdbCause.Message), false),
		)

		// evictWith drains node-a, whose one pod is evictable, answering the eviction with rejection.
		evictWith := func(rejection error) (drain.DrainResult, error) {
			GinkgoHelper()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "web-0",
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "ReplicaSet", Name: "web", Controller: ptr(true)},
					},
				},
				Spec: corev1.PodSpec{
					NodeName:   "node-a",
					Containers: []corev1.Container{{Name: "web", Image: "busybox"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			testClient := interceptor.NewClient(fakeDrainClient(pod), interceptor.Funcs{
				SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
					Expect(subResourceName).To(Equal("eviction"))
					return rejection
				},
			})
			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
			Expect(err).ToNot(HaveOccurred())
			skyhookNode, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-evict"},
				Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
			})
			Expect(err).ToNot(HaveOccurred())

			return r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
		}

		It("reports a PodDisruptionBudget eviction rejection as a blocker, not an error", func() {
			result, err := evictWith(withCauses(tooManyRequests(), pdbCause))

			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(result.Blocked).To(ConsistOf(drain.BlockedPod{
				Namespace: "default",
				Name:      "web-0",
				Reason:    drain.BlockReasonPodDisruptionBudget,
				Detail:    pdbCause.Message,
			}))
		})

		It("returns an error for a 429 eviction rejection without a DisruptionBudget cause", func() {
			result, err := evictWith(tooManyRequests())

			Expect(err).To(MatchError(ContainSubstring("error evicting pod [default:web-0]")))
			Expect(result.Ready).To(BeFalse())
			Expect(result.Blocked).To(BeEmpty())
		})

		It("should block before drain when podNonInterruptLabels match a running pod", func() {
			goldenPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "golden",
					Namespace: "default",
					Labels: map[string]string{
						"workload": "golden",
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "golden", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			evictablePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "evictable",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "evictable", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			deleteCalled := false
			evictCalled := false
			baseClient := fakeDrainClient(goldenPod, evictablePod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalled = true
					return c.Delete(ctx, obj, opts...)
				},
				SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
					evictCalled = true
					return nil
				},
			})

			recorder := events.NewFakeRecorder(10)
			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, recorder, opts)
			Expect(err).ToNot(HaveOccurred())

			// Already cordoned in the API, so this spec exercises the podNonInterruptLabels
			// barrier rather than stopping at the earlier cordon-durability gate.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-a",
					Annotations: map[string]string{
						fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, "drain-golden"): "true",
					},
				},
				Spec: corev1.NodeSpec{Unschedulable: true},
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-golden"},
				Spec: v1alpha1.NodeWrightSpec{
					PodNonInterruptLabels: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"workload": "golden",
						},
					},
					DrainConfig: &v1alpha1.DrainConfig{
						DisableEviction: ptr(true),
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(ready).To(BeFalse())
			Expect(deleteCalled).To(BeFalse())
			Expect(evictCalled).To(BeFalse())
			Expect(skyhookNode.GetNode().Spec.Unschedulable).To(BeTrue())

			drainStartedAt, err := skyhookNode.DrainStartedAt()
			Expect(err).ToNot(HaveOccurred())
			Expect(drainStartedAt).To(BeNil())

			Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Drain drain blocked by non-interrupt pods [default/golden] for package [pkg:1.0.0] from [nodewright:drain-golden]")))

			Expect(testClient.Delete(ctx, goldenPod)).To(Succeed())

			ready, err = r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(ready).To(BeFalse(), "evictable pod is still being drained")
			Expect(deleteCalled).To(BeTrue(), "DrainNode should delete evictable pod")

			ready, err = r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(ready).To(BeTrue(), "node should be ready once all pods are drained")
		})

		It("truncates pod list in node warning event when matching pods exceed ReadyConditionNodeListLimit", func() {
			numPods := wrapper.ReadyConditionNodeListLimit + 5
			var pods []client.Object
			var expectedPodNames []string
			for i := 1; i <= numPods; i++ {
				name := fmt.Sprintf("golden-%02d", i)
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "default",
						Labels: map[string]string{
							"workload": "golden",
						},
					},
					Spec: corev1.PodSpec{
						NodeName: "node-a",
						Containers: []corev1.Container{
							{Name: "golden", Image: "busybox"},
						},
					},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				}
				pods = append(pods, pod)
				if i <= wrapper.ReadyConditionNodeListLimit {
					expectedPodNames = append(expectedPodNames, fmt.Sprintf("default/%s", name))
				}
			}

			testClient := fakeDrainClient(pods...)
			recorder := events.NewFakeRecorder(10)
			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, recorder, opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-a",
					Annotations: map[string]string{
						fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, "drain-golden"): "true",
					},
				},
				Spec: corev1.NodeSpec{Unschedulable: true},
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-golden"},
				Spec: v1alpha1.NodeWrightSpec{
					PodNonInterruptLabels: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"workload": "golden",
						},
					},
					DrainConfig: &v1alpha1.DrainConfig{
						DisableEviction: ptr(true),
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(ready).To(BeFalse())

			expectedSubstring := fmt.Sprintf("Warning Drain drain blocked by non-interrupt pods [%s] for package [pkg:1.0.0] from [nodewright:drain-golden]",
				strings.Join(expectedPodNames, ", "))
			Eventually(recorder.Events).Should(Receive(ContainSubstring(expectedSubstring)))
		})

		It("suppresses drain warning events and preserves condition while DependencyUninstalled is active, then emits exactly once when cleared", func() {
			goldenPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "golden",
					Namespace: "default",
					Labels: map[string]string{
						"workload": "golden",
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			testClient := fakeDrainClient(goldenPod)
			recorder := events.NewFakeRecorder(10)
			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, recorder, opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "node-a",
					Labels: map[string]string{"drain-test": "true"},
				},
			}
			pkg := v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
				Interrupt:  &v1alpha1.Interrupt{Type: "reboot"},
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-dep"},
				Spec: v1alpha1.NodeWrightSpec{
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"drain-test": "true"}},
					PodNonInterruptLabels: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"workload": "golden",
						},
					},
					DrainConfig: &v1alpha1.DrainConfig{
						DisableEviction: ptr(true),
					},
					Packages: v1alpha1.Packages{
						pkg.Name: pkg,
					},
				},
			}

			clusterState, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*skyhook}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			sn := clusterState.skyhooks[0]

			// Pre-seed unrelated Blocked condition
			wrapper.AddSkyhookCondition(sn.GetSkyhook(), metav1.Condition{
				Type:               wrapper.SkyhookConditionBlocked,
				Status:             metav1.ConditionTrue,
				Reason:             "DependencyUninstalled",
				Message:            "package pkg is blocked: dependency dep has been uninstalled",
				ObservedGeneration: sn.GetSkyhook().Generation,
				LastTransitionTime: metav1.Now(),
			})

			// (a) Pass 1: non-interrupt pods present, but DependencyUninstalled owns the Blocked slot
			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
			cond := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Reason).To(Equal("DependencyUninstalled"))
			Expect(cond.Message).To(Equal("package pkg is blocked: dependency dep has been uninstalled"))
			Expect(recorder.Events).To(BeEmpty())

			// (a) Pass 2: second pass with DependencyUninstalled still active
			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
			cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Reason).To(Equal("DependencyUninstalled"))
			Expect(recorder.Events).To(BeEmpty())

			// (b) DependencyUninstalled is cleared, non-interrupt pods still present
			wrapper.RemoveSkyhookConditionTypes(sn.GetSkyhook(), wrapper.SkyhookConditionBlocked)

			// Pass 3: immediately takes ownership of the Blocked slot and emits exactly one event
			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
			cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
			Expect(cond.Message).To(Equal("1 node blocked by non-interrupt pods (node-a). Waiting."))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Drain drain blocked by non-interrupt pods on 1 node (node-a)")))

			// Pass 4: subsequent pass with non-interrupt pods still present emits no duplicate event
			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
			cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
			Expect(recorder.Events).To(BeEmpty())
		})

		It("should mark the node erroring when drain timeout expires", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload",
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "workload-rs",
							Controller: ptr(true),
						},
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			deleteCalled := false
			baseClient := fakeDrainClient(pod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalled = true
					return c.Delete(ctx, obj, opts...)
				},
				SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
					Fail("drain timeout should not evict pods")
					return nil
				},
			})

			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-a",
					Annotations: map[string]string{
						"nodewright.nvidia.com/drainStart_drain-timeout": time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano),
					},
				},
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-timeout"},
				Spec: v1alpha1.NodeWrightSpec{
					DrainConfig: &v1alpha1.DrainConfig{
						Timeout: &metav1.Duration{Duration: time.Second},
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			result, err := r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(deleteCalled).To(BeFalse())
			Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusErroring))
		})

		It("should emit drain timeout events when the node is already erroring", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "workload",
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "workload-rs",
							Controller: ptr(true),
						},
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{
						{Name: "workload", Image: "busybox"},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			baseClient := fakeDrainClient(pod)
			testClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
					Fail("drain timeout should not evict pods")
					return nil
				},
			})

			recorder := events.NewFakeRecorder(10)
			r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, recorder, opts)
			Expect(err).ToNot(HaveOccurred())

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-a",
					Annotations: map[string]string{
						"nodewright.nvidia.com/drainStart_drain-timeout": time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano),
						"nodewright.nvidia.com/status_drain-timeout":     string(v1alpha1.StatusErroring),
					},
				},
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "drain-timeout"},
				Spec: v1alpha1.NodeWrightSpec{
					DrainConfig: &v1alpha1.DrainConfig{
						Timeout: &metav1.Duration{Duration: time.Second},
					},
					Packages: v1alpha1.Packages{},
				},
			}
			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).ToNot(HaveOccurred())

			result, err := r.DrainNode(ctx, skyhookNode, &v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Ready).To(BeFalse())
			Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusErroring))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Drain drain timed out after [1s] for node [node-a] package [pkg:1.0.0] from [nodewright:drain-timeout]")))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Drain drain timed out after [1s] for node [node-a] package [pkg:1.0.0]")))
		})

		Context("eviction throttle", func() {
			const pdbDetail = "The disruption budget workload-pdb needs 1 healthy pods and has 1 currently"
			pdbBlocked := []drain.BlockedPod{{
				Namespace: "default",
				Name:      "workload",
				Reason:    drain.BlockReasonPodDisruptionBudget,
				Detail:    pdbDetail,
			}}
			t0 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			_package := &v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}}

			workloadPod := func(name string) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "workload-rs", Controller: ptr(true)},
						},
					},
					Spec: corev1.PodSpec{
						NodeName:   "node-a",
						Containers: []corev1.Container{{Name: "workload", Image: "busybox"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				}
			}

			// pdbRefusingReconciler serves the "workload" pod, or the given pods instead, and
			// answers every eviction with the 429 the apiserver returns for a
			// PodDisruptionBudget at zero allowed disruptions, counting the calls.
			pdbRefusingReconciler := func(evictions *int, recorder *events.FakeRecorder, pods ...client.Object) (*SkyhookReconciler, *testingclock.FakePassiveClock) {
				if len(pods) == 0 {
					pods = []client.Object{workloadPod("workload")}
				}
				testClient := interceptor.NewClient(fakeDrainClient(pods...), interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						*evictions++
						refusal := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
						refusal.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: policyv1.DisruptionBudgetCause, Message: pdbDetail}}
						return refusal
					},
				})

				r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, recorder, opts)
				Expect(err).ToNot(HaveOccurred())
				fakeClock := testingclock.NewFakePassiveClock(t0)
				r.clock = fakeClock
				return r, fakeClock
			}

			// Already cordoned in the API, so EnsureNodeIsReadyForInterrupt goes straight to DrainNode.
			drainingNode := func(drainConfig *v1alpha1.DrainConfig) wrapper.SkyhookNode {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-a",
						Annotations: map[string]string{
							fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, "throttle"): "true",
						},
					},
					Spec: corev1.NodeSpec{Unschedulable: true},
				}
				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: "throttle"},
					Spec:       v1alpha1.NodeWrightSpec{DrainConfig: drainConfig, Packages: v1alpha1.Packages{}},
				}
				skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
				Expect(err).ToNot(HaveOccurred())
				return skyhookNode
			}

			// Passes go through EnsureNodeIsReadyForInterrupt, which persists the blockers
			// DrainNode returns, rather than DrainNode alone: DrainNode only skips an attempt
			// while there are recorded blockers to report.
			ensureAt := func(r *SkyhookReconciler, fakeClock *testingclock.FakePassiveClock, skyhookNode wrapper.SkyhookNode, offset time.Duration) bool {
				fakeClock.SetTime(t0.Add(offset))
				ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, _package)
				Expect(err).ToNot(HaveOccurred())
				return ready
			}

			It("should attempt a refused eviction at most once per 30s", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(1))

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(1), "a pass 2s after the refusal must not evict again")

				Expect(ensureAt(r, fakeClock, skyhookNode, 30*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(2), "a pass 30s after the refusal must evict again")
			})

			It("should keep the refused attempt's blockers recorded on the passes it skips", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				refused, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(refused).To(Equal(pdbBlocked))

				for _, offset := range []time.Duration{2 * time.Second, 4 * time.Second, 28 * time.Second} {
					Expect(ensureAt(r, fakeClock, skyhookNode, offset)).To(BeFalse())
					Expect(evictions).To(Equal(1), "the pass at +%s should have been skipped", offset)
					recorded, err := skyhookNode.DrainBlocked()
					Expect(err).ToNot(HaveOccurred())
					Expect(recorded).To(Equal(refused), "the pass at +%s should keep the refused attempt's blockers", offset)
				}
			})

			It("should attempt the eviction when another NodeWright's refusal started the throttle", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)
				r.recordEvictionRefusal("node-a", t0)

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(1), "a NodeWright with no blockers recorded must not skip the attempt")
				recorded, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(recorded).To(Equal(pdbBlocked))
			})

			It("should attempt the eviction when the refused attempt's blockers have been cleared", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(1))
				// As EnsureNodeIsReadyForInterrupt's non-interrupt-pods branch does.
				Expect(skyhookNode.SetDrainBlocked(nil)).To(Succeed())

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(2), "a pass with no blockers recorded must not skip the attempt")
				recorded, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(recorded).To(Equal(pdbBlocked))
			})

			It("should notice a drained node inside the throttle window and forget its refusal", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(r.evictionRefusals).To(HaveKey("node-a"))

				Expect(r.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"}})).To(Succeed())

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeTrue(), "IsDrained must run ahead of the throttle")
				Expect(r.evictionRefusals).ToNot(HaveKey("node-a"))
			})

			It("should stop reporting a recorded blocker whose pod has left the node", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10), workloadPod("workload"), workloadPod("workload-2"))
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(2))

				Expect(r.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"}})).To(Succeed())

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(2), "a refused pod still on the node should keep the pass skipped")
				recorded, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(recorded).To(Equal([]drain.BlockedPod{{
					Namespace: "default",
					Name:      "workload-2",
					Reason:    drain.BlockReasonPodDisruptionBudget,
					Detail:    pdbDetail,
				}}))
			})

			It("should attempt the eviction once no recorded blocker is still blocking", func() {
				evictions := 0
				recorder := events.NewFakeRecorder(10)
				workload := workloadPod("workload")
				// Holds the deleted pod in the fake client, terminating, as the kubelet would.
				workload.Finalizers = []string{"example.com/hold"}
				r, fakeClock := pdbRefusingReconciler(&evictions, recorder, workload)
				skyhookNode := drainingNode(nil)

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(1))
				Eventually(recorder.Events).Should(Receive(ContainSubstring("draining node [node-a]")))

				Expect(r.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"}})).To(Succeed())

				Expect(ensureAt(r, fakeClock, skyhookNode, 2*time.Second)).To(BeFalse(), "a terminating pod still holds the drain")
				Eventually(recorder.Events).Should(Receive(ContainSubstring("draining node [node-a]")), "the pass should attempt rather than skip")
				Expect(evictions).To(Equal(1), "a terminating pod is waited on, not evicted again")
				recorded, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(recorded).To(BeEmpty())
			})

			It("should time the window from the refusal, not from the start of the pass", func() {
				evictions := 0
				r, fakeClock := pdbRefusingReconciler(&evictions, events.NewFakeRecorder(10))
				skyhookNode := drainingNode(nil)
				// The refusal arrives 5s into the pass.
				refusing := r.Client.(client.WithWatch)
				r.Client = interceptor.NewClient(refusing, interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						fakeClock.SetTime(fakeClock.Now().Add(5 * time.Second))
						return refusing.SubResource(subResourceName).Create(ctx, obj, subResource, opts...)
					},
				})

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(1))

				Expect(ensureAt(r, fakeClock, skyhookNode, 30*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(1), "30s after the pass started is only 25s after the refusal")

				Expect(ensureAt(r, fakeClock, skyhookNode, 35*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(2), "a pass 30s after the refusal must evict again")
			})

			It("should time out on schedule while the refused eviction is throttled", func() {
				evictions := 0
				recorder := events.NewFakeRecorder(10)
				// Verbose includes the event action, so DrainTimeout itself can be asserted.
				recorder.Verbose = true
				r, fakeClock := pdbRefusingReconciler(&evictions, recorder)
				skyhookNode := drainingNode(&v1alpha1.DrainConfig{Timeout: &metav1.Duration{Duration: 10 * time.Second}})

				Expect(ensureAt(r, fakeClock, skyhookNode, 0)).To(BeFalse())
				Expect(evictions).To(Equal(1))
				Eventually(recorder.Events).Should(Receive(ContainSubstring("Normal Drain DrainNode draining node [node-a]")))

				Expect(ensureAt(r, fakeClock, skyhookNode, 5*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(1), "the pass at +5s should not evict")
				Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusInProgress))
				Expect(recorder.Events).To(BeEmpty())

				Expect(ensureAt(r, fakeClock, skyhookNode, 10*time.Second)).To(BeFalse())
				Expect(evictions).To(Equal(1), "the pass that times out should not evict")
				Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusErroring))
				Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Drain DrainTimeout drain timed out after [10s] for node [node-a]")))
			})

			It("should forget a node once no NodeWright in the pass's state selects it", func() {
				r := &SkyhookReconciler{}
				r.recordEvictionRefusal("node-a", t0)
				r.recordEvictionRefusal("node-b", t0)

				selector := map[string]string{"drain-throttle": "true"}
				skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
					ObjectMeta: metav1.ObjectMeta{Name: "throttle"},
					Spec:       v1alpha1.NodeWrightSpec{NodeSelector: metav1.LabelSelector{MatchLabels: selector}},
				}}}
				nodeA := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: selector}}
				nodeB := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: selector}}

				state, err := BuildState(skyhooks, &corev1.NodeList{Items: []corev1.Node{nodeA, nodeB}}, &v1alpha1.DeploymentPolicyList{})
				Expect(err).ToNot(HaveOccurred())
				r.pruneEvictionRefusals(state)
				Expect(r.evictionRefusals).To(HaveKey("node-a"))
				Expect(r.evictionRefusals).To(HaveKey("node-b"))

				nodeB.Labels = nil
				state, err = BuildState(skyhooks, &corev1.NodeList{Items: []corev1.Node{nodeA, nodeB}}, &v1alpha1.DeploymentPolicyList{})
				Expect(err).ToNot(HaveOccurred())
				r.pruneEvictionRefusals(state)
				Expect(r.evictionRefusals).To(HaveKey("node-a"))
				Expect(r.evictionRefusals).ToNot(HaveKey("node-b"))
			})
		})

		Context("drain blockers an earlier pass recorded", func() {
			const skyhookName = "drain-recorded"
			drainBlockedKey := fmt.Sprintf("%s/drainBlocked_%s", v1alpha1.METADATA_PREFIX, skyhookName)
			drainStartKey := fmt.Sprintf("%s/drainStart_%s", v1alpha1.METADATA_PREFIX, skyhookName)

			// ensureReady runs EnsureNodeIsReadyForInterrupt on node-a, already cordoned by this
			// NodeWright so it drains rather than stopping at the cordon barrier, and carrying a
			// blocker an earlier pass recorded. It returns the node and that recorded value. With
			// throttled, a PodDisruptionBudget refused an eviction on node-a just before the pass.
			ensureReady := func(funcs interceptor.Funcs, annotations map[string]string, drainConfig *v1alpha1.DrainConfig, throttled bool, pods ...client.Object) (wrapper.SkyhookNode, string, bool, error) {
				GinkgoHelper()
				recorded, err := json.Marshal([]drain.BlockedPod{{Namespace: "default", Name: "web-0", Reason: drain.BlockReasonPodDisruptionBudget}})
				Expect(err).ToNot(HaveOccurred())
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-a",
						Annotations: map[string]string{
							fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName): "true",
							drainBlockedKey: string(recorded),
						},
					},
					Spec: corev1.NodeSpec{Unschedulable: true},
				}
				for k, v := range annotations {
					node.Annotations[k] = v
				}

				testClient := interceptor.NewClient(fakeDrainClient(pods...), funcs)
				r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
				Expect(err).ToNot(HaveOccurred())
				if throttled {
					r.recordEvictionRefusal("node-a", time.Now())
				}
				skyhookNode, err := wrapper.NewSkyhookNode(node, &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
					Spec:       v1alpha1.NodeWrightSpec{DrainConfig: drainConfig, Packages: v1alpha1.Packages{}},
				})
				Expect(err).ToNot(HaveOccurred())

				ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
				})
				return skyhookNode, string(recorded), ready, err
			}

			// Evictable, so the node is not drained and DrainNode goes on to read the drain start.
			workload := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "web-0",
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "ReplicaSet", Name: "web", Controller: ptr(true)},
					},
				},
				Spec: corev1.PodSpec{
					NodeName:   "node-a",
					Containers: []corev1.Container{{Name: "web", Image: "busybox"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}

			// A DrainNode call that fails before evaluating any pod has learned nothing about the
			// blockers, so clearing them would hide a drain that is still stuck.
			DescribeTable("keeps them when the drain fails before evaluating any pod",
				func(funcs interceptor.Funcs, annotations map[string]string, wantErr string) {
					skyhookNode, recorded, ready, err := ensureReady(funcs, annotations, nil, false, workload.DeepCopy())

					Expect(err).To(MatchError(ContainSubstring(wantErr)))
					Expect(ready).To(BeFalse())
					Expect(skyhookNode.GetNode().Annotations).To(HaveKeyWithValue(drainBlockedKey, recorded))
				},
				Entry("an unparseable drain start", interceptor.Funcs{}, map[string]string{drainStartKey: "not-a-time"},
					"error reading drain start for node [node-a]"),
				Entry("a failed pod list", interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						return apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
					},
				}, nil, "etcdserver: request timed out"),
			)

			It("clears them once the node drains with nothing blocked", func() {
				skyhookNode, _, ready, err := ensureReady(interceptor.Funcs{}, nil, nil, false)

				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeTrue())
				Expect(skyhookNode.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
				Expect(skyhookNode.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
			})

			It("clears an unreadable record once the drain has timed out", func() {
				skyhookNode, _, ready, err := ensureReady(interceptor.Funcs{}, map[string]string{
					drainBlockedKey: "not-json",
					drainStartKey:   time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano),
				}, &v1alpha1.DrainConfig{Timeout: &metav1.Duration{Duration: time.Second}}, false, workload.DeepCopy())

				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeFalse())
				Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusErroring))
				Expect(skyhookNode.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
				Expect(skyhookNode.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
			})

			It("clears them when every pod was evaluated, none blocked, and an eviction failed", func() {
				api := workload.DeepCopy()
				api.Name = "api-1"
				// web-0, recorded as PDB-blocked last pass, evicts now; api-1's eviction fails.
				skyhookNode, _, ready, err := ensureReady(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						if obj.GetName() == "api-1" {
							return apierrors.NewInternalError(errors.New("etcdserver: leader changed"))
						}
						return nil
					},
				}, nil, nil, false, workload.DeepCopy(), api)

				Expect(err).To(MatchError(ContainSubstring("error evicting pod [default:api-1]")))
				Expect(ready).To(BeFalse())
				Expect(skyhookNode.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
				Expect(skyhookNode.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
			})

			It("replaces an unreadable record while eviction is throttled", func() {
				const detail = "The disruption budget web-pdb needs 1 healthy pods and has 1 currently"
				evictions := 0
				skyhookNode, _, ready, err := ensureReady(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						evictions++
						refusal := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
						refusal.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: policyv1.DisruptionBudgetCause, Message: detail}}
						return refusal
					},
				}, map[string]string{drainBlockedKey: "not-json"}, nil, true, workload.DeepCopy())

				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeFalse())
				Expect(evictions).To(Equal(1), "an unreadable record must not skip the attempt")
				recorded, err := skyhookNode.DrainBlocked()
				Expect(err).ToNot(HaveOccurred())
				Expect(recorded).To(Equal([]drain.BlockedPod{{
					Namespace: "default", Name: "web-0", Reason: drain.BlockReasonPodDisruptionBudget, Detail: detail,
				}}))
				Expect(skyhookNode.Changed()).To(BeTrue(), "the replacement must reach the end-of-pass save")
			})
		})

		// The cordon is only an in-memory mutation until SaveNodesAndSkyhook patches it
		// at the end of the pass. Evicting before that patch lands lets the replacement
		// pod schedule straight back onto a node that is not yet unschedulable.
		Context("cordon barrier", func() {
			evictablePod := func(nodeName string) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("workload-%s", nodeName),
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", Controller: ptr(true)},
						},
					},
					Spec: corev1.PodSpec{
						NodeName:   nodeName,
						Containers: []corev1.Container{{Name: "workload", Image: "busybox"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				}
			}

			reconcilerRecordingEvictions := func(evicted *bool, objects ...client.Object) *SkyhookReconciler {
				testClient := interceptor.NewClient(fakeDrainClient(objects...), interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						*evicted = true
						return nil
					},
				})
				r, err := NewSkyhookReconciler(testClient.Scheme(), testClient, testClient, events.NewFakeRecorder(10), opts)
				Expect(err).ToNot(HaveOccurred())
				return r
			}

			It("should not evict until the cordon is durable in the API", func() {
				evicted := false
				r := reconcilerRecordingEvictions(&evicted, evictablePod("node-a"))

				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: "cordon-gate"},
					Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
				}
				skyhookNode, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, skyhook)
				Expect(err).ToNot(HaveOccurred())

				ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeFalse())
				Expect(evicted).To(BeFalse())

				// Cordoned in memory and left dirty so the end-of-pass save persists it.
				Expect(skyhookNode.GetNode().Spec.Unschedulable).To(BeTrue())
				Expect(skyhookNode.Changed()).To(BeTrue())

				drainStartedAt, err := skyhookNode.DrainStartedAt()
				Expect(err).ToNot(HaveOccurred())
				Expect(drainStartedAt).To(BeNil())
			})

			It("should evict once the cordon is already durable in the API", func() {
				evicted := false
				r := reconcilerRecordingEvictions(&evicted, evictablePod("node-a"))

				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: "cordon-gate"},
					Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
				}
				// A node as it comes back from the API on the pass after the cordon was saved.
				cordoned := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-a",
						Annotations: map[string]string{
							fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, "cordon-gate"): "true",
						},
					},
					Spec: corev1.NodeSpec{Unschedulable: true},
				}
				skyhookNode, err := wrapper.NewSkyhookNode(cordoned, skyhook)
				Expect(err).ToNot(HaveOccurred())

				ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeFalse()) // still waiting on the evicted pod
				Expect(evicted).To(BeTrue())
			})

			// Another controller's cordon is already durable, so the drain can start in the same
			// pass, and the cordon must not be recorded as this Skyhook's or completion releases it.
			It("should drain under an external cordon without taking ownership of it", func() {
				evicted := false
				r := reconcilerRecordingEvictions(&evicted, evictablePod("node-a"))

				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: "cordon-gate"},
					Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
				}
				externallyCordoned := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
					Spec:       corev1.NodeSpec{Unschedulable: true},
				}
				skyhookNode, err := wrapper.NewSkyhookNode(externallyCordoned, skyhook)
				Expect(err).ToNot(HaveOccurred())

				ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(ready).To(BeFalse()) // still waiting on the evicted pod
				Expect(evicted).To(BeTrue())
				Expect(externallyCordoned.Annotations).ToNot(HaveKey(fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, "cordon-gate")))
			})

			// The barrier must not cost one reconcile per node: a single pass has to
			// cordon every node it knows about, so the next pass can drain them all.
			It("should cordon every node it is given in a single pass", func() {
				evicted := false
				nodeNames := []string{"node-a", "node-b", "node-c"}
				pods := make([]client.Object, 0, len(nodeNames))
				for _, name := range nodeNames {
					pods = append(pods, evictablePod(name))
				}
				r := reconcilerRecordingEvictions(&evicted, pods...)

				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: "cordon-gate"},
					Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
				}

				for _, name := range nodeNames {
					skyhookNode, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, skyhook)
					Expect(err).ToNot(HaveOccurred())

					ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, skyhookNode, &v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
					})
					Expect(err).ToNot(HaveOccurred())
					Expect(ready).To(BeFalse())
					Expect(skyhookNode.GetNode().Spec.Unschedulable).To(BeTrue(), "node %s should be cordoned in this pass", name)
				}

				Expect(evicted).To(BeFalse())
			})
		})
	})

	It("should set monotonic SKYHOOK_NODE_ORDER across nodes and batches", func() {
		now := time.Now()
		testSkyhook := wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
			Status: v1alpha1.NodeWrightStatus{
				NodePriority: map[string]metav1.Time{
					"node-a": metav1.NewTime(now),
					"node-b": metav1.NewTime(now.Add(1 * time.Second)),
				},
			},
		})
		testPackage := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0"},
			Image:      "test:latest",
		}

		// Batch 1: node-a=0, node-b=1
		podA := createPodFromPackage(operator.opts, testPackage, testSkyhook, "node-a", v1alpha1.StageApply)
		podB := createPodFromPackage(operator.opts, testPackage, testSkyhook, "node-b", v1alpha1.StageApply)

		getNodeOrder := func(pod *corev1.Pod) string {
			for _, c := range pod.Spec.InitContainers {
				for _, env := range c.Env {
					if env.Name == "SKYHOOK_NODE_ORDER" {
						return env.Value
					}
				}
			}
			return ""
		}

		Expect(getNodeOrder(podA)).To(Equal("0"))
		Expect(getNodeOrder(podB)).To(Equal("1"))

		// Simulate batch completion: remove both nodes, offset becomes 2
		testSkyhook.RemoveNodePriority("node-a")
		testSkyhook.RemoveNodePriority("node-b")
		Expect(testSkyhook.Status.NodeOrderOffset).To(Equal(2))

		// Batch 2: add node-c, should get order 2
		testSkyhook.Status.NodePriority = map[string]metav1.Time{
			"node-c": metav1.NewTime(now.Add(2 * time.Second)),
		}
		podC := createPodFromPackage(operator.opts, testPackage, testSkyhook, "node-c", v1alpha1.StageApply)
		Expect(getNodeOrder(podC)).To(Equal("2"))
	})

	// The suite manager's heavy pass drives these rollouts. envtest has no Job controller, so the
	// specs finish each Job by hand and record it through JobReconcile.
	Context("SKYHOOK_NODE_ORDER across a node's Jobs", func() {
		const orderTimeout = 30 * time.Second
		selectorLabel := "node-order-rollout"
		nameLabel := fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX)
		stageLabel := fmt.Sprintf("%s/stage", v1alpha1.METADATA_PREFIX)
		nodeMetaLabel := fmt.Sprintf("%s/skyhook-node-meta", v1alpha1.METADATA_PREFIX)
		pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "ghcr.io/org/pkg"}

		createNode := func(name, rollout string) *corev1.Node {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{selectorLabel: rollout}}}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed()) })
			return node
		}

		// startRollout picks every node in one batch. A DeploymentPolicy, even at 100%, makes the
		// pick order deterministic: oldest node first, then by name.
		startRollout := func(name string) {
			policy := &v1alpha1.DeploymentPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: v1alpha1.DeploymentPolicySpec{Default: v1alpha1.PolicyDefault{
					Budget: v1alpha1.DeploymentBudget{Percent: ptr(100)},
					Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
						InitialBatch: ptr(3), BatchThreshold: ptr(100), SafetyLimit: ptr(50),
					}},
				}},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, policy))).To(Succeed()) })

			// Runs after the NodeWright is gone, or the pass would recreate what this deletes.
			// envtest has no garbage collector to finish a foreground delete.
			DeferCleanup(func() {
				var jobs batchv1.JobList
				Expect(k8sClient.List(ctx, &jobs, client.InNamespace(opts.Namespace), client.MatchingLabels{nameLabel: name})).To(Succeed())
				for i := range jobs.Items {
					job := &jobs.Items[i]
					patch := client.MergeFrom(job.DeepCopy())
					job.Finalizers = nil
					Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, job, patch))).To(Succeed())
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))).To(Succeed())
				}
				Expect(k8sClient.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(opts.Namespace),
					client.MatchingLabels{nodeMetaLabel: name})).To(Succeed())
			})

			nw := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: v1alpha1.NodeWrightSpec{
					NodeSelector:     metav1.LabelSelector{MatchLabels: map[string]string{selectorLabel: name}},
					Packages:         v1alpha1.Packages{pkg.Name: pkg},
					DeploymentPolicy: name,
					// envtest taints every Node not-ready and nothing clears it.
					AdditionalTolerations: []corev1.Toleration{{
						Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
					}},
				},
			}
			Expect(k8sClient.Create(ctx, nw)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nw))).To(Succeed())
				Eventually(func() error {
					return k8sClient.Get(ctx, client.ObjectKeyFromObject(nw), &v1alpha1.NodeWright{})
				}).WithTimeout(orderTimeout).Should(Satisfy(apierrors.IsNotFound))
			})
		}

		// runningJob waits until the pass has recorded the stage in_progress: a completion that
		// lands before that is not recorded, and the stage runs again.
		runningJob := func(rollout, nodeName string, stage v1alpha1.Stage) *batchv1.Job {
			GinkgoHelper()
			var jobs batchv1.JobList
			Eventually(func(g Gomega) {
				var node corev1.Node
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, &node)).To(Succeed())
				state, err := parseNodeState(&node, nodeStateAnnotationKey(rollout))
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(state[pkg.GetUniqueName()].Stage).To(Equal(stage))
				g.Expect(state[pkg.GetUniqueName()].State).To(Equal(v1alpha1.StateInProgress))
				g.Expect(k8sClient.List(ctx, &jobs, client.InNamespace(opts.Namespace), client.MatchingLabels{
					nameLabel: rollout, stageLabel: string(stage), jobNodeLabel: nodeLabelValue(nodeName),
				})).To(Succeed())
				g.Expect(jobs.Items).To(HaveLen(1))
			}).WithTimeout(orderTimeout).Should(Succeed())
			return &jobs.Items[0]
		}

		nodeOrder := func(rollout, nodeName string, stage v1alpha1.Stage) string {
			GinkgoHelper()
			for _, container := range runningJob(rollout, nodeName, stage).Spec.Template.Spec.InitContainers {
				for _, env := range container.Env {
					if env.Name == envSkyhookNodeOrder {
						return env.Value
					}
				}
			}
			return ""
		}

		finishStage := func(rollout, nodeName string, stage v1alpha1.Stage) {
			GinkgoHelper()
			job := runningJob(rollout, nodeName, stage)
			now := metav1.Now()
			patch := client.MergeFrom(job.DeepCopy())
			job.Status.StartTime = &now
			job.Status.CompletionTime = &now
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonCompletionsReached, LastTransitionTime: now},
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonCompletionsReached, LastTransitionTime: now},
			}
			Expect(k8sClient.Status().Patch(ctx, job, patch)).To(Succeed())
			_, err := NewJobReconciler(k8sClient, k8sClient, events.NewFakeRecorder(50), opts.JobOperatorOptions).JobReconcile(ctx, job)
			Expect(err).ToNot(HaveOccurred())
		}

		finishNode := func(rollout, nodeName string) {
			GinkgoHelper()
			finishStage(rollout, nodeName, v1alpha1.StageApply)
			finishStage(rollout, nodeName, v1alpha1.StageConfig)
			Eventually(func(g Gomega) {
				var nw v1alpha1.NodeWright
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rollout}, &nw)).To(Succeed())
				g.Expect(nw.Status.NodeStatus).To(HaveKeyWithValue(nodeName, v1alpha1.StatusComplete))
				g.Expect(nw.Status.NodePriority).ToNot(HaveKey(nodeName))
			}).WithTimeout(orderTimeout).Should(Succeed())
		}

		It("keeps a working node's number when other nodes in its batch finish first", func() {
			const rollout = "node-order-finish"
			nodes := []string{"node-order-finish-a", "node-order-finish-b", "node-order-finish-c"}
			for _, name := range nodes {
				createNode(name, rollout)
			}
			startRollout(rollout)

			for i, name := range nodes {
				Expect(nodeOrder(rollout, name, v1alpha1.StageApply)).To(Equal(fmt.Sprint(i)), name)
			}

			finishNode(rollout, nodes[1])
			finishNode(rollout, nodes[2])

			Expect(nodeOrder(rollout, nodes[0], v1alpha1.StageApply)).To(Equal("0"), "the running Job is not replaced")
			finishStage(rollout, nodes[0], v1alpha1.StageApply)
			Expect(nodeOrder(rollout, nodes[0], v1alpha1.StageConfig)).To(Equal("0"), "the node's next Job")
		})

		It("numbers a batch by name from its first Job, with no node finishing", func() {
			const rollout = "node-order-name"
			const older, younger = "node-order-name-z", "node-order-name-a"
			created := createNode(older, rollout).CreationTimestamp
			time.Sleep(time.Until(created.Add(1100 * time.Millisecond)))
			createNode(younger, rollout)
			startRollout(rollout)

			orders := func(stage v1alpha1.Stage) map[string]string {
				GinkgoHelper()
				return map[string]string{younger: nodeOrder(rollout, younger, stage), older: nodeOrder(rollout, older, stage)}
			}
			applyOrders := orders(v1alpha1.StageApply)
			finishStage(rollout, older, v1alpha1.StageApply)
			finishStage(rollout, younger, v1alpha1.StageApply)
			configOrders := orders(v1alpha1.StageConfig)

			Expect(configOrders).To(Equal(applyOrders), "each node keeps its number from one Job to the next")
			Expect(applyOrders).To(Equal(map[string]string{younger: "0", older: "1"}))
		})
	})

	It("should pick highest priority interrupt", func() {
		packages := []*v1alpha1.Package{
			{
				PackageRef: v1alpha1.PackageRef{
					Name:    "foo",
					Version: "1.2.1",
				},
				Interrupt: &v1alpha1.Interrupt{
					Type: v1alpha1.NOOP,
				},
			},
		}

		interrupts := make(map[string][]*v1alpha1.Interrupt)
		configUpdates := make(map[string][]string)
		interrupt, _package := fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.NOOP))
		Expect(_package).To(BeEquivalentTo("foo"))

		packages = append(packages, &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name: "bar", Version: "1.2.3"},
			Interrupt: &v1alpha1.Interrupt{
				Type:     v1alpha1.SERVICE,
				Services: []string{"foo", "bar"},
			},
		})

		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("bar"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.SERVICE))
		Expect(interrupt.Services).To(BeEquivalentTo([]string{"bar", "foo"}))

		packages = append(packages, &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name: "baz", Version: "1.2.3"},
			Interrupt: &v1alpha1.Interrupt{
				Type: v1alpha1.RESTART_ALL_SERVICES,
			},
		})

		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("baz"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.RESTART_ALL_SERVICES))
		Expect(interrupt.Services).To(BeEmpty())

		packages = append(packages, &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name: "omg", Version: "1.2.3"},
			Interrupt: &v1alpha1.Interrupt{
				Type: v1alpha1.REBOOT,
			},
		})

		interrupt, _package = fudgeInterruptWithPriority(packages, configUpdates, interrupts, nil)
		Expect(interrupt).ToNot(BeNil())
		Expect(_package).To(BeEquivalentTo("omg"))
		Expect(interrupt.Type).To(BeEquivalentTo(v1alpha1.REBOOT))
		Expect(interrupt.Services).To(BeEmpty())
	})

	It("Check validations of skyhook options", func() {
		// good options
		opts := SkyhookOperatorOptions{
			Namespace:            "skyhook",
			MaxInterval:          time.Second * 61,
			ImagePullSecret:      "foo",
			CopyDirRoot:          "/tmp",
			ReapplyOnReboot:      true,
			RuntimeRequiredTaint: "skyhook.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "foo:bar",
			JobOperatorOptions: JobOperatorOptions{
				JobTTLSucceeded: time.Hour,
				JobTTLFailed:    24 * time.Hour,
			},
		}
		Expect(opts.Validate()).To(BeNil())

		// bad MaxInterval
		opts.MaxInterval = time.Second * 0
		Expect(opts.Validate()).ToNot(BeNil())

		// bad CopyDirRoot
		opts.MaxInterval = time.Second * 61
		opts.CopyDirRoot = "foo/bar"
		Expect(opts.Validate()).ToNot(BeNil())

		// bad RuntimeRequiredTaint
		opts.CopyDirRoot = "/tmp"
		opts.RuntimeRequiredTaint = "foo"
		Expect(opts.Validate()).ToNot(BeNil())

		// bad RuntimeRequiredTaint
		opts.RuntimeRequiredTaint = "foo=bar"
		Expect(opts.Validate()).ToNot(BeNil())

		// RuntimeRequiredTaint keys that cannot name the autoTaint_<key> marker annotation
		opts.RuntimeRequiredTaint = "example.com/runtime-required=true:NoSchedule"
		Expect(opts.Validate()).To(MatchError(ContainSubstring("autoTaint_")))
		opts.RuntimeRequiredTaint = strings.Repeat("k", 54) + "=true:NoSchedule"
		Expect(opts.Validate()).To(MatchError(ContainSubstring("autoTaint_")))
		opts.RuntimeRequiredTaint = strings.Repeat("k", 53) + "=true:NoSchedule"
		Expect(opts.Validate()).To(BeNil())

		// RuntimeRequiredTaint is a delete
		opts.RuntimeRequiredTaint = "skyhook.nvidia.com=runtime-required:NoExecute-"
		Expect(opts.Validate()).ToNot(BeNil())

		opts.AgentImage = ""
		Expect(opts.Validate()).ToNot(BeNil())

		opts.AgentImage = "foo"
		Expect(opts.Validate()).ToNot(BeNil())

		// reset to a fully valid set, then exercise the Job-related floors in isolation
		opts = SkyhookOperatorOptions{
			Namespace:            "skyhook",
			MaxInterval:          time.Second * 61,
			CopyDirRoot:          "/tmp",
			RuntimeRequiredTaint: "skyhook.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "foo:bar",
			JobOperatorOptions: JobOperatorOptions{
				JobTTLSucceeded: time.Hour,
				JobTTLFailed:    24 * time.Hour,
			},
		}
		Expect(opts.Validate()).To(BeNil())

		// JobTTLSucceeded below the 1 minute floor
		opts.JobTTLSucceeded = 30 * time.Second
		Expect(opts.Validate()).ToNot(BeNil())
		opts.JobTTLSucceeded = time.Hour

		// JobTTLFailed below the 1 minute floor
		opts.JobTTLFailed = 0
		Expect(opts.Validate()).ToNot(BeNil())
		opts.JobTTLFailed = 24 * time.Hour

		// negative JobStageTimeout is rejected; 0 is allowed (removes the time bound)
		opts.JobStageTimeout = -time.Second
		Expect(opts.Validate()).ToNot(BeNil())
		opts.JobStageTimeout = 0
		Expect(opts.Validate()).To(BeNil())

		// negative JobBackoffLimit is rejected; 0 is allowed (a single attempt, no retry)
		opts.JobBackoffLimit = -1
		Expect(opts.Validate()).ToNot(BeNil())
		opts.JobBackoffLimit = 0
		Expect(opts.Validate()).To(BeNil())
	})
	It("Should group skyhooks by node correctly", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "skyhook1",
					},
					Spec: v1alpha1.NodeWrightSpec{
						NodeSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
						RuntimeRequired: true,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "skyhook2",
					},
					Spec: v1alpha1.NodeWrightSpec{
						NodeSelector: metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "foo",
									Operator: metav1.LabelSelectorOpExists,
								},
							},
						},
						RuntimeRequired: true,
					},
				},
			},
		}

		nodes := &corev1.NodeList{
			Items: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"foo": "bar",
						},
						UID: "node1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node2",
						Labels: map[string]string{
							"foo": "baz",
						},
						UID: "node2",
					},
				},
			},
		}

		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())

		node_to_skyhooks, _ := groupSkyhooksByNode(clusterState)
		Expect(node_to_skyhooks).To(HaveLen(2))
		Expect(node_to_skyhooks[nodes.Items[0].UID]).To(HaveLen(2))
		Expect(node_to_skyhooks[nodes.Items[1].UID]).To(HaveLen(1))
	})
	It("Should group skyhooks by node but ignore ones without runtime required", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "skyhook1",
					},
					Spec: v1alpha1.NodeWrightSpec{
						NodeSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
						RuntimeRequired: true,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "skyhook2",
					},
					Spec: v1alpha1.NodeWrightSpec{
						NodeSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
						RuntimeRequired: false,
					},
				},
			},
		}

		nodes := &corev1.NodeList{
			Items: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"foo": "bar",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node2",
						Labels: map[string]string{
							"foo": "baz",
						},
					},
				},
			},
		}

		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())

		node_to_skyhooks, _ := groupSkyhooksByNode(clusterState)
		Expect(node_to_skyhooks).To(HaveLen(1))
		Expect(node_to_skyhooks[nodes.Items[0].UID]).To(HaveLen(1))
	})
	It("Should only select nodes to remove when all runtime required skyhooks have completed on that specific node", func() {
		// Test per-node completion: Node taint should be removed when all skyhooks
		// are complete ON THAT NODE, regardless of other nodes' completion status.

		node1 := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
				UID:  "node1",
			},
		}

		node2 := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
				UID:  "node2",
			},
		}

		// Mock node wrappers with different completion states per node
		node1WrapperA := wrapperMock.NewMockSkyhookNode(GinkgoT())
		node1WrapperA.EXPECT().GetNode().Return(&node1).Maybe()
		node1WrapperA.EXPECT().IsComplete().Return(true).Maybe()

		node1WrapperB := wrapperMock.NewMockSkyhookNode(GinkgoT())
		node1WrapperB.EXPECT().GetNode().Return(&node1).Maybe()
		// First call returns false, then subsequent calls return true
		node1WrapperB.EXPECT().IsComplete().Return(false).Once()
		node1WrapperB.EXPECT().IsComplete().Return(true).Maybe()

		node2WrapperA := wrapperMock.NewMockSkyhookNode(GinkgoT())
		node2WrapperA.EXPECT().GetNode().Return(&node2).Maybe()
		node2WrapperA.EXPECT().IsComplete().Return(true).Maybe()

		// skyhook_a: complete on both nodes
		skyhook_a_mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		skyhook_a_mock.EXPECT().GetNode("node1").Return(v1alpha1.StatusComplete, node1WrapperA).Maybe()
		skyhook_a_mock.EXPECT().GetNode("node2").Return(v1alpha1.StatusComplete, node2WrapperA).Maybe()

		// skyhook_b: incomplete on node1, doesn't target node2
		skyhook_b_mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		skyhook_b_mock.EXPECT().GetNode("node1").Return(v1alpha1.StatusInProgress, node1WrapperB).Maybe()

		node_to_skyhooks := map[types.UID][]SkyhookNodes{
			node1.UID: {
				skyhook_a_mock,
				skyhook_b_mock,
			},
			node2.UID: {
				skyhook_a_mock,
			},
		}

		node_map := map[types.UID]*corev1.Node{
			node1.UID: &node1,
			node2.UID: &node2,
		}

		// First check: node2 should have taint removed (all skyhooks complete on node2)
		// node1 should NOT have taint removed (skyhook_b incomplete on node1)
		to_remove := getRuntimeRequiredTaintCompleteNodes(node_to_skyhooks, node_map)
		Expect(to_remove).To(HaveLen(1))
		Expect(to_remove[0].UID).To(BeEquivalentTo(node2.UID))

		// Second check: now node1WrapperB returns true, so both nodes should be removed
		to_remove = getRuntimeRequiredTaintCompleteNodes(node_to_skyhooks, node_map)
		Expect(to_remove).To(HaveLen(2))
	})

	It("Should remove taint per-node even if other nodes in same skyhook are incomplete", func() {
		// This tests the key behavioral change: Node A's taint is removed when Node A
		// completes all its skyhooks, even if Node B is still incomplete on those skyhooks.

		nodeA := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nodeA",
				UID:  "nodeA",
			},
		}

		nodeB := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nodeB",
				UID:  "nodeB",
			},
		}

		// Both nodes are targeted by the same skyhook
		// Node A is complete, Node B is incomplete
		nodeAWrapper := wrapperMock.NewMockSkyhookNode(GinkgoT())
		nodeAWrapper.EXPECT().GetNode().Return(&nodeA).Maybe()
		nodeAWrapper.EXPECT().IsComplete().Return(true).Maybe()

		nodeBWrapper := wrapperMock.NewMockSkyhookNode(GinkgoT())
		nodeBWrapper.EXPECT().GetNode().Return(&nodeB).Maybe()
		nodeBWrapper.EXPECT().IsComplete().Return(false).Maybe()

		skyhook_mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		skyhook_mock.EXPECT().GetNode("nodeA").Return(v1alpha1.StatusComplete, nodeAWrapper).Maybe()
		skyhook_mock.EXPECT().GetNode("nodeB").Return(v1alpha1.StatusInProgress, nodeBWrapper).Maybe()

		node_to_skyhooks := map[types.UID][]SkyhookNodes{
			nodeA.UID: {skyhook_mock},
			nodeB.UID: {skyhook_mock},
		}

		node_map := map[types.UID]*corev1.Node{
			nodeA.UID: &nodeA,
			nodeB.UID: &nodeB,
		}

		// Node A should have taint removed (complete on nodeA)
		// Node B should NOT have taint removed (incomplete on nodeB)
		to_remove := getRuntimeRequiredTaintCompleteNodes(node_to_skyhooks, node_map)
		Expect(to_remove).To(HaveLen(1))
		Expect(to_remove[0].UID).To(BeEquivalentTo(nodeA.UID))
	})
	It("runtimeRequiredCordonAfterEnabled should return false for no skyhooks", func() {
		Expect(runtimeRequiredCordonAfterEnabled(nil)).To(BeFalse())
		Expect(runtimeRequiredCordonAfterEnabled([]SkyhookNodes{})).To(BeFalse())
	})
	It("runtimeRequiredCordonAfterEnabled should return false when no skyhook has it enabled", func() {
		sh := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, RuntimeRequiredCordonAfter: false},
		})}
		Expect(runtimeRequiredCordonAfterEnabled([]SkyhookNodes{sh})).To(BeFalse())
	})
	It("runtimeRequiredCordonAfterEnabled should return false when RuntimeRequiredCordonAfter is true but RuntimeRequired is false", func() {
		sh := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: false, RuntimeRequiredCordonAfter: true},
		})}
		Expect(runtimeRequiredCordonAfterEnabled([]SkyhookNodes{sh})).To(BeFalse())
	})
	It("runtimeRequiredCordonAfterEnabled should return true when any skyhook has it enabled", func() {
		sh1 := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, RuntimeRequiredCordonAfter: false},
		})}
		sh2 := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, RuntimeRequiredCordonAfter: true},
		})}
		Expect(runtimeRequiredCordonAfterEnabled([]SkyhookNodes{sh1, sh2})).To(BeTrue())
	})
	Context("HandleRuntimeRequired with runtimeRequiredCordonAfter", func() {
		newRuntimeRequiredReconciler := func() *SkyhookReconciler {
			return &SkyhookReconciler{
				Client:   k8sClient,
				uncached: k8sClient,
				dal:      dal.New(k8sClient),
				recorder: operator.recorder,
				opts:     opts,
			}
		}

		It("should cordon the node and remove the taint when runtimeRequiredCordonAfter is true", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rr-cordon-after-node",
					Labels: map[string]string{"nodewright.nvidia.com/rr-cordon-after-test": "true"},
				},
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{opts.GetRuntimeRequiredTaint()}},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

			nodeWright := v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "rr-cordon-after"},
				Spec: v1alpha1.NodeWrightSpec{
					RuntimeRequired:            true,
					RuntimeRequiredCordonAfter: true,
					NodeSelector:               metav1.LabelSelector{MatchLabels: map[string]string{"nodewright.nvidia.com/rr-cordon-after-test": "true"}},
				},
			}
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{nodeWright}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(newRuntimeRequiredReconciler().HandleRuntimeRequired(ctx, cs, &corev1.NodeList{Items: []corev1.Node{*node}}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			for _, t := range updated.Spec.Taints {
				Expect(t.Key).ToNot(Equal(opts.GetRuntimeRequiredTaint().Key), "runtime-required taint should have been removed")
			}
			Expect(updated.Spec.Unschedulable).To(BeTrue())
			Expect(updated.Annotations).To(HaveKeyWithValue(v1alpha1.RuntimeRequiredCordonAnnotation, "true"))
		})

		It("should remove the taint without cordoning when runtimeRequiredCordonAfter is false", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rr-no-cordon-node",
					Labels: map[string]string{"nodewright.nvidia.com/rr-no-cordon-test": "true"},
				},
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{opts.GetRuntimeRequiredTaint()}},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

			nodeWright := v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "rr-no-cordon"},
				Spec: v1alpha1.NodeWrightSpec{
					RuntimeRequired:            true,
					RuntimeRequiredCordonAfter: false,
					NodeSelector:               metav1.LabelSelector{MatchLabels: map[string]string{"nodewright.nvidia.com/rr-no-cordon-test": "true"}},
				},
			}
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{nodeWright}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(newRuntimeRequiredReconciler().HandleRuntimeRequired(ctx, cs, &corev1.NodeList{Items: []corev1.Node{*node}}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			for _, t := range updated.Spec.Taints {
				Expect(t.Key).ToNot(Equal(opts.GetRuntimeRequiredTaint().Key), "runtime-required taint should have been removed")
			}
			Expect(updated.Spec.Unschedulable).To(BeFalse())
			Expect(updated.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
		})

		It("should not cordon a node that does not have the runtime-required taint", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rr-no-taint-node",
					Labels: map[string]string{"nodewright.nvidia.com/rr-no-taint-test": "true"},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

			nodeWright := v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "rr-no-taint"},
				Spec: v1alpha1.NodeWrightSpec{
					RuntimeRequired:            true,
					RuntimeRequiredCordonAfter: true,
					NodeSelector:               metav1.LabelSelector{MatchLabels: map[string]string{"nodewright.nvidia.com/rr-no-taint-test": "true"}},
				},
			}
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{nodeWright}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(newRuntimeRequiredReconciler().HandleRuntimeRequired(ctx, cs, &corev1.NodeList{Items: []corev1.Node{*node}}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Spec.Unschedulable).To(BeFalse())
			Expect(updated.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
		})

		It("should remove the runtimeRequiredCordon annotation without re-cordoning when the node has been manually uncordoned", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "rr-manual-uncordon-node",
					Labels:      map[string]string{"nodewright.nvidia.com/rr-manual-uncordon-test": "true"},
					Annotations: map[string]string{v1alpha1.RuntimeRequiredCordonAnnotation: "true"},
				},
				Spec: corev1.NodeSpec{Unschedulable: false},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

			nodeWright := v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "rr-manual-uncordon"},
				Spec: v1alpha1.NodeWrightSpec{
					RuntimeRequired:            true,
					RuntimeRequiredCordonAfter: true,
					NodeSelector:               metav1.LabelSelector{MatchLabels: map[string]string{"nodewright.nvidia.com/rr-manual-uncordon-test": "true"}},
				},
			}
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{nodeWright}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(newRuntimeRequiredReconciler().HandleRuntimeRequired(ctx, cs, &corev1.NodeList{Items: []corev1.Node{*node}}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Spec.Unschedulable).To(BeFalse(), "manual uncordon should not be undone")
			Expect(updated.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
		})

		// Fake client rather than envtest: the suite's manager watches Nodes and runs this same
		// stale-annotation loop over every Node, so it could remove the annotation before or
		// between these specs' attempts.
		newFakeRuntimeRequiredReconciler := func(node *corev1.Node, conflictFirstPatch bool) (*SkyhookReconciler, client.Client, *int) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
			base := newFakeClientBuilder().WithScheme(scheme).WithObjects(node).Build()

			patches := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, o ...client.PatchOption) error {
					patches++
					if conflictFirstPatch && patches == 1 {
						return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(),
							fmt.Errorf("simulated concurrent write"))
					}
					return cl.Patch(ctx, obj, p, o...)
				},
			})
			return &SkyhookReconciler{
				Client:   c,
				uncached: base,
				dal:      dal.New(c),
				opts:     opts,
			}, base, &patches
		}

		// No runtime-required NodeWright in the state, so the stale-annotation loop is the only writer.
		handleStaleCordonAnnotation := func(r *SkyhookReconciler, snapshot *corev1.Node) error {
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{},
				&corev1.NodeList{Items: []corev1.Node{*snapshot}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			return r.HandleRuntimeRequired(ctx, cs, &corev1.NodeList{Items: []corev1.Node{*snapshot}}, nil)
		}

		It("should retry removing a stale runtimeRequiredCordon annotation after a conflict", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "rr-stale-conflict-node",
					Annotations: map[string]string{v1alpha1.RuntimeRequiredCordonAnnotation: "true"},
				},
			}
			r, base, patches := newFakeRuntimeRequiredReconciler(node, true)

			snapshot := &corev1.Node{}
			Expect(base.Get(ctx, types.NamespacedName{Name: node.Name}, snapshot)).To(Succeed())
			Expect(handleStaleCordonAnnotation(r, snapshot)).To(Succeed())
			Expect(*patches).To(Equal(2))

			stored := &corev1.Node{}
			Expect(base.Get(ctx, types.NamespacedName{Name: node.Name}, stored)).To(Succeed())
			Expect(stored.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
			Expect(stored.Spec.Unschedulable).To(BeFalse())
		})

		It("should keep the runtimeRequiredCordon annotation when the fresh read shows the node cordoned again", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "rr-stale-recordoned-node",
					Annotations: map[string]string{v1alpha1.RuntimeRequiredCordonAnnotation: "true"},
				},
				Spec: corev1.NodeSpec{Unschedulable: true},
			}
			r, base, patches := newFakeRuntimeRequiredReconciler(node, false)

			snapshot := &corev1.Node{}
			Expect(base.Get(ctx, types.NamespacedName{Name: node.Name}, snapshot)).To(Succeed())
			snapshot.Spec.Unschedulable = false
			Expect(handleStaleCordonAnnotation(r, snapshot)).To(Succeed())

			stored := &corev1.Node{}
			Expect(base.Get(ctx, types.NamespacedName{Name: node.Name}, stored)).To(Succeed())
			Expect(stored.Annotations).To(HaveKeyWithValue(v1alpha1.RuntimeRequiredCordonAnnotation, "true"))
			Expect(stored.Spec.Unschedulable).To(BeTrue())
			Expect(*patches).To(Equal(0))
		})
	})

	It("CreateTolerationForTaint should tolerate both the configured and the legacy taint", func() {
		tolerations := opts.GetRuntimeRequiredTolerations()

		for _, taint := range []corev1.Taint{
			{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: "NoSchedule"},
			{Key: "skyhook.nvidia.com", Value: "runtime-required", Effect: "NoSchedule"},
		} {
			Expect(CheckTaintToleration(logger, tolerations, []corev1.Taint{taint})).To(BeTrue(), "expected %s to be tolerated", taint.Key)
		}
	})

	It("An operator configured with the legacy taint does not list it twice", func() {
		legacyOpts := opts
		legacyOpts.RuntimeRequiredTaint = legacyRuntimeRequiredTaint

		Expect(legacyOpts.GetRuntimeRequiredTaints()).To(HaveLen(1))
		Expect(legacyOpts.GetRuntimeRequiredTaints()[0].Key).To(Equal("skyhook.nvidia.com"))
		Expect(legacyOpts.GetRuntimeRequiredTolerations()).To(HaveLen(1))
	})

	It("A custom configured taint is recognised alongside the legacy taint", func() {
		customOpts := opts
		customOpts.RuntimeRequiredTaint = "example.com/custom=runtime-required:NoSchedule"

		keys := make([]string, 0)
		for _, taint := range customOpts.GetRuntimeRequiredTaints() {
			keys = append(keys, taint.Key)
		}
		Expect(keys).To(ConsistOf("example.com/custom", "skyhook.nvidia.com"))
	})
	It("should generate deterministic pod names", func() {
		// Setup basic test data
		skyhook := &wrapper.Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook",
				},
			},
		}

		package1 := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name:    "test-package",
				Version: "1.2.3",
			},
		}

		package2 := &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name:    "test-package",
				Version: "1.2.4",
			},
		}

		nodeName := "test-node"
		nodeName2 := "test-node-2"

		// Create a function to generate the namePrefix in the same way the controller does
		createNamePrefix := func(skyhookName, pkgName, pkgVersion, stage string) string {
			return fmt.Sprintf("%s-%s-%s-%s", skyhookName, pkgName, pkgVersion, stage)
		}

		// Test 1: Deterministic behavior (same inputs = same output)
		prefix1 := createNamePrefix(skyhook.Name, package1.Name, package1.Version, string(v1alpha1.StageApply))
		name1 := generateSafeName(63, prefix1, nodeName)
		name2 := generateSafeName(63, prefix1, nodeName)
		Expect(name1).To(Equal(name2), "Generated pod names should be deterministic")

		// Test 2: Uniqueness with different inputs
		// Different stage
		prefixApply := createNamePrefix(skyhook.Name, package1.Name, package1.Version, string(v1alpha1.StageApply))
		prefixConfig := createNamePrefix(skyhook.Name, package1.Name, package1.Version, string(v1alpha1.StageConfig))
		nameApply := generateSafeName(63, prefixApply, nodeName)
		nameConfig := generateSafeName(63, prefixConfig, nodeName)
		Expect(nameApply).NotTo(Equal(nameConfig), "Different stages should produce different pod names")

		// Different package version
		prefix2 := createNamePrefix(skyhook.Name, package2.Name, package2.Version, string(v1alpha1.StageApply))
		nameVersion1 := generateSafeName(63, prefix1, nodeName)
		nameVersion2 := generateSafeName(63, prefix2, nodeName)
		Expect(nameVersion1).NotTo(Equal(nameVersion2), "Different package versions should produce different pod names")

		// Different node
		nameNode1 := generateSafeName(63, prefix1, nodeName)
		nameNode2 := generateSafeName(63, prefix1, nodeName2)
		Expect(nameNode1).NotTo(Equal(nameNode2), "Different nodes should produce different pod names")

		// Test for uninstall pods with timestamp
		uninstallPrefix1 := fmt.Sprintf("%s-uninstall-123456789", prefixApply)
		uninstallPrefix2 := fmt.Sprintf("%s-uninstall-987654321", prefixApply)
		uninstallName1 := generateSafeName(63, uninstallPrefix1, nodeName)
		uninstallName2 := generateSafeName(63, uninstallPrefix2, nodeName)
		Expect(uninstallName1).NotTo(Equal(uninstallName2), "Uninstall pods with different timestamps should have different names")
		Expect(uninstallName1).NotTo(Equal(nameApply), "Uninstall pod name should be different from regular pod name")

		// Test 3: Length constraints
		longSkyhookName := "this-is-a-very-long-skyhook-name-that-exceeds-kubernetes-naming-limits-by-a-significant-margin"
		longPackageName := "this-is-a-very-long-package-name-that-also-exceeds-kubernetes-naming-limits"
		longPackageVersion := "1.2.3.4.5.6.7.8.9.10"
		longPrefix := createNamePrefix(longSkyhookName, longPackageName, longPackageVersion, string(v1alpha1.StageApply))
		longName := generateSafeName(63, longPrefix, "node1")
		Expect(len(longName)).To(BeNumerically("<=", 63), "Pod name should not exceed Kubernetes 63 character limit")
		Expect(longName).To(MatchRegexp(`-[0-9a-f]+$`), "Pod name should end with a hash component")
	})
	It("should generate valid volume names", func() {
		tests := []struct {
			name        string
			prefix      string
			nodeName    string
			expectedLen int
			shouldMatch string
			description string
		}{
			{
				name:        "short name",
				prefix:      "metadata",
				nodeName:    "node1",
				expectedLen: 23, // "metadata-node1-" + 8 char hash
				description: "should handle short names",
			},
			{
				name:        "very long node name",
				prefix:      "metadata",
				nodeName:    "very-long-node-name-that-exceeds-kubernetes-limits-and-needs-to-be-truncated-to-something-shorter",
				expectedLen: 63,
				description: "should handle long names by hashing",
			},
			{
				name:        "consistent hashing",
				prefix:      "metadata",
				nodeName:    "node1",
				shouldMatch: generateSafeName(63, "metadata", "node1"),
				description: "should generate consistent names for the same input",
			},
		}

		for _, tt := range tests {
			result := generateSafeName(63, tt.prefix, tt.nodeName)

			if tt.expectedLen > 0 {
				Expect(len(result)).To(Equal(tt.expectedLen), tt.description)
			}
			if tt.shouldMatch != "" {
				Expect(result).To(Equal(tt.shouldMatch), tt.description)
			}
			Expect(len(result)).To(BeNumerically("<=", 63), "volume name should never exceed 63 characters")
			Expect(result).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`), "volume name should match kubernetes naming requirements")
		}
	})
	It("should generate valid configmap names", func() {
		tests := []struct {
			name        string
			skyhookName string
			nodeName    string
			expectedLen int
			shouldMatch string
			description string
		}{
			{
				name:        "short names",
				skyhookName: "skyhook1",
				nodeName:    "node1",
				expectedLen: 32, // "skyhook1-node1-metadata-" + 8 char hash
				description: "should handle short names",
			},
			{
				name:        "very long names",
				skyhookName: "very-long-skyhook-name",
				nodeName:    "very-long-node-name-that-exceeds-kubernetes-limits-and-needs-to-be-truncated",
				expectedLen: 63,
				description: "should handle long names by truncating and hashing",
			},
			{
				name:        "consistent hashing",
				skyhookName: "skyhook1",
				nodeName:    "node1",
				shouldMatch: generateSafeName(63, "skyhook1", "node1", "metadata"),
				description: "should generate consistent names for the same input",
			},
			{
				name:        "handles dots in names",
				skyhookName: "skyhook.1",
				nodeName:    "node.1",
				expectedLen: 34,
				description: "should handle dots in names consistently",
			},
		}

		for _, tt := range tests {
			result := generateSafeName(63, tt.skyhookName, tt.nodeName, "metadata")

			if tt.expectedLen > 0 {
				Expect(len(result)).To(Equal(tt.expectedLen), tt.description)
			}
			if tt.shouldMatch != "" {
				Expect(result).To(Equal(tt.shouldMatch), tt.description)
			}
			Expect(len(result)).To(BeNumerically("<=", 63), "configmap name should never exceed 63 characters")
			Expect(result).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`), "configmap name should match kubernetes naming requirements")
		}
	})

	It("should create metadata configmap with packages.json including agentVersion and packages", func() {
		// build minimal skyhook and node
		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name: "skyhook-meta",
				UID:  "uid-1234",
			},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"pkg1": {
						PackageRef: v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"},
						Image:      "ghcr.io/org/pkg1",
					},
				},
			},
		}
		sw := wrapper.NewSkyhookWrapper(skyhookCR)

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"a": "b"}}}

		// The suite's reconciler runs with the default, node metadata off.
		onOpts := opts
		onOpts.NodeMetadataConfigMaps = true
		r, err := NewSkyhookReconciler(k8sClient.Scheme(), k8sClient, k8sClient, events.NewFakeRecorder(10), onOpts)
		Expect(err).NotTo(HaveOccurred())

		// upsert configmap
		Expect(r.UpsertNodeLabelsAnnotationsPackages(ctx, sw, node)).To(Succeed())

		// fetch configmap
		cmName := generateSafeName(253, sw.Name, node.Name, "metadata")
		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: opts.Namespace}, &cm)).To(Succeed())

		// validate packages.json exists and has expected agentVersion and packages
		Expect(cm.Data).To(HaveKey("packages.json"))
		var meta struct {
			AgentVersion string         `json:"agentVersion"`
			Packages     map[string]any `json:"packages"`
		}
		Expect(json.Unmarshal([]byte(cm.Data["packages.json"]), &meta)).To(Succeed())
		Expect(meta.AgentVersion).To(Equal(opts.AgentVersion()))
		Expect(meta.Packages).To(HaveKey("pkg1"))
	})

	Context("HandleConfigUpdates config sync gate", func() {

		buildSingleNodeState := func() (*clusterState, SkyhookNodes, v1alpha1.Package) {
			pkg := v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"},
				Image:      "ghcr.io/org/pkg1",
				ConfigMap:  map[string]string{"a.properties": "old"},
			}
			skyhooks := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "config-sync"},
						Spec: v1alpha1.NodeWrightSpec{
							Packages: v1alpha1.Packages{"pkg1": pkg},
						},
					},
				},
			}
			nodes := &corev1.NodeList{Items: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}}}
			deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
			clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
			Expect(err).ToNot(HaveOccurred())
			Expect(clusterState.skyhooks).To(HaveLen(1))
			return clusterState, clusterState.skyhooks[0], pkg
		}

		// When the ConfigMap diverges from spec but no node has completed the
		// package (the completedNodes == nodeCount gate is closed), the operator
		// must not silently drop the pending sync. It signals a near-term requeue
		// so the CM write is retried once the gate opens, instead of waiting out
		// the 10m MaxInterval fallback (see issue #245).
		It("signals a pending sync when the CM diverges but the gate is closed", func() {
			clusterState, skyhook, pkg := buildSingleNodeState()

			// node-a has no node state for pkg1, so IsPackageComplete is false and
			// the completedNodes gate cannot open.
			oldCM := &corev1.ConfigMap{Data: map[string]string{"a.properties": "old"}}
			newCM := &corev1.ConfigMap{Data: map[string]string{"a.properties": "new"}}

			updated, pendingSync, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, oldCM, newCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeFalse(), "CM write stays gated until a node completes")
			Expect(pendingSync).To(BeTrue(), "a deferred CM diff must request a requeue")
		})

		// No divergence means no pending work, so the operator must not request a
		// requeue and spin the reconcile loop.
		It("does not signal a pending sync when the CM already matches spec", func() {
			clusterState, skyhook, pkg := buildSingleNodeState()

			cm := &corev1.ConfigMap{Data: map[string]string{"a.properties": "same"}}

			updated, pendingSync, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, cm, cm.DeepCopy())
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeFalse())
			Expect(pendingSync).To(BeFalse())
		})

		// A deferred sync must not short-circuit the reconcile: package progression
		// toward the gate opening happens in processSkyhooksPerNode, which runs only
		// if validateAndUpsertSkyhookData does NOT signal an early return. Returning
		// early here would deadlock — the gate would never open, so the diff would
		// stay pending forever (the regression this guards against).
		It("does not short-circuit the reconcile when a config sync is only pending", func() {
			clusterState, skyhook, pkg := buildSingleNodeState()

			// An owned CM exists in the cluster but diverges from spec, and node-a has
			// not completed pkg1, so UpsertConfigmaps must defer the write.
			existingCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-%s-%s", skyhook.GetSkyhook().Name, pkg.Name, pkg.Version),
					Namespace: opts.Namespace,
					Labels:    map[string]string{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): skyhook.GetSkyhook().Name},
				},
				Data: map[string]string{"a.properties": "cluster-stale"},
			}
			Expect(k8sClient.Create(ctx, existingCM)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, existingCM)).To(Succeed())
			})

			// Wait for the reconciler's cached client (a separate client from
			// k8sClient) to observe the CM before asserting on it. Without this,
			// UpsertConfigmaps' r.List can race the watch and miss existingCM,
			// silently taking the "create" branch instead of HandleConfigUpdates.
			Eventually(func() error {
				return operator.Get(ctx, client.ObjectKeyFromObject(existingCM), &corev1.ConfigMap{})
			}).Should(Succeed())

			shouldReturn, pendingSync, _, err := operator.validateAndUpsertSkyhookData(ctx, skyhook, clusterState)
			Expect(err).ToNot(HaveOccurred())
			Expect(shouldReturn).To(BeFalse(), "a deferred sync must not skip processSkyhooksPerNode")
			Expect(pendingSync).To(BeTrue())
		})

		// Seeds real paused NodeWright, Nodes (with nodeState annotations) and ConfigMap so
		// SaveNodesAndSkyhook and r.Update hit the apiserver; returns the in-memory state.
		seedConfigReset := func(name string, states map[string]v1alpha1.NodeState) (*clusterState, SkyhookNodes, v1alpha1.Package, *corev1.ConfigMap, *corev1.ConfigMap) {
			label := map[string]string{"config-reset-test": name}
			pkg := v1alpha1.Package{
				PackageRef: v1alpha1.PackageRef{Name: "pkg-one", Version: "1.0.0"},
				Image:      "ghcr.io/org/pkg1",
				ConfigMap:  map[string]string{"a.properties": "new"},
			}
			nw := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:        name,
					Annotations: map[string]string{fmt.Sprintf("%s/pause", v1alpha1.METADATA_PREFIX): "true"},
				},
				Spec: v1alpha1.NodeWrightSpec{
					NodeSelector: metav1.LabelSelector{MatchLabels: label},
					Packages:     v1alpha1.Packages{"pkg-one": pkg},
				},
			}
			Expect(k8sClient.Create(ctx, nw)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, nw) })

			nodes := &corev1.NodeList{}
			for nodeName, state := range states {
				raw, err := json.Marshal(state)
				Expect(err).ToNot(HaveOccurred())
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name:        nodeName,
					Labels:      label,
					Annotations: map[string]string{nodeStateAnnotationKey(name): string(raw)},
				}}
				Expect(k8sClient.Create(ctx, node)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
				nodes.Items = append(nodes.Items, *node)
			}

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-%s-%s", name, pkg.Name, pkg.Version),
					Namespace: opts.Namespace,
					Labels:    map[string]string{fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX): name},
				},
				Data: map[string]string{"a.properties": "old"},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, cm) })
			Eventually(func() error {
				return operator.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})
			}).Should(Succeed())

			clusterState, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}}, nodes, &v1alpha1.DeploymentPolicyList{})
			Expect(err).ToNot(HaveOccurred())
			Expect(clusterState.skyhooks).To(HaveLen(1))
			Expect(clusterState.skyhooks[0].GetNodes()).To(HaveLen(len(states)))

			newCM := cm.DeepCopy()
			newCM.Data = map[string]string{"a.properties": "new"}
			return clusterState, clusterState.skyhooks[0], pkg, cm, newCM
		}

		pkgState := func(state v1alpha1.State, stage v1alpha1.Stage) v1alpha1.NodeState {
			ns := v1alpha1.NodeState{}
			ns.Upsert(v1alpha1.PackageRef{Name: "pkg-one", Version: "1.0.0"}, "ghcr.io/org/pkg1", state, stage, 0, "")
			return ns
		}

		// Issue #776: with the gate open, every node at config, interrupt or post-interrupt is
		// reset (so none finishes on the old ConfigMap); nodes at uninstall, apply or upgrade
		// are earlier in the lifecycle and keep their status.
		It("resets every node at or past config and leaves earlier-stage nodes untouched", func() {
			type want struct {
				state v1alpha1.State
				stage v1alpha1.Stage
			}
			inProgressConfig := want{v1alpha1.StateInProgress, v1alpha1.StageConfig}
			cases := map[string]struct {
				start v1alpha1.NodeState
				want  want
			}{
				"cfg-reset-erroring":  {pkgState(v1alpha1.StateErroring, v1alpha1.StageInterrupt), inProgressConfig},
				"cfg-reset-cfg-done":  {pkgState(v1alpha1.StateComplete, v1alpha1.StageConfig), inProgressConfig},
				"cfg-reset-int-prog":  {pkgState(v1alpha1.StateInProgress, v1alpha1.StageInterrupt), inProgressConfig},
				"cfg-reset-post-prog": {pkgState(v1alpha1.StateInProgress, v1alpha1.StagePostInterrupt), inProgressConfig},
				"cfg-reset-int-skip":  {pkgState(v1alpha1.StateSkipped, v1alpha1.StageInterrupt), inProgressConfig},
				"cfg-reset-applying":  {pkgState(v1alpha1.StateInProgress, v1alpha1.StageApply), want{v1alpha1.StateInProgress, v1alpha1.StageApply}},
				"cfg-reset-upgrading": {pkgState(v1alpha1.StateInProgress, v1alpha1.StageUpgrade), want{v1alpha1.StateInProgress, v1alpha1.StageUpgrade}},
				"cfg-reset-uninstall": {pkgState(v1alpha1.StateInProgress, v1alpha1.StageUninstall), want{v1alpha1.StateInProgress, v1alpha1.StageUninstall}},
			}
			states := make(map[string]v1alpha1.NodeState, len(cases))
			for name, c := range cases {
				states[name] = c.start
			}
			clusterState, skyhook, pkg, oldCM, newCM := seedConfigReset("cfg-reset-mixed", states)

			updated, pendingSync, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, oldCM, newCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())
			Expect(pendingSync).To(BeFalse())

			for _, node := range skyhook.GetNodes() {
				c, ok := cases[node.GetNode().Name]
				if !ok {
					Fail(fmt.Sprintf("unexpected node %q has no expectation", node.GetNode().Name))
				}
				status, found := node.PackageStatus(pkg.GetUniqueName())
				Expect(found).To(BeTrue())
				Expect(status.Stage).To(Equal(c.want.stage), node.GetNode().Name)
				Expect(status.State).To(Equal(c.want.state), node.GetNode().Name)
			}
		})

		// A finished config Job that is not yet recorded would be recorded as the new config run's
		// completion once the node is reset to config (the entry then matches its stage).
		Describe("unrecordedConfigCompletion", func() {
			job := func(stage v1alpha1.Stage, processed bool, conds ...batchv1.JobCondition) *batchv1.Job {
				raw, err := json.Marshal(PackageSkyhook{PackageRef: v1alpha1.PackageRef{Name: "pkg-one", Version: "1.0.0"}, Stage: stage})
				Expect(err).ToNot(HaveOccurred())
				j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{packageAnnotationKey: string(raw)}}}
				if processed {
					j.Annotations[annotationStateRecorded] = annotationValueTrue
				}
				j.Status.Conditions = conds
				return j
			}
			complete := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
			failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}

			It("matches a successful config Job whose completion is not recorded", func() {
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageConfig, false, complete))).To(BeTrue())
			})
			It("ignores a recorded, unfinished or failed config Job", func() {
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageConfig, true, complete))).To(BeFalse())
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageConfig, false))).To(BeFalse())
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageConfig, false, failed))).To(BeFalse())
			})
			It("ignores successful Jobs of other stages and Jobs without a package", func() {
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageApply, false, complete))).To(BeFalse())
				Expect(unrecordedConfigCompletion(job(v1alpha1.StageInterrupt, false, complete))).To(BeFalse())
				Expect(unrecordedConfigCompletion(&batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{complete}}})).To(BeFalse())
			})
		})

		// Dropping or moving the deleteConfigUpdateExecutors call would let a reset node finish on a
		// Job still running the old ConfigMap, and no other spec would notice.
		It("deletes an unfinished config Job on every reset node and leaves one on a node it does not reset", func() {
			clusterState, skyhook, pkg, oldCM, newCM := seedConfigReset("cfg-reset-jobs", map[string]v1alpha1.NodeState{
				// the erroring node opens the gate; it and the interrupt node are both reset
				"cfg-reset-jobs-erroring": pkgState(v1alpha1.StateErroring, v1alpha1.StageConfig),
				// resettable without erroring, so cleanup must not depend on the gate-opening node
				"cfg-reset-jobs-interrupt": pkgState(v1alpha1.StateInProgress, v1alpha1.StageInterrupt),
				"cfg-reset-jobs-apply":     pkgState(v1alpha1.StateInProgress, v1alpha1.StageApply),
			})

			seedJob := func(nodeName string) *batchv1.Job {
				raw, err := json.Marshal(PackageSkyhook{PackageRef: pkg.PackageRef, Stage: v1alpha1.StageConfig})
				Expect(err).ToNot(HaveOccurred())
				job := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "cfg-reset-job-" + nodeName,
						Namespace:   opts.Namespace,
						Annotations: map[string]string{packageAnnotationKey: string(raw)},
						Labels: map[string]string{
							fmt.Sprintf("%s/name", v1alpha1.METADATA_PREFIX):    skyhook.GetSkyhook().Name,
							fmt.Sprintf("%s/package", v1alpha1.METADATA_PREFIX): fmt.Sprintf("%s-%s", pkg.Name, pkg.Version),
							jobNodeLabel: nodeLabelValue(nodeName),
						},
					},
					Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						RestartPolicy: corev1.RestartPolicyNever,
						Containers:    []corev1.Container{{Name: "c", Image: "busybox"}},
					}}},
				}
				Expect(k8sClient.Create(ctx, job)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, job) })
				Eventually(func() error {
					return operator.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})
				}).Should(Succeed())
				return job
			}
			resetJob := seedJob("cfg-reset-jobs-erroring")
			interruptJob := seedJob("cfg-reset-jobs-interrupt")
			keptJob := seedJob("cfg-reset-jobs-apply")

			updated, _, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, oldCM, newCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())

			// envtest runs no garbage collector, so a foreground delete leaves the Job with a
			// deletionTimestamp rather than removing it.
			deleting := func(job *batchv1.Job) bool {
				var got batchv1.Job
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &got)
				return apierrors.IsNotFound(err) || (err == nil && got.DeletionTimestamp != nil)
			}
			Expect(deleting(resetJob)).To(BeTrue(), "the erroring reset node's unfinished config Job is cleared")
			Expect(deleting(interruptJob)).To(BeTrue(), "a non-erroring reset node's unfinished config Job is cleared")
			Expect(deleting(keptJob)).To(BeFalse(), "a node the reset leaves alone keeps its Job")
		})

		It("keeps the gate closed when no node is complete or erroring at config or later", func() {
			clusterState, skyhook, pkg, oldCM, newCM := seedConfigReset("cfg-reset-closed", map[string]v1alpha1.NodeState{
				"cfg-reset-closed-apply": pkgState(v1alpha1.StateErroring, v1alpha1.StageApply),
				"cfg-reset-closed-int":   pkgState(v1alpha1.StateInProgress, v1alpha1.StageInterrupt),
			})

			updated, pendingSync, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, oldCM, newCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeFalse())
			Expect(pendingSync).To(BeTrue())
		})

		It("resets every node to config when all nodes are complete", func() {
			clusterState, skyhook, pkg, oldCM, newCM := seedConfigReset("cfg-reset-complete", map[string]v1alpha1.NodeState{
				"cfg-reset-done-a": pkgState(v1alpha1.StateComplete, v1alpha1.StageConfig),
				"cfg-reset-done-b": pkgState(v1alpha1.StateComplete, v1alpha1.StageConfig),
			})

			updated, _, err := operator.HandleConfigUpdates(ctx, clusterState, skyhook, pkg, oldCM, newCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())

			for _, node := range skyhook.GetNodes() {
				status, found := node.PackageStatus(pkg.GetUniqueName())
				Expect(found).To(BeTrue())
				Expect(status.Stage).To(Equal(v1alpha1.StageConfig))
				Expect(status.State).To(Equal(v1alpha1.StateInProgress))
			}
		})

		It("clamps the idle requeue to the pending retry interval only when otherwise idle", func() {
			maxInterval := 10 * time.Minute

			// Active work supplies its own (shorter) result: leave it untouched even
			// when a sync is pending.
			active := &reconcile.Result{RequeueAfter: 2 * time.Second}
			Expect(reconcileResult(active, true, maxInterval)).To(Equal(*active))

			// Idle with a pending sync: retry soon instead of waiting MaxInterval.
			Expect(reconcileResult(nil, true, maxInterval)).To(Equal(reconcile.Result{RequeueAfter: pendingRetryInterval}))

			// Idle with nothing pending: fall back to MaxInterval.
			Expect(reconcileResult(nil, false, maxInterval)).To(Equal(reconcile.Result{RequeueAfter: maxInterval}))
		})

		It("keeps the soonest NodeWright requeue regardless of processing order", func() {
			short := &reconcile.Result{RequeueAfter: 2 * time.Second}
			long := &reconcile.Result{RequeueAfter: 30 * time.Second}

			Expect(soonerRequeue(long, short)).To(Equal(short))
			Expect(soonerRequeue(short, long)).To(Equal(short))

			Expect(soonerRequeue(nil, short)).To(Equal(short))
			Expect(soonerRequeue(short, nil)).To(Equal(short))

			// A result with no RequeueAfter asks for no timed requeue, so it never displaces
			// one that has, in either order. Alone it still beats nil.
			none := &reconcile.Result{}
			Expect(soonerRequeue(none, short)).To(Equal(short))
			Expect(soonerRequeue(short, none)).To(Equal(short))
			Expect(soonerRequeue(nil, none)).To(Equal(none))

			// All-nil stays nil so reconcileResult still applies its idle fallback.
			Expect(soonerRequeue(nil, nil)).To(BeNil())
		})
	})
})

var _ = Describe("Resource Comparison", func() {
	var (
		expectedPod *corev1.Pod
		actualPod   *corev1.Pod
		skyhook     *wrapper.Skyhook
		package_    *v1alpha1.Package
	)

	BeforeEach(func() {
		// Setup common test objects
		nodeName := "testNode"
		stage := v1alpha1.StageApply
		package_ = &v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{
				Name:    "test-package",
				Version: "1.0.0",
			},
			Image: "test-image",
		}

		skyhook = &wrapper.Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook",
				},
				Spec: v1alpha1.NodeWrightSpec{
					Packages: map[string]v1alpha1.Package{
						"test-package": *package_,
					},
				},
			},
		}

		// Create base pod structure, to much work to do it again
		expectedPod = createPodFromPackage(operator.opts, package_, skyhook, nodeName, stage)
		actualPod = expectedPod.DeepCopy()
	})

	It("should match when resources are identical", func() {
		// Setup: Add resources to package and expected pod
		newPackage := *package_
		newPackage.Resources = &v1alpha1.ResourceRequirements{
			CPURequest:    resource.MustParse("100m"),
			CPULimit:      resource.MustParse("200m"),
			MemoryRequest: resource.MustParse("128Mi"),
			MemoryLimit:   resource.MustParse("256Mi"),
		}
		skyhook.Spec.Packages["test-package"] = newPackage

		expectedResources := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}

		// Set resources for all init containers in expected pod
		for i := range expectedPod.Spec.InitContainers {
			expectedPod.Spec.InitContainers[i].Resources = expectedResources
		}

		// Test: Set actual pod resources to match expected
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Resources = expectedResources
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeTrue())
	})

	// Unlike its neighbours, this spec round-trips the pod through the envtest
	// apiserver instead of comparing two in-process structs. A DeepCopy can never
	// observe that apimachinery rewrites a quantity into its canonical form
	// ("4000m" -> "4", "8192Mi" -> "8Gi") when the pod is serialized, so the pod the
	// operator reads back is not byte-identical to the one it created.
	It("should match when the pod's quantities were canonicalized by the apiserver", func() {
		newPackage := *package_
		newPackage.Resources = &v1alpha1.ResourceRequirements{
			CPURequest:    resource.MustParse("2000m"),
			CPULimit:      resource.MustParse("4000m"),
			MemoryRequest: resource.MustParse("4096Mi"),
			MemoryLimit:   resource.MustParse("8192Mi"),
		}
		skyhook.Spec.Packages["test-package"] = newPackage

		// "test-node", not the "testNode" the sibling specs use: spec.nodeName must be
		// a lowercase RFC 1123 subdomain, which only a real apiserver enforces.
		pod := createPodFromPackage(operator.opts, &newPackage, skyhook, "test-node", v1alpha1.StageApply)
		Expect(SetPackages(pod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)).To(Succeed())

		// Capture what the operator built before Create: the client overwrites pod in
		// place with the apiserver's response, which is the rewrite under test.
		built := pod.Spec.InitContainers[0].Resources.DeepCopy()

		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed())
		})

		observedPod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), observedPod)).To(Succeed())
		observed := observedPod.Spec.InitContainers[0].Resources

		Expect(observed.Limits.Cpu().Cmp(*built.Limits.Cpu())).To(Equal(0),
			"guard: the apiserver must change only representation, never value")
		Expect(observed.Limits.Memory().Cmp(*built.Limits.Memory())).To(Equal(0),
			"guard: the apiserver must change only representation, never value")

		Expect(podMatchesPackage(operator.opts, &newPackage, *observedPod, skyhook, v1alpha1.StageApply)).To(BeTrue(),
			"a pod read back from the apiserver must still match the package that created it")
	})

	It("should not match when resources differ", func() {
		// Setup: Add resources to package and expected pod
		newPackage := *package_
		newPackage.Resources = &v1alpha1.ResourceRequirements{
			CPURequest:    resource.MustParse("100m"),
			CPULimit:      resource.MustParse("200m"),
			MemoryRequest: resource.MustParse("128Mi"),
			MemoryLimit:   resource.MustParse("256Mi"),
		}
		skyhook.Spec.Packages["test-package"] = newPackage

		expectedResources := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}

		// Set resources for all init containers in expected pod
		for i := range expectedPod.Spec.InitContainers {
			expectedPod.Spec.InitContainers[i].Resources = expectedResources
		}

		// Test: Set different CPU request in actual pod for all init containers
		differentResources := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"), // Different CPU request
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Resources = differentResources
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeFalse())
	})

	It("should match when no resources are specified and pod has no overrides", func() {
		// Setup: Ensure no resources in package
		newPackage := *package_
		newPackage.Resources = nil
		skyhook.Spec.Packages["test-package"] = newPackage

		// Test: Ensure pod has no resource overrides for any init container
		emptyResources := corev1.ResourceRequirements{}
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Resources = emptyResources
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeTrue())
	})

	It("should not match when no resources are specified but pod has requests", func() {
		// Setup: Ensure no resources in package
		newPackage := *package_
		newPackage.Resources = nil
		skyhook.Spec.Packages["test-package"] = newPackage

		// Test: Add resource requests to all init containers
		requestResources := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		}
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Resources = requestResources
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeFalse())
	})

	It("should not match when no resources are specified but pod has limits", func() {
		// Setup: Ensure no resources in package
		newPackage := *package_
		newPackage.Resources = nil
		skyhook.Spec.Packages["test-package"] = newPackage

		// Test: Add resource limits to all init containers
		limitResources := corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Resources = limitResources
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeFalse())
	})

	It("should ignore SKYHOOK_RESOURCE_ID env var", func() {
		newPackage := *package_
		newPackage.Resources = nil
		skyhook.Spec.Packages["test-package"] = newPackage

		// Setup: Add SKYHOOK_RESOURCE_ID env var to all init containers
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Env = append(actualPod.Spec.InitContainers[i].Env, corev1.EnvVar{
				Name:  "SKYHOOK_RESOURCE_ID",
				Value: "SOME_VALUE",
			})
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeTrue())
	})

	It("should not ignore non static env vars", func() {
		newPackage := *package_
		newPackage.Resources = nil
		skyhook.Spec.Packages["test-package"] = newPackage

		// Setup: Add SKYHOOK_RESOURCE_ID env var to all init containers
		for i := range actualPod.Spec.InitContainers {
			actualPod.Spec.InitContainers[i].Env = append(actualPod.Spec.InitContainers[i].Env, corev1.EnvVar{
				Name:  "SOME_ENV_VAR",
				Value: "SOME_VALUE",
			})
		}

		// Set the package in the pod annotations
		err := SetPackages(actualPod, skyhook.NodeWright, newPackage.Image, v1alpha1.StageApply, &newPackage)
		Expect(err).ToNot(HaveOccurred())

		Expect(podMatchesPackage(operator.opts, &newPackage, *actualPod, skyhook, v1alpha1.StageApply)).To(BeFalse())
	})
})

var _ = Describe("cluster state compartments", func() {
	It("should partition nodes into compartments", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "skyhook-a"},
					Spec: v1alpha1.NodeWrightSpec{
						DeploymentPolicy: "deployment-policy-a",
					},
				},
			},
		}
		nodes := &corev1.NodeList{
			Items: []corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"a": "a"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{"a": "a"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-c", Labels: map[string]string{"b": "b"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-d", Labels: map[string]string{"c": "c"}}},
			},
		}
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{
			Items: []v1alpha1.DeploymentPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "deployment-policy-a"},
					Spec: v1alpha1.DeploymentPolicySpec{
						Compartments: []v1alpha1.Compartment{
							{Name: "compartment-a", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"a": "a"}}},
							{Name: "compartment-b", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"c": "c"}}},
						},
					},
				},
			},
		}

		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks[0].GetCompartments()).To(HaveLen(3))
		Expect(clusterState.skyhooks[0].GetCompartments()["compartment-a"].GetNodes()).To(HaveLen(2))
		Expect(clusterState.skyhooks[0].GetCompartments()["compartment-b"].GetNodes()).To(HaveLen(1))
		Expect(clusterState.skyhooks[0].GetCompartments()["__default__"].GetNodes()).To(HaveLen(1))
	})
})

func TestGenerateValidPodNames(t *testing.T) {
	g := NewWithT(t)

	// Test short name
	name := generateSafeName(63, "test", "node1")
	g.Expect(len(name)).To(Equal(19)) // "test-node1-" + 8 char hash
	g.Expect(name).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))

	// Test very long name
	name = generateSafeName(63, "test-very-long-name-that-should-be-truncated", "node1")
	g.Expect(len(name)).To(Equal(59))
	g.Expect(name).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))

	// Test consistent hashing
	name1 := generateSafeName(63, "test", "node1")
	name2 := generateSafeName(63, "test", "node1")
	g.Expect(name1).To(Equal(name2))

	// Test dots in name
	name = generateSafeName(63, "test.name", "node.1")
	g.Expect(name).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))
	g.Expect(len(name)).To(Equal(25)) // "test-name-node-1-" + 8 char hash
}

// A version bump admits nodes through the interruption budget like the first rollout: only the
// nodes of the batch in flight go InProgress, and the rest wait for a new batch.
func TestHandleVersionChangeKeepsTheBudget(t *testing.T) {
	g := NewWithT(t)

	skyhook := &v1alpha1.NodeWright{
		ObjectMeta: metav1.ObjectMeta{Name: "rt-upgrade"},
		Spec: v1alpha1.NodeWrightSpec{
			InterruptionBudget: v1alpha1.InterruptionBudget{Count: ptr(1)},
			Packages: v1alpha1.Packages{
				"alpha": v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.6"},
					Image:      "agentless",
				},
			},
		},
	}
	compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
		Name:   v1alpha1.DefaultCompartmentName,
		Budget: v1alpha1.DeploymentBudget{Count: ptr(1)},
	}, nil)
	nodes := []wrapper.SkyhookNode{}
	for _, name := range []string{"worker", "worker2"} {
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, skyhook)
		g.Expect(err).NotTo(HaveOccurred())
		// The first rollout, of alpha 1.2.5, finished on both nodes.
		g.Expect(node.Upsert(v1alpha1.PackageRef{Name: "alpha", Version: "1.2.5"}, "agentless",
			v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		node.SetStatus(v1alpha1.StatusComplete)
		compartment.AddNode(node)
		nodes = append(nodes, node)
	}
	skyhookNodes := &skyhookNodes{
		skyhook:      wrapper.NewSkyhookWrapper(skyhook),
		nodes:        nodes,
		compartments: make(map[string]*wrapper.Compartment),
	}
	skyhookNodes.AddCompartment(v1alpha1.DefaultCompartmentName, compartment)

	_, err := HandleVersionChange(skyhookNodes)
	g.Expect(err).NotTo(HaveOccurred())

	for _, node := range nodes {
		status, found := node.PackageStatus("alpha|1.2.6")
		g.Expect(found).To(BeTrue(), node.GetNode().Name)
		g.Expect(status.Stage).To(Equal(v1alpha1.StageUpgrade))
		g.Expect(node.Status()).To(Equal(v1alpha1.StatusWaiting), node.GetNode().Name)
	}
	g.Expect(compartment.GetNodesForNextBatch(nil)).To(HaveLen(1))

	// A node already picked for the batch in flight stays Waiting and keeps its place in the
	// batch through NodePriority.
	skyhookNodes.skyhook.Status.NodePriority = map[string]metav1.Time{"worker": metav1.Now()}
	g.Expect(nodes[0].Upsert(v1alpha1.PackageRef{Name: "alpha", Version: "1.2.7"}, "agentless",
		v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
	skyhook.Spec.Packages["alpha"] = v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.8"},
		Image:      "agentless",
	}
	_, err = HandleVersionChange(skyhookNodes)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(nodes[0].Status()).To(Equal(v1alpha1.StatusWaiting))
	g.Expect(nodes[1].Status()).To(Equal(v1alpha1.StatusWaiting))
	batch := compartment.GetNodesForNextBatch(nil)
	g.Expect(batch).To(HaveLen(1))
	g.Expect(batch[0].GetNode().Name).To(Equal("worker"))
}

func TestHandleVersionChangeKeepsADisplacedStickyNodeWithinTheBudget(t *testing.T) {
	g := NewWithT(t)

	skyhook := &v1alpha1.NodeWright{
		ObjectMeta: metav1.ObjectMeta{Name: "rt-upgrade"},
		Spec: v1alpha1.NodeWrightSpec{
			InterruptionBudget: v1alpha1.InterruptionBudget{Count: ptr(1)},
			Packages: v1alpha1.Packages{
				"alpha": v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.5"},
					Image:      "agentless",
				},
				"beta": v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "beta", Version: "1.0.0"},
					Image:      "agentless",
				},
			},
		},
	}
	compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
		Name:   v1alpha1.DefaultCompartmentName,
		Budget: v1alpha1.DeploymentBudget{Count: ptr(1)},
	}, nil)
	newNode := func(name string, status v1alpha1.Status) wrapper.SkyhookNode {
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, skyhook)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(node.Upsert(v1alpha1.PackageRef{Name: "alpha", Version: "1.2.5"}, "agentless",
			v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		node.SetStatus(status)
		compartment.AddNode(node)
		return node
	}
	// y holds the batch's only slot; x was picked for the batch and then displaced, so it is
	// still in NodePriority but Waiting.
	running := newNode("y", v1alpha1.StatusInProgress)
	g.Expect(running.Upsert(v1alpha1.PackageRef{Name: "beta", Version: "1.0.0"}, "agentless",
		v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
	displaced := newNode("x", v1alpha1.StatusWaiting)
	skyhookNodes := &skyhookNodes{
		skyhook:      wrapper.NewSkyhookWrapper(skyhook),
		nodes:        []wrapper.SkyhookNode{running, displaced},
		compartments: make(map[string]*wrapper.Compartment),
	}
	skyhookNodes.AddCompartment(v1alpha1.DefaultCompartmentName, compartment)
	skyhookNodes.skyhook.Status.NodePriority = map[string]metav1.Time{"x": metav1.Now(), "y": metav1.Now()}
	g.Expect(compartment.GetNodesForNextBatch(nil)).To(HaveLen(1))

	skyhook.Spec.Packages["alpha"] = v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.6"},
		Image:      "agentless",
	}
	_, err := HandleVersionChange(skyhookNodes)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(running.Status()).To(Equal(v1alpha1.StatusInProgress))
	g.Expect(displaced.Status()).To(Equal(v1alpha1.StatusWaiting))
	g.Expect(compartment.GetNodesForNextBatch(nil)).To(HaveLen(1))
}

func TestHandleVersionChangeResetSurvivesSaveFailures(t *testing.T) {
	for _, failure := range []string{"nodewright-status", "node-patch", "node-status"} {
		t.Run(failure, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			nw := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "upgrade-save-failure"},
				Spec: v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{
					"alpha": {PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.6"}, Image: "agentless"},
				}},
				Status: v1alpha1.NodeWrightStatus{CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					v1alpha1.DefaultCompartmentName: {BatchState: &v1alpha1.BatchProcessingState{
						CurrentBatch: 5, ConsecutiveFailures: 2, ShouldStop: true,
					}},
				}},
			}
			node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}, nw)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(node.Upsert(v1alpha1.PackageRef{Name: "alpha", Version: "1.2.5"}, "agentless",
				v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
			node.SetStatus(v1alpha1.StatusComplete)
			scheme := runtime.NewScheme()
			g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
			g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
			injected := errors.New("injected save failure")
			fail := true
			c := newFakeClientBuilder().WithScheme(scheme).WithObjects(nw.DeepCopy(), node.GetNode().DeepCopy()).
				WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, options ...client.PatchOption) error {
						if fail && failure == "node-patch" {
							return injected
						}
						return c.Patch(ctx, obj, patch, options...)
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
						_, isNodeWright := obj.(*v1alpha1.NodeWright)
						if fail && ((failure == "nodewright-status" && isNodeWright) || (failure == "node-status" && !isNodeWright)) {
							return injected
						}
						return c.SubResource(subresource).Patch(ctx, obj, patch, options...)
					},
				}).Build()
			r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), mergeTestOpts())
			g.Expect(err).NotTo(HaveOccurred())
			policy := &v1alpha1.DeploymentPolicy{Spec: v1alpha1.DeploymentPolicySpec{ResetBatchStateOnCompletion: ptr(true)}}
			load := func() (*clusterState, *skyhookNodes) {
				storedNW := &v1alpha1.NodeWright{}
				storedNode := &corev1.Node{}
				g.Expect(c.Get(ctx, client.ObjectKey{Name: nw.Name}, storedNW)).To(Succeed())
				g.Expect(c.Get(ctx, client.ObjectKey{Name: "worker"}, storedNode)).To(Succeed())
				wrapped, err := wrapper.NewSkyhookNode(storedNode, storedNW)
				g.Expect(err).NotTo(HaveOccurred())
				cs := &clusterState{tracker: ObjectTracker{objects: make(map[string]client.Object)}}
				cs.tracker.Track(storedNW.DeepCopy())
				cs.tracker.Track(storedNode.DeepCopy())
				return cs, &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(storedNW), nodes: []wrapper.SkyhookNode{wrapped}, deploymentPolicy: policy}
			}
			cs, pass := load()
			_, err = HandleVersionChange(pass)
			g.Expect(err).NotTo(HaveOccurred())
			_, errs := r.SaveNodesAndSkyhook(ctx, cs, pass)
			g.Expect(errs).NotTo(BeEmpty())
			// Reconstruct the next pass from the API, discarding every in-memory change.
			cs, pass = load()
			if failure == "nodewright-status" {
				_, found := pass.nodes[0].PackageStatus("alpha|1.2.6")
				g.Expect(found).To(BeFalse(), "a failed reset must not persist upgrade markers")
			} else {
				g.Expect(pass.skyhook.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState.ShouldStop).To(BeFalse())
			}
			fail = false
			_, err = HandleVersionChange(pass)
			g.Expect(err).NotTo(HaveOccurred())
			_, errs = r.SaveNodesAndSkyhook(ctx, cs, pass)
			g.Expect(errs).To(BeEmpty())
			_, pass = load()
			g.Expect(pass.skyhook.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState.ShouldStop).To(BeFalse())
			_, found := pass.nodes[0].PackageStatus("alpha|1.2.6")
			g.Expect(found).To(BeTrue())
		})
	}
}

// A node keeps its old package entry until its upgrade Job completes, so HandleVersionChange
// sees the bump again on every pass. Only the pass that records the upgrade may reset the batch
// state; resetting on later passes would restart a linear policy's batch sizes and the failure
// count every reconcile.
func TestHandleVersionChangeResetsBatchStateOnce(t *testing.T) {
	g := NewWithT(t)

	skyhook := &v1alpha1.NodeWright{
		ObjectMeta: metav1.ObjectMeta{Name: "rt-upgrade"},
		Spec: v1alpha1.NodeWrightSpec{
			Packages: v1alpha1.Packages{
				"alpha": v1alpha1.Package{
					PackageRef: v1alpha1.PackageRef{Name: "alpha", Version: "1.2.6"},
					Image:      "agentless",
				},
			},
		},
		Status: v1alpha1.NodeWrightStatus{
			CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
				v1alpha1.DefaultCompartmentName: {
					BatchState: &v1alpha1.BatchProcessingState{CurrentBatch: 5, CompletedNodes: 10},
				},
			},
		},
	}
	nodes := []wrapper.SkyhookNode{}
	for _, name := range []string{"worker", "worker2"} {
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, skyhook)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(node.Upsert(v1alpha1.PackageRef{Name: "alpha", Version: "1.2.5"}, "agentless",
			v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		node.SetStatus(v1alpha1.StatusComplete)
		nodes = append(nodes, node)
	}
	skyhookNodes := &skyhookNodes{
		skyhook: wrapper.NewSkyhookWrapper(skyhook),
		nodes:   nodes,
		deploymentPolicy: &v1alpha1.DeploymentPolicy{
			Spec: v1alpha1.DeploymentPolicySpec{ResetBatchStateOnCompletion: ptr(true)},
		},
	}
	batchState := func() *v1alpha1.BatchProcessingState {
		return skyhookNodes.skyhook.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState
	}

	// The pass that records the bump resets the batch state.
	_, err := HandleVersionChange(skyhookNodes)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(batchState().CurrentBatch).To(Equal(1))
	g.Expect(batchState().CompletedNodes).To(Equal(0))

	// The rollout moves on: two batches done, one failure.
	skyhookNodes.skyhook.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName] = v1alpha1.CompartmentStatus{
		BatchState: &v1alpha1.BatchProcessingState{CurrentBatch: 3, CompletedNodes: 1, ConsecutiveFailures: 1},
	}

	// Both nodes still hold their 1.2.5 entries, but nothing new is recorded, so nothing resets.
	_, err = HandleVersionChange(skyhookNodes)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(batchState().CurrentBatch).To(Equal(3))
	g.Expect(batchState().CompletedNodes).To(Equal(1))
	g.Expect(batchState().ConsecutiveFailures).To(Equal(1))
}

func TestHandleVersionChangeAutoReset(t *testing.T) {
	g := NewWithT(t)

	t.Run("should reset batch state when version change detected with config enabled", func(t *testing.T) {
		// Create a skyhook with batch state and an old package version
		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
					ResetBatchStateOnCompletion: ptr(true),
				},
				Packages: v1alpha1.Packages{
					"test-package": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{
							Name:    "test-package",
							Version: "v2.0.0", // New version
						},
						Image: "test-image",
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"compartment-1": {
						BatchState: &v1alpha1.BatchProcessingState{
							CurrentBatch:        5,
							ConsecutiveFailures: 2,
							CompletedNodes:      10,
							FailedNodes:         1,
							LastBatchSize:       3,
							LastBatchFailed:     true,
						},
					},
				},
			},
		}

		deploymentPolicy := &v1alpha1.DeploymentPolicy{
			Spec: v1alpha1.DeploymentPolicySpec{
				ResetBatchStateOnCompletion: ptr(true),
			},
		}

		// Create a mock node with old package version
		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"test-package|v1.0.0": v1alpha1.PackageStatus{
				Name:    "test-package",
				Version: "v1.0.0", // Old version
				Image:   "test-image",
				Stage:   v1alpha1.StageConfig,
				State:   v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().Upsert(v1alpha1.PackageRef{Name: "test-package", Version: "v2.0.0"}, "test-image", v1alpha1.StateInProgress, v1alpha1.StageUpgrade, int32(0), "").Return(nil).Once()
		node.EXPECT().PackageStatus("test-package|v2.0.0").Return(nil, false).Once()
		node.EXPECT().Status().Return(v1alpha1.StatusComplete).Maybe()
		node.EXPECT().SetStatus(v1alpha1.StatusWaiting).Maybe()

		skyhookNodes := &skyhookNodes{
			skyhook:          wrapper.NewSkyhookWrapper(skyhook),
			nodes:            []wrapper.SkyhookNode{node},
			deploymentPolicy: deploymentPolicy,
		}

		// Call HandleVersionChange
		_, err := HandleVersionChange(skyhookNodes)
		g.Expect(err).To(BeNil())

		// Verify batch state was reset
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState).NotTo(BeNil())
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(1))
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.ConsecutiveFailures).To(Equal(0))
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(0))
		g.Expect(skyhookNodes.skyhook.Updated).To(BeTrue())
	})

	t.Run("should not reset batch state when config is disabled", func(t *testing.T) {
		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
					ResetBatchStateOnCompletion: ptr(false),
				},
				Packages: v1alpha1.Packages{
					"test-package": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{
							Name:    "test-package",
							Version: "v2.0.0",
						},
						Image: "test-image",
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"compartment-1": {
						BatchState: &v1alpha1.BatchProcessingState{
							CurrentBatch:   5,
							CompletedNodes: 10,
						},
					},
				},
			},
		}

		deploymentPolicy := &v1alpha1.DeploymentPolicy{
			Spec: v1alpha1.DeploymentPolicySpec{
				ResetBatchStateOnCompletion: ptr(true),
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"test-package|v1.0.0": v1alpha1.PackageStatus{
				Name:    "test-package",
				Version: "v1.0.0",
				Image:   "test-image",
				Stage:   v1alpha1.StageConfig,
				State:   v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().Upsert(v1alpha1.PackageRef{Name: "test-package", Version: "v2.0.0"}, "test-image", v1alpha1.StateInProgress, v1alpha1.StageUpgrade, int32(0), "").Return(nil).Maybe()
		node.EXPECT().PackageStatus("test-package|v2.0.0").Return(&v1alpha1.PackageStatus{Stage: v1alpha1.StageUpgrade}, true).Once()
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress).Maybe()

		skyhookNodes := &skyhookNodes{
			skyhook:          wrapper.NewSkyhookWrapper(skyhook),
			nodes:            []wrapper.SkyhookNode{node},
			deploymentPolicy: deploymentPolicy,
		}

		_, err := HandleVersionChange(skyhookNodes)
		g.Expect(err).To(BeNil())

		// Verify batch state was NOT reset (config disabled)
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(5))
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(10))
	})

	t.Run("should not reset when no version changes detected", func(t *testing.T) {
		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
					ResetBatchStateOnCompletion: ptr(true),
				},
				Packages: v1alpha1.Packages{
					"test-package": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{
							Name:    "test-package",
							Version: "v1.0.0", // Same version
						},
						Image: "test-image",
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"compartment-1": {
						BatchState: &v1alpha1.BatchProcessingState{
							CurrentBatch:   5,
							CompletedNodes: 10,
						},
					},
				},
			},
		}

		deploymentPolicy := &v1alpha1.DeploymentPolicy{
			Spec: v1alpha1.DeploymentPolicySpec{
				ResetBatchStateOnCompletion: ptr(true),
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"test-package|v1.0.0": v1alpha1.PackageStatus{
				Name:    "test-package",
				Version: "v1.0.0", // Same version
				Image:   "test-image",
				Stage:   v1alpha1.StageConfig,
				State:   v1alpha1.StateComplete,
			},
		}, nil)

		skyhookNodes := &skyhookNodes{
			skyhook:          wrapper.NewSkyhookWrapper(skyhook),
			nodes:            []wrapper.SkyhookNode{node},
			deploymentPolicy: deploymentPolicy,
		}

		_, err := HandleVersionChange(skyhookNodes)
		g.Expect(err).To(BeNil())

		// Verify batch state was NOT reset (no version change)
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(5))
		g.Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(10))
	})
}

func TestHandleUninstallRequests(t *testing.T) {
	t.Run("should trigger uninstall for package at complete install stage", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						ConfigMap:  map[string]string{"install.sh": "echo hi"},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUninstall, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].Name).To(Equal("my-pkg"))
		// Verify the returned package has full config (not a synthetic package)
		g.Expect(result[0].ConfigMap).To(HaveKey("install.sh"))
	})

	t.Run("should skip package absent from node state (already uninstalled)", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{}, nil) // package not in state

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

	t.Run("should skip package with IsUninstalling false", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

	t.Run("should return full package with ConfigMap/Env/Resources", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						ConfigMap:  map[string]string{"uninstall.sh": "echo bye"},
						Env:        []corev1.EnvVar{{Name: "MY_VAR", Value: "hello"}},
						Resources: &v1alpha1.ResourceRequirements{
							CPURequest: resource.MustParse("100m"),
						},
						Uninstall: &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUninstall, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].ConfigMap).To(HaveKeyWithValue("uninstall.sh", "echo bye"))
		g.Expect(result[0].Env).To(HaveLen(1))
		g.Expect(result[0].Resources).ToNot(BeNil())
	})

	t.Run("should trigger uninstall for PostInterrupt/Complete package (bug #1 regression)", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StagePostInterrupt, State: v1alpha1.StateComplete,
			},
		}, nil)
		// Expect uninstall trigger, NOT RemoveState
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUninstall, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].Name).To(Equal("my-pkg"))
	})

	t.Run("should not trigger uninstall for StageInterrupt/InProgress (install mid-interrupt)", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageInterrupt, State: v1alpha1.StateInProgress,
			},
		}, nil)
		// No Upsert, no RemoveState — must wait for install interrupt to finish

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

	t.Run("should cleanup StageUninstallInterrupt/Complete", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstallInterrupt, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().RemoveState(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

	t.Run("should cleanup StageUninstallInterrupt/Complete even when apply=false (cancel-strand)", func(t *testing.T) {
		g := NewWithT(t)

		// User flipped apply back to false AFTER interrupt completed.
		// Must still RemoveState — otherwise the node state is stranded.
		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false}, // cancelled
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstallInterrupt, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().RemoveState(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})
}

func TestHandleVersionChange_WI3(t *testing.T) {
	t.Run("should preserve node state for package removed from spec with enabled=false", func(t *testing.T) {
		g := NewWithT(t)

		// D2 semantics: when an enabled=false package is removed from spec,
		// its node-state entry stays so the user can see the package's files
		// are still on the node (no uninstall.sh was ever run). The operator
		// stops tracking it; only config-update status is cleaned.
		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					// "removed-pkg" is NOT in spec
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				ConfigUpdates: map[string][]string{
					"removed-pkg": {"key1"},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"removed-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "removed-pkg", Version: "1.0.0", Image: "old-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		// No RemoveState, no SetStatus expected — operator leaves the entry alone.

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleVersionChange(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
		// Config updates for the removed package are still cleaned up.
		g.Expect(sn.skyhook.Status.ConfigUpdates).ToNot(HaveKey("removed-pkg"))
	})

	t.Run("should skip IsUninstalling packages", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		// No Upsert/RemoveState/SetStatus expected — package should be skipped

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleVersionChange(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

}

func TestHandleCompletePod_WI4(t *testing.T) {
	t.Run("should RemoveState and zero metrics for explicit uninstall", func(t *testing.T) {
		g := NewWithT(t)

		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		mockDAL := dalMock.NewMockDAL(t)
		mockDAL.EXPECT().GetSkyhook(context.Background(), "test-skyhook").Return(skyhookCR, nil)

		mockNode := wrapperMock.NewMockSkyhookNodeOnly(t)
		mockNode.EXPECT().RemoveState(v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}).Return(nil)

		r := &JobReconciler{dal: mockDAL}
		packagePtr := &PackageSkyhook{
			PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
			Skyhook:    "test-skyhook",
			Stage:      v1alpha1.StageUninstall,
			Image:      "my-image",
		}

		updated, err := r.HandleCompletePod(context.Background(), mockNode, packagePtr, "apply")
		g.Expect(err).To(BeNil())
		g.Expect(updated).To(BeTrue())
	})

	t.Run("should transition to StageUninstallInterrupt for explicit uninstall with interrupt", func(t *testing.T) {
		g := NewWithT(t)

		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		mockDAL := dalMock.NewMockDAL(t)
		mockDAL.EXPECT().GetSkyhook(context.Background(), "test-skyhook").Return(skyhookCR, nil)

		mockNode := wrapperMock.NewMockSkyhookNodeOnly(t)
		// With interrupt configured, should advance to StageUninstallInterrupt/InProgress
		// (NOT call RemoveState, NOT set StageUninstall/Complete).
		mockNode.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUninstallInterrupt, int32(0), "",
		).Return(nil)

		r := &JobReconciler{dal: mockDAL}
		packagePtr := &PackageSkyhook{
			PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
			Skyhook:    "test-skyhook",
			Stage:      v1alpha1.StageUninstall,
			Image:      "my-image",
		}

		updated, err := r.HandleCompletePod(context.Background(), mockNode, packagePtr, "apply")
		g.Expect(err).To(BeNil())
		g.Expect(updated).To(BeTrue())
	})

	t.Run("should RemoveState defensively when completing pod's version differs from spec", func(t *testing.T) {
		g := NewWithT(t)

		// Spec has v2.0.0, but a pod completes at v1.0.0 (version mismatch — shouldn't
		// happen under new webhook rules, but HandleCompletePod guards defensively).
		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "2.0.0"},
						Image:      "my-image-v2",
					},
				},
			},
		}

		mockDAL := dalMock.NewMockDAL(t)
		mockDAL.EXPECT().GetSkyhook(context.Background(), "test-skyhook").Return(skyhookCR, nil)

		mockNode := wrapperMock.NewMockSkyhookNodeOnly(t)
		// Defensive cleanup: RemoveState the old-version ref. No Upsert.
		mockNode.EXPECT().RemoveState(v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}).Return(nil)

		r := &JobReconciler{dal: mockDAL}
		packagePtr := &PackageSkyhook{
			PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
			Skyhook:    "test-skyhook",
			Stage:      v1alpha1.StageUninstall,
			Image:      "my-image",
		}

		updated, err := r.HandleCompletePod(context.Background(), mockNode, packagePtr, "apply")
		g.Expect(err).To(BeNil())
		g.Expect(updated).To(BeTrue())
	})

	t.Run("should RemoveState when package removed from spec", func(t *testing.T) {
		g := NewWithT(t)

		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					// my-pkg NOT in spec
				},
			},
		}

		mockDAL := dalMock.NewMockDAL(t)
		mockDAL.EXPECT().GetSkyhook(context.Background(), "test-skyhook").Return(skyhookCR, nil)

		mockNode := wrapperMock.NewMockSkyhookNodeOnly(t)
		mockNode.EXPECT().RemoveState(v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}).Return(nil)

		r := &JobReconciler{dal: mockDAL}
		packagePtr := &PackageSkyhook{
			PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
			Skyhook:    "test-skyhook",
			Stage:      v1alpha1.StageUninstall,
			Image:      "my-image",
		}

		updated, err := r.HandleCompletePod(context.Background(), mockNode, packagePtr, "apply")
		g.Expect(err).To(BeNil())
		g.Expect(updated).To(BeTrue())
	})
}

func TestHandleCancelledUninstalls(t *testing.T) {
	t.Run("should reset InProgress uninstall to StageApply", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false}, // cancelled
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
		}, nil)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageApply, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		err := HandleCancelledUninstalls(sn)
		g.Expect(err).To(BeNil())
	})

	t.Run("should reset Erroring uninstall to StageApply", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false}, // cancelled
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateErroring,
			},
		}, nil)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageApply, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		err := HandleCancelledUninstalls(sn)
		g.Expect(err).To(BeNil())
	})

	t.Run("should skip active uninstall", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true}, // still active
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
		}, nil)
		// No Upsert/SetStatus expected — package should be skipped

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		err := HandleCancelledUninstalls(sn)
		g.Expect(err).To(BeNil())
	})

	t.Run("should not cancel finalizer-driven uninstall during CR deletion", func(t *testing.T) {
		g := NewWithT(t)

		now := metav1.Now()
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				DeletionTimestamp: &now, // CR is being deleted
			},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false}, // apply=false but CR deleting
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
		}, nil)
		// No Upsert expected — should NOT cancel during deletion

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		err := HandleCancelledUninstalls(sn)
		g.Expect(err).To(BeNil())
	})
}

func TestHandleUninstallRequests_FinalizerPath(t *testing.T) {
	t.Run("should trigger uninstall for enabled package during CR deletion even with apply=false", func(t *testing.T) {
		g := NewWithT(t)

		now := metav1.Now()
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				DeletionTimestamp: &now,
			},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUninstall, int32(0), "",
		).Return(nil)
		node.EXPECT().SetStatus(v1alpha1.StatusInProgress)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].Name).To(Equal("my-pkg"))
	})
}

func TestHandleUninstallRequests_InstallCompleteGuard(t *testing.T) {
	t.Run("should not trigger uninstall for package still installing", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageApply, State: v1alpha1.StateInProgress, // still installing
			},
		}, nil)
		// No Upsert expected — package should be skipped (not yet complete)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleUninstallRequests(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})
}

func TestFilterUninstallForNode(t *testing.T) {
	pkgP := &v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "pkg-p", Version: "1.0.0"},
		Image:      "img",
		Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
	}
	pkgQ := &v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "pkg-q", Version: "2.0.0"},
		Image:      "img",
		Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
	}
	presentP := v1alpha1.PackageStatus{
		Name: "pkg-p", Version: "1.0.0", Image: "img",
		Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
	}
	presentQ := v1alpha1.PackageStatus{
		Name: "pkg-q", Version: "2.0.0", Image: "img",
		Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
	}

	t.Run("empty input returns empty", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(filterUninstallForNode(nil, v1alpha1.NodeState{})).To(BeEmpty())
		g.Expect(filterUninstallForNode([]*v1alpha1.Package{}, v1alpha1.NodeState{"pkg-p|1.0.0": presentP})).To(BeEmpty())
	})

	t.Run("package present in nodeState is kept", func(t *testing.T) {
		g := NewWithT(t)
		state := v1alpha1.NodeState{"pkg-p|1.0.0": presentP}
		result := filterUninstallForNode([]*v1alpha1.Package{pkgP}, state)
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].Name).To(Equal("pkg-p"))
	})

	t.Run("package absent from nodeState is dropped (bug scenario)", func(t *testing.T) {
		// Guards against the multi-node-staggered-uninstall bug:
		// HandleUninstallRequests builds toUninstall globally across all of
		// a Skyhook's nodes, so a package pending uninstall on node B can
		// land in the list even though node A already has it absent.
		// Without this filter, prepending toUninstall to node A's toRun
		// would feed ApplyPackage a package-not-in-state, which falls
		// through to StageApply and re-installs a package the user
		// explicitly uninstalled.
		g := NewWithT(t)
		state := v1alpha1.NodeState{} // node A — already uninstalled
		result := filterUninstallForNode([]*v1alpha1.Package{pkgP}, state)
		g.Expect(result).To(BeEmpty())
	})

	t.Run("mixed: present kept, absent dropped, order preserved", func(t *testing.T) {
		g := NewWithT(t)
		state := v1alpha1.NodeState{"pkg-q|2.0.0": presentQ} // only Q present
		result := filterUninstallForNode([]*v1alpha1.Package{pkgP, pkgQ}, state)
		g.Expect(result).To(HaveLen(1))
		g.Expect(result[0].Name).To(Equal("pkg-q"))
	})

	t.Run("version mismatch treated as absent", func(t *testing.T) {
		// GetUniqueName keys on name+version. A stale state entry for a
		// different version of the same package is a cache miss here, so
		// the uninstall entry is dropped (no install pod will be spawned
		// for the stale version either).
		g := NewWithT(t)
		state := v1alpha1.NodeState{
			"pkg-p|0.9.0": v1alpha1.PackageStatus{Name: "pkg-p", Version: "0.9.0", Image: "img"},
		}
		result := filterUninstallForNode([]*v1alpha1.Package{pkgP}, state)
		g.Expect(result).To(BeEmpty())
	})
}

func TestShouldSkipApplyForUninstall(t *testing.T) {
	pkgExplicitApply := &v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
		Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
	}
	pkgEnabledOnly := &v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
		Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
	}
	pkgDisabled := &v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
		Uninstall:  &v1alpha1.Uninstall{Enabled: false},
	}
	inCycle := v1alpha1.NodeState{
		"pkg|1.0.0": v1alpha1.PackageStatus{
			Name: "pkg", Version: "1.0.0",
			Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
		},
	}
	complete := v1alpha1.NodeState{
		"pkg|1.0.0": v1alpha1.PackageStatus{
			Name: "pkg", Version: "1.0.0",
			Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
		},
	}
	empty := v1alpha1.NodeState{}

	t.Run("skip: uninstall cycle in progress", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgExplicitApply, inCycle, false)).To(BeTrue())
	})

	t.Run("skip: explicit uninstall completed (apply=true, absent)", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgExplicitApply, empty, false)).To(BeTrue())
	})

	t.Run("skip: finalizer uninstall completed (apply=false, CR deleting, absent)", func(t *testing.T) {
		// Guards against the reinstall loop: CR is being deleted, the
		// finalizer drove uninstall to completion on this node, and the
		// package's spec Apply is still false. IsUninstalling() is false
		// here, so the old pre-gate predicate missed this and
		// ApplyPackage re-installed the package on the next reconcile.
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgEnabledOnly, empty, true)).To(BeTrue())
	})

	t.Run("allow: never-installed enabled package, CR not being deleted", func(t *testing.T) {
		// This is the "too broad" hazard of the original finding: an
		// uninstall-enabled package that has never been installed looks
		// absent. Without the beingDeleted gate we'd never install it.
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgEnabledOnly, empty, false)).To(BeFalse())
	})

	t.Run("allow: installed and complete, no uninstall requested", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgEnabledOnly, complete, false)).To(BeFalse())
	})

	t.Run("allow: disabled package absent — ordinary first-install path", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(shouldSkipApplyForUninstall(pkgDisabled, empty, true)).To(BeFalse())
	})
}

func TestUpdateBlockedCondition(t *testing.T) {
	const dependentPkgName = "pkg-b"
	blockedCondType := wrapper.SkyhookConditionBlocked

	// assertBlocked fails if Blocked isn't set and returns its Message otherwise.
	assertBlocked := func(g *WithT, sn *skyhookNodes) string {
		for _, c := range sn.skyhook.Status.Conditions {
			if c.Type == blockedCondType {
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(c.Reason).To(Equal("DependencyUninstalled"))
				return c.Message
			}
		}
		g.Fail("expected Blocked condition to be set")
		return ""
	}
	assertNotBlocked := func(g *WithT, sn *skyhookNodes) {
		for _, c := range sn.skyhook.Status.Conditions {
			g.Expect(c.Type).ToNot(Equal(blockedCondType))
		}
	}
	matchesPkgB := func(p v1alpha1.Package) bool { return p.Name == dependentPkgName }

	t.Run("set: dep in uninstall cycle, dependent has pending work", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"dep-a|1.0.0": v1alpha1.PackageStatus{
				Name: "dep-a", Version: "1.0.0", Image: "img-a",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
			// pkg-b still at StageApply/InProgress — not complete, has work to do.
			"pkg-b|2.0.0": v1alpha1.PackageStatus{
				Name: dependentPkgName, Version: "2.0.0", Image: "img-b",
				Stage: v1alpha1.StageApply, State: v1alpha1.StateInProgress,
			},
		}, nil)
		node.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		msg := assertBlocked(g, sn)
		g.Expect(msg).To(ContainSubstring("pkg-b is blocked"))
		g.Expect(msg).To(ContainSubstring("is being uninstalled"))
	})

	t.Run("set: dep uninstall completed (absent + IsUninstalling), dependent not complete", func(t *testing.T) {
		// After dep-a's uninstall pod finishes, dep-a is absent from nodeState
		// but IsUninstalling (spec still has apply=true). pkg-b is now permanently
		// blocked until the user cancels/re-installs dep-a — and since pkg-b isn't
		// complete, the Skyhook is still in_progress and Blocked must persist.
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		// dep-a absent from nodeState. pkg-b never installed.
		node.EXPECT().State().Return(v1alpha1.NodeState{}, nil)
		node.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		msg := assertBlocked(g, sn)
		g.Expect(msg).To(ContainSubstring("pkg-b is blocked"))
		g.Expect(msg).To(ContainSubstring("has been uninstalled"))
	})

	t.Run("clear: dep uninstalling but dependent is already complete on all nodes", func(t *testing.T) {
		// Per the rule "Blocked only when the Skyhook would otherwise be
		// in_progress": if pkg-b was installed before dep-a's uninstall started
		// and is now sitting at complete, there is no in-flight work that the
		// broken dep blocks. The Skyhook's in_progress status comes from dep-a
		// itself, not from pkg-b — don't double-signal via Blocked.
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				Conditions: []metav1.Condition{
					{Type: blockedCondType, Status: metav1.ConditionTrue},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"dep-a|1.0.0": v1alpha1.PackageStatus{
				Name: "dep-a", Version: "1.0.0", Image: "img-a",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
			"pkg-b|2.0.0": v1alpha1.PackageStatus{
				Name: dependentPkgName, Version: "2.0.0", Image: "img-b",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(true)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		assertNotBlocked(g, sn)
	})

	t.Run("clear: dep uninstall completed and dependent is complete on all nodes", func(t *testing.T) {
		// Post-uninstall, pkg-b is still complete from before. Per D2 the
		// Skyhook is complete (dep-a excluded as "uninstalled"). Don't raise
		// Blocked — there's no in-progress work to be blocked.
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"pkg-b|2.0.0": v1alpha1.PackageStatus{
				Name: dependentPkgName, Version: "2.0.0", Image: "img-b",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(true)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		assertNotBlocked(g, sn)
	})

	t.Run("clear: no dependencies are gone", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				Conditions: []metav1.Condition{
					{Type: blockedCondType, Status: metav1.ConditionTrue},
				},
			},
		}

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		assertNotBlocked(g, sn)
	})

	// duringDeletion is dep-a being uninstalled by the NodeWright's deletion, which leaves
	// uninstall.apply false but uninstalls every package with uninstall.enabled, alongside a
	// dependent pkg-b at dependentStage. Nothing is complete; which packages get asked depends on
	// which are exempt.
	duringDeletion := func(t *testing.T, dependentUninstall *v1alpha1.Uninstall, dependentStage v1alpha1.Stage) *skyhookNodes {
		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"dep-a|1.0.0": v1alpha1.PackageStatus{
				Name: "dep-a", Version: "1.0.0", Image: "img-a",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
			"pkg-b|2.0.0": v1alpha1.PackageStatus{
				Name: dependentPkgName, Version: "2.0.0", Image: "img-b",
				Stage: dependentStage, State: v1alpha1.StateInProgress,
			},
		}, nil)
		node.EXPECT().IsPackageComplete(mock.Anything).Return(false).Maybe()

		return &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: ptr(metav1.Now())},
				Spec: v1alpha1.NodeWrightSpec{
					Packages: v1alpha1.Packages{
						"dep-a": v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
							Image:      "img-a",
							Uninstall:  &v1alpha1.Uninstall{Enabled: true},
						},
						dependentPkgName: v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
							Image:      "img-b",
							Uninstall:  dependentUninstall,
							DependsOn:  map[string]string{"dep-a": "1.0.0"},
						},
					},
				},
			}),
			nodes: []wrapper.SkyhookNode{node},
		}
	}

	t.Run("clear: NodeWright deletion is uninstalling the dependent too", func(t *testing.T) {
		g := NewWithT(t)
		sn := duringDeletion(t, &v1alpha1.Uninstall{Enabled: true}, v1alpha1.StageUninstall)

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		assertNotBlocked(g, sn)
	})

	t.Run("set: NodeWright deletion is uninstalling the dep but not the dependent", func(t *testing.T) {
		g := NewWithT(t)
		sn := duringDeletion(t, nil, v1alpha1.StageApply)

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		msg := assertBlocked(g, sn)
		g.Expect(msg).To(ContainSubstring("pkg-b is blocked"))
		g.Expect(msg).To(ContainSubstring("is being uninstalled"))
	})

	t.Run("tolerant: skip nodes whose State() errors, do not short-circuit", func(t *testing.T) {
		// A malformed nodeState annotation on one node must not abort the
		// per-Skyhook reconcile loop — that would make HandleFinalizer's
		// own malformed-state branch unreachable and drop its deletion-
		// specific DeletionBlocked condition. UpdateNodeStateMalformedCondition
		// surfaces the parse failure separately.
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
		}

		badNode := wrapperMock.NewMockSkyhookNode(t)
		badNode.EXPECT().State().Return(nil, fmt.Errorf("unmarshal: unexpected end of JSON input"))

		goodNode := wrapperMock.NewMockSkyhookNode(t)
		goodNode.EXPECT().State().Return(v1alpha1.NodeState{
			"dep-a|1.0.0": v1alpha1.PackageStatus{
				Name: "dep-a", Version: "1.0.0", Image: "img-a",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
		}, nil)
		// isPackageCompleteOnAllNodes short-circuits on the first false;
		// we don't care which node is probed first. Use .Maybe() on both.
		goodNode.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false).Maybe()
		badNode.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false).Maybe()

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{badNode, goodNode},
		}

		// No error returned.
		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())

		// Good node's in-cycle observation is surfaced even though the other
		// node is malformed.
		msg := assertBlocked(g, sn)
		g.Expect(msg).To(ContainSubstring("is being uninstalled"))
	})

	t.Run("tolerant: unreadable node blocks 'done' determination (no premature cleared condition)", func(t *testing.T) {
		// One node is malformed, the other shows dep-a absent with IsUninstalling.
		// Without the unreadable guard we'd (wrongly) flag dep-a as "done" and
		// emit a "has been uninstalled" message. With the guard we cannot rule
		// out the unreadable node still having dep-a, so neither inCycle nor
		// done fires — the Blocked condition stays clear and the malformed
		// signal is left to NodeStateMalformed alone.
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"dep-a": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "dep-a", Version: "1.0.0"},
						Image:      "img-a",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
					dependentPkgName: v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: dependentPkgName, Version: "2.0.0"},
						Image:      "img-b",
						DependsOn:  map[string]string{"dep-a": "1.0.0"},
					},
				},
			},
		}

		badNode := wrapperMock.NewMockSkyhookNode(t)
		badNode.EXPECT().State().Return(nil, fmt.Errorf("unmarshal: unexpected end of JSON input"))

		goodNode := wrapperMock.NewMockSkyhookNode(t)
		goodNode.EXPECT().State().Return(v1alpha1.NodeState{}, nil) // dep-a absent
		// pkg-b is not complete on either node — isPackageCompleteOnAllNodes
		// will short-circuit the first time it sees false, so we only need a
		// single expectation for whichever runs first. Use .Maybe() for both.
		goodNode.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false).Maybe()
		badNode.EXPECT().IsPackageComplete(mock.MatchedBy(matchesPkgB)).Return(false).Maybe()

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{badNode, goodNode},
		}

		g.Expect(sn.UpdateBlockedCondition()).To(Succeed())
		assertNotBlocked(g, sn)
	})
}

func TestUpdateNodeStateMalformedCondition(t *testing.T) {
	condType := wrapper.SkyhookConditionNodeStateMalformed

	// findCondition returns the NodeStateMalformed condition or nil.
	findCondition := func(sn *skyhookNodes) *metav1.Condition {
		for i, c := range sn.skyhook.Status.Conditions {
			if c.Type == condType {
				return &sn.skyhook.Status.Conditions[i]
			}
		}
		return nil
	}

	// makeBadNode produces a mock node whose State() returns a parse error.
	makeBadNode := func(t *testing.T, name string) wrapper.SkyhookNode {
		n := wrapperMock.NewMockSkyhookNode(t)
		n.EXPECT().GetNode().Return(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}).Maybe()
		n.EXPECT().State().Return(nil, fmt.Errorf("unmarshal: unexpected end of JSON input")).Maybe()
		return n
	}

	t.Run("clears condition when no nodes are malformed", func(t *testing.T) {
		g := NewWithT(t)

		good := wrapperMock.NewMockSkyhookNode(t)
		good.EXPECT().State().Return(v1alpha1.NodeState{}, nil)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{
					Conditions: []metav1.Condition{
						{Type: condType, Status: metav1.ConditionTrue, Reason: "ParseError", Message: "stale"},
					},
				},
			}),
			nodes: []wrapper.SkyhookNode{good},
		}

		sn.UpdateNodeStateMalformedCondition()
		g.Expect(findCondition(sn)).To(BeNil())
	})

	t.Run("lists every name when count is at or below the cap", func(t *testing.T) {
		g := NewWithT(t)

		nodes := []wrapper.SkyhookNode{
			makeBadNode(t, "node-c"),
			makeBadNode(t, "node-a"),
			makeBadNode(t, "node-b"),
		}
		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{}),
			nodes:   nodes,
		}

		sn.UpdateNodeStateMalformedCondition()
		c := findCondition(sn)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(c.Reason).To(Equal("ParseError"))
		// All names listed, sorted, no "and N more" suffix.
		g.Expect(c.Message).To(Equal("nodeState annotation cannot be parsed on 3 node(s): node-a, node-b, node-c"))
	})

	t.Run("caps the listed names and reports remainder when over cap", func(t *testing.T) {
		g := NewWithT(t)

		// 8 malformed nodes — over the cap of maxMalformedNodesListed (5).
		names := []string{"node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7", "node-8"}
		nodes := make([]wrapper.SkyhookNode, 0, len(names))
		for _, n := range names {
			nodes = append(nodes, makeBadNode(t, n))
		}
		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{}),
			nodes:   nodes,
		}

		sn.UpdateNodeStateMalformedCondition()
		c := findCondition(sn)
		g.Expect(c).NotTo(BeNil())
		// Total count reflects all 8 affected nodes; only the first 5 (sorted)
		// are inlined and the remainder is summarised.
		g.Expect(c.Message).To(Equal(
			"nodeState annotation cannot be parsed on 8 node(s): node-1, node-2, node-3, node-4, node-5 and 3 more"))
	})

	t.Run("listed names are shown in full even when they share a prefix", func(t *testing.T) {
		g := NewWithT(t)

		first := "ip-10-0-1-234.us-west-2.compute.internal"
		second := "ip-10-0-1-87.us-west-2.compute.internal"
		nodes := []wrapper.SkyhookNode{makeBadNode(t, first), makeBadNode(t, second)}
		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{}),
			nodes:   nodes,
		}

		sn.UpdateNodeStateMalformedCondition()
		c := findCondition(sn)
		g.Expect(c).NotTo(BeNil())
		// Both names appear in full, so the affected nodes can be told apart.
		g.Expect(c.Message).To(ContainSubstring(first))
		g.Expect(c.Message).To(ContainSubstring(second))
	})
}

func TestHasUninstallWork(t *testing.T) {
	t.Run("should return true when a package has IsUninstalling", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: true},
					},
				},
			},
		}

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{},
		}

		hasWork, err := sn.HasUninstallWork()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(hasWork).To(BeTrue())
	})

	t.Run("should return true when node has StageUninstall even with apply=false", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageUninstall, State: v1alpha1.StateInProgress,
			},
		}, nil)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		hasWork, err := sn.HasUninstallWork()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(hasWork).To(BeTrue())
	})

	t.Run("should return false when no uninstall work exists", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		hasWork, err := sn.HasUninstallWork()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(hasWork).To(BeFalse())
	})

	t.Run("should return true when CR deleting and enabled package still in node state", func(t *testing.T) {
		g := NewWithT(t)

		now := metav1.Now()
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				DeletionTimestamp: &now,
			},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		hasWork, err := sn.HasUninstallWork()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(hasWork).To(BeTrue())
	})
}

func TestHandleCompletePod_VersionComparison(t *testing.T) {
	t.Run("should RemoveState for same-version uninstall (finalizer path)", func(t *testing.T) {
		g := NewWithT(t)

		// Simulates finalizer-driven uninstall where apply=false but enabled=true
		skyhookCR := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: true, Apply: false}, // NOT IsUninstalling
					},
				},
			},
		}

		mockDAL := dalMock.NewMockDAL(t)
		mockDAL.EXPECT().GetSkyhook(context.Background(), "test-skyhook").Return(skyhookCR, nil)

		mockNode := wrapperMock.NewMockSkyhookNodeOnly(t)
		mockNode.EXPECT().RemoveState(v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"}).Return(nil)

		r := &JobReconciler{dal: mockDAL}
		packagePtr := &PackageSkyhook{
			PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
			Skyhook:    "test-skyhook",
			Stage:      v1alpha1.StageUninstall,
			Image:      "my-image",
		}

		updated, err := r.HandleCompletePod(context.Background(), mockNode, packagePtr, "apply")
		g.Expect(err).To(BeNil())
		g.Expect(updated).To(BeTrue())
	})
}

func TestHandleVersionChange_DowngradeIsNoOp(t *testing.T) {
	t.Run("downgrade with enabled=false leaves old state in node state", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "1.0.0"},
						Image:      "my-image",
						Uninstall:  &v1alpha1.Uninstall{Enabled: false, Apply: false},
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|2.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "2.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		// No Upsert, no RemoveState for old version — old state is preserved.

		sn := &skyhookNodes{
			skyhook: wrapper.NewSkyhookWrapper(skyhook),
			nodes:   []wrapper.SkyhookNode{node},
		}

		result, err := HandleVersionChange(sn)
		g.Expect(err).To(BeNil())
		g.Expect(result).To(BeEmpty())
	})

	t.Run("upgrade still triggers StageUpgrade", func(t *testing.T) {
		g := NewWithT(t)

		skyhook := &v1alpha1.NodeWright{
			Spec: v1alpha1.NodeWrightSpec{
				Packages: v1alpha1.Packages{
					"my-pkg": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "my-pkg", Version: "2.0.0"},
						Image:      "my-image",
					},
				},
			},
		}

		node := wrapperMock.NewMockSkyhookNode(t)
		node.EXPECT().State().Return(v1alpha1.NodeState{
			"my-pkg|1.0.0": v1alpha1.PackageStatus{
				Name: "my-pkg", Version: "1.0.0", Image: "my-image",
				Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
			},
		}, nil)
		node.EXPECT().PackageStatus("my-pkg|2.0.0").Return(nil, false)
		node.EXPECT().Upsert(
			v1alpha1.PackageRef{Name: "my-pkg", Version: "2.0.0"}, "my-image",
			v1alpha1.StateInProgress, v1alpha1.StageUpgrade, int32(0), "",
		).Return(nil)
		// Not InProgress, so the node waits for a batch instead of going InProgress.
		sw := wrapper.NewSkyhookWrapper(skyhook)
		node.EXPECT().Status().Return(v1alpha1.StatusComplete)
		node.EXPECT().SetStatus(v1alpha1.StatusWaiting)

		sn := &skyhookNodes{
			skyhook: sw,
			nodes:   []wrapper.SkyhookNode{node},
		}

		_, err := HandleVersionChange(sn)
		g.Expect(err).To(BeNil())
	})
}

// Reproduction for the "reapply-on-reboot loses the reboot on busy nodes" bug.
//
// On a node with high churn (many controllers writing labels/annotations/status), the
// node-state reset that TrackReboots performs on reboot detection is persisted with a full,
// optimistic-concurrency r.Update(node). That Update loses the resourceVersion race and is
// rejected, but TrackReboots advances Status.NodeBootIds BEFORE (and independent of) that
// write, so the reboot is "consumed" and never retried. The node keeps its stale "complete"
// node-state annotation, and on the next reconcile derives complete -> no reapply pod.
//
// This spec drives the real envtest apiserver so the 409 is genuine (not injected). It
// asserts on the in-memory clusterState object so the running manager (which reconciles real
// CRs asynchronously) cannot race the assertion — the manager cannot touch our Go object.
var _ = Describe("TrackReboots reapply-on-reboot on a busy node", func() {

	It("must not consume the reboot when the node-state reset write loses an optimistic-concurrency race", func() {
		const (
			skyhookName = "reboot-conflict-sh"
			nodeName    = "reboot-conflict-node"
			oldBootID   = "boot-A"
			newBootID   = "boot-B"
		)
		nodeLabel := map[string]string{"reboot-conflict-test": "yes"}

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		completeState := v1alpha1.NodeState{}
		completeState.Upsert(pkgRef, "ghcr.io/org/pkg1", v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")
		stateJSON, err := json.Marshal(completeState)
		Expect(err).ToNot(HaveOccurred())
		nodeStateKey := fmt.Sprintf("%s/nodeState_%s", v1alpha1.METADATA_PREFIX, skyhookName)
		cordonKey := fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName)

		// Real Node in the apiserver carrying the old "complete" node-state annotation plus a
		// held cordon annotation. BootID lives on the status subresource (not persisted by
		// Create); we only need it on the in-memory snapshot below for reboot detection.
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: nodeLabel,
				Annotations: map[string]string{
					nodeStateKey: string(stateJSON),
					cordonKey:    "true",
				},
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, node)
		})

		// Persist the post-reboot BootID to the Node status (as the kubelet would). This makes
		// TrackReboots see a reboot, and lets the reset Patch round-trip preserve the BootID so
		// the new boot id is recorded correctly.
		node.Status.NodeInfo.BootID = newBootID
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		// The operator's in-memory snapshot, taken at this resourceVersion; the busy-node churn
		// below advances the live Node past it.
		snapshotNode := node.DeepCopy()

		// Skyhook is kept in memory only: creating it would let the running manager reconcile
		// it asynchronously. We assert on the in-memory clusterState, which the manager cannot
		// reach, so the test stays deterministic.
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: nodeLabel},
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				NodeBootIds: map[string]string{nodeName: oldBootID},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))
		Expect(clusterState.skyhooks[0].GetNodes()).To(HaveLen(1), "node must be paired to the skyhook")

		// NOISE: simulate a busy node — a concurrent controller mutates the live Node, bumping
		// its resourceVersion. A single out-of-band write is enough: TrackReboots persists the
		// node with a full Update, which conflicts if the live object moved at all. The 409 is
		// the real apiserver's response, not an injected error, and is deterministic with no
		// sleeps or polling.
		churn := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, churn)).To(Succeed())
		churn.Labels["busy-controller"] = "wrote-here"
		Expect(k8sClient.Update(ctx, churn)).To(Succeed())

		r := &SkyhookReconciler{
			Client:   k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts:     SkyhookOperatorOptions{ReapplyOnReboot: true},
		}

		_, _, _, err = r.TrackReboots(ctx, clusterState)

		// The node-state reset must NOT fail because the live Node moved under concurrent churn.
		// A merge Patch is not resourceVersion-gated, so it lands where the old full Update lost
		// a 409. (The skyhook-status write is expected to fail here only because this test keeps
		// the Skyhook in memory; that is unrelated to the node write under test.)
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("node after reboot"),
				"the node-state reset write must not fail on a busy node")
		}

		// PRIMARY: the stale "complete" node-state annotation must be cleared on the apiserver,
		// so the package will be reapplied. On the buggy full-Update path the write is rejected
		// and this annotation survives, so this assertion fails.
		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.Annotations).ToNot(HaveKey(nodeStateKey),
			"node still carries stale complete state after a reboot on a busy node; reapply will never happen")

		// The held cordon annotation must survive the reset. Reset leaves spec.unschedulable as it
		// is, and Cordon() will not take ownership of a cordon no Skyhook holds, so without the
		// annotation the reapply's completion would never release the node.
		Expect(live.Annotations).To(HaveKeyWithValue(cordonKey, "true"),
			"cordon annotation dropped by reset; the reapply can no longer release the cordon")

		// Documents the invariant, not the red-on-old discriminator; the stale-annotation
		// assertions above are what fail on old code and pass on the fix. A boot id the status
		// write could not record is rolled back in memory, so the reboot is detected again on
		// the next pass; one that was recorded reads as the new boot id.
		sh := clusterState.skyhooks[0].GetSkyhook()
		if err != nil {
			Expect(sh.Status.NodeBootIds[nodeName]).To(Equal(oldBootID))
		} else {
			Expect(sh.Status.NodeBootIds[nodeName]).To(Equal(newBootID))
		}
	})
})

// ProcessInterrupt skipped-package promotion guards the level-triggered backstop for packages
// parked at (interrupt, skipped). Such a package lost the node's single interrupt slot to a
// higher-priority interrupt (e.g. a reboot). The pod controller promotes it when that interrupt
// pod completes, but a skipped package has no pod of its own, so if that edge is missed the main
// reconcile must still converge. Once the preempting interrupt has finished and left the runnable
// set, the skipped package becomes the chosen interrupt winner (runInterrupt=true), which is the
// signal that it is safe to promote it to complete from the reconcile loop itself.
var _ = Describe("ProcessInterrupt skipped-package promotion", func() {

	newSkippedNode := func() wrapper.SkyhookNode {
		pkg := v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "baxter", Version: "3.2.1"},
			Image:      "baxter-image",
			Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.SERVICE, Services: []string{"cron"}},
		}
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "config-skyhook"},
			Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{"baxter": pkg}},
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kind-worker"}}
		sn, err := wrapper.NewSkyhookNode(node, skyhook)
		Expect(err).NotTo(HaveOccurred())
		// Park baxter at interrupt/skipped (Upsert persists it to the annotation).
		Expect(sn.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateSkipped, v1alpha1.StageInterrupt, 0, "")).To(Succeed())
		return sn
	}

	It("promotes a skipped package once it is the interrupt winner (runInterrupt=true)", func() {
		sn := newSkippedNode()
		pkg := sn.GetSkyhook().Spec.Packages["baxter"]

		r := &SkyhookReconciler{}
		proceed, err := r.ProcessInterrupt(context.Background(), sn, &pkg, pkg.Interrupt, true, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(proceed).To(BeFalse())

		status, found := sn.PackageStatus("baxter|3.2.1")
		Expect(found).To(BeTrue())
		Expect(status.State).To(Equal(v1alpha1.StateComplete),
			"a skipped package that is now the interrupt winner must be promoted by the reconcile, not left for a pod event that never comes")
	})

	It("does NOT promote a skipped package while a higher-priority interrupt is still pending (runInterrupt=false)", func() {
		sn := newSkippedNode()
		pkg := sn.GetSkyhook().Spec.Packages["baxter"]

		r := &SkyhookReconciler{}
		proceed, err := r.ProcessInterrupt(context.Background(), sn, &pkg, pkg.Interrupt, false, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(proceed).To(BeFalse())

		status, found := sn.PackageStatus("baxter|3.2.1")
		Expect(found).To(BeTrue())
		Expect(status.State).To(Equal(v1alpha1.StateSkipped),
			"a skipped package must keep waiting while the preempting interrupt is still pending")
	})
})

var _ = Describe("TrackReboots status persistence", func() {
	It("preserves concurrent status changes while recording a reboot", func() {
		const (
			skyhookName = "status-patch-reboot-sh"
			nodeName    = "status-patch-reboot-node"
			oldBootID   = "boot-A"
			newBootID   = "boot-B"
		)
		nodeLabel := map[string]string{"status-patch-reboot-test": "yes"}

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel},
			Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: newBootID}},
		}

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: nodeLabel},
				Packages: v1alpha1.Packages{
					"pkg-one": {PackageRef: v1alpha1.PackageRef{Name: "pkg-one", Version: "1.0.0"}, Image: "ghcr.io/org/pkg-one"},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				NodeBootIds: map[string]string{nodeName: oldBootID},
			},
		}
		c := newFakeClientBuilder().WithObjects(skyhook, node).
			WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).Build()

		snapshotSkyhook := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, snapshotSkyhook)).To(Succeed())
		snapshotNode := node.DeepCopy()

		liveSkyhook := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, liveSkyhook)).To(Succeed())
		liveSkyhook.Status.Status = v1alpha1.StatusInProgress
		Expect(c.Status().Update(ctx, liveSkyhook)).To(Succeed())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*snapshotSkyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		r := &SkyhookReconciler{
			Client:   c,
			dal:      dal.New(c),
			recorder: events.NewFakeRecorder(10),
			opts:     SkyhookOperatorOptions{ReapplyOnReboot: false},
		}
		_, _, _, err = r.TrackReboots(ctx, clusterState)
		Expect(err).ToNot(HaveOccurred())

		persisted := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, persisted)).To(Succeed())
		Expect(persisted.Status.Status).To(Equal(v1alpha1.StatusInProgress))
		Expect(persisted.Status.NodeBootIds[nodeName]).To(Equal(newBootID))
	})
})

var _ = Describe("HandleMigrations status persistence", func() {
	It("preserves concurrent status changes while persisting a migration", func() {
		const (
			skyhookName = "migration-status-patch-sh"
			nodeName    = "migration-status-patch-node"
		)
		nodeLabel := map[string]string{"migration-status-patch-test": "yes"}

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel}}

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: nodeLabel},
				Packages: v1alpha1.Packages{
					"pkg-one": {PackageRef: v1alpha1.PackageRef{Name: "pkg-one", Version: "1.0.0"}, Image: "ghcr.io/org/pkg-one"},
				},
			},
		}
		c := newFakeClientBuilder().WithObjects(skyhook, node).
			WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).Build()

		snapshotSkyhook := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, snapshotSkyhook)).To(Succeed())
		snapshotNode := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, snapshotNode)).To(Succeed())

		liveSkyhook := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, liveSkyhook)).To(Succeed())
		liveSkyhook.Status.Status = v1alpha1.StatusInProgress
		Expect(c.Status().Update(ctx, liveSkyhook)).To(Succeed())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*snapshotSkyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))
		clusterState.skyhooks[0].GetSkyhook().Updated = true

		r := &SkyhookReconciler{
			Client:   c,
			dal:      dal.New(c),
			recorder: events.NewFakeRecorder(10),
			opts:     SkyhookOperatorOptions{Namespace: "default", LegacyCleanupDelay: 24 * time.Hour},
		}
		updated, err := r.HandleMigrations(ctx, clusterState)
		Expect(err).ToNot(HaveOccurred())
		Expect(updated).To(BeTrue())

		persisted := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, persisted)).To(Succeed())
		Expect(persisted.Status.Status).To(Equal(v1alpha1.StatusInProgress), "the status write must not carry the stale snapshot over a concurrent write")
		Expect(persisted.Annotations).To(HaveKeyWithValue(v1alpha1.METADATA_PREFIX+"/version", version.VERSION))
	})
})

var _ = Describe("HandleMigrations with an existing over-long NodeWright", func() {
	It("does not block reconciliation of another NodeWright", func() {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())

		legacy := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name:        strings.Repeat("a", v1alpha1.MaxNodeWrightNameLength+1),
				Generation:  1,
				Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version": version.VERSION},
			},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "legacy"}},
				Packages: v1alpha1.Packages{
					"pkg-a": {PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.0.0"}, Image: "example/a"},
				},
			},
		}
		healthy := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "healthy-neighbor",
				Generation:  1,
				Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version": version.VERSION},
			},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "healthy"}},
				Packages: v1alpha1.Packages{
					"pkg-a": {PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.0.0"}, Image: "example/a"},
				},
			},
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "healthy-node",
			Labels:      map[string]string{"pool": "healthy"},
			Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + healthy.Name: version.VERSION},
		}}

		c := newFakeClientBuilder().WithScheme(scheme).WithObjects(legacy, healthy, node).
			WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, indexPodByNodeName).
			Build()
		opts := SkyhookOperatorOptions{
			Namespace:            "default",
			MaxInterval:          10 * time.Minute,
			CopyDirRoot:          "/var/lib/skyhook",
			RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "ghcr.io/nvidia/nodewright/agent:latest",
			LegacyCleanupDelay:   24 * time.Hour,
			JobOperatorOptions: JobOperatorOptions{
				JobTTLSucceeded: time.Hour,
				JobTTLFailed:    24 * time.Hour,
				JobStageTimeout: time.Hour,
				JobBackoffLimit: 3,
			},
		}
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())

		for range 12 {
			_, err := r.Reconcile(ctx, globalReconcileKey)
			Expect(err).ToNot(HaveOccurred())
		}

		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).ToNot(BeEmpty(), "the healthy NodeWright must still be reconciled")
		Expect(jobs.Items[0].Labels[nameLabel]).To(Equal(healthy.Name))
	})
})

var _ = Describe("Reconcile continues past a reboot-tracking write failure", func() {
	const name = "reboot-write-failure-sh"
	pkgRef := v1alpha1.PackageRef{Name: "tuning", Version: "1.0.0"}

	// passOutcome records, for one pass, whether reboot tracking counted a write failure and which
	// nodes had a Job by the end of it.
	type passOutcome struct {
		rebootWriteFailed bool
		result            reconcile.Result
		nodesWithJobs     map[string]bool
		staleJobPresent   bool
		rebootedTainted   bool
		mirrorDropped     int
		resetWrites       int
	}
	writeFailures := func(stage string) float64 {
		var m dto.Metric
		Expect(nodewrightPassWriteErrors.WithLabelValues(name, stage).Write(&m)).To(Succeed())
		return m.GetCounter().GetValue()
	}

	// Which reboot-tracking write the fake apiserver refuses.
	const (
		denyResetOnce   = "reset-once"   // the node reset fails on the first attempt only
		denyResetAlways = "reset-always" // the node reset fails on every attempt
		denyBootIdWrite = "boot-id"      // the reset lands; the NodeWright status write that records the boot id fails
		denyCleanupOnce = "cleanup-once" // the reset lands; deleting the previous boot's Job fails on the first attempt only
	)
	staleJobName := "stale-" + name

	// reconcileWith runs ten passes over a steady node and a rebooted node whose reboot bookkeeping
	// cannot be written as mode says, and returns the client under the interceptor, each pass's
	// outcome, and the errors the passes returned.
	reconcileWith := func(mode string, runtimeRequired bool) (client.Client, []passOutcome, []error) {
		// A fresh map per node: the wrapper writes state into the node's annotation map in place.
		versionStamp := func() map[string]string {
			return map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + name: version.VERSION}
		}
		steady := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "steady", Annotations: versionStamp()}}
		rebooted := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "rebooted", Annotations: versionStamp()},
			Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-after"}},
		}
		sn, err := wrapper.NewSkyhookNodeOnly(rebooted, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(pkgRef, "ghcr.io/org/tuning", v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		sn.SetStatus(v1alpha1.StatusComplete)

		// A Job left over from the previous boot of the rebooted node, which the reset must remove.
		staleJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: staleJobName, Namespace: "nodewright",
			Labels: map[string]string{v1alpha1.METADATA_PREFIX + "/name": name, jobNodeLabel: nodeLabelValue("rebooted")},
		}}

		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1, Finalizers: []string{SkyhookFinalizer}},
			Spec: v1alpha1.NodeWrightSpec{
				InterruptionBudget: v1alpha1.InterruptionBudget{Count: kptr.To(2)},
				Packages:           v1alpha1.Packages{"tuning": {PackageRef: pkgRef, Image: "ghcr.io/org/tuning"}},
				RuntimeRequired:    runtimeRequired,
				AutoTaintNewNodes:  runtimeRequired,
			},
			// The status mirror says what the node annotation says: the reset must remove both, and
			// only together with the new boot id.
			Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{"steady": "", "rebooted": "boot-before"}, NodeStatus: map[string]v1alpha1.Status{"rebooted": v1alpha1.StatusComplete}},
		}

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())
		base := newFakeClientBuilder().WithScheme(scheme).WithObjects(nw, steady, rebooted, staleJob).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).Build()
		denied := false
		mirrorDroppedWrites := 0
		resetWrites := 0
		c := interceptor.NewClient(base, interceptor.Funcs{
			// The reboot reset is the write that clears the node's package state. It fails once, the way
			// a write does during an apiserver hiccup, or on every attempt; every other patch goes through.
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if node, isNode := obj.(*corev1.Node); isNode && node.Name == "rebooted" && (mode == denyResetAlways || (mode == denyResetOnce && !denied)) {
					if _, has := node.Annotations[v1alpha1.METADATA_PREFIX+"/nodeState_"+name]; !has {
						denied = true
						return fmt.Errorf("simulated apiserver failure")
					}
				}
				// A node write that drops the state or version annotation the stored node still has is
				// a reset reaching the apiserver. Migration and the save path also write a node with none.
				if node, isNode := obj.(*corev1.Node); isNode && node.Name == "rebooted" {
					stored := &corev1.Node{}
					if err := cl.Get(ctx, types.NamespacedName{Name: node.Name}, stored); err == nil {
						for _, key := range []string{v1alpha1.METADATA_PREFIX + "/nodeState_" + name, v1alpha1.METADATA_PREFIX + "/version_" + name} {
							_, had := stored.Annotations[key]
							_, hasNow := node.Annotations[key]
							if had && !hasNow {
								resetWrites++
								break
							}
						}
					}
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if job, isJob := obj.(*batchv1.Job); isJob && job.Name == staleJobName && mode == denyCleanupOnce && !denied {
					denied = true
					return fmt.Errorf("simulated apiserver failure")
				}
				return cl.Delete(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if nw, isNW := obj.(*v1alpha1.NodeWright); isNW && subResource == "status" && nw.Name == name && mode == denyBootIdWrite {
					if nw.Status.NodeBootIds["rebooted"] == "boot-after" {
						return fmt.Errorf("simulated apiserver failure")
					}
					// Any other status write that drops the rebooted node from the mirror carries the reset
					// of a reboot whose boot id was not recorded: the rollback left it for the save path.
					// A merge patch drops an entry by setting it, or the whole map, to null.
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var body struct {
						Status map[string]json.RawMessage `json:"status"`
					}
					if err := json.Unmarshal(data, &body); err != nil {
						return err
					}
					if raw, ok := body.Status["nodeStatus"]; ok {
						var mirror map[string]*v1alpha1.Status
						if err := json.Unmarshal(raw, &mirror); err != nil {
							return err
						}
						if status, sent := mirror["rebooted"]; mirror == nil || (sent && status == nil) {
							mirrorDroppedWrites++
						}
					}
				}
				if _, isNode := obj.(*corev1.Node); isNode && subResource == "status" {
					if err := cl.Patch(ctx, obj.DeepCopyObject().(client.Object), patch); err != nil {
						return err
					}
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), SkyhookOperatorOptions{
			Namespace:            "nodewright",
			CopyDirRoot:          "/var/lib/skyhook",
			AgentLogRoot:         "/var/log/skyhook",
			RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "ghcr.io/nvidia/nodewright/agent:1.2.3",
			MaxInterval:          10 * time.Minute,
			ReapplyOnReboot:      true,
			JobOperatorOptions:   JobOperatorOptions{JobTTLSucceeded: time.Hour, JobTTLFailed: 24 * time.Hour, JobStageTimeout: time.Hour, JobBackoffLimit: 3},
		})
		Expect(err).ToNot(HaveOccurred())

		var outcomes []passOutcome
		var errs []error
		for range 10 {
			before := writeFailures(writeRebootReset) + writeFailures(writeRebootBootID) + writeFailures(writeRebootCleanup)
			droppedBefore := mirrorDroppedWrites
			resetWritesBefore := resetWrites
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			if err != nil {
				errs = append(errs, err)
			}
			after := writeFailures(writeRebootReset) + writeFailures(writeRebootBootID) + writeFailures(writeRebootCleanup)
			outcome := passOutcome{nodesWithJobs: map[string]bool{}, rebootWriteFailed: after > before, result: result, mirrorDropped: mirrorDroppedWrites - droppedBefore, resetWrites: resetWrites - resetWritesBefore}
			var jobs batchv1.JobList
			Expect(base.List(ctx, &jobs)).To(Succeed())
			for _, job := range jobs.Items {
				if job.Name == staleJobName {
					outcome.staleJobPresent = true
					continue
				}
				outcome.nodesWithJobs[job.Spec.Template.Spec.NodeName] = true
			}
			liveRebooted := &corev1.Node{}
			Expect(base.Get(ctx, types.NamespacedName{Name: "rebooted"}, liveRebooted)).To(Succeed())
			outcome.rebootedTainted = slices.ContainsFunc(liveRebooted.Spec.Taints, func(tn corev1.Taint) bool { return tn.Key == "nodewright.nvidia.com" })
			outcomes = append(outcomes, outcome)
		}
		return base, outcomes, errs
	}

	It("keeps processing the other nodes while the reset stays denied", func() {
		base, outcomes, errs := reconcileWith(denyResetAlways, false)
		// Returned, the failure would replace the pass's own requeue with the error backoff.
		Expect(errs).To(BeEmpty())
		Expect(outcomes[len(outcomes)-1].rebootWriteFailed).To(BeTrue(), "the reset is retried and counted on every pass")

		last := outcomes[len(outcomes)-1]
		Expect(last.nodesWithJobs).To(Equal(map[string]bool{"steady": true}),
			"the steady node is processed; the node whose reset never lands gets nothing")

		live := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "rebooted"}, live)).To(Succeed())
		Expect(live.Annotations).To(HaveKey(v1alpha1.METADATA_PREFIX+"/nodeState_"+name), "a denied reset leaves the node's state untouched")
		nw := &v1alpha1.NodeWright{}
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		Expect(nw.Status.NodeBootIds["rebooted"]).To(Equal("boot-before"), "the boot id stays behind so the reboot is re-detected")
		Expect(nw.Status.NodeState).To(HaveKey("rebooted"), "the status mirror is not reset either")
	})

	It("publishes no node status labels on a node whose reset stays denied", func() {
		base, _, errs := reconcileWith(denyResetAlways, false)
		Expect(errs).To(BeEmpty())

		live := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "rebooted"}, live)).To(Succeed())
		Expect(live.Labels).ToNot(HaveKey(v1alpha1.NodeStatusLabel), "its complete state predates the reboot")
		Expect(live.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
		steady := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "steady"}, steady)).To(Succeed())
		Expect(steady.Labels).To(HaveKey(v1alpha1.NodeStatusLabel), "the other node is labelled as usual")
	})

	It("keeps the failed boot-id write out of the save path while it stays denied", func() {
		base, outcomes, errs := reconcileWith(denyBootIdWrite, false)
		Expect(errs).To(BeEmpty(), "neither reboot tracking nor the save path returns the denied write")
		failed := 0
		for _, outcome := range outcomes {
			if outcome.rebootWriteFailed {
				failed++
				Expect(outcome.result.RequeueAfter).ToNot(BeZero(), "the pass keeps its own requeue")
				Expect(outcome.nodesWithJobs).ToNot(HaveKey("rebooted"), "the node whose boot id was not recorded is left out")
				Expect(outcome.mirrorDropped).To(BeZero(), "a later write of the pass carried the reset of a reboot whose boot id was not recorded")
			}
		}
		Expect(failed).To(BeNumerically(">", 1), "the boot-id write is retried and counted")
		totalResets := 0
		for _, outcome := range outcomes {
			totalResets += outcome.resetWrites
		}
		Expect(totalResets).To(Equal(1), "a node already reset is not written again on every pass: each write wakes the controller and migration undoes it, a loop for as long as the boot id cannot be recorded")

		live := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "rebooted"}, live)).To(Succeed())
		Expect(live.Annotations).ToNot(HaveKey(v1alpha1.METADATA_PREFIX+"/nodeState_"+name), "the reset itself landed")
		nw := &v1alpha1.NodeWright{}
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		Expect(nw.Status.NodeBootIds["rebooted"]).To(Equal("boot-before"), "the boot id stays behind so the reboot is re-detected")
	})

	It("leaves a node out while its previous boot's Jobs could not be removed and retries the cleanup", func() {
		base, outcomes, errs := reconcileWith(denyCleanupOnce, false)
		Expect(errs).To(BeEmpty())

		failedAt := -1
		for i, outcome := range outcomes {
			if outcome.rebootWriteFailed {
				failedAt = i
				break
			}
		}
		Expect(failedAt).ToNot(Equal(-1), "the failed cleanup is counted")
		Expect(writeFailures(writeRebootCleanup)).To(BeNumerically(">", 0), "it is the Job delete that failed, not the reset")
		Expect(outcomes[failedAt].staleJobPresent).To(BeTrue(), "the previous boot's Job is still there after the failed delete")
		Expect(outcomes[failedAt].nodesWithJobs).ToNot(HaveKey("rebooted"), "the node is left out of the pass while its old Job remains")
		Expect(outcomes[failedAt].result.RequeueAfter).ToNot(BeZero(), "the pass keeps its own requeue")

		last := outcomes[len(outcomes)-1]
		Expect(last.staleJobPresent).To(BeFalse(), "a later pass retries the cleanup")
		live := &v1alpha1.NodeWright{}
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Status.NodeBootIds["rebooted"]).To(Equal("boot-after"), "the boot id is recorded once the cleanup landed")
	})

	It("keeps the runtime-required taint on a node whose reset stays denied", func() {
		// TrackReboots re-applies the taint before the reset. A denied reset leaves the node complete
		// in memory, and HandleRuntimeRequired, which runs now that the pass goes on, must not read
		// that as a reason to remove the taint it just got.
		_, outcomes, errs := reconcileWith(denyResetAlways, true)
		Expect(errs).To(BeEmpty())
		for i, outcome := range outcomes {
			if outcome.rebootWriteFailed {
				Expect(outcome.rebootedTainted).To(BeTrue(), "pass %d removed the taint from a node whose reset did not land", i)
				Expect(outcome.nodesWithJobs).ToNot(HaveKey("rebooted"))
			}
		}
		Expect(outcomes[len(outcomes)-1].rebootWriteFailed).To(BeTrue(), "the reset is retried on every pass")
	})

	It("finishes the pass without the failed node and records the reboot once the reset lands", func() {
		base, outcomes, errs := reconcileWith(denyResetOnce, false)
		// Returned, the failure would replace the pass's own requeue with the error backoff.
		Expect(errs).To(BeEmpty())

		failedAt := -1
		for i, outcome := range outcomes {
			if outcome.rebootWriteFailed {
				failedAt = i
				break
			}
		}
		Expect(failedAt).ToNot(Equal(-1), "the write failure is still counted")
		Expect(outcomes[failedAt].result.RequeueAfter).ToNot(BeZero(), "the pass finished and scheduled its own retry")
		Expect(outcomes[failedAt].nodesWithJobs).ToNot(HaveKey("rebooted"), "the node whose reset did not land is left out of the pass")

		last := outcomes[len(outcomes)-1]
		Expect(last.nodesWithJobs).ToNot(BeEmpty(), "node selection ran")
		live := &v1alpha1.NodeWright{}
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Status.NodeBootIds["rebooted"]).To(Equal("boot-after"), "a later pass records the reboot once the reset lands")
	})
})

var _ = Describe("Reconcile with a node that cannot be auto-tainted", func() {
	const (
		name      = "untaintable-sh"
		plainName = "plain-sh"
	)
	runtimeRequired := corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}

	// plainRebooted makes the plain NodeWright see a rebooted node's reboot too, so it is reset.
	var plainRebooted bool
	BeforeEach(func() { plainRebooted = false })

	// reconcileWith runs ten passes of an auto-tainting NodeWright, and of a plain lower-priority one
	// that runs on a node only once the first completes there, over the given nodes, where every patch
	// tainting the node named "denied" fails. The first passes settle bookkeeping (migrations, config
	// data, conditions) and return early. A node given a boot ID has rebooted since the auto-tainting
	// NodeWright last saw it; the plain one has already seen it unless plainRebooted is set.
	reconcileWith := func(reapplyOnReboot bool, nodes ...*corev1.Node) (*SkyhookReconciler, client.Client, []reconcile.Result, []error) {
		pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "tuning", Version: "1.0.0"}, Image: "ghcr.io/org/tuning"}
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1, Finalizers: []string{SkyhookFinalizer}},
			Spec:       v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true, Packages: v1alpha1.Packages{"tuning": pkg}},
			Status:     v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{}},
		}
		plainPkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "plain", Version: "1.0.0"}, Image: "ghcr.io/org/plain"}
		plain := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: plainName, Generation: 1, Finalizers: []string{SkyhookFinalizer}},
			Spec:       v1alpha1.NodeWrightSpec{Priority: 1, Packages: v1alpha1.Packages{"plain": plainPkg}},
			Status:     v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{}},
		}
		objects := []client.Object{nw, plain}
		for _, node := range nodes {
			nw.Status.NodeBootIds[node.Name] = ""
			if node.Status.NodeInfo.BootID != "" {
				nw.Status.NodeBootIds[node.Name] = "boot-before"
			}
			plain.Status.NodeBootIds[node.Name] = node.Status.NodeInfo.BootID
			if plainRebooted && node.Status.NodeInfo.BootID != "" {
				plain.Status.NodeBootIds[node.Name] = "boot-before"
			}
			objects = append(objects, node)
		}

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())
		base := newFakeClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if node, isNode := obj.(*corev1.Node); isNode && node.Name == "denied" && hasAnyTaint(node, []corev1.Taint{runtimeRequired}) {
					return fmt.Errorf("denied by admission policy")
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
			// The apiserver keeps a Node status patch's annotation and label changes, which is how a
			// migration restores the version stamp a reboot reset removes; the fake client drops them.
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode && subResource == "status" {
					if err := cl.Patch(ctx, obj.DeepCopyObject().(client.Object), patch); err != nil {
						return err
					}
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), SkyhookOperatorOptions{
			Namespace:            "nodewright",
			CopyDirRoot:          "/var/lib/skyhook",
			AgentLogRoot:         "/var/log/skyhook",
			RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "ghcr.io/nvidia/nodewright/agent:1.2.3",
			MaxInterval:          10 * time.Minute,
			ReapplyOnReboot:      reapplyOnReboot,
			JobOperatorOptions:   JobOperatorOptions{JobTTLSucceeded: time.Hour, JobTTLFailed: 24 * time.Hour, JobStageTimeout: time.Hour, JobBackoffLimit: 3},
		})
		Expect(err).ToNot(HaveOccurred())

		var results []reconcile.Result
		var errs []error
		for range 10 {
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			results = append(results, result)
			if err != nil {
				errs = append(errs, err)
			}
		}
		return r, base, results, errs
	}

	// versionStamps marks a node as already at the running version for both NodeWrights: the fake
	// client drops metadata changes from a Node status patch, so a migration would never persist and
	// would end every pass before the nodes are processed.
	versionStamps := func() map[string]string {
		return map[string]string{
			v1alpha1.METADATA_PREFIX + "/version_" + name:      version.VERSION,
			v1alpha1.METADATA_PREFIX + "/version_" + plainName: version.VERSION,
		}
	}

	// nodeAt returns a node whose tuning package, for the auto-tainting NodeWright, is complete at stage.
	nodeAt := func(nodeName string, stage v1alpha1.Stage, status v1alpha1.Status) *corev1.Node {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: versionStamps()}}
		sn, err := wrapper.NewSkyhookNodeOnly(node, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(v1alpha1.PackageRef{Name: "tuning", Version: "1.0.0"}, "ghcr.io/org/tuning", v1alpha1.StateComplete, stage, 0, "")).To(Succeed())
		sn.SetStatus(status)
		return node
	}

	It("processes the other nodes and leaves the failed node new for a retry", func() {
		pretainted := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "pretainted", Annotations: versionStamps()},
			Spec:       corev1.NodeSpec{Taints: []corev1.Taint{runtimeRequired}},
		}
		denied := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "denied"}}

		r, base, _, reconcileErrs := reconcileWith(false, pretainted, denied)
		// Returned, the failure would replace the pass's own requeue with the error backoff.
		Expect(reconcileErrs).To(BeEmpty())

		recorder := r.recorder.(*events.FakeRecorder)
		var recorded []string
		for len(recorder.Events) > 0 {
			recorded = append(recorded, <-recorder.Events)
		}
		Expect(recorded).To(ContainElement(And(HavePrefix(corev1.EventTypeWarning), ContainSubstring("node [denied]"))),
			"a Warning event names the node, since it is left out of the NodeWright's status")

		var jobs batchv1.JobList
		Expect(base.List(ctx, &jobs)).To(Succeed())
		nodesWithJobs := map[string]bool{}
		for _, job := range jobs.Items {
			nodesWithJobs[job.Spec.Template.Spec.NodeName] = true
		}
		Expect(nodesWithJobs).To(Equal(map[string]bool{"pretainted": true}), "the other node proceeds; the untainted one does not")

		live := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "denied"}, live)).To(Succeed())
		Expect(live.Annotations).To(BeEmpty(), "the failed node must stay new so its taint is retried")
	})

	It("retries the taint soon when the pass has nothing else to do", func() {
		_, _, results, reconcileErrs := reconcileWith(false, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "denied"}})
		Expect(reconcileErrs).To(BeEmpty())
		Expect(results[len(results)-1]).To(Equal(reconcile.Result{RequeueAfter: pendingRetryInterval}),
			"an idle pass would otherwise requeue at MaxInterval, leaving the node untainted for minutes")
	})

	It("processes the other nodes when a rebooted node cannot be re-tainted, and retries it soon", func() {
		// Both nodes are mid-rollout in the same batch, with apply done and config next. Neither is
		// new, so only the reboot re-taint writes a taint.
		pretainted := nodeAt("pretainted", v1alpha1.StageApply, v1alpha1.StatusInProgress)
		pretainted.Spec.Taints = []corev1.Taint{runtimeRequired}
		denied := nodeAt("denied", v1alpha1.StageApply, v1alpha1.StatusInProgress)
		denied.Status.NodeInfo.BootID = "boot-after"

		_, base, results, reconcileErrs := reconcileWith(true, pretainted, denied)
		// Returned, the failure would end every pass for every NodeWright while the denial lasts.
		Expect(reconcileErrs).To(BeEmpty())

		var jobs batchv1.JobList
		Expect(base.List(ctx, &jobs)).To(Succeed())
		nodesWithJobs := map[string]bool{}
		for _, job := range jobs.Items {
			nodesWithJobs[job.Spec.Template.Spec.NodeName] = true
		}
		Expect(nodesWithJobs).To(Equal(map[string]bool{"pretainted": true}),
			"the other node proceeds; the rebooted one starts no stage on pre-reboot progress until its taint lands")

		var nw v1alpha1.NodeWright
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, &nw)).To(Succeed())
		Expect(nw.Status.NodeBootIds).To(HaveKeyWithValue("denied", "boot-before"), "the reboot stays pending for a retry")
		Expect(results[len(results)-1].RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", pendingRetryInterval)))
	})

	It("retries a pending reboot's taint at the pending interval when the pass is otherwise idle", func() {
		denied := nodeAt("denied", v1alpha1.StageConfig, v1alpha1.StatusComplete)
		denied.Status.NodeInfo.BootID = "boot-after"
		sn, err := wrapper.NewSkyhookNodeOnly(denied, plainName)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(v1alpha1.PackageRef{Name: "plain", Version: "1.0.0"}, "ghcr.io/org/plain", v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		sn.SetStatus(v1alpha1.StatusComplete)

		_, _, results, reconcileErrs := reconcileWith(true, denied)
		Expect(reconcileErrs).To(BeEmpty())
		Expect(results[len(results)-1]).To(Equal(reconcile.Result{RequeueAfter: pendingRetryInterval}),
			"an idle pass would otherwise requeue at MaxInterval, leaving the taint unretried for minutes")
	})

	It("starts no other NodeWright on a rebooted node it cannot re-taint", func() {
		// The auto-tainting NodeWright completed on the node before it rebooted, and the plain one
		// behind it has its package to apply there, as a reboot reset leaves it. With the
		// auto-tainting one complete, the plain one is free to start, and only the exclusion keeps it
		// off the untainted node.
		denied := nodeAt("denied", v1alpha1.StageConfig, v1alpha1.StatusComplete)
		denied.Status.NodeInfo.BootID = "boot-after"

		_, base, _, reconcileErrs := reconcileWith(true, denied)
		Expect(reconcileErrs).To(BeEmpty())

		var jobs batchv1.JobList
		Expect(base.List(ctx, &jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty(), "no NodeWright starts a stage on the node while its taint is missing")
	})

	It("resets a rebooted node for a NodeWright that does not auto-taint, then holds it", func() {
		// Both NodeWrights completed on the node before it rebooted, and both see the reboot. The
		// plain one does not auto-taint, so it is reset as usual and has its package to apply again;
		// the auto-tainting one stays complete while its taint is denied, so only the hold keeps the
		// plain one from starting on the untainted node.
		plainRebooted = true
		denied := nodeAt("denied", v1alpha1.StageConfig, v1alpha1.StatusComplete)
		denied.Status.NodeInfo.BootID = "boot-after"
		sn, err := wrapper.NewSkyhookNodeOnly(denied, plainName)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(v1alpha1.PackageRef{Name: "plain", Version: "1.0.0"}, "ghcr.io/org/plain", v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		sn.SetStatus(v1alpha1.StatusComplete)

		_, base, _, reconcileErrs := reconcileWith(true, denied)
		Expect(reconcileErrs).To(BeEmpty())

		var plain v1alpha1.NodeWright
		Expect(base.Get(ctx, types.NamespacedName{Name: plainName}, &plain)).To(Succeed())
		Expect(plain.Status.NodeBootIds).To(HaveKeyWithValue("denied", "boot-after"), "the plain NodeWright handled the reboot")
		live := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "denied"}, live)).To(Succeed())
		Expect(live.Annotations).ToNot(HaveKey(v1alpha1.METADATA_PREFIX+"/nodeState_"+plainName), "and reset its state on the node")

		var nw v1alpha1.NodeWright
		Expect(base.Get(ctx, types.NamespacedName{Name: name}, &nw)).To(Succeed())
		Expect(nw.Status.NodeBootIds).To(HaveKeyWithValue("denied", "boot-before"), "the auto-tainting one's reboot stays pending")

		var jobs batchv1.JobList
		Expect(base.List(ctx, &jobs)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty(), "the reset NodeWright starts nothing on the node while its taint is missing")
	})
})

var _ = Describe("TrackReboots auto-taint on reboot", func() {
	const (
		defaultRuntimeRequiredTaint = "nodewright.nvidia.com=runtime-required:NoSchedule"
		oldBootID                   = "boot-A"
		newBootID                   = "boot-B"
	)

	It("should re-apply the runtime-required taint when all three conditions are met", func() {
		const (
			skyhookName = "auto-taint-reboot-sh"
			nodeName    = "auto-taint-reboot-node"
		)
		nodeLabel := map[string]string{"auto-taint-reboot-test": "yes"}
		autoTaintAnnotationKey := fmt.Sprintf("%s/autoTaint_nodewright.nvidia.com", v1alpha1.METADATA_PREFIX)

		// Node arrives without the taint (it was removed after previous completion)
		// but retains the autoTaint annotation from the original auto-taint.
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: nodeLabel,
				Annotations: map[string]string{
					autoTaintAnnotationKey: "true",
				},
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

		node.Status.NodeInfo.BootID = newBootID
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		snapshotNode := node.DeepCopy()

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired:   true,
				AutoTaintNewNodes: true,
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				NodeBootIds: map[string]string{nodeName: oldBootID},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks[0].GetNodes()).To(HaveLen(1))

		r := &SkyhookReconciler{
			Client:   k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				ReapplyOnReboot:      true,
				RuntimeRequiredTaint: defaultRuntimeRequiredTaint,
			},
		}

		_, _, _, err = r.TrackReboots(ctx, clusterState)
		// Status().Update fails because the Skyhook is in-memory only; the node patch is what matters.
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("node after reboot"),
				"the node-state reset/taint write must not fail")
		}

		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.Spec.Taints).To(ContainElement(
			Equal(corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}),
		), "runtime-required taint must be re-applied after reboot when all three conditions are met")
	})

	It("should NOT re-apply the taint when AutoTaintNewNodes is false", func() {
		const (
			skyhookName = "no-auto-taint-reboot-sh"
			nodeName    = "no-auto-taint-reboot-node"
		)
		nodeLabel := map[string]string{"no-auto-taint-reboot-test": "yes"}

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: nodeLabel,
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

		node.Status.NodeInfo.BootID = newBootID
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		snapshotNode := node.DeepCopy()

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired:   true,
				AutoTaintNewNodes: false, // guard: disabled
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				NodeBootIds: map[string]string{nodeName: oldBootID},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		r := &SkyhookReconciler{
			Client:   k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				ReapplyOnReboot:      true,
				RuntimeRequiredTaint: defaultRuntimeRequiredTaint,
			},
		}

		_, _, _, err = r.TrackReboots(ctx, clusterState)
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("node after reboot"),
				"the node-state reset write must not fail")
		}

		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.Spec.Taints).ToNot(ContainElement(
			HaveField("Key", "nodewright.nvidia.com"),
		), "taint must NOT be re-applied when AutoTaintNewNodes is false")
	})

	It("should NOT stack a second taint on a node that already carries the legacy one", func() {
		const (
			skyhookName = "legacy-taint-reboot-sh"
			nodeName    = "legacy-taint-reboot-node"
		)
		nodeLabel := map[string]string{"legacy-taint-reboot-test": "yes"}
		legacyTaint := corev1.Taint{Key: "skyhook.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: nodeLabel,
			},
			Spec: corev1.NodeSpec{Taints: []corev1.Taint{legacyTaint}},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

		node.Status.NodeInfo.BootID = newBootID
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		snapshotNode := node.DeepCopy()

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired:   true,
				AutoTaintNewNodes: true,
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				NodeBootIds: map[string]string{nodeName: oldBootID},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*snapshotNode}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		r := &SkyhookReconciler{
			Client:   k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				ReapplyOnReboot:      true,
				RuntimeRequiredTaint: defaultRuntimeRequiredTaint,
			},
		}

		_, _, _, err = r.TrackReboots(ctx, clusterState)
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("node after reboot"))
		}

		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.Spec.Taints).To(ContainElement(Equal(legacyTaint)))
		Expect(live.Spec.Taints).ToNot(ContainElement(HaveField("Key", "nodewright.nvidia.com")),
			"a node already gated by the legacy taint must not also get the new one")
	})
})

var _ = Describe("runtime-required taint application with a stale snapshot", func() {
	runtimeRequiredTaint := corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	removedTaint := corev1.Taint{Key: "example.com/removed", Effect: corev1.TaintEffectNoSchedule}
	addedTaint := corev1.Taint{Key: "example.com/added", Effect: corev1.TaintEffectNoSchedule}

	DescribeTable("keeps taint changes another writer made after the snapshot",
		func(nodeName string, marksAutoTainted bool, apply func(*SkyhookReconciler, *clusterState)) {
			nodeLabel := map[string]string{"stale-snapshot-taint-test": nodeName}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel},
				Spec:       corev1.NodeSpec{Taints: []corev1.Taint{removedTaint}},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
			node.Status.NodeInfo.BootID = "boot-B"
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			snapshot := node.DeepCopy()

			pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
			state, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
					ObjectMeta: metav1.ObjectMeta{Name: nodeName + "-sh"},
					Spec: v1alpha1.NodeWrightSpec{
						NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
						RuntimeRequired:   true,
						AutoTaintNewNodes: true,
						Packages:          v1alpha1.Packages{pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"}},
					},
					Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{nodeName: "boot-A"}},
				}}},
				&corev1.NodeList{Items: []corev1.Node{*snapshot}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())

			live := snapshot.DeepCopy()
			live.Spec.Taints = []corev1.Taint{addedTaint}
			Expect(k8sClient.Patch(ctx, live, client.MergeFrom(snapshot))).To(Succeed())

			apply(&SkyhookReconciler{
				Client:   k8sClient,
				uncached: k8sClient,
				dal:      dal.New(k8sClient),
				recorder: operator.recorder,
				opts: SkyhookOperatorOptions{
					ReapplyOnReboot:      true,
					RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
				},
			}, state)

			fresh := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, fresh)).To(Succeed())
			Expect(fresh.Spec.Taints).To(ConsistOf(addedTaint, runtimeRequiredTaint))
			autoTaintKey := v1alpha1.METADATA_PREFIX + "/autoTaint_nodewright.nvidia.com"
			if marksAutoTainted {
				Expect(fresh.Annotations).To(HaveKeyWithValue(autoTaintKey, "true"))
			} else {
				Expect(fresh.Annotations).NotTo(HaveKey(autoTaintKey), "only auto-tainting a new node marks it")
			}
		},
		Entry("when auto-tainting a new node", "stale-snapshot-auto-taint", true, func(r *SkyhookReconciler, state *clusterState) {
			_, _, err := r.HandleAutoTaint(ctx, state)
			Expect(err).ToNot(HaveOccurred())
		}),
		Entry("when re-tainting a rebooted node", "stale-snapshot-reboot-taint", false, func(r *SkyhookReconciler, state *clusterState) {
			// The NodeWright exists only in memory, so the boot-id status patch fails; the node
			// writes are what this spec checks.
			_, _, _, _ = r.TrackReboots(ctx, state)
		}),
	)

	It("leaves a reboot pending and the node unreset when the taint write fails, trying it once per pass", func() {
		const nodeName = "failed-reboot-taint-node"
		nodeLabel := map[string]string{"failed-reboot-taint-test": "yes"}
		stateKey := v1alpha1.METADATA_PREFIX + "/nodeState_" + nodeName + "-sh"
		secondStateKey := v1alpha1.METADATA_PREFIX + "/nodeState_" + nodeName + "-sh-2"
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        nodeName,
			Labels:      nodeLabel,
			Annotations: map[string]string{stateKey: `{}`, secondStateKey: `{}`},
		}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.NodeInfo.BootID = "boot-B"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		// Two auto-tainting NodeWrights select the node, and both have yet to see its reboot.
		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		autoTainting := func(nwName string) v1alpha1.NodeWright {
			return v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: nwName},
				Spec: v1alpha1.NodeWrightSpec{
					NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
					RuntimeRequired:   true,
					AutoTaintNewNodes: true,
					Packages:          v1alpha1.Packages{pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"}},
				},
				Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{nodeName: "boot-A"}},
			}
		}
		state, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{autoTainting(nodeName + "-sh"), autoTainting(nodeName + "-sh-2")}},
			&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		withWatchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		patches := 0
		failingClient := interceptor.NewClient(withWatchClient, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				patches++
				return fmt.Errorf("simulated node write failure")
			},
		})
		r := &SkyhookReconciler{
			Client:   failingClient,
			uncached: k8sClient,
			dal:      dal.New(failingClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				ReapplyOnReboot:      true,
				RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			},
		}

		_, pending, _, err := r.TrackReboots(ctx, state)
		Expect(err).ToNot(HaveOccurred(), "a returned error would end the pass for every NodeWright")
		Expect(pending).To(Equal([]string{nodeName}))
		Expect(patches).To(Equal(1), "one denied write per pass, not one per NodeWright")
		for _, nw := range state.skyhooks {
			Expect(nw.GetSkyhook().Status.NodeBootIds).To(HaveKeyWithValue(nodeName, "boot-A"),
				"the reboot must stay pending for %s", nw.GetSkyhook().Name)
			_, held := nw.GetNode(nodeName)
			Expect(held.GetNode().Annotations).To(And(HaveKey(stateKey), HaveKey(secondStateKey)),
				"the node must not be reset for %s before its taint lands", nw.GetSkyhook().Name)
		}
	})

	// autoTaintingAt is an auto-tainting NodeWright selecting nodeLabel that last saw nodeName on boot-A.
	autoTaintingAt := func(nwName, nodeName string, nodeLabel map[string]string, disabled bool) v1alpha1.NodeWright {
		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		nw := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: nwName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired:   true,
				AutoTaintNewNodes: true,
				Packages:          v1alpha1.Packages{pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"}},
			},
			Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{nodeName: "boot-A"}},
		}
		if disabled {
			nw.Annotations = map[string]string{v1alpha1.METADATA_PREFIX + "/disable": "true"}
		}
		return nw
	}

	// deniedTaintReconciler fails every Patch, counting the attempts.
	deniedTaintReconciler := func(patches *int) *SkyhookReconciler {
		withWatchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		failingClient := interceptor.NewClient(withWatchClient, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				*patches++
				return fmt.Errorf("simulated node write failure")
			},
		})
		return &SkyhookReconciler{
			Client:   failingClient,
			uncached: k8sClient,
			dal:      dal.New(failingClient),
			recorder: operator.recorder,
			opts:     SkyhookOperatorOptions{ReapplyOnReboot: true, RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule"},
		}
	}

	It("re-taints and resets a rebooted node for a disabled NodeWright", func() {
		// Disabling stops a NodeWright starting work, not the gate on a rebooted node: workloads must
		// not schedule there before its runtime packages are re-applied once it is enabled again.
		const nodeName = "disabled-reboot-retaint-node"
		nodeLabel := map[string]string{"disabled-reboot-retaint-test": "yes"}
		stateKey := v1alpha1.METADATA_PREFIX + "/nodeState_" + nodeName + "-sh"
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel, Annotations: map[string]string{stateKey: `{}`}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.NodeInfo.BootID = "boot-B"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		state, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{autoTaintingAt(nodeName+"-sh", nodeName, nodeLabel, true)}},
			&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		r := &SkyhookReconciler{
			Client:   k8sClient,
			uncached: k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts:     SkyhookOperatorOptions{ReapplyOnReboot: true, RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule"},
		}

		_, pending, _, err := r.TrackReboots(ctx, state)
		// Status().Patch fails because the NodeWright exists only in memory; the node writes are what
		// matter here. A boot id that could not be recorded is rolled back in memory, so the reboot
		// is detected again next time. The reset landed in a pass that reported an error, which
		// would hold the node for an enabled NodeWright; a disabled one starts no work there, so it
		// holds nothing.
		recordedBootID := "boot-B"
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("node after reboot"))
			Expect(pending).To(BeEmpty(), "a disabled NodeWright never holds the node from the others")
			recordedBootID = "boot-A"
		} else {
			Expect(pending).To(BeEmpty())
		}
		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.Spec.Taints).To(ContainElement(
			Equal(corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}),
		), "the taint gates the rebooted node even while the NodeWright is disabled")
		Expect(live.Annotations).ToNot(HaveKey(stateKey), "the node is reset as for an enabled NodeWright")
		Expect(state.skyhooks[0].GetSkyhook().Status.NodeBootIds).To(HaveKeyWithValue(nodeName, recordedBootID), "the reboot is handled, or left for the next pass when its boot id could not be recorded")
	})

	It("leaves a disabled NodeWright's reboot pending without holding the node when its taint is denied", func() {
		// A disabled NodeWright starts nothing, so a missing taint has nothing to gate yet: the others
		// keep going, as disabling promises, and its own reboot is retried on the next pass.
		const nodeName = "disabled-reboot-taint-node"
		nodeLabel := map[string]string{"disabled-reboot-taint-test": "yes"}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.NodeInfo.BootID = "boot-B"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		state, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{autoTaintingAt(nodeName+"-sh", nodeName, nodeLabel, true)}},
			&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		patches := 0
		r := deniedTaintReconciler(&patches)

		_, pending, _, err := r.TrackReboots(ctx, state)
		Expect(err).ToNot(HaveOccurred())
		Expect(pending).To(BeEmpty(), "a disabled NodeWright must not hold the node from the others")
		Expect(patches).To(Equal(1), "the taint is still attempted")
		Expect(state.skyhooks[0].GetSkyhook().Status.NodeBootIds).To(HaveKeyWithValue(nodeName, "boot-A"), "the reboot stays pending for a retry")
	})

	It("holds the node for an enabled NodeWright after a disabled one is denied the taint first", func() {
		// One attempt per node per pass, whichever NodeWright makes it: a denial seen by a disabled
		// NodeWright still holds the node for an enabled one behind it, without a second attempt.
		const nodeName = "mixed-reboot-taint-node"
		nodeLabel := map[string]string{"mixed-reboot-taint-test": "yes"}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.NodeInfo.BootID = "boot-B"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		state, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{
				autoTaintingAt(nodeName+"-a-disabled", nodeName, nodeLabel, true),
				autoTaintingAt(nodeName+"-b-enabled", nodeName, nodeLabel, false),
			}},
			&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(state.skyhooks[0].GetSkyhook().Name).To(Equal(nodeName+"-a-disabled"), "the disabled NodeWright is processed first")
		patches := 0
		r := deniedTaintReconciler(&patches)

		_, pending, _, err := r.TrackReboots(ctx, state)
		Expect(err).ToNot(HaveOccurred())
		Expect(pending).To(Equal([]string{nodeName}), "the enabled NodeWright holds the node")
		Expect(patches).To(Equal(1), "one denied write per pass")
		for _, nw := range state.skyhooks {
			Expect(nw.GetSkyhook().Status.NodeBootIds).To(HaveKeyWithValue(nodeName, "boot-A"),
				"the reboot stays pending for %s", nw.GetSkyhook().Name)
		}
	})
})

var _ = Describe("HandleRuntimeRequired legacy taint removal", func() {
	newReconciler := func(configured string) *SkyhookReconciler {
		return &SkyhookReconciler{
			Client:   k8sClient,
			uncached: k8sClient,
			dal:      dal.New(k8sClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				RuntimeRequiredTaint: configured,
			},
		}
	}

	removeTaintsFor := func(r *SkyhookReconciler, nodeName string, nodeTaints []corev1.Taint) []corev1.Taint {
		nodeLabel := map[string]string{"runtime-required-removal-test": nodeName}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel},
			Spec:       corev1.NodeSpec{Taints: nodeTaints},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName + "-sh"},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:    metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired: true,
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		// Mark the package complete on the node so the taint becomes removable.
		_, nodeWrapper := clusterState.skyhooks[0].GetNode(nodeName)
		Expect(nodeWrapper).ToNot(BeNil())
		pkg := skyhook.Spec.Packages[pkgRef.Name]
		Expect(nodeWrapper.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, int32(0), "")).To(Succeed())

		Expect(r.HandleRuntimeRequired(ctx, clusterState, &corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}}, nil)).To(Succeed())

		live := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		return live.Spec.Taints
	}

	legacyTaint := corev1.Taint{Key: "skyhook.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	newTaint := corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	unrelatedTaint := corev1.Taint{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}

	// envtest stamps its own node.kubernetes.io/not-ready taint on created Nodes, so the
	// assertions name the keys under test rather than the whole taint list.
	expectRuntimeRequiredGone := func(remaining []corev1.Taint) {
		GinkgoHelper()
		Expect(remaining).To(ContainElement(Equal(unrelatedTaint)), "unrelated taints must be preserved")
		Expect(remaining).ToNot(ContainElement(HaveField("Key", "skyhook.nvidia.com")))
		Expect(remaining).ToNot(ContainElement(HaveField("Key", "nodewright.nvidia.com")))
	}

	It("removes the legacy taint from a node the provisioner still stamps with it", func() {
		r := newReconciler("nodewright.nvidia.com=runtime-required:NoSchedule")
		expectRuntimeRequiredGone(removeTaintsFor(r, "legacy-only-node", []corev1.Taint{legacyTaint, unrelatedTaint}))
	})

	It("removes both keys when a node somehow carries both", func() {
		r := newReconciler("nodewright.nvidia.com=runtime-required:NoSchedule")
		expectRuntimeRequiredGone(removeTaintsFor(r, "both-keys-node", []corev1.Taint{legacyTaint, newTaint, unrelatedTaint}))
	})

	It("still removes the legacy taint when the operator is pinned to the legacy key", func() {
		r := newReconciler(legacyRuntimeRequiredTaint)
		expectRuntimeRequiredGone(removeTaintsFor(r, "pinned-legacy-node", []corev1.Taint{legacyTaint, unrelatedTaint}))
	})

	It("retries a conflict in place and preserves a concurrently added taint", func() {
		const nodeName = "concurrent-taint-node"
		nodeLabel := map[string]string{"runtime-required-removal-test": nodeName}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabel},
			Spec:       corev1.NodeSpec{Taints: []corev1.Taint{newTaint}},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

		stored := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, stored)).To(Succeed())
		snapshot := stored.DeepCopy()

		pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
		skyhook := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName + "-sh"},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:    metav1.LabelSelector{MatchLabels: nodeLabel},
				RuntimeRequired: true,
				Packages: v1alpha1.Packages{
					pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"},
				},
			},
		}

		buildCompleteState := func(node *corev1.Node) *clusterState {
			state, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{skyhook}},
				&corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			_, nodeWrapper := state.skyhooks[0].GetNode(nodeName)
			Expect(nodeWrapper).ToNot(BeNil())
			pkg := skyhook.Spec.Packages[pkgRef.Name]
			Expect(nodeWrapper.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, int32(0), "")).To(Succeed())
			return state
		}

		concurrentTaint := corev1.Taint{Key: "example.com/concurrent", Effect: corev1.TaintEffectNoSchedule}
		live := stored.DeepCopy()
		live.Spec.Taints = append(live.Spec.Taints, concurrentTaint)
		Expect(k8sClient.Patch(ctx, live, client.MergeFrom(stored.DeepCopy()))).To(Succeed())

		patches := 0
		withWatchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		conflictClient := interceptor.NewClient(withWatchClient, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if patches == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, nodeName,
						fmt.Errorf("simulated concurrent write"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		r := &SkyhookReconciler{
			Client:   conflictClient,
			uncached: k8sClient,
			dal:      dal.New(conflictClient),
			recorder: operator.recorder,
			opts: SkyhookOperatorOptions{
				RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			},
		}
		Expect(r.HandleRuntimeRequired(ctx, buildCompleteState(snapshot), &corev1.NodeList{Items: []corev1.Node{*snapshot}}, nil)).To(Succeed())
		Expect(patches).To(Equal(2), "the conflict must be retried within the same reconcile pass")

		fresh := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, fresh)).To(Succeed())
		Expect(fresh.Spec.Taints).ToNot(ContainElement(newTaint))
		Expect(fresh.Spec.Taints).To(ContainElement(concurrentTaint))
	})

	Context("with a deleting NodeWright that has released the finalizer", func() {
		runtimeRequiredNodeWright := func(name string, selector map[string]string) v1alpha1.NodeWright {
			pkgRef := v1alpha1.PackageRef{Name: "pkg1", Version: "1.0.0"}
			return v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: v1alpha1.NodeWrightSpec{
					NodeSelector:    metav1.LabelSelector{MatchLabels: selector},
					RuntimeRequired: true,
					Packages:        v1alpha1.Packages{pkgRef.Name: {PackageRef: pkgRef, Image: "ghcr.io/org/pkg1"}},
				},
			}
		}
		// Another controller's finalizer keeps it listed after it released SkyhookFinalizer.
		released := func(nw v1alpha1.NodeWright) v1alpha1.NodeWright {
			nw.DeletionTimestamp = ptr(metav1.Now())
			nw.Finalizers = []string{"example.com/foreign"}
			return nw
		}

		// untaint creates the node with the configured and an unrelated taint, runs the completion
		// path over nodeWrights with pkg1 complete on it for the names in complete, and returns the
		// node's taints afterwards.
		untaint := func(nodeName string, nodeWrights []v1alpha1.NodeWright, complete ...string) []corev1.Taint {
			GinkgoHelper()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"runtime-required-removal-test": nodeName}},
				Spec:       corev1.NodeSpec{Taints: []corev1.Taint{newTaint, unrelatedTaint}},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })

			state, err := BuildState(&v1alpha1.NodeWrightList{Items: nodeWrights}, &corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}}, &v1alpha1.DeploymentPolicyList{})
			Expect(err).ToNot(HaveOccurred())
			for _, skyhook := range state.skyhooks {
				if !slices.Contains(complete, skyhook.GetSkyhook().Name) {
					continue
				}
				_, nodeWrapper := skyhook.GetNode(nodeName)
				Expect(nodeWrapper).ToNot(BeNil())
				pkg := skyhook.GetSkyhook().Spec.Packages["pkg1"]
				Expect(nodeWrapper.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, int32(0), "")).To(Succeed())
			}

			r := newReconciler("nodewright.nvidia.com=runtime-required:NoSchedule")
			Expect(r.HandleRuntimeRequired(ctx, state, &corev1.NodeList{Items: []corev1.Node{*node.DeepCopy()}}, nil)).To(Succeed())
			live := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
			return live.Spec.Taints
		}

		It("does not let it hold the taint once the live NodeWright completes on the node", func() {
			const nodeName = "released-gate-node"
			selector := map[string]string{"runtime-required-removal-test": nodeName}
			expectRuntimeRequiredGone(untaint(nodeName, []v1alpha1.NodeWright{
				runtimeRequiredNodeWright(nodeName+"-live", selector),
				released(runtimeRequiredNodeWright(nodeName+"-released", selector)),
			}, nodeName+"-live"))
		})

		It("keeps the taint on a node that only the released NodeWright still selects", func() {
			const nodeName = "released-only-node"
			selector := map[string]string{"runtime-required-removal-test": nodeName}
			Expect(untaint(nodeName, []v1alpha1.NodeWright{
				released(runtimeRequiredNodeWright(nodeName+"-released", selector)),
			})).To(ContainElement(newTaint))
		})
	})
})

var _ = Describe("HandleFinalizer merge patch", func() {
	// deleteNodeWright confirms a spec's NodeWright is gone: one left Terminating stays in every
	// later heavy pass, which then writes to other specs' Nodes and can hold their NodeWrights in
	// waiting. It strips every finalizer: nothing else removes a foreign one, and the heavy pass
	// releases SkyhookFinalizer only while some Node exists.
	deleteNodeWright := func(name string) {
		key := types.NamespacedName{Name: name}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		Eventually(func(g Gomega) {
			live := &v1alpha1.NodeWright{}
			err := k8sClient.Get(ctx, key, live)
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			patch := client.MergeFrom(live.DeepCopy())
			live.Finalizers = nil
			g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, live, patch))).To(Succeed())
			g.Expect(k8sClient.Get(ctx, key, &v1alpha1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
		}).WithTimeout(10 * time.Second).Should(Succeed())
	}

	It("preserves user-authored resource quantity formatting when adding finalizer", func() {
		const name = "finalizer-format-test"
		gvk := schema.GroupVersionKind{
			Group:   v1alpha1.GroupVersion.Group,
			Version: v1alpha1.GroupVersion.Version,
			Kind:    "NodeWright",
		}

		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetName(name)
		u.Object["spec"] = map[string]interface{}{
			"nodeSelectors": map[string]interface{}{
				"matchLabels": map[string]interface{}{
					"test-finalizer": name,
				},
			},
			"packages": map[string]interface{}{
				"pkg-a": map[string]interface{}{
					"version": "1.0.0",
					"image":   "ghcr.io/org/pkg-a",
					"resources": map[string]interface{}{
						"cpuLimit":      "4000m",
						"cpuRequest":    "2000m",
						"memoryLimit":   "8192Mi",
						"memoryRequest": "4096Mi",
					},
				},
			},
		}

		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(deleteNodeWright, name)

		nw := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		Expect(nw.Finalizers).To(BeEmpty())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
			&corev1.NodeList{},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		handled, err := operator.HandleFinalizer(ctx, clusterState.skyhooks[0], clusterState)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeFalse(), "HandleFinalizer returns false when adding finalizer")

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gvk)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())

		Expect(live.GetFinalizers()).To(ContainElement(SkyhookFinalizer))

		spec, ok := live.Object["spec"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		pkgs, ok := spec["packages"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		pkgA, ok := pkgs["pkg-a"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		Expect(pkgA).ToNot(HaveKey("name"), "an omitted package name must remain absent")
		res, ok := pkgA["resources"].(map[string]interface{})
		Expect(ok).To(BeTrue())

		Expect(res["cpuLimit"]).To(Equal("4000m"), "cpuLimit must not be canonicalized to '4'")
		Expect(res["cpuRequest"]).To(Equal("2000m"), "cpuRequest must not be canonicalized to '2'")
		Expect(res["memoryLimit"]).To(Equal("8192Mi"), "memoryLimit must not be canonicalized to '8Gi'")
		Expect(res["memoryRequest"]).To(Equal("4096Mi"), "memoryRequest must not be canonicalized to '4Gi'")
	})

	It("removes the finalizer via merge patch without re-writing spec and reaps the deleted object", func() {
		const name = "finalizer-delete-test"
		gvk := schema.GroupVersionKind{
			Group:   v1alpha1.GroupVersion.Group,
			Version: v1alpha1.GroupVersion.Version,
			Kind:    "NodeWright",
		}

		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetName(name)
		u.SetFinalizers([]string{SkyhookFinalizer})
		u.Object["spec"] = map[string]interface{}{
			"nodeSelectors": map[string]interface{}{
				"matchLabels": map[string]interface{}{
					"test-finalizer": name,
				},
			},
			"packages": map[string]interface{}{
				"pkg-a": map[string]interface{}{
					"name":    "pkg-a",
					"version": "1.0.0",
					"image":   "ghcr.io/org/pkg-a",
				},
			},
		}

		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(deleteNodeWright, name)

		del := &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Delete(ctx, del)).To(Succeed())

		nw := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		Expect(nw.DeletionTimestamp.IsZero()).To(BeFalse())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
			&corev1.NodeList{},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		handled, err := operator.HandleFinalizer(ctx, clusterState.skyhooks[0], clusterState)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue(), "HandleFinalizer returns true when deletion cleanup completes")

		live := &v1alpha1.NodeWright{}
		err = k8sClient.Get(ctx, types.NamespacedName{Name: name}, live)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "object should be reaped once finalizer is removed")
	})

	It("removes the finalizer after a concurrent status write", func() {
		const name = "finalizer-status-race-test"
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{SkyhookFinalizer}},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"test-finalizer": name}},
				Packages: v1alpha1.Packages{
					"pkg-a": {PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.0.0"}, Image: "ghcr.io/org/pkg-a"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, nw)).To(Succeed())
		DeferCleanup(deleteNodeWright, name)
		Expect(k8sClient.Delete(ctx, nw)).To(Succeed())

		snapshot := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, snapshot)).To(Succeed())
		Expect(snapshot.DeletionTimestamp.IsZero()).To(BeFalse())

		live := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		live.Status.Status = v1alpha1.StatusInProgress
		Expect(k8sClient.Status().Update(ctx, live)).To(Succeed())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*snapshot}},
			&corev1.NodeList{},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		handled, err := operator.HandleFinalizer(ctx, clusterState.skyhooks[0], clusterState)
		Expect(err).ToNot(HaveOccurred(), "a status write between the snapshot and the finalizer must not fail the pass")
		Expect(handled).To(BeTrue())

		err = k8sClient.Get(ctx, types.NamespacedName{Name: name}, &v1alpha1.NodeWright{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "object should be reaped once finalizer is removed")
	})

	It("keeps observedGeneration stable when finalizer removal is retried", func() {
		const name = "finalizer-observed-generation-test"
		const concurrentFinalizer = "example.com/concurrent-cleanup"
		const generation int64 = 7
		deletionTimestamp := metav1.Now()

		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Generation:        generation,
				DeletionTimestamp: &deletionTimestamp,
				Finalizers:        []string{SkyhookFinalizer, concurrentFinalizer},
			},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"test-finalizer": name}},
				Packages: v1alpha1.Packages{
					"pkg-a": {
						PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.0.0"},
						Image:      "ghcr.io/org/pkg-a",
					},
				},
			},
			Status: v1alpha1.NodeWrightStatus{
				ObservedGeneration: generation,
				Conditions: []metav1.Condition{{
					Type:               wrapper.SkyhookConditionDeletionBlocked,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: generation,
					LastTransitionTime: metav1.Now(),
					Reason:             "TestBlocked",
					Message:            "removed when deletion can proceed",
				}},
			},
		}

		buildDeletingState := func(current *v1alpha1.NodeWright) *clusterState {
			state, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*current}},
				&corev1.NodeList{},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(state.skyhooks).To(HaveLen(1))
			return state
		}

		testScheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(testScheme)).To(Succeed())
		baseClient := newFakeClientBuilder().
			WithScheme(testScheme).
			WithStatusSubresource(nw).
			WithObjects(nw).
			Build()
		patches := 0
		conflictClient := interceptor.NewClient(baseClient, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if patches == 1 {
					return apierrors.NewConflict(
						schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "nodewrights"},
						name,
						fmt.Errorf("simulated concurrent finalizer write"),
					)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		r := &SkyhookReconciler{
			Client:   conflictClient,
			uncached: baseClient,
			dal:      dal.New(conflictClient),
			recorder: operator.recorder,
			opts:     opts,
		}

		state := buildDeletingState(nw)
		handled, err := r.HandleFinalizer(ctx, state.skyhooks[0], state)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(handled).To(BeFalse())
		Expect(patches).To(Equal(1))

		live := &v1alpha1.NodeWright{}
		Expect(baseClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Status.ObservedGeneration).To(Equal(live.Generation))
		Expect(live.Finalizers).To(ConsistOf(SkyhookFinalizer, concurrentFinalizer))
		Expect(live.Status.Conditions).ToNot(ContainElement(HaveField("Type", wrapper.SkyhookConditionDeletionBlocked)))

		state = buildDeletingState(live)
		handled, err = r.HandleFinalizer(ctx, state.skyhooks[0], state)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(patches).To(Equal(2))

		Expect(baseClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Status.ObservedGeneration).To(Equal(live.Generation))
		Expect(live.Status.ObservedGeneration).To(Equal(generation))
		Expect(live.Finalizers).To(ConsistOf(concurrentFinalizer))
	})

	It("retries after concurrent metadata edits and preserves every finalizer", func() {
		const name = "finalizer-concurrent-test"
		const concurrentFinalizer = "example.com/concurrent-cleanup"
		gvk := schema.GroupVersionKind{
			Group:   v1alpha1.GroupVersion.Group,
			Version: v1alpha1.GroupVersion.Version,
			Kind:    "NodeWright",
		}

		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetName(name)
		u.Object["spec"] = map[string]interface{}{
			"nodeSelectors": map[string]interface{}{
				"matchLabels": map[string]interface{}{
					"test-finalizer": name,
				},
			},
			"packages": map[string]interface{}{
				"pkg-a": map[string]interface{}{
					"name":    "pkg-a",
					"version": "1.0.0",
					"image":   "ghcr.io/org/pkg-a",
				},
			},
		}

		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		DeferCleanup(deleteNodeWright, name)

		nw := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		snapshotNW := nw.DeepCopy()

		liveEdit := nw.DeepCopy()
		liveEdit.Labels = map[string]string{"concurrent-label": "applied"}
		controllerutil.AddFinalizer(liveEdit, concurrentFinalizer)
		Expect(k8sClient.Patch(ctx, liveEdit, client.MergeFrom(nw.DeepCopy()))).To(Succeed())

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*snapshotNW}},
			&corev1.NodeList{},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		handled, err := operator.HandleFinalizer(ctx, clusterState.skyhooks[0], clusterState)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(handled).To(BeFalse())

		live := &v1alpha1.NodeWright{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Finalizers).To(ConsistOf(concurrentFinalizer))

		clusterState, err = BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*live}},
			&corev1.NodeList{},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		handled, err = operator.HandleFinalizer(ctx, clusterState.skyhooks[0], clusterState)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeFalse())

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, live)).To(Succeed())
		Expect(live.Finalizers).To(ContainElement(SkyhookFinalizer))
		Expect(live.Finalizers).To(ContainElement(concurrentFinalizer))
		Expect(live.Labels).To(HaveKeyWithValue("concurrent-label", "applied"))
	})
})

var _ = Describe("drain blocked by non-interrupt pods multi-node reconcile", func() {
	It("correctly reflects blocked nodes across passes without duplicate events and respects DependencyUninstalled precedence", func() {
		const nodeAName = "multi-drain-node-a"
		const nodeBName = "multi-drain-node-b"
		const podName = "multi-drain-golden-a"
		const skyhookName = "two-node-drain"
		testLabels := map[string]string{"multi-drain-test": "two-node"}

		cordonAnnoKey := fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName)
		nodeA := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        nodeAName,
				Labels:      testLabels,
				Annotations: map[string]string{cordonAnnoKey: "true"},
			},
			Spec: corev1.NodeSpec{Unschedulable: true},
		}
		nodeB := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        nodeBName,
				Labels:      testLabels,
				Annotations: map[string]string{cordonAnnoKey: "true"},
			},
			Spec: corev1.NodeSpec{Unschedulable: true},
		}

		Expect(k8sClient.Create(ctx, nodeA)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, nodeA)) })

		Expect(k8sClient.Create(ctx, nodeB)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, nodeB)) })

		goldenPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: "default",
				Labels: map[string]string{
					"workload": "golden",
				},
			},
			Spec: corev1.PodSpec{
				NodeName: nodeAName,
				Containers: []corev1.Container{
					{Name: "workload", Image: "busybox"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, goldenPod)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, goldenPod)) })

		goldenPod.Status.Phase = corev1.PodRunning
		Expect(k8sClient.Status().Update(ctx, goldenPod)).To(Succeed())

		pkg := v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"},
			Interrupt:  &v1alpha1.Interrupt{Type: "reboot"},
		}

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{
					MatchLabels: testLabels,
				},
				PodNonInterruptLabels: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"workload": "golden",
					},
				},
				DrainConfig: &v1alpha1.DrainConfig{
					DisableEviction: ptr(true),
				},
				Packages: v1alpha1.Packages{
					pkg.Name: pkg,
				},
			},
		}

		clusterState, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*skyhook}},
			&corev1.NodeList{Items: []corev1.Node{*nodeA, *nodeB}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))
		sn := clusterState.skyhooks[0]
		Expect(sn.GetNodes()).To(HaveLen(2))

		recorder := events.NewFakeRecorder(20)
		r := &SkyhookReconciler{
			Client:   k8sClient,
			uncached: k8sClient,
			dal:      dal.New(k8sClient),
			recorder: recorder,
			opts:     opts,
			scheme:   k8sClient.Scheme(),
		}

		// Pass 1: node-a blocked by non-interrupt pod, node-b has no blocking pods.
		// Condition reflects only node-a; exactly one Warning event on NodeWright; supplementary event on node-a.
		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())

		cond := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
		Expect(cond.Message).To(Equal(fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeAName)))
		Eventually(recorder.Events).Should(Receive(ContainSubstring(fmt.Sprintf("Warning Drain drain blocked by non-interrupt pods on 1 node (%s)", nodeAName))))

		_, nodeWrapperA := sn.GetNode(nodeAName)
		_, nodeWrapperB := sn.GetNode(nodeBName)
		Expect(nodeWrapperA).ToNot(BeNil())
		Expect(nodeWrapperB).ToNot(BeNil())

		readyA, err := r.EnsureNodeIsReadyForInterrupt(ctx, nodeWrapperA, &pkg)
		Expect(err).ToNot(HaveOccurred())
		Expect(readyA).To(BeFalse())
		Eventually(recorder.Events).Should(Receive(ContainSubstring(fmt.Sprintf("Warning Drain drain blocked by non-interrupt pods [default/%s] for package [pkg:1.0.0] from [nodewright:%s]", podName, skyhookName))))

		readyB, err := r.EnsureNodeIsReadyForInterrupt(ctx, nodeWrapperB, &pkg)
		Expect(err).ToNot(HaveOccurred())
		Expect(readyB).To(BeTrue(), "node-b has no non-interrupt work and should be ready for interrupt")

		// Pass 2: subsequent reconcile with condition unchanged emits zero duplicate events.
		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
		Expect(cond.Message).To(Equal(fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeAName)))
		Expect(recorder.Events).To(BeEmpty())

		// Pass 3: inject DependencyUninstalled — it takes precedence, suppressing NonInterruptPodsRunning without event spam.
		wrapper.AddSkyhookCondition(sn.GetSkyhook(), metav1.Condition{
			Type:               wrapper.SkyhookConditionBlocked,
			Status:             metav1.ConditionTrue,
			Reason:             "DependencyUninstalled",
			Message:            "package pkg is blocked: dependency dep has been uninstalled",
			ObservedGeneration: sn.GetSkyhook().Generation,
			LastTransitionTime: metav1.Now(),
		})

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal("DependencyUninstalled"))
		Expect(cond.Message).To(Equal("package pkg is blocked: dependency dep has been uninstalled"))
		Expect(recorder.Events).To(BeEmpty())

		// Pass 4: DependencyUninstalled is cleared — NonInterruptPodsRunning immediately restored with 1 Warning event.
		wrapper.RemoveSkyhookConditionTypes(sn.GetSkyhook(), wrapper.SkyhookConditionBlocked)

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
		Expect(cond.Message).To(Equal(fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeAName)))
		Eventually(recorder.Events).Should(Receive(ContainSubstring(fmt.Sprintf("Warning Drain drain blocked by non-interrupt pods on 1 node (%s)", nodeAName))))
		Expect(recorder.Events).To(BeEmpty())

		// Pass 5: delete the blocking pod — Blocked condition is cleared and node-a becomes ready.
		Expect(k8sClient.Delete(ctx, goldenPod, client.GracePeriodSeconds(0))).To(Succeed())

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond = meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).To(BeNil(), "Blocked condition must be removed when no nodes are blocked")

		readyA, err = r.EnsureNodeIsReadyForInterrupt(ctx, nodeWrapperA, &pkg)
		Expect(err).ToNot(HaveOccurred())
		Expect(readyA).To(BeTrue(), "node-a should be ready for interrupt once non-interrupt pods are gone")
	})
})

// Fake client only: the suite's envtest manager could reconcile a Node these specs select between
// their steps.
var _ = Describe("HandleFinalizer and the runtime-required taint", func() {
	const nodeName = "runtime-required-finalizer-node"
	nodeLabels := map[string]string{"runtime-required-finalizer-test": "true"}
	configuredTaint := corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	legacyTaint := corev1.Taint{Key: "skyhook.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	unrelatedTaint := corev1.Taint{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}
	pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "example/pkg"}

	newNodeWright := func(name string, runtimeRequired bool) *v1alpha1.NodeWright {
		return &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1, Finalizers: []string{SkyhookFinalizer}},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:    metav1.LabelSelector{MatchLabels: nodeLabels},
				RuntimeRequired: runtimeRequired,
				Packages:        v1alpha1.Packages{pkg.Name: pkg},
			},
		}
	}
	deleting := func(nw *v1alpha1.NodeWright) *v1alpha1.NodeWright {
		nw.DeletionTimestamp = ptr(metav1.Now())
		return nw
	}

	// The package is erroring for every owner, so no NodeWright ever completed on the node.
	newNode := func(owners ...string) *corev1.Node {
		raw, err := json.Marshal(v1alpha1.NodeState{pkg.GetUniqueName(): {
			Name: pkg.Name, Version: pkg.Version, Image: pkg.Image, Stage: v1alpha1.StageApply, State: v1alpha1.StateErroring,
		}})
		Expect(err).ToNot(HaveOccurred())
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabels, Annotations: map[string]string{}},
			Spec:       corev1.NodeSpec{Taints: []corev1.Taint{configuredTaint, legacyTaint, unrelatedTaint}},
		}
		for _, owner := range owners {
			node.Annotations[nodeStateAnnotationKey(owner)] = string(raw)
		}
		return node
	}

	newReconciler := func(funcs interceptor.Funcs, objects ...client.Object) (*SkyhookReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			Build()
		c := interceptor.NewClient(fakeClient, funcs)
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())
		return r, c
	}

	snapshot := func(c client.Client) *clusterState {
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		cs, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		return cs
	}

	finalize := func(r *SkyhookReconciler, c client.Client, deleted string) (bool, error) {
		cs := snapshot(c)
		idx := slices.IndexFunc(cs.skyhooks, func(s SkyhookNodes) bool { return s.GetSkyhook().Name == deleted })
		Expect(idx).ToNot(Equal(-1))
		return r.HandleFinalizer(ctx, cs.skyhooks[idx], cs)
	}

	liveNode := func(c client.Client) *corev1.Node {
		GinkgoHelper()
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		return node
	}

	It("removes every recognised runtime-required taint from a node no other runtime-required NodeWright selects", func() {
		r, c := newReconciler(interceptor.Funcs{}, deleting(newNodeWright("gate", true)), newNode("gate"))

		handled, err := finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))
		Expect(c.Get(ctx, types.NamespacedName{Name: "gate"}, &v1alpha1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
	})

	DescribeTable("keeps the runtime-required taints on a same-name replacement", func(replaceOn types.PatchType, expectedTaintPatches int) {
		const gateName = "gate"
		listed := newNode(gateName)
		listed.UID = "listed-node"
		listed.Annotations[fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, gateName)] = "true"
		replacement := newNode()
		replacement.UID = "replacement-node"
		taintPatches := 0

		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode {
					if patch.Type() == types.MergePatchType {
						taintPatches++
					}
					if patch.Type() == replaceOn && obj.GetUID() == listed.UID {
						Expect(cl.Delete(ctx, listed)).To(Succeed())
						Expect(cl.Create(ctx, replacement)).To(Succeed())
						if replaceOn == types.MergePatchType {
							return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(), fmt.Errorf("node replaced before taint patch"))
						}
					}
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, deleting(newNodeWright(gateName, true)), listed)

		handled, err := finalize(r, c, gateName)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		node := liveNode(c)
		Expect(node.UID).To(Equal(replacement.UID))
		Expect(node.Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))
		Expect(taintPatches).To(Equal(expectedTaintPatches))
		Expect(c.Get(ctx, types.NamespacedName{Name: gateName}, &v1alpha1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
	},
		Entry("before the first taint read", types.StrategicMergePatchType, 0),
		Entry("after a conflict on the first taint patch", types.MergePatchType, 1),
	)

	It("keeps the taints when the node gains a label selected by another runtime-required NodeWright", func() {
		const gateName = "gate"
		const newLabel = "other-gate"
		listed := newNode(gateName)
		listed.Annotations[fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, gateName)] = "true"
		other := newNodeWright("other-gate", true)
		other.Spec.NodeSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{
			Key: newLabel, Operator: metav1.LabelSelectorOpExists,
		}}
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode && patch.Type() == types.StrategicMergePatchType {
					live := liveNode(cl)
					live.Labels[newLabel] = "true"
					Expect(cl.Update(ctx, live)).To(Succeed())
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, deleting(newNodeWright(gateName, true)), other, listed)

		handled, err := finalize(r, c, gateName)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		node := liveNode(c)
		Expect(node.Labels).To(HaveKey(newLabel))
		Expect(node.Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))
	})

	It("rechecks a newly created runtime-required NodeWright after a taint patch conflict", func() {
		const gateName = "gate"
		taintPatches := 0
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode && patch.Type() == types.MergePatchType {
					taintPatches++
					if taintPatches == 1 {
						Expect(cl.Create(ctx, newNodeWright("new-gate", true))).To(Succeed())
						return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(), fmt.Errorf("simulated concurrent node update"))
					}
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, deleting(newNodeWright(gateName, true)), newNode(gateName))

		handled, err := finalize(r, c, gateName)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))
		Expect(taintPatches).To(Equal(1))
	})

	It("does not cordon the node it untaints, even with runtimeRequiredCordonAfter", func() {
		gate := newNodeWright("gate", true)
		gate.Spec.RuntimeRequiredCordonAfter = true
		r, c := newReconciler(interceptor.Funcs{}, deleting(gate), newNode("gate"))

		handled, err := finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		node := liveNode(c)
		Expect(node.Spec.Taints).To(ConsistOf(unrelatedTaint))
		Expect(node.Spec.Unschedulable).To(BeFalse())
		Expect(node.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
	})

	It("does not cordon for a released NodeWright when the remaining one completes", func() {
		releasedGate := deleting(newNodeWright("released-gate", true))
		releasedGate.Spec.RuntimeRequiredCordonAfter = true
		releasedGate.Finalizers = append(releasedGate.Finalizers, "example.com/foreign")
		r, c := newReconciler(interceptor.Funcs{}, releasedGate, newNodeWright("live-gate", true), newNode("released-gate"))

		// The foreign finalizer keeps the deleted NodeWright visible after our cleanup.
		handled, err := finalize(r, c, "released-gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "released-gate"}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ConsistOf("example.com/foreign"))
		Expect(liveNode(c).Spec.Taints).To(ContainElement(configuredTaint))

		// The live NodeWright completes in the next pass. Only its cordonAfter setting counts.
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		state, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		idx := slices.IndexFunc(state.skyhooks, func(s SkyhookNodes) bool {
			return s.GetSkyhook().Name == "live-gate"
		})
		Expect(idx).ToNot(Equal(-1))
		_, live := state.skyhooks[idx].GetNode(nodeName)
		Expect(live).ToNot(BeNil())
		Expect(live.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())

		Expect(r.HandleRuntimeRequired(ctx, state, nodes, nil)).To(Succeed())
		node := liveNode(c)
		Expect(node.Spec.Taints).To(ConsistOf(unrelatedTaint))
		Expect(node.Spec.Unschedulable).To(BeFalse())
		Expect(node.Annotations).ToNot(HaveKey(v1alpha1.RuntimeRequiredCordonAnnotation))
	})

	It("does not re-taint after cleanup when a foreign finalizer retains the deleted NodeWright", func() {
		gate := deleting(newNodeWright("gate", true))
		gate.Spec.AutoTaintNewNodes = true
		gate.Finalizers = append(gate.Finalizers, "example.com/foreign")
		// The gate only ever reported the node blocked, so the node has no package state for
		// deletion cleanup to keep.
		statusKey := fmt.Sprintf("%s/status_%s", v1alpha1.METADATA_PREFIX, "gate")
		blocked := newNode()
		blocked.Annotations[statusKey] = string(v1alpha1.StatusBlocked)
		r, c := newReconciler(interceptor.Funcs{}, gate, blocked)

		handled, err := finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "gate"}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ConsistOf("example.com/foreign"))
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))

		// Metadata cleanup removed the blocked status, so the node looks new again; the next
		// pass must ignore the terminating NodeWright instead of applying the NoSchedule taint again.
		for key := range liveNode(c).Annotations {
			Expect(key).ToNot(HavePrefix(v1alpha1.METADATA_PREFIX + "/"))
		}
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		state, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		Expect(state.getAutoTaintNodes(r.opts.GetRuntimeRequiredTaints())).To(BeEmpty())
		changed, untainted, err := r.HandleAutoTaint(ctx, state)
		Expect(err).ToNot(HaveOccurred())
		Expect(changed).To(BeFalse())
		Expect(untainted).To(BeEmpty())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))
	})

	It("resets a rebooted node without re-tainting it for a released NodeWright", func() {
		const gateName = "gate"
		const oldBootID, newBootID = "boot-A", "boot-B"
		gate := deleting(newNodeWright(gateName, true))
		gate.Spec.AutoTaintNewNodes = true
		gate.Finalizers = append(gate.Finalizers, "example.com/foreign")
		gate.Status.NodeBootIds = map[string]string{nodeName: oldBootID}
		listed := newNode(gateName)
		listed.Status.NodeInfo.BootID = oldBootID
		r, c := newReconciler(interceptor.Funcs{}, gate, listed)
		r.opts.ReapplyOnReboot = true

		handled, err := finalize(r, c, gateName)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		node := liveNode(c)
		Expect(node.Spec.Taints).To(ConsistOf(unrelatedTaint))
		Expect(node.Annotations).To(HaveKey(nodeStateAnnotationKey(gateName)))
		node.Status.NodeInfo.BootID = newBootID
		Expect(c.Status().Update(ctx, node)).To(Succeed())

		updated, pending, unreset, err := r.TrackReboots(ctx, snapshot(c))
		Expect(err).ToNot(HaveOccurred())
		Expect(updated).To(BeTrue())
		Expect(pending).To(BeEmpty())
		Expect(unreset).To(BeEmpty())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: gateName}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ConsistOf("example.com/foreign"))
		Expect(stored.Status.NodeBootIds).To(HaveKeyWithValue(nodeName, newBootID))
		node = liveNode(c)
		Expect(node.Annotations).ToNot(HaveKey(nodeStateAnnotationKey(gateName)))
		Expect(node.Spec.Taints).To(ConsistOf(unrelatedTaint))
	})

	It("keeps the taints while another runtime-required NodeWright selects the node", func() {
		r, c := newReconciler(interceptor.Funcs{},
			deleting(newNodeWright("gate", true)), newNodeWright("other-gate", true), newNode("gate", "other-gate"))

		handled, err := finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))
	})

	It("removes the taints when the other deleting NodeWright has released the finalizer but is still listed", func() {
		held := deleting(newNodeWright("held-gate", true))
		held.Finalizers = append(held.Finalizers, "example.com/foreign")
		r, c := newReconciler(interceptor.Funcs{}, held, deleting(newNodeWright("gate", true)), newNode("held-gate", "gate"))

		// held-gate goes first and keeps the taint for gate, which still has its cleanup to run.
		// The foreign finalizer then keeps held-gate listed after it releases SkyhookFinalizer.
		handled, err := finalize(r, c, "held-gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "held-gate"}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ConsistOf("example.com/foreign"))
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))

		handled, err = finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))
	})

	It("does not count a NodeWright that is not runtime-required as another gate", func() {
		r, c := newReconciler(interceptor.Funcs{},
			deleting(newNodeWright("gate", true)), newNodeWright("plain", false), newNode("gate", "plain"))

		handled, err := finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))
	})

	It("leaves the taints alone when the deleted NodeWright is not runtime-required", func() {
		r, c := newReconciler(interceptor.Funcs{}, deleting(newNodeWright("plain", false)), newNode("plain"))

		handled, err := finalize(r, c, "plain")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(configuredTaint, legacyTaint, unrelatedTaint))
	})

	It("keeps the finalizer when the taints cannot be removed, and removes them on the next pass", func() {
		denied := true
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode && denied && patch.Type() == types.MergePatchType {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, obj.GetName(), fmt.Errorf("simulated admission denial"))
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, deleting(newNodeWright("gate", true)), newNode("gate"))

		handled, err := finalize(r, c, "gate")
		Expect(err).To(MatchError(ContainSubstring("removing runtime-required taints")))
		Expect(handled).To(BeFalse())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "gate"}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(SkyhookFinalizer))
		Expect(liveNode(c).Spec.Taints).To(ContainElement(configuredTaint))

		denied = false
		handled, err = finalize(r, c, "gate")
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(liveNode(c).Spec.Taints).To(ConsistOf(unrelatedTaint))
	})
})

// A NodeWright's NotReady and Erroring conditions live in the Node's .status. The fake client
// treats Node status as a subresource and, like the apiserver, ignores .status in a patch of the
// Node itself, so these show whether Phase 3 really removes them.
var _ = Describe("HandleFinalizer and the per-NodeWright Node conditions", func() {
	const nodeName = "conditions-finalizer-node"
	const name = "gone"
	nodeLabels := map[string]string{"conditions-finalizer-test": "true"}
	pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "example/pkg"}
	statusKey := fmt.Sprintf("%s/status_%s", v1alpha1.METADATA_PREFIX, name)

	ownNotReady := corev1.NodeConditionType(fmt.Sprintf("%s/%s/NotReady", v1alpha1.METADATA_PREFIX, name))
	ownErroring := corev1.NodeConditionType(fmt.Sprintf("%s/%s/Erroring", v1alpha1.METADATA_PREFIX, name))
	otherNotReady := corev1.NodeConditionType(fmt.Sprintf("%s/other/NotReady", v1alpha1.METADATA_PREFIX))

	newNodeWright := func(otherFinalizers ...string) *v1alpha1.NodeWright {
		return &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Generation: 1, Finalizers: append([]string{SkyhookFinalizer}, otherFinalizers...), DeletionTimestamp: ptr(metav1.Now()),
			},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: nodeLabels},
				Packages:     v1alpha1.Packages{pkg.Name: pkg},
			},
		}
	}

	// A node the NodeWright completed on, which also carries another NodeWright's condition and the
	// kubelet's own.
	newNode := func() *corev1.Node {
		raw, err := json.Marshal(v1alpha1.NodeState{pkg.GetUniqueName(): {
			Name: pkg.Name, Version: pkg.Version, Image: pkg.Image, Stage: v1alpha1.StageConfig, State: v1alpha1.StateComplete,
		}})
		Expect(err).ToNot(HaveOccurred())
		labels := map[string]string{statusKey: string(v1alpha1.StatusComplete)}
		maps.Copy(labels, nodeLabels)
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: labels,
				Annotations: map[string]string{
					nodeStateAnnotationKey(name): string(raw),
					statusKey:                    string(v1alpha1.StatusComplete),
				},
			},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: ownNotReady, Status: corev1.ConditionFalse, Reason: "Complete"},
				{Type: ownErroring, Status: corev1.ConditionFalse, Reason: "Not Erroring"},
				{Type: otherNotReady, Status: corev1.ConditionFalse, Reason: "Complete"},
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady"},
			}},
		}
	}

	newReconciler := func(funcs interceptor.Funcs, otherFinalizers ...string) (*SkyhookReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(newNodeWright(otherFinalizers...), newNode()).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			Build()
		c := interceptor.NewClient(fakeClient, funcs)
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())
		return r, c
	}

	currentState := func(c client.Client) *clusterState {
		GinkgoHelper()
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		cs, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		Expect(cs.skyhooks).To(HaveLen(1))
		Expect(cs.skyhooks[0].GetNodes()).To(HaveLen(1))
		return cs
	}

	finalize := func(r *SkyhookReconciler, c client.Client) (bool, error) {
		cs := currentState(c)
		return r.HandleFinalizer(ctx, cs.skyhooks[0], cs)
	}

	liveNode := func(c client.Client) *corev1.Node {
		GinkgoHelper()
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		return node
	}

	conditionTypes := func(node *corev1.Node) []corev1.NodeConditionType {
		got := make([]corev1.NodeConditionType, 0, len(node.Status.Conditions))
		for _, c := range node.Status.Conditions {
			got = append(got, c.Type)
		}
		return got
	}

	isNodeStatus := func(obj client.Object, subResource string) bool {
		_, isNode := obj.(*corev1.Node)
		return isNode && subResource == "status"
	}

	It("removes them and keeps the kubelet's conditions and another NodeWright's", func() {
		r, c := newReconciler(interceptor.Funcs{})

		handled, err := finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())

		node := liveNode(c)
		Expect(conditionTypes(node)).To(ConsistOf(otherNotReady, corev1.NodeReady))
		Expect(node.Labels).ToNot(HaveKey(statusKey))
		Expect(node.Annotations).ToNot(HaveKey(statusKey))
		Expect(c.Get(ctx, types.NamespacedName{Name: name}, &v1alpha1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
	})

	It("leaves a condition the kubelet rewrote during the pass as the kubelet wrote it", func() {
		// The kubelet rewrites its own conditions all the time. A patch that re-sent the whole list
		// would put back the copy this pass read.
		r, c := newReconciler(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if isNodeStatus(obj, subResource) {
					live := liveNode(cl)
					for i := range live.Status.Conditions {
						if live.Status.Conditions[i].Type == corev1.NodeReady {
							live.Status.Conditions[i].Status = corev1.ConditionFalse
							live.Status.Conditions[i].Reason = "KubeletNotReady"
						}
					}
					Expect(cl.Status().Update(ctx, live)).To(Succeed())
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})

		handled, err := finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())

		node := liveNode(c)
		Expect(conditionTypes(node)).To(ConsistOf(otherNotReady, corev1.NodeReady))
		ready := node.Status.Conditions[slices.IndexFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady
		})]
		Expect(ready.Status).To(Equal(corev1.ConditionFalse))
		Expect(ready.Reason).To(Equal("KubeletNotReady"))
	})

	It("keeps a condition the kubelet adds during the pass to a node that carried only these", func() {
		// Removing every condition the pass read must not clear the list, and with it whatever
		// was added since.
		kubeletReported := false
		r, c := newReconciler(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if isNodeStatus(obj, subResource) && !kubeletReported {
					kubeletReported = true
					live := liveNode(cl)
					live.Status.Conditions = append(live.Status.Conditions, corev1.NodeCondition{
						Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady",
					})
					Expect(cl.Status().Update(ctx, live)).To(Succeed())
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		node := liveNode(c)
		node.Status.Conditions = slices.DeleteFunc(node.Status.Conditions, func(cond corev1.NodeCondition) bool {
			return cond.Type != ownNotReady && cond.Type != ownErroring
		})
		Expect(c.Status().Update(ctx, node)).To(Succeed())

		handled, err := finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(kubeletReported).To(BeTrue())
		Expect(conditionTypes(liveNode(c))).To(ConsistOf(corev1.NodeReady))
	})

	It("keeps the finalizer and leaves the node as it was when the conditions cannot be removed, and cleans it up on the next pass", func() {
		denied := true
		nodePatches := 0
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode {
					nodePatches++
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if isNodeStatus(obj, subResource) && denied {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "nodes/status"}, obj.GetName(), fmt.Errorf("simulated admission denial"))
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})

		handled, err := finalize(r, c)
		Expect(err).To(MatchError(ContainSubstring("error removing conditions from node")))
		Expect(handled).To(BeFalse())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: name}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(SkyhookFinalizer))
		Expect(nodePatches).To(BeZero())
		node := liveNode(c)
		Expect(node.Labels).To(HaveKeyWithValue(statusKey, string(v1alpha1.StatusComplete)))
		Expect(node.Annotations).To(HaveKey(statusKey))
		Expect(conditionTypes(node)).To(ConsistOf(ownNotReady, ownErroring, otherNotReady, corev1.NodeReady))

		denied = false
		handled, err = finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		node = liveNode(c)
		Expect(node.Labels).ToNot(HaveKey(statusKey))
		Expect(node.Annotations).ToNot(HaveKey(statusKey))
		Expect(conditionTypes(node)).To(ConsistOf(otherNotReady, corev1.NodeReady))
	})

	It("does not set them again while the released NodeWright is still listed", func() {
		// Another controller's finalizer keeps it listed here, as a lagging cache does for a moment
		// after any delete.
		r, c := newReconciler(interceptor.Funcs{}, "example.com/foreign")

		handled, err := finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())
		stored := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: name}, stored)).To(Succeed())
		Expect(stored.Finalizers).To(ConsistOf("example.com/foreign"))

		// Every pass refreshes each listed NodeWright before it handles the finalizer.
		cs := currentState(c)
		Expect(r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])).To(Succeed())
		Expect(conditionTypes(liveNode(c))).To(ConsistOf(otherNotReady, corev1.NodeReady))
	})

	DescribeTable("does not set them again from a snapshot that still shows the finalizer", func(otherFinalizers []string, saveErr string) {
		// The cache can show the NodeWright with the finalizer for a moment after it was released,
		// while it already shows the node without the conditions.
		r, c := newReconciler(interceptor.Funcs{}, otherFinalizers...)
		stale := currentState(c).skyhooks[0].GetSkyhook().NodeWright.DeepCopy()

		handled, err := finalize(r, c)
		Expect(err).ToNot(HaveOccurred())
		Expect(handled).To(BeTrue())

		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		cs, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*stale}}, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		err = r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])
		if saveErr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(MatchError(ContainSubstring(saveErr)))
		}
		Expect(conditionTypes(liveNode(c))).To(ConsistOf(otherNotReady, corev1.NodeReady))
	},
		// Saving the NodeWright's own status then fails as well.
		Entry("once the NodeWright is gone", nil, "not found"),
		Entry("while another finalizer keeps the NodeWright", []string{"example.com/foreign"}, ""),
	)

	It("does not set them when the NodeWright being deleted cannot be read", func() {
		var failGet bool
		r, c := newReconciler(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1alpha1.NodeWright); ok && failGet {
					return apierrors.NewServiceUnavailable("simulated apiserver outage")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		node := liveNode(c)
		node.Status.Conditions = slices.DeleteFunc(node.Status.Conditions, func(cond corev1.NodeCondition) bool {
			return cond.Type == ownNotReady || cond.Type == ownErroring
		})
		Expect(c.Status().Update(ctx, node)).To(Succeed())

		failGet = true
		cs := currentState(c)
		Expect(r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])).To(MatchError(ContainSubstring("simulated apiserver outage")))
		Expect(conditionTypes(liveNode(c))).To(ConsistOf(otherNotReady, corev1.NodeReady))
	})

	It("keeps them current while the NodeWright still holds the finalizer", func() {
		r, c := newReconciler(interceptor.Funcs{})
		node := liveNode(c)
		node.Status.Conditions = slices.DeleteFunc(node.Status.Conditions, func(cond corev1.NodeCondition) bool {
			return cond.Type == ownNotReady || cond.Type == ownErroring
		})
		Expect(c.Status().Update(ctx, node)).To(Succeed())

		cs := currentState(c)
		Expect(r.refreshSkyhookConditions(ctx, cs, cs.skyhooks[0])).To(Succeed())
		Expect(conditionTypes(liveNode(c))).To(ConsistOf(ownNotReady, ownErroring, otherNotReady, corev1.NodeReady))
	})
})

// RunSkyhookPackages drains for the uninstall-cycle packages it runs ahead of RunNext's, and for
// RunNext's only as filterApplicablePackages leaves them, so these pin that both drain-blocked
// signals count exactly that work. Fake client or direct calls only: a Node the suite's envtest manager selects could be drained,
// saved and cleared by a concurrent reconcile between a spec's steps.
var _ = Describe("drain blockers for interrupt packages being uninstalled", func() {
	const (
		skyhookName = "uninstall-drain"
		nodeName    = "uninstall-drain-node"
		podName     = "uninstall-drain-workload"
	)
	nodeLabels := map[string]string{"uninstall-drain-test": "true"}
	drainBlockedKey := fmt.Sprintf("%s/drainBlocked_%s", v1alpha1.METADATA_PREFIX, skyhookName)

	base := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "base", Version: "1.0.0"},
		Image:      "example/base",
	}
	driver := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "driver", Version: "1.0.0"},
		Image:      "example/driver",
		Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
		DependsOn:  map[string]string{"base": "1.0.0"},
	}
	// No dependsOn, so RunNext returns it alongside base instead of waiting for base to complete.
	standaloneDriver := driver
	standaloneDriver.DependsOn = nil
	uninstalling := func(pkg v1alpha1.Package) v1alpha1.Package {
		pkg.Uninstall = &v1alpha1.Uninstall{Enabled: true, Apply: true}
		return pkg
	}
	uninstallOnDelete := func(pkg v1alpha1.Package) v1alpha1.Package {
		pkg.Uninstall = &v1alpha1.Uninstall{Enabled: true}
		return pkg
	}
	status := func(pkg v1alpha1.Package, stage v1alpha1.Stage, state v1alpha1.State) v1alpha1.PackageStatus {
		return v1alpha1.PackageStatus{Name: pkg.Name, Version: pkg.Version, Image: pkg.Image, Stage: stage, State: state}
	}
	bothComplete := v1alpha1.NodeState{
		base.GetUniqueName():   status(base, v1alpha1.StageConfig, v1alpha1.StateComplete),
		driver.GetUniqueName(): status(driver, v1alpha1.StagePostInterrupt, v1alpha1.StateComplete),
	}

	newNodeWright := func(nonInterruptLabels map[string]string, packages ...v1alpha1.Package) *v1alpha1.NodeWright {
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName, Generation: 1},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:          metav1.LabelSelector{MatchLabels: nodeLabels},
				PodNonInterruptLabels: metav1.LabelSelector{MatchLabels: nonInterruptLabels},
				Packages:              v1alpha1.Packages{},
			},
		}
		for _, pkg := range packages {
			nw.Spec.Packages[pkg.Name] = pkg
		}
		return nw
	}

	// Already cordoned by this NodeWright, so a pass drains rather than stopping at the cordon barrier.
	newNode := func(state v1alpha1.NodeState, annotations map[string]string) *corev1.Node {
		raw, err := json.Marshal(state)
		Expect(err).ToNot(HaveOccurred())
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: nodeLabels,
				Annotations: map[string]string{
					fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName): "true",
					nodeStateAnnotationKey(skyhookName):                                string(raw),
				},
			},
			Spec: corev1.NodeSpec{Unschedulable: true},
		}
		for k, v := range annotations {
			node.Annotations[k] = v
		}
		return node
	}

	newWorkload := func(labels map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: "default",
				Labels:    labels,
				OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "workload-rs", Controller: ptr(true)},
				},
			},
			Spec: corev1.PodSpec{
				NodeName:   nodeName,
				Containers: []corev1.Container{{Name: "workload", Image: "busybox"}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	newReconciler := func(funcs interceptor.Funcs, objects ...client.Object) (*SkyhookReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				pod, ok := obj.(*corev1.Pod)
				if !ok {
					return nil
				}
				return []string{pod.Spec.NodeName}
			}).
			Build()
		c := interceptor.NewClient(fakeClient, funcs)
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())
		return r, c
	}

	// The pass's snapshot, read back from the client as a reconcile would see it.
	buildState := func(c client.Client) *clusterState {
		nw := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, nw)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		cs, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
			&corev1.NodeList{Items: []corev1.Node{*node}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(cs.skyhooks).To(HaveLen(1))
		Expect(cs.skyhooks[0].GetNodes()).To(HaveLen(1))
		return cs
	}

	It("persists a PodDisruptionBudget blocker on a drain for an uninstall", func() {
		const pdbMessage = "The disruption budget workload-pdb needs 1 healthy pods and has 1 currently"
		evictions := 0
		r, c := newReconciler(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
				Expect(subResourceName).To(Equal("eviction"))
				Expect(obj.GetName()).To(Equal(podName))
				evictions++
				rejection := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
				rejection.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: policyv1.DisruptionBudgetCause, Message: pdbMessage}}
				return rejection
			},
		},
			newNodeWright(nil, uninstalling(base), uninstalling(driver)),
			newNode(bothComplete, nil),
			newWorkload(nil),
		)

		cs := buildState(c)
		_, err := r.RunSkyhookPackages(ctx, cs, NewNodePicker(GinkgoLogr, r.opts.GetRuntimeRequiredTolerations()), cs.skyhooks[0])
		Expect(err).ToNot(HaveOccurred())
		Expect(evictions).To(Equal(1), "driver's drain should have tried to evict the workload")

		storedNode := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, storedNode)).To(Succeed())
		storedNW := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, storedNW)).To(Succeed())

		persisted, err := wrapper.NewSkyhookNode(storedNode, storedNW)
		Expect(err).ToNot(HaveOccurred())
		blocked, err := persisted.DrainBlocked()
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked).To(ConsistOf(drain.BlockedPod{
			Namespace: "default",
			Name:      podName,
			Reason:    drain.BlockReasonPodDisruptionBudget,
			Detail:    pdbMessage,
		}))

		cond := meta.FindStatusCondition(storedNW.Status.Conditions, wrapper.SkyhookConditionDrainBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(string(drain.BlockReasonPodDisruptionBudget)))
	})

	It("reports non-interrupt pods holding a drain for an uninstall", func() {
		golden := map[string]string{"workload": "golden"}
		r, c := newReconciler(interceptor.Funcs{},
			newNodeWright(golden, uninstalling(base), uninstalling(driver)),
			newNode(bothComplete, nil),
			newWorkload(golden),
		)

		// What the next pass's refreshSkyhookConditions sees once the previous pass started the uninstall.
		sn := buildState(c).skyhooks[0]
		_, err := HandleUninstallRequests(sn)
		Expect(err).ToNot(HaveOccurred())

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
		Expect(cond.Message).To(Equal(fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeName)))
	})

	// staleSnapshot is one pass's snapshot of a node carrying a blocker an earlier pass recorded,
	// alongside any other nodes given, with a reconciler whose client sees a running
	// non-interrupt pod on that node.
	staleSnapshot := func(deleting bool, packages []v1alpha1.Package, state v1alpha1.NodeState, others ...*corev1.Node) (SkyhookNodes, *SkyhookReconciler) {
		GinkgoHelper()
		golden := map[string]string{"workload": "golden"}
		stale, err := json.Marshal([]drain.BlockedPod{{Namespace: "default", Name: "gone", Reason: drain.BlockReasonPodDisruptionBudget}})
		Expect(err).ToNot(HaveOccurred())

		nw := newNodeWright(golden, packages...)
		if deleting {
			nw.DeletionTimestamp = ptr(metav1.Now())
		}
		nw.Status.Conditions = []metav1.Condition{{
			Type:               wrapper.SkyhookConditionDrainBlocked,
			Status:             metav1.ConditionTrue,
			Reason:             string(drain.BlockReasonPodDisruptionBudget),
			Message:            "stale",
			LastTransitionTime: metav1.Now(),
		}}
		nodes := []corev1.Node{*newNode(state, map[string]string{drainBlockedKey: string(stale)})}
		for _, other := range others {
			nodes = append(nodes, *other)
		}
		cs, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
			&corev1.NodeList{Items: nodes},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		r, _ := newReconciler(interceptor.Funcs{}, newWorkload(golden))
		return cs.skyhooks[0], r
	}

	// driver waits on its uninstall interrupt while base, which it dependsOn, is still uninstalling.
	awaitingUninstallInterrupt := v1alpha1.NodeState{
		base.GetUniqueName():   status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
		driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateInProgress),
	}

	It("reports drain blockers for an interrupt package awaiting its uninstall interrupt while its parent uninstalls", func() {
		sn, r := staleSnapshot(false, []v1alpha1.Package{uninstalling(base), uninstalling(driver)}, awaitingUninstallInterrupt)

		sn.UpdateDrainBlockedCondition(ctx, GinkgoLogr)
		_, node := sn.GetNode(nodeName)
		Expect(node.GetNode().Annotations).To(HaveKey(drainBlockedKey))
		Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)).ToNot(BeNil())

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
	})

	It("reports drain blockers for a dependent interrupt package during NodeWright deletion", func() {
		sn, r := staleSnapshot(true, []v1alpha1.Package{uninstallOnDelete(base), uninstallOnDelete(driver)}, awaitingUninstallInterrupt)

		// refreshSkyhookConditions' order. The deletion is uninstalling driver as well as base, so
		// driver is exempt from DependencyUninstalled just as it would be with uninstall.apply set,
		// and NonInterruptPodsRunning gets the Blocked slot.
		Expect(sn.UpdateBlockedCondition()).To(Succeed())
		sn.UpdateDrainBlockedCondition(ctx, GinkgoLogr)
		_, node := sn.GetNode(nodeName)
		Expect(node.GetNode().Annotations).To(HaveKey(drainBlockedKey))
		Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)).ToNot(BeNil())

		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
		cond := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal(wrapper.SkyhookReasonNonInterruptPodsRunning))
		Expect(cond.Message).To(Equal(fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeName)))
	})

	// uninstall.apply was cleared (uninstallOnDelete's spec, without a deletion), so
	// HandleCancelledUninstalls put both packages back at apply on every node, but driver's
	// uninstall interrupt on the other node cannot be cancelled. While it runs,
	// HandleUninstallRequests keeps returning driver and RunSkyhookPackages keeps draining this
	// node for it, even though RunNext offers this node only base.
	DescribeTable("drain blockers for a node drained for an interrupt package another node is uninstalling",
		func(otherDriverState v1alpha1.State, kept bool) {
			other := newNode(v1alpha1.NodeState{
				base.GetUniqueName():   status(base, v1alpha1.StageApply, v1alpha1.StateInProgress),
				driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, otherDriverState),
			}, nil)
			other.Name = "uninstall-drain-other-node"
			sn, r := staleSnapshot(false, []v1alpha1.Package{uninstallOnDelete(base), uninstallOnDelete(driver)}, v1alpha1.NodeState{
				base.GetUniqueName():   status(base, v1alpha1.StageApply, v1alpha1.StateInProgress),
				driver.GetUniqueName(): status(driver, v1alpha1.StageApply, v1alpha1.StateInProgress),
			}, other)

			// refreshSkyhookConditions' order.
			Expect(sn.UpdateBlockedCondition()).To(Succeed())
			sn.UpdateDrainBlockedCondition(ctx, GinkgoLogr)
			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())

			_, node := sn.GetNode(nodeName)
			drainBlocked := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)
			blocked := meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)
			if !kept {
				Expect(node.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
				Expect(drainBlocked).To(BeNil())
				Expect(blocked).To(BeNil())
				return
			}
			Expect(node.GetNode().Annotations).To(HaveKey(drainBlockedKey))
			Expect(drainBlocked).To(HaveField("Message", fmt.Sprintf("1/2 nodes blocked draining (%s); default/gone on %s: %s",
				nodeName, nodeName, drain.BlockReasonPodDisruptionBudget)))
			Expect(blocked).To(HaveField("Reason", wrapper.SkyhookReasonNonInterruptPodsRunning))
			Expect(blocked).To(HaveField("Message", fmt.Sprintf("1 node blocked by non-interrupt pods (%s). Waiting.", nodeName)))
		},
		Entry("keeps them while the other node's uninstall interrupt runs", v1alpha1.StateInProgress, true),
		Entry("clears them once the other node's uninstall interrupt completes", v1alpha1.StateComplete, false),
	)

	It("clears drain blockers on a node whose own uninstall interrupt is complete while another node's still runs", func() {
		other := newNode(v1alpha1.NodeState{
			standaloneDriver.GetUniqueName(): status(standaloneDriver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateInProgress),
		}, nil)
		other.Name = "uninstall-drain-other-node"
		sn, r := staleSnapshot(false, []v1alpha1.Package{uninstalling(standaloneDriver)}, v1alpha1.NodeState{
			standaloneDriver.GetUniqueName(): status(standaloneDriver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateComplete),
		}, other)

		// refreshSkyhookConditions' order. RunSkyhookPackages never drains this node for driver:
		// HandleUninstallRequests removes its finished entry before toUninstall is narrowed to it.
		Expect(sn.UpdateBlockedCondition()).To(Succeed())
		sn.UpdateDrainBlockedCondition(ctx, GinkgoLogr)
		Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())

		_, node := sn.GetNode(nodeName)
		Expect(node.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
		Expect(node.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
		Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)).To(BeNil())
		Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)).To(BeNil())
	})

	DescribeTable("reports no drain blocker for a node with no interrupt work waiting on a drain",
		func(deleting bool, packages []v1alpha1.Package, state v1alpha1.NodeState) {
			sn, r := staleSnapshot(deleting, packages, state)

			sn.UpdateDrainBlockedCondition(ctx, GinkgoLogr)
			_, node := sn.GetNode(nodeName)
			Expect(node.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
			Expect(node.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
			Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)).To(BeNil())

			Expect(r.updateDrainBlockedCondition(ctx, sn)).To(Succeed())
			Expect(meta.FindStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionBlocked)).To(BeNil())
		},
		Entry("every package complete", false, []v1alpha1.Package{base, driver}, bothComplete),
		Entry("only a package without an interrupt uninstalling", false, []v1alpha1.Package{uninstalling(base)}, v1alpha1.NodeState{
			base.GetUniqueName(): status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
		}),
		Entry("an interrupt package's uninstall interrupt complete while its parent uninstalls", false,
			[]v1alpha1.Package{uninstalling(base), uninstalling(driver)}, v1alpha1.NodeState{
				base.GetUniqueName():   status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
				driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateComplete),
			}),
		Entry("an interrupt package's uninstall finished", false,
			[]v1alpha1.Package{uninstalling(base), uninstalling(standaloneDriver)}, v1alpha1.NodeState{
				base.GetUniqueName(): status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
			}),
		Entry("an interrupt package's uninstall for the NodeWright's deletion finished", true,
			[]v1alpha1.Package{uninstallOnDelete(base), uninstallOnDelete(standaloneDriver)}, v1alpha1.NodeState{
				base.GetUniqueName(): status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
			}),
	)

	uniqueNames := func(pkgs []*v1alpha1.Package) []string {
		names := make([]string, 0, len(pkgs))
		for _, pkg := range pkgs {
			names = append(names, pkg.GetUniqueName())
		}
		return names
	}

	// uninstallCandidates stands in for HandleUninstallRequests' toUninstall without its side
	// effects, so the two are compared on the snapshot HandleUninstallRequests leaves behind.
	DescribeTable("uninstallCandidates matches HandleUninstallRequests on the state it leaves",
		func(deleting bool, packages []v1alpha1.Package, want []string, states ...v1alpha1.NodeState) {
			nw := newNodeWright(nil, packages...)
			if deleting {
				nw.DeletionTimestamp = ptr(metav1.Now())
			}
			nodes := make([]corev1.Node, 0, len(states))
			for i, state := range states {
				node := newNode(state, nil)
				node.Name = fmt.Sprintf("%s-%d", nodeName, i)
				nodes = append(nodes, *node)
			}
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
				&corev1.NodeList{Items: nodes},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			sn := cs.skyhooks[0]

			toUninstall, err := HandleUninstallRequests(sn)
			Expect(err).ToNot(HaveOccurred())
			Expect(uniqueNames(toUninstall)).To(ConsistOf(want))
			Expect(uniqueNames(uninstallCandidates(sn))).To(ConsistOf(uniqueNames(toUninstall)))
		},
		Entry("at StageUninstall on one node, already uninstalled on another", false,
			[]v1alpha1.Package{uninstalling(standaloneDriver)}, []string{driver.GetUniqueName()},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstall, v1alpha1.StateInProgress)},
			v1alpha1.NodeState{}),
		Entry("uninstall interrupt in progress on one node, complete on another", false,
			[]v1alpha1.Package{uninstalling(standaloneDriver)}, []string{driver.GetUniqueName()},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateInProgress)},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateComplete)}),
		Entry("uninstall interrupt complete on every node", false,
			[]v1alpha1.Package{uninstalling(standaloneDriver)}, []string{},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateComplete)},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstallInterrupt, v1alpha1.StateComplete)}),
		Entry("uninstall requested, complete install stage on one node, still installing on another", false,
			[]v1alpha1.Package{uninstalling(base), uninstalling(standaloneDriver)}, []string{base.GetUniqueName(), driver.GetUniqueName()},
			bothComplete,
			v1alpha1.NodeState{base.GetUniqueName(): status(base, v1alpha1.StageApply, v1alpha1.StateInProgress)}),
		Entry("the NodeWright's deletion, with uninstall enabled on only one package", true,
			[]v1alpha1.Package{uninstallOnDelete(base), standaloneDriver}, []string{base.GetUniqueName()},
			bothComplete,
			v1alpha1.NodeState{
				base.GetUniqueName():   status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
				driver.GetUniqueName(): status(driver, v1alpha1.StagePostInterrupt, v1alpha1.StateComplete),
			}),
		Entry("a cancelled uninstall still at StageUninstall on one node", false,
			[]v1alpha1.Package{uninstallOnDelete(standaloneDriver)}, []string{driver.GetUniqueName()},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StageUninstall, v1alpha1.StateInProgress)},
			v1alpha1.NodeState{driver.GetUniqueName(): status(driver, v1alpha1.StagePostInterrupt, v1alpha1.StateComplete)}),
	)

	// nodeNeedsInterruptDrain copies ProcessInterrupt's pre-drain gate, StageApply default
	// included. NextStage answers nil for an interrupt package in its uninstall cycle, so both
	// reach the gate only through that default; a NextStage that starts answering for these
	// entries has to be checked against both gates.
	DescribeTable("an interrupt package in its uninstall cycle reaches the pre-drain gate through the StageApply default",
		func(stage v1alpha1.Stage, state v1alpha1.State) {
			pkg := uninstalling(standaloneDriver)
			node := newNode(v1alpha1.NodeState{pkg.GetUniqueName(): status(pkg, stage, state)}, nil)
			// Not yet cordoned, so reaching ProcessInterrupt's gate shows as a cordon.
			delete(node.Annotations, fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName))
			node.Spec.Unschedulable = false
			cs, err := BuildState(
				&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*newNodeWright(nil, pkg)}},
				&corev1.NodeList{Items: []corev1.Node{*node}},
				&v1alpha1.DeploymentPolicyList{},
			)
			Expect(err).ToNot(HaveOccurred())
			sn := cs.skyhooks[0]
			_, skyhookNode := sn.GetNode(nodeName)

			Expect(skyhookNode.NextStage(&pkg)).To(BeNil())
			Expect(nodeNeedsInterruptDrain(skyhookNode, uninstallCandidates(sn), false)).To(BeTrue())

			r, _ := newReconciler(interceptor.Funcs{})
			ok, err := r.ProcessInterrupt(ctx, skyhookNode, &pkg, pkg.Interrupt, false, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeFalse())
			Expect(skyhookNode.GetNode().Spec.Unschedulable).To(BeTrue(), "ProcessInterrupt should cordon at its pre-drain gate")
		},
		Entry("uninstall in progress", v1alpha1.StageUninstall, v1alpha1.StateInProgress),
		Entry("uninstall erroring", v1alpha1.StageUninstall, v1alpha1.StateErroring),
		Entry("uninstall complete", v1alpha1.StageUninstall, v1alpha1.StateComplete),
		Entry("uninstall interrupt in progress", v1alpha1.StageUninstallInterrupt, v1alpha1.StateInProgress),
	)

	It("still records DeletionBlocked for a malformed nodeState on a node with recorded blockers", func() {
		stale, err := json.Marshal([]drain.BlockedPod{{Namespace: "default", Name: "gone", Reason: drain.BlockReasonPodDisruptionBudget}})
		Expect(err).ToNot(HaveOccurred())
		// A podNonInterruptLabels selector, so updateDrainBlockedCondition does not return at an
		// empty one but reaches its per-node check, which has to skip this node rather than end
		// refreshSkyhookConditions before HandleFinalizer runs.
		nw := newNodeWright(map[string]string{"workload": "golden"}, uninstallOnDelete(standaloneDriver))
		nw.DeletionTimestamp = ptr(metav1.Now())
		nw.Finalizers = []string{SkyhookFinalizer}
		node := newNode(nil, map[string]string{drainBlockedKey: string(stale)})
		node.Annotations[nodeStateAnnotationKey(skyhookName)] = "{not-valid-json"
		// An earlier pass already wrote this node's conditions, as one has for any node carrying a
		// blocker, so this pass's saves have nothing else to write to the node.
		prior, err := wrapper.NewSkyhookNode(node, nw)
		Expect(err).ToNot(HaveOccurred())
		prior.UpdateCondition()

		r, c := newReconciler(interceptor.Funcs{}, nw, node)
		cs := buildState(c)
		sn := cs.skyhooks[0]
		Expect(r.refreshSkyhookConditions(ctx, cs, sn)).To(Succeed())
		handled, err := r.HandleFinalizer(ctx, sn, cs)
		Expect(handled).To(BeFalse())
		Expect(err).To(MatchError(ContainSubstring("error reading node state for finalizer")))

		storedNW := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, storedNW)).To(Succeed())
		cond := meta.FindStatusCondition(storedNW.Status.Conditions, wrapper.SkyhookConditionDeletionBlocked)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal("MalformedNodeState"))
		storedNode := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, storedNode)).To(Succeed())
		Expect(storedNode.Annotations).To(HaveKeyWithValue(drainBlockedKey, string(stale)))
	})
})

// saveThenWrap gets a pass's in-memory Node mutations to the apiserver when RunSkyhookPackages
// returns early on an error; the next pass rebuilds state from the Node as persisted, so anything
// left only in memory is lost. Fake client only: the suite's envtest manager could reconcile a
// Node it selects between a spec's steps.
var _ = Describe("RunSkyhookPackages saving node mutations before an early error", func() {
	const (
		skyhookName = "save-then-wrap"
		nodeName    = "save-then-wrap-node"
	)
	cordonKey := fmt.Sprintf("%s/cordon_%s", v1alpha1.METADATA_PREFIX, skyhookName)

	// Named so a pass processes driver ahead of tuning.
	driver := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "a-driver", Version: "1.0.0"},
		Image:      "example/driver",
		Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
	}
	tuning := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "b-tuning", Version: "1.0.0"},
		Image:      "example/tuning",
	}

	newNodeWright := func(packages ...v1alpha1.Package) *v1alpha1.NodeWright {
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName, Generation: 1},
			Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
		}
		for _, pkg := range packages {
			nw.Spec.Packages[pkg.Name] = pkg
		}
		return nw
	}

	newWorkload := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: name + "-rs", Controller: ptr(true)},
				},
			},
			Spec: corev1.PodSpec{
				NodeName:   nodeName,
				Containers: []corev1.Container{{Name: "workload", Image: "busybox"}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	// runPass makes one RunSkyhookPackages pass over objects as a reconcile would read them, and
	// returns the Node as persisted afterwards along with the pass's error.
	runPass := func(funcs interceptor.Funcs, objects ...client.Object) (*corev1.Node, error) {
		GinkgoHelper()
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		c := interceptor.NewClient(newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				pod, ok := obj.(*corev1.Pod)
				if !ok {
					return nil
				}
				return []string{pod.Spec.NodeName}
			}).
			Build(), funcs)
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())

		nw := &v1alpha1.NodeWright{}
		Expect(c.Get(ctx, types.NamespacedName{Name: skyhookName}, nw)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		cs, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
			&corev1.NodeList{Items: []corev1.Node{*node}},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())

		_, runErr := r.RunSkyhookPackages(ctx, cs, NewNodePicker(GinkgoLogr, r.opts.GetRuntimeRequiredTolerations()), cs.skyhooks[0])

		persisted := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, persisted)).To(Succeed())
		return persisted, runErr
	}

	It("persists the blocker a drain recorded when another pod's eviction fails", func() {
		const pdbMessage = "The disruption budget guarded-pdb needs 1 healthy pods and has 1 currently"
		// Already cordoned by this NodeWright, so the pass drains rather than stopping at the cordon barrier.
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: map[string]string{cordonKey: "true"}},
			Spec:       corev1.NodeSpec{Unschedulable: true},
		}

		persisted, err := runPass(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
				if obj.GetName() == "guarded" {
					rejection := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
					rejection.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: policyv1.DisruptionBudgetCause, Message: pdbMessage}}
					return rejection
				}
				return apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
			},
		}, newNodeWright(driver), node, newWorkload("guarded"), newWorkload("broken"))

		Expect(err).To(MatchError(And(
			ContainSubstring("error processing if we should interrupt [a-driver:1.0.0]"),
			ContainSubstring("error evicting pod [default:broken]"),
		)))
		sn, err := wrapper.NewSkyhookNode(persisted, newNodeWright(driver))
		Expect(err).ToNot(HaveOccurred())
		blocked, err := sn.DrainBlocked()
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked).To(ConsistOf(drain.BlockedPod{
			Namespace: "default",
			Name:      "guarded",
			Reason:    drain.BlockReasonPodDisruptionBudget,
			Detail:    pdbMessage,
		}))
	})

	It("keeps the blockers an earlier pass recorded when the drain fails before evaluating any pod", func() {
		drainBlockedKey := fmt.Sprintf("%s/drainBlocked_%s", v1alpha1.METADATA_PREFIX, skyhookName)
		recorded, err := json.Marshal([]drain.BlockedPod{{Namespace: "default", Name: "guarded", Reason: drain.BlockReasonPodDisruptionBudget}})
		Expect(err).ToNot(HaveOccurred())
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: map[string]string{
				cordonKey:       "true",
				drainBlockedKey: string(recorded),
				fmt.Sprintf("%s/drainStart_%s", v1alpha1.METADATA_PREFIX, skyhookName): "not-a-time",
			}},
			Spec: corev1.NodeSpec{Unschedulable: true},
		}

		persisted, err := runPass(interceptor.Funcs{}, newNodeWright(driver), node, newWorkload("guarded"))

		Expect(err).To(MatchError(ContainSubstring("error reading drain start for node [save-then-wrap-node]")))
		Expect(persisted.Annotations).To(HaveKeyWithValue(drainBlockedKey, string(recorded)))
	})

	It("persists the cordon an interrupt package made when a later package's Job create fails", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}

		persisted, err := runPass(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					return apierrors.NewInternalError(errors.New("admission webhook unavailable"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}, newNodeWright(driver, tuning), node)

		Expect(err).To(MatchError(ContainSubstring("error applying package [b-tuning:1.0.0]")))
		Expect(persisted.Spec.Unschedulable).To(BeTrue())
		Expect(persisted.Annotations).To(HaveKeyWithValue(cordonKey, "true"))
	})
})

// Fake client only: the specs fail single writes in the middle of a pass.
var _ = Describe("RunSkyhookPackages saving picks before their Jobs", func() {
	const rollout, first, second = "save-picks", "save-picks-a", "save-picks-z"

	var (
		funcs    interceptor.Funcs
		c        client.Client
		r        *SkyhookReconciler
		recorder *events.FakeRecorder
	)

	BeforeEach(func() {
		funcs = interceptor.Funcs{}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		c = interceptor.NewClient(newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: first}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: second}},
				&v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{Name: rollout, Generation: 1},
					Spec: v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{"pkg": {
						PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "example/pkg",
					}}},
				}).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).
			Build(), interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if funcs.Patch != nil {
					return funcs.Patch(ctx, cl, obj, patch, opts...)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if funcs.SubResourcePatch != nil {
					return funcs.SubResourcePatch(ctx, cl, subResource, obj, patch, opts...)
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		recorder = events.NewFakeRecorder(100)
		var err error
		r, err = NewSkyhookReconciler(scheme, c, c, recorder, opts)
		Expect(err).ToNot(HaveOccurred())
	})

	// readState builds the state from what is stored, as every pass does.
	readState := func() *clusterState {
		GinkgoHelper()
		var nodeWrights v1alpha1.NodeWrightList
		Expect(c.List(ctx, &nodeWrights)).To(Succeed())
		var nodes corev1.NodeList
		Expect(c.List(ctx, &nodes)).To(Succeed())
		state, err := BuildState(&nodeWrights, &nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		return state
	}

	runPass := func() error {
		GinkgoHelper()
		state := readState()
		_, err := r.RunSkyhookPackages(ctx, state, NewNodePicker(GinkgoLogr, nil), state.skyhooks[0])
		return err
	}

	jobOrders := func() map[string]string {
		GinkgoHelper()
		var jobs batchv1.JobList
		Expect(c.List(ctx, &jobs)).To(Succeed())
		orders := map[string]string{}
		for _, job := range jobs.Items {
			for _, container := range job.Spec.Template.Spec.InitContainers {
				for _, env := range container.Env {
					if env.Name == envSkyhookNodeOrder {
						orders[job.Labels[jobNodeLabel]] = env.Value
					}
				}
			}
		}
		return orders
	}

	DescribeTable("starts no Job when the picks cannot be saved", func(failure error, warns bool) {
		funcs.SubResourcePatch = func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*v1alpha1.NodeWright); ok {
				return failure
			}
			return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		}

		Expect(runPass()).To(MatchError(And(ContainSubstring("saving picked nodes for nodewright save-picks"), ContainSubstring(failure.Error()))))
		Expect(jobOrders()).To(BeEmpty())
		if warns {
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning StatusTooLarge")))
		}
		Expect(recorder.Events).ToNot(Receive())

		funcs.SubResourcePatch = nil
		Expect(runPass()).To(Succeed())
		Expect(jobOrders()).To(Equal(map[string]string{first: "0", second: "1"}))
	},
		Entry("over etcd's request limit", apierrors.NewInternalError(errors.New("etcdserver: request is too large")), true),
		Entry("over the etcd client's limit", apierrors.NewInternalError(errors.New("rpc error: code = ResourceExhausted desc = trying to send message larger than max (2355850 vs. 2097152)")), true),
		Entry("over the apiserver's limit", apierrors.NewRequestEntityTooLargeError("limit is 3145728"), true),
		Entry("for another reason", apierrors.NewInternalError(errors.New("etcdserver: request timed out")), false),
	)

	It("keeps every node's number when a node save fails after the Jobs were created", func() {
		funcs.Patch = func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Node); ok && obj.GetName() == first {
				return apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
			}
			return cl.Patch(ctx, obj, patch, opts...)
		}
		Expect(runPass()).To(MatchError(ContainSubstring("error patching node [save-picks-a]")))
		Expect(jobOrders()).To(Equal(map[string]string{first: "0", second: "1"}))

		funcs.Patch = nil
		Expect(runPass()).To(Succeed())
		stored := readState().skyhooks[0].GetSkyhook()
		Expect(stored.Status.NodePriority).To(HaveLen(2))
		Expect(stored.NodeOrder(first)).To(Equal(0))
		Expect(stored.NodeOrder(second)).To(Equal(1))
	})

	It("starts no Job over a reset that landed after the pass read the NodeWright", func() {
		stored := readState().skyhooks[0].GetSkyhook().NodeWright
		used := stored.DeepCopy()
		used.Status.NodeOrderOffset = 3
		Expect(c.Status().Patch(ctx, used, client.MergeFrom(stored))).To(Succeed())
		state := readState()
		reset := client.RawPatch(types.MergePatchType, []byte(`{"status":{"nodeOrderOffset":0,"nodePriority":null}}`))
		Expect(c.Status().Patch(ctx, used, reset)).To(Succeed())

		result, err := r.RunSkyhookPackages(ctx, state, NewNodePicker(GinkgoLogr, nil), state.skyhooks[0])
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).ToNot(BeZero())
		Expect(jobOrders()).To(BeEmpty())

		Expect(runPass()).To(Succeed())
		Expect(jobOrders()).To(Equal(map[string]string{first: "0", second: "1"}))
	})

	Context("when only a later status write is too large", func() {
		tooLarge := apierrors.NewInternalError(errors.New("etcdserver: request is too large"))
		failStatusWritesAfter := func(allowed int) {
			funcs.SubResourcePatch = func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, ok := obj.(*v1alpha1.NodeWright); ok {
					if allowed == 0 {
						return tooLarge
					}
					allowed--
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			}
		}

		It("warns when the save at the end of the pass fails", func() {
			failStatusWritesAfter(1)
			Expect(runPass()).To(MatchError(ContainSubstring(tooLarge.Error())))
			Expect(jobOrders()).To(HaveLen(2), "the picks were saved, so the Jobs started")
			warnings := 0
			for len(recorder.Events) > 0 {
				if strings.Contains(<-recorder.Events, "Warning StatusTooLarge") {
					warnings++
				}
			}
			Expect(warnings).To(Equal(1))
		})

		It("warns when the batch reset of a version change fails", func() {
			state := readState()
			nodeWright := state.skyhooks[0].GetSkyhook()
			nodeWright.VersionChangeResetPending = true
			nodeWright.Status.CompleteNodes = "0/2"
			failStatusWritesAfter(0)
			_, errs := r.SaveNodesAndSkyhook(ctx, state, state.skyhooks[0])
			Expect(errs).To(ConsistOf(MatchError(ContainSubstring("persisting version-change batch reset"))))
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning StatusTooLarge")))
		})
	})

	It("removes a node that was picked and finished in the same pass", func() {
		state := readState()
		nodeWright := state.skyhooks[0].GetSkyhook()
		nodeWright.AddNodePriorities([]string{first, second}, metav1.Now())
		Expect(r.savePicks(ctx, state, nodeWright)).To(Succeed())
		nodeWright.RemoveNodePriority(first)
		_, errs := r.SaveNodesAndSkyhook(ctx, state, state.skyhooks[0])
		Expect(errs).To(BeEmpty())

		stored := readState().skyhooks[0].GetSkyhook()
		Expect(stored.Status.NodePriority).To(And(HaveLen(1), HaveKey(second)))
		Expect(stored.NodeOrder(second)).To(Equal(1))
	})
})

var _ = Describe("Persistent reboot cleanup denial", func() {
	DescribeTable("continues processing unrelated nodes", func(terminal, suspended, disabled bool) {
		name := "review-cleanup"
		pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "tuning", Version: "1.0.0"}, Image: "ghcr.io/org/tuning"}
		steady := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "review-steady", Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + name: version.VERSION}}}
		rebooted := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "review-rebooted", Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + name: version.VERSION}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "after"}}}
		sn, err := wrapper.NewSkyhookNodeOnly(rebooted, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(sn.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		sn.SetStatus(v1alpha1.StatusComplete)
		nw := &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1, Finalizers: []string{SkyhookFinalizer}}, Spec: v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{pkg.Name: pkg}}, Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{steady.Name: "", rebooted.Name: "before"}}}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "review-stale-job", Namespace: "nodewright", Labels: map[string]string{v1alpha1.METADATA_PREFIX + "/name": name, jobNodeLabel: nodeLabelValue(rebooted.Name)}}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeName: rebooted.Name}}}}
		job.Spec.Suspend = kptr.To(suspended)
		Expect(SetPackages(job, nw, pkg.Image, v1alpha1.StageConfig, &pkg)).To(Succeed())
		if terminal {
			job.Annotations[annotationStateRecorded] = annotationValueTrue
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())
		objects := []client.Object{nw, steady, rebooted, job}
		activeName := name
		if disabled {
			nw.Annotations = map[string]string{v1alpha1.METADATA_PREFIX + "/disable": "true"}
			enabled := nw.DeepCopy()
			enabled.Name = name + "-enabled"
			enabled.Annotations = nil
			enabled.Status.NodeBootIds[rebooted.Name] = "after"
			activeName = enabled.Name
			for _, node := range []*corev1.Node{steady, rebooted} {
				node.Annotations[v1alpha1.METADATA_PREFIX+"/version_"+enabled.Name] = version.VERSION
			}
			objects = append(objects, enabled)
		}
		base := newFakeClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.NodeWright{}).WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string { return []string{obj.(*corev1.Pod).Spec.NodeName} }).Build()
		denied := 0
		denyDelete := true
		c := interceptor.NewClient(base, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if stale, ok := obj.(*batchv1.Job); ok && stale.Name == job.Name && denyDelete {
					denied++
					return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, stale.Name, fmt.Errorf("delete denied for this job only"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, isNode := obj.(*corev1.Node); isNode && subResource == "status" {
					if err := cl.Patch(ctx, obj.DeepCopyObject().(client.Object), patch); err != nil {
						return err
					}
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), SkyhookOperatorOptions{Namespace: "nodewright", CopyDirRoot: "/var/lib/skyhook", AgentLogRoot: "/var/log/skyhook", RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule", AgentImage: "ghcr.io/nvidia/nodewright/agent:1.2.3", MaxInterval: 10 * time.Minute, ReapplyOnReboot: true, JobOperatorOptions: JobOperatorOptions{JobTTLSucceeded: time.Hour, JobTTLFailed: 24 * time.Hour, JobStageTimeout: time.Hour, JobBackoffLimit: 3}})
		Expect(err).ToNot(HaveOccurred())
		var failures []error
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			if err != nil {
				failures = append(failures, err)
			}
		}
		jobs := &batchv1.JobList{}
		Expect(base.List(ctx, jobs)).To(Succeed())
		targetNode := steady.Name
		if disabled {
			targetNode = rebooted.Name
		}
		progressed := false
		for _, candidate := range jobs.Items {
			if candidate.Labels[nameLabel] == activeName && jobNodeName(&candidate) == targetNode {
				progressed = true
			}
		}
		Expect(denied).To(BeNumerically(">", 1))
		Expect(failures).To(BeEmpty())
		Expect(progressed).To(BeTrue())
		persistedJob := &batchv1.Job{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(job), persistedJob)).To(Succeed())
		Expect(persistedJob.Spec.Suspend).To(Equal(kptr.To(suspended)))
		invalid, err := IsInvalidPackage(persistedJob)
		Expect(err).NotTo(HaveOccurred())
		Expect(invalid).To(BeFalse())
		persistedNW := &v1alpha1.NodeWright{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nw), persistedNW)).To(Succeed())
		Expect(persistedNW.Status.NodeBootIds[rebooted.Name]).To(Equal("before"))

		denyDelete = false
		for _, original := range []*corev1.Node{steady, rebooted} {
			current := &corev1.Node{}
			Expect(base.Get(ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
			before := current.DeepCopy()
			if original.Name == steady.Name || disabled {
				completed, err := wrapper.NewSkyhookNodeOnly(current, activeName)
				Expect(err).NotTo(HaveOccurred())
				Expect(completed.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
				completed.SetStatus(v1alpha1.StatusComplete)
				Expect(base.Patch(ctx, current, client.MergeFrom(before))).To(Succeed())
			}
		}
		for _, completedJob := range jobs.Items {
			if completedJob.Name != job.Name {
				Expect(base.Delete(ctx, &completedJob)).To(Succeed())
			}
		}
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(apierrors.IsNotFound(base.Get(ctx, client.ObjectKeyFromObject(job), persistedJob))).To(BeTrue())
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nw), persistedNW)).To(Succeed())
		Expect(persistedNW.Status.NodeBootIds[rebooted.Name]).To(Equal("after"))
		if !disabled {
			Expect(base.List(ctx, jobs)).To(Succeed())
			reapplied := false
			for _, candidate := range jobs.Items {
				if candidate.Labels[nameLabel] == name && jobNodeName(&candidate) == rebooted.Name {
					reapplied = true
				}
			}
			Expect(reapplied).To(BeTrue())
		}
	},
		Entry("terminal processed job", true, false, false),
		Entry("active job", false, false, false),
		Entry("suspended job", false, true, false),
		Entry("disabled NodeWright with terminal job", true, false, true),
		Entry("disabled NodeWright with active job", false, false, true),
		Entry("disabled NodeWright with suspended job", false, true, true),
	)
})

var _ = Describe("Reboot before the first package Job", func() {
	It("clears the previous boot's drain deadline before consuming its reboot", func() {
		const name = "review-preapply-drain"
		const nodeName = "review-draining-node"
		pkg := v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "driver", Version: "1.0.0"},
			Image:      "example/driver", Interrupt: &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
		}
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.NodeWrightSpec{
				Packages:              v1alpha1.Packages{pkg.Name: pkg},
				PodNonInterruptLabels: metav1.LabelSelector{MatchLabels: map[string]string{"non-interrupt": "true"}},
				DrainConfig:           &v1alpha1.DrainConfig{Force: kptr.To(false), Timeout: &metav1.Duration{Duration: time.Minute}},
			},
			Status: v1alpha1.NodeWrightStatus{NodeBootIds: map[string]string{nodeName: "boot-before"}},
		}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: map[string]string{
				v1alpha1.METADATA_PREFIX + "/version_" + name: version.VERSION,
				v1alpha1.METADATA_PREFIX + "/cordon_" + name:  "true",
			}},
			Spec:   corev1.NodeSpec{Unschedulable: true},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-before"}},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "blocking-workload", Namespace: "default"},
			Spec:       corev1.PodSpec{NodeName: nodeName, Containers: []corev1.Container{{Name: "workload", Image: "busybox"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		c := newFakeClientBuilder().WithScheme(scheme).WithObjects(nw, node, pod).
			WithStatusSubresource(&v1alpha1.NodeWright{}, &corev1.Node{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).Build()
		clock := testingclock.NewFakeClock(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
		r := &SkyhookReconciler{Client: c, dal: dal.New(c), recorder: events.NewFakeRecorder(100), clock: clock,
			opts: SkyhookOperatorOptions{Namespace: "nodewright", ReapplyOnReboot: true}}
		build := func() *clusterState {
			Expect(c.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			state, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*nw}},
				&corev1.NodeList{Items: []corev1.Node{*node}}, &v1alpha1.DeploymentPolicyList{})
			Expect(err).NotTo(HaveOccurred())
			return state
		}
		state := build()
		wrapped := state.skyhooks[0].GetNodes()[0]
		before := wrapped.GetNode().DeepCopy()
		ready, err := r.EnsureNodeIsReadyForInterrupt(ctx, wrapped, &pkg)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(wrapped.Status()).To(Equal(v1alpha1.StatusInProgress))
		Expect(wrapped.GetNode().Annotations).NotTo(HaveKey(nodeStateAnnotationKey(name)))
		Expect(wrapped.GetNode().Annotations).To(HaveKey(v1alpha1.METADATA_PREFIX + "/drainStart_" + name))
		Expect(wrapped.GetNode().Annotations).To(HaveKey(v1alpha1.METADATA_PREFIX + "/drainBlocked_" + name))
		Expect(c.Patch(ctx, wrapped.GetNode(), client.MergeFrom(before))).To(Succeed())
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		node.Status.NodeInfo.BootID = "boot-after"
		Expect(c.Status().Update(ctx, node)).To(Succeed())
		clock.Step(2 * time.Minute)
		state = build()
		_, pending, unreset, err := r.TrackReboots(ctx, state)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())
		Expect(unreset).To(BeEmpty())
		Expect(c.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
		Expect(nw.Status.NodeBootIds[nodeName]).To(Equal("boot-after"))
		state = build()
		wrapped = state.skyhooks[0].GetNodes()[0]
		_, err = r.EnsureNodeIsReadyForInterrupt(ctx, wrapped, &pkg)
		Expect(err).NotTo(HaveOccurred())
		Expect(wrapped.Status()).To(Equal(v1alpha1.StatusInProgress), "a reboot must start a fresh drain deadline, rather than timing out against the prior boot")
		started, err := wrapped.DrainStartedAt()
		Expect(err).NotTo(HaveOccurred())
		Expect(started.Time).To(Equal(clock.Now()))
	})
})

var _ = Describe("aggregateNodeStatus", func() {
	DescribeTable("a node's Status across the NodeWrights that count on it",
		func(statuses []v1alpha1.Status, want v1alpha1.Status, counted bool) {
			got, ok := aggregateNodeStatus(statuses)
			Expect(ok).To(Equal(counted))
			Expect(got).To(Equal(want))
		},
		Entry("no NodeWright counts", nil, v1alpha1.Status(""), false),
		Entry("every one is complete", []v1alpha1.Status{v1alpha1.StatusComplete, v1alpha1.StatusComplete}, v1alpha1.StatusComplete, true),
		Entry("one is in progress", []v1alpha1.Status{v1alpha1.StatusComplete, v1alpha1.StatusInProgress}, v1alpha1.StatusInProgress, true),
		Entry("erroring comes before in progress", []v1alpha1.Status{v1alpha1.StatusInProgress, v1alpha1.StatusErroring}, v1alpha1.StatusErroring, true),
		Entry("blocked comes before in progress", []v1alpha1.Status{v1alpha1.StatusInProgress, v1alpha1.StatusBlocked}, v1alpha1.StatusBlocked, true),
		Entry("in progress comes before paused", []v1alpha1.Status{v1alpha1.StatusPaused, v1alpha1.StatusInProgress}, v1alpha1.StatusInProgress, true),
		Entry("paused comes before waiting", []v1alpha1.Status{v1alpha1.StatusWaiting, v1alpha1.StatusPaused}, v1alpha1.StatusPaused, true),
		Entry("one is waiting", []v1alpha1.Status{v1alpha1.StatusComplete, v1alpha1.StatusWaiting}, v1alpha1.StatusWaiting, true),
		Entry("one is unknown", []v1alpha1.Status{v1alpha1.StatusComplete, v1alpha1.StatusUnknown}, v1alpha1.StatusUnknown, true),
		Entry("a Status outside the precedence reads unknown", []v1alpha1.Status{v1alpha1.StatusComplete, v1alpha1.StatusDisabled}, v1alpha1.StatusUnknown, true),
	)
})

// Fake client only: the suite's envtest manager could reconcile a Node these specs select between
// their steps.
var _ = Describe("HandleNodeStatusLabels", func() {
	const nodeName = "node-status-labels-node"
	nodeLabels := map[string]string{"node-status-labels-test": "true"}
	t0 := time.Date(2026, time.November, 20, 9, 30, 0, 0, time.UTC)
	earlier := "2026-11-01T08:00:00Z"

	newNodeWright := func(name string, annotations map[string]string) *v1alpha1.NodeWright {
		return &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: nodeLabels},
				Packages: v1alpha1.Packages{
					"pkg": {PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "example/pkg"},
				},
			},
		}
	}

	// newNode builds the node with each NodeWright's Status on it, as the per-NodeWright status
	// annotation records it.
	newNode := func(selected bool, statuses map[string]v1alpha1.Status, labels, annotations map[string]string) *corev1.Node {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{}, Annotations: map[string]string{}}}
		if selected {
			maps.Copy(node.Labels, nodeLabels)
		}
		for name, status := range statuses {
			node.Annotations[fmt.Sprintf("%s/status_%s", v1alpha1.METADATA_PREFIX, name)] = string(status)
		}
		maps.Copy(node.Labels, labels)
		maps.Copy(node.Annotations, annotations)
		return node
	}

	newReconciler := func(funcs interceptor.Funcs, objects ...client.Object) (*SkyhookReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())
		fakeClient := newFakeClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			Build()
		c := interceptor.NewClient(fakeClient, funcs)
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), opts)
		Expect(err).ToNot(HaveOccurred())
		r.clock = testingclock.NewFakePassiveClock(t0)
		return r, c
	}

	// label runs the handler on the pass's snapshot, read back from the client as a reconcile
	// would see it, and returns the node as it then is.
	label := func(r *SkyhookReconciler, c client.Client, keep ...string) *corev1.Node {
		GinkgoHelper()
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		cs, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		Expect(r.HandleNodeStatusLabels(ctx, cs, nodes, keep)).To(Succeed())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		return node
	}

	It("labels the node with its Status across the NodeWrights that select it", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), newNodeWright("b", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete, "b": v1alpha1.StatusInProgress}, nil, nil))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusInProgress)))
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
		Expect(node.Annotations).ToNot(HaveKey(v1alpha1.BootstrappedAtAnnotation))
	})

	It("marks the node bootstrapped the first time its Status is complete", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), newNodeWright("b", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete, "b": v1alpha1.StatusComplete}, nil, nil))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusComplete)))
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
		Expect(node.Annotations).To(HaveKeyWithValue(v1alpha1.BootstrappedAtAnnotation, t0.Format(time.RFC3339)))
	})

	It("keeps the bootstrapped marker and its time when the node goes back to work", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), newNodeWright("b", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete, "b": v1alpha1.StatusInProgress},
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusComplete), v1alpha1.BootstrappedLabel: "true"},
				map[string]string{v1alpha1.BootstrappedAtAnnotation: earlier}))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusInProgress)))
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
		Expect(node.Annotations).To(HaveKeyWithValue(v1alpha1.BootstrappedAtAnnotation, earlier))
	})

	It("sets the bootstrapped label again without restamping a time that is still there", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete},
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusComplete)},
				map[string]string{v1alpha1.BootstrappedAtAnnotation: earlier}))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
		Expect(node.Annotations).To(HaveKeyWithValue(v1alpha1.BootstrappedAtAnnotation, earlier))
	})

	It("leaves a disabled NodeWright out", func() {
		disabled := map[string]string{v1alpha1.METADATA_PREFIX + "/disable": "true"}
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), newNodeWright("b", disabled),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete, "b": v1alpha1.StatusDisabled}, nil, nil))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusComplete)))
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
	})

	It("does not count a paused NodeWright as complete", func() {
		paused := map[string]string{v1alpha1.METADATA_PREFIX + "/pause": "true"}
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), newNodeWright("b", paused),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete, "b": v1alpha1.StatusPaused}, nil, nil))

		node := label(r, c)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusPaused)))
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
	})

	It("removes the status label from a node no NodeWright selects any more, and keeps the bootstrapped marker", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil),
			newNode(false, nil,
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusComplete), v1alpha1.BootstrappedLabel: "true"},
				map[string]string{v1alpha1.BootstrappedAtAnnotation: earlier}))

		node := label(r, c)
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.NodeStatusLabel))
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
		Expect(node.Annotations).To(HaveKeyWithValue(v1alpha1.BootstrappedAtAnnotation, earlier))
	})

	It("writes nothing on a node no NodeWright selects", func() {
		patches := 0
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, newNodeWright("a", nil), newNode(false, nil, nil, nil))

		node := label(r, c)
		Expect(patches).To(BeZero())
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.NodeStatusLabel))
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
	})

	It("sends no patch when the labels are already current", func() {
		patches := 0
		r, c := newReconciler(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}, newNodeWright("a", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete},
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusComplete), v1alpha1.BootstrappedLabel: "true"},
				map[string]string{v1alpha1.BootstrappedAtAnnotation: earlier}))

		label(r, c)
		Expect(patches).To(BeZero())
	})

	It("leaves a node whose reboot reset has not landed as it is", func() {
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil),
			newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete},
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusInProgress)}, nil))

		node := label(r, c, nodeName)
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.NodeStatusLabel, string(v1alpha1.StatusInProgress)))
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
	})

	It("leaves a node alone that replaced the listed one under the same name", func() {
		listed := newNode(true, map[string]v1alpha1.Status{"a": v1alpha1.StatusComplete}, nil, nil)
		listed.UID = "listed-node"
		r, c := newReconciler(interceptor.Funcs{}, newNodeWright("a", nil), listed)
		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		cs, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())

		// The listed node goes, and a new one joins under its name before the labels are written.
		Expect(c.Delete(ctx, listed)).To(Succeed())
		replacement := newNode(true, nil, nil, nil)
		replacement.UID = "replacement-node"
		Expect(c.Create(ctx, replacement)).To(Succeed())

		Expect(r.HandleNodeStatusLabels(ctx, cs, nodes, nil)).To(Succeed())
		live := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, live)).To(Succeed())
		Expect(live.UID).To(Equal(types.UID("replacement-node")))
		Expect(live.Labels).ToNot(HaveKey(v1alpha1.NodeStatusLabel))
		Expect(live.Labels).ToNot(HaveKey(v1alpha1.BootstrappedLabel))
		Expect(live.Annotations).ToNot(HaveKey(v1alpha1.BootstrappedAtAnnotation))
	})

	It("removes the status label once the last NodeWright is gone", func() {
		r, c := newReconciler(interceptor.Funcs{},
			newNode(true, nil,
				map[string]string{v1alpha1.NodeStatusLabel: string(v1alpha1.StatusComplete), v1alpha1.BootstrappedLabel: "true"},
				map[string]string{v1alpha1.BootstrappedAtAnnotation: earlier}))

		_, err := r.Reconcile(ctx, globalReconcileKey)
		Expect(err).ToNot(HaveOccurred())
		node := &corev1.Node{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
		Expect(node.Labels).ToNot(HaveKey(v1alpha1.NodeStatusLabel))
		Expect(node.Labels).To(HaveKeyWithValue(v1alpha1.BootstrappedLabel, "true"))
		Expect(node.Annotations).To(HaveKeyWithValue(v1alpha1.BootstrappedAtAnnotation, earlier))
	})
})

var _ = Describe("per-node metadata ConfigMaps", func() {
	const (
		name      = "node-meta"
		namespace = "nodewright"
	)
	nodeMetaLabel := v1alpha1.METADATA_PREFIX + "/skyhook-node-meta"
	pkg := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"}, Image: "example/demo"}

	options := func(on bool) SkyhookOperatorOptions {
		return SkyhookOperatorOptions{
			Namespace: namespace, CopyDirRoot: "/var/lib/skyhook", AgentLogRoot: "/var/log/skyhook",
			RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "ghcr.io/nvidia/nodewright/agent:1.2.3", MaxInterval: 10 * time.Minute,
			NodeMetadataConfigMaps: on,
			JobOperatorOptions:     JobOperatorOptions{JobTTLSucceeded: time.Hour, JobTTLFailed: 24 * time.Hour, JobStageTimeout: time.Hour, JobBackoffLimit: 3},
		}
	}

	newScheme := func() *runtime.Scheme {
		s := runtime.NewScheme()
		Expect(corev1.AddToScheme(s)).To(Succeed())
		Expect(batchv1.AddToScheme(s)).To(Succeed())
		Expect(v1alpha1.AddToScheme(s)).To(Succeed())
		Expect(skyhookv1.AddToScheme(s)).To(Succeed())
		return s
	}

	newReconciler := func(s *runtime.Scheme, c client.Client, on bool) *SkyhookReconciler {
		r, err := NewSkyhookReconciler(s, c, c, events.NewFakeRecorder(100), options(on))
		Expect(err).NotTo(HaveOccurred())
		return r
	}

	newNodeWright := func() *v1alpha1.NodeWright {
		return &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: "node-meta-uid", Generation: 1, Finalizers: []string{SkyhookFinalizer},
				Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version": version.VERSION},
			},
			Spec: v1alpha1.NodeWrightSpec{
				InterruptionBudget: v1alpha1.InterruptionBudget{Count: kptr.To(1)},
				Packages:           v1alpha1.Packages{pkg.Name: pkg},
			},
		}
	}

	configMapName := func(nodeName string) string { return generateSafeName(253, name, nodeName, "metadata") }

	// Controlled by the NodeWright, as the operator writes them.
	metadataConfigMap := func(nodeName string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: configMapName(nodeName), Namespace: namespace, Labels: map[string]string{nodeMetaLabel: name},
				UID: types.UID("cm-" + nodeName),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: v1alpha1.GroupVersion.String(), Kind: "NodeWright", Name: name, UID: "node-meta-uid", Controller: kptr.To(true),
				}},
			},
			Data: map[string]string{"annotations.json": "{}", "labels.json": "{}", "packages.json": "{}"},
		}
	}

	metadataConfigMapNames := func(c client.Client) []string {
		list := &corev1.ConfigMapList{}
		Expect(c.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{nodeMetaLabel: name})).To(Succeed())
		names := make([]string, 0, len(list.Items))
		for _, cm := range list.Items {
			names = append(names, cm.Name)
		}
		return names
	}

	namesConfigMap := func(spec corev1.PodSpec, cmName string) bool {
		for _, v := range spec.Volumes {
			if v.ConfigMap != nil && v.ConfigMap.Name == cmName {
				return true
			}
		}
		return false
	}

	mountsNodeMetadata := func(spec corev1.PodSpec) bool {
		for _, ctr := range slices.Concat(spec.InitContainers, spec.Containers) {
			for _, m := range ctr.VolumeMounts {
				if m.MountPath == "/skyhook-package/node-metadata" {
					return true
				}
			}
		}
		return false
	}

	DescribeTable("a reconcile that starts a package Job", func(on bool) {
		nw := newNodeWright()
		nw.Status.NodeBootIds = map[string]string{"node-a": ""}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-a",
				Labels:      map[string]string{"pool": "gpu"},
				Annotations: map[string]string{v1alpha1.METADATA_PREFIX + "/version_" + name: version.VERSION},
			},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		}
		s := newScheme()
		// Counted at create, since a ConfigMap written and then swept again would leave no trace.
		created := 0
		c := newFakeClientBuilder().WithScheme(s).WithObjects(nw, node).
			WithStatusSubresource(&v1alpha1.NodeWright{}).
			WithIndex(&corev1.Pod{}, fieldSelectorNodeName, func(obj client.Object) []string {
				return []string{obj.(*corev1.Pod).Spec.NodeName}
			}).
			WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.GetLabels()[nodeMetaLabel]; ok {
					created++
				}
				return cl.Create(ctx, obj, opts...)
			}}).Build()
		r := newReconciler(s, c, on)
		for range 12 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}

		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		Expect(jobs.Items).To(HaveLen(1))
		template := jobs.Items[0].Spec.Template.Spec
		Expect(namesConfigMap(template, configMapName(node.Name))).To(Equal(on))
		Expect(mountsNodeMetadata(template)).To(Equal(on))
		Expect(created > 0).To(Equal(on))
		if on {
			Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName(node.Name)))
		} else {
			Expect(metadataConfigMapNames(c)).To(BeEmpty())
		}
	},
		Entry("writes no ConfigMap and mounts none when off", false),
		Entry("writes the ConfigMap and mounts it when on", true),
	)

	It("deletes them when off, except one an unfinished Job still names, until that Job finishes", func() {
		inFlight := createJobFromPackage(options(true), &pkg, wrapper.NewSkyhookWrapper(newNodeWright()), "node-a", v1alpha1.StageApply)
		Expect(namesConfigMap(inFlight.Spec.Template.Spec, configMapName("node-a"))).To(BeTrue())
		// Carries the label but is not the NodeWright's: another controller owns one, nothing owns the other.
		foreign := metadataConfigMap("node-foreign")
		foreign.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "other", UID: "other-uid", Controller: kptr.To(true)}}
		unowned := metadataConfigMap("node-unowned")
		unowned.OwnerReferences = nil
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).
			WithObjects(newNodeWright(), metadataConfigMap("node-a"), metadataConfigMap("node-b"), foreign, unowned, inFlight).
			WithStatusSubresource(&batchv1.Job{}).Build()
		r := newReconciler(s, c, false)

		updated, err := r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeTrue())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName("node-a"), foreign.Name, unowned.Name))

		// Nothing more can go while the Job runs, so later passes are not cut short.
		updated, err = r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeFalse())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName("node-a"), foreign.Name, unowned.Name))

		Expect(c.Get(ctx, client.ObjectKeyFromObject(inFlight), inFlight)).To(Succeed())
		inFlight.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}
		Expect(c.Status().Update(ctx, inFlight)).To(Succeed())

		updated, err = r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeTrue())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(foreign.Name, unowned.Name))
	})

	It("leaves them to garbage collection when off and the NodeWright is gone", func() {
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).WithObjects(metadataConfigMap("node-a")).Build()
		r := newReconciler(s, c, false)

		updated, err := r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeFalse())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName("node-a")))
	})

	// Another controller's finalizer keeps a deleted ConfigMap terminating, and the fake client
	// does the same, so the next pass still lists it.
	DescribeTable("does not delete a terminating ConfigMap again, so later passes are not cut short", func(on bool) {
		held := metadataConfigMap("node-gone")
		held.Finalizers = []string{"example.com/hold"}
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).WithObjects(newNodeWright(), held).Build()
		r := newReconciler(s, c, on)

		updated, err := r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeTrue())
		terminating := &corev1.ConfigMap{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(held), terminating)).To(Succeed())
		Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())

		for range 2 {
			updated, err = r.ValidateNodeConfigmaps(ctx, name, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(BeFalse())
		}
	},
		Entry("with the option off", false),
		Entry("with the option on, as an orphan", true),
	)

	It("binds each delete to the UID it checked, and a failed or refused delete does not fail the pass", func() {
		preconditions := map[string]types.UID{}
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).
			WithObjects(newNodeWright(), metadataConfigMap("node-a"), metadataConfigMap("node-b"), metadataConfigMap("node-c")).
			WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteOpts := &client.DeleteOptions{}
				deleteOpts.ApplyOptions(opts)
				if deleteOpts.Preconditions != nil && deleteOpts.Preconditions.UID != nil {
					preconditions[obj.GetName()] = *deleteOpts.Preconditions.UID
				}
				switch obj.GetName() {
				case configMapName("node-b"):
					return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("denied by policy"))
				case configMapName("node-c"):
					// What the apiserver returns when the UID precondition no longer matches.
					return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("precondition failed: UID"))
				}
				return cl.Delete(ctx, obj, opts...)
			}}).Build()
		r := newReconciler(s, c, false)

		updated, err := r.ValidateNodeConfigmaps(ctx, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeTrue())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName("node-b"), configMapName("node-c")))
		Expect(preconditions).To(Equal(map[string]types.UID{
			configMapName("node-a"): "cm-node-a",
			configMapName("node-b"): "cm-node-b",
			configMapName("node-c"): "cm-node-c",
		}))
	})

	It("deletes the ConfigMap of a node no longer selected and refreshes a stale packages.json when on", func() {
		nw := newNodeWright()
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).
			WithObjects(nw, metadataConfigMap("node-a"), metadataConfigMap("node-gone")).Build()
		r := newReconciler(s, c, true)
		selected, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, nw)
		Expect(err).NotTo(HaveOccurred())

		updated, err := r.ValidateNodeConfigmaps(ctx, name, []wrapper.SkyhookNode{selected})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(BeTrue())
		Expect(metadataConfigMapNames(c)).To(ConsistOf(configMapName("node-a")))

		expected, err := NewSkyhookMetadata(options(true), wrapper.NewSkyhookWrapper(nw)).Marshal()
		Expect(err).NotTo(HaveOccurred())
		cm := &corev1.ConfigMap{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: configMapName("node-a")}, cm)).To(Succeed())
		Expect(cm.Data["packages.json"]).To(Equal(string(expected)))
	})

	It("writes nothing on a direct upsert when off", func() {
		s := newScheme()
		c := newFakeClientBuilder().WithScheme(s).Build()
		r := newReconciler(s, c, false)
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"pool": "gpu"}}}
		Expect(r.UpsertNodeLabelsAnnotationsPackages(ctx, wrapper.NewSkyhookWrapper(newNodeWright()), node)).To(Succeed())
		Expect(metadataConfigMapNames(c)).To(BeEmpty())
	})
})

var _ = Describe("nodewright_reconcile_auto_taints_total", func() {
	nodeLabels := map[string]string{"auto-taint-counter-test": "true"}
	taint := corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}
	marker := v1alpha1.METADATA_PREFIX + "/autoTaint_nodewright.nvidia.com"

	counted := func() float64 {
		GinkgoHelper()
		var m dto.Metric
		Expect(nodewrightReconcileAutoTaints.Write(&m)).To(Succeed())
		return m.GetCounter().GetValue()
	}

	It("counts each node the pass taints, and not one tainted before the pass writes, one it cannot taint, or one gone when its patch is retried", func() {
		node := func(name string) *corev1.Node {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: nodeLabels}}
		}
		registered := node("tainted-at-registration")
		registered.Spec.Taints = []corev1.Taint{taint}
		registered.Annotations = map[string]string{marker: "true"}
		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "auto-taint-counter", Generation: 1},
			Spec: v1alpha1.NodeWrightSpec{
				NodeSelector:      metav1.LabelSelector{MatchLabels: nodeLabels},
				RuntimeRequired:   true,
				AutoTaintNewNodes: true,
			},
		}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		base := newFakeClientBuilder().WithScheme(scheme).
			WithObjects(nw, node("new-a"), node("new-b"), node("raced"), node("denied"), node("vanishing"), registered).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				switch obj.GetName() {
				case "denied":
					return errors.New("denied by admission policy")
				case "vanishing":
					// Deleted while its patch was in flight: the patch conflicts, and the retry finds no node.
					Expect(cl.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vanishing"}})).To(Succeed())
					return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(), errors.New("the object has been modified"))
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		})
		r, err := NewSkyhookReconciler(scheme, c, c, events.NewFakeRecorder(100), SkyhookOperatorOptions{
			Namespace:            "nodewright",
			CopyDirRoot:          "/var/lib/skyhook",
			AgentLogRoot:         "/var/log/skyhook",
			RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule",
			AgentImage:           "ghcr.io/nvidia/nodewright/agent:1.2.3",
			MaxInterval:          10 * time.Minute,
			JobOperatorOptions:   JobOperatorOptions{JobTTLSucceeded: time.Hour, JobTTLFailed: 24 * time.Hour, JobStageTimeout: time.Hour, JobBackoffLimit: 3},
		})
		Expect(err).ToNot(HaveOccurred())

		nodeWrights := &v1alpha1.NodeWrightList{}
		Expect(c.List(ctx, nodeWrights)).To(Succeed())
		nodes := &corev1.NodeList{}
		Expect(c.List(ctx, nodes)).To(Succeed())
		state, err := BuildState(nodeWrights, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).ToNot(HaveOccurred())
		// "raced" is untainted in the pass's snapshot but carries the taint by the time the pass writes.
		raced := &corev1.Node{}
		Expect(base.Get(ctx, types.NamespacedName{Name: "raced"}, raced)).To(Succeed())
		raced.Spec.Taints = []corev1.Taint{taint}
		Expect(base.Update(ctx, raced)).To(Succeed())

		before := counted()
		changed, untainted, err := r.HandleAutoTaint(ctx, state)
		Expect(err).To(HaveOccurred())
		Expect(changed).To(BeTrue())
		Expect(untainted).To(ConsistOf("denied"))
		Expect(counted() - before).To(Equal(2.0))
	})
})
