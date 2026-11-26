# macOS Codex + M365 Copilot 快速配置

这个流程让每位同事在自己的 Mac 上运行一份本地网关，并用自己的 Microsoft 365 Copilot 账号授权。网关默认只监听本机 `127.0.0.1`，不会把账号、refresh token 或 API key 发给其他同事。

> `gpt-5.6-reasoning` 已经是网关内置模型，并路由到 `Gpt_5_6_Reasoning`。脚本不会把它伪装成 `gpt-6.1-sol`，也不会修改网关源码。

## 需要准备的资料

同事需要：

- macOS，以及已安装的 Codex CLI；
- 自己有权限使用的 M365 Copilot 账号；
- 一个本机网关管理员密码（脚本会隐藏输入）；
- 浏览器完成 Microsoft 登录和授权；
- 可选：CC Switch。它不是必需依赖。

**不要提供给同事：**你的 `accounts.json`、refresh token、`M365_MASTER_KEY`、管理员密码或 API key。每个人都应当创建自己的本地状态。

## 一键安装

脚本会下载 GitHub Release 的正式 macOS 二进制，按 `uname -m` 选择架构并验证 `checksums.txt`。它不会使用仓库中带有 `-gpt61`、`-namespaces`、`-reliability` 或 `-subagent` 后缀的实验二进制。

建议先下载仓库并检查脚本内容，再运行：

```bash
git clone https://github.com/HEXUXIU/M365-Copilot2API.git
cd M365-Copilot2API
chmod +x scripts/setup-macos-codex.sh
scripts/setup-macos-codex.sh install
```

脚本也支持指定正式 Release：

```bash
scripts/setup-macos-codex.sh install --release-tag v0.7.3
```

如果要使用已经下载或本地编译的 arm64 二进制：

```bash
scripts/setup-macos-codex.sh install --binary ./m365-copilot2api-darwin-arm64
```

Apple Silicon（M1/M2/M3/M4/M5）使用 `darwin-arm64`；Intel Mac 使用 `darwin-amd64`。脚本会拒绝架构不匹配的二进制。

## 安装过程中会发生什么

1. 脚本要求输入本机网关管理员密码；该密码不会显示在终端。
2. 脚本生成一次 `M365_MASTER_KEY`，并把它保存在本机受保护的运行时文件中。它不能被丢失，否则已保存的 refresh token 无法解密。
3. 网关安装为当前用户的 LaunchAgent，并只监听 `127.0.0.1:4141`。
4. 脚本打开本地控制台：`http://127.0.0.1:4141`。
5. 在控制台执行：
   - 登录管理员控制台；
   - 打开「账号」并点击「开始授权」；
   - 使用同事自己的 Microsoft 账号完成浏览器登录；
   - 如果浏览器最后显示空白页或错误页，从地址栏复制完整 callback URL，粘回控制台；
   - 等待账号出现在账号列表。
6. 脚本通过本地管理 API 创建一个只用于 Codex 的 API key，并只写入本机受保护文件；它不会把 key 打印出来。
7. 脚本生成独立 Codex profile，默认模型为 `gpt-5.6-reasoning`。

Microsoft 登录需要由账号持有人完成；脚本不会收集或要求输入 Microsoft 密码。

## 启动 Codex

安装成功后使用脚本生成的 launcher：

```bash
~/.local/bin/codex-m365
```

它会加载独立 profile，并只向这个 provider 注入 `M365_API_KEY`。它不会把通用 `OPENAI_API_KEY` 写入 shell，也不会覆盖原来的 `~/.codex/config.toml`。

模型目录中会有：

```text
gpt-5.6-reasoning
```

如果已经打开了 Codex 常驻进程，先退出当前 Codex，再执行：

```bash
codex app-server daemon restart
~/.local/bin/codex-m365
```

也可以查看网关状态：

```bash
scripts/setup-macos-codex.sh status
```

## CC Switch（可选）

只使用这个 M365 provider 时，不需要 CC Switch，直接使用 `codex-m365` 最简单。

如果同事已经使用 CC Switch，在 CC Switch UI 中新增或编辑 Codex provider：

```text
名称：M365 Copilot 2 API
Base URL：http://127.0.0.1:4141/v1
Upstream/API Format：Responses (native)
Model：gpt-5.6-reasoning
API Key：脚本生成的本机 Codex key
```

