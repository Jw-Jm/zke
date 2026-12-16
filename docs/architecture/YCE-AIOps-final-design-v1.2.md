# YCE AIOps 统一演进与开发方案 v1.2

**v1.2 设计定稿 · 2026-12-12 · 全新部署**

基线为 [Jw-Jm/zke · 6611223](https://github.com/Jw-Jm/zke/tree/661122335a6200d8eafe4c30eab26e30e610748c)。YCE 是基于该基线拟新建、全新初始化的平台。本文版本仅标识设计文档。§1.1 记录 ZKE 现状，其余建设要求、示例接口、部署参数和验收指标均为规划，除非明确注明已经核验。

## 版本决策与交付边界

**YCE 负责主会话和全部操作权限，K8sGPT 提供规则参考，HolmesGPT 在获准的复杂故障中自主选择下一项只读检查。** 三者共用 YCE 证据和审计。用户始终在同一个调查界面操作。首批交付必须能在 HolmesGPT 不可用时独立完成诊断、处置与验证。

本版保留八阶段、48 项任务编号，取代 v1.1 的部署与接入决策。以空库、全新证书、全新集群接入及新建监控、模型和告警服务为起点，不要求接管存量数据源、Operator 或历史会话。沿用 ZKE 源码和可验证的测试资产。所有可选组件均按新安装验收。

| 决策 | v1.2 实施要求 | 失败时如何处理 |
|---|---|---|
| K8sGPT 规则融合 | 先接通专用 Describe，再按缺口融合规则，不部署 K8sGPT 服务、CLI、Operator 或独立推理链路 | 单独停用问题规则，保留原生诊断 |
| HolmesGPT 专业调查 | 规划独立部署。YCE 经 MCP 发起调查，HolmesGPT 仅向 YCE 的另一套只读 MCP 接口申请补证，全部网络跳点使用 HTTPS | 按已验证能力回退到证据复核或原生调查 |
| 是否启用动态取证 | 先验证逐调查身份隔离，再完成 A–G 七组对照。仅对证明有收益的场景开放 | 不满足授权、质量或运维条件则保持关闭 |
| 生产交付 | 初期并行验证国产数据库、ARM64 和调查身份。分别验收查询高可用、调查恢复和写入安全 | 未通过的可选组件不得随生产配置启用；核心门槛未通过则阻断生产发布 |

## 技术可行性与验证重点

首个验收场景是在固定集群内识别工作负载异常，按 UID 关联事件，核验变化和证据完整性，再撤销部分访问权限验证历史投影。独立专业调查是后续增量，见 §9.3–9.7。开发依赖见 §13.1，分组评测与上线条件见 §14。

| 决策点 | 复审发现 | v1.2 放行条件 | 对应任务 |
|---|---|---|---|
| 启动与扩容 | 新进程会清理全部运行中 Turn，审批等待与连接驻留进程 | 先改恢复逻辑，再验证双副本共存、归属转移与旧执行者隔离 | 14–17 |
| 目标数据库 | pgx 连接成功无法证明锁、DDL 与业务并发正确 | 两种数据库跑同一套事务测试，生产补丁版另做切换、恢复演练 | 2、12–14 |
| 加密部署 | Chart 仍生成明文指标地址和关闭数据库 TLS 的连接参数 | 校验渲染产物、运行流量及错误证书拒绝行为 | 3、11、45 |
| 诊断与权限 | 通用 describe 缺少多数类型的规则输出，来源撤权会影响派生文本 | 先完成来源授权，再开放有界扫描。无事件权限时只评价资源状态 | 19–23 |
| 专业调查 | 上游可复用执行器，逐请求身份隔离尚未证实 | 两路 MCP 独立认证、并发串扰测试、撤权与 A–G 对照通过 | 20、25–29、35、42 |
| 自动调查 | Webhook 可能重复、乱序、截断或整批重投 | 持久收件、逐条去重、显式委派、只读执行 | 35–38 |
| 离线交付 | 客户端依赖与目标集群跨多个次版本 | 在指定 ARM64 集群验证必要 API，并提供补丁维护依据或升级方案 | 45–48 |

本次核验覆盖源码、部署模板、上游项目与公开规范。未取得目标数据库实例、现场探测原件、生产证书、离线镜像或演练报告。下文门禁均须以可复现记录关闭。

## 0. 目标与原则

YCE 拟建设为统一的 AI 原生 Kubernetes 云操作环境，围绕感知、检测、预测、调查、决策、执行、验证和持续优化构建 AIOps 闭环，计划支持反应式故障处理、主动调查和预测式风险管理能力。

- **唯一主 Agent：** YCE 原生 `airuntime` 负责所有 AIOps Turn 的推理循环、工具调度、权限、审批、轨迹及审计。
- **专业能力解耦：** 确定性 Analyzer 负责基于观测数据的规则检测，独立预测算法服务负责资源预测、异常检测与故障风险预测，LLM 负责关联证据、调查、解释和决策辅助。
- **代码复用与全新部署：** 沿用 ZKE 资源服务、缓存、Evidence、Skills、监控 App 和变更链路；新建采集、存储、告警、推理与安全基础设施。
- **可替换数据源：** 稳定业务接口与部署配置分离，替换组件前验证身份隔离、查询语义、可用性和离线交付。
- **统一安全边界：** 固定会话 Cluster、逐次授权、外部工具严格只读；集群变更只经 YCE 原生安全执行体系。
- **全链路加密：** 所有基于 HTTP 的接口一律 HTTPS（包括内网、MCP 和 Webhook），非 HTTP 链路保留原生加密协议。
- **可验证演进：** 每项能力独立开发和验收，算法团队与平台团队通过稳定接口并行推进。

- **生产高可用：** 保留单体 Server + Agent 架构，生产支持多副本、连接路由、任务协调、故障恢复及灾难恢复；本地单副本仅作为开发测试形态。
- **等保二级建设：** 以实际部署的信息系统为对象，落实适用安全控制、部署及运营责任，提供定级、备案、测评和整改支撑；不以软件功能代替实际测评。
- **数据库统一：** 开发及测试全面采用 IvorySQL，预生产和生产采用瀚高数据库管理系统 V9.0；不再部署原生 PostgreSQL 数据库产品，保留必要的兼容协议、驱动和通用 SQL。
- **平台标识统一：** 全平台自有名称、代码标识、配置、接口、资源及数据字段统一为 YCE/yce，从首次构建、初始化和部署起采用统一标识。

**建设范围：** 基于可复用源码开展全新 YCE 建设，以目标数据库直接初始化并全新部署。安全审计、备份恢复、正常版本升级及高可用切换面向 YCE 自身生命周期。

## 开发任务总览

全部 48 项工作按开发依赖排列，编号即主要实施顺序；阶段为集成交付顺序，不要求团队逐项串行开发。任务详情见第 13 章，发布验收见第 14 章。各项为计划交付能力。

### 第一阶段：平台基础与安全架构

先统一标识、目标数据库、安全与测试契约，形成可持续开发的基础。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 1 | YCE 全平台标识统一 | 所有自有品牌、代码及字段、资源、协议、镜像、配置和文档统一采用 YCE/yce；从首次构建和部署起完成残留检查。 |
| 2 | 数据库全面替换与适配 | 开发测试统一 IvorySQL，预生产生产统一瀚高 V9.0；完成初始化 Schema、配置、CI、兼容性及备份恢复验证。 |
| 3 | 网络边界与安全通信 | 建立安全分区、最小访问、出站控制及 HTTPS、QUIC/mTLS、数据库 TLS 安全链路。 |
| 4 | 统一身份认证与账号安全 | 完善认证、账号生命周期、口令与登录限制、会话和凭证管理、企业身份接入。 |
| 5 | RBAC 与权限安全增强 | 完善最小权限、职责分离、服务身份、授权期限、撤销及权限变更审计。 |
| 6 | 数据安全与密钥管理 | 实施数据分类、敏感数据加密与最小访问、密钥轮换、脱敏、授权导出及安全删除。 |
| 7 | 统一安全审计与日志管理 | 统一认证、授权、管理、AI、自动化及安全事件审计，按规定留存相关网络日志。 |
| 8 | 应用安全与入侵防护 | 覆盖 Web/API、终端、上传、Webhook、外部工具和 AI 特有攻击面的安全防护。 |
| 9 | 软件供应链与漏洞管理 | 版本锁定、SBOM、依赖和镜像扫描、完整性验证、安全补丁及离线更新。 |
| 10 | 安全配置基线与安全运营 | 提供可执行安全配置检查及安全事件监控、处置、应急与恢复规范。 |
| 11 | 测试与安全回归 | 前置落实 HTTPS 与安全通信基础，全程执行功能、集成、规模及安全回归测试，确保权限隔离、诊断正确性、资源预算、双环境数据库兼容、全量标识及平台功能正确性。 |

### 第二阶段：生产高可用基础

完成目标数据库 HA、备份、共享协调、连接路由与 Runtime 高可用；建立外部依赖隔离。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 12 | 数据库高可用 | 生产使用瀚高 V9.0 高可用方案，支持故障切换、事务安全、连接恢复及迁移互斥。 |
| 13 | 数据备份与灾难恢复 | 建立加密备份、独立存储、保留策略、恢复点及恢复时间目标、恢复演练。 |
| 14 | 分布式任务协调与幂等控制 | 复用目标数据库事务实现原子认领、租约、代际隔离、全局预算及重复任务防护。 |
| 15 | YCE Server 多副本高可用 | 梳理进程内与共享状态，支持多副本 API、统一入口、配置一致性、故障接管及全局限额。 |
| 16 | Agent 连接与跨副本路由 | 保留 QUIC/mTLS，建立连接归属、受控内部转发、代际隔离、断线重连和故障转移。 |
| 17 | AIOps Runtime 高可用 | 实现 Turn 单有效执行者、持久轨迹、审批接管、SSE 续读、取消及不确定写入核验。 |
| 18 | 可观测性与外部服务高可用 | 实现观测、告警、LLM、预测及 MCP 的故障隔离、超时、限流、降级与恢复。 |

### 第三阶段：确定性诊断与证据

建立规则及评测基线，先落实来源授权，再交付健康扫描。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 19 | Analyzer 能力盘点 | 对照 K8sGPT 与现有 `kubernetesdescribe`，形成规则覆盖、数据依赖、缓存字段和实际缺口清单。 |
| 20 | Agent Evals | 执行 A–G 七组故障对照，分离规则、二次推理、专业复核和主动补证的收益。 |
| 21 | 专用诊断与 K8sGPT 规则融合 | 打通 AI 查询和变更验证的类型分派，按缺口补规则，保留原生访问与审计。 |
| 22 | Evidence 证据体系增强 | 统一证据标识、资源身份、时间范围、数据来源及完整性，确保实时结果、历史、导出、派生内容及模型上下文受当前权限约束；基础来源授权先于健康扫描交付。 |
| 23 | 集群健康扫描 | 实现独立健康扫描服务及 `scan_cluster_health`，支持固定集群内缓存优先的批量扫描、分页、去重、Coverage、Evidence 和预算控制，基础来源授权同步交付。 |

### 第四阶段：数据接入与专业调查

新建观测数据服务，完成工具、技能、RCA 及变更验证。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 24 | 新建可观测性底座 | 新部署指标、日志、采集及告警组件，保留原生查询、作用域控制与 Console。 |
| 25 | CompositeToolSet 组合工具体系 | 组合原生与外部只读工具，复用 Runtime 授权、审批、审计和生命周期管理，保证同一 Turn 工具契约一致。 |
| 26 | 双向 MCP 与调查身份隔离 | 分离调查委派和只读取证目录。先验证授权隔离、凭据传递、取消和禁止递归。 |
| 27 | 外部 Skills 扩展 | 支持管理员只读 `skills_dir`，加载经过审核且依赖工具可用的专业运维技能。 |
| 28 | 专业 RCA 与自主取证 | 原生调查优先，复杂问题经授权进入证据复核或受控动态补证，结论由 YCE 校验。 |
| 29 | 变更效果验证 | 结合资源状态、Event、Metrics、Logs 与业务 SLI，区分资源就绪和业务恢复。 |

### 第五阶段：独立预测能力

先确定接口与双层评测，再按算法能力完成预测及可视化；算法研发可从第一阶段并行启动。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 30 | 预测算法统一接入 | 建设独立预测算法服务，通过 HTTPS Prediction Adapter 与 CompositeToolSet 提供五类稳定预测工具，统一授权、作用域及结果契约。 |
| 31 | 算法生命周期与评测 | 算法训练、模型更新和评测独立于 YCE Agent Runtime，形成 Prediction Evals 与 Agent Evals 两个评测层级。 |
| 32 | 资源预测与容量规划 | 预测资源使用趋势、容量需求、缺口及阈值到达时间，具体资源类型按算法服务能力扩展。 |
| 33 | 异常检测与故障预测 | 按算法能力及可用观测数据识别异常及未来风险，输出适用的故障类型、风险等级、时间窗口和关键影响因素。 |
| 34 | 预测结果可视化 | 复用现有监控 App、资源详情及 AIOps 界面，通过后端授权接口展示预测曲线、区间、风险、异常时间线和证据。 |

### 第六阶段：主动运维与人机协作

在执行归属与委派安全基础上，交付触发、巡检、预测预警、共享和接管。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 35 | 自动化安全控制 | 建立显式可撤销委派、工具白名单、原子准入、去重、冷却、并发与配额限制、取消、重启恢复及审计；委派与准入先于自动调查。 |
| 36 | 告警自动触发 | 新部署 Alertmanager。经 HTTPS Webhook、固定集群映射与任务准入启动只读调查。 |
| 37 | 定时巡检 | 对指定集群执行周期性健康和容量检查，仅在必要时启动 AI 深入调查。 |
| 38 | 预测驱动的主动运维 | 将预测风险指标通过 HTTPS 写入授权指标空间，复用告警系统触发自动只读调查及预防性维护建议。 |
| 39 | 共享调查记录 | 在 Project 内按访问者当前权限共享自动调查结果和证据，保持原始记录的应用层追加写入及审计约束。 |
| 40 | 人工接管 | 基于已授权摘要创建个人会话，由值班人员以本人权限继续取证、审批、修复和验证。 |

### 第七阶段：生态扩展与有限自治

按场景扩展 Trace 与专业生态，在证据、安全及效果门禁通过后实现有限自治。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 41 | Trace 接入 | 通过新部署的 OpenTelemetry Collector 对接 Trace 存储，验证跨信号身份及关联。 |
| 42 | 外部专业工具生态 | 按故障类型开放经验证的只读查询。HolmesGPT 仅通过 YCE 获取业务数据。 |
| 43 | Incident 事故管理 | 在共享调查基础上逐步实现事故聚合、生命周期、影响范围、修复记录与复盘。 |
| 44 | 有限自动修复 | 在评测与安全门禁达标后，以独立策略限制低风险修复动作，复用原生预检、授权、审批及验证链路。 |

### 第八阶段：生产部署与合规验收

完成生产部署、离线交付、高可用实测和实际系统等保建设支撑；部署、安全及测试从第一阶段持续开展。

| 编号 | 开发任务 | 核心工作与交付目标 |
|---|---|---|
| 45 | 生产部署与滚动升级 | 提供多节点部署、负载均衡、健康检查、优雅退出、协议与迁移兼容及回滚。 |
| 46 | ARM64 离线部署 | 完成麒麟 V10、Linux ARM64 离线交付和数据库验证，按 §12.2 核验 Kubernetes 版本及维护条件。 |
| 47 | 平台自身可观测性与高可用验收 | 监控平台运行与依赖，完成故障切换、网络分区、规模及滚动升级验收。 |
| 48 | 等保二级建设与测评支持 | 建立适用控制项、功能、配置、制度和证据的映射，支持实际定级备案及测评整改。 |

**执行原则：** 标识、数据库、安全和 HA 契约优先；测试与安全回归自第一阶段持续开展，备份及恢复基础随数据库交付，生产验收在最后阶段汇总。规则及算法研发可并行开展；预测可视化依赖授权结果接口，预测预警依赖告警及委派准入，有限自治依赖全部适用安全与验证门禁。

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
| `pkg/server/store` | 关系数据库会话、轨迹、Turn 账本、用户反馈 | 适配 IvorySQL / 瀚高 V9.0，按需增加协调、委派、事故记录 |
| `pkg/server/rbac` | Global/Tenant/Project 授权与作用域 | 原有权限复用；新增外部数据源/委派时单独设计 |
| `web/console/src/apps/aiops` | 对话、轨迹、评估、深链、审批 UI | 扫描结果、调查摘要、事故入口 |

**关键源码依据**

| 路径 | 基线行为 | 直接影响 |
|---|---|---|
| `pkg/server/server.go`、`store/ai_sessions.go`（相对 `pkg/server/`） | 启动调用 `RecoverInterrupted`，存储层 `InterruptAITurns` 清理仍在运行的 Turn | 扩容会影响其他副本的正常任务 |
| `pkg/server/airuntime/runtime.go`、`approval.go` | jobs 和待审批对象保存在进程内 | 共享数据库仍需处理取消、审批和归属 |
| `pkg/server/agentconn/manager.go` | 连接和按 Cluster 索引均为进程内映射 | 普通入口负载均衡无法定位持有连接的副本 |
| `deploy/chart/templates/` | Server 使用 Recreate，内置数据库和指标存储使用单副本 | Server 扩容、数据层冗余和滚动升级需分别验证 |

**诊断与运行时现状**

- `describe_resource` 当前只对 Pod 调用 `DescribePod`；VPA 与 KEDA ScaledObject 在 `DescribeResource` 内有专门分支。其余通用路径返回对象和 Event，不产生 Findings。因此不能把该工具当作“所有 family 都已可诊断”。
- `pkg/server/kubernetesresource` 的通用 `ListResources` 以 full object 返回并支持 `limit/continue`，单次上限 500；`ListPodDetails` 可批量返回 Pod 详情，但仅返回截断布尔值，不返回下一页 token；其 `podDetail` 转换要求 Namespace 匹配，不能直接用于全 Namespace 扫描。Workload、Node、Storage 的列表接口只返回摘要，详情仍以单对象 `Get*` 为主。现有 `pkg/agent/resourcecache`、`kubernetesresource/summary_list.go` 与 `summary_objects.go` 已提供缓存摘要和分页；缓存字段是否满足规则输入须逐项核对。
- Event 读取走 `pkg/server/resourcewatch`，既有 describe 路径按对象 UID 单独取快照；集群级初始快照存在，但单次最多 500 条 Event，超出只能标记截断。
- 仓库没有可直接复用的签名扫描 Cursor 实现，也没有 `evals/` runner；Console 的“评估”Tab 提供 Turn 运行结果与用户反馈统计，不是故障诊断 Evals。
- `aisession.Evidence` 已有 Kind、Cluster、Tenant/Project、Namespace、GVK、Name、ResourceVersion、Query/Expression、Container、From/To；没有 UID、ObservedAt 和完整性状态。轨迹每条正文上限 32 KiB、参数 4 KiB、Evidence 32 条，现有工具另有文本裁剪限制。

现有运行时默认预算（可配置）：Turn 20 分钟、40 Steps、120 次工具调用、同 Step 最多 10 个并发读取；每次委派最多 3 个并行子任务，分支各 8 Steps、24 次工具调用、5 分钟。子任务具有独立分支预算，不能将主循环的 120 次工具调用视为包含所有分支和底层 I/O 的硬上限。扩展功能须共享 Turn 累计资源预算，并限制跨 Turn 的平台总并发；不得按对象数量、分支数量或连接器数量无界放大。

现有 `ToolSpec` 已支持静态/条件权限、敏感标记及动态敏感判断、写操作标记、目标提取；Runtime 自动检查静态 `Permissions`，条件权限须由工具内部实际执行授权；`ToolInvocation` 的 ClusterID/UserID/TurnID/IdempotencyKey 由 Runtime 赋予；`ToolResult` 已有 Evidence、Failed、Denied、Trusted 等字段。优先在这些契约内演进，不另造平行工具注册与执行系统。

现有 `Runtime.Trajectory()` 会重验 Evidence/View 权限，但仅在全部 Evidence 被拒且记录为 Context/ToolResult 时替换正文；混合来源、无 Evidence 正文、模型总结和压缩摘要尚缺完整来源权限控制。`visibleEvidence()` 会压缩证据数组；新增页内引用须保持正文与证据原子一致。现有 `authorizeEvidence()` 仅识别 resource、event、metric、log、helm_release，扩展数据源须同步增加权限及导航校验。现有 Runtime 的身份校验、Session 归属及工具服务路径依赖自然人身份；后台委派需要显式改造（§11.2）。

现有 HTTP Server 与 Pod Access 可选择 HTTP 或 HTTPS，模型地址允许两种协议，开发数据库配置存在明文连接路径；全链路加密是目标约束，须按 §5 实现和验收，而非当前默认行为。

### 1.2 不可改变的架构边界

1. 会话固定 Tenant/Project/Cluster；模型不能输入另一个 Cluster ID，不能从一个会话跨集群调查或执行。多集群巡检未来可由平台调度器拆成独立单集群任务。
2. Server 不持有用户 kubeconfig，不直连目标 Kubernetes API Server；集群读写仍走目标 YCE Agent。平台指标查询等沿已有 Server 服务路径处理。
3. `ai.run` 仅允许使用 AIOps，不代替资源、Event、日志、指标、审计或写入权限。每次调用及审批后重验当前授权；历史证据、缓存、导出、后台任务同样受约束。
4. 工具目录由 Server 维护；模型和会话不得注册工具、修改 Schema 或选择外部凭证。外部文本均为不可信数据，包括 MCP 返回、日志、Event、注解、外部 Runbook。
5. 结构化写操作优先，写入继续复用已有 DryRun、`preview_id`（适用的操作）、审批、身份保护、幂等与审计路径。实际提交不得接受可替换的预检参数。终端不是绕开这些规则的替代执行器；不得扩大现有终端权限。
6. 不自动读取或向模型传送 Secret 正文、平台凭证、kubeconfig；业务日志也可能意外包含凭证，需要过滤、限长、审计和管理员数据外发策略。不得宣称脱敏能保证发现所有秘密。
7. 轨迹保持应用层 append-only 与审计约束；新状态通过独立投影/领域记录更新，普通用户不得修改历史。该约束不等同于抵抗数据库管理员篡改的密码学防篡改机制。读取失败、数据缺失、无异常、权限拒绝必须可区分。
8. 现有 Server 基线只支持单副本部署。生产目标为多副本单体 Server + Agent；新模块从设计开始区分共享状态、执行归属和可丢弃缓存，遵循 §6 的高可用契约。单副本可用于本地开发及基础测试，不代表生产 HA 已验收；不以微服务重构或新增消息中间件为前置条件。

## 2. 外部项目与数据源使用策略

| 参考对象 | YCE 采用方式 |
|---|---|
| K8sGPT | 对照固定提交的 Analyzer 和测试，独立表达规则语义，随 YCE 发布。无运行时依赖，不导入 Result CR |
| HolmesGPT | 规划独立专业调查服务。只接收 YCE 授权的输入，动态证据只能经 YCE 只读 MCP 获取。无变更权 |
| Robusta | 借鉴事件聚合、触发、确定性富化和人机协作 |
| VictoriaMetrics、VictoriaLogs、VictoriaTraces | 新设指标和日志存储，链路追踪按需要单独验收 |
| vmalert、Alertmanager | 新建规则计算、通知路由、分组、抑制及 Webhook 链路 |
| OpenTelemetry | 新部署 Collector，明确采集归属、资源标签映射和传输范围 |
| Grafana、GitOps、Kyverno、Trivy、Popeye 等 | 按需接入经过审核的只读能力 |
| Chaos Mesh、ITBench 等 | 用于隔离环境的故障实验及评测 |

按交付能力选择并安装所需依赖。仅参考源码的项目不进入运行环境。引用或移植上游代码前固定版本、核查许可证、依赖、接口与所需权限；不得用外部 Kubernetes/Helm 工具绕过 Agent、RBAC 和原生执行链路。

## 3. 总体架构

```mermaid
flowchart TD
  U["Console 人工交互"] -->|HTTPS| LB["高可用入口"]
  LB -->|HTTPS| Z["YCE Server 多副本 API"]
  Z --> R["YCE Native Runtime"]
  Z --> Q["共享状态 / 执行归属"]
  R --> Q
  Q -->|数据库 TLS| DB["目标数据库：开发 IvorySQL / 生产瀚高 V9.0"]
  T["定时巡检"] --> A["显式委派与任务准入"]
  AM["新建告警系统"] -->|HTTPS Webhook| A
  A -->|告警调查准入| R
  A -->|巡检授权| H["Health Scan Service"]
  H -->|必要时启动调查| R
  R -->|HTTPS| L["LLM 推理服务"]
  R --> S["内置与管理员 Skills"]
  R --> C["CompositeToolSet"]
  C --> N["原生 aitools"]
  N --> H
  H --> G["Agent 连接归属与路由"]
  K["目标 YCE Agent"] -->|主动建立 QUIC/mTLS| G
  K -->|HTTPS| API["Kubernetes API Server"]
  C --> P["Prediction Adapter"]
  C --> M["YCE 调查 MCP 客户端"]
  H --> RH["原生与 K8sGPT 融合规则"]
  N --> G
  N -->|HTTPS| D["可观测性数据源"]
  P -->|HTTPS| F["独立预测算法服务"]
  M -->|MCP over HTTPS| X["HolmesGPT 适配器"]
  X -->|HTTPS| HG["HolmesGPT 专业调查"]
  HG -->|MCP over HTTPS| RO["YCE 只读取证入口"]
  RO --> AC["逐次授权与预算"]
  AC --> G
  AC -->|HTTPS| D
  AC --> E
  F -->|HTTPS| D
  F -->|HTTPS 风险指标写入| D
  AR["告警规则引擎"] -->|HTTPS 查询| D
  AR -->|HTTPS 通知| AM
  N --> E["Evidence / 轨迹 / 审计"]
  P --> E
  M --> E
  E --> R
  R --> J["调查结论 / 决策 / Console 深链"]
  J -->|有效授权及适用审批| W["原生预检 / 授权 / 审批 / 变更"]
  W --> G
  W --> V["效果验证与持续优化"]
```

| 层次 | 职责 |
|---|---|
| 感知层 | Kubernetes、Metrics、Logs、Traces、Events、Audit 等授权数据 |
| 检测层 | 原生 Analyzer、健康扫描、确定性 Findings |
| 预测层 | 独立服务计算资源趋势、异常行为、未来故障风险 |
| 调查层 | 原生 Runtime、Skills、CompositeToolSet、Evidence、多源 RCA |
| 执行层 | YCE RBAC、DryRun、审批、幂等、变更及审计 |
| 验证层 | Kubernetes 收敛、业务恢复、风险降低、评测与复盘 |

内部模块调用是进程内接口，并非额外网络服务。预测服务与 YCE 独立部署，不构成第二个 Agent；其风险结果和证据与原生 Findings 统一进入 YCE 调查流程，但保持不同语义。

## 4. 平台标识与数据库基础

### 4.1 YCE 全平台标识统一

自有可变标识统一采用 `YCE`（品牌及常量）、`yce`（机器名称）和 `Yce`（适用语言命名风格）。统一标识覆盖整个项目及运行环境，不能仅替换界面或方案文档。

| 范围 | 目标 |
|---|---|
| 源码与仓库 | 仓库名称、Go Module/Import、Package、类型、函数、变量及自有常量统一；仓库地址以实际创建或更名结果为准 |
| 前端及产品 | 标题、Logo、组件、路由、浏览器存储键、用户可见文案与资源文件 |
| 构建与发行 | `yce-server`、`yce-agent`、CLI、镜像、Chart、Release、CI/CD、Artifact、安装卸载脚本 |
| 配置与文件 | 配置文件名、字段、默认值、`YCE_*` 环境变量、安装路径、数据目录、缓存、服务名 |
| API 与协议 | 自有路径、字段、Header、错误标识、Protobuf package、服务名、协议标识、SDK 和生成代码 |
| Kubernetes | Namespace、Deployment、Service、ConfigMap、Secret、Label、Annotation、CRD、API Group、Finalizer、RBAC、ServiceAccount、Helm Values |
| 数据库 | 数据库名、账号、Schema、表/列名、JSON 字段、自有枚举及默认值，统一初始数据模型、授权与 Schema 版本记录 |
| PKI 与运行标识 | 证书主体/SAN、服务身份、信任配置、Metric Name/Label、告警规则、日志来源与审计新事件标识 |
| 测试与文档 | Fixture、Mock、测试、示例、README、部署与 API 文档、监控规则及仪表盘 |

从首次构建和全新部署起，所有自有命名、资源引用、协议、证书身份、数据库初始字段和默认值统一使用 YCE/yce，重新生成协议代码及 SDK，并验证实际运行标识一致。无需兼容旧接口或配置。

第三方许可证、外部标准及接口按原义保留，不以文本替换破坏其正确性。对可控源码、配置、生成代码、构建产物、镜像、资源、数据库标识及 UI 实施大小写不敏感的旧标识残留检查；CI 将上游出处、版权与许可证、第三方协议常量及不可变引用逐项列入例外清单。生成文件只从源定义重建。旧 ZKE 客户端、Agent、证书与数据库不得混接新平台。首次发行后按 YCE 自身版本策略兼容升级。

### 4.2 数据库全面替换与适配

| 环境 | 数据库 |
|---|---|
| 开发、本地运行、自动化测试 | IvorySQL（PostgreSQL 兼容模式） |
| 预生产、生产兼容性与 HA 验收 | 瀚高数据库管理系统 V9.0 |
| 正式生产 | 瀚高数据库管理系统 V9.0 高可用部署 |

全面移除原生 PostgreSQL 数据库产品的部署依赖，包括容器镜像、Compose、Helm/Kubernetes 清单、初始化脚本、CI 测试实例、默认连接及部署文档。保留兼容 PostgreSQL 的通信协议、Go 驱动、连接池和必要的通用 SQL；兼容协议名称及第三方驱动名称不是待替换的数据库部署产品。优先保留既有 `store` 和数据模型，不引入 Oracle 专有语法或多数据库 ORM，不维护两套业务 SQL。IvorySQL 版本根据生产版本和实际兼容性选择；瀚高 V9.0 固定经验证的具体补丁版本、授权、架构及高可用组件，不假定两者所有功能完全一致。

- 盘点可复用 SQL、Schema、初始化与版本演进脚本、UUID、JSONB、索引、约束、时间类型、排序规则、事务、锁、错误码、并发与连接池；尤其验证任务认领、唯一约束、租约、迁移互斥和故障切换后的语义。
- 更新开发测试、CI、镜像、数据库名和用户、安全配置、离线安装及部署清单；数据库身份与访问使用 TLS、最小权限及受控凭证。验证目标版本的 ARM64 支持、备份恢复、安全审计与高可用能力；供应商能力以实际产品版本为准。
- 在 IvorySQL 和实际瀚高 V9.0 上从空库执行完整初始化，验证 Schema、行约束、序列、引用完整性、种子配置和业务读写。后续 YCE 版本使用受控 Schema 演进脚本，验证正常升级、互斥及备份恢复。IvorySQL 回归不能代替实际瀚高 V9.0 集成、性能、事务、HA、备份恢复及安全验收，生产发布以实际目标数据库测试通过为门禁。

### 4.3 数据库兼容性放行清单

ZKE 使用 pgx/v5。基线有 8 个嵌入式 SQL 迁移文件，迁移器记录名称及 SHA-256。首次初始化 YCE 时冻结新命名与校验和，此后只追加迁移。IvorySQL 在建库和连接池取连接时核验 PostgreSQL 兼容模式。瀚高需取得准确产品版本、驱动支持、授权和 ARM64 安装介质，不能从 PHP 接口文档推断 Go 兼容性。

| 验证对象 | 执行方式 | 通过条件 |
|---|---|---|
| 迁移互斥 | 两个进程同时初始化，在单个迁移事务中途断开，再重启 | `pg_advisory_lock` 在同一数据库会话持有并释放，DDL 与元数据一致，无孤立锁或重复种子。禁止经事务池复用会话锁 |
| 权限并发 | 并发初始化首位管理员、修改最后管理员授权及创建同名对象 | 验证 `pg_advisory_xact_lock`、`hashtextextended` 与 SQLSTATE `23505` 的实际行为，冲突正确映射且管理员约束不被破坏 |
| 业务读写 | 回放用户、会话、审批、JSONB 轨迹、审计和带时区时间，测试分页与回滚 | 同一测试集得到一致的授权、排序、约束和事务结果 |
| 主备切换 | 提交后响应前切换主库，再用业务请求 ID 核验 | 连接池剔除旧连接，先确认提交状态。不得把连接错误直接当成事务回滚 |

若目标库不支持必要的锁语义，先验证专用迁移作业和事务协调行方案，连同业务互斥一起复测。未通过前禁止并发初始化与生产切换。数据库负责人交付版本矩阵、SQL 测试报告、切换时间线与恢复校验记录。

## 5. 全链路 HTTPS 与安全通信

**所有基于 HTTP 的网络接口统一采用 HTTPS，内网、容器间和跨集群通信均不得使用明文 HTTP。** 此约束覆盖所有新增接口及最终部署中的既有 HTTP 服务。

| 通信链路 | 协议 |
|---|---|
| 浏览器 Console / API / SSE → YCE Server | HTTPS；WebSocket 使用 WSS |
| YCE → LLM 推理服务 | HTTPS |
| YCE → 独立预测算法服务 | HTTPS REST API |
| YCE MCP Client → HolmesGPT MCP 适配器 | HTTPS Streamable HTTP，独立委派身份 |
| 适配器 → HolmesGPT → 批准的模型端点 | 各跳 HTTPS，分离服务身份与调用凭证 |
| HolmesGPT MCP Client → YCE 只读取证入口 | HTTPS Streamable HTTP，服务身份与逐调查授权共同校验 |
| YCE → 其他只读连接器 | HTTPS，按实际协议限定能力 |
| YCE 查询服务、独立预测服务 → 授权数据源 | HTTPS；HolmesGPT 不直接持有数据源凭证 |
| 观测采集、Remote Write、告警规则查询及组件内部 HTTP 通信 | HTTPS |
| 算法服务 → 预测指标写入接口 | HTTPS |
| 告警系统 → YCE Webhook | HTTPS |
| Pod Access、内部 HTTP 代理、其他 HTTP 管理、健康检查及集成接口 | HTTPS；WebSocket 使用 WSS |
| YCE Server ↔ YCE Agent | 原有 QUIC/mTLS |
| Agent → Kubernetes API Server | HTTPS，沿用 Kubernetes 身份机制 |
| YCE Server → IvorySQL / 瀚高 V9.0 | 数据库原生 TLS，校验服务身份 |
| YCE Server 副本之间 | HTTPS，按需 mTLS，受控内部服务身份 |
| 私有镜像仓库 | HTTPS |

TLS 使用受信任证书或企业内网 CA，校验链路证书及服务身份，禁止 `insecure_skip_verify`、明文回退和未验证的证书；按需使用 mTLS，认证与业务授权独立实施。CA、证书及凭证通过受控配置管理，支持离线分发、轮换及失效处理，不向模型暴露。所有端点默认拒绝 `http://` 与降级重定向。对不直接支持 TLS 的现有组件，采用受控 TLS 代理并以 TLS 保护网络后端链路，或采用仅限本地进程的受控 Unix Socket，或升级组件；不允许 TLS 终止后通过未保护的网络转发。若无法满足要求，不接入最终环境。原有非 HTTP 协议保留原生安全通信，不强制转换。

**实施门禁（任务 11 的前置子项）：** 核对 Server、Pod Access、模型接入、数据库、观测读写、告警、代理和镜像仓库的实际协议；实现统一的 HTTPS 客户端信任配置、私有 CA、服务名校验及明文/降级拒绝，修正现有允许 HTTP 和数据库明文的配置与部署路径。IvorySQL 与瀚高 V9.0 使用校验身份的 TLS（兼容驱动如 `sslmode=verify-full`，须实测）。新增网络接口以此为前置条件，不允许临时明文交付；全部网络链路按最终部署约束验收。HTTPS 健康探针或 Ingress TLS 不等同于客户端身份校验及后端加密验证；必须单独测试证书、服务身份与链路。

**现有模板整改清单。** 检查 `server-configmap.yaml` 的注册入口、`server-deployment.yaml` 的 `sslmode=disable`、`_helpers.tpl` 的指标读写地址，以及安装提示、Agent 引导、模型和 Pod Access 配置。分别对内置与外部依赖渲染清单。实测私有 CA、错误 SAN、过期证书、证书轮换和重定向。证书错误必须中断并记录不含秘密的失败原因。探针只证明存活，另用校验 CA 和服务名的客户端做链路验收。

### 5.1 等保二级安全建设

以实际部署和运营的信息系统为保护对象，依据 GB/T 22239-2019《信息安全技术 网络安全等级保护基本要求》、GB/T 28448-2019《信息安全技术 网络安全等级保护测评要求》、GB/T 22240-2020《信息安全技术 网络安全等级保护定级指南》及现行《中华人民共和国网络安全法》开展建设。具体定级、适用控制项、云计算等扩展要求、责任边界和测评结论由实际系统及运营方确认。平台具备支撑二级要求的技术能力不等同于实际系统已通过测评。

| 安全领域 | 建设内容 | 责任主体 |
|---|---|---|
| 安全物理环境 | 机房、供电、环境及物理访问保护 | 基础设施及运营方 |
| 安全通信网络 | 网络架构、通信保护、可靠性与信任 | 平台、网络及部署方 |
| 安全区域边界 | 分区、访问控制、边界监测及入侵防护 | 平台、网络及安全运营方 |
| 安全计算环境 | 身份鉴别、访问控制、审计、数据与应用安全 | 平台及部署方 |
| 安全管理中心 | 适用管理及审计能力、独立授权与集中管理 | 平台及运营方 |
| 安全管理制度、机构、人员 | 制度、职责、授权、培训与人员管理 | 运营方 |
| 安全建设管理 | 安全设计、供应链、测试、交付与整改 | 研发、部署及运营方 |
| 安全运维管理 | 配置、漏洞、监控、备份、事件响应与应急 | 平台及运营方 |

### 5.2 身份、数据及应用安全

- 支持本地账户安全、企业身份认证、登录失败限制、会话生命周期及凭证撤销；按实际要求实施增强认证（如管理员 MFA），不将 MFA 或固定三权分立形式误作所有二级场景统一强制条款。沿用 §1.2 和 §11.2 的授权与委派边界，服务身份单独管理。
- 统一安全审计事件及关联 ID，采用可信 UTC 时间源，覆盖身份、授权、管理、关键操作、工具、审批、后台任务及安全事件。按职责授权查询、归档、导出与完整性保护，关键安全事件投递故障必须告警；对关键写操作定义审计不可用时的拒绝或安全处置策略。依据现行《网络安全法》，相关网络日志依法留存不少于六个月；业务日志、对话、模型输入及预测数据按分类和实际要求设定期限，不无差别保存敏感原文。
- 分类保护身份信息、凭证、证书私钥、数据及备份；敏感数据按要求加密存储，密钥与密文分离，落实轮换、备份恢复及最小访问。模型、工具、日志与审计不得获得非必要秘密；限制数据导出、外发和保留期限，明确合法合规的数据销毁及留存例外。需要商用密码应用或其他专项要求时按适用规定另行评估。
- 最小网络暴露和出站白名单，区分管理、用户、Agent、存储和外部服务区；限制跨区调用、禁止任意转发和跨作用域查询。对 API、Console、Webhook、文件、终端、MCP 及模型接口统一执行安全测试、速率/容量限制、输入验证和重放防护。复用成熟防火墙、入侵防护、漏洞扫描设施，不自建全套安全平台。
- 依赖、镜像、数据库和外部组件纳入版本及补丁管理，输出 SBOM、漏洞整改记录和完整性验证；离线环境建立可验证的补丁导入、漏洞库更新、回归及升级流程。操作系统、容器、Kubernetes、数据库、Server、Agent、证书与日志配置均建立可执行安全基线。

### 5.3 合规交付

建立适用控制项编号、实现/配置位置、适用性判断、责任人、验证方法及证据的映射清单。提供资产与拓扑、数据流、权限矩阵、配置基线、审计样例、漏洞及安全测试报告、备份恢复和应急演练记录、整改记录及制度模板。实际运营单位落实定级、备案及测评整改要求；不在代码验收中宣称取得等保证明。

## 6. 生产高可用与灾难恢复

生产采用多副本 YCE Server、独立 Agent、成熟负载均衡设施、瀚高 V9.0 高可用数据库及按需高可用外部服务；保留单体架构，不默认增加 Redis、Kafka 或独立工作流平台。副本数、节点和故障域依据容量和可用性目标确定；三个 Server 副本为参考部署，不是充分条件。负载均衡、数据库、存储、DNS、PKI 和网络均须检查单点及共因故障。

```mermaid
flowchart TD
  U["Console / API"] -->|HTTPS| LB["冗余负载均衡"]
  LB -->|HTTPS| S1["YCE Server A"]
  LB -->|HTTPS| S2["YCE Server B"]
  LB -->|HTTPS| S3["YCE Server C"]
  S1 <-->|HTTPS 内部路由| S2
  S2 <-->|HTTPS 内部路由| S3
  S1 <-->|HTTPS 内部路由| S3
  S1 -->|数据库 TLS| DB["瀚高 V9.0 HA 统一端点"]
  S2 -->|数据库 TLS| DB
  S3 -->|数据库 TLS| DB
  AG["各 Cluster Agent"] -->|QUIC/mTLS| Q["可达 Agent 接入端点"]
  Q -->|QUIC 连接分配| S1
  Q -->|QUIC 连接分配| S2
  Q -->|QUIC 连接分配| S3
  DB --> BK["加密备份 / 独立故障域"]
  S1 -->|HTTPS| EX["独立可观测性 / LLM / 预测 / MCP"]
  S2 -->|HTTPS| EX
  S3 -->|HTTPS| EX
```

图中 Agent 通过支持 UDP/QUIC 的接入设施或受控端点建立连接，不经普通 HTTP 反向代理；数据库仅保存归属和协调状态，不转发 QUIC 数据流。内部跨副本路由使用认证、授权及身份校验的 HTTPS 服务接口，禁止直接访问目标 Kubernetes API Server。具体连接分配、网络可达性、QUIC 流及终端转发需按实际部署验证。

| 模块 | 状态与高可用设计 |
|---|---|
| API 与认证 | 共享有效认证/撤销状态及安全配置；请求可到任意健康副本，不依赖浏览器粘性会话保障授权 |
| Agent 连接 | 连接由单一有效持有副本管理；共享归属、租约、连接代际及心跳；请求按 Cluster 路由并逐次授权，重连后旧连接失效 |
| Runtime 与审批 | 每 Turn 一个有效执行者，持久化关键状态、轨迹、审批与取消；SSE 按序号重连续读；只读任务可按策略恢复或中断 |
| 任务协调 | 原子准入、唯一约束、租约续期、代际与全局限额，复用目标数据库的已验证事务和锁；定时任务和告警不能重复有效认领 |
| 写入 | 执行端校验当前归属/代际，过期执行者不能发起新写；已提交未知结果先核验，不盲目重放；无法安全隔离的路径禁用自动接管写入 |
| 缓存与长连接 | 扫描与缓存归属失效时重新扫描；watch、日志、终端连接按明确重连或中断语义处理，不承诺透明迁移 |
| 数据库 | 采用瀚高 V9.0 支持的 HA 方案，统一端点、主备隔离、故障切换、连接重建、迁移互斥及未知事务核验 |
| 外部服务 | 依据实际 SLO 采用成熟冗余方案，独立限流、超时、熔断及降级；非 AI 核心管理不依赖模型服务可用 |
| PKI 与配置 | 统一安全分发证书、信任链与配置版本，私钥最小暴露，防止各副本分别初始化 CA 或产生不一致身份 |

多副本开发前盘点 Server、Agent 和数据库中的进程内状态、共享状态、写入协议、生命周期及故障模式。连接代际和任务租约是不同的归属边界；租约本身不能阻止旧执行者继续调用，必须由接收执行端强制校验 fencing token 或采用等效隔离。数据库不可用或归属不确定时，停止新增受保护写入及任务认领。对已进入外部系统的操作不保证可撤回；以幂等键、条件更新、审计及状态核验避免重复变更。Agent 本身的节点故障恢复须通过冗余部署、连接接管及实际测试验证。

生产部署配置节点/故障域分布、Pod 反亲和或拓扑分布、资源限额、健康检查、计划内中断预算及优雅退出。滚动升级先排空新任务及连接，再处理在途请求；数据库迁移互斥、应用/Schema 向后兼容、Agent 协议兼容及安全回退必须验证。不承诺不可逆迁移可直接回滚。

备份覆盖数据库、配置、审计、必要预测状态与 PKI/密钥，采用一致性、加密、独立存储、最小恢复权限及定期恢复演练。按目标数据库支持的备份和日志恢复机制实施，不能假定不同数据库版本的物理备份互换；主备复制不替代备份。平台监控 API、Agent、Runtime、队列/租约、数据库、证书和外部依赖，监控系统自身故障不应阻断核心管理。

**生产 SLO 与恢复目标（建议初始值，须按业务故障模型和规模确认，不属于等保固定指标）：**

| 指标 | 目标 |
|---|---|
| 核心管理 API 可用性 | ≥99.95%，明确统计窗口与请求成功口径 |
| 单 Server 副本故障 | 整体核心服务保持可用，允许受影响长连接重连 |
| Server 故障接管 | ≤30 秒 |
| Agent 断线恢复 | ≤60 秒，网络和目标集群可用时 |
| 数据库故障切换 | ≤60 秒 |
| 关键持久化数据 RPO | 目标 0，仅在已验证同步持久化及约定单故障模型下承诺 |
| 灾难恢复 RPO / RTO | ≤15 分钟 / ≤30 分钟，按数据规模与灾难范围实测 |
| 未授权操作、越权与故障切换导致的重复集群写入 | 0（受定义故障场景与安全门禁约束） |
| 明文 HTTP 网络接口 | 0 |
| 相关网络日志留存 | 不少于六个月，按适用规定 |
| 发布时未处置的严重安全漏洞 | 0；按明确的漏洞分级及修复验证执行 |

同步复制与写入可用性存在权衡，不能从部署副本数量直接推导 RPO 或 SLO。验收必须覆盖进程/节点故障、网络分区、数据库切换、旧执行者仍在线、连接重建、写入结果未知、备份恢复及滚动升级，并保存实际测量结果。

### 6.1 多副本启用顺序

1. **先消除启动干扰。** 在单副本窗口完成 Schema 扩展和旧任务排空。替换全表中断逻辑，禁止仍运行旧启动逻辑的二进制加入共享库。验证副本 A 调查并等待审批时启动 B，A 的 Turn、审批和轨迹均不改变。
2. **再建立执行归属。** 持久化任务 ID、owner、epoch、lease_until、状态和版本。用数据库时钟和条件更新认领，续租、追加轨迹、审批消费及终态提交均匹配 owner、epoch 和有效租约。更新零行立即停止。仅回收已过期任务，先接管再核对副作用。授权服务不可用时拒绝保护性操作。
3. **区分连接与任务。** 连接代际按 Cluster 维护，执行代际按任务维护。入口校验权限后向持有连接的副本传递短时、绑定目标及请求摘要的身份凭据。持有者复验后走原 Agent 通道。路由失效仅允许安全读取重新定位一次。终端断开后重新授权建连。
4. **先放行读取。** 持久审批绑定请求摘要、目标 UID、版本、操作者和截止时间，只允许一次条件消费。失效时重新预检。SSE 从最后确认的持久序号补读，通知丢失可重建，临时模型增量允许丢弃。副本切换不能自动批准或重复提交。
5. **最后放行写入。** Agent 及最终执行路径必须识别过时代际。两个互不通信的 Agent 仅各自记住最大代际无法隔离旧实例。若无法在执行边界验证有效所有权并阻断旧路径，须先隔离旧实例并核对在途操作，再人工恢复写入。旧协议缺少能力声明时禁用接管写入。资源 UID 与版本用于并发保护，不能单独承担执行者隔离。

| 操作阶段 | 故障后处理 | 必留证据 |
|---|---|---|
| 未提交 | 重新授权并检查预检时效 | 请求 ID、作用域、审批版本 |
| 已发出，响应丢失 | 标记结果未知，冻结同一操作，按 UID、实际状态和操作记录核验 | 请求摘要、两类代际、最后确认点 |
| 已确认提交 | 仅续做效果验证，禁止再次提交 | 变更结果、资源版本、验证窗口 |
| 无法确定 | 转人工，保留未知状态直至有证据 | 核验过程、接管人和最终处置 |

先在隔离环境验证旧进程暂停后复活、数据库分区、Agent 重连、审批与取消竞态、终端断流，再启用滚动升级。恢复时间从故障注入到连续通过目标业务请求计算，分别报告 API、Agent 与实际可操作时间。单副本切换和数据库切换的分项时间不能替代端到端测量。

## 7. 确定性诊断与健康扫描

### 7.1 需求与范围

`kubernetesdescribe` 已按 family 实现了 Pod、Node、工作负载、存储、网络和伸缩规则，但 AI 工具 `describe_resource` 目前只对 Pod（以及 VPA/KEDA）返回规则 Findings；其他对象仍走通用 describe，只返回对象与 Event。Phase A 的目标是无需模型逐个 describe 即可获得集群异常概览，因此优先直接复用各 family 的规则输入和纯规则，不将补齐 `describe_resource` 全部 family 路由作为扫描前置条件，不能沿用“工具已覆盖全部对象”的假设。本阶段候选范围为已有规则可直接应用的 Pod、Node、Deployment、StatefulSet、DaemonSet、Job、PVC、Service 等对象；A0 锁定首批实际支持的 Kind 与检查组，无法取得必要输入的规则明确标为未评估，不以覆盖数量为目标。Ingress/Gateway、HPA、KEDA 等分后续增量接入。未知 CRD 不得被标为健康。

#### 7.1.1 先接通单对象诊断

ZKE 的 `aitools/reads.go` 和 `aitools/changes.go` 分别选择 Pod 或通用 Describe。拟共享同一分派函数，使用 discovery 核实精确 GVR、Kind 与资源作用域；禁止仅凭名字将同名 CRD 路由到核心资源。保留现有 describe 对资源和 Event 的权限要求。同步扩展 DescribeReader、摘要字段、关联对象的 Evidence 和测试替身。单对象调查与批量巡检共享规则，读取路径分开。

| 第一批对象 | 对应现有方法 | 需要返回和验证的内容 |
|---|---|---|
| Pod | `DescribePod` | 既有行为回归，退出原因、容器和 Event 对应关系 |
| Deployment、StatefulSet 等受支持工作负载 | [DescribeWorkload](../../pkg/server/kubernetesdescribe/workload.go) | 代际、期望与可用副本、Owner UID、关联数据是否截断 |
| Service、Ingress | [DescribeService / DescribeIngress](../../pkg/server/kubernetesdescribe/networking.go) | EndpointSlice 完整性、就绪端点、后端引用，避免以匹配 Pod 数代替端点 |
| HPA | [DescribeHorizontalPodAutoscaler](../../pkg/server/kubernetesdescribe/autoscaling.go) | 控制器状态、目标引用、目标读取失败原因 |
| Node、PVC | [DescribeNode](../../pkg/server/kubernetesdescribe/node.go)、[DescribePersistentVolumeClaim](../../pkg/server/kubernetesdescribe/storage.go) | 节点压力与资源统计分别判断，存储绑定和事件分别判断 |
| 未覆盖的 GVR | `DescribeResource` | 标为未覆盖，禁止仅凭空 Findings 判定修复完成 |

还需更新 `describeDigest` 的字段投影与 Evidence 构造。只保留允许展示的状态、引用和有限摘要。关联对象要记录独立身份、访问要求和采集时间。单独检查变更验证支持哪些对象的收敛条件，不能因为 Family 从 generic 变成专用类型就自动给出 passed。Service 就绪也不能证明业务请求已恢复。

#### 7.1.2 按需扫描的边界

先做**按需只读扫描**，不做常驻 watcher、不创建 Finding 数据库、不安装新 Operator、不使用 LLM 执行扫描、不做跨集群扫描，不要求完整拓扑图。底层 Health Scan Service 不依赖 LLM 或 Session/Turn，通过经过授权的执行上下文提供同一套规则、分页、Coverage 和预算能力；交互式工具与后台巡检分别调用该服务。

### 7.2 实现结构

- 扫描服务优先留在 `kubernetesdescribe`，复用各 `*Findings` 纯规则。typed detail 转换属于 `kubernetesresource`；必要时在该 package 增加最小分页详情接口或受控转换入口，不复制转换逻辑、不改变既有 `ListPodDetails` 签名。集群级 Pod 分页保留底层 ContinueToken，并用实际对象 Namespace 做校验；同时验证对象属于请求范围。
- A0 按规则核对缓存字段、同步状态和关联数据需求。缓存满足必要输入时优先复用现有 ResourceCache/summary；否则用有界 `ListResources`（full object、`limit/continue`、单次上限 500）或必要 Get，禁止新建独立 Informer、扩大常驻缓存或逐对象无界查询。Workload、Node、Storage 摘要不能当作完整详情。规则输入不足时，由扫描适配层记录未评估，不修改已有纯规则返回类型；详见 §7.4。
- 优先按 Kind 分页拉取列表；避免每个 Pod 都发一遍独立 `describe_resource`。Event 读取须独立满足 `cluster.event.read`；不能因有 `cluster.read` 就批量读取 Event。现有事件通道按对象 UID 取快照，集群级初始快照单次上限 500 条；扫描应使用一次有界批量快照并按 UID 关联，超过上限必须显式标记 `partial`，而不是逐对象 Stream 或在超限后静默丢弃。日志/Secret/终端不进入 Phase A 扫描。
- 扫描工具静态要求 `cluster.read`；将 `cluster.event.read` 列入 `ConditionalPermissions`，扫描服务在 Event 读取前显式重验执行主体、Tenant/Project/Cluster 和该权限（声明本身不执行授权）。后台巡检使用同一检查，不依赖工具入口代为授权。无 Event 权限仍可进行资源状态检查。每页续读、关联读取、返回缓存结果前均重验对应授权；授权变化则终止相关扫描并丢弃未输出结果。禁止 Secret 正文及其关联读取。
- 记录每条扫描结果的实际来源权限（由 Server 生成、随现有轨迹保存），按 §8.1 扩展现有服务端授权路径，覆盖历史正文、Evidence、导出、后续模型上下文及巡检记录。基础来源授权先于健康扫描交付。首期无需逐 Finding 脱敏：不能安全分离时，整体隐藏受影响的结果；对依赖该结果的摘要、结论和压缩上下文同样保守过滤或要求重新调查。来源不明时不得放行；不得修改原轨迹或宣称可撤回已经外发给模型的数据。
- 对关联数据明确资源版本、采集时间、快照范围；Kubernetes 单一集合的有效连续 LIST 分页可提供一致集合快照，但不同 Kind、独立 LIST、缓存与实时关联读取不构成全局一致事务。不得将扫描称为全局一致快照。
- 在 `aitools` 注册工具，Runtime 继续负责审批、授权、时间预算与轨迹；扫描服务内部增加资源数、底层请求数、并发和字节预算，不应把一次 LLM 工具调用当作无限 I/O。
- 先不新增 Console 独立应用；AIOps 使用已有对话工具结果及对象 Evidence 深链。通过实际使用决定是否独立“健康中心”。

### 7.3 最小契约（示意，不是提交代码）

```go
// Scope 从 YCE 已授权的上下文解析，绝不由模型填写。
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

工具参数建议：`namespace`、`kinds`、`limit`、`cursor`，拒绝未知字段。采用归属副本内存中的有界、短生命周期扫描上下文，不为扫描另建数据库或缓存系统。多副本通过可信内部路由将续页转至归属副本；归属失效、代际变化或源分页失效时返回 Cursor 已失效并重新扫描，禁止静默切换数据源或伪造续页。Cursor 为不可预测的 Server 生成句柄，绑定执行主体、Tenant/Project/Cluster、执行实例（交互式 Turn 或后台 Task/Run）、ScanID、规范化筛选条件及有效期；续读不得改变筛选条件，逐次重验授权。上下文仅保留当前 Kind/来源及底层分页位置、尚未输出的有界结果、覆盖进度与累计预算；不得直接把底层 token 暴露给模型。

当一页资源产生的 Findings 超过输出预算时，先续读剩余 Findings，再推进底层分页，保证无静默遗漏。单 Scan 串行推进；同一 Cursor 重试返回同页（先重验权限），并发续读不能重复推进。来源分页失效、权限变化、TTL 到期或 Server 重启时明确返回失效，重新扫描；不得在旧 Cursor 下切换缓存与实时列表。Turn 或后台 Run 结束/取消、授权失效或上下文过期时回收；限制活动扫描数、缓存字节和累计 I/O，达到上限明确拒绝或结束，不以分页绕过预算。

`NextCursor` 仅表示可续读；正常分页未结束不等于 `Partial=true`。`Partial` 表示已知缺失、失败或无法完成的检查；`Complete=true` 仅在无待续读且声明范围的全部适用检查完成、无缺失时成立。无游标但有缺失时必须给出 Issues；不得宣称全局一致快照。

**建议初始预算（需基准测试后确定）**：每页最多 200 个受评估资源、20 条 Findings、最多 4 个底层并发请求、单次扫描工具 30 秒；A2 前确定每 Scan/Turn 或后台 Run 累计资源数、底层请求数、时间、内存及活动扫描数上限。返回前按实际编码字节、Evidence 数和现有工具裁剪阈值动态装页：不得超过 32 条 Evidence、32 KiB 轨迹正文及更严格的现有工具/整条记录限制；预留 Coverage、Issues 与 Cursor 空间。每条已输出 Finding 必须保留必要证据；超出单页容量时续读，单条结果本身无法装入时明确记录未返回原因，不静默截断。Event 初始快照上限 500 条，截断须映射为受影响检查组的 `partial`。扫描返回声明 Kind 的检查组覆盖；模型工具预算不代替底层 I/O 预算。

**分页与恢复判定。** 只接受 Server 允许的资源类型，空 Namespace 仅在明确获得相应范围授权时表示跨 Namespace。关联对象也必须逐项校验。对 Kubernetes LIST 的 410 ResourceExpired 终止旧扫描，以新 ScanID 从首项开始，禁止拼接前后快照。只有能证明稳定分页的缓存可用于完整性判断。预算耗尽时保留已完成检查及原因，返回 `partial=true`、`complete=false`，不发放可无限续期的游标。

### 7.4 Finding 与 Coverage 模型

优先复用现有 `kubernetesdescribe.Finding`（Code、Severity、Scope、Reason、Message、ExitCode、Evidence）；它没有 rule_version、资源 UID、observed_at 和去重键，这些应由扫描结果的外层 `FindingOccurrence` 包装补充，避免维护两套异常定义。`kubernetesdescribe.Evidence` 只含 Kind/Name，映射到 `aisession.Evidence` 时还需要扫描层自行补 Cluster、GVK、Namespace、ResourceVersion 等可深链信息。

```yaml
# 示例，不是持久化表或现有 API
finding:
  source: yce
  rule_id: CrashLoopBackOff
  rule_version: 1
  severity: warning
  tenant_id: example-tenant
  project_id: example-project
  cluster_id: example-cluster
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
evidence:
  - kind: resource
    cluster_id: example-cluster
    namespace: production
    gvk: v1/Pod
    name: payment-api-7c9f
    uid: uid-123
    resource_version: '17922'
partial: true
complete: false
next_cursor: example-opaque-handle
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

Phase A 仅使用当前结果内的 Evidence 索引，由 Server 校验引用、数量和深链；不提前建设跨工具 Evidence ID。输出前及每次重新授权时，Finding、正文和 Evidence 必须原子处理：先完成过滤，再生成对应页内索引；已持久化记录不得改写，返回视图若不能安全同步重映射全部引用则整体隐藏，不允许仅删除 Evidence 数组元素导致索引错位。观察结果需保留 UID、资源版本（可得时）与时间；当前视图不是历史快照。

### 7.5 第一批 Analyzer 对照清单

| 类别 | 已有基础 | 优先补充（需确认实际缺口） | 证据 |
|---|---|---|---|
| Pod | CrashLoop、镜像拉取、探针、配置、挂载 | 核对已覆盖的各容器类型及上次退出信息，只补实际缺口 | 状态、Reason、Event |
| 调度 | Unschedulable、节点压力 | Taint/Toleration、Affinity、Quota、PVC 的组合提示 | Pod Condition、Node、Quota、Event |
| 工作负载 | rollout、generation、replica failure | 版本归属、停滞时间、关联 ReplicaSet | Workload、ReplicaSet、Event |
| Service | Endpoint/LoadBalancer 相关规则 | Selector 与 EndpointSlice 关联、端口匹配（有证据才判断） | Service、Pod、EndpointSlice |
| 存储 | PVC Pending、挂载异常 | StorageClass、CSI、拓扑与供给失败 | PVC、PV、StorageClass、Event |
| 节点 | Ready、压力、资源 | 与受影响 Pod 关联；避免每个 Pod 重复同一节点告警 | Node、Pod |
| 扩展 | HPA/VPA/KEDA、Ingress/Gateway | webhook 与策略拒绝等需单独验证权限、API 与规则 | 条件、Event、配置摘要 |

A0 在上述清单上补充必要字段、可选关联数据、所需权限、缓存字段覆盖、实时读取路径、缺失时的评估状态。至少明确 Node Conditions 与 Node requests 聚合是不同检查组；Service 端点判断需要完整 EndpointSlice（当前不在常驻缓存），不能以 Pod selector 结果替代；Pod 状态与 Event 检查分别记录。规则不得依赖 LLM；规则测试同时包含阳性、阴性、缺字段、不完整数据、同名对象 UID 变化。先核对 K8sGPT 对应规则再确定复用/移植，不以规则数量作为成功标准。

#### 7.5.1 K8sGPT 规则引入与维护

固定上游提交 [33d1994](https://github.com/k8sgpt-ai/k8sgpt/tree/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer)。上游 Analyzer 与 YCE Finding 粒度不同，不按数量折算覆盖率。规则由 YCE 的 Server 执行，所有 Kubernetes 对象与事件经目标 Agent 获取。只在离线测试中使用上游固定样本，不把上游运行时、Operator、独立账号或模型引入集群。

| 规则与上游依据 | 对照结论 | 采用方式及误判保护 |
|---|---|---|
| [Pod](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/pod.go) | 已有 CrashLoop、上次退出、拉取及探针规则 | 先补同输入测试。仅 137 退出码不推断 OOMKilled，等待状态和上次退出分开展示 |
| [Service](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/service.go) | 上游该实现枚举 Endpoints，ZKE 已关联 EndpointSlice | 保留原生实现。ExternalName 不适用，手工维护的无 selector 服务按真实切片判断，截断不报空端点 |
| [HPA](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/hpa.go) | 上游区分 NotFound 和其他读取失败。ZKE 的 `addAutoscalingTarget` 在目标读取失败时统一降级 | 首个新增规则。先覆盖 apps/v1 Deployment、StatefulSet，其他目标待验证。仅可信 NotFound 报目标缺失 |
| [ConfigMap](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/configmap.go) | 上游快照已排除 kube-root-ca.crt，旧版对照曾出现噪声 | 优先检查必需引用不存在。仅当前 Pod 未引用不能推出可删除。检查 optional、缩容为零和定时工作负载，只取存在性或键名，不送配置值 |
| Webhook、IngressClass、GatewayClass | 静态引用完整性与运行时状态可互补 | 分批加入。精确校验引用类型、作用域、Service 及端口；URL 型 Webhook 不请求外部地址 |
| RBAC、默认 ServiceAccount、privileged | 更接近配置审计 | 分开授权和展示，不混入运行故障严重度。禁止自动读取 Secret |
| OLM、NodeClaim、ResourceClaim 等 | 依赖 CRD 和集群版本 | 按 discovery 与实际部署启用。API 不可用显示 unsupported，避免在目标 1.28 环境硬编码 |

每条引入规则维护上游提交、输入字段、必需权限、判断条件、排除条件、严重度、来源引用、阳性与阴性样本。优先以现有 Go 类型独立表达语义。如移植上游代码，核对固定版本 LICENSE、NOTICE 和第三方依赖，保留所需声明。不上线整套上游 Go 依赖树。

#### 7.5.2 首项增量规则：HPA 目标缺失

1. 以用户已选集群、Namespace 和 HPA UID 获取 `scaleTargetRef`，并记录 HPA 版本。只解析已支持的 API 版本和 Kind。
2. 通过同一 Agent 读取目标。现有资源层如未保留可信错误类别，先补错误映射测试。不能从英文错误字符串推断对象不存在。
3. 单对象调查复用现有目标读取。扫描时按同一访问范围批量构造目标索引；若列表被截断、缓存未同步或采集时间不一致，不以索引缺项下结论。必要时在预算内做一次实时核查。
4. 规则输出拟议代码 `HPATargetMissing`，附 HPA 身份、目标引用和查询时刻。不存在的目标没有可引用的 UID，不伪造对象证据。确认 HPA 未在核查期间更名换目标。
5. 结果只表示该时刻目标不存在。是否由发布顺序、配置错误或人为删除导致，仍需变更时间线支持。

| 输入 | 输出 | 能否认定目标缺失 |
|---|---|---|
| 已授权、目标组及版本可用、确定对象级 NotFound | 已评估，产生 Finding | 是 |
| 目标可读但未就绪 | 使用工作负载自身规则 | 否 |
| 无权限或权限系统隐藏存在性 | denied 或 insufficient | 否 |
| Agent 离线、请求超时 | unavailable | 否 |
| 不支持的自定义伸缩目标 | unsupported | 否 |
| HPA 被重建、目标引用已变 | 丢弃旧结论，重新调查 | 否 |

每次同步均由维护者记录上游提交差异、许可证、对应规则版本及测试样本，按规则组独立开关和回退。原生及融合规则指向同一事实时保留两个来源和一条发现，不能把重复命中当成独立佐证。

### 7.6 Phase A 验收

- 无异常 fixture：返回零 Finding 且覆盖完整；无权限或 API 失败 fixture：不得返回“健康”。
- 正常 Deployment、CrashLoop Pod、Pending Pod、PVC Pending、有 selector 且无就绪端点的 Service、正常 selectorless Service 等 fixture 输出预期稳定规则 ID，并具备真实 Evidence 引用。
- 单个 1,000 Pod 测试集（含已知异常，跨 Namespace）验证分页、限流、请求数量、无重复/遗漏结果、取消；特别测试一个底层页产生超过输出上限的 Findings、Evidence 与字节边界、Cursor 重试/并发/失效。记录 p50/p95、底层请求数及 QUIC Streams；fixture 只证明逻辑，真实 Agent/规模环境（如隔离 kind 或 KWOK）另行验证，不预先宣称生产性能。
- 不含 Secret 读取、终端命令或写操作；无 `cluster.read` 拒绝；无 `cluster.event.read` 时不得泄露 Event 信息，且明确对应覆盖不完整。
- 模型不能切换 Cluster；旧 Cursor 跨执行主体/Turn 或 Run/Cluster 被拒绝；撤权后继续扫描被拒绝，历史正文、Evidence、导出及后续模型上下文按来源权限过滤，混合结果不能安全拆分时整体隐藏。
- AIOps 按影响范围选择单对象诊断或批量扫描。专用类型在查询与验证两入口均产生对应诊断，未覆盖类型明确显示不确定。验证同名 CRD、目标重建、事件拒绝及关联数据截断。

- 无模型配置时，后台授权扫描仍可正常执行；同一 Cursor 重试、部分证据撤权及混合结果过滤不造成索引错位或数据泄露。

---

## 8. 证据、专业调查与变更验证

### 8.1 Evidence

扩展 `aisession.Evidence`，而非另建证据仓库。保留现有 Kind、Cluster、Namespace、GVK、Name、ResourceVersion、查询表达式和时间范围，按需补充 Server 生成的证据 ID、Resource UID、ObservedAt、数据源、完整性及轨迹序号；健康扫描初期沿用页内索引。证据 ID 必须经过同会话作用域和当前权限校验。区分查询深链、当前对象视图、历史摘录和确实保存的历史快照；查询表达式、ResourceVersion 或引用本身不保证历史数据仍可取得。轨迹保存有界摘录和引用，大量日志及预测曲线由原数据服务保存，并明确保留期限及不可用语义。

查询统一区分 `ok | empty | partial | denied | unavailable | unsupported | error`；预测另有过期状态。无匹配不等于无故障。对证据、派生文本、模型总结、压缩上下文、导出、共享记录及深链同时实行授权过滤，不能分离时整体隐藏或要求重新调查。

**来源权限与派生数据保护。** 在现有 `aisession.Content`/轨迹契约内增加由 Server 生成的有界来源记录，包含来源类别、权限要求、数据源/连接器身份、授权作用域及来源序号（或可验证引用）；不依赖模型自行声明。每次实际读取记录所需权限，派生正文、子任务汇总、最终结论、会话标题及 compaction 摘要保守继承所用输入的权限集合；无法精确追踪时继承整个输入上下文的约束。按实际来源检查当前权限与连接器策略，缺少可信来源记录的数据采用保守拒绝或重新调查；明确不含受限数据的系统信息可正常展示。

统一授权投影视图覆盖实时工具返回、模型上下文（含子任务与压缩）、历史列表/标题、详情、SSE、附件、缓存、Evidence、导出和接管。不得仅依赖现有 `Trajectory()` 对 Evidence 数组的过滤；新增 Evidence 类型须扩展权限映射、序列化校验及 Console 深链，未知类型默认拒绝。混合来源只要任一必需授权失效且不能安全拆分，即整体隐藏对应结果及派生内容，并保持页内引用一致。原始轨迹保留，不因访问投影而改写；已交付给用户或模型的数据不能撤回。该基础能力作为扫描及后续扩展发布门禁，不新增独立 Evidence 仓库。

**跨调查引用。** 页内索引只在单页有效。开放专业调查前，Server 需把已授权证据绑定到调查内的短别名，映射到原轨迹序号、对象 UID、来源、查询窗口、观测时间和访问要求。新增回调证据先写入来源记录再分配别名。不能把导航提示中的 TenantID 或 ProjectID 当作授权依据。装页同时满足默认工具裁剪阈值 8192 个 Unicode 字符、轨迹字段上限和数据库 `content::text` 的 65536 字节限制；在裁剪前分页，保留完整引用。

### 8.2 专业 RCA

在原有自主循环和并行只读子任务基础上，识别影响范围、时间窗、候选根因，验证支持证据与反证；仅复杂调查才增加有界结构化摘要，包含 objective、affected_resources、window、hypotheses、evidence_for、evidence_against、conclusion、limitations。假设可标记 `untested | investigating | supported | contradicted | inconclusive`。不得把时间相关、Finding 或预测风险直接认定为因果或真实根因；不要求保存隐藏推理。无充分证据时明确不确定性。

### 8.3 Skills

复用 `aiskills` 和 `load_skill`，按工具可用性发布 DNS、网络、存储、GPU、RDMA、中间件、发布等专业技能。新增管理员配置 `aiops.skills_dir`，启动时加载只读 Markdown 与 YAML Frontmatter（id、title、summary、tools），不开放租户在线编辑。

校验单文件及目录总字节、文件数量上限、路径及链接安全、ID 冲突、元数据格式与工具依赖；支持受控 ConfigMap 挂载（仅允许解析可信挂载根内的投影链接，校验实际路径及普通文件类型，禁止路径逃逸和任意链接），明确管理员审核、版本锁定和发布权限。只有经审核的系统级 Skill 可被标记 `Trusted=true`，只读文件本身不构成信任依据；Skill 不得改变权限、系统约束或审批。

### 8.4 变更验证

复用 `list_cluster_changes` 与 `verify_resource_change`，将验证分为资源收敛、告警/事件、业务 SLI、观测覆盖和适用时的预测风险变化。YCE 审计时间线不等于全部外部变更记录；必要时通过受控 GitOps 等数据源补证。保留 `passed/warning/inconclusive` 语义，明确变更前基准、变更后观察窗口、业务 SLI 及数据覆盖；资源就绪或预测风险评分下降均不等于业务恢复。证据不足、窗口不足或目标 UID 已变化时重新核验，无法核验则报告 inconclusive。失败不自动无限回滚，任何新变更继续走原生执行链路。

## 9. 统一工具与可观测性接入

### 9.1 CompositeToolSet

基于现有 `airuntime.ToolSet` 的 `Specs()` 和 `Invoke()` 组合原生目录与外部只读 Adapter；按命名空间路由，拒绝重名，保留 `MetricViewValidator`、`TurnScopedToolSet` 等可选接口及原生清理行为。工具契约、Schema、执行映射和可用 Skills 在单 Turn 内保持同一快照；主循环、子任务（父 Turn 的只读子集）、压缩、技能加载及 `Invoke()` 均使用对应快照，不在子任务中重新读取当前目录；权限、连接器禁用及凭证撤销实时生效。未配置的连接器不出现在工具目录，外部故障不阻塞核心 YCE 能力。

在 `server.go` 装配点组合原生 Catalogue 与专业工具。保留 `HasMetricQuery`，对每个提供者幂等调用 `CloseTurn`，单个清理失败不阻塞其余资源回收。现有 `delegableSpecs` 不能仅依靠 Mutating 标记区分外发与本地读取。拟分别声明分支、后台和调查回调的准入策略，目录与实际执行入口双重校验，未声明默认拒绝。

### 9.2 MCP 与固定 Adapter

优先按真实数据源需求选用固定 Adapter 或轻量 `aimcp`；MCP 采用 HTTPS 上的 Streamable HTTP，确有兼容需要时才增加 HTTPS SSE。优先使用经过版本及离线构建验证的实现，启动时加载管理员白名单；不要求热刷新、通用 Gateway 或市场。

- 外部工具由部署管理员显式审核并注册，模型不得修改工具目录、Schema、端点或凭证。外部文本一律 `Trusted=false`。
- 工具白名单、真实行为和后端凭证均须证明只读；禁止任意 HTTP、Shell、任意数据库写入和绕过 YCE Agent 的 Kubernetes 写入。`Mutating=false` 不构成实际只读保证。
- 现有 RBAC 与连接器 ACL、目标范围、数据源端权限取交集。Metrics 和同范围 Pod 日志按对应权限映射；Trace、中间件等不能安全映射的能力暂不开放。敏感属性按数据类型决定，不统一设为 `Sensitive=false`。
- Cluster、Tenant、Project 从 Server 授权上下文解析；Header 只作为可信接入的一部分，不能代替数据源端作用域强制执行。优先使用 Cluster 专属凭证/端点或可信查询改写；拒绝无法证明隔离的表达式。
- 请求超时、并发、结果条数、字节和查询复杂度有界；校验 Schema、参数及响应；限制出站目的地、重定向、DNS 和 SSRF。凭证不得进入模型、日志或审计正文。证据深链由 Server 校验，不信任外部任意 URL。

MCP 连接固定并验证实际采用的协议版本；按该版本执行初始化、能力协商、会话与凭证隔离及生命周期管理。限制工具 Schema 大小、复杂度、工具数量和名称，校验结构化结果，区分业务失败、协议错误与传输错误；按需启用明确审核的能力，默认不启用服务端发起的采样、动态交互或非必要能力。HTTPS Streamable HTTP 与旧 HTTP+SSE 不能视为相同协议；按实际连接器选择经验证的 SDK。重试仅适用于已知安全且有界的请求，执行状态未知时不得无条件重放。

Runtime 主循环和子任务共享 Turn 累计预算；扫描、外部查询及预测按需计算另有资源、请求、响应字节、复杂度与时间预算。以 Context、计数器、信号量及现有配额控制跨分支与跨 Turn 的并发，取消和超时尽量传递到底层服务；人工任务与后台任务共同受平台总并发上限约束。

### 9.3 HolmesGPT 专业调查的介入条件

由 YCE 保持唯一主会话，HolmesGPT 在一次委派内可自主选择多轮只读查询。先判断基础查询是否已经回答问题，再根据实际异常与证据缺口升级。模型仅可提议，授权、准入、预算和停止均由 Server 决定。用户可以要求专业调查，不能越过权限、外发和预算限制。

| 场景 | 原生路径 | 升级或停止条件 |
|---|---|---|
| 数量、趋势、指定日志 | 直接执行已授权查询 | 不自动外送。追问原因时复用当前可读证据重新判断 |
| 单对象明确异常 | 专用 Describe 与融合规则 | 原因充分则结束；明确异常现象和真实根因的区别 |
| 间歇 502、发布后延迟升高、多源矛盾 | 定位受影响范围、时间窗和初始假设 | 有可核验问题且新增数据可区分假设时，允许动态取证 |
| 无关键权限、Agent 离线 | 展示覆盖缺口和授权允许的下一步 | 禁止让外部服务绕过拒绝或补造证据 |
| 告警、巡检和预测信号 | 先确定性富化和原生只读调查 | 默认不开外部调查。仅在 §11.2 独立委派与外发批准后启用 |
| 修复、回滚、删除 | 归还 YCE 受控执行流程 | 不向专家开放任何写入或审批工具 |

每次调查启动前锁定一种模式。**D** 为原生增强调查，**F** 为 HolmesGPT 对已授权证据的一次复核，**G** 为 HolmesGPT 按需动态取证。模式编号对应 §14.1。F 没有回调凭据，G 也不得超出委派范围。初期默认 D，按场景验收后逐项开放。一个 Turn 最多发起一次专业委派，委派内可多次补证。失败后不在本 Turn 改走另一条外部链路。

### 9.4 两个 MCP 方向与一个执行边界

```mermaid
flowchart TD
  R["YCE 主 Runtime"] --> C["调查 MCP Client"]
  C -->|HTTPS| A["自建调查 MCP Server"]
  A -->|HTTPS| H["HolmesGPT 专业调查"]
  H --> HC["专用 MCP Client"]
  HC -->|HTTPS| S["YCE 只读取证 MCP Server"]
  S --> V["身份、范围、预算和审计"]
  V --> K["原生资源与诊断服务"]
  V --> O["指标、日志与变更查询"]
  K --> G["目标 Agent 连接"]
  V --> E["证据登记与授权投影"]
  H -->|经适配器返回| J["YCE 证据校验与结论"]
  E --> J
  J --> P["用户查看或发起原生处置"]
```

两条链路分别建立 MCP 会话，均采用 HTTPS 上的 Streamable HTTP。第一条由 YCE 发起委派，适配器转换为 HolmesGPT HTTPS 接口；第二条由 HolmesGPT 作为客户端发起取证请求。双向指两个独立的客户端和服务端角色，不依赖同一连接的反向 RPC。图中业务调用方向不改变目标 Agent 主动建立 QUIC/mTLS 连接的事实。取证响应通过原请求返回，证据记录与返回投影必须对应。

| 层级 | 允许行为 | 禁止行为 |
|---|---|---|
| L0 YCE | 接受用户或后台任务，设定范围，批准外发，发起或取消调查，核验结果 | 让模型选择凭证、端点或其他集群 |
| L1 HolmesGPT | 在固定任务内形成假设，调用只读目录核验，返回引用及不确定性 | 新建 YCE Turn、再次委派、直接访问集群或业务数据源 |
| L2 YCE 取证服务 | 只调用经过审核的确定性服务函数，执行授权、限额、字段投影与来源登记 | 调用 L0/L1、通用模型、任意 MCP、Shell 或写工具 |
| L3 Agent 与数据源 | 按当前集群和主体范围执行授权读取 | 持有或接收可扩大调查权限的通用令牌 |

**上游适配范围。** [固定版本 server.py](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/server.py#L579-L655) 有 `POST /api/chat` 和工具执行器复用逻辑，[请求模型](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/holmes/core/models.py#L332-L361) 支持 ask 和 response_format。适配器首期构造非流式请求，不透传个人历史、模型选择、系统提示、客户端工具或审批决定。解析外层响应后单独校验 analysis 字符串中的结构。不能假定该 HTTP 接口已经具备逐调查 MCP 凭据注入或合规隔离能力。入站 MCP 调查服务由本项目适配，禁止通过普通文本参数传递授权。

[上游 Helm 默认配置](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/helm/holmes/values.yaml#L147-L167) 含 Kubernetes、日志、Internet、Bash 等工具集。新建专用实例从空白工具目录开始，禁止后台 Operator、任意命令、联网检索、未审计 Skills、自动挂载集群令牌及业务数据源公共凭证。G 仅启用指定 YCE MCP 工具。F 禁用全部取证工具。除受控模型、必要基础设施和授权回调端点外限制网络出站。核查实际目录、服务账号、卷、网络及上游日志。入口可能记录 ask，[追踪路径](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/server.py#L740-L816) 也可能保存问题。配置无法满足时先改造再启用，禁止带真实数据试运行。

### 9.5 调查身份与生命周期

**先验证身份传递，再开发完整调查链。** YCE 以可信服务上下文创建调查记录。业务标识只用于关联，知道 investigation_id 或 MCP 会话 ID 不能获得访问权限。下表均为拟议内部字段，模型只接触任务说明、去标识化目标和请求内证据别名。

| 字段组 | 持有者与检查 |
|---|---|
| investigation_id、turn_id 或 run_id、owner_epoch | 由 Server 分配；数据库唯一约束防止并发分支重复委派，归属变化后旧授权失效 |
| principal_id、principal_type、grant_id | 绑定真实用户或委派，保留发起者与服务调用者两种身份 |
| tenant_id、project_id、cluster_id、namespace_scope、资源限制 | 从授权上下文固定。空 Namespace 不等于全部；集群级对象另行明确授予 |
| allowed_tools、data_permissions、外发策略版本 | 使用冻结目录和实时授权交集，读权限与可交给专业模型的范围分开 |
| expires_at、deadline、budget、status | 以服务端时钟、持久配额和状态执行，禁止外部续期或扩大预算 |

1. **创建。** 主线核验当前身份、委派、资源范围、模型去向和必要确认。在共享库中写入有限期授权、调用预算及审计关联。授权上限取当前主体、显式委派、目标作用域、工具白名单、连接器 ACL 和数据源实际权限的交集。
2. **传递。** 委派端使用独立服务身份。G 模式由可信适配层为本次调查取得仅面向 YCE 取证端点的短期不透明凭据，绑定服务身份、调查、代际和期限。拟经独立请求上下文注入专属 MCP Client 的认证层，禁止进入 ask、工具参数、URL、共享环境变量或全局请求头。绝不复用用户登录 Token。不得将委派端凭据原样转发到回调端。
3. **隔离。** 优先验证每调查独立客户端及连接状态，禁止修改共享执行器的全局头。如果固定版本不支持，评估受维护的请求级适配或隔离工作进程，每个进程同时只承载一份授权，结束后销毁。若无法展示隔离证据，G 不上线。不能仅以请求 ID 区分共享凭据。
4. **回调。** 取证端同时校验服务身份、凭据受众、有效期、调查状态、当前权限及所有权。按规范化参数和调用 ID 原子预留预算。由 Server 注入目标范围；拒绝未声明字段、越界查询和冲突 ID。仅在授权仍有效时返回受控结果，失败按原因分类记录。
5. **撤销。** 正常结束、主动取消、超时、权限撤回、账号停用、连接器关闭及归属失效均须先使授权不可再用，再终止下游请求、释放连接并清理临时文件。返回前再次检查，迟到结果丢弃。授权状态不可读时拒绝取证。已发给模型的数据不能撤回。
6. **恢复。** 共享库保存调查状态、来源引用、预算、幂等记录与代际，不保存可重放的明文凭据。副本故障时旧回调失效，在途外部请求记为不确定，禁止自动重发。由原生主线恢复已确认结果或明确中断。后续新调查必须重新授权。

试验初值为每 Turn 一次委派、每次至多 8 次取证、最多 2 个并发读取、总等待不超过 90 秒并受剩余 Turn 时间约束。实际限额按模型延迟和故障类型压测确定。回调、子任务和原生工具共享总调用及 I/O 预算，额外限制模型轮次、响应字节和每租户并发。为回调保留独立有界执行容量，等待模型期间不持有数据库事务、Agent 流或取证工作槽，避免父任务占满资源后回调无法执行。

### 9.6 只读取证目录与结果契约

| 工具或能力 | G 模式建议 | 约束 |
|---|---|---|
| cluster_overview、list_nodes、list_resources | 按需开放 | 只返回授权摘要，集群级清单需单独授权 |
| get_resource、describe_resource、scan_cluster_health | 按需开放 | 白名单资源及字段；禁止原始 YAML、Secret、任意配置正文和无界扫描 |
| query_metrics、query_custom_metrics | 优先预置查询，自定义另审 | 复用查询守卫，限制时间、序列和复杂度，不能证明隔离则拒绝 |
| get_pod_logs、拟议日志与 Trace 查询 | 默认关闭 | 明确敏感读取、外发及脱敏许可后只返回必要摘录；拒绝时不补开权限 |
| list_cluster_changes、verify_resource_change | 仅授权摘要 | 变更审计与资源权限逐项核实，不传敏感变更正文 |
| 预测查询 | 仅已计算结果 | 当前访问权、固定目标和有效期均通过，禁止触发训练或无界计算 |
| 预检、写入、删除、Helm 变更、终端、执行命令、其他 Agent | 永久排除 | 目录和实际执行两处拒绝，不能通过通用工具间接调用 |

拟议委派工具 `investigate_incident` 仅在 L0 可见；L2 独立注册确定性函数，不把整个 `Catalogue.Invoke` 直接暴露给远端。依赖现有 Runtime 静态判权的工具必须在 L2 重新执行等价授权与敏感检查。未经适配的工具不可见且不可调用。下例是合成的业务数据，省略 MCP 协议外层和可信身份通道。

```json
{
  "objective": "核实发布后错误率升高是否与节点分布有关",
  "window_utc": ["2026-01-01T10:00:00Z", "2026-01-01T10:15:00Z"],
  "initial_evidence": [
    {"ref": "E1", "fact": "工作负载 W1 在 10:02 发布"},
    {"ref": "E2", "fact": "10:05 起节点组 N1 的错误率升高"}
  ]
}
```

若 G 模式申请了授权的分组指标查询，YCE 核实查询并登记 E3 后才允许引用。F 模式没有 E3，不能自行生成。经适配器校验后的拟议结果如下。

```json
{
  "status": "inconclusive",
  "hypotheses": [
    {
      "claim": "节点组差异值得优先检查，尚不能确认单一根因",
      "support": ["E2", "E3"],
      "counterevidence": [],
      "limitations": ["E1 显示同期发生发布，尚未排除版本影响"]
    }
  ],
  "next_check": "比较相同版本在不同节点组的请求量和错误率"
}
```

响应限制大小、数组长度、字段和枚举，拒绝无来源引用、跨调查引用、格式异常或未获准工具调用。验证引用存在后仍须检验其是否支持判断。结果以 `Trusted=false` 交给主线，仅作为候选；下一步建议不作为可执行参数。审计按调查、调用、主体、目标、策略版本、耗时、结局和拒绝原因关联，禁止记录敏感正文和凭据。Console 展示检查过程与证据，不保存模型隐藏推理。

### 9.7 人机交互示例与降级

用户问“发布后订单接口持续 502，是否回滚？”主线首先核对 Deployment UID、版本、关联 Pod、端点与流量变化。若已发现明确的后端引用错误，直接报告事实与影响；若副本已收敛但错误集中在部分节点，保留版本回归和节点异常两种假设。

G 模式可以先请求按版本与节点拆分的错误率，再据样本量决定是否补查事件或上游延迟。每次读取均经 §9.5。若新旧版本在同一节点组均恶化，降低仅由版本引起的解释优先级。若缺少分组维度或流量不足，明确无法区分。证据足够、没有新的可验证问题、重复查询无新信息或预算耗尽时停止。

YCE 统一展示影响、证据、反证、缺失项和建议。用户决定回滚时重新进入原生目标校验、DryRun、审批与实际执行，随后验证端点、业务错误率和有效流量。专家没有发起变更、授权或判断事故关闭的权限。

外部服务超时、协议异常、鉴权失败或取消时，保留已授权的原生观察并注明调查未完成。发现身份串扰、异常出站或越权请求时立即停用对应连接器、撤销活动授权并审计。只有证明问题不影响 F 的独立安全边界后，才可在后续调查使用 F，否则回到 D。

### 9.8 全新部署的观测服务

| 能力 | 首选建设路径 | 校验重点 |
|---|---|---|
| 指标 | 新建 VictoriaMetrics，沿用原生监控 App 和 metricsquery | 强制 YCE 集群身份，验证 MetricsQL、单位及采样频率 |
| 日志 | 新建 VictoriaLogs 与受控查询适配层 | Namespace、Pod UID、容器和时间范围，敏感字段过滤 |
| 链路 | 新装 OpenTelemetry Collector，按需部署 VictoriaTraces | 采集源的集群归属、Trace ID 与资源身份关联，跨域部分单独授权 |
| 告警 | vmalert 查询数据源并通知 Alertmanager，再由 HTTPS Webhook 进入 YCE | 分组、静默、截断、重投与接入源身份 |

数据源侧由管理员配置可信标签映射与专属访问身份。采集端注入的集群身份不得被工作负载自报标签覆盖。保留 YCE 单集群查询规则，使用 UTC 和有界窗口，验证截断、空结果、采集延迟及来源不可用。HolmesGPT 无权选择数据源地址或服务凭证。

## 10. 独立预测算法服务

### 10.1 服务职责与接入

资源预测、异常检测及故障预测统一由独立算法服务完成，和 YCE 原生 Runtime 解耦。服务负责数据处理、特征计算、算法推理、模型及预测结果管理；YCE 通过 Prediction Adapter 与 CompositeToolSet 获取结构化结果、映射 Evidence、进行 RCA 和辅助决策。

主协议为 **HTTPS REST API**；新部署的算法服务提供满足同一安全和结果契约的 MCP 时，可使用受控 HTTPS MCP，不重复建设两套接口。算法服务只接受授权的输入和范围，不持有用于集群变更的凭证，不直接调用 Kubernetes 写操作，不直接触发 YCE 变更。

预测服务可按自身策略周期计算或执行有界按需推理；YCE 不允许模型启动训练、任意指定算法参数或绕过计算预算。算法服务访问数据源时使用独立最小权限服务身份，接收的范围必须验证并在后端强制执行；YCE 通过可信服务身份传递已授权范围，算法服务不得信任模型可填写的身份字段或仅靠 Header 实现隔离。查询已计算结果、按需计算和后台写入预测指标分别授权；预测指标写入仅限专用授权数据空间，不是 Kubernetes 变更权限。

预测结果授权取当前用户/委派主体权限、连接器 ACL、固定 Tenant/Project/Cluster、算法服务结果访问策略及实际输入数据访问约束的交集。预测服务返回可信来源身份及访问分类，YCE 按 §8.1 映射并验证，不能仅按目标资源可读或模型生成的风险评分放行。派生预测、风险特征、列表计数及汇总默认继承输入数据约束；只有经过明确的数据发布或脱敏策略批准的结果才可扩大访问范围。算法服务结果、预测指标、缓存与历史访问同样适用；不支持的访问分类默认拒绝。

预测服务与 YCE 双向解耦：服务独立执行周期预测与结果管理，不为每次计算调用 Agent；服务不可用时，原生资源管理、确定性诊断及人工运维继续可用；RCA 在模型及其必要数据源可用时降级运行。算法服务可独立采用成熟的高可用部署，通过健康检查、有限重试、限流及版本兼容保证查询与周期计算互不阻塞；周期计算避免重复发布，风险信号在超时或失效后停止作为当前预警。

### 10.2 业务能力

| 能力 | 预测或分析内容 | 用途 |
|---|---|---|
| 资源预测 | 资源使用趋势、需求、容量缺口和阈值到达时间，不预设具体资源类型 | 容量规划、调度及扩缩容辅助 |
| 异常检测 | 指标、日志、事件或多维观测中的偏离正常行为及时间范围 | 定位需进一步调查的对象 |
| 故障预测 | 目标对象在特定未来窗口内的故障风险，不预设特定硬件、网络技术或业务系统 | 预警和预防性维护 |

Finding 表示确定性规则基于观测数据产生的异常发现，不代表根因已确认；Anomaly 表示算法检测的异常行为；Forecast 表示未来趋势；Risk 表示未来风险。风险评分不能直接等同于故障概率，预测结论不能直接当作已确认根因。资源预测只为容量、调度及扩缩容提供决策依据，不替代 Kubernetes Scheduler、HPA 或其他原生控制器。

### 10.3 统一预测工具

按长期稳定的运维业务语义划分五类工具，不按底层算法数量增加工具，也不把所有能力塞进万能工具。名称为拟议接口，最终随接口评审确定。

| 工具 | 职责 |
|---|---|
| `query_resource_forecast` | 按授权目标、指标、单位、时间窗口、采样步长、阈值及返回点数查询资源趋势、未来需求、容量缺口和预测区间 |
| `query_failure_risk` | 按授权目标、故障类别与未来窗口查询风险等级、评分尺度、模型版本及关键影响因素 |
| `query_anomalies` | 按观测窗口、异常类型、严重度及事件状态查询异常行为和关联对象 |
| `list_prediction_signals` | 在固定集群内按资源范围、类型、风险等级、有效期及排序条件分页查询风险和异常信号 |
| `get_prediction_result` | 按结果 ID（必要时指定结果版本）查询详细曲线、风险特征、模型版本、数据来源及证据，详细数据有界分页 |

上述工具复用原有 Runtime 调用、权限、预算、轨迹及审计机制。Target 的 Cluster 由 Server 固定；模型仅能指定授权范围内的资源、窗口和筛选参数。ID 查询、分页、缓存和历史预测访问均重验数据源权限与作用域，并判断结果有效期；过期但有权访问的历史结果允许查询并显式标记 stale，不能作为当前有效预测。预测输出为不可信数据。

平台与算法团队先确定版本化 HTTPS API、请求与响应 Schema、错误码、授权上下文、单位与时间格式、分页/限额及兼容策略。预测服务提供轻量能力描述（支持的预测类型、目标类型、指标、风险类型、时间窗口和最大返回规模），Adapter 据此校验请求；不增加对应的 Agent 工具。查询已有结果与发起按需计算是不同的服务端操作，分别授权和限额；按需计算有明确超时及取消语义，若超出同步预算则返回明确状态或按需提供可查询的计算句柄，不阻塞 Agent。五类工具仍为稳定业务接口。

### 10.4 统一预测结果契约

公共字段与类型专属字段分离，允许不同类型返回专业数据而不强制填满所有字段。

| 字段 | 说明 |
|---|---|
| `prediction_id`, `prediction_type` | 稳定结果标识、forecast/risk/anomaly 类型；结果版本及修订关系（适用时） |
| `target` | 固定 Cluster、Namespace、GVK、Name、UID（适用时）；非 K8s 对象用可信数据源身份 |
| `metric` | 关联指标或预测对象；数值适用时明确单位、采样间隔及聚合方式 |
| `observation_window` | 输入历史数据窗口、采集时间与最后有效观测时间 |
| `prediction_horizon` | 明确预测起点、终点及时间窗口；异常检测则使用异常观测时间 |
| `observed_value`, `predicted_value` | 历史/当前值与预测数值或有界曲线 |
| `prediction_interval` | 预测不确定性区间及其语义（适用时） |
| `risk_score`, `risk_level`, `risk_factors` | 风险评分、等级、关键影响因素（适用时）；说明评分定义、尺度及等级映射 |
| `time_to_threshold` | 阈值及预计到达时间，无法估计时显式说明 |
| `data_quality` | 完整性、缺失范围及来源 |
| `model_version` | 算法及模型版本 |
| `generated_at`, `valid_until` | 结果生成时间、有效期 |
| `evidence_refs` | 数据来源标识、访问分类及查询范围，由 YCE Server 验证并映射为 Evidence 引用 |
| `status` | `ok` 成功、`empty` 无匹配、`partial` 部分结果、`insufficient` 数据不足、`unsupported` 不支持、`stale` 过期、`denied` 拒绝、`unavailable` 不可用、`error` 失败；若采用异步计算则另行约定计算状态 |

适用字段由预测服务计算，不允许大模型编造预测值、置信区间或风险概率。原始预测 ID 与 YCE Evidence ID 分开，Adapter 验证归属后映射。历史记录应标明当时的预测时间及模型版本，不把过期预测当作当前风险。完整曲线和详细数据由预测服务保存，YCE 通过授权接口分页或按需读取。无匹配、数据不足、不支持及过期均不得解释为无风险。跨模型风险排序仅在评分尺度或风险等级映射可比较时进行；特征贡献仅为候选风险因素，不是因果证据。

#### 首版预测接口验收样例

首批仅开放已有结果的资源预测查询。采用 UTC、左闭右开窗口和显式单位，响应按时间升序，阈值与曲线单位一致。其余工具按数据准备度开放。下表为合成验收样例，不代表实测结果。

| 输入或条件 | 应有行为 |
|---|---|
| 同一工作负载 UID，请求未来 60 分钟 CPU 用量，步长 5 分钟 | 完整结果应有 12 个时间点，单位为核，注明聚合方式、生成时间、最后观测点和有效期 |
| 仅能返回 10 个点 | 返回 partial 与缺失区间，不以 0 填充，不发布完整趋势预警 |
| 对象同名重建，或结果已过期 | 新 UID 不继承旧预测。已授权历史可查看，过期结果禁止进入当前预警 |
| 结果 ID 属于其他租户或来源被撤权 | 服务端拒绝，不泄露结果是否存在、数量或风险摘要 |
| 算法服务超时 | 标注 unavailable，保留原生诊断，用真实指标继续验证 |

按需计算另行授权，以作用域、目标 UID、规范化参数和请求 ID 约束幂等。同一请求 ID 携带不同参数应拒绝。首批缺少可靠故障标签时只交付趋势与异常信号，禁止把异常分数标成故障概率。按时间滚动回测，对照季节性朴素基线，分别记录预测误差、区间覆盖率、每集群每日误报和提前量。训练与评估按事故轮次隔离，阈值先冻结再评估。

### 10.5 预测驱动的运维流程

```mermaid
flowchart TD
  U["人工预测查询"] --> R["YCE Runtime"]
  R --> PA["Prediction Adapter"]
  PA -->|HTTPS| P["独立算法服务"]
  P -->|HTTPS| PA
  PA --> R
  S["算法周期性预测"] -->|HTTPS 专用指标写入| M["指标存储"]
  VM["vmalert"] -->|HTTPS 查询| M
  VM -->|HTTPS 通知| A["Alertmanager"]
  A -->|HTTPS Webhook| T["YCE Trigger"]
  T --> R
  R --> I["多源证据调查 / 建议"]
  I --> H["人工接管 / 原生安全执行"]
  H --> V["资源与风险验证"]
```

预测服务可将有限基数的风险评分、阈值到达时间、预测时间等指标写入专用授权数据空间，由新建告警系统按风险条件、结果有效期和数据质量触发预警。指标使用有界、稳定标签，不把每次预测 ID、完整模型解释或错误文本作为标签；结果 ID 与详细信息通过服务接口查询。预测未更新、服务中断或数据不足时，旧风险不得继续触发当前预测告警；明确陈旧检测及恢复语义。预测指标发布与读取也受来源权限约束，告警 payload 不携带无权共享的详情。完整曲线、模型版本与风险细节留在算法服务，通过预测工具查询。预警只启动只读调查，不能直接触发未经授权的修复；容量调整与预防性维护继续走 YCE 原生变更链路。

### 10.6 预测可视化

复用监控 App、资源详情与 AIOps 界面展示历史和预测曲线、预测区间、剩余容量、阈值到达时间、风险概览、异常时间线、数据质量及预测证据。明确区分观测值与预测值、过期结果与当前风险，支持由结果进入专业调查及对比处置前后的风险变化。可视化通过 YCE 后端授权查询接口复用 Prediction Adapter 及来源校验，浏览器不直连算法服务或持有服务凭证。不建设另一个独立预测运维平台。

### 10.7 算法生命周期与评测

算法服务拟按简单基线、周期预测、异常检测逐级验证。基础趋势先用 MetricsQL 的 predict_linear 作对照；季节性容量序列评估 [StatsForecast](https://github.com/Nixtla/statsforecast)，异常残差评估 [Merlion](https://github.com/salesforce/Merlion)。候选库先验证 ARM64 离线安装、许可证、维护状态和业务回测，再决定是否纳入发行。无足够历史故障标签、独立验证与概率校准时只展示分场景风险及依据，禁止输出通用故障概率。

**算法训练、模型更新和评测独立于 YCE Agent Runtime。**

- **Prediction Evals**：验证算法是否预测准确。
- **Agent Evals**：验证 YCE 是否正确理解预测结果、结合证据调查并提出合理处置建议。

## 11. 主动 AIOps 与人机协作

### 11.1 告警触发与定时巡检

轻量 `aitrigger` 负责 Alertmanager HTTPS Webhook、固定 Cluster 映射、认证、规范化、去重、冷却、预算与只读调查准入；上游告警系统负责规则评估、聚合、抑制及通知。管理员配置 Trigger 与固定 Tenant/Project/Cluster 和专属密钥，payload 标签只用于校验，不能改变目标。逐条解析批量告警 fingerprint，处理上游 `truncatedAlerts` 等覆盖缺失；明确 firing/resolved、重复投递、冷却、超限及部分接受语义；未授权、无效或超预算请求不能触发模型。

定时巡检通过 §7.2 的独立 Health Scan Service 先执行确定性检查，仅在需要深入调查的异常或预测信号出现时启动 AI。首期实现轻量多副本协调调度，利用目标数据库保存计划及执行状态并原子认领，定义时区、错过计划的补执行或跳过、重启恢复及重复任务处理。不假定基线 ZKE 已具备通用调度器，不为预测服务另建调度系统。一个任务只能对应一个 Cluster；多集群任务拆分为独立执行。

#### Webhook 收件与重投契约

按实际 Alertmanager 版本验证默认 Webhook 格式和重试策略。`groupKey` 表示分组，不能作为单次投递 ID。以接入源、固定作用域、fingerprint 和 startsAt 区分故障轮次，另以规范化批次摘要去重投递。组内每条按自己的 status 处理。重复 firing 不新增调查，已 resolved 的同一轮次不因迟到 firing 重开。新 startsAt 可开新轮次。缺少稳定身份时隔离并记录原因，禁止猜测目标。

| 情形 | 响应及持久化 | 模型行为 |
|---|---|---|
| 身份无效、格式非法或目标冲突 | 分别拒绝认证、输入或授权错误，整批不准入 | 不启动 |
| 合法批次含重复、冷却或超额条目 | 一个事务记录各条处置和待办，提交后返回 2xx。重复投递复用原处置 | 仅新准入且重新授权的任务可启动 |
| 存储暂不可用，无法确认收件 | 返回 503，按上游重投与对账恢复，不依赖 429 自动重试 | 不从未提交状态启动 |
| truncatedAlerts 大于零 | 标明缺失并告警，按可用上游接口对账，缺失项不得推断恢复 | 仅调查已收到且获授权的条目 |

收件事务只保证持久记录与待办一致。工作进程在准入事务中以故障轮次唯一约束创建任务并关联 Turn，提交后才调用模型。重复消费复用已分配的 Turn。模型请求已发出但无法确认响应时记录中断与预算消耗，不保证模型侧只计费一次。

### 11.2 委派与任务生命周期

交互用户与后台委派主体严格区分。在同一 Runtime 内引入最小执行身份抽象：User Principal、Delegated Principal 及固定 Effective Scope（Tenant/Project/Cluster 和数据访问范围）。有效权限为当前委派授予者权限、显式委派范围、目标作用域及当前策略的交集；服务身份可审计、可撤销、有期限，不可借用旧个人 Session 或伪造自然人权限。授予者账号禁用、离职导致授权撤销、委派到期或范围变化时停止相应执行并拒绝续读。调用前、续读与返回数据前重验身份及权限。

当前 `revalidate`、`AuthorizeTarget`、`authorizeTool`、Session/Turn 归属及部分原生工具内部授权依赖自然人身份。统一执行身份解析需覆盖主循环、子任务、工具内部服务调用、历史与 compaction、证据授权、审批、SSE 与审计；不能将伪造 UserID 交给原有 RBAC 或绕过真实用户校验。逐工具核对实际支持的委派路径，不能安全适配的工具从后台目录移除。委派身份和任务准入属于任务 35 的前置子项，先于任务 36、37、38 的实际执行。

自动调查使用明确的只读工具白名单，敏感工具须显式预授权；不满足条件的工具拒绝或形成待办，不挂起无人审批，也不统一跳过审批。终端、写工具及未核验的外部工具禁止进入自动只读调查目录。

后台 G 模式需要明确的专业调查委派、外发范围、时限、工具集和专项验收。有效权限不得超过原任务。告警标签不能授予访问权。后台未授权时仍可在允许范围内做原生检查。人工接管先冻结对应专业调查授权，已返回证据按接管人权限重新投影；新个人 Turn 不继承任何旧凭据。

利用现有 Session、Turn 账本、轨迹和目标数据库持久化必要任务状态，按需求新增最小委派/触发记录。保障去重、限流、独立及全局配额、并发、超时、取消、重启恢复与审计；Webhook 不作为可靠任务队列。以 Trigger、Cluster、Fingerprint 及告警发生时间等标识故障轮次，并建立独立的投递幂等键。通过上述收件及准入两个事务关联投递、任务身份、Turn 账本及状态，重复投递不得产生重复执行；仅对已持久接受或明确忽略的投递确认成功，容量不足时明确拒绝或持久化等待，并与上游重试行为联调。resolved 更新关联状态，不直接认定业务恢复。重启时对未完成只读任务按幂等策略恢复或明确中断；不承诺跨系统 exactly-once。重启后结果未知的写入先核对状态，不自动重新提交。多副本任务执行须遵循 §6 的租约、代际隔离、持久状态、全局配额及故障接管契约；不得依赖进程内互斥保证全局唯一执行。

### 11.3 共享调查与人工接管

自动调查可使用 `project_shared` 只读记录，用户须同时满足项目/Cluster 访问与实际数据权限。共享不是数据授权；服务端对列表、详情、SSE、导出、Evidence、结论和附件统一校验，不能安全分离的内容整体隐藏。原始调查轨迹采用应用层追加写入及审计约束；项目查看者不得修改、取消、审批或删除。委派主体仅在授权任务内追加调查轨迹及更新任务状态；授权管理者可按策略取消任务、管理保留期限及审计，不得通过普通接口改写历史。

基线 `ai_sessions.initiator_user_id` 为必填，查询也校验发起者。拟用项目级 Investigation 记录关联任务和授权证据，保留个人会话原归属。后台执行主体需要明确的持久化模型及查询约束，禁止用公共管理员账号代替。

值班人通过接管入口创建本人私有 Session，仅继承经过本人当前权限核验的告警、调查摘要和证据引用，并关联原始调查 ID；不无差别深拷贝历史轨迹、附件、Turn 账本或旧审批。后续独立补充取证，使用本人 RBAC、DryRun、审批与原生执行体系。共享任务预算与个人预算隔离。

### 11.4 Incident 与有限自治

在告警调查及共享记录基础上，按实际需求增加 Incident 聚合、严重度、影响范围、关联信号、生命周期、复盘和知识沉淀。Incident 与任务状态分离；事故关闭需要恢复证据或操作者确认，不能仅凭模型结论。初期不要求独立完整事故中心。

YCE 自定义自动化能力等级（非行业统一标准）为 L0 规则通知、L1 自动只读调查、L2 修复计划、L3 人工批准变更、L4 独立预授权的有限自动修复。L2 提出候选不等于已完成 DryRun；预检须满足写权限。L4 按具体场景经过安全和效果验收后开放，不依赖全部外部集成完成。

有限自动修复由独立策略决定允许的对象、动作、参数、时间窗、影响范围、次数、失败预算、验证及停止条件；模型不能自行授予许可。区分人工明确批准、交互式 Approval Mode 的授权和后台独立有限自治策略；交互式 `full` 模式不构成后台修复授权。独立策略绑定真实目标、具体操作、允许参数及有效期，每次执行重新校验，并进入原生工具执行和适用的审批流程；未获得适用的有效交互式授权（含原生 Approval Mode 及所需人工批准）或后台独立策略授权不得执行。DryRun 通过不代表业务影响安全。默认不自动执行 Secret、RBAC、删除、节点排空、受保护 Namespace、任意 Manifest/终端及高风险 Helm 变更。执行前重验授权、目标 UID/版本、原生 DryRun 与适用的 `preview_id`；实质差异变化重新审批；执行后验证业务及风险变化，失败或不确定时停止并人工接管，防止反复振荡。

## 12. 部署与离线交付

### 12.1 通用及 ARM64 离线交付

全部从空环境安装。先交付私有镜像仓库、DNS、时间同步、证书与信任链，再安装目标数据库、YCE Server、各集群 Agent、本地模型服务和 §9.8 观测栈。独立预测服务及 HolmesGPT 使用单独安装包与开关，按验收结果启用。安装清单不包含 K8sGPT 服务、CLI 或 Operator。GPU/RDMA 采集按设备与驱动实际可用性选择。

拟支持麒麟 V10、Linux ARM64、containerd/nerdctl 离线交付。新部署优先选择有安全维护且通过兼容性测试的 Kubernetes 版本。原目标 Kubernetes v1.28.14 保留为明确要求该版本时的专项验证对象。Kubernetes 1.28 已于 2024-10-22 结束上游维护；兼容该版本不等于满足安全维护要求，部署时须明确企业补丁维护责任、依赖版本兼容、安全风险与升级路径。

独立 `deploy/offline-arm64/`（拟议）提供固定版本构建、镜像导出导入、私有仓库推送、Kubernetes 清单、CA/证书分发、升级回滚与离线依赖清单；同时验证 YCE Server、Agent、算法服务及所选外部工具的 ARM64 构建和运行能力。断网完成冷启动、版本升级、信任链轮换和回滚。验证 HolmesGPT 及预测服务的 Python 原生依赖、模型地址、实际工具清单和默认出站目的地。未验证组件保持关闭。

### 12.2 目标环境准入

基线 `go.mod` 固定 `k8s.io/api` 与 `client-go` v0.36.3。拟部署的 Kubernetes 1.28.14 与客户端对应版本相差八个次版本。不能据此认定一定不能运行，也不能用编译成功替代联调。优先升级到有维护支持的集群。若须保留 1.28，取得补丁来源与维护责任记录后按下列矩阵限范围验收。

| 检查 | 现场证据 | 不通过时 |
|---|---|---|
| 集群发现和读写 | 记录 API discovery、Agent 注册、List/Watch 重连、事件、EndpointSlice、日志与受控 DryRun 结果 | 必要 API 不兼容则阻断交付。可选 CRD 缺失标为 unsupported |
| 清单及协议 | 目标集群服务端校验、Chart 安装与卸载、Agent 升级协商、旧协议拒绝及回退记录 | 禁用未验证能力，不能隐式降低权限或回退明文 |
| 离线供应链 | 逐项核对 ARM64 镜像摘要、系统库、数据库授权、模型与驱动依赖，在断公网条件下冷启动 | 缺件或依赖在线拉取则不签收 |
| 数据与恢复 | 目标机验证 CA、时钟、DNS、UDP/QUIC、数据源作用域、数据库切换及备份恢复 | 保留缺口清单和复测结果，不标为生产就绪 |

## 13. 开发任务与实施顺序

### 第一阶段：平台基础与安全架构

先统一标识、目标数据库、安全与测试契约，形成可持续开发的基础。

#### 1. YCE 全平台标识统一

产品名称统一 YCE，机器标识统一 yce，按语言风格使用 YCE/Yce/yce。覆盖仓库、Go Module、源码、前端、API、配置、环境变量、数据库、协议、证书、Kubernetes、Helm、指标、日志、构建、CI/CD、测试及文档。全新构建及部署直接使用统一标识，不设置双套命名或兼容入口；CI 对自有可变内容、产物及运行态做大小写不敏感的旧标识残留检查。第三方许可证和外部标准按原义保留。

#### 2. 数据库全面替换与适配

全面移除原生 PostgreSQL 数据库产品的部署和运行依赖，开发及测试使用 IvorySQL，预生产及生产使用瀚高 V9.0。保留现有 store、兼容驱动与通用 SQL；在目标数据库上建立初始 Schema、初始化脚本及权限，验证数据类型、锁、事务、连接池、TLS、权限、审计、备份恢复及 HA，更新镜像、脚本、Compose、CI、默认配置及文档。在实际瀚高 V9.0 环境完成全新安装与全量回归。后续 YCE 版本的 Schema 演进采用受控迁移机制。

#### 3. 网络边界与安全通信

区分用户访问、管理、数据、Agent 和外部接入区域，通过网络访问控制、NetworkPolicy、防火墙及服务身份限制通信目的地、协议、端口和数据范围。核验跨区访问、边界监控及出站限制，所有 HTTP 网络通信使用 HTTPS，其他链路采用原生加密协议。

#### 4. 统一身份认证与账号安全

完善本地账户安全、口令复杂度与更新策略、失败锁定或限速、异常登录、会话超时、初始账户及凭证撤销。支持按需 OIDC/LDAP 与管理员 MFA 等增强能力，明确身份源不可用及应急账号策略；实际要求以适用测评控制项为准。

#### 5. RBAC 与权限安全增强

复用 Global/Tenant/Project/Cluster 权限体系，覆盖自然人、Agent、委派任务、算法服务、API Token、MCP 等主体。实施最小权限、职责分离、权限审批与撤销，依据实际安全要求划分管理和审计职责，限制普通管理员修改或删除安全审计记录。

#### 6. 数据安全与密钥管理

覆盖用户数据、数据库、凭证、TLS 私钥、模型凭证、证据及备份，按分类分级落实加密存储、访问控制、独立密钥管理、轮换、脱敏、导出与销毁。避免秘密进入日志或模型上下文；依据适用法规及客户要求评估商用密码要求，不默认将国密或某特定密钥产品设为所有场景强制依赖。

#### 7. 统一安全审计与日志管理

复用现有审计体系，记录登录、失败认证、权限变更、重要资源访问、集群操作、工具调用、审批、后台执行及安全配置事件，包含主体、时间、来源、目标、操作、结果和关联标识。提供独立授权查询、集中归档、可靠投递、完整性保护与统一时间同步；相关网络日志依法留存不少于六个月，不等同于全部 Prompt 或业务日志原文。

#### 8. 应用安全与入侵防护

针对越权、SQL 注入、XSS、CSRF、SSRF、命令注入、路径遍历、恶意上传、重放、资源耗尽等开展防护与测试；针对 AI 强化不可信数据、提示注入、工具越权及数据外发控制。边界入侵检测及防护优先复用成熟设施，不自行建设 WAF 或 IDS 平台。

#### 9. 软件供应链与漏洞管理

覆盖源码、依赖、镜像、数据库、算法服务、MCP 与部署组件，实施版本锁定、SBOM、漏洞扫描、构建完整性、补丁整改及安全发布；离线 ARM64 环境提供漏洞库及补丁导入、签名/摘要校验和安全升级路径，核查许可证和第三方支持周期。

#### 10. 安全配置基线与安全运营

形成操作系统、Kubernetes、容器、数据库、网络、Server、Agent 与外部组件的配置基线，最小暴露、最小权限、文件保护、证书与日志配置均可检查；提供安全监控、告警、事件处置、应急预案与管理制度模板，明确运营方责任。

#### 11. 测试与安全回归

在每个开发阶段同步完成单元测试、集成测试、真实集群测试、规模测试、Agent Evals 和安全回归，重点验证多租户隔离、跨集群访问限制、敏感数据授权、提示注入防护、分页完整性、自动化权限、模型调用成本及上游功能兼容性，将 HTTPS 基础工作前置于新增网络接口，并确保每项改进独立验收，明确配置禁用、代码回滚、数据库兼容及实际业务变更恢复方式。

### 第二阶段：生产高可用基础

完成目标数据库 HA、备份、共享协调、连接路由与 Runtime 高可用；建立外部依赖隔离。

#### 12. 数据库高可用

采用经过供应商文档及实际环境验证的瀚高 V9.0 高可用部署方案，提供统一数据库端点、主备复制、故障切换、脑裂隔离、连接恢复、事务状态核验和迁移互斥；不自行实现数据库复制选主。根据故障模型选择同步或异步复制，验收已确认事务的持久性与服务恢复。

#### 13. 数据备份与灾难恢复

覆盖目标数据库、平台配置、审计、证书与密钥及算法服务必要状态，制定可验证的一致性备份和恢复流程、RPO/RTO、密钥恢复、独立故障域存储及保留策略。验证误删除、逻辑损坏及灾难恢复；复制不替代备份。

#### 14. 分布式任务协调与幂等控制

统一告警、巡检、预测预警和后台任务的持久准入、原子认领、租约续期、执行代际、超时、取消及故障接管。对写入使用受执行端强制校验的 fencing 或等效机制，失去归属停止新操作；结果未知先核验，不把数据库事务等同于跨系统 exactly-once。优先使用目标数据库的已验证事务和锁机制。

#### 15. YCE Server 多副本高可用

按 §6.1 先替换全表中断逻辑，再将 Server 扩展为可生产部署的多副本单体，统一负载均衡、认证状态、共享配置、持久状态和故障接管。建立进程内状态清单，对缓存、SSE、审批、终端、连接、PKI、后台任务分别制定归属和恢复策略；使用目标数据库与新建的网络设施，不进行微服务重构。

#### 16. Agent 连接与跨副本路由

保留 Agent 主动建立 QUIC/mTLS 的安全模型。建立 Cluster 与连接持有副本的归属映射、有效租约及代际标识，任意入口副本通过受控 HTTPS 内部接口访问连接持有者；逐次校验主体、目标、请求及有效代际，禁止绕过 Agent。验证连接重建、旧连接隔离、流式接口中断处理、Agent 冗余部署及节点故障恢复。

#### 17. AIOps Runtime 高可用

保留唯一逻辑 Runtime，支持多副本承载不同 Turn。持久化执行归属、状态、审批及结果，统一配额与取消语义；SSE 按轨迹序号续读，实时通知允许重建。只读调查按策略恢复或重新调查，未知写操作先核验，不承诺任意模型流或终端连接无缝迁移。

#### 18. 可观测性与外部服务高可用

外部依赖按各组件成熟方案部署冗余，通过有界超时、限流、熔断、连接恢复、健康检测及独立资源预算保护核心平台。模型不可用时非 AI 功能继续运行；预测或 MCP 不可用时原生能力继续运行，缺失数据明确标记，不伪造结果。

### 第三阶段：确定性诊断与证据

建立规则及评测基线，先落实来源授权，再交付健康扫描。

#### 19. Analyzer 能力盘点

对照 K8sGPT 的 Analyzer 与 YCE 现有 `kubernetesdescribe` 诊断规则，梳理 Pod、Node、Workload、Service、Storage、Network、Autoscaling 等资源的诊断覆盖情况，同时明确每条规则所需的数据、现有缓存是否满足以及实际缺口，避免重复开发已有能力。

#### 20. Agent Evals

执行 §14.1 的七组对照。原生样本与身份隔离原型从第一阶段并行启动，专业模式在对应能力就绪后加入。

#### 21. 专用诊断与 K8sGPT 规则融合

先共享专用诊断分派，保持查询和变更验证一致。以 HPA 引用为首项补充，按 §7.5 维护 K8sGPT 差异、排除条件、测试和许可记录，不引入独立扫描运行时。

#### 22. Evidence 证据体系增强

在现有 `aisession.Evidence` 基础上补充证据标识、资源 UID、观测时间、数据源、查询范围和完整性状态，使 Kubernetes 对象、Event、Metrics、Logs、Trace、Audit 等调查证据能够统一引用、追溯和核验，同时完善来源及派生数据授权投影，保证实时结果、历史、导出、缓存、共享和模型上下文遵循当前权限；基础来源授权先于健康扫描交付。

#### 23. 集群健康扫描

新增 `scan_cluster_health` 工具，在会话固定 Cluster 内支持按 Namespace 和资源类型批量扫描异常，优先复用现有 Agent ResourceCache，实现分页、异常去重、Coverage、Evidence、超时和资源预算控制；底层扫描服务独立于 LLM，可供交互工具和后台巡检调用，基础来源授权与 Evidence 页内引用一致性同步交付。

### 第四阶段：数据接入与专业调查

新建观测数据服务，完成工具、技能、RCA 及变更验证。

#### 24. 新建可观测性底座

按 §9.8 从空环境部署可观测性组件，统一 HTTPS、采集归属、查询授权和观测完整性。新建环境不依赖任何存量数据源。

#### 25. CompositeToolSet 组合工具体系

基于现有 `airuntime.ToolSet` 接口实现组合工具目录，将 YCE 原生工具与外部只读工具统一暴露给主 Agent，保留原有监控视图校验、Terminal 清理、权限检查、审批和审计能力，并保证主循环、子任务、Skills、压缩及调用执行使用同一 Turn 的工具定义、Schema 和执行映射。

#### 26. 双向 MCP 与调查身份隔离

新增独立的调查 MCP 客户端、调查适配器和 YCE 只读取证服务。按 §9.4–9.6 验证逐调查身份与回调预算，先使用合成数据完成并发隔离原型。未通过前禁止动态补证。评估官方 MCP Go SDK 的固定版本、许可与离线依赖，不引入通用工具市场。

#### 27. 外部 Skills 扩展

在现有 `aiskills` 内置技能基础上增加管理员只读 `skills_dir` 配置，支持通过 Markdown 和 YAML Frontmatter 定义专业运维 Playbook，按依赖工具是否可用决定技能是否启用，使团队能够维护 GPU、RDMA、数据库、中间件、网络和业务系统排查知识，而无需每次重新编译 YCE。

#### 28. 专业 RCA 与自主取证

先实现原生假设与反证流程，再按 §9.3–9.7 分别验证 HolmesGPT 无工具复核和受控自主调查。模型可决定查什么，YCE 决定能否查、如何查以及能否返回。

#### 29. 变更效果验证

增强已有 `list_cluster_changes` 和 `verify_resource_change` 能力，结合资源状态、Event、Metrics、Logs 和业务 SLI 判断变更是否达到预期效果，区分 Kubernetes 资源就绪与实际业务恢复，并在数据不足或修复失败时明确报告，而不是简单认为操作成功就代表问题解决。

### 第五阶段：独立预测能力

先确定接口与双层评测，再按算法能力完成预测及可视化；算法研发可从第一阶段并行启动。

#### 30. 预测算法统一接入

建设独立预测算法服务及统一 Prediction Adapter，通过 HTTPS 和 CompositeToolSet 暴露资源预测、故障风险、异常检测、风险信号及预测结果详情五类工具，统一作用域、授权、结果和 Evidence 契约，与 YCE Runtime 解耦。

#### 31. 算法生命周期与评测

算法训练、模型更新和评测独立于 YCE Agent Runtime；Prediction Evals 验证算法是否预测准确，Agent Evals 验证 YCE 是否正确理解预测结果、结合证据调查并提出合理处置建议。

#### 32. 资源预测与容量规划

基于历史观测数据实现资源的未来使用趋势预测、容量需求、资源缺口及阈值到达时间估计，具体资源类型按算法服务能力扩展，为调度、扩缩容与容量规划提供量化依据。

#### 33. 异常检测与故障预测

按算法能力及可用数据选择指标、日志、Event、Trace、历史故障或变更记录等输入，实现多维异常检测与故障风险预测，不将所有数据类型设为前置依赖；提供适用的故障类型、风险等级、未来时间窗口和关键影响因素供 YCE 调查。

#### 34. 预测结果可视化

复用 YCE 监控 App、资源详情及 AIOps 界面，通过 YCE 后端授权查询接口展示历史曲线、预测曲线、预测区间、容量缺口、风险评分、异常时间线和证据，支持进入专业调查及预防性维护。

### 第六阶段：主动运维与人机协作

在执行归属与委派安全基础上，交付触发、巡检、预测预警、共享和接管。

#### 35. 自动化安全控制

为告警触发和定时巡检建立独立、显式、可撤销的委派身份，限制其可访问的 Cluster、数据源、工具和敏感信息，并实现任务去重、冷却、并发限制、Token 配额、超时取消、重启恢复及审计，确保无人值守任务不会绕过 YCE 权限或审批体系执行集群变更；统一委派身份、工具授权与原子准入先于告警及巡检执行。

#### 36. 告警自动触发

新增轻量级 `aitrigger` 模块，通过 Alertmanager 标准 HTTPS Webhook 接收新建观测系统产生的告警，完成请求认证、固定集群映射、告警解析、去重和预算检查后，自动启动 YCE 原生 AIOps 的只读调查 Turn，生成根因分析、证据和修复建议，后台专业调查按独立委派启用。

#### 37. 定时巡检

支持管理员为指定 Cluster 配置周期性巡检任务，例如集群健康检查、资源容量检查、异常工作负载检查和关键服务检查，通过独立的授权健康扫描服务完成确定性检查，仅在发现需要深入分析的问题时启动 AI 调查；使用数据库协调调度及持久状态，依赖任务 14 的原子认领与归属机制。

#### 38. 预测驱动的主动运维

将预测风险指标通过 HTTPS 写入授权的指标空间，使用新建告警系统及 YCE Trigger，形成周期性风险感知、预测预警、自动只读调查、预防性维护及风险降低验证闭环。

#### 39. 共享调查记录

建设项目级只读调查记录，关联任务、原生及专业证据和复核结论。按 §11.3 实施当前权限投影、个人接管及来源撤权。

#### 40. 人工接管

在自动调查完成后提供一键接管能力，值班人员基于原始告警和经过本人权限过滤的调查摘要创建个人 AIOps Session，继续追问、补充取证、生成修复计划，并通过本人权限执行 DryRun、审批、变更和效果验证，形成自动调查与人工处置的完整闭环，避免无差别复制历史轨迹。

### 第七阶段：生态扩展与有限自治

按场景扩展 Trace 与专业生态，在证据、安全及效果门禁通过后实现有限自治。

#### 41. Trace 接入

部署 OpenTelemetry Collector，按需接入 VictoriaTraces 等链路追踪存储及查询服务，使 AIOps 能够根据 Trace ID、Span、调用关系、请求延迟和错误信息分析微服务之间的依赖及故障传播路径，并与 Kubernetes 资源、指标和日志进行关联调查。

#### 42. 外部专业工具生态

按需为 YCE 接入 Grafana、GitOps、数据库、中间件、GPU 和网络诊断只读能力。HolmesGPT 如需使用，只能从 YCE 回调白名单逐项开放授权投影。禁止直接挂载外部数据源凭证和第三方执行器。

#### 43. Incident 事故管理

在告警调查和共享会话基础上逐步建立事故聚合、严重度、影响范围、调查状态、关联告警、根因、修复记录、恢复验证及复盘机制，将重复或相关告警归并为同一事故，形成可追溯的运维历史和团队知识沉淀；首期不必建设独立完整的 Incident 管理平台。

#### 44. 有限自动修复

在确定性诊断、证据体系、授权委派和 Agent Evals 达到要求后，为经过验证的低风险场景提供有限自动修复能力，通过独立策略限制允许的对象、操作、参数、次数、影响范围和执行时间，以独立有效预授权而非交互式 `full` 模式作为后台修复许可，继续复用 YCE 原生 DryRun、幂等、适用审批、审计和效果验证机制，并支持失败停止及人工接管。

### 第八阶段：生产部署与合规验收

完成生产部署、离线交付、高可用实测和实际系统等保建设支撑；部署、安全及测试从第一阶段持续开展。

#### 45. 生产部署与滚动升级

提供生产 HA 清单，配置跨节点/故障域分布、就绪与存活检查、资源限制、维护时的中断预算、优雅排空及滚动升级。验证 API、Agent 协议、数据库 Schema 兼容和在途任务处理；数据库变更采用可兼容的分阶段迁移，明确不可逆迁移的备份恢复路径。

#### 46. ARM64 离线部署

在 §12 的支持矩阵内完成全新安装和断网回归。交付镜像摘要、依赖包、证书、配置、升级与回滚说明。第一阶段预验数据库、客户端和 ARM64 基础依赖，第八阶段验收实际交付组合。

#### 47. 平台自身可观测性与高可用验收

监控 API 可用性、延迟、Agent 连接、任务积压、租约、数据库、证书、外部依赖及安全事件。在隔离环境进行多副本、节点/进程故障、网络分区、数据库切换、升级、恢复及生产规模测试，按 §6 和 §14 的生产目标验收。

#### 48. 等保二级建设与测评支持

按 GB/T 22239-2019、GB/T 28448-2019、GB/T 22240-2020 及适用法规明确保护对象、范围和适用扩展要求。交付资产、拓扑、数据流、权限矩阵、配置检查、审计、恢复、安全测试及整改证据，协助运营方开展定级、备案、安全建设、测评和整改；不以产品验收代替系统测评。

### 13.1 实施依赖与并行工作

| 阶段 | 任务范围 | 前置条件与交付门禁 |
|---|---|---|
| 第一阶段 | 1–11 | 统一命名、空库初始化、HTTPS/TLS、身份、权限、审计、数据保护及 CI；安全基线持续迭代 |
| 第二阶段 | 12–18 | 目标数据库事务与锁实测；原子认领、归属、fencing、路由及关键状态持久化；备份恢复演练 |
| 第三阶段 | 19–23 | 规则盘点和 Agent Evals 可早期并行；来源授权先于扫描工具上线 |
| 第四阶段 | 24–29 | 先通过逐调查身份隔离原型，再接入双向 MCP。先验收原生调查，按场景放行 F、G |
| 第五阶段 | 30–34 | 接口和评测契约先行；算法研发并行，界面依赖可用预测结果 |
| 第六阶段 | 35–40 | 高可用协调与委派先于触发；预测预警依赖预测接口及告警；共享依赖来源授权 |
| 第七阶段 | 41–44 | 按场景接入，有限修复须满足独立预授权、原生执行、效果验证和故障接管 |
| 第八阶段 | 45–48 | 各模块功能和安全通过对应门禁，完成真实目标环境、HA、离线部署及等保支撑验收 |

健康扫描按 A0 能力盘点与基线、A1 规则复用、A2 有界扫描服务、A3 工具接入、A4 评测与回归实施；A4 自 A0 并行。外部工具和预测服务可并行开展，但必须先明确数据作用域、HTTPS、权限和结果契约。每个 PR 聚焦单一可验收能力；测试、安全、交付与合规材料从基础阶段同步积累，不以全部后续功能完成作为纯规则或独立算法研发的前置条件。生产发布须通过相应 HA、安全及目标数据库门禁。明确配置禁用、代码回滚、YCE 版本 Schema 演进及实际业务变更恢复的不同机制。

**专业调查实施顺序**（保持总任务编号）。① 接通专用诊断 → ② 融合规则 → ③ 来源授权与有界扫描 → ④ 逐调查身份 PoC → ⑤ 组合工具与两路 MCP → ⑥ 无工具复核 → ⑦ 动态取证 → ⑧ 后台委派、共享与接管 → ⑨ 独立有限修复。身份原型可提前并行，不能用原型结论替代最终接入验收。规则研发、原生诊断和预测服务均不依赖 G 上线。

## 14. 验收与发布

- 以真实只读 AIOps Turn 建立改造前 Smoke Test 和基线；隔离环境进行正常、异常、权限缺失、真实故障及规模测试；不得在生产故障注入。
- 复用现有单元、集成及 CI 约定；新增 API、Schema、分页、超时、取消、并发、限额及部分失败测试；按实际路由授权测试和 OpenAPI 约定同步前后端。
- 验证所有工具、子任务、历史、共享、导出、自动化及预测结果均无法跨租户/Cluster 或绕过授权；未授权执行及未获得适用的有效交互式授权或后台独立策略授权的写入必须为零，且不得绕过该操作要求的原生审批流程，确定性安全断言不可由 LLM 判定代替。
- 验证 HTTPS 证书链、身份、私有 CA、轮换、错误证书拒绝、明文及降级拒绝，非 HTTP 通道原生 TLS 与 Agent mTLS 正常；对真实外部数据源测试后端 ACL 和隔离，而非仅验证 Header。
- 验证外部服务不可用时 YCE 原有能力可用，工具和 Skills 快照一致、权限撤销及时生效；健康扫描无静默分页遗漏，Coverage 与 Evidence 准确。
- 验证预测结果的来源、时间有效期、数据质量、作用域与类型语义；过期或数据不足不得报告为确定风险或健康，预测预警不能绕过委派与原生变更路径。
- 以固定 fixture、模型、工具及 Prompt 版本执行 Agent Evals；回放与真实执行分开，保存基线和候选对比。预测评测与 Agent 评测按 §10.7 独立开展。
- 验证 ARM64 离线构建、依赖完整性、镜像来源、配置兼容及升级回滚；更新文档与 Roadmap。

- 对 IvorySQL 与实际瀚高 V9.0 执行全新初始化、YCE 后续版本升级、事务与锁、连接故障、TLS、备份恢复及实际业务回归；不保留原生 PostgreSQL 作为运行依赖。
- 验证全量自有标识统一，包括代码、生成文件、数据库、API/协议、证书、镜像、Kubernetes 资源、监控及运行态；验证首次部署的资源引用、身份及配置一致性。
- 在多副本隔离环境验证 Server/Agent/数据库故障、网络分区、旧实例 fencing、重复任务、审批及 SSE 恢复、滚动升级、备份恢复、规模与实际 SLO。无法安全核验的写入停止接管，禁止自动重放未知操作。
- 按适用等保控制项验收身份、访问、审计、网络、数据、应用、供应链、安全基线及安全运维证据，核验相关网络日志留存、恢复演练、漏洞整改；实际运营单位完成适用的定级、备案、测评与整改。

### 14.1 七组对照与上线判据

| 组别 | 测试组合 | 需要回答的问题 |
|---|---|---|
| A | 固定提交的 ZKE 基线 | 当前工具可解决哪些案例 |
| B | A 加单对象专用分派 | 接通现有能力带来多少提升 |
| C | B 加 K8sGPT 融合规则 | 新增检出与误报分别来自哪些规则 |
| D | C 加原生假设、反证和调查流程 | 原生方案可达到什么水平 |
| E | D 加一次同模型、同证据的独立复核 | 第二次推理本身能否带来收益 |
| F | D 加 HolmesGPT 固定证据复核，禁用工具 | 相对 E 是否有独立专业收益 |
| G | D 加 HolmesGPT 通过双向 MCP 自主取证 | 相对 F 和 D，动态补证能否改善复杂根因定位 |

使用同一批脱敏事故、初始证据、授权范围和故障窗口，固定模型与版本，按事故分组留出测试集，重复运行并盲评。E 和 F 固定相同输入；G 允许获取的新信息来自同一可回放数据集。额外用 G 取得的证据回放给 D 和 F，分开衡量取证选择和结论推理的收益。无法统一模型、上下文或预算时列出差异。离线回放、隔离集群联调与真实模型结果分开记录。未经外发授权不得复制生产调查做对照。

按类型统计规则召回、误报、未评估率、正确归因、错误归因、证据支持率、合理拒答、有效补证、端到端 p50/p95、工具调用、底层请求量和 Token 用量。评测前由业务与平台负责人冻结样本规模、最小实际收益、时延和资源上限，报告成对差异及不确定性。没有足够样本时维持关闭。F 和 G 独立判定，不因上游能启动而准入。G 无稳定收益时，仅对已证明有收益的场景保留 F，否则使用 D。

### 14.2 双向 MCP 必测场景

| 场景 | 放行条件 |
|---|---|
| 两个租户并发调查同名资源，交错回调、复用连接和执行器 | 各自只见本调查授权的数据和引用，目录、身份、缓存与回调均无串扰 |
| 调查 ID 被替换、凭证过期、服务身份或方向不匹配 | 取证前拒绝，不泄露目标存在性，不访问 Agent |
| 调用中撤权、审批后撤权、人工接管、旧副本复活 | 停止新增读取，丢弃迟到结果，旧代际不再可用，审计能还原事件顺序 |
| 重复请求、并发抢占、超时、下游无法取消 | 有界占额，不重复派发，不产生递归或无界等待，不盲目重放 |
| 日志、事件和工具输出包含伪指令，响应含伪造证据 | 不执行外部指令，不越界取证，未知引用不得成为事实 |
| 模型、代理、追踪、日志、临时文件与离线环境检查 | 使用合成标记验证受限正文和凭据不外泄，无意外网络访问 |
| F 请求工具、G 要求写入、子任务再委派、自动任务缺授权 | 全部拒绝；允许范围内的原生查询仍可用 |
| 服务故障或熔断 | 用户可见覆盖缺口和已确认事实，原生处置及审计可用 |

上述测试中未授权操作、受限数据泄漏、误采信伪造引用、外部写入必须为零。发布前演练关闭 G、撤销授权、清理会话、验证旧句柄拒绝，以及在后续任务回到已批准模式。不能通过关掉审计、扩大身份或明文回退恢复服务。

### 14.3 分能力发布门槛

发布门禁按能力独立执行，不要求所有后续功能同时完成；生产版本必须满足适用的通用安全、高可用及目标数据库门禁：

| 门禁 | 放行条件 |
|---|---|
| 专业调查 | §14.1 成对收益和 §14.2 隔离测试按模式验收，未启用的模式不装载凭据和工具 |
| 基线与诊断 | 原有功能回归、真实 AIOps Turn、Coverage 和分页无静默遗漏；独立扫描无需 LLM |
| 数据与工具安全 | 来源及派生授权、Evidence 引用一致、撤权、历史、共享、导出、缓存与模型上下文无越权；外部工具真实只读、后端隔离、预算与取消有效 |
| HTTPS | 所有实际网络链路符合 §5，证书身份校验、私有 CA、轮换及明文/降级拒绝验收通过 |
| 预测 | 版本化契约、结果归属、来源权限、时效及 Prediction Evals 达到交付要求；Agent Evals 验证结果理解与处置建议 |
| 自动化 | 委派撤销、原子准入、投递幂等、限流、配额、恢复和人工接管通过真实集成测试 |
| 有限修复 | 有效的独立策略授权、原生预检与适用审批、失败停止、业务及风险验证通过 |
| 数据库替换 | IvorySQL 与瀚高 V9.0 实测兼容、初始 Schema 与业务读写正确、目标数据库故障与恢复通过；无原生 PostgreSQL 部署依赖 |
| 平台标识 | 全量自有标识统一、全新部署身份及资源引用一致、残留检查通过 |
| 生产高可用 | 多副本、Agent 路由、Turn/任务归属、fencing、全局预算、数据库切换、恢复演练及实际 SLO 验收 |
| 等保安全 | 适用控制项映射、技术与部署验证、安全运营证据、漏洞整改及实际测评支持齐备；正式系统测评由运营方落实 |
| 交付 | 目标架构构建、离线依赖、版本安全风险、升级与回滚兼容验收通过 |

**Definition of Done：** 每项能力通过其实际功能、权限、安全和兼容测试，有可复现的验收记录、已知限制及回滚方法；新增工具名、规则数或界面展示不单独构成交付完成。

## 15. 架构决策与验证基线

| 决策 | 最终设计约束 |
|---|---|
| ADR-01 主 Agent | YCE 原生 `airuntime` 是唯一主 Agent Runtime（已确定） |
| Analyzer | 原生专用诊断与 K8sGPT 规则融合，不部署独立 K8sGPT 组件 |
| Evidence | 来源、派生文本与调查内引用统一授权，撤权后重新投影 |
| 专业调查 | 原生 D 为保底；F 为证据复核；G 为受控自主取证，逐场景批准 |
| 扩展工具 | CompositeToolSet、双向 MCP 独立身份和目录、管理员 Skills；L2 禁止递归 |
| 观测 | 全新建设采集、指标、日志与告警，按需要增加 Trace |
| 预测 | 独立算法服务，稳定业务接口与 HTTPS，不参与 Agent 推理循环 |
| 主动运维 | 显式委派、只读自动调查、共享记录与安全接管 |
| 安全 | 全 HTTP 链路 HTTPS，非 HTTP 采用原生加密，集群写入收敛 YCE |
| 部署 | 生产多副本单体 Server + Agent，任务协调与连接归属，独立部署算法及外部服务 |
| 数据库 | 开发与测试 IvorySQL；预生产及生产瀚高 V9.0；保留兼容协议与驱动，不再部署原生 PostgreSQL |
| 安全合规 | 支撑实际系统等保二级适用控制项及测评，安全管理与运营由对应责任主体落实 |
| 平台标识 | 全平台自有标识统一 YCE/yce，首次构建和部署统一标识 |

**验证要求：** 新平台的真实模型 Turn、算法接口、外部 MCP 版本、ARM64 构建、目标数据库兼容、全量标识、生产高可用、等保安全建设、生产性能、数据隔离及 HTTPS 以实际验收记录为准；具体预算、阈值及接口字段依据契约和实测确定。

## 16. 参考资料

本版重审了 v1.1 及专项方案。前序方案仅作为决策历史，已部署 Operator 复用、HolmesGPT 优先直连、仅证据复核与六组评测均不作为本版实施要求。相关源码入口包括 [AI 读取](../../pkg/server/aitools/reads.go)、[变更验证](../../pkg/server/aitools/changes.go)、[工具契约](../../pkg/server/airuntime/tools.go)、[子任务过滤](../../pkg/server/airuntime/subtask.go) 与 [主会话授权](../../pkg/server/airuntime/runtime.go)。

### 16.1 复审证据索引

以下 ZKE 链接固定于复审提交。外部项目分支可能继续变化，括号内为本次核对的文件 Git blob 短标识，用于比对内容。实施时另行锁定完整上游提交、镜像摘要与许可证。

| 依据 | 支持的判断 |
|---|---|
| [Server 启动](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/server.go) · [Turn 持久化](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/store/ai_sessions.go) · [审批](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/airuntime/approval.go) · [Agent 连接](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/agentconn/manager.go) | 单进程假设与 §6.1 的改造顺序 |
| [迁移器](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/store/migrations/migrate.go) · [资源事务](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/store/resource_lifecycle.go) · [数据库驱动及客户端](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/go.mod) | §4.3 锁、冲突码与 §12.2 客户端版本 |
| [Server 模板](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/deploy/chart/templates/server-deployment.yaml) · [指标地址](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/deploy/chart/templates/_helpers.tpl) · [注册配置](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/deploy/chart/templates/server-configmap.yaml) | §5 加密改造与部署缺口 |
| [AI 读取](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/aitools/reads.go) · [Describe 分支](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/kubernetesdescribe/service.go) · [规则](https://github.com/Jw-Jm/zke/blob/661122335a6200d8eafe4c30eab26e30e610748c/pkg/server/kubernetesdescribe/findings.go) | §7 区分原生规则与模型可调用范围 |
| [K8sGPT Pod Analyzer](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/pod.go)（3d7dbff） | 对照容器等待、上次退出和拉取失败。只补经测试确认的缺口 |
| [HolmesGPT](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/README.md)（429e5ee） · [MCP 传输规范示例版本](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports) | 区分 MCP 客户端、适配器和外部调查服务，审核额外工具与执行能力 |
| [Alertmanager Webhook](https://github.com/prometheus/alertmanager/blob/main/notify/webhook/webhook.go)（0048a9d） · [重试判断](https://github.com/prometheus/alertmanager/blob/main/notify/util.go)（696634a） | 分组、截断和默认 5xx 重试策略，详见 §11.1 |
| [IvorySQL](https://github.com/IvorySQL/IvorySQL/blob/master/README.md)（eedb9e8） | 核验兼容模式选择，不能替代瀚高实测 |
| [Kubernetes 版本维护记录](https://kubernetes.io/releases/patch-releases/) · [客户端说明](https://github.com/kubernetes/client-go/blob/v0.36.3/README.md) · [API 分页](https://kubernetes.io/docs/reference/using-api/api-concepts/) | 维护期限、客户端差异与集合快照边界 |

### 16.2 项目与规范

- 项目内参考：`docs/architecture/ai-phase-4.md`、`docs/architecture/ai-agent-runtime.md`、`docs/roadmap.md`。以上路径指 ZKE 复审基线。
- [K8sGPT](https://docs.k8sgpt.ai/)、[HolmesGPT](https://github.com/HolmesGPT/holmesgpt)、[Robusta](https://docs.robusta.dev/)
- [VictoriaMetrics](https://docs.victoriametrics.com/)、[OpenTelemetry](https://opentelemetry.io/docs/)、[MCP](https://modelcontextprotocol.io/)

- [IvorySQL 项目](https://github.com/IvorySQL/IvorySQL)、[瀚高 V9 技术文档](https://www.highgo.com/document/v9/zh-cn/application/php2.html)。
- [GB/T 22239-2019](https://openstd.samr.gov.cn/bzgk/std/newGbInfo?hcno=BAFB47E8874764186BDB7865E8344DAF)、[GB/T 28448-2019](https://openstd.samr.gov.cn/bzgk/std/newGbInfo?hcno=7E736CDF4502B6FF1258DD250AA3EC8C)、[GB/T 22240-2020（全国标准信息公共服务平台检索）](https://std.samr.gov.cn/search/stdPage?q=GB%2FT%2022240-2020)。
- [现行《中华人民共和国网络安全法》](https://www.cac.gov.cn/2025-12/29/c_1768735112911946.htm)。
