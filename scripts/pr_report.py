#!/usr/bin/env python3
"""Turn the PR gate result into the final verdict and the PR comment.

  pr_report.py GATE_JSON [--owner-approved] --body OUT.md

Prints the verdict (ready, changes, owner or blocked) and writes the comment body.
The owner-approved label turns "owner" into "ready". It never overrides "changes" or "blocked".
"""
import argparse
import json
import sys

MARKER = "<!-- marginalia-merge-checks -->"
TITLES = {
    "ready": "✅ 合并检查通过。CI 和代码审查仍需通过。",
    "changes": "✏️ 合并前还需要一些小修改。",
    "owner": "🙋 这个 PR 需要仓库所有者决定。",
    "blocked": "⛔ 这个 PR 包含不能合并的内容。",
}


def final_verdict(gate, owner_approved=False):
    if gate["verdict"] == "owner" and owner_approved:
        return "ready"
    return gate["verdict"]


def body(final, reasons, owner_approved=False):
    lines = [MARKER, "## Merge checks（规则见 AGENTS.md）", "", TITLES[final], ""]
    if owner_approved and final == "ready" and reasons:
        lines += ["仓库所有者已用 `owner-approved` 标签同意以下几点。", ""]
    lines += [f"- {r}" for r in reasons]
    if reasons:
        lines.append("")
    lines.append("维护者：`owner-approved` 表示同意 `needs-owner` 的结果，`no-changelog` 表示用户感觉不到这个改动。"
                 "加上或去掉任一标签都会重新检查。")
    return "\n".join(lines) + "\n"


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("gate")
    p.add_argument("--owner-approved", action="store_true")
    p.add_argument("--body", required=True)
    args = p.parse_args(argv)
    gate = json.load(open(args.gate, encoding="utf-8"))
    final = final_verdict(gate, args.owner_approved)
    with open(args.body, "w", encoding="utf-8") as out:
        out.write(body(final, gate.get("reasons", []), args.owner_approved))
    print(final)
    return 0


if __name__ == "__main__":
    sys.exit(main())
