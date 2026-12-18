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


"""Tests for lint-chainsaw-scripts.py.

A lint that only ever passes is indistinguishable from no lint, so every shape
that should be rejected is asserted to be rejected, not merely to not crash.
"""

import contextlib
import importlib.util
import io
import tempfile
import textwrap
import unittest
from pathlib import Path

_spec = importlib.util.spec_from_file_location(
    "lint_chainsaw_scripts", Path(__file__).with_name("lint-chainsaw-scripts.py")
)
lint = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(lint)


def commands(script):
    return lint.split_commands(textwrap.dedent(script))[0]


class SplitCommandsTest(unittest.TestCase):
    def assertCount(self, script, want):
        got = commands(script)
        self.assertEqual(len(got), want, got)

    def test_separators(self):
        self.assertCount("echo a", 1)
        self.assertCount("echo a\necho b", 2)
        self.assertCount("echo a; echo b", 2)
        self.assertCount("echo a\n\n\necho b\n", 2)
        self.assertCount("echo a & echo b", 2)

    def test_lists_and_pipelines_are_one_command(self):
        self.assertCount("a && b", 1)
        self.assertCount("a || true", 1)
        self.assertCount("a | b | c", 1)
        self.assertCount("a &&\n  b", 1)
        self.assertCount("a |\n  b", 1)
        self.assertCount("a 2>&1 | b", 1)
        self.assertCount("a >&2", 1)
        self.assertCount("a &>/dev/null", 1)

    def test_continuation_joins_lines(self):
        self.assertCount("kubectl get pod \\\n  -o yaml", 1)
        self.assertCount("kubectl get pod \\\n  -o yaml\necho b", 2)

    def test_comments_are_not_commands(self):
        self.assertCount("## only a comment\n", 0)
        self.assertCount("# c\necho a # trailing\n# c\n", 1)
        self.assertCount("echo a#b", 1)
        self.assertCount("echo $#", 1)

    def test_quotes_hide_separators(self):
        self.assertCount('echo "a; b\nc"', 1)
        self.assertCount("echo 'a; b\nc'", 1)
        self.assertCount('echo "it\'s; fine"', 1)
        self.assertCount("echo a\\; b", 1)
        self.assertCount('echo "a \\" ; b"', 1)

    def test_substitutions_hide_separators(self):
        self.assertCount("x=$(a; b)\necho $x", 2)
        self.assertCount("x=$(a\nb)", 1)
        self.assertCount('x=$(echo "a)" ; echo b)', 1)
        self.assertCount("x=`a; b`", 1)
        self.assertCount('x="$(a; b)"', 1)
        self.assertCount("x=${y:-a;b}", 1)
        self.assertCount("x=$(( 1 + (2 * 3) ))", 1)

    def test_here_documents(self):
        self.assertCount("cat <<EOF\nline; one\n\nline two\nEOF\necho after", 2)
        self.assertCount("cat <<'EOF' | kubectl apply -f -\na: b\nEOF", 1)
        self.assertCount('cat <<"EOF"\na\nEOF\necho b', 2)
        self.assertCount("cat <<-EOF\n\ta\n\tEOF\necho b", 2)
        self.assertCount("cat <<EOF\necho not-a-command\nEOF", 1)
        self.assertCount("cat <<A; cat <<B\na\nA\nb\nB", 2)
        self.assertCount("cat <<< word\necho b", 2)
        self.assertCount("x=$((1 << 2))\necho b", 2)

    def test_compound_commands_are_one_command(self):
        self.assertCount('if [ -z "$x" ]; then\n  echo a\n  exit 1\nfi', 1)
        self.assertCount("if a; then b; else c; fi\necho d", 2)
        self.assertCount("for i in 1 2 3; do\n  echo $i\n  sleep 1\ndone", 1)
        self.assertCount("while read l; do echo $l; done < file\necho d", 2)
        self.assertCount("until a; do b; done", 1)
        self.assertCount("case $x in\n  a) echo a ;;\n  *) echo b ;;\nesac\necho d", 2)
        self.assertCount("{ a; b; }\necho c", 2)
        self.assertCount("( a; b )\necho c", 2)
        self.assertCount("if a; then\n  if b; then c; fi\nfi\necho d", 2)
        self.assertCount("for i in 1; do\n  x=$(seq 1 2)\ndone\necho d", 2)

    def test_keywords_as_arguments_do_not_change_nesting(self):
        self.assertCount("echo if\necho b", 2)
        self.assertCount("if a; then echo fi; fi\necho b", 2)
        self.assertCount("echo done\necho b", 2)
        self.assertCount('if a; then echo "fi"; fi', 1)

    def test_unterminated_input_does_not_hang(self):
        for script in ("echo 'open", 'echo "open', "echo $(open", "cat <<EOF\nopen", "if a; then", "x=`open"):
            commands(script)


class EnablesErrexitTest(unittest.TestCase):
    def test_accepted(self):
        for cmd in ("set -e", "set -eu", "set -ue", "set -euo pipefail", "set -ex", "set -o errexit", "set -e;"):
            self.assertTrue(lint.enables_errexit(cmd), cmd)

    def test_rejected(self):
        for cmd in ("set +e", "set -x", "set -u", "set -o pipefail", "echo set -e", "setx -e", "set", "pod=$(set -e)"):
            self.assertFalse(lint.enables_errexit(cmd), cmd)


