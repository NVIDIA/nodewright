# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec
DOCKER_CMD ?= docker

# Keep this digest in lockstep with renovate-version in the workflow so local
# and CI validation run the same Renovate build that creates update PRs.
RENOVATE_IMAGE := ghcr.io/renovatebot/renovate:44@sha256:e6b93e709ca64495ab9307350b260064276ee02d15c6886387fd2d42c926623b

# Keep this version in lockstep with the grype that anchore/scan-action pins
# (.github/actions/vuln-gate and vuln-scan-images.yaml), so a local scan agrees
# with the release gate and the scheduled scan.
GRYPE_IMAGE := anchore/grype:v0.118.0@sha256:8a93fc48da96bd6ec5981279d099b69de11541dc68fdf222fb9161f8ff284af7


.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\n\033[1;31mUsage:\033[0m\n  make \033[3;1;36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1;31m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Labels

.PHONY: labels
labels: ## Sync GitHub labels from .github/labels.yml (requires gh CLI with repo write access).
	python3 scripts/sync_labels.py

##@ Build

.PHONY: all
all: build ## Build all components.

.PHONY: build
build: ## Build operator and agent.
	$(MAKE) -C operator build
	$(MAKE) -C agent build

##@ Test

.PHONY: test
test: ## Run tests for operator, agent and tools. Requires AGENT_IMAGE="$(make -s print-chart-agent-image)" -- without it the operator leg fails first and the agent and tools legs never run.
	$(MAKE) -C operator test
	$(MAKE) -C agent test
	$(MAKE) -C tools test

.PHONY: print-chart-agent-image
print-chart-agent-image: ## Print the agent image chart/values.yaml pins, for AGENT_IMAGE.
	@$(MAKE) --no-print-directory -C operator print-chart-agent-image

.PHONY: renovate-config-check
renovate-config-check: ## Validate the Renovate configuration with the pinned runner image.
	$(DOCKER_CMD) run --rm \
		-v "$(CURDIR):/repo:ro" \
		-w /repo \
		$(RENOVATE_IMAGE) \
		renovate-config-validator .github/renovate.json5

##@ Security

.PHONY: vuln-status
vuln-status: ## Show fixable vulnerabilities on main and on each newest release, from code scanning (maintainers: needs repo write access).
	@bash scripts/vuln-status.sh

.PHONY: vuln-scan
vuln-scan: ## Scan IMAGE (and PLATFORM, for an index) with the release gate's settings, printing the findings locally.
	@test -n "$(IMAGE)" || { echo "Error: IMAGE is not set, for example IMAGE=ghcr.io/nvidia/nodewright/operator:v0.21.0-linux-amd64" >&2; exit 1; }
	$(DOCKER_CMD) run --rm \
		-v "$(CURDIR):/repo:ro" \
		-w /repo \
		$(if $(PLATFORM),-e GRYPE_PLATFORM=$(PLATFORM)) \
		$(GRYPE_IMAGE) \
		"$(IMAGE)" --config .grype.yaml --vex .openvex.json --only-fixed --fail-on high

##@ Formatting

LICENSE_HOLDER ?= NVIDIA CORPORATION & AFFILIATES
LICENSE_TEMPLATE ?= scripts/license-header.tmpl
ADDLICENSE ?= $(CURDIR)/operator/bin/addlicense
license_files = git ls-files -- '*.go' '*.py' '*.sh' '*.yaml' '*.yml' 'Dockerfile' '*.Dockerfile' \
	| grep -vE '^(operator|agent|chart)/'

.PHONY: fmt
fmt: ## Run formatters for operator, agent and tools.
	$(MAKE) -C operator fmt
	$(MAKE) -C agent fmt
	$(MAKE) -C tools fmt

.PHONY: license-fmt
license-fmt: ## Run license header formatting for all code.
	$(MAKE) -C operator license-fmt
	$(license_files) | xargs $(ADDLICENSE) -c "$(LICENSE_HOLDER)" -f $(LICENSE_TEMPLATE)
	$(MAKE) -C agent license-fmt

.PHONY: license-header-check
license-header-check: ## Check license headers for all code.
	$(MAKE) -C operator license-header-check
	$(license_files) | xargs $(ADDLICENSE) -check -c "$(LICENSE_HOLDER)" -f $(LICENSE_TEMPLATE)
	@wrong=$$($(license_files) | while read -r f; do \
		grep -qE '^.{1,2} Code generated .* DO NOT EDIT\.$$' "$$f" && continue; \
		head -20 "$$f" | grep -q 'SPDX-License-Identifier: Apache-2.0' || echo "  $$f"; \
	done); \
	if [ -n "$$wrong" ]; then \
		echo "ERROR: header present but not Apache-2.0:"; echo "$$wrong"; exit 1; \
	fi
	$(MAKE) -C agent license-header-check

##@ Docs

# The version is pinned in fern/fern.config.json, which CI installs from too. It
# is part of the install path, so a bump installs the new one.
FERN_VERSION := $(shell sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' fern/fern.config.json)
FERN_INSTALL := fern-cli-$(FERN_VERSION)

.PHONY: fern
fern: ## Download the Fern CLI to bin/ if necessary (requires Node.js).
	@command -v npm >/dev/null || { echo "ERROR: Node.js is required: https://nodejs.org"; exit 1; }
	@test -x bin/$(FERN_INSTALL)/node_modules/.bin/fern || \
		npm install --no-audit --no-fund --prefix "bin/$(FERN_INSTALL)" "fern-api@$(FERN_VERSION)"
	@ln -sfn "$(FERN_INSTALL)/node_modules/.bin/fern" bin/fern

.PHONY: docs-preview
docs-preview: fern ## Preview the docs site on localhost from the working copy of docs/.
	@bash scripts/docs-site.sh preview

.PHONY: docs-check
docs-check: fern ## Check that the docs site builds from the working copy of docs/.
	@bash scripts/docs-site.sh check

.PHONY: diagrams
diagrams: ## Regenerate the architecture diagram PNGs from docs/architecture/images/src.
	@bash docs/architecture/images/src/generate.sh

##@ Licenses

.PHONY: notices
notices: ## Regenerate operator/, agent/, and root THIRD_PARTY_NOTICES.md files.
	$(MAKE) -C operator go-licenses
	$(MAKE) -C agent go-licenses
	@python3 scripts/generate-notices.py all

.PHONY: notices-operator
notices-operator: ## Regenerate only operator/THIRD_PARTY_NOTICES.md.
	$(MAKE) -C operator go-licenses
	@python3 scripts/generate-notices.py operator

.PHONY: notices-agent
notices-agent: ## Regenerate only agent/THIRD_PARTY_NOTICES.md.
	$(MAKE) -C agent go-licenses
	@python3 scripts/generate-notices.py agent

.PHONY: notices-rollup
notices-rollup: ## Regenerate only the root THIRD_PARTY_NOTICES.md from component files.
	@python3 scripts/generate-notices.py rollup

.PHONY: notices-check
notices-check: notices ## Fail if the committed THIRD_PARTY_NOTICES.md files are stale.
	@git diff --exit-code -- THIRD_PARTY_NOTICES.md operator/THIRD_PARTY_NOTICES.md agent/THIRD_PARTY_NOTICES.md \
		|| { echo "ERROR: THIRD_PARTY_NOTICES.md is out of date. Run 'make notices' and commit the result."; exit 1; }

# chart/ carries regular-file copies rather than symlinks because a symlink
# dangles when chart/ is used on its own (git archive, vendoring), and helm
# then refuses to load the chart.
.PHONY: chart-license-check
chart-license-check: ## Fail if chart/LICENSE or chart/NOTICE differs from the root file.
	@for f in LICENSE NOTICE; do \
		[ ! -L "chart/$$f" ] || { echo "ERROR: chart/$$f must be a regular file, not a symlink."; exit 1; }; \
		cmp -s "$$f" "chart/$$f" \
			|| { echo "ERROR: chart/$$f differs from $$f. Edit the root file and run 'cp $$f chart/$$f'."; exit 1; }; \
	done

##@ Agent rules

.PHONY: agent-rules-index
agent-rules-index: ## Regenerate the area index in .claude/CLAUDE.md from the rule files in .claude/rules/.
	cd tools && go run ./cmd/agentrules index -root ..

.PHONY: agent-rules-check
agent-rules-check: ## Fail if a rule in .claude/rules/ is malformed or the .claude/CLAUDE.md index is stale or over its size limit.
	cd tools && go run ./cmd/agentrules check -root ..

.PHONY: notices-test
notices-test: ## Run the unit tests for the notices generator's license completeness gate.
	@python3 scripts/generate-notices_test.py

.PHONY: archived-links-test
archived-links-test: ## Run the unit tests for the archived Fern docs link rewriter.
	@python3 scripts/rewrite-archived-links_test.py

##@ Chainsaw tests

YQ ?= $(CURDIR)/operator/bin/yq
# Chainsaw runs a script op as `sh -c` unless told otherwise, which gates the op on its last command
# only. Prints the line of every script op under `try:` whose shellArgs do not turn on errexit.
chainsaw_scripts_without_errexit = '.spec.steps[].try[] | select(has("script")) | select(((.script.shellArgs // []) | map(select(test("^-[A-Za-z]*e"))) | length) == 0) | .script | key | line'

.PHONY: chainsaw-script-lint
chainsaw-script-lint: ## Fail if a script op under try: in k8s-tests/operator-agent does not run with errexit.
	@$(MAKE) -C operator --no-print-directory yq >/dev/null
	@status=0; \
	files=$$(find k8s-tests/operator-agent -name chainsaw-test.yaml | sort); \
	[ -n "$$files" ] || { echo "chainsaw-script-lint: no chainsaw-test.yaml under k8s-tests/operator-agent"; exit 1; }; \
	for f in $$files; do \
		lines=$$($(YQ) $(chainsaw_scripts_without_errexit) "$$f") || exit 1; \
		for line in $$lines; do \
			echo "$$f:$$line: script op has no -e in shellArgs; add shell: bash and shellArgs: *errexit"; \
			status=1; \
		done; \
	done; \
	exit $$status

##@ Changelog

# Changelogs are generated from git history by scripts/gen-changelog.sh, which
# takes release boundaries from `git tag` (a single `git-cliff --include-path`
# call drops most release sections in this monorepo). CHANGELOG.md is machine-
# owned; hand-authored notes live in the sibling RELEASE_NOTES.md.

.PHONY: changelog
changelog: ## Regenerate a CHANGELOG.md from git history. Interactive: prompts for component + action (regenerate or cut a release). Machine-owned; do not hand-edit.
	@bash scripts/gen-changelog.sh

.PHONY: release-tag
release-tag: ## Interactively cut a release tag: prompts for component + bump (+ optional RC), creates the tag, and optionally pushes it (push triggers the CI release).
	@bash scripts/release-tag.sh

##@ Clean

.PHONY: clean
clean: ## Clean build artifacts for operator and agent.
	$(MAKE) -C operator clean
	$(MAKE) -C agent clean
