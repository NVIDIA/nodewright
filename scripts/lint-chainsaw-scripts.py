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


"""Fail a chainsaw script block that runs several commands without `set -e`.

Chainsaw runs `script.content` as `sh -c`, so the step takes the exit status of
the last command only. In a block with several commands, every command above
the last one can fail without failing the test. A block passes when it has a
single command, when its first command is `set -e` (or any `set` that turns
errexit on), or when it carries the opt-out marker

    # chainsaw-lint: non-gating

for blocks that are deliberately best-effort, such as cleanup.

Usage: lint-chainsaw-scripts.py [PATH ...]

Each PATH is a YAML file or a directory searched recursively. With no PATH the
default roots below are scanned.
"""

import re
import sys
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parent.parent
DEFAULT_ROOTS = [REPO_ROOT / "k8s-tests" / "operator-agent"]

CHAINSAW_API_GROUP = "chainsaw.kyverno.io/"
OPT_OUT_MARKER = re.compile(r"^#+\s*chainsaw-lint:\s*non-gating\b")

OPENERS = {"if", "case", "for", "while", "until", "select"}
CLOSERS = {"fi", "esac", "done"}
# Words after which the next word is again in command position.
COMMAND_STARTERS = {"then", "else", "elif", "do", "!", "time"}
OPERATOR_CHARS = set(";&|()<>")


