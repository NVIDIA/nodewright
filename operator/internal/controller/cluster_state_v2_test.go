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
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	skyhookNodesMock "github.com/NVIDIA/nodewright/operator/internal/controller/mock"
	"github.com/NVIDIA/nodewright/operator/internal/drain"
	"github.com/NVIDIA/nodewright/operator/internal/wrapper"
	wrapperMock "github.com/NVIDIA/nodewright/operator/internal/wrapper/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var testLogger = logr.Discard()

func capturingLogger(verbosity int) (logr.Logger, *[]string) {
	lines := []string{}
	return funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{Verbosity: verbosity}), &lines
}

func findSkyhookStatusCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

var _ = Describe("cluster state v2 tests", func() {

	logger := log.FromContext(ctx)

	It("should check taint toleration", func() {
		taints := []corev1.Taint{
			{
				Key:    "key1",
				Value:  "value1",
				Effect: corev1.TaintEffectNoSchedule,
			},
			{
				Key:    "key2",
				Value:  "value2",
				Effect: corev1.TaintEffectNoSchedule,
			},
		}

		tolerations := []corev1.Toleration{
			{
				Key:      "key1",
				Value:    "value1",
				Effect:   corev1.TaintEffectNoSchedule,
				Operator: corev1.TolerationOpEqual,
			},
			{
				Key:      "key2",
				Value:    "value2",
				Effect:   corev1.TaintEffectNoSchedule,
				Operator: corev1.TolerationOpEqual,
			},
		}

		Expect(CheckTaintToleration(logger, tolerations, taints)).To(BeTrue())
	})

	It("Must tolerate all taints", func() {
		taints := []corev1.Taint{
			{
				Key:    "key1",
				Value:  "value1",
				Effect: corev1.TaintEffectNoSchedule,
			},
			{
				Key:    "key2",
				Value:  "value2",
				Effect: corev1.TaintEffectNoExecute,
			},
		}

		tolerations := []corev1.Toleration{
			{
				Effect:   corev1.TaintEffectNoSchedule,
				Operator: corev1.TolerationOpExists,
			},
		}

		Expect(CheckTaintToleration(logger, tolerations, taints)).To(BeFalse())
	})

	It("When no taints it is tolerated", func() {
		taints := make([]corev1.Taint, 0)

		tolerations := []corev1.Toleration{
			{
				Effect:   corev1.TaintEffectNoSchedule,
				Operator: corev1.TolerationOpExists,
			},
		}

		Expect(CheckTaintToleration(logger, tolerations, taints)).To(BeTrue())
	})

	It("When no taints and no tolerations it is tolerated", func() {
		taints := make([]corev1.Taint, 0)

		tolerations := make([]corev1.Toleration, 0)

		Expect(CheckTaintToleration(logger, tolerations, taints)).To(BeTrue())
	})

	It("When node has ignore label it is blocked", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{v1alpha1.METADATA_PREFIX + "/ignore": "true"}},
		}
		skyhookNode, err := wrapper.NewSkyhookNode(node, &v1alpha1.NodeWright{})
		Expect(err).ToNot(HaveOccurred())
		Expect(CheckNodeIgnoreLabel(skyhookNode)).To(BeTrue())
	})

	It("When node does not have ignore label it is not blocked", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{}},
		}
		skyhookNode, err := wrapper.NewSkyhookNode(node, &v1alpha1.NodeWright{})
		Expect(err).ToNot(HaveOccurred())
		Expect(CheckNodeIgnoreLabel(skyhookNode)).To(BeFalse())
	})

	It("When node has ignore label set to false it is not blocked", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{v1alpha1.METADATA_PREFIX + "/ignore": "false"}},
		}
		skyhookNode, err := wrapper.NewSkyhookNode(node, &v1alpha1.NodeWright{})
		Expect(err).ToNot(HaveOccurred())
		Expect(CheckNodeIgnoreLabel(skyhookNode)).To(BeFalse())
	})
})

// --- Add GetNextSkyhook tests ---

var _ = Describe("GetNextSkyhook", func() {
	It("returns the first not-complete, not-disabled skyhook", func() {
		// Helper to make a skyhookNodes with given complete/disabled
		makeSkyhookNodes := func(complete bool, disabled bool) SkyhookNodes {
			sn_mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
			sn_mock.EXPECT().IsComplete().Return(complete).Maybe()
			sn_mock.EXPECT().IsDisabled().Return(disabled).Maybe()
			return sn_mock
		}

		// Not complete, not disabled
		n1 := makeSkyhookNodes(false, false)
		// Complete
		n2 := makeSkyhookNodes(true, false)
		// Disabled
		n3 := makeSkyhookNodes(false, true)

		// Should return n1
		result := GetNextSkyhook([]SkyhookNodes{n1, n2, n3})
		Expect(result).To(Equal(n1))

		// Should return nil as all complete or disabled
		n1 = makeSkyhookNodes(true, false)
		result = GetNextSkyhook([]SkyhookNodes{n1, n2, n3})
		Expect(result).To(BeNil())

		// Should return n3 as all others are complete or disabled
		n2 = makeSkyhookNodes(false, true)
		n3 = makeSkyhookNodes(false, false)
		result = GetNextSkyhook([]SkyhookNodes{n1, n2, n3})
		Expect(result).To(Equal(n3))
	})
})

var _ = Describe("IsNodeReadyForSkyhook", func() {
	// Helper to create a mock SkyhookNodes with GetNode returning specific completion status
	makeSkyhookNodesMock := func(name string, priority int, nodeCompletions map[string]bool, disabled bool) *skyhookNodesMock.MockSkyhookNodes {
		mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.NodeWrightSpec{Priority: priority},
		}
		mock.EXPECT().GetSkyhook().Return(wrapper.NewSkyhookWrapper(skyhook)).Maybe()
		mock.EXPECT().IsDisabled().Return(disabled).Maybe()

		for nodeName, isComplete := range nodeCompletions {
			nodeWrapper := wrapperMock.NewMockSkyhookNode(GinkgoT())
			nodeWrapper.EXPECT().IsComplete().Return(isComplete).Maybe()
			mock.EXPECT().GetNode(nodeName).Return(v1alpha1.StatusComplete, wrapper.SkyhookNode(nodeWrapper)).Maybe()
		}

		return mock
	}

	It("should return true when all higher-priority skyhooks are complete on this node", func() {
		// Setup: skyhook_a (priority 1) complete on node-1, skyhook_b (priority 2)
		skyhookA := makeSkyhookNodesMock("skyhook-a", 1, map[string]bool{"node-1": true}, false)
		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 should be ready for skyhook_b because skyhook_a is complete on node-1
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeTrue())
	})

	It("should return false when a higher-priority skyhook is incomplete on this node", func() {
		// Setup: skyhook_a (priority 1) incomplete on node-1, skyhook_b (priority 2)
		skyhookA := makeSkyhookNodesMock("skyhook-a", 1, map[string]bool{"node-1": false}, false)
		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 should NOT be ready for skyhook_b because skyhook_a is incomplete on node-1
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeFalse())
	})

	It("should return true when higher-priority skyhook doesn't target this node", func() {
		// Setup: skyhook_a (priority 1) targets only node-2, skyhook_b (priority 2) targets node-1
		skyhookA := makeSkyhookNodesMock("skyhook-a", 1, map[string]bool{"node-2": false}, false)
		// GetNode for node-1 should return nil (not found)
		skyhookA.On("GetNode", "node-1").Return(v1alpha1.StatusUnknown, nil)

		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 should be ready for skyhook_b because skyhook_a doesn't target node-1
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeTrue())
	})

	It("should allow parallel processing when nodes are independent", func() {
		// Setup: node-1 complete on skyhook_a, node-2 incomplete on skyhook_a
		skyhookA := makeSkyhookNodesMock("skyhook-a", 1, map[string]bool{"node-1": true, "node-2": false}, false)
		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false, "node-2": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 should be ready for skyhook_b (complete on skyhook_a)
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeTrue())
		// node-2 should NOT be ready for skyhook_b (incomplete on skyhook_a)
		Expect(IsNodeReadyForSkyhook("node-2", skyhookB, allSkyhooks)).To(BeFalse())
	})

	It("should skip disabled skyhooks in priority check", func() {
		// Setup: skyhook_a (priority 1, disabled) incomplete on node-1, skyhook_b (priority 2)
		skyhookA := makeSkyhookNodesMock("skyhook-a", 1, map[string]bool{"node-1": false}, true)
		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 should be ready for skyhook_b because skyhook_a is disabled
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeTrue())
	})

	It("should handle same-priority skyhooks by name ordering", func() {
		// Setup: skyhook_a and skyhook_b both priority 2, ordered by name
		skyhookA := makeSkyhookNodesMock("skyhook-a", 2, map[string]bool{"node-1": false}, false)
		skyhookB := makeSkyhookNodesMock("skyhook-b", 2, map[string]bool{"node-1": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// skyhook_b (name "b") should wait for skyhook_a (name "a") at same priority
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeFalse())
		// skyhook_a should be ready (no higher priority or earlier name)
		Expect(IsNodeReadyForSkyhook("node-1", skyhookA, allSkyhooks)).To(BeTrue())
	})

	// sequencing: all tests
	makeSkyhookNodesMockWithSequencing := func(name string, priority int, sequencing v1alpha1.SequencingMode, nodeCompletions map[string]bool, complete bool) *skyhookNodesMock.MockSkyhookNodes {
		mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.NodeWrightSpec{Priority: priority, Sequencing: sequencing},
		}
		mock.EXPECT().GetSkyhook().Return(wrapper.NewSkyhookWrapper(skyhook)).Maybe()
		mock.EXPECT().IsDisabled().Return(false).Maybe()
		mock.EXPECT().IsComplete().Return(complete).Maybe()

		for nodeName, isComplete := range nodeCompletions {
			nodeWrapper := wrapperMock.NewMockSkyhookNode(GinkgoT())
			nodeWrapper.EXPECT().IsComplete().Return(isComplete).Maybe()
			mock.EXPECT().GetNode(nodeName).Return(v1alpha1.StatusComplete, wrapper.SkyhookNode(nodeWrapper)).Maybe()
		}

		return mock
	}

	It("sequencing: all should block when predecessor is not globally complete", func() {
		// skyhook_a (priority 1, sequencing: all): node-1 complete, node-2 incomplete → not globally complete
		skyhookA := makeSkyhookNodesMockWithSequencing("skyhook-a", 1, v1alpha1.SequencingAll, map[string]bool{"node-1": true, "node-2": false}, false)
		skyhookB := makeSkyhookNodesMockWithSequencing("skyhook-b", 2, v1alpha1.SequencingNode, map[string]bool{"node-1": false, "node-2": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// node-1 completed skyhook_a, but sequencing: all means ALL nodes must complete
		// Since node-2 is incomplete on skyhook_a, node-1 should NOT be ready for skyhook_b
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeFalse())
	})

	It("sequencing: all should allow when predecessor is globally complete", func() {
		skyhookA := makeSkyhookNodesMockWithSequencing("skyhook-a", 1, v1alpha1.SequencingAll, map[string]bool{"node-1": true, "node-2": true}, true)
		skyhookB := makeSkyhookNodesMockWithSequencing("skyhook-b", 2, v1alpha1.SequencingNode, map[string]bool{"node-1": false, "node-2": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}

		// Both nodes complete on skyhook_a, so node-1 should be ready for skyhook_b
		Expect(IsNodeReadyForSkyhook("node-1", skyhookB, allSkyhooks)).To(BeTrue())
	})

	It("mixed sequencing: node predecessor allows per-node, all predecessor blocks globally", func() {
		// skyhook_a (priority 1, sequencing: node): node-1 complete, node-2 incomplete
		skyhookA := makeSkyhookNodesMockWithSequencing("skyhook-a", 1, v1alpha1.SequencingNode, map[string]bool{"node-1": true, "node-2": false}, false)
		// skyhook_gate (priority 2, sequencing: all): node-1 complete, node-2 incomplete → not globally complete
		skyhookGate := makeSkyhookNodesMockWithSequencing("skyhook-gate", 2, v1alpha1.SequencingAll, map[string]bool{"node-1": true, "node-2": false}, false)
		// skyhook_c (priority 3)
		skyhookC := makeSkyhookNodesMockWithSequencing("skyhook-c", 3, v1alpha1.SequencingNode, map[string]bool{"node-1": false, "node-2": false}, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookGate, skyhookC}

		// node-1 is ready for skyhook_gate (per-node on skyhook_a, and node-1 completed it)
		Expect(IsNodeReadyForSkyhook("node-1", skyhookGate, allSkyhooks)).To(BeTrue())
		// node-1 is NOT ready for skyhook_c (sequencing: all on gate, node-2 incomplete on gate)
		Expect(IsNodeReadyForSkyhook("node-1", skyhookC, allSkyhooks)).To(BeFalse())
	})
})

var _ = Describe("isBlockedByGlobalPredecessor", func() {
	makeSkyhookNodesMockForBlocked := func(name string, priority int, sequencing v1alpha1.SequencingMode, complete bool, disabled bool) *skyhookNodesMock.MockSkyhookNodes {
		mock := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.NodeWrightSpec{Priority: priority, Sequencing: sequencing},
		}
		mock.EXPECT().GetSkyhook().Return(wrapper.NewSkyhookWrapper(skyhook)).Maybe()
		mock.EXPECT().IsDisabled().Return(disabled).Maybe()
		mock.EXPECT().IsComplete().Return(complete).Maybe()
		return mock
	}

	It("should return true when a sequencing: all predecessor is incomplete", func() {
		skyhookA := makeSkyhookNodesMockForBlocked("skyhook-a", 1, v1alpha1.SequencingAll, false, false)
		skyhookB := makeSkyhookNodesMockForBlocked("skyhook-b", 2, v1alpha1.SequencingNode, false, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}
		Expect(isBlockedByGlobalPredecessor(skyhookB, allSkyhooks)).To(BeTrue())
	})

	It("should return false when a sequencing: all predecessor is complete", func() {
		skyhookA := makeSkyhookNodesMockForBlocked("skyhook-a", 1, v1alpha1.SequencingAll, true, false)
		skyhookB := makeSkyhookNodesMockForBlocked("skyhook-b", 2, v1alpha1.SequencingNode, false, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}
		Expect(isBlockedByGlobalPredecessor(skyhookB, allSkyhooks)).To(BeFalse())
	})

	It("should return false when predecessor uses sequencing: node", func() {
		skyhookA := makeSkyhookNodesMockForBlocked("skyhook-a", 1, v1alpha1.SequencingNode, false, false)
		skyhookB := makeSkyhookNodesMockForBlocked("skyhook-b", 2, v1alpha1.SequencingNode, false, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}
		Expect(isBlockedByGlobalPredecessor(skyhookB, allSkyhooks)).To(BeFalse())
	})

	It("should skip disabled sequencing: all predecessors", func() {
		skyhookA := makeSkyhookNodesMockForBlocked("skyhook-a", 1, v1alpha1.SequencingAll, false, true)
		skyhookB := makeSkyhookNodesMockForBlocked("skyhook-b", 2, v1alpha1.SequencingNode, false, false)

		allSkyhooks := []SkyhookNodes{skyhookA, skyhookB}
		Expect(isBlockedByGlobalPredecessor(skyhookB, allSkyhooks)).To(BeFalse())
	})
})

var _ = Describe("BuildState ordering", func() {
	It("orders skyhooks by priority and name", func() {
		priorityKey := v1alpha1.METADATA_PREFIX + "/priority"
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "b", Annotations: map[string]string{priorityKey: "2"}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "a", Annotations: map[string]string{priorityKey: "1"}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "c", Annotations: map[string]string{priorityKey: "2"}},
				},
			},
		}
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		nodes := &corev1.NodeList{Items: []corev1.Node{}}
		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		ordered := clusterState.skyhooks
		// Should be: a (priority 1), b (priority 2, name b), c (priority 2, name c)
		Expect(ordered[0].GetSkyhook().Name).To(Equal("a"))
		Expect(ordered[1].GetSkyhook().Name).To(Equal("b"))
		Expect(ordered[2].GetSkyhook().Name).To(Equal("c"))
	})
})

var _ = Describe("Safe rollouts backwards compatibility", func() {
	It("creates synthetic FixedStrategy compartment when InterruptionBudget is set but no DeploymentPolicy", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
					Spec: v1alpha1.NodeWrightSpec{
						InterruptionBudget: v1alpha1.InterruptionBudget{
							Count: kptr.To(5),
						},
					},
				},
			},
		}
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		// Create 10 nodes, but budget count is 5
		nodes := &corev1.NodeList{Items: make([]corev1.Node, 10)}
		for i := 0; i < 10; i++ {
			nodes.Items[i] = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node-%d", i)},
			}
		}

		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		// Verify the synthetic default compartment was created
		compartments := clusterState.skyhooks[0].GetCompartments()
		Expect(compartments).To(HaveLen(1))
		Expect(compartments).To(HaveKey(v1alpha1.DefaultCompartmentName))

		defaultComp := compartments[v1alpha1.DefaultCompartmentName]
		// Verify budget was copied from InterruptionBudget
		Expect(defaultComp.Budget.Count).ToNot(BeNil())
		Expect(*defaultComp.Budget.Count).To(Equal(5))

		// Verify FixedStrategy was created with InitialBatch matching the count
		Expect(defaultComp.Strategy).ToNot(BeNil())
		Expect(defaultComp.Strategy.Fixed).ToNot(BeNil())
		Expect(*defaultComp.Strategy.Fixed.InitialBatch).To(Equal(5), "InitialBatch should match count budget")

		// Verify all nodes were assigned to the compartment
		Expect(len(defaultComp.GetNodes())).To(Equal(10))
	})

	It("Creates default 100% compartment when no InterruptionBudget and no DeploymentPolicy", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
					Spec:       v1alpha1.NodeWrightSpec{},
				},
			},
		}
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		// Create 10 nodes to test 100% behavior
		nodes := &corev1.NodeList{Items: make([]corev1.Node, 10)}
		for i := 0; i < 10; i++ {
			nodes.Items[i] = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node-%d", i)},
			}
		}

		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		// Verify default compartment was created with 100% budget (all nodes at once)
		compartments := clusterState.skyhooks[0].GetCompartments()
		Expect(compartments).To(HaveLen(1))
		Expect(compartments).To(HaveKey(v1alpha1.DefaultCompartmentName))

		defaultComp := compartments[v1alpha1.DefaultCompartmentName]
		// Verify 100% budget
		Expect(defaultComp.Budget.Percent).ToNot(BeNil())
		Expect(*defaultComp.Budget.Percent).To(Equal(100), "Should default to 100% budget")

		// Verify FixedStrategy with InitialBatch = all nodes (100% of 10 = 10)
		Expect(defaultComp.Strategy).ToNot(BeNil())
		Expect(defaultComp.Strategy.Fixed).ToNot(BeNil())
		Expect(*defaultComp.Strategy.Fixed.InitialBatch).To(Equal(10), "InitialBatch should be all nodes")

		// Verify all nodes were assigned to the compartment
		Expect(len(defaultComp.GetNodes())).To(Equal(10))
	})

	It("should add condition and set status when deployment policy is referenced but not found", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-skyhook",
						Generation: 1,
					},
					Spec: v1alpha1.NodeWrightSpec{
						DeploymentPolicy: "missing-policy",
					},
					Status: v1alpha1.NodeWrightStatus{
						CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
							"old-compartment": {
								Matched: 5,
								Ceiling: 3,
							},
						},
					},
				},
			},
		}
		// No deployment policies in the list
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
		nodes := &corev1.NodeList{Items: []corev1.Node{}}

		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		skyhookNodes := clusterState.skyhooks[0]

		// Verify no compartments were created
		compartments := skyhookNodes.GetCompartments()
		Expect(compartments).To(HaveLen(0))

		// Verify condition was added
		conditions := skyhookNodes.GetSkyhook().Status.Conditions
		Expect(conditions).NotTo(BeNil())
		condition := findSkyhookStatusCondition(conditions, wrapper.SkyhookConditionDeploymentPolicyNotFound)
		Expect(condition).NotTo(BeNil(), "DeploymentPolicyNotFound condition should be present")
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.Reason).To(Equal("DeploymentPolicyNotFound"))
		Expect(condition.Message).To(ContainSubstring("missing-policy"))

		legacyCondition := findSkyhookStatusCondition(conditions, wrapper.LegacySkyhookConditionType(wrapper.SkyhookConditionDeploymentPolicyNotFound))
		Expect(legacyCondition).NotTo(BeNil(), "legacy DeploymentPolicyNotFound condition should be retained")

		// Verify Updated flag was set
		Expect(skyhookNodes.GetSkyhook().Updated).To(BeTrue())

		// Test IntrospectSkyhook sets status to blocked
		changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)
		Expect(changed).To(BeTrue())
		Expect(skyhookNodes.Status()).To(Equal(v1alpha1.StatusBlocked))
	})

	It("should clear condition when deployment policy is found after being missing", func() {
		skyhooks := &v1alpha1.NodeWrightList{
			Items: []v1alpha1.NodeWright{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-skyhook",
						Generation: 2,
					},
					Spec: v1alpha1.NodeWrightSpec{
						DeploymentPolicy: "found-policy",
					},
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{
							{
								Type:               fmt.Sprintf("%s/DeploymentPolicyNotFound", v1alpha1.METADATA_PREFIX),
								Status:             metav1.ConditionTrue,
								ObservedGeneration: 1,
								LastTransitionTime: metav1.Now(),
								Reason:             "DeploymentPolicyNotFound",
								Message:            "DeploymentPolicy \"found-policy\" not found",
							},
						},
					},
				},
			},
		}
		// Deployment policy exists now
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{
			Items: []v1alpha1.DeploymentPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "found-policy"},
					Spec: v1alpha1.DeploymentPolicySpec{
						Default: v1alpha1.PolicyDefault{
							Budget: v1alpha1.DeploymentBudget{
								Percent: kptr.To(100),
							},
						},
					},
				},
			},
		}
		nodes := &corev1.NodeList{Items: []corev1.Node{}}

		clusterState, err := BuildState(skyhooks, nodes, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(clusterState.skyhooks).To(HaveLen(1))

		skyhookNodes := clusterState.skyhooks[0]

		// Verify compartments were created
		compartments := skyhookNodes.GetCompartments()
		Expect(compartments).To(HaveLen(1))
		Expect(compartments).To(HaveKey(v1alpha1.DefaultCompartmentName))

		// Verify condition was removed
		conditions := skyhookNodes.GetSkyhook().Status.Conditions
		Expect(findSkyhookStatusCondition(conditions, wrapper.SkyhookConditionDeploymentPolicyNotFound)).To(BeNil(), "DeploymentPolicyNotFound condition should be removed")
		Expect(findSkyhookStatusCondition(conditions, wrapper.LegacySkyhookConditionType(wrapper.SkyhookConditionDeploymentPolicyNotFound))).To(BeNil(), "legacy DeploymentPolicyNotFound condition should be removed")
	})

	It("leaves the NodeWrights it is given untouched, so the state can be rebuilt from them", func() {
		notFound := wrapper.SkyhookConditionDeploymentPolicyNotFound
		skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
			ObjectMeta: metav1.ObjectMeta{Name: "rebuilt-skyhook"},
			Spec:       v1alpha1.NodeWrightSpec{DeploymentPolicy: "found-policy"},
			Status: v1alpha1.NodeWrightStatus{Conditions: []metav1.Condition{
				{Type: notFound, Status: metav1.ConditionTrue},
				{Type: wrapper.LegacySkyhookConditionType(notFound), Status: metav1.ConditionTrue},
				{Type: wrapper.SkyhookConditionReady, Status: metav1.ConditionFalse},
			}},
		}}}
		live := skyhooks.DeepCopy()
		deploymentPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{{
			ObjectMeta: metav1.ObjectMeta{Name: "found-policy"},
			Spec:       v1alpha1.DeploymentPolicySpec{Default: v1alpha1.PolicyDefault{Budget: v1alpha1.DeploymentBudget{Percent: kptr.To(100)}}},
		}}}

		_, err := BuildState(skyhooks, &corev1.NodeList{}, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(skyhooks).To(Equal(live))

		rebuilt, err := BuildState(skyhooks, &corev1.NodeList{}, deploymentPolicies)
		Expect(err).ToNot(HaveOccurred())
		Expect(rebuilt.skyhooks[0].GetSkyhook().Status.Conditions).To(ConsistOf(HaveField("Type", wrapper.SkyhookConditionReady)))
	})
})

