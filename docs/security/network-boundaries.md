# 网络边界与安全通信

本文件描述云策 YCE 的网络分区、允许的通信路径、证书身份和边界监测要求。它是
[最终设计 §5](../architecture/YCE-AIOps-final-design-v1.5.md#5-通信边界与传输安全) 在部署侧的落地清单，
不把平台能力写成已通过等保测评的结论。

以下要求适用于 YCE 自有业务接口、随平台交付的组件及新增跨节点或跨信任域链路。任务 03 不调整运营方已有服务的监听、既有调用关系或本机回环健康探针，也不对存量明文例外作准入或禁用决定。

## 分区

| 分区 | 成员 | 默认暴露 | 说明 |
| --- | --- | --- | --- |
| 用户访问区 | 浏览器、企业网关 | Server `8080/tcp`、Pod Access `8081/tcp` | Console、API、SSE、WSS 与 Pod 临时访问，全部 HTTPS |
| Agent 区 | 各集群的 YCE Agent | Server `8443/udp` | Agent 主动出向 QUIC/mTLS 长连接 |
| 数据区 | IvorySQL / 瀚高 V9.0、指标存储 | 仅 Server 可达 | 数据库 `verify-full`，指标存储 HTTPS |
| 外部接入区 | 模型端点、Helm 仓库、镜像仓库、其他只读连接器 | 由 Server 出向访问 | 仅 HTTPS；私有 CA 显式配置，不提供跳过校验 |
| 管理区 | 运维堡垒机、Kubernetes API | 按组织制度 | 不向最终用户开放 |

全局视图只用于观察。任何创建、变更或删除都携带明确的 Cluster，必要时还有 Namespace 与资源身份；网络策略不
替代 RBAC。

## 通信矩阵

| 来源 | 目标 | 协议/端口 | 强制条件 |
| --- | --- | --- | --- |
| 浏览器 | Server | HTTPS `8080/tcp`、WSS | 受信证书或企业 CA，禁止明文与降级重定向 |
| 浏览器 | Pod Access | HTTPS `8081/tcp`、WSS | 独立 Origin，证书 SAN 覆盖外部访问名称 |
| Agent | Server | QUIC/mTLS `8443/udp` | 实例证书，由 Server Managed PKI 签发与续期 |
| Server | 数据库 | PostgreSQL 协议 + TLS `5432/tcp` | `sslmode=verify-full`，校验 CA 与主机名 |
| Server | 指标存储 | HTTPS `8428/tcp` | 私钥 CA 通过 `storage_ca_certificate_file` 配置 |
| Server | 模型端点 | 直连 HTTPS `443/tcp` 或当前获批的有效端口，或经部署方稳定 HTTPS CONNECT 代理的声明端口 | 直连或显式 `aiops.model_proxy_url`；Helm 可选动态域名出站只放通当前获批目标的精确 `/32` 或 `/128` 与目标 TCP 端口；TLS 最低 1.2，校验证书链与主机名；私有 CA 通过 `aiops.model_ca_certificate_file` 配置，代理与目标可共用同一 bundle；代理失败时不回退直连 |
| Server | Helm 仓库 | HTTPS `443/tcp` | 仓库 CA 可单独配置；不跟随跨协议重定向 |
| Agent | Kubernetes API | HTTPS `6443/tcp` | 沿用 Kubernetes 身份机制 |
| Agent/采集器 | kubelet | HTTPS `10250/tcp` | 按集群加载 `yce-kubelet-serving-ca` ConfigMap；校验链、有效期与节点地址 SAN；无信任材料时不采集 |
| Agent/采集器 | kube-state-metrics | HTTPS `8080/tcp` | Agent 签发的集群内 CA；SAN 覆盖 Service DNS 名 |
| Agent/采集器 | node-exporter | HTTPS `9100/tcp` | 同一集群内 CA；以固定服务名做 SAN 校验，目标按节点地址发起 |
| Agent/采集器 | Agent metrics ingest | HTTPS `8429/tcp` | 自签证书 + Bearer Token，证书只覆盖 Service 与声明的主机名 |

Server 不直接访问 Kubernetes API Server。数据库、指标存储和外部端点都必须通过校验身份的 TLS；对不直接支持
TLS 的第三方组件，使用受控 TLS 代理或仅限本机的 Unix Socket，不允许 TLS 终止后经未保护网络转发。

## 部署默认值

- Helm Chart 默认下发 default-deny `NetworkPolicy`，只放通 DNS、`networkPolicy.databaseEgressCIDRs` 声明的
  数据库目的地和 Chart 自带指标存储。外部模型、Helm 仓库或外部指标存储默认不放行，需要把 CIDR 与端口显式加入
  `networkPolicy.externalEgressCIDRs` 与 `externalEgressPorts`。入口与出口规则使用 Pod 端口名，Service 端口
  调整不会让策略指向错误端口；缺少数据库 CIDR 时 Chart 直接渲染失败，不存在任意 `5432` 放通。NetworkPolicy
  不能直接表达域名，模型域名使用多 A/AAAA、CDN 或负载均衡时不能把单次解析的 `/32` 当成永久白名单；Server
  业务进程不会在运行时修改 NetworkPolicy。可移植做法是部署方批准稳定 CIDR（或支持 FQDN 的 CNI）、只放通
  部署方已有稳定 HTTPS CONNECT 代理的 CIDR 与端口（通常不是 `443`），或使用下文的 Helm 动态模型域名出站；
  不得以 `0.0.0.0/0`、`::/0` 或默认放开 `443` 替代。代理是部署方可选基础设施，Chart 不默认创建代理或新增
  开放端口。
- Docker Compose 将数据库与指标存储放在 `internal` 网络，不发布到宿主机；只有 Server 同时接入用户网络。
  每个容器只挂载 `tls/server`、`tls/database` 或 `tls/metrics` 中自己需要的证书，CA 签名密钥不进入容器。
  Compose 通过 `.env` 显式传递可选的 `YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE` 与
  `YCE_AIOPS_MODEL_PROXY_URL`，不自动创建代理；出口限制仍由部署方防火墙或安全组按代理稳定 CIDR 与端口实施。
- 一体镜像把数据库与指标存储绑定在容器回环地址，并在 `/data/tls` 生成开发 CA 与监听证书。
- 生产环境必须替换开发 CA，证书 SAN 覆盖实际访问名称；首次信任通过受控离线渠道独立核对指纹。
- 指标采集组件由 Agent 在集群内生成一套独立 CA：kube-state-metrics 与 node-exporter 分别签发服务端证书，
  只把各自证书与私钥挂进对应 Pod，CA 私钥留在 Secret 中且不进入任何业务容器。采集端只信任该 CA；两个
  导出器以 HTTPS 暴露，TLS 最低 1.2。证书到期前由 Agent 重新签发；导出器在每次握手重新读取挂载文件，因此
  叶证书轮换不需要重启，CA 轮换后由注解变更滚动采集组件。
- kubelet 证书不属于 YCE。接入集群需在 Agent Namespace 预置只含公开 CA 的 ConfigMap
  `yce-kubelet-serving-ca`（键 `ca.crt`）。Agent 用它校验证书链、有效期和抓取地址对应的 SAN；缺失或无法解析时
  只把 kubelet 来源标记为不可用（collector ConfigMap 注解 `yce.io/kubelet-metrics-unavailable-*`），不生成抓取
  Job，也不退回明文或跳过校验。抓取地址默认为节点的 InternalIP，因此 kubelet 证书的 SAN 必须覆盖该地址；
  只包含 DNS 名而不含该地址的证书同样按 SAN 不匹配处理，来源不可用，YCE 不会为此改用节点名或关闭校验。
  节点与 kubelet 监听不做任何改动。替换 kubelet 信任材料后需重新安装采集或重启采集组件，使抓取客户端重新
  读取信任文件。
- 集群里已存在的 CoreDNS、kube-proxy、kube-apiserver、controller-manager、scheduler 与 DCGM 端点属于运营方
  组件，YCE 只做只读发现，不调整其监听、证书或既有调用关系；这些存量抓取路径不在本轮受管链路验收范围内。

## 出站与重定向

- Server 出站只允许 HTTPS。模型、指标、Helm 仓库和 Agent 注册都在配置校验阶段拒绝 `http://`。
- 带凭据的客户端不跟随重定向；Helm 仓库允许同协议重定向，但拒绝 `https` 降级到 `http`。
- 模型客户端可选配置部署方已有的稳定 HTTPS CONNECT 代理（`aiops.model_proxy_url` /
  `YCE_AIOPS_MODEL_PROXY_URL` / Helm `server.modelProxyURL`）。只接受 `https://` origin，拒绝 URL 内凭据、
  路径、查询和锚点；TLS 最低 1.2，验证代理和目标两侧证书链与主机名。显式代理只作用于模型客户端，不改变
  数据库、指标、Helm 仓库和 Agent 注册等其他 HTTP 客户端；空值保持原有直连/环境代理行为。配置代理后失败
  （代理拒绝、不可达、证书错误等）必须失败关闭，不绕过策略回退直连，也不因 `NO_PROXY` 改变路由；禁止跳转、
  超时边界和错误脱敏沿用模型客户端原有约束。代理侧应只允许批准的模型 FQDN 与目标端口并拒绝其他目标；
  该功能不提供代理 URL 凭据，也不在 Server 内修改 NetworkPolicy 或自动信任新的私有根。
- 出站白名单由部署方防火墙或 NetworkPolicy 限制到实际数据库、指标存储、模型与仓库地址；Chart 没有“任意
  `5432`”或默认放通全部 `443` 的路径，外部 HTTPS 目的地必须显式声明 CIDR 与端口。模型直连遇到动态 DNS/CDN
  时使用部署方批准的稳定 CIDR、支持 FQDN 策略的 CNI，或 Helm 的 `networkPolicy.modelEgress` 动态域名出站；
  选择代理时只授权稳定代理 CIDR 与端口。
- 私有镜像仓库、模型端点和 Helm 仓库的 CA 分别管理，不能用一个“全局跳过校验”替代。模型代理也使用模型客户端
  的显式 CA bundle 校验其身份；只配置实际需要的 CA，不能自动加载任意私有根。

### 动态模型域名出站（Helm 可选）

`networkPolicy.modelEgress.enabled=true` 时：

- **批准边界。** 部署方只声明精确模型 FQDN 列表（`allowedHosts`，不支持通配符、URL、IP 或端口）与允许端口
  （`allowedPorts`，缺省 `[443]`）；只有平台当前保存的模型 BaseURL 的主机与有效端口同时命中批准列表时才会
  授权。切换 Console 中的模型地址到另一个已批准目标无需改 Helm；未批准主机或端口不会扩权，旧动态授权会被清空。
- **最小权限同步。** 与 Server 同 Pod 的独立容器 `yce-model-egress-sync` 使用随镜像构建的专用二进制。Pod
  设置 `automountServiceAccountToken: false`，只有同步容器挂载专用投射 ServiceAccount token（以及
  `kube-root-ca.crt`）；Server 容器没有 Kubernetes token、没有 Kubernetes RBAC，也不接触数据库权限之外的内容。
  同步容器只通过共享 `emptyDir` 原子读取 Server 发布的 `host`、`port`、`expires_at`，并原子写入只含目标与
  精确地址的同步确认 `status.json`，不读取 API Key、路径、查询参数或数据库。命名空间 Role 只对 Helm 预创建的
  单个专用 Egress `NetworkPolicy` 授予 `get`/`update`，没有 `create`/`delete`、其他策略、Secret、Pod 或
  集群级权限。动态模式要求单副本 Server，避免多个副本争抢同一目标文件和受管策略。
- **精确规则。** 同步容器校验策略归属注解、release/namespace、Pod 选择器仅选择本 release Server、策略类型为
  仅 Egress、无额外规则，并在 resourceVersion 冲突时重新读取；只替换该专用策略中的受管规则。规则目的地仅
  包含当前解析结果的精确 `/32` 或 `/128` 和当前目标 TCP 端口，不保留历史地址，不把端口批准列表与地址做组合
  扩大，也不修改 default-deny 和静态 `server-allow` 规则。控制面 API 出站只允许部署方显式声明的精确 `/32`
  或 `/128` 与端口配对（`apiServerEgressRules`，兼容旧式单端口 `apiServerEgressCIDRs`），每个地址与端口配对
  各成一条规则，避免 Service `443` 与 DNAT 后端 `26443` 等场景交叉扩权；不允许宽网段。
- **DNS 与失败边界。** 定期有界重解析（多 A/AAAA、去重、排序、数量上限、超时、退避、串行且可取消），
  过滤本地回环、链路本地、云元数据、组播、未指定、文档/基准和内部保留等默认禁止地址。私网模型或 OrbStack
  Fake-IP 只在部署方显式给出有限 `allowedPrivateCIDRs` 时允许这些地址成为精确规则；许可范围本身不会写成
  NetworkPolicy 规则，也不会覆盖回环/链路本地/元数据等硬禁止地址。目标清空、过期、未批准或切换到其他目标会
  及时清理旧规则；DNS 失败不新增授权，旧结果最多保留 `maxStale`，随后撤销；解析超过 `maxAddresses` 时拒绝
  整次结果。共享目标带有效期，Server 定期刷新且失败不延长旧有效期。同步确认 `status.json` 也带有限有效期
  （30 秒），Server 拒绝零时间、未来或过期确认；同步器正常运行时每 10 秒刷新确认而不写未变化策略，策略校验
  失败/撤销/停机时不刷新旧时间，确认过期后失败关闭，恢复后重新应用并确认。
- **互斥与路由一致。** `modelEgress` 与显式 `server.modelProxyURL` 在 Helm 和 Server 配置校验中互斥。动态
  直连模式下 Server 会禁用环境 `HTTPS_PROXY`/`HTTP_PROXY` 代理发现，模型 Probe 与 Complete 使用同一客户端；
  两者在实际请求前都验证部署允许的精确主机与端口，用同一套保留地址规则过滤当前 DNS 解析，并在有界可取消的
  `syncWaitTimeout` 内等待同步器确认，只向“当前有效解析结果 ∩ 同步确认地址”拨号，实际拨号前再次检查确认未
  过期，按 IP 字面量连接防止二次解析，禁用连接复用避免 DNS 轮换或撤销后复用旧连接。未批准主机/端口（即使与
  已批准目标共享 IP）、保留地址、零/未来/过期确认、同步超时/取消和 DNS 失败均失败关闭且不发送或重放推理请求；
  TLS 严格校验、禁止重定向等既有约束保持不变。
- **硬性边界与可观测性。** Kubernetes NetworkPolicy 仍由集群 CNI 执行；策略异常、API 断连或同步容器停机时
  同步器无法写入新授权或撤销旧授权，已持久化的最后一条策略继续按 CNI 生效，直到恢复后重新收敛。Server
  停止或目标过期时，若同步器与 API 可达，会在有效期和轮询窗口内撤销动态规则；同步器本身停机则可能保留最后一次
  规则，但其同步确认在 30 秒有效期后失效，Server 侧动态请求会失败关闭而不会继续按旧确认拨号。同步器以结构化
  日志记录退出、解析失败、过滤、策略更新、冲突、恢复和过期撤销，不记录凭据或 BaseURL
  路径。Chart 启用动态模式但 `networkPolicy.enabled=false`、`server.replicaCount` 不为 1、缺少精确 API 地址
  配对、地址/端口/主机/CIDR 非法、配对与旧字段冲突、与代理冲突或类型错误时直接渲染失败；旧 release 的
  `--reuse-values` 缺少新键时按关闭处理，保留原有 default-deny 与静态 CIDR 行为。

## 边界监测与证书

- 边界入侵检测、WAF、漏洞扫描优先复用组织已有设施；YCE 不自行建设 IDS/WAF 平台。
- 入口代理记录 TLS 握手失败、证书名称错误、来源地址和请求关联 ID；日志不得包含 Token、Cookie 或私钥。
- HTTPS 健康探针只证明进程存活，不能证明客户端信任链有效。链路验收必须用校验 CA 和 SAN 的独立客户端完成。
- 证书轮换先发布新信任链，再替换叶证书，重连长连接，最后撤销旧链。Server 在下一次握手读取新证书；替换失败
  时继续使用上一对有效证书并记录失败。泄露时撤销身份并强制断连。
- 审计记录发起者、来源、目标作用域、操作、结果和关联 ID；审计不可用时按部署策略拒绝关键写操作。相关网络日志
  按适用法规留存不少于六个月。

### 开发 PKI 的严格校验

`hack/generate-dev-tls.sh` 生成的开发 CA 与叶证书必须能被严格客户端接受，而不是只在本机浏览器里“看起来能用”：

- 根证书写入 critical `basicConstraints=CA:TRUE`、critical `keyUsage=keyCertSign,cRLSign` 和
  `subjectKeyIdentifier`；
- 每张叶证书写入 critical `basicConstraints=CA:FALSE`、critical
  `keyUsage=digitalSignature,keyEncipherment`、`extendedKeyUsage=serverAuth`、`subjectAltName`、
  `subjectKeyIdentifier`，以及由根证书 Subject Key Identifier 推出的 `authorityKeyIdentifier`；
- SAN 保留 `localhost`、`127.0.0.1` 和调用方追加的 DNS 或 IP；
- CA 签名密钥只写在 `private/`（目录 `0700`、私钥 `0600`），不进入 `server/`、`database/`、`metrics/`，也不
  挂载进任何容器。

回归入口 `hack/generate-dev-tls.test.sh` 对全部叶证书执行 `openssl verify -x509_strict`，并验证正确与错误
CA、正确与错误 SAN、Python 3.14 默认校验、私钥权限和重复生成拒绝；本机存在 `alpine/openssl` 时还会用容器
OpenSSL 再执行一次严格校验。当前在 OpenSSL 4.0.3、Python 3.14.7 与容器 OpenSSL 3.5.10 上通过。该脚本只用于
开发信任材料，不替代生产 CA 的签发、审批和审计。

一体镜像的 `build/server/server-all-entrypoint.sh` 在首次启动时用同一组扩展签发 `/data/tls` 下的 CA 与
`http`、`pod-access`、`database`、`metrics` 四张叶证书，并把 CA 公钥复制为对应的信任副本；签发后删除 CA 私钥，
重启只复用已有材料，不重新生成信任根。回归入口 `build/server/server-all-entrypoint.test.sh` 从该入口提取
`prepare_tls()` 并在私有临时目录执行，验证首次生成、重启复用、`openssl verify -x509_strict`、SAN 匹配、错误 CA
拒绝、Python 默认校验与私钥权限；本机存在 `alpine/openssl` 时再用容器 OpenSSL 复核。该入口只用于开发与测试形态。

## 验收清单

- 明文 HTTP 访问 Console、API、SSE、WSS、Pod Access 和 Agent 注册均被拒绝。
- 错误 CA、错误 SAN、过期证书和降级重定向均中断连接，错误信息不含秘密。
- 数据库以 `sslmode=disable` 或 `require` 启动时 Server 失败关闭。
- 指标写入与查询在私有 CA 下成功，换成无关 CA 失败。
- 模型出站：在 Server 所在网络空间核对多 A/AAAA 解析结果、端口与 CIDR、证书 SAN/CA，并区分 HTTP 状态与
  协议错误；直连和显式 HTTPS CONNECT 代理路径的 Probe 与流式 Complete 均使用同一套客户端配置。代理拒绝或
  证书错误不得回退直连；只授权代理稳定 CIDR 与端口，不扩大为全网段或默认开放端口。隔离验收入口为
  `hack/check-aimodel-egress.sh`（本地临时证书与回环 HTTPS 服务，完全离线），覆盖两套部署参数、直连/代理、
  代理后上游地址变化、私有 CA 正反例、代理拒绝不回退、真实 Probe/Complete 流式路径、动态域名出站的 Helm
  渲染/RBAC/隔离/无效配置拒绝/旧版兼容、API 地址端口配对正反例与单副本限制，以及 DNS 多地址轮换、清空/超时/
  失败恢复、敏感地址拒绝和策略归属/冲突/无变化不写入、同 IP 不同域名/端口、DNS 轮换撤销与连接复用、保存后
  立即测试同步等待、同步确认零/未来/过期拒绝与恢复、同步器停止/失败/长周期刷新且不重写策略、过期拨号拒绝、
  失败关闭与恢复；该本地结果不代表跨主机或真实集群验证。
- 动态模型域名出站的真实 Kubernetes 隔离验收入口由 `hack/aimodel-egress-k8s-acceptance.sh` 提供，需由独立
  环境显式运行；无集群预检与失败路径回归分别为该脚本 `--preflight` 和
  `hack/aimodel-egress-k8s-acceptance.test.sh`，含显式 `main.go` 编译路径、临时数据库 Secret 与非 root 入口、
  所有写请求 CSRF 头、HTTP 失败脱敏且无二次异常、严格 TLS 的 CNI 正反探针分类。本地模拟和渲染检查通过不等于
  真实集群、其他 CNI 或生产部署已验证。
- Agent 以 HTTPS 引导、QUIC/mTLS 建连；撤销身份后连接被拒绝。
- 受管采集链路中 kube-state-metrics 与 node-exporter 以 HTTPS 提供服务，TLS 低于 1.2 的握手被拒绝；采集端
  换成无关 CA、错误 SAN 或过期证书时抓取失败，错误信息不含秘密。
- 未预置 `yce-kubelet-serving-ca` 或其中的 CA 无法解析时，kubelet 相关 Job 不生成且来源被标记为不可用，
  不会以跳过校验的方式继续采集。
- NetworkPolicy 下未声明的端口不可达；数据库与指标存储不能直连外网。
- 认证后的 Pod Access 与 Pod WSS 终端在隔离 OrbStack 集群中通过真实注册、QUIC/mTLS 和最小权限 Agent
  验证：受信 HTTPS 登录，Pod Access 取回专用测试 Pod 的实际响应，WSS 终端收发无害标记并正常断开；
  未认证、无绑定、Agent 保护 Namespace、跨 Origin 和会话绑定不匹配均被拒绝；撤权使打开的终端以
  `AccessRevoked` 退出，激活过期返回 410；审计记录操作、目标与结果，不包含终端正文或 Pod 响应。验收入口为
  `hack/pod-access-wss-acceptance.sh` 与 `pkg/server/httpapi/pod_access_wss_acceptance_test.go`。

受管链路的 kubelet 与 kube-state-metrics 抓取已在独立临时 kind 集群上以真实组件验证：可信 CA 与匹配 SAN
时抓取成功，错误 CA 或错误 SAN 只让该来源失败，未预置 kubelet CA 时不生成 Job；Chart 的 NetworkPolicy
在同一环境完成默认拒绝、声明端口、数据库 CIDR 与内置指标存储的真实允许/拒绝验证。认证后的 Pod Access 与
WSS 终端在单节点 OrbStack 集群上以真实 Server、IvorySQL、Agent、QUIC/mTLS 和专用 Pod 验证了 25 项检查。
这些结果只说明该实现在受控测试环境中成立，不构成对生产集群、其他 CNI、反向代理、生产 CA、多副本 Server、
运营方存量抓取或瀚高数据库的认证。
