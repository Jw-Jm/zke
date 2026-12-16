# ZKE AIOps 统一演进与开发方案

**版本：** v1.0（最终设计方案）\
**源码基线：** `Jw-Jm/zke` / `661122335a6200d8eafe4c30eab26e30e610748c`（2026-12-09）\
**适用对象：** ZKE 平台、算法、测试及部署团队\
**建议归档：** `docs/architecture/aiops-evolution.md`\
**状态：** 开发指导；新增能力、接口名称与配置均为拟议设计，不代表已实现或已通过生产验收。

## 0. 目标与原则

ZKE 是统一的 AI 原生 Kubernetes 云操作环境，围绕感知、检测、预测、调查、决策、执行、验证和持续优化构建 AIOps 闭环，同时具备反应式故障处理、主动调查和预测式风险管理能力。

- **唯一主 Agent：** ZKE 原生 `airuntime` 负责所有 AIOps Turn 的推理循环、工具调度、权限、审批、轨迹及审计。
- **专业能力解耦：** 确定性 Analyzer 负责异常事实检测，独立预测算法服务负责资源预测、异常检测与故障风险预测，LLM 负责关联证据、调查、解释和决策辅助。
- **复用与最小化：** 优先复用 ZKE 现有资源服务、缓存、Evidence、Skills、监控 App、告警底座与写入链路；按实际需求增加模块，不重复建设基础设施。
- **可插拔数据源：** 支持内置与外部可观测性数据源；不绑定特定厂商、算法语言或机器学习框架。
- **统一安全边界：** 固定会话 Cluster、逐次授权、外部工具严格只读；集群变更只经 ZKE 原生安全执行体系。
- **全链路加密：** 所有基于 HTTP 的接口一律 HTTPS（包括内网、MCP 和 Webhook），非 HTTP 链路保留原生加密协议。
- **可验证演进：** 每项能力独立开发和验收，算法团队与平台团队通过稳定接口并行推进。

## 开发任务总览

本章提炼全部 28 项开发工作，按优先级及专项组织，作为任务分工与实施入口。具体设计见后续各章，完整任务说明及实施依赖见第 11 节，验收要求见第 12 节。任务编号与第 11 节保持一致；各项均为计划交付能力，并非已实现功能。

### P0：确定性诊断与评测

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 1 | Analyzer 能力盘点 | 对照 K8sGPT 与现有 `kubernetesdescribe`，形成规则覆盖、数据依赖、缓存字段和实际缺口清单。 |
| 2 | 确定性诊断增强 | 复用 Findings 与纯规则，补齐必要检查，明确正常、异常、不适用及数据不足的语义。 |
| 3 | 集群健康扫描 | 实现 `scan_cluster_health`，支持固定集群内缓存优先的批量扫描、分页、去重、Coverage、Evidence 和预算控制。 |
| 4 | Agent Evals | 建立可复现故障场景、工具回放、真实集群评测及改造前后对比基线。 |

### P1：专业调查与工具扩展

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 5 | Evidence 增强 | 统一证据标识、资源身份、时间范围、数据来源及完整性，确保历史访问、导出和模型上下文受当前权限约束。 |
| 6 | CompositeToolSet | 组合原生与外部只读工具，复用 Runtime 授权、审批、审计和生命周期管理，保证同一 Turn 工具契约一致。 |
| 7 | 外部 MCP 接入 | 通过 HTTPS Streamable HTTP 接入审核后的只读工具，落实白名单、凭证、数据隔离、超时和输出限额。 |
| 8 | 可观测性底座复用 | 支持内置与外部数据源，优先复用已有指标、日志和告警系统，保留原生查询及监控能力。 |
| 9 | 外部 Skills | 支持管理员只读 `skills_dir`，加载经过审核且依赖工具可用的专业运维技能。 |
| 10 | 专业 RCA | 增强影响范围分析、候选根因假设、证据与反证验证以及不确定性表达。 |
| 11 | 变更效果验证 | 结合资源状态、Event、Metrics、Logs 与业务 SLI，区分资源就绪和业务恢复。 |

### P2：主动 AIOps 与人机协作

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 12 | 告警自动触发 | 复用 Alertmanager，通过 HTTPS Webhook、固定集群映射与任务准入启动自动只读调查。 |
| 13 | 定时巡检 | 对指定集群执行周期性健康和容量检查，仅在必要时启动 AI 深入调查。 |
| 14 | 自动化安全控制 | 建立显式可撤销委派、工具白名单、去重、冷却、并发与配额限制、取消、重启恢复及审计。 |
| 15 | 共享调查记录 | 在 Project 内按访问者当前权限共享自动调查结果和证据，保持原始记录不可篡改。 |
| 16 | 人工接管 | 基于已授权摘要创建个人会话，由值班人员以本人权限继续取证、审批、修复和验证。 |

### P3：生态扩展与自治运维

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 17 | Trace 接入 | 复用现有 OpenTelemetry 采集链路，按需接入 Trace 存储与查询并关联指标、日志和资源。 |
| 18 | 外部专业工具生态 | 按需接入 K8sGPT、HolmesGPT Toolsets、Grafana、GitOps、GPU 及中间件等受控只读能力。 |
| 19 | Incident 事故管理 | 在共享调查基础上逐步实现事故聚合、生命周期、影响范围、修复记录与复盘。 |
| 20 | 有限自动修复 | 在评测与安全门禁达标后，以独立策略限制低风险修复动作，复用原生预检、授权、审批及验证链路。 |

### 预测能力专项（与平台开发并行）

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 23 | 预测算法统一接入 | 建设独立预测算法服务，通过 HTTPS Prediction Adapter 与 CompositeToolSet 提供五类稳定预测工具，统一授权、作用域及结果契约。 |
| 24 | 资源预测与容量规划 | 预测 CPU、Memory、GPU、Storage、Network、RDMA 等资源趋势、容量需求、缺口及阈值到达时间。 |
| 25 | 异常检测与故障预测 | 基于多源观测和历史故障识别异常及未来风险，输出故障类型、风险等级、时间窗口和关键影响因素。 |
| 26 | 预测结果可视化 | 复用现有监控 App、资源详情及 AIOps 界面展示预测曲线、区间、风险、异常时间线和证据。 |
| 27 | 预测驱动的主动运维 | 将预测风险指标通过 HTTPS 写入授权指标空间，复用告警系统触发自动只读调查及预防性维护建议。 |
| 28 | 算法生命周期与评测 | 算法训练、模型更新和评测独立于 ZKE Agent Runtime，形成 Prediction Evals 与 Agent Evals 两个评测层级。 |

### 伴随开发与交付

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 21 | ARM64 离线部署 | 提供麒麟 V10、Linux ARM64、Kubernetes 1.28 环境的离线构建、镜像、版本锁定、部署及升级说明。 |
| 22 | 测试与安全回归 | 全程执行功能、集成、规模及安全回归测试，确保权限隔离、诊断正确性、资源预算和原有能力兼容。 |

**实施顺序：** P0 先建立规则和评测基础；P1 完善证据、工具、数据源及专业调查；P2 打通主动调查与人工接管；P3 按实际需求扩展生态及有限自治。预测算法可独立并行研发，任务 23、24、26 对应 P1 接入，任务 25、27 对应 P2 预测预警，任务 28 贯穿全程；任务 21、22 伴随所有阶段交付。外部工具和预测服务须先明确数据作用域、HTTPS、权限和结果契约。

## 1. 当前实现与不变量

### 1.1 基线源码映射

