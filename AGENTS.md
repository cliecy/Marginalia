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
| `.github/workflows/release.yml` | Builds and publishes a release when a `v*` tag is pushed |

When you change a `Native` method or event, run `go tool mygo generate` to regenerate `frontend/src/lib/mygo.ts`. `mygo dev` and `mygo build` also do this.

## Build, test and lint

Needs Go (the version in `go.mod`, currently 1.27.5) and Node.js 22 (CI's version; newer also works). Run everything from the repository root.

```sh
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

- After any change to `go.mod` or `go.sum`, update `vendorHash` in [flake.nix](flake.nix), or the Nix build fails. Get the new hash from the error of `nix build .#default.goModules` (set `vendorHash = pkgs.lib.fakeHash;` first), run in the same `nixos/nix:2.36.1` image as CI.
- `frontend/package.json` pins exact versions and uses `overrides` to keep Mermaid's KaTeX on the top-level version. Keep the lockfile diff limited to the packages you meant to change.
- Dependabot alerts: fix them with the smallest upgrade that closes them, list each alert in the PR, and add a CHANGELOG line under 安全.

## Releases

### Version and semver

- The version lives only in `version` in [mygo.json](mygo.json). The release workflow fails if the tag isn't `v` + that version. `flake.nix` reads it from `mygo.json`, and `main.go` embeds it (shown by `<binary> version`). `frontend/package.json` has its own unused `version` (`0.1.0`); leave it alone.
- Bug fixes, security fixes and dependency upgrades get a **patch** release (`0.2.4` → `0.2.5`). New user-facing features get a **minor** release (`0.2.x` → `0.3.0`). Changes that break existing vaults, settings, the API or MCP need the owner's decision first.

### When to release

Release a small version as soon as merged changes are worth one: a user-visible fix, a security fix or a feature. Don't batch them for weeks. Check what is unreleased with `git log --oneline $(git describe --tags --abbrev=0)..origin/main` and the `未发布` section of CHANGELOG.md. A release needs green CI on `main`.

### How to release

The [release workflow](.github/workflows/release.yml) runs when a `v*` tag is pushed. It can also be re-run on an existing tag with `gh workflow run release.yml -f tag=vX.Y.Z`.

1. Open a release PR from the latest `origin/main`, titled `Release vX.Y.Z`. It bumps `version` in `mygo.json` and renames the CHANGELOG `## 未发布` section to `## vX.Y.Z - YYYY-MM-DD`, with a new empty `## 未发布` above it. Squash-merge it once CI is green.
2. Tag the merge commit and push the tag:

   ```sh
   git fetch origin && git tag vX.Y.Z origin/main && git push origin vX.Y.Z
   ```

3. The workflow first creates a **draft** release titled `Marginalia 拾页 vX.Y.Z` with GitHub's generated notes. Then four jobs build and upload the assets (macOS, Windows, Linux, `serve`), and the `publish` job checks that all 14 expected assets exist and are non-empty before it makes the release public. Nobody has to publish it by hand.
4. Put the real release notes in while the builds run. The draft appears within a minute (`gh release view vX.Y.Z --json isDraft,body`). Write your notes above the generated `## What's Changed` and `**Full Changelog**` part, which stays at the bottom, and apply them with `gh release edit vX.Y.Z --notes-file notes.md`. If the release was published before you got there, edit it the same way.
5. Watch the run: `gh run list --workflow release.yml --limit 1`, then `gh run watch <run-id>`.
6. After it finishes, check:
   - `gh release view vX.Y.Z --json isDraft,assets --jq '.isDraft, (.assets | length)'` gives `false` and `14`.
   - `gh api repos/cliecy/Marginalia/releases/latest --jq .tag_name` gives `vX.Y.Z`, and `gh release list --limit 2` shows `Latest` on it. (`gh release view` has no `isLatest` field.)
   - The asset names match the previous release apart from the version: `marginalia-<v>-{amd64,arm64}.dmg`, `marginalia-setup-<v>-{amd64,arm64}.exe`, `marginalia-v<v>-windows-{amd64,arm64}.zip`, `marginalia_<v>_{amd64,arm64}.deb`, `marginalia-<v>-linux-{amd64,arm64}.tar.gz` and `marginalia-serve-v<v>-{linux,windows}-{amd64,arm64}.{tar.gz,zip}`.
   - The notes render correctly on the release page and match the CHANGELOG section.
   - The CI run for the release commit on `main` is green.

If a build job fails, fix the cause on `main` through a PR. If the tag's code doesn't need to change (for example a flaky runner), re-run the failed jobs with `gh run rerun <run-id> --failed`. If the code needs to change, release the next patch version instead of moving the tag.

### Release notes

Existing release notes are in Simplified Chinese (v0.2.4 is the model: `gh release view v0.2.4`). Write them in Chinese, built from the CHANGELOG section for the version:

```markdown
## 用户可见变化
- 修复：<one line per change a user can notice, saying what changed for them, not how the code changed>
- 新功能：…
- 安全：…

## 升级注意
- <changed defaults, renamed assets, new requirements, anything users must do; write 无 if nothing>
- macOS 版是 ad-hoc 签名、未公证，首次打开需要右键 →「打开」；Windows 安装包未签名，SmartScreen 提示时选「更多信息 → 仍要运行」。

## 开发与发布
- <CI, build and dependency changes that users don't notice>

<GitHub's generated "What's Changed" and "Full Changelog" stay here>
```

### CHANGELOG

[CHANGELOG.md](CHANGELOG.md) is in Chinese and starts with a `## 未发布` section. Every merged PR adds one line to it, in the PR itself, under 新功能, 改进, 修复, 安全, 变化 or 开发与发布, ending with the PR number, for example `(#12)`. When you release, write the GitHub release notes from the `未发布` section, then rename it as described above.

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
- It doesn't touch `LICENSE`, `.github/workflows/release.yml`, the version in `mygo.json`, or anything in the "Never change without the owner" list above.
- It doesn't bundle unrelated changes, build output, lockfile churn or local settings.
- Dependency changes come with the matching `vendorHash` update, and user-visible changes come with a CHANGELOG line and README updates where the README describes the behaviour.

If a PR meets everything except a small fix, ask the author to make it. Don't push to their branch without asking.
