// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package releasepolicy

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// A workflow on one of these events runs with a write-scoped token and the
// repository's secrets, and any fork can start it by opening a pull request or
// posting a comment. Such a workflow may only read the event payload and call
// the GitHub API: the moment it runs a shell, checks out code or hands an
// expression to an action, a fork's pull request title, branch name or code
// can execute with that token.
//
// zizmor flags these triggers too, but only as a whole: once its finding is
// ignored on a vetted workflow, it no longer reports a checkout or a `run:`
// step added there later. This rule keeps holding after that.
var privilegedTriggers = []string{"pull_request_target", "issue_comment"}

// privilegedActions are the only actions a privileged workflow may use: they
// read the event payload through their own code. Adding one here is a security
// review of that action.
var privilegedActions = []string{"actions/github-script@", "actions/labeler@"}

// A github-script body can still start a process, load code or evaluate text,
// any of which would make it a shell again, so a privileged workflow's scripts
// may not reach for them. Whitespace is allowed where JavaScript allows it.
var privilegedScriptCall = regexp.MustCompile(`\bexec\s*\.|child_process|\b(require|import|eval|Function)\s*\(`)

// The token is the one expression a privileged workflow may pass to an action.
// Pull request text reaches a script through `env:` and `process.env`, where it
// stays data.
const tokenExpression = "${{ secrets.GITHUB_TOKEN }}"

// A workflow_run workflow also has a write-scoped token and secrets, and the run
// that triggers it may have been started by a fork's pull request. It may run
// steps, but it checks out only a literal ref, and no step input, `run:` body or
// reusable workflow input names the triggering run's head or pull requests
// directly. A value carried through `env:` is not traced: this catches an
// accidental edit, not a deliberate one.
const workflowRunTrigger = "workflow_run"

// Expressions reach a property by `.name` or `['name']`, ignore case and allow
// whitespace around each segment, so every such spelling counts.
var triggeringRunName = regexp.MustCompile(`(?i)\bgithub\s*(\.\s*event|\[\s*'event'\s*\])\s*(\.\s*workflow_run|\[\s*'workflow_run'\s*\])\s*(\.\s*(head_|pull_requests)|\[\s*'(head_|pull_requests))`)

// checkoutTargets are the actions/checkout inputs that pick what is checked out.
// GitHub ignores case in input names and in an action's owner and repository.
var checkoutTargets = []string{"ref", "repository"}

func triggeredBy(w Workflow, event string) bool {
	for _, on := range w.On {
		if on == event {
			return true
		}
	}
	return false
}

func privilegedTrigger(w Workflow) (string, bool) {
	for _, privileged := range privilegedTriggers {
		if triggeredBy(w, privileged) {
			return privileged, true
		}
	}
	return "", false
}

// privilegedViolations returns every way a workflow breaks the privileged
// trigger rule, or nothing when it is not triggered by a privileged event.
func privilegedViolations(w Workflow) []string {
	event, privileged := privilegedTrigger(w)
	if !privileged {
		return nil
	}
	var violations []string
	for _, job := range w.Jobs {
		where := fmt.Sprintf("%s (on %s), job %q", w.path, event, job.ID)
		if job.Job.Uses != "" {
			violations = append(violations, fmt.Sprintf("%s calls reusable workflow %s", where, job.Job.Uses))
		}
		for i, step := range job.Job.Steps {
			at := fmt.Sprintf("%s, step %d", where, i+1)
			if step.Run != "" {
				violations = append(violations, fmt.Sprintf("%s has a run: step", at))
			}
			if step.Uses != "" && !allowedPrivilegedAction(step.Uses) {
				violations = append(violations, fmt.Sprintf("%s uses %s, which is not in privilegedActions", at, step.Uses))
			}
			for input, value := range step.With {
				if strings.Contains(value, "${{") && strings.TrimSpace(value) != tokenExpression {
					violations = append(violations, fmt.Sprintf("%s passes an expression to input %q", at, input))
				}
				if !strings.EqualFold(input, "script") {
					continue
				}
				if call := privilegedScriptCall.FindString(value); call != "" {
					violations = append(violations, fmt.Sprintf("%s calls %s in its script", at, call))
				}
			}
		}
	}
	return violations
}