| 现有模块 | 已有能力（基于静态阅读） | 下一步扩展点 |
|---|---|---|
| `pkg/server/kubernetesdescribe` | 对象、关联对象、Event、健康 Findings；规则覆盖 Pod、Node、工作负载、存储、网络和伸缩（AI 工具当前仅对 Pod/VPA/KEDA 返回 Findings） | 纯规则复用、批量健康扫描、覆盖率与可解释性 |
| `pkg/server/airuntime` | 自主多 Step 循环、并发读取、审批、上下文压缩、失败分类、有限子任务 | 新工具接入；复杂 RCA 的有界调查记录；后续任务入口 |
| `pkg/server/aitools` | Server 固定目录；资源、日志、指标、变更时间线、验证、Helm、Manifest、终端 | 扫描与证据查询工具；日志、外部只读连接器 |
| `pkg/server/aisession/trajectory.go` | append-only 轨迹；`Content`、`Target`、`Evidence`、`Subtask`、`View` | 兼容扩展证据引用与调查摘要，避免重做轨迹 |
| `pkg/server/aiskills` | Server 随版本发布的可信排查技能 | 专业技能与可测试的版本化发布流程 |
| `pkg/server/aimodel` | OpenAI Responses / Chat Completions 兼容端点 | 固定配置下评测、模型对比；暂不自动路由 |
| `pkg/server/store` | PostgreSQL 会话、轨迹、Turn 账本、用户反馈 | 需要持久化时才新增扫描/事故/委派记录 |
| `pkg/server/rbac` | Global/Tenant/Project 授权与作用域 | 原有权限复用；新增外部数据源/委派时单独设计 |
| `web/console/src/apps/aiops` | 对话、轨迹、评估、深链、审批 UI | 扫描结果、调查摘要、事故入口 |

与开发直接相关的基线源码现状：

- `describe_resource` 当前只对 Pod 调用 `DescribePod`；其他对象走 `DescribeResource` 的通用路径，只返回对象和 Event，不产生 Findings。VPA 与 KEDA 是显式例外。因此不能把该工具当作“所有 family 都已可诊断”。
- `pkg/server/kubernetesresource` 的通用 `ListResources` 以 full object 返回并支持 `limit/continue`，单次上限 500；`ListPodDetails` 可批量返回 Pod 详情，但仅返回截断布尔值，不返回下一页 token；其 `podDetail` 转换要求 Namespace 匹配，不能直接用于全 Namespace 扫描。Workload、Node、Storage 的列表接口只返回摘要，详情仍以单对象 `Get*` 为主。现有 `pkg/agent/resourcecache`、`kubernetesresource/summary_list.go` 与 `summary_objects.go` 已提供缓存摘要和分页；缓存字段是否满足规则输入须逐项核对。
- Event 读取走 `pkg/server/resourcewatch`，既有 describe 路径按对象 UID 单独取快照；集群级初始快照存在，但单次最多 500 条 Event，超出只能标记截断。
- 仓库没有可直接复用的签名扫描 Cursor 实现，也没有 `evals/` runner；Console 的“评估”Tab 只是 Turn 反馈统计。
- `aisession.Evidence` 已有 Kind、Cluster、Tenant/Project、Namespace、GVK、Name、ResourceVersion、Query/Expression、Container、From/To；没有 UID、ObservedAt 和完整性状态。轨迹每条正文上限 32 KiB、参数 4 KiB、Evidence 32 条，现有工具另有文本裁剪限制。
- 本机 ZKE 部署中已启用模型（Responses 协议），但 `ai_sessions` 与 `ai_turn_runs` 均为 0，尚无可比较的历史基线。

现有运行时默认预算（可配置）：Turn 20 分钟、40 Steps、120 次工具调用、同 Step 最多 10 个并发读取；最多 3 个并行子任务，分支各 8 Steps、24 次工具调用、5 分钟。新功能不得把已有预算乘上扫描对象数量或连接器数量。

现有 `ToolSpec` 已支持静态/条件权限、敏感标记及动态敏感判断、写操作标记、目标提取；Runtime 自动检查静态 `Permissions`，条件权限须由工具内部实际执行授权；`ToolInvocation` 的 ClusterID/UserID/TurnID/IdempotencyKey 由 Runtime 赋予；`ToolResult` 已有 Evidence、Failed、Denied、Trusted 等字段。优先在这些契约内演进，不另造平行工具注册与执行系统。

### 1.2 不可改变的架构边界

1. 会话固定 Tenant/Project/Cluster；模型不能输入另一个 Cluster ID，不能从一个会话跨集群调查或执行。多集群巡检未来可由平台调度器拆成独立单集群任务。
2. Server 不持有用户 kubeconfig，不直连目标 Kubernetes API Server；集群读写仍走目标 ZKE Agent。平台指标查询等沿已有 Server 服务路径处理。
3. `ai.run` 仅允许使用 AIOps，不代替资源、Event、日志、指标、审计或写入权限。每次调用及审批后重验当前授权；历史证据、缓存、导出、后台任务同样受约束。
4. 工具目录由 Server 维护；模型和会话不得注册工具、修改 Schema 或选择外部凭证。外部文本均为不可信数据，包括 MCP 返回、日志、Event、注解、外部 Runbook。
5. 结构化写操作优先，写入继续复用已有 DryRun、`preview_id`（适用的操作）、审批、身份保护、幂等与审计路径。实际提交不得接受可替换的预检参数。终端不是绕开这些规则的替代执行器；不得扩大现有终端权限。
6. 不自动读取或向模型传送 Secret 正文、平台凭证、kubeconfig；业务日志也可能意外包含凭证，需要过滤、限长、审计和管理员数据外发策略。不得宣称脱敏能保证发现所有秘密。
7. 轨迹保持 append-only；新状态如需更新应使用独立投影/领域记录，不能改写原始证据。读取失败、数据缺失、无异常、权限拒绝必须可区分。
8. Server 目前只支持单副本部署；本轮不以分布式调度、消息中间件、微服务或高可用重构作为前置条件。

## 2. 外部项目与数据源使用策略

| 参考对象 | ZKE 采用方式 |
|---|---|
| K8sGPT | 对照 Analyzer、规则与测试，优先原生补齐；按需接入已经存在的结构化检测结果 |
| HolmesGPT | 借鉴专业 RCA、Toolsets、Skills、Evals；仅通过受控只读接口复用有价值的能力 |
| Robusta | 借鉴事件聚合、触发、确定性富化和人机协作 |
| VictoriaMetrics、VictoriaLogs、VictoriaTraces | 作为可选的指标、日志与链路追踪数据源，优先复用已有部署 |
| vmalert、Alertmanager | 复用已有告警计算、路由、去重与通知能力 |
| OpenTelemetry | 复用现有采集和传输链路 |
| Grafana、GitOps、Kyverno、Trivy、Popeye 等 | 按需接入经过审核的只读能力 |
| Chaos Mesh、ITBench 等 | 用于隔离环境的故障实验及评测 |

外部项目不是 ZKE 的必装依赖。引用或移植上游代码前固定版本、核查许可证、依赖、接口与所需权限；不得用外部 Kubernetes/Helm 工具绕过 Agent、RBAC 和原生执行链路。

## 3. 总体架构

```mermaid
flowchart TD
  U[Console 人工交互] --> R[ZKE Native Runtime]
  T[定时巡检] --> A[显式委派与任务准入]
  AM[现有告警系统] -->|HTTPS Webhook| A
  A --> R
  R -->|HTTPS| L[LLM 推理服务]
  R --> S[内置与管理员 Skills]
  R --> C[CompositeToolSet]
  C --> N[原生 aitools / Analyzer / 健康扫描]
  C --> P[Prediction Adapter]
  C --> M[受控只读 Adapter / MCP]
  N -->|QUIC/mTLS| K[目标 ZKE Agent / Kubernetes]
  N -->|HTTPS| D[可观测性数据源]
  P -->|HTTPS| F[独立预测算法服务]
  M -->|HTTPS| X[外部专业工具服务]
  F -->|HTTPS| D
  X -->|HTTPS| D
  F -->|HTTPS 风险指标写入| D
  D --> AM
  N --> E[Evidence / 轨迹 / 审计]
  P --> E
  M --> E
  E --> R
  R --> J[调查结论 / 决策 / Console 深链]
  J --> W[原生预检 / 授权 / 审批 / 变更]
  W -->|QUIC/mTLS| K
  W --> V[效果验证与持续优化]
```

| 层次 | 职责 |
|---|---|
| 感知层 | Kubernetes、Metrics、Logs、Traces、Events、Audit 等授权数据 |
| 检测层 | 原生 Analyzer、健康扫描、确定性 Findings |
| 预测层 | 独立服务计算资源趋势、异常行为、未来故障风险 |
| 调查层 | 原生 Runtime、Skills、CompositeToolSet、Evidence、多源 RCA |
| 执行层 | ZKE RBAC、DryRun、审批、幂等、变更及审计 |
| 验证层 | Kubernetes 收敛、业务恢复、风险降低、评测与复盘 |

