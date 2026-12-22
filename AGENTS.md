# Maintaining Marginalia

Rules for agents that maintain this repository. [README.md](README.md) (Chinese) describes the app, its API and its data directory. [CHANGELOG.md](CHANGELOG.md) records every release.

The owner's standing instructions are:

- Look at everything people raise in issues and PRs. Merge what should be merged, ask the owner about anything uncertain, and reply where a reply is due.
- Release a small version as soon as merged changes add up to one. Don't save them up for a long time.
- Always write the changes up properly when you release.

## Never do these

- Never rewrite the history of `main` or force-push it. Never force-push a branch someone else owns.
- Never change [LICENSE](LICENSE).
- Never delete, rename, transfer or archive the repository, and never change whether it is public or private.
- Never move, delete or re-point a tag that has been pushed, and never delete a published release. If a release is broken, fix it forward with a new patch version.
- Never launch the desktop app against the owner's data. The owner uses Marginalia for their real notes. `go tool mygo dev`, `build/*/Marginalia.app`, the installed app and the `serve` and `mcp` subcommands all read the default data directory (`~/Library/Application Support/Marginalia/` on macOS) and the vault in its `settings.json`, and the dev build shares that directory with the release build. A second instance of the installed app also hands off to the owner's running one through the single-instance lock. If you really need to run the app, set both `NOTES_DATA_DIR` and `NOTES_DIR` to fresh temporary directories. `<binary> version` is safe: it only prints the version.
- Never install, replace or quit the app in `/Applications`, and never touch the owner's vault or data directory.
- Never change these without the owner's decision, because installed copies and users' scripts depend on them: the `name`, `identifier` and `urlSchemes` in [mygo.json](mygo.json) (the data directory is named after the app, and installed copies are registered under the identifier and the `marginalia://` scheme), the release asset names (the `expected` list in [release.yml](.github/workflows/release.yml) and the README tables), the default API port 8190, the token and auth rules for `/api/*`, `/api/app/*` and `/mcp`, and the data directory layout.
- Never commit build output: `build/`, `.mygo/` or anything under `internal/webui/dist/` except `.keep`.

## Project layout

