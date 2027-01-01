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

package wrapper

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	"github.com/NVIDIA/nodewright/operator/internal/version"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func NewSkyhookWrapper(s *v1alpha1.NodeWright) *Skyhook {
	return &Skyhook{
		NodeWright: s,
	}
}

type Skyhook struct {
	*v1alpha1.NodeWright
	// nodes []*corev1.Node
	// Updated is set to true when the skyhook has been updated, used to track changes to the skyhook
	// and to determine if the skyhook needs to be updated in the API
	// this is used to avoid unnecessary API calls
	Updated bool

	// VersionChangeResetPending orders the batch reset before node upgrade writes in this pass.
	// It is cleared only after the status patch succeeds; it is not cached across reconciles.
	VersionChangeResetPending bool

	// ConfigUpdatePending holds Ready false across status writes in this reconcile,
	// before the config reset is reflected in node state.
	ConfigUpdatePending bool
}

func (s *Skyhook) ResourceID() string {
	return fmt.Sprintf("%s-%s-%d", s.GetName(), s.GetUID(), s.GetGeneration())
}

func (s *Skyhook) SetStatus(status v1alpha1.Status) {

	if s.Status.Status != status {
		s.Status.Status = status
		s.Updated = true
	}

	switch status {
	case v1alpha1.StatusComplete:
		s.Status.ObservedGeneration = s.Generation // sort of the big... complete stamp
		s.Updated = true
	case v1alpha1.StatusUnknown:
		if s.Status.NodeState != nil {
			s.Status.NodeState = nil
			s.Updated = true
		}
	}

}

func (s *Skyhook) SetNodeStatus(nodeName string, status v1alpha1.Status) {

	if s.Status.NodeStatus == nil {
		s.Status.NodeStatus = make(map[string]v1alpha1.Status)
	}

	v, ok := s.Status.NodeStatus[nodeName]
	if !ok || v != status {
		s.Status.NodeStatus[nodeName] = status
		s.Updated = true
	}
}

func (s *Skyhook) SetNodeState(nodeName string, nodestate v1alpha1.NodeState) {

	if s.Status.NodeState == nil {
		s.Status.NodeState = make(map[string]v1alpha1.NodeState)
	}

	state, ok := s.Status.NodeState[nodeName]
	if !ok || !state.Equal(&nodestate) {
		s.Status.NodeState[nodeName] = nodestate
		s.Updated = true
	}
}

func (s *Skyhook) GetComplete(node string) {
	//nodeState := s.Status.NodeState[node]

}

// AddConfigUpdates Adds the specified package and key to the config updates
func (s *Skyhook) AddConfigUpdates(_package string, newKeys ...string) {
	if s.Status.ConfigUpdates == nil {
		s.Status.ConfigUpdates = make(map[string][]string, 0)
	}

	for _, newKey := range newKeys {
		found := false

		// check to see if key already exists
		configUpdates := s.Status.ConfigUpdates[_package]
		for _, oldKey := range configUpdates {
			if newKey == oldKey {
				found = true
			}
		}

		// if key doesn't already exist then add it
		if !found {
			s.Status.ConfigUpdates[_package] = append(s.Status.ConfigUpdates[_package], newKey)
			s.Updated = true
		}
	}
}

// RemoveConfigUpdates removes all changes for specified package in the config updates
func (s *Skyhook) RemoveConfigUpdates(_package string) {
	if s.Status.ConfigUpdates[_package] != nil {
		delete(s.Status.ConfigUpdates, _package)
	}

	s.Updated = true
}

// GetConfigUpdates gets the config updates
func (s *Skyhook) GetConfigUpdates() map[string][]string {
	return s.Status.ConfigUpdates
}

