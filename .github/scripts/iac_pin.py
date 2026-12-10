#!/usr/bin/env python3
"""Open the kspears/iac pull request that pins a Postbox release.

Run by release.yml after the image is pushed. It edits one file in kspears/iac,
ansible/roles/mailstack/defaults/main/core.yml: mailstack_image_postbox moves to the new
version and digest, the old pin moves into the "Previous postbox pin" comment, and the
release sentence in the comment above ("postbox moved to ...", through the end of that
comment paragraph) is rewritten from the commits since the old pin's tag. Text before
"postbox moved to" in that paragraph is kept, so notes that outlast one release go there.
It commits that one file to a new branch, chore/postbox-<version>, and opens a pull
request. It never merges and never deploys.

Re-running it for the same version opens nothing new: an existing pull request for the
branch, or iac main already pinning the image or a later version, ends the run with a
notice. A rebuilt image (a new digest for a version already pinned or in a pull request)
fails the run instead, since the pin to ship is then a decision.

The token comes from IAC_PIN_TOKEN: a fine-grained token for kspears/iac alone, with
Contents and Pull requests read and write.

--dry-run CORE_YML makes no network call: it prints the diff it would commit to that file
and the pull request body.
"""

import argparse
import base64
import datetime
import difflib
import json
import os
import re
import subprocess
import sys
import textwrap
import urllib.error
import urllib.parse
import urllib.request

IAC = "kspears/iac"
POSTBOX = "kspears/postbox"
CORE = "ansible/roles/mailstack/defaults/main/core.yml"
IMAGE = "ghcr.io/kspears/postbox"
WIDTH = 95

VERSION_RE = re.compile(r"\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?")
DIGEST_RE = re.compile(r"sha256:[0-9a-f]{64}")
REF_RE = re.compile(rf"{re.escape(IMAGE)}:({VERSION_RE.pattern})@{DIGEST_RE.pattern}")
PIN_KEY = "mailstack_image_postbox: "
PREVIOUS = "# Previous postbox pin:"
SENTENCE = "postbox moved to "


class Refused(Exception):
    """core.yml is not in the shape this script knows how to edit."""


def current_pin(text):
    pins = [line[len(PIN_KEY):] for line in text.split("\n") if line.startswith(PIN_KEY)]
    if len(pins) != 1:
        raise Refused(f"expected one {PIN_KEY.strip()} line in {CORE}, found {len(pins)}")
    return pins[0]


def repin(text, new_ref, sentence):
    """Return core.yml with the pin moved to new_ref, and the release text it replaced."""
    old_ref = current_pin(text)
    lines = text.split("\n")
    i = lines.index(PIN_KEY + old_ref)
    if i < 2 or lines[i - 2] != PREVIOUS or not REF_RE.fullmatch(lines[i - 1].removeprefix("#   ")):
        raise Refused(f"expected '{PREVIOUS}' and one '#   <image>' line right above the pin")

    start = i - 2
    while start > 0 and lines[start - 1].startswith("#"):
        start -= 1
    paragraph = range(start, i - 2)
    if any(not (lines[n] == "#" or lines[n].startswith("# ")) for n in paragraph):
        raise Refused("the comment above the previous pin has a line not starting with '# '")
    hits = [n for n in paragraph if SENTENCE in lines[n]]
    if len(hits) != 1 or lines[hits[0]].count(SENTENCE) != 1:
        raise Refused(f"expected '{SENTENCE.strip()}' once, on one line, in the comment above the pin")

    k = hits[0]
    head = lines[k][: lines[k].index(SENTENCE)]
    replaced = " ".join([lines[k][len(head):]] + [lines[n][2:] for n in range(k + 1, i - 2)])
    wrapped = textwrap.wrap(
        sentence,
        width=WIDTH,
        initial_indent=head,
        subsequent_indent="# ",
        break_long_words=False,
        break_on_hyphens=False,
    )
    new = lines[:k] + wrapped + [PREVIOUS, f"#   {old_ref}", PIN_KEY + new_ref] + lines[i + 1 :]
    return "\n".join(new), replaced.strip()


