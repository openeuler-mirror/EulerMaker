# Artifact Manager

Artifact Manager 接收 Runner 上传的构建产物和实时容器日志，并把正文、含上传幂等信息的 Artifact 元数据和日志 JSON Lines 索引保存到独立的本地持久化目录。它同时接受 RpmRepo Controller 的内部请求，基于已经封账的 Job Manifest 生成不可变 RPM 过程仓，并从 Ready 过程仓生成和切换正式 release。

## 构建与测试

在当前目录执行：

```bash
go test ./...
CGO_ENABLED=0 go build -o artifact-manager ./cmd
```

构建容器镜像：

```bash
docker build -f Dockerfile -t eulermaker/artifact-manager:dev ../..
```

## 本地运行

先启动 Gateway，然后执行：

```bash
go run ./cmd \
  --listen=:8081 \
  --data-dir=/var/lib/ebs-artifacts \
  --gateway-url=http://localhost:8080
```

上述 HTTP Gateway 地址只适用于本地开发。生产环境应使用 HTTPS，并通过 `--gateway-ca` 配置信任的 CA。

仓库物化依赖本机的 `rpm` 和 `createrepo_c`。当前内部仓库管理接口不校验 Token，只允许部署在受信任的内部网络，后续接入统一的组件身份认证。

RPM 签名默认关闭。启用本地 GPG 签名时，配置 `--rpm-signing-mode=local-gpg`、`--release-public-key` 和 `--rpm-signing-gpg-home`，并以受限权限挂载私钥目录。启用 Signatrust 时，配置 `--rpm-signing-mode=signatrust`、`--release-public-key` 和 `--signatrust-config`；密钥名默认使用 `openeuler-default-key`，可通过 `--rpm-signing-signatrust-key-name` 覆盖。镜像按 `x86_64` 或 `aarch64` 架构安装 AtomGit 发布的 Signatrust `v1.0.0-rc.4` glibc 客户端及 `xz-libs`；部署时仍需挂载客户端配置及其 TLS 凭据。签名在 Manifest 封账时对私有 RPM 副本执行，全服务默认最多并发处理 8 个 RPM，可通过 `--rpm-signing-workers` 调整；原始上传回执保持不变，封账后的下载和物化使用签名产物。密钥配置不匹配或验签失败时不会完成封账，物化与正式发布不重复签名。

过程仓接口包括创建物理版本 `POST /internal/v1/projects/{project}/builds/{buildName}/repositories`、查询指定批次 `GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}`，以及清理该 Build 全部过程仓 `DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories`。Ready 过程仓通过只读地址 `GET /repositories/{project}/builds/{buildName}/{repositoryUID}/{path}` 提供内容。

正式发布接口包括提交 `POST /internal/v1/projects/{project}/builds/{buildName}/releases`、查询或删除 `GET/DELETE /internal/v1/projects/{project}/builds/{buildName}/releases`。创建后由后台自动完成发布及稳定入口切换，激活失败每 5 秒重试，重启后恢复未完成任务；调用方只需轮询状态。稳定 DNF 地址为 `/repositories/{project}/{arch}/`。

创建请求从路径取得 Project、BuildName，JSON 正文不重复传递。两个 DELETE 都内置停止两类仓库生产、等待在途任务排空和文件清理；202 表示等待后重试，204 表示对应类型已清理完成。Controller 先删除发布仓，写 CleanupReady 后允许 BuildInfo 清理 Job，再删除过程仓。发布仓删除保留 current 保护，两类删除互不清理对方的目录。

构建过程仓保存在 `${dataDir}/repositories/{project}/{arch}/history/{buildName}/steps/{repositoryUID}`，正式版本保存在 `${dataDir}/repositories/{project}/{arch}/releases/{buildName}`。Artifact Manager 通过原子替换 架构目录中的 `current` 链接切换稳定入口。`--release-public-key` 可以指定复制到每个正式版本的只读公钥；历史版本由 `--release-history-count` 和 `--release-history-ttl` 控制。


服务启动后可以检查健康状态和监控指标：

```bash
curl http://localhost:8081/healthz
curl http://localhost:8081/readyz
curl http://localhost:8081/metrics
```

