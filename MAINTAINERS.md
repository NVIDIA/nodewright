<!--
  SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
  SPDX-License-Identifier: Apache-2.0
-->

# Maintainers

This document lists the maintainers of the NodeWright project (formerly Skyhook). Project decision-making, tie-breaking, and the maintainer add/remove and emeritus processes are documented in [GOVERNANCE.md](GOVERNANCE.md). Path-level review ownership is defined in [`.github/CODEOWNERS`](.github/CODEOWNERS).

## Current Maintainers

Lead maintainer first, then sorted by GitHub handle.

| GitHub | Name |
|---|---|
| [@lockwobr](https://github.com/lockwobr) | Brian Lockwood (**lead maintainer**) |
| [@ayuskauskas](https://github.com/ayuskauskas) | Alex Yuskauskas |
| [@rice-riley](https://github.com/rice-riley) | Riley Rice |

The lead maintainer holds the casting vote on tied maintainer votes and has no additional day-to-day authority. See [Tie-Breaking](GOVERNANCE.md#tie-breaking).

## Maintainer Responsibilities

Maintainers are responsible for:

- Reviewing and merging pull requests
- Triaging issues
- Ensuring code quality and test coverage
- Making release decisions across the independently versioned components (operator, CLI, agent, chart)
- Keeping `docs/` accurate as behavior changes
- Upholding the [Code of Conduct](CODE_OF_CONDUCT.md)

## Reviewing Pull Requests

GitHub requests review from the [`@NVIDIA/nodewright-maintainer`](https://github.com/orgs/NVIDIA/teams/nodewright-maintainer) team on every pull request. That means the pull request needs a maintainer, not that anyone has picked it up. A maintainer's own name under **Reviewers** is what says someone has.

- **Add yourself as a reviewer before you start.** Use the **Reviewers** menu on the pull request, or `gh pr edit <number> --add-reviewer <your-handle>`. Do this when an agent reviews for you, too.
- **Pick one nobody has claimed.** If another maintainer is already listed, review a different pull request first. This is a loose lock, not a strict one: it avoids duplicate work, and it never stops you from commenting or reviewing when you have something to add.
- **Ask for more eyes when a change needs them.** Request the specific maintainers you want, and say in a comment what you want them to look at. Good candidates are a change to a public contract, an architecture decision, a risky change to the node lifecycle, or code another maintainer knows better. GitHub only requires one approval, so hold the merge until they have answered.
- **Let go if you can't get to it.** Remove yourself so someone else can pick it up.

## Changes to This List

Maintainers are added and removed through the process in [GOVERNANCE.md](GOVERNANCE.md#adding-and-removing-maintainers). A change lands in this file, and the same person is added to or removed from the [`@NVIDIA/nodewright-maintainer`](https://github.com/orgs/NVIDIA/teams/nodewright-maintainer) team when it merges. [`.github/CODEOWNERS`](.github/CODEOWNERS) names the team, so it does not change.

## Emeritus Maintainers

Maintainers who are no longer actively maintaining the project. A maintainer moves here on request, or involuntarily after six months of inactivity by a two-thirds supermajority of non-emeritus maintainers. Inactivity alone does not move anyone automatically; the vote is required. Emeritus maintainers are welcomed back through the normal onboarding process. See [Emeritus](GOVERNANCE.md#emeritus).

| GitHub | Name |
|---|---|
| [@mskalka](https://github.com/mskalka) | Michael Skalka |