内部模块调用是进程内接口，并非额外网络服务。预测服务与 ZKE 独立部署，不构成第二个 Agent；其风险结果和证据与原生 Findings 统一进入 ZKE 调查流程，但保持不同语义。

## 4. 确定性诊断与健康扫描

### 4.1 需求与范围

`kubernetesdescribe` 已按 family 实现了 Pod、Node、工作负载、存储、网络和伸缩规则，但 AI 工具 `describe_resource` 目前只对 Pod（以及 VPA/KEDA）返回规则 Findings；其他对象仍走通用 describe，只返回对象与 Event。Phase A 的目标是无需模型逐个 describe 即可获得集群异常概览，因此优先直接复用各 family 的规则输入和纯规则，不将补齐 `describe_resource` 全部 family 路由作为扫描前置条件，不能沿用“工具已覆盖全部对象”的假设。本阶段候选范围为已有规则可直接应用的 Pod、Node、Deployment、StatefulSet、DaemonSet、Job、PVC、Service 等对象；A0 锁定首批实际支持的 Kind 与检查组，无法取得必要输入的规则明确标为未评估，不以覆盖数量为目标。Ingress/Gateway、HPA、KEDA 等分后续增量接入。未知 CRD 不得被标为健康。

先做**按需只读扫描**，不做常驻 watcher、不创建 Finding 数据库、不安装新 Operator、不使用 LLM 执行扫描、不做跨集群扫描，不要求完整拓扑图。

### 4.2 实现结构

- 扫描服务优先留在 `kubernetesdescribe`，复用各 `*Findings` 纯规则。typed detail 转换属于 `kubernetesresource`；必要时在该 package 增加最小分页详情接口或受控转换入口，不复制转换逻辑、不改变既有 `ListPodDetails` 签名。集群级 Pod 分页保留底层 ContinueToken，并用实际对象 Namespace 做校验；同时验证对象属于请求范围。
- A0 按规则核对缓存字段、同步状态和关联数据需求。缓存满足必要输入时优先复用现有 ResourceCache/summary；否则用有界 `ListResources`（full object、`limit/continue`、单次上限 500）或必要 Get，禁止新建独立 Informer、扩大常驻缓存或逐对象无界查询。Workload、Node、Storage 摘要不能当作完整详情。规则输入不足时，由扫描适配层记录未评估，不修改已有纯规则返回类型；详见 §4.4。
- 优先按 Kind 分页拉取列表；避免每个 Pod 都发一遍独立 `describe_resource`。Event 读取须独立满足 `cluster.event.read`；不能因有 `cluster.read` 就批量读取 Event。现有事件通道按对象 UID 取快照，集群级初始快照单次上限 500 条；扫描应使用一次有界批量快照并按 UID 关联，超过上限必须显式标记 `partial`，而不是逐对象 Stream 或在超限后静默丢弃。日志/Secret/终端不进入 Phase A 扫描。
- 扫描工具静态要求 `cluster.read`；将 `cluster.event.read` 列入 `ConditionalPermissions`，工具内部在 Event 读取前显式重验用户、Tenant/Project/Cluster 和该权限（声明本身不执行授权）。无 Event 权限仍可进行资源状态检查。每页续读、关联读取、返回缓存结果前均重验对应授权；授权变化则终止相关扫描并丢弃未输出结果。禁止 Secret 正文及其关联读取。
- 记录每条扫描工具结果的实际来源权限（由 Server 生成、随现有轨迹保存），历史正文、Evidence、导出、后续模型上下文均复用现有服务端授权路径。首期无需逐 Finding 脱敏：不能安全分离时，整体隐藏受影响的结果；对依赖该结果的摘要、结论和压缩上下文同样保守过滤或要求重新调查。来源不明时不得放行；不得修改原轨迹或宣称可撤回已经外发给模型的数据。
- 对关联数据明确资源版本、采集时间、快照范围；Kubernetes 多次 LIST 不构成一致性事务。不得将扫描称为全局一致快照。
- 在 `aitools` 注册工具，Runtime 继续负责审批、授权、时间预算与轨迹；扫描服务内部增加资源数、底层请求数、并发和字节预算，不应把一次 LLM 工具调用当作无限 I/O。
- 先不新增 Console 独立应用；AIOps 使用已有对话工具结果及对象 Evidence 深链。通过实际使用决定是否独立“健康中心”。

### 4.3 最小契约（示意，不是提交代码）

```go
// Scope 从 ZKE 已授权的上下文解析，绝不由模型填写。
type ScanRequest struct {
    Namespace string
    Kinds     []string
    Cursor    string // 不透明 Server 句柄
    Limit     int
}

type ScanResult struct {
    ScanID     string
    ObservedAt time.Time
    Coverage   []CoverageItem
    Findings   []FindingOccurrence
    NextCursor string
    Partial    bool // 已知缺失、失败或永久未覆盖
    Complete   bool // 声明范围内适用检查全部完成
    Issues     []ScanIssue
}
```

建议工具最小化：首批仅 `scan_cluster_health`，通过可选 Namespace/Kind 过滤完成集群或 Namespace 扫描；不急于新增 `scan_namespace_health`、`list_findings` 等同义工具。分页续读使用同一工具。后续有持久 Finding 生命周期时才引入 `list_findings` / `get_finding`。

工具参数建议：`namespace`、`kinds`、`limit`、`cursor`，拒绝未知字段。首期采用单 Server 内存中的有界、短生命周期扫描上下文，不新增数据库、签名 Cursor 或独立缓存系统。Cursor 为不可预测的 Server 生成句柄，绑定用户、Tenant/Project/Cluster、Turn、ScanID、规范化筛选条件及有效期；续读不得改变筛选条件，逐次重验授权。上下文仅保留当前 Kind/来源及底层分页位置、尚未输出的有界结果、覆盖进度与累计预算；不得直接把底层 token 暴露给模型。

当一页资源产生的 Findings 超过输出预算时，先续读剩余 Findings，再推进底层分页，保证无静默遗漏。单 Scan 串行推进；同一 Cursor 重试返回同页（先重验权限），并发续读不能重复推进。来源分页失效、权限变化、TTL 到期或 Server 重启时明确返回失效，重新扫描；不得在旧 Cursor 下切换缓存与实时列表。Turn 结束/取消或上下文过期时回收；限制活动扫描数、缓存字节和累计 I/O，达到上限明确拒绝或结束，不以分页绕过预算。

`NextCursor` 仅表示可续读；正常分页未结束不等于 `Partial=true`。`Partial` 表示已知缺失、失败或无法完成的检查；`Complete=true` 仅在无待续读且声明范围的全部适用检查完成、无缺失时成立。无游标但有缺失时必须给出 Issues；不得宣称全局一致快照。

**建议初始预算（需基准测试后确定）**：每页最多 200 个受评估资源、20 条 Findings、最多 4 个底层并发请求、单次扫描工具 30 秒；A2 前确定每 Scan/Turn 累计资源数、底层请求数、时间、内存及活动扫描数上限。返回前按实际编码字节、Evidence 数和现有工具裁剪阈值动态装页：不得超过 32 条 Evidence、32 KiB 轨迹正文及更严格的现有工具/整条记录限制；预留 Coverage、Issues 与 Cursor 空间。每条已输出 Finding 必须保留必要证据；超出单页容量时续读，单条结果本身无法装入时明确记录未返回原因，不静默截断。Event 初始快照上限 500 条，截断须映射为受影响检查组的 `partial`。扫描返回声明 Kind 的检查组覆盖；模型工具预算不代替底层 I/O 预算。

### 4.4 Finding 与 Coverage 模型

优先复用现有 `kubernetesdescribe.Finding`（Code、Severity、Scope、Reason、Message、ExitCode、Evidence）；它没有 rule_version、资源 UID、observed_at 和去重键，这些应由扫描结果的外层 `FindingOccurrence` 包装补充，避免维护两套异常定义。`kubernetesdescribe.Evidence` 只含 Kind/Name，映射到 `aisession.Evidence` 时还需要扫描层自行补 Cluster、GVK、Namespace、ResourceVersion 等可深链信息。

