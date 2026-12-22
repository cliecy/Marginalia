#!/usr/bin/env python3
"""Decide whether .github/workflows/release.yml has a release to publish.

Run from a full checkout of main with GH_TOKEN and REPO set. It finds the commit that introduced
the version in mygo.json, looks at the published release, the tag and that commit's own CI run, and
writes release, sha, version and tag to $GITHUB_OUTPUT. It changes nothing.
"""
import argparse
import json
import os
import re
import subprocess
import sys


def run(*cmd):
    return subprocess.run(cmd, check=True, capture_output=True, text=True).stdout.strip()


def version_at(commit):
    return json.loads(run("git", "show", f"{commit}:mygo.json"))["version"]


def release_commit():
    """The commit that introduced the current version; later edits to mygo.json do not count."""
    version = version_at("HEAD")
    found = None
    for commit in run("git", "log", "--first-parent", "--format=%H", "HEAD", "--", "mygo.json").split():
        if version_at(commit) != version:
            break
        found = commit
    return found, version


def published(repo, tag):
    """True if a public release exists. This endpoint does not return drafts."""
    r = subprocess.run(["gh", "api", f"repos/{repo}/releases/tags/{tag}"], capture_output=True, text=True)
    if r.returncode == 0:
        return not json.loads(r.stdout)["draft"]
    if "HTTP 404" in r.stderr:
        return False
    raise SystemExit(f"::error::Could not look up release {tag}: {r.stderr.strip()}")


def tag_commit(tag):
    lines = run("git", "ls-remote", "origin", f"refs/tags/{tag}", f"refs/tags/{tag}^{{}}").splitlines()
    # An annotated tag also lists the commit it points at, as the last line.
    return lines[-1].split()[0] if lines else None


def ci_run(repo, sha):
    """(status, conclusion) of the latest CI run for the push of `sha`, or None."""
    runs = json.loads(run("gh", "api", f"repos/{repo}/actions/workflows/ci.yml/runs"
                                       f"?event=push&branch=main&head_sha={sha}&per_page=1"))["workflow_runs"]
    return (runs[0]["status"], runs[0]["conclusion"]) if runs else None


def decide(sha, tag, is_published, tag_sha, ci, dry_run=False, manual=False):
    """Return (action, message), action being release, skip or fail."""
    if is_published and not dry_run:
        return "skip", f"{tag} is already published. Nothing to release."
    if not is_published and tag_sha and tag_sha != sha:
        return "fail", (f"Tag {tag} exists without a published release and points at {tag_sha}, not at the "
                        f"release commit {sha}. Release the next version instead of moving the tag.")
    if ci is None and manual:
        return "fail", f"No CI run for the release commit {sha}."
    if ci is None or ci[0] != "completed":
        return "skip", f"CI for the release commit {sha} has not finished; its completion releases {tag}."
    if ci[1] != "success":
        return "fail", f"CI for the release commit {sha} concluded {ci[1]}."
    if dry_run:
        return "release", f"Dry run of {tag} from {sha}. Nothing will be published."
    return "release", f"{'Resuming' if tag_sha else 'Releasing'} {tag} from {sha}."


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--manual", action="store_true", help="started by hand, so no CI run will retry it")
    args = p.parse_args(argv)
    repo = os.environ["REPO"]
    sha, version = release_commit()
    if not re.fullmatch(r"\d+\.\d+\.\d+", version):
        raise SystemExit(f"::error::Unexpected version {version!r} in mygo.json")
    tag = f"v{version}"
    action, message = decide(sha, tag, published(repo, tag), tag_commit(tag), ci_run(repo, sha),
                             args.dry_run, args.manual)
    print({"release": "", "skip": "::notice::", "fail": "::error::"}[action] + message)
    if action == "release":
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as out:
            out.write(f"release=true\nsha={sha}\nversion={version}\ntag={tag}\n")
    return 1 if action == "fail" else 0


if __name__ == "__main__":
    sys.exit(main())
