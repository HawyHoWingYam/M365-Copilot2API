# M365-Copilot2API 详细实施计划

## 背景
基于现有 README、架构说明以及已完成的安全、稳健性、性能审计报告，制定下一阶段工程化改进计划。

## 第一阶段（P0）安全加固

### 目标
消除高风险默认配置与潜在接管风险。

### 工作项
1. 强制管理员密码初始化
   - 移除默认 admin123 回退逻辑
   - 首��次启动未配置密码直接拒绝启动
   - 提供 bootstrap 初始化流程

2. 管理接口保护
   - 增加登录限速
   - 增加失败锁定策略
   - 增加审计日志

3. 敏感数据保护
   - 密码改为 bcrypt/argon2 存储
   - Token 加密落盘
   - API Key 加密存储

### 验收标准
- 无默认密码可登录
- 密码文件不再明文存储
- 暴力破解具备限速机制

---

## 第二阶段（P0）稳定性治理

### 目标
降低数据损坏和会话��异常风险。

### 工作项
1. 锁内写盘改造
   - LastUsedAt 内存更新
   - 异步批量刷新
   - 定时落盘机制

2. Session Resolver 优化
   - 分桶索引
   - 减少全量 Jaccard 扫描
   - 热会话缓存

3. WebSocket 生命周期治理
   - 独立 reader goroutine
   - ctx cancel 联动
   - 优雅退出机制

### 验收标准
- 高并发下无锁竞争放大
- 请求取消响应时间 < 1 秒
- Session 查询复杂度明显下降

---

## 第三阶�段（P1）性能优化

### 目标
提升吞吐能力和资源利用率。

### 工作项
1. Debug Middleware 优化
   - 默认关闭
   - 限制最大捕获长度
   - 流式脱敏

2. 缓存体系建设
   - Model Cache
   - Account Cache
   - Session Metadata Cache

3. 数据结构优化
   - 减少 JSON 重复反序列化
   - 复用 Buffer Pool
   - 减少内存复制

### 指标
- CPU 降低 20%+
- 内存降低 15%+
- P95 延迟下降 30%+

---

## 第四阶段（P1）可�观测性建设

### 工作项
1. Prometheus Metrics
2. Grafana Dashboard
3. OpenTelemetry Tracing
4. Structured Logging

### 核心指标
- Request Rate
- Error Rate
- Session Hit Rate
- Context Cache Hit Rate
- Account Utilization
- WS Connection Count

---

## 第五阶段（P2）企业级能力

### 工作项
1. 多租户支持
2. RBAC 权限模型
3. API Key 配额体系
4. 审计中心
5. 企业 SSO

---

## 建议里程碑

### Milestone 1（1-2 周）
- 安全问题修��复
- 锁内写盘治理
- WS 生命周期优化

### Milestone 2（2-3 周）
- 性能优化
- Cache 改造
- Debug 重构

### Milestone 3（2 周）
- Prometheus
- Grafana
- Tracing

### Milestone 4（3-4 周）
- 企业级能力
- 多租户
- RBAC

## 最终目标
将项目从个人/小团队自托管网关提升为可支持企业级生产部署的 OpenAI/Anthropic Compatible Gateway。