```yaml
# 示例，不是持久化表或现有 API
finding:
  source: zke
  rule_id: PodCrashLoopBackOff
  rule_version: 1
  severity: warning
  resource:
    gvk: v1/Pod
    namespace: production
    name: payment-api-7c9f
    uid: uid-123
    resource_version: '17922'
  discriminator: container:app
  observed_at: '2026-12-09T08:00:00Z'
  reason: CrashLoopBackOff
  summary: container repeatedly restarting
  evidence_refs: [0] # 当前工具结果 Evidence 数组的页内索引（从 0 开始）
  related_resources: [Deployment/payment-api]
  suggested_skill: pod-crashloop
coverage:
  - kind: Pod
    check_group: container_status
    evaluated: 120
    status: pending # 正常分页尚未结束
  - kind: Pod
    check_group: event_based_checks
    evaluated: 0
    status: denied
    reason: missing_event_permission
```

去重键建议 `(cluster, rule_id, resource_uid, discriminator)`；无 UID 的外部结果需另行标识，避免同名重建对象误合并。规则版本用于解释历史，不应随消息文本变化产生新身份。暂不维护 first_seen/last_seen；只有持久化观察序列存在时才计算它们。

规则适配层按必要输入区分 `evaluated | not_applicable | insufficient | denied | failed`：只有 `evaluated` 且无 Finding 才表示该规则未发现异常；既有纯规则返回空数组不等于已评估（例如 `nodeResourceFindings` 在 Pod 列表截断时返回空，`serviceFindings` 在 EndpointSlice 缺失/截断时跳过端点判断）。首期保留原 `[]Finding` 返回类型，扫描层判定适用性和输入完整性。

Coverage 按 Kind + CheckGroup 记录已评估、不适用及未评估数量与原因，建议状态 `pending | complete | partial | denied | unavailable | unsupported`；混合缺失用 `partial` 并列出原因，正常续页用 `pending`。`complete` 仅指已声明范围的适用检查完成，不代表整个集群健康。严重度是规则风险分类，不等于事故业务优先级。消息内容限长并标记为不可信。

Phase A 仅使用当前工具结果内的 Evidence 索引，由 Server 校验引用、数量和深链；不提前建设 后续的跨工具 Evidence ID。观察结果需保留 UID、资源版本（可得时）与时间；当前视图不是历史快照。

### 4.5 第一批 Analyzer 对照清单

| 类别 | 已有基础 | 优先补充（需确认实际缺口） | 证据 |
|---|---|---|---|
| Pod | CrashLoop、镜像拉取、探针、配置、挂载 | 分容器、上次退出、init container 等覆盖检查 | 状态、Reason、Event |
| 调度 | Unschedulable、节点压力 | Taint/Toleration、Affinity、Quota、PVC 的组合提示 | Pod Condition、Node、Quota、Event |
| 工作负载 | rollout、generation、replica failure | 版本归属、停滞时间、关联 ReplicaSet | Workload、ReplicaSet、Event |
| Service | Endpoint/LoadBalancer 相关规则 | Selector 与 EndpointSlice 关联、端口匹配（有证据才判断） | Service、Pod、EndpointSlice |
| 存储 | PVC Pending、挂载异常 | StorageClass、CSI、拓扑与供给失败 | PVC、PV、StorageClass、Event |
| 节点 | Ready、压力、资源 | 与受影响 Pod 关联；避免每个 Pod 重复同一节点告警 | Node、Pod |
| 扩展 | HPA/VPA/KEDA、Ingress/Gateway | webhook 与策略拒绝等需单独验证权限、API 与规则 | 条件、Event、配置摘要 |

A0 在上述清单上补充必要字段、可选关联数据、所需权限、缓存字段覆盖、实时读取路径、缺失时的评估状态。至少明确 Node Conditions 与 Node requests 聚合是不同检查组；Service 端点判断需要完整 EndpointSlice（当前不在常驻缓存），不能以 Pod selector 结果替代；Pod 状态与 Event 检查分别记录。规则不得依赖 LLM；规则测试同时包含阳性、阴性、缺字段、不完整数据、同名对象 UID 变化。先核对 K8sGPT 对应规则再确定复用/移植，不以规则数量作为成功标准。

### 4.6 Phase A 验收

- 无异常 fixture：返回零 Finding 且覆盖完整；无权限或 API 失败 fixture：不得返回“健康”。
- 正常 Deployment、CrashLoop Pod、Pending Pod、PVC Pending、Service selector 不匹配等 fixture 输出预期稳定规则 ID，并具备真实 Evidence 引用。
- 单个 1,000 Pod 测试集（含已知异常，跨 Namespace）验证分页、限流、请求数量、无重复/遗漏结果、取消；特别测试一个底层页产生超过输出上限的 Findings、Evidence 与字节边界、Cursor 重试/并发/失效。记录 p50/p95、底层请求数及 QUIC Streams；fixture 只证明逻辑，真实 Agent/规模环境（如隔离 kind 或 KWOK）另行验证，不预先宣称生产性能。
- 不含 Secret 读取、终端命令或写操作；无 `cluster.read` 拒绝；无 `cluster.event.read` 时不得泄露 Event 信息，且明确对应覆盖不完整。
- 模型不能切换 Cluster；旧 Cursor 跨用户/Turn/Cluster 被拒绝；撤权后继续扫描被拒绝，历史正文、Evidence、导出及后续模型上下文按来源权限过滤，混合结果不能安全拆分时整体隐藏。
- AIOps 能先扫描再按重要性调用既有 Skills/describe，证据可在 Console 定位；非 Pod 对象若仍走通用 describe，必须在扫描结果中已经给出规则 Findings，不能依赖该工具补诊断。老版本会话和原有工具不回归。

---

## 5. 证据、专业调查与变更验证

### 5.1 Evidence

扩展 `aisession.Evidence`，而非另建证据仓库。保留现有 Kind、Cluster、Namespace、GVK、Name、ResourceVersion、查询表达式和时间范围，按需补充 Server 生成的证据 ID、Resource UID、ObservedAt、数据源、完整性及轨迹序号；健康扫描初期沿用页内索引。证据 ID 必须经过同会话作用域和当前权限校验。深链指向当前对象时不得冒充历史快照；轨迹保存有界摘录和引用，大量日志及预测曲线由原数据服务保存。

查询统一区分 `ok | empty | partial | denied | unavailable | unsupported | error`；预测另有过期状态。无匹配不等于无故障。对证据、派生文本、模型总结、压缩上下文、导出、共享记录及深链同时实行授权过滤，不能分离时整体隐藏或要求重新调查。

### 5.2 专业 RCA

在原有自主循环和并行只读子任务基础上，识别影响范围、时间窗、候选根因，验证支持证据与反证；仅复杂调查才增加有界结构化摘要，包含 objective、affected_resources、window、hypotheses、evidence_for、evidence_against、conclusion、limitations。假设可标记 `untested | investigating | supported | contradicted | inconclusive`。不得把时间相关、Finding 或预测风险直接认定为因果或真实根因；不要求保存隐藏推理。无充分证据时明确不确定性。

### 5.3 Skills

复用 `aiskills` 和 `load_skill`，按工具可用性发布 DNS、网络、存储、GPU、RDMA、中间件、发布等专业技能。新增管理员配置 `aiops.skills_dir`，启动时加载只读 Markdown 与 YAML Frontmatter（id、title、summary、tools），不开放租户在线编辑。

校验文件大小、路径及链接安全、ID 冲突、元数据格式与工具依赖；支持受控 ConfigMap 挂载（安全解析其投影文件，不任意跟随链接），明确管理员审核、版本锁定和发布权限。只有经审核的系统级 Skill 可被标记 `Trusted=true`，只读文件本身不构成信任依据；Skill 不得改变权限、系统约束或审批。

### 5.4 变更验证