`GET /metrics` 无需 Token，仅应向监控网络开放。除文件签名指标外，`ebs_artifact_storage_available_bytes` 和 `ebs_artifact_storage_inodes_free` 分别表示 `--data-dir` 所在文件系统的可用字节数和空闲 inode 数。请单独监控 `ebs_artifact_storage_collect_success == 0`：采集失败时接口仍返回 HTTP 200，但省略容量和 inode 数据。完整指标见[可观测性与健康检查](../../docs/zh/design/artifact-manager.md#可观测性与健康检查)。

完整参数请执行：

```bash
go run ./cmd --help
```

## 构建阶段文件签名

完整协议、错误分类和验收要求见[设计文档第十九章](../../docs/zh/design/artifact-manager.md#十九构建阶段文件签名)，Kubernetes 可选配置见[部署说明 8.2](../../deploy/kubernetes/README.md#82-可选配置构建阶段文件签名)。

使用 `--file-signing-enabled=true --signatrust-config=/etc/signatrust/client.toml` 独立启用，不要求开启 RPM 签名。原 `--rpm-signing-signatrust-config` 已移除，现有 RPM 签名部署也须改用 `--signatrust-config`。

`POST /artifacts/v1/projects/{project}/jobs/{job}/signatures` 接收依次为 `metadata`、`file` 的 multipart；元数据包含 `type`、`keyName`、`fileName`、`size`、`sha256`。支持 `efi`、`kernel-module`、`ima-digestlist`；成功返回完整签名文件及 `X-Content-SHA256`，调用方须验证长度和摘要。

默认 `--file-signing-workers=8`、`--file-signing-timeout=2m`，单文件上限 512 MiB，单请求最长 10 分钟；外层代理超时应留有余量。临时正文空间默认并发预算约 8 GiB，另留文件系统和异常输出余量。未启用时返回不可重试的 503，不允许将其当作无需签名。

默认记录失败日志，`--v=2` 增加请求开始和完成审计；不打印 Token、请求正文或签名工具原始输出。Runner 提供 Job 专属的 Socket 代理。升级 Runner 前，先更新已有的 `Script/rpmbuild` 和自定义签名调用。默认构建脚本可临时兼容旧版 `openEuler-rpm-config`。

`pkg/auth` 提供文件签名的实时授权检查：携带 Runner Token 最小字段读取 Job，确认分配关系、Running 阶段、未删除及 UID 一致；匿名读取 Project，确认未删除且为社区工程。Job 和 Project 状态不使用 Token 缓存，不新增到 API Server 或数据库的直连。Gateway 查询失败、响应无效或身份字段缺失时拒绝放行；客户端不跟随重定向。

`pkg/filesigning` 管理构建阶段文件签名请求，调用 `pkg/signing.FileSigner`；Server 负责 HTTP 路由、三次授权核验和生命周期装配，不改变既有 RPM 封账流程。

客户端固定为 Signatrust v1.0.0-rc.4；EFI 使用 `efi-image/authenticode`，KO/IMA 使用 `kernel-module/cms`，keyName 由调用方指定。服务端只信任客户端成功确认并检查输出文件和摘要，不独立验签；部署方须限制 Signatrust 凭据可用的密钥范围。

- `Begin` 在接收正文前申请并发槽，最多容纳 `Workers + 32` 个活动及等待请求，等待最长 30 秒；等待期间不创建正文目录。
- 每个请求使用系统临时目录下 `ebs-file-signing/request-*` 的私有目录；实例通过文件锁独占根目录，启动时清理遗留请求目录，不扫描历史 Job。
- `Sign` 检查输出文件类型、大小并计算 SHA-256，返回同一个打开的文件；这不是独立的密码学验签。调用方关闭输出、停止读写后执行 `Finish`，清理目录并释放并发槽。
- Job 清理先阻止新请求并取消、等待已有请求退出，再调用数据删除逻辑；清理失败保留阻止标记。服务停止同样取消活动及等待请求，`Close` 等待调用方完成清理。
- 临时目录清理失败时暂停接收新请求，后续请求重试清理成功后恢复。全局活动锁不包围磁盘清理或外部签名进程。

## Docker Compose

在仓库根目录构建并启动完整开发环境：

```bash
docker compose -f hacks/docker-compose.yml up -d --build
```

Compose 环境中，Artifact Manager 在 `8081` 端口提供服务，并使用 `http://ebs-gateway:8080` 访问 Gateway。
