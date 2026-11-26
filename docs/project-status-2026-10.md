# M365-Copilot2API 项目状态与下一阶段优先级（2026-10）

## 项目当前状态

M365-Copilot2API 已从概念验证阶段进入工程化治理阶段。

安全、稳定性与部分性能问题已经完成治理，当前工作的重点应从新增功能转向可靠性、可观测性与生产级运营能力建设。

---

## 已完成的关键治理工作

### 安全

已完成：

- SSRF 防护，禁止访问内网、回环、链路本地及云元数据地址，仅允许 HTTPS 下载。
- API Key 不再明文落盘，改为 hash + prefix 存储。
- Response Pool 按租户隔离。
- Debug 日志递归脱敏。
- 错误回显收敛。
- Admin Session 增加容量控制与淘汰机制。

仍未完成：

- M365 Access Token / Refresh Token 仍为明文存储。
- 默认管理员密码机制未彻底移除。

---

### 稳定性

已完成：

- 原��子落盘。
- 持久化框架统一治理。
- Session Resolver LRU 上限。
- Conversation Manager 生命周期修复。
- Recover Middleware。
- Graceful Shutdown。
- 多项并发与锁问题修复。
- go vet 锁拷贝问题修复。

当前剩余风险：

1. Token 并发刷新惊群。
2. SSE 写路径悬挂。
3. 附件上传导致的内存放大风险。
4. race 检测尚未完成验证。

---

### 性能

已完成：

- 字符串流式拼接 O(n²) 修复。
- Session Resolver 数量上限。
- 原子落盘改造。

仍未完成：

#### P0

- 锁内写盘彻底移出请求路径。
- LastUsedAt 异步刷新。

#### P1

- Debug Middleware 优化。
- Buffer Pool 复用。
- Cache 体系建设。

---

## HAR 挖掘结论

### Tool Planning Mode

| 模式 | 状态 |
|--------|--------|
| router | ✅ 可用 |
| native | ❌ 当前部署不可用 |

生产环境建议：

```json
{
  "toolPlanningMode": "router"
}
```

native 模式在当前部署条件下缺乏有效证据支撑。

---

## 与实施计划对照

| 阶段 | 状态 |
|--------|--------|
| P0 安全加固 | 大部分完成 |
| P0 稳定性治理 | 大部分完成 |
| P1 性能优化 | 部分完成 |
| P1 可观测性 | 基本未开始 |
| P2 企业能力 | 尚未开始 |

---

## 最新优先级建议

### Priority 1

#### Token Refresh Singleflight

目标：

- 同一账号只允许一个 Refresh 流程执行
- 其他请求复用刷新结果

收益最大，改动最小。

---

### Priority 2

#### WebSocket / SSE 生命周期治理

包括：

- Reader Goroutine
- Context Cancel 联动
- Write Deadline
- 优雅退出

解决：

- Goroutine 泄漏
- 连接泄漏
- 请求取消延迟

---

### Priority 3

#### 持久化异步化

目标架构：

```text
请求线程
    ↓
仅修改内存
    ↓
markDirty
    ↓
后台批量刷盘
```

替代同步写盘路径。

---

### Priority 4

#### 可观测性建设

- Prometheus
- Grafana
- OpenTelemetry
- Structured Logging

目标：

- 请求可观测
- 性能可观测
- 容量可观测
- 故障可观测

---

## 综合判断

M365-Copilot2API 已基本完成从个人项目向生产级 API Gateway 的第一轮治理。

后续最值得投入资源的方向：

1. Token Refresh 并发控制
2. WS/SSE 生命周期治理
3. 异步持久化
4. Observability（Prometheus + OTel）

完成上述工作后，项目将更接近企业��级 OpenAI / Anthropic Compatible Gateway 的目标。