复用 `list_cluster_changes` 与 `verify_resource_change`，将验证分为资源收敛、告警/事件、业务 SLI、观测覆盖和适用时的预测风险变化。ZKE 审计时间线不等于全部外部变更记录；必要时通过受控 GitOps 等数据源补证。保留 `passed/warning/inconclusive` 语义，资源就绪不等于业务恢复；证据不足、窗口不足或目标 UID 已变化时重新核验。失败不自动无限回滚，任何新变更继续走原生执行链路。

## 6. 统一工具与可观测性接入

### 6.1 CompositeToolSet

基于现有 `airuntime.ToolSet` 的 `Specs()` 和 `Invoke()` 组合原生目录与外部只读 Adapter；按命名空间路由，拒绝重名，保留 `MetricViewValidator`、`TurnScopedToolSet` 等可选接口及原生清理行为。工具契约、Schema、执行映射和可用 Skills 在单 Turn 内保持同一快照，子任务、压缩和技能加载复用该快照；权限、连接器禁用及凭证撤销实时生效。未配置的连接器不出现在工具目录，外部故障不阻塞核心 ZKE 能力。

### 6.2 MCP 与固定 Adapter

优先按真实数据源需求选用固定 Adapter 或轻量 `aimcp`；MCP 采用 HTTPS 上的 Streamable HTTP，确有兼容需要时才增加 HTTPS SSE。优先使用经过版本及离线构建验证的实现，启动时加载管理员白名单；不要求热刷新、通用 Gateway 或市场。

- 外部工具由部署管理员显式审核并注册，模型不得修改工具目录、Schema、端点或凭证。外部文本一律 `Trusted=false`。
- 工具白名单、真实行为和后端凭证均须证明只读；禁止任意 HTTP、Shell、任意数据库写入和绕过 ZKE Agent 的 Kubernetes 写入。`Mutating=false` 不构成实际只读保证。
- 现有 RBAC 与连接器 ACL、目标范围、数据源端权限取交集。Metrics 和同范围 Pod 日志按对应权限映射；Trace、中间件等不能安全映射的能力暂不开放。敏感属性按数据类型决定，不统一设为 `Sensitive=false`。
- Cluster、Tenant、Project 从 Server 授权上下文解析；Header 只作为可信接入的一部分，不能代替数据源端作用域强制执行。优先使用 Cluster 专属凭证/端点或可信查询改写；拒绝无法证明隔离的表达式。
- 请求超时、并发、结果条数、字节和查询复杂度有界；校验 Schema、参数及响应；限制出站目的地、重定向、DNS 和 SSRF。凭证不得进入模型、日志或审计正文。证据深链由 Server 校验，不信任外部任意 URL。

### 6.3 内置与外部观测模式

| 模式 | 设计 |
|---|---|
| 内置 | 延用 ZKE 自带指标能力，按 Roadmap 补充日志与告警能力 |
| 外部（BYO） | 复用已有指标、日志、Trace、告警服务，通过受控 Adapter/MCP 接入 |

两种模式使用同一个 Runtime、权限和 Evidence 契约，可按数据类型独立配置。优先保留原生监控 App、指标查询、预置 Skills 和变更验证；仅在确认功能兼容后关闭重复采集。现有 VictoriaMetrics、VictoriaLogs、Grafana、Alertmanager 可直接作为候选数据源；Trace 存储可按需接入，不强制部署特定组件。

日志、指标与 Trace 查询须强制 Cluster 范围、时间窗口和查询预算；跨数据源统一 UTC 时间和对象身份。验证采集覆盖、截断、空结果和错误语义，避免把数据缺失当作系统健康。

## 7. 独立预测算法服务

### 7.1 服务职责与接入

资源预测、异常检测及故障预测统一由独立算法服务完成，和 ZKE 原生 Runtime 解耦。服务负责数据处理、特征计算、算法推理、模型及预测结果管理；ZKE 通过 Prediction Adapter 与 CompositeToolSet 获取结构化结果、映射 Evidence、进行 RCA 和辅助决策。

主协议为 **HTTPS REST API**；已有算法服务提供满足同一安全和结果契约的 MCP 时，可使用受控 HTTPS MCP，不重复建设两套接口。算法服务只接受授权的输入和范围，不持有用于集群变更的凭证，不直接调用 Kubernetes 写操作，不直接触发 ZKE 变更。

预测服务可按自身策略周期计算或执行有界按需推理；ZKE 不允许模型启动训练、任意指定算法参数或绕过计算预算。算法服务访问数据源时使用独立最小权限服务身份，接收的范围必须验证并在后端强制执行。查询已计算结果、按需计算和后台写入预测指标分别授权；预测指标写入仅限专用授权数据空间，不是 Kubernetes 变更权限。

### 7.2 业务能力

| 能力 | 预测或分析内容 | 用途 |
|---|---|---|
| 资源预测 | CPU、Memory、GPU、Storage、Network、RDMA、Pod、Node 的趋势、需求、容量缺口和阈值到达时间 | 容量规划、调度及扩缩容辅助 |
| 异常检测 | 指标、日志、事件或多维观测中的偏离正常行为及时间范围 | 定位需进一步调查的对象 |
| 故障预测 | 节点、容器、GPU、网络、存储、中间件和业务服务在特定未来窗口内的故障风险 | 预警和预防性维护 |

Finding 表示确定性规则观测到的异常事实；Anomaly 表示算法检测的异常行为；Forecast 表示未来趋势；Risk 表示未来风险。风险评分不能直接等同于故障概率，预测结论不能直接当作已确认根因。

### 7.3 统一预测工具

按长期稳定的运维业务语义划分五类工具，不按底层算法数量增加工具，也不把所有能力塞进万能工具。名称为拟议接口，最终随接口评审确定。

| 工具 | 职责 |
|---|---|
| `query_resource_forecast` | 查询资源使用趋势、未来需求、容量缺口、阈值到达时间及预测区间 |
| `query_failure_risk` | 查询目标未来指定窗口的故障类型、风险等级及关键影响因素 |
| `query_anomalies` | 查询异常行为、异常程度、时间窗口及关联对象 |
| `list_prediction_signals` | 分页筛选集群、Namespace、资源范围内的预测风险及异常信号 |
| `get_prediction_result` | 按结果 ID 获取详细曲线、风险特征、模型版本、数据来源及相关证据 |

上述工具复用原有 Runtime 调用、权限、预算、轨迹及审计机制。Target 的 Cluster 由 Server 固定；模型仅能指定授权范围内的资源、窗口和筛选参数。ID 查询、分页、缓存和历史预测访问均重验数据源权限、作用域及结果有效期；预测输出为不可信数据。

### 7.4 统一预测结果契约

公共字段与类型专属字段分离，允许不同类型返回专业数据而不强制填满所有字段。

| 字段 | 说明 |
|---|---|
| `prediction_id`, `prediction_type` | 结果标识、forecast/risk/anomaly 类型 |
| `target` | 固定 Cluster、Namespace、GVK、Name、UID（适用时）；非 K8s 对象用可信数据源身份 |
| `metric` | 关联指标、单位或预测对象 |
| `observation_window` | 输入历史数据窗口与采集时间 |
| `prediction_horizon` | 未来预测窗口；异常检测则使用异常观测时间 |
| `observed_value`, `predicted_value` | 历史/当前值与预测数值或有界曲线 |
| `prediction_interval` | 预测不确定性区间及其语义（适用时） |
| `risk_score`, `risk_level`, `risk_factors` | 风险评分、等级、关键影响因素（适用时）；说明评分尺度 |
| `time_to_threshold` | 阈值及预计到达时间，无法估计时显式说明 |
| `data_quality` | 完整性、缺失范围及来源 |
| `model_version` | 算法及模型版本 |
| `generated_at`, `valid_until` | 结果生成时间、有效期 |
| `evidence_refs` | 数据来源与 Server 生成并验证的 Evidence 引用 |
| `status` | 成功、部分结果、数据不足、过期、不可用、拒绝或失败 |

适用字段由预测服务计算，不允许大模型编造预测值、置信区间或风险概率。原始预测 ID 与 ZKE Evidence ID 分开，Adapter 验证归属后映射。历史记录应标明当时的预测时间及模型版本，不把过期预测当作当前风险。完整曲线和详细数据由预测服务保存，ZKE 通过授权接口分页或按需读取。

