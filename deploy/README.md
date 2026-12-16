# 部署清单

本目录保存 YCE 的部署清单。完整的部署方式选择、端口说明、集群接入步骤与升级备份边界见
[部署指南](../docs/deployment.md)。

| 目录 | 内容 |
| --- | --- |
| `docker/` | Docker Compose 文件与环境变量样例，Server、开发测试用 IvorySQL 与指标存储分离为三个容器 |
| `chart/` | Helm Chart，部署 YCE Server 与指标存储；数据库由部署方提供 |

镜像由部署方自行构建或同步到可拉取的仓库，仓库不提供公共镜像默认地址。仓库不部署原生 PostgreSQL 数据库产品。

## Docker Compose

TLS 是必选路径：先为本机开发栈生成私有 CA 与各监听证书，再启动。

```bash
./hack/generate-dev-tls.sh deploy/docker/tls
cd deploy/docker
cp .env.example .env
# 设置 YCE_DATABASE_PASSWORD，并把 YCE_SERVER_IMAGE 与
# YCE_WORKLOAD_IMAGES_AGENT 填成本部署可拉取的镜像引用
docker compose up -d
```

浏览器信任 `deploy/docker/tls/ca.crt` 后访问 `https://127.0.0.1:8080`。数据库连接使用
`sslmode=verify-full`，指标写入与查询使用 HTTPS，Pod Access 使用独立 HTTPS 监听。`deploy/docker/tls` 已被
`.gitignore` 和 `.dockerignore` 忽略，不能提交私钥。每个容器只挂载自己的 `server/`、`database/` 或 `metrics/`
子目录；CA 签名密钥留在 `private/`，不会进入任何容器或镜像构建上下文。生产环境改用企业 CA 签发的证书，不要
使用脚本生成的开发 CA。

`.env.example` 列出了全部可覆盖项：两个必填镜像、宿主机端口、Pod Access 外部地址、Agent 默认接入端点和指标
存储。`YCE_SERVER_IMAGE` 或 `YCE_WORKLOAD_IMAGES_AGENT` 为空时 Compose 直接报错。多集群指标默认启用，写入
Compose 内的 `victoriametrics` HTTPS 服务。Compose 内的 IvorySQL 只用于开发和测试。`data` 网络为内部网络，
数据库与指标存储不发布到宿主机，只有 Server 同时接入用户网络。

## Helm

Chart 不创建数据库。先在目标环境准备 IvorySQL 或瀚高数据库管理系统 V9.0，并把完整连接串放进 Secret：

```bash
kubectl create namespace yce-system   # 已存在时跳过
kubectl -n yce-system create secret generic yce-database \
  --from-literal=url='postgres://yce:<password>@database.example.internal:5432/yce?sslmode=verify-full&sslrootcert=/data/tls/database-ca.crt'

# 一个 Secret 同时提供 Console/API、Pod Access 与私有 CA。证书的 SAN 必须
# 覆盖浏览器和 Agent 实际使用的名称。生产由企业 CA 签发，下列文件不能提交。
kubectl -n yce-system create secret generic yce-server-tls \
  --from-file=http.crt=./tls/server/http.crt \
  --from-file=http.key=./tls/server/http.key \
  --from-file=pod-access.crt=./tls/server/pod-access.crt \
  --from-file=pod-access.key=./tls/server/pod-access.key \
  --from-file=http-ca.crt=./tls/server/http-ca.crt \
  --from-file=database-ca.crt=./tls/server/database-ca.crt \
  --from-file=metrics-ca.crt=./tls/server/metrics-ca.crt

# Chart 自带 VictoriaMetrics 时，还要提供覆盖其 Service DNS 名称的 TLS Secret。
kubectl -n yce-system create secret tls yce-metrics-tls \
  --cert=./tls/metrics/metrics.crt --key=./tls/metrics/metrics.key

helm upgrade --install yce deploy/chart \
  --namespace yce-system --create-namespace \
  --set server.image.repository='<your-registry>/yce-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/yce-agent:<tag>' \
  --set server.tls.existingSecret=yce-server-tls \
  --set server.tls.registrationCA=true \
  --set metrics.tls.existingSecret=yce-metrics-tls \
  --set networkPolicy.databaseEgressCIDRs='{10.0.0.0/8}' \
  --set database.existingSecret=yce-database
```

可配置项见 `chart/values.yaml`。`server.image.repository`、`server.workloadImages.agent`、
`server.tls.existingSecret`、`metrics.tls.existingSecret`（Chart 自带指标存储时）与
`database.url`（或 `database.existingSecret`）与 `networkPolicy.databaseEgressCIDRs` 必填，缺一时渲染失败。
数据库 URL 必须包含 `sslmode=verify-full`，否则渲染失败。NetworkPolicy 默认拒绝全部入口和出口，数据库
`5432` 只允许到声明的 CIDR；外部 HTTPS 目的地默认不放行，需要时通过
`networkPolicy.externalEgressCIDRs` 与 `externalEgressPorts` 显式加入。模型域名解析变化时可选择启用
`networkPolicy.modelEgress`：声明精确模型 FQDN、允许端口（缺省 `443`）和精确 Kubernetes API 地址/端口配对
（`apiServerEgressRules`，或兼容旧式 `apiServerEgressCIDRs` + `apiServerEgressPort`），Chart 会部署同 Pod 的
最小权限同步容器和独立 Egress 策略，不再手工维护模型 IP；它与显式 `server.modelProxyURL` 互斥且要求单副本
Server。首次安装、静态 `/32` 切换、回滚、DNS 故障排查和验证步骤见
[部署指南 · 动态模型域名出站](../docs/deployment.md#动态模型域名出站helm-可选)。使用私有 CA 的注册入口时把
`server.tls.registrationCA` 设为 `true`。Chart 默认启用多集群指标并部署单节点 VictoriaMetrics；把
`server.metrics.storageWriteURL` 与 `server.metrics.storageQueryURL` 指向已有存储时不再部署它，此时
`metrics.tls.existingSecret` 可留空，但需要把该外部存储的 CIDR 与端口加入外部出口。
本地修改 Chart 后先自检再提交：

```bash
helm lint deploy/chart \
  --set server.image.repository=registry.example.com/yce-server \
  --set server.workloadImages.agent=registry.example.com/yce-agent:test \
  --set server.tls.existingSecret=yce-server-tls \
  --set server.tls.registrationCA=true \
  --set metrics.tls.existingSecret=yce-metrics-tls \
  --set networkPolicy.databaseEgressCIDRs='{10.0.0.0/8}' \
  --set database.url='postgres://yce:change_me@database.example.internal:5432/yce?sslmode=verify-full'
helm template yce deploy/chart --namespace yce-system \
  --set server.image.repository=registry.example.com/yce-server \
  --set server.workloadImages.agent=registry.example.com/yce-agent:test \
  --set server.tls.existingSecret=yce-server-tls \
  --set server.tls.registrationCA=true \
  --set metrics.tls.existingSecret=yce-metrics-tls \
  --set networkPolicy.databaseEgressCIDRs='{10.0.0.0/8}' \
  --set database.url='postgres://yce:change_me@database.example.internal:5432/yce?sslmode=verify-full' > /dev/null
```
