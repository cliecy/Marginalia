#!/usr/bin/env python3
"""Prepare a Marginalia release the way AGENTS.md "Releases" describes.

  pending            exit 0 and print the number of 未发布 lines if there are any, else exit 1
  version            print the version in mygo.json
  prepare --bump B   bump mygo.json (B = patch, minor or major) and move the 未发布 entries under
                     the new version; print the new version
  notes VERSION      print the release notes (Chinese) built from that version's CHANGELOG section

It only edits text files. It never builds, signs or runs anything.
"""
import argparse
import datetime
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
MANIFEST = "mygo.json"
UNRELEASED = "## 未发布"
DEV, UPGRADE = "开发与发布", "升级注意"
REPO = "cliecy/Marginalia"


def read(root, rel):
    return (root / rel).read_text(encoding="utf-8")


def write(root, rel, text):
    (root / rel).write_text(text, encoding="utf-8")


def current_version(root):
    return json.loads(read(root, MANIFEST))["version"]


def next_version(version, bump):
    major, minor, patch = (int(x) for x in version.split("."))
    if bump == "patch":
        return f"{major}.{minor}.{patch + 1}"
    if bump == "minor":
        return f"{major}.{minor + 1}.0"
    if bump == "major":
        return f"{major + 1}.0.0"
    raise SystemExit(f"Unknown bump {bump!r}: use patch, minor or major.")


def section(changelog, head):
    """Return (start, end) of the body of the `## ` section whose heading matches the regex `head`."""
    m = re.search(r"^%s[ \t]*(\n|\Z)" % head, changelog, re.M)
    if not m:
        raise SystemExit(f"No section {head!r} in CHANGELOG.md")
    following = re.compile(r"^## ", re.M).search(changelog, m.end())
    return m.end(), following.start() if following else len(changelog)


def groups(body):
    """[(heading, text)] of the `### ` groups that have entries. Entries before the first heading get ""."""
    parts = re.split(r"^### +(.+?)[ \t]*$", body, flags=re.M)
    pairs = [("", parts[0]), *zip(parts[1::2], parts[2::2])]
    return [(head, text.strip()) for head, text in pairs if re.search(r"^\s*- \S", text, re.M)]


def pending(root=ROOT):
    changelog = read(root, "CHANGELOG.md")
    a, b = section(changelog, UNRELEASED)
    return len(re.findall(r"^\s*- \S", changelog[a:b], re.M))


def prepare(root, bump, today=None):
    changelog = read(root, "CHANGELOG.md")
    a, b = section(changelog, UNRELEASED)
    entries = groups(changelog[a:b])
    if not entries:
        raise SystemExit("The 未发布 section needs entries before a release.")
    old = current_version(root)
    new = next_version(old, bump)
    body = "\n\n".join(f"### {head}\n{text}" if head else text for head, text in entries)
    date = today or datetime.date.today().isoformat()
    write(root, "CHANGELOG.md", f"{changelog[:a]}\n## v{new} - {date}\n\n{body}\n\n{changelog[b:]}")

    manifest, n = re.subn(r'("version"\s*:\s*")%s"' % re.escape(old),
                          lambda m: f'{m.group(1)}{new}"', read(root, MANIFEST))
    if n != 1:
        raise SystemExit(f"Expected one version {old} in {MANIFEST}, found {n}")
    write(root, MANIFEST, manifest)
    return new


def notes(root, version):
    changelog = read(root, "CHANGELOG.md")
    a, b = section(changelog, r"## v%s(?: - \S+)?" % re.escape(version))
    entries = groups(changelog[a:b])
    if not entries:
        raise SystemExit(f"v{version} has no entries in CHANGELOG.md")

    def only(name):
        return "\n".join(text for head, text in entries if head == name)

    visible = []
    for head, text in entries:
        if head not in (DEV, UPGRADE):
            # "- 修复：…" for each entry; nested lines stay as they are.
            visible.append(re.sub(r"^- ", f"- {head}：", text, flags=re.M) if head else text)
    dev = only(DEV)
    out = ["## 用户可见变化", "\n".join(visible) or "- 功能和界面没有变化。", "",
           "## 升级注意",
           only(UPGRADE) or "- 直接用新安装包覆盖安装即可，数据目录、设置和笔记库都不变。",
           "- macOS 版是固定自签名、未公证，首次打开需要在 Finder 中右键 →「打开」，或在「系统设置 → 隐私与安全性」中允许；"
           "Windows 安装包未签名，SmartScreen 提示时选「更多信息 → 仍要运行」。", ""]
    if dev:
        out += [f"## {DEV}", dev, ""]
    previous = re.search(r"^## v(\d+\.\d+\.\d+)", changelog[b:], re.M)
    if previous:
        out.append(f"**Full Changelog**: https://github.com/{REPO}/compare/v{previous.group(1)}...v{version}")
    return "\n".join(out).rstrip() + "\n"


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--root", type=Path, default=ROOT)
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("pending")
    sub.add_parser("version")
    pp = sub.add_parser("prepare")
    pp.add_argument("--bump", choices=["patch", "minor", "major"], default="patch")
    pn = sub.add_parser("notes")
    pn.add_argument("version")
    args = p.parse_args(argv)

    if args.cmd == "pending":
        n = pending(args.root)
        print(n)
        return 0 if n else 1
    if args.cmd == "version":
        print(current_version(args.root))
    elif args.cmd == "prepare":
        print(prepare(args.root, args.bump))
    elif args.cmd == "notes":
        sys.stdout.write(notes(args.root, args.version.removeprefix("v")))
    return 0


if __name__ == "__main__":
    sys.exit(main())