不应直接编辑 CC Switch 的 SQLite 数据库。CC Switch 可能会重写它管理的 `~/.codex/config.toml` 或 `cc-switch-model-catalog.json`；脚本生成的独立 profile 和 `codex-m365` launcher 不依赖这些文件，因此可以作为稳定的直连方式保留。

如果需要在 CC Switch UI 粘贴 API key，而不想把 key 显示在终端，可以使用 macOS 剪贴板：

```bash
pbcopy < ~/.config/m365-copilot2api/codex-api-key
```

完成后及时清理剪贴板内容，不要把 key 发到聊天或提交到仓库。

## 本地文件和安全

默认文件位置：

```text
~/.local/lib/m365-copilot2api/m365-copilot2api  # 正式网关二进制
~/.local/lib/m365-copilot2api/run-gateway.sh    # 私有启动 wrapper
~/.local/bin/codex-m365                         # Codex launcher
~/.config/m365-copilot2api/                     # 网关数据目录
  accounts.json                                 # 加密账号数据
  api-keys.json                                 # API key 哈希
  codex-api-key                                 # 仅本机保存的明文 key
  admin-password-bootstrap                      # 本机 bootstrap 管理员密码
  runtime.env                                   # 私有路径、主密钥和启动设置
  server.log / server-error.log                 # 私有日志
~/.codex/m365-copilot.config.toml               # 独立 Codex profile
~/.codex/m365-copilot-model-catalog.json        # 独立模型目录
```

脚本创建的 secrets、profile 和日志使用 `0600`；目录使用 `0700`。管理员 bootstrap 文件和 Codex API key 是敏感文件，不要同步到云盘或共享给同事。

## 管理和卸载

```bash
scripts/setup-macos-codex.sh status
scripts/setup-macos-codex.sh restart
scripts/setup-macos-codex.sh stop
scripts/setup-macos-codex.sh start
```

卸载服务、launcher 和独立 Codex profile，但保留账号与 secrets：

```bash
scripts/setup-macos-codex.sh uninstall
```

确认不再需要本机账号后，才手动删除数据目录：

```bash
rm -rf ~/.config/m365-copilot2api
rm -rf ~/.local/lib/m365-copilot2api
```

## 常见问题

### Codex 列表没有 `gpt-5.6-reasoning`

使用 `~/.local/bin/codex-m365`，而不是已经由 CC Switch 改写过的默认 `codex` profile。必要时重启 Codex app-server：

```bash
codex app-server daemon restart
~/.local/bin/codex-m365
```

### 端口被占用

脚本不会杀掉未知进程。先查看：

```bash
lsof -nP -iTCP:4141 -sTCP:LISTEN
```

结束确认属于旧安装的进程，或用另一个 loopback 端口重新安装：

```bash
scripts/setup-macos-codex.sh install --listen 127.0.0.1:4142
```

随后 CC Switch 或其他客户端的 Base URL 也要使用新的端口。

### API key 丢失

网关只持久化 key 的哈希，脚本保存的明文 key 丢失后无法恢复。不要直接反复创建 key；登录控制台撤销旧的 `Codex CLI (local)` key 后重新运行脚本，让脚本创建一个新的 key。

### 想确认脚本本身是否正常

不需要真实 M365 账号即可运行离线 E2E 测试：

```bash
scripts/test-macos-codex-setup.sh
```

该测试使用临时 HOME、临时端口、本地编译的网关、隔离的 Codex profile，以及被 egress guard 限制为 loopback 的 OAuth/Responses mock。它覆盖正式 release 资产/checksum 安装、默认 LaunchAgent plist 生命周期、API key 与模型目录、真实 Codex CLI 发往本地 mock 的 Responses 请求、PKCE callback/token exchange、密钥权限、端口冲突、丢失 API key 和卸载保护；不会连接 Microsoft 或其他外网，也不会触碰当前用户的 Codex 或 CC Switch 状态。真实 M365 请求仍需账号持有人明确授权，并应单独进行低成本人工验收。

## 重启电脑后的操作

本机已经安装了 macOS LaunchAgent。正常情况下，登录 macOS 后网关会自动启动，**不需要再次运行 `./m365-copilot2api`**，也不需要重新授权 Microsoft 账号。

### 1. 登录后检查网关

打开终端执行：

