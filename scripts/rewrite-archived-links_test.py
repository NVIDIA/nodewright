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

"""Tests for the archived-docs link rewriter in rewrite-archived-links.py.

Each case asserts the exact rewritten text, so a link that should stay as it
is (inside code, inside docs/) is checked to be unchanged, not just that the
rewriter did not crash.
"""

import importlib.util
import unittest
from pathlib import Path

_spec = importlib.util.spec_from_file_location(
    "rewrite_archived_links", Path(__file__).with_name("rewrite-archived-links.py")
)
rewrite_archived_links = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(rewrite_archived_links)

TAG = "chart/v1.2.3"
BASE = "https://github.com/NVIDIA/nodewright"
BT = chr(96)

# Paths that exist at the tag, as git cat-file -t would report them.
KINDS = {
    "examples/simple/scr.yaml": "blob",
    "examples/my file.yaml": "blob",
    "examples": "tree",
    "agent/README.md": "blob",
}


def kind_of(repo_path):
    return KINDS.get(repo_path, "")


def blob(path, frag=""):
    return f"{BASE}/blob/{TAG}/{path}{frag}"


def tree(path):
    return f"{BASE}/tree/{TAG}/{path}"


class RewriteTest(unittest.TestCase):
    def rewrite(self, text, srcdir="."):
        rewriter = rewrite_archived_links.Rewriter(TAG, kind_of)
        return rewrite_archived_links.rewrite_text(text, srcdir, rewriter)

    def assertRewritten(self, text, expected, srcdir="."):
        self.assertEqual(self.rewrite(text, srcdir), expected)

    # Plain links and links that must stay as they are.

    def test_link_outside_docs_points_at_blob_in_tag(self):
        self.assertRewritten(
            "See [scr](../examples/simple/scr.yaml).\n",
            f"See [scr]({blob('examples/simple/scr.yaml')}).\n",
        )

    def test_link_to_directory_uses_tree(self):
        self.assertRewritten("[examples](../examples)\n", f"[examples]({tree('examples')})\n")

    def test_fragment_is_kept(self):
        self.assertRewritten(
            "[scr](../examples/simple/scr.yaml#top)\n",
            f"[scr]({blob('examples/simple/scr.yaml', '#top')})\n",
        )

    def test_link_from_subdirectory_resolves_against_its_directory(self):
        self.assertRewritten(
            "[agent](../../agent/README.md)\n",
            f"[agent]({blob('agent/README.md')})\n",
            srcdir="user-guide",
        )

    def test_link_inside_docs_is_unchanged(self):
        text = "[policy](../user-guide/deployment-policy.md) [here](./index.md)\n"
        self.assertRewritten(text, text, srcdir="user-guide")

    def test_absolute_and_external_links_are_unchanged(self):
        text = "[a](https://example.com/x) [b](/docs/y) [c](#anchor) [d](mailto:x@example.com)\n"
        self.assertRewritten(text, text)

    def test_link_with_title_keeps_title(self):
        self.assertRewritten(
            '[scr](../examples/simple/scr.yaml "Example")\n',
            f'[scr]({blob("examples/simple/scr.yaml")} "Example")\n',
        )

    def test_missing_target_is_left_unchanged(self):
        text = "[gone](../examples/does-not-exist.yaml)\n"
        self.assertRewritten(text, text)

    def test_reference_definition_outside_docs_is_rewritten(self):
        self.assertRewritten(
            "See [scr][s].\n\n[s]: ../examples/simple/scr.yaml\n",
            f"See [scr][s].\n\n[s]: {blob('examples/simple/scr.yaml')}\n",
        )

    def test_rewrite_is_idempotent(self):
        once = self.rewrite("[scr](../examples/simple/scr.yaml)\n")
        self.assertEqual(self.rewrite(once), once)

    # Angle-bracket destinations.

    def test_angle_bracket_destination_keeps_brackets(self):
        self.assertRewritten(
            "[scr](<../examples/simple/scr.yaml>)\n",
            f"[scr](<{blob('examples/simple/scr.yaml')}>)\n",
        )

    def test_escaped_angle_bracket_destination_is_rewritten(self):
        # The MDX escape pass turns [scr](<../x>) into [scr](&lt;../x>).
        self.assertRewritten(
            "[scr](&lt;../examples/simple/scr.yaml>)\n",
            f"[scr]({blob('examples/simple/scr.yaml')})\n",
        )

    def test_escaped_angle_bracket_destination_with_space(self):
        self.assertRewritten(
            "[f](&lt;../examples/my file.yaml>)\n",
            f"[f]({blob('examples/my%20file.yaml')})\n",
        )

    def test_escaped_angle_bracket_reference_definition_is_rewritten(self):
        self.assertRewritten(
            "[scr][s]\n\n[s]: &lt;../examples/simple/scr.yaml>\n",
            f"[scr][s]\n\n[s]: {blob('examples/simple/scr.yaml')}\n",
        )

    def test_escaped_angle_bracket_destination_inside_docs_is_unchanged(self):
        text = "[p](&lt;../user-guide/deployment-policy.md>)\n"
        self.assertRewritten(text, text, srcdir="user-guide")

    # Inline code spans.

    def test_single_backtick_span_is_unchanged(self):
        text = BT + "[scr](../examples/simple/scr.yaml)" + BT + "\n"
        self.assertRewritten(text, text)

    def test_double_backtick_span_is_unchanged(self):
        text = BT * 2 + "[scr](../examples/simple/scr.yaml)" + BT * 2 + "\n"
        self.assertRewritten(text, text)

    def test_double_backtick_span_containing_backtick_is_unchanged(self):
        text = BT * 2 + "a " + BT + " [scr](../examples/simple/scr.yaml)" + BT * 2 + "\n"
        self.assertRewritten(text, text)

    def test_link_after_double_backtick_span_is_rewritten(self):
        self.assertRewritten(
            BT * 2 + "code" + BT * 2 + " [scr](../examples/simple/scr.yaml)\n",
            BT * 2 + "code" + BT * 2 + f" [scr]({blob('examples/simple/scr.yaml')})\n",
        )

    def test_multiline_code_span_is_unchanged(self):
        text = (
            BT * 2 + "code [scr](../examples/simple/scr.yaml)\n"
            "still code" + BT * 2 + " [a](../agent/README.md)\n"
        )
        self.assertRewritten(
            text,
            BT * 2 + "code [scr](../examples/simple/scr.yaml)\n"
            "still code" + BT * 2 + f" [a]({blob('agent/README.md')})\n",
        )

    def test_unmatched_backtick_does_not_hide_link(self):
        self.assertRewritten(
            "a " + BT + " b [scr](../examples/simple/scr.yaml)\n",
            "a " + BT + f" b [scr]({blob('examples/simple/scr.yaml')})\n",
        )

    def test_code_span_does_not_cross_blank_line(self):
        self.assertRewritten(
            "open " + BT + "\n\n[scr](../examples/simple/scr.yaml) " + BT + "\n",
            "open " + BT + "\n\n[scr](" + blob("examples/simple/scr.yaml") + ") " + BT + "\n",
        )

    # Link titles.

    def test_single_quoted_title_is_kept(self):
        self.assertRewritten(
            "[scr](../examples/simple/scr.yaml 'Example')\n",
            f"[scr]({blob('examples/simple/scr.yaml')} 'Example')\n",
        )

    def test_parenthesized_title_is_kept(self):
        self.assertRewritten(
            "[scr](../examples/simple/scr.yaml (Example title))\n",
            f"[scr]({blob('examples/simple/scr.yaml')} (Example title))\n",
        )

    def test_angle_bracket_destination_with_single_quoted_title_is_rewritten(self):
        self.assertRewritten(
            "[scr](<../examples/simple/scr.yaml> 'Example')\n",
            f"[scr](<{blob('examples/simple/scr.yaml')}> 'Example')\n",
        )

    def test_single_quoted_title_on_link_inside_docs_is_unchanged(self):
        text = "[here](./index.md 'Home')\n"
        self.assertRewritten(text, text)

    # Percent-encoded destinations.

    def test_percent_encoded_path_is_decoded_for_lookup(self):
        self.assertRewritten(
            "[f](../examples/my%20file.yaml)\n",
            f"[f]({blob('examples/my%20file.yaml')})\n",
        )

    def test_percent_encoded_path_keeps_fragment(self):
        self.assertRewritten(
            "[f](../examples/my%20file.yaml#top)\n",
            f"[f]({blob('examples/my%20file.yaml', '#top')})\n",
        )

    def test_percent_encoded_angle_bracket_destination_is_rewritten(self):
        self.assertRewritten(
            "[f](<../examples/my%20file.yaml>)\n",
            f"[f](<{blob('examples/my%20file.yaml')}>)\n",
        )

    def test_percent_encoded_escaped_angle_bracket_destination_is_rewritten(self):
        self.assertRewritten(
            "[f](&lt;../examples/my%20file.yaml>)\n",
            f"[f]({blob('examples/my%20file.yaml')})\n",
        )

    def test_angle_bracket_destination_with_space_is_percent_encoded(self):
        self.assertRewritten(
            "[f](<../examples/my file.yaml>)\n",
            f"[f](<{blob('examples/my%20file.yaml')}>)\n",
        )

    def test_percent_encoded_reference_definition_is_rewritten(self):
        self.assertRewritten(
            "[f][m]\n\n[m]: ../examples/my%20file.yaml\n",
            f"[f][m]\n\n[m]: {blob('examples/my%20file.yaml')}\n",
        )

    def test_percent_encoded_missing_target_is_left_unchanged(self):
        text = "[gone](../examples/no%20such.yaml)\n"
        self.assertRewritten(text, text)

    # Escaped backticks.

    def test_escaped_backticks_do_not_open_code_span(self):
        self.assertRewritten(
            'r"\\' + BT + " [scr](../examples/simple/scr.yaml) \\" + BT + '"\n',
            'r"\\' + BT + f" [scr]({blob('examples/simple/scr.yaml')}) \\" + BT + '"\n',
        )

    def test_backslash_before_closer_is_literal_inside_code_span(self):
        text = BT + " [scr](../examples/simple/scr.yaml) \\" + BT + "\n"
        self.assertRewritten(text, text)

    def test_doubled_backslash_does_not_escape_backtick(self):
        self.assertRewritten(
            "\\\\" + BT + "code" + BT + " [a](../agent/README.md)\n",
            "\\\\" + BT + "code" + BT + f" [a]({blob('agent/README.md')})\n",
        )

    def test_run_after_escaped_backtick_can_open_code_span(self):
        # In \\```a``, the escaped backtick is literal and the remaining two
        # backticks open a span that the following two backticks close.
        text = "\\" + BT * 3 + " [scr](../examples/simple/scr.yaml) " + BT * 2 + "\n"
        self.assertRewritten(text, text)

    # Fenced code blocks.

    def test_fenced_block_is_unchanged(self):
        text = BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n" + BT * 3 + "\n"
        self.assertRewritten(text, text)

    def test_shorter_fence_does_not_close_longer_fence(self):
        text = (
            BT * 4 + "\n" + BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n" + BT * 4 + "\n"
            "[a](../agent/README.md)\n"
        )
        self.assertRewritten(
            text,
            BT * 4 + "\n" + BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n" + BT * 4 + "\n"
            f"[a]({blob('agent/README.md')})\n",
        )

    def test_longer_fence_closes_shorter_fence(self):
        text = BT * 3 + "\ncode\n" + BT * 4 + "\n[a](../agent/README.md)\n"
        self.assertRewritten(text, BT * 3 + "\ncode\n" + BT * 4 + f"\n[a]({blob('agent/README.md')})\n")

    def test_closing_fence_with_info_string_does_not_close(self):
        text = (
            BT * 3 + "\n" + BT * 3 + " python\n[scr](../examples/simple/scr.yaml)\n" + BT * 3 + "\n"
            "[a](../agent/README.md)\n"
        )
        self.assertRewritten(
            text,
            BT * 3 + "\n" + BT * 3 + " python\n[scr](../examples/simple/scr.yaml)\n" + BT * 3 + "\n"
            f"[a]({blob('agent/README.md')})\n",
        )

    def test_tilde_fence_is_not_closed_by_backticks(self):
        text = "~~~\n" + BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n~~~\n[a](../agent/README.md)\n"
        self.assertRewritten(
            text,
            "~~~\n" + BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n~~~\n"
            f"[a]({blob('agent/README.md')})\n",
        )

    def test_backticks_inside_fence_are_not_code_spans(self):
        text = BT * 3 + "\n" + BT + "\n" + BT * 3 + "\n" + BT + " [a](../agent/README.md)\n"
        self.assertRewritten(
            text,
            BT * 3 + "\n" + BT + "\n" + BT * 3 + "\n" + BT + f" [a]({blob('agent/README.md')})\n",
        )

    def test_unclosed_fence_runs_to_end_of_file(self):
        text = BT * 3 + "\n[scr](../examples/simple/scr.yaml)\n"
        self.assertRewritten(text, text)


if __name__ == "__main__":
    unittest.main()
