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
# In a terminal of about 100 columns by 40 rows or more, the package policy and
# the NodeWright each step acts on stay in the top half of the screen while the
# commands and their output scroll in the bottom half. SPLIT=0 prints them
# inline instead.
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
  [ -z "${AUTO:-}" ] || return 0
  waiting=1
  # A resize must redraw the split view while this waits. bash 3.2 interrupts
  # read to run the trap; later versions run it only once read returns, so they
  # time out every second. bash 3.2 can't: its timeout looks like end of input.
  if [ "${BASH_VERSINFO[0]}" -ge 4 ]; then
    until read -r -t 1 _; do [ $? -gt 128 ] || break; done
  else
    until read -r _; do [ $? -gt 128 ] || break; done
  fi
  waiting=''
}

say() {
  printf '\n%s%s%s\n' "$cyan" "$*" "$reset"
}

print_command() {
  shown_command=$1
  printf '%s$ %s%s' "$bold" "$1" "$reset"
  if [ -n "${AUTO:-}" ]; then printf '\n'; fi
}

# Prints a file without its license header.
strip_header() {
  if grep -q 'limitations under the License\.' "$1"; then
    sed '1,/limitations under the License\./d' "$1" | sed '1{/^$/d;}'
  else
    cat "$1"
  fi
}

# Shows a file without its license header.
show_file() {
  print_command "cat $1"
  pause
  strip_header "$1"
}

# The split view keeps the package policy and the NodeWright in play at the top
# of the screen, and confines the commands and their output to the rows below
# with a terminal scroll region.
split='' rows=0 cols=0 top=0 lw=0 rw=0 rule='' waiting='' shown_command=''
policy_text='' policy_status='' object_text='' object_status='' live_name=''
nl=$'\n' save_cursor=$'\e7' restore_cursor=$'\e8'

# A file as a pane shows it: a comment naming it, then the file without its
# license header, comments or blank lines. Only "# " comments go, so the
# shebangs of the scripts in a configMap stay.
pane_text() {
  printf '# %s\n' "$1"
  strip_header "$1" | sed -E -e '/^[[:space:]]*#( |$)/d' -e '/^[[:space:]]*$/d'
}

# The helm values FILE... as the policy pane shows them.
policy_pane_text() {
  local f sep=''
  for f in "$@"; do
    printf '%s' "$sep"
    pane_text "$f"
    sep=$nl
  done
}