class CheckScriptTest(unittest.TestCase):
    def passes(self, script):
        self.assertIsNone(lint.check_script(textwrap.dedent(script)))

    def fails(self, script):
        self.assertIsNotNone(lint.check_script(textwrap.dedent(script)))

    def test_single_command_needs_no_set_e(self):
        self.passes("../check_node.sh kind-worker 'ls' 'x'")
        self.passes("## a comment\n../check_node.sh kind-worker 'ls' 'x'\n")
        self.passes("a && b || c")
        self.passes("")

    def test_several_commands_without_set_e_fail(self):
        self.fails("../check_node.sh a b\n../check_node.sh c d")
        self.fails("a; b")
        self.fails("dir=/x\n../check_node.sh kind-worker \"ls $dir\" x")
        self.fails("../check_node.sh a b\nset -e\n../check_node.sh c d")
        self.fails("set +e\na\nb")

    def test_leading_set_e_passes(self):
        self.passes("set -e\na\nb")
        self.passes("## why\n## still why\nset -e\n\na\nb")
        self.passes("set -euo pipefail\na\nb")
        self.passes("set -e; a; b")

    def test_opt_out_marker(self):
        self.passes("## chainsaw-lint: non-gating\na\nb")
        self.passes("## clean up\n# chainsaw-lint: non-gating\na\nb")
        self.passes("a\n  ##   chainsaw-lint:   non-gating\nb")

    def test_marker_must_be_a_comment(self):
        self.fails('echo "# chainsaw-lint: non-gating"\nb')
        self.fails("a\nb # not at the start: chainsaw-lint: non-gating")
        self.fails("## chainsaw-lint: gating\na\nb")
        self.fails("## chainsaw-lint: non-gatingly\na\nb")

    def test_message_names_the_remedies(self):
        message = lint.check_script("a\nb")
        self.assertIn("set -e", message)
        self.assertIn("chainsaw-lint: non-gating", message)
        self.assertIn("2 commands", message)


CHAINSAW_HEADER = "apiVersion: chainsaw.kyverno.io/v1alpha1\nkind: Test\nmetadata:\n  name: t\n"


class LintFileTest(unittest.TestCase):
    def lint_text(self, text):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "chainsaw-test.yaml"
            path.write_text(text, encoding="utf-8")
            return lint.lint_file(path)

    def test_reports_the_line_of_the_offending_block(self):
        text = CHAINSAW_HEADER + textwrap.dedent(
            """\
            spec:
              steps:
              - try:
                - script:
                    content: |
                      echo ok
                - script:
                    content: |
                      ../check_node.sh a b
                      ../check_node.sh c d
            """
        )
        problems = self.lint_text(text)
        self.assertEqual([line for line, _ in problems], [12])

    def test_finds_blocks_in_every_phase(self):
        text = CHAINSAW_HEADER + textwrap.dedent(
            """\
            spec:
              steps:
              - try:
                - script:
                    content: |
                      a
                      b
                catch:
                - script:
                    content: |
                      a
                      b
                finally:
                - script:
                    content: |
                      a
                      b
                cleanup:
                - script:
                    content: |
                      a
                      b
            """
        )
        self.assertEqual(len(self.lint_text(text)), 4)

    def test_passing_file(self):
        text = CHAINSAW_HEADER + textwrap.dedent(
            """\
            spec:
              steps:
              - try:
                - script:
                    content: |
                      set -e
                      a
                      b
                - script:
                    content: ../check_node.sh a b
                - script:
                    content: |
                      ## chainsaw-lint: non-gating
                      rm -rf /x || true
                      rm -rf /y || true
            """
        )
        self.assertEqual(self.lint_text(text), [])

    def test_ignores_documents_that_are_not_chainsaw(self):
        text = textwrap.dedent(
            """\
            apiVersion: nodewright.nvidia.com/v1alpha1
            kind: NodeWright
            spec:
              script:
                content: |
                  a
                  b
            """
        )
        self.assertEqual(self.lint_text(text), [])

    def test_lints_every_document_in_a_file(self):
        bad = textwrap.dedent(
            """\
            spec:
              steps:
              - try:
                - script:
                    content: |
                      a
                      b
            """
        )
        self.assertEqual(len(self.lint_text(CHAINSAW_HEADER + bad + "---\n" + CHAINSAW_HEADER + bad)), 2)

    def test_unparseable_yaml_is_reported_not_skipped(self):
        problems = self.lint_text("spec: [unclosed\n")
        self.assertEqual(len(problems), 1)
        self.assertIn("cannot parse YAML", problems[0][1])

    def test_script_without_content_is_ignored(self):
        text = CHAINSAW_HEADER + "spec:\n  steps:\n  - try:\n    - script:\n        timeout: 5s\n"
        self.assertEqual(self.lint_text(text), [])


class MainTest(unittest.TestCase):
    def write(self, tmp, name, body):
        path = Path(tmp) / name
        path.write_text(CHAINSAW_HEADER + body, encoding="utf-8")
        return path

    def test_exit_status_follows_findings(self):
        bad = "spec:\n  steps:\n  - try:\n    - script:\n        content: |\n          a\n          b\n"
        good = "spec:\n  steps:\n  - try:\n    - script:\n        content: a\n"
        quiet = contextlib.ExitStack()
        quiet.enter_context(contextlib.redirect_stdout(io.StringIO()))
        quiet.enter_context(contextlib.redirect_stderr(io.StringIO()))
        with quiet, tempfile.TemporaryDirectory() as tmp:
            self.write(tmp, "good.yaml", good)
            self.assertEqual(lint.main([tmp]), 0)
            self.write(tmp, "nested.yml", bad)
            self.assertEqual(lint.main([tmp]), 1)
            self.assertEqual(lint.main([str(Path(tmp) / "good.yaml")]), 0)


if __name__ == "__main__":
    unittest.main()