A Go backend with a React frontend, packaged as one desktop binary by [MyGo](https://github.com/egoist/mygo) (the version is pinned in `go.mod` and run with `go tool mygo`). There is no cgo, so every platform cross-compiles.

| Path | Contents |
| --- | --- |
| `main.go` | Subcommands: no argument starts the desktop app, then `serve`, `mcp`, `version` |
| `internal/config` | Defaults → `settings.json` → `NOTES_*` environment variables; secret files |
| `internal/vault`, `knowledge`, `chats`, `gitrepo` | Note I/O and path safety, index and graph, AI chat records, git history and sync |
| `internal/ai` | OpenAI-compatible client, chat with note context and tools, the "organize vault" agent |
| `internal/mcp` | MCP server (HTTP, stdio, forwarding to the running app) |
| `internal/magpie` | Magpie gateway probe and CLI calls |
| `internal/server` | Routes, auth, `openapi.json`, the local API listener |
| `internal/webui` | Embeds the frontend build from `internal/webui/dist` |
| `internal/desktop` | MyGo window, menus, deep links, the `Native` service |
| `frontend/` | React + CodeMirror + KaTeX + Mermaid, built with Vite; tests use Vitest |
| `mygo.json` | App name, identifier, version and packaging metadata |
| `flake.nix`, `flake.lock` | Nix build of the Linux desktop app from source |
| `scripts/genicon` | Generates `resources/icon.png` |
| `.github/workflows/ci.yml` | CI on every push to `main` and every PR |
| `.github/workflows/release.yml` | Builds, signs, tags and publishes a release after its release PR is merged |
| `.github/workflows/pr-review.yml` | The "Merge checks" job on every PR |
| `.github/MAINTAINERS` | GitHub logins whose PRs are not external |
| `scripts/prepare_release.py` | Version bump, CHANGELOG and release notes |
| `scripts/release_check.py` | Decides whether there is a version to release (used by `release.yml`) |
| `scripts/pr_gate.py`, `pr_report.py` | The merge check rules and their PR comment |
| `tests/` | Tests of these scripts (Python standard library only) |

When you change a `Native` method or event, run `go tool mygo generate` to regenerate `frontend/src/lib/mygo.ts`. `mygo dev` and `mygo build` also do this.

## Build, test and lint

Needs Go (the version in `go.mod`, currently 1.27.5) and Node.js 22 (CI's version; newer also works). Run everything from the repository root.

```sh
python3 -B -m unittest discover -s tests     # release and PR check scripts
npm --prefix frontend ci                     # frontend dependencies
npm --prefix frontend test                   # Vitest (frontend/src/**/*.test.jsx)
go vet ./...
go tool mygo vet .                           # checks the Native bindings
CGO_ENABLED=0 go test ./...
npm --prefix frontend run build:app          # Vite build into internal/webui/dist (git-ignored)
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
npm --prefix frontend audit --omit=dev --audit-level=high
go tool mygo build                           # desktop package for this platform, in build/<os>-<arch>/
```

These are exactly the steps of the `Test and build` CI job, in order, plus the desktop package. All of them passed on macOS arm64 when this file was written. `go tool mygo build` on macOS produces `Marginalia.app` and `marginalia-<version>-arm64.dmg`. Don't open them (see above).

CI also runs:

- **Windows vault path safety** on `windows-latest`: `go test ./internal/vault -run 'Test(UnsafeWindowsComponents|ResolveRejectsWindowsAliases)' -v`. On other systems these tests skip or test less, so a green local run doesn't prove the Windows path checks.
- **Nix build** on PRs only, and only when `flake.nix`, `flake.lock`, `go.mod`, `go.sum`, `frontend/package.json` or `frontend/package-lock.json` change. It runs `nix build -L .#default --no-link` in the `nixos/nix:2.36.1` Docker image. Nix isn't usually installed locally; if Docker is available, run the same command as the workflow.

Cross-platform packages: `go tool mygo build -platform "darwin/arm64,darwin/amd64"`, `"windows/amd64,windows/arm64"` (needs `makensis` for the installer) and `"linux/amd64,linux/arm64"`. The release workflow runs these, so you normally don't need them locally.

If CI fails and the cause isn't clear, reproduce locally with `go vet ./...` and `CGO_ENABLED=0 go test ./...` first, then the other steps above.

Lint: there is no linter config. CI's checks are `go vet`, `mygo vet`, govulncheck and npm audit. CI doesn't enforce gofmt, but the tree is gofmt-clean: `gofmt -l .` (ignoring `frontend/node_modules`) should print nothing. Run `gofmt -w` on the Go files you change.

### Dependency changes

- The Go linker decides the oldest macOS the executables support, and a Go upgrade can raise it. `macos.minimumSystemVersion` in `mygo.json` must say the same (`TestMacOSMinimumVersion` checks it). When it changes, update the README table, add a line under `### 升级注意` in the CHANGELOG, and tell the owner that `depends_on macos:` in the Homebrew cask must change too.
- After any change to `go.mod` or `go.sum`, update `vendorHash` in [flake.nix](flake.nix), or the Nix build fails. Get the new hash from the error of `nix build .#default.goModules` (set `vendorHash = pkgs.lib.fakeHash;` first), run in the same `nixos/nix:2.36.1` image as CI.
- `frontend/package.json` pins exact versions and uses `overrides` to keep Mermaid's KaTeX on the top-level version. Keep the lockfile diff limited to the packages you meant to change.
- Dependabot alerts: fix them with the smallest upgrade that closes them, list each alert in the PR, and add a CHANGELOG line under 安全.

## Releases

### Version and semver

- The version lives only in `version` in [mygo.json](mygo.json). Only a release PR changes it. `flake.nix` reads it from `mygo.json`, and `main.go` embeds it (shown by `<binary> version`). `frontend/package.json` has its own unused `version` (`0.1.0`); leave it alone.
- Bug fixes, security fixes and dependency upgrades get a **patch** release (`0.2.4` → `0.2.5`). New user-facing features get a **minor** release (`0.2.x` → `0.3.0`). Changes that break existing vaults, settings, the API or MCP need the owner's decision first.

### When to release

Release a small version as soon as merged changes are worth one: a user-visible fix, a security fix or a feature. Don't batch them for weeks. Check what is unreleased with `git log --oneline $(git describe --tags --abbrev=0)..origin/main` and `python3 scripts/prepare_release.py pending`, which counts the lines under `未发布`. A release needs green CI on `main`.

### How to release

Merging the release PR is the only step. Never push a tag, write the notes or publish by hand.

1. From the latest `origin/main`, create the release PR (use `minor` for new features):

   ```sh
   git fetch origin && git switch -c release/next origin/main
   version=$(python3 scripts/prepare_release.py prepare --bump patch)
   git branch -m "release/v$version"
   python3 scripts/prepare_release.py notes "$version"     # read what will be published
   git commit -am "Release v$version" && git push -u origin "release/v$version"
   gh pr create --title "Release v$version" --body "Release v$version"
   ```

   `prepare` bumps `mygo.json` and moves the `未发布` entries under `## vX.Y.Z - YYYY-MM-DD`. If the notes read badly, edit that CHANGELOG section in the PR. The branch must be named `release/vX.Y.Z` and the PR may only change those two files.
2. Squash-merge it once CI and Merge checks are green.
3. When CI passes on `main` for that commit, the [release workflow](.github/workflows/release.yml) builds and signs all platforms from it, checks that exactly the 14 expected assets exist, tags the commit `vX.Y.Z`, uploads everything to a draft titled `Marginalia 拾页 vX.Y.Z`, downloads the assets again to compare them, and publishes the release as Latest. Until that last step nothing is public except the tag. PRs merged after the release PR wait for the next release.
4. The last job opens a PR in [cliecy/homebrew-tap](https://github.com/cliecy/homebrew-tap) that updates `Casks/marginalia.rb`. If `TAP_TOKEN` is missing or refused, the release still succeeds and the run shows a warning with the version and both SHA-256 values: update the cask by hand, or fix the token and re-run that job.
5. Check the run (`gh run list --workflow release.yml --limit 3`), and that `gh api repos/cliecy/Marginalia/releases/latest --jq .tag_name` gives `vX.Y.Z`.

**If a release fails**, fix the cause through a PR if there is one. Every later passing CI run on `main` retries a version that has no published release. To retry at once, run `gh workflow run release.yml`. A retry builds the same release commit with the release and signing scripts from the latest `main`, continues with a tag that already points at that commit, and replaces a leftover draft. If the app code itself must change, or the tag points at another commit, release the next patch version instead of moving the tag. If CI failed on the release commit because of a flaky runner, re-run that CI run.

**To test the pipeline**, run `gh workflow run release.yml -f dry_run=true`. It builds, signs and checks the current version from its release commit, even if it is already released, but doesn't tag, publish or touch Homebrew. The assets, checksums and notes are in the run's `release` artifact for 7 days.

The jobs that sign or publish use the GitHub environment `release`, which only `main` may use. The secrets are `MACOS_RELEASE_P12` and `MACOS_RELEASE_PASSWORD` (see [macos-signing.md](.github/macos-signing.md)) and the optional `TAP_TOKEN` (contents and pull requests, read and write, on cliecy/homebrew-tap).

### Release notes

`scripts/prepare_release.py notes X.Y.Z` writes them in Simplified Chinese from the CHANGELOG section of that version, so what matters is the CHANGELOG lines:

- `## 用户可见变化`: the entries under 新功能, 改进, 修复, 安全 and 变化, each with its heading as a prefix.
- `## 升级注意`: the entries under an optional `### 升级注意` heading in the CHANGELOG, or a line saying that installing over the old version is enough, then the fixed macOS and Windows signing notes. Use that heading when users must do something or a default, asset name or requirement changes.
- `## 开发与发布`: the entries under 开发与发布.
- A `Full Changelog` link that compares with the previous version.

If the signing or installation steps change, update the fixed text in the script.

### CHANGELOG

[CHANGELOG.md](CHANGELOG.md) is in Chinese and starts with a `## 未发布` section. Every merged PR adds one line to it, in the PR itself, under a `### ` heading (新功能, 改进, 修复, 安全, 变化 or 开发与发布), ending with the PR number, for example `(#12)`. Say what changed for the user, not how the code changed: the lines are published as the release notes. An extra `### 升级注意` group holds what users must do when they upgrade.

## Issues and pull requests

Check open items regularly:

```sh
gh issue list --state open
gh pr list --state open
gh pr checks <number>
```

Reply in the language the person wrote in. Most users write Chinese.

Triage:

- **Merge** an external PR that meets the bar below. Squash-merge it (`gh pr merge <number> --squash`) and add its CHANGELOG line if the author didn't.
- **Ask the owner** about feature requests that change scope or defaults, anything about security, auth, tokens, signing or licensing, anything in the "Never change without the owner" list, and anything you aren't sure about. Ask through your coordinator, or in the issue if there is none, and wait before acting.
- **Reply** to questions (the README answers most of them), duplicates (link the original) and bug reports that need more information. Ask for the platform, app version (`<binary> version` or the About menu), steps to reproduce and the relevant lines from the log folder (menu 帮助 → 显示日志文件夹). Ask people to remove note contents, tokens and API keys first. Never ask for their vault, `settings.json` or secret files.
- **Fix** confirmed bugs in a PR of your own with a test where practical, and link the issue. Close an issue only when the fix is released or the reporter confirms.

An external PR can be merged when all of these hold:

- CI is green.
- The change is clear, focused and within the project's scope: an Obsidian-compatible Markdown knowledge base with AI, git history, and local REST/OpenAPI/MCP access.
- It doesn't touch `LICENSE`, `.github/`, the release and PR check scripts in `scripts/`, the version in `mygo.json`, or anything in the "Never change without the owner" list above.
- It doesn't bundle unrelated changes, build output, lockfile churn or local settings.
- Dependency changes come with the matching `vendorHash` update, and user-visible changes come with a CHANGELOG line and README updates where the README describes the behaviour.

If a PR meets everything except a small fix, ask the author to make it. Don't push to their branch without asking.

### Merge checks

The [PR checks workflow](.github/workflows/pr-review.yml) runs `scripts/pr_gate.py` from `main` on every PR and checks the rules that can be read from file names and changed lines. It never runs scripts from the PR and uses no secrets. It sets one label and one comment, and its **Merge checks** job fails unless the result is `ready-to-merge`:

| Label | Meaning |
| --- | --- |
| `ready-to-merge` | No rule stops it. CI and a code review are still needed. |
| `needs-changes` | A user-visible change has no Chinese CHANGELOG line, the PR contains build output, or a release PR is incomplete |
| `needs-owner` | An external PR touches `LICENSE`, `.github/` or the release and PR check scripts, a PR changes the app identity or version in `mygo.json`, or a release PR changes other files |
| `blocked` | The PR contains a key or certificate file |

Two labels adjust the result, and adding or removing either re-runs the job. `owner-approved` accepts a `needs-owner` result; add it only when the owner has decided, and new commits remove it. `no-changelog` skips only the CHANGELOG rule, for changes users cannot notice.

Fork PRs get a read-only token, so they may have no label or comment, but the job result still counts. The job definition itself comes from the PR, so read any change to `.github/` before trusting a green result.
