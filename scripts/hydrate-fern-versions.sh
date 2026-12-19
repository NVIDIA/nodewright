#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Materialize the frozen docs content each registered Fern version points at.
#
# fern/versions/vX.Y.Z.yml is committed, but the pages it names live under
# fern/versions/vX.Y.Z-content/ and are NOT — they are extracted from the
# matching chart/vX.Y.Z tag on every build so a released version keeps serving
# the docs as they were when it shipped. Anything that runs the Fern CLI over
# the registry has to call this first or the nav manifest dangles and the CLI
# fails with a bare ENOENT on a path that exists in no commit.
#
# Requires tags to be present: pair with fetch-tags (or fetch-depth: 0) on
# actions/checkout. Run from the repository root. Safe to re-run.

set -euo pipefail

shopt -s nullglob

for version_file in fern/versions/v*.yml; do
	version=$(basename "$version_file" .yml)
	# Registry files are named by the stripped version; the tag they were cut
	# from still carries the chart/ prefix.
	tag="chart/${version}"

	if ! git show-ref --verify --quiet "refs/tags/${tag}"; then
		echo "::error::Tag ${tag} not found — cannot load frozen docs content for ${version}"
		exit 1
	fi

	mkdir -p "fern/versions/${version}-content"
	git archive "refs/tags/${tag}" -- docs/ \
		| tar -x --strip-components=1 -C "fern/versions/${version}-content"

	# Escape {, }, < for MDX — but only outside fenced code blocks and inline code spans
	find "fern/versions/${version}-content" -name '*.md' -print0 | while IFS= read -r -d '' f; do
		awk '
			/^````*/ || /^~~~~*/ { fence = !fence; print; next }
			fence { print; next }
			{
				n = split($0, p, "`")
				out = ""
				for (i = 1; i <= n; i++) {
					if (i % 2 == 1) {
						gsub(/{/, "\\{", p[i])
						gsub(/}/, "\\}", p[i])
						gsub(/</, "\\&lt;", p[i])
					}
					out = out p[i]
					if (i < n) out = out "`"
				}
				print out
			}
		' "$f" > "${f}.tmp" && mv "${f}.tmp" "$f"
	done

	# Links in the frozen pages that point outside docs/ (examples/, agent/,
	# operator/, ...) resolve against the repository, not the published site, so
	# point them at the same path in the chart tag the pages were cut from.
	# Links that stay inside docs/, and anything inside fenced or inline code,
	# are left alone. Runs on freshly extracted pages, so it is idempotent.
	python3 - "fern/versions/${version}-content" "${tag}" <<'PY'
import os, posixpath, re, subprocess, sys

root, tag = sys.argv[1], sys.argv[2]
repo = "https://github.com/NVIDIA/nodewright"
link = re.compile(r"(\]\()(<[^>\n]*>|[^)\s]+)((?:\s+\"[^\"]*\")?\))")
defobj = re.compile(r"^(\s{0,3}\[[^\]]+\]:\s*)(<[^>\n]*>|\S+)(.*)$")
fence = re.compile(r"^\s*(`{3,}|~{3,})")
cache = {}


def repo_url(target, srcdir):
	path, sep, frag = target.partition("#")
	if not path or re.match(r"^[A-Za-z][A-Za-z0-9+.-]*:", path) or path.startswith(("/", "//")):
		return None
	resolved = posixpath.normpath(posixpath.join(srcdir, path))
	if resolved != ".." and not resolved.startswith("../"):
		return None  # stays inside docs/
	repo_path = "" if resolved == ".." else resolved[3:]
	if repo_path not in cache:
		kind = subprocess.run(["git", "cat-file", "-t", f"{tag}:{repo_path}"],
		                      capture_output=True, text=True).stdout.strip()
		cache[repo_path] = kind
	kind = cache[repo_path]
	if kind not in ("blob", "tree"):
		print(f"warning: {tag}:{repo_path} not found; leaving {target} unchanged", file=sys.stderr)
		return None
	return f"{repo}/{kind}/{tag}/{repo_path}{sep}{frag}"


def rewrite_segment(seg, srcdir):
	def sub_link(m):
		dest = m.group(2)
		wrapped = dest.startswith("<") and dest.endswith(">")
		url = repo_url(dest[1:-1] if wrapped else dest, srcdir)
		if url is None:
			return m.group(0)
		return m.group(1) + (f"<{url}>" if wrapped else url) + m.group(3)
	return link.sub(sub_link, seg)


def rewrite_line(line, srcdir):
	# Odd backtick-delimited segments are inline code; leave them untouched.
	parts = line.split("`")
	out = []
	for i, part in enumerate(parts):
		if i % 2 == 0 or i == len(parts) - 1 and line.count("`") % 2 == 1:
			part = rewrite_segment(part, srcdir)
		out.append(part)
	line = "`".join(out)
	m = defobj.match(line.rstrip("\n"))
	if m and "`" not in line:
		dest = m.group(2)
		wrapped = dest.startswith("<") and dest.endswith(">")
		url = repo_url(dest[1:-1] if wrapped else dest, srcdir)
		if url is not None:
			end = "\n" if line.endswith("\n") else ""
			line = m.group(1) + (f"<{url}>" if wrapped else url) + m.group(3) + end
	return line


for dirpath, _, files in os.walk(root):
	for name in files:
		if not name.endswith((".md", ".mdx")):
			continue
		path = os.path.join(dirpath, name)
		srcdir = os.path.relpath(dirpath, root)
		with open(path, encoding="utf-8") as fh:
			lines = fh.readlines()
		open_fence = None
		changed = False
		for i, line in enumerate(lines):
			m = fence.match(line)
			if open_fence is None and m:
				open_fence = m.group(1)[0]
				continue
			if open_fence is not None:
				if m and m.group(1)[0] == open_fence:
					open_fence = None
				continue
			new = rewrite_line(line, srcdir)
			if new != line:
				lines[i] = new
				changed = True
		if changed:
			with open(path, "w", encoding="utf-8") as fh:
				fh.writelines(lines)
PY

	echo "Extracted docs from ${version}"
done
