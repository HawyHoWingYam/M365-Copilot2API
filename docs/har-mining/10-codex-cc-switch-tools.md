# 10 Codex + CC Switch 本地工具链路

本报告记录 Codex 经 CC Switch 接入 M365-Copilot2API 时，本地文件工具不可用的排查结论。报告基于仓库源码、仓库已有端到端工具测试、上游 Issue #105、CC Switch 官方路由文档，以及 2026-11-07 本机的脱敏配置元数据。它不包含 API key、OAuth token、完整请求体或个人日志内容。

## 结论

1. **本地文件由 Codex 客户端执行，不由 M365-Copilot2API 读取。** 网关的职责是把 Responses 请求转换为内部请求，并把工具调用返回给客户端；客户端执行本地 `exec` 后，再把工具结果发回网关。把文件上传到 M365 或挂载到网关不是 Codex 本地工作区工具的替代品。

2. **本机当前存在两层协议转换。** Codex 的配置指向 CC Switch 的 `http://127.0.0.1:15721/v1`，而 CC Switch 当前 Codex provider 元数据为 `apiFormat = "openai_chat"`，后端地址指向网关 `http://127.0.0.1:4141/`。这表示 Codex 的 Responses 请求先经过 CC Switch 的 Chat Completions 转换，再转回 Responses。CC Switch 官方文档把原生 Responses 上游单独定义为 `Responses (native)`，该模式不需要本地协议转换。

3. **网关当前工具规划模式是 `native`。** `/Users/karashawy/.config/m365-copilot2api/settings.json` 的持久化值为 `native`，运行中的网关进程没有 `M365_TOOL_PLANNING_MODE`、`M365_DATA_DIR` 或 `M365_SETTINGS_FILE` 覆盖，因此按 `internal/web/settings.go` 的加载逻辑使用该设置。仓库报告 09 的实测显示，当前 M365 部署中的 `native` 没有产生客户端工具调用，而 `router` 可用。

4. **Issue #105 最直接的成功线索是切换 `M365_TOOL_PLANNING_MODE=router`。** 2026-10-15 的评论报告该设置解决了本地工具问题；维护者在 2026-10-16 说明网关自身不能访问本地文件，且上游对客户端自定义插件的支持不稳定。Issue 仍为 Open；2026-10-22 的“Docker + Codex 正常”没有单独证明 Docker 是修复原因。

5. **Codex `additional_tools` 解析修复已经在当前仓库历史中。** commit `fe3f8ee` 解析 Responses `input` 中的 `additional_tools`，展开 `namespace`，并保留自定义 `exec`；其回归测试覆盖了命名空间工具、顶层工具和自定义工具输出。因此在改代码前，应先确认正在运行的未跟踪二进制包含该提交或等价实现。

## 推荐配置顺序

### A. 先切换网关规划模式，保持 CC Switch 原样做验证

当前 Settings 页面没有暴露 `toolPlanningMode` 控件，但服务端的 `/api/admin/settings` 支持部分 `PUT` 合并并热更新。登录网关管理控制台后，在同源浏览器开发者工具执行：

```js
await fetch('/api/admin/settings', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ toolPlanningMode: 'router' })
}).then(r => r.json())
```

随后读取 `GET /api/admin/settings`，确认 `settings.toolPlanningMode` 为 `router`。报告 09 中写的是 `POST`，但当前实现和测试要求 `PUT`。通过管理 API 热更新不需要重启；仅设置环境变量时才需要在启动网关前设置并重启。**第一轮保留 Codex → CC Switch → 网关现有路由，不同时改两个变量。**

在已信任的项目目录执行只读任务：

> 请读取当前仓库 README.md 的第一个标题，并列出当前目录下的文件。只读，不要上传文件，不要修改或创建任何文件。

如果 Codex 本地工具因此正常工作，说明网关 `native` 规划模式是主要原因，先保持该修复，不需要更改 CC Switch provider 格式。

### B. 若 router 仍失败，再单独隔离 CC Switch 协议转换

M365-Copilot2API 已提供 `/v1/responses`。在 CC Switch 的 Codex provider 高级选项中将 **Upstream Format** 改为 **Responses (native)**，Base URL 使用：

```text
http://127.0.0.1:4141/v1
```

不要填写完整的 `/responses` 路径。确认 CC Switch 注入的是网关「API Keys」页面生成的 API key；网关 API 不接受管理员密码代替 API key。

CC Switch 官方文档说明，Responses-native provider 会直连上游，不经过本地 `15721` 代理的协议转换。保存后再用同一只读任务测试：如果直连成功而原 `openai_chat` 代理路径失败，协议转换层就是差异点。此模式会失去 `15721` 本地代理计量/路由转换及相关故障转移能力。

