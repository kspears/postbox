import base64
import contextlib
import io
import types
import unittest
from unittest import mock

import iac_pin
from iac_pin import WIDTH, Refused, describe, repin, semver_key

OLD = "ghcr.io/kspears/postbox:1.0.0-beta.10@sha256:" + "a" * 64
PREV = "ghcr.io/kspears/postbox:1.0.0-beta.9@sha256:" + "b" * 64
NEW = "ghcr.io/kspears/postbox:1.0.0-beta.11@sha256:" + "c" * 64

CORE = f"""\
mailstack_image_rspamd: rspamd/rspamd:4.3.2@sha256:{"d" * 64}
# kspears/postbox release (multi-platform index digest from its release run). The package
# must be public. postbox moved to 1.0.0-beta.10 (2026-12-10): new mail shows during the
# first list load (kspears/postbox#32). No configuration changes.
# Previous postbox pin:
#   {PREV}
mailstack_image_postbox: {OLD}
# Previous unbound pin:
"""


class RepinTest(unittest.TestCase):
    def test_moves_the_pin_and_rewrites_the_release_sentence(self):
        sentence = describe("1.0.0-beta.11", "2026-12-11", [("x", "Kevin", "Add write tools to the MCP server (#33)")])
        text, _, replaced = repin(CORE, NEW, sentence)
        self.assertEqual(text, f"""\
mailstack_image_rspamd: rspamd/rspamd:4.3.2@sha256:{"d" * 64}
# kspears/postbox release (multi-platform index digest from its release run). The package
# must be public. postbox moved to 1.0.0-beta.11 (2026-12-11): add write tools to the MCP
# server (kspears/postbox#33).
# Previous postbox pin:
#   {OLD}
mailstack_image_postbox: {NEW}
# Previous unbound pin:
""")
        self.assertEqual(
            replaced,
            "postbox moved to 1.0.0-beta.10 (2026-12-10): new mail shows during the first list load "
            "(kspears/postbox#32). No configuration changes.",
        )

    def test_its_own_output_can_be_repinned(self):
        long = describe("1.0.0-beta.11", "2026-12-11", [("x", "Kevin", "word " * 60)])
        once, _, _ = repin(CORE, NEW, long)
        self.assertTrue(all(len(line) <= WIDTH for line in once.split("\n") if "sha256:" not in line))
        twice, _, replaced = repin(once, OLD, "postbox moved to again.")
        self.assertIn(f"#   {NEW}\nmailstack_image_postbox: {OLD}\n", twice)
        self.assertTrue(replaced.startswith("postbox moved to 1.0.0-beta.11 (2026-12-11): word word"))

    def test_refuses_shapes_it_does_not_know(self):
        cases = {
            "no pin": CORE.replace("mailstack_image_postbox:", "mailstack_image_other:"),
            "two pins": CORE + f"mailstack_image_postbox: {OLD}\n",
            "no previous": CORE.replace("# Previous postbox pin:\n", ""),
            "no sentence": CORE.replace("postbox moved to", "postbox went to"),
            "sentence twice": CORE.replace("No configuration", "postbox moved to no configuration"),
        }
        for name, text in cases.items():
            with self.subTest(name), self.assertRaises(Refused):
                repin(text, NEW, "postbox moved to x.")


class DescribeTest(unittest.TestCase):
    def test_counts_dependency_updates_and_links_pull_requests(self):
        changes = [
            ("1", "dependabot[bot]", "Bump debian (#25)"),
            ("2", "Kevin", "Keep a list refresh (#32)"),
            ("3", "dependabot[bot]", "Bump the npm group (#26)"),
        ]
        self.assertEqual(
            describe("1.0.0", "2026-12-11", changes),
            "postbox moved to 1.0.0 (2026-12-11): keep a list refresh (kspears/postbox#32); "
            "2 dependency updates.",
        )
        self.assertEqual(
            describe("1.0.0", "2026-12-11", changes[:1]),
            "postbox moved to 1.0.0 (2026-12-11): 1 dependency update.",
        )

    def test_lowercases_only_ordinary_words(self):
        changes = [("1", "Kevin", "MCP tools (#1)"), ("2", "Kevin", "Add it")]
        self.assertEqual(
            describe("1.0.0", "2026-12-11", changes),
            "postbox moved to 1.0.0 (2026-12-11): MCP tools (kspears/postbox#1); add it.",
        )