var _ = Describe("AddCompartmentNode", func() {
	It("should return error when compartment doesn't exist", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-node",
			},
		}

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-skyhook",
			},
		}

		skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
		Expect(err).NotTo(HaveOccurred())

		skyhookNodes := &skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(skyhook),
			nodes:        []wrapper.SkyhookNode{skyhookNode},
			compartments: make(map[string]*wrapper.Compartment),
		}

		// Try to add node to non-existent compartment
		err = skyhookNodes.AddCompartmentNode("non-existent-compartment", skyhookNode)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("compartment \"non-existent-compartment\" not found"))
		Expect(err.Error()).To(ContainSubstring("test-skyhook"))
	})

	It("should successfully add node when compartment exists", func() {
		compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
			Name: "test-compartment",
		}, nil)

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-node",
			},
		}

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-skyhook",
			},
		}

		skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
		Expect(err).NotTo(HaveOccurred())

		skyhookNodes := &skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(skyhook),
			nodes:        []wrapper.SkyhookNode{skyhookNode},
			compartments: make(map[string]*wrapper.Compartment),
		}
		skyhookNodes.AddCompartment("test-compartment", compartment)

		// Should succeed
		err = skyhookNodes.AddCompartmentNode("test-compartment", skyhookNode)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(compartment.GetNodes())).To(Equal(1))
	})
})

var _ = Describe("partitionNodesIntoCompartments", func() {
	It("should skip skyhooks with no deployment policy", func() {
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec:       v1alpha1.NodeWrightSpec{
				// No deployment policy
			},
		}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		}
		skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
		Expect(err).NotTo(HaveOccurred())

		skyhookNodes := &skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(skyhook),
			nodes:        []wrapper.SkyhookNode{skyhookNode},
			compartments: make(map[string]*wrapper.Compartment),
		}

		clusterState := &clusterState{
			skyhooks: []SkyhookNodes{skyhookNodes},
		}

		// Should not error, just skip
		err = partitionNodesIntoCompartments(clusterState)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should skip skyhooks with empty compartments (missing policy)", func() {
		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				DeploymentPolicy: "missing-policy", // Policy doesn't exist
			},
		}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		}
		skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
		Expect(err).NotTo(HaveOccurred())

		skyhookNodes := &skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(skyhook),
			nodes:        []wrapper.SkyhookNode{skyhookNode},
			compartments: make(map[string]*wrapper.Compartment), // Empty - policy not found
		}

		clusterState := &clusterState{
			skyhooks: []SkyhookNodes{skyhookNodes},
		}

		// Should skip gracefully instead of panicking
		err = partitionNodesIntoCompartments(clusterState)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should partition nodes when compartments exist", func() {
		compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
			Name: "test-compartment",
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{"type": "gpu"},
			},
		}, nil)

		defaultCompartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
			Name: v1alpha1.DefaultCompartmentName,
		}, nil)

		skyhook := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			Spec: v1alpha1.NodeWrightSpec{
				DeploymentPolicy: "test-policy",
			},
		}

		node1 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "gpu-node",
				Labels: map[string]string{"type": "gpu"},
			},
		}
		node2 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "cpu-node",
				Labels: map[string]string{"type": "cpu"},
			},
		}

		skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
		Expect(err).NotTo(HaveOccurred())
		skyhookNode2, err := wrapper.NewSkyhookNode(node2, skyhook)
		Expect(err).NotTo(HaveOccurred())

		skyhookNodes := &skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(skyhook),
			nodes:        []wrapper.SkyhookNode{skyhookNode1, skyhookNode2},
			compartments: make(map[string]*wrapper.Compartment),
		}
		skyhookNodes.AddCompartment("test-compartment", compartment)
		skyhookNodes.AddCompartment(v1alpha1.DefaultCompartmentName, defaultCompartment)

		clusterState := &clusterState{
			skyhooks: []SkyhookNodes{skyhookNodes},
		}

		// Should succeed
		err = partitionNodesIntoCompartments(clusterState)
		Expect(err).NotTo(HaveOccurred())

		// Verify nodes were assigned correctly
		Expect(len(compartment.GetNodes())).To(Equal(1))
		Expect(compartment.GetNodes()[0].GetNode().Name).To(Equal("gpu-node"))
		Expect(len(defaultCompartment.GetNodes())).To(Equal(1))
		Expect(defaultCompartment.GetNodes()[0].GetNode().Name).To(Equal("cpu-node"))
	})
})

var _ = Describe("NodePicker ignored batch nodes", func() {
	var state SkyhookNodes
	var ignored wrapper.SkyhookNode

	BeforeEach(func() {
		resources := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
			ObjectMeta: metav1.ObjectMeta{Name: "ignored-batch"},
			Spec: v1alpha1.NodeWrightSpec{
				InterruptionBudget: v1alpha1.InterruptionBudget{Count: kptr.To(1)},
				Packages: v1alpha1.Packages{"demo": {
					PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"},
					Image:      "example/demo",
				}},
			},
			Status: v1alpha1.NodeWrightStatus{NodePriority: map[string]metav1.Time{
				"ignored": metav1.NewTime(time.Unix(123, 0)),
			}},
		}}}
		nodes := &corev1.NodeList{Items: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: "ignored", Labels: map[string]string{v1alpha1.METADATA_PREFIX + "/ignore": "true"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "waiting"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "waiting-last"}},
		}}
		cluster, err := BuildState(resources, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		state = cluster.skyhooks[0]
		for _, node := range state.GetNodes() {
			node.SetStatus(v1alpha1.StatusWaiting)
		}
		_, ignored = state.GetNode("ignored")
	})

	It("numbers one pass's picks by name across compartments", func() {
		compartment := func(name string) v1alpha1.Compartment {
			return v1alpha1.Compartment{
				Name:     name,
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": name}},
				Budget:   v1alpha1.DeploymentBudget{Percent: ptr(100)},
			}
		}
		node := func(name, pool string) corev1.Node {
			return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pool": pool}}}
		}
		cluster, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
				ObjectMeta: metav1.ObjectMeta{Name: "pools"},
				Spec: v1alpha1.NodeWrightSpec{DeploymentPolicy: "pools", Packages: v1alpha1.Packages{
					"pkg": {PackageRef: v1alpha1.PackageRef{Name: "pkg", Version: "1.0.0"}, Image: "example/pkg"},
				}},
			}}},
			&corev1.NodeList{Items: []corev1.Node{node("d", "even"), node("a", "odd"), node("b", "even"), node("c", "odd")}},
			&v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{{
				ObjectMeta: metav1.ObjectMeta{Name: "pools"},
				Spec: v1alpha1.DeploymentPolicySpec{
					Default:      v1alpha1.PolicyDefault{Budget: v1alpha1.DeploymentBudget{Percent: ptr(100)}},
					Compartments: []v1alpha1.Compartment{compartment("odd"), compartment("even")},
				},
			}}},
		)
		Expect(err).NotTo(HaveOccurred())
		pools := cluster.skyhooks[0]

		Expect(NewNodePicker(testLogger, nil).SelectNodes(pools, cluster.skyhooks, nil)).To(HaveLen(4))
		for order, name := range []string{"a", "b", "c", "d"} {
			Expect(pools.GetSkyhook().NodeOrder(name)).To(Equal(order), name)
		}
	})

	DescribeTable("releases ignored nodes before selecting the next batch",
		func(status v1alpha1.Status) {
			ignored.SetStatus(status)
			for range 2 {
				picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
				Expect(picked).To(HaveLen(1))
				Expect(picked[0].GetNode().Name).To(Equal("waiting"))
				Expect(ignored.Status()).To(Equal(v1alpha1.StatusBlocked))
				Expect(state.GetSkyhook().Status.NodePriority).To(HaveKeyWithValue("ignored", metav1.NewTime(time.Unix(123, 0))))
				Expect(state.GetSkyhook().Status.NodeOrderOffset).To(BeZero())
			}
			Expect(state.GetSkyhook().Updated).To(BeTrue())
			condition := findSkyhookStatusCondition(state.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionNodesIgnored)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		},
		Entry("when already blocked", v1alpha1.StatusBlocked),
		Entry("when between packages", v1alpha1.StatusWaiting),
		Entry("when in progress", v1alpha1.StatusInProgress),
	)

	DescribeTable("preserves other members of the current batch",
		func(status v1alpha1.Status) {
			_, active := state.GetNode("waiting")
			active.SetStatus(status)
			pickedAt := metav1.NewTime(time.Unix(122, 0))
			state.GetSkyhook().Status.NodePriority["waiting"] = pickedAt
			picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
			Expect(picked).To(ConsistOf(active))
			Expect(ignored.Status()).To(Equal(v1alpha1.StatusBlocked))
			Expect(state.GetSkyhook().NodeOrder("waiting")).To(BeZero())
			Expect(state.GetSkyhook().Status.NodePriority).To(Equal(map[string]metav1.Time{"waiting": pickedAt, "ignored": metav1.NewTime(time.Unix(123, 0))}))
			Expect(state.GetSkyhook().Status.NodeOrderOffset).To(BeZero())
		},
		Entry("between packages", v1alpha1.StatusWaiting),
		Entry("in progress", v1alpha1.StatusInProgress),
	)

	// Unlike an ignored node, a node held for a pending reboot may still be cordoned mid-stage, so it
	// keeps its slot under the budget of 1 instead of letting the next node start.
	DescribeTable("keeps a held node's batch slot without giving it work",
		func(status v1alpha1.Status) {
			inBatch := ignored
			delete(inBatch.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")
			inBatch.SetStatus(status)
			picker := NewNodePicker(testLogger, nil)
			picker.Exclude([]string{"ignored"})

			Expect(picker.SelectNodes(state, nil, nil)).To(BeEmpty())
			Expect(state.GetSkyhook().Status.NodePriority).To(Equal(map[string]metav1.Time{"ignored": metav1.NewTime(time.Unix(123, 0))}))
		},
		Entry("in progress", v1alpha1.StatusInProgress),
		Entry("between packages", v1alpha1.StatusWaiting),
	)

	It("does not admit a held node into a new batch", func() {
		// The held node comes first, so a new batch of 1 would otherwise spend its only slot on a
		// node that gets no work, on every pass.
		state.GetSkyhook().Status.NodePriority = nil
		_, last := state.GetNode("waiting-last")
		picker := NewNodePicker(testLogger, nil)
		picker.Exclude([]string{"waiting"})

		Expect(picker.SelectNodes(state, nil, nil)).To(ConsistOf(last))
		Expect(state.GetSkyhook().Status.NodePriority).To(HaveKey("waiting-last"))
		Expect(state.GetSkyhook().Status.NodePriority).ToNot(HaveKey("waiting"))
	})

	It("keeps a node in the batch when the ignore label is false", func() {
		ignored.GetNode().Labels[v1alpha1.METADATA_PREFIX+"/ignore"] = "false"
		picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
		Expect(picked).To(ConsistOf(ignored))
		Expect(state.GetSkyhook().Status.NodePriority).To(HaveKey("ignored"))
		Expect(state.GetSkyhook().Status.NodeOrderOffset).To(BeZero())
	})

	It("resumes an unignored sticky node without losing its package state", func() {
		ignored.GetNode().Spec.Unschedulable = true
		pkg := state.GetSkyhook().Spec.Packages["demo"]
		packageState := v1alpha1.NodeState{pkg.GetUniqueName(): {Name: pkg.Name, Version: pkg.Version, Image: pkg.Image, Stage: v1alpha1.StageApply, State: v1alpha1.StateComplete}}
		Expect(ignored.SetState(packageState)).To(Succeed())
		picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
		Expect(picked).To(HaveLen(1))
		picked[0].SetStatus(v1alpha1.StatusBlocked)
		picked[0].GetNode().Labels[v1alpha1.METADATA_PREFIX+"/ignore"] = "true"
		delete(ignored.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")

		picked = NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
		Expect(picked).To(ConsistOf(ignored))
		Expect(state.GetSkyhook().Status.NodePriority["ignored"]).To(Equal(metav1.NewTime(time.Unix(123, 0))))
		Expect(ignored.State()).To(Equal(packageState))
		Expect(ignored.NextStage(&pkg)).To(Equal(kptr.To(v1alpha1.StageConfig)))
		Expect(ignored.GetNode().Spec.Unschedulable).To(BeTrue())
	})

	DescribeTable("skips untolerated sticky nodes and resumes them when tolerable",
		func(status v1alpha1.Status) {
			delete(ignored.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")
			ignored.GetNode().Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
			ignored.SetStatus(status)
			for range 3 {
				picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
				Expect(picked).To(HaveLen(1))
				Expect(picked[0].GetNode().Name).To(Equal("waiting"))
				Expect(ignored.Status()).To(Equal(v1alpha1.StatusBlocked))
				Expect(state.GetSkyhook().Status.NodePriority).To(HaveKey("ignored"))
				Expect(state.GetSkyhook().Status.NodeOrderOffset).To(BeZero())
			}
			condition := findSkyhookStatusCondition(state.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionTaintNotTolerable)
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			ignored.GetNode().Spec.Taints = nil
			_, waiting := state.GetNode("waiting")
			Expect(NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)).To(ConsistOf(ignored, waiting))
		},
		Entry("when blocked", v1alpha1.StatusBlocked),
		Entry("between packages", v1alpha1.StatusWaiting),
		Entry("when in progress", v1alpha1.StatusInProgress),
	)

	It("blocks untolerated waiting nodes outside the active batch", func() {
		delete(ignored.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")
		ignored.GetNode().Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
		_, active := state.GetNode("waiting")
		active.SetStatus(v1alpha1.StatusInProgress)
		pickedAt := metav1.NewTime(time.Unix(122, 0))
		state.GetSkyhook().Status.NodePriority = map[string]metav1.Time{"waiting": pickedAt}

		for range 3 {
			Expect(NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)).To(ConsistOf(active))
			Expect(ignored.Status()).To(Equal(v1alpha1.StatusBlocked))
			Expect(state.GetSkyhook().Status.NodePriority).To(Equal(map[string]metav1.Time{"waiting": pickedAt}))
			condition := findSkyhookStatusCondition(state.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionTaintNotTolerable)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		}
	})

	It("preserves complete status for untolerated nodes", func() {
		delete(ignored.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")
		ignored.GetNode().Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
		pkg := state.GetSkyhook().Spec.Packages["demo"]
		Expect(ignored.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		Expect(ignored.IsComplete()).To(BeTrue())
		ignored.SetStatus(v1alpha1.StatusComplete)

		picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
		Expect(picked).To(HaveLen(1))
		Expect(picked[0].GetNode().Name).To(Equal("waiting"))
		Expect(ignored.Status()).To(Equal(v1alpha1.StatusComplete))
	})

	It("skips ineligible nodes before filling a new batch", func() {
		state.GetSkyhook().Status.NodePriority = nil
		_, waiting := state.GetNode("waiting")
		waiting.GetNode().Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
		_, last := state.GetNode("waiting-last")
		Expect(NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)).To(ConsistOf(last))
		Expect(state.GetSkyhook().Status.NodePriority).To(HaveLen(1))
	})

	It("does not change settled ignored nodes held by sequencing", func() {
		state.GetSkyhook().Spec.Priority = 2
		higher := state.GetSkyhook().NodeWright.DeepCopy()
		higher.Name = "higher-priority"
		higher.Spec.Priority = 1
		higher.Status = v1alpha1.NodeWrightStatus{}
		ignored.SetStatus(v1alpha1.StatusBlocked)
		node := ignored.GetNode().DeepCopy()
		resources := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{*higher, *state.GetSkyhook().NodeWright.DeepCopy()}}
		cluster, err := BuildState(resources, &corev1.NodeList{Items: []corev1.Node{*node}}, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		var lower SkyhookNodes
		for _, resource := range cluster.skyhooks {
			if resource.GetSkyhook().Name == "ignored-batch" {
				lower = resource
			}
		}
		Expect(lower).NotTo(BeNil())
		_, settled := lower.GetNode("ignored")
		Expect(settled.Changed()).To(BeFalse())
		Expect(IsNodeReadyForSkyhook("ignored", lower, cluster.skyhooks)).To(BeFalse())
		for range 3 {
			IntrospectNode(settled, lower, cluster.skyhooks, nil, nil, testLogger)
			Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, cluster.skyhooks, nil)).To(BeEmpty())
			Expect(settled.Status()).To(Equal(v1alpha1.StatusBlocked))
			Expect(settled.Changed()).To(BeFalse())
		}
	})
})