// GetConfigInterrupts gets all the config interrupts needed based on the current config updates
func (s *Skyhook) GetConfigInterrupts() map[string][]*v1alpha1.Interrupt {
	interrupts := make(map[string][]*v1alpha1.Interrupt)

	for _pkg := range s.Spec.Packages {
		_package := s.Spec.Packages[_pkg]

		// Track duplicates to avoid adding the same interrupt multiple times per package
		seen := make(map[string]struct{})

		for _, update := range s.Status.ConfigUpdates[_package.Name] {
			for pattern, interrupt := range _package.ConfigInterrupts {
				// filepath.Match treats a non-glob pattern as a literal
				if ok, err := filepath.Match(pattern, update); err == nil && ok {
					if interrupts[_package.Name] == nil {
						interrupts[_package.Name] = make([]*v1alpha1.Interrupt, 0)
					}

					key := fmt.Sprintf("%s|%s", interrupt.Type, strings.Join(interrupt.Services, ","))
					if _, exists := seen[key]; exists {
						continue
					}
					seen[key] = struct{}{}

					interrupts[_package.Name] = append(interrupts[_package.Name], &interrupt)
				}
			}
		}
	}

	return interrupts
}

func (s *Skyhook) GetCompleteNodes() string {
	return s.Status.CompleteNodes
}

func (s *Skyhook) SetCompleteNodes(completeNodes string) {
	s.Status.CompleteNodes = completeNodes
	s.Updated = true
}

func (s *Skyhook) GetPackageList() string {
	return s.Status.PackageList
}

func (s *Skyhook) SetPackageList(packageList string) {
	s.Status.PackageList = packageList
	s.Updated = true
}

func (s *Skyhook) GetNodesInProgress() int {
	return s.Status.NodesInProgress
}

func (s *Skyhook) SetNodesInProgress(nodesInProgress int) {
	s.Status.NodesInProgress = nodesInProgress
	s.Updated = true
}

// AddCondition adds or updates a condition by type, following K8s API
// conventions: LastTransitionTime is preserved when Status is unchanged so
// re-asserting the same condition every reconcile is a true no-op. Without
// this, every refresh would set Updated=true (since callers pass
// metav1.Now()) and downstream gates that short-circuit on Updated — notably
// ReportState — would prevent the rest of Reconcile from running.
func (s *Skyhook) AddCondition(cond metav1.Condition) {
	_ = AddSkyhookCondition(s, cond)
}

// RemoveCondition removes a condition by type if it exists.
func (s *Skyhook) RemoveCondition(condType string) {
	for i, c := range s.NodeWright.Status.Conditions {
		if c.Type == condType {
			s.NodeWright.Status.Conditions = append(s.NodeWright.Status.Conditions[:i], s.NodeWright.Status.Conditions[i+1:]...)
			s.Updated = true
			return
		}
	}
}

func (s *Skyhook) SetVersion() {

	if version.VERSION == "" {
		return
	}

	current := s.GetVersion()
	if current == version.VERSION { // if has not changed, do nothing and not set updated
		return
	}

	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[fmt.Sprintf("%s/version", v1alpha1.METADATA_PREFIX)] = version.VERSION
	s.Updated = true
}

func (s *Skyhook) GetVersion() string {
	version, ok := s.Annotations[fmt.Sprintf("%s/version", v1alpha1.METADATA_PREFIX)]
	if !ok {
		return ""
	}
	return version
}

func (s *Skyhook) Migrate(logger logr.Logger) error {

	from := s.GetVersion()
	to := version.VERSION

	if from == to {
		return nil
	}

	if from == "" { // from before versioning... means v0.4.0
		if err := migrateSkyhookTo_0_5_0(s, logger); err != nil {
			return err
		}
		s.SetVersion()
	}

	return nil
}

// AddNodePriorities picks nodes for work. Nodes already picked keep their entry and order; the rest
// are ordered after them, by name.
func (s *Skyhook) AddNodePriorities(names []string, now metav1.Time) {
	if len(s.Status.NodePriority) == 0 {
		// A CLI that does not know this field leaves it set when it clears NodePriority.
		s.Status.NodeOrderFinished = ""
	}

	// The apiserver keeps whole seconds and nodes with equal times are ordered by name, so new
	// nodes need a later second than every picked node or they could sort ahead of one.
	picked := now.Rfc3339Copy()
	for _, t := range s.Status.NodePriority {
		if !t.Before(&picked) {
			picked = metav1.NewTime(t.Add(time.Second)).Rfc3339Copy()
		}
	}

	for _, name := range names {
		if _, ok := s.Status.NodePriority[name]; ok {
			continue
		}
		if s.Status.NodePriority == nil {
			s.Status.NodePriority = make(map[string]metav1.Time)
		}
		s.Status.NodePriority[name] = picked
		s.Updated = true
	}
}

