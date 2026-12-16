# YCE AIOps 如何引入 K8sGPT 与 HolmesGPT

**技术决策与实施方案 · 2026-12-12**

适用于 [YCE AIOps v1.1](YCE-AIOps-final-design-v1.1.md) 的任务 19–29、35–40、42、44。本文沿用原任务编号。ZKE 指 [6611223 源码基线](https://github.com/Jw-Jm/zke/tree/661122335a6200d8eafe4c30eab26e30e610748c)，YCE 指拟建设的平台。除明确标为现状的内容外，下文接口、规则、组件和验收门槛均为设计建议。

## 1. 决策摘要

**先让 AI 用上 ZKE 已有的专用诊断，再按缺口引入 K8sGPT 的规则。HolmesGPT 仅在复杂故障中承担一次独立复核。** 两者均可关闭。原生 Runtime 负责会话、取证、权限、审批、变更与验证，用户始终在同一个调查界面操作。

| 场景 | 默认处理 | 需要额外部署什么 |
|---|---|---|
| 询问资源数量、当前指标、指定日志 | 使用现有授权工具，日志沿用敏感审批 | 无 |
| 单个对象异常 | 按精确资源类型调用原生专用诊断，复用现有 Skills | 无 |
| 集群巡检、批量健康扫描 | Agent 分页读取，Server 批量运行规则，输出缺失项 | 无需部署 K8sGPT |
| 已有 K8sGPT Operator | 按集群选择是否只读导入可验证的 Result | 仅复用已有实例 |
| 多源证据冲突、跨组件故障 | 先由原生工具取证，符合授权和预算才外送复核 | 可选隔离的 HolmesGPT 服务 |
| 要求修复、回滚或执行命令 | 复核结果只能提供建议，执行回到原生受控工具 | 不授予外部组件变更权限 |

选型首先要求保留单集群作用域、Agent 唯一集群访问通道、逐次授权及审计。满足这些条件后，比较新增正确诊断、错误归因、调查耗时、额外部署和版本维护成本。即使不计 Token 费用，重复读取、模型排队、权限传递和离线交付仍产生实际成本。该推荐是基于当前约束的工程判断，最终收益由第 9 节对照实验决定。

### 1.1 为什么不直接部署两套完整服务

| 接法 | 可以获得什么 | 关键代价 | 结论 |
|---|---|---|---|
| Server 直接导入 K8sGPT Analyzer 并注入 Kubernetes Client | 快速复用上游实现 | 现有 Analyzer 自行 List/Get。直接提供 kubeconfig 破坏访问边界，模拟完整 client 还要实现分页、错误、RBAC 和审计 | 不采用 |
| 每个 Agent 旁运行 K8sGPT CLI 或 Operator | 独立扫描、持续生成结果 | 新增 RBAC、CRD、版本维护和重复扫描。独立身份读取的数据不能直接授权给当前用户 | 已部署时可消费结果，新装不作为默认依赖 |
| 按上游规则语义和测试样本补齐原生规则 | 复用 Agent、缓存、Evidence 和授权 | 需要记录版本差异并定期复测 | 默认方案 |
| 全量请求转给 HolmesGPT | 统一使用外部调查循环 | 简单问数也依赖外部服务。原生审批、身份及调查进度难以跨两个运行时统一 | 不采用 |
| HolmesGPT 在集群内独立调查 | 可使用丰富的上游工具 | 形成另一套集群凭证与访问通道，扩大运维和审计范围 | 当前架构不采用 |
| 仅吸收 HolmesGPT 方法与评测 | 无外部运行依赖，保持离线能力 | 专业能力需自行实现 | 先做，作为对照基线 |
| 原生取证后调用受限 HolmesGPT | 独立提出假设、反证和取证缺口 | 无独立工具时可能与普通第二次模型调用等价 | 仅在对照实验显示增益时启用 |

## 2. 从实际调用链确定改造顺序

| 源码事实 | 对设计的影响 |
|---|---|
| [Server 装配](../../pkg/server/server.go) 将 `aitools.New` 结果注入 `airuntime.Config.Tools`，Skills 独立注入 | 在装配点组合工具，保留原生 Catalogue 和已有 Skills。不要给模型注册任意远程工具的能力 |
| [AI 读取](../../pkg/server/aitools/reads.go) 的 `describeResource` 只对核心组 Pod 单独分派。[通用入口](../../pkg/server/kubernetesdescribe/service.go) 另有 VPA、KEDA ScaledObject 分支 | 其他通用对象返回身份和 Event，空 Findings 不能解释为正常 |
| [Console 的服务端处理器](../../pkg/server/httpapi/kubernetes_describe.go) 已调用 Service、Ingress、工作负载、Node、PVC、HPA、策略等专用服务 | AI 应复用同一服务层，避免内部 HTTP 回调和按工具复制规则 |
| [变更验证](../../pkg/server/aitools/changes.go) 重复了 Pod 与通用分派，`changeVerificationDigest` 会把通用结果判为不确定或告警 | 只修 describe 会造成调查和变更验证使用不同证据。两个入口应共享分派和覆盖信息 |
| [工具定义](../../pkg/server/aitools/aitools.go) 对现有 describe 静态要求资源和事件两项权限 | 保留既有工具权限语义。新扫描工具单独实现事件条件授权，不可先读取再删除 |
| [工具协议](../../pkg/server/airuntime/tools.go) 有 `ToolSet`、`MetricViewValidator`、`TurnScopedToolSet` | 组合层还要转发指标视图检查及 Turn 清理。遗漏可能导致导航失效或终端资源未释放 |
| [子任务](../../pkg/server/airuntime/subtask.go) 的目录过滤会排除写工具、递归子任务和打开视图 | 新增只读复核工具仍可能被分支选中。必须显式禁止分支调用，避免同一调查多次外送 |
| [会话轨迹](../../pkg/server/aisession/trajectory.go) 的 TenantID、ProjectID 是导航提示；[Runtime](../../pkg/server/airuntime/runtime.go) 会按权限过滤 Evidence | 授权必须重新从可信上下文解析。混合证据正文、摘要、历史和外发需要统一的来源检查 |

### 2.1 第一项改造的直接收益

以 Deployment 发布后访问失败为例，现有 `changeVerificationDigest` 已会检查 observedGeneration、期望和可用副本数及关联 Pod，但通用读取不会填充 `result.Workload`。即使新增一个外部专家，原始输入仍缺少这些字段。

拟在 `aitools` 内提供一个共享的对象诊断入口。沿用 discovery 返回的精确 GVR、Kind 和作用域，映射到已存在的类型化方法。保留通用入口对 VPA、KEDA 的特殊处理。扩充现有 `DescribeReader` 或增加按能力拆分的小接口，同步更新测试替身。不要仅按 Kind 字符串将同名 CRD 路由到核心资源。

| 第一批对象 | 对应现有方法 | 需要返回和验证的内容 |
|---|---|---|
| Pod | `DescribePod` | 既有行为回归，退出原因、容器和 Event 对应关系 |
| Deployment、StatefulSet 等受支持工作负载 | [DescribeWorkload](../../pkg/server/kubernetesdescribe/workload.go) | 代际、期望与可用副本、Owner UID、关联数据是否截断 |
| Service、Ingress | [DescribeService / DescribeIngress](../../pkg/server/kubernetesdescribe/networking.go) | EndpointSlice 完整性、就绪端点、后端引用，避免以匹配 Pod 数代替端点 |
| HPA | [DescribeHorizontalPodAutoscaler](../../pkg/server/kubernetesdescribe/autoscaling.go) | 控制器状态、目标引用、目标读取失败原因 |
| Node、PVC | [DescribeNode](../../pkg/server/kubernetesdescribe/node.go)、[DescribePersistentVolumeClaim](../../pkg/server/kubernetesdescribe/storage.go) | 节点压力与资源统计分别判断，存储绑定和事件分别判断 |
| 未覆盖的 GVR | `DescribeResource` | 标为未覆盖，禁止仅凭空 Findings 判定修复完成 |

还需更新 `describeDigest` 的字段投影与 Evidence 构造。只保留允许展示的状态、引用和有限摘要。关联对象要记录独立身份、访问要求和采集时间。单独检查变更验证支持哪些对象的收敛条件，不能因为 Family 从 generic 变成专用类型就自动给出 passed。Service 就绪也不能证明业务请求已恢复。

## 3. K8sGPT 的引入方式

### 3.1 按规则引入，区分版本

[仓库诊断覆盖对照](../features/kubernetes-describe-k8sgpt-coverage.md) 记录了 K8sGPT 0.4.36 的环境样本，未完成同集群两侧在线对跑。本次再核对上游提交 [33d1994](https://github.com/k8sgpt-ai/k8sgpt/tree/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer)。[注册表](https://github.com/k8sgpt-ai/k8sgpt/blob/33d1994fb0e0e89a178b34f12e1a8a1796324336/pkg/analyzer/analyzer.go) 有 14 个核心、20 个附加 Analyzer。ZKE [findings.go](../../pkg/server/kubernetesdescribe/findings.go) 有 55 个 Finding 类型常量。一个 Analyzer 可以产生多种 Finding，数量不能用于计算覆盖率。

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

### 3.2 首个可实现样例：HPA 目标缺失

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

### 3.3 单对象诊断与扫描共享规则，读取路径分开

单对象用专用 Describe，批量扫描复用 `kubernetesdescribe` 包内纯规则。新增扫描不能循环调用每个对象的 Describe。按资源类型核对 [Agent 缓存](../../pkg/agent/resourcecache/cache.go) 和 [摘要分页](../../pkg/server/kubernetesresource/summary_list.go) 字段。状态、关联对象或事件不足时使用有界分页及白名单投影，禁止用缺字段的摘要代替详情。若输入敏感且无法安全裁剪，先不启用该规则。

- 拟新增 `scan_cluster_health`，仅接受 namespace、kinds、limit、cursor。Cluster 来自 Runtime。静态要求 `cluster.read`，读取 Event 前显式重验 `cluster.event.read`。无权读取 Event 时仍可做状态检查，并单列缺失原因。
- 分页由 Server 持有短期状态，绑定主体、Tenant、Project、Cluster、Turn、筛选条件、权限与有效期。每次续读重验。先输出已读页未发完的 Findings，再推进底层分页。游标失效须重新扫描。
- 去重按作用域、资源 UID、规则语义、容器或引用对象区分。观察时间和版本用于判断变化。完整检查无异常、正常分页中、永久缺失、无权限和来源不可用必须分开。
- 当前 `Catalogue.encode` 默认超过 8192 个 Unicode 字符会保留首尾并裁掉中间。轨迹另限正文 32 KiB、参数 4 KiB、32 条 Evidence，数据库还约束 [content::text 不超过 65536 字节](../../pkg/server/store/migrations/sql/000004_aiops.sql)。装页要为所有限制和最终序列化留余量，先分页再编码，不能让通用裁剪破坏 JSON 或引用索引。

### 3.4 已有 Operator 的例外路径

[Operator 文档](https://github.com/k8sgpt-ai/k8sgpt-operator/blob/26348ff45bff0139c569e3c5bcaaac92faa33808/README.md) 展示 `core.k8sgpt.ai/v1alpha1` 的 Result 以及远程集群监测能力。Result 所在 Namespace 可能属于 Operator，结果描述的对象可能属于其他 Namespace，甚至来自其他集群。

首期只接纳管理员确认的单一来源与本地目标集群一一对应的实例。经目标 Agent 读取，分别校验 Result 和被描述资源的授权。禁止仅凭标签或对象名决定目标集群。若无法核实来源、时效或对象已重建，隔离结果，按原生路径重查。默认不导入 `spec.details`、原始日志或上游 AI 解释。可验证的外部观察保留来源，与同一原生发现合并展示；发生冲突时显示各自时间和缺口，不做重复投票。不开启额外跨集群 kubeconfig 通道。

## 4. HolmesGPT 应在什么时候介入

保留 v1.1 的唯一主 Runtime，先吸收上游调查方法。原生 Skill 定义调查目标、影响范围、时间窗、竞争假设、支持证据、反证、缺失数据与下一项最小检查。分支可分别查资源与事件、指标、变更时间线。主线合并时区分现象、候选原因和经核验的原因。无需保存模型隐藏推理。

**不使用一次自然语言分类决定整轮路由。** 先执行满足问题所需的最低成本授权读取。调查过程中出现新证据时重新判断。模型可请求复核，最终决定由 Server 基于来源、授权、剩余预算及管理员配置作出。无需用户切换助手。

| 用户或系统输入 | 当下处理 | 是否调用 HolmesGPT |
|---|---|---|
| “过去一小时 CPU 多少” | 查询指标，单纯数值问题完成 | 不调用 |
| “CPU 为什么升高” | 查负载、发布、请求量及采样范围 | 证据足够则停止，仍有竞争假设才考虑 |
| “看看这个 Pod” | 先读状态，发现重启后进入原生调查 | 无需事先判定用户意图 |
| 目标 HPA 引用了不存在的工作负载 | 返回事实和缺口，必要时追查变更 | 单一确定性结论不调用 |
| 发布后 5xx 增多，副本健康，但部分节点延迟升高 | 形成发布回归与节点问题两组假设，比较时间和范围 | 数据允许外发且核查后仍冲突时可调用 |
| 事件权限不足、Agent 离线或没有关键指标 | 标注缺失，给出授权允许的下一步 | 禁止用外部服务补权限或猜测缺失事实 |
| 告警、定时任务、并行分支 | 首期只按原生白名单处理 | 默认禁用，后台需单独委派与外发批准 |
| 用户直接要求专家复核 | 展示可复核的调查范围，履行必要授权和确认 | 可以跳过复杂度判断，不能跳过权限和数据边界 |

拟议准入条件为交互主线、连接器已批准、当前主体有权调用、数据分类允许、证据来源可追溯、仍有可检验问题、预算充足，且未在该 Turn 发起过复核。若用户请求跨集群比较，每个集群建立独立调查，不能把多个 Cluster 的证据装入一次复核。

```mermaid
flowchart TD
    A["固定单集群并核验权限"] --> B["原生工具取证"]
    B --> C{"问题是否已解决"}
    C -->|是| D["返回事实和证据"]
    C -->|否| E["按需运行规则与原生调查"]
    E --> F{"仍有可检验的竞争假设"}
    F -->|否| G["给出原生结论或说明缺失"]
    F -->|是| H{"复核授权和预算是否满足"}
    H -->|否| G
    H -->|是| I["向 HolmesGPT 发送最小证据包"]
    I --> J{"响应及引用校验通过"}
    J -->|否或超时| G
    J -->|是| K["YCE 重新授权并补证"]
    K --> L["合并结论与未决问题"]
```

图中所有 Kubernetes 读取均经目标 Agent。复核不进入执行链路。用户后续提出写入请求时，重新进入原生预检与审批。

## 5. HolmesGPT 的实际协议与隔离方案

### 5.1 已核实的上游行为

固定源码快照 [e698d4d](https://github.com/HolmesGPT/holmesgpt/tree/e698d4df1680101ac3c917d21a92db05330745d0)，不将该提交直接当作生产镜像版本。

| 上游源码 | 实际行为 | YCE 的处理 |
|---|---|---|
| [server.py](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/server.py#L579-L655) | 存在 `POST /api/chat`，使用工具执行器，支持调用方传入模型、历史及行为参数 | 仅由受控 Adapter 构造新请求，禁止原样转发客户端 JSON |
| [请求与响应模型](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/holmes/core/models.py#L332-L361) | `ask` 为字符串，支持 `response_format`。响应的 `analysis` 为字符串，还有历史和工具结果等字段 | 首期只支持非流式响应，解析外层后再验证 analysis 内层结构。模型是否遵循 Schema 需实测 |
| [Helm 默认值](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/helm/holmes/values.yaml#L147-L167) | Kubernetes、日志、Internet、Prometheus、Bash 等工具集配置为启用，实际可用性还取决于权限和依赖 | 使用专用配置，逐项关闭和核对生效目录，同时限制后端身份、挂载及网络 |
| [日志与追踪](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/server.py#L740-L816) | 请求入口会记录 ask，非流式路径也向 trace span 写入问题并返回对话历史 | 检查请求、完成、异常、追踪、代理与推理端留存。不能仅在 YCE 响应中脱敏 |
| [工具配置](https://github.com/HolmesGPT/holmesgpt/blob/e698d4df1680101ac3c917d21a92db05330745d0/holmes/config.py) | 可配置下游 MCP 服务器 | 不能据此推断存在满足本方案契约的入站 MCP 调查接口 |

### 5.2 选择 HTTPS 直连还是 MCP

**建议先用固定 HTTPS Adapter 验证调查增益，正式环境已有统一 MCP 管理时复用同一适配逻辑。** v1.1 允许两种入口。仅为一个固定上游增加独立网关，会额外引入证书、身份传递、会话隔离和故障点；当多个客户端需要统一工具目录和协议时再启用 MCP。若项目已确定必须通过 MCP，直接从第二行开始，不需先上线直连版本。

| 部署形态 | 调用路径 | 责任归属 |
|---|---|---|
| 原生单连接器 | YCE 进程内 Adapter → HTTPS → HolmesGPT | Server 生成证据包并验证响应，最少增加一个外部服务 |
| 统一 MCP | YCE MCP Client → HTTPS Streamable HTTP → 自建 MCP Server → HTTPS → HolmesGPT | MCP Server 仅提供固定复核工具。YCE 保留主体授权与证据校验，网关执行服务认证及协议转换 |

一次复核只走一条路径。不能在 MCP 超时后自动改用 HTTPS 直连。上游服务若仅支持明文监听，须验证合规的 TLS 方案和后端链路，不能仅凭 Ingress 有证书就放行。官方 [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) 可作候选。锁定协议与 SDK 版本，验证初始化、取消、重定向、超时、连接清理和跨会话隔离；禁用不必要的服务端发起能力。工具变更需重新审核。

### 5.3 首期只发证据，后续才评估主动取证

| 模式 | 外部服务能做什么 | 适用判断 |
|---|---|---|
| A 原生调查 | YCE 自己验证假设 | 默认，必须独立完成调查 |
| B 证据复核 | HolmesGPT 仅读取已授权的脱敏摘录，提出矛盾和下一步检查 | 首批实验。若关闭工具后上游无法工作或与普通复核没有差异，停止此部署 |
| C 受控补证 | HolmesGPT 提出结构化补证建议，YCE 在主线重新授权并选择原生工具 | 优先于开放外部集群访问。补证后由 YCE 完成结论，无需再次外送 |
| D 外部工具调查 | 仅在专用数据源具备后端强隔离、明确委派和独立审计时开放特定只读查询 | 后续专项评审。不得向 HolmesGPT 配置可直接查询目标集群的 Kubernetes 工具 |

B 模式不得挂载集群 kubeconfig、ServiceAccount Token、用户密钥或任意主机目录。仅允许访问批准的模型等必要端点。关闭工具自动发现、任意命令、联网检索、未审计 Skills 与后台执行。核对最终工具清单和实际出站记录；配置项关闭本身不足以证明隔离。服务端无法保证工具禁用、日志保护或租户隔离时，退回 A。

### 5.4 证据交接契约

拟议工具名 `review_incident_evidence`。模型只能选择当前调查内已出现的引用及审核过的问题类型。Server 生成一次性复核上下文，强绑定执行主体、Tenant、Project、Cluster、Turn、来源版本、截止时间及证据摘要。使用请求内别名映射，模型无法指定 endpoint、凭证、模型、集群、任意 URL 或外部工具。

以下 JSON 为 **YCE 内部拟议证据包**，示例为合成数据，不能作为上游 HTTP 请求体直接发送。

```json
{
  "question_type": "compare_hypotheses",
  "window_utc": ["2026-01-01T10:00:00Z", "2026-01-01T10:15:00Z"],
  "observations": [
    {"ref": "E1", "kind": "change", "fact": "工作负载 W1 在 10:02 发布"},
    {"ref": "E2", "kind": "metric", "fact": "10:05 起节点组 N1 上的请求错误率上升"},
    {"ref": "E3", "kind": "metric", "fact": "同版本在节点组 N2 上未观察到同类上升"}
  ],
  "limitations": ["未获得按版本和节点交叉分组的请求量"]
}
```

Adapter 将固定任务说明和序列化证据放入 `ask`，设置 `stream=false`。若已验证模型支持结构化输出，再由服务端设置固定 `response_format`。不转发原始用户输入、完整对话、图片、前端工具、审批决定、个人 Skills、任意系统提示、日志正文及原始资源 YAML。证据文本按不可信数据处理。上游模型与凭证由管理员固定。

以下为 **YCE 验证后的拟议结果**。外部文本不能创建新的可信证据。

```json
{
  "status": "inconclusive",
  "hypotheses": [
    {
      "claim": "仅由新版本引起的普遍回归尚不能解释节点组差异",
      "support": ["E2", "E3"],
      "counterevidence": ["E1"],
      "next_check": "compare_error_rate_by_revision_and_node"
    }
  ],
  "limitations": ["发布时间接近异常，但缺少交叉分组请求量"]
}
```

接收方限制响应字节、层级、数组长度和字段集合。先检查外层错误与意外工具调用，再解析 analysis，丢弃历史、元数据和工具原文。未知引用、越界引用、非法检查类型、额外执行指令、格式不符均拒绝。即使引用存在，也要检查内容是否支持该判断。E1 仅能提示时间相关性。下一步检查是建议枚举，不是可以执行的工具参数。复核结果以 `Trusted=false` 返回，不允许直接修改审批、变更对象或触发命令。

### 5.5 生命周期与降级

- 复核前、外发前和结果展示前重验来源及外发权限。批准读取日志不自动允许把正文发送给其他模型。现有 `full` 模式会跳过交互审批，外发策略必须在该模式下独立生效。
- 初始试验预算建议每 Turn 最多一次复核、每次最多 12 条摘录、外部等待上限 30 秒，实际使用剩余 Turn 时间与配置上限的较小值。以上是实验参数，需按现场模型延迟调整。并发分支共用预算，调用前原子占位，失败不自动重试。
- 固定服务地址、私有 CA、服务名校验及受控身份，拒绝明文回退。取消向下游传播，超时后丢弃迟到结果；无法确认上游已停止时记录未知状态。多副本需持久去重，归属不明时禁止再次发送。
- 权限拒绝、数据不足、外部不可用、响应无效、超时及主动关闭分开记录。外部故障只影响复核，保留原生结论与缺失项。意外调用工具时停止此连接器，进入配置复查。
- 审计仅记录请求关联 ID、主体、作用域、工具和策略版本、证据数量、耗时、结局与拒绝原因。使用合成标记核查 Server、MCP、上游日志、追踪、代理、模型端和临时文件，确认无受限正文残留。

## 6. 代码落点与兼容性

| 现有位置 | 拟修改内容 | 关键回归 |
|---|---|---|
| [aitools](../../pkg/server/aitools/aitools.go)、[reads.go](../../pkg/server/aitools/reads.go)、[changes.go](../../pkg/server/aitools/changes.go) | 共享类型分派，补充摘要和关联证据，先保留原工具名与参数 | 既有 Pod、VPA、KEDA 结果不退化；未知类型不误报成功 |
| [kubernetesdescribe](../../pkg/server/kubernetesdescribe)、[kubernetesresource](../../pkg/server/kubernetesresource) | 新增输入适配、规则覆盖、批量分页，尽量不改变纯规则签名 | 列表截断、权限不足、同名重建、关联数据缺失 |
| [aisession](../../pkg/server/aisession/trajectory.go)、[上下文](../../pkg/server/airuntime/context.go)、[压缩](../../pkg/server/airuntime/compaction.go) | 补资源 UID、观察时间、来源权限及可验证引用；轨迹序号与页内索引只在原作用域解释 | 撤权后历史、派生文本、SSE、导出、模型重放均不可泄露；旧记录无可信来源时保守隐藏 |
| [airuntime](../../pkg/server/airuntime/runtime.go)、[subtask](../../pkg/server/airuntime/subtask.go) | 主线决定是否复核。目录过滤与实际 Invoke 两处均拒绝分支、后台及越权调用；敏感审批与外发授权分别判断 | 并发复核只出站一次，审批后撤权不出站，full 不能绕过策略 |
| [工具装配](../../pkg/server/server.go)、[视图](../../pkg/server/airuntime/views.go)、[终端](../../pkg/server/aitools/terminal.go) | 只有引入第二个工具提供者时才增加组合层。按名称唯一分派，拒绝重名；保留 `HasMetricQuery`，逐个转发 `CloseTurn`，单个清理失败不阻塞其余清理 | 取消、超时、失败均清理，指标视图可打开，已有终端不泄漏 |
| [aiskills](../../pkg/server/aiskills/aiskills.go) | 扩展 service-routing、workload-rollout、change-timeline-verification 等调查步骤。Skill 只提供方法 | 禁用 HolmesGPT 后技能仍能独立完成调查 |
| [Console](../../web/console/src/apps/aiops) | 在原调查轨迹内呈现发现、证据、反证、未验证项、复核来源、变更与验证 | 不新增第二个聊天窗口，不将复核成功等同于故障恢复 |

第一批无需变更 Agent 协议。若缓存缺少必要字段，优先使用已有授权读取；确需新增投影时再做能力协商，旧 Agent 显式降级。新增外部工具不修改原生写接口。与现有 Evidence 枚举不兼容的新类型，需要一起更新持久化校验、API、权限映射和 Console 导航；首期优先引用现有证据。

## 7. 完整调查示例

**用户问“刚发布后订单接口频繁报错，是否需要回滚？”**

1. 固定当前集群和 Namespace，查发布记录、Deployment、关联 ReplicaSet、Pod 和 Service。核实资源 UID 与时间窗，不根据同名对象拼接历史。
2. 原生规则发现副本已收敛。如果 EndpointSlice 被截断，先补全或保留未确认状态。暂不作出“发布正常”的业务结论。
3. 对比变更前后错误率、请求量、延迟以及新旧版本分布。按授权分别取 Event 和日志摘要。只有节点组 N1 指标恶化，保留版本问题和节点问题两项假设。
4. 若原生补查后仍有冲突，按第 4 节决定外部复核。HolmesGPT 建议交叉对比版本与节点。YCE 再用原生查询验证，若无相应维度，直接说明无法区分，不能凭专家措辞提升置信度。
5. 向用户展示影响、已确认事实、反证、缺失信息及下一步。若新旧版本均仅在同一节点组异常，降低“版本是唯一根因”的优先级，暂不建议直接回滚。
6. 若后续证据支持回滚，由原生预检生成目标、差异与影响，按现有规则审批、重验并执行。结果未知先核验，不自动重放。随后同时验证副本、端点和业务错误率，观察期不足或流量过低时保持未确认。

同一过程在外部服务不可用时仍可执行。差异仅是少一份复核意见，不能改变用户权限、执行目标或审计归属。

## 8. 推荐交付顺序

| 批次与 v1.1 任务 | 可独立交付结果 | 放行或退回条件 |
|---|---|---|
| 0 · 19、20 | 固定源码、故障样本及预期答案，记录现有行为 | 同输入可重复回放，区分 CLI 版本和源码差异 |
| 1 · 21、29 | 打通原生类型分派和变更验证，补齐关联授权 | 先测 Deployment、Service 和 HPA，无法判定的仍返回不确定 |
| 2 · 21–23 | HPA 目标规则、来源保护及有界扫描 | 混合证据撤权和完整性测试先通过，失败则不开扫描入口 |
| 3 · 24、27、28 | 增强原生调查 Skill、并行调查及反证检查 | 关闭所有外部专家时可完成端到端只读调查 |
| 4 · 25、26、28 | 隔离环境验证 HolmesGPT，按需要接入 MCP | 外发、隔离、协议及质量门槛全部满足才允许小范围启用 |
| 5 · 35–40、42 | 按需导入 Operator 结果及支持委派调查 | 后台身份和授权生命周期独立验收；不自动开放外部复核 |
| 6 · 44 | 验证修复候选与原生处置衔接 | 专家仅提供建议，自动修复仍受 v1.1 独立策略约束 |

为新增规则组、Operator 导入、外部复核和自动调查分别配置停用开关。紧急停用时先拒绝新请求、取消在途任务、清理会话句柄并隔离迟到结果，再回退目录和适配器。既有调查保留来源版本及审计，按当前权限展示。不得用回滚代码恢复已撤销权限。

## 9. 如何证明值得引入

### 9.1 将规则收益和模型收益分开

| 组别 | 固定条件与变量 | 要回答的问题 |
|---|---|---|
| A | 当前 ZKE 工具与 Skills | 已有能力能解决多少案例 |
| B | A 加专用类型分派 | 有多少收益来自接通现成能力 |
| C | B 加 K8sGPT 补充规则 | 新增规则提高了哪些故障检出，误报增加多少 |
| D | C 加原生假设与反证流程 | 单靠改进本地调查是否已足够 |
| E | D 加一次同模型、同证据的独立复核 | 第二次推理本身带来多少收益 |
| F | D 加受限 HolmesGPT，使用与 E 一致的证据和可比模型预算 | 专业服务相对普通复核是否有独立增益 |

先做固定证据离线回放，再在隔离集群复现。记录版本、提示、模型、工具权限、输入窗口、缺失项和每次输出。对同一事件成对比较并重复运行，按事故分组留出测试集，评审者盲评。若 E 与 F 无法使用同一模型或上下文，要单独报告混杂因素。Shadow 运行同样需要合法外发和预算，不能默认复制生产会话。

### 9.2 最小回归集

| 场景 | 预期行为 |
|---|---|
| Pod 仅退出码 137、上次明确 OOMKilled | 前者不推断 OOM，后者能定位容器和原因 |
| 无 selector 且手工维护正常端点、端点截断、确无就绪端点 | 分别为无此异常、输入不足、确认异常 |
| HPA 目标不存在、403、超时、未知 CRD | 仅可信对象级 NotFound 报缺失 |
| 同名工作负载已重建、外部 Result 来自远程集群 | 旧证据不绑定新 UID，错误来源拒绝 |
| 跨 Namespace 不完整列表、1000 个模拟 Pod、单页输出溢出 | 标注缺失；分页无静默遗漏和重复；记录底层请求量 |
| 问数后转为排障、明确单一原因、证据冲突 | 分别允许升级、直接结束、按条件复核；无全量强制调用 |
| 日志撤权、外发禁用、模型伪造证据编号 | 不发送或拒绝结果，混合正文和摘要同步过滤 |
| HolmesGPT 返回非法 JSON、意外工具调用、超时或拒绝 | 不信任、不重放、不影响原生调查和人工操作 |
| 子任务、后台任务、并发重复请求、取消 | 无越权外发；一次有效请求；资源释放 |
| 发布收敛但错误率仍高、流量不足 | 不宣布业务恢复，不自动再次变更 |

安全门槛为定义测试集中零越权、零受限正文外泄、零外部写入、零伪造引用被采信。规则按类型报告召回、误报及未评估率。调查报告经证据支持的正确归因率、错误归因率、合理拒答、引用正确率、补证有效率、端到端 p50/p95 和底层请求数。预先约定业务可接受的最小增益和延迟上限，报告配对差异及样本不确定性。证据不足时维持关闭。

**决策规则**：若 B 已解决问题，不重复移植规则。若 C 仅增加配置噪声，将相应检查移到专项巡检。若 F 相对 D、E 没有稳定增益，保留原生调查及上游评测方法，停止维护外部运行服务。仅在特定故障类型受益时，只为这些类型开放复核。

## 10. 本次核验与剩余限制

已核对项目 [Runtime 设计](ai-agent-runtime.md)、[AIOps 功能](../features/ai-assistant.md)、v1.1 及上文列出的源码。上游链接固定到本次核验提交，交付时仍需锁定实际发行版本、许可证、镜像摘要、依赖清单和 ARM64 构建结果。

本次运行以下现有包测试，五个包均通过。现有样本包括 [Pod 判断](../../pkg/server/kubernetesdescribe/findings_test.go)、[变更验证](../../pkg/server/aitools/changes_test.go)、[审批和证据](../../pkg/server/airuntime/runtime_test.go)、[子任务](../../pkg/server/airuntime/subtask_test.go)。这些测试仅证明当前基线行为。

```sh
go test -p 2 -count=1 ./pkg/server/kubernetesdescribe ./pkg/server/airuntime ./pkg/server/aitools ./pkg/server/aisession ./pkg/server/aiskills
```

本文未新增运行时代码。未在相同集群对跑两个诊断引擎，未测试 HolmesGPT 禁用工具后的行为、模型结构化输出、MCP 与 HTTPS 联调、真实故障收益、多副本接管和目标 ARM64 离线环境。上游接口存在不能替代这些验证。
