# 更新日志

本文件记录 Marginalia 拾页每个版本中用户能感觉到的变化。每合并一个 PR，就在「未发布」里加一条；发版时 `scripts/prepare_release.py` 把「未发布」改成版本号和日期，GitHub Release 的说明也由这里的内容自动生成。维护流程见 [AGENTS.md](AGENTS.md)。

版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)：修 bug 发 patch，加新功能发 minor。

## 未发布

### 变化
- macOS 发行版开始使用固定自签证书，后续更新沿用同一签名。应用未经 Apple 公证，从旧版升级时可能需要重新授权。(#8)

### 开发与发布
- 发版改为自动完成：合并发版 PR 后，由 GitHub Actions 构建、签名、打标签、生成说明并发布；每个 PR 增加合并检查。(#9)

## v0.2.5 - 2026-12-20

### 安全
- 升级依赖，修复 6 个 Dependabot 安全提醒：前端 vite 7.3.8（开发服务器远程代码执行）、KaTeX 0.18.2（Mermaid 内嵌的 KaTeX 也统一到这个版本）、semver 6.3.2；Go 依赖 klauspost/compress 1.20.2、cloudflare/circl 1.6.3。(#4)

### 开发与发布
- 新增 `AGENTS.md`（仓库维护指南）和本更新日志。(#5)
- Release 工作流里的 GitHub Actions 钉到提交 SHA，与 CI 一致；Go 代码统一 gofmt 格式；README 更正 Nix flake 的说明（从源码构建）。(#6)

## v0.2.4 - 2026-12-16

### 修复
- 编辑笔记时，如果一次保存还没完成就把内容改回原样，可能没有把最终内容写回磁盘（潜在丢稿）。(#3)

### 开发与发布
- 前端新增自动化测试（vitest，含笔记保存竞态的回归测试），CI 每次运行。
- Release 流程改为先建草稿、所有平台产物校验齐全后再公开发布。
- `flake.lock`、`flake.nix`、`go.mod` 或前端依赖变化时，PR 的 CI 会运行 Linux Nix 构建。

## v0.2.3 - 2026-12-16

### 安全
- 加固笔记库访问：拒绝越出笔记库的路径和 Windows 上的保留名、别名路径；git 操作同样加固。
- Go 升级到 1.27.5，修复 govulncheck 报告的 7 个标准库漏洞。

### 变化
- Windows 安装包改名为 `marginalia-setup-<版本>-<架构>.exe`，macOS 磁盘映像改名为 `marginalia-<版本>-<架构>.dmg`（此前是 `Marginalia.Setup.…exe` 和 `Marginalia.….dmg`）。
- 新增 Nix flake（x86_64 / aarch64 Linux）：`nix run` 从源码构建桌面版，带上 WebKitGTK 运行依赖和 GTK 文件夹选择框需要的 GSettings schema。
- MyGo 升级到 v0.11.1。

### 开发与发布
- 新增 CI：Go vet、MyGo 绑定检查、Go 测试、govulncheck、前端构建与 npm audit，以及 Windows 路径安全测试。(#2)

## v0.2.2 - 2026-11-17

### 新功能
- AI 对话可以调用内置工具：只读查询笔记库，并以可审阅的差异卡片提出笔记修改，可以逐条或批量应用。

## v0.2.1 - 2026-10-28

### 新功能
- 提供 Windows（NSIS 安装包、便携 zip）和 Linux（deb、tar.gz）桌面版；`marginalia serve` 增加 Windows 构建。
- 文件树和右侧面板可以拖动调整宽度，双击恢复默认。

### 改进
- 重构 AI 上下文：笔记库以「精简目录 + 重点笔记全文」两层提供给模型，减少重复发送。

### 修复
- `marginalia serve` 未设置 `NOTES_LOGIN_USER` 时，输入正确密码也无法登录。

## v0.2.0 - 2026-10-27

首个发布版本：macOS 桌面版（dmg）和 Linux 上的无界面 `marginalia serve`（tar.gz）。
