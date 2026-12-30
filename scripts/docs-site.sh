#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Build the docs site from the working copy of docs/. No Fern token is needed.
#
#   preview  serve it on localhost; extra arguments go to `fern docs dev`
#   check    fail if the config or any page does not compile; list broken links
#
# fern/docs.yml registers only released versions, whose pages come from their
# chart tags. This drops them in a temporary copy, so docs/ is used as it is on
# disk.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
root=$PWD
fern=$root/bin/fern
mode=${1:?usage: docs-site.sh preview|check}
shift

site=$(mktemp -d)
trap 'rm -rf "$site"' EXIT

cp -R fern "$site/fern"
ln -s "$root/docs" "$site/docs"
awk '/^    versions:/ { skip = 1; next } !/^     / { skip = 0 } !skip' \
	fern/docs.yml > "$site/fern/docs.yml"

cd "$site/fern"
case $mode in
	preview)
		"$fern" docs dev "$@"
		;;
	check)
		"$fern" check
		"$fern" docs md check
		# Not --strict: pages link to files outside docs/, which work on GitHub
		# but not on the site.
		"$fern" docs broken-links
		;;
	*)
		echo "unknown mode: $mode" >&2
		exit 2
		;;
esac