# wrap WIDTH TEXT: TEXT as rows no wider than WIDTH, in the array wrapped. A
# long line breaks at its last space that fits, or mid-word if none does, and
# goes on indented two spaces further. Rows that name an image are bold, and
# the comments naming a file are dim.
wrap() {
  local width=$1 line indent style head
  wrapped=()
  while IFS= read -r line; do
    case $line in
      '# '*) style=$dim ;;
      *image*) style=$bold ;;
      *) style='' ;;
    esac
    indent=${line%%[! ]*}
    [ "${#indent}" -lt $((width / 2)) ] || indent=''
    while [ "${#line}" -gt "$width" ]; do
      head=${line:0:width+1}
      head=${head% *}
      # The break must leave more than the new indent behind, or this never ends.
      [ "${#head}" -gt $((${#indent} + 2)) ] && [ "${#head}" -le "$width" ] || head=${line:0:width}
      wrapped+=("${style}${head}${reset}")
      line=${line:${#head}}
      line="$indent  ${line# }"
    done
    wrapped+=("${style}${line}${reset}")
  done <<<"$2"
}

# fit ROWS: cuts wrapped down to ROWS rows, the last saying how many are hidden.
fit() {
  local n=${#wrapped[@]}
  [ "$n" -gt "$1" ] || return 0
  wrapped=("${wrapped[@]:0:$1-1}" "${dim}… $((n - $1 + 1)) more lines${reset}")
}

# title LABEL STATUS: a pane's title row.
title() {
  local mark=''
  case $2 in
    admitted) mark="${green}✔ admitted${reset}" ;;
    refused) mark="${red}✘ refused${reset}" ;;
    pending) mark="${dim}not installed yet${reset}" ;;
    in-effect) mark="${green}✔ in effect${reset}" ;;
  esac
  printf '%s%s%s  %s' "$bold" "$1" "$reset" "$mark"
}

# Redraws both panes, leaving the cursor where it was.
draw_panes() {
  local row i
  local -a left right
  wrap "$lw" "$policy_text"
  fit $((top - 2))
  left=("${wrapped[@]}")
  wrap "$rw" "$object_text"
  fit $((top - 2))
  right=("${wrapped[@]}")
  printf '%s\033[1;1H\033[2K' "$save_cursor"
  title 'PACKAGE POLICY' "$policy_status"
  printf '\033[1;%dH%s│%s\033[1;%dH' $((lw + 2)) "$dim" "$reset" $((lw + 4))
  title 'NODEWRIGHT' "$object_status"
  for ((row = 2; row < top; row++)); do
    i=$((row - 2))
    printf '\033[%d;1H\033[2K%s' "$row" "${left[i]:-}"
    printf '\033[%d;%dH%s│%s' "$row" $((lw + 2)) "$dim" "$reset"
    printf '\033[%d;%dH%s' "$row" $((lw + 4)) "${right[i]:-}"
  done
  printf '\033[%d;1H\033[2K%s%s%s%s' "$top" "$dim" "$rule" "$reset" "$restore_cursor"
}

# Sizes the panes to the terminal, or fails if it is too small for them. They
# take the top half, or more if the tallest file the demo shows needs it, and
# leave at least 12 rows for the commands.
split_size() {
  local size f tallest=0
  size=$(stty size </dev/tty 2>/dev/null) || return 1
  rows=${size% *} cols=${size#* }
  [ "$cols" -ge 100 ] || return 1
  lw=$(((cols - 3) / 2)) rw=$((cols - (cols - 3) / 2 - 3))
  wrap "$lw" "$(policy_pane_text policy-*.yaml)"
  tallest=${#wrapped[@]}
  for f in manifests/*.yaml; do
    wrap "$rw" "$(pane_text "$f")"
    [ "${#wrapped[@]}" -le "$tallest" ] || tallest=${#wrapped[@]}
  done
  top=$((rows / 2))
  [ "$top" -ge $((tallest + 2)) ] || top=$((tallest + 2))
  [ "$top" -le $((rows - 12)) ] || return 1
  # shellcheck disable=SC2046 # one argument per column
  rule=$(printf '─%.0s' $(seq "$cols"))
}

# split_region ROW: scrolls only the rows below the panes, and puts the cursor
# on ROW, since setting the region moves it to the top left.
split_region() {
  printf '\033[%d;%dr\033[%d;1H' $((top + 1)) "$rows" "$1"
}

# On a resize the output so far is lost: the screen is redrawn from scratch, or
# handed back to inline output if the panes no longer fit. A command waiting
# for Enter is shown again.
split_resize() {
  if split_size; then
    printf '\033[2J'
    split_region "$rows"
    draw_panes
  else
    split=''
    trap - WINCH
    printf '\033[r\033[2J\033[%d;1H' "$rows"
  fi
  [ -z "$waiting" ] || printf '%s$ %s%s' "$bold" "$shown_command" "$reset"
}

# Gives the whole screen back to the shell, whose prompt goes below the output.
split_end() {
  printf '\033[r\033[%d;1H' "$rows"
}

split_start() {
  { [ -t 1 ] && [ "${SPLIT:-1}" != 0 ]; } || return 0
  if ! split_size; then
    printf '%s(Too small for the split view, which needs about 100 columns by 40 rows: printing files inline.)%s\n' "$dim" "$reset"
    return 0
  fi
  split=1
  trap split_end EXIT
  trap split_resize WINCH
  policy_text="None installed: it is off by default.${nl}RBAC alone decides who may write a NodeWright."
  printf '\033[2J'
  split_region $((top + 1))
  draw_panes
}

# show_policy FILE...: the helm values the next helm upgrade installs. The split
# view shows them all; inline, only the last is printed, as the ones before it
# were printed when they were installed.
show_policy() {
  if [ -z "$split" ]; then
    show_file "${@: -1}"
    return
  fi
  policy_text=$(policy_pane_text "$@") policy_status=pending
  draw_panes
}

show_object() {
  object_text=$(pane_text "$1") object_status='' live_name=''
  draw_panes
}

# show_manifest FILE: the NodeWright the next step applies, in full.
show_manifest() {
  if [ -z "$split" ]; then
    show_file "$1"
    return
  fi
  show_object "$1"
}

# Shows the image a manifest is about to add, ahead of the step that applies
# it, so the audience sees it without a pause of its own. The split view shows
# the whole manifest.
show_image() {
  if [ -n "$split" ]; then
    show_object "$1"
    return
  fi
  printf '%s$ %s%s\n' "$bold" "grep image: $1" "$reset"
  grep image: "$1"
}

# Reads NodeWright live_name from the cluster into the object pane. Only the
# fields the demo's manifests set are kept: the rest are defaults and status.
read_live() {
  local out
  object_text="# nodewright/$live_name, live from the cluster$nl"
  if out=$(kubectl get nodewright "$live_name" -o yaml 2>&1); then
    object_text+=$(awk '
      /^[^ ]/ { section = $1 }
      section == "apiVersion:" || section == "kind:" { print; next }
      section == "metadata:" { if ($0 == "metadata:" || /^  name:/) print; next }
      section == "spec:" {
        if (/^  [^ -]/) keep = ($1 == "nodeSelectors:" || $1 == "packages:")
        if ($0 == "spec:" || keep) print
      }' <<<"$out")
  elif grep -q NotFound <<<"$out"; then
    object_text+='Not found: it has been deleted.'
  else
    object_text+=$out
  fi
}

# show_live NAME: in the split view, NodeWright NAME as the cluster holds it,
# reread after each step, so a refused change visibly leaves it as it was.
show_live() {
  [ -n "$split" ] || return 0
  live_name=$1 object_status=''
  read_live
  draw_panes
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
  if [ -n "$split" ]; then
    object_status=$expect
    [ -z "$live_name" ] || read_live
    draw_panes
  fi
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
  local expect=$1 cmd=$2 out='' took=''
  printf '%s(waiting for the policy to take effect)%s\n' "$dim" "$reset"
  for _ in $(seq 1 60); do
    if out=$(eval "$cmd --dry-run=server" 2>&1); then
      [ "$expect" != admitted ] || took=1
    elif [ "$expect" = refused ] && grep -qF "$REFUSED_MARKER" <<<"$out"; then
      took=1
    elif grep -q 'cannot [a-z]* resource' <<<"$out"; then
      fail "RBAC refused the request, so the policy cannot be checked: $out"
    fi
    [ -z "$took" ] || break
    sleep 2
  done
  [ -n "$took" ] || fail "the policy did not take effect within 120s; last output: $out"
  if [ -n "$split" ]; then
    policy_status=in-effect
    draw_panes
  fi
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

split_start

say "Act 0: anyone who can write a NodeWright is root on every node it selects."
say "The shellscript package runs whatever script you hand it, as root, on the host."
show_manifest manifests/0-shell-access.yaml
step admitted "kubectl apply -f manifests/0-shell-access.yaml"
say "Admitted. RBAC on NodeWrights is all or nothing."

say "Act 1a: allow one repo, your own. What can be added is now decided by what you push to it."
show_policy policy-1-curated-repo.yaml
quiet_step "$HELM_UPGRADE -f policy-1-curated-repo.yaml"
wait_for_policy refused "kubectl apply -f manifests/1-upstream-tuning.yaml"
say "shell-access was admitted before the policy, and it is still there. Its package can no longer be changed:"
show_live shell-access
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
show_live shell-access
step admitted "kubectl delete nodewright shell-access"

say "Act 2: NVKE's controller uses NodeWright to roll out OS patches and Kubernetes upgrades."
say "Only the controller may add, change or remove packages from NVKE's repo."
show_policy policy-1-curated-repo.yaml policy-2-nvke.yaml
quiet_step "$HELM_UPGRADE -f policy-1-curated-repo.yaml -f policy-2-nvke.yaml"
wait_for_policy admitted "kubectl --as=$NVKE apply -f manifests/2-node-maintenance.yaml"
say "The controller creates its node maintenance NodeWright. (--as impersonates it, which cluster-admin is allowed to do.)"
show_image manifests/2-node-maintenance.yaml
step admitted "kubectl --as=$NVKE apply -f manifests/2-node-maintenance.yaml"
say "Now as cluster-admin, in your own name. Roll out a Kubernetes upgrade yourself:"
show_live node-maintenance
step refused "kubectl patch nodewright node-maintenance --type merge -p $UPGRADE_KUBERNETES"
say "Point it at every node in the cluster:"
step refused "kubectl patch nodewright node-maintenance --type merge -p '{\"spec\":{\"nodeSelectors\":{\"matchLabels\":null}}}'"
say "Delete it:"
step refused "kubectl delete nodewright node-maintenance"
say "The controller rolls out the upgrade:"
step admitted "kubectl --as=$NVKE patch nodewright node-maintenance --type merge -p $UPGRADE_KUBERNETES"

say "Roll this out with mode: Warn first. README.md lists what the policy does not cover, impersonation included."