var _ = Describe("blocked nodes held by sequencing", func() {
	// build returns the lower-priority NodeWright's view of a node already settled at Blocked
	// while an incomplete higher-priority NodeWright holds it.
	build := func(node corev1.Node, sequencing v1alpha1.SequencingMode) (SkyhookNodes, wrapper.SkyhookNode, []SkyhookNodes) {
		packages := v1alpha1.Packages{"demo": {PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"}, Image: "example/demo"}}
		higher := v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: "higher"}, Spec: v1alpha1.NodeWrightSpec{Priority: 1, Sequencing: sequencing, Packages: packages}}
		lower := v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: "lower"}, Spec: v1alpha1.NodeWrightSpec{Priority: 2, Packages: packages}}
		node.Name = "held"
		// Settled means both halves SetStatus writes: the status annotation and its label.
		status := map[string]string{v1alpha1.METADATA_PREFIX + "/status_lower": string(v1alpha1.StatusBlocked)}
		node.Annotations = status
		node.Labels = status
		cluster, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{higher, lower}}, &corev1.NodeList{Items: []corev1.Node{node}}, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		for _, s := range cluster.skyhooks {
			if s.GetSkyhook().Name == "lower" {
				_, held := s.GetNode("held")
				Expect(IsNodeReadyForSkyhook("held", s, cluster.skyhooks)).To(BeFalse())
				return s, held, cluster.skyhooks
			}
		}
		Fail("lower NodeWright missing from cluster state")
		return nil, nil, nil
	}

	It("keeps an untolerated node blocked instead of flipping it to waiting", func() {
		taint := corev1.Taint{Key: "special", Value: "yes", Effect: corev1.TaintEffectNoSchedule}
		lower, held, all := build(corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{taint}}}, v1alpha1.SequencingNode)
		for range 3 {
			IntrospectSkyhook(lower, all, nil, nil, testLogger)
			Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(BeEmpty())
			Expect(held.Status()).To(Equal(v1alpha1.StatusBlocked))
			Expect(held.Changed()).To(BeFalse())
		}
	})

	It("returns a node to waiting once nothing blocks it", func() {
		lower, held, all := build(corev1.Node{}, v1alpha1.SequencingAll)
		IntrospectSkyhook(lower, all, nil, nil, testLogger)
		Expect(held.Status()).To(Equal(v1alpha1.StatusWaiting))
	})

	DescribeTable("does not block a node on taints the package pods tolerate",
		func(runtimeRequired bool, taint corev1.Taint) {
			opts := SkyhookOperatorOptions{RuntimeRequiredTaint: "nodewright.nvidia.com=runtime-required:NoSchedule"}
			resources := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
				ObjectMeta: metav1.ObjectMeta{Name: "tolerant"},
				Spec: v1alpha1.NodeWrightSpec{
					RuntimeRequired: runtimeRequired,
					Packages:        v1alpha1.Packages{"demo": {PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"}, Image: "example/demo"}},
				},
			}}}
			nodes := &corev1.NodeList{Items: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "tainted"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{taint}}}}}
			cluster, err := BuildState(resources, nodes, &v1alpha1.DeploymentPolicyList{})
			Expect(err).NotTo(HaveOccurred())

			IntrospectSkyhook(cluster.skyhooks[0], cluster.skyhooks, opts.GetRuntimeRequiredTolerations(), nil, testLogger)
			_, node := cluster.skyhooks[0].GetNode("tainted")
			Expect(node.Status()).NotTo(Equal(v1alpha1.StatusBlocked))
		},
		Entry("runtime-required taint on a runtimeRequired NodeWright", true,
			corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}),
		Entry("runtime-required taint on a plain NodeWright", false,
			corev1.Taint{Key: "nodewright.nvidia.com", Value: "runtime-required", Effect: corev1.TaintEffectNoSchedule}),
		Entry("cordon taint with any effect", false,
			corev1.Taint{Key: TaintUnschedulable, Effect: corev1.TaintEffectNoExecute}),
	)
})

