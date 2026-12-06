#!/usr/bin/env bash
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

# Brings the demo cluster to its starting state: NodeWright installed with the
# package policy off, no demo NodeWrights, and the nvke-controller
# ServiceAccount. Run it before the demo, and again to reset after a rehearsal.
set -euo pipefail

CHART=oci://ghcr.io/nvidia/nodewright/charts/nodewright
CHART_VERSION=${CHART_VERSION:-v0.22.0}
EXAMPLE_LABEL=nodewright.nvidia.com/example=package-policy

cd "$(dirname "$0")"
# shellcheck source-path=SCRIPTDIR
. ./env.sh

for tool in kind kubectl helm; do
  command -v "$tool" >/dev/null || { echo "setup: $tool is not on PATH" >&2; exit 1; }
done

mkdir -p "$STATE_DIR"
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  kind create cluster --name "$CLUSTER"
fi
kind export kubeconfig --name "$CLUSTER"

# Pulled now so that demo.sh needs no network during the talk.
rm -f "$STATE_DIR"/nodewright-*.tgz
helm pull "$CHART" --version "$CHART_VERSION" --destination "$STATE_DIR"
chart_file=("$STATE_DIR"/nodewright-*.tgz)

# --reset-values: an upgrade given no values otherwise keeps the last release's,
# which would leave a rehearsal's policy switched on.
helm upgrade --install nodewright "${chart_file[0]}" \
  --kube-context "$CONTEXT" --namespace nodewright --create-namespace --reset-values --wait

# The policy's removal and the operator's webhook reach the apiserver
# asynchronously, so wait until an unrestricted write is admitted again.
ready=
for _ in $(seq 1 60); do
  if ! kubectl --context "$CONTEXT" get validatingadmissionpolicy nodewright-package-policy >/dev/null 2>&1 &&
     kubectl --context "$CONTEXT" apply --dry-run=server -f manifests/0-shell-access.yaml >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 2
done
[ -n "$ready" ] || { echo "setup: NodeWright is not admitting writes after 120s" >&2; exit 1; }

kubectl --context "$CONTEXT" delete nodewrights -l "$EXAMPLE_LABEL" --ignore-not-found --wait
kubectl --context "$CONTEXT" apply -f rbac.yaml

echo
echo "Ready. Run ./demo.sh (or AUTO=1 ./demo.sh)."
