/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

package v1alpha1

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestNodeWrightNameLengthLimit(t *testing.T) {
	limit := MaxNodeWrightNameLength()
	build := func(name string) *NodeWright {
		return &NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       NodeWrightSpec{InterruptionBudget: InterruptionBudget{Percent: ptr.To(25)}},
		}
	}

	if err := build(strings.Repeat("a", limit)).Validate(); err != nil {
		t.Fatalf("a %d character name should be accepted: %v", limit, err)
	}

	err := build(strings.Repeat("a", limit+1)).Validate()
	if err == nil {
		t.Fatalf("a %d character name should be refused", limit+1)
	}
	if !strings.Contains(err.Error(), "63") || !strings.Contains(err.Error(), "50") {
		t.Fatalf("error should name the limit: %v", err)
	}
}