class SemverTest(unittest.TestCase):
    def test_precedence(self):
        order = ["1.0.0-beta.2", "1.0.0-beta.10", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.10.0"]
        self.assertEqual(sorted(reversed(order), key=semver_key), order)


class FakeGitHub:
    """Answers the GitHub API calls open_pr makes; records every call."""

    def __init__(self, main=CORE, branch=None, prs=(), open_prs=()):
        self.main, self.branch, self.prs, self.open_prs = main, branch, list(prs), list(open_prs)
        self.calls = []

    def __call__(self, token, method, path, data=None, missing_ok=False):
        self.calls.append((method, path, data))
        if method != "GET":
            return {"html_url": "https://github.com/kspears/iac/pull/99"}
        if "/pulls?state=all" in path:
            return self.prs
        if "/pulls?state=open" in path:
            return self.open_prs
        if path.endswith("/git/ref/heads/main"):
            return {"object": {"sha": "mainsha"}}
        if "/git/ref/heads/" in path:
            return None if self.branch is None else {"ref": path}
        text = self.branch if "ref=chore" in path else self.main
        return {"content": base64.b64encode(text.encode()).decode(), "sha": "blobsha"}

    def writes(self):
        return [(m, p.split("/")[-1]) for m, p, _ in self.calls if m != "GET"]


class OpenPrTest(unittest.TestCase):
    def run_with(self, gh, version="1.0.0-beta.11", digest="sha256:" + "c" * 64):
        args = types.SimpleNamespace(version=version, digest=digest, new_ref=f"{iac_pin.IMAGE}:{version}@{digest}",
                                     run_url="https://run", ref="HEAD", date="2026-12-11")
        with mock.patch.object(iac_pin, "api", gh), \
                mock.patch.object(iac_pin, "check_registry", lambda v, d: "checked"), \
                mock.patch.object(iac_pin, "commits", lambda old, ref: ([], True)), \
                contextlib.redirect_stdout(io.StringIO()):
            iac_pin.open_pr(args, "token")
        return gh

    def test_opens_a_branch_commit_and_pull_request(self):
        other = {"head": {"ref": "chore/postbox-1.0.0-beta.12"}, "html_url": "https://github.com/kspears/iac/pull/7"}
        gh = self.run_with(FakeGitHub(open_prs=[other]))
        self.assertEqual(gh.writes(), [("POST", "refs"), ("PUT", "core.yml"), ("POST", "pulls")])
        ref, put, pr = (d for m, _, d in gh.calls if m != "GET")
        self.assertEqual(ref, {"ref": "refs/heads/chore/postbox-1.0.0-beta.11", "sha": "mainsha"})
        self.assertIn(f"mailstack_image_postbox: {NEW}\n", base64.b64decode(put["content"]).decode())
        self.assertIn("1. **https://github.com/kspears/iac/pull/7 also moves", pr["body"])

    def test_says_nothing_to_decide_when_nothing_is(self):
        gh = self.run_with(FakeGitHub())
        self.assertIn("Nothing. Safe to review at skim depth.", gh.calls[-1][2]["body"])

    def test_reruns_open_nothing(self):
        merged = {"state": "closed", "merged_at": "2026-12-11", "html_url": "u"}
        for name, gh, version in [
            ("pull request exists", FakeGitHub(prs=[merged]), "1.0.0-beta.11"),
            ("main already pins it", FakeGitHub(main=CORE.replace(OLD, NEW)), "1.0.0-beta.11"),
            ("main pins a later version", FakeGitHub(), "1.0.0-beta.9"),
        ]:
            with self.subTest(name):
                self.assertEqual(self.run_with(gh, version).writes(), [])

    def test_a_rebuilt_image_fails_instead_of_repinning(self):
        open_pr = {"state": "open", "merged_at": None, "html_url": "u"}
        for name, gh, version in [
            ("open pull request", FakeGitHub(prs=[open_pr], branch=CORE.replace(OLD, NEW)), "1.0.0-beta.11"),
            ("already on main", FakeGitHub(), "1.0.0-beta.10"),
        ]:
            with self.subTest(name), self.assertRaises(SystemExit):
                self.run_with(gh, version, "sha256:" + "e" * 64)
            self.assertEqual(gh.writes(), [])

    def test_finishes_a_branch_an_earlier_run_left(self):
        gh = self.run_with(FakeGitHub(branch=CORE))
        self.assertEqual(gh.writes(), [("PUT", "core.yml"), ("POST", "pulls")])
        with self.assertRaises(SystemExit):
            self.run_with(FakeGitHub(branch=CORE.replace("must be public", "changed")))


if __name__ == "__main__":
    unittest.main()