class ShellScanner:
    """Splits a shell script into its top-level commands.

    This is not a shell parser. It understands exactly what a test script
    needs: quoting, `$(...)`, backticks, comments, line continuations, here
    documents, `&&` / `||` / `|` lists, and the compound commands
    (`if`, `for`, `while`, `until`, `case`, `{ }`, `( )`) that make several
    lines a single command.
    """

    def __init__(self, text):
        self.text = text
        self.n = len(text)
        self.i = 0
        self.statements = []
        self.comments = []
        self.heredocs = []
        self.cur = []
        self.depth = 0
        self.at_command = True
        self.pending_operator = False

    def run(self):
        while self.i < self.n:
            self.step()
        self.flush()
        return self.statements, self.comments

    def flush(self):
        text = "".join(self.cur).strip()
        if text:
            self.statements.append(text)
        self.cur = []
        self.at_command = True
        self.pending_operator = False

    def step(self):
        c = self.text[self.i]
        if c == "\n":
            self.newline()
        elif c in " \t":
            self.cur.append(c)
            self.i += 1
        elif c == "\\" and self.text.startswith("\\\n", self.i):
            self.i += 2
        elif c == "#":
            self.comment()
        elif c == ";":
            self.semicolon()
        elif c in "&|":
            self.list_operator(c)
        elif c == "(" and self.at_command:
            self.subshell()
        elif c in "<>":
            self.redirect(c)
        else:
            self.word()

    def newline(self):
        self.i += 1
        if self.heredocs:
            self.consume_heredocs()
        if self.depth > 0 or self.pending_operator:
            self.cur.append("\n")
            self.at_command = True
            return
        self.flush()

    def semicolon(self):
        double = self.text.startswith(";;", self.i)
        self.i += 2 if double else 1
        if self.depth > 0:
            self.cur.append(";;" if double else ";")
            self.at_command = True
            return
        self.flush()

    def list_operator(self, c):
        two = self.text[self.i : self.i + 2]
        if two == "&>" or (c == "&" and self.cur and self.cur[-1] in ("<", ">")):
            # `&>file` and the `&` of `2>&1` redirect; they do not end a command.
            width = len(two) if two == "&>" else 1
            self.cur.append(self.text[self.i : self.i + width])
            self.i += width
        elif two in ("&&", "||") or c == "|":
            width = 2 if two in ("&&", "||") else 1
            self.cur.append(self.text[self.i : self.i + width])
            self.i += width
            self.at_command = True
            self.pending_operator = True
        else:
            # A lone `&` backgrounds the command, which ends it.
            self.i += 1
            if self.depth > 0:
                self.cur.append("&")
                self.at_command = True
            else:
                self.flush()

    def comment(self):
        prev = self.text[self.i - 1] if self.i else "\n"
        if prev not in " \t\n;&|(":
            self.word()
            return
        end = self.text.find("\n", self.i)
        end = self.n if end == -1 else end
        self.comments.append(self.text[self.i : end].strip())
        self.i = end

    def subshell(self):
        end = self.skip_parens(self.i + 1)
        self.cur.append(self.text[self.i : end])
        self.i = end
        self.at_command = False

    def redirect(self, c):
        if self.text.startswith("<<<", self.i):
            self.cur.append("<<<")
            self.i += 3
            return
        if c == "<" and self.text.startswith("<<", self.i):
            self.i += 2
            strip_tabs = self.text.startswith("-", self.i)
            if strip_tabs:
                self.i += 1
            while self.i < self.n and self.text[self.i] in " \t":
                self.i += 1
            delim, self.i = self.read_word(self.i)
            self.heredocs.append((re.sub(r"['\"\\]", "", delim), strip_tabs))
            self.cur.append("<<" + delim)
            return
        self.cur.append(c)
        self.i += 1
        self.at_command = False

    def consume_heredocs(self):
        for delim, strip_tabs in self.heredocs:
            while self.i < self.n:
                end = self.text.find("\n", self.i)
                end = self.n if end == -1 else end
                line = self.text[self.i : end]
                self.i = min(end + 1, self.n)
                if (line.lstrip("\t") if strip_tabs else line) == delim:
                    break
        self.heredocs = []

    def word(self):
        raw, end = self.read_word(self.i)
        if end == self.i:
            self.cur.append(self.text[self.i])
            self.i += 1
            return
        self.i = end
        self.cur.append(raw)
        if self.at_command and not self.is_quoted(raw):
            self.keyword(raw)
        else:
            self.at_command = False
        self.pending_operator = False

    @staticmethod
    def is_quoted(raw):
        return any(ch in raw for ch in "'\"\\$`")

    def keyword(self, w):
        if w in OPENERS:
            self.depth += 1
            self.at_command = True
        elif w in CLOSERS:
            self.depth = max(0, self.depth - 1)
            self.at_command = False
        elif w == "{":
            self.depth += 1
            self.at_command = True
        elif w == "}":
            self.depth = max(0, self.depth - 1)
            self.at_command = False
        elif w in COMMAND_STARTERS:
            self.at_command = True
        else:
            self.at_command = False

    def read_word(self, i):
        """Read one shell word starting at i, honouring quotes and expansions.

        Returns the word with quotes kept, and the index just past it.
        """
        start = i
        while i < self.n:
            c = self.text[i]
            if c in " \t\n" or c in OPERATOR_CHARS:
                break
            if c == "\\":
                i += 2
            elif c == "'":
                i = self.skip_single(i)
            elif c == '"':
                i = self.skip_double(i)
            elif c == "`":
                i = self.skip_backtick(i)
            elif c == "$" and self.text.startswith("$(", i):
                i = self.skip_parens(i + 2)
            elif c == "$" and self.text.startswith("${", i):
                i = self.skip_braces(i + 2)
            else:
                i += 1
        return self.text[start:min(i, self.n)], min(i, self.n)

    def skip_single(self, i):
        end = self.text.find("'", i + 1)
        return self.n if end == -1 else end + 1

    def skip_double(self, i):
        i += 1
        while i < self.n:
            c = self.text[i]
            if c == "\\":
                i += 2
            elif c == '"':
                return i + 1
            elif c == "`":
                i = self.skip_backtick(i)
            elif c == "$" and self.text.startswith("$(", i):
                i = self.skip_parens(i + 2)
            elif c == "$" and self.text.startswith("${", i):
                i = self.skip_braces(i + 2)
            else:
                i += 1
        return self.n

    def skip_backtick(self, i):
        i += 1
        while i < self.n:
            if self.text[i] == "\\":
                i += 2
            elif self.text[i] == "`":
                return i + 1
            else:
                i += 1
        return self.n

    def skip_parens(self, i):
        """Return the index just past the ')' matching an already-consumed '('."""
        depth = 1
        while i < self.n:
            c = self.text[i]
            if c == "\\":
                i += 2
            elif c == "'":
                i = self.skip_single(i)
            elif c == '"':
                i = self.skip_double(i)
            elif c == "`":
                i = self.skip_backtick(i)
            elif c == "(":
                depth += 1
                i += 1
            elif c == ")":
                depth -= 1
                i += 1
                if depth == 0:
                    return i
            else:
                i += 1
        return self.n

    def skip_braces(self, i):
        depth = 1
        while i < self.n:
            c = self.text[i]
            if c == "\\":
                i += 2
            elif c == "'":
                i = self.skip_single(i)
            elif c == '"':
                i = self.skip_double(i)
            elif c == "{":
                depth += 1
                i += 1
            elif c == "}":
                depth -= 1
                i += 1
                if depth == 0:
                    return i
            else:
                i += 1
        return self.n