如果必须保留 `15721` 代理，应在 CC Switch 侧使用或实现 Responses 原样透传，并为 Codex 自定义工具场景增加回归测试，覆盖 `additional_tools`、`namespace` 下的 `exec`、工具 SSE 事件、输出回传和多轮调用。

## 如果必须保留 CC Switch 的 15721 代理

做一次只改变 provider 格式的 A/B 测试：

- A：Codex → `15721/v1` → CC Switch `openai_chat` 转换 → 网关。
- B：CC Switch 的 `Responses (native)` provider → 网关 `4141/v1`，绕过协议转换。

如果 B 成功而 A 失败，修复方向在 CC Switch：使用 Responses 原样透传，或为转换器补齐以下回归覆盖：

- `input[].type = "additional_tools"`；
- `namespace` 下的自定义 `exec`；
- `custom_tool_call` 和 `response.custom_tool_call_input.*` 流事件；
- `function_call_output` / `custom_tool_call_output` 多轮回传；
- `previous_response_id` 和连续工具轮次。

不要先在 M365-Copilot2API 中重复实现一套 CC Switch 的协议转换。若 A、B 都失败，则先查运行二进制版本、网关是否真正使用 `router`，再查 Codex 的 workspace trust、approval 和 sandbox 设置。

## 代码审查结论

- `internal/web/protocol_compat.go` 已有 Codex 工具声明展开和自定义 `exec` 转换。
- `internal/web/codex_responses.go`、`internal/web/protocol_handlers.go` 已有 Responses 工具事件输出与连续工具轮次处理。
- `internal/web/tool_planning.go` 的实际默认值是 `native`，而 README 和报告 09 曾写成 `router` 默认值；这是文档漂移，不建议在没有性能/兼容性回归前直接改代码默认值。
- `webapp/src/pages/Settings.tsx` 没有 `toolPlanningMode` 控件；当前最小改动是通过已有管理 API 热更新。后续可以增加显式控件，但应同时标注 `router` 的延迟成本和 `native` 在当前部署中的兼容性限制。

## 来源

- [M365-Copilot2API Issue #105](https://github.com/HEXUXIU/M365-Copilot2API/issues/105)
- [工具规划模式报告 09](https://github.com/HEXUXIU/M365-Copilot2API/blob/main/docs/har-mining/09-tool-planning-modes.md)
- [Codex additional_tools 修复 fe3f8ee](https://github.com/HEXUXIU/M365-Copilot2API/commit/fe3f8eeeea1fd4f7b1bdaecdff9042e3179ecc52)
- [CC Switch Codex routing guide](https://github.com/farion1231/cc-switch/blob/main/docs/guides/codex-deepseek-routing-guide-en.md)
- `internal/web/tool_planning.go`
- `internal/web/settings.go`
- `internal/web/protocol_compat.go`
- `internal/web/responses_additional_tools_test.go`
- `internal/web/custom_tools_test.go`

## Plan mode 与读写结果的边界

Codex 的 Plan mode 是客户端 collaboration mode，不是 M365-Copilot2API 的上游规划模式。网关只负责 Responses 请求、工具声明、工具调用和工具结果的转换；它不会直接读取或写入 Codex 的本地 workspace。实际本地文件操作由 Codex 的 `exec_command` 执行。

对一次参考会话的逐条核对结果如下：

- Plan turn 只执行了读取命令；用户随后请求写文件时，会话已经回到 default mode。
- 写入命令的 `CommandExecution` 返回 `exit_code=0`，且目标文件随后确实存在并可读。
- 工具回传的 `aggregated_output` 为空，并不等于命令失败；空 stdout 仍可能代表成功写入。客户端应在写操作后另发一次 `stat`、`ls -l` 或受限读取作为独立验证。
- 模型不能仅凭自然语言“已写入”确认文件状态，也不应在工具返回成功后声称工具不可用。

因此排查应分别记录 Codex rollout 中的 `turn_context`、`function_call`、`function_call_output`、`CommandExecution`、`exit_code` 和独立文件检查结果。若这些字段互相矛盾，应先修复 Codex/CC Switch 的工具结果呈现或模型判断，不要把本地文件访问移到 M365 网关中。

当前网关配置的有效工具规划模式还可能来自持久化 `settings.json`；`GET /api/admin/settings` 返回 `toolPlanningModeEffective` 和 `toolPlanningModeSource`，用于区分 `persisted`、`environment` 与 `default`。修改 `M365_TOOL_PLANNING_MODE` 后若持久化值仍存在，应先通过管理 API 修改或删除持久化字段，再重启验证。