var _ = Describe("NodePicker nodes waiting on a higher-priority NodeWright", func() {
	reboot := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "reboot", Version: "1.0.0"}, Image: "example/reboot"}
	setup := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "setup", Version: "1.0.0"}, Image: "example/setup"}
	pickedAt := metav1.NewTime(time.Unix(123, 0))

	var lower SkyhookNodes
	var all []SkyhookNodes
	var stuck, free, stuckInHigher wrapper.SkyhookNode

	// build puts "stuck" in both NodeWrights and "free" in the lower one only, with the higher one
	// not yet complete on "stuck". "stuck" comes first, so a new batch of 1 would otherwise take it.
	build := func(nodePriority map[string]metav1.Time) {
		higher := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "higher"},
			Spec: v1alpha1.NodeWrightSpec{
				Priority:     1,
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"shared": "true"}},
				Packages:     v1alpha1.Packages{reboot.Name: reboot},
			},
		}
		lowerResource := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "lower"},
			Spec: v1alpha1.NodeWrightSpec{
				Priority:           2,
				InterruptionBudget: v1alpha1.InterruptionBudget{Count: kptr.To(1)},
				Packages:           v1alpha1.Packages{setup.Name: setup},
			},
			Status: v1alpha1.NodeWrightStatus{NodePriority: nodePriority},
		}
		nodes := &corev1.NodeList{Items: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: "stuck", Labels: map[string]string{"shared": "true"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "free"}},
		}}
		cluster, err := BuildState(&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{higher, lowerResource}}, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		all = cluster.skyhooks
		for _, s := range all {
			switch s.GetSkyhook().Name {
			case "lower":
				lower = s
			case "higher":
				_, stuckInHigher = s.GetNode("stuck")
			}
		}
		_, stuck = lower.GetNode("stuck")
		_, free = lower.GetNode("free")
		IntrospectSkyhook(lower, all, nil, nil, testLogger)
		Expect(IsNodeReadyForSkyhook("stuck", lower, all)).To(BeFalse())
	}

	It("does not admit the node to a new batch", func() {
		build(nil)
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(free))
		Expect(lower.GetSkyhook().Status.NodePriority).To(HaveKey("free"))
		Expect(lower.GetSkyhook().Status.NodePriority).NotTo(HaveKey("stuck"))
	})

	It("frees the slot of a node reserved before it was ready, keeping its place", func() {
		build(map[string]metav1.Time{"stuck": pickedAt})
		for range 3 {
			Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(free))
			Expect(lower.GetSkyhook().Status.NodePriority).To(HaveKeyWithValue("stuck", pickedAt))
			Expect(lower.GetSkyhook().Status.NodeOrderOffset).To(BeZero())
			Expect(lower.GetSkyhook().NodeOrder("stuck")).To(BeZero())
			Expect(lower.GetSkyhook().NodeOrder("free")).To(Equal(1))
		}
	})

	DescribeTable("keeps the slot of a node with work in flight here",
		func(stage v1alpha1.Stage, state v1alpha1.State, launched map[string]bool) {
			build(map[string]metav1.Time{"stuck": pickedAt})
			Expect(stuck.Upsert(setup.PackageRef, setup.Image, state, stage, 0, "")).To(Succeed())
			for range 3 {
				Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, launched)).To(ConsistOf(stuck))
				Expect(lower.GetSkyhook().Status.NodePriority).To(Equal(map[string]metav1.Time{"stuck": pickedAt}))
			}
		},
		Entry("in progress with its Job running", v1alpha1.StageApply, v1alpha1.StateInProgress, map[string]bool{"stuck": true}),
		Entry("erroring", v1alpha1.StageApply, v1alpha1.StateErroring, nil),
		Entry("between stages", v1alpha1.StageApply, v1alpha1.StateComplete, nil),
	)

	It("does not hold the slot for state an earlier rollout left complete", func() {
		build(map[string]metav1.Time{"stuck": pickedAt})
		previous := v1alpha1.PackageRef{Name: setup.Name, Version: "0.9.0"}
		Expect(stuck.Upsert(previous, setup.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		_, err := HandleVersionChange(lower)
		Expect(err).NotTo(HaveOccurred())
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(free))
	})

	It("does not hold the slot for a config change only marked to start", func() {
		build(map[string]metav1.Time{"stuck": pickedAt})
		Expect(stuck.Upsert(setup.PackageRef, setup.Image, v1alpha1.StateInProgress, v1alpha1.StageConfig, 0, "")).To(Succeed())
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(free))
	})

	It("starts the node here only after the higher-priority NodeWright completes on it", func() {
		build(map[string]metav1.Time{"stuck": pickedAt})
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(free))

		Expect(free.Upsert(setup.PackageRef, setup.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		IntrospectSkyhook(lower, all, nil, nil, testLogger)
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(BeEmpty())

		Expect(stuckInHigher.Upsert(reboot.PackageRef, reboot.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		Expect(IsNodeReadyForSkyhook("stuck", lower, all)).To(BeTrue())
		IntrospectSkyhook(lower, all, nil, nil, testLogger)
		Expect(NewNodePicker(testLogger, nil).SelectNodes(lower, all, nil)).To(ConsistOf(stuck))
		Expect(lower.GetSkyhook().Status.NodePriority).To(Equal(map[string]metav1.Time{"stuck": pickedAt}))
	})
})

var _ = Describe("CleanupRemovedNodes", func() {
	It("should cleanup removed nodes from all status maps", func() {
		// Create mock skyhook nodes
		mockSkyhookNodes := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		// Create mock nodes that currently exist
		mockNode1 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node1"},
		}
		mockNode2 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node2"},
		}

		// Create actual wrapper nodes using NewSkyhookNodeOnly
		node1, err := wrapper.NewSkyhookNode(
			mockNode1,
			&v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		node2, err := wrapper.NewSkyhookNode(
			mockNode2,
			&v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			},
		)
		Expect(err).NotTo(HaveOccurred())

		// Create mock skyhook wrapper with status maps containing both existing and removed nodes
		mockSkyhook := &wrapper.Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{
					NodeState: map[string]v1alpha1.NodeState{
						"node1":        {},
						"node2":        {},
						"removed-node": {},
					},
					NodeStatus: map[string]v1alpha1.Status{
						"node1":        v1alpha1.StatusComplete,
						"node2":        v1alpha1.StatusInProgress,
						"removed-node": v1alpha1.StatusErroring,
					},
					NodeBootIds: map[string]string{
						"node1":        "boot-id-1",
						"node2":        "boot-id-2",
						"removed-node": "boot-id-removed",
					},
					NodePriority: map[string]metav1.Time{
						"node1":        metav1.Now(),
						"node2":        metav1.Now(),
						"removed-node": metav1.Now(),
					},
					ConfigUpdates: map[string][]string{
						"package1": {"config1"},
						"package2": {"config2"},
						"package3": {"config3"},
					},
				},
			},
			Updated: false,
		}

		// Set up mock expectations
		mockSkyhookNodes.EXPECT().GetNodes().Return([]wrapper.SkyhookNode{
			node1,
			node2,
		})
		mockSkyhookNodes.EXPECT().GetSkyhook().Return(mockSkyhook)

		// Call the function
		CleanupRemovedNodes(mockSkyhookNodes)

		// Verify that removed-node was cleaned up from all maps
		Expect(mockSkyhook.Status.NodeState).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodeState).To(HaveKey("node2"))
		Expect(mockSkyhook.Status.NodeState).NotTo(HaveKey("removed-node"))

		Expect(mockSkyhook.Status.NodeStatus).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodeStatus).To(HaveKey("node2"))
		Expect(mockSkyhook.Status.NodeStatus).NotTo(HaveKey("removed-node"))

		Expect(mockSkyhook.Status.NodeBootIds).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodeBootIds).To(HaveKey("node2"))
		Expect(mockSkyhook.Status.NodeBootIds).NotTo(HaveKey("removed-node"))

		Expect(mockSkyhook.Status.NodePriority).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodePriority).To(HaveKey("node2"))
		Expect(mockSkyhook.Status.NodePriority).NotTo(HaveKey("removed-node"))

		// ConfigUpdates should NOT be cleaned up by node removal since it's keyed by package names
		Expect(mockSkyhook.Status.ConfigUpdates).To(HaveKey("package1"))
		Expect(mockSkyhook.Status.ConfigUpdates).To(HaveKey("package2"))
		Expect(mockSkyhook.Status.ConfigUpdates).To(HaveKey("package3"))

		// Verify NodeOrderOffset was incremented for the removed node
		Expect(mockSkyhook.Status.NodeOrderOffset).To(Equal(1))

		// Verify that Updated flag was set since changes were made
		Expect(mockSkyhook.Updated).To(BeTrue())
	})

	It("should not set Updated flag when no nodes are removed", func() {
		// Create mock skyhook nodes
		mockSkyhookNodes := skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())
		// Create mock nodes that currently exist
		mockNode1 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node1"},
		}

		// Create actual wrapper nodes using NewSkyhookNodeOnly
		node1, err := wrapper.NewSkyhookNode(
			mockNode1,
			&v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			},
		)
		Expect(err).NotTo(HaveOccurred())

		// Create mock skyhook wrapper with status maps containing both existing and removed nodes
		mockSkyhook := &wrapper.Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{
					NodeState: map[string]v1alpha1.NodeState{
						"node1": {},
					},
					NodeStatus: map[string]v1alpha1.Status{
						"node1": v1alpha1.StatusComplete,
					},
					NodeBootIds: map[string]string{
						"node1": "boot-id-1",
					},
					NodePriority: map[string]metav1.Time{
						"node1": metav1.Now(),
					},
					ConfigUpdates: map[string][]string{
						"package1": {"config1"},
					},
				},
			},
			Updated: false,
		}

		// Set up mock expectations
		mockSkyhookNodes.EXPECT().GetNodes().Return([]wrapper.SkyhookNode{
			node1,
		})
		mockSkyhookNodes.EXPECT().GetSkyhook().Return(mockSkyhook)

		// Call the function
		CleanupRemovedNodes(mockSkyhookNodes)

		// Verify that removed-node was cleaned up from all maps
		Expect(mockSkyhook.Status.NodeState).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodeStatus).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodeBootIds).To(HaveKey("node1"))
		Expect(mockSkyhook.Status.NodePriority).To(HaveKey("node1"))
		// ConfigUpdates should remain unchanged since it's keyed by package names, not node names
		Expect(mockSkyhook.Status.ConfigUpdates).To(HaveKey("package1"))

		// Verify NodeOrderOffset was NOT incremented
		Expect(mockSkyhook.Status.NodeOrderOffset).To(Equal(0))

		// Verify that Updated flag was NOT set since no changes were made
		Expect(mockSkyhook.Updated).To(BeFalse())
	})

	Describe("isSkyhookControlledNodeStatus", func() {
		It("should return true for disabled status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusDisabled)
			Expect(result).To(BeTrue())
		})

		It("should return true for paused status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusPaused)
			Expect(result).To(BeTrue())
		})

		It("should return true for waiting status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusWaiting)
			Expect(result).To(BeTrue())
		})

		It("should return false for complete status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusComplete)
			Expect(result).To(BeFalse())
		})

		It("should return false for in_progress status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusInProgress)
			Expect(result).To(BeFalse())
		})

		It("should return false for erroring status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusErroring)
			Expect(result).To(BeFalse())
		})

		It("should return true for blocked status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusBlocked)
			Expect(result).To(BeTrue())
		})

		It("should return false for unknown status", func() {
			result := isSkyhookControlledNodeStatus(v1alpha1.StatusUnknown)
			Expect(result).To(BeFalse())
		})
	})

	Describe("UpdateSkyhookPauseStatus", func() {
		var mockSkyhookNodes *skyhookNodesMock.MockSkyhookNodes
		var mockSkyhook *wrapper.Skyhook
		var mockNode1 wrapper.SkyhookNode
		var mockNode2 wrapper.SkyhookNode

		BeforeEach(func() {
			mockSkyhookNodes = skyhookNodesMock.NewMockSkyhookNodes(GinkgoT())

			// Create a real skyhook for testing
			mockSkyhook = &wrapper.Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-skyhook",
						Annotations: map[string]string{},
					},
					Status: v1alpha1.NodeWrightStatus{
						Status: v1alpha1.StatusInProgress,
					},
				},
			}

			// Create real nodes for testing
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}

			var err error
			mockNode1, err = wrapper.NewSkyhookNode(node1, mockSkyhook.NodeWright)
			Expect(err).NotTo(HaveOccurred())

			mockNode2, err = wrapper.NewSkyhookNode(node2, mockSkyhook.NodeWright)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update status to paused when skyhook is paused and status is not already paused", func() {
			// Set up the skyhook as paused
			mockSkyhook.Annotations[v1alpha1.METADATA_PREFIX+"/pause"] = annotationTrueValue

			// Set up mock expectations
			mockSkyhookNodes.EXPECT().IsPaused().Return(true)
			mockSkyhookNodes.EXPECT().Status().Return(v1alpha1.StatusInProgress)
			mockSkyhookNodes.EXPECT().SetStatus(v1alpha1.StatusPaused).Once()
			mockSkyhookNodes.EXPECT().GetNodes().Return([]wrapper.SkyhookNode{mockNode1, mockNode2})
			mockSkyhookNodes.EXPECT().UpdateCondition(testLogger).Return(false)

			// Call the function
			result := UpdateSkyhookPauseStatus(mockSkyhookNodes, testLogger)

			// Verify the result
			Expect(result).To(BeTrue())
		})

		It("should not change status when skyhook and all nodes are already paused", func() {
			// Set up the skyhook as paused with paused status
			mockSkyhook.Annotations[v1alpha1.METADATA_PREFIX+"/pause"] = annotationTrueValue
			mockNode1.SetStatus(v1alpha1.StatusPaused)
			mockNode2.SetStatus(v1alpha1.StatusPaused)

			// Set up mock expectations
			mockSkyhookNodes.EXPECT().IsPaused().Return(true)
			mockSkyhookNodes.EXPECT().Status().Return(v1alpha1.StatusPaused)
			mockSkyhookNodes.EXPECT().GetNodes().Return([]wrapper.SkyhookNode{mockNode1, mockNode2})
			mockSkyhookNodes.EXPECT().UpdateCondition(testLogger).Return(false)

			// Call the function
			result := UpdateSkyhookPauseStatus(mockSkyhookNodes, testLogger)

			// Verify the result
			Expect(result).To(BeFalse())
		})

		It("should reconcile node statuses when skyhook is already paused", func() {
			mockSkyhook.Annotations[v1alpha1.METADATA_PREFIX+"/pause"] = annotationTrueValue
			mockNode1.SetStatus(v1alpha1.StatusInProgress)
			mockNode2.SetStatus(v1alpha1.StatusPaused)

			mockSkyhookNodes.EXPECT().IsPaused().Return(true)
			mockSkyhookNodes.EXPECT().Status().Return(v1alpha1.StatusPaused)
			mockSkyhookNodes.EXPECT().GetNodes().Return([]wrapper.SkyhookNode{mockNode1, mockNode2})
			mockSkyhookNodes.EXPECT().UpdateCondition(testLogger).Return(false)

			result := UpdateSkyhookPauseStatus(mockSkyhookNodes, testLogger)

			Expect(result).To(BeTrue())
			Expect(mockNode1.Status()).To(Equal(v1alpha1.StatusPaused))
			Expect(mockNode2.Status()).To(Equal(v1alpha1.StatusPaused))
		})

		It("should not change status when skyhook is not paused", func() {
			// Set up the skyhook as not paused
			mockSkyhook.Annotations[v1alpha1.METADATA_PREFIX+"/pause"] = "false"

			// Set up mock expectations
			mockSkyhookNodes.EXPECT().IsPaused().Return(false)

			// Call the function
			result := UpdateSkyhookPauseStatus(mockSkyhookNodes, testLogger)

			// Verify the result
			Expect(result).To(BeFalse())
		})

		It("should not change status when skyhook pause annotation is missing", func() {
			// Set up mock expectations no pause annotation means not paused
			mockSkyhookNodes.EXPECT().IsPaused().Return(false)

			// Call the function
			result := UpdateSkyhookPauseStatus(mockSkyhookNodes, testLogger)

			// Verify the result
			Expect(result).To(BeFalse())
		})
	})

	Describe("IntrospectSkyhook", func() {
		var testSkyhook *v1alpha1.NodeWright
		var testNode *corev1.Node

		BeforeEach(func() {
			testSkyhook = &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-skyhook",
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.NodeWrightSpec{
					Packages: map[string]v1alpha1.Package{
						"test-package": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package", Version: "1.0.0"},
							Image:      "test-image",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
				},
			}

			testNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
				},
			}
		})

		It("should set status to disabled when skyhook is disabled", func() {
			// Set up the skyhook as disabled
			testSkyhook.Annotations["nodewright.nvidia.com/disable"] = annotationTrueValue

			skyhookNode, err := wrapper.NewSkyhookNode(testNode, testSkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode},
			}

			// Call the function
			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the result
			Expect(changed).To(BeTrue())
			Expect(skyhookNodes.Status()).To(Equal(v1alpha1.StatusDisabled))
		})

		It("should set status to paused when skyhook is paused", func() {
			// Set up the skyhook as paused
			testSkyhook.Annotations["nodewright.nvidia.com/pause"] = annotationTrueValue

			skyhookNode, err := wrapper.NewSkyhookNode(testNode, testSkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode},
			}

			// Call the function
			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the result
			Expect(changed).To(BeTrue())
			Expect(skyhookNodes.Status()).To(Equal(v1alpha1.StatusPaused))
		})

		It("should set per-node waiting status when node is blocked by higher priority skyhook", func() {
			// Test per-node priority: A node should be waiting if it hasn't completed
			// higher-priority skyhooks that target that same node.
			// Create higher priority skyhook (priority 1)
			higherPrioritySkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "skyhook-1"},
				Spec: v1alpha1.NodeWrightSpec{
					Priority: 1,
					Packages: map[string]v1alpha1.Package{
						"test-package-1": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package-1", Version: "1.0.0"},
							Image:      "test-image-1",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress},
			}

			// Create lower priority skyhook (priority 2)
			lowerPrioritySkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "skyhook-2"},
				Spec: v1alpha1.NodeWrightSpec{
					Priority: 2,
					Packages: map[string]v1alpha1.Package{
						"test-package-2": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package-2", Version: "1.0.0"},
							Image:      "test-image-2",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress},
			}

			// Use the same node for both skyhooks to test per-node waiting
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

			skyhookNode1ForHigher, err := wrapper.NewSkyhookNode(node1, higherPrioritySkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode1ForLower, err := wrapper.NewSkyhookNode(node1, lowerPrioritySkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes1 := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(higherPrioritySkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode1ForHigher},
			}

			skyhookNodes2 := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(lowerPrioritySkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode1ForLower},
			}

			allSkyhooks := []SkyhookNodes{skyhookNodes1, skyhookNodes2}

			// Call the function - node-1 in skyhook2 should be waiting because
			// it hasn't completed skyhook1 yet (per-node priority)
			changed := IntrospectSkyhook(skyhookNodes2, allSkyhooks, nil, nil, testLogger)

			// Verify the result - node should be waiting
			Expect(changed).To(BeTrue())
			// The node status should be waiting (set per-node by IntrospectNode)
			Expect(skyhookNode1ForLower.Status()).To(Equal(v1alpha1.StatusWaiting))
		})

		It("should not set waiting status when node is not in higher priority skyhook", func() {
			// Test that a node doesn't wait if it's not targeted by higher-priority skyhooks
			higherPrioritySkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "skyhook-1"},
				Spec: v1alpha1.NodeWrightSpec{
					Priority: 1,
					Packages: map[string]v1alpha1.Package{
						"test-package-1": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package-1", Version: "1.0.0"},
							Image:      "test-image-1",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress},
			}

			lowerPrioritySkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "skyhook-2"},
				Spec: v1alpha1.NodeWrightSpec{
					Priority: 2,
					Packages: map[string]v1alpha1.Package{
						"test-package-2": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package-2", Version: "1.0.0"},
							Image:      "test-image-2",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress},
			}

			// Different nodes for each skyhook
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, higherPrioritySkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode2, err := wrapper.NewSkyhookNode(node2, lowerPrioritySkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes1 := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(higherPrioritySkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode1},
			}

			skyhookNodes2 := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(lowerPrioritySkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode2},
			}

			allSkyhooks := []SkyhookNodes{skyhookNodes1, skyhookNodes2}

			// Call the function - node-2 should NOT be waiting because
			// skyhook1 doesn't target node-2
			IntrospectSkyhook(skyhookNodes2, allSkyhooks, nil, nil, testLogger)

			// Node-2 should not be waiting (it's not in skyhook1)
			Expect(skyhookNode2.Status()).NotTo(Equal(v1alpha1.StatusWaiting))
		})

		It("should not change status when skyhook is complete", func() {
			// Create a complete skyhook with no packages
			completeSkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Status:     v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusComplete},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			}

			skyhookNode, err := wrapper.NewSkyhookNode(node, completeSkyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode.SetStatus(v1alpha1.StatusComplete)

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(completeSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode},
			}

			// Call the function
			_ = IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the result - status should stay complete
			Expect(skyhookNodes.Status()).To(Equal(v1alpha1.StatusComplete))
		})

		It("should prune completed nodes from node priority when skyhook is complete", func() {
			completeSkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusComplete,
					NodePriority: map[string]metav1.Time{
						"test-node": metav1.NewTime(time.Unix(123, 0)),
					},
					NodeOrderOffset: 1,
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
			}

			skyhookNode, err := wrapper.NewSkyhookNode(node, completeSkyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode.SetStatus(v1alpha1.StatusComplete)

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(completeSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode},
			}

			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			Expect(changed).To(BeTrue())
			Expect(skyhookNodes.GetSkyhook().Status.NodePriority).NotTo(HaveKey("test-node"))
			Expect(skyhookNodes.GetSkyhook().Status.NodeOrderOffset).To(Equal(2))
			Expect(skyhookNodes.GetSkyhook().Updated).To(BeTrue())
		})

		It("should return true when node status changes", func() {
			skyhookNode, err := wrapper.NewSkyhookNode(testNode, testSkyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode.SetStatus(v1alpha1.StatusUnknown)

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode},
			}

			// Call the function
			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the result
			Expect(changed).To(BeTrue())
		})

		It("should set Unknown nodes to Waiting when in compartments", func() {
			skyhookNode, err := wrapper.NewSkyhookNode(testNode, testSkyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode.SetStatus(v1alpha1.StatusUnknown)

			// Create a compartment and add the node
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: v1alpha1.DefaultCompartmentName,
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(100),
				},
			}, nil)
			compartment.AddNode(skyhookNode)

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment(v1alpha1.DefaultCompartmentName, compartment)

			// Call IntrospectSkyhook which calls IntrospectNode
			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the node status changed from Unknown to Waiting
			Expect(changed).To(BeTrue())
			Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusWaiting))
		})

		It("should keep Unknown nodes Unknown when no compartments exist", func() {
			skyhookNode, err := wrapper.NewSkyhookNode(testNode, testSkyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode.SetStatus(v1alpha1.StatusUnknown)

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode},
				compartments: make(map[string]*wrapper.Compartment), // No compartments
			}

			// Call IntrospectSkyhook which calls IntrospectNode
			_ = IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the node status stays Unknown (error state - no compartments)
			// Note: IntrospectSkyhook might return true due to UpdateCondition, but the important
			// thing is that the node status remains Unknown when no compartments exist
			Expect(skyhookNode.Status()).To(Equal(v1alpha1.StatusUnknown))
		})

		It("should handle multiple nodes correctly when disabled", func() {
			// Set up the skyhook as disabled
			testSkyhook.Annotations["nodewright.nvidia.com/disable"] = annotationTrueValue

			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, testSkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode2, err := wrapper.NewSkyhookNode(node2, testSkyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:   []wrapper.SkyhookNode{skyhookNode1, skyhookNode2},
			}

			// Call the function
			changed := IntrospectSkyhook(skyhookNodes, []SkyhookNodes{skyhookNodes}, nil, nil, testLogger)

			// Verify the result
			Expect(changed).To(BeTrue())
			Expect(skyhookNodes.Status()).To(Equal(v1alpha1.StatusDisabled))
			Expect(skyhookNode1.Status()).To(Equal(v1alpha1.StatusDisabled))
			Expect(skyhookNode2.Status()).To(Equal(v1alpha1.StatusDisabled))
		})
	})

	Describe("IntrospectNode leaving a paused, disabled, blocked or waiting status", func() {
		pkg := v1alpha1.Package{
			PackageRef: v1alpha1.PackageRef{Name: "test-package", Version: "1.0.0"},
			Image:      "test-image",
		}

		// introspect runs IntrospectNode, as the pass after a resume does, on a node at the given
		// status whose entry for ref is at the given state (no entry when state is empty).
		introspect := func(status v1alpha1.Status, ref v1alpha1.PackageRef, state v1alpha1.State, jobs packageJobs, withCompartment bool) wrapper.SkyhookNode {
			testSkyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Spec:       v1alpha1.NodeWrightSpec{Packages: map[string]v1alpha1.Package{pkg.Name: pkg}},
				Status:     v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress},
			}
			node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}, testSkyhook)
			Expect(err).NotTo(HaveOccurred())
			if state != "" {
				Expect(node.Upsert(ref, pkg.Image, state, v1alpha1.StageApply, 0, "")).To(Succeed())
			}
			node.SetStatus(status)

			nodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(testSkyhook),
				nodes:        []wrapper.SkyhookNode{node},
				compartments: make(map[string]*wrapper.Compartment),
			}
			if withCompartment {
				compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
					Name:   v1alpha1.DefaultCompartmentName,
					Budget: v1alpha1.DeploymentBudget{Percent: ptr(100)},
				}, nil)
				compartment.AddNode(node)
				nodes.AddCompartment(v1alpha1.DefaultCompartmentName, compartment)
			}

			IntrospectNode(node, nodes, []SkyhookNodes{nodes}, nil, jobs, testLogger)
			return node
		}

		DescribeTable("keeps the node erroring when a package entry on it is erroring",
			func(status v1alpha1.Status) {
				node := introspect(status, pkg.PackageRef, v1alpha1.StateErroring, nil, true)
				Expect(node.Status()).To(Equal(v1alpha1.StatusErroring))
			},
			Entry("paused", v1alpha1.StatusPaused),
			Entry("disabled", v1alpha1.StatusDisabled),
			Entry("blocked", v1alpha1.StatusBlocked),
			Entry("waiting", v1alpha1.StatusWaiting),
		)

		It("keeps the node erroring rather than unknown when there are no compartments", func() {
			node := introspect(v1alpha1.StatusPaused, pkg.PackageRef, v1alpha1.StateErroring, nil, false)
			Expect(node.Status()).To(Equal(v1alpha1.StatusErroring))
		})

		DescribeTable("sets the node waiting when no package entry on it is erroring",
			func(status v1alpha1.Status, state v1alpha1.State) {
				node := introspect(status, pkg.PackageRef, state, nil, true)
				Expect(node.Status()).To(Equal(v1alpha1.StatusWaiting))
			},
			Entry("paused mid-stage", v1alpha1.StatusPaused, v1alpha1.StateInProgress),
			Entry("paused before its first stage", v1alpha1.StatusPaused, v1alpha1.State("")),
			Entry("disabled mid-stage", v1alpha1.StatusDisabled, v1alpha1.StateInProgress),
			Entry("blocked mid-stage", v1alpha1.StatusBlocked, v1alpha1.StateInProgress),
			// The deployment-policy recovery sets a node waiting only once no entry on it is erroring.
			Entry("set waiting by hand", v1alpha1.StatusWaiting, v1alpha1.StateInProgress),
		)

		It("sets the node waiting while the erroring package's Job can still retry", func() {
			// The pod watch records erroring after each failed attempt, before the Job gives up.
			jobs := packageJobs{}
			jobs.add("node-1", "test-package-1.0.0", v1alpha1.StageApply, jobInFlight)
			node := introspect(v1alpha1.StatusPaused, pkg.PackageRef, v1alpha1.StateErroring, jobs, true)
			Expect(node.Status()).To(Equal(v1alpha1.StatusWaiting))
		})

		It("sets the node waiting when the erroring stage's success is recorded but not yet read", func() {
			// The Job controller records a success on the node before it marks the Job, so an
			// erroring entry beside a recorded success is a read of the node from before it.
			jobs := packageJobs{}
			jobs.add("node-1", "test-package-1.0.0", v1alpha1.StageApply, jobSucceeded)
			node := introspect(v1alpha1.StatusPaused, pkg.PackageRef, v1alpha1.StateErroring, jobs, true)
			Expect(node.Status()).To(Equal(v1alpha1.StatusWaiting))
		})

		It("keeps the node erroring when the Job in flight is for another stage", func() {
			jobs := packageJobs{}
			jobs.add("node-1", "test-package-1.0.0", v1alpha1.StageConfig, jobInFlight)
			node := introspect(v1alpha1.StatusPaused, pkg.PackageRef, v1alpha1.StateErroring, jobs, true)
			Expect(node.Status()).To(Equal(v1alpha1.StatusErroring))
		})

		It("keeps the node erroring when only another node's Job for the package is in flight", func() {
			jobs := packageJobs{}
			jobs.add("node-2", "test-package-1.0.0", v1alpha1.StageApply, jobInFlight)
			node := introspect(v1alpha1.StatusPaused, pkg.PackageRef, v1alpha1.StateErroring, jobs, true)
			Expect(node.Status()).To(Equal(v1alpha1.StatusErroring))
		})

		It("ignores an erroring entry for a version the NodeWright no longer runs", func() {
			old := v1alpha1.PackageRef{Name: pkg.Name, Version: "0.9.0"}
			node := introspect(v1alpha1.StatusPaused, old, v1alpha1.StateErroring, nil, true)
			Expect(node.Status()).To(Equal(v1alpha1.StatusWaiting))
		})
	})

	Describe("AssignNodeToCompartment", func() {
		It("should assign node to compartment", func() {
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment",
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label": "test-value"},
				},
			}, nil)

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node",
					Labels: map[string]string{"test-label": "test-value"},
				},
			}

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook",
				},
			}

			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment", compartment)

			compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment"))
		})

		It("should assign node to default compartment", func() {
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment",
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label": "test-value"},
				},
			}, nil)

			defaultCompartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: v1alpha1.DefaultCompartmentName,
			}, nil)

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node",
					Labels: map[string]string{"test-label": "test-value-other"},
				},
			}

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook",
				},
			}

			skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment", compartment)
			skyhookNodes.AddCompartment(v1alpha1.DefaultCompartmentName, defaultCompartment)

			compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal(v1alpha1.DefaultCompartmentName))
		})

		It("should assign node to compartment with safer strategy", func() {
			compartment1 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-1",
				Strategy: &v1alpha1.DeploymentStrategy{
					Fixed: &v1alpha1.FixedStrategy{
						InitialBatch: ptr(1),
					},
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-1": "test-value-1"},
				},
			}, nil)

			compartment2 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-2",
				Strategy: &v1alpha1.DeploymentStrategy{
					Linear: &v1alpha1.LinearStrategy{
						InitialBatch: ptr(1),
					},
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-2": "test-value-2"},
				},
			}, nil)

			compartment3 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-3",
				Strategy: &v1alpha1.DeploymentStrategy{
					Exponential: &v1alpha1.ExponentialStrategy{
						InitialBatch: ptr(1),
					},
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-3": "test-value-3"},
				},
			}, nil)

			fixedNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-fixed",
					Labels: map[string]string{"test-label-1": "test-value-1", "test-label-2": "test-value-2", "test-label-3": "test-value-3"},
				},
			}

			linearNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-linear",
					Labels: map[string]string{"test-label-2": "test-value-2", "test-label-3": "test-value-3"},
				},
			}

			exponentialNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-exponential",
					Labels: map[string]string{"test-label-3": "test-value-3"},
				},
			}

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook",
				},
			}

			skyhookNodeFixed, err := wrapper.NewSkyhookNode(fixedNode, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNodeLinear, err := wrapper.NewSkyhookNode(linearNode, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNodeExponential, err := wrapper.NewSkyhookNode(exponentialNode, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNodeFixed, skyhookNodeLinear, skyhookNodeExponential},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment-1", compartment1)
			skyhookNodes.AddCompartment("test-compartment-2", compartment2)
			skyhookNodes.AddCompartment("test-compartment-3", compartment3)

			compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNodeFixed)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-1"))
			compartmentName, err = skyhookNodes.AssignNodeToCompartment(skyhookNodeLinear)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-2"))
			compartmentName, err = skyhookNodes.AssignNodeToCompartment(skyhookNodeExponential)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-3"))
		})

		It("should assign node to compartment with smaller count budget", func() {
			compartment1 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(1),
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-1": "test-value-1"},
				},
			}, nil)

			compartment2 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-2",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(2),
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-2": "test-value-2"},
				},
			}, nil)

			node1 := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-1",
					Labels: map[string]string{"test-label-1": "test-value-1", "test-label-2": "test-value-2"},
				},
			}

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook-1",
				},
			}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment-1", compartment1)
			skyhookNodes.AddCompartment("test-compartment-2", compartment2)

			compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNode1)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-1"))
		})

		It("should assign node to compartment with smaller percent budget", func() {
			compartment1 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(10),
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-1": "test-value-1"},
				},
			}, nil)

			compartment2 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-2",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(20),
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-2": "test-value-2"},
				},
			}, nil)

			node1 := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-1",
					Labels: map[string]string{"test-label-1": "test-value-1", "test-label-2": "test-value-2"},
				},
			}

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-skyhook-1",
				},
			}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment-1", compartment1)
			skyhookNodes.AddCompartment("test-compartment-2", compartment2)

			compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNode1)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-1"))
		})

		It("should assign to compartment with higher percent but smaller effective capacity due to fewer matching nodes", func() {
			// Test that a compartment with a higher percent but fewer matching nodes
			// can have a smaller effective capacity and win the assignment

			// Compartment A: 50% budget, matches 10 nodes total
			compartmentA := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(50), // 50% of 10 = 5 capacity
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-1": "test-value-1"},
				},
				Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{}},
			}, nil)

			// Compartment B: 80% budget, matches only 2 nodes total
			compartmentB := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment-2",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(80), // 80% of 2 = floor(1.6) = 1 capacity
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{"test-label-2": "test-value-2"},
				},
				Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{}},
			}, nil)

			// Target node matches both compartments
			targetNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-node-1",
					Labels: map[string]string{"test-label-1": "test-value-1", "test-label-2": "test-value-2"},
				},
			}

			// Create all nodes
			allNodesList := []*corev1.Node{
				targetNode,
				// 9 more nodes that match compartment A (test-label-1=test-value-1) but not B
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a1", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a2", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a3", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a4", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a5", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a6", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a7", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a8", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a9", Labels: map[string]string{"test-label-1": "test-value-1"}}},
				// 1 more node that matches compartment B (test-label-2=test-value-2) but not A
				{ObjectMeta: metav1.ObjectMeta{Name: "node-b1", Labels: map[string]string{"test-label-2": "test-value-2"}}},
			}

			skyhook := &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"}}
			var allNodes []wrapper.SkyhookNode
			for _, n := range allNodesList {
				sn, err := wrapper.NewSkyhookNode(n, skyhook)
				Expect(err).NotTo(HaveOccurred())
				allNodes = append(allNodes, sn)
			}

			targetSkyhookNode, err := wrapper.NewSkyhookNode(targetNode, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        allNodes,
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("test-compartment-1", compartmentA)
			skyhookNodes.AddCompartment("test-compartment-2", compartmentB)

			// Should assign to "test-compartment-2" because:
			// - test-compartment-1: 50% × 10 nodes = 5 capacity
			// - test-compartment-2: 80% × 2 nodes = 1 capacity (smaller wins)
			compartmentName, err := skyhookNodes.AssignNodeToCompartment(targetSkyhookNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(compartmentName).To(Equal("test-compartment-2"), "higher percent but fewer matching nodes = smaller capacity")
		})

		It("should use lexicographic order as final tiebreaker when strategy and capacity are identical", func() {
			testCases := []struct {
				name           string
				compartmentA   string
				compartmentB   string
				selectorA      map[string]string
				selectorB      map[string]string
				expectedWinner string
			}{
				{
					name:           "zebra vs apple - apple wins",
					compartmentA:   "zebra-compartment",
					compartmentB:   "apple-compartment",
					selectorA:      map[string]string{"env": "prod"},
					selectorB:      map[string]string{"tier": "frontend"},
					expectedWinner: "apple-compartment",
				},
				{
					name:           "production vs development - development wins",
					compartmentA:   "production",
					compartmentB:   "development",
					selectorA:      map[string]string{"env": "prod"},
					selectorB:      map[string]string{"tier": "frontend"},
					expectedWinner: "development",
				},
				{
					name:           "comp-2 vs comp-1 - comp-1 wins",
					compartmentA:   "comp-2",
					compartmentB:   "comp-1",
					selectorA:      map[string]string{"env": "prod"},
					selectorB:      map[string]string{"tier": "frontend"},
					expectedWinner: "comp-1",
				},
			}

			for _, tc := range testCases {
				By(tc.name)

				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "test-node",
						Labels: map[string]string{"env": "prod", "tier": "frontend", "zone": "us-west"},
					},
				}

				skyhook := &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"}}
				skyhookNode, err := wrapper.NewSkyhookNode(node, skyhook)
				Expect(err).NotTo(HaveOccurred())

				compartmentA := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
					Name: tc.compartmentA,
					Budget: v1alpha1.DeploymentBudget{
						Count: ptr(5),
					},
					Selector: metav1.LabelSelector{
						MatchLabels: tc.selectorA,
					},
					Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{}},
				}, nil)

				compartmentB := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
					Name: tc.compartmentB,
					Budget: v1alpha1.DeploymentBudget{
						Count: ptr(5), // Same capacity
					},
					Selector: metav1.LabelSelector{
						MatchLabels: tc.selectorB,
					},
					Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{}}, // Same strategy
				}, nil)

				skyhookNodes := &skyhookNodes{
					skyhook:      wrapper.NewSkyhookWrapper(skyhook),
					nodes:        []wrapper.SkyhookNode{skyhookNode},
					compartments: make(map[string]*wrapper.Compartment),
				}
				skyhookNodes.AddCompartment(tc.compartmentA, compartmentA)
				skyhookNodes.AddCompartment(tc.compartmentB, compartmentB)

				compartmentName, err := skyhookNodes.AssignNodeToCompartment(skyhookNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(compartmentName).To(Equal(tc.expectedWinner), "lexicographic tie-break")

				// Run multiple times to ensure consistency
				for i := 0; i < 5; i++ {
					result, err := skyhookNodes.AssignNodeToCompartment(skyhookNode)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(compartmentName), "should be deterministic across multiple calls")
				}
			}
		})
	})
})