def pinned_version(text):
    old = REF_RE.fullmatch(current_pin(text))
    if not old:
        raise Refused(f"the current pin is not {IMAGE}:<version>@sha256:<digest>")
    return old.group(1)


def semver_key(version):
    """Sort key with semver precedence: 1.0.0-beta.9 < 1.0.0-beta.10 < 1.0.0."""
    core, _, pre = version.partition("-")
    numbers = tuple(int(n) for n in core.split("."))
    if not pre:
        return numbers, 1, ()
    return numbers, 0, tuple((0, int(p), "") if p.isdigit() else (1, 0, p) for p in pre.split("."))


def prepare(text, version, digest, ref, date):
    """Return (new core.yml, old pin, replaced text, commits since the old pin, needs)."""
    old_version = pinned_version(text)
    changes, complete = commits(old_version, ref)
    needs = [] if complete else [
        f"**The previous pin's tag, v{old_version}, is not in {POSTBOX}**, so the release text "
        "and the commit list cover only the release commit. Check what else changed."
    ]
    new_text, replaced = repin(text, f"{IMAGE}:{version}@{digest}", describe(version, date, changes))
    return new_text, current_pin(text), replaced, changes, needs


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def commits(old_version, ref):
    """(sha, author, subject) for each commit from the old pin's tag to ref, oldest first,
    and whether that tag was found (without it, only ref's own commit)."""
    old_tag = f"refs/tags/v{old_version}"
    found = subprocess.run(["git", "rev-parse", "-q", "--verify", old_tag], capture_output=True).returncode == 0
    span = [f"{old_tag}..{ref}"] if found else ["-1", ref]
    out = git("log", "--reverse", "--format=%H%x09%an%x09%s", *span)
    return [tuple(line.split("\t", 2)) for line in out.splitlines()], found


def link_prs(subject):
    """Point a squash merge's trailing (#N) at postbox, not the repo the text lands in."""
    return re.sub(r" \(#(\d+)\)$", rf" ({POSTBOX}#\1)", subject)


def lowercase_first(subject):
    """'Add the MCP tools' -> 'add the MCP tools'; leaves 'MCP ...' alone."""
    return subject[0].lower() + subject[1:] if subject[1:2].islower() else subject


def describe(version, date, changes):
    """The release sentence for core.yml: what changed, dependency bumps counted, not named."""
    ours = [lowercase_first(link_prs(s)) for _, a, s in changes if not a.endswith("[bot]")]
    bots = len(changes) - len(ours)
    if bots:
        ours.append(f"{bots} dependency update" + ("s" if bots > 1 else ""))
    summary = "; ".join(ours) or "no code changes"
    return f"{SENTENCE}{version} ({date}): {summary.rstrip('.')}."


def body(version, new_ref, old_ref, replaced, changes, run_url, registry, needs):
    tag_url = f"https://github.com/{POSTBOX}/releases/tag/v{version}"
    # "@" as an entity, so a subject such as "Bump @types/node" mentions no one.
    listed = "\n".join(
        f"- {POSTBOX}@{sha[:7]} {link_prs(s).replace('@', '&#64;')} ({a})" for sha, a, s in changes
    ) or "- none"
    asks = "\n".join(f"{n + 1}. {item}" for n, item in enumerate(needs)) or "Nothing. Safe to review at skim depth."
    return f"""\
Moves the Postbox pin to {version}, published by the [postbox release run]({run_url}). Nothing changes on the mail server until this merges and `ansible/mail.yaml` runs from an up-to-date `main`. The workflow cannot tell whether the release needs configuration or `assert.yml` floor changes here, so check the commits below; those stay hand edits in a separate pull request.

Review level: Light, one image pin in declarative config. The postbox release workflow opened this pull request, so your review is its only pass.

## Needs your call

{asks}

- **Release:** [{POSTBOX} v{version}]({tag_url}) (the GitHub release page exists only once it is made by hand).
- **To scan the new image before merging:** `gh workflow run scan --repo {IAC} --ref chore/postbox-{version}`.
- **Replaced release text,** about the old pin. Anything in it that still holds belongs before "postbox moved to" in that comment, which the workflow keeps:

  > {replaced}

<details><summary>Commits since the previous pin</summary>

{listed}

</details>

## Evidence it is safe

- New pin `{new_ref}` is the multi-platform index digest that build-push-action reported in [the release run]({run_url}).
- {registry}
- Previous pin, kept in the comment for a rollback: `{old_ref}`.
"""


