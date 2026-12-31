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
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	nwv1 "github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	"github.com/NVIDIA/nodewright/operator/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Mirror controller", func() {

	const mirrorTimeout = 10 * time.Second

	// The mirror reconcile + create round-trip through the shared envtest manager
	// can exceed Gomega's 1s default on the first invocation, so widen the polling
	// windows for this Describe only and restore Gomega's defaults afterwards.
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(mirrorTimeout)
		SetDefaultConsistentlyDuration(2 * time.Second)
	})
	AfterEach(func() {
		SetDefaultEventuallyTimeout(time.Second)
		SetDefaultConsistentlyDuration(100 * time.Millisecond)
	})

	newLegacySkyhook := func(name string) *v1alpha1.Skyhook {
		return &v1alpha1.Skyhook{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.SkyhookSpec{
				InterruptionBudget: v1alpha1.InterruptionBudget{Percent: ptr[int](25)},
				Packages: v1alpha1.Packages{
					"test-package": v1alpha1.Package{
						PackageRef: v1alpha1.PackageRef{Name: "test-package", Version: "1.0.0"},
						Image:      "alpine:3.21.0",
					},
				},
			},
		}
	}

	// deleteTarget deletes a mirror target and strips any finalizer that would hold it
	// Terminating, waiting until it is gone. It sets its own timeout because cleanup runs
	// after AfterEach has restored Gomega's 1s default.
	deleteTarget := func(target client.Object) {
		key := client.ObjectKeyFromObject(target)
		Eventually(func(g Gomega) {
			got := target.DeepCopyObject().(client.Object)
			err := k8sClient.Get(ctx, key, got)
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, got))).To(Succeed())
			if len(got.GetFinalizers()) > 0 {
				patch := client.MergeFrom(got.DeepCopyObject().(client.Object))
				got.SetFinalizers(nil)
				g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, got, patch))).To(Succeed())
			}
			g.Expect(k8sClient.Get(ctx, key, target.DeepCopyObject().(client.Object))).To(Satisfy(apierrors.IsNotFound))
		}).WithTimeout(mirrorTimeout).Should(Succeed())
	}

	nodeWrightNamed := func(name string) *nwv1.NodeWright {
		return &nwv1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	// deleteLegacyAndMirror deletes a legacy Skyhook and then the NodeWright of the same name,
	// waiting until both are gone. The mirror never deletes its target, and a leftover one fails
	// the shared heavy pass for every later spec: the fixture's inline image tag fails validation.
	// A reconcile of an unstamped legacy object rebuilds a deleted NodeWright, so wait for the
	// legacy object to leave the manager's cache (read through operator), not just the apiserver.
	deleteLegacyAndMirror := func(legacy *v1alpha1.Skyhook) {
		key := client.ObjectKeyFromObject(legacy)
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, legacy))).To(Succeed())
		Eventually(func() error {
			return operator.Get(ctx, key, &v1alpha1.Skyhook{})
		}).WithTimeout(mirrorTimeout).Should(Satisfy(apierrors.IsNotFound))
		deleteTarget(nodeWrightNamed(key.Name))
	}

	// expectStamped waits until the legacy object carries the migrated-to stamp.
	expectStamped := func(legacy client.Object) {
		Eventually(func(g Gomega) {
			got := legacy.DeepCopyObject().(client.Object)
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), got)).To(Succeed())
			g.Expect(got.GetAnnotations()).To(HaveKeyWithValue(MigratedToAnnotation, legacy.GetName()))
		}).Should(Succeed())
	}

	// removeStamp drops the migrated-to stamp from the legacy object, changing nothing else.
	removeStamp := func(legacy client.Object) {
		Eventually(func(g Gomega) {
			got := legacy.DeepCopyObject().(client.Object)
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), got)).To(Succeed())
			patch := client.MergeFrom(got.DeepCopyObject().(client.Object))
			ann := got.GetAnnotations()
			delete(ann, MigratedToAnnotation)
			got.SetAnnotations(ann)
			g.Expect(k8sClient.Patch(ctx, got, patch)).To(Succeed())
		}).Should(Succeed())
	}

	newLegacyDeploymentPolicy := func(name string, count int) *v1alpha1.DeploymentPolicy {
		return &v1alpha1.DeploymentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.DeploymentPolicySpec{
				Default: v1alpha1.PolicyDefault{
					Budget: v1alpha1.DeploymentBudget{Count: ptr[int](count)},
					Strategy: &v1alpha1.DeploymentStrategy{
						Fixed: &v1alpha1.FixedStrategy{InitialBatch: ptr[int](1)},
					},
				},
			},
		}
	}

	Context("Skyhook -> NodeWright", func() {
		It("backs off from a corrected canonical target after cyclic legacy admission fails", func() {
			legacy := newLegacySkyhook("mirror-cycle-recovery")
			legacy.Spec.Packages = v1alpha1.Packages{
				"pkg-a": {PackageRef: v1alpha1.PackageRef{Name: "pkg-a", Version: "1.2.3"}, Image: "example/a", DependsOn: map[string]string{"pkg-b": "2.1.4"}},
				"pkg-b": {PackageRef: v1alpha1.PackageRef{Name: "pkg-b", Version: "2.1.4"}, Image: "example/b", DependsOn: map[string]string{"pkg-a": "1.2.3"}},
			}
			creates := 0
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if nw, ok := obj.(*nwv1.NodeWright); ok {
							creates++
							// The fake client does not run admission on its own.
							_, err := (&nwv1.NodeWrightWebhook{Client: cl}).ValidateCreate(ctx, nw)
							if err != nil {
								return err
							}
						}
						return cl.Create(ctx, obj, opts...)
					},
				}).Build()
			r := &SkyhookMirrorReconciler{Client: c}
			key := client.ObjectKeyFromObject(legacy)
			req := ctrl.Request{NamespacedName: key}

			_, err := r.Reconcile(ctx, req)
			Expect(err).To(MatchError(And(ContainSubstring("creating mirrored NodeWright "+legacy.Name), ContainSubstring("dependency cycle"))))
			Expect(creates).To(Equal(1))
			Expect(c.Get(ctx, key, &nwv1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
			gotLegacy := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, gotLegacy)).To(Succeed())
			Expect(gotLegacy.Annotations).NotTo(HaveKey(MigratedToAnnotation))

			canonical := &nwv1.NodeWright{}
			Expect(v1alpha1.Convert_Skyhook_To_NodeWright(legacy, canonical)).To(Succeed())
			delete(canonical.Spec.Packages["pkg-b"].DependsOn, "pkg-a")
			Expect(canonical.Annotations).NotTo(HaveKey(MirroredFromAnnotation))
			Expect(canonical.Annotations).NotTo(HaveKey(MirroredGenerationAnnotation))
			Expect(c.Create(ctx, canonical)).To(Succeed())
			Expect(creates).To(Equal(2))
			before := &nwv1.NodeWright{}
			Expect(c.Get(ctx, key, before)).To(Succeed())

			result, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(creates).To(Equal(2))
			after := &nwv1.NodeWright{}
			Expect(c.Get(ctx, key, after)).To(Succeed())
			Expect(after).To(Equal(before))
			Expect(c.Get(ctx, key, gotLegacy)).To(Succeed())
			Expect(gotLegacy.Annotations).To(HaveKeyWithValue(MigratedToAnnotation, legacy.Name))
		})

		It("mirrors a new legacy Skyhook into a stamped NodeWright with equal spec, then stamps the Skyhook", func() {
			name := "mirror-basic"
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			nw := &nwv1.NodeWright{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
				g.Expect(nw.Annotations).To(HaveKeyWithValue(MirroredFromAnnotation, name))
				g.Expect(nw.Annotations).To(HaveKey(MirroredGenerationAnnotation))
			}).Should(Succeed())

			want := &nwv1.NodeWright{}
			Expect(v1alpha1.Convert_Skyhook_To_NodeWright(legacy, want)).To(Succeed())
			Expect(nw.Spec).To(Equal(want.Spec))
			expectStamped(legacy)
		})

		It("does not overwrite a NodeWright that is not mirror-owned (back off), and never takes its name later", func() {
			name := "owned"
			// Pre-create a user/Argo-managed NodeWright WITHOUT the mirror stamp.
			userNW := &nwv1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: nwv1.NodeWrightSpec{
					InterruptionBudget: nwv1.InterruptionBudget{Percent: ptr[int](99)},
					Packages: nwv1.Packages{
						"user-package": nwv1.Package{
							PackageRef: nwv1.PackageRef{Name: "user-package", Version: "9.9.9"},
							Image:      "alpine:3.21.0",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, userNW)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, userNW) })

			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			// Give the mirror time to (not) act, then assert the user object is untouched.
			Consistently(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.Annotations).NotTo(HaveKey(MirroredFromAnnotation))
				g.Expect(got.Spec.Packages).To(HaveKey("user-package"))
				g.Expect(got.Spec.Packages).NotTo(HaveKey("test-package"))
			}).Should(Succeed())
			expectStamped(legacy)

			// A restarting operator reconciles every legacy object once.
			key := types.NamespacedName{Name: name}
			deleteTarget(userNW)
			_, err := (&SkyhookMirrorReconciler{Client: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Consistently(func() error {
				return k8sClient.Get(ctx, key, &nwv1.NodeWright{})
			}).Should(Satisfy(apierrors.IsNotFound))
		})

		It("ignores legacy spec edits once stamped, and re-syncs them when the stamp is removed", func() {
			name := "mirror-update"
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			nw := &nwv1.NodeWright{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)
			}).Should(Succeed())
			origStamp := nw.Annotations[MirroredGenerationAnnotation]
			expectStamped(legacy)

			// The legacy webhook refuses this edit, but envtest runs no webhooks. It stands
			// in for an edit made while rolled back to the pre-rename operator.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, legacy)).To(Succeed())
				legacy.Spec.InterruptionBudget.Percent = ptr[int](50)
				g.Expect(k8sClient.Update(ctx, legacy)).To(Succeed())
			}).Should(Succeed())

			Consistently(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.Spec.InterruptionBudget.Percent).To(Equal(ptr[int](25)))
				g.Expect(got.Annotations[MirroredGenerationAnnotation]).To(Equal(origStamp))
			}).Should(Succeed())

			removeStamp(legacy)

			Eventually(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.Spec.InterruptionBudget.Percent).To(Equal(ptr[int](50)))
				g.Expect(got.Annotations[MirroredGenerationAnnotation]).NotTo(Equal(origStamp))
			}).Should(Succeed())
			expectStamped(legacy)
		})

		It("stamps a Skyhook whose mirror-owned NodeWright already exists, without rewriting it (upgrade)", func() {
			name := "mirror-upgrade"
			key := types.NamespacedName{Name: name}
			legacy := newLegacySkyhook(name)

			// What an earlier operator left behind: a NodeWright it mirrored from generation 1,
			// since edited directly as the source of truth.
			existing := &nwv1.NodeWright{}
			Expect(v1alpha1.Convert_Skyhook_To_NodeWright(legacy, existing)).To(Succeed())
			existing.Spec.InterruptionBudget.Percent = ptr[int](99)
			existing.Annotations = map[string]string{MirroredFromAnnotation: name, MirroredGenerationAnnotation: "1"}
			Expect(k8sClient.Create(ctx, existing)).To(Succeed())

			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)
			Expect(legacy.Generation).To(Equal(int64(1)))

			expectStamped(legacy)
			got := &nwv1.NodeWright{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.UID).To(Equal(existing.UID))
			Expect(got.Spec.InterruptionBudget.Percent).To(Equal(ptr[int](99)))
		})

		It("does not rewrite the target in steady state", func() {
			name := "mirror-steady"
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			nw := &nwv1.NodeWright{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
				// stamp must match the legacy generation, signalling steady state.
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, legacy)).To(Succeed())
				g.Expect(nw.Annotations[MirroredGenerationAnnotation]).To(Equal(strconv.FormatInt(legacy.Generation, 10)))
			}).Should(Succeed())

			rv := nw.ResourceVersion
			Consistently(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.ResourceVersion).To(Equal(rv))
			}).Should(Succeed())
		})

		It("does not delete the mirrored target when the legacy object is deleted", func() {
			name := "mirror-nodelete"
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &nwv1.NodeWright{})
			}).Should(Succeed())

			Expect(k8sClient.Delete(ctx, legacy)).To(Succeed())
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &v1alpha1.Skyhook{}) != nil
			}).Should(BeTrue())

			Consistently(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &nwv1.NodeWright{})
			}).Should(Succeed())
		})

		It("leaves a deleted mirror-owned NodeWright deleted, also across an operator restart", func() {
			name := "mirror-target-delete"
			key := types.NamespacedName{Name: name}
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			Eventually(func() error {
				return k8sClient.Get(ctx, key, &nwv1.NodeWright{})
			}).Should(Succeed())
			expectStamped(legacy)

			deleteTarget(nodeWrightNamed(name))
			Consistently(func() error {
				return k8sClient.Get(ctx, key, &nwv1.NodeWright{})
			}).Should(Satisfy(apierrors.IsNotFound))

			// A restarting operator reconciles every legacy object once.
			result, err := (&SkyhookMirrorReconciler{Client: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(k8sClient.Get(ctx, key, &nwv1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
		})

		It("re-creates a deleted NodeWright when the stamp is removed", func() {
			name := "mirror-target-remigrate"
			key := types.NamespacedName{Name: name}
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			nw := &nwv1.NodeWright{}
			Eventually(func() error {
				return k8sClient.Get(ctx, key, nw)
			}).Should(Succeed())
			expectStamped(legacy)

			deleteTarget(nodeWrightNamed(name))
			removeStamp(legacy)

			Eventually(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
				g.Expect(got.Annotations).To(HaveKeyWithValue(MirroredFromAnnotation, name))
				g.Expect(got.UID).NotTo(Equal(nw.UID))
			}).Should(Succeed())
			expectStamped(legacy)
		})

		It("migrates a Skyhook whose stamp names another object, as a copied manifest's does", func() {
			name := "mirror-copied-manifest"
			legacy := newLegacySkyhook(name)
			// What `kubectl get -o yaml` of another, migrated Skyhook carries.
			legacy.Annotations = map[string]string{MigratedToAnnotation: "mirror-copied-from"}
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			Eventually(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.Annotations).To(HaveKeyWithValue(MirroredFromAnnotation, name))
				g.Expect(got.Annotations).NotTo(HaveKey(MigratedToAnnotation))
			}).Should(Succeed())
			expectStamped(legacy)
		})

		It("strips the stranded legacy finalizer so a deleted legacy Skyhook can be reaped", func() {
			name := "mirror-finalizer"
			legacy := newLegacySkyhook(name)
			// The pre-rename operator stamped this finalizer; the post-rename operator
			// only manages a finalizer on NodeWright, so without the mirror removing it
			// the delete would block forever.
			legacy.Finalizers = []string{legacySkyhookFinalizer}
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &nwv1.NodeWright{})
			}).Should(Succeed())
			expectStamped(legacy)

			// The finalizer holds the object in Terminating; the mirror must strip it even
			// though the object is stamped (which also proves the watch predicate delivers
			// the deletion transition).
			Expect(k8sClient.Delete(ctx, legacy)).To(Succeed())
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &v1alpha1.Skyhook{}) != nil
			}).Should(BeTrue())
		})

		It("preserves target-only control annotations (pause) across a re-sync", func() {
			name := "mirror-pause"
			legacy := newLegacySkyhook(name)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			nw := &nwv1.NodeWright{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)
			}).Should(Succeed())

			// Operator/CLI pauses the NodeWright directly: this annotation lives only on
			// the target and is never mirrored from the legacy source.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nw)).To(Succeed())
				if nw.Annotations == nil {
					nw.Annotations = map[string]string{}
				}
				nw.Annotations[nwv1.METADATA_PREFIX+"/pause"] = "true"
				g.Expect(k8sClient.Update(ctx, nw)).To(Succeed())
			}).Should(Succeed())

			// Editing the legacy spec bumps its generation; removing the stamp then makes the
			// mirror re-sync.
			expectStamped(legacy)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, legacy)).To(Succeed())
				legacy.Spec.InterruptionBudget.Percent = ptr[int](50)
				g.Expect(k8sClient.Update(ctx, legacy)).To(Succeed())
			}).Should(Succeed())
			removeStamp(legacy)

			// The re-sync must propagate the spec AND keep the pause annotation.
			Eventually(func(g Gomega) {
				got := &nwv1.NodeWright{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.Spec.InterruptionBudget.Percent).To(Equal(ptr[int](50)))
				g.Expect(got.Annotations).To(HaveKeyWithValue(nwv1.METADATA_PREFIX+"/pause", "true"))
			}).Should(Succeed())
		})

		It("requeues without stamping when its create finds a target the cache has not seen", func() {
			legacy := newLegacySkyhook("mirror-create-race")
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
						return apierrors.NewAlreadyExists(nwv1.GroupVersion.WithResource("nodewrights").GroupResource(), obj.GetName())
					},
				}).Build()
			key := client.ObjectKeyFromObject(legacy)

			result, err := (&SkyhookMirrorReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: mirrorCreateRaceRequeue}))
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).NotTo(HaveKey(MigratedToAnnotation))
		})

		It("retries a failed stamp without creating the NodeWright again", func() {
			legacy := newLegacySkyhook("mirror-stamp-retry")
			stampErr := errors.New("admission webhook unavailable")
			failStamp := true
			creates := 0
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						creates++
						return cl.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.Skyhook); ok && failStamp {
							return stampErr
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &SkyhookMirrorReconciler{Client: c}
			key := client.ObjectKeyFromObject(legacy)
			req := ctrl.Request{NamespacedName: key}

			_, err := r.Reconcile(ctx, req)
			Expect(err).To(MatchError(stampErr))
			created := &nwv1.NodeWright{}
			Expect(c.Get(ctx, key, created)).To(Succeed())
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).NotTo(HaveKey(MigratedToAnnotation))

			failStamp = false
			result, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(creates).To(Equal(1))
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).To(HaveKeyWithValue(MigratedToAnnotation, legacy.Name))
			after := &nwv1.NodeWright{}
			Expect(c.Get(ctx, key, after)).To(Succeed())
			Expect(after).To(Equal(created))
		})

		It("does not stamp a same-name Skyhook created after the one it read", func() {
			legacy := newLegacySkyhook("mirror-stamp-replaced")
			key := client.ObjectKeyFromObject(legacy)
			replacement := newLegacySkyhook(legacy.Name)
			replacement.Spec.InterruptionBudget.Percent = ptr[int](50)
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if err := cl.Create(ctx, obj, opts...); err != nil {
							return err
						}
						// Someone replaces the legacy Skyhook while the mirror creates its target.
						if _, ok := obj.(*nwv1.NodeWright); ok {
							Expect(cl.Delete(ctx, &v1alpha1.Skyhook{ObjectMeta: metav1.ObjectMeta{Name: legacy.Name}})).To(Succeed())
							Expect(cl.Create(ctx, replacement)).To(Succeed())
						}
						return nil
					},
				}).Build()

			_, err := (&SkyhookMirrorReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).To(Satisfy(apierrors.IsConflict))
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Spec.InterruptionBudget.Percent).To(Equal(ptr[int](50)))
			Expect(got.Annotations).NotTo(HaveKey(MigratedToAnnotation))
		})
	})

	Context("names over the NodeWright limit", func() {
		longName := strings.Repeat("a", nwv1.MaxNodeWrightNameLength+1)

		It("warns about a Skyhook with a name of 51 characters, without migrating, stamping or retrying it", func() {
			legacy := newLegacySkyhook(longName)
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).Build()
			recorder := events.NewFakeRecorder(10)
			key := client.ObjectKeyFromObject(legacy)

			result, err := (&SkyhookMirrorReconciler{Client: c, Recorder: recorder}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(recorder.Events).To(Receive(And(
				HavePrefix("Warning NameTooLong"), ContainSubstring("51 characters"), ContainSubstring("limited to 50"), ContainSubstring("paused or disabled"),
				ContainSubstring("Create a NodeWright with a shorter name"))))
			Expect(recorder.Events).To(BeEmpty())
			Expect(c.Get(ctx, key, &nwv1.NodeWright{})).To(Satisfy(apierrors.IsNotFound))
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).NotTo(HaveKey(MigratedToAnnotation))
		})

		It("migrates a Skyhook with a name of 50 characters", func() {
			legacy := newLegacySkyhook(longName[1:])
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).Build()
			recorder := events.NewFakeRecorder(10)
			key := client.ObjectKeyFromObject(legacy)

			_, err := (&SkyhookMirrorReconciler{Client: c, Recorder: recorder}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(BeEmpty())
			Expect(c.Get(ctx, key, &nwv1.NodeWright{})).To(Succeed())
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).To(HaveKeyWithValue(MigratedToAnnotation, legacy.Name))
		})

		It("still stamps a long-named Skyhook whose NodeWright already exists", func() {
			legacy := newLegacySkyhook(longName)
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy, nodeWrightNamed(longName)).Build()
			recorder := events.NewFakeRecorder(10)
			key := client.ObjectKeyFromObject(legacy)

			_, err := (&SkyhookMirrorReconciler{Client: c, Recorder: recorder}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(BeEmpty())
			got := &v1alpha1.Skyhook{}
			Expect(c.Get(ctx, key, got)).To(Succeed())
			Expect(got.Annotations).To(HaveKeyWithValue(MigratedToAnnotation, longName))
		})

		It("migrates a DeploymentPolicy with a name of 51 characters", func() {
			legacy := newLegacyDeploymentPolicy(longName, 1)
			c := newFakeClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(legacy).Build()
			key := client.ObjectKeyFromObject(legacy)

			_, err := (&DeploymentPolicyMirrorReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(ctx, key, &nwv1.DeploymentPolicy{})).To(Succeed())
		})

		It("shows the event on the Skyhook in the API server", func() {
			legacy := newLegacySkyhook(longName)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(deleteLegacyAndMirror, legacy)

			Eventually(func(g Gomega) {
				list := &eventsv1.EventList{}
				g.Expect(k8sClient.List(ctx, list)).To(Succeed())
				g.Expect(list.Items).To(ContainElement(And(
					HaveField("Reason", "NameTooLong"),
					HaveField("Regarding.Kind", "Skyhook"),
					HaveField("Regarding.Name", longName),
					HaveField("Regarding.UID", legacy.UID),
				)))
			}).Should(Succeed())
		})
	})

	Context("DeploymentPolicy -> DeploymentPolicy", func() {
		It("mirrors a new legacy DeploymentPolicy into a stamped new-group DeploymentPolicy", func() {
			name := "mirror-dp"
			legacy := newLegacyDeploymentPolicy(name, 3)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, legacy) })

			dp := &nwv1.DeploymentPolicy{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, dp)).To(Succeed())
				g.Expect(dp.Annotations).To(HaveKeyWithValue(MirroredFromAnnotation, name))
			}).Should(Succeed())

			want := &nwv1.DeploymentPolicy{}
			Expect(v1alpha1.Convert_DeploymentPolicy_To_NodeWright(legacy, want)).To(Succeed())
			Expect(dp.Spec).To(Equal(want.Spec))
			expectStamped(legacy)
		})

		It("leaves a deleted mirror-owned DeploymentPolicy deleted, also across an operator restart", func() {
			name := "mirror-dp-delete"
			key := types.NamespacedName{Name: name}
			legacy := newLegacyDeploymentPolicy(name, 3)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			target := &nwv1.DeploymentPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, legacy)
				deleteTarget(target)
			})

			Eventually(func() error {
				return k8sClient.Get(ctx, key, &nwv1.DeploymentPolicy{})
			}).Should(Succeed())
			expectStamped(legacy)

			deleteTarget(target)
			Consistently(func() error {
				return k8sClient.Get(ctx, key, &nwv1.DeploymentPolicy{})
			}).Should(Satisfy(apierrors.IsNotFound))

			// A restarting operator reconciles every legacy object once.
			result, err := (&DeploymentPolicyMirrorReconciler{Client: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(k8sClient.Get(ctx, key, &nwv1.DeploymentPolicy{})).To(Satisfy(apierrors.IsNotFound))
		})

		// The write-set invariant is exercised against the DeploymentPolicy source
		// because the SkyhookReconciler (which also runs in this suite) adds a
		// finalizer and status to legacy Skyhook objects, which would mask the
		// mirror's own writes. The mirror's core is shared across both kinds, so
		// proving it once here is sufficient. The operator never otherwise writes
		// DeploymentPolicy objects, so any change here would be the mirror's.
		It("writes nothing to the legacy source object but the migrated-to stamp", func() {
			name := "mirror-readonly"
			legacy := newLegacyDeploymentPolicy(name, 3)
			legacy.Annotations = map[string]string{"user.example.com/keep": "me"}
			legacy.Finalizers = []string{"user.example.com/finalizer"}
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			DeferCleanup(func() {
				fresh := &v1alpha1.DeploymentPolicy{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: name}, fresh) == nil {
					fresh.Finalizers = nil
					_ = k8sClient.Update(ctx, fresh)
					_ = k8sClient.Delete(ctx, fresh)
				}
			})

			created := &v1alpha1.DeploymentPolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, created)).To(Succeed())

			// Wait until the mirror has produced the target and stamped its source.
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: name}, &nwv1.DeploymentPolicy{})
			}).Should(Succeed())
			expectStamped(legacy)

			stamped := &v1alpha1.DeploymentPolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, stamped)).To(Succeed())
			Expect(stamped.Generation).To(Equal(created.Generation))
			Expect(stamped.Spec).To(Equal(created.Spec))
			wantAnnotations := map[string]string{"user.example.com/keep": "me", MigratedToAnnotation: name}
			rv := stamped.ResourceVersion

			Consistently(func(g Gomega) {
				got := &v1alpha1.DeploymentPolicy{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, got)).To(Succeed())
				g.Expect(got.ResourceVersion).To(Equal(rv))
				g.Expect(got.Annotations).To(Equal(wantAnnotations))
				g.Expect(got.Finalizers).To(Equal([]string{"user.example.com/finalizer"}))
			}).Should(Succeed())
		})
	})
})
