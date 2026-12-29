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
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	skyhookv1 "github.com/NVIDIA/nodewright/operator/api/v1alpha1"
	"github.com/NVIDIA/nodewright/operator/internal/version"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

func TestOverLongLegacyNodeWrightDoesNotBlockAnother(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(batchv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	g.Expect(skyhookv1.AddToScheme(scheme)).To(Succeed())

	legacy := &v1alpha1.NodeWright{
		ObjectMeta: metav1.ObjectMeta{
			Name:        strings.Repeat("a", v1alpha1.MaxNodeWrightNameLength()+1),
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
	g.Expect(err).ToNot(HaveOccurred())

	for range 12 {
		_, err := r.Reconcile(ctx, globalReconcileKey)
		g.Expect(err).ToNot(HaveOccurred())
	}

	jobs := &batchv1.JobList{}
	g.Expect(c.List(ctx, jobs)).To(Succeed())
	g.Expect(jobs.Items).ToNot(BeEmpty(), "the healthy NodeWright must still be reconciled")
	g.Expect(jobs.Items[0].Labels[nameLabel]).To(Equal(healthy.Name))
}
