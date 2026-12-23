# Scheduler

Scheduler 通过 ebs-apiserver List/Watch `Job` 和 `Runner`，为 Pending 且尚未绑定的 Job 选择满足运行时、标签、污点和 CPU/内存容量要求的 Runner，并通过 Job status 完成绑定。

## 构建与测试

```bash
go test ./...
go test -race ./...
CGO_ENABLED=0 go build -o scheduler ./cmd/scheduler
```

从仓库根目录构建镜像：

```bash
docker build -f backend/scheduler/Dockerfile -t eulermaker/scheduler:dev .
```

## 运行

Scheduler 通过 HTTPS 直连 ebs-apiserver：

```bash
./scheduler \
  --apiserver=https://ebs-apiserver:8443 \
  --apiserver-ca=/etc/ebs/certs/ca.crt
```

开发环境可显式设置 `--insecure-skip-verify` 跳过服务端证书校验，生产环境不应启用。启用 apiserver 内部证书认证时，还需设置 `--apiserver-client-cert` 和 `--apiserver-client-key`，证书的 URI SAN 为 `spiffe://eulermaker/internal/scheduler`。进程在 `:8080` 暴露 `/healthz`、`/readyz` 和 `/metrics`。

默认关闭选主，单实例和 Compose 无需 Kubernetes。多副本请使用 [Kubernetes 部署清单](../../deploy/kubernetes/scheduler.yaml)，统一启用 `--leader-elect=true`，在同一命名空间竞争 `scheduler` Lease。只有主副本同步 Job 和 Runner 后才开始调度。备用副本也可就绪，通过每个 Pod 的 `ebs_scheduler_leader` 区分主备。

首次启用或关闭选主时先停止所有旧实例，详见[部署说明](../../deploy/kubernetes/README.md#5-部署-scheduler)和[设计文档](../../docs/zh/design/scheduler.md)。
