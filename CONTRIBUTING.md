<!--
  SPDX-FileCopyrightText: Copyright (c) 2024 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
  SPDX-License-Identifier: Apache-2.0
-->

# Contributing

Want to contribute to Skyhook (NodeWright)? We welcome bug reports, feature requests, and pull requests.

## Before You Write Code

1. Find an issue labeled `ready`, or [open one](#filing-issues). See [Finding work](#finding-work).
2. Check that nobody has it: no assignee, and no open pull request linked in its sidebar.
3. Comment `/assign` on it, and start once the bot has assigned it to you.

A pull request for an issue someone else is already working on may be closed automatically. If you use a coding agent, make sure it follows these steps too. Trivial fixes and security reports [work differently](#open-an-issue-first).

## Code of Conduct

This project is governed by the [Contributor Covenant Code of Conduct](CODE_OF_CONDUCT.md). By participating you are expected to uphold it. Report unacceptable behavior to GitHub_Conduct@nvidia.com. See [Community standards](#community-standards) for how reports are handled.

## Governance

Maintainers, decision-making, and the process for becoming a maintainer are documented in [GOVERNANCE.md](GOVERNANCE.md) and [MAINTAINERS.md](MAINTAINERS.md). Path-level review ownership is in [`.github/CODEOWNERS`](.github/CODEOWNERS).

## Filing Issues

- **Bug reports**: Use the [bug report template](https://github.com/NVIDIA/nodewright/issues/new?template=bug_report_form.yml).
- **Feature requests**: Use the [feature request template](https://github.com/NVIDIA/nodewright/issues/new?template=feature_request_form.yml).
- **Questions**: [Join the DSX AI Factory Slack](https://inviter.co/dsx-ai-factory), then open the [#nodewright channel](https://dsx-ai-factory.slack.com/archives/C0CF3B0Q64V).
- **Security vulnerabilities**: Do **not** file a public issue. See [SECURITY.md](SECURITY.md).

### Issue priority

Maintainers set an issue's priority during triage, in the **Priority** field in the issue sidebar. Reporters do not set it, and the issue forms do not ask for it. GitHub shows that field only to members of the NVIDIA organization and repository collaborators, so a workflow copies it into a label everyone can see:

| Priority field | Label | Meaning |
| --- | --- | --- |
| Urgent or High | `priority/P0` | Major functionality is broken with no workaround, or work the project needs next |
| Medium | `priority/P1` | Something falls short but has limited impact or a workaround, or planned work that is not urgent |
| Low | `priority/P2` | Minor impact, or work that would be nice to have |
| Not set | None | No maintainer has decided the priority yet |

The field is the only place priority is set. When a maintainer sets, changes or clears it, the [Issue Priority Label](.github/workflows/issue-priority.yaml) workflow updates the label shortly after. Do not add or remove a `priority/*` label by hand: that does not change the priority, and the workflow puts the label back. If a label is out of step with the field, a maintainer can run the workflow from the Actions tab with the issue's number, or with no number to sync every open issue.

Priority says how much an issue matters, not whether work on it can start; that is its [state](#issue-states).

Critical bugs and security vulnerabilities are prioritized, as [SUPPORT.md](SUPPORT.md#what-to-expect) says. Report a security vulnerability through [SECURITY.md](SECURITY.md) rather than an issue.

If you think an issue's priority is wrong, comment on the issue with the context, such as its impact, and a maintainer decides.

## Claiming an Issue

Every issue you work on must be assigned to you before you start, and it stays assigned to you until it closes or you release it. The assignee is how everyone else knows an issue is taken; an issue with a branch behind it and nobody assigned invites duplicate work. This applies to everyone, maintainers included.

Claim an issue by commenting on it, and a bot will handle the assignment:

- `/assign`: assign the issue to yourself (only if it is currently unassigned).
- `/assign @user`: assign one other person (only if the issue is unassigned).
- `/unassign`: release your claim on the issue.

We use a single-owner model: an issue is assigned to at most one person. `/assign` is refused while the issue already has an assignee, and `/unassign` only ever removes your own claim, so nobody can drop someone else's. GitHub only lets you assign the commenter/self, someone who has commented on the issue, a user with write access, or an org member with read access; if a requested user cannot be assigned, the bot replies to say so. `/assign` is also refused when the person being assigned is already at the [work-in-progress limit](#work-in-progress-limit) for issues, and the bot lists the issues they hold. It is refused as well when someone else already has an open pull request that closes the issue, unless yours was opened first or a maintainer with write access assigns it. The limit never blocks claiming an Epic or Initiative, since those do not count toward it.

An issue can only be claimed once it is `ready`, the [state](#issue-states) that means a maintainer has confirmed the work is wanted and can start now. In any other state, `/assign` is refused, with two exceptions. The person who opened an issue can claim it for themselves (`/assign`, not `/assign @someone-else`) unless it is `blocked`, so you can file an issue and open its pull request together. That claim does not change the issue's state, and a maintainer may still decide the work is not wanted; the bot says so when it assigns you. Maintainers with write access are never refused because of the issue's state: claiming a `needs-triage` issue is itself a triage decision, so once the claim lands the bot marks it `ready`. A maintainer claiming a `blocked` or `needs-info` issue leaves its state alone.

Maintainers with write access can also assign themselves from the issue sidebar, and assigning a `needs-triage` issue that way marks it `ready` too. The rule is the same either way: assigned first, then work.

If you stop working on an issue, `/unassign` so someone else can pick it up.

### What happens if you did not claim it

When you open a pull request, a bot checks who has the issues it closes. Someone has an issue when they are assigned to it or have an earlier open pull request that closes it.

| Who has the issue | What the bot does |
| --- | --- |
| You | Nothing |
| Nobody | Assigns it to you, under the same rules as `/assign`. If it cannot, it tells you why and leaves the pull request open. |
| Someone else, and they are active | Closes your pull request and links to their work |
| Someone else, but they have been silent for 14 days | Leaves your pull request open and labels it `competing-pr`. A maintainer decides which one goes ahead, then removes the label. |

Silent means no comment, review or push. Time spent waiting for a maintainer to review does not count against anyone. The bot leaves a pull request open, with the same label, when the case is less clear: when it also closes an issue nobody else has, or when the other person was assigned after you opened it. Once a maintainer has been asked to decide, the bot no longer closes it.

If the bot closed your pull request and you think it should go ahead, say why on it. A maintainer can reopen it, and the bot then leaves it alone. Pull requests from maintainers with write access and from Renovate and Dependabot are not checked, and neither are those that close no issue.

### Issue states

Every open issue carries exactly one of these labels:

| Label | Meaning | Who acts next |
| --- | --- | --- |
| `needs-triage` | No maintainer has decided yet. Every new issue starts here. | A maintainer |
| `needs-info` | Triage is waiting on more information from the person who opened the issue. | The person who opened it |
| `blocked` | The work is wanted but cannot start yet. A comment says what it is waiting on, and a blocking issue is also linked as "blocked by". | Nobody, until the blocker clears |
| `ready` | The work is wanted and can start now. | Anyone, with `/assign` |

Maintainers change an issue's state by adding the new label, and a bot removes the old one. If the last state label is removed, the bot puts `needs-triage` back. When the person who opened a `needs-info` issue replies, the bot moves it back to `needs-triage`. A `needs-info` issue with no reply is marked stale after 14 days and closed 14 days after that. To bring one back, comment with the missing details; when a maintainer reopens it, it returns to `needs-triage`. A `blocked` issue never goes stale. The `component/*` labels route an issue to the right part of the project and never change its state.

### Finding work

These searches are also saved as shared views on the [Issues page](https://github.com/NVIDIA/nodewright/issues/views):

- [Ready to pick up](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Aready%20no%3Aassignee): `ready` issues nobody has claimed.
- [Good first issues](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Aready%20label%3A%22good%20first%20issue%22%20no%3Aassignee): the same, limited to issues suited to a first contribution.
- [Help wanted](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Aready%20label%3A%22help%20wanted%22%20no%3Aassignee): the same, limited to larger issues where maintainers would especially welcome outside help. Expect to know the code or be ready to learn it.
- [Needs triage](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Aneeds-triage): waiting on a maintainer. One with an assignee is already being worked on by the person who opened it, so it is worth triaging first.
- [Waiting on the reporter](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Aneeds-info)
- [Blocked](https://github.com/NVIDIA/nodewright/issues?q=is%3Aissue%20is%3Aopen%20label%3Ablocked)

### Work-in-progress limit

Each contributor may have at most **three open pull requests** and at most **three assigned issues** at a time. This applies to every contributor, maintainers included. Draft pull requests count toward the limit; pull requests opened by Renovate and Dependabot do not. Issues whose type is Epic or Initiative do not count either: they track a body of work across many pull requests, so whoever owns one claims its sub-issues individually and those count.

At the limit, get something merged or closed, or release an issue with `/unassign`, before you take on more. Pull requests opened past the limit may be closed. The `/assign` bot will not assign an issue past the limit, except an Epic or Initiative, and an issue assigned past it from the sidebar may be unassigned. A few changes that someone is actively driving land sooner than a long queue that neither the author nor the reviewers can keep up with, and a short queue keeps the changes that matter easy to find.

## Pull Requests

### Open an issue first

Every pull request starts with an issue that is assigned to its author. Open one, or find an existing one and claim it as described in [Claiming an Issue](#claiming-an-issue). The issue is where we confirm the change is wanted, agree on an approach, and tell you if something similar is already in flight, all of which are cheaper to sort out before you have a branch. A pull request with no linked issue may be closed and asked to start over from the issue, and one whose issue someone else is working on [is closed automatically](#what-happens-if-you-did-not-claim-it).

Three exceptions:

- **Trivial changes**, such as typo and formatting fixes, broken links, and comment corrections, can go straight to a pull request.
- **Automated dependency updates** from Renovate and Dependabot need no issue.
- **Security vulnerabilities never start with a public issue.** Report them through [SECURITY.md](SECURITY.md) instead. PSIRT owns triage and the disclosure date and will coordinate the fix with you, including the pull request itself, so that nothing reveals the issue before the embargo lifts.

A change that moves a responsibility between components, changes lifecycle semantics, changes a public contract in a way that is hard to reverse, or sets a pattern later changes must follow starts with an [architecture decision record](docs/designs/README.md): the ADR is the first pull request on the issue, and the code follows once it is accepted.

Reference the issue in your PR description (`closes #<issue>`) so it closes on merge. An ADR pull request is the exception: it uses `refs #<issue>`, so the issue stays open until the implementation pull request closes it. Note that this ONLY applies to public issues and PRs closing security MUST NOT reference the non-public security issue.

1. Fork the repository and create a branch from `main`.
2. Make your changes, then run the tests and linters locally. This is a requirement, not a suggestion; see [Running the CI checks locally](#running-the-ci-checks-locally) for the commands and for why running them yourself is faster than waiting on CI.
3. Run `make fmt` to format code and add license headers.
4. When you bump a Go dependency, run `make notices` and commit the refreshed `THIRD_PARTY_NOTICES.md` files alongside your change. See [`docs/contributing/release-process.md`](docs/contributing/release-process.md) for the workflow.
5. Commit with a [Conventional Commits](https://www.conventionalcommits.org/) message, signed and signed off: `git commit -s -S` (see [Developer Certificate of Origin and commit signing](#developer-certificate-of-origin-and-commit-signing)).
6. Open a pull request against `main`. The PR template will guide you through the checklist.

### Running the CI checks locally

**Use the Makefile.** CI does: the operator workflow runs `make $MAKE_TARGETS` from `operator/`, and its unit lane is literally `vet lint unit-tests`. Running `make vet lint unit-tests` on your machine runs the gate, not an approximation of it. Run all three: `make unit-tests` on its own does not lint, and only `make test` (the heavy full suite) pulls in `fmt vet lint` for you. If your change touches only docs, `make docs-check` from the root is all you need.

The targets also do a lot of work you would otherwise have to remember: they pass `-mod=vendor`, apply license headers, sequence CRD, deepcopy and mock generation, and install the tooling they need (envtest, ginkgo, golangci-lint) into `operator/bin/`, so a missing tool is never a reason to skip a suite. Raw `go test`, `go build` and `golangci-lint run` skip some of that, which is how you end up debugging a failure that has nothing to do with your change. `make help` lists what is available.

On a fork this is also the fast path rather than the slow one. Workflow runs from a fork wait for a maintainer to approve them by hand, so a round trip through CI costs you hours where the same checks locally cost you minutes.

Run these from the component directory you touched:

```bash
# Operator / CLI (from operator/)
make vet lint unit-tests # exactly what CI's unit lane runs
make unit-tests          # ginkgo unit tests + envtest — the fast inner loop
make lint                # golangci-lint + license check
make fmt                 # gofmt + license headers; CI fails if this leaves a diff
# the full suite: unit + e2e + cli-e2e + helm + operator-agent.
# AGENT_IMAGE has no default; use the agent image the chart pins so it cannot go stale.
AGENT_IMAGE="$(make -s print-chart-agent-image)" make test

# Agent (from agent/)
make test lint           # exactly what CI's agent lanes run
make test                # ginkgo unit tests with coverage
make lint                # golangci-lint + license check
make fmt                 # gofmt + license headers

# Repo-wide (from the root)
make license-header-check   # the same gate CI runs
make fern                   # the Fern CLI at the version CI uses, in bin/fern
make docs-check             # the docs site builds from your working copy, as CI checks
make docs-preview           # the same site, on localhost
```

`make unit-tests` and `make lint` need nothing beyond Go and the Makefile. The e2e suites are the exception, and they need two things you install yourself: a working `kind` (pinned in [`operator/versions.yaml`](operator/versions.yaml)) and a running container runtime. `DOCKER_CMD` defaults to `docker`; pass `DOCKER_CMD=podman` if that is what you run. The Makefile downloads ctlptl and chainsaw, but not those.

`make test` in `operator/` is heavy — it runs four flavors of e2e and expects that cluster. It also needs `AGENT_IMAGE` set to the agent image pinned in `chart/values.yaml`, which is what CI does. The Makefile gives `AGENT_IMAGE` no default, so a bare `make test` fails at the guard with `Error: AGENT_IMAGE is not set.` — it no longer falls back to an agentless image that passed every agent test without executing anything. Forgetting it is loud, not silent. For iteration, `make unit-tests` is usually what you want; let CI run the rest.

### Dependency updates

Renovate owns Go module, Go toolchain, and container dependency updates, including Go security fixes. Dependabot owns GitHub Actions updates because the token used by the self-hosted Renovate workflow cannot modify workflow files. "Dependabot security updates" is off in the repository settings (Dependabot alerts stay on) so that a vulnerable Go module is fixed by Renovate, which regenerates the third-party notices, rather than by a Dependabot PR that fails `verify-notices`.

Updates are grouped so they arrive as a few PRs rather than many that have to be merged back to back:

- Dependabot opens one weekly PR covering every GitHub Actions bump.
- Renovate groups: `Go toolchain`, `kubernetes`, `golang-x`, `opentelemetry`, `ginkgo` (library and CLI together), `build tools` (every other `deps.mk` pin), `kubectl image` (the image of the chart's maintenance Jobs, tag and digest together), `Go dependencies` (minor and patch bumps of any other direct Go module), `Go indirect dependencies`, and `security updates` (every open advisory fix in one PR). Major updates of direct Go modules each get their own PR, because they usually need code changes.

The `go` directives in `operator/go.mod` and `agent/go.mod` are the source of truth for the toolchain used by CI and release builds. Renovate updates both directives in one standalone pull request, then runs `go mod tidy`, `go mod vendor`, and `make notices` so vendored builds and third-party notices remain reproducible.

Before changing `.github/renovate.json5`, run `make renovate-config-check`. The Renovate workflow can also be dispatched manually with `dryRun` enabled to inspect proposed updates without creating branches or pull requests.

Renovate uses the repository's `GITHUB_TOKEN`, not a PAT or GitHub App. GitHub therefore holds CI runs from Renovate-created pull requests for maintainer approval before they start.

### Changing workflows

Before changing anything under `.github/workflows/` or `.github/actions/`, run `make workflow-audit`. It runs [zizmor](https://docs.zizmor.sh/), pinned in the root `Makefile`, with the flags Lint CI uses, and needs a container runtime. It fails on medium- and high-severity findings, such as pull request text expanded into a script or a dangerous trigger. Audits that report hygiene rather than an attack path are off in [`.github/zizmor.yml`](.github/zizmor.yml). When a finding is acceptable where it stands, ignore it inline with `# zizmor: ignore[<audit>]` and a sentence saying why.

Workflows triggered by `pull_request_target` or `issue_comment` run with a write-scoped token and the repository's secrets, even when a fork opens the pull request or posts the comment. They may only read the event payload and call the GitHub API: no `run:` steps, no checkout, no reusable workflows, no action other than `actions/github-script` and `actions/labeler`, no expression in an action input except `${{ secrets.GITHUB_TOKEN }}`, and no `exec`, `child_process`, `require(`, `import(`, `eval(` or `Function(` in a script. Pass pull request text to a script through `env:` and read it from `process.env`, where it stays data. Workflows triggered by `workflow_run` also hold that token and those secrets, and the run that triggers them may have come from a fork's pull request: they may run steps, but they check out only a literal ref, and no step input, `run:` body or reusable workflow input may name the triggering run's head or pull requests (`github.event.workflow_run.head_*`, `github.event.workflow_run.pull_requests`) directly. A test in `tools/tests/releasepolicy` enforces both rules, so Tools CI fails if a change breaks them; it reads what a step names, so a value passed through `env:` is not traced. GitHub also blocks `pull_request_target` on public repositories by default, so a new workflow on that trigger fails to start until a repository admin adds its path to the repository's Actions policy.

### How your pull request gets reviewed

- **Reviewers are assigned automatically** from [`.github/CODEOWNERS`](.github/CODEOWNERS) based on the paths you touched. You do not need to find a reviewer yourself.
- **One approval from a code owner** for the affected paths is enough for most changes. Changes to a public contract — a CRD field, CLI flag, annotation, metric, or lifecycle semantics — additionally require approval from a maintainer who did not author the change.
- **All required checks must pass** before merge, and the branch must be up to date with `main`. Pull request CI runs from `.github/workflows/merge-gate.yaml`, whose `ci-gate` job rolls every gating workflow into one required status (commit linting is required separately); see [Gate jobs](docs/contributing/ci-test-pools.md#gate-jobs).
- **Every review thread must be resolved** before merge, and `main` enforces it. Pushing a fix does not close a thread, so close each one yourself: fix it and reply "Fixed in `<sha>`", or reply with why it does not apply, then resolve it. That reply is also what gets CodeRabbit to resolve its own threads.
- **Decisions are made by lazy consensus.** A change is accepted if no maintainer raises a blocking objection within a reasonable review window — at least five business days for non-trivial changes. A maintainer blocking a change must give a concrete technical rationale and an actionable path forward. The full process, including how to escalate a disagreement, is in [GOVERNANCE.md](GOVERNANCE.md#decision-making).
- **If your PR goes quiet**, comment on it — a ping is welcome and is the fastest way to get it moving. A bot also nudges the author on PRs with no activity for 7 days.

Review is a conversation, not a gate to get past. If you disagree with a review comment, say so and explain why; reviewers are expected to engage with the reasoning rather than insist.

### Stay with your pull request

Opening the pull request is the start of the work, not the end of it. Every one costs a maintainer time they do not get back: someone reads the change, thinks about it, and writes a review. The most useful thing you can do is make that time count. Answer review comments, rebase when asked, and say something if you get stuck or lose interest in a change. A pull request that is opened and abandoned is worse than one that was never opened, because the review still happened.

If it goes quiet from our side, ping it. If it goes quiet from yours, a bot nudges you after 7 days of inactivity, the pull request is marked stale at 14 days, and it is closed 7 days after that. Closing is not a judgment on the change and you can reopen at any time; it keeps the queue honest about what is actually moving.

The same consideration is behind the [work-in-progress limit](#work-in-progress-limit) of three open pull requests per contributor. If you have a batch of changes in mind, get the first few merged before opening the rest.

### AI-Assisted Contributions Policy

We welcome the use of AI tools (e.g., Claude, GitHub Copilot, ChatGPT) to help you write code, brainstorm, or refactor. However, we maintain a strict human-in-the-loop policy for all submissions:

- **Full accountability**: By submitting a PR, you (the human author) accept full responsibility for the code: its correctness, security, maintainability, and license compliance. "The AI wrote it" is not an acceptable explanation for bugs or security flaws.
- **Understand what you submit**: Do not submit AI-generated code you do not fully understand. Reviewers expect you to explain and defend every line of code in your PR.
- **Follow the project rules**: Coding assistants must follow the guidance in [`.claude/CLAUDE.md`](.claude/CLAUDE.md) (symlinked as [`AGENTS.md`](AGENTS.md)) and the area rules it indexes in `.claude/rules/` (see [agent rules](docs/contributing/agent-rules.md)), including running `make fmt`, `make test`, and keeping `docs/` in sync.
- **Say so, and say what you verified**: If an AI tool wrote a meaningful part of the change, note that in the pull request, and state which tests and linters you ran and which you could not. Both belong in the pull request body, not in a reply after someone asks. We are not trying to discourage the tooling; we are trying to know how much of the verification burden has already been carried, because a change nobody has run is a change the reviewer has to run.

## Extending NodeWright

Most new host behavior does **not** require changing the operator. NodeWright's primary extension point is a **package**: a container image the operator runs on each selected node, whose steps the agent executes through the lifecycle stages (uninstall, upgrade, apply, config, interrupt, post-interrupt).

### Writing a package

1. **Start with an existing generalist package.** [`NVIDIA/nodewright-packages`](https://github.com/NVIDIA/nodewright-packages) publishes ready-made ones. The `shellscript` package runs commands you supply in the CR's `configMap` — no image build at all. [`examples/simple/scr.yaml`](examples/simple/scr.yaml) is a working example.
2. **Build your own when you need more.** A package image ships its step scripts plus a `/skyhook-package/config.json` that the agent validates and dispatches on. The agent runs steps inside the host root mount and writes completion flags so finished stages are skipped on re-run.
3. **Version it with SemVer.** This is not cosmetic: the operator compares package versions to decide upgrade vs. downgrade vs. fresh apply, so a package that misreports its version will take the wrong lifecycle path.
4. **Consume secrets at runtime**, never baked into the image — see [`docs/user-guide/providing-secrets.md`](docs/user-guide/providing-secrets.md).

Package *contents* live with their authors rather than in this repository — see [Project Scope](GOVERNANCE.md#project-scope).

### Extension points inside this repository

If you are changing NodeWright itself rather than writing a package:

- **A new interrupt type** implements the agent's `Interrupt` contract — `Type` for the wire identity, `Run` for execution against an `execution.Config`, `Serialize` for the operator-facing form. Retry state and completion flags stay outside the interrupt. See the execution-contract notes in [`agent/README.md`](agent/README.md).
- **A new CLI subcommand** goes under `operator/cmd/cli/app/` and talks to the cluster through `operator/internal/cli/client`, not the apiserver directly. Anything version-gated must also land in the compatibility matrix in [`docs/user-guide/cli.md`](docs/user-guide/cli.md).
- **A new CRD field** requires `make manifests generate`, mirrored edits in both `operator/config/` and `chart/`, and a docs update in the same PR.

In every case, find the nearest existing example and match it. A new pattern that has no precedent in the target package should be called out explicitly in your PR description — what you introduced, why the existing patterns didn't fit, and why it should become the convention.

## Developer Certificate of Origin and commit signing

Every commit, from every contributor and maintainers included, must be both **signed off** and **cryptographically signed**:

```bash
git commit -s -S -m "your message"
```

- `-s` (lowercase) adds a `Signed-off-by` trailer, certifying the [Developer Certificate of Origin 1.1](#what-you-are-certifying) reproduced below.
- `-S` (uppercase) attaches a GPG or SSH signature, proving the commit came from you.

The two are independent, and neither implies the other. Use both, on every commit. A branch ruleset enforces **Require signed commits** on `main`, and the [Commit Requirements](.github/workflows/commit-requirements.yaml) workflow comments on any pull request carrying a commit that is missing either one.

The `Signed-off-by` trailer should name the commit author, and must be a real name:

```
Signed-off-by: Joe Smith <joe.smith@email.com>
```

Sorry, no pseudonyms or anonymous contributions.

What the automated check actually verifies is narrower than the rule above: for each commit not authored by a bot, that the signature verified, and that a `Signed-off-by` trailer is present unless the commit is a merge. Merge commits are exempt from sign-off because GitHub's "Update branch" and merge buttons author them with no trailer and no way to add one, and a merge introduces no new authorship to certify; they still have to be signed. It does not compare the trailer's address to the author's, because GitHub's `NNN+user@users.noreply.github.com` aliases make that mismatch common and harmless. Reviewers still enforce the rest.

### One-time setup

Do this once and `-S` becomes automatic, so the only flag you have to remember is `-s`.

Your commit identity, which is what lands in the `Signed-off-by` trailer:

```bash
git config user.name "Your Name"
git config user.email "your.email@example.com"
```

Use an address GitHub has verified on your account, otherwise GitHub will not mark the commit as verified. This is separate from your signing key and does not have to match it.

Then a signing key, which GitHub must also know about. Follow GitHub's guide to [generate a GPG or SSH signing key and add it to your account](https://docs.github.com/en/authentication/managing-commit-signature-verification), then point git at it. For SSH:

```bash
git config gpg.format ssh
git config user.signingkey ~/.ssh/id_ed25519.pub   # the public key, not the private one
```

For GPG, leave `gpg.format` unset and use the key ID from `gpg --list-secret-keys --keyid-format=long`:

```bash
git config user.signingkey <key-id>
```

Finally, sign every commit without having to remember `-S`:

```bash
git config commit.gpgsign true
```

### Forgot to sign or sign off?

Fix the most recent commit and re-push:

```bash
git commit --amend -s -S --no-edit
git push --force-with-lease origin your-branch
```

Fix every commit on the branch at once. Check first whether the branch contains merge commits, because a plain rebase drops them and takes any merge-only content with them:

```bash
git log --oneline --merges origin/main..HEAD   # empty output means the branch is linear
```

For a linear branch:

```bash
git rebase --exec 'git commit --amend -s -S --no-edit' origin/main
```

For a branch with merge commits, preserve the topology:

```bash
git rebase --rebase-merges --exec 'git commit --amend -s -S --no-edit' origin/main
```

Either way, confirm the rewrite changed nothing but the signatures before you push:

```bash
git range-diff @{u}...HEAD
git push --force-with-lease origin your-branch
```

Re-signing rewrites every commit, which outdates the inline comments reviewers have already left. If the pull request is already under review, say on it that you force-pushed.

### What you are certifying

By signing off you certify the following, from [developercertificate.org](https://developercertificate.org/):

```
Developer Certificate of Origin
Version 1.1

Copyright (C) 2004, 2006 The Linux Foundation and its contributors.
1 Letterman Drive
Suite D4700
San Francisco, CA, 94129

Everyone is permitted to copy and distribute verbatim copies of this
license document, but changing it is not allowed.

Developer's Certificate of Origin 1.1

By making a contribution to this project, I certify that:

(a) The contribution was created in whole or in part by me and I
    have the right to submit it under the open source license
    indicated in the file; or

(b) The contribution is based upon previous work that, to the best
    of my knowledge, is covered under an appropriate open source
    license and I have the right under that license to submit that
    work with modifications, whether created in whole or in part
    by me, under the same open source license (unless I am
    permitted to submit under a different license), as indicated
    in the file; or

(c) The contribution was provided directly to me by some other
    person who certified (a), (b) or (c) and I have not modified
    it.

(d) I understand and agree that this project and the contribution
    are public and that a record of the contribution (including all
    personal information I submit with it, including my sign-off) is
    maintained indefinitely and may be redistributed consistent with
    this project or the open source license(s) involved.
```

## Code Style

We use [Conventional Commits](https://www.conventionalcommits.org/) for our commit messages.

### Go (Operator / CLI / Agent)

We use [gofmt](https://pkg.go.dev/cmd/gofmt) for Golang code style.
For testing, we use [Ginkgo](https://github.com/onsi/ginkgo) and [Gomega](https://github.com/onsi/gomega).

## License Header

We use `scripts/format_license.py` to add the license header to the code.

```bash
make license-fmt
```

This adds the license header based on the LICENSE file and removes/replaces any existing header. Component Makefiles also run this automatically via `make fmt`.

## Community standards

We enforce the [Code of Conduct](CODE_OF_CONDUCT.md) in every project space: issues, pull requests, the #nodewright Slack channel, and any venue where someone is representing NodeWright.

### Reporting

Send reports to GitHub_Conduct@nvidia.com. Include what happened, where, when, and links if the incident is public. You do not need to be the target of the behavior to report it.

### Response timeline

- **Acknowledgement within 3 business days.** You get a confirmation that the report was received and who is handling it.
- **Resolution within 14 business days** for most reports. If an investigation needs longer, we tell you that before day 14 and give an updated estimate.
- **Immediate action** for ongoing harassment, threats, or doxxing, ahead of the full investigation.

Reporter identity is shared only with the people investigating. Outcomes follow the [Enforcement Guidelines](CODE_OF_CONDUCT.md#enforcement-guidelines) ladder: correction, warning, temporary ban, permanent ban.

### Out of scope

The following are handled elsewhere, not through a conduct report:

- **Security vulnerabilities**: see [SECURITY.md](SECURITY.md). Do not file a public issue.
- **Technical disagreements**, including rejected pull requests and design decisions you disagree with. Escalate through the process in [GOVERNANCE.md](GOVERNANCE.md#decision-making).
- **Conduct in venues unrelated to NodeWright**, unless it creates a credible safety risk for someone in this community.
- **NVIDIA employment or HR matters**, which go through NVIDIA's internal channels.
