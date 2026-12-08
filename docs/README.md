# ZKE 文档

这里收录 ZKE 的产品、架构、功能、安全与开发规划文档。

ZKE 是 AI 原生的 Kubernetes 云操作环境：Server + Agent 连接各处集群，Console 以顶部全局栏、分组菜单和单一工作区
组织能力，AIOps 作为常驻其中的运维 Agent 与人共用同一套权限与审计。整体定位与边界见产品愿景。

## 产品

- [产品愿景与设计原则](product/vision.md)
- [Console 布局调整实施方案](product/console-layout-implementation.md)：顶部全局栏、左侧分组菜单、单一工作区与云策登录品牌
- [产品预览图清单](images/product-preview/README.md)：截图规范与待补充的占位图

## 部署

- [部署指南](deployment.md)：Docker、Docker Compose、Helm 与第一个集群接入

## 架构

- [系统架构](architecture/overview.md)
- [Server + Agent 架构](architecture/server-agent.md)
- [Agent 注册与连接](architecture/agent-enrollment-and-connection.md)
- [Phase 2 Server–Agent 协议设计](architecture/agent-protocol-phase-2.md)
- [Phase 3 可观测性架构设计](architecture/observability-phase-3.md)
- [Phase 4 AIOps：架构设计](architecture/ai-phase-4.md)
- [AIOps Agent 运行时与上下文设计](architecture/ai-agent-runtime.md)
- [应用作用域与资源模型](architecture/resource-model.md)
- [技术基础设计](architecture/technical-foundation.md)

## 功能

- [集群接入管理](features/agent-management.md)
- [容器服务](features/container-service.md)
- [容器服务资源读取性能优化方案](features/container-service-performance-optimization.md)：统一 Agent Informer 缓存、精简列表、概览聚合与 QUIC 压缩的设计、实现状态与基准结果
- [Helm 应用](features/helm.md)
- [自定义应用](features/custom-applications.md)
- [终端](features/terminal.md)
- [平台配置](features/platform-settings.md)
- [可观测性平台](features/observability.md)
- [容器监控指标覆盖](features/observability-metric-coverage.md)
- [AIOps](features/ai-assistant.md)

## 安全

- [安全与权限](security/authorization.md)
- [Server OpenAPI 3.1 契约](../api/openapi/zke-server.v1.yaml)

## 规划

- [Roadmap](roadmap.md)
