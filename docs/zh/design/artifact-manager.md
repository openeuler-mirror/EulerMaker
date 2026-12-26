# Artifact Manager 设计

中文 | [English](../../en/design/artifact-manager.md)

## 一、定位、目标与非目标

Artifact Manager 是 EulerMaker 的构建结果数据服务，负责接收 Runner 上传的构建产物和日志，并提供查询、下载、保留与清理能力，同时提供 RPM 过程仓物化和正式仓库发布能力。过程仓物化和正式发布均由 Controller Manager 中的 RpmRepo Controller 驱动。

Artifact Manager 管理文件正文及其元数据，文件正文存储在本地持久化目录中。

可选 RPM 签名属于 Manifest 封账流程：上传完成后由服务端自动签名，成功后才提交最终清单；Runner 不为 RPM 调用独立签名接口。

构建阶段的 EFI、内核模块和 IMA 文件签名另见[构建阶段文件签名](#七构建阶段文件签名)：接口、Runner 代理和默认构建脚本临时适配已实现，真实签名环境仍需验收；在 RPM 打包前完成文件签名，不替代封账时的 RPM 签名。

### 目标

| 目标 | 说明 |
|------|------|
| 大文件上传 | 支持构建仓库、RPM、ISO 等大型产物 |
| 流式上传 | 单请求上传大文件，服务端流式落盘，不将完整文件载入内存 |
| 幂等 | 整文件上传请求可以安全重试，不生成重复 Artifact |
| 完整性 | 使用文件大小和 SHA-256 校验内容 |
| 持久化 | 文件正文和元数据存储在本地持久化目录 |
| 可扩展 | 支持实时日志，并为后续内容扫描预留扩展点 |

### 非目标

- 不调度或执行 Job，不决定构建依赖、过程仓批次和发布门禁，也不写入 ebs-apiserver 业务状态。
- 不作为独立身份服务；Runner Token 由 Gateway 校验，内部管理接口的访问隔离由部署方保证。
- 不提供跨实例存储一致性、跨文件事务、普通 Artifact 断点续传或在线一致性备份。
- 不替代上层停止写入、排空输入使用者和 finalizer 收敛，不以文件删除推断业务已停止。

本文按职责、核心流程、状态与数据、一致性与故障恢复、安全与运行边界组织主说明，随后提供详细参考与验收。协议编号沿用原编号，已有链接锚点保持可用。

## 二、总体架构与核心请求流程

```mermaid
graph LR
    R[Runner] -->|Bearer Token，产物/日志/构建文件签名| AM[artifact-manager]
    AM -->|Token 校验 / 文件签名实时授权| G[ebs-gateway]
    AM --> FS[(Local Persistent Storage)]
    UI[Web UI] -->|公开查询/下载| AM
    C[RpmRepo Controller] -->|过程仓物化/正式发布| AM
    J[Job Controller] -->|OldJob 数据清理| AM
    AM -->|RPM 签名及验签 / 构建文件签名| S[本地 GPG / Signatrust]
```

Runner 直接访问 Artifact Manager，上传正文不经过 ebs-gateway，避免 Gateway 承担构建产物和日志文件带宽。Artifact Manager 通过 Gateway 校验 Token，并确认身份为 Runner，认证契约见第十一章。Artifact 查询和下载公开访问，不经过 Gateway 鉴权。

Artifact（包含上传幂等信息）和 Job 上传清单均以元数据文件形式存放在本地持久化目录，不依赖独立数据库。Artifact、LogStream 和 JobUploadManifest 元数据均按需读取，本地元数据文件是事实来源。

普通产物、实时日志和构建文件签名是不同协议：普通产物以完整文件重传，日志按 chunk/sequence 恢复，文件签名在单次请求中返回结果。不能混用三者的幂等与重试规则。

### 2.1 实现分层

| 模块 | 职责与依赖 |
|---|---|
| `cmd/app` | 解析参数、校验启动配置、管理进程生命周期 |
| `pkg/server` | 装配业务模块，注册路由，处理 HTTP 协议与响应转换 |
| `pkg/upload` | Artifact、Manifest、日志及其本地存储；封账调用 server 注入的最小签名接口，不依赖仓库或发布模块 |
| `pkg/repository` | 过程仓物化；通过最小产物读取接口访问上传数据，由 server 注入 `upload.Store` |
| `pkg/release` | 正式发布、回滚与按 Build 清理，依赖 repository 获取源仓，不直接管理上传记录 |
| `pkg/auth` | Gateway Token 校验和自动过期的认证缓存；文件签名实时 Job/Project 授权检查 |
| `pkg/signing` | RPM 签名后端、验签与指纹管理；构建文件的 Signatrust 客户端适配 |
| `pkg/filesigning` | 请求级文件签名并发、私有临时目录和取消清理 |
| `pkg/fileutil` | 文件持久化、摘要和路径等底层文件操作 |

业务类型及配置随所属模块定义；底层模块不反向依赖 server。发布依赖过程仓、过程仓读取上传产物，但不建立跨模块的文件事务或活动引用保护。

### 2.2 核心请求流程

| 流程 | 正常路径 | 成功与恢复边界 |
|---|---|---|
| 产物上传与封账 | Runner 上传原始文件 → 完成日志 → 提交 Manifest → 可选 RPM 签名及验签 | 单文件 Completed 不等于 Job 已封账；最终 Manifest 落盘后才可消费签名正文 |
| 实时日志 | 追加正文 → 同步索引 → 更新汇总 → 返回确认 | 索引界定已提交字节；响应丢失按原 sequence 确认，SSE 不参与写入确认 |
| 构建文件签名 | Runner 代理上传 → 实时授权 → Signatrust → 检查输出 → 返回文件 | 不持久化签名结果；失败重新提交原始文件，不保证远端恰好执行一次 |
| 仓库物化与发布 | Controller 固定输入并 POST → 后台生成 → GET 确认 Ready | 过程仓使用确定性 UID；发布使用 Build name，正文提交和 current 切换分别恢复 |
| 资源清理 | 上层停止写入和使用输入 → 调用 DELETE → 确认完成 | Job 删除仅 204 确认完成；Build 仓库删除先持久停止标记，202 表示仍需等待 |

正常流程不替代第五至十章的崩溃恢复协议。Controller 对业务对象的状态回填和 finalizer 编排见对应 Controller 文档，Artifact Manager 仅提供数据面事实。

### 2.3 与业务状态的关系

Job Status 只保留执行结果，不记录产物路径，也不增加 artifactState、artifactCount、repositoryState 或 repositoryUID。Runner 在必需产物与 manifest 封账后写 Succeeded；完整产物集合及封账状态由 Artifact Manager 的 JobUploadManifest 提供。

RpmRepo Controller 根据 Job phase 与 labels 选批，不预查 Manifest；Artifact Manager 在物化时校验最终输入。控制器在 RpmRepo.status.repository.sourceJobNames 中记录已消费 Job，在 skippedJobNames 中记录可定位的异常 Job，不回写 Job status。Manifest digest 用于最终内容校验，uploadDigest 用于 Runner 确认封账意图，均不进入公共 Job 或 RpmRepo 状态。

## 三、关键设计取舍

| 选择 | 目的 | 代价与边界 |
|---|---|---|
| 本地文件系统与单可写实例 | 正文和元数据就近落盘，复用 rename、fsync 与硬链接 | 同一数据目录不能由多个进程并发写入；仓库和输入须位于同一文件系统 |
| 不可变正文与硬链接复用 | 物化和发布无需重复传输、复制完整 RPM | 删除只解除目录项；输入是否仍被使用由上层保证，跨文件系统不退化为复制 |
| 元数据按需读取、仅缓存活动记录 | 避免全部历史 Artifact、Manifest、日志与发布记录常驻内存 | Job 首次访问承担恢复 I/O，仓库与发布仍需启动扫描；查询和配额检查产生磁盘 I/O，容量须实测 |
| 分步持久化与明确提交点 | 在多文件操作中恢复已确认结果 | 不提供跨文件事务；必须保留上传、封账、日志及发布各自的提交顺序 |
| 两类签名独立处理 | RPM 封账冻结可复用结果，构建文件签名同步返回临时结果 | 后者信任 Signatrust 成功结果，不独立验签；两类签名的并发、摘要及重试语义不能混用 |
| 控制面与数据面分离 | Controller 管业务决策，Artifact Manager 管文件及本地任务 | 数据面不判断 Build 删除资格、跨构建引用或业务发布先后顺序 |

单可写实例约束适用于整个服务；文件签名临时根目录另有排他锁，不代表其他数据目录具备跨进程协调。路径访问、网络认证和内容公开边界见第十一章。

## 状态与数据

本地文件和持久化记录是数据面的事实来源，业务对象由 API Server 保存并由 Controller 推进。两者没有跨存储事务；数据面成功后，Controller 仍须完成状态回填，不能因回填失败重新创建另一份输入或输出。

| 对象 | 状态含义与持久化依据 | 归属与详细定义 |
|---|---|---|
| Artifact | Pending 表示尚未完成上传，Completed 表示单文件可下载，Failed 可按原上传元数据重试；最终正文与 `.artifacts/` 元数据共同用于恢复 | 上传管理层按 Project、JobName 定位；[4.1–4.2](#41-文件归属与存储布局) |
| JobUploadManifest | 仅发布 Completed 清单；`.seal.json` 冻结输入并记录签名进度，`.manifest.json` 确认最终文件集合 | 不写入 Job Status；[4.3](#43-jobuploadmanifest) |
| LogStream | Open 接收追加，Finalizing 表示封账中，Completed 表示最终日志已完成，Failed 表示失败；正文、追加索引和汇总分别持久化 | 索引界定已提交范围，汇总可恢复；[4.4](#44-logstream) |
| 过程仓 | Creating 为处理中，Ready 为可消费，Failed 记录失败，Deleting 为删除中；轻量记录与不可变仓库索引分开保存 | 按 repositoryUID 确认同一请求；[8.4–8.5](#84-标识与存储布局) |
| 正式发布 | Creating 生成正文，Prepared 等待激活，Ready 表示发布已确认，Failed/Deleting 记录失败或删除；发布记录、正文索引和 current 共同参与恢复 | Ready 历史记录不等于当前入口；[9.2](#92-标识与数据模型) |
| 构建文件签名 | 请求级处理，不保存可重放的签名结果或持久化幂等记录 | 临时文件只服务当前请求；[7.4](#74-请求生命周期与临时目录) |
| Build 停止标记 | 持久化后拒绝迟到提交和后台激活，重启及清理后仍有效 | 不替代上层停止业务写入；[10.4](#104-按-build-删除过程仓和发布仓) |

普通产物按完整文件重试，日志按 sequence 重放，构建文件签名重新提交原始文件。状态名称相同不表示确认条件相同：单文件 Completed 不等于 Manifest Completed，过程仓 Ready 也不等于正式发布入口已切换。

## 一致性与故障恢复

### 提交点与重试确认

以下汇总用于定位协议；具体校验、错误分类及恢复顺序以对应详细参考为准。

| 流程 | 持久化与确认边界 | 响应丢失或重启后的处理 |
|---|---|---|
| 普通上传 | 临时正文同步后 rename 提交最终正文，再完成元数据及目录同步 | 原幂等键重试；Pending 有最终正文时复核大小和摘要后补齐状态，不能删除已提交正文；[5.1.2](#512-可恢复提交顺序) |
| Manifest 封账 | 先冻结输入，再提交已核验的签名副本；原子写入最终 Manifest 是唯一发布点 | 先 GET 确认 uploadDigest；不存在时按原请求恢复，不能替换冻结输入或签名指纹；[5.2.1](#521-签名提交与恢复) |
| 日志追加与封账 | 正文与完整索引同步后确认追加；封账按 Finalizing 记录完成最终 Artifact | 按原 sequence 确认，恢复截断未提交尾部，正文短缺按损坏处理；[6.2](#62-实时日志) |
| 构建文件签名 | 检查输出后直接返回，没有持久化结果查询 | 超时或断连不能判断远端未执行；重试原始文件，不承诺恰好执行一次；[7.6](#76-重试中止和清理) |
| 过程仓物化 | Creating 先落盘；最终目录及索引校验通过后持久化 Ready | 按同 UID 查询或重试；恢复可补写 Ready 或重新入队，结果落盘失败不得提前确认排空；[8.9](#89-失败重试和恢复) |
| 正式发布 | 正文提交、Prepared、current 切换和 Ready 分步完成 | 按同 Build name 确认；恢复只激活符合条件的记录，不按目录时间推断最新版本，不由旧 Ready 覆盖 current；[9.5–9.6](#95-并发与失败恢复) |
| 删除 | Job 以 204 确认完成；Build 清理先持久化停止标记，202 仍需等待 | 重复调用并保留上层 finalizer；停止标记或数据清理未确认时不能推断已完成；[10.3–10.4](#103-job-数据同步删除) |

### 并发与生命周期不变量

同一数据目录只允许单可写实例。Job 锁、Manager 锁和任务去重集合只保护进程内并发，不提供多副本共享存储协调。普通上传和 RPM 封账不持有全程锁，删除前由上层停止写入并排空输入使用者；文件签名另有取消与排空流程。锁顺序及范围见 [10.1](#101-并发与锁模型)。

硬链接保留已经建立的正文引用，但不保护尚未打开的输入，也不保证元数据仍可查询。删除资格、跨构建依赖和控制面 finalizer 由对应 Controller 判断；Artifact Manager 不能仅凭目录存在或删除成功推断业务状态。清理入口和保留规则见 [10.2](#102-清理入口与生命周期)。

启动恢复不等于全量完整性审计。Completed 正文及历史 Ready 仓不在启动时全部重算摘要；存储错误与记录不存在必须区分，不能通过删除元数据、重新建记录来掩盖损坏。恢复范围见各流程协议，存储故障处理见[备份、恢复与磁盘故障](#备份恢复与磁盘故障)。

## 安全与运行边界

### 信任与访问边界

普通上传、日志写入和封账信任 Gateway 校验后的 Runner 身份，不查询当前 Job 分配；构建文件签名单独执行实时 Job/Project 授权，不能推定其他写接口具备相同限制。公开查询、下载、SSE 和活动日志读取不经过用户鉴权，内部管理接口目前没有 Token 校验，部署方必须隔离受信任组件网络。认证和接口访问范围见 [11.1](#111-runner-认证与访问边界)及[附录 A](#附录-aapi-通信矩阵)。

数据目录必须由服务独占写入。路径规范化和末级文件检查不能防御其他进程替换父目录的竞态；尚未实现完整的目录 FD 防护。签名临时数据不得暴露在公开下载目录，诊断日志不得泄漏凭据或文件正文。已有配额和未实现限制见 [11.2](#112-配额与安全)。

<a id="121-容量与性能模型"></a>

### 容量与性能模型

限额不是容量承诺。部署前按目标并发和实际 RPM 分布测量下列数据；本节示例用于估算，不是已完成压测的结论。

以一次 5000 包构建、每包一个 Job、平均 5 个 RPM（含 SRPM）为例：约产生 25000 个 RPM。若平均每个 RPM 为 10 MiB，原始 RPM 正文约 244 GiB，另加日志、索引和工作目录。失败重试、多个 spec 和历史构建都会增加实际数量。

| 项目 | 估算方法与实现约束 |
|---|---|
| 长期正文 | 按唯一文件字节数计算；物化和发布均硬链接最终 RPM，不复制数据块，不能把各目录 `du` 结果简单相加 |
| 过程仓版本 | 每版保存完整文件目录项、RPM 索引和 repodata；50 个接近完整的版本可有约 125 万个 RPM 目录项，但硬链接不产生同等数量的独立 RPM inode |
| 元数据与 inode | 每个 Artifact、每个 Job 的 Manifest/日志元数据、各版本索引和 repodata 都需要独立文件；删除正文后 inode/数据块仅在最后一个硬链接及打开引用释放后回收 |
| 签名额外空间 | 原始上传与最终签名正文各保留一份，另预留并行临时副本及失败残留；实际磁盘占用不能仅按上传配额估算 |
| 峰值磁盘 | 保留数据 + 在途上传临时正文 + 活动日志 + 并行物化/发布工作目录 + trash/隔离残留；工作目录不能跨文件系统 |
| 常驻与峰值内存 | 常驻活动任务、已访问 Job 的恢复完成标记、仓库/发布元数据路径索引、队列、认证缓存和 SSE 订阅；历史完整记录按需加载。峰值还包括并行仓库的完整 RPM 索引、单 Job Artifact 列表、日志重放与外部命令输出 |
| 子任务并发 | 封账签名全服务默认最多 8 个 worker，物化不再创建签名 worker；发布 worker 和 `createrepo_c` 另占资源 |
| 启动成本 | 不扫描 Job 产物和日志元数据，首次访问按 Job 恢复；仓库与发布记录仍需扫描，过期上传临时文件清理在后台执行 |

若单份完整仓库索引 JSON 平均每 RPM 2 KiB，25000 个 RPM 的索引约 49 MiB；Go 解码后的对象、map 和临时副本会进一步放大内存，必须实测，不能据此直接设置 49 MiB 内存限额。

压测至少覆盖空闲、多 Job 并发上传/日志、物化与发布重叠、长日志重放及大量历史记录重启。记录吞吐、请求 P95/P99、RSS 峰值、磁盘与 inode 使用、fsync 延迟、排队时间和启动到 HTTP 可用的时间。当前没有经验证的 QPS、启动时限或 SLA 承诺；容量告警阈值和资源余量由部署方根据测量结果确定。

<a id="122-可观测性与健康检查"></a>

### 可观测性与健康检查

统一使用 `klog/v2` 的结构化键值日志，默认输出到 stderr。失败 HTTP 请求记录方法、路由模板、状态码、错误码、耗时和可用的 Project、Job、Build、repositoryUID 标识；4xx 使用 `InfoS`，5xx 和 panic 使用 `ErrorS`。上传、日志封账等高频成功请求不打印访问日志。后台物化、发布、激活、状态落盘、删除和签名失败使用 `ErrorS`，记录对应操作及资源标识，结合查询 API 和持久化记录诊断。

日志不记录 Token、请求头、查询参数、请求正文、外部命令输出或原始 panic 值。底层原因只提取文件系统操作、系统错误、超时和命令退出码等安全诊断；没有可安全记录的补充原因时省略 `cause`，不输出 Go 类型名或未经处理的错误文本。

命令行接入 klog 参数，包括 `--v`、`--vmodule`、`--logtostderr`。启动和正常退出使用 `InfoS`，启动或关闭失败使用 `ErrorS`，进程退出前执行 `klog.Flush()`。klog 本身不提供自动脱敏，所有错误日志仍通过上述安全诊断提取，不能直接传入未经处理的原始 error。

启动失败的 `cause` 保留初始化阶段和代码中明确标记为安全的错误说明，包括参数校验、Gateway 认证、上传存储、RPM 签名、Manifest 封账、过程仓/发布恢复及文件签名。安全说明只使用固定文案或程序内定义的参数名、约束，不拼接实际配置值、文件路径或外部错误正文；底层错误保留用于分类，日志仅提取系统原因、JSON 格式类别或命令退出码。例如 `initialize file signing client: file signing requires --signatrust-config`。未识别的底层错误只保留外层的安全说明，提高日志级别也不会暴露原文。

审计记录 requestID、工程、Job UID、Runner、类型、keyName、输入/输出摘要、耗时和稳定错误码；
`--v=2` 在文件签名 Handler 入口立即记录 `File signing request started`（工程、Job），不等待鉴权、正文接收或签名完成；
通过鉴权、元数据校验及并发准入后，沿用请求结束时的详细审计。默认级别不记录高频成功请求。
所有失败请求由统一请求日志记录一次 `File signing request failed`，包含 HTTP 状态、稳定错误码、工程、Job、总耗时及脱敏原因，
覆盖准入前拒绝、签名失败、超时、取消和响应传输失败；客户端断连时 HTTP 状态可能仍为 200，须结合错误码判断。
文件签名返回 `403 SigningDenied` 时，日志的 `cause` 区分 Runner 归属不符、工程正在删除、工程类型标签缺失、非社区工程，以及 Gateway 拒绝读取 Job 或 Project。响应中不包含这些原因。

`GET /metrics` 暴露 `ebs_file_signing_active`、`ebs_file_signing_busy_total`、`ebs_file_signing_failures_total`、
`ebs_file_signing_cleanup_failures_total` 和按 type 汇总的 `ebs_file_signing_duration_seconds`，
不将 Job、文件名等高基数字段作为指标标签。文件签名关闭时不影响现有 readyz；启用后的配置错误阻止启动，
远端短暂故障通过任务错误和指标体现，不让 RPM、日志和下载接口一并停止服务。

每次请求 `GET /metrics` 时，对 `--data-dir` 调用一次 `statfs`，不遍历目录、不缓存结果。以下无标签 Gauge 反映整个文件系统的容量，不是制品目录独占的用量。实例由 Prometheus 采集目标区分，共享同一文件系统时不要重复累加。

| 指标 | 含义 |
| --- | --- |
| `ebs_artifact_storage_capacity_bytes` | 总容量（字节），`Blocks × Bsize` |
| `ebs_artifact_storage_available_bytes` | 普通用户可用容量（字节），`Bavail × Bsize`，不计特权用户保留块 |
| `ebs_artifact_storage_inodes` | inode 总数，`Files` |
| `ebs_artifact_storage_inodes_free` | 空闲 inode 数，`Ffree` |
| `ebs_artifact_storage_collect_success` | 本次存储采集成功为 1，失败为 0 |

`statfs` 失败时仍返回 HTTP 200 和文件签名指标，存储部分仅返回采集结果 0，不以零值替代容量和 inode 数据。下次请求重新采集。采集结果不影响健康检查或上传准入；计算剩余比例时仅使用总量大于 0 的样本。

健康检查：

```text
GET /healthz   # HTTP 监听后固定返回 200
GET /readyz    # HTTP 监听后固定返回 200
```

仓库与发布的必要恢复及签名初始化在 HTTP 监听之前执行，期间探针无法连接。Job 产物和日志在首次相关访问时恢复，不阻塞监听；过期上传临时文件在后台清理，不阻塞就绪。监听后两项探针都不持续检查存储可用性、current 指针或后台 worker 健康，也没有停机状态切换；不能把 `/readyz` 的 200 视为所有业务依赖正常。

<a id="123-备份恢复与磁盘故障"></a>

### 备份、恢复与磁盘故障

备份覆盖同一时间点的整个 `dataDir`：Job 内的 `.artifacts/`、`.manifest.json`、`.seal.json` 及目标仓内的 `history/{buildName}/.records/`、`releases/.records/`、Project 级的 `.stopped/`、正文、活动日志索引、仓库/发布索引、current 链接及未完成任务相关目录。只备份元数据或只备份 `repositories` 不能恢复完整上传与执行状态。配置、验证公钥及签名凭据按部署安全策略独立备份，不混入可公开下载目录。

当前没有在线备份屏障和后台 worker 排空保障。可执行的冷备流程是停止接收请求、停止服务并确认进程已退出，再创建文件系统快照或保留硬链接、符号链接和权限的备份；不要把运行期逐目录复制视为一致性备份。恢复到单可写实例、相同文件系统布局和权限，使用匹配的签名配置；启动恢复后抽查下载、Manifest、过程仓和稳定入口，再恢复流量。备份周期决定 RPO，扫描恢复耗时决定 RTO，需在部署验收中实测。

磁盘满或只读时，写入可能连 Failed 元数据也无法持久化；此时以最后成功落盘的记录为准，不能因内存中处理失败就宣称已终态。运维先暂停新增写入、释放可确认的空间或修复存储，再查询或幂等重试原任务；避免直接删除未知工作目录、当前发布版本或唯一输入。自动清理范围以第十章为准，不承诺通过 TTL 自动解决磁盘满。

Job 元数据损坏只阻止该 Job 的相关访问，不阻止服务就绪或其他 Job；仓库与发布元数据损坏仍可能使启动恢复失败。保留原始现场，从一致性备份恢复，或按明确的对象范围人工修复；不能删除元数据后扫描目录推断“最新版本”。没有历史 Ready 全量校验不代表能检测所有位损坏，完整性审计属于运维补充措施。

### 升级、停止与回滚

服务升级必须保持单可写实例约束，不能让新旧进程同时写入同一 dataDir。当前退出路径先停止文件签名，再执行有期限的 HTTP 关闭，并在退出时关闭业务模块；这不等于已有服务级 worker 排空、全部结果落盘及 readiness 停机切换协议。升级前由部署侧停止新增请求和上层提交，确认旧进程退出，并按前述冷备条件保存一致性备份；未完成任务仍按各流程的持久化记录恢复。

| 检查范围 | 升级及回退前提 |
|---|---|
| API 与调用方 | 对照上传、封账、日志、签名及内部管理接口，核验 Runner、Controller 和 Gateway 的请求、响应及错误处理；不能仅凭新服务能启动判断调用方兼容 |
| 持久化格式 | 当前记录写入 schemaVersion=1，读取不按版本拒绝记录；这不保证旧版本能解释新字段、状态或目录布局。不支持版本的拒绝或隔离策略仍待实现，升级前需验证目标版本读取现有数据及恢复未完成任务 |
| RPM 签名配置与凭据 | 保留冻结输入对应的签名指纹及匹配配置；配置变化可能使未完成封账或物化返回 SigningConfigurationChanged，不能通过更换输入或跳过签名继续完成 |
| 构建文件签名与脚本 | Signatrust 客户端成功确认适配依赖固定版本；升级客户端须重新验证输出格式及 EFI/KO/IMA 结果，同时核验 Runner 代理和默认 Script 适配，不以 RPM 签名通过替代该验证 |
| 回滚数据与服务版本 | 尚无旧版本读取新版本写入数据的完整兼容验证，不承诺直接降级。若不能证明兼容，应停止写入，恢复匹配版本、配置、凭据和升级前一致性备份；恢复备份会丢弃备份点之后的写入，需由部署方确认影响 |

服务版本回滚与正式仓库版本切换是不同操作。发布构建删除通过内部回滚接口切换到明确指定的上一版或撤销发布；不能以重放历史 Ready 请求切换 current，也不能手工选择目录中“最新”版本代替发布恢复协议。

升级验收须覆盖存量数据读取、未完成上传/封账/日志/物化/发布的恢复，以及匹配版本的备份还原；这些是待验证条件，不代表已经完成兼容测试。部署命令以 [Kubernetes 部署指南](../../../deploy/kubernetes/README.md)为准，本节只定义运行前提。

## 详细参考与验收

以下保留原有协议编号，便于按接口、状态和故障场景定位；完整结构、请求样例、错误分支及配置集中在此分区。前部概览不替代这些协议，也不改变调用方契约。

### 四、数据模型与存储布局

本章定义产物与日志记录；仓库和发布模型分别见 8.5、9.2，公共请求响应类型见附录 B。

#### 4.1 文件归属与存储布局

产物由上传管理层关联到具体的一次 Job 执行。`project` 和 `jobName` 来自请求路径，唯一标识一次 Job，确定正文目录、Manifest 和日志流。Runner Token 用于上传认证；Artifact 本身只记录文件信息，不保存 Project、JobName 或 RunnerName。

存储键由服务端生成：

```text
artifacts/{project}/jobs/{jobName}/{safeRelativePath}
```

服务对 `relativePath` 进行词法规范化后生成 `safeRelativePath`，具体校验见 4.6。同一个 Job 中的 `safeRelativePath` 必须唯一，已存在时只有上传元数据相同的幂等重试可以返回原 Artifact。

本地后端以 `--data-dir` 为根目录，将存储键映射为正文路径。上传中的文件写入 `${dataDir}/artifacts/{project}/jobs/{jobName}/.uploads/{artifactID}.tmp`，校验完成后在同一文件系统内原子重命名到最终路径。当前使用路径拼接及普通文件系统调用，部分读取会检查末级文件类型，但未实现以目录 FD 为根的全链路解析；父目录符号链接和检查后替换的竞态仍需加固。数据目录必须由服务独占写入，不允许不可信进程修改目录结构。

Artifact、日志流元数据和上传清单按 Job 聚合存储，普通产物及日志封账生成的 Artifact 使用相同目录结构：

```text
${dataDir}/artifacts/{project}/jobs/{jobName}/
├── .uploads/
│   └── {artifactID}.tmp            # 上传临时正文
├── packages/                       # 原始 RPM 正文，包含 src.rpm
├── logs/
│   ├── combined.log                # 实时正文，封账后重命名为 container.log
│   ├── container.log               # 封账日志
│   ├── .combined.index.jsonl        # 分块索引，支持恢复和重放
│   └── .combined.json               # 日志流状态
├── .signed/
│   └── {artifactID}.rpm            # 已核验签名副本
├── .signing/                       # 签名临时工作文件
├── .quarantine/
│   └── {artifactID}.corrupted       # 损坏正文隔离
├── .manifest.json                  # Job 上传清单
├── .seal.json                      # 封账输入及恢复进度，封账成功后移除
└── .artifacts/
    └── {artifactID}.json            # 产物元数据
```

Job 的内部路径统一保留给服务使用，普通上传不得占用这些路径或其子路径，也不得占用对应的原子写入临时文件名：

| 路径 | 用途与读取边界 |
|---|---|
| `.artifacts/`、`.uploads/` | Artifact 元数据与上传临时正文，按 Project、JobName、artifactID 定位 |
| `.manifest.json`、`.seal.json` | 最终清单与封账恢复进度；清单经 API 查询，检查点在封账成功后移除 |
| `.signing/`、`.signed/` | 不共享原始 inode 的签名工作副本及核验后的最终 RPM；仅成功封账的清单可公开其正文 |
| `.quarantine/` | Pending Artifact 恢复时发现损坏正文的隔离目录，不提供下载 |
| `logs/combined.log`、`logs/container.log`、`logs/.combined.json`、`logs/.combined.index.jsonl` | 日志流正文、索引与状态；禁止将 `logs` 本身写成文件，其它日志文件仍可普通上传 |

隐藏元数据不作为 Artifact 列出或下载，下载接口按 Artifact 记录定位正文，不开放整个 Job 目录。签名不覆盖原始上传正文；最终清单决定下载和物化使用原始正文还是 `.signed/{artifactID}.rpm`，提交及恢复见 5.2.1。仓库与发布记录的布局见 8.4，文件签名临时目录另见 7.4。

Artifact 元数据按 Project、JobName、artifactID 直接定位文件，不保留全局 Artifact 缓存、归属索引或上传幂等索引。查询、配额、路径冲突和上传幂等判断只读取当前 Job 的 `.artifacts/` 目录；Manifest 封账和物化读取按清单中的 ID 读取对应文件。元数据仅在本次调用期间保留，读写及检查后写入仍由 Job 锁串行保护。

启动不遍历 Job 产物和日志元数据。每个 Job 的首次上传、查询、下载、日志读取/追加/封账或 Manifest 读取/封账，在对应 Job 锁内先恢复 `.artifacts/` 中的 Artifact，再恢复 `logs/.combined.json` 对应日志；仓库物化读取 Manifest 也经过该入口。仅检查该 Job 的直接元数据，不递归扫描其它正文或目录。Completed 产物和日志不在恢复时重算正文摘要，Manifest 仍按需读取。

只有恢复成功才保留进程内的轻量完成标记，不缓存完整历史记录；后续请求跳过恢复扫描，避免把正在接收正文的 Pending 上传误判为崩溃残留。不存在且未创建数据的 Job 不保留标记。标记随访问过的 Job 数增长，删除成功时移除，重启后重新按需建立；不能在进程运行中随意淘汰，否则可能重置活动上传。上传元数据写入异常（5.1.2）和日志写入中断各自记录恢复标记，不重置整个 Job。

恢复发生 I/O 或元数据读取错误时，不标记完成，也不继续业务读写；HTTP 返回 `503 StorageError / retryable=true`、`Retry-After: 5`，不伪装为空日志或不存在。下次请求重试恢复，同 Job 串行等待，其他 Job 不受全局锁阻塞。首个请求承担该 Job 的元数据读取、未完成正文校验和日志索引恢复开销。删除不依赖恢复，按 10.3 直接清理，损坏元数据不能阻止删除。

上传前及提交正文前，在 Job 锁内检查 Manifest 和封账记录；输入冻结后不再允许增加或完成新的上传，已完成 Artifact 的相同上传请求仍返回原始回执。只有文件不存在才视为无记录，JSON 损坏、归属不匹配和 I/O 错误均阻止写入。清单 GET 对尚未成功封账返回 404，对读取失败返回存储错误，不返回空清单。

元数据先写入临时文件并 `fsync`，再原子重命名，最后 `fsync` 父目录；单可写实例是该本地一致性模型的前提。

RPM 路径使用 `packages/{fileName}`，例如 `packages/kernel-6.6.rpm`。日志使用 `logs/` 作为一级目录。

以下结构说明持久化字段和 JSON 契约；名称用于设计表达，不要求实现新增同名包装类型。Go 实现可以增加不序列化的锁、文件句柄和内存索引字段，但不得改变已持久化字段的语义。请求 JSON 解码拒绝未知字段；持久化记录读取的校验范围见 4.6。

公共类型：

```go
type Timestamp = time.Time // JSON 使用 RFC3339Nano UTC，例如 2026-08-12T02:30:00.123Z

type ArtifactCategory string

const (
	ArtifactCategoryArtifact ArtifactCategory = "artifact"
	ArtifactCategoryLog      ArtifactCategory = "log"
)

type ArtifactState string

const (
	ArtifactPending   ArtifactState = "Pending"
	ArtifactCompleted ArtifactState = "Completed"
	ArtifactFailed    ArtifactState = "Failed"
)
```

#### 4.2 Artifact

```go
type Artifact struct {
	SchemaVersion  int              `json:"schemaVersion"`
	ID             string           `json:"id"`
	Category       ArtifactCategory `json:"category"`
	FileName       string           `json:"fileName"`
	RelativePath   string           `json:"relativePath"`
	ContentType    string           `json:"contentType,omitempty"`
	Size           int64            `json:"size"`
	SHA256         string           `json:"sha256"`
	StorageKey     string           `json:"storageKey"`
	IdempotencyKey string           `json:"idempotencyKey,omitempty"`
	State          ArtifactState    `json:"state"`
	Failure        *FailureInfo     `json:"failure,omitempty"`
	CreatedAt      Timestamp        `json:"createdAt"`
	UpdatedAt      Timestamp        `json:"updatedAt"`
	CompletedAt    *Timestamp       `json:"completedAt,omitempty"`
}
```

`category` 首版支持：

| 值 | 说明 |
|----|------|
| `artifact` | RPM、仓库、ISO 等正式构建产物 |
| `log` | 完整日志文件 |

首版只接受 `artifact` 和 `log`，其他 category 返回 `422 UnsupportedArtifactCategory`。

普通 Artifact 上传的实际状态迁移：

```text
新请求 -> Pending -> Completed
             |
             +----> Failed
Failed -> Pending（相同上传元数据重试）
```

`Pending` 表示上传尚未完成，接收正文期间也保持该状态。
最终正文已提交但元数据未完成时，重试或首次访问恢复可补写 `Completed`，详见 5.1.2。
只有 `Completed` Artifact 可以公开下载。

`ID`、路径、大小、摘要、`StorageKey` 和 `IdempotencyKey` 创建后不可变；上传管理层维护的 Job 归属也不可变。`IdempotencyKey` 仅用于普通文件上传，由服务端根据请求填写；日志流封账产生的 Artifact 不设置。`Size` 必须大于等于 0；`SHA256` 是 64 位小写十六进制，不带 `sha256:` 前缀。`FileName` 用于展示，当前不校验其是否等于 `RelativePath` 的最后一段。`StorageKey` 仅由服务端生成，不接受客户端赋值，也不在普通列表响应中用于构造本地路径。

#### 4.3 JobUploadManifest

Artifact Manager 使用本地持久化的 Job 上传清单记录一次 Job 的完整文件集合，不在 ebs-apiserver 中新增资源。单个 Artifact 的 `Completed` 只表示原始文件上传完整；`JobUploadManifest.Completed` 表示全部文件可用，且已完成部署配置要求的 RPM 签名和验签。

```go
type ManifestState string

const ManifestCompleted ManifestState = "Completed"

type ManifestFile struct {
	ArtifactID   string           `json:"artifactID"`
	RelativePath string           `json:"relativePath"`
	Category     ArtifactCategory `json:"category"`
	Size         int64            `json:"size"`
	SHA256       string           `json:"sha256"`
	Required     bool             `json:"required"`
}

type JobUploadManifest struct {
	SchemaVersion      int            `json:"schemaVersion"`
	Project            string         `json:"project"`
	JobName            string         `json:"jobName"`
	RunnerName         string         `json:"runnerName"`
	Files              []ManifestFile `json:"files"`
	Digest             string         `json:"digest,omitempty"`
	UploadDigest       string         `json:"uploadDigest"`
	SigningFingerprint string         `json:"signingFingerprint,omitempty"`
	State              ManifestState  `json:"state"`
	Failure            *FailureInfo   `json:"failure,omitempty"`
	CreatedAt          Timestamp      `json:"createdAt"`
	UpdatedAt          Timestamp      `json:"updatedAt"`
	CompletedAt        *Timestamp     `json:"completedAt,omitempty"`
	ExpiresAt          *Timestamp     `json:"expiresAt,omitempty"`
}
```

清单封账流程：

```text
无清单 -> 校验并冻结上传集合 -> 可选签名及验签 -> 原子提交 Completed
Completed -> Completed（相同原始上传集合的幂等请求）
```

每个 `(project, jobName)` 最多只能有一个 Manifest 成功进入 `Completed`；清单完成后不可增加、删除或替换文件。封账校验及重复请求行为见 5.2。

`uploadDigest` 对 Runner 提交的原始上传集合计算，用于完成请求重放和结果未知确认；`digest` 对最终 `files` 计算，用于验证封账内容。两者使用下述相同规范化算法；未启用签名时两者相等。`signingFingerprint` 是冻结输入时确定的部署公钥完整指纹，关闭签名时为空，调用方不能指定或覆盖。`Files` 中 RPM 的大小和摘要描述最终签名文件，其他条目保持原上传值；Artifact ID、路径、类别和 required 不变。原始 Artifact 元数据和上传回执保持不变，不用最终摘要覆盖上传幂等依据。

`Files` 至少包含一个条目，并按 `relativePath` 排序持久化；`artifactID` 和 `relativePath` 在清单内都必须唯一。输入校验失败不冻结集合，调用方可补传后重试；冻结后的签名失败保留封账恢复记录，不生成可供消费的 Manifest。Manifest 仅保留 `Completed` 状态，尚未成功封账时查询返回不存在，不代表此前完成请求已取消。

摘要输入逐项使用 UTF-8 编码，数字使用不带前导零的十进制，布尔值使用 `true/false`：

```text
artifact-manifest-v1\n
relativePath\0artifactID\0category\0size\0sha256\0required\n
...
```

`Digest` 和 `UploadDigest` 均表示为 `sha256:<64位小写十六进制>`。

#### 4.4 LogStream

```go
type LogStreamState string

const (
	LogOpen       LogStreamState = "Open"
	LogFinalizing LogStreamState = "Finalizing"
	LogCompleted  LogStreamState = "Completed"
	LogFailed     LogStreamState = "Failed"
)

type LogChunkRecord struct {
	Sequence    int64  `json:"sequence"`
	StartOffset int64  `json:"startOffset"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type LogStream struct {
	SchemaVersion  int            `json:"schemaVersion"`
	Project        string         `json:"project"`
	JobName        string         `json:"jobName"`
	RunnerName     string         `json:"runnerName"`
	Stream         string         `json:"stream"`
	State          LogStreamState `json:"state"`
	NextSequence   int64          `json:"nextSequence"`
	CommittedBytes int64          `json:"committedBytes"`
	ArtifactID     string         `json:"artifactID,omitempty"`
	FinalSize      *int64         `json:"finalSize,omitempty"`
	FinalSHA256    string         `json:"finalSHA256,omitempty"`
	Failure        *FailureInfo   `json:"failure,omitempty"`
	CreatedAt      Timestamp      `json:"createdAt"`
	UpdatedAt      Timestamp      `json:"updatedAt"`
	CompletedAt    *Timestamp     `json:"completedAt,omitempty"`
}
```

首版 `Stream` 只能是 `combined`。`NextSequence` 初始为 0，`CommittedBytes` 初始为 0。`LogChunkRecord` 使用 JSON Lines 追加式索引文件持久化，不在每次追加时整体重写进 `LogStream` JSON；记录必须满足 sequence 连续、offset 连续，且 `StartOffset+Size` 不超过 `CommittedBytes`。

索引文件每行是一个完整、紧凑的 JSON 对象，以单个 `\n` 结束，不允许空行、注释或跨行 JSON：

```jsonl
{"sequence":0,"startOffset":0,"size":1024,"sha256":"a1b2..."}
{"sequence":1,"startOffset":1024,"size":2048,"sha256":"c3d4..."}
```

字段顺序不是读取协议的一部分；实现必须按 JSON 字段名解析并拒绝未知字段。`sha256` 是对应 chunk 解压后正文的 64 位小写十六进制摘要。索引只能追加，不能就地修改已有记录。

#### 4.5 上传幂等

整文件上传的幂等键保存在 Artifact 元数据中，不创建独立幂等记录。上传时在 Job 锁内读取当前 Job 的 Artifact 元数据，按 `idempotencyKey` 查找已有记录；相同作用域和 key 只能对应一个 Artifact，重启后仍能识别重复请求。

重复请求须与原 Artifact 的 `category`、`fileName`、规范化后的 `relativePath`、`contentType`、`size` 和 `sha256` 逐项一致；不比较 multipart boundary、header 顺序或文件正文。

创建 `Pending` Artifact 时必须持有 `(project,jobName)` 对应的 Job 锁，并先持久化元数据再读取正文。相同作用域和 key 的并发请求只能有一个进入正文读取阶段。`Failed` Artifact 保留幂等键，允许上传元数据相同的请求复用原 Artifact ID 整文件重传。

#### 4.6 通用格式与校验约束

| 字段 | 约束 |
|------|------|
| `schemaVersion` | 写入固定为 1；当前持久化记录读取不按版本拒绝记录，也不拒绝未知字段 |
| `id` | 服务端生成，Artifact 为 `art_` 加 16 个随机字节的小写十六进制编码 |
| `project`、`jobName` | 1–128 字节，仅允许字母、数字、`-`、`_`、`.`，不能为 `.` 或 `..` |
| `runnerName` | 来自 Gateway 认证结果，客户端请求正文不得提供 |
| `relativePath` | 拒绝绝对路径、反斜杠、NUL、CR、LF；Clean 后不得为 `.`、`..` 或以 `../` 开头，长度不超过 1024 字节；内部空段和可消解的 `..` 会被规范化 |
| `fileName` | 非空，不超过 255 字节 |
| `contentType` | 仅用于展示，不作为可信文件类型；当前无独立长度校验 |
| `size`、offset | `int64` 非负数，并受部署配额限制 |
| 单文件 SHA-256 | 64 位小写十六进制；Manifest digest 使用 `sha256:` 前缀 |
| `idempotencyKey` | 非空，不超过 128 字节；当前不额外校验字符集或空白，同一作用域内唯一 |

持久化记录的不可变字段不得通过更新接口修改。状态更新必须验证合法状态转换；失败记录不得包含 Token、文件正文、绝对本地路径或敏感签名材料。

<a id="六上传-api"></a>

### 五、上传、封账与下载

Artifact API 使用独立前缀：

```text
/artifacts/v1
```

#### 5.1 上传 Artifact

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts
Authorization: Bearer <runner-token>
Idempotency-Key: <uuid>
Content-Type: multipart/form-data; boundary=...
```

请求按顺序包含 `metadata` 和 `file` 两个 form-data part。`metadata` 必须位于 `file` 之前，使用 `application/json`，结构为 `UploadArtifactMetadata`；`file` 使用 `application/octet-stream`：

```json
{
  "category": "artifact",
  "fileName": "kernel-6.6.rpm",
  "relativePath": "packages/kernel-6.6.rpm",
  "contentType": "application/x-rpm",
  "size": 183746291,
  "sha256": "d6f4..."
}
```

成功返回 `UploadArtifactResponse`：

```json
{
  "artifact": {
    "id": "art_01...",
    "state": "Completed",
    "relativePath": "packages/kernel-6.6.rpm",
    "size": 183746291,
    "sha256": "d6f4..."
  }
}
```

服务先验证 Runner Token、上传元数据和配额，再按 5.1.2 登记 Pending、流式接收并提交正文。普通上传不提供进度查询、断点续传或中止接口；Runner 保留本地文件，使用相同 `Idempotency-Key` 整文件重传。提交前后的失败处理以 5.1.2 为准，不能统一删除已经提交的最终正文。

Artifact 元数据持久化 `idempotencyKey` 和上传元数据，所在目录提供 Project 和 JobName，共同确定幂等作用域。相同键且上传元数据逐项一致时：已有 Artifact 为 `Completed` 则直接返回原结果；仍有上传请求进行中则返回 409 `UploadInProgress`；前次失败或中断则清理旧临时文件并允许整文件重传。相同键但上传元数据不一致时返回 409 `IdempotencyConflict`。

返回原 Completed Artifact 时无需读取本次重复上传的完整正文。Runner 校验成功回执后可以接受发送管道被提前关闭；遇到 `UploadInProgress` 时使用原幂等键和元数据退避重试，不将其他 409 一律视为可重试错误。回执校验和重试规则见 [Runner 设计 8.3.4、8.5](runner.md)。

##### 5.1.1 Multipart 解析限制

首版 multipart 请求必须满足：

- 恰好包含一个名为 `metadata` 的 part 和一个名为 `file` 的 part，不允许额外、重复或嵌套 multipart part。
- `metadata` 必须是第一个 part，`file` 必须是第二个且为最后一个 part；服务必须在读取文件正文前完成 metadata、鉴权、配额和幂等检查。
- `metadata` 的 `Content-Type` 必须是 `application/json`，解码时拒绝未知字段和尾随 JSON 数据；正文大小不得超过 `--max-metadata-size`。
- `file` 的 `Content-Type` 必须是 `application/octet-stream`。multipart 文件名仅用于协议兼容，不能覆盖 metadata 中的 `fileName`。
- 单个 part 的 header 数量、单行长度和总大小受附录 C的内部常量限制，拒绝重复的 `Content-Disposition` 及 header 中的 NUL、CR、LF。
- 整个请求使用 `MaxBytesReader`，上限为 `max-file-size + max-metadata-size + 1 MiB`；文件正文最多读取声明大小加 1 字节，再核对实际大小和摘要。校验错误的 HTTP 分类见附录 B.4。
- 请求可以不带总 `Content-Length`，服务以实际流式读取和校验为准。
- file 正文允许为 0 字节；到达 multipart 结尾时实际大小必须严格等于 metadata.size。
- 临时文件使用服务端生成的 Artifact ID 并以独占方式创建，禁止覆盖现有临时文件，不使用客户端文件名拼接路径。
- HTTP 请求头读取超时为 10 秒。普通上传的请求 context 和 HTTP 正文读取共用 `--upload-timeout` 的绝对截止时间，覆盖 metadata、文件流和 multipart 结束边界，不随读取进度续期。未限制最低上传速率。

首个 metadata 或第二个 file part 的格式、顺序、header 校验失败返回 `400 InvalidMultipartRequest`；metadata 解码或字段校验失败返回 `422 InvalidArtifactMetadata`。非超时的文件读取异常、大小或摘要不符，以及 file 后仍有额外 part，返回 `422 ArtifactChecksumMismatch`，不统一返回 413。

##### 5.1.2 可恢复提交顺序

整文件上传不是跨多个文件的原子事务。实现必须使用以下固定、可重放的提交顺序，以最终正文的原子 rename 作为正文提交点：

1. 在 Job 锁内检查 `(project,jobName,idempotencyKey)` 并原子写入含上传元数据和最终 `StorageKey` 的 `Pending` Artifact；用 Pending 登记阻止重复上传，之后释放 Job 锁，锁范围见 10.1。
2. 以独占方式创建 Job 目录下的 `.uploads/{artifactID}.tmp`，流式写入并计算大小和 SHA-256。
3. 校验成功后对临时正文执行 `fdatasync`。
4. 重新获取 Job 锁并检查 Manifest，允许提交时将临时正文原子 rename 到最终 `StorageKey`，随后 `fsync` 最终正文的父目录；该 rename 是正文提交点。
5. 原子更新 Artifact 元数据为 `Completed`，设置 `CompletedAt` 并 `fsync` 元数据父目录。
6. 释放 Job 锁，返回成功响应。

步骤 4 之后任何失败都不能删除最终正文；服务应返回可重试错误，由相同幂等键请求或重启后的首次 Job 访问补齐元数据。步骤 4 之前失败则关闭并删除临时正文，将 Artifact 标记为 `Failed`，允许上传元数据相同的请求整文件重传。

上传元数据原子写入报错时，磁盘上可能仍是 `Pending`，也可能已完成替换。若 `Failed` 写入失败，优先返回可重试的 `503 StorageError`。对已恢复的 Job，进程记录写入结果不确定的 Artifact ID；下次访问在 Job 锁内仅重读这些记录，按下表修复仍为 `Pending` 的条目，不处理其他在途上传。恢复失败保留标记并按 4.1 重试，成功或删除 Job 后清除标记；进程重启后由首次访问恢复。

按 4.1 首次恢复 Job 时，只校验该 Job 带有幂等键且处于 `Pending` 的 Artifact 正文；`Completed` 和 `Failed` Artifact 读取后即释放，不重新计算正文摘要。未完成上传按以下规则恢复：

| 现场状态 | 恢复动作 |
|----------|----------|
| Pending Artifact + 临时正文 | 删除临时正文，将 Artifact 标记为 Failed，允许上传元数据相同的请求整文件重传 |
| Pending Artifact + 最终正文 | 完整读取后复核大小和 SHA-256；匹配则补写 Completed，确认不匹配才隔离正文并写入 Failed/Corrupted |
| 最终正文暂时不可读或隔离操作失败 | 保留 Pending 和临时正文，返回可重试的 `503 StorageError`，下次访问重新恢复 |
| 只有临时正文 | 超过 `--temporary-upload-ttl` 后删除 |

已完成上传的幂等重放仍须校验最终正文。打开或读取失败（如权限不足、I/O 中断）不等于文件缺失或摘要不符。提交结果无法确认时登记该 Artifact ID 待恢复；重放遇到读取异常时保留原状态，不覆盖正文。全面历史完整性检查不阻塞启动；隔离目录中的正文只能由后台审计或管理员处理。

<a id="62-提交并完成-job-上传清单"></a>

#### 5.2 提交并完成 Job 上传清单

Runner 完成全部单文件上传后提交最终清单：

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete
Authorization: Bearer <runner-token>
Content-Type: application/json
```

```json
{
  "files": [
    {
      "artifactID": "art-01...",
      "relativePath": "packages/kernel-6.6.rpm",
      "category": "artifact",
      "size": 183746291,
      "sha256": "d6f4...",
      "required": true
    }
  ]
}
```

请求中的大小和 SHA-256 始终来自原始上传回执，Runner 不负责生成或预测签名后的摘要。服务先在 Job 锁内对 `(project, jobName)` 执行输入校验，锁模型见 10.1：

1. Runner Token 仍然有效；使用 URL 的 Project 和 Job 定位元数据目录，已有 Manifest 的归属与该作用域一致。
2. 扫描 `.artifacts/` 时直接按 Artifact ID 组织回执。首次访问时复用恢复结果，每次封账校验最多扫描一次，不重建索引。
3. 该 Job 的任一产物仍为 `Pending` 时，即使未列入清单，也返回 `409 ManifestInProgress`。
4. 按路径排序后检查相邻路径是否重复，每个 Artifact ID 只能匹配一次。按此顺序核对 `Completed` 原始回执的路径、类别、大小和 SHA-256，并关联后续签名和正文校验。
5. 该 Job 尚未由不同内容完成 Manifest。

验证成功后按 4.3 计算 `uploadDigest`，冻结输入与当前签名指纹，再按 5.2.1 完成签名和最终清单提交。请求同步等待，只有 `Completed` 落盘后返回 HTTP 200；不返回表示已封账的提前成功响应，也不增加独立签名接口或 Runner 签名开关。无 RPM 或关闭签名时直接完成普通封账。

相同 Job、相同 `uploadDigest` 的已完成请求返回原结果，不再次签名；不同输入返回 `409 ManifestConflict`。正在执行的同输入请求返回 `409 ManifestInProgress / retryable=true`，附 `Retry-After: 5`。签名队列满时返回 `503 SigningBusy / retryable=true`，同样附带重试提示。完成接口以 Project 与 Job 名称为幂等作用域，不增加独立幂等键。调用方退避重试仍受自身后处理总期限限制。

```json
{
  "state": "Completed",
  "artifactCount": 1,
  "digest": "sha256:final-content-digest",
  "uploadDigest": "sha256:original-upload-digest",
  "signingFingerprint": "<configured-full-public-key-fingerprint>"
}
```

清单完成后禁止为该 Job 创建或完成新的 Artifact 上传。该接口是一次 Job 产物集合的唯一封账边界，不能通过扫描当前已有 Artifact 推断上传是否结束。

##### 5.2.1 签名、提交与恢复

1. 校验通过后先原子持久化 `.seal.json`，记录规范化的原始文件集合、`uploadDigest`、签名指纹及已完成文件的最终大小和摘要。它是内部恢复记录，不是另一个可选 Manifest；同一 Job 仅一个冻结输入，同输入失败可重试，不允许替换输入或密钥。
2. 释放 Job 锁，将 `category=artifact`、位于 `packages/` 下且扩展名为 `.rpm`（不区分大小写）的二进制 RPM 和 SRPM 纳入签名。其他产物和日志不签名；格式非法的 RPM 明确失败。只包含日志的清单无需调用签名后端。
3. 每个任务流式复核原始大小和摘要，创建不共享 inode 的私有副本，签名、验签并确认完整密钥指纹。复核 NEVRA、架构、来源 spec、Provides 和 Requires 未改变，计算最终大小和 SHA-256。签名后副本也受单文件和 Job 配额限制，不一次性读入内存。
4. 每个成功副本 fsync 后以不覆盖语义提交到 `.signed`，再原子保存该文件的恢复进度。已有副本只能经验签、身份及摘要核验后复用；已记录进度的副本丢失或损坏时明确失败，不重新签名替换。不能仅凭文件存在判断成功，也不能对已提交副本再次原地签名。
5. 所有文件成功后重新获取 Job 锁，核对冻结输入、签名指纹与全部最终文件，从最终元数据生成 Manifest。原子写入 `.manifest.json` 是唯一发布点；此前签名副本不可公开下载或用于物化，之后不可变。原始 Artifact 保留供上传幂等校验，完成响应及后续 GET 返回相同 `uploadDigest` 和最终 `digest`。
6. 超时、断连、取消或崩溃不代表封账失败已确定。Runner 先 GET 唯一 Manifest：仅 `Completed` 且 `uploadDigest` 与本地原请求匹配才确认成功；404 时用原请求重试，不把签名后的文件摘要与本地未签名文件逐项比较。服务不因重复请求创建第二套签名任务。
7. 重启不加载历史 Manifest 常驻内存。下一次相同完成请求按需读取 `.seal.json` 恢复，已提交 Manifest 优先返回；已提交签名副本但恢复记录未更新时核验后补记，未提交临时副本可重建。当前配置指纹与冻结指纹不一致时返回 `503 SigningConfigurationChanged / retryable=true`，等待恢复配置，不改签名策略。

签名命令不持 Store 全局锁。全服务共用默认 8 个 worker 和有界等待队列（内部默认 100 个文件任务），按容量逐项派发，不为每个 Job 新建完整 worker pool。排队不占单 RPM 签名超时，但计入本次封账请求总期限；`--upload-timeout` 同时限制服务端单次封账处理，Runner 的后处理总期限限制跨请求重试。服务停止时取消在途签名并保留恢复记录，不依赖退出前最后一次写入才能恢复。

| 封账失败 | 处理 |
|---|---|
| 原始清单与上传记录不匹配 | `422 ArtifactMismatch`；不冻结新输入，可补传后重试 |
| RPM 非法、签名验证失败或身份改变 | `422 PackageMetadataInvalid`、`SignedPackageVerificationFailed` 或 `SignedPackageMetadataMismatch`；不可自动重试，不提交 Manifest |
| 后端不可达、命令超时、临时 I/O 或磁盘不足 | `503 SigningBackendUnavailable`、`StorageError` 或 `InsufficientStorage`；`retryable=true`，保留输入及已核验副本 |
| 签名后超出文件或 Job 配额 | `413 ArtifactLimitExceeded`；不提交 Manifest，不退化为无签名 |

签名失败不改变业务执行结果，但 Runner 在后处理期限内不能确认封账成功时按现有规则将 Job 标记为失败。成功封账后清理 `.seal.json` 和临时目录，不能清理仍被最终 Manifest 使用的 `.signed` 文件；失败时保留原始正文、已核验副本及恢复记录供重试。未登记成功的临时副本在请求结束时清理，崩溃遗留在同 Job 下次恢复时清理。此流程不新增 Artifact/Manifest TTL；按 Job 删除的范围、调用前提和并发边界统一见 10.3。已建硬链接的仓库不受原始或签名产物目录后续删除影响。

##### 5.2.2 签名后端

签名策略仅由 Artifact Manager 部署配置决定，Job、Project、Runner 和封账请求不能指定后端、程序或密钥。模式为 `disabled`（默认）、`local-gpg` 或 `signatrust`；不签名 `repomd.xml`、updateinfo 或任意代码文件。

本地模式调用固定的 `rpmsign --resign`。私钥和口令由 Artifact Manager 进程可访问，不构成独立隔离边界；密钥以受限权限挂载，口令从受保护文件或签名代理读取，不通过参数、普通环境变量或日志传播。Signatrust 模式调用客户端的 RPM/PGP 签名能力（`--file-type rpm --key-type pgp`），地址、TLS 凭据及 `key-name` 固定于部署配置，私钥由远端平台持有；客户端传送 RPM 正文产生的网络流量仍然存在。两种后端均使用参数数组、受限环境和超时，不拼接 shell 命令。

`--release-public-key` 提供签名验证使用的公钥。启动配置无效时拒绝启动；签名结果必须使用该公钥验证并核对完整指纹。指纹在封账时冻结，后端名称不写入 Manifest；相同指纹允许切换实现后端。密钥轮换应等待在途 Build 结束，跨密钥继承需从空基础仓重新完整构建。物化及正式发布的指纹一致性规则见 8.7.1。

<a id="63-查询-job-上传清单"></a>

#### 5.3 查询 Job 上传清单

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/manifest
```

接口返回该 Job 唯一清单的状态、最终文件列表、`uploadDigest`、`digest` 和签名指纹。仓库物化只使用 `Completed` 清单；RpmRepo Controller 不预查该接口，也无需记录摘要。Runner 使用 `uploadDigest` 确认原始封账意图，其他消费者使用最终文件元数据。消费者不得直接读取本地元数据文件。

#### 5.4 查询 Job 产物

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts
```

返回该 Job 的全部 Completed Artifact，支持按 `category` 过滤；排序和列表结构见 B.1。

产物列表、单件读取与过程仓物化在 Job 锁内各读取一次 Manifest，校验封账状态和摘要，不跨请求缓存。列表复用扫描得到的回执索引，单件读取只匹配目标 ID。核对类别和逻辑路径后，签名 RPM 使用签名副本及其最终大小和 SHA-256，ID 和逻辑路径不变。

未封账或未列入清单的已完成上传仍按原始文件展示和下载，不能作为物化输入。重复上传始终返回原始回执。

#### 5.5 下载文件

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content
```

正文接口支持 `Range`、`ETag`、`If-None-Match` 和 `Content-Disposition`。Artifact Manager 流式读取文件并返回，下载过程中不得将完整文件载入内存。

封账后，签名 RPM 的相同下载 URL 读取 `.signed` 中的最终文件，`Content-Length`、Range 和 ETag 均依据该文件；每个请求固定正文和元数据快照，禁止混用签名前后的大小和摘要。最终文件缺失或损坏时返回错误，不回退未签名正文。过程仓产物读取接口使用相同的最终内容选择规则。

公开查询和下载是系统明确的数据访问策略。部署方必须通过网络边界决定 Artifact Manager 是否向公网开放，并为公开接口配置请求速率和下载带宽限制。

### 六、实时日志与恢复

#### 6.1 最终日志文件

容器运行期间的实时日志和 Job 结束后的最终日志使用同一份活动日志正文。Artifact Manager 持续追加实时日志；Runner 封账后，服务原子移动正文，再分别提交 Artifact 和日志流元数据，形成 `relativePath=logs/container.log`、`category=log` 的普通 `Completed` Artifact，用于归档、查询和下载，不再要求 Runner 重复上传完整日志文件。整个封账并非跨文件原子事务，恢复规则见 6.2.6。

#### 6.2 实时日志

实时日志使用独立于 Artifact 分片上传的追加协议。每个 Job 首版只允许一个 `stream=combined` 的日志流，按 Runner 捕获顺序合并 stdout 和 stderr。服务端以 `(project, jobName, stream)` 唯一标识日志流。

日志流的正常封账路径：

```text
Open -> Finalizing -> Completed
```

封账前的 sequence、大小或摘要校验失败只返回错误，不把日志流改为 Failed。
首次 Job 访问或运行中恢复时，Finalizing 的最终正文有效则补写 Completed；仍有活动正文则回退 Open 供重试。
未完成日志恢复时检测到索引或正文损坏，写入 Failed/Corrupted；Completed 日志不在恢复时检查历史正文或改写终态，具体条件见 6.2.6。

日志使用 4.1 的 Job 目录；重启后首次相关访问按 Job 恢复未封账的日志。

`.combined.index.jsonl` 是 sequence、字节范围和 chunk 摘要的持久化索引；`.combined.json` 只保存 `LogStream` 的小型汇总状态，不重复保存最近 chunk 列表。日志正文只追加到一个活动文件，不把每个 chunk 保存成长期独立对象。

查询、追加、重放和封账按需读取 `.combined.json`，在 Job 锁内完成读取、校验及状态写入。首次追加前先持久化 Open 元数据，保证正文或索引写入中断后仍可恢复。内存只保留写入中断的轻量恢复标记；下一次访问先按索引校准正文和进度，恢复成功后删除标记。正常请求不重复扫描完整索引，Finalizing 状态按封账恢复规则处理。

正文查询在 Job 锁内取得元数据并打开对应正文，避免读取元数据后正文被封账 rename 导致短暂 404；
释放锁后仅发送快照中的 `committedBytes`。重放同样在锁内打开正文和索引，锁外最多读取快照中的 `nextSequence` 条索引，
不混入随后追加或未提交的块。已打开文件允许本次读取继续完成，网络传输不阻塞同 Job 的追加、封账或删除。

SSE 仅保留活跃连接的订阅通道，最后一个连接退出或被移除后删除对应订阅条目，不保留历史 Job 的空订阅表。

接收新 chunk 时，提交顺序固定为：

1. 将解压后的正文追加到 `combined.log`，执行 `fsync`。
2. 将一条带换行符的完整 JSON 记录追加到 `.combined.index.jsonl`，执行 `fsync`。
3. 将 `.combined.json` 的新 `nextSequence`、`committedBytes` 和 `updatedAt` 写入临时文件并 `fsync`，原子 rename 后 `fsync` 父目录。
4. 只有以上步骤全部成功后才向 Runner 返回确认。

`.combined.index.jsonl` 是已提交 chunk 边界的事实来源，`.combined.json` 是可重建的汇总和状态来源。只有正文已写入、对应完整索引未持久化的尾部才需要截断。完整索引落盘后，即使步骤 3 未完成或响应丢失，也保留该 chunk 并从索引重建汇总；Runner 重试时按 sequence、大小和摘要确认幂等结果。索引残缺和正文短缺的处理统一见 6.2.6。

##### 6.2.1 追加日志块

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks
Authorization: Bearer <runner-token>
Content-Type: application/octet-stream
Content-Encoding: identity | gzip
X-Log-Stream: combined
X-Log-Sequence: 100
X-Content-SHA256: <解压后正文的sha256>
```

请求体是一个 sequence 对应的原始日志字节，可选使用 gzip 传输压缩。sequence 从 `0` 开始且每个请求递增 `1`；sequence 标识日志块而不是日志行。`X-Content-SHA256` 始终针对解压后的字节计算。服务端分别限制压缩请求和解压后正文大小，达到上限即停止读取，不单独计算解压比例，具体限额见 11.2。

成功返回：

```json
{
  "stream": "combined",
  "acceptedSequence": 100,
  "nextSequence": 101,
  "committedBytes": 18743291
}
```

HTTP 层负责认证、请求头校验、解压、单块大小和摘要校验，不预读日志状态。Store 在同一把 Job 锁内加载并按需恢复日志流，依次检查 Runner 归属、流状态、序号与去重窗口，最后只对新增分片检查总容量并提交。被拒绝的首次追加不会创建日志流。

| 请求情况 | 处理 |
|----------|------|
| `sequence == nextSequence`，追加后未超过 `--max-log-size` | 追加、持久化并返回 200 |
| 新增分片（含首块）使解压后正文总量超过上限 | 返回 413 `LogQuotaExceeded`，不推进进度 |
| 最近 1024 个已提交分片内，序号、大小和 SHA-256 一致 | 即使容量已满也返回 200 和当前进度，不重复写入或推送 SSE |
| 旧序号超出去重窗口或大小、摘要不匹配 | 返回 409 `SequenceConflict`，携带 `nextSequence` |
| `sequence > nextSequence` | 返回 409 `SequenceGap`，响应携带期望的 `nextSequence` |
| 日志流已经 Completed | 返回 409 `LogAlreadyFinalized` |
| 请求的 Runner 与已有日志流的 Runner 不一致 | 返回 409 `JobIdentityConflict` |

服务端不缓存乱序分片。去重窗口只限制可确认的重试范围，不截断持久化索引。序号冲突或缺块时，客户端应查询服务端进度，按 `nextSequence` 和 `committedBytes` 恢复。

客户端对同一日志流串行提交 chunk，只在确认后释放待确认字节；结果未知时使用相同 sequence 和正文重试。429、503 按 `Retry-After` 和指数退避处理。发送周期、本地缓冲与溢写策略统一见 [Runner 设计](runner.md)。

##### 6.2.2 查询日志流状态

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/status?stream=combined
Authorization: Bearer <runner-token>
```

```json
{
  "stream": "combined",
  "state": "Open",
  "nextSequence": 101,
  "committedBytes": 18743291,
  "updatedAt": "2026-08-12T10:30:00Z"
}
```

Runner 启动、重连或遇到结果未知时查询该接口，并以 `nextSequence` 作为恢复点。Runner 必须在本地保留尚未被服务端确认的日志；如果服务端请求的 sequence 已不在 Runner 本地缓冲或落盘文件中，Runner 将 Job 标记为日志不完整，不能伪造缺失数据继续封账。

##### 6.2.3 SSE 实时读取

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/stream?stream=combined&afterSequence=100
Accept: text/event-stream
Last-Event-ID: 100
```

响应事件：

```text
id: 101
event: log
data: {"encoding":"base64","content":"Li4u"}

event: complete
data: {"artifactID":"art-log-01","size":18743291,"sha256":"..."}
```

事件 ID 是 chunk sequence。恢复位置的优先级为 `Last-Event-ID` 请求头、`afterSequence` 查询参数、当前最新 sequence。浏览器原生 `EventSource` 首次连接不能自行设置 `Last-Event-ID`，因此首次从历史日志衔接实时流时必须使用 `afterSequence`；浏览器自动重连时会携带最后收到的 `Last-Event-ID`。服务端总是从恢复位置的下一 sequence 推送。两者同时存在时必须优先使用 `Last-Event-ID`，避免代理或客户端重连时退回旧位置。

未提供恢复位置时只推送连接建立后的新日志。重放扫描磁盘上的 `.combined.index.jsonl`，再按 offset 读取正文，不使用内存环形缓冲区。提供的 sequence 已超出 1024 条重放窗口时返回 409 `ReplayWindowExceeded`，客户端改用活动日志读取接口补齐后重连。服务端在 SSE 流开始处发送 `retry: 2000`，建议浏览器断线 2 秒后重连。

SSE 只是展示通道，不参与持久化确认。慢客户端使用有界发送队列；队列溢出时断开连接，让客户端通过 `Last-Event-ID` 恢复，不能阻塞 Runner 写入。服务端定期发送注释心跳，建议间隔 15 秒。SSE 响应必须禁用代理缓冲和中间缓存，例如返回 `Cache-Control: no-cache, no-transform` 和 `X-Accel-Buffering: no`。

活动日志读取接口：

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/content?stream=combined
Range: bytes=<start>-<end>
```

只读取已提交的 `committedBytes`，支持 `Range`、`ETag` 和 `If-None-Match`。处理请求时，服务端必须在同一个一致性快照中读取 `snapshotCommittedBytes` 和 `snapshotNextSequence`，响应正文不得超过该快照的字节边界，不能在正文读取结束后再获取最新 sequence。

响应头至少包含：

```http
X-Log-State: Open | Completed | Failed
X-Log-Next-Sequence: 101
X-Committed-Bytes: 18743291
X-Artifact-ID: art-log-01
```

`X-Artifact-ID` 只在日志已经封账时返回。日志流完成后，接口继续返回相同正文和这些响应头，避免 Web UI 因重定向产生不同处理流程；最终日志的独立下载仍使用 Artifact 内容接口。

##### 6.2.4 日志客户端接入

当前 Web UI 使用末尾 Range 轮询，见 [前端日志设计](frontend.md#八实时日志与产物)。服务端同时提供 6.2.3 的 SSE 接口，接入方可按以下规则实现增量读取：

1. 先读取 Range 一致性快照，保存 `X-Committed-Bytes` 与 `X-Log-Next-Sequence-1`；Completed 时无需建立 SSE。
2. 使用该 sequence 作为 `afterSequence`，按事件 ID 更新进度；Base64 解码后按字节累计 offset，以流式 UTF-8 解码处理跨 chunk 字符。
3. 回放窗口失效时关闭 SSE，从已读取的 byte offset 发起 Range 补齐，再使用新快照的 sequence 重连。不能依赖原生 EventSource 读取 409 响应正文。
4. 收到 complete 后刷新解码器并关闭连接；完整日志下载使用带 Project、Job 和 Artifact ID 的内容接口。

##### 6.2.5 日志封账

Job 执行结束且全部日志 chunk 已确认后，Runner 调用：

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete
Authorization: Bearer <runner-token>
Idempotency-Key: <jobName>-log-complete
Content-Type: application/json
```

```json
{
  "stream": "combined",
  "lastSequence": 100,
  "size": 18743291,
  "sha256": "..."
}
```

服务端在 Job 锁内对目标日志流封账（锁范围见 10.1），并执行：

1. 重新校验 Runner Token 的签名、有效期和 `type=runner`。
2. 检查 `nextSequence == lastSequence + 1`，且没有 sequence 缺口。
3. 检查已提交字节数等于 `size`，重新流式计算完整正文 SHA-256。
4. 创建 `category=log`、`relativePath=logs/container.log` 的 Pending Artifact，持久化其元数据及引用该 Artifact 的 Finalizing 日志流，再把活动日志正文原子移动到 Artifact 的最终存储键。
5. 先持久化 Completed Artifact，再持久化 Completed 日志流；这两次元数据写入不是跨文件原子事务，中断后按 6.2.6 恢复。

成功返回：

```json
{
  "state": "Completed",
  "artifactID": "art-log-01...",
  "relativePath": "logs/container.log",
  "size": 18743291,
  "sha256": "..."
}
```

重复完成请求必须返回同一个 Artifact；相同幂等键或已完成日志流携带不同的 `lastSequence`、大小或摘要时返回 409。最终日志 Artifact 可以加入 JobUploadManifest；日志是否为必需文件由 Job 类型决定。日志封账失败时保留活动正文和可恢复状态，不能要求 Runner 从头上传。

##### 6.2.6 崩溃恢复和清理

按 4.1 在首次 Job 访问时读取日志元数据并恢复，不建立 LogStream 常驻缓存。Completed 日志仅校验元数据身份，不读取正文或索引、不重新计算 SHA-256，也不因正文缺失或损坏改写终态；内容请求按需打开文件，缺失时返回读取错误。完整性校验仍在首次封账和 Finalizing 恢复时执行；历史正文审计由运维另行安排。其余未完成日志按以下规则恢复：

- 逐行解析 `.combined.index.jsonl`；最后一行不是完整 JSON 或缺少结尾换行时，删除该残缺尾行并 `fdatasync`，文件中部存在无效 JSON 时标记为 `Failed/Corrupted`。
- 验证索引从 sequence 0 开始连续，首条 `startOffset=0`，且每条 `startOffset` 等于上一条的 `startOffset+size`；不满足时标记为 `Failed/Corrupted`。
- 以最后一条有效索引的 `startOffset+size` 作为恢复后的 `committedBytes`，以最后 sequence 加 1 作为 `nextSequence`；空索引对应两个值均为 0。
- 正文长度大于索引得出的 `committedBytes` 时，截断未提交尾部并 `fdatasync`。
- 正文长度小于索引得出的 `committedBytes` 时，将日志流标记为 `Failed/Corrupted`，禁止继续追加和封账。
- `.combined.json` 与索引汇总不一致且日志仍为 Open 时，以索引为准原子重建汇总字段；终态和失败信息仍以 `.combined.json` 为准。
- `Finalizing` 的最终 Artifact 校验通过后补写 Completed。确认最终元数据或正文缺失、正文不匹配时，有活动正文则回退 Open，否则写入 Failed/Corrupted。读取元数据、校验正文或检查活动正文时遇到存储异常，保留 Finalizing 和原 Artifact ID，返回可重试的 `503 StorageError`，下次访问继续恢复。

活动日志无自动过期清理参数；Job/OldJob 生命周期通过 10.3 的显式删除处理，不能把 TTL 当成仍在运行的 Job 的安全删除依据。

<a id="十九构建阶段文件签名"></a>

### 七、构建阶段文件签名

<a id="191-目标与边界"></a>

#### 7.1 目标与边界

Artifact Manager 在同一服务内提供构建文件签名能力，Runner 接入边界见 7.7。
采用请求级临时处理，由 Runner 提交文件，在同一请求中接收签名结果。
不持久化签名任务或结果，不提供幂等结果缓存、检查点和重启续传；失败重试规则见 7.6。
接受同一文件可能被多次签名，不保证重试得到字节完全相同的结果，也不保证远端签名恰好执行一次。

两种签名处理不同层级的内容：

| 能力 | 执行时机 | 输入和输出 | 调用方式 |
|---|---|---|---|
| 构建文件签名 | RPM 打包前，通常在 `%install` 阶段 | EFI、KO 或 IMA 文件 → 已签名文件 | Runner 同步提交并接收签名文件 |
| RPM 签名 | Manifest 封账前 | 完整 RPM → 已签名 RPM | 沿用 5.2 的服务端自动签名 |

首版文件签名仅支持 Signatrust，类型限定为 `efi`、`kernel-module`、`ima-digestlist`。
EFI 使用 Authenticode；内核模块和 IMA 使用对应的 CMS 签名封装。各类型返回可供构建脚本直接消费的完整文件，
密钥名由构建脚本提供，不开放调用方指定 `detached`、算法或任意命令参数。
各类型的输入输出格式见 7.5.1，不能仅凭扩展名判定成功。
本地 GPG 仍仅用于 RPM 签名；两种能力独立启用，文件签名关闭不影响现有封账流程。

调用顺序为：构建生成待签文件 → 构建侧客户端经 Runner 代理 POST 正文 → Signatrust 签名及输出检查 → 响应经代理返回 → 构建侧客户端核验摘要并交付签名文件 → 打包 RPM → 上传并封账。
签名任务不创建普通 Artifact，不加入 JobUploadManifest，不参与过程仓输入；最终 RPM 按现有流程归档。
文件签名失败必须反馈到当前构建步骤，不能静默使用未签名文件继续打包。

<a id="192-授权与策略配置"></a>

#### 7.2 授权与策略配置

文件签名使用命令行参数，不增加独立策略配置文件，不向 Project、Job 或 RepositoryRecord 增加签名策略字段。
参数由部署方维护，修改后重启生效：

启用、并发与超时参数统一见附录 C.4。

文件签名仅复用 C.2 定义的 `--signatrust-config`，不维护另一套 Signatrust 连接配置。
RPM 与文件签名使用各自的并发及超时参数，修改其中一组不影响另一组；文件签名参数须为正值。
`--rpm-signing-mode` 仍只控制 RPM；即使其值为 `disabled` 或 `local-gpg`，文件签名也可独立使用 Signatrust。
初始化文件签名后端不能因 RPM 模式关闭而跳过 Signatrust 配置与工具检查，也不能要求文件签名提供 RPM 的 GPG 公钥。
`--rpm-signing-signatrust-key-name` 仍仅用于 RPM，不作为 EFI、KO 或 IMA 的缺省密钥。

密钥名称仅在构建侧 `brp-ebs-sign` 中硬编码，通过请求 metadata 的 `keyName` 传递：

| 脚本调用类型 | 请求 type | 脚本中的 keyName |
|---|---|---|
| `--efi`、`--kernel` | `efi` | `default-x509ee` |
| `--module` | `kernel-module` | `openeuler-kernel-module-ee` |
| `--ima-digestlist` | `ima-digestlist` | `openeuler-ima-ee` |

上表仅定义脚本行为，不是 Artifact Manager 的密钥允许列表。Runner 原样传递 `keyName`，
服务端不提供默认密钥、不维护类型与密钥名映射，只进行字段格式校验；密钥存在性、类型匹配及使用权限由 Signatrust 判断。
社区工程调用方可构造不同的合法密钥名，脚本硬编码不构成授权限制；部署方必须在 Signatrust 侧限制
Artifact Manager 凭据可使用的密钥范围。所有获准社区工程共享该范围，本方案不提供工程级密钥隔离。
签名资格由 Project 当前的 `metadata.labels["ebs.io/project-type"] == "community"` 决定，
实现使用公共常量 `ProjectTypeLabel` 和 `ProjectTypeCommunity`；个人工程、标签缺失或未知值均拒绝。
不根据工程名称、owner 或调用方提交的标签推断资格，也不增加部署工程允许列表。
社区工程资格不能替代 Runner 与 Job 的归属校验。
每次请求使用当时生效的签名配置和远端密钥；密钥轮换可能使重试结果不同，需要固定密钥版本时由脚本使用不同密钥名。
大小和请求期限作为内部常量，不增加命令行参数；具体限制见 7.5。

每次 POST（包括失败后重新提交）均执行以下授权流程：

1. 通过第十一章的 Token 校验确认 Runner 身份。
2. 携带该 Runner Token，通过 Gateway 的 `GET /apis/ebs/v1/projects/{project}/jobs/{job}` 读取 Job。
   仅请求 `metadata.name`、`metadata.namespace`、`metadata.uid`、`metadata.deletionTimestamp`、
   `status.runner`、`status.phase`、`status.stage`；
   Gateway 保留其现有 Job 分配关系校验，Artifact Manager 再核对响应身份，并在请求内存中固定首次读取的 Job UID。
3. 确认 `status.runner` 等于认证身份、`phase=Running`、`stage=Running`，对象未删除；现有 Job 中止通过 phase 体现。
4. 通过已配置且受信任的 Gateway 地址读取 `GET /apis/ebs/v1/projects/{project}`，仅获取
   `metadata.name`、`metadata.deletionTimestamp` 和 `metadata.labels`，确认工程名称匹配、未删除且类型为社区工程。
   该路由现有规则允许匿名公开读取，但不允许 Runner 身份；本次 Project 查询明确不携带 Runner Token，
   不修改 Gateway 的身份准入，不将 Job 查询的认证失败降级为匿名。工程类型必须来自该响应，不能信任请求正文或 Job 中的副本。
5. 确认文件类型受支持、keyName 格式合法。

Job 状态、分配关系和 Project 类型不使用一小时 Token 缓存；每个请求读取当前状态。
读取失败、响应类型错误或缺少必需身份字段不能降级放行，错误返回见 7.3。
Artifact Manager 不增加到 apiserver、ES 或 etcd 的直连。

开始签名及发送成功响应头前须重新核验 Job 和 Project，并确认 Job UID 未变化。
工程改为个人类型后不再接受新签名或返回本次结果；已经返回的签名不能撤销。
Runner Token 仅保存在请求内存中，不写入文件或日志；失效处理见 7.6。
授权检查和远端 Job 更新无法组成原子事务；若检查后 Job 中止，可能已有一次远端签名发生，但不得据此跳过返回前复核。
这不是“撤销已产生密码学签名”的保证。

<a id="193-api-契约"></a>

#### 7.3 API 契约

仅提供一个同步接口，要求 Runner Bearer Token。签名服务未启用时返回 `503 FileSigningDisabled`、`retryable=false`，
不能将其理解为允许无签名打包。

| 方法与路径 | 用途 |
|---|---|
| `POST /artifacts/v1/projects/{project}/jobs/{job}/signatures` | 接收文件、调用 Signatrust 并检查输出，同步返回完整文件及摘要；请求结束后清理临时文件 |

提交采用 multipart，恰好包含按顺序排列的 `metadata` 和 `file`。复用 5.1.1 的解析和路径安全规则，
但使用本章的大小限制，元数据只接受以下字段，不接收服务器路径、外部下载 URL 或任意签名工具参数：

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/signatures
Authorization: Bearer <runner-token>
Content-Type: multipart/form-data; boundary=...
```

```json
{
  "type": "kernel-module",
  "keyName": "openeuler-kernel-module-ee",
  "fileName": "example.ko",
  "size": 1048576,
  "sha256": "<原始文件的完整 SHA-256>"
}
```

`fileName` 只用作显示和下载文件名，必须为无路径的安全文件名；磁盘目录由服务端随机生成，不使用客户端文件名拼接路径。
`keyName` 必填，长度为 1–128 个 ASCII 字符，首字符为字母或数字，其余允许字母、数字、点、下划线和连字符；
不裁剪或改写输入，缺失或非法返回 `422 InvalidSigningInput`；密钥策略见 7.2，命令传参见 7.5.1。
读取文件前检查授权、元数据声明的类型及并发容量；文件流式写入临时目录并校验实际长度和摘要，拒绝空文件。
全请求上限为 `512 MiB + max-metadata-size + 1 MiB`，正文 deadline 见 7.5.2。

完整接收输入后在当前请求内执行签名，确认客户端成功、检查输出并计算摘要后才返回成功响应头。
成功返回 `200 application/octet-stream`，正文为完整签名文件，不使用 Base64 或 JSON 包装：

```http
HTTP/1.1 200 OK
Content-Type: application/octet-stream
Content-Length: 1050624
Content-Disposition: attachment; filename="example.ko.sig"
X-Content-SHA256: <签名后文件的完整 SHA-256>
Cache-Control: private, no-store
```

服务端流式返回签名后的临时文件，不将完整文件读入内存；响应头值必须经过格式校验，文件名不能注入 header。
本接口忽略 Range 和条件读取请求头，成功时返回完整正文，不返回异步接受响应；不要求或处理 Idempotency-Key，重复 POST 均视为独立请求。
不新增查询接口、signatureID 或持久化 contentURL；requestID 仅用于审计关联，结果获取失败按 7.6 重试。

发送成功响应头前的失败使用附录 B JSON APIError，包含 `code`、`message`、`retryable`；
不得返回 Token、后端配置、私钥路径或原始工具输出。响应正文传输中失败只能关闭连接，不追加 JSON 或回退原文件。
构建侧客户端的响应核验与文件交付规则见 7.6，Runner 不执行文件替换。

| HTTP / code | 语义及重试 |
|---|---|
| 400 / InvalidMultipartRequest | 请求结构错误，不重试 |
| 401 / Unauthorized | Token 无效；返回 retryable=false，调用方须先恢复有效凭据，再显式重新提交原始文件 |
| 403 / SigningDenied | Runner 归属不符、工程正在删除、缺少社区工程类型标记或 Gateway 拒绝读取 Job 或 Project，不重试 |
| 404 / JobNotFound、ProjectNotFound | Job 或工程不存在，不自动创建替代任务 |
| 409 / JobNotSignable | Job 不处于可签名阶段、正在删除或 UID 不匹配，不重试 |
| 413 / SigningFileTooLarge | 单文件超过限制，不重试 |
| 422 / InvalidSigningInput、SigningChecksumMismatch | 类型不受支持、keyName 非法或大小、摘要不符，不重试 |
| 429 / SigningBusy | 准入总量耗尽或等待并发槽超过 30 秒，携带 `Retry-After: 5`，可重试 |
| 503 / SigningDependencyUnavailable、SigningStorageUnavailable | 可明确识别的依赖请求失败或本地存储故障，可重试；不根据客户端日志猜测后端原因 |
| 504 / SigningTimeout | 签名或请求超时，可重新提交原始文件 |
| 502 / InvalidSigningOutput | Signatrust 报告成功，但输出缺失、为空、不是普通文件或超限，不自动重试 |
| 502 / SigningFailed | 客户端非零退出、报告文件失败或无法确认成功，不自动重试 |

错误分类按服务端可观察事实执行，优先级为本服务主动取消/超时、已知本地错误、客户端结果、输出检查：

- 本服务签名期限到达并终止子进程后，返回 SigningTimeout；断连和清理规则见 7.6。
  仅因请求取消或超时而终止的命令不能落成不可重试 SigningFailed。
- Gateway 查询暂不可用、服务端自身文件读写失败分别使用上述 503；授权拒绝、输入错误沿用表中明确错误码。
- 当前客户端未提供稳定的结构化逐文件错误协议，远端拒绝密钥、连接失败及其它内部错误可能汇总为
  `PartialSuccessError` 或文件失败计数。非零退出及不能确认成功的退出 0 均映射为 SigningFailed、`retryable=false`。
  不从 stderr 中的 `Unavailable`、`PermissionDenied`、`NotFound` 等片段推导 HTTP 状态或重试资格，
  因此首版不承诺独立的 SigningKeyRejected 错误；客户端自身的远端超时也不等同于本服务可确认的超时。
- 无效输出返回 InvalidSigningOutput。不可重试错误经排查修复后，可由调用方显式重新提交。

命令 stdout/stderr 只在进程内有界读取，合计最多保留 256 KiB，超过后继续排空但将成功确认判为失败；
原文不写记录、API 响应或默认日志。日志只记录受控错误码、脱敏原因及请求上下文，不承诺报告客户端原始退出码。

<a id="194-请求生命周期与临时目录"></a>

#### 7.4 请求生命周期与临时目录

处理顺序为：授权与参数检查 → 获取并发槽 → 创建临时目录 → 接收并校验正文 → 复核授权 →
调用一次 Signatrust → 检查输出并计算摘要 → 复核授权 → 返回正文 → 清理目录并释放并发槽。
各退出路径的清理顺序及异常处理统一见 7.6。

临时根目录为 `os.TempDir()/ebs-file-signing`，不在 `dataDir` 中；例如：

```text
/tmp/ebs-file-signing/                 # 当前 Artifact Manager 实例独占
├── .lock                           # 实例与签名子进程持有的排他锁
└── request-{随机值}/
    ├── payload.efi 或 payload.ko     # 接收的原始正文，由客户端原位替换成签名正文
    ├── client.toml                   # 私有临时配置，随请求清理
    └── {uuid}                       # 客户端组装输出的临时文件
```

目录权限 0700，服务端创建的文件及返回正文权限 0600；客户端组装文件受同一私有目录隔离，其创建权限由客户端决定。
不得跟随符号链接或复用调用方指定的目录。根目录使用独占文件锁，子进程继承锁描述符，旧进程仍占用时拒绝清理及启动。
每个请求使用新目录，只把一个 payload 文件传给客户端，不把整个目录作为签名输入。
不向现有 Job 数据目录增加内容，服务端也不保留第二份正文副本。

临时目录不进入 Artifact 列表、公开下载路径或 dataDir 备份；既有 `.signing/`、`.signed/`、日志和仓库目录保持不变。
Handler 在请求内保留 Job UID 和 Runner；Manager 维护活动及等待请求、取消函数、临时目录和清理状态，不维护持久化签名任务或后台恢复队列。

<a id="195-执行输出检查与并发边界"></a>

#### 7.5 执行、输出检查与并发边界

模块职责见 2.1；本节定义客户端适配、输出确认与资源占用边界。

<a id="1951-客户端调用与文件格式"></a>

##### 7.5.1 客户端调用与文件格式

适配基线为 AtomGit 发布的 Signatrust `v1.0.0-rc.4` 客户端，沿用旧架构签名参数，不根据 CLI 帮助中的版本字符串推断兼容性。
镜像按架构下载 glibc 发布包并校验 SHA-256，安装其所需的 `xz-libs`；发布包为 gzip 压缩 tar，内部程序为 `client`。
客户端参数如下，不使用 `--detached`，不接受调用方附加命令参数：

```text
client --config <request-config> add --key-name <metadata.keyName> --key-type x509 \
  --file-type efi-image --sign-type authenticode <work>/payload.efi

client --config <request-config> add --key-name <metadata.keyName> --key-type x509 \
  --file-type kernel-module --sign-type cms <work>/payload.ko
```

上例仅展示参数序列，实现使用 `exec.CommandContext`，不经 shell；keyName 作为独立参数传入，不能覆盖其它参数。
CLI 的 `x509` 在客户端内部映射为 `x509ee`。
第二条同时用于 KO 和 IMA digest list：

| 请求 type | 临时文件 | 输入与返回正文 |
|---|---|---|
| efi | `payload.efi` | 输入为可由客户端解析的 PE/EFI 镜像；返回嵌入 Authenticode 签名后的完整镜像 |
| kernel-module | `payload.ko` | 输入为未压缩模块；返回完整正文及追加的 CMS 签名、模块签名结构和尾部标记，不是单独的 `.p7s` |
| ima-digestlist | `payload.ko` | 原始 digest list 逐字节复制，不转码、不包装成 ELF；沿用旧脚本的 KO 签名通道，返回正文及追加签名，不切换为 IMA/EVM xattr 签名 |

`fileName` 不决定磁盘扩展名；KO/IMA 固定使用 `.ko`，避免客户端按扩展名筛选时找不到候选文件。
AM 不要求 IMA 正文具备 ELF 头，也不以扩展名证明内容合法；EFI 解析和模块签名处理交给客户端。
客户端会先在 `working_dir` 组装临时输出，再复制覆盖传入的 payload；服务端直接检查并返回该文件，不再复制一份正文。
临时 payload 不得硬链接到其它文件；下载名统一为原 `fileName + ".sig"`。
输出限制独立校验，接近 512 MiB 的输入追加签名后可能超限，不能截断后返回。

每次执行从共享 `--signatrust-config` 生成私有临时 TOML，仅覆盖 `working_dir` 为该请求目录，不另建工作子目录；
其它连接、TLS、凭据和客户端参数保持原值。引用的相对文件路径按启动时的工作目录解析成绝对路径，避免改变子进程目录后失效。
不修改原配置，不新增部署参数。临时配置可能包含 Signatrust 凭据，遵守 7.4 的目录隔离与权限要求，
大小限制及清理分别见 7.5.3、7.6。

该版本的 `handle()` 在逐文件失败时可能返回 `Ok(false)`，入口只检查 `Err`，因此退出 0 不足以证明成功。
文件签名适配器固定使用 `RUST_LOG=info`、关闭颜色输出，并要求：退出 0、未超时/取消，且完整读取到唯一的最终汇总
`Successfully signed 1 files failed 0 files`。汇总只从该版本的 `client::client::cmd::add` 日志目标读取，
不对任意错误正文做子串匹配；汇总缺失、重复、计数不符或输出捕获超限均返回 SigningFailed，不返回文件正文。
这是固定版本的成功确认适配，不是通用错误文本解析，也不是密码学验签；升级客户端必须重新验证或替换该适配。
AM 流式处理 HTTP 正文，但该客户端会读取完整文件，部署内存预算须包含子进程的文件及组装缓冲区。

以上依据该版本的 [命令实现](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/cmd/add.rs)、
[入口](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client_entrypoint.rs)、
[KO 处理器](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/file_handler/kernel_module.rs)、
[EFI 处理器](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/file_handler/efi.rs)和
[输出组装器](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/worker/assembler.rs)。
源码核对不替代发布二进制及目标 Signatrust 环境的 EFI/KO/IMA 联调验收。

<a id="1952-并发超时与输出检查"></a>

##### 7.5.2 并发、超时与输出检查

文件签名使用 `--file-signing-workers` 限定的独立并发槽，默认 8 个，从正文接收至响应传输结束占用一个槽。
正常并发竞争在接收文件正文前有界等待，空位释放后立即继续；准入总量最多为 workers + 32（执行中及等待中合计），
等待最长 30 秒，容量耗尽或等待超时才返回 `429 SigningBusy`。等待包含在请求总期限内，不创建临时正文目录，
也不占用 Signatrust 进程；每个请求独立准入，不合并重复请求。等待中的请求同样受 Job 清理和服务停止取消，
删除须等待这些请求退出；取得槽后若发现临时文件清理失败，拒绝继续执行。
默认模块签名脚本每批 8 个，Runner 不设置签名并发或准入数量限制，仅负责身份注入与流式转发；文件签名并发及有界等待统一由 Artifact Manager 控制。多个 Runner 共享服务容量时，等待机制吸收短时竞争，
不以放大重试预算代替后端容量规划。
RPM 封账继续使用 `--rpm-signing-workers` 控制的独立 worker pool，保留现有有界排队及重试语义。
两类签名不互相占用或借用并发槽；同时启用且都使用 Signatrust 时，后端签名调用总并发上界为两个上限之和，默认 16。
部署方须按 Signatrust 容量分别配置；并发槽隔离不代表磁盘、网络或远端签名服务资源完全隔离。
全局锁只维护活动集合，不包围网络请求、文件复制、摘要计算或外部进程；每个请求独占自己的临时目录。

`--file-signing-timeout` 限制单次文件签名及输出检查，默认 2 分钟；
`--rpm-signing-timeout` 仅控制 RPM 签名及既有验签，两者独立。
内部 10 分钟请求期限覆盖授权、排队、上传、签名及返回正文全过程，
并为正文读取和响应写入设置可执行的 deadline，不能只取消 context 却保留阻塞 I/O。
外层代理的响应头等待及读写超时应大于 10 分钟并留有余量，上传大小上限应覆盖本章请求上限。
并发槽释放和取消后的处理见 7.6。

文件签名沿用老架构的信任边界：信任 Signatrust 成功结果，不在 Artifact Manager 中独立验证
Authenticode/CMS 签名、签名者身份、证书链或签名前后载荷等价性。返回成功响应必须满足：

- Signatrust 满足 7.5.1 的成功确认规则。
- 输出位于服务端工作目录内，是非空普通文件，不是符号链接，大小未超过限制；路径不能由调用方指定。
- 服务端流式计算最终输出大小和 SHA-256，响应使用同一文件且不再修改；构建侧客户端按该摘要检查完整性。

SHA-256 只用于检测落盘或传输损坏，不证明文件具有有效签名；Signatrust 若错误地返回未签名文件或使用了错误密钥，
本层无法可靠识别。独立文件验签暂不实现，也不返回签名证书指纹。现有 RPM 封账验签不受此边界调整影响。
初始化时检查 Signatrust 配置与工具，不要求额外的文件验签证书或验证器；Signatrust 连接的 TLS 校验保持启用。
部署方须保证 Signatrust 密钥配置及其证书与发行版内核或 Secure Boot 信任链匹配，并在目标环境验证 EFI/KO/IMA 实际可用性。

<a id="1953-临时空间限制"></a>

##### 7.5.3 临时空间限制

不维护 Job 配额账本、历史请求计数或持久化空间预留。接收正文时严格限制输入长度，
执行时检查 payload 和客户端组装文件：每份正文不超过 512 MiB，正文总量不超过 1 GiB，临时配置另限 64 KiB。
客户端输出或工作空间超限返回 InvalidSigningOutput，按 7.6 取消执行并清理。
外部进程的磁盘增长监测存在检测间隔，不承诺瞬时硬容量隔离；需要硬限制时由部署方配置独立临时卷及文件系统配额。

默认 8 个并发请求的临时正文容量预算约为 8 GiB，部署须另留配置、文件系统开销和异常输出的余量；
不得假设容器默认临时空间一定足够。临时根目录应由实例独占且可写，不挂到公开文件服务或数据备份目录，
多个进程不能共享该根目录。磁盘耗尽、只读或清理失败按 SigningStorageUnavailable 处理。

<a id="196-重试中止和清理"></a>

#### 7.6 重试、中止和清理

签名发生在构建步骤内，不放进 PostRun 上传阶段。每次请求只执行一次 Signatrust，不在服务端对可能已被修改的临时文件重试。
构建侧客户端负责原始文件重传、响应长度及摘要校验、签名文件交付；Runner 只在内存中流式转发，不读取宿主机文件、不保存正文、不自动重放请求。
具体重试、Token 刷新和 `.sig` 交付契约统一见 [Runner 13.4](runner.md#134-构建侧客户端与重试)。有效 APIError 中显式的 `retryable=false` 优先，不能套用普通上传的全部 5xx 重试规则。
后续 RPM 上传摘要针对打包后的 RPM，Manifest 封账仍独立处理 RPM 签名前后摘要，不修改已有检查规则。

请求结束时统一停止读写并关闭文件，确认子进程退出后清理目录，再释放并发槽；不能边执行边清理。
正常执行完成后立即删除临时配置，正文保留到响应结束。失败的 payload 即使已被修改也直接清理，不用于下一次请求。
超时、断连或服务停机先取消请求和子进程，再执行上述清理；断连后不再写响应。
停机期间未开始执行的新请求按 `503 SigningDependencyUnavailable` 处理，不误判为 Job 已中止；已断开的请求由调用方按网络失败处理。
Runner 中止 Job 时关闭签名请求，签名前及返回前的授权复核按 7.2 执行；凭据失效可在刷新后重新提交原始文件。
Artifact Manager 异常退出后，构建侧客户端经 Runner 重新提交原始文件，从头执行。
实例启动时仅清理专属临时根目录的遗留请求目录，不扫描 Job 历史或恢复签名结果；清理前必须确认旧实例及其子进程已退出。
根目录不可安全清理时不得启用文件签名。运行期清理失败记录脱敏错误并暂停新文件签名请求，
后续请求或重启时重试残留清理，完成后恢复接收，避免失败目录持续累积；不影响已有 RPM、日志和下载能力。
响应已发出后清理失败不能改写响应，只能记录错误并执行上述暂停与清理流程。

10.3 的 Job DELETE 不增加持久化签名目录的删除步骤，但需按 Job 协调该模块的活动请求：
阻止新请求、取消活动签名和响应传输，确认读写停止并清理临时目录后再确认删除完成。
排空等待最长 5 秒；未排空或清理失败返回既有可重试 503，不提前返回 204。失败保留运行期阻止标记，重试完成后释放；该期限不强制中断已进入的磁盘删除操作。
不持全局锁等待子进程或执行目录清理，也不增加删除墓碑；上层仍须保证普通上传、日志和 RPM 封账停止写入。

#### 7.7 Runner 接入边界

Runner 已实现[构建阶段文件签名代理](runner.md#十三构建阶段文件签名代理)：构建侧处理文件，Runner 通过每个 Job 独立的 Unix Socket 接收 multipart 正文，固定转发到该 Job 的签名接口并添加 Token。代理不接收宿主机路径或任意 URL，不向容器暴露 Runner Token、Signatrust 凭据或服务器密钥。

实例选择复用 Job 的 `ebs.io/artifacts`、service endpoints 及 internal/external 模式，整个执行尝试及其重试固定同一实例；Artifact Manager 不增加实例标识校验。构建侧 `brp-ebs-sign` 的依赖和调用方式见 [Script 契约](data-models~script.md#构建阶段文件签名)，类型与密钥名仍使用 7.2 的约定。

本地接口、凭据刷新、并发和取消由 Runner 文档定义；本章只规定服务端协议，不重复定义构建侧重试或文件替换流程。

文件签名专项验收见 12.4.1，可观测性统一见[可观测性与健康检查](#可观测性与健康检查)。

### 八、RPM 仓库物化

#### 8.1 定位

Artifact Manager 在已经接管 Job 构建产物的基础上，提供 RPM 仓库物化能力。Controller Manager 中的 RpmRepo Controller 负责持续感知构建结果、选择基础仓和输入 Job，并只更新 `RpmRepo.status`；Artifact Manager 只负责校验固定版本的 Job 上传清单、组织 RPM、生成 repodata、原子发布仓库正文和保存本地物化状态。

```text
RpmRepo Controller
    │ 选择 base repository 和 Completed manifests
    ▼
Artifact Manager
    │ 校验清单与 RPM，继承基础仓，替换本批次 spec
    │ 执行 createrepo_c，在本地原子发布不可变仓库
    ▼
Repository content URL
    │
    └── RpmRepo Controller 更新 RpmRepo.status
```

控制面固定输入并驱动任务，数据面只执行显式请求，职责边界见 8.3。

#### 8.2 设计目标

1. 从一个显式基础仓和一组已封账的 Job 上传清单生成完整 RPM 仓库。
2. 同一请求可安全重试，不重复生成仓库或重复替换内容。
3. 新仓库发布前不可见；成功后内容不可变。
4. 同一 spec 的新产物完整替换基础仓中的旧产物。
5. 复用本地 Artifact 正文，避免控制器下载再上传大文件。
6. 进程崩溃后能够区分 Ready、可继续清理的临时状态和失败状态。
7. 仓库生成不直接修改业务 API 对象，避免数据面与控制面形成双写事务。

当前实现不提供 `repomd.xml` 签名、跨 Artifact Manager 实例复制、镜像同步、增量 delta RPM 或外部仓库导入。可选 RPM 签名在 Manifest 封账时按 5.2 执行；物化只消费最终产物，指纹约束见 8.7.1。

#### 8.3 职责边界

##### 8.3.1 RpmRepo Controller

RpmRepo Controller 负责选择基础仓与输入 Job、持久化推进意图，以及更新业务 API 状态；详细规则统一见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md)，本节仅保留调用契约。

##### 8.3.2 Artifact Manager

Artifact Manager 负责校验固定输入、执行 8.7 的物化算法，保存本地状态并提供内容下载；失败及重启恢复见 8.9。输入或基础仓已因保留策略删除时返回稳定失败。

Artifact Manager 不监听 Job，不访问 ebs-apiserver、Elasticsearch 或 etcd，不更新 `RpmRepo`、`Build` 或 `Job`，也不提供隐式“取最新仓库”接口。过程仓物化不维护可变的 `last`、`current` 软链接，调用方必须使用返回的不可变仓库 URL；第九章正式发布的 `current` 只属于稳定发布入口，不参与过程仓版本选择。

##### 8.3.3 控制面调用契约

仅非 single 的 Build Controller 创建 RpmRepo；RpmRepo Controller 选择基础仓和输入 Job，持久化检查点，再调用本章内部接口并根据结果更新 `RpmRepo.status`。不发布构建的处理、批次选择、发布门禁及控制面重启恢复统一见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md)。

Artifact Manager 校验每个输入的 Completed Manifest。可定位的输入错误通过 `failure.jobName` 返回，供调用方跳过异常输入并重新组批；服务端状态与错误契约分别见 8.5、8.6.5 和 8.9。

#### 8.4 标识与存储布局

一个 RpmRepo 是可持续推进的逻辑仓库，其 `metadata.uid` 不能直接作为物理版本标识。每次推进根据 Project、Build name、`baseRepositoryUID` 和按字典序排列的全部输入 Job 名称计算 SHA-256，将其十六进制结果作为稳定 `repositoryUID`。Build name 本身由唯一 UUID 生成且不复用。相同批次重试自然复用同一幂等键；基础仓或批次成员变化一定生成不同的不可变版本。摘要编码必须使用带长度前缀的字段序列，避免字符串拼接歧义。

Project 级停止标记独立于架构目录：`repositories/{project}/.stopped/{buildName}/`，仓库清理后仍保留。各架构的仓库布局如下：

```text
${dataDir}/repositories/{project}/{arch}/
├── current -> releases/{buildName}
├── Packages -> current/Packages
├── repodata -> current/repodata
├── RPM-GPG-KEY-openEuler -> current/RPM-GPG-KEY-openEuler
├── releases/
│   ├── .records/
│   │   └── {buildName}.json
│   ├── .trash/
│   │   └── {buildName}-deleting/
│   ├── .work/
│   │   └── {buildName}-{random}/
│   └── {buildName}/
│       ├── Packages/
│       ├── repodata/
│       └── .release.json
└── history/
    └── {buildName}/
        ├── .records/
        │   └── {repositoryUID}.json
        ├── .trash/
        │   └── {repositoryUID}-deleting/
        ├── .work/
        │   └── {repositoryUID}-{random}/
        └── steps/{repositoryUID}/
            ├── Packages/
            ├── repodata/
            └── .repository.json
```

`project`、`arch` 和 Build name 作为仓库的存储分区参与路径拼接，必须先通过标识符校验；`repositoryName` 只属于元数据，不直接参与本地路径拼接。文件系统访问的当前保护及边界见第四章。

启动时只遍历目标仓下的 `history/{buildName}/.records/` 和 `releases/.records/`，跳过 Build 正文、工作目录、trash 及嵌套目录，分别建立 `repositoryUID → 元数据路径` 和 `buildName → 元数据路径` 的轻量内存索引。现有按 UID 或 Build name 查询的接口保持不变，查询不再扫描目录。成功落盘后更新定位索引，删除元数据成功后移除索引；重复标识跨作用域出现或记录中的 Project/Arch/BuildName 与路径不符时拒绝加载。这两处 `.records/` 不属于公开目录浏览和下载白名单。

仓库正文中的 `.repository.json` 和 `.release.json` 是内部结果清单，不参与各自的目录摘要计算，不通过公开目录浏览或 GET/HEAD 下载接口开放。

`history/{buildName}/steps/{repositoryUID}` 保存构建过程中逐批推进的不可变仓库版本。`steps` 只是存储组织层级，最新版本仍以 `RpmRepo.status.repository.repositoryUID` 为唯一权威，禁止扫描目录、比较修改时间或按 UID 排序推断最新版本。

`releases/{buildName}` 保存正式发布产生的不可变版本；架构根目录的 `Packages` 和 `repodata` 是稳定发布入口，由第九章的正式发布流程以原子切换方式维护。RpmRepo 过程仓物化不得创建或修改 `releases`、根目录链接及 `RPM-GPG-KEY-openEuler`。启用内置签名时，新 RPM 已在 Manifest 封账前签名；物化和正式发布均复用最终 RPM，不重新签名。正式发布安装匹配的公钥，不签名 `repomd.xml`。

Ready 过程仓目录不可修改。创建新版本时必须使用新的 `repositoryUID`，并通过 `baseRepositoryUID` 显式引用基础仓；Artifact Manager 根据基础仓元数据中的 Project、架构和 Build name 定位其实际目录，调用方不得传递本地路径。

#### 8.5 数据模型

控制面 RpmRepo 的类型统一见 [数据模型](data-models.md)，推进与恢复规则见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md)。本节只定义 Artifact Manager 的请求、持久化记录和对外响应；其状态不等同于控制面 RpmRepo 的状态。

```go
type RepositoryState string

const (
	RepositoryCreating RepositoryState = "Creating"
	RepositoryReady    RepositoryState = "Ready"
	RepositoryFailed   RepositoryState = "Failed"
	RepositoryDeleting RepositoryState = "Deleting"
)

type ManifestReference struct {
	JobName string `json:"jobName"`
}

type RepositoryRecord struct {
	SchemaVersion      int                          `json:"schemaVersion"`
	RepositoryUID      string                       `json:"repositoryUID"`
	RepositoryName     string                       `json:"repositoryName"`
	Project            string                       `json:"project"`
	BuildName          string                       `json:"buildName"`
	TargetArch         string                       `json:"targetArch"`
	BaseRepositoryUID  string                       `json:"baseRepositoryUID,omitempty"`
	Manifests          []ManifestReference          `json:"manifests"`
	RequestDigest      string                       `json:"requestDigest"`
	SigningFingerprint string                       `json:"signingFingerprint,omitempty"`
	State              RepositoryState              `json:"state"`
	Attempt            int                          `json:"attempt"`
	RepositoryDigest   string                       `json:"repositoryDigest,omitempty"`
	ContentURL         string                       `json:"contentURL,omitempty"`
	RPMs               map[string]RepositoryRPMMeta `json:"rpms,omitempty"`
	Warnings           []RepositoryWarning          `json:"warnings,omitempty"`
	Failure            *FailureInfo                 `json:"failure,omitempty"`
	CreatedAt          Timestamp                    `json:"createdAt"`
	UpdatedAt          Timestamp                    `json:"updatedAt"`
	CompletedAt        *Timestamp                   `json:"completedAt,omitempty"`
}
```

请求与响应结构见附录 B.3。CreateRepositoryRequest 是内部业务请求，Project、BuildName 由路由注入；HTTP 正文只包含 repositoryUID、repositoryName、targetArch、baseRepositoryUID 和 manifests，不重复传递作用域。请求摘要由规范化后的全部业务请求字段（含路径作用域）计算。`Manifests` 先按 `JobName` 排序；重复引用、空输入、重复 `JobName` 或不合法 Job 名称均返回 `422`。Artifact Manager 还必须重新计算并校验 `repositoryUID` 与规范化请求一致。相同 `repositoryUID` 和相同请求摘要是幂等重试；相同 UID 对应不同摘要返回 `409 RepositoryIdentityConflict`。

`RepositoryRPMMeta` 记录文件名、SHA-256、大小、RPM name、epoch/version/release、arch、source RPM、specName、provides 和 requires。键使用仓库内唯一文件名。RPM 明细持久化在不可变的 `.repository.json` 中，`history/{buildName}/.records` 只保存轻量状态，不重复存储该字段。

#### 8.6 内部 API

RpmRepo Controller 通过以下内部物化接口请求仓库生成，不访问 Artifact Manager 的私有 `${dataDir}`，也不通过 Artifact 下载接口逐个下载 RPM 后在 Controller Manager 本地生成仓库。

过程仓管理接口成功返回 `RepositoryResponse`，业务失败返回附录 B的 JSON `APIError`。`code` 用于机器判断，`message` 供诊断，`retryable` 表示是否可重试。错误正文的 `requestID` 取自请求的 `X-Request-ID`，当前不自动生成 ID 或统一设置响应头。调用通用方法检查的入口在方法不支持时返回文本格式的 405；其他路由也可能返回 404，不能假定所有错误均为 JSON。队列满返回整数秒 `Retry-After: 5`；调用方优先使用该 header，否则采用自身指数退避。

`attempt` 从 1 开始，只在服务端接受一次新的执行尝试时增加。查询、相同请求的并发提交以及 Ready 结果重放均不增加。`pollAfterSeconds` 只在 `Creating` 时返回，首版固定为 5；它是轮询下限，不是完成期限。

##### 8.6.1 提交物化

```http
POST /internal/v1/projects/{project}/builds/{buildName}/repositories
Content-Type: application/json
```

请求体中的确定性 `repositoryUID` 同时作为物化操作的幂等键，不再要求额外的 `Idempotency-Key` 请求头。

处理规则：

| 条件 | HTTP 状态 | 响应与行为 |
|------|-----------|------------|
| 首次接受 | `202 Accepted` | 原子持久化 `Creating, attempt=1` 后入队，返回 `RepositoryResponse` 和 `Location: /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}` |
| 相同请求正在执行或排队 | `202 Accepted` | 返回原 `Creating`，不重复入队、不增加 attempt |
| 相同请求已经 Ready | `200 OK` | 返回原 Ready 结果 |
| 相同请求处于可重试 Failed | `202 Accepted` | 原子增加 attempt、清空旧 Failure、写为 Creating 后重新入队 |
| 相同请求处于不可重试 Failed | `200 OK` | 返回原 Failed 结果，不重新执行 |
| 相同 UID、不同请求摘要 | `409 Conflict` | `RepositoryIdentityConflict` |
| 请求字段非法、UID 计算不一致或 Manifest 引用重复 | `422 Unprocessable Entity` | 返回对应稳定错误，不创建记录 |
| 接受前已确认 Manifest、Artifact 或基础仓过期 | `410 Gone` | `MaterializationInputExpired`，不创建或推进 attempt |
| 内存待执行队列已满 | `429 Too Many Requests` | `RepositoryQueueFull`、`retryable=true` 和 `Retry-After: 5`；不得先创建 Creating 记录 |
| 服务正在关闭、元数据存储暂不可用 | `503 Service Unavailable` | 稳定错误、`retryable=true` 和 `Retry-After` |

只有成功持久化 Creating 记录后才能返回接受成功并入队。入队与记录写入不是单一事务；启动恢复载入活动记录后，Manager 每 5 秒检查内存中的 Creating 和 Deleting 记录，重新入队既未排队也未运行的任务；两类任务复用有界 worker 队列，同一标识不并发执行；该检查不是全量磁盘扫描。响应不等待 `createrepo_c` 完成。

##### 8.6.2 查询状态

```http
GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}
```

存在记录时统一返回 `200 OK` 和 `RepositoryResponse`：

- `Creating` 包含 attempt 和 `pollAfterSeconds`；
- `Ready` 必须包含不可变的 `contentURL` 和 `completedAt`；本批次跳过冲突文件时附带 `warnings`，无告警则省略。完整 RPM 索引仅保留在内部 `.repository.json` 中；
- Controller 按预期的 `repositoryUID` 与 `Ready` 确认过程仓；正式发布按预期的 `buildName` 与 `Ready` 确认。内容摘要仅保留在 Artifact Manager 内部记录和索引文件中，用于完整性校验与重启恢复，不写入 RpmRepo 状态，也不在仓库或发布响应中返回。
- `Failed` 必须包含 attempt 和 Failure，且 `Failure.retryable` 明确能否用完全相同的 POST 请求重试；
- `Deleting` 只返回身份、状态和时间字段，不再返回可用内容地址。

每条冲突告警的 `code` 为 `PackageConflict`，`jobName` 指向被跳过文件所属的 Job，`message` 说明文件名或 NEVRA 冲突及保留的来源。每批告警文本预算为 64 KiB，完整详情逐文件写入日志。只记录本批告警，不继承基础仓告警。告警随 `.repository.json` 和 Ready 记录持久化，重启补写 Ready 时从索引恢复。相同请求的重复 POST 和 GET 返回相同告警。

记录不存在或不属于路径指定的 Project、Build 时返回 `404 Not Found / RepositoryNotFound`。GET 从不改变状态或 attempt；始终查询明确 UID，不隐式选择最近提交或最近 Ready 的过程仓。

##### 8.6.3 删除仓库

```http
DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories
```

不使用请求体，服务端先持久停止该 Build 的两类仓库生产并等待在途任务排空，再清理其全部过程仓，不删除发布仓或继承自其它 Build 的过程仓。调用方先确认发布仓删除完成；具体范围、`202/204` 与重试契约统一见 10.4。

##### 8.6.4 仓库内容

```http
GET /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}
```

只为 `Ready` 仓库提供只读内容。服务端按 UID 查找记录，并确认其 Project、BuildName 与 URL 一致；未知 UID 或归属不符返回 404。Creating 返回 `409 RepositoryNotReady`，Failed 和 Deleting 返回 `410 RepositoryUnavailable`。路径必须经过规范化并限制在仓库目录中，支持 `GET`、`HEAD`、单区间 `Range`、`ETag` 和条件请求；不支持多区间 Range，目录列表关闭。`ETag` 使用目标文件 SHA-256 的强校验值。部署方可通过网络边界决定是否公开该接口。

当前内部管理 API 暂不执行 Token 校验，只能暴露在受信任的组件网络中，并通过网络策略限制为 Controller Manager 访问。后续接入统一的组件身份认证时再增加认证，不改变接口业务语义。

##### 8.6.5 错误分类与停机

以下错误不可使用相同 UID 自动重试：请求或身份冲突、Manifest 内容非法、RPM 无法解析、架构不兼容、输入已经过期以及本地文件系统布局不满足硬链接要求。单个 Job 的清单、RPM 或产物错误在失败记录的 `failure.jobName` 中标明对应输入；无法归属到单个 Job 时留空。命令超时、`createrepo_c` 临时失败、瞬时 I/O 错误和磁盘空间不足标记为 `retryable=true`；调用方仍必须遵守退避，不能无限快速重试。服务端错误信息不得包含本地绝对路径、Token 或命令环境。

停机先调用 HTTP `Shutdown`，在 `--shutdown-timeout` 内等待活动 HTTP 请求结束，随后关闭服务并取消后台 Manager context。当前不等待后台 worker 全部退出，也不保证退出前持久化中断状态；未完成任务依靠下次启动恢复。探针行为见[可观测性与健康检查](#可观测性与健康检查)。

进程崩溃可能留下 Creating 记录，启动时按 8.9 校验最终目录。启动扫描及恢复初始化在 HTTP 监听前完成，不等待重新入队的任务全部执行完毕。

#### 8.7 物化算法

单次物化按以下顺序执行：

1. 在 Repository Manager 锁内校验或创建并持久化 `Creating` 的 `RepositoryRecord`，通过队列和运行标记保证同一 UID 至多一个物化任务；正文生成在锁外执行，见 10.1。
2. 校验基础仓存在且为 `Ready`，并且 Project 和架构与请求一致。
3. 按 Job 逐个校验 `Completed` 清单及签名指纹（见 5.4、8.7.1），按清单顺序提取 `packages/` 下的 RPM。首次访问复用恢复时扫描的回执，后续只读取清单中这些 RPM 的回执，要求均为 `Completed`。释放 Job 锁后再校验文件正文。
4. 每个输入 Job 在 `packages/` 下至少要有一个二进制或源码 RPM，否则返回 `422 ManifestContainsNoPackages`。每次物化尝试对本批每个输入 RPM 流式校验一次大小和 SHA-256，以最终 Manifest 为准，不使用签名前的上传摘要。缺少 RPM、清单损坏或输入产物过期时，在失败记录中标明 Job 名称。
5. 解析 RPM 头和依赖关系时复用已校验的大小和 SHA-256，不再为计算摘要读取正文。文件名取自 Artifact 的 `relativePath`，签名副本的磁盘文件名不参与源码包识别。二进制 RPM 从 `SOURCERPM` 末尾的版本和发行号分隔符推导 `specName`，不要求与子包版本一致；源码 RPM 使用自身名称和 `src` 架构，即使头信息报告的是构建架构。无法确定归属时记录出错的 Job 名称并使本次请求失败。
6. 每个 RPM 都必须匹配目标架构、`noarch` 或 `src`，否则返回 `PackageArchitectureMismatch`。源码包与同名同版本的二进制包使用不同的 NEVRA。
7. 在对应 `repositories/{project}/{arch}/history/{buildName}/.work/{repositoryUID}-{random}` 创建工作目录，与最终 `steps/{repositoryUID}/` 位于同一文件系统。
8. 基础仓存在时，读取其不可变 `.repository.json` 中的 RPM 元数据，只将非本批输入 spec 的旧 RPM 硬链接到工作目录，并复制 `repodata` 供 `--update` 复用；校验目录项与元数据一致，但不重新解析或哈希旧 RPM。基础仓和工作目录必须位于同一文件系统；硬链接失败不静默退化为完整复制。
9. 按 8.7.1 检查签名指纹。优先保留第 8 步继承的文件，再按 Job 名称和清单相对路径升序逐个处理 RPM。同名同摘要文件去重。同名不同摘要或同一 NEVRA 不同文件名时，保留先入仓的文件，记录 `PackageConflict` 日志并继续处理该 Job 的其他文件。`cause` 区分文件名冲突与 NEVRA 冲突，并说明涉及的 RPM 文件名和双方 spec，以及保留哪一方。仅将接收的文件硬链接到工作目录并写入索引。物化不调用签名后端，不修改原始上传、最终产物或基础仓。
10. 执行 `createrepo_c --update`。命令使用参数数组而非 shell 拼接，设置超时、固定 locale 和受限环境。失败时记录稳定错误码，不向调用方返回原始命令输出。
11. 确认生成的 `repodata/repomd.xml` 存在且为普通文件。
12. 计算本次最终内容的 `repositoryDigest`：按仓库相对路径排序，对每个文件的路径、大小和 SHA-256 编码后计算整体 SHA-256；RPM 复用已校验的基础仓元数据或本批 Manifest 的最终 RPM 摘要，其他文件现场计算摘要。物化重试始终读取同一封账版本，不重新生成签名字节。
13. 写入并 fsync `.repository.json`，再将工作目录以不覆盖语义原子重命名为最终目录。
14. 原子写入 `Ready` 元数据，并向等待该 UID 的请求广播完成。

任何一步失败都不得暴露工作目录为可下载仓库，也不得修改基础仓或输入 Artifact。

##### 8.7.1 已签名产物的一致性

签名与验签在 5.2 的封账流程中完成。首次接受物化时仍将当前配置公钥的完整指纹冻结到 `RepositoryRecord.SigningFingerprint` 与 `.repository.json`，关闭签名时为空；它不由请求提供，也不改变 `repositoryUID` 计算规则。

本批每个 Manifest 的签名指纹以及基础仓指纹必须与记录一致，包括空指纹；不允许混入未签名产物、其他密钥签名产物，或在物化时临时补签。首次无基础仓可直接使用符合策略的最终清单。所有本批文件按 Manifest 最终摘要校验，之后与基础仓文件一样只读复用。

相同 UID 的未完成任务只在当前部署指纹与冻结记录一致时恢复，否则使用 `SigningConfigurationChanged / retryable=true` 等待配置恢复。Ready 重放返回原结果。正式发布核对源仓指纹与配置公钥一致，不重复签名。物化失败只处理仓库工作目录，不删除或改写封账产物。

#### 8.8 并发和一致性

- 同一 `repositoryUID` 同时最多一个物化任务；状态提交受 Manager 锁保护，删除与在途任务的交互按 8.10 处理。状态查询和 Ready 内容读取可与正文生成并发。
- 不同仓库可以并发物化，即使它们引用同一个 Ready 基础仓；基础仓不可变，因此读取无需串行化。
- 清理与物化之间不建立引用或锁协调；生命周期总则见第十章，仓库删除并发语义见 8.10。
- `baseRepositoryUID` 必须指向已经 Ready 的仓库，禁止引用 Creating、Failed 或自身；由此仓库依赖图保持无环。
- 多个请求可以从同一基础仓产生不同分支；某个 Build 的唯一后续版本由 8.3.3 的控制面串行推进及恢复契约确定。

#### 8.9 失败、重试和恢复

| 场景 | 处理 |
|------|------|
| 清单不存在或未 Completed | 标记 `Failed / ManifestNotReady / retryable=false`，记录对应 `jobName`，不发布目录 |
| 清单 JSON 损坏或归属不匹配 | 标记 `Failed / ManifestInvalid / retryable=false`，记录对应 `jobName` |
| 读取清单、产物元数据或 RPM 正文发生 I/O 错误 | 标记 `Failed / StorageError / retryable=true`，记录对应 `jobName`；按原批次重试，不跳过 Job |
| 基础仓不存在或不是 Ready | `422 BaseRepositoryNotReady` |
| 同 UID 不同请求 | `409 RepositoryIdentityConflict` |
| RPM 非法或 spec 无法识别 | 标记 `Failed / PackageMetadataInvalid / retryable=false`，记录对应 `jobName` |
| 硬链接返回跨文件系统 | 标记 `Failed / RepositoryFilesystemMismatch / retryable=false` |
| `createrepo_c` 超时或取消 | 标记 `Failed / RepositoryCommandTimeout / retryable=true`，不发布目录 |
| `createrepo_c` 执行失败 | 标记 `Failed / RepositoryCommandFailed / retryable=true`，不保存原始 stdout/stderr，不发布目录 |
| 输入清单或基础仓签名指纹不匹配 | `ManifestSigningMismatch` 或 `BaseRepositorySigningMismatch`，`retryable=false`；清单错误记录来源 `jobName`，不发布目录 |
| 未完成物化记录的指纹与当前配置不一致 | 标记 `Failed / SigningConfigurationChanged / retryable=true`，保留原指纹，不发布目录 |
| 磁盘空间不足 | 标记 `Failed / InsufficientStorage / retryable=true`，不发布目录 |
| 输入被删除，或完整读取 RPM 后确认大小或 SHA-256 不符 | 标记 `Failed / MaterializationInputExpired / retryable=false`，不发布目录 |
| 停机或崩溃中断 | 不保证写入统一的中断状态；下次启动按持久化的 Creating 记录恢复 |
| 提交响应丢失 | 调用方使用相同 UID 查询；禁止生成新 UID 盲目重试 |
| 状态查询暂时失败 | RpmRepo Controller 指数退避，不重复提交不同请求 |
| API 状态更新失败 | 仓库保持 Ready，RpmRepo Controller 继续重试 API 更新 |

服务启动时扫描各目标仓 `history/{buildName}/.records/` 的 UID 和状态，只把 `Creating`、`Deleting` 完整记录载入内存以恢复任务。Ready 和 Failed 只保留 8.4 定义的路径索引，按 UID 查询时从轻量元数据文件读取，用完即可回收。读取 Ready 记录时检查 `.repository.json` 是否存在；缺失时本次请求视为 `RepositoryContentMissing`，不提供内容或基础仓引用。

物化完成时先基于记录副本构造 Ready/Failed 结果，成功落盘后才移除内存中的 Creating 记录；落盘失败保持 Creating，并临时保留轻量结果，由每 5 秒的补偿循环仅重试结果写入，不重新物化。成功落盘或转入 Deleting 后释放待写结果，DELETE 不能提前确认已排空。进程重启丢失内存中的待写结果时，按下述持久记录与最终目录恢复。

启动恢复对 Creating 记录区分以下情况：

- 最终目录中的 `.repository.json`、仓库身份、请求摘要、签名配置指纹及目录摘要均校验通过，补写 Ready，不重复物化。
- 确认内容缺失、格式或文件类型非法、身份或摘要不匹配，保持 Creating 并重新入队。
- 读取索引、遍历目录、获取文件信息或计算摘要时遇到 I/O 错误、权限不足等存储异常，保留原记录并停止本次启动，不将该任务重新入队。存储恢复后重启，重新校验最终目录。

Deleting 记录继续删除。各 `history/{buildName}/.work/` 中超过恢复宽限期的任务目录按过期时间清理。Ready 仓不在启动时逐个重算目录摘要，发布任务需要 RPM 明细时才读取其 `.repository.json`。

恢复扫描完成前 HTTP 服务尚未监听，探针行为见[可观测性与健康检查](#可观测性与健康检查)。

#### 8.10 清理与保留

仓库与 Artifact 的生命周期及硬链接语义见 10.2。以下为已持久化的单条 `Deleting` 记录的恢复协议。新发布仓清理只走 10.4 的 Build 级 DELETE，不再生成单条发布删除任务。

删除顺序：

1. 恢复 `Deleting` 记录，拒绝新的内容请求和基础仓引用；
2. 把最终目录原子移动到同一目标仓下的 `history/{buildName}/.trash/`（过程仓）或 `releases/.trash/`（正式仓）；
3. 删除 trash 中的目录，再移除元数据和内存记录。

删除暂存路径固定为过程仓 `.trash/{repositoryUID}-deleting` 或正式仓 `.trash/{buildName}-deleting`，无需另存随机路径。创建暂存目录、移动正文、递归删除或删除元数据任一步失败，均保留 Deleting 记录及定位索引；只有正文和暂存目录清理成功才移除元数据。每 5 秒队列补偿会重试未排队且未运行的 Deleting 任务；重启恢复沿用同一暂存路径。删除与创建共用有界 worker，同一任务仍在物化或发布时先等待其退出，不并发清理工作结果。

### 九、正式发布

#### 9.1 职责边界

正式发布由 RpmRepo Controller 驱动。调用方确定发布门禁、源仓和排除 spec 集合，持久化固定请求后提交并确认结果；详细业务规则统一见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md)。

Artifact Manager 按 9.2 的请求契约校验源仓与排除集合，执行 9.4 的正文生成和原子切换，并负责状态查询、内容读取以及 9.6 的恢复与保留。Artifact Manager 不根据 Build type 推导删除集合：全量和增量 Build 均提交最终过程仓的 repositoryUID，由调用方根据 Project、BuildInfo 和发布策略完整计算 excludeSpecs。

同一 `{project}/{arch}` 的业务推进由控制面串行组织；Artifact Manager 不跨请求推断业务发布顺序。过程仓 Ready 不等同于正式发布 Ready。

#### 9.2 标识与数据模型

同一个 Project 和架构只有一个稳定发布入口，但可以保存多个不可变发布版本。Build name 由唯一 UUID 生成且不复用，一个 Build 最多对应一个正式发布版本，因此直接使用 `buildName` 作为发布记录和 release 目录的唯一标识，不再生成独立的发布 ID。

创建请求与响应结构见附录 B.3；本节保留持久化模型和状态机。

发布身份和请求内容分离：`buildName` 标识不可变版本，`requestDigest` 根据以下规范化字段计算 SHA-256：

```text
buildName
project
targetArch
sourceRepositoryUID
按字典序排列的 excludeSpecs
```

各字符串使用长度前缀编码，不能直接拼接。同一 `buildName` 和相同 `requestDigest` 是幂等重试；同一 `buildName` 对应不同摘要必须返回 `409 ReleaseIdentityConflict`。发布成功后不得使用相同 Build name 更换源仓或排除集合重新发布，修正内容必须创建新 Build。Project 与架构共同确定稳定发布目标和正式版本的本地路径。

```go
type ReleaseState string

const (
	ReleaseCreating ReleaseState = "Creating"
	ReleasePrepared ReleaseState = "Prepared"
	ReleaseReady    ReleaseState = "Ready"
	ReleaseFailed   ReleaseState = "Failed"
	ReleaseDeleting ReleaseState = "Deleting"
)

type ReleaseRecord struct {
	SchemaVersion       int          `json:"schemaVersion"`
	BuildName           string       `json:"buildName"`
	Project             string       `json:"project"`
	TargetArch          string       `json:"targetArch"`
	SourceRepositoryUID string       `json:"sourceRepositoryUID"`
	ExcludeSpecs        []string     `json:"excludeSpecs,omitempty"`
	RequestDigest       string       `json:"requestDigest"`
	State               ReleaseState `json:"state"`
	ReleaseDigest       string       `json:"releaseDigest,omitempty"`
	Failure             *FailureInfo `json:"failure,omitempty"`
	CreatedAt           Timestamp    `json:"createdAt"`
	UpdatedAt           Timestamp    `json:"updatedAt"`
	CompletedAt         *Timestamp   `json:"completedAt,omitempty"`
}
```

`excludeSpecs` 可以为空，非空时必须去重并按字典序规范化。Artifact Manager 必须校验源 RepositoryRecord 的 Project、架构和 `buildName` 均与请求一致，禁止使用其他 Build 的过程仓作为本次发布内容。Artifact Manager 从源仓 RPM 头中的 `specName` 判断是否删除，禁止由文件名推导；命中 `excludeSpecs` 的 RPM 全部排除，其余 RPM 全部保留。排除集合中的 spec 在源仓不存在视为幂等删除，不作为错误。调用方必须在提交前完整推导删除集合，Artifact Manager 不再查询 Project 或 BuildInfo 补充策略。

发布请求不携带公钥路径、公钥正文或公钥摘要。Artifact Manager 配置了只读公钥路径时，将该文件复制为 release 中的 `RPM-GPG-KEY-openEuler`，并把实际 SHA-256 记录到 `.release.json` 供审计；未配置时不生成该文件。公钥完全属于服务端发布配置，不参与请求身份和幂等判断。

正式发布的实际状态迁移：

```text
Creating -> Prepared -> Ready
    |
    +----> Failed
Failed -> Creating（相同请求且 failure.retryable=true）
Ready -> Failed（启动恢复发现发布记录与索引缺失或不一致）
Prepared -> Failed（启动恢复发现正文或摘要无效）
Creating/Prepared/Ready/Failed -> Deleting
```

`Prepared` 是内部持久化检查点，表示不可变正文已经完整落盘但尚未确认稳定入口切换；创建和查询响应将其投影为 `Creating`，不允许读取其内容。worker 保存检查点后自动激活，激活失败保留 Prepared 并记录日志，每 5 秒补投一次；重试只执行入口切换与 Ready 落盘，不重复生成发布目录。停止标记和清理占用始终优先于自动激活。

`Ready` 表示该版本至少成功激活过，即使后续被新版本替代也保持 Ready；启动恢复发现索引缺失、身份或摘要不一致时可标记为 Failed。正文创建失败不会切换此前的 current。已持久化的 Deleting 任务继续恢复，当前稳定入口指向的版本禁止删除。

#### 9.3 内部 API

提交发布。Project、BuildName 由路径获取并注入业务请求；HTTP 正文仅包含 targetArch、sourceRepositoryUID、excludeSpecs：

```http
POST /internal/v1/projects/{project}/builds/{buildName}/releases
Content-Type: application/json
```

创建、查询响应统一使用 `ReleaseResponse`，不返回内部 `ReleaseRecord` 或请求/内容摘要。公开状态为 Creating、Ready、Failed、Deleting；内部 Prepared 对外返回 Creating。`contentURL` 不持久化，仅在 Ready 响应中根据 Project、Arch 计算为 `/repositories/{project}/{arch}/`；Creating 返回 `pollAfterSeconds=5`。正式发布不记录执行次数，正文创建的可重试失败可沿用同一请求重放；激活重试由 Artifact Manager 自行完成，不消耗过程仓 attempt 预算。业务错误使用 B.1 的 `APIError`，通用 HTTP 错误边界沿用 8.6。

POST 首次接受、Creating、Prepared 和可重试失败重放返回 `202`；Ready 或不可重试 Failed 的相同请求返回 `200` 和已有状态，不重新执行。相同 Build name 对应不同摘要返回 `409 ReleaseIdentityConflict`，Deleting 返回 `409 ReleaseDeleting`，非法集合或源仓不满足条件返回 `422`，队列满返回 `429` 和 `Retry-After: 5`。提交仍会校验源仓可用性，源仓缺失不能保证重放成功，确认已知结果优先使用 GET。接受成功时返回：

```http
Location: /internal/v1/projects/{project}/builds/{buildName}/releases
```

查询和删除：

```http
GET    /internal/v1/projects/{project}/builds/{buildName}/releases
DELETE /internal/v1/projects/{project}/builds/{buildName}/releases
```

GET 返回 `200` 和已持久化状态，不触发执行；不存在或记录不属于路径指定的 Project 时返回 `404 ReleaseNotFound`。DELETE 不接受请求体，只清理该 Build 的发布版本、记录和临时目录，不删除过程仓；当前版本返回 `409 ReleaseInUse`，其余删除规则统一见 10.4。

POST 接受后，Artifact Manager 自动完成正文生成、稳定入口切换和 Ready 状态持久化。调用方仅通过 GET 轮询；GET 不推进任务。Prepared 的自动重试和重启恢复见 9.5、9.6，发布顺序仍由 RpmRepo Controller 的同目标串行队列保证。

稳定仓库内容地址为：

```http
GET /repositories/{project}/{arch}/{path...}
```

典型 DNF base URL：

```text
https://artifact.example/repositories/{project}/{arch}/
```

该地址是 Project 和架构对应的固定发布入口，不暴露 Build name，新版本激活后调用方无需修改 DNF 配置。接口通过 架构目录中的 `current` 链接解析到 `releases/{buildName}`，只允许 `GET` 和 `HEAD`，文件内容读取、Range、ETag 与路径规范化规则与 8.6.4 相同。服务端检查 current 的链接值，再按路径读取目标内容；当前没有基于目录 FD 的全链路保护，安全边界见第四章。

稳定发布入口允许公开匿名浏览目录：`/repositories/{project}/` 直接展示有当前 Ready 发布版本的架构，目标目录展示 `Packages/`、`repodata/` 和存在时的公钥；后两者只列出当前 Ready 版本中的普通文件。目录页只读，使用 `?page=N` 分页，每页最多 200 项；不列出 `history`、`releases`、内部记录或未发布目标。过程仓 `/repositories/{project}/builds/{buildName}/{repositoryUID}/` 不提供目录浏览。

路由与不可变过程仓地址 `/repositories/{project}/builds/{buildName}/{repositoryUID}/` 共用前缀。路径符合该层级且 `repositoryUID` 为 64 位小写十六进制时按过程仓路由解析；其他请求按 `/repositories/{project}/{arch}/` 稳定入口解析。下载 URL 不改变磁盘目录布局，也不改变内部过程仓状态查询接口。

稳定 URL 不返回重定向，避免客户端缓存历史 Build name；服务端在单次请求开始时取得 `current` 的目标快照，该请求的全部文件读取只能落到同一个 release。根目录的 `Packages`、`repodata` 和公钥链接固定指向 `current` 下的对应名称，因此切换时只需要替换一条 `current` 链接。

原子切换只保证单次请求的版本一致性，不提供跨 HTTP 请求的快照。DNF 在切换前取得旧 repomd、切换后按旧文件名读取元数据时可能遇到 404；当前不在稳定入口合并保留旧版本文件。稳定入口的调用方在切换期间可能需要刷新元数据后重试。

##### 稳定入口的发布可用性确认

single 构建不创建 RpmRepo。BuildInfo Controller 在派发前直接 GET 已有稳定内容接口：

```http
GET /repositories/{project}/{arch}/repodata/repomd.xml
```

此请求不触发发布、物化或状态推进，不扫描历史发布记录，也不遍历或校验全部 RPM。只按当前指针读取对应目标的发布状态与 repomd.xml，响应如下：

| 场景 | 响应 | 调用方行为 |
| --- | --- | --- |
| current 指向匹配目标的 Ready 发布，repomd.xml 可读 | 200，XML 正文，沿用内容接口的 ETag/Range 等规则 | 校验有效 XML 后使用稳定 base URL |
| 合法目标路径尚无 current 指针 | 404，APIError.code=ReleaseNotPublished，retryable=false | 仅使用 bootstrapRepos |
| current 已存在，但目标记录缺失、身份不匹配、未 Ready，或 repomd.xml 缺失/不可读 | 503，APIError.code=ReleaseContentUnavailable，retryable=true | 暂停新派发并重试，不作为尚未发布 |
| 文件系统访问失败、恢复尚未完成 | 503，APIError.code=ReleaseStorageUnavailable，retryable=true | 重试 |
| 参数非法 | 400，APIError.code=InvalidRequest | 修正请求，不能按未发布处理 |

错误正文使用统一 APIError JSON。只有明确的 current 不存在才能返回 ReleaseNotPublished；权限错误、I/O 错误、损坏链接、缺失目标文件不能混为该结果。其他内容路径仍沿用原有文件不存在语义，客户端不能把普通 404 或 ReleaseNotFound 当作未发布。启动恢复未能判定目标可用性时返回 503。

single 传给 Job 的地址为 `artifact://{instance}/repositories/{project}/{arch}/`，不是某个 buildName 的发布版本或过程仓。它与当前发布指针同步更新；探测成功不保证后续所有请求属于同一版本，切换时的跨请求一致性边界沿用上文。

稳定入口异常分类的验收统一见 12.4。

#### 9.4 发布算法与原子切换

一次发布按以下顺序执行：

1. 规范化请求，校验 `buildName` 及 `requestDigest`，持久化 `Creating` 记录后入队。
2. 查询本地源仓记录，要求为 Ready，且 Project、Build name 和架构与请求一致。
3. 在对应 `repositories/{project}/{arch}/releases/.work/{buildName}-{random}` 创建工作目录；最终 `releases/{buildName}/` 由工作目录整体原子重命名生成，不提前在最终目录内创建临时文件。
4. 读取源仓 `.repository.json` 和 RPM 元数据，删除 `specName` 位于 `excludeSpecs` 的 RPM，保留其余 RPM。
5. 将选中的 RPM 从过程仓 `Packages` 硬链接到工作目录；源仓保持不可变。跨文件系统失败返回稳定错误，不退化为无界复制。
6. `excludeSpecs` 为空时，发布 RPM 集合与源过程仓一致，复制源仓 `repodata`，不再运行 `createrepo_c`；非空时完整执行 `createrepo_c`，避免旧 metadata 包含被排除的 RPM。
7. 解析 `repomd.xml`，校验其引用文件的路径及 SHA-256；当前不进一步解析 primary 元数据核对 RPM 集合、架构和数量。
8. 复制服务端配置的公钥并记录其实际摘要；发布阶段不执行 RPM、repomd 或 updateinfo 签名。可选签名模式下，源仓 RPM 已在 Manifest 封账时签名，此处核对公钥指纹，不重复签名。
9. 计算 `releaseDigest` 时复用源过程仓已验证的逐包 RPM SHA-256，并核对发布目录中的文件名、大小和数量；`repodata` 与公钥仍按实际文件计算摘要，保持原有 `releaseDigest` 格式。写入包含请求摘要、源仓 UID 和排除 spec 集合的 `.release.json`，fsync 文件和目录。启动恢复仅对尚未完成的发布完整复核正文；已 Ready 的发布只核对记录与索引摘要，不重新读取全部 RPM。
10. 将工作目录以不覆盖语义原子重命名为 `releases/{buildName}`，再将记录持久化为 `Prepared`。
11. worker 保存 Prepared 后直接调用激活方法，取得 Release Manager 全局互斥锁并检查状态；激活入口不重新校验整个发布目录或摘要。
12. 读取 `current`；已经指向本次 `buildName` 时按幂等成功处理，否则继续切换。
13. 创建指向 `releases/{buildName}` 的临时符号链接，以 rename 原子替换 `current`，并 fsync 架构目录；目录打开、同步或 Ready 状态持久化失败时保留 Prepared，后台重试时确认已有 current 并补齐同步、落盘。`Packages`、`repodata` 和可选公钥是稳定链接，统一经过 `current` 解析。
14. 将 ReleaseRecord 标记为 Ready 并返回稳定 `contentURL`。如果控制面状态更新失败，RpmRepo Controller 使用相同 Build name 继续确认，不重新生成 release。

第 13 步是唯一生效点。在它之前失败，旧版本继续服务；在它之后进程崩溃，启动恢复根据 `current` 和 release 元数据补写 Ready。不能用依次删除再创建 `Packages`、`repodata` 两个链接作为切换机制，否则客户端可能观察到混合版本。

#### 9.5 并发与失败恢复

- 提交去重和激活由 Release Manager 的全局互斥锁保护，不同目标的激活也串行执行。相同 `buildName` 使用请求摘要判断是否为同一请求；正文生成可以按 worker 数量并行执行。
- RpmRepo Controller 保证同一目标串行；Artifact Manager 不判断控制面的发布先后关系。POST 表示授权完整发布，正文生成后自动切换入口；Controller 在 GET 确认 Ready 前保持检查点，不推进下一候选。
- 正文生成阶段若遇到 `createrepo_c` 执行失败、磁盘错误或公钥读取失败，不得切换指针；写入 Failed 并标明是否可重试。
- 物化结果（Prepared 或 Failed）落盘失败时，保留 Creating 和内存中的待写结果，每 5 秒仅重试写入，不重新物化、不切换 `current`、不确认排空。Prepared 落盘后才允许激活，仍须检查停止标记。进程重启后按 9.6 从持久记录和最终目录恢复。
- 提交响应超时属于结果未知，调用方必须先 GET 相同 Build name，不能改用其他 Build name 盲目重试。
- Ready 重复提交或重启恢复只确认已有结果，不重新切换 current，避免旧版本覆盖后续发布；回滚仅由已受理的 Build 删除流程显式请求。
- 当前版本保护及旧版本保留规则见 9.6。

#### 9.6 恢复与保留

启动时在 HTTP 监听前执行：

1. 逐条扫描各目标仓 `releases/.records/` 中的记录并恢复，建立路径索引，只将 Creating、Prepared、Deleting 完整活动记录保留在内存；
2. 对已 Ready 的发布，核对发布记录与 `.release.json` 的身份和摘要。校验通过后不重写记录，即使 `current` 仍指向该版本，也保留原有的 `completedAt` 和 `updatedAt`；
3. 仅对待恢复的 Creating、Prepared 发布完整复核目录摘要。正文有效且 `current` 已指向该版本时补写 Ready；
4. 正文有效且尚未切换的 Prepared 自动入队，仅恢复激活；Creating 若已完成目录提交则先恢复为 Prepared。Prepared 正文缺失、身份或摘要不一致时记录 `Failed/ReleaseContentInvalid`，不切换 current；已持久化停止标记的 Prepared 不入队，保留给清理流程。
5. 指针无效时不自动选择目录中“最新”的版本；相关内容读取可能失败，但不会使 `/readyz` 失败，需要管理员修复；
6. 清理超过 `--release-work-ttl` 且不属于活动 worker 的工作目录；
7. 对 Deleting 记录继续执行删除；运行期失败重试和固定 trash 路径恢复与过程仓相同，见 8.10。

恢复时区分内容校验失败与存储读取失败。确认目录或索引缺失、文件类型非法、索引格式错误、身份或摘要不匹配时，按原状态处理：Ready、Prepared 记录失败，Creating 保留待重试。若读取索引、遍历目录、获取文件信息或计算摘要时出现 I/O 错误、权限不足等无法确认内容的异常，则保留该发布记录，返回恢复错误并停止本次启动，不切换 `current`。存储恢复后重新启动，从原记录继续恢复。

Ready、Failed 记录在查询、重复提交或删除时按需从磁盘读取，不加入常驻缓存。状态成功持久化后同步更新缓存：进入活动状态时加入，进入 Ready、Failed 时移除。存储读取错误与记录不存在分开处理，前者返回可重试错误，不作为新请求创建记录。

切换 `current` 不删除旧版本。发布仓及其记录保留到对应 Build 删除，由 RpmRepo Controller 显式请求清理（10.4）。Artifact Manager 不按版本数量或时间回收，确保仍在使用的发布链可逐级回滚。容量规划需计入历史版本的元数据、索引和硬链接仍引用的 RPM 正文。

### 十、并发、删除与生命周期

#### 10.1 并发与锁模型

以下为单可写实例的并发边界。上传存储按 `(project, jobName)` 使用独立 Job 锁；仓库与发布模块仍使用各自 Manager 的锁。

| 保护对象 | 当前同步方式 | 锁内操作与边界 |
|---|---|---|
| 普通上传请求 | Job 锁下登记 Pending，相同幂等作用域的进行中请求返回冲突 | 配额与路径检查、最终提交在 Job 锁内；网络正文流式写入不持锁 |
| Artifact / Manifest 元数据 | 与日志共用对应 Job 锁；同一 Job 的封账执行去重 | 锁内冻结输入及提交清单；签名、验签和清单文件摘要计算在锁外执行，完成后重新核验冻结输入 |
| 封账签名 | 服务级有界 worker pool，默认 8 个 worker | 所有 Job 共用并发上限；队列有界，满载返回可重试错误，不持 Job 锁排队 |
| 日志流 | 对应 Job 锁 | 追加、恢复和封账在 Job 锁内，磁盘 I/O 不持 Store 全局锁；重放取得已提交边界和文件句柄后释放 Job 锁读取 |
| 文件签名 | 独立的请求级并发槽、活动集合及临时目录 | 正文接收前有界等待；文件 I/O、网络和外部进程不持全局锁，Job 清理按 7.6 取消并排空相关请求 |
| Job 数据删除 | 文件签名排空后持对应 Job 锁删除文件，全局锁仅用于清理内存状态 | 与同 Job 的日志追加、日志封账和元数据提交串行；调用方仍须先停止普通上传、RPM 封账及输入使用者 |
| 过程仓任务 | Repository Manager 全局读写锁及 `queued/running` 集合 | 提交、去重、状态落盘和队列标记受锁保护；物化和外部命令在锁外运行，完成后重新检查状态 |
| 发布任务与 current | Release Manager 全局读写锁及任务集合 | 正文生成在锁外；状态提交与 current 切换在锁内，不同目标的激活也串行 |
| 按 Build 删除仓库 | Manager 锁内检查活动任务并登记 Build 清理占用，递归文件删除在锁外执行 | 清理完成后锁内移除索引，其他 Build 可继续处理；完整协议见 10.4 |
| 按 Build 停止仓库操作 | 依次持 Release Manager、Repository Manager 写锁持久化停止标记 | 与提交及激活串行；不持锁等待后台任务结束，尚有活动任务时返回 202 |
| 鉴权、SSE | 认证缓存内部同步；订阅集合由 Store 全局锁保护 | 发布、关闭和移除 channel 串行；只做非阻塞发送，网络写入在锁外，慢订阅者断开 |

跨模块调用先获取源数据快照，再进入本模块的状态临界区；10.4 的停止标记操作按 Release Manager → Repository Manager 固定顺序加锁，其余跨模块操作不嵌套持有两个 Manager 的锁。不在持有 Store 或 Repository Manager 锁时执行签名命令；Store 不回调上层 Manager。Job 与仓库数据不提供跨进程协调，多个可写实例不能共享同一数据目录；文件签名临时根目录的排他锁只保护其自身生命周期。

Store 全局锁只保护 Job 锁表、Job 恢复完成标记、日志写入中断标记、封账执行标记和 SSE 订阅，不执行文件读写、摘要计算或磁盘同步。
获取 Job 锁前先登记引用并释放全局锁，再等待 Job 锁；释放时先解锁 Job，再减少引用。引用计数包含持有者和等待者，
归零即移除锁条目，不因历史 Job 增多而常驻全部锁。需要临时释放 Job 锁的 Manifest 封账在整个调用期间保留引用。
禁止持全局锁等待 Job 锁，避免与 Job 锁内更新内存状态形成反向锁顺序。

日志封账仍持对应 Job 锁校验全量 SHA-256，防止校验期间同 Job 追加或删除改变正文，但不再阻塞其他 Job。
不同 Job 可并发执行，不代表磁盘吞吐没有上限；日志追加仍逐块同步，不能通过省略 fsync 换取并发。
普通上传和 RPM 封账不通过持有全程锁与删除协调，调用方仍须保证停止写入和输入排空；文件签名另按 7.6 排空。删除前提与硬链接边界见 10.2、10.3。

#### 10.2 清理入口与生命周期

当前清理入口如下：

- 初始化完成后在后台调用一次 `CleanupTemporary`，仅扫描各 Job 的 `.uploads/`，按修改时间清理超过 `--temporary-upload-ttl` 的普通 `.tmp` 文件，跳过其它正文和元数据目录，不跟随符号链接。删除前在 Job 锁内复查文件及 Artifact 状态，跳过 Pending 上传，避免与在线上传冲突；并发删除导致文件或目录消失视为已处理。扫描失败记录脱敏日志，不阻止 HTTP 就绪，下次启动再次尝试；服务停止时取消扫描并等待退出。没有周期扫描，因此该值不是严格的最长存活时间。
- worker 启动前，仅扫描各 `repositories/{project}/{arch}/` 下的 `history/{buildName}/.work/` 和 `releases/.work/`，按任务目录修改时间清理超过对应 WorkTTL 的目录，跳过 steps、发布正文、元数据及 trash 目录，不跟随符号链接；所有工作和删除暂存目录均不在公开浏览或下载白名单中。
- 过程仓和发布仓由 RpmRepo Controller 按 Build 显式删除（10.4）。工作目录 TTL 不适用于已发布的版本。

临时文件后台清理不触发 Job 恢复；尚未访问的 Pending 上传仍受保护，等待该 Job 首次访问恢复或显式删除，不因 TTL 直接清除未判定的上传。

Artifact、Manifest 和活动日志尚无自动 TTL 清理，也没有完整的孤儿文件扫描。Job Controller 已通过 OldJob finalizer 接入 10.3 的按 Job 同步删除接口；业务历史回收不等同于 Artifact Manager 自行按日志年龄清理。

过程仓中的硬链接与最终 Artifact 正文有独立目录项，删除原产物不会移除已物化的 RPM。删除与物化并发时，尚未打开或链接的输入可能消失；任务会失败，不能保证后续重试仍可读取原输入。删除只能移除目录项，不能通过截断或覆盖正文释放空间；最后一个硬链接及打开引用释放后才实际回收数据块。

<a id="131-job-数据同步删除"></a>

#### 10.3 Job 数据同步删除

Job 与 OldJob 共用同一份数据，以制品实例、Project 和 Job 名定位，不区分 API 对象存储于 etcd 还是 ES。业务清理方先读取对象保存的 `ebs.io/artifacts` annotation，从 `Config/services` 解析对应实例的 internalURL；沿用实例默认规则，但显式实例缺失或配置读取失败时停止，不改投其它实例。

```http
DELETE /internal/v1/projects/{project}/jobs/{job}
```

- 不接受业务请求体；标识非法、携带正文或正文长度未知时返回 `400 InvalidRequest`。首次删除、重复删除、目标数据原本不存在均返回 `204`，无响应体。只有全部目标数据已清理才确认成功，不以 `202` 表示已完成。
- 清理范围：整个 `artifacts/{project}/jobs/{job}/`，包含原始产物、实时及封账日志、`.artifacts/`、`.manifest.json`、`.seal.json`、`.signed/`、`.signing/`、`.uploads/` 和 `.quarantine/`；同时释放该 Job 的订阅和内存恢复标记。
- 仅删除精确 Job 作用域，不扫描或删除过程仓、发布仓、current、其它 Job 或整个 Project。使用 `os.Root` 逐层打开父目录，拒绝符号链接父目录并核对打开前后的目录身份；Job 自身及其子目录中的符号链接只删除链接，不跟随目标。删除后同步父目录。这些文件系统安全检查不属于重复业务判断。
- 是否允许删除、普通上传/RPM 封账是否结束、是否仍有物化或重试依赖输入，均由上层业务保证。Artifact Manager 不查询 Job/OldJob/Build，不核验终态、归档状态或仓库引用数；上层也须阻止删除确认后的迟到上传重建数据。
- 文件系统失败返回 `503 JobDataCleanupFailed`、`retryable=true` 和 `Retry-After: 5`。部分完成仍可重试：按固定 Job 目录继续清理，不依赖元数据枚举临时正文；重启后即使元数据已删除，也能清理该 Job 下的剩余文件。配置的数据根目录无法打开属于存储错误，不能当作 Job 不存在。
- 未知响应可以重复同一 DELETE；资源缺失由接口以 `204` 表达。HTTP `404` 不能当作清理成功，它可能表示目标实例不支持该路由或地址配置错误。

文件删除持对应 Job 锁，不持 Store 全局锁，也不要求先恢复元数据；成功后短暂获取全局锁关闭该 Job 的 SSE 订阅，并移除 Job 恢复完成标记、日志写入中断标记和封账执行标记。
文件签名的活动请求由本接口调用 `pkg/filesigning` 阻止、取消并等待排空，临时目录清理完成后才删除 Job 正文，期限及失败处理见 7.6。接口不建立持久化删除墓碑，也不阻止清理完成后的重新上传，因此不能代替上层停止写入的保证。

上层接入契约：仅由 Job Controller 为删除中的 OldJob 调用本接口，前提是源 Job 已消失且归档已确认、写入已停止、输入使用者已排空；源 Job 分支及 dry-run 不调用。只有 204 才允许移除 OldJob 的 `ebs.io/job-cleanup`，失败或未知时保留对象与 finalizer 重试。数据清理后 API 对象可能暂时仍在，不回滚重建文件。归档意图、迁移确认和上层停止归档写入的前提统一见 [apiserver 归档协议](ebs-apiserver.md#job-删除与归档-finalizer)，不能仅凭 DELETE 或 Watch 删除事件推断完成。

apiserver 不直接连接 Artifact Manager；BuildInfo Controller 编排 Job/OldJob 删除，Build Controller 等待 BuildInfo 清理完成，二者不直接调用本接口。

删除验收与跨组件验证入口统一见 12.4。

<a id="132-按-build-删除过程仓和发布仓"></a>

#### 10.4 按 Build 删除过程仓和发布仓

两个 DELETE 均内置“停止接收 → 等待排空 → 删除”，无需单独的停止请求。Controller 先调用发布仓 DELETE，成功后才能继续过程仓清理：

```http
DELETE /internal/v1/projects/{project}/builds/{buildName}/releases
DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories
```

- 无请求体。每次 DELETE 先按 Project、BuildName 在 `repositories/{project}/.stopped/{buildName}/` 建立空目录作为停止标记，逐层核验目录并同步父目录。即使待删仓库从未存在也必须先落盘标记；标记不常驻内存、不开放下载、不随仓库清理而删除，不设置过期时间；Build name 不复用。
- 按 Release Manager → Repository Manager 顺序持锁，使标记写入与两类 Submit、自动激活串行。标记存在后拒绝该构建的新提交、幂等重放和激活，包括可重试 Failed 的重新提交以及后台完成后的自动激活，返回 `409 BuildStopped`。已受理任务允许结束，但 Prepared 不再激活；不回退已经生效的 current。
- 标记持久化后等待两个 Manager 的在途任务排空，再取得对应 Build 的清理占用并同步删除文件；不创建后台删除任务或持久化删除凭据。响应规则统一如下：

| 情况 | 响应与调用方处理 |
|---|---|
| 任一 Manager 仍有 Creating、Deleting、实际运行任务，或同一 Build 已被清理占用 | `202`，`Retry-After: 5`；稍后重复 DELETE |
| 对应类型文件已完整清理 | `204`，无正文；首次不存在和重复删除同样须确认停止标记及排空完成 |
| 发布版本仍被任一架构的 current 引用 | `409 ReleaseInUse`；保留发布仓，不继续过程仓清理 |
| 非法标识或携带请求体 | `400` |
| 存储失败 | 可重试 `503`，不能确认完成 |

响应丢失、部分清理或重启后，按同一作用域重新执行协议，不依赖内存中的完成标记。HTTP 404 可能表示路由或地址错误，不能当作清理成功；任务 GET 的 404 也不能证明迟到提交已被阻止。

两个接口均按 Project、BuildName 定位，在 Project 下扫描架构目录并清理同名 Build，跳过 Project 级的 `.stopped`；不要求元数据存在，不查询 apiserver。不根据 RpmRepo 当前的 repositoryUID 推导删除范围；该 UID 可能仍指向其它 Build 的继承基线。跨构建的源仓使用约束及 Job 停止使用过程仓的保证由上层业务负责。

- 过程仓 DELETE 仅清理各架构下的 `repositories/{project}/{arch}/history/{buildName}/`，包含所有 steps、`.records`、`.work`、`.trash`。
- 发布仓 DELETE 仅清理同目标下 `releases/{buildName}/`、`releases/.records/{buildName}.json` 及其原子写入临时文件，以及 `releases/.work`、`releases/.trash` 中属于该 Build 的临时目录；按最后一个后缀之前的完整名称匹配（工作目录使用随机后缀，删除暂存使用 `-deleting`），不能只做字符串前缀匹配。
- 删除后移除对应的内存定位索引和非活动记录。不清理 Job 产物/日志、其它 Build/Project 的仓库，也不删除继承基线。硬链接仅解除本目录项，不修改共享正文。
- 发布仓 DELETE 先检查所有架构的 current；被引用时按上表拒绝删除，保持 current 和发布仓不变，不回退到历史版本。是否允许删除 Build 由上层判断。
- 每个 Manager 在自身锁内复核活动任务并登记 Build 清理占用；条件不满足时按上表返回等待响应，避免排空检查与文件删除之间出现竞争。
- 递归文件删除在全局锁外执行，其他 Build 可继续查询、提交和持久化结果。清理占用期间，同一 Build 的提交、发布激活及已有单个过程仓的删除返回 `409 RepositoryDeleting/ReleaseDeleting`，避免与本次文件操作竞争；成功后回到锁内移除对应索引。成功或失败均释放临时占用，失败保留索引供下一次请求重试。占用不持久化，重启后的安全边界仍由 DELETE 的持久停止标记和活动任务恢复保证。
- 逐层核验父目录，拒绝符号链接父目录；使用 `os.Root` 删除，子项符号链接仅解除链接，成功后同步父目录。数据根目录无法打开属于存储故障，不能当作仓库不存在。

调用方先确认发布仓 DELETE 返回 204，再按上层删除顺序清理 Job/OldJob，最后调用过程仓 DELETE；直接删除 RpmRepo 也先删除发布仓。仅 204 表示对应阶段完成，其他响应或未知结果均保留删除进度并重试。检查点、`CleanupReady` 和 finalizer 的更新统一见 [RpmRepo Controller 删除协作](controller-manager~rpmrepo-controller.md#删除收敛与父资源协作)，父子资源顺序见 [Build Controller 7.7](controller-manager~build-controller.md#77-build-删除与派生-api-资源清理)。

构建级停止、删除及故障恢复验收统一见 12.4。

### 十一、认证、配额与安全

##
### 已发布构建删除与回滚

RpmRepo Controller 调用 `POST /internal/v1/projects/{project}/builds/{build}/releases/rollback`，
正文为 `{"targetArch":"aarch64","previousBuild":"上一版构建名"}`；previousBuild 为空时撤销发布。
接口沿用内部受信任组件网络边界，不向 Gateway 用户开放。
先持久停止待删除构建的新提交与激活并等待排空，再在发布锁内校验 current。
仅当 current 指向待删除构建时执行回滚；指向其它版本或不存在时保持不变，并确认当前目录持久化后成功返回。删除重试不会覆盖后续的新发布。
需要实际回滚时，目标必须属于同 Project/Arch、处于 Ready、未停止且 repomd.xml 可用；否则返回 409 RollbackReleaseUnavailable，
保留 current 和构建数据，不自动重建或跳过缺失的版本。
使用临时链接 rename 原子切换；最后一版移除 current，稳定仓库入口返回未发布。
目录 fsync 后返回 204；等待排空返回 202。Controller 收到 204 后可请求释放删除准入占用，再继续产物清理。重试及重启不覆盖意外的新 current。
普通发布仓 DELETE 仍保留 ReleaseInUse 检查，只有回滚/撤销确认后才删除当前构建的发布仓与过程仓。

## 11.1 Runner 认证与访问边界

Runner 使用现有短期 `type=runner` Token 直接请求 Artifact Manager。Artifact Manager 不自行签发 Token，也不依赖 Gateway 注入身份头，而是将 Token 发送给 ebs-gateway 公开 Token 校验接口：

```http
POST /auth/check
Authorization: Bearer <runner-token>
```

对于 Runner JWT，Gateway 验证签名、issuer、audience、有效期和 scopes 结构，不查询 ebs-apiserver 中的 Job 或 Runner；其他身份沿用 Gateway 各自的认证规则。验证成功时返回经过认证的身份：

```json
{
  "authenticated": true,
  "identity": {
    "type": "runner",
    "name": "runner-ct-aarch64-01",
    "scopes": []
  },
  "expiresAt": "2026-08-11T12:00:00Z"
}
```

Artifact Manager 必须确认响应中的 `identity.type=runner` 且 `identity.scopes` 为空，随后使用 `identity.name` 作为 Runner 名称；不能信任上传请求正文、查询参数或外部请求头提供的身份。其他合法 Token 类型由 Gateway 正常解析，但 Artifact Manager 必须拒绝。

普通上传、日志和 Manifest 封账认证以 Runner Token 身份为边界，不查询当前 Job 分配；不能将文件签名的实时归属校验推定为所有写接口都已具备。文件签名另外执行第七章的实时 Job/Project 校验。Artifact Manager 使用 URL Project 和 Job 定位 Artifact 元数据，校验已有 Manifest、日志流记录与该目录作用域一致；这是本地数据完整性校验，不要求 Artifact 保存业务归属字段。

鉴权时机：

| 操作 | 检查要求 |
|------|----------|
| 上传 Artifact | 读取文件正文前校验 Token；提交 Artifact 前确认 Token 仍在有效期内 |
| 完成 Job 上传清单 | 校验 Token，锁内冻结输入，锁外签名，锁内提交最终清单；不接受调用方指定签名策略 |
| 追加日志、查询日志流状态 | 校验 Token；允许使用短期认证缓存 |
| 完成日志流 | 重新校验 Token，在 Job 锁内完成目标日志流的摘要校验和封账 |

SSE 和活动日志正文读取遵循公开只读策略，不使用 Runner Token；部署方必须通过网络边界、并发连接数、读取速率和带宽限制控制访问。若后续将构建日志调整为非公开数据，这两个接口必须统一接入用户或服务身份鉴权，不能依赖不可伪造的 URL。

认证结果按 Token 摘要存入自动过期清理的 TTL 缓存，有效期不超过 `min(authCacheTTL, tokenExpiresAt-now)`，`authCacheTTL` 默认 1 小时。读取时立即拒绝过期条目；后台每 `min(authCacheTTL, 1min)` 清扫过期记录，不依赖 Token 再次访问。服务退出或后续初始化失败时停止清理任务并释放缓存。完成 Artifact、Manifest 和日志流时同样不得使用过期缓存，认证失败结果不缓存。

`/auth/check` 是公开接口，调用方无需提供独立的服务身份、mTLS 客户端证书或服务凭据，也不提交请求正文；请求中的 Bearer Token 是该接口唯一验证的凭据。接口必须通过 TLS 暴露并按 Token 身份和客户端地址限流。Artifact Manager、Gateway 以及其他调用方均不得记录 Token 原文或用于缓存的完整 Token。

`/auth/check` 不接受调用方指定待校验 scope；Runner 身份检查遵循本节前述约定。上传和下载文件正文不会经过 Gateway。

#### 11.2 配额与安全

当前实现的限制：

| 配额 | 说明 |
|------|------|
| 单文件大小 | 防止异常大文件耗尽存储 |
| 单 Job 总大小 | 控制单次构建产物规模 |
| 请求体大小和上传超时 | 有界读取，普通上传按请求截止时间中断阻塞读取（5.1.1） |
| Multipart metadata 和 header | 防止解析器被超大元数据或 header 耗尽内存 |
| 日志 chunk 大小 | 限制压缩请求和解压后正文大小，不单独计算解压比例 |
| 单 Job 日志总大小 | 限制活动日志规模，不包含日志速率限制 |
| SSE 发送队列 | 每个订阅者缓冲 64 条，慢消费者断开；未限制总连接数 |

Project 配额、单 Job 文件数、服务端 Runner 上传并发、速率和 SSE 总连接数限制尚未实现。

安全要求：

- 标识符和相对路径按 4.6 校验；文件系统访问边界见第四章。
- storage key 由服务端结合通过校验的 Project、Job 名及相对路径生成。
- Content-Type 只用于展示，不能作为可信文件类型。
- 完成上传前验证 SHA-256。
- 结构化服务日志和错误响应中不得输出 Token 或文件正文；日志内容和 Artifact 正文接口按其协议返回文件内容。
- Artifact 内容扫描尚未实现。
- 服务端不得自动解压客户端上传的归档文件。

<a id="十二容量运维与验收"></a>

### 十二、验收矩阵

#### 12.4 验收矩阵

以下是应验证的行为，不表示所有场景已有自动化测试。测试引用对应协议，不再另定义一套状态或错误规则。

| 场景 | 验证依据与结果 |
|---|---|
| Job 延迟恢复 | 4.1：启动不读取 Job 元数据；首次读写/封账/物化前恢复，同 Job 并发只完成一次恢复，不重置活动上传；失败可重试且不影响其他 Job；删除绕过损坏元数据并释放标记 |
| 上传成功、重试、并发重复 | 5.1：同一幂等作用域至多一个正文结果，相同输入返回原结果，不同输入冲突 |
| 上传中断与提交崩溃 | 5.1.2：在临时文件同步、正文 rename、元数据写入前后注入故障，恢复后不重复或丢弃已提交正文 |
| Manifest 封账与在途上传竞争 | 5.2：输入冻结、原始/最终摘要分离、同输入重试、不同输入冲突、签名失败不封账及只含日志的清单 |
| 签名与封账恢复 | 5.2.1：签名副本落盘前后崩溃、响应丢失、重启恢复、指纹变化、全局并发上限、队列满载、下载使用最终正文及清理竞争 |
| 日志追加与丢失响应 | 6.2：首块及后续追加均受限，满额时仍支持窗口内幂等重传，完整索引已落盘而汇总未更新时能恢复确认 |
| Job 锁隔离与生命周期 | 10.1：同 Job 的追加、查询、封账和删除串行；另一 Project 的同名 Job 不受阻塞；等待者计入引用，空闲锁条目释放；并发测试通过 race 检查 |
| 日志并发读取与 SSE | 6.2：重放只返回捕获的已提交索引范围；已打开正文在追加、封账和删除后仍按快照边界读取；并发重试只发布一次 chunk 事件，订阅退出后移除 |
| 日志异常与封账崩溃 | 6.2.5、6.2.6：覆盖残缺索引、正文短缺、空日志及正文移动后的中断，按既定规则恢复或标记损坏 |
| 鉴权与缓存过期 | 第十一章：有效 Runner Token 可上传，过期缓存不能延长 Token 有效期；Gateway 暂不可达不能伪造认证成功 |
| 队列满、重启与删除竞争 | 8.6、8.9、8.10：结果落盘失败保留 Creating 且不能提前确认排空；Deleting 失败运行期重试、队列去重、等待同标识运行任务退出，以及固定 trash 路径恢复 |
| 过程仓恢复 | 索引或正文暂时不可读时启动失败且记录不变，恢复可读后补写 Ready；确认内容缺失或无效时仍重新入队 |
| 稳定发布入口确认 | 9.3：未发布返回专用错误码；current、记录或 repomd 损坏、权限和恢复异常不能当作未发布；确认不触发写入或全量扫描 |
| Job 数据删除 | 精确作用域、重复删除、完整目录清理、硬链接不变、符号链接防护、残留重启及订阅释放；源 Job 归档不清数据，仅 OldJob 清理成功后移除 finalizer |
| Build 仓库删除 | 跨架构、多版本、Prepared 发布及继承基线保留、current 保护、精确临时目录匹配、部分删除与重启；慢删除不持全局锁，同 Build 互斥、其他 Build 继续执行，失败释放占用后可重试 |
| 持久停止标记 | 无任务时也落盘；拒绝跨架构迟到提交、可重试 Failed 重放及后台激活；重启和清理后仍有效，标记写入失败不得确认停止 |
| 容量与备份演练 | [容量与性能模型](#容量与性能模型)、[备份、恢复与磁盘故障](#备份恢复与磁盘故障)：记录峰值与恢复时间，验证整目录恢复后的内容及元数据一致性 |

<a id="197-runner-接入与验收"></a>

##### 12.4.1 文件签名

| 验收范围 | 必须覆盖 |
|---|---|
| 权限与作用域 | 非 Runner、错误 Job/Runner、删除中或非 Running 阶段、请求期间 UID 变化、个人工程/类型缺失或未知、Token 过期、Gateway 不可达；签名前和返回结果前同样校验 |
| 社区工程资格 | 社区工程允许签名、Project 查询使用匿名最小字段且 Job 查询保留 Runner Token、Project 不存在或响应异常时拒绝、处理期间社区改个人后不返回签名结果 |
| 输入与限额 | 不支持类型、keyName 缺失/非法、合法自定义密钥名原样传递、无服务端默认值或密钥映射、Signatrust 明确拒绝密钥、伪造扩展名、空文件、路径穿越、符号链接、大小/摘要错误、畸形 multipart、慢上传/慢读取、临时空间超限和并发槽满 |
| 签名结果 | EFI/KO/IMA 后端调用参数、非零退出、成功但输出缺失/空文件/符号链接/超限、输入与输出摘要分离、私有结果不可公开读取；不以本层测试承诺独立验签 |
| 客户端适配 | KO/IMA 使用 `.ko` 和 `cms`，IMA 输入不转码；客户端仅覆盖本次 payload；独立 working_dir、临时配置权限及清理、相对 TLS 路径不漂移、发布二进制成功汇总格式与固定版本一致 |
| 失败分类 | 退出 0 但失败计数非零、缺失/重复成功汇总、日志捕获超限、未知非零退出均不返回成功正文；远端错误文本不触发错误码猜测；显式 retryable=false 不因 5xx 被重试，原始工具输出不外泄 |
| 重试与临时文件 | 响应丢失/截断、代理超时、服务重启后重新提交原始文件；重复请求目录互不干扰且不复用结果，单请求只调用一次客户端，失败 payload 不复用，不创建持久化签名记录或幂等索引 |
| 配置与独立并发 | RPM disabled/local-gpg 时独立启用文件签名、各自并发不超过配置值、文件请求满载不占用 RPM 槽、两组超时独立生效、非正配置拒绝启动、等待释放后推进、排队超时及容量耗尽拒绝、超时/断连释放槽、Job 删除和停止取消排队请求 |
| 清理与退出 | 成功/失败/断连后清理、上传/签名/返回文件中删除、子进程退出确认、清理失败暂停准入并重试、异常退出后仅清理专属临时目录、不误删活动目录或现有 Job 数据；其它 Job 不被全局锁阻塞 |
| 业务联调 | 内核和模块签名后正确打包，部署验收在目标环境确认 EFI/KO/IMA 可用，RPM 封账再签名仍可验证，Runner 中止后本地代理退出，不向构建容器泄漏 Token |

<a id="811-验收场景"></a>

##### 12.4.2 过程仓物化

| 场景 | 必须验证 |
|---|---|
| 首次生成与迭代 | 无基础仓、多 Job 生成 DNF 可用版本；替换同 spec 全部旧 RPM，保留未涉及 RPM；后续请求可显式继承已确认版本 |
| 身份与输入一致性 | 同 UID 同请求并发只生成一次；不同请求冲突；同批和跨批文件名或 NEVRA 冲突仅跳过冲突文件，目录、索引和摘要一致。清单、RPM 解析、架构、签名指纹和跨文件系统错误不发布半成品 |
| 提交与状态恢复 | Creating 落盘后入队前、外部命令执行中、最终目录提交后及结果落盘时中断，恢复同 UID；控制面状态回填失败不重新物化 |
| 输入生命周期 | 原 Artifact 删除不破坏已有硬链接；尚未打开的输入被删除以 MaterializationInputExpired 失败，不发布半成品 |
| 内容访问 | Ready 前不可读，按路径和末级文件类型检查；不提供目录列表，父目录竞态按安全限制验收 |

##### 12.4.3 正式发布

| 场景 | 必须验证 |
|---|---|
| 正文与排除集合 | Ready 过程仓发布后 DNF 可用，被排除 spec 不存在；可选公钥与索引摘要一致，未配置公钥仍可使用 |
| 幂等与切换 | 相同请求只生成一次，不同输入冲突；失败保留旧版本；单请求版本一致，跨请求允许遇到切换并按协议重试 |
| 崩溃与激活重试 | Prepared/Failed 写入失败只补写结果，停止后不激活；正文 rename、current rename、目录同步和 Ready 落盘前后注入故障，重启确认已有 current，不由旧 Ready 重放覆盖新 current |
| 恢复时读取失败 | 模拟索引或正文暂时不可读，启动报错且原记录不变，恢复可读后可再次启动；确认缺失或损坏的内容仍按状态处理 |
| 保留与清理 | 重启后保留多个历史版本，按 Build 逐级回滚、删除和撤销最后一版；保护 current，恢复已持久化的 Deleting 记录 |

上层删除协作另按 [Job Controller 验收矩阵](controller-manager~job-controller.md#113-删除与归档协议验收) 验证；Artifact Manager 的 204 是数据清理确认，不代表 API 对象及其 finalizer 已同时提交。

<a id="十八待完善事项"></a>

### 十三、当前限制与后续工作

#### 当前限制

- 依赖数据目录独占写入和本地文件系统语义；尚无以目录 FD 为根的完整路径解析，不能抵御其他进程替换父目录造成的竞态。
- 普通 Artifact 不支持断点续传，文件签名不持久化结果；两者的重试及幂等边界不同，分别见第五、七章。
- 探针、备份和停机边界见 [可观测性与健康检查](#可观测性与健康检查)、[备份、恢复与磁盘故障](#备份恢复与磁盘故障)；当前不能以 readyz 的 200 推断所有业务依赖健康，也没有在线一致性备份屏障。
- 过程仓物化和正式发布使用 `CombinedOutput()` 收集 `createrepo_c` 输出，没有内存大小上限，也不持久化截断后的错误输出；对外仅返回稳定错误码。

#### 待实现

- 文件系统防竞态访问、有界外部命令输出、普通上传最低速率限制。
- 服务级停止接收、worker 排空与状态落盘的完整停机协议，以及反映停机和关键依赖故障的 readiness。
- 按需补充 primary 元数据与 RPM 集合的一致性验证、激活前内容复核及审计记录。
- Project 容量、单 Job 文件数、普通上传并发、日志速率及 SSE 总连接数限制；文件签名已有的并发与空间限额不属于此待办。
- Artifact/Manifest/日志保留策略、周期性上传临时文件清理、孤儿扫描及 Project 删除联动。启动后的临时上传清理、按 Build 删除仓库和按 Job 删除接口已经实现，边界见第十章。
- 上传、日志和仓库队列指标，以及持续失败日志的限频与聚合。
- 不支持的 schemaVersion 的读取拒绝或隔离策略。
- Artifact 内容扫描、Project 自定义保留策略、跨实例复制及外部镜像发布。

#### 待验证

Artifact Manager、Runner 签名代理和默认 Script 临时适配均已实现；目标 Signatrust 的 EFI/KO/IMA 文件可用性、真实容器隔离和失败恢复仍按 [文件签名验收](#1241-文件签名)执行。自动化测试不能替代目标签名环境的联调结论。

容量、启动时间、备份恢复及磁盘故障按[安全与运行边界](#安全与运行边界)中的要求实测；设计中的容量估算和验收场景不是已达成的性能或 SLA。

### 附录 A：API 通信矩阵

下表中的路径是 Artifact Manager 或 Gateway 实际接收的路径；前端可经 Nginx 代理访问 Artifact Manager，但代理前缀不属于 Artifact Manager API。`{project}` 和 `{job}` 标识同一 Job。

| 调用方 → 接收方 | 方法与路径 | 用途 | 当前认证与访问约束 |
|---|---|---|---|
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts` | 上传产物 | Runner Bearer Token；Artifact Manager 向 Gateway 校验 |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/signatures` | 同步签名 EFI/KO/IMA 文件 | Runner 身份、当前 Job 归属及社区工程资格 |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}/jobs/{job}` | 文件签名的实时 Job 归属及状态检查 | Runner Bearer Token，最小字段查询 |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}` | 文件签名的实时社区工程资格检查 | 匿名最小字段查询 |
| 监控采集方 → Artifact Manager | `GET /metrics` | 文件签名、存储容量、inode 和采集状态指标 | 无 Token 校验，仅向监控网络开放 |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete` | 校验上传集合、按部署配置签名并封账 | Runner Bearer Token；Artifact Manager 向 Gateway 校验 |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks` | 追加实时日志 | Runner Bearer Token；Artifact Manager 向 Gateway 校验 |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete` | 封账实时日志 | Runner Bearer Token；Artifact Manager 向 Gateway 校验 |
| Runner → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/status` | 查询日志流状态，恢复上传 | Runner Bearer Token；Artifact Manager 向 Gateway 校验 |
| Artifact Manager → Gateway | `POST /auth/check` | 验证 Runner Token 并获取 Runner 身份和过期时间 | 转发 Runner Bearer Token；调用方无独立服务凭据 |
| RpmRepo Controller → Artifact Manager | `POST /internal/v1/projects/{project}/builds/{buildName}/repositories` | 提交过程仓物化 | 暂无 Token 校验；仅限受信任的组件网络 |
| RpmRepo Controller → Artifact Manager | `GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}` | 查询过程仓状态 | 暂无 Token 校验；仅限受信任的组件网络 |
| RpmRepo Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories` | 删除指定构建的全部过程仓，见 10.4 | 暂无 Token 校验；仅限受信任的组件网络 |
| Job Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/jobs/{job}` | 同步删除 Job 的产物、日志及上传元数据，见 10.3 | 内部管理接口，部署时仅向受信任的业务清理方开放；组件认证边界同其它内部接口 |
| RpmRepo Controller → Artifact Manager | `POST /internal/v1/projects/{project}/builds/{buildName}/releases` | 提交正式发布 | 暂无 Token 校验；仅限受信任的组件网络 |
| BuildInfo Controller → Artifact Manager | `GET /repositories/{project}/{arch}/repodata/repomd.xml` | single 派发前确认稳定发布入口；尚未发布的精确语义见 9.3 | 公开只读，不经 Gateway 鉴权 |
| RpmRepo Controller → Artifact Manager | `GET /internal/v1/projects/{project}/builds/{buildName}/releases` | 查询正式发布状态 | 暂无 Token 校验；仅限受信任的组件网络 |
| RpmRepo Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/builds/{buildName}/releases` | 删除正式发布记录 | 暂无 Token 校验；仅限受信任的组件网络 |
| Runner、前端及其他读取方 → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/manifest` | 查询 Job 上传清单 | 公开只读，不经 Gateway 鉴权 |
| Runner、前端及其他读取方 → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts` | 列出 Job 产物 | 公开只读，不经 Gateway 鉴权 |
| Runner、前端及其他读取方 → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content` | 下载产物正文 | 公开只读，不经 Gateway 鉴权 |
| Runner、前端及其他读取方 → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/content` | 读取日志正文 | 公开只读，不经 Gateway 鉴权 |
| Runner、前端及其他读取方 → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/stream` | 订阅实时日志 | 公开只读，不经 Gateway 鉴权 |
| Runner、构建工具及其他读取方 → Artifact Manager | `GET /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}` | 读取过程仓文件 | 公开只读，不经 Gateway 鉴权 |
| Runner、构建工具及其他读取方 → Artifact Manager | `HEAD /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}` | 查询过程仓文件元数据 | 公开只读，不经 Gateway 鉴权 |
| Runner、构建工具及其他读取方 → Artifact Manager | `GET /repositories/{project}/{arch}/{path...}` | 读取当前正式仓文件 | 公开只读，不经 Gateway 鉴权 |
| Runner、构建工具及其他读取方 → Artifact Manager | `HEAD /repositories/{project}/{arch}/{path...}` | 查询当前正式仓文件元数据 | 公开只读，不经 Gateway 鉴权 |
| 健康检查 → Artifact Manager | `GET /healthz` | 存活探测 | 无认证 |
| 健康检查 → Artifact Manager | `GET /readyz` | 就绪探测 | 无认证 |

各接口的请求、响应及错误语义见第五至十一章及附录 B。内部管理接口尚未实现组件身份认证，部署时需限制访问来源；公开只读接口的访问边界由部署方控制。

构建阶段文件签名接口见 7.3；同步返回签名文件并要求 Runner 鉴权，不沿用产物公开下载策略。

### 附录 B：公共请求、响应与错误参考

#### B.1 失败记录、错误和列表结构

`upload`、`repository`、`release` 各自定义 `FailureInfo`，不共享业务失败类型。
上传和发布的失败记录使用以下字段；过程仓的失败记录额外包含可选的
`JobName string`（`json:"jobName,omitempty"`），用于定位异常输入 Job。
各数据模型中的 `FailureInfo` 指所属业务包内的类型。

```go
type FailureInfo struct {
	Code      string    `json:"code"`
	Message   string    `json:"message"`
	Retryable bool      `json:"retryable"`
	Time      Timestamp `json:"time"`
}

type APIError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	RequestID string         `json:"requestID"`
	Details   map[string]any `json:"details,omitempty"`
}

type ArtifactList struct {
	Items []Artifact `json:"items"`
}
```

API 错误响应的 `Content-Type` 为 `application/json`，客户端只能依赖稳定的 `code` 和结构化 `details`，不能解析 `message`。列表按 `(completedAt,id)` 升序返回该 Job 的全部 `Completed` Artifact，支持 `category` 过滤，当前不提供分页游标或文件名过滤。

#### B.2 HTTP 请求与响应结构

```go
type UploadArtifactMetadata struct {
	Category     ArtifactCategory `json:"category"`
	FileName     string           `json:"fileName"`
	RelativePath string           `json:"relativePath"`
	ContentType  string           `json:"contentType,omitempty"`
	Size         int64            `json:"size"`
	SHA256       string           `json:"sha256"`
}

type UploadArtifactResponse struct {
	Artifact Artifact `json:"artifact"`
}

type CompleteManifestRequest struct {
	Files []ManifestFile `json:"files"`
}

type CompleteManifestResponse struct {
	State              ManifestState `json:"state"`
	ArtifactCount      int           `json:"artifactCount"`
	Digest             string        `json:"digest"`
	UploadDigest       string        `json:"uploadDigest"`
	SigningFingerprint string        `json:"signingFingerprint"`
}

type LogStatusResponse struct {
	Stream         string         `json:"stream"`
	State          LogStreamState `json:"state"`
	NextSequence   int64          `json:"nextSequence"`
	CommittedBytes int64          `json:"committedBytes"`
	ArtifactID     string         `json:"artifactID,omitempty"`
	UpdatedAt      Timestamp      `json:"updatedAt"`
}

type CompleteLogRequest struct {
	Stream       string `json:"stream"`
	LastSequence int64  `json:"lastSequence"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

type CompleteLogResponse struct {
	State        LogStreamState `json:"state"`
	ArtifactID   string         `json:"artifactID"`
	RelativePath string         `json:"relativePath"`
	Size         int64          `json:"size"`
	SHA256       string         `json:"sha256"`
}

type SSELogData struct {
	Encoding string `json:"encoding"` // 固定为 base64
	Content  string `json:"content"`
}

type SSECompleteData struct {
	ArtifactID string `json:"artifactID"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}
```

HTTP 路径中的 `{project}`、`{job}` 是归属来源，上传元数据不得重复提供或覆盖。Artifact 的 ID、状态、存储键和时间由服务端填写；Manifest 和 LogStream 的 `RunnerName` 来自认证结果。空文件使用长度为 0 的正文上传；空日志封账时 `lastSequence=-1`、`size=0`、`sha256` 为 SHA-256 空输入。JobUploadManifest 首版不允许空 `files`；没有需要归档文件的 Job 不创建 manifest，Job Status 不增加 artifactCount 或 artifactState 字段。

#### B.3 仓库与发布请求响应

以下为业务层结构；HTTP 请求的 Project、BuildName 从路由注入，不允许正文重复提供。具体字段校验及状态响应见 8.5、8.6 和 9.2、9.3。

```go
type CreateRepositoryRequest struct {
	RepositoryUID     string              `json:"repositoryUID"`
	RepositoryName    string              `json:"repositoryName"`
	Project           string              `json:"project"`
	BuildName         string              `json:"buildName"`
	TargetArch        string              `json:"targetArch"`
	BaseRepositoryUID string              `json:"baseRepositoryUID,omitempty"`
	Manifests         []ManifestReference `json:"manifests"`
}

type RepositoryWarning struct {
	Code    string `json:"code"`
	JobName string `json:"jobName"`
	Message string `json:"message"`
}

type RepositoryResponse struct {
	RepositoryUID    string              `json:"repositoryUID"`
	State            RepositoryState     `json:"state"`
	Attempt          int                 `json:"attempt"`
	PollAfterSeconds int                 `json:"pollAfterSeconds,omitempty"`
	ContentURL       string              `json:"contentURL,omitempty"`
	Failure          *FailureInfo        `json:"failure,omitempty"`
	Warnings         []RepositoryWarning `json:"warnings,omitempty"`
	CreatedAt        Timestamp           `json:"createdAt"`
	UpdatedAt        Timestamp           `json:"updatedAt"`
	CompletedAt      *Timestamp          `json:"completedAt,omitempty"`
}

type CreateReleaseRequest struct {
	BuildName           string   `json:"buildName"`
	Project             string   `json:"project"`
	TargetArch          string   `json:"targetArch"`
	SourceRepositoryUID string   `json:"sourceRepositoryUID"`
	ExcludeSpecs        []string `json:"excludeSpecs,omitempty"`
}

type ReleaseResponse struct {
	BuildName        string       `json:"buildName"`
	State            ReleaseState `json:"state"`
	PollAfterSeconds int          `json:"pollAfterSeconds,omitempty"`
	ContentURL       string       `json:"contentURL,omitempty"`
	Failure          *FailureInfo `json:"failure,omitempty"`
	CreatedAt        Timestamp    `json:"createdAt"`
	UpdatedAt        Timestamp    `json:"updatedAt"`
	CompletedAt      *Timestamp   `json:"completedAt,omitempty"`
}
```

#### B.4 常见错误与调用方处理

| 场景 | 处理 |
|------|------|
| 相同幂等键和元数据摘要重复上传 | 已完成时返回原 Artifact；失败时允许整文件重传 |
| 相同幂等键对应不同元数据 | 返回 409 `IdempotencyConflict` |
| 同一幂等键仍在上传 | 返回 409 `UploadInProgress` |
| 文件大小或 SHA-256 校验失败 | 返回 422，删除临时正文，Runner 整文件重传 |
| 普通上传读取超时 | 返回可重试的 `408 UploadTimeout`；已登记的上传清理临时正文并写入 `Failed`，允许原键重传 |
| 上传失败状态写入失败 | 返回可重试的 `503 StorageError`，下次访问按 5.1.2 恢复 |
| 其他上传正文读取错误 | 清理临时正文并返回 422 `ArtifactChecksumMismatch` |
| 首个 metadata 或第二个 file part 的顺序、类型、header 不合法 | 返回 400 `InvalidMultipartRequest` |
| metadata 解码、大小或字段校验失败 | 返回 422 `InvalidArtifactMetadata` |
| file 后还有额外 part，或流式正文校验失败 | 返回 422 `ArtifactChecksumMismatch` |
| Job 上传总大小超限 | 返回 413 `JobQuotaExceeded` |
| 过程仓或发布队列满 | 返回 429，`Retry-After: 5`；不是通用请求限流 |
| 创建临时文件或提交上传失败 | 返回 503 `StorageError` |
| 上传写盘空间不足 | 按失败阶段返回正文校验或存储错误，当前不统一映射为 507 |
| 上传请求结果未知 | Runner 使用相同幂等键重试；服务返回原 Artifact 或重新接收整文件 |
| Job 的 Manifest 已 Completed 后创建或完成新 Artifact | 返回 409 `ManifestAlreadyCompleted`；仅已完成 Artifact 的同摘要幂等重放可返回原结果 |
| 已冻结封账输入但尚未 Completed 时新增或完成上传 | 返回 409 `ManifestSealing`；已完成文件的相同上传请求仍返回原始回执 |
| 清单包含未完成或不匹配的 Artifact | 返回 422，不创建或修改清单，Runner 修正后重试 |
| 已冻结或已完成 Job 收到不同清单 | 返回 409 `ManifestConflict`，不修改冻结输入或已有清单 |
| 清单完成请求结果未知 | Runner 查询该 Job 唯一清单，以 Completed 和 uploadDigest 确认；签名及重试规则见 5.2 |
| 日志 sequence 存在缺口 | 返回 409 和期望的 `nextSequence`，Runner 从该位置重传 |
| 日志分片重复 | 按 6.2.1 确认窗口内相同分片，否则返回 409，不修改已提交日志 |
| 日志新增字节超过总容量 | 返回 413，不修改已提交日志 |
| 日志封账大小或摘要不匹配 | 返回 422，保留活动日志供查询和重试 |
| SSE 客户端落后于重放窗口 | 返回 409，客户端通过活动日志 Range 接口补齐 |
| SSE 普通网络中断 | 浏览器携带 `Last-Event-ID` 自动重连，服务端从下一 sequence 继续 |
| Web UI 无法确认 SSE 恢复点 | 关闭 SSE，从已记录的 byte offset 通过 Range 补齐后重新连接 |

### 附录 C：配置参数

本章集中定义服务参数；各业务章节只定义其行为。没有列出的内部常量不作为命令行参数开放。

#### C.1 服务、鉴权和上传

以下协议参数使用内部常量：单个 multipart part 最多 16 个 header，单行上限 8 KiB，
header 总大小上限 32 KiB；日志去重和 SSE 重放窗口均为 1024，SSE 心跳间隔为 15 秒。

| 配置 | 建议默认值 | 说明 |
|------|------------|------|
| `--listen` | `:8081` | HTTP 监听地址 |
| `--gateway-url` | `https://ebs-gateway:8443` | Gateway 公开 Token 校验接口所在地址 |
| `--gateway-ca` | 空 | 可选的 Gateway CA 文件；未配置时使用系统信任根 |
| `--insecure-skip-verify` | `false` | 跳过 Gateway TLS 证书校验，仅用于受控开发环境 |
| `--auth-cache-ttl` | `1h` | Token 认证结果最大缓存时间 |
| `--data-dir` | `/var/lib/ebs-artifacts` | 本地持久化目录 |
| `--upload-timeout` | `2h` | 必须大于 0。普通上传的请求及正文读取期限；单次 Manifest 封账处理期限（含签名排队和执行） |
| `--temporary-upload-ttl` | `24h` | 启动后的后台清理判断临时正文过期的时间阈值 |
| `--max-metadata-size` | `64KiB` | multipart metadata part 的最大正文大小 |
| `--max-file-size` | `25GiB` | 单文件上限 |
| `--max-job-size` | `100GiB` | 单 Job 总大小上限 |
| `--log-chunk-size` | `256KiB` | 单个解压后日志 chunk 的建议及最大尺寸 |
| `--max-log-size` | `1GiB` | 单 Job 实时日志总大小上限 |
| `--shutdown-timeout` | `30s` | HTTP Shutdown 等待活动请求的最长时间，不是后台 worker 的退出等待期限 |

最低上传速率、日志速率和活动日志过期清理尚未实现为可配置能力。
日志刷新周期由 Runner 配置；每批物化的 Job 数量由 RpmRepo Controller 配置，不属于 Artifact Manager 参数。

#### C.2 过程仓与签名

`--signatrust-config` 为 RPM 签名与[构建阶段文件签名](#七构建阶段文件签名)共用的连接配置参数。
RPM 与文件签名的并发和超时参数相互独立。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--createrepo-command` | `/usr/bin/createrepo_c` | 固定可执行文件路径 |
| `--rpm-query-command` | `/usr/bin/rpm` | 读取 RPM 头信息的固定可执行文件路径 |
| `--createrepo-workers` | `min(8, CPU)` | 单次生成 worker 数 |
| `--repository-workers` | `2` | 并发物化仓库数 |
| `--repository-queue-capacity` | `100` | 待执行队列上限；新请求遇到队列满返回 429 |
| `--repository-timeout` | `30m` | 单次物化最大时间 |
| `--repository-work-ttl` | `24h` | 无活动任务工作目录的清理期限 |
| `--rpm-signing-mode` | `disabled` | `disabled`、`local-gpg` 或 `signatrust`；启用时 `--release-public-key` 必填，并用于验签 |
| `--rpm-signing-gpg-home` | 空 | `local-gpg` 模式的受限 GPG 密钥目录 |
| `--signatrust-config` | 空 | RPM 与文件签名共用的 Signatrust 客户端配置文件，包含远端地址与 TLS 凭据路径 |
| `--rpm-signing-signatrust-key-name` | `openeuler-default-key` | 固定密钥名，不接受请求覆盖 |
| `--rpm-signing-timeout` | `2m` | 单个 RPM 签名及验签超时，同时受本次封账请求总期限约束 |
| `--rpm-signing-workers` | `8` | 全服务 RPM 封账签名、验签并发上限，所有 Job 共用，不与文件签名共享并发槽 |

#### C.3 正式发布

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--release-workers` | `1` | 并发准备发布版本数量 |
| `--release-queue-capacity` | `20` | 待发布队列上限 |
| `--release-timeout` | `30m` | 单次发布正文生成上限 |
| `--release-work-ttl` | `24h` | 孤立工作目录保留时间 |
| `--release-public-key` | 空 | 只读公钥路径；未启用签名且为空时不发布公钥 |

#### C.4 构建文件签名

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--file-signing-enabled` | `false` | 独立启用文件签名，不改变 RPM 签名开关 |
| `--file-signing-timeout` | `2m` | 单次文件签名及输出检查超时，同时受本次请求总期限约束 |
| `--file-signing-workers` | `8` | 文件签名活动请求的服务级并发上限，所有 Job 共用；占用范围见 7.5 |

文件签名仅复用 `--signatrust-config` 连接配置，不要求 RPM 模式开启或提供 RPM 验签公钥；启动检查与密钥授权边界见 7.2。
