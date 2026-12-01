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

# The five-minute package policy demo. Each step prints its command, waits for
# Enter, runs it, and checks that it was admitted or refused as the story says.
# AUTO=1 runs straight through, which makes the demo its own test.
#
# Run ./setup.sh first; run it again to reset after a rehearsal.

# No -e: the refused steps exit non-zero on purpose and are checked one by one.
set -uo pipefail

NVKE=system:serviceaccount:nvke-controller:nvke-controller
EXAMPLE_LABEL=nodewright.nvidia.com/example=package-policy
REFUSED_MARKER='not permitted for'

cd "$(dirname "$0")" || exit 1
# shellcheck source-path=SCRIPTDIR
. ./env.sh

if [ -t 1 ]; then
  bold=$'\e[1m' dim=$'\e[2m' green=$'\e[32m' red=$'\e[31m' cyan=$'\e[36m' reset=$'\e[0m'
else
  bold='' dim='' green='' red='' cyan='' reset=''
fi

fail() {
  printf '%sdemo: %s%s\n' "$red" "$*" "$reset" >&2
  exit 1
}

pause() {
  [ -n "${AUTO:-}" ] || read -r _
}

say() {
  printf '\n%s%s%s\n' "$cyan" "$*" "$reset"
}

print_command() {
  printf '%s$ %s%s' "$bold" "$1" "$reset"
  if [ -n "${AUTO:-}" ]; then printf '\n'; fi
}

# Shows a file without its license header.
show_file() {
  print_command "cat $1"
  pause
  if grep -q 'limitations under the License\.' "$1"; then
    sed '1,/limitations under the License\./d' "$1" | sed '1{/^$/d;}'
  else
    cat "$1"
  fi
}

# Shows the image a manifest is about to add, ahead of the step that applies
# it, so the audience sees it without a pause of its own.
show_image() {
  printf '%s$ %s%s\n' "$bold" "grep image: $1" "$reset"
  grep image: "$1"
}

# step admitted|refused "<command>": runs the command and fails the demo unless
# it had that outcome. Only a refusal by the package policy counts as refused;
# an RBAC or webhook error is a broken demo, not the policy working.
step() {
  local expect=$1 cmd=$2 out rc
  print_command "$cmd"
  pause
  out=$(eval "$cmd" 2>&1)
  rc=$?
  printf '%s%s%s\n' "$dim" "$out" "$reset"
  case $expect in
    admitted)
      [ "$rc" -eq 0 ] || fail "expected the change to be admitted; it failed (exit $rc)"
      printf '%s✔ admitted%s\n' "$green" "$reset"
      ;;
    refused)
      [ "$rc" -ne 0 ] || fail "expected the package policy to refuse the change; it was admitted"
      grep -qF "$REFUSED_MARKER" <<<"$out" || fail "expected a package policy refusal; it failed for another reason"
      printf '%s✘ refused: %s%s\n' "$red" "$(sed -n 's/.*denied request: //p' <<<"$out")" "$reset"
      ;;
  esac
}

# Runs a command whose output is noise for the audience, such as helm upgrade.
quiet_step() {
  local cmd=$1 out
  print_command "$cmd"
  pause
  out=$(eval "$cmd" 2>&1) || { printf '%s\n' "$out"; fail "command failed"; }
  printf '%s✔ done%s\n' "$green" "$reset"
}

# A new policy reaches the apiserver a few seconds after helm returns. Probe
# with a server-side dry run, which the policy evaluates but which saves nothing.
wait_for_policy() {
  local expect=$1 cmd=$2 out=''
  printf '%s(waiting for the policy to take effect)%s\n' "$dim" "$reset"
  for _ in $(seq 1 60); do
    if out=$(eval "$cmd --dry-run=server" 2>&1); then
      [ "$expect" = admitted ] && return 0
    elif [ "$expect" = refused ] && grep -qF "$REFUSED_MARKER" <<<"$out"; then
      return 0
    elif grep -q 'cannot [a-z]* resource' <<<"$out"; then
      fail "RBAC refused the request, so the policy cannot be checked: $out"
    fi
    sleep 2
  done
  fail "the policy did not take effect within 120s; last output: $out"
}

