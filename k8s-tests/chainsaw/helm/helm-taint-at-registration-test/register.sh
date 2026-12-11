#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Sourced by chainsaw-test.yaml.

TAINT_KEY=registration-gate.example.com
MARKER='nodewright\.nvidia\.com/autoTaint_registration-gate\.example\.com'

# register NAME LABELS ANNOTATIONS TAINTS creates a Node as its own kubelet
# would, so the Node authorizer and NodeRestriction see the request, and prints
# the created node's "<effects of TAINT_KEY>|<marker annotation value>".
register() {
	printf '{"apiVersion":"v1","kind":"Node","metadata":{"name":"%s","labels":%s,"annotations":%s},"spec":{"taints":%s}}' \
		"$1" "$2" "$3" "$4" |
		kubectl create -f - --as="system:node:$1" --as-group=system:nodes --as-group=system:authenticated \
			-o jsonpath="{.spec.taints[?(@.key==\"$TAINT_KEY\")].effect}|{.metadata.annotations.$MARKER}"
}