```bash
cd ~/Documents/github/M365-Copilot2API
scripts/setup-macos-codex.sh status
```

正常输出应包含：

```text
LaunchAgent loaded: .../Library/LaunchAgents/com.m365.copilot2api.plist
gateway reachable at http://127.0.0.1:4141; API key accepted
```

也可以确认 4141 只有一个监听进程：

```bash
lsof -nP -iTCP:4141 -sTCP:LISTEN
```

如果状态显示 `LaunchAgent not loaded` 或网关不可达，执行：

```bash
scripts/setup-macos-codex.sh start
scripts/setup-macos-codex.sh status
```

如果仍然不可达，先查看错误日志，再重启受管服务：

```bash
tail -n 80 ~/.config/m365-copilot2api/server-error.log
scripts/setup-macos-codex.sh restart
```

### 2. 使用 M365 Copilot worker

网关正常后，父 Claude Code 可以调用只读 worker：

```bash
~/.local/bin/m365-copilot-worker \
  --dir "$PWD" \
  "只读检查当前项目。可以读取文件和运行只读命令，不要修改、创建或删除文件；最后报告实际执行的命令和结果。"
```

直接启动独立 Codex profile：

```bash
~/.local/bin/codex-m365
```

worker 默认使用：

- 模型：`gpt-5.6-reasoning`
- 协议：`Responses (native)`
- 网关：`http://127.0.0.1:4141/v1`
- 工具权限：只读沙箱

只有明确需要子 Agent 修改工作区时，才使用：

```bash
~/.local/bin/m365-copilot-worker \
  --write \
  --dir "$PWD" \
  "请完成指定修改，并在修改后运行相关测试验证。"
```

父 Agent 和 worker 不应同时修改同一批文件。需要修改时，优先让 worker 使用独立 Git worktree，审查 `git diff` 后再合并。

### 3. CC Switch 的使用边界

CC Switch 是可选的 provider/profile 管理工具，不是网关启动器，也不是本地命令执行器。重启后不需要先打开 CC Switch，`codex-m365` 可以独立工作。

如果通过 CC Switch 管理 M365 provider，必须使用：

```text
Base URL: http://127.0.0.1:4141/v1
Upstream/API Format: Responses (native)
Model: gpt-5.6-reasoning
```

不要把 M365 provider 配置成 `openai_chat` 再经过额外转换层，也不要把 M365 的 `ANTHROPIC_BASE_URL` 写入父 Claude Code 的全局配置；否则父 Agent 也会被切换到 M365，而不是保持“Claude 父 Agent → M365 子 Agent”。

### 4. 端口被占用时

不要直接重复启动二进制。先确认占用者：

```bash
lsof -nP -iTCP:4141 -sTCP:LISTEN
```

如果是本安装的 LaunchAgent，使用：

```bash
scripts/setup-macos-codex.sh restart
```

只有在确认占用者是旧的临时 `m365-copilot2api` 进程时，才终止它，然后再启动受管服务。不要终止未知进程，也不要删除数据目录。

### 5. 重要文件不要删除

以下文件保存了本机网关状态，重启后会继续使用：

```text
~/.config/m365-copilot2api/master-key
~/.config/m365-copilot2api/runtime.env
~/.config/m365-copilot2api/accounts.json
~/.config/m365-copilot2api/api-keys.json
~/.config/m365-copilot2api/codex-api-key
~/.local/lib/m365-copilot2api/m365-copilot2api
~/.local/bin/codex-m365
~/.local/bin/m365-copilot-worker
```

特别是 `master-key` 丢失后，已有账号的 refresh token 可能无法解密；`codex-api-key` 丢失后，网关只剩 API Key 哈希，原明文 key 无法回读。不要把这些文件提交到 Git、同步到公共云盘或发给其他人。

### 6. 更新源码后二进制的注意事项

LaunchAgent 使用的是安装目录中的二进制，不是仓库根目录下临时编译的文件。修改源码并重新编译后，需要重新安装当前版本：

```bash
cd ~/Documents/github/M365-Copilot2API
go build -trimpath -o m365-copilot2api ./cmd/server
scripts/setup-macos-codex.sh install --binary ./m365-copilot2api --skip-auth-wait
scripts/setup-macos-codex.sh status
```

这个命令会复用现有账号、主密钥和 API Key，不应重新生成 `master-key`。