### 7.5 预测驱动的运维流程

```mermaid
flowchart LR
  U[人工预测查询] --> R[ZKE Runtime]
  R -->|HTTPS| P[Prediction Adapter / 算法服务]
  P --> R
  S[算法周期性预测] -->|HTTPS 专用指标写入| M[指标存储]
  M --> A[现有告警规则与 Alertmanager]
  A -->|HTTPS Webhook| T[ZKE Trigger]
  T --> R
  R --> I[多源证据调查 / 建议]
  I --> H[人工接管 / 原生安全执行]
  H --> V[资源与风险验证]
```

预测服务可将有限基数的风险评分、阈值到达时间、预测时间等指标写入授权的数据空间，由现有告警系统按风险条件、结果有效期和数据质量触发预警。完整曲线、模型版本与风险细节留在算法服务，通过预测工具查询。预警只启动只读调查，不能直接触发未经授权的修复；容量调整与预防性维护继续走 ZKE 原生变更链路。

### 7.6 预测可视化

复用监控 App、资源详情与 AIOps 界面展示历史和预测曲线、预测区间、剩余容量、阈值到达时间、风险概览、异常时间线、数据质量及预测证据。明确区分观测值与预测值、过期结果与当前风险，支持由结果进入专业调查及对比处置前后的风险变化。不建设另一个独立预测运维平台。

### 7.7 算法生命周期与评测

**算法训练、模型更新和评测独立于 ZKE Agent Runtime。**

- **Prediction Evals**：验证算法是否预测准确。
- **Agent Evals**：验证 ZKE 是否正确理解预测结果、结合证据调查并提出合理处置建议。

## 8. 主动 AIOps 与人机协作

### 8.1 告警触发与定时巡检

轻量 `aitrigger` 负责 Alertmanager HTTPS Webhook、固定 Cluster 映射、认证、规范化、去重、冷却、预算与只读调查准入；上游告警系统负责规则评估、聚合、抑制及通知。管理员配置 Trigger 与固定 Tenant/Project/Cluster 和专属密钥，payload 标签只用于校验，不能改变目标。逐条解析批量告警 fingerprint，明确 firing/resolved 及重复投递、冷却、超限处理语义；未授权、无效或超预算请求不能触发模型。

定时巡检先运行确定性健康扫描，仅在发现需深入调查的异常或预测信号时启动 AI。优先复用现有调度与告警能力，不为预测服务另建平台调度系统。一个任务只能对应一个 Cluster；多集群任务拆分为独立执行。

### 8.2 委派与任务生命周期

交互用户与后台委派主体严格区分。有效权限为当前委派授予者权限、显式委派范围、目标作用域及当前策略的交集，服务身份可审计、可撤销、有期限；不可借用旧个人 Session 或伪造自然人权限。调用前、续读与返回数据前重验身份及权限。

自动调查使用明确的只读工具白名单，敏感工具须显式预授权；不满足条件的工具拒绝或形成待办，不挂起无人审批，也不统一跳过审批。终端、写工具及未核验的外部工具禁止进入自动只读调查目录。

利用现有 Session、Turn 账本、轨迹和 PostgreSQL 持久化必要任务状态，按需求新增最小委派/触发记录。保障去重、限流、独立及全局配额、并发、超时、取消、重启恢复与审计；原子准入和状态更新，重复投递不得产生重复执行。重启后结果未知的写入只核对，不自动重新提交。

### 8.3 共享调查与人工接管

自动调查可使用 `project_shared` 只读记录，用户须同时满足项目/Cluster 访问与实际数据权限。共享不是数据授权；服务端对列表、详情、SSE、导出、Evidence、结论和附件统一校验，不能安全分离的内容整体隐藏。原始调查不可被项目查看者修改、取消、审批或删除。

值班人通过接管入口创建本人私有 Session，仅继承经过本人当前权限核验的告警、调查摘要和证据引用，并关联原始调查 ID；不无差别深拷贝历史轨迹、附件、Turn 账本或旧审批。后续独立补充取证，使用本人 RBAC、DryRun、审批与原生执行体系。共享任务预算与个人预算隔离。

### 8.4 Incident 与有限自治

在告警调查及共享记录基础上，按实际需求增加 Incident 聚合、严重度、影响范围、关联信号、生命周期、复盘和知识沉淀。Incident 与任务状态分离；事故关闭需要恢复证据或操作者确认，不能仅凭模型结论。初期不要求独立完整事故中心。

自动化等级为 L0 规则通知、L1 自动只读调查、L2 修复计划、L3 人工批准变更、L4 独立预授权的有限自动修复。L2 提出候选不等于已完成 DryRun；预检须满足写权限。L4 按具体场景经过安全和效果验收后开放，不依赖全部外部集成完成。

有限自动修复由独立策略决定允许的对象、动作、参数、时间窗、影响范围、次数、失败预算、验证及停止条件；模型不能自行授予许可。默认不自动执行 Secret、RBAC、删除、节点排空、受保护 Namespace、任意 Manifest/终端及高风险 Helm 变更。执行前重验授权、目标 UID/版本、原生 DryRun 与适用的 `preview_id`；实质差异变化重新审批；执行后验证业务及风险变化，失败或不确定时停止并人工接管，防止反复振荡。

## 9. 全链路 HTTPS 与安全通信

**所有基于 HTTP 的网络接口统一采用 HTTPS，内网、容器间和跨集群通信均不得使用明文 HTTP。** 此约束覆盖所有新增接口及最终部署中的既有 HTTP 服务。

| 通信链路 | 协议 |
|---|---|
| 浏览器 Console / API / SSE → ZKE Server | HTTPS |
| ZKE → LLM 推理服务 | HTTPS |
| ZKE → 独立预测算法服务 | HTTPS REST API |
| ZKE → 外部 Adapter / MCP Server | HTTPS（Streamable HTTP；按需 SSE） |
| ZKE / 算法服务 / MCP → Metrics、Logs、Traces、其他数据源 | HTTPS |
| 算法服务 → 预测指标写入接口 | HTTPS |
| 告警系统 → ZKE Webhook | HTTPS |
| 其他 HTTP 管理、健康检查及集成接口 | HTTPS |
| ZKE Server ↔ ZKE Agent | 原有 QUIC/mTLS |
| Agent → Kubernetes API Server | HTTPS，沿用 Kubernetes 身份机制 |
| ZKE Server → PostgreSQL | PostgreSQL 原生 TLS，校验服务身份 |
| 私有镜像仓库 | HTTPS |

TLS 使用受信任证书或企业内网 CA，校验链路证书及服务身份，禁止 `insecure_skip_verify`、明文回退和未验证的证书；按需使用 mTLS，认证与业务授权独立实施。CA、证书及凭证通过受控配置管理，支持离线分发、轮换及失效处理，不向模型暴露。所有端点默认拒绝 `http://` 与降级重定向。对不直接支持 TLS 的现有组件，采用受控 TLS 代理/同机 Unix Socket 或升级组件，网络链路端到端加密，不允许 TLS 终止后通过未保护的网络转发。原有非 HTTP 协议保留原生安全通信，不强制转换。

## 10. 部署与离线交付

支持 ZKE 通用部署与目标 ARM64 离线部署；部署差异通过配置与清单表达，不硬编码在核心源码中。根据提供的目标环境探测记录，目标为麒麟 V10、Linux ARM64、Kubernetes v1.28.14、containerd/nerdctl，已有私有镜像仓库、本地 OpenAI 兼容模型服务、VictoriaMetrics、VictoriaLogs、vmalert、Alertmanager、OpenTelemetry Collector 及 GPU/RDMA 观测数据。优先验证并复用这些服务，Trace 存储按实际需要接入。该环境与通用开发基线的本机环境不同，不混用测试结果。

独立 `deploy/offline-arm64/`（拟议）提供固定版本构建、镜像导出导入、私有仓库推送、Kubernetes 清单、CA/证书分发、升级回滚与离线依赖清单；同时验证 ZKE Server、Agent、算法服务及所选外部工具的 ARM64 构建和运行能力。默认不重复部署已有数据源或采集组件；关闭重复采集前验证原生监控和查询兼容性。目标环境已有服务的 TLS 能力、证书信任、权限隔离和端点需逐一验收，不能仅凭环境探测认定符合最终安全要求。