var _ = Describe("Compartment Status Tests", func() {
	Describe("compartmentStatusEqual", func() {
		It("should return true for equal compartment statuses without batch state", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
				BatchState:      nil,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
				BatchState:      nil,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeTrue())
		})

		It("should return true for equal compartment statuses with batch state", func() {
			batchState := v1alpha1.BatchProcessingState{
				CurrentBatch:        2,
				ConsecutiveFailures: 0,
				CompletedNodes:      5,
				FailedNodes:         1,
				ShouldStop:          false,
				LastBatchSize:       3,
				LastBatchFailed:     false,
			}
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       5,
				ProgressPercent: 50,
				BatchState:      &batchState,
			}
			batchStateCopy := batchState
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       5,
				ProgressPercent: 50,
				BatchState:      &batchStateCopy,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeTrue())
		})

		It("should return false when matched count differs", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         15,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})

		It("should return false when ceiling differs", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         10,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})

		It("should return false when in progress count differs", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      3,
				Completed:       3,
				ProgressPercent: 30,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})

		It("should return false when completed count differs", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       5,
				ProgressPercent: 30,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})

		It("should return false when progress percent differs", func() {
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 30,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 50,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})

		It("should return false when batch states differ", func() {
			batchState1 := v1alpha1.BatchProcessingState{
				CurrentBatch:        2,
				ConsecutiveFailures: 0,
				CompletedNodes:      5,
				FailedNodes:         1,
				ShouldStop:          false,
				LastBatchSize:       3,
				LastBatchFailed:     false,
			}
			batchState2 := v1alpha1.BatchProcessingState{
				CurrentBatch:        2,
				ConsecutiveFailures: 1, // Different
				CompletedNodes:      5,
				FailedNodes:         1,
				ShouldStop:          false,
				LastBatchSize:       3,
				LastBatchFailed:     false,
			}
			a := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       5,
				ProgressPercent: 50,
				BatchState:      &batchState1,
			}
			b := v1alpha1.CompartmentStatus{
				Matched:         10,
				Ceiling:         5,
				InProgress:      2,
				Completed:       5,
				ProgressPercent: 50,
				BatchState:      &batchState2,
			}
			Expect(compartmentStatusEqual(a, b)).To(BeFalse())
		})
	})

	Describe("buildCompartmentStatus", func() {
		It("should build status for compartment with no nodes", func() {
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(5),
				},
			}, nil)

			status := buildCompartmentStatus(compartment)

			Expect(status.Matched).To(Equal(0))
			Expect(status.Ceiling).To(Equal(5)) // Count budget returns the count value even with 0 nodes
			Expect(status.InProgress).To(Equal(0))
			Expect(status.Completed).To(Equal(0))
			Expect(status.ProgressPercent).To(Equal(0))
			Expect(status.BatchState).NotTo(BeNil())
			Expect(status.BatchState.CurrentBatch).To(Equal(1))
		})

		It("should build status for compartment with strategy and batch state", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Spec: v1alpha1.NodeWrightSpec{
					Packages: map[string]v1alpha1.Package{
						"test-package": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package", Version: "1.0.0"},
							Image:      "test-image",
						},
					},
				},
			}

			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode2, err := wrapper.NewSkyhookNode(node2, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode1.SetStatus(v1alpha1.StatusComplete)
			skyhookNode2.SetStatus(v1alpha1.StatusInProgress)

			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(50),
				},
				Strategy: &v1alpha1.DeploymentStrategy{
					Fixed: &v1alpha1.FixedStrategy{
						InitialBatch: ptr(1),
					},
				},
			}, nil)

			compartment.AddNode(skyhookNode1)
			compartment.AddNode(skyhookNode2)

			status := buildCompartmentStatus(compartment)

			Expect(status.Matched).To(Equal(2))
			Expect(status.Ceiling).To(Equal(1)) // 50% of 2 = 1
			Expect(status.InProgress).To(Equal(1))
			Expect(status.Completed).To(Equal(0)) // No nodes actually complete (packages not done)
			Expect(status.ProgressPercent).To(Equal(0))
			Expect(status.BatchState).NotTo(BeNil())
			Expect(status.BatchState.CurrentBatch).To(Equal(1))
			Expect(status.BatchState.ConsecutiveFailures).To(Equal(0))
		})

		It("should calculate 100% progress when all nodes are complete", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
			}

			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode2, err := wrapper.NewSkyhookNode(node2, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode1.SetStatus(v1alpha1.StatusComplete)
			skyhookNode2.SetStatus(v1alpha1.StatusComplete)

			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "test-compartment",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(2),
				},
			}, nil)

			compartment.AddNode(skyhookNode1)
			compartment.AddNode(skyhookNode2)

			status := buildCompartmentStatus(compartment)

			Expect(status.ProgressPercent).To(Equal(100))
			Expect(status.Completed).To(Equal(2))
			Expect(status.InProgress).To(Equal(0))
		})
	})

	Describe("evaluateCompletedBatches checkpoint persistence", func() {
		var record *v1alpha1.NodeWright
		var rebuild func() SkyhookNodes

		BeforeEach(func() {
			record = &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-rollout"},
				Spec: v1alpha1.NodeWrightSpec{
					DeploymentPolicy: "checkpoint-policy",
					Packages: map[string]v1alpha1.Package{
						"demo": {
							PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"},
							Image:      "example/demo:1.0.0",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusWaiting,
					CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
						v1alpha1.DefaultCompartmentName: {
							Matched: 3,
							BatchState: &v1alpha1.BatchProcessingState{
								CurrentBatch: 4, ConsecutiveFailures: 1,
								LastBatchSize: 2, LastBatchFailed: true,
							},
						},
					},
				},
			}
			policies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{{
				ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-policy"},
				Spec: v1alpha1.DeploymentPolicySpec{Default: v1alpha1.PolicyDefault{
					Budget: v1alpha1.DeploymentBudget{Count: kptr.To(3)},
					Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
						InitialBatch: kptr.To(2), BatchThreshold: kptr.To(100),
						FailureThreshold: kptr.To(2), SafetyLimit: kptr.To(100),
					}},
				}},
			}}}
			nodes := &corev1.NodeList{Items: []corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-c"}},
			}}
			rebuild = func() SkyhookNodes {
				state, err := BuildState(&v1alpha1.NodeWrightList{
					Items: []v1alpha1.NodeWright{*record.DeepCopy()},
				}, nodes.DeepCopy(), policies)
				Expect(err).NotTo(HaveOccurred())
				return state.skyhooks[0]
			}
		})

		DescribeTable("persists a corrected checkpoint without evaluating a batch",
			func(completed, failed int, stopped bool) {
				initial := record.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState
				initial.CompletedNodes, initial.FailedNodes, initial.ShouldStop = completed, failed, stopped
				expected := *initial
				expected.CompletedNodes, expected.FailedNodes = 0, 0
				rollout := rebuild()

				Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
				Expect(rollout.GetSkyhook().Updated).To(BeTrue())
				record = rollout.GetSkyhook().NodeWright.DeepCopy()
				Expect(record.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState).To(Equal(&expected))

				reloaded := rebuild()
				Expect(reloaded.GetCompartments()[v1alpha1.DefaultCompartmentName].GetBatchState()).To(Equal(expected))
				Expect(evaluateCompletedBatches(reloaded, nil, nil, nil)).To(BeFalse())
				Expect(reloaded.GetSkyhook().Updated).To(BeFalse())
			},
			Entry("completed nodes left", 2, 0, false),
			Entry("failed nodes left", 0, 2, false),
			Entry("both counts shrank", 2, 2, false),
			Entry("a stopped compartment retains its stop decision", 2, 2, true),
		)

		It("evaluates later failures after reloading a corrected checkpoint", func() {
			record.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState.FailedNodes = 88
			rollout := rebuild()
			Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
			record = rollout.GetSkyhook().NodeWright.DeepCopy()

			reloaded := rebuild()
			reloaded.GetNodes()[0].SetStatus(v1alpha1.StatusErroring)
			Expect(evaluateCompletedBatches(reloaded, nil, nil, nil)).To(BeTrue())
			batch := reloaded.GetSkyhook().Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState
			Expect(batch.CurrentBatch).To(Equal(5))
			Expect(batch.FailedNodes).To(Equal(1))
			Expect(batch.ConsecutiveFailures).To(Equal(2))
			Expect(batch.ShouldStop).To(BeTrue())
			Expect(batch.LastBatchSize).To(Equal(1))
		})

		It("persists first-batch initialization without advancing the strategy", func() {
			record.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState.CurrentBatch = 0
			rollout := rebuild()
			Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
			batch := rollout.GetSkyhook().Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState
			Expect(batch.CurrentBatch).To(Equal(1))
			Expect(batch.ConsecutiveFailures).To(Equal(1))
			Expect(batch.LastBatchSize).To(Equal(2))
		})

		It("publishes batch state for a compartment without a strategy", func() {
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name:   "no-strategy",
				Budget: v1alpha1.DeploymentBudget{Count: kptr.To(2)},
			}, &v1alpha1.BatchProcessingState{CurrentBatch: 3, CompletedNodes: 1})

			status := buildCompartmentStatus(compartment)
			Expect(status.BatchState).NotTo(BeNil())
			Expect(*status.BatchState).To(Equal(compartment.GetBatchState()))
		})

		It("rebaselines returning members without creating a phantom batch", func() {
			strategy := &v1alpha1.DeploymentStrategy{Exponential: &v1alpha1.ExponentialStrategy{
				InitialBatch: kptr.To(2), GrowthFactor: kptr.To(2), BatchThreshold: kptr.To(100), SafetyLimit: kptr.To(100),
			}}
			state := v1alpha1.BatchProcessingState{CurrentBatch: 4, CompletedNodes: 4, LastBatchSize: 2}
			nodewright := &v1alpha1.NodeWright{Status: v1alpha1.NodeWrightStatus{
				Status: v1alpha1.StatusWaiting,
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"moving": {Matched: 10, BatchState: &state},
				},
			}}
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "moving", Budget: v1alpha1.DeploymentBudget{Count: kptr.To(10)}, Strategy: strategy,
			}, &state)
			rollout := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(nodewright),
				compartments: map[string]*wrapper.Compartment{"moving": compartment},
			}

			// All members leave. Persist a new zero baseline without advancing the strategy.
			Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
			saved := rollout.GetSkyhook().Status.CompartmentStatuses["moving"]
			Expect(saved.Matched).To(Equal(0))
			Expect(saved.BatchState.CompletedNodes).To(Equal(0))
			Expect(saved.BatchState.CurrentBatch).To(Equal(4))
			Expect(saved.BatchState.LastBatchSize).To(Equal(2))

			// Four already-complete nodes return with six pending nodes. Their return is
			// another membership rebaseline, not a new four-node successful batch.
			returned := wrapper.NewCompartmentWrapper(&compartment.Compartment, saved.BatchState)
			previousNodeStatus := make(map[string]v1alpha1.Status, 10)
			for index := 0; index < 10; index++ {
				name := fmt.Sprintf("node-%d", index)
				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}).Maybe()
				node.EXPECT().IsComplete().Return(index < 4).Maybe()
				node.EXPECT().Status().Return(v1alpha1.StatusWaiting).Maybe()
				// Departed nodes are pruned from production NodeStatus. Only nodes that
				// remained observable have a trustworthy prior status here.
				if index >= 4 {
					previousNodeStatus[name] = v1alpha1.StatusWaiting
				}
				returned.AddNode(node)
			}
			rollout.compartments["moving"] = returned
			Expect(evaluateCompletedBatches(rollout, previousNodeStatus, nil, nil)).To(BeFalse())
			rebased := rollout.GetSkyhook().Status.CompartmentStatuses["moving"].BatchState
			Expect(rebased.CompletedNodes).To(Equal(4))
			Expect(rebased.CurrentBatch).To(Equal(4))
			Expect(rebased.LastBatchSize).To(Equal(2))
			Expect(strategy.CalculateBatchSize(10, rebased)).To(Equal(4))
		})

		DescribeTable("absorbs returning completions without a trustworthy prior observation",
			func(previousNodeStatus map[string]v1alpha1.Status) {
				strategy := &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
					InitialBatch: kptr.To(1), BatchThreshold: kptr.To(100), SafetyLimit: kptr.To(100),
				}}
				state := v1alpha1.BatchProcessingState{CurrentBatch: 4, LastBatchSize: 1}
				nodewright := &v1alpha1.NodeWright{Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusWaiting,
					CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
						"moving": {Matched: 0, BatchState: &state},
					},
				}}
				compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
					Name: "moving", Budget: v1alpha1.DeploymentBudget{Count: kptr.To(1)}, Strategy: strategy,
				}, &state)
				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}}).Maybe()
				node.EXPECT().IsComplete().Return(true).Maybe()
				node.EXPECT().Status().Return(v1alpha1.StatusComplete).Maybe()
				compartment.AddNode(node)
				rollout := &skyhookNodes{
					skyhook:      wrapper.NewSkyhookWrapper(nodewright),
					compartments: map[string]*wrapper.Compartment{"moving": compartment},
				}

				Expect(evaluateCompletedBatches(rollout, previousNodeStatus, nil, nil)).To(BeFalse())
				batch := rollout.GetSkyhook().Status.CompartmentStatuses["moving"].BatchState
				Expect(batch.CompletedNodes).To(Equal(1))
				Expect(batch.CurrentBatch).To(Equal(4))
			},
			Entry("when the node is absent", map[string]v1alpha1.Status{}),
			Entry("when pause overwrote the node status", map[string]v1alpha1.Status{"node-0": v1alpha1.StatusPaused}),
		)

		It("evaluates residual failures when membership changes in the same reconcile", func() {
			strategy := &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
				InitialBatch: kptr.To(2), BatchThreshold: kptr.To(100),
				FailureThreshold: kptr.To(2), SafetyLimit: kptr.To(100),
			}}
			state := v1alpha1.BatchProcessingState{
				CurrentBatch: 4, ConsecutiveFailures: 1, LastBatchSize: 2,
			}
			nodewright := &v1alpha1.NodeWright{Status: v1alpha1.NodeWrightStatus{
				Status: v1alpha1.StatusWaiting,
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"moving": {Matched: 3, BatchState: &state},
				},
			}}
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "moving", Budget: v1alpha1.DeploymentBudget{Count: kptr.To(4)}, Strategy: strategy,
			}, &state)
			previousNodeStatus := make(map[string]v1alpha1.Status, 4)
			for index := 0; index < 4; index++ {
				name := fmt.Sprintf("node-%d", index)
				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}).Maybe()
				node.EXPECT().IsComplete().Return(false).Maybe()
				status := v1alpha1.StatusWaiting
				if index < 2 {
					status = v1alpha1.StatusErroring
				}
				previousNodeStatus[name] = v1alpha1.StatusWaiting
				node.EXPECT().Status().Return(status).Maybe()
				compartment.AddNode(node)
			}
			rollout := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(nodewright),
				compartments: map[string]*wrapper.Compartment{"moving": compartment},
			}

			Expect(evaluateCompletedBatches(rollout, previousNodeStatus, nil, nil)).To(BeTrue())
			batch := rollout.GetSkyhook().Status.CompartmentStatuses["moving"].BatchState
			Expect(batch.CurrentBatch).To(Equal(5))
			Expect(batch.FailedNodes).To(Equal(2))
			Expect(batch.ConsecutiveFailures).To(Equal(2))
			Expect(batch.ShouldStop).To(BeTrue())
			Expect(batch.LastBatchSize).To(Equal(2))
		})

		// churned builds a fixed-strategy rollout whose last batch had one failure, now held by
		// node-0, under membership that matched before this reconcile. failed stands in for
		// batchFailure: node-0's failure stays counted whatever status hides it.
		churned := func(matched int, statuses map[string]v1alpha1.Status) (*skyhookNodes, wrapper.NodeFailed) {
			GinkgoHelper()
			state := v1alpha1.BatchProcessingState{
				CurrentBatch: 2, FailedNodes: 1, ConsecutiveFailures: 1, LastBatchSize: 1, LastBatchFailed: true,
			}
			nodewright := &v1alpha1.NodeWright{Status: v1alpha1.NodeWrightStatus{
				Status: v1alpha1.StatusInProgress,
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					"churn": {Matched: matched, BatchState: &state},
				},
			}}
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "churn", Budget: v1alpha1.DeploymentBudget{Count: kptr.To(4)},
				Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
					InitialBatch: kptr.To(1), BatchThreshold: kptr.To(100),
					FailureThreshold: kptr.To(2), SafetyLimit: kptr.To(100),
				}},
			}, &state)
			for _, name := range []string{"node-0", "node-1", "node-2"} {
				status, ok := statuses[name]
				if !ok {
					continue
				}
				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}).Maybe()
				node.EXPECT().IsComplete().Return(false).Maybe()
				node.EXPECT().Status().Return(status).Maybe()
				compartment.AddNode(node)
			}
			rollout := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(nodewright),
				compartments: map[string]*wrapper.Compartment{"churn": compartment},
			}
			failed := func(node wrapper.SkyhookNode) bool {
				return node.Status() == v1alpha1.StatusErroring || node.GetNode().Name == "node-0"
			}
			return rollout, failed
		}

		DescribeTable("absorbs a joining node's failure while a counted failure is hidden",
			func(hidden v1alpha1.Status) {
				rollout, failed := churned(2, map[string]v1alpha1.Status{
					"node-0": hidden, "node-1": v1alpha1.StatusWaiting, "node-2": v1alpha1.StatusErroring,
				})
				previousNodeStatus := map[string]v1alpha1.Status{"node-0": hidden, "node-1": v1alpha1.StatusWaiting}

				Expect(evaluateCompletedBatches(rollout, previousNodeStatus, failed, nil)).To(BeFalse())
				batch := rollout.GetSkyhook().Status.CompartmentStatuses["churn"].BatchState
				Expect(batch.FailedNodes).To(Equal(2), "node-2 arrived failed and is absorbed as churn")
				Expect(batch.ConsecutiveFailures).To(Equal(1))
				Expect(batch.ShouldStop).To(BeFalse())
				Expect(batch.CurrentBatch).To(Equal(2))
			},
			Entry("held at blocked", v1alpha1.StatusBlocked),
			Entry("held at waiting", v1alpha1.StatusWaiting),
		)

		It("keeps a hidden failure counted when another node leaves the compartment", func() {
			rollout, failed := churned(3, map[string]v1alpha1.Status{
				"node-0": v1alpha1.StatusDisabled, "node-1": v1alpha1.StatusWaiting,
			})
			previousNodeStatus := map[string]v1alpha1.Status{"node-0": v1alpha1.StatusDisabled, "node-1": v1alpha1.StatusWaiting}

			Expect(evaluateCompletedBatches(rollout, previousNodeStatus, failed, nil)).To(BeFalse())
			batch := rollout.GetSkyhook().Status.CompartmentStatuses["churn"].BatchState
			Expect(batch.FailedNodes).To(Equal(1))
			Expect(batch.ConsecutiveFailures).To(Equal(1))
			Expect(batch.ShouldStop).To(BeFalse())
		})

		It("leaves completed-rollout batch state unchanged", func() {
			record.Status.Status = v1alpha1.StatusComplete
			record.Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState.CompletedNodes = 10
			rollout := rebuild()
			before := rollout.GetSkyhook().Status.DeepCopy()
			Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
			Expect(rollout.GetSkyhook().Status).To(Equal(*before))
			Expect(rollout.GetSkyhook().Updated).To(BeFalse())
		})

		DescribeTable("does not persist an unevaluated or unchanged batch",
			func(status v1alpha1.Status) {
				rollout := rebuild()
				rollout.GetNodes()[0].SetStatus(status)
				// This table isolates batch persistence; SetStatus itself marks the Skyhook dirty.
				rollout.GetSkyhook().Updated = false
				beforeBatch := rollout.GetCompartments()[v1alpha1.DefaultCompartmentName].GetBatchState()
				Expect(evaluateCompletedBatches(rollout, nil, nil, nil)).To(BeFalse())
				Expect(rollout.GetCompartments()[v1alpha1.DefaultCompartmentName].GetBatchState()).To(Equal(beforeBatch))
			},
			Entry("no progress", v1alpha1.StatusWaiting),
			Entry("work in progress", v1alpha1.StatusInProgress),
			Entry("blocked work", v1alpha1.StatusBlocked),
		)
	})

	Describe("should persist compartment status to skyhook status", func() {
		It("should persist compartment status to skyhook status in ReportState", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Spec: v1alpha1.NodeWrightSpec{
					Packages: map[string]v1alpha1.Package{
						"test-package": {
							PackageRef: v1alpha1.PackageRef{Name: "test-package", Version: "1.0.0"},
							Image:      "test-image",
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					CompartmentStatuses: nil,
				},
			}

			// Create nodes
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}
			node3 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node3"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode2, err := wrapper.NewSkyhookNode(node2, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode3, err := wrapper.NewSkyhookNode(node3, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode1.SetStatus(v1alpha1.StatusComplete)
			skyhookNode2.SetStatus(v1alpha1.StatusInProgress)
			skyhookNode3.SetStatus(v1alpha1.StatusUnknown)

			// Create compartments
			compartment1 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(50),
				},
			}, nil)
			compartment1.AddNode(skyhookNode1)
			compartment1.AddNode(skyhookNode2)

			compartment2 := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "compartment-2",
				Budget: v1alpha1.DeploymentBudget{
					Percent: ptr(100),
				},
			}, nil)
			compartment2.AddNode(skyhookNode3)

			// Create skyhookNodes
			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1, skyhookNode2, skyhookNode3},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("compartment-1", compartment1)
			skyhookNodes.AddCompartment("compartment-2", compartment2)

			// Call ReportState
			skyhookNodes.ReportState()

			// Verify compartment statuses were persisted
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).NotTo(BeNil())
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).To(HaveLen(2))

			// Verify compartment-1 status
			comp1Status, ok := skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"]
			Expect(ok).To(BeTrue())
			Expect(comp1Status.Matched).To(Equal(2))
			Expect(comp1Status.Ceiling).To(Equal(1)) // 50% of 2 = 1
			Expect(comp1Status.InProgress).To(Equal(1))
			Expect(comp1Status.Completed).To(Equal(0)) // No packages completed
			Expect(comp1Status.ProgressPercent).To(Equal(0))

			// Verify compartment-2 status
			comp2Status, ok := skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-2"]
			Expect(ok).To(BeTrue())
			Expect(comp2Status.Matched).To(Equal(1))
			Expect(comp2Status.Ceiling).To(Equal(1))
			Expect(comp2Status.InProgress).To(Equal(0))
			Expect(comp2Status.Completed).To(Equal(0))
			Expect(comp2Status.ProgressPercent).To(Equal(0))

			// Verify Updated flag was set
			Expect(skyhookNodes.skyhook.Updated).To(BeTrue())
		})

		It("should not update status when compartment status hasn't changed", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Status: v1alpha1.NodeWrightStatus{
					CompartmentStatuses: make(map[string]v1alpha1.CompartmentStatus),
				},
			}

			// Create a node
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode1.SetStatus(v1alpha1.StatusComplete)

			// Create compartment
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(2),
				},
			}, nil)
			compartment.AddNode(skyhookNode1)

			// Pre-populate status with correct values
			skyhook.Status.CompartmentStatuses["compartment-1"] = v1alpha1.CompartmentStatus{
				Matched:         1,
				Ceiling:         2,
				InProgress:      0,
				Completed:       1,
				ProgressPercent: 100,
				BatchState:      nil,
			}

			// Create skyhookNodes
			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("compartment-1", compartment)

			// Reset Updated flag
			skyhookNodes.skyhook.Updated = false

			// Call ReportState
			skyhookNodes.ReportState()

			// Verify Updated flag was NOT set since status didn't change
			// Note: ReportState might set Updated for other fields, but we're checking
			// that compartment status equality check is working
			comp1Status := skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"]
			Expect(comp1Status.Matched).To(Equal(1))
			Expect(comp1Status.Completed).To(Equal(1))
		})

		It("should persist batch state in compartment status", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Status: v1alpha1.NodeWrightStatus{
					CompartmentStatuses: nil,
				},
			}

			// Create nodes
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}

			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode2, err := wrapper.NewSkyhookNode(node2, skyhook)
			Expect(err).NotTo(HaveOccurred())

			skyhookNode1.SetStatus(v1alpha1.StatusComplete)
			skyhookNode2.SetStatus(v1alpha1.StatusInProgress)

			// Create compartment with strategy (to have batch state)
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "compartment-with-strategy",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(2),
				},
				Strategy: &v1alpha1.DeploymentStrategy{
					Fixed: &v1alpha1.FixedStrategy{
						InitialBatch: ptr(1),
					},
				},
			}, nil)
			compartment.AddNode(skyhookNode1)
			compartment.AddNode(skyhookNode2)

			// Create skyhookNodes
			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1, skyhookNode2},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("compartment-with-strategy", compartment)

			// Call ReportState
			skyhookNodes.ReportState()

			// Verify batch state was persisted
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).NotTo(BeNil())
			compStatus := skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-with-strategy"]
			Expect(compStatus.BatchState).NotTo(BeNil())
			Expect(compStatus.BatchState.CurrentBatch).To(Equal(1))
		})

		It("should remove stale compartment statuses when compartments are deleted from policy", func() {
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook"},
				Status: v1alpha1.NodeWrightStatus{
					CompartmentStatuses: make(map[string]v1alpha1.CompartmentStatus),
				},
			}

			// Create a node
			node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			skyhookNode1, err := wrapper.NewSkyhookNode(node1, skyhook)
			Expect(err).NotTo(HaveOccurred())
			skyhookNode1.SetStatus(v1alpha1.StatusComplete)

			// Create compartment
			compartment := wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
				Name: "compartment-1",
				Budget: v1alpha1.DeploymentBudget{
					Count: ptr(2),
				},
			}, nil)
			compartment.AddNode(skyhookNode1)

			// Pre-populate status with a stale compartment that no longer exists in the policy
			skyhook.Status.CompartmentStatuses["compartment-1"] = v1alpha1.CompartmentStatus{
				Matched:         1,
				Ceiling:         2,
				InProgress:      0,
				Completed:       1,
				ProgressPercent: 100,
			}
			skyhook.Status.CompartmentStatuses["stale-compartment"] = v1alpha1.CompartmentStatus{
				Matched:         5,
				Ceiling:         3,
				InProgress:      2,
				Completed:       3,
				ProgressPercent: 60,
			}

			// Create skyhookNodes with only compartment-1 (stale-compartment was removed from policy)
			skyhookNodes := &skyhookNodes{
				skyhook:      wrapper.NewSkyhookWrapper(skyhook),
				nodes:        []wrapper.SkyhookNode{skyhookNode1},
				compartments: make(map[string]*wrapper.Compartment),
			}
			skyhookNodes.AddCompartment("compartment-1", compartment)
			// Note: stale-compartment is NOT added to skyhookNodes.compartments

			// Reset Updated flag
			skyhookNodes.skyhook.Updated = false

			// Call ReportState
			skyhookNodes.ReportState()

			// Verify stale compartment status was removed
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).NotTo(BeNil())
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).To(HaveKey("compartment-1"))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses).NotTo(HaveKey("stale-compartment"))

			// Verify Updated flag was set since cleanup occurred
			Expect(skyhookNodes.skyhook.Updated).To(BeTrue())
		})
	})

	Describe("CollectNodeStatus for per-node ordering", func() {
		It("should return complete when all nodes are complete", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(true)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(true)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusComplete))
		})

		It("should return in_progress when any node is in_progress (per-node ordering)", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(false)
			node1.EXPECT().Status().Return(v1alpha1.StatusInProgress)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusBlocked)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusInProgress))
		})

		It("should return blocked when all remaining nodes are blocked", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(true)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusBlocked)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusBlocked))
		})

		It("should return waiting when all remaining nodes are waiting", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(true)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusWaiting)
			node3 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node3.EXPECT().IsComplete().Return(false)
			node3.EXPECT().Status().Return(v1alpha1.StatusWaiting)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2, node3},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusWaiting))
		})

		It("should return erroring when all remaining nodes are erroring", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(false)
			node1.EXPECT().Status().Return(v1alpha1.StatusErroring)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusErroring)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusErroring))
		})

		It("should prioritize in_progress over waiting (per-node ordering)", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(false)
			node1.EXPECT().Status().Return(v1alpha1.StatusInProgress)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusWaiting)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusInProgress))
		})

		It("should return unknown when nodes are in mixed non-critical states", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(false)
			node1.EXPECT().Status().Return(v1alpha1.StatusWaiting)
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(false)
			node2.EXPECT().Status().Return(v1alpha1.StatusBlocked)

			skyhookNodes := &skyhookNodes{
				nodes: []wrapper.SkyhookNode{node1, node2},
			}

			status := skyhookNodes.CollectNodeStatus()
			Expect(status).To(Equal(v1alpha1.StatusUnknown))
		})
	})

	Describe("UpdateCondition", func() {
		It("sets the standard Ready condition reason for each Skyhook status", func() {
			tests := []struct {
				status          v1alpha1.Status
				nodeComplete    bool
				conditionStatus metav1.ConditionStatus
				reason          string
				message         string
			}{
				{v1alpha1.StatusComplete, true, metav1.ConditionTrue, "NodesConverged", "1/1 nodes complete (node-a)"},
				{v1alpha1.StatusInProgress, false, metav1.ConditionFalse, "Progressing", "0/1 nodes complete, 1 in progress (node-a)"},
				{v1alpha1.StatusBlocked, false, metav1.ConditionFalse, "Blocked", "0/1 nodes complete, 1 blocked (node-a)"},
				{v1alpha1.StatusErroring, false, metav1.ConditionFalse, "Erroring", "0/1 nodes complete, 1 erroring (node-a)"},
				{v1alpha1.StatusPaused, false, metav1.ConditionFalse, "Paused", "0/1 nodes complete, 1 paused (node-a)"},
				{v1alpha1.StatusWaiting, false, metav1.ConditionFalse, "Waiting", "0/1 nodes complete, 1 waiting (node-a)"},
				{v1alpha1.StatusDisabled, false, metav1.ConditionFalse, "Disabled", "0/1 nodes complete, 1 disabled (node-a)"},
				{v1alpha1.StatusUnknown, false, metav1.ConditionFalse, "Unknown", "0/1 nodes complete, 1 unknown (node-a)"},
			}

			for _, tt := range tests {
				By(fmt.Sprintf("checking status %s", tt.status))

				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().IsComplete().Return(tt.nodeComplete).Maybe()
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}).Maybe()

				skyhook := &v1alpha1.NodeWright{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-skyhook",
						Generation: 7,
					},
					Status: v1alpha1.NodeWrightStatus{
						Status: tt.status,
						NodeStatus: map[string]v1alpha1.Status{
							"node-a": tt.status,
						},
					},
				}
				skyhookNodes := &skyhookNodes{
					skyhook:     wrapper.NewSkyhookWrapper(skyhook),
					nodes:       []wrapper.SkyhookNode{node},
					priorStatus: v1alpha1.StatusUnknown,
				}

				Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

				ready := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(tt.conditionStatus))
				Expect(ready.Reason).To(Equal(tt.reason))
				Expect(ready.Message).To(Equal(tt.message))
				Expect(ready.ObservedGeneration).To(Equal(int64(7)))

				legacyReady := findSkyhookStatusCondition(
					skyhook.Status.Conditions,
					wrapper.LegacySkyhookConditionType(wrapper.SkyhookConditionReady),
				)
				Expect(legacyReady).NotTo(BeNil(), "legacy Ready condition should be retained")
				Expect(legacyReady.Status).To(Equal(ready.Status))
				Expect(legacyReady.Reason).To(Equal(ready.Reason))
				Expect(legacyReady.Message).To(Equal(ready.Message))
				Expect(legacyReady.ObservedGeneration).To(Equal(ready.ObservedGeneration))

				legacy := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.LegacySkyhookConditionTransition)
				Expect(legacy).NotTo(BeNil(), "legacy Transition condition should be retained")
				Expect(legacy.Status).To(Equal(tt.conditionStatus))
				Expect(legacy.Reason).To(Equal(string(tt.status)))
			}
		})

		It("reports paused complete nodes as not ready and ready again after resume", func() {
			node := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node.EXPECT().IsComplete().Return(true).Maybe()
			node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}).Maybe()

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-skyhook",
					Generation: 7,
					Annotations: map[string]string{
						v1alpha1.METADATA_PREFIX + "/pause": annotationTrueValue,
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusPaused,
					NodeStatus: map[string]v1alpha1.Status{
						"node-a": v1alpha1.StatusComplete,
					},
				},
			}
			skyhookNodes := &skyhookNodes{
				skyhook:     wrapper.NewSkyhookWrapper(skyhook),
				nodes:       []wrapper.SkyhookNode{node},
				priorStatus: v1alpha1.StatusComplete,
			}

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

			ready := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("Paused"))

			delete(skyhook.Annotations, v1alpha1.METADATA_PREFIX+"/pause")
			skyhook.Status.Status = v1alpha1.StatusComplete

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

			ready = findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal("NodesConverged"))
		})

		It("summarizes per-node progress in the Ready condition message", func() {
			node1 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node1.EXPECT().IsComplete().Return(true).Maybe()
			node1.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-01"}}).Maybe()
			node2 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node2.EXPECT().IsComplete().Return(true).Maybe()
			node2.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-02"}}).Maybe()
			node3 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node3.EXPECT().IsComplete().Return(true).Maybe()
			node3.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-03"}}).Maybe()
			node4 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node4.EXPECT().IsComplete().Return(false).Maybe()
			node4.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-04"}}).Maybe()
			node5 := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node5.EXPECT().IsComplete().Return(false).Maybe()
			node5.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-05"}}).Maybe()

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-skyhook",
					Generation: 7,
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
					NodeStatus: map[string]v1alpha1.Status{
						"node-01": v1alpha1.StatusComplete,
						"node-02": v1alpha1.StatusComplete,
						"node-03": v1alpha1.StatusComplete,
						"node-04": v1alpha1.StatusInProgress,
						"node-05": v1alpha1.StatusInProgress,
					},
				},
			}
			skyhookNodes := &skyhookNodes{
				skyhook:     wrapper.NewSkyhookWrapper(skyhook),
				nodes:       []wrapper.SkyhookNode{node1, node2, node3, node4, node5},
				priorStatus: v1alpha1.StatusUnknown,
			}

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

			ready := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("Progressing"))
			Expect(ready.Message).To(Equal("3/5 nodes complete (node-01, node-02, node-03), 2 in progress (node-04, node-05)"))
		})

		It("summarizes current node membership only in the Ready condition message", func() {
			node := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node.EXPECT().IsComplete().Return(false).Maybe()
			node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-current"}}).Maybe()

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-skyhook",
					Generation: 7,
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusUnknown,
					NodeStatus: map[string]v1alpha1.Status{
						"node-stale": v1alpha1.StatusErroring,
					},
				},
			}
			skyhookNodes := &skyhookNodes{
				skyhook:     wrapper.NewSkyhookWrapper(skyhook),
				nodes:       []wrapper.SkyhookNode{node},
				priorStatus: v1alpha1.StatusUnknown,
			}

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

			ready := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Message).To(Equal("0/1 nodes complete, 1 unknown (node-current)"))
		})

		It("does not refresh unchanged Ready conditions", func() {
			transitionTime := metav1.Now()
			message := "0/1 nodes complete, 1 in progress (node-a)"

			node := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node.EXPECT().IsComplete().Return(false).Maybe()
			node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}).Maybe()

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-skyhook",
					Generation: 7,
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
					NodeStatus: map[string]v1alpha1.Status{
						"node-a": v1alpha1.StatusInProgress,
					},
					Conditions: []metav1.Condition{
						{
							Type:               wrapper.SkyhookConditionReady,
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 7,
							LastTransitionTime: transitionTime,
							Reason:             "Progressing",
							Message:            message,
						},
						{
							Type:               wrapper.LegacySkyhookConditionType(wrapper.SkyhookConditionReady),
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 7,
							LastTransitionTime: transitionTime,
							Reason:             "Progressing",
							Message:            message,
						},
						{
							Type:               wrapper.LegacySkyhookConditionTransition,
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 7,
							LastTransitionTime: transitionTime,
							Reason:             string(v1alpha1.StatusInProgress),
							Message:            message,
						},
					},
				},
			}
			skyhookNodes := &skyhookNodes{
				skyhook: wrapper.NewSkyhookWrapper(skyhook),
				nodes:   []wrapper.SkyhookNode{node},
			}

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeFalse())
			Expect(skyhookNodes.skyhook.Updated).To(BeFalse())

			ready := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.SkyhookConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.LastTransitionTime).To(Equal(transitionTime))
		})

		It("refreshes the legacy Transition condition when reason changes but condition status does not", func() {
			transitionTime := metav1.NewTime(time.Unix(123, 0))

			node := wrapperMock.NewMockSkyhookNode(GinkgoT())
			node.EXPECT().IsComplete().Return(false).Maybe()
			node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}).Maybe()

			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-skyhook",
					Generation: 7,
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusBlocked,
					NodeStatus: map[string]v1alpha1.Status{
						"node-a": v1alpha1.StatusBlocked,
					},
					Conditions: []metav1.Condition{
						{
							Type:               wrapper.LegacySkyhookConditionTransition,
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 7,
							LastTransitionTime: transitionTime,
							Reason:             string(v1alpha1.StatusWaiting),
							Message:            "Transitioned [unknown] -> [waiting]",
						},
					},
				},
			}
			skyhookNodes := &skyhookNodes{
				skyhook:     wrapper.NewSkyhookWrapper(skyhook),
				nodes:       []wrapper.SkyhookNode{node},
				priorStatus: v1alpha1.StatusUnknown,
			}

			Expect(skyhookNodes.UpdateCondition(testLogger)).To(BeTrue())

			legacy := findSkyhookStatusCondition(skyhook.Status.Conditions, wrapper.LegacySkyhookConditionTransition)
			Expect(legacy).NotTo(BeNil())
			Expect(legacy.Status).To(Equal(metav1.ConditionFalse))
			Expect(legacy.Reason).To(Equal(string(v1alpha1.StatusBlocked)))
			Expect(legacy.Message).To(Equal("Transitioned [unknown] -> [blocked]"))
			Expect(legacy.LastTransitionTime.After(transitionTime.Time)).To(BeTrue())
		})

		It("logs the full node lists of a truncated message at V(1), only when the condition changes", func() {
			nodeStatus := map[string]v1alpha1.Status{}
			nodes := []wrapper.SkyhookNode{}
			for i := 0; i <= wrapper.ReadyConditionNodeListLimit; i++ {
				name := fmt.Sprintf("node-%02d", i)
				nodeStatus[name] = v1alpha1.StatusInProgress
				node := wrapperMock.NewMockSkyhookNode(GinkgoT())
				node.EXPECT().IsComplete().Return(false).Maybe()
				node.EXPECT().GetNode().Return(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}).Maybe()
				nodes = append(nodes, node)
			}
			skyhook := &v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook", Generation: 7},
				Status:     v1alpha1.NodeWrightStatus{Status: v1alpha1.StatusInProgress, NodeStatus: nodeStatus},
			}
			skyhookNodes := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(skyhook), nodes: nodes}

			infoLogger, infoLines := capturingLogger(0)
			Expect(skyhookNodes.UpdateCondition(infoLogger)).To(BeTrue())
			Expect(*infoLines).To(BeEmpty(), "the node lists must not be logged at Info")

			skyhook.Status.Conditions = nil
			debugLogger, debugLines := capturingLogger(1)
			Expect(skyhookNodes.UpdateCondition(debugLogger)).To(BeTrue())
			Expect(*debugLines).To(HaveLen(1))
			Expect((*debugLines)[0]).To(ContainSubstring("Ready condition message truncated"))
			Expect((*debugLines)[0]).To(ContainSubstring("node-10"))

			Expect(skyhookNodes.UpdateCondition(debugLogger)).To(BeFalse())
			Expect(*debugLines).To(HaveLen(1), "an unchanged condition must not log the lists again")
		})

		It("logs the full list of ignored nodes at V(1), only when the condition changes", func() {
			ignored := []string{}
			for i := 0; i <= wrapper.ReadyConditionNodeListLimit; i++ {
				ignored = append(ignored, fmt.Sprintf("node-%02d", i))
			}
			skyhook := &v1alpha1.NodeWright{ObjectMeta: metav1.ObjectMeta{Name: "test-skyhook", Generation: 7}}
			skyhookNodes := &skyhookNodes{skyhook: wrapper.NewSkyhookWrapper(skyhook)}

			infoLogger, infoLines := capturingLogger(0)
			NewNodePicker(infoLogger, nil).updateIgnoredNodesCondition(skyhookNodes, ignored)
			Expect(*infoLines).To(BeEmpty(), "the node list must not be logged at Info")

			skyhook.Status.Conditions = nil
			debugLogger, debugLines := capturingLogger(1)
			picker := NewNodePicker(debugLogger, nil)
			picker.updateIgnoredNodesCondition(skyhookNodes, ignored)
			Expect(*debugLines).To(HaveLen(1))
			Expect((*debugLines)[0]).To(ContainSubstring("node-10"))

			picker.updateIgnoredNodesCondition(skyhookNodes, ignored)
			Expect(*debugLines).To(HaveLen(1), "an unchanged condition must not log the list again")
		})
	})

	Describe("SetStatus with auto-reset on completion", func() {
		It("should reset batch state when transitioning to Complete with config enabled", func() {
			// Create a skyhook with batch state in compartments
			skyhook := &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
						ResetBatchStateOnCompletion: kptr.To(true),
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
					CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
						"compartment-1": {
							BatchState: &v1alpha1.BatchProcessingState{
								CurrentBatch:        5,
								ConsecutiveFailures: 2,
								CompletedNodes:      10,
								FailedNodes:         1,
								ShouldStop:          false,
								LastBatchSize:       3,
								LastBatchFailed:     true,
							},
						},
						"compartment-2": {
							BatchState: &v1alpha1.BatchProcessingState{
								CurrentBatch:        3,
								ConsecutiveFailures: 0,
								CompletedNodes:      5,
								FailedNodes:         0,
								ShouldStop:          false,
								LastBatchSize:       2,
								LastBatchFailed:     false,
							},
						},
					},
				},
			}

			deploymentPolicy := &v1alpha1.DeploymentPolicy{
				Spec: v1alpha1.DeploymentPolicySpec{
					ResetBatchStateOnCompletion: kptr.To(true),
				},
			}

			skyhookNodes := &skyhookNodes{
				skyhook:          wrapper.NewSkyhookWrapper(skyhook),
				deploymentPolicy: deploymentPolicy,
			}

			// Transition to Complete
			skyhookNodes.SetStatus(v1alpha1.StatusComplete)

			// Verify batch state was reset for all compartments
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState).NotTo(BeNil())
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(1))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.ConsecutiveFailures).To(Equal(0))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(0))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.FailedNodes).To(Equal(0))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.LastBatchSize).To(Equal(0))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.LastBatchFailed).To(BeFalse())

			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-2"].BatchState.CurrentBatch).To(Equal(1))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-2"].BatchState.CompletedNodes).To(Equal(0))

			// Verify Updated flag was set
			Expect(skyhookNodes.skyhook.Updated).To(BeTrue())
		})

		It("should not reset batch state when config is disabled", func() {
			skyhook := &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
						ResetBatchStateOnCompletion: kptr.To(false),
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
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
					ResetBatchStateOnCompletion: kptr.To(true),
				},
			}

			skyhookNodes := &skyhookNodes{
				skyhook:          wrapper.NewSkyhookWrapper(skyhook),
				deploymentPolicy: deploymentPolicy,
			}

			// Transition to Complete
			skyhookNodes.SetStatus(v1alpha1.StatusComplete)

			// Verify batch state was NOT reset (Skyhook config overrides Policy)
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(5))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.ConsecutiveFailures).To(Equal(2))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(10))
		})

		It("should respect policy-level config when skyhook config is not set", func() {
			skyhook := &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					// No DeploymentPolicyOptions set
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusInProgress,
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
					ResetBatchStateOnCompletion: kptr.To(true),
				},
			}

			skyhookNodes := &skyhookNodes{
				skyhook:          wrapper.NewSkyhookWrapper(skyhook),
				deploymentPolicy: deploymentPolicy,
			}

			// Transition to Complete
			skyhookNodes.SetStatus(v1alpha1.StatusComplete)

			// Verify batch state was reset based on policy config
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(1))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(0))
			Expect(skyhookNodes.skyhook.Updated).To(BeTrue())
		})

		It("should not reset when not transitioning to Complete", func() {
			skyhook := &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
						ResetBatchStateOnCompletion: kptr.To(true),
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusWaiting,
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
					ResetBatchStateOnCompletion: kptr.To(true),
				},
			}

			skyhookNodes := &skyhookNodes{
				skyhook:          wrapper.NewSkyhookWrapper(skyhook),
				deploymentPolicy: deploymentPolicy,
			}

			// Transition to InProgress (not Complete)
			skyhookNodes.SetStatus(v1alpha1.StatusInProgress)

			// Verify batch state was NOT reset
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(5))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(10))
		})

		It("should not reset when already Complete", func() {
			skyhook := &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					DeploymentPolicyOptions: &v1alpha1.DeploymentPolicyOptions{
						ResetBatchStateOnCompletion: kptr.To(true),
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					Status: v1alpha1.StatusComplete, // Already complete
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
					ResetBatchStateOnCompletion: kptr.To(true),
				},
			}

			skyhookNodes := &skyhookNodes{
				skyhook:          wrapper.NewSkyhookWrapper(skyhook),
				deploymentPolicy: deploymentPolicy,
			}

			// Set to Complete again (no transition)
			skyhookNodes.SetStatus(v1alpha1.StatusComplete)

			// Verify batch state was NOT reset (already was complete)
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CurrentBatch).To(Equal(5))
			Expect(skyhookNodes.skyhook.Status.CompartmentStatuses["compartment-1"].BatchState.CompletedNodes).To(Equal(10))
		})
	})

	Context("getAutoTaintNodes", func() {
		runtimeRequiredTaint := corev1.Taint{
			Key:    "nodewright.nvidia.com",
			Value:  "runtime-required",
			Effect: corev1.TaintEffectNoSchedule,
		}
		legacyRuntimeRequiredTaint := corev1.Taint{
			Key:    "skyhook.nvidia.com",
			Value:  "runtime-required",
			Effect: corev1.TaintEffectNoSchedule,
		}
		recognisedTaints := []corev1.Taint{runtimeRequiredTaint, legacyRuntimeRequiredTaint}

		It("should taint new node with no annotations and no taint", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{ObjectMeta: metav1.ObjectMeta{Name: "new-node", UID: "new-node-uid"}},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("new-node"))
		})

		It("should not taint node that already has the taint", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "tainted-node", UID: "tainted-node-uid"},
						Spec: corev1.NodeSpec{
							Taints: []corev1.Taint{runtimeRequiredTaint},
						},
					},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(0))
		})

		It("should not taint node that already carries the legacy taint", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "legacy-tainted-node", UID: "legacy-tainted-node-uid"},
						Spec: corev1.NodeSpec{
							Taints: []corev1.Taint{legacyRuntimeRequiredTaint},
						},
					},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(0))
		})

		It("should not taint node with skyhook annotations", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "processed-node",
							UID:  "processed-node-uid",
							Annotations: map[string]string{
								"nodewright.nvidia.com/nodeState_myskyhook": `{}`,
							},
						},
					},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(0))
		})

		It("should not auto-taint a node selected by a deleting NodeWright awaiting cleanup", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{ObjectMeta: metav1.ObjectMeta{Name: "new-node", UID: "new-node-uid"}},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "deleting-gate",
							DeletionTimestamp: kptr.To(metav1.Now()),
							Finalizers:        []string{SkyhookFinalizer},
						},
						Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: true},
					},
				},
			}

			cs, err := BuildState(skyhookList, nodeList, &v1alpha1.DeploymentPolicyList{})
			Expect(err).ToNot(HaveOccurred())
			Expect(cs.getAutoTaintNodes(recognisedTaints)).To(BeEmpty())
		})

		It("should not taint when autoTaintNewNodes is false", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{ObjectMeta: metav1.ObjectMeta{Name: "new-node", UID: "new-node-uid"}},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: true, AutoTaintNewNodes: false}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(0))
		})

		It("should not taint when runtimeRequired is false", func() {
			nodeList := &corev1.NodeList{
				Items: []corev1.Node{
					{ObjectMeta: metav1.ObjectMeta{Name: "new-node", UID: "new-node-uid"}},
				},
			}
			skyhookList := &v1alpha1.NodeWrightList{
				Items: []v1alpha1.NodeWright{
					{Spec: v1alpha1.NodeWrightSpec{RuntimeRequired: false, AutoTaintNewNodes: true}},
				},
			}

			cs, _ := BuildState(skyhookList, nodeList, nil)
			result := cs.getAutoTaintNodes(recognisedTaints)
			Expect(result).To(HaveLen(0))
		})
	})
})

