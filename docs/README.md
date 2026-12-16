# YCE 文档

这里收录云策 YCE 的产品、架构、功能、安全与开发规划文档。

- [云策 YCE 与原始版本的修改对照](../CHANGES.md)

云策 YCE 是 AI 原生的 Kubernetes 云操作环境：Server + Agent 连接各处集群，Console 以顶部全局栏、分组菜单和单一工作区
组织能力，AIOps 作为常驻其中的运维 Agent 与人共用同一套权限与审计。整体定位与边界见产品愿景。

## 产品

- [产品愿景与设计原则](product/vision.md)
- [Console 布局调整实施方案](product/console-layout-implementation.md)：顶部全局栏、左侧分组菜单、单一工作区与云策登录品牌
- [产品预览图清单](images/product-preview/README.md)：截图规范与待补充的占位图

## 部署

- [部署指南](deployment.md)：Docker、Docker Compose、Helm、第一个集群接入与模型出站（直连、动态域名与稳定代理）

## 架构

- [系统架构](architecture/overview.md)
- [Server + Agent 架构](architecture/server-agent.md)
- [Agent 注册与连接](architecture/agent-enrollment-and-connection.md)
- [Phase 2 Server–Agent 协议设计](architecture/agent-protocol-phase-2.md)
- [Phase 3 可观测性架构设计](architecture/observability-phase-3.md)
- [Phase 4 AIOps：架构设计](architecture/ai-phase-4.md)
- [AIOps Agent 运行时与上下文设计](architecture/ai-agent-runtime.md)
- [AIOps 回答质量与平台验收程序](architecture/aiops-acceptance.md)（运行、盲评、平台回归与故障矩阵）
- [云策 YCE AIOps 统一演进与开发方案 v1.5](architecture/YCE-AIOps-final-design-v1.5.md)（DeepFlow 选型、两种接入路径、采集权限与诊断收益验收）
- [云策 YCK AIOps 统一演进与开发方案 v1.4](architecture/YCK-AIOps-final-design-v1.4.md)（YCK 独立交付、全栈可观测产品可选接入与联合验收）
- [YCE AIOps 统一演进与开发方案 v1.3](architecture/YCE-AIOps-final-design-v1.3.md)（整体技术复审、分阶段交付与生产验收）
- [YCE AIOps 统一演进与开发方案 v1.2](architecture/YCE-AIOps-final-design-v1.2.md)（全新部署、K8sGPT 规则融合与 HolmesGPT 双向 MCP 受控调查）
- [YCE AIOps 统一演进与开发方案 v1.1](architecture/YCE-AIOps-final-design-v1.1.md)（基于 ZKE 的新平台规划与技术可行性复审）
- [YCE AIOps 如何引入 K8sGPT 与 HolmesGPT](architecture/aiops-k8sgpt-holmesgpt.md)（规则复用、专业复核、接入边界与对照评测）
- [应用作用域与资源模型](architecture/resource-model.md)
- [技术基础设计](architecture/technical-foundation.md)

## 功能

- [集群接入管理](features/agent-management.md)
- [容器服务](features/container-service.md)
- [容器服务资源读取性能优化方案](features/container-service-performance-optimization.md)：统一 Agent Informer 缓存、精简列表、概览聚合与 QUIC 压缩的设计、实现状态与基准结果
- [Kubernetes Describe 与 K8sGPT 诊断覆盖对照](features/kubernetes-describe-k8sgpt-coverage.md)：按资源类型列出已覆盖、可复用、需新增与不适用的规则，以及数据与缓存缺口
- [Helm 应用](features/helm.md)
- [自定义应用](features/custom-applications.md)
- [终端](features/terminal.md)
- [平台配置](features/platform-settings.md)
- [可观测性平台](features/observability.md)
- [容器监控指标覆盖](features/observability-metric-coverage.md)
- [基于日志规律自学习的故障预测](features/self-learning-failure-prediction.md)（设计提案）
- [AIOps](features/ai-assistant.md)

## 安全

- [安全与权限](security/authorization.md)
- [网络边界与安全通信](security/network-boundaries.md)：分区、通信矩阵、NetworkPolicy、动态模型域名最小权限出站、证书轮换与验收清单
- [数据与密钥管理](security/data-and-key-management.md)：数据分类、主密钥、静态加密、轮换与恢复、备份边界
- [安全审计与日志](security/audit-and-logging.md)：事件字段、授权查询、受控导出、归档完整性、投递失败与留存
- [应用安全与入侵防护](security/application-protection.md)：输入验证、CSRF、SSRF、重放、提示注入与资源耗尽
- [Server OpenAPI 3.1 契约](../api/openapi/yce-server.v1.yaml)

## 规划

- [Roadmap](roadmap.md)