// workflowRunViolations returns every way a workflow_run workflow could reach
// the triggering run's code, or nothing for any other workflow.
func workflowRunViolations(w Workflow) []string {
	if !triggeredBy(w, workflowRunTrigger) {
		return nil
	}
	var violations []string
	for _, job := range w.Jobs {
		where := fmt.Sprintf("%s (on %s), job %q", w.path, workflowRunTrigger, job.ID)
		for input, value := range job.Job.With {
			if namesTriggeringRun(value) {
				violations = append(violations, fmt.Sprintf("%s passes the triggering run to reusable workflow input %q", where, input))
			}
		}
		for i, step := range job.Job.Steps {
			at := fmt.Sprintf("%s, step %d", where, i+1)
			if namesTriggeringRun(step.Run) {
				violations = append(violations, fmt.Sprintf("%s names the triggering run in its run: body", at))
			}
			for input, value := range step.With {
				if namesTriggeringRun(value) {
					violations = append(violations, fmt.Sprintf("%s names the triggering run in input %q", at, input))
				}
				if picksCheckout(step, input) && strings.Contains(value, "${{") {
					violations = append(violations, fmt.Sprintf("%s checks out a computed %s", at, input))
				}
			}
		}
	}
	return violations
}

func picksCheckout(step Step, input string) bool {
	action, _, _ := strings.Cut(step.Uses, "@")
	return strings.EqualFold(action, "actions/checkout") &&
		slices.ContainsFunc(checkoutTargets, func(target string) bool { return strings.EqualFold(input, target) })
}

func namesTriggeringRun(text string) bool {
	return triggeringRunName.MatchString(text)
}

func allowedPrivilegedAction(uses string) bool {
	for _, allowed := range privilegedActions {
		if strings.HasPrefix(uses, allowed) {
			return true
		}
	}
	return false
}

func TestPrivilegedWorkflowsRunNoPullRequestInput(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	var paths []string
	for _, pattern := range []string{"*.yaml", "*.yml"} {
		matches, err := filepath.Glob(filepath.Join(root, ".github", "workflows", pattern))
		if err != nil {
			t.Fatalf("glob workflows: %v", err)
		}
		paths = append(paths, matches...)
	}

	privileged, workflowRun := 0, 0
	for _, path := range paths {
		relative, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatalf("relative path of %s: %v", path, err)
		}
		workflow := loadWorkflow(t, relative)
		if _, ok := privilegedTrigger(workflow); ok {
			privileged++
		}
		if triggeredBy(workflow, workflowRunTrigger) {
			workflowRun++
		}
		for _, violation := range append(privilegedViolations(workflow), workflowRunViolations(workflow)...) {
			t.Error(violation)
		}
	}
	// The repository has both kinds of workflow today, so finding none means the
	// trigger decoding broke, not that the rules hold.
	if privileged == 0 || workflowRun == 0 {
		t.Fatalf("found %d workflows on %v and %d on %s, want at least one of each", privileged, privilegedTriggers, workflowRun, workflowRunTrigger)
	}
}