// UpdateDrainBlockedCondition reads nothing but the Node annotations it is given, so these specs build
// state from Nodes carrying them and never touch a client.
var _ = Describe("UpdateDrainBlockedCondition", func() {
	const (
		skyhookName = "drain-blocked"
		pdbDetail   = "The disruption budget web-pdb needs 2 healthy pods and has 2 currently"
	)
	drainBlockedKey := fmt.Sprintf("%s/drainBlocked_%s", v1alpha1.METADATA_PREFIX, skyhookName)

	base := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "base", Version: "1.0.0"},
		Image:      "example/base",
	}
	driver := v1alpha1.Package{
		PackageRef: v1alpha1.PackageRef{Name: "driver", Version: "1.0.0"},
		Image:      "example/driver",
		Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
	}
	dependentDriver := driver
	dependentDriver.DependsOn = map[string]string{base.Name: base.Version}
	uninstalling := func(pkg v1alpha1.Package) v1alpha1.Package {
		pkg.Uninstall = &v1alpha1.Uninstall{Enabled: true, Apply: true}
		return pkg
	}
	status := func(pkg v1alpha1.Package, stage v1alpha1.Stage, state v1alpha1.State) v1alpha1.PackageStatus {
		return v1alpha1.PackageStatus{Name: pkg.Name, Version: pkg.Version, Image: pkg.Image, Stage: stage, State: state}
	}

	blockerJSON := func(blocked ...drain.BlockedPod) string {
		raw, err := json.Marshal(blocked)
		Expect(err).ToNot(HaveOccurred())
		return string(raw)
	}
	pdbBlocker := func(name string) drain.BlockedPod {
		return drain.BlockedPod{Namespace: "default", Name: name, Reason: drain.BlockReasonPodDisruptionBudget, Detail: pdbDetail}
	}

	newNode := func(name string, state v1alpha1.NodeState, drainBlocked string) corev1.Node {
		node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}}}
		if state != nil {
			raw, err := json.Marshal(state)
			Expect(err).ToNot(HaveOccurred())
			node.Annotations[nodeStateAnnotationKey(skyhookName)] = string(raw)
		}
		if drainBlocked != "" {
			node.Annotations[drainBlockedKey] = drainBlocked
		}
		return node
	}

	buildState := func(packages []v1alpha1.Package, nodes ...corev1.Node) SkyhookNodes {
		nw := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: skyhookName, Generation: 3},
			Spec:       v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{}},
		}
		for _, pkg := range packages {
			nw.Spec.Packages[pkg.Name] = pkg
		}
		cs, err := BuildState(
			&v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{nw}},
			&corev1.NodeList{Items: nodes},
			&v1alpha1.DeploymentPolicyList{},
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(cs.skyhooks).To(HaveLen(1))
		return cs.skyhooks[0]
	}

	drainBlocked := func(sn SkyhookNodes) *metav1.Condition {
		return findSkyhookStatusCondition(sn.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionDrainBlocked)
	}

	// The interrupt package has not been applied anywhere, so every node still waits on its drain
	// and no recorded blocker is cleared as stale.
	blockedNodes := func() SkyhookNodes {
		return buildState([]v1alpha1.Package{driver},
			newNode("node-c", nil, blockerJSON(pdbBlocker("web-1"))),
			newNode("node-b", nil, "not-json"),
			newNode("node-a", nil, blockerJSON(pdbBlocker("web-0"))),
			newNode("node-d", nil, ""),
		)
	}

	It("aggregates the blockers persisted across nodes and skips a malformed annotation", func() {
		sn := blockedNodes()

		sn.UpdateDrainBlockedCondition(ctx, testLogger)

		cond := drainBlocked(sn)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.ObservedGeneration).To(Equal(int64(3)))
		Expect(cond.Reason).To(Equal(string(drain.BlockReasonPodDisruptionBudget)))
		Expect(cond.Message).To(Equal("2/4 nodes blocked draining (node-a, node-c); " +
			"default/web-0 on node-a: " + pdbDetail + "; " +
			"default/web-1 on node-c: " + pdbDetail))
	})

	It("leaves an unchanged condition alone on the next pass", func() {
		sn := blockedNodes()
		sn.UpdateDrainBlockedCondition(ctx, testLogger)
		first := drainBlocked(sn)
		Expect(first).ToNot(BeNil())
		want := *first
		sn.GetSkyhook().Updated = false

		sn.UpdateDrainBlockedCondition(ctx, testLogger)

		Expect(drainBlocked(sn)).To(HaveValue(Equal(want)), "LastTransitionTime included")
		Expect(sn.GetSkyhook().Updated).To(BeFalse())
	})

	DescribeTable("clears a node's blockers only once no interrupt package waits on its drain",
		func(packages []v1alpha1.Package, state v1alpha1.NodeState, cleared bool) {
			recorded := blockerJSON(drain.BlockedPod{Namespace: "default", Name: "debug", Reason: drain.BlockReasonUnmanagedPod})
			sn := buildState(packages, newNode("node-a", state, recorded))
			wrapper.AddSkyhookCondition(sn.GetSkyhook(), metav1.Condition{
				Type:               wrapper.SkyhookConditionDrainBlocked,
				Status:             metav1.ConditionTrue,
				Reason:             string(drain.BlockReasonUnmanagedPod),
				Message:            "stale",
				LastTransitionTime: metav1.Now(),
			})

			sn.UpdateDrainBlockedCondition(ctx, testLogger)

			_, node := sn.GetNode("node-a")
			if cleared {
				Expect(node.GetNode().Annotations).ToNot(HaveKey(drainBlockedKey))
				Expect(node.Changed()).To(BeTrue(), "the clear must reach the end-of-pass save")
				Expect(drainBlocked(sn)).To(BeNil())
			} else {
				Expect(node.GetNode().Annotations).To(HaveKeyWithValue(drainBlockedKey, recorded))
				Expect(node.Changed()).To(BeFalse())
				Expect(drainBlocked(sn)).To(HaveField("Message", "1/1 nodes blocked draining (node-a); default/debug on node-a: UnmanagedPod"))
			}
		},
		Entry("keeps them while the interrupt package waits on its apply drain", []v1alpha1.Package{driver}, nil, false),
		// RunNext offers only base here, since driver depends on it; the drain is driver's uninstall.
		Entry("keeps them while an interrupt package being uninstalled waits behind its dependency",
			[]v1alpha1.Package{uninstalling(base), uninstalling(dependentDriver)}, v1alpha1.NodeState{
				base.GetUniqueName():   status(base, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
				driver.GetUniqueName(): status(dependentDriver, v1alpha1.StageUninstall, v1alpha1.StateInProgress),
			}, false),
		Entry("clears them once the interrupt package is past its drain", []v1alpha1.Package{driver}, v1alpha1.NodeState{
			driver.GetUniqueName(): status(driver, v1alpha1.StageConfig, v1alpha1.StateComplete),
		}, true),
	)

	It("keeps a node's blockers while its nodeState cannot be parsed", func() {
		recorded := blockerJSON(pdbBlocker("web-0"))
		node := newNode("node-a", nil, recorded)
		node.Annotations[nodeStateAnnotationKey(skyhookName)] = "{not-valid-json"
		sn := buildState([]v1alpha1.Package{driver}, node)

		sn.UpdateDrainBlockedCondition(ctx, testLogger)

		_, wrapped := sn.GetNode("node-a")
		Expect(wrapped.GetNode().Annotations).To(HaveKeyWithValue(drainBlockedKey, recorded))
		Expect(wrapped.Changed()).To(BeFalse(), "a node whose nodeState does not parse cannot be saved")
		Expect(drainBlocked(sn)).To(HaveField("Message", "1/1 nodes blocked draining (node-a); default/web-0 on node-a: "+pdbDetail))
	})
})