[ -f "$KUBECONFIG" ] || fail "no demo cluster: $KUBECONFIG is missing. Run ./setup.sh."
current=$(kubectl config current-context 2>/dev/null || true)
[ "$current" = "$CONTEXT" ] || fail "expected kube context $CONTEXT, got ${current:-none}. Run ./setup.sh."
chart_file=("$STATE_DIR"/nodewright-*.tgz)
[ -f "${chart_file[0]}" ] || fail "no chart in $STATE_DIR. Run ./setup.sh."
existing=$(kubectl get nodewrights -l "$EXAMPLE_LABEL" -o name 2>&1) || fail "cannot list NodeWrights: $existing. Run ./setup.sh."
if [ -n "$existing" ] || kubectl get validatingadmissionpolicy nodewright-package-policy >/dev/null 2>&1; then
  fail "the cluster is not at the starting state. Run ./setup.sh first."
fi

HELM_UPGRADE="helm upgrade nodewright ${chart_file[0]} -n nodewright"
UPGRADE_KUBERNETES="'{\"spec\":{\"packages\":{\"kubernetes\":{\"version\":\"1.34.1\"}}}}'"

say "Act 0: anyone who can write a NodeWright is root on every node it selects."
say "The shellscript package runs whatever script you hand it, as root, on the host."
show_file manifests/0-shell-access.yaml
step admitted "kubectl apply -f manifests/0-shell-access.yaml"
say "Admitted. RBAC on NodeWrights is all or nothing."

say "Act 1a: allow one repo, your own. What can be added is now decided by what you push to it."
show_file policy-1-curated-repo.yaml
quiet_step "$HELM_UPGRADE -f policy-1-curated-repo.yaml"
wait_for_policy refused "kubectl apply -f manifests/1-upstream-tuning.yaml"
say "shell-access was admitted before the policy, and it is still there. Its package can no longer be changed:"
step refused "kubectl patch nodewright shell-access --type merge -p '{\"spec\":{\"packages\":{\"shell\":{\"configMap\":{\"apply.sh\":\"cat /etc/shadow\"}}}}}'"
say "NVIDIA's own upstream image is refused too: you run what you have vetted and pushed."
show_image manifests/1-upstream-tuning.yaml
step refused "kubectl apply -f manifests/1-upstream-tuning.yaml"
say "A lookalike path is refused: patterns always match the whole image name."
show_image manifests/1-lookalike-tuning.yaml
step refused "kubectl apply -f manifests/1-lookalike-tuning.yaml"
say "The same package from your repo is admitted."
show_image manifests/1-curated-tuning.yaml
step admitted "kubectl apply -f manifests/1-curated-tuning.yaml"

say "Act 1b: a backstop. A deny beats an allow, so shellscript is refused even if it is mirrored into your repo."
show_image manifests/1-curated-shellscript.yaml
step refused "kubectl apply -f manifests/1-curated-shellscript.yaml"
say "Retiring shell-access is still allowed: a deny never blocks a removal, and no allow rule covers it."
step admitted "kubectl delete nodewright shell-access"

say "Act 2: NVKE's controller uses NodeWright to roll out OS patches and Kubernetes upgrades."
say "Only the controller may add, change or remove packages from NVKE's repo."
show_file policy-2-nvke.yaml
quiet_step "$HELM_UPGRADE -f policy-1-curated-repo.yaml -f policy-2-nvke.yaml"
wait_for_policy admitted "kubectl --as=$NVKE apply -f manifests/2-node-maintenance.yaml"
say "The controller creates its node maintenance NodeWright. (--as impersonates it, which cluster-admin is allowed to do.)"
show_image manifests/2-node-maintenance.yaml
step admitted "kubectl --as=$NVKE apply -f manifests/2-node-maintenance.yaml"
say "Now as cluster-admin, in your own name. Roll out a Kubernetes upgrade yourself:"
step refused "kubectl patch nodewright node-maintenance --type merge -p $UPGRADE_KUBERNETES"
say "Point it at every node in the cluster:"
step refused "kubectl patch nodewright node-maintenance --type merge -p '{\"spec\":{\"nodeSelectors\":{\"matchLabels\":null}}}'"
say "Delete it:"
step refused "kubectl delete nodewright node-maintenance"
say "The controller rolls out the upgrade:"
step admitted "kubectl --as=$NVKE patch nodewright node-maintenance --type merge -p $UPGRADE_KUBERNETES"

say "Roll this out with mode: Warn first. README.md lists what the policy does not cover, impersonation included."
