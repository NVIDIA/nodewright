#!/usr/bin/env python3

# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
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


"""Point links in frozen Fern version pages that leave docs/ at the chart tag.

Usage: rewrite-archived-links.py <content-root> <tag>

Frozen version pages under fern/versions/vX.Y.Z-content/ are extracted from
docs/ at each chart/vX.Y.Z tag by scripts/hydrate-fern-versions.sh. Relative
links in those pages that leave docs/ (examples/, agent/, operator/, ...)
resolve against the repository, not the published site, so they are rewritten
to the same path on GitHub at the matching chart tag. Links that stay inside
docs/, and anything inside fenced code blocks or inline code spans, are left
alone. The pages are freshly extracted on every hydration, so re-running gives
the same result.
"""

import os
import posixpath
import re
import subprocess
import sys
from urllib.parse import quote, unquote

REPO = "https://github.com/NVIDIA/nodewright"

# A destination is either <...>, the &lt;...> form the MDX escape pass
# turns <...> into, or a bare run without spaces.
DEST = r"(<[^>\n]*>|&lt;(?:(?!&gt;)[^)>\n])*>|[^)\s]+)"
# An optional link title is "...", '...' or (...), kept as written.
TITLE = r"(?:\s+(?:\"[^\"\n]*\"|'[^'\n]*'|\([^()\n]*\)))?"
LINK = re.compile(r"(\]\()" + DEST + r"(" + TITLE + r"\))")
DEFOBJ = re.compile(r"^(\s{0,3}\[[^\]]+\]:\s*)" + DEST + r"(.*)$")
FENCE_OPEN = re.compile(r"^\s*(?:`{3,}|~{3,})")
BACKTICK_RUN = re.compile(r"`+")


class Rewriter:
    def __init__(self, tag, kind_of=None):
        self.tag = tag
        self.kind_of = kind_of or self.git_kind
        self.cache = {}

    def git_kind(self, repo_path):
        return subprocess.run(
            ["git", "cat-file", "-t", f"{self.tag}:{repo_path}"],
            capture_output=True, text=True,
        ).stdout.strip()

    def repo_url(self, target, srcdir):
        path, sep, frag = target.partition("#")
        if not path or re.match(r"^[A-Za-z][A-Za-z0-9+.-]*:", path) or path.startswith(("/", "//")):
            return None
        # Percent-encoded destinations such as my%20file.yaml name the decoded
        # repository path.
        resolved = posixpath.normpath(posixpath.join(srcdir, unquote(path)))
        if resolved != ".." and not resolved.startswith("../"):
            return None  # stays inside docs/
        repo_path = "" if resolved == ".." else resolved[3:]
        if repo_path not in self.cache:
            self.cache[repo_path] = self.kind_of(repo_path)
        kind = self.cache[repo_path]
        if kind not in ("blob", "tree"):
            print(f"warning: {self.tag}:{repo_path} not found; leaving {target} unchanged", file=sys.stderr)
            return None
        # Keep the emitted URL a valid link destination, e.g. spaces as %20.
        return f"{REPO}/{kind}/{self.tag}/{quote(repo_path, safe='/')}{sep}{frag}"

    def rewrite_dest(self, dest, srcdir):
        """Return the replacement destination, or None to leave dest unchanged."""
        if dest.startswith("<") and dest.endswith(">"):
            url = self.repo_url(dest[1:-1], srcdir)
            return None if url is None else f"<{url}>"
        if dest.startswith("&lt;") and dest.endswith(">"):
            # The escape pass replaced the opening < with &lt;; drop the
            # delimiters so the result is a plain, valid destination.
            url = self.repo_url(dest[4:-1], srcdir)
            return url
        return self.repo_url(dest, srcdir)

    def rewrite_segment(self, seg, srcdir):
        def sub_link(m):
            new = self.rewrite_dest(m.group(2), srcdir)
            if new is None:
                return m.group(0)
            return m.group(1) + new + m.group(3)
        return LINK.sub(sub_link, seg)

    def rewrite_line(self, line, srcdir, spans):
        """Rewrite the parts of line outside the code spans listed in spans.

        spans holds (start, end) offsets of code spans on this line, including
        spans that continue from or onto neighbouring lines.
        """
        out = []
        pos = 0
        for start, end in spans + [(len(line), len(line))]:
            out.append(self.rewrite_segment(line[pos:start], srcdir))
            out.append(line[start:end])
            pos = end
        line = "".join(out)
        m = DEFOBJ.match(line.rstrip("\n"))
        if m and not spans and "`" not in line:
            new = self.rewrite_dest(m.group(2), srcdir)
            if new is not None:
                end = "\n" if line.endswith("\n") else ""
                line = m.group(1) + new + m.group(3) + end
        return line


