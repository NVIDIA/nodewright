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

## Ends each step of the in-flight package early, until its NodeWright is complete.
##
## The agentless entrypoint answers SIGTERM by exiting 0 three seconds later. The sleep between
## rounds has to stay longer than that, because a second signal starts those three seconds again.

for _ in $(seq 1 40); do
    if [ "$(kubectl get nodewright upgrade-in-flight -o jsonpath='{.status.status}')" = complete ]; then
        echo "upgrade-in-flight is complete"
        exit 0
    fi
    ## Package pods share the node's PID namespace, so the pattern sees every process on the node.
    ## Nothing else there runs this entrypoint.
    kubectl get pods -n nodewright -l nodewright.nvidia.com/name=upgrade-in-flight -o json \
        | jq -r '.items[] | .metadata.name as $pod | .status.initContainerStatuses[]?
            | select(.state.running) | "\($pod) \(.name)"' \
        | while read -r pod container; do
            kubectl exec -n nodewright "${pod}" -c "${container}" -- pkill -f '^/bin/sh /entrypoint.sh' </dev/null \
                && echo "released ${pod}/${container}"
        done
    sleep 5
done
echo "upgrade-in-flight never completed"
exit 1