// The rule is only as good as its detection, so each shape it exists to stop is
// checked here against a workflow written to have it.
func TestPrivilegedRulesCatchUnsafeShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		workflow string
		want     int
	}{
		{
			name: "only the allowed actions, token passed",
			workflow: `
on:
  pull_request_target:
    types: [opened]
jobs:
  label:
    steps:
      - uses: actions/labeler@bf12e9b00b37c5c0ca2b87b79b2daf7891dbda13
        with:
          repo-token: ${{ secrets.GITHUB_TOKEN }}
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        env:
          TITLE: ${{ github.event.pull_request.title }}
        with:
          script: core.info(process.env.TITLE)
`,
			want: 0,
		},
		{
			name: "checkout of the pull request head and a build",
			workflow: `
on: pull_request_target
jobs:
  build:
    steps:
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          ref: ${{ github.event.pull_request.head.sha }}
          persist-credentials: false
      - run: make test
`,
			want: 3,
		},
		{
			name: "pull request title interpolated into a script",
			workflow: `
on: [issue_comment]
jobs:
  reply:
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        with:
          script: core.info("${{ github.event.comment.body }}")
`,
			want: 1,
		},
		{
			name: "reusable workflow",
			workflow: `
on:
  pull_request_target: {}
jobs:
  ci:
    uses: ./.github/workflows/lint-ci.yaml
`,
			want: 1,
		},
		{
			name: "script that starts a process",
			workflow: `
on: pull_request_target
jobs:
  build:
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        with:
          script: await exec.exec("make", ["test"])
`,
			want: 1,
		},
		{
			name: "expression hidden behind a YAML alias",
			workflow: `
on: pull_request_target
jobs:
  reply:
    env:
      UNUSED: &title 'core.info("${{ github.event.pull_request.title }}")'
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        with:
          script: *title
`,
			want: 1,
		},
		{
			name: "workflow_run checking out and echoing the triggering head",
			workflow: `
on:
  workflow_run:
    workflows: [CI]
    types: [completed]
jobs:
  build:
    steps:
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          ref: ${{ github.event.workflow_run.head_sha }}
      - run: echo "${{ github.event.workflow_run.head_branch }}"
`,
			want: 3,
		},
		{
			name: "workflow_run checking out the head through env",
			workflow: `
on: workflow_run
jobs:
  build:
    env:
      SHA: ${{ github.event.workflow_run.head_sha }}
    steps:
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          ref: ${{ env.SHA }}
`,
			want: 1,
		},
		{
			name: "workflow_run naming the triggering pull request",
			workflow: `
on: workflow_run
jobs:
  build:
    steps:
      - run: git fetch origin "${{ github.event.workflow_run.pull_requests[0].head.sha }}"
`,
			want: 1,
		},
		{
			name: "workflow_run passing the head to a reusable workflow",
			workflow: `
on: workflow_run
jobs:
  build:
    uses: ./.github/workflows/build.yaml
    with:
      ref: ${{ github.event.workflow_run.head_sha }}
`,
			want: 1,
		},
		{
			name: "workflow_run naming the triggering head by index",
			workflow: `
on: workflow_run
jobs:
  build:
    steps:
      - run: git fetch origin "${{ github.event.workflow_run['head_sha'] }}"
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9
        with:
          name: ${{ github['event']['workflow_run']['head_branch'] }}
  reuse:
    uses: ./.github/workflows/build.yaml
    with:
      ref: ${{ github.event.workflow_run[ 'pull_requests' ][0].head.sha }}
`,
			want: 3,
		},
		{
			name: "workflow_run naming the triggering head, spaced",
			workflow: `
on: workflow_run
jobs:
  build:
    steps:
      - run: git fetch origin "${{ github.event.workflow_run .head_sha }}"
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9
        with:
          name: ${{ github . event . workflow_run . head_branch }}
  reuse:
    uses: ./.github/workflows/build.yaml
    with:
      ref: ${{ github.event ['workflow_run'] ['pull_requests'][0].head.sha }}
`,
			want: 3,
		},
		{
			name: "script input in another case",
			workflow: `
on: pull_request_target
jobs:
  build:
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        with:
          SCRIPT: await exec.exec("make", ["test"])
`,
			want: 1,
		},
		{
			name: "workflow_run checkout and its ref input in another case",
			workflow: `
on: workflow_run
jobs:
  build:
    env:
      SHA: ${{ github.event.workflow_run.head_sha }}
    steps:
      - uses: Actions/Checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          ref: ${{ env.SHA }}
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          REF: ${{ env.SHA }}
`,
			want: 2,
		},
		{
			name: "script that evaluates text",
			workflow: `
on: issue_comment
jobs:
  reply:
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        env:
          BODY: ${{ github.event.comment.body }}
        with:
          script: eval(process.env.BODY)
`,
			want: 1,
		},
		{
			name: "script that evaluates text, spaced",
			workflow: `
on: issue_comment
jobs:
  reply:
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3
        with:
          script: eval (process.env.BODY)
`,
			want: 1,
		},
		{
			name: "trigger listed through an alias",
			workflow: `
x-event: &event pull_request_target
on: [*event]
jobs:
  build:
    steps:
      - run: make test
`,
			want: 1,
		},
		{
			name: "workflow_run on the default branch, head only in env",
			workflow: `
on:
  workflow_run:
    workflows: [CI]
    types: [completed]
jobs:
  publish:
    steps:
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd
        with:
          ref: main
      - env:
          HEAD_BRANCH: ${{ github.event.workflow_run.head_branch }}
        run: make publish TAG="${HEAD_BRANCH}"
`,
			want: 0,
		},
		{
			name: "not a privileged trigger",
			workflow: `
on: pull_request
jobs:
  build:
    steps:
      - run: make test
`,
			want: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workflow := Workflow{path: "fixture.yaml"}
			if err := yaml.Unmarshal([]byte(tt.workflow), &workflow); err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			got := append(privilegedViolations(workflow), workflowRunViolations(workflow)...)
			if len(got) != tt.want {
				t.Errorf("got %d violations, want %d: %q", len(got), tt.want, got)
			}
		})
	}
}