def fence_open(line):
    m = FENCE_OPEN.match(line)
    if not m:
        return None
    run = m.group(0).strip()
    # A backtick fence's info string may not contain backticks.
    if run[0] == "`" and "`" in line[m.end():]:
        return None
    return run[0], len(run)


def fence_closes(line, fence):
    char, length = fence
    m = re.match(r"^\s*(`+|~+)[ \t]*\r?\n?$", line)
    if not m:
        return False
    run = m.group(1)
    return run[0] == char and len(run) >= length


def escaped(line, pos):
    """True if the character at pos is escaped by an odd run of backslashes."""
    n = 0
    while pos - n - 1 >= 0 and line[pos - n - 1] == "\\":
        n += 1
    return n % 2 == 1


def code_spans(lines):
    """Map line index to code-span (start, end) offsets within that line.

    A code span opens with a backtick run and closes at the next run of the
    same length, possibly on a later line. Following CommonMark, a span does
    not continue past a blank line. A run with no matching closer is literal.
    A backslash escapes the backtick after it, so an escaped backtick cannot
    open a span; the rest of its run, if any, still can. Inside a span
    backslashes are literal, so any run of the same length closes it.
    """
    spans = {i: [] for i in range(len(lines))}
    runs = []  # (line, start, end) of each backtick run
    for i, line in enumerate(lines):
        for m in BACKTICK_RUN.finditer(line):
            runs.append((i, m.start(), m.end()))

    def can_open(k):
        li, start, end = runs[k]
        if not escaped(lines[li], start):
            return start
        # The first backtick is escaped and literal; a longer run can still
        # open a span with its remaining backticks.
        return start + 1 if end - start > 1 else None

    k = 0
    while k < len(runs):
        li, _, end = runs[k]
        start = can_open(k)
        if start is None:
            k += 1
            continue
        length = end - start
        closer = None
        for j in range(k + 1, len(runs)):
            lj, s2, e2 = runs[j]
            if any(lines[x].strip() == "" for x in range(li + 1, lj + 1)) and lj > li:
                break
            if e2 - s2 == length:
                closer = j
                break
        if closer is None:
            k += 1
            continue
        lj, s2, e2 = runs[closer]
        if lj == li:
            spans[li].append((start, e2))
        else:
            spans[li].append((start, len(lines[li])))
            for x in range(li + 1, lj):
                spans[x].append((0, len(lines[x])))
            spans[lj].append((0, e2))
        k = closer + 1
    return spans


def rewrite_text(text, srcdir, rewriter):
    lines = text.splitlines(keepends=True)
    # Split into fenced and unfenced regions; code spans are matched within
    # each unfenced region only.
    out = []
    region = []
    fence = None

    def flush():
        spans = code_spans(region)
        for i, line in enumerate(region):
            out.append(rewriter.rewrite_line(line, srcdir, spans[i]))

    for line in lines:
        if fence is None:
            opened = fence_open(line)
            if opened:
                flush()
                region = []
                fence = opened
                out.append(line)
                continue
            region.append(line)
        else:
            out.append(line)
            if fence_closes(line, fence):
                fence = None
    flush()
    return "".join(out)


def rewrite_tree(root, tag):
    rewriter = Rewriter(tag)
    for dirpath, _, files in os.walk(root):
        for name in files:
            if not name.endswith((".md", ".mdx")):
                continue
            path = os.path.join(dirpath, name)
            srcdir = os.path.relpath(dirpath, root)
            with open(path, encoding="utf-8") as fh:
                text = fh.read()
            new = rewrite_text(text, srcdir, rewriter)
            if new != text:
                with open(path, "w", encoding="utf-8") as fh:
                    fh.write(new)


def main(argv):
    if len(argv) != 3:
        print(f"usage: {argv[0]} <content-root> <tag>", file=sys.stderr)
        return 2
    rewrite_tree(argv[1], argv[2])
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