var _ = Describe("BuildState selection and tracking", func() {
	nodes := func(n int) *corev1.NodeList {
		list := &corev1.NodeList{Items: make([]corev1.Node, n)}
		for i := range list.Items {
			list.Items[i] = corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   fmt.Sprintf("node-%d", i),
				UID:    types.UID(fmt.Sprintf("uid-%d", i)),
				Labels: map[string]string{"pool": "gpu"},
			}}
		}
		return list
	}
	noPolicies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{}}
	cpuOnly := metav1.LabelSelector{MatchLabels: map[string]string{"pool": "cpu"}}
	// BuildGraph rejects a dependency with an empty version, so this NodeWright can never be wrapped.
	brokenGraph := v1alpha1.NodeWrightSpec{Packages: v1alpha1.Packages{
		"a": {PackageRef: v1alpha1.PackageRef{Name: "a", Version: "1"}, DependsOn: map[string]string{"b": ""}},
	}}

	It("does not build a wrapper, and so does not fail, for a nodewright that selects none of the nodes", func() {
		skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{
			{ObjectMeta: metav1.ObjectMeta{Name: "healthy", UID: "h"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "broken-but-idle", UID: "b"}, Spec: brokenGraph},
		}}
		skyhooks.Items[1].Spec.NodeSelector = cpuOnly
		state, err := BuildState(skyhooks, nodes(3), noPolicies)
		Expect(err).ToNot(HaveOccurred(), "an unselectable nodewright must not poison the pass for the others")
		byName := map[string]SkyhookNodes{}
		for _, sh := range state.skyhooks {
			byName[sh.GetSkyhook().Name] = sh
		}
		Expect(byName["healthy"].GetNodes()).To(HaveLen(3))
		Expect(byName["broken-but-idle"].GetNodes()).To(BeEmpty())
	})

	It("still fails for a nodewright whose graph cannot be built and which selects a node", func() {
		skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{ObjectMeta: metav1.ObjectMeta{Name: "broken", UID: "b"}, Spec: brokenGraph}}}
		_, err := BuildState(skyhooks, nodes(1), noPolicies)
		Expect(err).To(MatchError(ContainSubstring("DependsOn version is empty")))
	})

	It("fails on an invalid node selector even when there are no nodes", func() {
		skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-selector", UID: "s"},
			Spec:       v1alpha1.NodeWrightSpec{NodeSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "pool", Operator: "Bogus"}}}},
		}}}
		_, err := BuildState(skyhooks, &corev1.NodeList{}, noPolicies)
		Expect(err).To(HaveOccurred())
	})

	It("keeps one original per node, and that original is a copy the wrappers cannot reach", func() {
		skyhooks := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{
			{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "a"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "b"}},
		}}
		state, err := BuildState(skyhooks, nodes(2), noPolicies)
		Expect(err).ToNot(HaveOccurred())
		// Track deduplicates by key, so this holds before and after the copy-once change; it pins
		// the invariant that change relies on: the tracker only ever wants one copy per node.
		Expect(state.tracker.objects).To(HaveLen(4))
		live := state.skyhooks[0].GetNodes()[0].GetNode()
		orig := state.tracker.GetOriginal(live)
		Expect(orig).ToNot(BeIdenticalTo(live))
		live.Labels["pool"] = "changed"
		Expect(orig.(*corev1.Node).Labels["pool"]).To(Equal("gpu"))
	})
})

var _ = Describe("ObjectTracker", func() {
	It("reports tracked objects and keeps the first original", func() {
		t := ObjectTracker{objects: make(map[string]client.Object)}
		first := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "u"}}
		Expect(t.Tracked(first)).To(BeFalse())
		t.Track(first)
		Expect(t.Tracked(first)).To(BeTrue())
		second := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "u", Labels: map[string]string{"x": "y"}}}
		Expect(t.Tracked(second)).To(BeTrue(), "same kind/namespace/name/uid is the same object")
		t.Track(second)
		Expect(t.GetOriginal(second)).To(BeIdenticalTo(first))
	})
})

var _ = Describe("NodePicker and the node lifecycle taints", func() {
	lifecycleTaints := []corev1.Taint{
		{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute},
	}

	It("does not admit fresh nodes with lifecycle taints by default", func() {
		tolerations := packageTolerations(wrapper.NewSkyhookWrapper(&v1alpha1.NodeWright{}), nil)
		for _, taint := range lifecycleTaints {
			Expect(CheckTaintToleration(testLogger, tolerations, []corev1.Taint{taint})).To(BeFalse(), "%s:%s must not be tolerated", taint.Key, taint.Effect)
		}
	})

	It("keeps a rebooting batch in place under the interruption budget", func() {
		resources := &v1alpha1.NodeWrightList{Items: []v1alpha1.NodeWright{{
			ObjectMeta: metav1.ObjectMeta{Name: "reboot"},
			Spec: v1alpha1.NodeWrightSpec{
				InterruptionBudget: v1alpha1.InterruptionBudget{Count: kptr.To(2)},
				Packages: v1alpha1.Packages{"demo": {
					PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"},
					Image:      "example/demo",
					Interrupt:  &v1alpha1.Interrupt{Type: v1alpha1.REBOOT},
				}},
			},
		}}}
		nodes := &corev1.NodeList{Items: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}, {ObjectMeta: metav1.ObjectMeta{Name: "n2"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "n3"}}, {ObjectMeta: metav1.ObjectMeta{Name: "n4"}},
		}}
		cluster, err := BuildState(resources, nodes, &v1alpha1.DeploymentPolicyList{})
		Expect(err).NotTo(HaveOccurred())
		state := cluster.skyhooks[0]
		for _, node := range state.GetNodes() {
			node.SetStatus(v1alpha1.StatusWaiting)
		}

		first := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
		Expect(first).To(HaveLen(2))
		pkg := resources.Items[0].Spec.Packages["demo"]
		for _, node := range first {
			node.SetStatus(v1alpha1.StatusInProgress)
			Expect(node.Upsert(pkg.PackageRef, pkg.Image, v1alpha1.StateInProgress, v1alpha1.StageInterrupt, 0, "")).To(Succeed())
		}

		for _, node := range first {
			node.GetNode().Spec.Taints = lifecycleTaints
		}
		for range 3 {
			IntrospectSkyhook(state, cluster.skyhooks, nil, nil, testLogger)
			picked := NewNodePicker(testLogger, nil).SelectNodes(state, nil, nil)
			Expect(picked).To(ConsistOf(first), "the rebooting nodes must keep their batch slots")
			for _, node := range first {
				Expect(node.Status()).To(Equal(v1alpha1.StatusInProgress))
			}
			Expect(state.GetSkyhook().Status.NodePriority).To(HaveLen(2))
		}
		condition := findSkyhookStatusCondition(state.GetSkyhook().Status.Conditions, wrapper.SkyhookConditionTaintNotTolerable)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	})
})