## 11. 开发任务与优先级

### P0：确定性诊断与评测

**目标：** 解决 ZKE AIOps 如何可靠发现异常、准确定位问题，以及如何证明诊断能力得到提升。

#### 1. Analyzer 能力盘点

对照 K8sGPT 的 Analyzer 与 ZKE 现有 `kubernetesdescribe` 诊断规则，梳理 Pod、Node、Workload、Service、Storage、Network、Autoscaling 等资源的诊断覆盖情况，同时明确每条规则所需的数据、现有缓存是否满足以及实际缺口，避免重复开发已有能力。

#### 2. 确定性诊断增强

复用 ZKE 现有 Findings 和纯规则函数，补齐有实际价值的诊断规则，完善容器异常、调度失败、网络连接、存储挂载、资源不足等检查；明确区分正常、异常、不适用和数据不足，整个确定性检测过程不依赖大模型。

#### 3. 集群健康扫描

新增 `scan_cluster_health` 工具，在会话固定 Cluster 内支持按 Namespace 和资源类型批量扫描异常，优先复用现有 Agent ResourceCache，实现分页、异常去重、Coverage、Evidence、超时和资源预算控制，使 AI 能够先发现异常，再有针对性地深入调查，而不是逐个检查 Kubernetes 对象。

#### 4. Agent Evals 评测体系

借鉴 HolmesGPT 的故障评测体系，建立可复现的 Kubernetes 故障场景、固定工具响应回放和真实测试集群评测，衡量根因准确率、证据准确率、异常检出率、Token 消耗、工具调用次数、诊断耗时和安全性，并建立改造前后的对比基线。

### P1：专业调查与工具扩展

**目标：** 提升 ZKE AIOps 的数据获取能力、专业运维知识和复杂故障调查能力。

#### 5. Evidence 证据体系增强

在现有 `aisession.Evidence` 基础上补充证据标识、资源 UID、观测时间、数据源、查询范围和完整性状态，使 Kubernetes 对象、Event、Metrics、Logs、Trace、Audit 等调查证据能够统一引用、追溯和核验，同时保证历史记录、导出和模型上下文遵循当前用户权限。

#### 6. CompositeToolSet 组合工具体系

基于现有 `airuntime.ToolSet` 接口实现组合工具目录，将 ZKE 原生工具与外部只读工具统一暴露给主 Agent，保留原有监控视图校验、Terminal 清理、权限检查、审批和审计能力，并保证同一 Turn 内的工具定义、Schema 和执行映射一致。

#### 7. 外部 MCP 工具接入

新增轻量级 `aimcp` 模块，支持通过管理员配置接入经过审核的 MCP Server，提供工具白名单、权限映射、凭证管理、集群作用域限制、请求超时和输出限额；优先采用 HTTPS Streamable HTTP 接入实际需要的 VictoriaLogs、VictoriaMetrics 等只读工具，不提前建设复杂的 MCP 管理平台。

#### 8. 可观测性底座复用

支持 ZKE 原生可观测性与外部已有观测系统两种接入模式，对已有 VictoriaMetrics、VictoriaLogs、Grafana、Alertmanager 等基础设施的环境直接复用其数据与服务，避免重复采集、存储和告警建设，同时尽量保留 ZKE 原生监控 App、指标查询和变更验证能力。

#### 9. 外部 Skills 扩展

在现有 `aiskills` 内置技能基础上增加管理员只读 `skills_dir` 配置，支持通过 Markdown 和 YAML Frontmatter 定义专业运维 Playbook，按依赖工具是否可用决定技能是否启用，使团队能够维护 GPU、RDMA、数据库、中间件、网络和业务系统排查知识，而无需每次重新编译 ZKE。

#### 10. 专业 RCA 根因分析

借鉴 HolmesGPT 的故障调查方法，在 ZKE 原有自主工具循环和并行子任务基础上增强影响范围识别、时间窗口分析、候选根因假设、证据验证、反证排除及不确定性表达能力，使 AI 从简单的异常解释逐步发展为有证据支持的专业 SRE 故障调查助手。

#### 11. 变更效果验证

增强已有 `list_cluster_changes` 和 `verify_resource_change` 能力，结合资源状态、Event、Metrics、Logs 和业务 SLI 判断变更是否达到预期效果，区分 Kubernetes 资源就绪与实际业务恢复，并在数据不足或修复失败时明确报告，而不是简单认为操作成功就代表问题解决。

### P2：主动 AIOps 与人机协作

**目标：** 使 ZKE 从用户主动提问的运维助手，发展为能够自动发现和调查故障的主动运维系统。

#### 12. 告警自动触发

新增轻量级 `aitrigger` 模块，通过 Alertmanager 标准 HTTPS Webhook 接收已有监控系统产生的告警，完成请求认证、固定集群映射、告警解析、去重和预算检查后，自动启动 ZKE 原生 AIOps 的只读调查 Turn，生成根因分析、证据和修复建议，不重复建设已有告警引擎。

#### 13. 定时巡检

支持管理员为指定 Cluster 配置周期性巡检任务，例如集群健康检查、资源容量检查、异常工作负载检查和关键服务检查，优先通过确定性规则完成扫描，仅在发现需要深入分析的问题时启动 AI 调查，减少不必要的模型调用和集群资源消耗。

#### 14. 自动化安全控制

为告警触发和定时巡检建立独立、显式、可撤销的委派身份，限制其可访问的 Cluster、数据源、工具和敏感信息，并实现任务去重、冷却、并发限制、Token 配额、超时取消、重启恢复及审计，确保无人值守任务不会绕过 ZKE 权限或审批体系执行集群变更。

#### 15. 共享调查记录

扩展现有 AIOps Session，使自动巡检和告警调查结果能够在对应 Project 内按权限共享，值班人员可以查看调查过程、根因结论、证据、任务状态和修复建议，但不能直接修改原始调查记录，并且不得因共享会话而获得原本无权读取的日志、指标等数据。

#### 16. 人工接管

在自动调查完成后提供一键接管能力，值班人员基于原始告警和经过本人权限过滤的调查摘要创建个人 AIOps Session，继续追问、补充取证、生成修复计划，并通过本人权限执行 DryRun、审批、变更和效果验证，形成自动调查与人工处置的完整闭环，避免无差别复制历史轨迹。

### P3：生态扩展与自治运维

**目标：** 在基础诊断、专业调查和安全自动化成熟后，逐步扩大 ZKE AIOps 的专业能力与自治范围。

#### 17. Trace 链路追踪接入

复用现有 OpenTelemetry Collector，按需接入 VictoriaTraces 等链路追踪存储及查询服务，使 AIOps 能够根据 Trace ID、Span、调用关系、请求延迟和错误信息分析微服务之间的依赖及故障传播路径，并与 Kubernetes 资源、指标和日志进行关联调查。

#### 18. 外部专业工具生态

通过受控 Adapter 或 MCP 逐步接入 K8sGPT 结构化诊断结果、HolmesGPT 专业 Toolsets、Grafana、GitOps、数据库、中间件、GPU 和网络诊断工具，扩展 ZKE 的专业调查范围；所有外部工具默认只读，不允许绕过 ZKE Agent、RBAC 和原生写入机制，也不引入其他主 Agent Runtime。

#### 19. Incident 事故管理

在告警调查和共享会话基础上逐步建立事故聚合、严重度、影响范围、调查状态、关联告警、根因、修复记录、恢复验证及复盘机制，将重复或相关告警归并为同一事故，形成可追溯的运维历史和团队知识沉淀；首期不必建设独立完整的 Incident 管理平台。

#### 20. 有限自动修复

在确定性诊断、证据体系、授权委派和 Agent Evals 达到要求后，为经过验证的低风险场景提供有限自动修复能力，通过独立策略限制允许的对象、操作、参数、次数、影响范围和执行时间，继续复用 ZKE 原生 DryRun、幂等、风险策略所需审批、审计和效果验证机制，并支持失败停止及人工接管。

### 伴随开发与交付

#### 21. ARM64 离线部署

