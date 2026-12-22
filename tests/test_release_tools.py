"""The PR gate, the release preparation and the release decision follow AGENTS.md."""
import contextlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

project = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(project / "scripts"))
import pr_gate  # noqa: E402
import pr_report  # noqa: E402
import prepare_release  # noqa: E402
import release_check  # noqa: E402


def f(name, patch="", **extra):
    return {"filename": name, "status": "modified", "patch": patch, **extra}


ENTRY = f("CHANGELOG.md", "@@ -7,2 +7,3 @@\n ### 修复\n+- 修复保存问题。(#9)\n")


class Gate(unittest.TestCase):
    def verdict(self, *files, external=True, **kw):
        return pr_gate.check(list(files), external, **kw)["verdict"]

    def test_docs_and_tests_are_ready(self):
        self.assertEqual(self.verdict(f("docs/x.md"), f("internal/ai/client_test.go"),
                                      f("frontend/src/pages/NotePage.test.jsx"),
                                      f("internal/ai/testdata/golden.json")), "ready")

    def test_user_visible_change_needs_a_chinese_entry(self):
        for name in ["main.go", "internal/ai/client.go", "frontend/src/App.jsx", "go.mod"]:
            self.assertEqual(self.verdict(f(name)), "changes", name)
            self.assertEqual(self.verdict(f(name), f("CHANGELOG.md", "+- Fix saving.\n")), "changes", name)
            self.assertEqual(self.verdict(f(name), ENTRY), "ready", name)
            self.assertEqual(self.verdict(f(name), no_changelog=True), "ready", name)

    def test_protected_files_need_the_owner_in_external_prs(self):
        for name in ["LICENSE", ".github/workflows/ci.yml", ".github/sign-app.sh", ".github/MAINTAINERS",
                     "scripts/prepare_release.py", "scripts/release_check.py", "scripts/pr_gate.py"]:
            self.assertEqual(self.verdict(f(name), no_changelog=True), "owner", name)
            self.assertEqual(self.verdict(f(name), external=False), "ready", name)
        self.assertEqual(self.verdict(f("COPYING", previous_filename="LICENSE")), "owner")

    def test_app_identity_and_version_need_the_owner(self):
        for patch in ['-  "version": "0.2.5",\n+  "version": "0.3.0",', '+  "identifier": "x",', None]:
            self.assertEqual(self.verdict(f("mygo.json", patch), ENTRY, external=False), "owner", patch)
        self.assertEqual(self.verdict(f("mygo.json", '   "version": "0.2.5",\n+  "out": "x",'), ENTRY), "ready")

    def test_build_output_and_keys(self):
        self.assertEqual(self.verdict(f("internal/webui/dist/index.html")), "changes")
        self.assertEqual(self.verdict(f("internal/webui/dist/index.html", status="removed")), "ready")
        self.assertEqual(self.verdict(f("internal/webui/dist/.keep")), "ready")
        self.assertEqual(self.verdict(f("release.p12"), external=False), "blocked")

    def test_approval_cannot_hide_a_needed_change(self):
        result = pr_gate.check([f("LICENSE"), f("main.go")], True)
        self.assertEqual(result["verdict"], "changes")
        self.assertEqual(len(result["reasons"]), 2)

    def test_release_pr(self):
        ok = [f("mygo.json", '+  "version": "0.2.6",'), f("CHANGELOG.md")]
        self.assertEqual(self.verdict(*ok, external=False, release_pr=True), "ready")
        self.assertEqual(self.verdict(*ok, f("main.go"), external=False, release_pr=True), "owner")
        self.assertEqual(self.verdict(ok[0], external=False, release_pr=True), "changes")


class Report(unittest.TestCase):
    def test_owner_approval_only_overrides_owner(self):
        for verdict, final in [("owner", "ready"), ("changes", "changes"), ("blocked", "blocked")]:
            self.assertEqual(pr_report.final_verdict({"verdict": verdict}, owner_approved=True), final)
        self.assertEqual(pr_report.final_verdict({"verdict": "owner"}), "owner")

    def test_body_has_marker_and_reasons(self):
        text = pr_report.body("changes", ["请加一条更新日志。"])
        self.assertTrue(text.startswith(pr_report.MARKER))
        self.assertIn("- 请加一条更新日志。", text)


CHANGELOG = """# 更新日志

「未发布」的说明。

## 未发布

{unreleased}
## v0.2.5 - 2026-12-20

### 安全
- 升级依赖。(#4)
"""


