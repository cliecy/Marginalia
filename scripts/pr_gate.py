#!/usr/bin/env python3
"""Check a pull request against the merge bar in AGENTS.md.

Input: the JSON array from `gh api repos/{repo}/pulls/{n}/files` (filename, status, patch).
Output: one JSON object, {"verdict": ..., "reasons": [...]}, where verdict is
  ready    nothing in the rules stops it (CI and the review still have to pass),
  changes  the author has something small to fix,
  owner    the owner must decide (protected files in an external PR, app identity, version),
  blocked  it contains key material, which must never be merged.

The rules only look at file names and changed lines, never run PR code.
"""
import argparse
import fnmatch
import json
import re
import sys

# An external PR that touches these needs the owner.
PROTECTED = [
    "LICENSE",
    ".github/*",  # workflows, MAINTAINERS and the macOS signing scripts
    "scripts/prepare_release.py",
    "scripts/release_check.py",
    "scripts/pr_gate.py",
    "scripts/pr_report.py",
]
# Files users would notice a change in.
USER_VISIBLE = ["main.go", "go.mod", "internal/*", "resources/*", "mygo.json",
                "frontend/src/*", "frontend/public/*", "frontend/index.html", "frontend/package.json"]
TESTS = ["*_test.go", "*.test.*", "*/testdata/*"]
JUNK = ["build/*", ".mygo/*", "internal/webui/dist/*", "frontend/node_modules/*", "*.DS_Store",
        "*.pyc", ".claude/settings.local.json"]
KEYS = ["*.p12", "*.pfx", "*.pem", "*.key", "*.keychain", "*.keychain-db"]
RELEASE_FILES = {"mygo.json", "CHANGELOG.md"}
# mygo.json fields only the owner (or, for the version, the release PR) may change.
IDENTITY = re.compile(r'^[+-]\s*"(name|identifier|slug|version|urlSchemes)"', re.M)
ENTRY = re.compile(r"^\+\s*- .*[\u4e00-\u9fff]", re.M)


def matches(name, patterns):
    return any(fnmatch.fnmatchcase(name, p) for p in patterns)


def check(files, external, release_pr=False, no_changelog=False):
    by_name = {f["filename"]: f for f in files}
    # A rename also touches the old path.
    touched = sorted(set(by_name) | {f["previous_filename"] for f in files if f.get("previous_filename")})
    present = [n for n, f in by_name.items() if f.get("status") != "removed"]
    blocked, owner, changes = [], [], []

    keys = [n for n in present if matches(n, KEYS)]
    if keys:
        blocked.append("包含密钥或证书文件，不能合并：" + ", ".join(keys))

    if release_pr:
        extra = [n for n in touched if n not in RELEASE_FILES]
        if extra:
            owner.append("发版 PR 改了发版不该动的文件：" + ", ".join(extra))
        if not RELEASE_FILES <= set(present):
            changes.append("发版 PR 必须同时更新 mygo.json 和 CHANGELOG.md，请用 "
                           "`python3 scripts/prepare_release.py prepare` 生成。")
        return verdict(blocked, owner, changes)

    protected = [n for n in touched if matches(n, PROTECTED)]
    if protected and external:
        owner.append("改动了受保护的文件：" + ", ".join(protected))

    if "mygo.json" in touched:
        patch = by_name.get("mygo.json", {}).get("patch")
        if not patch or IDENTITY.search(patch):
            owner.append("改动了 mygo.json 里的应用名称、标识、URL scheme 或版本号。版本号只由发版 PR 修改。")

    junk = [n for n in present if matches(n, JUNK) and n != "internal/webui/dist/.keep"]
    if junk:
        changes.append("请移除构建产物或本地文件：" + ", ".join(junk))

    # A maintainer's `no-changelog` label says users cannot notice the change. Only this rule is skipped.
    visible = [n for n in touched if matches(n, USER_VISIBLE) and not matches(n, TESTS + JUNK)]
    if visible and not no_changelog and not ENTRY.search(by_name.get("CHANGELOG.md", {}).get("patch") or ""):
        changes.append("请在 CHANGELOG.md 的「未发布」里用中文加一条说明；如果用户感觉不到这个改动，"
                       "由维护者加 `no-changelog` 标签。")

    return verdict(blocked, owner, changes)


def verdict(blocked, owner, changes):
    for name, reasons in (("blocked", blocked), ("changes", changes), ("owner", owner)):
        if reasons:
            return {"verdict": name, "reasons": blocked + changes + owner}
    return {"verdict": "ready", "reasons": []}


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("files", help="JSON file from the pulls/{n}/files API, or - for stdin")
    p.add_argument("--external", action="store_true", help="the author is not a maintainer")
    p.add_argument("--release-pr", action="store_true", help="the PR comes from release/vX.Y.Z in this repository")
    p.add_argument("--no-changelog", action="store_true",
                   help="a maintainer labelled the PR no-changelog: users cannot notice the change")
    args = p.parse_args(argv)
    text = sys.stdin.read() if args.files == "-" else open(args.files, encoding="utf-8").read()
    data = json.loads(text)
    # `gh api --paginate --slurp` gives a list of pages.
    if data and isinstance(data[0], list):
        data = [f for page in data for f in page]
    print(json.dumps(check(data, args.external, args.release_pr, args.no_changelog), ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