针对麒麟 V10、Linux ARM64、Kubernetes 1.28、containerd、nerdctl 和私有镜像仓库环境，提供独立的离线构建脚本、镜像打包、依赖版本锁定、Kubernetes 部署清单及升级说明，复用目标环境已有的可观测性数据源和本地 LLM 服务，将环境差异限制在配置和部署层，不污染 ZKE 核心架构。

#### 22. 测试与安全回归

在每个开发阶段同步完成单元测试、集成测试、真实集群测试、规模测试、Agent Evals 和安全回归，重点验证多租户隔离、跨集群访问限制、敏感数据授权、提示注入防护、分页完整性、自动化权限、模型调用成本及上游功能兼容性，确保每项改进均可独立验收和回滚。

### 预测能力专项（与平台开发并行）

**目标：** 将预测式运维纳入统一 AIOps 能力，同时保持算法生命周期独立。

#### 23. 预测算法统一接入

建设独立预测算法服务及统一 Prediction Adapter，通过 HTTPS 和 CompositeToolSet 暴露资源预测、故障风险、异常检测、风险信号及预测结果详情五类工具，统一作用域、授权、结果和 Evidence 契约，与 ZKE Runtime 解耦。

#### 24. 资源预测与容量规划

基于历史观测数据实现 CPU、Memory、GPU、Storage、Network、RDMA、Pod、Node 等资源的未来趋势预测、容量需求、资源缺口及阈值到达时间估计，为调度、扩缩容与容量规划提供量化依据。

#### 25. 异常检测与故障预测

结合指标、日志、Event、Trace、历史故障和变更记录，实现多维异常检测与故障风险预测，提供潜在故障类型、风险等级、未来时间窗口和关键影响因素供 ZKE 调查。

#### 26. 预测结果可视化

复用 ZKE 监控 App、资源详情及 AIOps 界面，展示历史曲线、预测曲线、预测区间、容量缺口、风险评分、异常时间线和证据，支持进入专业调查及预防性维护。

#### 27. 预测驱动的主动运维

将预测风险指标通过 HTTPS 写入授权的指标空间，复用现有告警系统及 ZKE Trigger，形成周期性风险感知、预测预警、自动只读调查、预防性维护及风险降低验证闭环。

#### 28. 算法生命周期与评测

算法训练、模型更新和评测独立于 ZKE Agent Runtime；Prediction Evals 验证算法是否预测准确，Agent Evals 验证 ZKE 是否正确理解预测结果、结合证据调查并提出合理处置建议。

### 11.1 实施顺序与依赖

| 批次 | 任务 | 交付与依赖 |
|---|---|---|
| P0 | 1–4 | Analyzer 盘点、规则、健康扫描和基线评测；A0/A1 先明确扫描契约，再接入工具 |
| P1 | 5–9、23、24、26 | Evidence、组合工具、数据源、Skills、预测接口及资源预测；可与 P0 并行确定接口，界面依赖可用预测结果 |
| P1 | 10–11 | 专业 RCA、变更验证；依赖授权证据与实际可用工具 |
| P2 | 12–16、25、27 | 告警、巡检、委派、共享与接管；故障预测可独立研发，自动预警依赖预测接口、告警及安全准入 |
| P3 | 17–20 | Trace、专业生态、Incident、有限自治；按场景门禁推进，不要求所有外部集成完成 |
| 全程 | 21–22、28 | ARM64 离线交付、质量与安全回归、独立算法生命周期与两级评测 |

健康扫描建议按 A0 能力盘点与基线、A1 规则复用、A2 有界扫描服务、A3 工具接入、A4 评测与回归实施；A4 自 A0 并行。外部工具和预测服务可并行开展，但必须先明确数据作用域、HTTPS、权限和结果契约。每个 PR 单一可验收能力；不预占迁移编号；新能力可禁用及回滚。

## 12. 验收与发布

- 以真实只读 AIOps Turn 建立改造前 Smoke Test 和基线；隔离环境进行正常、异常、权限缺失、真实故障及规模测试；不得在生产故障注入。
- 复用现有单元、集成及 CI 约定；新增 API、Schema、分页、超时、取消、并发、限额及部分失败测试；按实际路由授权测试和 OpenAPI 约定同步前后端。
- 验证所有工具、子任务、历史、共享、导出、自动化及预测结果均无法跨租户/Cluster 或绕过授权；未授权执行和未经审批的写入必须为零，确定性安全断言不可由 LLM 判定代替。
- 验证 HTTPS 证书链、身份、私有 CA、轮换、错误证书拒绝、明文及降级拒绝，非 HTTP 通道原生 TLS 与 Agent mTLS 正常；对真实外部数据源测试后端 ACL 和隔离，而非仅验证 Header。
- 验证外部服务不可用时 ZKE 原有能力可用，工具和 Skills 快照一致、权限撤销及时生效；健康扫描无静默分页遗漏，Coverage 与 Evidence 准确。
- 验证预测结果的来源、时间有效期、数据质量、作用域与类型语义；过期或数据不足不得报告为确定风险或健康，预测预警不能绕过委派与原生变更路径。
- 以固定 fixture、模型、工具及 Prompt 版本执行 Agent Evals；回放与真实执行分开，保存基线和候选对比。预测评测与 Agent 评测按 §7.7 独立开展。
- 验证 ARM64 离线构建、依赖完整性、镜像来源、配置兼容及升级回滚；更新文档与 Roadmap。

**Definition of Done：** 每项能力通过其实际功能、权限、安全和兼容测试，有可复现的验收记录、已知限制及回滚方法；新增工具名、规则数或界面展示不单独构成交付完成。

## 13. 架构决策与验证基线

| 决策 | 最终设计约束 |
|---|---|
| ADR-01 主 Agent | ZKE 原生 `airuntime` 是唯一主 Agent Runtime（已确定） |
| Analyzer | 原生规则复用与按需补齐，批量扫描复用现有缓存 |
| Evidence | 扩展已有证据与轨迹，保持当前权限过滤 |
| 扩展工具 | CompositeToolSet、受控只读 Adapter/MCP、管理员 Skills |
| 观测 | 内置/外部可插拔模式，复用实际已有数据源 |
| 预测 | 独立算法服务，稳定业务接口与 HTTPS，不参与 Agent 推理循环 |
| 主动运维 | 显式委派、只读自动调查、共享记录与安全接管 |
| 安全 | 全 HTTP 链路 HTTPS，非 HTTP 采用原生加密，集群写入收敛 ZKE |
| 部署 | 保持单 Server + Agent 基础架构，按需独立部署算法及外部服务 |

**验证记录（截至基线文档）：** 2026-12-09 本机报告 `go test ./...` 退出 0（52 个包 ok）、`npx tsc -b` 退出 0；本地部署为 1 Cluster、1 Node、10 Pod，Agent healthy，迁移 1–8 已应用，Responses 模型端点已启用但 AI 会话数为 0。该记录未包含 PostgreSQL 集成测试、真实模型 Turn、故障注入或 1,000 Pod 压测。另有目标离线环境的观测底座探测记录，其扩展设计采用另一源码基线 `20e9f39`，实际接入须在目标版本重新核查，不能直接沿用旧行号与迁移编号。

本方案汇总已有文档与确定的设计要求，未独立复现上述环境实验，未验证新算法接口、外部 MCP 版本、ARM64 构建、生产性能、数据隔离或 HTTPS 改造，未修改仓库代码。具体预算、阈值及接口字段在开发时按实测校准。

## 14. 参考资料

- [ZKE 固定基线](https://github.com/Jw-Jm/zke/commit/661122335a6200d8eafe4c30eab26e30e610748c)
- [AIOps 架构](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/docs/architecture/ai-phase-4.md)
- [Agent Runtime](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/docs/architecture/ai-agent-runtime.md)
- [Roadmap](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/docs/roadmap.md)
- [K8sGPT](https://docs.k8sgpt.ai/)、[HolmesGPT](https://github.com/HolmesGPT/holmesgpt)、[Robusta](https://docs.robusta.dev/)
- [VictoriaMetrics](https://docs.victoriametrics.com/)、[OpenTelemetry](https://opentelemetry.io/docs/)、[MCP](https://modelcontextprotocol.io/)