class Release(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        manifest = json.loads((project / "mygo.json").read_text(encoding="utf-8"))
        manifest["version"] = "0.2.5"
        (self.root / "mygo.json").write_text(json.dumps(manifest, ensure_ascii=False, indent=2), encoding="utf-8")

    def changelog(self, unreleased):
        (self.root / "CHANGELOG.md").write_text(CHANGELOG.format(unreleased=unreleased), encoding="utf-8")

    def test_next_version(self):
        self.assertEqual(prepare_release.next_version("0.2.5", "patch"), "0.2.6")
        self.assertEqual(prepare_release.next_version("0.2.5", "minor"), "0.3.0")
        self.assertEqual(prepare_release.next_version("0.2.5", "major"), "1.0.0")

    def test_prepare_and_notes(self):
        self.changelog("### 新功能\n\n### 修复\n- 修复甲。(#7)\n  - 细节。\n- 修复乙。(#8)\n\n### 开发与发布\n- 自动发版。(#9)\n")
        self.assertEqual(prepare_release.pending(self.root), 4)
        before = json.loads((self.root / "mygo.json").read_text(encoding="utf-8"))
        self.assertEqual(prepare_release.prepare(self.root, "patch", "2027-01-02"), "0.2.6")
        after = json.loads((self.root / "mygo.json").read_text(encoding="utf-8"))
        self.assertEqual(after, {**before, "version": "0.2.6"})
        self.assertEqual(prepare_release.pending(self.root), 0)
        text = (self.root / "CHANGELOG.md").read_text(encoding="utf-8")
        self.assertIn("## 未发布\n\n## v0.2.6 - 2027-01-02\n\n### 修复\n- 修复甲。(#7)\n", text)
        self.assertNotIn("### 新功能", text)
        self.assertIn("- 自动发版。(#9)\n\n## v0.2.5 - 2026-12-20\n", text)

        notes = prepare_release.notes(self.root, "0.2.6")
        self.assertTrue(notes.startswith(
            "## 用户可见变化\n- 修复：修复甲。(#7)\n  - 细节。\n- 修复：修复乙。(#8)\n\n## 升级注意\n"), notes)
        self.assertIn("固定自签名、未公证", notes)
        self.assertIn("## 开发与发布\n- 自动发版。(#9)\n", notes)
        self.assertTrue(notes.endswith("compare/v0.2.5...v0.2.6\n"), notes)

    def test_upgrade_entries_replace_the_default_line(self):
        self.changelog("### 变化\n- 改默认值。\n\n### 升级注意\n- 先备份。\n")
        prepare_release.prepare(self.root, "minor")
        notes = prepare_release.notes(self.root, "0.3.0")
        self.assertIn("## 升级注意\n- 先备份。\n- macOS", notes)
        self.assertNotIn("覆盖安装", notes)
        self.assertNotIn("升级注意：", notes)

    def test_prepare_refuses_empty(self):
        for empty in ["", "### 新功能\n\n### 修复\n-\n"]:
            self.changelog(empty)
            self.assertEqual(prepare_release.pending(self.root), 0)
            with self.assertRaises(SystemExit):
                prepare_release.prepare(self.root, "patch")

    def test_notes_refuse_an_unknown_version(self):
        self.changelog("")
        with self.assertRaises(SystemExit):
            prepare_release.notes(self.root, "0.2.6")

    def test_the_real_changelog_has_notes_for_the_current_version(self):
        self.assertIn("## 升级注意", prepare_release.notes(project, prepare_release.current_version(project)))


class Check(unittest.TestCase):
    """The release decision, against a real git repository and a fake GitHub API."""

    def setUp(self):
        base = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, base)
        self.addCleanup(os.chdir, os.getcwd())
        self.origin, self.repo, self.output = base / "origin.git", base / "repo", base / "output"
        subprocess.run(["git", "init", "-q", "--bare", self.origin], check=True)
        subprocess.run(["git", "init", "-q", self.repo], check=True)
        os.chdir(self.repo)
        self.git("remote", "add", "origin", str(self.origin))
        self.old = self.commit(version="0.2.5")
        self.sha = self.commit(version="0.2.6")
        self.commit(version="0.2.6", comment="edited later")  # not a new version
        self.published, self.ci = False, ("completed", "success")

    def git(self, *args):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.com",
                               "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", *args],
                              check=True, capture_output=True, text=True).stdout.strip()

    def commit(self, **manifest):
        Path("mygo.json").write_text(json.dumps(manifest))
        self.git("add", "mygo.json")
        self.git("commit", "-qm", "x")
        return self.git("rev-parse", "HEAD")

    def tag(self, commit, *flags):
        self.git("tag", *flags, "v0.2.6", commit)
        self.git("push", "-q", "origin", "v0.2.6")

    def run_check(self, *args):
        """Return (exit code, outputs)."""
        self.output.write_text("")
        env = {"REPO": "o/r", "GITHUB_OUTPUT": str(self.output)}
        with mock.patch.object(release_check, "published", lambda repo, tag: self.published), \
             mock.patch.object(release_check, "ci_run", lambda repo, sha: self.ci if sha == self.sha else None), \
             mock.patch.dict(os.environ, env), contextlib.redirect_stdout(io.StringIO()):
            code = release_check.main(list(args))
        return code, dict(line.split("=") for line in self.output.read_text().split())

    def test_releases_the_commit_that_introduced_the_version(self):
        self.assertEqual(self.run_check(), (0, {"release": "true", "sha": self.sha,
                                                "version": "0.2.6", "tag": "v0.2.6"}))

    def test_already_published(self):
        self.published = True
        self.tag(self.sha)
        self.assertEqual(self.run_check(), (0, {}))
        self.assertEqual(self.run_check("--dry-run")[1]["sha"], self.sha)

    def test_tag_without_release_is_resumed_only_on_the_release_commit(self):
        self.tag(self.sha, "-a", "-m", "annotated")
        self.assertEqual(self.run_check()[1]["sha"], self.sha)

    def test_tag_on_another_commit_fails(self):
        self.tag(self.old)
        self.assertEqual(self.run_check(), (1, {}))

    def test_ci_still_running_waits(self):
        self.ci = ("in_progress", None)
        self.assertEqual(self.run_check(), (0, {}))
        self.assertEqual(self.run_check("--manual"), (0, {}))

    def test_ci_failed_or_missing(self):
        self.ci = ("completed", "failure")
        self.assertEqual(self.run_check(), (1, {}))
        self.assertEqual(self.run_check("--dry-run"), (1, {}))
        self.ci = None
        self.assertEqual(self.run_check(), (0, {}))
        self.assertEqual(self.run_check("--manual"), (1, {}))


if __name__ == "__main__":
    unittest.main()