def check_registry(version, digest):
    """Confirm the tag resolves to digest for an anonymous puller, as the mail server pulls."""
    repo = IMAGE.removeprefix("ghcr.io/")
    try:
        with urllib.request.urlopen(f"https://ghcr.io/token?scope=repository:{repo}:pull", timeout=30) as r:
            token = json.load(r)["token"]
    except urllib.error.URLError as e:
        sys.exit(f"ghcr.io refused an anonymous pull token for {repo} ({e}). Is the package public?")
    accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"
    for ref in (version, digest):
        req = urllib.request.Request(
            f"https://ghcr.io/v2/{repo}/manifests/{ref}",
            method="HEAD",
            headers={"Authorization": f"Bearer {token}", "Accept": accept},
        )
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                got = r.headers["Docker-Content-Digest"]
        except urllib.error.URLError as e:
            sys.exit(f"An anonymous pull of {IMAGE}:{ref} failed ({e}). The mail server pulls the same way: is the package public?")
        if got != digest:
            sys.exit(f"{IMAGE}:{ref} resolves to {got}, not the release run's {digest}")
    return f"`{IMAGE}:{version}` and the digest both resolve to `{digest}` for an anonymous puller (ghcr.io manifest HEAD, HTTP 200), as the mail server pulls."


def api(token, method, path, data=None, missing_ok=False):
    req = urllib.request.Request(
        f"https://api.github.com{path}",
        method=method,
        data=None if data is None else json.dumps(data).encode(),
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "postbox-release",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        if e.code == 404 and missing_ok:
            return None
        # Only GitHub's one-line message: this log is public, and the repo is private.
        try:
            message = json.load(e).get("message", "")
        except ValueError:
            message = ""
        sys.exit(f"GitHub API {method} {path}: HTTP {e.code} {message}. Check that IAC_PIN_TOKEN has not expired and still has Contents and Pull requests write on {IAC}.")


def read_core(token, ref):
    got = api(token, "GET", f"/repos/{IAC}/contents/{CORE}?ref={urllib.parse.quote(ref, safe='')}")
    return base64.b64decode(got["content"]).decode(), got["sha"]


def open_pr(args, token):
    branch = f"chore/postbox-{args.version}"
    new_ref = f"{IMAGE}:{args.version}@{args.digest}"
    owner = IAC.split("/")[0]
    head = urllib.parse.quote(f"{owner}:{branch}", safe="")
    rebuilt = f"{IMAGE}:{args.version} was rebuilt as {args.digest}"

    prs = api(token, "GET", f"/repos/{IAC}/pulls?state=all&head={head}")
    if prs:
        pr = prs[0]
        state = "merged" if pr["merged_at"] else pr["state"]
        if pr["state"] == "open" and current_pin(read_core(token, branch)[0]) != new_ref:
            sys.exit(f"{pr['html_url']} pins an earlier build, but {rebuilt}. Put the digest to ship in that pull request by hand.")
        print(f"::notice::{IAC} already has {pr['html_url']} ({state}) for {branch}; nothing opened.")
        return

    main_sha = api(token, "GET", f"/repos/{IAC}/git/ref/heads/main")["object"]["sha"]
    text, blob = read_core(token, main_sha)
    pinned = current_pin(text)
    if pinned == new_ref:
        print(f"::notice::{IAC} main already pins {new_ref}; nothing opened.")
        return
    old_version = pinned_version(text)
    if semver_key(args.version) == semver_key(old_version):
        sys.exit(f"{IAC} main pins {pinned}, but {rebuilt}. Pin the digest to ship by hand.")
    if semver_key(args.version) < semver_key(old_version):
        print(f"::notice::{IAC} main pins {old_version}, later than {args.version}; nothing opened.")
        return

    new_text, old_ref, replaced, changes, needs = prepare(text, args.version, args.digest, args.ref, args.date)
    registry = check_registry(args.version, args.digest)
    for other in api(token, "GET", f"/repos/{IAC}/pulls?state=open&per_page=100"):
        if other["head"]["ref"].startswith("chore/postbox-"):
            needs.append(
                f"**{other['html_url']} also moves the Postbox pin.** Merge one and close the other: "
                "whichever merges second conflicts, and its previous pin and release text would be wrong."
            )

    def commit(onto_blob):
        api(token, "PUT", f"/repos/{IAC}/contents/{CORE}", {
            "message": f"Move Postbox to {args.version}\n\nPins {new_ref}\nfrom {args.run_url}\n",
            "content": base64.b64encode(new_text.encode()).decode(),
            "sha": onto_blob,
            "branch": branch,
        })

    if api(token, "GET", f"/repos/{IAC}/git/ref/heads/{branch}", missing_ok=True):
        # Left by an earlier run that stopped before opening the pull request.
        branch_text, branch_blob = read_core(token, branch)
        if branch_text == text:
            commit(branch_blob)
        elif current_pin(branch_text) != new_ref:
            sys.exit(f"{IAC} branch {branch} exists with no pull request and other changes. Delete the branch, then re-run this job.")
    else:
        api(token, "POST", f"/repos/{IAC}/git/refs", {"ref": f"refs/heads/{branch}", "sha": main_sha})
        commit(blob)

    pr = api(token, "POST", f"/repos/{IAC}/pulls", {
        "title": f"Move Postbox to {args.version}",
        "head": branch,
        "base": "main",
        "body": body(args.version, new_ref, old_ref, replaced, changes, args.run_url, registry, needs),
    })
    print(f"::notice::Opened {pr['html_url']}")


def main():
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("--version", required=True, help="release version without the v, e.g. 1.0.0-beta.11")
    p.add_argument("--digest", required=True, help="image index digest, sha256:<64 hex>")
    p.add_argument("--run-url", required=True, help="URL of the release run")
    p.add_argument("--ref", help="git ref of the release in this checkout (default: v<version>)")
    p.add_argument("--date", default=datetime.datetime.now(datetime.UTC).date().isoformat())
    p.add_argument("--dry-run", metavar="CORE_YML", help="edit a local core.yml and print, with no network")
    args = p.parse_args()

    if not VERSION_RE.fullmatch(args.version):
        sys.exit(f"--version {args.version!r} is not a semver version such as 1.0.0-beta.11")
    if not DIGEST_RE.fullmatch(args.digest):
        sys.exit(f"--digest {args.digest!r} is not sha256:<64 lowercase hex>")
    args.ref = args.ref or f"v{args.version}"

    try:
        if args.dry_run:
            with open(args.dry_run) as f:
                text = f.read()
            new_ref = f"{IMAGE}:{args.version}@{args.digest}"
            new_text, old_ref, replaced, changes, needs = prepare(text, args.version, args.digest, args.ref, args.date)
            sys.stdout.writelines(difflib.unified_diff(
                text.splitlines(True), new_text.splitlines(True), f"a/{CORE}", f"b/{CORE}"))
            print("\n----- pull request body -----\n")
            print(body(args.version, new_ref, old_ref, replaced, changes, args.run_url,
                       "(dry run: the registry was not checked)", needs))
            return

        token = os.environ.get("IAC_PIN_TOKEN")
        if not token:
            sys.exit("IAC_PIN_TOKEN is not set")
        open_pr(args, token)
    except Refused as e:
        sys.exit(f"{e}. Pin {IAC} by hand this time, and fix this script for the new shape.")


if __name__ == "__main__":
    main()
