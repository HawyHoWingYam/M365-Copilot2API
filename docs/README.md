# M365-Copilot2API Documentation

本目录收录 M365-Copilot2API 的项目状态、工程审计、安全治理、可靠性改进和后续路线图文档。

> 注意：本目录索引目前依据已确认的项目状态及审计文档整理。新增、重命名或归档文档后，请同步更新本文件。

## Start Here

建议按以下顺序阅读：

1. `project-status-2026-10.md`：了解项目当前状态、已完成事项、已知风险及下一阶段优先级。
2. `audit-2026-08-07-robustness.md`：了解并发安全、连接生命周期、错误恢复和持久化可靠性问题。
3. `audit-2026-08-07-performance.md`：了解同步 I/O、WebSocket 阻塞、缓存管理及内存风险。

## Project Status

### `project-status-2026-10.md`

**用途**

- 汇总当前开发及治理进度
- 记录已完成的安全、稳定性和性能改进
- 维护尚未解决的生产风险
- 定义下一阶段工程优先级

**适用读者**

- 项目负责人
- 技术负责人
- 开发及运维人员
- 安全和架构评审人员

## Engineering Audits

### `audit-2026-08-07-robustness.md`

**关注范围**

- Token Refresh 并发控制
- WebSocket 和 SSE 生命周期
- Goroutine 与连接泄漏
- 错误恢复机制
- Graceful Shutdown
- 原子持久化
- Race Detection

**适用读者**

- Go 开发人员
- SRE / 运维人员
- 负责并发及可靠性治理的工程师

### `audit-2026-08-07-performance.md`

**关注范围**

- 请求路径同步写盘
- WebSocket 阻塞
- Session Resolver 和缓存管理
- 附件上传内存放大
- 持久化吞吐量
- 热路径性能瓶颈

**适用读者**

- 性能优化负责人
- Go 开发人员
- 架构师
- SRE / 运维人员

## Current Engineering Status

| 领域 | 当前判断 |
|---|---|
| P0 安全加固 | 大部分完成 |
| P0 稳定性治理 | 大部分完成 |
| P1 性能优化 | 部分完成 |
| P1 可观测性 | 基本未开始 |
| P2 企业能力 | 尚未开始 |

## Implemented Controls

### Security

- SSRF 防护，仅允许 HTTPS，并阻断内网、Loopback 和 Link-Local 地址
- API Key 使用 hash 和 prefix 存储
- Response Pool 租户隔离
- Debug 日志递归脱敏
- 错误回显收敛

### Reliability

- 原子落盘
- 持久化框架统一治理
- Session Resolver LRU 限制
- Conversation 生命周期修复
- Recover Middleware
- Graceful Shutdown

## Known Risks

1. 同一账号并发刷新 Token 时可能产生惊群
2. WebSocket / SSE 写入路径可能悬挂
3. 附件上传可能造成内存放大
4. Race Detection 尚未形成完整验证闭环
5. M365 Access Token 和 Refresh Token 可能仍以明文存储
6. 默认管理员密码机制尚未彻底移除
7. 请求路径仍可能存在同步持久化瓶颈

## Recommended Roadmap

### 1. Token Refresh Singleflight

以账号 ID 作为 singleflight key，同一账号只允许一个刷新请求执行，其他请求等待并复用结果。

需要覆盖以下测试场景：

- 并发刷新成功
- 刷新失败
- 等待方取消请求
- 上游超时
- 失败结果是否缓存及缓存时长

### 2. WebSocket / SSE Lifecycle

建议实现：

- Reader Goroutine
- Request Context 与连接关闭联动
- Write Deadline
- 客户端断开检测
- Graceful Exit
- Goroutine 泄漏测试

### 3. Race Test and CI Gate

在 CI 中执行：

```bash
go test -race ./...
```

重点覆盖：

- Token Refresh
- Session Resolver
- Conversation Lifecycle
- 持久化及 Background Flusher
- WebSocket / SSE 连接关闭

Race failure 应作为合并阻断条件。

### 4. Asynchronous Persistence

目标架构：

```text
Request
  -> Memory Update
  -> markDirty
  -> Background Flusher
  -> Atomic Rename
```

必须明确：

- 批量写入周期及队列上限
- Shutdown Flush
- 写入失败重试
- 连续失败告警
- 崩溃恢复语义
- 数据丢失窗口

### 5. Prometheus and Grafana

建议至少提供以下指标：

- Request Rate
- Error Rate
- Request Duration
- Token Refresh Success / Failure
- Session Hit Rate
- Context Cache Hit Rate
- Account Utilization
- WebSocket Connection Count
- Persistence Flush Duration / Failure

### 6. OpenTelemetry

建议覆盖：

- HTTP 请求链路
- Token Refresh
- Copilot 上游调用
- WebSocket / SSE 生命周期
- 持久化队列和 Flush 操作

### 7. Token Encryption at Rest

Access Token 和 Refresh Token 应采用 envelope encryption。

主密钥应来自独立的 Secret Store，例如：

- Azure Key Vault
- AWS KMS
- HashiCorp Vault
- Kubernetes Secrets 配合外部 KMS

主密钥不得与密文保存在同一配置文件或数据文件中。

### 8. RBAC and Multi-Tenancy

建议定义：

- Administrator
- Operator
- Read-only User

并验证以下资源的租户边界：

- Account Pool
- Response Cache
- Logs
- Metrics
- Administrative APIs

## Document Maintenance

每份工程文档建议包含以下元数据：

```yaml
owner: team-or-person
type: status | audit | design | runbook | adr
status: current | superseded | archived
last_verified: YYYY-MM-DD
related_prs: []
related_adrs: []
```

维护规则：

1. 文档内容变更后更新 `last_verified`
2. 被替代的文档标记为 `superseded`，并注明替代文档
3. 历史审计文件保留日期，避免覆盖原始结论
4. 当前状态统一记录在最新的 `project-status-YYYY-MM.md`
5. 架构决策使用 ADR，避免只记录在状态报告中
6. 每次发布前验证文档结论是否与当前代码 HEAD 一致