def split_commands(script):
    """Return (commands, comments) for a shell script."""
    return ShellScanner(script).run()


def enables_errexit(command):
    """Report whether a command is a `set` that turns errexit on."""
    words = command.replace(";", " ").split()
    if not words or words[0] != "set":
        return False
    args = words[1:]
    for idx, arg in enumerate(args):
        if re.fullmatch(r"-[A-Za-z]*e[A-Za-z]*", arg):
            return True
        if arg == "-o" and idx + 1 < len(args) and args[idx + 1] == "errexit":
            return True
    return False


def check_script(script):
    """Return a problem description for a script block, or None when it passes."""
    commands, comments = split_commands(script)
    if len(commands) < 2:
        return None
    if any(OPT_OUT_MARKER.match(c) for c in comments):
        return None
    if enables_errexit(commands[0]):
        return None
    return (
        f"{len(commands)} commands and no leading `set -e`; chainsaw reports only the last "
        "one's exit status. Start the block with `set -e`, or mark a deliberately best-effort "
        "block with `# chainsaw-lint: non-gating`"
    )


def mapping_value(node, key):
    for k, v in node.value:
        if isinstance(k, yaml.ScalarNode) and k.value == key:
            return v
    return None


def script_blocks(node):
    """Yield (line, content) for every `script: {content: ...}` below node."""
    if isinstance(node, yaml.MappingNode):
        for key, value in node.value:
            if (
                isinstance(key, yaml.ScalarNode)
                and key.value == "script"
                and isinstance(value, yaml.MappingNode)
            ):
                content = mapping_value(value, "content")
                if isinstance(content, yaml.ScalarNode):
                    yield content.start_mark.line + 1, content.value
            yield from script_blocks(value)
    elif isinstance(node, yaml.SequenceNode):
        for item in node.value:
            yield from script_blocks(item)


def is_chainsaw_document(root):
    if not isinstance(root, yaml.MappingNode):
        return False
    api = mapping_value(root, "apiVersion")
    return isinstance(api, yaml.ScalarNode) and api.value.startswith(CHAINSAW_API_GROUP)


def lint_file(path):
    """Return a list of (line, message) problems found in one YAML file."""
    problems = []
    with open(path, encoding="utf-8") as f:
        try:
            documents = list(yaml.compose_all(f, Loader=yaml.SafeLoader))
        except yaml.YAMLError as err:
            return [(1, f"cannot parse YAML: {err}")]
    for root in documents:
        if not is_chainsaw_document(root):
            continue
        for line, content in script_blocks(root):
            problem = check_script(content)
            if problem:
                problems.append((line, problem))
    return problems


def yaml_files(paths):
    for p in paths:
        p = Path(p)
        if p.is_dir():
            yield from sorted(f for f in p.rglob("*") if f.suffix in (".yaml", ".yml") and f.is_file())
        else:
            yield p


def main(argv):
    paths = argv or DEFAULT_ROOTS
    failed = 0
    for f in yaml_files(paths):
        for line, message in lint_file(f):
            try:
                shown = f.resolve().relative_to(REPO_ROOT)
            except ValueError:
                shown = f
            print(f"{shown}:{line}: {message}")
            failed += 1
    if failed:
        print(f"\n{failed} chainsaw script block(s) would hide a failing command.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
