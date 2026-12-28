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

## Creates the cyclic NodeWright that a release from before graph validation would have
## admitted. Newer releases refuse it, so the validating webhook skips objects carrying the
## test's label for as long as the create takes, and then gets its original selector back.

set -e -o pipefail

CONFIG=nodewright-validating-webhook
WEBHOOK=validate-nodewright.nvidia.com

index=$(kubectl get validatingwebhookconfiguration "${CONFIG}" -o json \
    | jq --arg name "${WEBHOOK}" '[.webhooks[].name] | index($name)')

set_object_selector() {
    kubectl patch validatingwebhookconfiguration "${CONFIG}" --type=json \
        -p "[{\"op\":\"replace\",\"path\":\"/webhooks/${index}/objectSelector\",\"value\":$1}]"
}

trap 'set_object_selector "{}"' EXIT
set_object_selector '{"matchExpressions":[{"key":"nodewright.nvidia.com/upgrade-test-unvalidated","operator":"DoesNotExist"}]}'

## The apiserver picks up a changed webhook configuration asynchronously.
for _ in $(seq 1 30); do
    if out=$(kubectl create -f nodewright-cyclic.yaml 2>&1); then
        echo "${out}"
        exit 0
    fi
    sleep 1
done
echo "the cyclic NodeWright was never admitted; last output: ${out}"
exit 1
