# 部署指南

云策 YCE Server 是单个 Go 二进制，内置 Console 静态资源，依赖一个 PostgreSQL 兼容数据库、一个持久目录，以及启用
多集群指标时的 VictoriaMetrics。开发和测试使用 IvorySQL；预生产和生产使用瀚高数据库管理系统 V9.0。仓库不再
部署原生 PostgreSQL 数据库产品，只保留 PostgreSQL 兼容协议、Go 驱动和通用 SQL。

## 选择部署方式

| 方式 | 适用场景 | 数据库 | 指标存储 |
| --- | --- | --- | --- |
| [Docker 一体镜像](#方式一-docker-一体镜像) | 快速体验、开发测试 | 镜像内置 IvorySQL（仅开发测试） | 镜像内置 |
| [Docker Compose](#方式二-docker-compose) | 单机开发测试，分开升级各组件 | Compose 内的 IvorySQL | Compose 内的容器 |
| [Helm](#方式三-helm) | 部署到 Kubernetes | 必须由部署方提供 IvorySQL 或瀚高 V9.0 | Chart 内的 StatefulSet |

三种方式都不部署原生 PostgreSQL 数据库产品。Helm Chart 不创建数据库，`database.url` 或
`database.existingSecret` 必须显式指向目标数据库；一体镜像和 Compose 内置的 IvorySQL 用于开发和测试，不作为
生产数据库。要接已有的 VictoriaMetrics，见[配置参考](#配置参考)。

启动之后的使用过程相同：打开 Console，创建全局管理员，然后[接入第一个集群](#接入第一个集群)。

## 端口、镜像与持久化

| 端口 | 协议 | 用途 |
| --- | --- | --- |
| `8080` | TCP | Console、HTTPS API、SSE/WSS 和 Agent 一次性注册接口 |
| `8081` | TCP | Pod Access 独立 Origin，使用 Pod 临时访问时需要 |
| `8443` | UDP | Agent QUIC/mTLS 长连接，接入集群时需要 |

`8443` 是 UDP。安全组、负载均衡和 `docker run -p` 都要显式按 UDP 放通，否则 Agent 能完成 HTTPS 注册但建不起长连接。

| 镜像用途 | 内容 |
| --- | --- |
| Server 镜像 | 仅 Server，必须通过 `server.image.repository`（Helm）或 `YCE_SERVER_IMAGE`（Compose）提供 |
| Server 一体镜像 | 可选的 Server + IvorySQL + 指标存储一体镜像，仅用于开发和测试，由部署方自行构建 |
| Agent / Cluster Terminal 镜像 | 由集群安装清单和集群终端引用，必须通过 `server.workloadImages.agent`（Helm）或 `YCE_WORKLOAD_IMAGES_AGENT`（Compose）提供 |

仓库不内置公共镜像仓库地址，也不会回退到 GitHub 托管的默认镜像。安装前先把上述镜像放到部署方可拉取的仓库，并
用下文的参数显式指定。Chart 缺少 Server、Agent/终端镜像或数据库连接时渲染失败；Server 缺少 Agent/终端镜像、
数据库又仍保留历史默认行时启动失败，并直接指出 `workload_images.agent` 或 `YCE_WORKLOAD_IMAGES_AGENT`。

Helm Chart 在仓库的 `deploy/chart`，也可以由部署方发布到自己的 Chart 仓库。下文以本地路径安装，使用其他 Chart
仓库时替换命令中的路径即可。

持久化目录有三个：`/data` 保存 Server Managed PKI，所有方式都需要；一体镜像中的
`/var/local/ivorysql/ivorysql-5/data` 保存开发测试数据库；`/var/lib/victoria-metrics` 保存一体镜像中的指标样本。
`/data` 丢失但数据库仍有 PKI 状态时，Server 会失败关闭而不是重新签发 CA，因此升级和重建容器时必须保留该卷。

## 方式一 Docker 一体镜像

```bash
docker run -d --name yce \
  -p 8080:8080 \
  -p 8081:8081 \
  -p 8443:8443/udp \
  -v yce-data:/data \
  -v yce-database-data:/var/local/ivorysql/ivorysql-5/data \
  -v yce-metrics-data:/var/lib/victoria-metrics \
  -e YCE_WORKLOAD_IMAGES_AGENT='<your-registry>/yce-agent:<tag>' \
  <your-registry>/yce-server-all:<tag>
```

把两个镜像地址换成本部署已构建或已同步的引用。`YCE_WORKLOAD_IMAGES_AGENT` 是 Agent 与集群终端共用的镜像；
本机 OrbStack 构建时可以直接使用本地标签，例如 Server 用 `yce-server-all:local`、Agent/终端用 `yce-agent:local`。

容器内依次启动 IvorySQL、VictoriaMetrics 和 YCE Server，任何一个退出都会结束整个容器。`postgres://` 在这里是
PostgreSQL 兼容协议 URL 的前缀，不代表部署了原生 PostgreSQL 数据库产品。首次启动会在 `/data/tls` 生成私有 CA
和各监听证书，数据库与指标存储也改为 TLS；浏览器需要信任 `/data/tls/ca.crt` 后访问
`https://127.0.0.1:8080`。该 CA 仅用于开发测试。

容器内的 IvorySQL 使用 `IVORYSQL_DB`、`IVORYSQL_USER` 与 `IVORYSQL_PASSWORD`。不提供密码时，脚本在首次启动
生成随机密码并保存到 `/data/ivorysql-password`，再用它构造 `YCE_DATABASE_URL`；后续重启复用同一密码，所以
`/data` 必须与数据库数据卷一起保留和备份。要使用自定义凭据，同时提供 `IVORYSQL_PASSWORD` 和完整的
`YCE_DATABASE_URL`，并让密码符合 URL 规则；只提供 URL 时脚本会尝试复用其中的密码。

数据库的 `5432` 和 IvorySQL 的 `1521` 都不发布，启动脚本同时把两个监听地址固定为 `127.0.0.1`，因此即使容器被
接入共享容器网络，其他容器也无法访问内置数据库。不要把 `-p 5432:5432` 加回来；需要在多个容器间共享数据库时，
改用 Compose 或 Helm 对接独立数据库。

指标存储是单节点 VictoriaMetrics，只监听容器内的 `127.0.0.1:8428`。可调整项：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `YCE_OBSERVABILITY_METRICS_ENABLED` | `true` | 设为 `false` 时不启动指标存储，Server 也不向 Agent 提供摄取能力 |
| `YCE_METRICS_RETENTION_PERIOD` | `1` | 保留期，不带单位时以月计；也接受 `1d`、`12w`、`1y` |
| `YCE_METRICS_STORAGE_DATA_PATH` | `/var/lib/victoria-metrics` | 样本存放目录 |
| `YCE_METRICS_LISTEN_ADDRESS` | `127.0.0.1:8428` | 改为 `0.0.0.0:8428` 并发布端口后可用 Grafana 等直接查询。该端点使用 HTTPS 但没有认证 |

查看启动日志：`docker logs -f yce`。

## 方式二 Docker Compose

Compose 文件位于 `deploy/docker/`，Server、IvorySQL 与指标存储是三个独立容器：

```bash
./hack/generate-dev-tls.sh deploy/docker/tls
cd deploy/docker
cp .env.example .env
# 设置 YCE_DATABASE_PASSWORD；同时把 YCE_SERVER_IMAGE 与
# YCE_WORKLOAD_IMAGES_AGENT 填成本部署可拉取的镜像引用
docker compose up -d
```

`deploy/docker/tls` 保存开发 CA 与各监听证书，已被 `.gitignore` 和 `.dockerignore` 忽略。脚本按用途拆分
`server/`、`database/`、`metrics/` 三个子目录，Compose 每个容器只挂载自己需要的子目录；CA 签名密钥在
`private/`，不进入任何容器或镜像构建上下文。生产环境必须换成企业 CA 签发、SAN 覆盖实际访问名称的证书。

`YCE_SERVER_IMAGE` 与 `YCE_WORKLOAD_IMAGES_AGENT` 必填，为空时 `docker compose` 直接报错并指出变量名。`.env`
还可覆盖宿主机端口、Pod Access 外部地址、Agent 默认接入端点、指标存储以及可选的模型私有 CA 与模型出站代理
`YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE`、`YCE_AIOPS_MODEL_PROXY_URL`，取值见 `.env.example`。模型私有 CA 文件可放在
`deploy/docker/tls/server/model-ca.crt`，该目录只读挂载到容器 `/data/tls`；未配置时保持空值。多集群指标默认
启用；IvorySQL 只绑定宿主机回环地址，指标存储不发布到宿主机。Compose 中的数据库仅用于开发和测试。

与一体镜像不同，Compose 的 Server 和数据库是两个容器，Server 通过内部 `data` 网络上的 `database:5432` 以
`sslmode=verify-full` 连接数据库。数据库与指标存储只在 `data` 网络和宿主机回环地址可见，`data` 网络不能访问
外网；只有 Server 同时接入用户网络。一体镜像的回环限制只适用于同容器内的数据库，不能照搬到 Compose。

`docker compose logs -f server` 查看日志，`docker compose down` 停止服务且不删除数据卷。

仓库的数据库集成测试需要一个校验身份的 TLS 连接。`hack/start-tls-test-database.sh` 会构建一个带临时证书的
一次性 IvorySQL 容器，随机映射回环端口，并输出 `YCE_TEST_DATABASE_URL`；CI 与本地都使用同一脚本：

```bash
eval "$(./hack/start-tls-test-database.sh)"
go test ./pkg/server/...
./hack/start-tls-test-database.sh --stop
```

## 方式三 Helm

Helm Chart 不部署数据库。先在目标环境准备 IvorySQL（开发测试）或瀚高数据库管理系统 V9.0（预生产、生产），创建
独立空库和账号，并把完整连接串放进 Secret：

```bash
kubectl create namespace yce-system   # 已存在时跳过
kubectl -n yce-system create secret generic yce-database \
  --from-literal=url='postgres://yce:<password>@highgo.example.internal:5432/yce?sslmode=verify-full&sslrootcert=/data/tls/database-ca.crt'

# Console/API、Pod Access 和私有 CA。键名固定为 http.crt/http.key、
# pod-access.crt/pod-access.key、database-ca.crt、metrics-ca.crt（可选
# model-ca.crt）。证书必须覆盖实际访问名称。
kubectl -n yce-system create secret generic yce-server-tls \
  --from-file=http.crt=./tls/server/http.crt \
  --from-file=http.key=./tls/server/http.key \
  --from-file=pod-access.crt=./tls/server/pod-access.crt \
  --from-file=pod-access.key=./tls/server/pod-access.key \
  --from-file=http-ca.crt=./tls/server/http-ca.crt \
  --from-file=database-ca.crt=./tls/server/database-ca.crt \
  --from-file=metrics-ca.crt=./tls/server/metrics-ca.crt

# Chart 自带指标存储时需要，证书 SAN 必须覆盖其 Service DNS。
kubectl -n yce-system create secret tls yce-metrics-tls \
  --cert=./tls/metrics/metrics.crt --key=./tls/metrics/metrics.key

helm upgrade --install yce deploy/chart \
  --namespace yce-system \
  --create-namespace \
  --set server.image.repository='<your-registry>/yce-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/yce-agent:<tag>' \
  --set server.tls.existingSecret=yce-server-tls \
  --set server.tls.registrationCA=true \
  --set metrics.tls.existingSecret=yce-metrics-tls \
  --set networkPolicy.databaseEgressCIDRs='{10.0.0.0/8}' \
  --set database.existingSecret=yce-database
```

也可以直接使用 `--set database.url=...`，但凭据会留在 shell 历史和 Helm release 中，只建议在隔离测试环境使用。
Chart 负责 Server、指标存储、监听端口与持久化；`server.image.repository`、`server.workloadImages.agent`、
`database.url`（或 `database.existingSecret`）与 `networkPolicy.databaseEgressCIDRs` 必填，缺一时渲染直接
失败，不会使用公共仓库默认镜像或内置数据库。数据库连接须使用校验服务身份的 TLS；具体 CA 与连接参数按数据库
产品提供的方式配置。NetworkPolicy 默认拒绝全部入口与出口，只放通 DNS、声明的数据库 CIDR 和 Chart 自带指标
存储；外部模型、Helm 仓库或外部指标存储需要把 CIDR 与端口加入 `networkPolicy.externalEgressCIDRs` 与
`externalEgressPorts`。使用私有 CA 的注册入口时设置 `server.tls.registrationCA=true`。

`externalEgressCIDRs` 只接受 CIDR，不能填写域名。把模型域名当前解析地址收缩为单个 `/32` 时，DNS 轮换、负载均衡
或 CDN 地址变化都可能让实际解析结果漂移到白名单之外；即使 DNS 能解析成功，Server Pod 内仍可能无法建立 TCP
连接。部署方可选择批准固定出口范围、支持 FQDN 策略的 CNI、下文所述 Helm 可选动态模型域名出站，或部署方已有
稳定 HTTPS CONNECT 代理；启用动态模式时 Chart 只通过专用最小权限同步容器更新它自己预创建的独立策略，不会让
Server 业务进程访问 Kubernetes API，也不会修改 default-deny 或静态规则。排查模型测试连接时，分别核对当前解析
结果是否仍落在已放行 CIDR 内（或动态策略的精确地址）、对应端口是否放行、目标服务是否在监听，以及私有 CA 与
证书主机名是否匹配。测试连接会在可识别时区分连接被拒绝、DNS 解析失败和证书校验失败；单次连接被拒绝或超时
只能说明该次建连未成功，不能直接断言为 NetworkPolicy 或证书问题。调整白名单后应在线重测确认。

默认 Service 类型是 `ClusterIP`，本机验证可以直接端口转发：

```bash
kubectl -n yce-system port-forward service/yce-server 8080:8080 8081:8081
```

两项 Agent 地址均留空时，Chart 使用当前 release 的 Server Service FQDN 作为平台默认端点，只对 Server 所在集群
有效。要接入其他集群，需要把 Server 暴露到集群外，并配套提供目标集群可达的入口。下面的 `--reuse-values` 增量
升级示例仅适用于已经按上一节完整参数安装过的 release；首次安装必须使用包含镜像、TLS、数据库与
`networkPolicy.databaseEgressCIDRs` 的完整命令，并把这里的入口参数一并传入，不能只执行以下增量参数：

```bash
helm upgrade yce deploy/chart \
  --namespace yce-system \
  --reuse-values \
  --set server.image.repository='<your-registry>/yce-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/yce-agent:<tag>' \
  --set database.existingSecret=yce-database \
  --set server.service.type=LoadBalancer \
  --set server.agentInstall.publicHTTPURL=https://yce.example.com:8080 \
  --set server.agentInstall.publicQUICAddress=yce.example.com:8443 \
  --set server.podAccessExternalURL=https://pod-access.example.com:8081
```

两项 Agent 地址必须同时提供，只配置其中一项时 Chart 渲染会直接失败。Ingress 控制器通常只处理 TCP/HTTP，UDP
`8443` 需要通过 `LoadBalancer`、`NodePort` 或四层入口单独暴露。其余接入端点和安装默认值在 Console 的
「平台配置」中管理，不需要重新部署。

## 模型出站：直连、动态域名与可选稳定代理

模型请求只由 Server 发起。排查与部署前要先区分域名解析变化和网络策略未放通：Helm Chart 默认下发 default-deny
`NetworkPolicy`，`networkPolicy.externalEgressCIDRs` 只能写 CIDR，不能写域名；Server 业务进程不会访问
Kubernetes API，也不会把一次 DNS 解析结果固化。可跨主机复用的做法由部署方按自身网络条件选择：

1. **直连并批准稳定范围**：模型目标地址属于部署方能够维护的固定网段时，把该 CIDR 与端口（通常 TCP `443`）加入
   `networkPolicy.externalEgressCIDRs` 与 `externalEgressPorts`。不要填写 `0.0.0.0/0` 或 `::/0`，也不要把 `443`
   默认放开给任意目的。若目标使用非 `443` 端口，只放通该实际端口。多 A/AAAA、CDN 或负载均衡地址会变化时，必须
   重新核对外部解析结果与白名单，或改用下面的动态域名出站。
2. **Helm 动态模型域名出站（可选，默认关闭）**：部署方只批准精确模型 FQDN 与允许端口，不需要预先知道模型 IP；
   Server 保存的 BaseURL 发生变化后自动收敛，切换已批准目标无需改 Helm。详见本节末尾。
3. **部署方已有支持 FQDN 策略的 CNI**：由部署方在 CNI 层按批准的模型域名配置出口策略。Chart 仍保留
   default-deny 和已有的 CIDR 规则，不假设所有 CNI 都支持 FQDN；CNI 策略本身不在本仓库中实现。
4. **部署方已有稳定 HTTPS CONNECT 代理（可选，不默认新增组件）**：如果部署方已经提供稳定的出站代理，可只让模型
   客户端经该代理访问目标；显式代理与动态模型域名出站互斥，不能同时启用。代理配置为：
   - YAML：`aiops.model_proxy_url: https://proxy.example.internal:3128`（空值保持原有直连/环境代理行为）；
   - Helm：`server.modelProxyURL`；
   - Compose：`YCE_AIOPS_MODEL_PROXY_URL`。

   代理 URL 必须是 `https://` origin，不能携带用户名密码、路径、查询参数或锚点；TLS 最低 1.2，代理证书和模型目标
   证书都会校验主机名与信任链。显式配置后模型客户端只走该代理，不会因为代理拒绝、不可达或配置错误而回退直连，
   也不会受 `NO_PROXY`/`HTTPS_PROXY` 影响；禁止重定向、超时和错误脱敏沿用原有模型客户端。该配置只作用于模型
   客户端，不改变数据库、指标存储、Helm 仓库和 Agent 注册等其他 HTTP 客户端路由。代理侧只应允许模型所需的域名
   （以及允许的端口，通常 `443`）并拒绝其他 CONNECT 目标；本设计不在 URL 中接受代理凭据，代理侧可使用部署方已有
   的网络准入或地址限制。代理不需要也不应解密模型 TLS 隧道。

   私有 CA 通过 `aiops.model_ca_certificate_file`（环境变量
   `YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE`）显式提供，不会自动信任任意私有根。若代理和目标分别使用不同的私有
   CA，把两张 CA 证书合并到同一个 PEM 文件即可，代理与目标共用这份信任 bundle。Helm 将键 `model-ca.crt` 放入
   `server.tls.existingSecret` 并设置 `server.tls.modelCA=true`，Chart 会挂载该 Secret 到 `/data/tls`；Compose 把
   文件放到 `deploy/docker/tls/server/model-ca.crt` 并设置
   `YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE=/data/tls/model-ca.crt`。

Helm 增量配置示例仅适用于已按上方完整参数安装、且当前没有 Helm 仓库、外部指标存储等其他外部出站规则的 release；
首次安装必须把 `server.modelProxyURL`、`server.tls.modelCA` 与出口 CIDR/端口并入上方完整安装命令，不能只执行
本示例。这里只授权代理的稳定 CIDR 和代理端口；若还需要直连，按第 1 条另行精确授权：

```bash
helm upgrade yce deploy/chart \
  --namespace yce-system \
  --reuse-values \
  --set server.modelProxyURL='https://proxy.example.internal:3128' \
  --set server.tls.modelCA=true \
  --set 'networkPolicy.externalEgressCIDRs={192.0.2.10/32}' \
  --set 'networkPolicy.externalEgressPorts={3128}'
```

`networkPolicy.externalEgressCIDRs` 与 `networkPolicy.externalEgressPorts` 是整个 release 的 Server 外部出站规则
共享的两个列表，Chart 会把每个 CIDR 与每个端口做笛卡尔组合，而不是按服务成对声明。直接替换这两个列表会影响共用
该规则的其他目的地：可能误删原有 Helm 仓库或外部指标存储等授权，也可能在保留旧 CIDR 又新增端口时扩大授权。已有
其他外部规则时，应把它们与代理所需的 CIDR、端口合并后一并传入，并在渲染结果中核对生成的全部 CIDR × 端口组合
仅覆盖预期目的地；不要用宽网段或无关端口兜底。代理在 NetworkPolicy 中只应暴露其实际地址 CIDR 与实际监听端口；
`externalEgressPorts` 不再包含 `443`（除非另有明确需要），也不应添加宽网段。Compose 对应 `.env`：

```dotenv
YCE_AIOPS_MODEL_PROXY_URL=https://proxy.example.internal:3128
YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE=/data/tls/model-ca.crt
```

Compose 的 `data` 网络仍是 `internal`，只有 Server 接入 `user` 网络；Compose 不会自动创建代理或扩大宿主机防火墙，
出口白名单仍需部署方在防火墙/安全组按代理的稳定 CIDR 与端口实施。若部署策略要求所有出站都经代理，当前配置只
覆盖模型客户端，数据库、指标与 Helm 等路径需要部署方按各自边界另行安排；不能让模型代理配置去改其他客户端。
如果部署方禁止部署代理，则使用批准固定 CIDR 或支持 FQDN 的 CNI；不能以扩大为全网段作为替代。

### 动态模型域名出站（Helm 可选）

默认关闭。启用时，无需预先知道模型解析 IP，只要部署方批准精确模型 FQDN 与端口：

| Values | 说明 |
| --- | --- |
| `networkPolicy.modelEgress.enabled` | 是否启用，默认 `false` |
| `networkPolicy.modelEgress.allowedHosts` | 批准的精确模型 FQDN 列表，不接受通配符、IP、URL、端口或路径；大小写会归一为小写 |
| `networkPolicy.modelEgress.allowedPorts` | 批准的目标 TCP 端口，缺省 `[443]`；运行时只开放当前 BaseURL 的有效端口 |
| `networkPolicy.modelEgress.allowedPrivateCIDRs` | 可选，仅用于确需私网模型或 OrbStack Fake-IP 时声明的有限范围；只决定解析地址是否有资格，不会把该范围写成规则，仍输出精确 `/32` 或 `/128`；拒绝 `0.0.0.0/0`、`::/0` 及回环、链路本地、元数据等范围 |
| `networkPolicy.modelEgress.apiServerEgressRules` | 推荐：精确 `{cidr, port}` 配对列表，`cidr` 必须是 `/32` 或 `/128`，`port` 为 1–65535；每个配对各生成一条独立规则，地址与端口不会跨条目组合；与 `apiServerEgressCIDRs` 互斥，也不能同时设置非默认 `apiServerEgressPort` |
| `networkPolicy.modelEgress.apiServerEgressCIDRs` | 兼容旧配置：本 Pod 可达的 Kubernetes API 精确 `/32` 或 `/128` 地址列表，统一使用 `apiServerEgressPort`；填写 Service ClusterIP 的 `/32`，若 CNI 在 DNAT 后执行 NetworkPolicy，还要加入实际 API 端点地址；不接受宽网段 |
| `networkPolicy.modelEgress.apiServerEgressPort` | 旧配置使用的单个控制面 API 端口，默认 `443`；仅与 `apiServerEgressCIDRs` 搭配 |
| `networkPolicy.modelEgress.resolveInterval` | DNS 重解析间隔，默认 `60s` |
| `networkPolicy.modelEgress.resolveTimeout` | 单次解析超时，默认 `5s` |
| `networkPolicy.modelEgress.maxStale` | DNS 失败后旧结果的有限保留上限，默认 `5m`，不得短于 `resolveInterval` |
| `networkPolicy.modelEgress.maxAddresses` | 单次允许的最大解析地址数，默认 `32`；超出时拒绝该次结果而不是任意截断 |
| `networkPolicy.modelEgress.syncWaitTimeout` | Server 在 Probe/Complete 发包前等待同步器确认当前目标与解析地址的有界上限，默认 `15s`，可取消；超时即失败关闭 |

动态模式要求 `server.replicaCount=1`；多副本会共享同一目标文件并争抢同一个受管 NetworkPolicy，Chart 会在
`replicaCount` 不等于 1 时直接渲染失败。

**首次安装示例**（把占位镜像、证书、数据库和网络参数替换为本部署值；模型域名只是占位）：

```bash
helm upgrade --install yce deploy/chart \
  --namespace yce-system --create-namespace \
  --set server.image.repository='<your-registry>/yce-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/yce-agent:<tag>' \
  --set server.tls.existingSecret=yce-server-tls \
  --set server.tls.registrationCA=true \
  --set server.tls.modelCA=true \
  --set database.existingSecret=yce-database \
  --set 'networkPolicy.databaseEgressCIDRs={198.51.100.0/24}' \
  --set networkPolicy.modelEgress.enabled=true \
  --set 'networkPolicy.modelEgress.allowedHosts={model.example.internal}' \
  --set 'networkPolicy.modelEgress.allowedPorts={443}' \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"198.51.100.10/32","port":443},{"cidr":"198.51.100.11/32","port":26443}]'
```

这里 `198.51.100.10/32` 与 `198.51.100.11/32` 只是文档占位：分别表示 `kubernetes` Service ClusterIP 的
Service 端口（示例 `443`）和实际 API 后端 EndpointSlice 地址的 DNAT 后端端口（示例 `26443`）。实际值从部署
集群只读取得：`kubectl -n default get service kubernetes -o yaml` 与
`kubectl -n default get endpointslice -l kubernetes.io/service-name=kubernetes -o yaml`，再写成精确 `/32` 或
IPv6 `/128` 配对。不要只在旧字段里把 Service 地址和 443 写在一起再另加一个 Endpoint 地址：`apiServerEgressCIDRs`
会与同一个 `apiServerEgressPort` 做组合，可能放通未使用的地址/端口组合。若 CNI 只在 DNAT 前或只在 DNAT 后
执行 NetworkPolicy，仍应保留与部署实际路径对应的配对；每个配对各是一条规则，不会交叉扩权。仍然兼容旧配置
`apiServerEgressCIDRs` + `apiServerEgressPort`；两种写法同时给出或配对规则与非默认旧端口同时给出会渲染失败。
如果模型位于私网或使用 OrbStack Fake-IP，再按实际地址范围增加有限 `allowedPrivateCIDRs`，例如
`--set 'networkPolicy.modelEgress.allowedPrivateCIDRs={198.18.0.0/15}'`；不要扩大到整个公网或包含回环/链路的范围。
启用动态模式会和 `server.modelProxyURL` 冲突，Chart 直接渲染失败；Server 也会关闭模型客户端对环境
`HTTP_PROXY`/`HTTPS_PROXY` 的自动采用，并限制单副本。

安装后 Chart 会创建同 Pod 的 `yce-model-egress-sync` 独立容器、专用 ServiceAccount/Role/RoleBinding（仅对
本 release 的 `yce-model-egress` NetworkPolicy 有 `get`/`update`），并预创建该独立 Egress 策略。Pod 关闭
默认 ServiceAccount 自动挂载，只有同步容器挂载专用投射 token；Server 容器没有 Kubernetes token/写权限。同步
容器只经共享 `emptyDir` 原子读取 Server 发布的当前 `host`、`port`、`expires_at`，并在同一目录原子写入只含
目标、精确地址和应用时间 `applied_at`、不含凭据的同步确认 `status.json`；它不接收 API Key、路径、查询参数或
数据库权限。Server 不把 `status.json` 当作授权来源，而只用于判断同步器已把当前目标与地址写入策略，并与
Server 当前解析结果取交集。同步确认有明确有限有效期（30 秒）：Server 在其最新生效前拒绝零时间、未来时间或
超过有效期的确认；运行中的同步器每 10 秒只刷新 `status.json` 的 `applied_at`，不会重写未变化的 NetworkPolicy，
因此正常的 `resolveInterval` 可以长于该有效期；策略校验失败、API 错误或撤销时不刷新旧确认，旧确认最多 30 秒
后失效，恢复后重新应用/确认。实际 TCP 拨号前还会再次检查本次确认是否已过期，过期即失败关闭。配置文件中的
模型 BaseURL 保存、清空或重启后，Server 会立即刷新共享目标；控制台禁用模型时仍可测试已保存端点，因此授权目标
不依赖启用开关。同步容器按批准列表验证目标，重解析多 A/AAAA 地址（去重、排序、限量、超时、退避、串行且可
取消），只把精确 `/32` 或 `/128` 与当前目标 TCP 端口写入专用策略，并清理旧地址；策略归属、选择器、策略类型或
resourceVersion 冲突不匹配时拒绝写入，未变化时不写；策略写入成功后才发布同步确认。DNS 失败不新增授权，旧结果
最多保留到 `maxStale` 后撤销；目标清空、过期、未批准或切换都会收敛。Kubernetes NetworkPolicy 是硬边界：API
断连或同步容器停机时无法写入新授权或撤销旧权限，最后持久化的策略仍按 CNI 生效，恢复后再收敛；同步器停机或
策略确认失败超过有效期后，Server 侧动态请求会失败关闭而不会继续使用旧确认；恢复后再收敛。Server 停止后共享
目标在有效期（约 30 秒）后过期，若同步器与 API 可达会在轮询窗口内撤销动态规则。

动态模式下的模型客户端（Probe 与 Complete 共用同一实现）在实际发包前都会再次验证部署批准的精确主机与端口，
用同样的保留地址规则过滤一次 DNS 解析结果，并在 `syncWaitTimeout` 内有界、可取消地等待同步器确认当前目标
与地址已经写入策略。实际 TCP 拨号只使用“本次当前有效解析结果 ∩ 同步确认地址”的交集，直接按 IP 字面量连接，
不允许二次 DNS 解析；端口与主机不匹配、保留/未授权地址、未批准主机、DNS 失败、解析为空、同步超时或取消都会在
发送请求前失败关闭，因此不会重放推理请求。动态模式禁用连接复用，每次请求建立新的严格 TLS 连接（最低 TLS 1.2、
校验证书链与主机名、禁止重定向），DNS 轮换或撤销后不会复用旧连接。

**从静态 `/32` 切换到动态域名**：先确认 `allowedHosts`/`allowedPorts`/`apiServerEgressRules`（或旧式
`apiServerEgressCIDRs`）正确且 `server.replicaCount=1`，再从
`networkPolicy.externalEgressCIDRs` 移除只供模型使用的旧 `/32`，并移除只供模型使用的 `externalEgressPorts`；
如果这些列表同时服务 Helm 仓库、外部指标存储等，保留它们需要的 CIDR/端口，只去掉模型条目。然后在完整 Helm 参数上
增加 `networkPolicy.modelEgress.*` 并升级；切换后无需维护模型 IP。若同时使用其他外部目的地，注意
`externalEgressCIDRs` 与 `externalEgressPorts` 仍是共享笛卡尔组合，不能保留无关组合扩大授权。

**回滚**：动态模式改为 `networkPolicy.modelEgress.enabled=false` 升级会移除同步容器、专用
ServiceAccount/Role/RoleBinding 和专用 NetworkPolicy，Server 配置不再启用目标发布；需要恢复原来的静态 `/32`
时，把模型实际地址重新加入 `externalEgressCIDRs` 与所需 `externalEgressPorts` 并升级。回滚到旧版 Chart 时
旧 release 没有 `networkPolicy.modelEgress` 键会按关闭处理，保持原有 default-deny 与静态 CIDR 行为。`helm
uninstall` 删除 release 资源，Pod 的共享 `emptyDir` 随 Pod 删除。

**DNS/策略排查**：

1. 查看同步容器结构化日志，区分目标未批准、目标过期、DNS 解析失败、敏感地址过滤、超出地址上限、策略缺失或
   API 冲突；日志不包含 API Key 或 BaseURL 路径：
   `kubectl -n yce-system logs deployment/yce-server -c yce-model-egress-sync`；
2. 查看专用策略是否只有当前精确地址与当前端口：
   `kubectl -n yce-system get networkpolicy yce-model-egress -o yaml`；
3. 在 Server 实际网络命名空间核对模型 FQDN 的多 A/AAAA、TTL 与端口，确认目标属于 `allowedHosts`、
   `allowedPorts`，私网/Fake-IP 地址落在明确声明的 `allowedPrivateCIDRs` 内，且不是回环、链路本地、元数据、
   组播或未指定地址；
4. 控制面出站检查 `apiServerEgressRules`（或旧式 `apiServerEgressCIDRs`）是否以独立配对覆盖实际 API Service
   地址/端口和 CNI DNAT 后的 EndpointSlice 地址/端口，并确认专用投射 token 存在、RoleBinding 指向的
   ServiceAccount 与 Pod 一致；OrbStack 等环境可能出现 Service `443` 而 EndpointSlice 后端为 `26443`，两者需
   各写一条配对规则而不能只写一个端口；
5. 若保存后立即测试失败，先看是否在 `syncWaitTimeout` 内同步确认 `status.json` 已更新且 `applied_at` 不为零、
   不晚于当前时间且未超过 30 秒有效期，同步容器日志是否提示 DNS 失败/策略冲突/API 不可达；同步器停机或持续失败
   时旧确认会在有效期后失效并按失败关闭处理，恢复后自动重新确认；Server 不会为补偿同步失败而重放推理请求；
6. 若启用了动态模式但策略未出现，确认 `networkPolicy.enabled=true`、Helm 渲染无报错、集群 CNI 支持
   NetworkPolicy；单次 Probe 失败不能单独断言为策略或证书问题，应按上文区分 DNS、连接被拒绝、超时和 TLS 错误；
7. 不要用 `0.0.0.0/0`、`::/0`、默认放开 443 或修改 default-deny/静态策略来绕过；先核对授权与日志。

**验证**：离线、无外网回归为 `./hack/check-aimodel-egress.sh`，包含本地临时证书下的真实 Probe/Complete、
同 IP 不同域名/端口/预留地址、DNS 轮换撤销与连接复用、保存后立即测试同步等待、同步确认零时间/未来/过期拒绝与
恢复、同步器停止/失败/撤销/长周期刷新且不重写未变化策略、过期拨号拒绝、失败关闭与恢复、动态策略渲染/
RBAC/隔离检查、API 地址端口配对正反例、单副本限制、无效配置拒绝、旧版兼容和 Go race 测试。验收脚本自身可在
无集群环境运行 `./hack/aimodel-egress-k8s-acceptance.sh --preflight`（TLS、数据库、模型模拟器显式 `main.go`
编译路径、实际 Chart 渲染与 EndpointSlice 配对）以及 `./hack/aimodel-egress-k8s-acceptance.test.sh`（重名失败
路径、清理身份校验、证据脱敏、临时数据库 Secret/非 root 入口、所有写请求 CSRF 头、HTTP 失败脱敏且无二次异常、
严格 TLS 的 CNI 正反探针分类与共享模拟器编译路径回归）；真实 Kubernetes 隔离验收入口为
`hack/aimodel-egress-k8s-acceptance.sh`，会显式使用同一 kube context 调用 Helm，自动发现 `kubernetes` Service
与 EndpointSlice 的地址/端口配对，且只清理本次成功创建并校验身份的对象，须由独立环境显式运行并准备本地镜像，
不能用本地模拟代替真实集群验收。

### 安装前后核对模型出站

所有网络核对都应在 **Server 实际网络环境** 中执行，并以 Server 实际使用的 DNS、路由、出口和 NetworkPolicy 为准，
不要把运维工作站上的解析或连接结果当成 Server Pod 的结果。仅在相同 Namespace 启动临时诊断 Pod 不一定命中 Server
的 `podSelector`（NetworkPolicy 按标签选择 Pod，而不是按 Namespace），其 DNS、路由或出口策略也可能不同；确需临时
诊断 Pod 时，应使其应用与 Server 相同的网络策略并落在同一网络环境，或直接在 Server Pod/共享其网络命名空间的环境
中核对，诊断 Pod 用完即删。命令中不要使用 `set -x`，不要把 API Key、Authorization 头、`.env` 内容或私钥写进
命令行、shell history、日志；下文占位域名、CIDR 和端口替换为部署方实际值。连通性测试通过 Console 的“测试连通性”
使用已保存凭证，不要在命令行回显密钥。

1. **解析结果核对**：在 Server 实际网络环境中连续多次查询模型域名（直连时）或代理域名（走代理时），例如
   `getent ahosts model.example.internal` 或 `dig +short A model.example.internal`、`dig +short AAAA model.example.internal`。
   记录多个 A/AAAA 记录、TTL 以及 CDN/负载均衡可能返回的变化或代理合成的地址。直连时比较每个实际使用的解析地址
   是否落在已批准 CIDR 内；走代理时 Server 只需解析并访问代理，模型域名由代理侧解析和限制，不要把代理侧看到的
   上游地址误当成 Server 的出口白名单。不要仅凭一次解析把一个 `/32` 当成永久解。
2. **端口与 CIDR 核对**：确认目标地址属于 `networkPolicy.externalEgressCIDRs` 且端口属于 `externalEgressPorts`
   （或部署方防火墙/CNI 的等价规则）；在 Server 实际网络环境测试 TCP 建连（如 `nc -vz <host> <port>` 或其他等价工具），
   并同时检查 Node/宿主防火墙、安全组和负载均衡。DNS 能解析不代表 TCP 放通；连接被拒绝、超时和 TLS 失败是不同
   的故障类别。
3. **TLS SAN/CA 核对**：使用部署方批准的 CA 文件（不要 `-k` 跳过校验）分别验证代理和模型目标的证书链与主机名：
   `openssl s_client -connect proxy.example.internal:3128 -servername proxy.example.internal -verify_hostname proxy.example.internal -CAfile proxy-ca.pem -verify_return_error </dev/null`。
   其中 `-servername` 只设置 TLS SNI，不校验证书主机名；示例中的 `-verify_hostname` 才会按实际连接主机名核对 SAN
   （直连目标同理），并保留 `-verify_return_error`。预期 `Verify return code: 0`，并核对证书 SAN 覆盖实际连接主机名
   且未过期；模型目标证书 SAN 必须覆盖 Console 中接入地址的主机名。私有 CA 文件必须存在于容器内的配置路径；走代理
   时代理 CA 与目标 CA 都应在模型 CA bundle 中。
4. **HTTP 状态与协议核对**：在不携带 API Key 的前提下，在 Server 实际网络环境核对到代理的 CONNECT 是否被允许以及与
   目标建立 HTTPS 后的状态，例如经代理请求模型接入地址并只看状态码；不要使用明文 HTTP，不要把密钥放入 URL 或
   命令行。无凭证请求得到的任何 HTTP 响应（包括 200）只说明该跳的传输与 HTTP 路径可达，不代表凭证有效或模型
   推理成功，不得当作推理已成功。按结果区分：CONNECT 返回 403/策略拒绝 = 代理域名/端口限制；TLS 校验失败 = CA/SAN
   或中间证书不匹配；HTTP 401/403 = TLS 与 HTTP 已到达目标但凭证或权限被拒；404 = 路径或模型名不存在；200 但
   返回 HTML/非预期 JSON/SSE = 接入地址前缀或所选 API 协议不匹配。`curl` 只用于核对传输和状态，不能替代 Console
   的“测试连通性”和实际流式推理。安装后在 Console 执行一次“测试连通性”（Probe），再发起一次最小 AIOps 对话
   验证流式 Complete；不得把 API Key 暴露在命令行或日志中。
5. **配置渲染核对**：安装前检查 Helm 渲染或 Compose 配置是否按预期传递而不打印秘密。Helm 可只查看相关模板，
   Compose `docker compose config` 会包含数据库密码等敏感值，应重定向到权限受限的临时文件、只查看目标字段并
   及时删除，不要把完整输出粘贴到工单或日志。确认 ConfigMap/Pod 中 `aiops.model_proxy_url` 与
   `aiops.model_ca_certificate_file` 与 values 一致，NetworkPolicy 仅放通所选 CIDR 与端口，且没有新增默认开放端口
   或代理组件。修改 DNS、代理、证书、CA 或白名单后都要按以上步骤重新核对；单次失败只能说明该次建连未成功。

## 接入第一个集群

打开 Console（默认 <https://127.0.0.1:8080>，需先信任部署 CA），首次进入时按引导设置全局管理员的用户名和密码。Server 不预置任何
默认账号，初始化只能成功执行一次。随后：

1. 「组织与资源」中创建 Tenant 和 Project：Cluster 必须属于某个 Project，权限也按这两层划分；
2. 「集群接入管理」中创建接入凭证，填写凭证名称（首次注册时作为集群初始名称）、选择接入端点、指定 Agent
   将要部署到的 Namespace；
3. 复制 `curl | kubectl apply` 命令，在目标集群执行，部署 Agent、Secret 与最小 RBAC；
4. 回到「集群接入管理」等待集群状态变为在线。

凭证一次性使用，15 分钟内有效，Token 明文只出现一次。Agent Namespace 在首次接入时固化到该 Cluster，重新接入
沿用已保存的值。

### 让 Agent 能连上 Server

Agent 先用 HTTPS 注册地址完成一次性注册，再用 QUIC 地址建立长连接。两个地址都来自创建凭证时选择的接入端点，
并写入该凭证的不可变快照，选错后只能重新创建凭证。注册地址不接受明文 HTTP。

数据库预置了两个端点预设：

| 预设 | HTTPS 注册地址 | QUIC 地址 | 适用场景 |
| --- | --- | --- | --- |
| 本机回环预览 | `https://127.0.0.1:8080` | `127.0.0.1:8443` | Agent 与 Server 在同一网络命名空间 |
| Docker Desktop / OrbStack | `https://host.docker.internal:8080` | `host.docker.internal:8443` | 本机 Docker Desktop / OrbStack 集群 |

接入其他主机或网络中的集群时，在「平台配置」的「端点」中新增一条：填写目标集群能访问到的 HTTPS 注册 URL 和
`host:port` 形式的 QUIC 地址；注册地址由私有 CA 签发证书时，一并提供注册 CA。保存后即可在创建凭证
时选择该端点，新端点的 QUIC Host 会自动进入 Server Listener 证书的 SAN，既有连接不受影响，也不需要重启。

连不上时按顺序排查：

- 目标集群能否访问该 HTTPS 注册地址（用部署 CA 校验 `curl` 它的 `/readyz`）；
- UDP `8443` 是否在安全组、防火墙和负载均衡上放通；
- QUIC 地址是否与凭证选中的端点一致——证书 SAN 按端点签发，改用其他地址会握手失败；
- Server 日志中是否有该 Cluster 的注册或握手记录；
- 若 Agent 反复报 `Agent credential rejected`，说明集群里残留了旧身份：删除
  `yce-agent-identity` Secret 后重新应用安装清单（删除集群后在同一 Namespace 重新接入时尤其常见）。

## 配置参考

YCE 的配置分两层：Server 启动前必须确定的引导配置，和启动后由全局管理员在 Console 中修改的平台配置。

### 引导配置

容器内置 `/etc/yce/yce-server.yaml`，负责数据库连接、三个监听地址、平台默认接入端点、Managed PKI 目录与证书
有效期，以及认证、超时、并发和资源上限。完整字段见仓库中的 `configs/yce-server.yaml`。

部署常用的几项可以直接用环境变量覆盖，环境变量优先于 YAML：

| 环境变量 | 对应配置 | 说明 |
| --- | --- | --- |
| `YCE_DATABASE_URL` | `database.url` | PostgreSQL 兼容协议的连接串，指向 IvorySQL 或瀚高 V9.0；凭据须按 URL 规则转义 |
| `YCE_CONSOLE_DIRECTORY` | `http.console_directory` | Console 静态资源目录，镜像已设置 |
| `YCE_POD_ACCESS_EXTERNAL_URL` | `pod_access.external_url` | 浏览器访问 Pod Access 的外部地址 |
| `YCE_AGENT_INSTALL_PUBLIC_HTTP_URL` | `agent_install.public_http_url` | 平台默认端点的 HTTPS 注册地址（字段名为历史兼容保留） |
| `YCE_AGENT_INSTALL_PUBLIC_QUIC_ADDRESS` | `agent_install.public_quic_address` | 平台默认端点的 QUIC 地址 |
| `YCE_WORKLOAD_IMAGES_AGENT` | `workload_images.agent` | Agent 与集群终端共用镜像；新装和仍保留历史默认行的升级库需要它 |
| `YCE_OBSERVABILITY_METRICS_ENABLED` | `observability.metrics.enabled` | 是否启用多集群指标，布尔值 |
| `YCE_OBSERVABILITY_METRICS_STORAGE_WRITE_URL` | `observability.metrics.storage_write_url` | 指标存储的 remote write 端点 |
| `YCE_OBSERVABILITY_METRICS_STORAGE_QUERY_URL` | `observability.metrics.storage_query_url` | 指标存储的查询根路径 |
| `YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE` | `aiops.model_ca_certificate_file` | 模型客户端信任的私有 CA bundle（可同时包含代理与目标 CA），空值使用公开 CA |
| `YCE_AIOPS_MODEL_PROXY_URL` | `aiops.model_proxy_url` | 仅模型客户端使用的可选稳定 HTTPS CONNECT 代理 origin，空值保持直连/原行为 |

要改其余字段（例如启用原生 HTTPS、调整会话超时），挂载一份自定义 YAML 覆盖容器内的
`/etc/yce/yce-server.yaml`，例如 `-v "$(pwd)/yce-server.yaml:/etc/yce/yce-server.yaml:ro"`。未出现在文件中的键
沿用内置默认值，只写要改的部分即可。Helm Chart 用 ConfigMap 生成同一路径的文件，当前写入 `agent_pki`、
`helm`、`agent_install`、`pod_access`、`observability.metrics` 的存储 CA，以及 `aiops` 下的模型 CA
（`server.tls.modelCA`）、模型代理（`server.modelProxyURL`）和动态模型域名出站
（`networkPolicy.modelEgress.enabled` 时的 `aiops.dynamic_model_egress`）；Agent/终端镜像通过
`server.workloadImages.agent` 注入 `YCE_WORKLOAD_IMAGES_AGENT`，其余字段尚未通过 values 开放。

Server 的数据卷挂在 `/data`，其中 `data/pki` 是 Managed PKI 的材料，丢了会导致启动失败；`data/helm` 是
Chart 仓库缓存（索引与 Chart 包），随时可以删除，只会让下一次浏览目录重新联网。

平台默认端点由 `agent_install` 的两项配套提供；均为空时使用「本机回环预览」。Server 每次启动都按当前有效配置
重新同步部署端点，Console 不能修改、删除或另设平台默认端点。

### 数据库

| 环境 | 产品 | 说明 |
| --- | --- | --- |
| 开发、本地运行、自动化测试 | IvorySQL 5.6 | 镜像 `ivorysql/ivorysql:5.6-bookworm`（官方同时提供 amd64 与 arm64），`ivorysql.compatible_mode=pg` |
| 预生产、生产兼容性与 HA 验收 | 瀚高数据库管理系统 V9.0 | 具体补丁版本、授权、CPU 架构与高可用组件以供应商材料和实际测试为准 |
| 正式生产 | 瀚高数据库管理系统 V9.0 高可用部署 | 复用供应商 HA 方案，不自建复制或选主 |

- 只支持全新空库初始化，不提供原生 PostgreSQL 部署，也不兼容旧平台数据库。首次初始化写入
  `yce_schema_migrations`，记录每个迁移的名称和 SHA-256 校验和；此后只追加迁移，不重写已发布版本。
- 迁移由 `pg_advisory_lock` 在单个会话内串行化，每个版本在独立事务中执行。连接池在建立新连接时读取
  `ivorysql.compatible_mode`，发现 `oracle` 模式即拒绝启动；每次取连接时再核验一次，被业务语句切到
  `oracle` 的旧会话直接销毁并用新连接重试，不会把污染会话交给下一个调用方。重试次数受连接池上限约束，不会
  无限循环。其他 PostgreSQL 兼容产品没有该设置时跳过检查。
- 连接串中的 `postgres://` 和 `sslmode` 是兼容协议参数。Server 启动时强制要求
  `sslmode=verify-full`，`sslrootcert` 指向数据库证书的私有 CA；`sslmode=disable`、`require` 与
  `verify-ca` 都会被拒绝。
- 当前版本由 Server 启动时校验并执行迁移。完整且校验通过的 `yce_schema_migrations` 由运行账号只读核对，只有
  存在待应用迁移时才需要 DDL：用 `yce_owner` 完成初始化后，`yce_app` 可以直接启动 Server，不需要也不应拥有
  schema 的 `CREATE`。若有缺失迁移或校验和不一致，`yce_app` 会失败关闭并指出需要以迁移拥有者启动一次，不会
  自行补建表或改写迁移记录。迁移账号仍需要目标 schema 的 `CREATE`、所创建对象的所有权，以及写
  `yce_schema_migrations` 的权限。用 DBA 创建 `yce_owner`（迁移）和 `yce_app`（运行）两个登录角色，以
  `yce_owner` 启动一次 Server 完成迁移，再以 `yce_owner` 执行
  [`deploy/database/yce-minimal-privileges.sql`](../deploy/database/yce-minimal-privileges.sql)。脚本授予
  `USAGE`、业务表的 `SELECT`、`INSERT`、`UPDATE`、`DELETE` 和序列使用，撤销运行账号对
  `yce_schema_migrations` 的 `INSERT`、`UPDATE`、`DELETE`、`TRUNCATE`（只保留 `SELECT`），并撤销
  `PUBLIC` 对 schema 的 `CREATE`；脚本不授予 DDL、`TRUNCATE` 表数据或所有权。Server 的运行连接只使用
  `yce_app`。
- 空库首次初始化和重复初始化由迁移器保证：`yce_schema_migrations` 记录名称与 SHA-256，重复执行不重复应用，
  校验和不一致会拒绝启动。集成测试还会在首个迁移事务写入元数据前终止数据库连接，再重跑并校验 DDL 回滚干净、
  元数据为空、advisory lock 已释放、种子行没有重复；最小权限测试以真实受限角色重启 `Apply`，验证完整元数据
  只读通过、业务表可读写、`CREATE`、`DROP`、`TRUNCATE` 和迁移记录写入被拒绝（SQLSTATE `42501`），篡改校验和
  或缺少迁移时安全失败，且 `PUBLIC` 不能在该 schema 建表。
- 生产环境的唯一受控迁移作业、瀚高 V9.0 上的迁移互斥与故障切换演练仍按设计分阶段交付。未完成前不得把该部署
  标为生产就绪。
- 供应商公开资料将 V9 标注为 PostgreSQL 14 内核，因此迁移和查询避免使用更高版本专有语法；实际补丁版本的
  行为仍以取得介质后的测试为准。
- 普通 PostgreSQL 不是已验收的目标数据库；需要明确记录为待验，不能以 IvorySQL 回归代替瀚高 V9.0 的集成、
  事务、HA、备份恢复和安全验收。

空库初始化只用一次，重复执行前先确认角色和数据库尚不存在；密码由受控渠道单独设置，不要写进脚本或仓库。
下面使用专用空库和一个非超级用户 owner，`yce_app` 只用于运行：

```sql
-- 在目标实例上由具备建库、建角色权限的 DBA 执行
CREATE ROLE yce_owner LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '<owner-password>';
CREATE ROLE yce_app   LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '<app-password>';
CREATE DATABASE yce OWNER yce_owner;
```

以 `yce_owner` 连接 `yce` 并启动一次 Server 完成迁移，再以同一角色执行授权脚本：

```bash
psql 'postgres://yce_owner@<database-host>:5432/yce?sslmode=verify-full' \
  -f deploy/database/yce-minimal-privileges.sql
```

授权脚本可重复执行，后续迁移新增的表和序列由默认权限自动覆盖；若迁移新建了其他 schema，需要在那个 schema
上补充同样的授权。脚本会撤销 `PUBLIC` 对 schema 的 `CREATE`，因此它只适用于专用 YCE 数据库；不要在多业务
共享的库上执行。`PUBLIC` 的 `CONNECT` 是否回收由部署方决定，见脚本末尾注释，回收前先确认其他必须连接的角色
已获授权。

以 `yce_app` 连接后核对运行账号没有 DDL 和迁移记录写权限：

```bash
psql 'postgres://yce_app@<database-host>:5432/yce?sslmode=verify-full' -c "
SELECT has_schema_privilege(current_user, 'public', 'CREATE') AS can_create,
       has_table_privilege(current_user, 'yce_schema_migrations', 'SELECT') AS can_read_ledger,
       has_table_privilege(current_user, 'yce_schema_migrations', 'DELETE') AS can_delete_ledger;"
```

预期为 `f`、`t`、`f`。之后把 Server 的连接串切换为 `yce_app`；完整迁移记录下启动只做只读校验，重启不需要
再以 `yce_owner` 执行。升级引入新迁移时，先用 `yce_owner` 启动一次新版本 Server，再重新执行授权脚本，最后切回
`yce_app`。

### 指标存储

三种部署方式都自带单节点 VictoriaMetrics 并默认启用指标，不需要额外准备。改用已有的 VictoriaMetrics，或者
关闭指标：

```bash
# docker run：指向自己的存储
-e YCE_OBSERVABILITY_METRICS_STORAGE_WRITE_URL='https://victoriametrics.example.internal:8428/api/v1/write'
-e YCE_OBSERVABILITY_METRICS_STORAGE_QUERY_URL='https://victoriametrics.example.internal:8428/prometheus'
# 或者关闭：
-e YCE_OBSERVABILITY_METRICS_ENABLED=false
```

Compose 在 `.env` 中设置同名变量；Helm 使用 `server.metrics.enabled`、`server.metrics.storageWriteURL` 与
`server.metrics.storageQueryURL`，后两项必须同时提供。给出外部地址后 Chart 不再部署自带存储；自带存储的
镜像、保留期与容量在 `metrics.*` 下调整。YCE 不管理外部存储的生命周期、容量与保留期。

关闭时 Server 不向 Agent 提供摄取能力，集群侧不部署任何采集组件，Console 的「监控」会说明本部署未启用
指标存储。

集群侧的采集组件不随部署下发：接入集群后在「监控 → 采集接入」中一键安装，三个组件一并安装、一并卸载。
其中 node-exporter 需要 host 网络与 hostPath，`baseline` 或 `restricted` Pod Security 级别的 Namespace 会
拒绝它——其余组件照常工作，要启用它需要自行把 Agent Namespace 的 `pod-security.kubernetes.io/enforce` 设为
`privileged`。组件清单、权限边界与视图能力见[可观测性平台](features/observability.md)，容量估算与每集群
摄取预算见[Phase 3 可观测性架构设计 · 7.4](architecture/observability-phase-3.md#74-容量估算与默认预算)。

### 平台配置

Agent 与采集组件的镜像、资源预算，接入端点预设，以及集群终端的会话参数，都保存在数据库，由全局管理员在
Console 的「平台配置」中修改，不需要重新部署。见[平台配置](features/platform-settings.md)。

`workload_images.agent` 是部署配置给新装数据库和升级数据库使用的 Agent/终端镜像。Server 启动时只替换仍等于
历史公共默认值的 Agent 与 Cluster Terminal 行；Console 中已经改成其他镜像的行保持不变，因此可以给 Agent 和
终端分别使用不同镜像。替换是幂等的，重复启动不会重复改写；没有新镜像配置但仍有历史默认行时，启动失败并指出
该配置项，不会回退到公共镜像。

## 升级、备份与卸载

升级只需替换镜像并保留数据卷，数据库迁移由新版本 Server 在启动时自动执行；迁移失败或超时会导致启动失败，而不是
带着半迁移的库继续运行。000009 迁移会把两条历史种子 Agent 端点中的明文注册地址改写为 HTTPS，只匹配原始种子值；
管理员自行编辑过的端点不被覆盖。000012 新增模型凭证封装列，启动时把旧的明文凭证封装并清空明文列，
同时封装两张 Agent 签名 CA 私钥。升级前仍应在备份副本上先验证迁移和回滚边界。

回退到不识别 000012 的旧镜像前，必须恢复升级前同一时刻的数据库、`/data` 与主密钥备份；只回退镜像
会读到封装后的列，模型凭证不可用，旧版本也无法理解封装后的 CA 私钥文件。数据库不自动降级。

```bash
# Docker：拉取新镜像后用原来的命令重建容器，保持相同的卷名
docker pull '<your-registry>/yce-server-all:<tag>' && docker rm -f yce

# Docker Compose
cd deploy/docker && docker compose pull && docker compose up -d

# Helm
helm upgrade --install yce deploy/chart \
  --namespace yce-system \
  --set server.image.repository='<your-registry>/yce-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/yce-agent:<tag>' \
  --set database.existingSecret=yce-database
```

升级已有安装前先补齐 Server 与 Agent/终端镜像参数。Server 会把仍停留在历史公共默认值的 Agent/终端行替换为
`workload_images.agent`，并保留 Console 中已显式设置的其他镜像；如果仍有历史默认行而参数为空，升级后的 Server
会拒绝启动并指出该配置项。

Server 升级后，已接入集群里的 Agent 仍运行原有版本，Console 的集群列表和集群详情会标出与 Server 版本不一致的
Agent。该提示只用于发现没有跟上的集群：版本不同不影响连接和任何功能，Server 与 Agent 仍按原有协议通信。

备份要同时覆盖数据库和 `/data` 中的 Managed PKI、主密钥文件（默认 `data/secrets/master.key`）、归档 MAC
密钥（默认 `data/secrets/audit-archive.key`）与审计归档（默认 `data/audit-archive`），并且是同一时刻的一致快照。主密钥只存在于数据卷或部署方单独挂载的路径，数据库中
只有密文；只备份数据库无法恢复模型凭证和 CA 私钥。数据库使用目标产品提供的逻辑或物理
备份方式（IvorySQL 沿用 PostgreSQL 兼容工具；瀚高 V9.0 使用其随产品提供的备份与恢复方式，具体命令以实际版本为准）。
只恢复其中一个会导致 Server 失败关闭或 Agent 证书链失效。恢复后先用 `GET /api/v1/audit-events/archive` 查看
归档水位与最近错误，再确认模型连通性测试和 Agent 重连。指标样本不在此列，丢失只影响历史曲线。`docker rm` 与
`helm uninstall` 都不会删除数据卷，确认不再需要后手动删除对应的 volume 或 PVC。

## 从明文部署升级

HTTPS 是破坏性变更，升级前先准备证书和数据库 TLS，再启动新版本；旧版本仍可继续服务到切换窗口。

1. 为目标 Server、Pod Access、数据库和指标存储签发证书。数据库启用 TLS，并把连接串改为
   `sslmode=verify-full` 加 `sslrootcert`；`sslmode=disable`、`require` 与 `verify-ca` 会被新 Server 拒绝。
2. 在 Helm 中创建 `server.tls.existingSecret` 与 `metrics.tls.existingSecret`，并重新渲染升级；Compose 先生成
   `deploy/docker/tls` 再启动。启动失败会明确指出缺失的文件或数据库参数，不会回退到明文。
3. 把平台端点中的注册 URL 改为 HTTPS，并把同一 CA 填入端点或
   `agent_install.registration_ca_certificate_file`。新的 Enrollment 会使用新 URL；旧凭证快照不会自动改写，
   需要重新创建凭证。
4. 已建立的 Agent QUIC/mTLS 连接不依赖 HTTP 端点，切换后保持在线；重新注册、证书轮换或重新接入才使用新 URL。
5. 更新浏览器书签、反向代理、防火墙和监控中的 URL；网关必须透传 TLS 或重新以 TLS 转发，不能终止后明文回源。
6. 指标存储改为 HTTPS 后，把 `observability.metrics.storage_write_url` 与 `storage_query_url` 一起切换，并为
   私有 CA 配置 `storage_ca_certificate_file`。

## 证书、轮换与网络边界

- Server 的 Console/API 与 Pod Access 都是原生 HTTPS，没有明文回退。`http.tls` 与 `pod_access.tls`
  必须在启动前存在；文件缺失、过期、不可解析或只配置一半时 Server 失败关闭。
- 一体镜像在 `/data/tls` 首次启动生成私有 CA 和各监听证书，随后删除 CA 签名密钥，后续重启复用证书而不更换信任根；
  Compose 使用 `hack/generate-dev-tls.sh` 生成后按服务只读挂载 `server/`、`database/`、`metrics/`，CA 签名
  密钥不进入容器。生产必须由企业 CA 或受控离线渠道签发，首次信任要独立核对指纹，不能依赖首次下载的证书自证身份。
- 证书文件被替换后，Server 在下一次 TLS 握手读取新证书，不需要重启；替换过程中若新文件不可解析，继续使用上一
  对有效证书并在内部记录失败。轮换顺序是先发布新信任链，再替换叶证书，然后重连客户端，最后撤销旧链。
- 数据库、指标存储、模型端点和 Helm 仓库都必须使用 HTTPS。指标与模型端点的私有 CA 分别通过
  `observability.metrics.storage_ca_certificate_file` 与 `aiops.model_ca_certificate_file` 配置；没有
  “跳过校验”开关。模型客户端还可显式配置 `aiops.model_proxy_url`（Helm `server.modelProxyURL`、Compose
  `YCE_AIOPS_MODEL_PROXY_URL`）使用部署方已有的稳定 HTTPS CONNECT 代理，详见上文的模型出站与安装前后核对。
- 网络分区：用户访问只到 `8080/8081`；Agent 只使用 `8443/udp` 出向连接；Server 主动访问数据库、指标存储与
  批准的外部 HTTPS 端点。Chart 默认下发 default-deny NetworkPolicy，只放通 DNS、`databaseEgressCIDRs`
  声明的数据库目的地和 Chart 自带指标存储；外部 HTTPS 目的地默认拒绝，需要显式加入 CIDR 与端口。Compose
  把数据库与指标存储放在 `internal` 网络。边界防火墙、入侵检测和出站白名单仍由部署方按实际网络实施并核对；
  模型域名动态变化时可批准稳定约定出口范围、使用部署方支持 FQDN 的 CNI、启用 Helm 动态模型域名出站（最小权限
  同步容器、精确 `/32` 或 `/128` 与端口），或仅授权稳定代理 CIDR 与端口；详见上文的[动态模型域名出站](#动态模型域名出站helm-可选)。

## 主密钥、审计归档与留存

- 首次启动会在 `data_security.master_key_file`（默认 `data/secrets/master.key`）生成 32 字节主密钥，权限 0600；
  也可由部署方预置。文件对组或其他用户可读时 Server 拒绝启动。`YCE_DATA_MASTER_KEY_FILE` 可覆盖路径。
- 模型 API Key 与两张 Agent 签名 CA 私钥以 AES-256-GCM 封装后落盘，主密钥不进入数据库、配置响应、命令行、
  Helm 渲染、日志、审计或备份明文。详见[数据与密钥管理](security/data-and-key-management.md)。
- 轮换主密钥：准备新密钥文件，把 `data_security.previous_master_key_file` 指向旧文件后重启，让 Server 重封装；
  验证模型与 Agent 续期正常后移除旧文件并再次重启。缺上一把密钥时 Server 失败关闭，不会生成新 CA。
- 审计归档默认写入 `data/audit-archive`，可用 `YCE_AUDIT_ARCHIVE_DIRECTORY` 或
  `retention.audit_archive_directory` 修改或置空关闭。段文件带 SHA-256 与 HMAC-SHA256，逐事件投递记录与段记录
  写入数据库；状态与手工校验见 `GET /api/v1/audit-events/archive` 和
  `POST /api/v1/audit-events/archive/verify`。
- 归档 MAC 使用 `data/secrets/audit-archive.key`，与主密钥独立轮换：把旧文件改名为
  `audit-archive.key.previous` 后重启，新段使用新密钥，旧段仍可校验；旧段超出留存期后再删除上一把密钥。
- `retention.audit_months` 默认 6，启动时拒绝小于 6 的配置。清理只删除已有逐事件投递记录且指向已验证段的事件，
  数据库还会独立重算六个月日历月下限；每次清理写入 `audit.retention.purge` 系统事件。关闭归档、心跳过期或
  完整性校验失败时不会删除任何审计事件。
- 最小权限脚本会收回运行时角色对审计事件、投递记录与段记录的 `UPDATE`/`DELETE`/`TRUNCATE`；重跑脚本不会放宽，
  唯一删除路径是数据库约束的保留函数。升级到包含逐事件投递迁移的版本后，先以迁移 owner 完成迁移，再以同一 owner
  重跑 `deploy/database/yce-minimal-privileges.sql`，让新表的收回权限立即生效。
- 归档目录与主密钥应位于受保护持久卷，并与数据库备份同一时刻复制；只恢复数据库会失去解密能力。

## 数据与安全

- YCE Server 当前按单实例运行，Agent 连接和部分限流状态在进程内存中；第二个实例会把自己没有持有的 Cluster
  报告为离线，并使限流阈值翻倍。
- Managed PKI 私钥只能保存在受保护的持久卷；两张签名 CA 私钥已封装，监听叶证书私钥保持 0600 标准 PEM
  （QUIC/TLS 栈按文件加载）。数据库有 PKI 状态而文件丢失时 Server 会失败关闭。
- Agent Enrollment Token 只返回一次；安装 Manifest 通过 Authorization Header 获取，不能把 Token 放入 URL 或日志。
- Console/API 的 HTTPS 与 Agent QUIC/mTLS 是两套独立身份。前置网关必须透传 TLS 或重新以 TLS 转发到 Server，
  不得在网关终止后以明文 HTTP 转发；同时正确暴露 UDP `8443`。
- 会话 Cookie 的 `Secure` 属性没有配置项：Server 按请求判断，原生 TLS 直接成立，网关终止 TLS 时取
  `X-Forwarded-Proto`。网关必须转发这个请求头，否则 Cookie 会缺少 `Secure`。
- Pod Access 是与 Console 隔离的第二 Origin；`pod_access.external_url` 必须是浏览器真正访问到的地址，前置网关
  必须保留该 Host 头。
