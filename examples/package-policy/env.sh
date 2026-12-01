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

# shellcheck shell=bash
# Sourced by setup.sh, demo.sh and cleanup.sh after they cd into this
# directory. Everything they run reaches only the demo's kind cluster, through
# a kubeconfig of its own under .demo/, whatever kube or helm settings the
# presenter's shell carries. Your own kubeconfig and current context are never
# read or changed.

# shellcheck disable=SC2034 # used by the scripts that source this file
CLUSTER=nodewright-package-policy
CONTEXT=kind-${CLUSTER}
STATE_DIR=.demo

export KUBECONFIG=$PWD/$STATE_DIR/kubeconfig
unset HELM_KUBECONTEXT HELM_KUBEAPISERVER HELM_KUBETOKEN HELM_KUBEASUSER HELM_KUBEASGROUPS \
  HELM_KUBECAFILE HELM_KUBEINSECURE_SKIP_TLS_VERIFY HELM_KUBETLS_SERVER_NAME HELM_NAMESPACE
