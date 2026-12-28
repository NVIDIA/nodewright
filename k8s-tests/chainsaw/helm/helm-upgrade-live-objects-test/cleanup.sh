#!/bin/bash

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

## Best-effort teardown, so without -e: a release, a CRD or node state left behind breaks the
## tests that follow, and this test's own next run.

../uninstall-helm-chart.sh nodewright
## The uninstall script stops before its CRD deletion when the release is already gone.
kubectl delete crd nodewrights.nodewright.nvidia.com deploymentpolicies.nodewright.nvidia.com \
    --ignore-not-found --timeout=120s

## The operator keeps a node's state after its NodeWright is deleted, and a next run would find
## its packages already complete. A merge patch deletes the keys set to null.
for node in $(kubectl get nodes -l nodewright.nvidia.com/upgrade-test -o name); do
    patch=$(kubectl get "${node}" -o json | jq -c '
        def drop: with_entries(select(.key | test("^nodewright\\.nvidia\\.com/(.*_upgrade-(complete|in-flight|cyclic)|upgrade-test|status|bootstrapped|bootstrappedAt)$")) | .value = null);
        {metadata: {labels: (.metadata.labels | drop), annotations: (.metadata.annotations | drop)}}')
    kubectl patch "${node}" --type=merge -p "${patch}"
done

exit 0
