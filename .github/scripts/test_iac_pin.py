import unittest

from iac_pin import WIDTH, Refused, describe, repin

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
        text, replaced = repin(CORE, NEW, sentence)
        self.assertEqual(text, f"""\
mailstack_image_rspamd: rspamd/rspamd:4.3.2@sha256:{"d" * 64}
# kspears/postbox release (multi-platform index digest from its release run). The package
# must be public. postbox moved to 1.0.0-beta.11 (2026-12-11): Add write tools to the MCP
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
        once, _ = repin(CORE, NEW, long)
        self.assertTrue(all(len(line) <= WIDTH for line in once.split("\n") if "sha256:" not in line))
        twice, replaced = repin(once, OLD, "postbox moved to again.")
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
            "postbox moved to 1.0.0 (2026-12-11): Keep a list refresh (kspears/postbox#32); "
            "2 dependency updates.",
        )
        self.assertEqual(
            describe("1.0.0", "2026-12-11", changes[:1]),
            "postbox moved to 1.0.0 (2026-12-11): 1 dependency update.",
        )


if __name__ == "__main__":
    unittest.main()