// RemoveNodePriority removes a node from NodePriority and increments NodeOrderOffset. The order of
// every other node stays the same. If the node is not in NodePriority, this is a no-op (offset is
// not bumped).
func (s *Skyhook) RemoveNodePriority(name string) {
	if _, ok := s.Status.NodePriority[name]; !ok {
		return
	}
	order := s.NodeOrder(name)
	finished, count := s.finishedNodeOrders()
	lowest := s.Status.NodeOrderOffset - count

	at, _ := slices.BinarySearchFunc(finished, order, func(r orderRange, order int) int { return r.first - order })
	finished = slices.Insert(finished, at, orderRange{first: order, last: order})
	if next := at + 1; next < len(finished) && finished[next].first == order+1 {
		finished[at].last = finished[next].last
		finished = slices.Delete(finished, next, next+1)
	}
	if prev := at - 1; prev >= 0 && finished[prev].last == order-1 {
		finished[prev].last = finished[at].last
		finished = slices.Delete(finished, at, at+1)
	}
	if finished[0].first == lowest {
		finished = finished[1:]
	}

	s.setFinishedNodeOrders(finished)
	delete(s.Status.NodePriority, name)
	s.Status.NodeOrderOffset++
	s.Updated = true
}

// NodeOrder returns the monotonic order for a node: its position in NodePriority (sorted by
// timestamp, name tiebreaker), counted from the lowest order still in use and skipping the orders
// in NodeOrderFinished. Returns 0 if the node is not found in NodePriority.
func (s *Skyhook) NodeOrder(nodeName string) int {
	picked, ok := s.Status.NodePriority[nodeName]
	if !ok {
		return 0
	}
	finished, count := s.finishedNodeOrders()
	order := s.Status.NodeOrderOffset - count
	for name, t := range s.Status.NodePriority {
		if t.Before(&picked) || (t.Equal(&picked) && name < nodeName) {
			order++
		}
	}
	for _, r := range finished {
		if r.first > order {
			break
		}
		order += r.last - r.first + 1
	}
	return order
}

// orderRange is a run of consecutive node orders, both ends included.
type orderRange struct {
	first, last int
}

// finishedNodeOrders returns the ranges in NodeOrderFinished and how many orders they hold. It
// returns none when they hold more than NodeOrderOffset counts: a CLI that does not know the field
// has reset the offset without clearing them.
func (s *Skyhook) finishedNodeOrders() ([]orderRange, int) {
	if s.Status.NodeOrderFinished == "" {
		return nil, 0
	}
	parts := strings.Split(s.Status.NodeOrderFinished, ",")
	ranges := make([]orderRange, 0, len(parts))
	count := 0
	for _, part := range parts {
		low, high, isRange := strings.Cut(part, "-")
		if !isRange {
			high = low
		}
		first, firstErr := strconv.Atoi(low)
		last, lastErr := strconv.Atoi(high)
		if firstErr != nil || lastErr != nil || last < first {
			return nil, 0
		}
		ranges = append(ranges, orderRange{first: first, last: last})
		count += last - first + 1
	}
	if count > s.Status.NodeOrderOffset {
		return nil, 0
	}
	return ranges, count
}

func (s *Skyhook) setFinishedNodeOrders(ranges []orderRange) {
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		part := strconv.Itoa(r.first)
		if r.last > r.first {
			part += "-" + strconv.Itoa(r.last)
		}
		parts = append(parts, part)
	}
	s.Status.NodeOrderFinished = strings.Join(parts, ",")
}
