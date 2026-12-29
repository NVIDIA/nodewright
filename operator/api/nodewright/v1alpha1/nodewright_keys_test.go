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

package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMaxNodeWrightNameLengthDerivesFromKeyBuilders(t *testing.T) {
	const want = 63 - len("drainBlocked_")
	if got := MaxNodeWrightNameLength(); got != want {
		t.Fatalf("MaxNodeWrightNameLength() = %d, want %d", got, want)
	}

	maxName := strings.Repeat("a", MaxNodeWrightNameLength())
	keys := map[string]string{
		"node state":    NodeStateAnnotationKey(maxName),
		"status":        StatusMetadataKey(maxName),
		"version":       VersionAnnotationKey(maxName),
		"cordon":        CordonAnnotationKey(maxName),
		"drain start":   DrainStartAnnotationKey(maxName),
		"drain blocked": DrainBlockedAnnotationKey(maxName),
	}
	for label, key := range keys {
		nameSegment := key[strings.IndexByte(key, '/')+1:]
		if len(nameSegment) > 63 {
			t.Errorf("%s key %q has a %d-character name segment, want at most 63", label, key, len(nameSegment))
		}
	}
	if got := len(DrainBlockedAnnotationKey(maxName)) - len(METADATA_PREFIX) - 1; got != 63 {
		t.Errorf("longest key with the maximum name has a %d-character name segment, want 63", got)
	}
	if got := len(DrainBlockedAnnotationKey(strings.Repeat("a", MaxNodeWrightNameLength()+1))) - len(METADATA_PREFIX) - 1; got != 64 {
		t.Errorf("key with a one-character-too-long name has a %d-character name segment, want 64", got)
	}
}

func TestValidateCreateNameLengthLimit(t *testing.T) {
	wh := &NodeWrightWebhook{}
	limit := MaxNodeWrightNameLength()

	longestAccepted := &NodeWright{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", limit)}}
	if _, err := wh.ValidateCreate(context.Background(), longestAccepted); err != nil {
		t.Fatalf("ValidateCreate rejected a %d-character name: %v", limit, err)
	}

	shortestRefused := &NodeWright{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", limit+1)}}
	_, err := wh.ValidateCreate(context.Background(), shortestRefused)
	if err == nil {
		t.Fatalf("ValidateCreate accepted a %d-character name, want rejection", limit+1)
	}
	if want := fmt.Sprintf("NodeWright names are limited to %d", limit); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not name the limit %q", err, want)
	}

	// Validate() is also used for updates and reconciliation, so it must keep
	// accepting existing over-long NodeWrights; the name is immutable and only
	// create is rejected.
	if err := shortestRefused.Validate(); err != nil {
		t.Errorf("Validate() rejected an existing over-long NodeWright: %v", err)
	}
}