var _ = Describe("batch accounting across a status the operator imposes", func() {
	demo := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "demo", Version: "1.0.0"}, Image: "example/demo:1.0.0"}
	reboot := v1alpha1.Package{PackageRef: v1alpha1.PackageRef{Name: "reboot", Version: "1.0.0"}, Image: "example/reboot:1.0.0"}

	// build returns the rollout after its first batch under a fixed strategy with failureThreshold 2:
	// node-a failed and node-b completed, so ConsecutiveFailures is 1, and node-c has not run. The
	// extra NodeWrights share the cluster; one labeled shared=true selects node-a.
	build := func(extra ...v1alpha1.NodeWright) (SkyhookNodes, []SkyhookNodes) {
		GinkgoHelper()
		rollout := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "rollout", Annotations: map[string]string{}},
			Spec: v1alpha1.NodeWrightSpec{
				Priority:         2,
				DeploymentPolicy: "fixed",
				Packages:         v1alpha1.Packages{demo.Name: demo},
			},
			Status: v1alpha1.NodeWrightStatus{
				Status: v1alpha1.StatusInProgress,
				CompartmentStatuses: map[string]v1alpha1.CompartmentStatus{
					v1alpha1.DefaultCompartmentName: {
						Matched: 3,
						BatchState: &v1alpha1.BatchProcessingState{
							CurrentBatch: 2, CompletedNodes: 1, FailedNodes: 1, ConsecutiveFailures: 1,
							LastBatchSize: 2, LastBatchFailed: true,
						},
					},
				},
			},
		}
		policies := &v1alpha1.DeploymentPolicyList{Items: []v1alpha1.DeploymentPolicy{{
			ObjectMeta: metav1.ObjectMeta{Name: "fixed"},
			Spec: v1alpha1.DeploymentPolicySpec{Default: v1alpha1.PolicyDefault{
				Budget: v1alpha1.DeploymentBudget{Count: kptr.To(3)},
				Strategy: &v1alpha1.DeploymentStrategy{Fixed: &v1alpha1.FixedStrategy{
					InitialBatch: kptr.To(2), BatchThreshold: kptr.To(100),
					FailureThreshold: kptr.To(2), SafetyLimit: kptr.To(100),
				}},
			}},
		}}}
		nodes := &corev1.NodeList{Items: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"shared": "true"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "node-c"}},
		}}
		cluster, err := BuildState(&v1alpha1.NodeWrightList{Items: append([]v1alpha1.NodeWright{rollout}, extra...)}, nodes, policies)
		Expect(err).NotTo(HaveOccurred())
		var lower SkyhookNodes
		for _, s := range cluster.skyhooks {
			if s.GetSkyhook().Name == "rollout" {
				lower = s
			}
		}
		_, failed := lower.GetNode("node-a")
		Expect(failed.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateErroring, v1alpha1.StageConfig, 0, "")).To(Succeed())
		failed.SetStatus(v1alpha1.StatusErroring)
		_, complete := lower.GetNode("node-b")
		Expect(complete.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
		complete.SetStatus(v1alpha1.StatusComplete)
		_, pending := lower.GetNode("node-c")
		pending.SetStatus(v1alpha1.StatusWaiting)
		return lower, cluster.skyhooks
	}

	batch := func(rollout SkyhookNodes) v1alpha1.BatchProcessingState {
		GinkgoHelper()
		return *rollout.GetSkyhook().Status.CompartmentStatuses[v1alpha1.DefaultCompartmentName].BatchState
	}

	// toggle sets or clears a NodeWright annotation such as pause or disable.
	toggle := func(key string) func(bool) func(SkyhookNodes, wrapper.SkyhookNode) {
		return func(set bool) func(SkyhookNodes, wrapper.SkyhookNode) {
			return func(rollout SkyhookNodes, _ wrapper.SkyhookNode) {
				if set {
					rollout.GetSkyhook().Annotations[v1alpha1.METADATA_PREFIX+"/"+key] = "true"
				} else {
					delete(rollout.GetSkyhook().Annotations, v1alpha1.METADATA_PREFIX+"/"+key)
				}
			}
		}
	}
	disable, pause := toggle("disable"), toggle("pause")
	ignore := func(set bool) func(SkyhookNodes, wrapper.SkyhookNode) {
		return func(_ SkyhookNodes, node wrapper.SkyhookNode) {
			if set {
				node.GetNode().Labels[v1alpha1.METADATA_PREFIX+"/ignore"] = "true"
			} else {
				delete(node.GetNode().Labels, v1alpha1.METADATA_PREFIX+"/ignore")
			}
		}
	}

	DescribeTable("batchFailure counts the nodes the restore would set back to erroring",
		// node-a's demo entry reads erroring at config; stage names the stage of the Job given.
		func(status v1alpha1.Status, stage v1alpha1.Stage, outcome jobOutcome, want bool) {
			rollout, _ := build()
			_, node := rollout.GetNode("node-a")
			node.SetStatus(status)
			jobs := packageJobs{}
			if outcome != 0 {
				jobs.add("node-a", "demo-1.0.0", stage, outcome)
			}
			Expect(batchFailure(rollout, jobs)(node)).To(Equal(want))
		},
		Entry("erroring", v1alpha1.StatusErroring, v1alpha1.Stage(""), jobOutcome(0), true),
		Entry("erroring with a Job in flight", v1alpha1.StatusErroring, v1alpha1.StageConfig, jobInFlight, true),
		Entry("paused", v1alpha1.StatusPaused, v1alpha1.Stage(""), jobOutcome(0), true),
		Entry("disabled", v1alpha1.StatusDisabled, v1alpha1.Stage(""), jobOutcome(0), true),
		Entry("blocked", v1alpha1.StatusBlocked, v1alpha1.Stage(""), jobOutcome(0), true),
		Entry("waiting", v1alpha1.StatusWaiting, v1alpha1.Stage(""), jobOutcome(0), true),
		Entry("waiting with a Job in flight", v1alpha1.StatusWaiting, v1alpha1.StageConfig, jobInFlight, false),
		Entry("waiting with a Job in flight for another stage", v1alpha1.StatusWaiting, v1alpha1.StageApply, jobInFlight, true),
		// The Job controller records a success on the node before it marks the Job, so the
		// erroring entry is a read of the node from before that success.
		Entry("waiting with the stage's success recorded", v1alpha1.StatusWaiting, v1alpha1.StageConfig, jobSucceeded, false),
		Entry("waiting with another stage's success recorded", v1alpha1.StatusWaiting, v1alpha1.StageApply, jobSucceeded, true),
		Entry("in progress, which the operator does not impose", v1alpha1.StatusInProgress, v1alpha1.Stage(""), jobOutcome(0), false),
		Entry("unknown, which the operator does not impose", v1alpha1.StatusUnknown, v1alpha1.Stage(""), jobOutcome(0), false),
	)

	It("batchFailure does not count a hidden node with no failed package", func() {
		rollout, _ := build()
		_, pending := rollout.GetNode("node-c")
		Expect(pending.Status()).To(Equal(v1alpha1.StatusWaiting))
		Expect(batchFailure(rollout, nil)(pending)).To(BeFalse())
	})

	// While hidden, Reconcile introspects a disabled NodeWright or a blocked node as usual, but for a
	// paused NodeWright it only updates the pause status and moves on.
	introspect := func(rollout SkyhookNodes, all []SkyhookNodes) {
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
	}
	paused := func(rollout SkyhookNodes, _ []SkyhookNodes) {
		UpdateSkyhookPauseStatus(rollout, testLogger)
	}

	DescribeTable("does not score the restored failure as a new failed batch",
		func(hide, show func(SkyhookNodes, wrapper.SkyhookNode), hidden v1alpha1.Status, whileHidden func(SkyhookNodes, []SkyhookNodes)) {
			rollout, all := build()
			_, failed := rollout.GetNode("node-a")
			IntrospectSkyhook(rollout, all, nil, nil, testLogger)
			Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

			hide(rollout, failed)
			whileHidden(rollout, all)
			Expect(failed.Status()).To(Equal(hidden))
			Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

			show(rollout, failed)
			IntrospectSkyhook(rollout, all, nil, nil, testLogger)
			Expect(failed.Status()).To(Equal(v1alpha1.StatusErroring))
			state := batch(rollout)
			Expect(state.ConsecutiveFailures).To(Equal(1))
			Expect(state.ShouldStop).To(BeFalse())
			Expect(state.FailedNodes).To(Equal(1))
			Expect(state.CurrentBatch).To(Equal(2))
		},
		Entry("disable, then enable", disable(true), disable(false), v1alpha1.StatusDisabled, introspect),
		Entry("ignore label set, then removed", ignore(true), ignore(false), v1alpha1.StatusBlocked, introspect),
		Entry("pause, then resume", pause(true), pause(false), v1alpha1.StatusPaused, paused),
	)

	It("does not score the restored failure after a higher-priority NodeWright completes on the node", func() {
		higher := v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: "higher"},
			Spec: v1alpha1.NodeWrightSpec{
				Priority:     1,
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"shared": "true"}},
				Packages:     v1alpha1.Packages{reboot.Name: reboot},
			},
		}
		rollout, all := build(higher)
		_, failed := rollout.GetNode("node-a")
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
		Expect(failed.Status()).To(Equal(v1alpha1.StatusWaiting))
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

		for _, s := range all {
			if s.GetSkyhook().Name == "higher" {
				_, inHigher := s.GetNode("node-a")
				Expect(inHigher.Upsert(reboot.PackageRef, reboot.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 0, "")).To(Succeed())
			}
		}
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
		Expect(failed.Status()).To(Equal(v1alpha1.StatusErroring))
		state := batch(rollout)
		Expect(state.ConsecutiveFailures).To(Equal(1))
		Expect(state.ShouldStop).To(BeFalse())
	})

	It("counts a failure that happens while the node is disabled once", func() {
		rollout, all := build()
		_, running := rollout.GetNode("node-c")
		Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
		running.SetStatus(v1alpha1.StatusInProgress)
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

		disable(true)(rollout, running)
		Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateErroring, v1alpha1.StageApply, 0, "")).To(Succeed())
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
		Expect(running.Status()).To(Equal(v1alpha1.StatusDisabled))
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(2), "the failure is real and counts while the node is hidden")

		disable(false)(rollout, running)
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)
		Expect(running.Status()).To(Equal(v1alpha1.StatusErroring))
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(2), "restoring erroring does not count it again")
	})

	It("does not count an attempt a Job is still retrying while the node is disabled", func() {
		rollout, all := build()
		_, running := rollout.GetNode("node-c")
		Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
		running.SetStatus(v1alpha1.StatusInProgress)
		IntrospectSkyhook(rollout, all, nil, nil, testLogger)

		retrying := packageJobs{}
		retrying.add("node-c", "demo-1.0.0", v1alpha1.StageApply, jobInFlight)
		disable(true)(rollout, running)
		Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateErroring, v1alpha1.StageApply, 1, "")).To(Succeed())
		IntrospectSkyhook(rollout, all, nil, retrying, testLogger)
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

		disable(false)(rollout, running)
		IntrospectSkyhook(rollout, all, nil, retrying, testLogger)
		Expect(running.Status()).NotTo(Equal(v1alpha1.StatusErroring))
		Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))
	})

	// pick records the nodes as picked for the batch in flight, as selection does.
	pick := func(rollout SkyhookNodes, names ...string) {
		status := &rollout.GetSkyhook().Status
		if status.NodePriority == nil {
			status.NodePriority = map[string]metav1.Time{}
		}
		for _, name := range names {
			status.NodePriority[name] = metav1.Now()
		}
	}

	blocked := func(_ SkyhookNodes, node wrapper.SkyhookNode) { node.SetStatus(v1alpha1.StatusBlocked) }
	unpicked := func(rollout SkyhookNodes, node wrapper.SkyhookNode) {
		rollout.GetSkyhook().RemoveNodePriority(node.GetNode().Name)
	}

	DescribeTable("batchHeldByJobs holds the batch until the Jobs of every node holding a slot settle",
		// node-a's demo entry reads erroring at config and node-c's in_progress at apply, and every
		// node is picked for the batch; mark, when given, changes the node named.
		func(nodeName string, stage v1alpha1.Stage, outcome jobOutcome, mark func(SkyhookNodes, wrapper.SkyhookNode), want bool) {
			rollout, _ := build()
			_, running := rollout.GetNode("node-c")
			Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
			pick(rollout, "node-a", "node-b", "node-c")
			if mark != nil {
				_, node := rollout.GetNode(nodeName)
				mark(rollout, node)
			}
			jobs := packageJobs{}
			jobs.add(nodeName, "demo-1.0.0", stage, outcome)
			Expect(batchHeldByJobs(rollout.GetCompartments()[v1alpha1.DefaultCompartmentName], rollout, jobs)).To(Equal(want))
		},
		Entry("a Job in flight", "node-c", v1alpha1.StageApply, jobInFlight, nil, true),
		Entry("a recorded success the node's entry does not show yet", "node-a", v1alpha1.StageConfig, jobSucceeded, nil, true),
		Entry("a recorded success for a stage the entry has left", "node-a", v1alpha1.StageApply, jobSucceeded, nil, false),
		Entry("a recorded success the node's entry shows", "node-b", v1alpha1.StageConfig, jobSucceeded, nil, false),
		Entry("a Job in flight on a node outside the compartment", "node-z", v1alpha1.StageApply, jobInFlight, nil, false),
		// An ignored or untolerated node reads blocked and holds no slot, so new batches start without it.
		Entry("a Job in flight on a blocked node", "node-c", v1alpha1.StageApply, jobInFlight, blocked, false),
		Entry("a Job in flight on a node not picked for the batch", "node-c", v1alpha1.StageApply, jobInFlight, unpicked, false),
	)

	It("scores a batch without waiting for a Job on a node ignored after it was picked", func() {
		rollout, all := build()
		// The first batch is still running: node-b has completed and node-a's Job is running.
		rollout.GetCompartments()[v1alpha1.DefaultCompartmentName].BatchState = v1alpha1.BatchProcessingState{CurrentBatch: 1}
		pick(rollout, "node-a", "node-b")
		_, running := rollout.GetNode("node-a")
		Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
		running.SetStatus(v1alpha1.StatusInProgress)
		inFlight := packageJobs{}
		inFlight.add("node-a", "demo-1.0.0", v1alpha1.StageApply, jobInFlight)

		ignore(true)(rollout, running)
		IntrospectSkyhook(rollout, all, nil, inFlight, testLogger)
		Expect(running.Status()).To(Equal(v1alpha1.StatusBlocked))
		state := batch(rollout)
		Expect(state.CurrentBatch).To(Equal(2), "node-a holds no slot, so the batch is scored without waiting for its Job")
		Expect(state.ConsecutiveFailures).To(Equal(0))
	})

	// Under sequencing: all only the NodeWright reads waiting; its nodes keep their own status, as a
	// node that reads erroring already does without this change.
	DescribeTable("reads a failed node erroring while a sequencing: all NodeWright ahead of it runs",
		func(from v1alpha1.Status) {
			higher := v1alpha1.NodeWright{
				ObjectMeta: metav1.ObjectMeta{Name: "higher"},
				Spec: v1alpha1.NodeWrightSpec{
					Priority:     1,
					Sequencing:   v1alpha1.SequencingAll,
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"shared": "true"}},
					Packages:     v1alpha1.Packages{reboot.Name: reboot},
				},
			}
			rollout, all := build(higher)
			_, failed := rollout.GetNode("node-a")
			failed.SetStatus(from)
			IntrospectSkyhook(rollout, all, nil, nil, testLogger)
			Expect(rollout.Status()).To(Equal(v1alpha1.StatusWaiting))
			Expect(failed.Status()).To(Equal(v1alpha1.StatusErroring))
			Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))
		},
		Entry("from erroring", v1alpha1.StatusErroring),
		Entry("from waiting, as left by a pass under sequencing: node", v1alpha1.StatusWaiting),
	)

	It("batchHeldByJobs holds nothing back without Jobs", func() {
		rollout, _ := build()
		Expect(batchHeldByJobs(rollout.GetCompartments()[v1alpha1.DefaultCompartmentName], rollout, nil)).To(BeFalse())
	})

	// erroredSinceLastPass records, as the Job controller does when a stage fails for good, a
	// failed entry on the node and an erroring status on the node alone. The NodeWright status
	// keeps what the last pass wrote.
	erroredSinceLastPass := func(node wrapper.SkyhookNode) {
		GinkgoHelper()
		Expect(node.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateErroring, v1alpha1.StageApply, 3, "")).To(Succeed())
		node.GetNode().Annotations[v1alpha1.METADATA_PREFIX+"/status_rollout"] = string(v1alpha1.StatusErroring)
	}
	// joined makes the next pass see one more node in the compartment than the last pass matched.
	joined := func(rollout SkyhookNodes) {
		statuses := rollout.GetSkyhook().Status.CompartmentStatuses
		compartment := statuses[v1alpha1.DefaultCompartmentName]
		compartment.Matched--
		statuses[v1alpha1.DefaultCompartmentName] = compartment
	}

	DescribeTable("scores a failure that lands while the node is hidden, even as a node joins",
		func(hide func(SkyhookNodes, wrapper.SkyhookNode), hidden v1alpha1.Status) {
			rollout, all := build()
			_, running := rollout.GetNode("node-c")
			Expect(running.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateInProgress, v1alpha1.StageApply, 0, "")).To(Succeed())
			running.SetStatus(v1alpha1.StatusInProgress)
			retrying := packageJobs{}
			retrying.add("node-c", "demo-1.0.0", v1alpha1.StageApply, jobInFlight)
			hide(rollout, running)
			IntrospectSkyhook(rollout, all, nil, retrying, testLogger)
			Expect(running.Status()).To(Equal(hidden))
			Expect(batch(rollout).ConsecutiveFailures).To(Equal(1))

			erroredSinceLastPass(running)
			joined(rollout)
			IntrospectSkyhook(rollout, all, nil, packageJobs{}, testLogger)
			Expect(running.Status()).To(Equal(hidden))
			state := batch(rollout)
			Expect(state.ConsecutiveFailures).To(Equal(2), "the failure is new, not one the joining node carried in")
			Expect(state.LastBatchFailed).To(BeTrue())
			Expect(state.FailedNodes).To(Equal(2))
		},
		Entry("blocked by the ignore label", ignore(true), v1alpha1.StatusBlocked),
		Entry("disabled", disable(true), v1alpha1.StatusDisabled),
	)

	It("scores a batch only once a Job hidden behind a disable settles", func() {
		rollout, all := build()
		// The first batch is still running: node-a has failed for good and node-b's Job retries.
		rollout.GetCompartments()[v1alpha1.DefaultCompartmentName].BatchState = v1alpha1.BatchProcessingState{CurrentBatch: 1}
		pick(rollout, "node-a", "node-b")
		_, retrying := rollout.GetNode("node-b")
		Expect(retrying.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateErroring, v1alpha1.StageApply, 1, "")).To(Succeed())
		retrying.SetStatus(v1alpha1.StatusInProgress)
		inFlight := packageJobs{}
		inFlight.add("node-b", "demo-1.0.0", v1alpha1.StageApply, jobInFlight)

		disable(true)(rollout, retrying)
		IntrospectSkyhook(rollout, all, nil, inFlight, testLogger)
		Expect(retrying.Status()).To(Equal(v1alpha1.StatusDisabled))
		state := batch(rollout)
		Expect(state.CurrentBatch).To(Equal(1), "node-b's Job is still running, so the batch is not scored")
		Expect(state.ConsecutiveFailures).To(Equal(0))

		// node-b's retry succeeds and the Job controller records it.
		Expect(retrying.Upsert(demo.PackageRef, demo.Image, v1alpha1.StateComplete, v1alpha1.StageConfig, 1, "")).To(Succeed())
		recorded := packageJobs{}
		recorded.add("node-b", "demo-1.0.0", v1alpha1.StageConfig, jobSucceeded)
		IntrospectSkyhook(rollout, all, nil, recorded, testLogger)
		state = batch(rollout)
		Expect(state.CurrentBatch).To(Equal(2))
		Expect(state.LastBatchSize).To(Equal(2), "one batch of both admitted nodes")
		Expect(state.ConsecutiveFailures).To(Equal(1))
	})
})
