# 部署清单

本目录保存 ZKE 的部署清单。完整的部署方式选择、端口说明、集群接入步骤与升级备份边界见
[部署指南](../docs/deployment.md)。

| 目录 | 内容 |
| --- | --- |
| `docker/` | Docker Compose 文件与环境变量样例，Server、PostgreSQL 与指标存储分离为三个容器 |
| `chart/` | Helm Chart，部署 ZKE Server、PostgreSQL 与指标存储到 Kubernetes |

镜像由部署方自行构建或同步到可拉取的仓库，仓库不提供公共镜像默认地址。

## Docker Compose

```bash
cd deploy/docker
cp .env.example .env
# 设置 ZKE_POSTGRES_PASSWORD，并把 ZKE_SERVER_IMAGE 与
# ZKE_WORKLOAD_IMAGES_AGENT 填成本部署可拉取的镜像引用
docker compose up -d
```

`.env.example` 列出了全部可覆盖项：两个必填镜像、宿主机端口、Pod Access 外部地址、Agent 默认接入端点和指标
存储。`ZKE_SERVER_IMAGE` 或 `ZKE_WORKLOAD_IMAGES_AGENT` 为空时 Compose 直接报错。多集群指标默认启用，写入
Compose 内的 `victoriametrics` 服务。

## Helm

```bash
helm upgrade --install zke deploy/chart \
  --namespace zke-system --create-namespace \
  --set server.image.repository='<your-registry>/zke-server' \
  --set server.image.tag='<tag>' \
  --set server.workloadImages.agent='<your-registry>/zke-agent:<tag>'
```

可配置项见 `chart/values.yaml`。`server.image.repository` 与 `server.workloadImages.agent` 必填，缺一时渲染
失败。Chart 默认启用多集群指标并部署单节点 VictoriaMetrics；把 `server.metrics.storageWriteURL` 与
`server.metrics.storageQueryURL` 指向已有存储时不再部署它。
本地修改 Chart 后先自检再提交：

```bash
helm lint deploy/chart \
  --set server.image.repository=registry.example.com/zke-server \
  --set server.workloadImages.agent=registry.example.com/zke-agent:test
helm template zke deploy/chart --namespace zke-system \
  --set server.image.repository=registry.example.com/zke-server \
  --set server.workloadImages.agent=registry.example.com/zke-agent:test > /dev/null
```
