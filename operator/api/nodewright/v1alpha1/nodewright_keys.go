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
	"fmt"
	"strings"
)

const (
	// maxNodeKeyNameLength is the Kubernetes limit for the name segment of a
	// label or annotation key (the part after "/").
	maxNodeKeyNameLength = 63

	nodeStateKeyPrefix    = "nodeState_"
	statusKeyPrefix       = "status_"
	versionKeyPrefix      = "version_"
	cordonKeyPrefix       = "cordon_"
	drainStartKeyPrefix   = "drainStart_"
	drainBlockedKeyPrefix = "drainBlocked_"

	// CordonAnnotationPrefix is the prefix of the per-NodeWright annotation
	// marking a Node as cordoned by that NodeWright.
	CordonAnnotationPrefix = METADATA_PREFIX + "/" + cordonKeyPrefix
)

func perNodeWrightKey(prefix, name string) string {
	return fmt.Sprintf("%s/%s%s", METADATA_PREFIX, prefix, name)
}

// NodeStateAnnotationKey returns the per-NodeWright annotation key holding the
// package state on a Node.
func NodeStateAnnotationKey(name string) string { return perNodeWrightKey(nodeStateKeyPrefix, name) }

// StatusMetadataKey returns the per-NodeWright status key mirrored as both a
// Node annotation and a Node label.
func StatusMetadataKey(name string) string { return perNodeWrightKey(statusKeyPrefix, name) }

// VersionAnnotationKey returns the per-NodeWright annotation key recording the
// operator version that last wrote state for it on a Node.
func VersionAnnotationKey(name string) string { return perNodeWrightKey(versionKeyPrefix, name) }

// CordonAnnotationKey returns the per-NodeWright annotation key that records a
// NodeWright-owned cordon on a Node.
func CordonAnnotationKey(name string) string { return perNodeWrightKey(cordonKeyPrefix, name) }

// DrainStartAnnotationKey returns the per-NodeWright annotation key recording
// when an interrupt drain started on a Node.
func DrainStartAnnotationKey(name string) string { return perNodeWrightKey(drainStartKeyPrefix, name) }

// DrainBlockedAnnotationKey returns the per-NodeWright annotation key recording
// pods blocking an interrupt drain on a Node.
func DrainBlockedAnnotationKey(name string) string {
	return perNodeWrightKey(drainBlockedKeyPrefix, name)
}

// MaxNodeWrightNameLength returns the longest NodeWright name for which every
// per-NodeWright key fits within Kubernetes' 63-character label/annotation key
// name segment limit. The limit is derived from the key builders so that adding
// a longer per-NodeWright Node key updates it automatically.
func MaxNodeWrightNameLength() int {
	builders := []func(string) string{
		NodeStateAnnotationKey,
		StatusMetadataKey,
		VersionAnnotationKey,
		CordonAnnotationKey,
		DrainStartAnnotationKey,
		DrainBlockedAnnotationKey,
	}
	longestFixedPart := 0
	for _, build := range builders {
		fixedPart := strings.TrimPrefix(build(""), METADATA_PREFIX+"/")
		if len(fixedPart) > longestFixedPart {
			longestFixedPart = len(fixedPart)
		}
	}
	return maxNodeKeyNameLength - longestFixedPart
}
