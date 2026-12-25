# Runner 设计

中文 | [English](../../en/design/runner.md)

Runner 执行已分配的 Job，将日志和产物交给 Artifact Manager，并通过 Gateway 回写执行状态。本文说明执行链路和恢复边界；接口、配置、错误分支和测试场景见[详细参考](#详细契约与验收)。

## 定位、目标与非目标 <a id="职责与边界"></a>

| 参与方 | 职责 |
| --- | --- |
| Scheduler | 选择 Runner，持久化任务分配 |
| Runner | 注册、心跳、监听自己的 Job、执行、上传和恢复 |
| Gateway / API Server | 身份与权限、对象校验、条件写入及 list-watch |
| 构建脚本 | 消费 payload，准备源码和依赖，执行构建，输出结果与产物 |
| Artifact Manager | 接收和封账日志、产物与 Manifest，执行服务端签名 |

Runner 不直接访问 etcd、Elasticsearch 或 Artifact Manager 的内部文件。资源请求经过 Gateway，日志和产物正文直接上传 Artifact Manager。源码下载和导出在业务容器内由脚本完成，不在 Agent 内运行构建命令。

目标是让已分配 Job 的执行、日志和产物交付在重复事件、进程重启与网络异常后仍能依据持久化事实收敛。Runner 不负责选择任务、解析发行版清单、决定跨仓库版本组合或生成构建依赖图，也不通过重跑业务脚本修复上传失败。

Runner Controller 负责心跳超时后的 Offline 判定；Job Controller 负责失联宽限期后的 Job 失败收敛。Agent 负责自己的注册、心跳和执行结果，不能把这两个控制器的职责并入本地恢复逻辑。

## 核心流程

```mermaid
flowchart TD
    A[注册并持续上报心跳] --> B[List-Watch 已分配 Job]
    B --> C[核对身份与归属，恢复或建立执行记录]
    C --> D[解析服务地址、payload 和 Script]
    D --> E[启动业务容器]
    E --> F[执行并持续采集日志]
    F --> G[持久化执行结果，进入 PostRun]
    G --> H[日志封账、产物上传和 Manifest 封账]
    H --> I[回写最终状态]
    I --> J[按结果清理本地现场]
```

执行前检查 Job 是否仍属于当前 Runner、是否已删除或终止。Script 引用记录创建时的观测值，不锁定历史内容；拉取、缓存和入口覆盖规则见 [CT 执行契约](runner.md#81-ct-容器运行时)。所有准备和执行步骤遵守 Job 的超时及取消上下文。

容器后端由部署配置选择。Docker 使用 Engine SDK；containerd 使用独立 namespace 和原生 Client，只支持 host 网络，不经过 CRI。运行时差异不改变 Job 协议。

业务执行结束后先记录结果，再完成日志和产物后处理。上传重试不重新执行构建，服务发现刷新也不能把同一 Job 的上传切换到另一个产物目的地。

### 关键设计决策

| 决策 | 选择与原因 | 代价或限制 |
|------|------------|------------|
| 执行与后处理分离 | 执行结果先持久化，再在 PostRun 完成上传和封账 | Job 在后处理完成前仍为 Running；上传失败不重跑构建 |
| 状态与正文分流 | Gateway 管理资源身份和状态，Artifact Manager 接收日志与产物正文 | 两条链路分别处理认证、重试和结果确认，不能视为一个事务 |
| 本地可恢复记录 | spool、回执和执行完成记录保留已确认进度 | 工作目录属于恢复依赖，丢失后不能凭服务端 phase 推断执行成功 |
| 每 Job 固定服务目标 | 新任务消费服务快照，已开始任务保持目标身份 | 配置刷新不能把已上传一部分内容的 Job 切换到其他实例 |
| UID 与版本双重约束 | UID 区分同名重建，resourceVersion 防止并发覆盖 | 结果未知需重新读取完整意图，不能只替换版本重放 |
| 业务容器消费源码计划 | Agent 只转换地址，脚本拉取固定提交并处理 exports | 源码可达性和脚本行为仍需部署验证；不提供跨 Job 源码缓存 |
| 运行时适配 | Docker 与 containerd 共用 CT 执行和上传协议 | containerd namespace 不是安全边界，后端切换不迁移在途容器 |

## 状态与数据

| 数据 | 用途与维护方 |
| --- | --- |
| Runner 对象 | Agent 注册与心跳；可用性由 Runner Controller 判断 |
| Job phase / stage | 表示任务进度；后处理期间保持 `Running/PostRun` |
| Job result | 保存脚本报告的构建或安装结果，与上传结果分开 |
| 本地执行完成记录 | 保存已结束执行的结果，支持重启后继续上传或补写状态 |
| 日志 spool、上传回执 | 保存可恢复进度，避免响应丢失导致重复上传 |
| Artifact Manager Manifest | 保存最终产物清单及封账结果，不在 Job 中重复存储 |

只有必要后处理完成且最终状态写入后，任务才完成整个执行链路。`InstallFailed` 不阻止上传，封账成功后 Job phase 仍可为 `Succeeded`；上传失败不覆盖脚本 result。默认脚本如何生成 result，见 [Script 契约](data-models~script.md)。

对象 UID 区分同名重建的 Job；resourceVersion 保护并发写入。Runner 本地实例 ID 用于注册恢复，不能作为授权凭据。资源模型和状态字段见[详细参考第四至七章](runner.md#四runner-资源模型)。

### 字段所有权与事实来源

| 对象或数据 | 所有者与边界 |
|------------|--------------|
| Job.spec 与源码计划 | 上游创建方固化，Runner 只读；地址转换仅影响本地 payload 副本 |
| Job 的任务分配 | Scheduler 持久化，Runner 执行前和恢复时核验归属 |
| Runner.spec.instanceID | 本地持久化 ID 用于注册身份一致性，不替代 UID 或 Token |
| Runner phase / heartbeat | Agent 上报本地状态，Runner Controller 判定超时；Evicted 由显式管理操作控制，Agent 保留它 |
| Job 执行状态 | Agent 写自身任务的执行进度与结果；遇到中止、删除或他方终态时不能用旧结果覆盖 |
| 本地 spool / checkpoint / 回执 | Runner 维护，只有确认服务端进度后才推进或清理 |
| 日志、Artifact、Manifest | Artifact Manager 的查询与封账结果是远端交付事实，本地成功发送不能替代确认 |

## 一致性与故障恢复

恢复围绕四个边界展开：

- **执行唯一性**：重复通知不能重复启动同一任务。重启后先核对服务端 Job、托管容器和本地记录；不能确认原执行结果时，不把现场当作成功，也不盲目重新构建。
- **状态写入确认**：写入结果未知时先 GET 核对完整意图；对象 UID、归属或终态变化后停止旧执行的回写，不用旧决策覆盖新状态。
- **上传恢复**：从本地 spool、回执和服务端确认进度继续上传。日志与产物后处理共享上传期限，不能用短暂的日志排空期限截断远端封账。
- **停止与清理**：中止、删除和超时先停止执行及在途请求，再按确认结果回收现场。不能提前删除仍用于恢复的数据，也不能因普通清理告警覆盖已确认的进程退出结果。

containerd 已退出 task 的删除每次超时 30 秒，最多尝试 3 次，仅超时错误重试；清理仍失败时保留退出码并提示尾部日志可能不完整。其他清理步骤不共用这一重试期限。

详细恢复路径分别见[执行状态恢复](runner.md#86-执行完成后的状态恢复)、[主动中止](runner.md#87-job-主动中止)、[上传与清理](runner.md#85-上传回执与本地文件清理)。权限拒绝、结果未知和取消不能合并为普通网络重试，错误分类见[故障处理](runner.md#九故障处理)。

## 运行、升级与回滚

### 启动与就绪边界

当前 `Agent.Run` 依次准备工作目录、加载或生成持久化 instance ID、取得 Token 和服务地址快照、注册 Runner，并处理受管旧容器及遗留签名 Socket。完成这些步骤后启动 Job watch、服务地址刷新、清理与恢复循环，再尝试上报 Online 并启动心跳。初始化失败不能视为具备接收任务能力；Online 写入失败会记录错误，并由后续心跳继续尝试。

当前 Runner 未提供独立的 HTTP `/healthz`、`/readyz` 或 `/metrics` 服务。不能将容器进程存在等同于注册、认证、watch 和上传均正常；部署应结合 Runner 心跳、Job 进度和 Agent 日志判断。心跳正常也不证明某个 Job 的产物已封账。

### 停机与恢复边界

进程收到 SIGINT/SIGTERM 后取消运行 context，并使用独立的 10 秒 context 尝试上报 Offline；读取到 Evicted 时仍保留驱逐状态。这个 10 秒窗口只用于下线状态写入，不是所有 Job、日志上传或容器清理完成的保证。

Job 中止、删除与执行取消按 8.7 的停止确认规则处理；进程中断或写入结果未知时保留必要现场，启动后再核验 Job、受管容器与执行完成记录。不能把停止信号、连接关闭或进程退出直接当作远端封账成功。容器退出后的日志 EOF 等待、PostRun 上传总期限和本地失败保留期是三个独立边界，不互相替代。

### 升级与回滚约束

同一 Runner 名称与 rootDir 只能由一个活动 Agent 使用。保留 instance ID、执行完成记录、spool 和上传回执，不能通过删除工作目录解决注册冲突；多个不同 Runner 应使用独立名称和数据目录。

升级前核对 Gateway 机器账号契约、Job result/stage、日志 checkpoint、产物回执、Manifest 和源码计划的兼容性。构建阶段签名须同步核对 Runner、Script 与 Artifact Manager；更新 Agent 镜像不会更新已经存在的 Script 内容。机器凭据文件仅在启动时读取，轮换后需重启。

切换 Docker/containerd 或回滚版本前，先停止分配新任务并核对在途 Job 的执行与 PostRun 状态；新后端不能直接接管旧后端的容器。回滚不得丢弃未知结果对应的恢复文件，也不能以重新运行脚本代替确认。已创建 Job 的固定输入和远端封账结果不会因 Agent 镜像回滚而撤销。

## 当前限制与关联文档 <a id="限制与关联文档"></a>

- 容器运行时 socket 属于高权限入口，namespace 不提供安全隔离；凭据、日志和回执必须限制访问。见[安全边界](runner.md#十一安全边界)。
- containerd 初始进程的 nofile soft/hard 为 65536；不能据此推断 `runuser` 后的实际构建进程限制，见 [CT 运行时](runner.md#81-ct-容器运行时)。
- Script 可更新，构建镜像和依赖也可能变化；固定源码提交不等于产物逐字节可复现。

- **已实现范围**：CT 执行器支持 Docker 与 containerd，日志与产物恢复、主动中止和构建阶段签名遵循下文契约。
- **尚未实现**：`--type` 和资源模型允许 vm/hw，但当前 Agent 仅装配 ct 执行器，不能据此宣称已有 VM 或物理机执行能力。
- **待部署验证**：真实运行时和网络环境下的重启恢复、凭据轮换、磁盘压力回收，以及 EFI/KO/IMA 签名文件的实际可用性。测试设计是验收要求，不代表目标环境均已完成联调。

| 需要了解 | 入口 |
| --- | --- |
| API、身份与服务地址 | [详细参考第三章](runner.md#三api-交互) |
| 参数与运行环境 | [部署配置](runner.md#十部署配置)、[Kubernetes 部署](../../../deploy/kubernetes/README.md) |
| 构建阶段签名代理 | [签名契约](runner.md#十三构建阶段文件签名代理) |
| 多源码地址解析 | [地址规则](runner.md#十四多源码地址解析) |
| 验收与故障注入 | [测试设计](runner.md#十二测试设计)及各恢复章节 |
| 实现入口 | `backend/runner/pkg/runner`、`pkg/executor`、`pkg/container`、`pkg/artifact` |

## 详细契约与验收

以下按主题提供接口、状态转换、配置和验证细节，供实现与排障时查阅。

<a id="一定位"></a>
<a id="二核心职责"></a>
<a id="21-实现模块"></a>

## 实现模块

Runner 实现在 `backend/runner`，按职责分包：

| 包 | 职责 |
|---|---|
| `pkg/options` | 组合 Gateway、Container、Artifact 各业务包的配置，提供默认值、命令行解析与校验；命令行参数保持扁平 |
| `pkg/runner` | Agent 装配、注册心跳、Job 生命周期、启动恢复与工作目录清理 |
| `pkg/gateway` | Gateway API 客户端及资源传输类型、MachineAccount 凭据、Token 交换与刷新 |
| `pkg/executor` | 执行器选择、CT 执行流程、Script 缓存、payload 写入与日志时间戳 |
| `pkg/container` | 容器运行时接口、Docker 与 containerd 原生 Go Client 后端、容器查询 |
| `pkg/service` | 服务地址快照与 Job 地址固定、Artifact 和 Git 逻辑 URL 解析、上传客户端路由 |
| `pkg/artifact` | 日志与产物上传、回执与保留期清理 |
| `pkg/signing` | Job 隔离的本地签名代理与流式转发 |

依赖方向为 `runner → service/executor/artifact/gateway/container`，`service → artifact/gateway`，
`executor → artifact/gateway/container`，`artifact → gateway`。Agent 定时刷新服务地址，并向 executor 注入 payload 解析函数，执行器无需直接依赖 service。`gateway` 承载 Runner 使用的轻量资源传输类型；`container` 不依赖业务资源。
签名代理由 Agent 注入执行器，`pkg/service` 提供固定目标，`pkg/signing` 复用 Gateway Token 能力，不反向依赖 Agent。
CT 后端由 Runner 部署参数选择，默认 Docker；containerd 后端复用相同 Job 协议与执行器。

## 三、API 交互

Runner 访问 `ebs-gateway`，API 路径保持 `ebs-apiserver` 的资源路径不变，由 gateway 转发。

管理面请求采用以下固定时限。调用方取消或设置更短期限时，以调用方为准。

| 操作 | 超时与恢复 |
| --- | --- |
| 普通 GET、List、POST、PATCH | 每次调用最多 30 秒，包含获取 Token、401 后的一次刷新与重放、读取响应正文。重放不重新计时。 |
| 交换 Token | 每次最多 10 秒。超时后唤醒等待者，按下节规则处理旧 Token 和后续刷新。 |
| Runner 状态上报 | 上线、心跳和下线每次最多 10 秒，读取最新 Runner 与 PATCH 共享期限。心跳失败等待下个周期重新读取。 |
| Job Watch | 发出请求后最多等待响应头 30 秒。非 2xx 响应的错误正文最多再读取 30 秒，保留状态码和 `Retry-After`。共享 HTTP 客户端不设置整体超时，已建立的流不受普通请求期限限制。 |

### 3.1 获取 Runner token

统一换取路径为 `/auth/machine-token`，Gateway 与 Runner 须配套使用该路径，契约见
[Gateway 机器账号认证](ebs-gateway.md#machine-token)。Runner 使用 type=runner 的账号；
service 账号不能获得 Runner 身份，现有 Runner Token 内容和权限不变。

Runner 不保存长期 Runner JWT，而是使用预置的 MachineAccount client ID 和 client secret 换取短期 token：

```text
POST /auth/machine-token
Authorization: Basic base64(<client-id>:<client-secret>)
Content-Type: application/json

{"runner":"runner-001"}
```

`runner-001` 必须满足 DNS1123 label。Gateway 成功后返回：

```json
{
  "accessToken": "<jwt>",
  "tokenType": "Bearer",
  "expiresIn": 3600
}
```

`accessToken` 是最长 24 小时的 `type=runner`、`scopes=[]` JWT，token 的 `sub` 和本地 Runner 名称完全相同；`tokenType` 固定为 `Bearer`；`expiresIn` 是从响应签发时间开始计算的有效秒数，范围为 300～86400。Runner 必须验证三个字段的类型和值，并使用发起交换请求时记录的本地单调时钟加 `expiresIn` 计算保守到期时间，不依赖解析 JWT claims。响应缺失字段、字段类型错误或值超出范围均视为交换失败。Runner 仅在内存中保存短期 token，不将 client secret、Basic header 或完整 token 写入日志和状态对象。

Runner 在首次注册前获取 token，并在到期前重新交换。建议在剩余有效期小于 10 分钟或总有效期的 20%（取较小值）时刷新，并加入随机抖动避免大量实例同时请求。交换接口返回 401 表示长期凭据无效，400 表示 Runner 名称或请求格式错误，两者均进入低频退避并报告配置错误，不能无限快速重试。429 遵循 `Retry-After`，网络错误和 503 使用带抖动的指数退避。Runner 不使用 refresh token。

心跳、Runner 状态更新、Job list/watch 和 Job 状态更新共享同一个并发安全的 token provider。任一调用方发现 token 缺失、进入刷新窗口或收到 401 时可以触发刷新，但同一时刻最多只能有一个 `/auth/machine-token` 请求；其他调用方等待并复用该次刷新结果，不得各自交换 token。刷新成功后以原子方式替换内存中的 token 和到期时间；刷新失败时保留尚未过期的旧 token，已经过期或因 401 被拒绝的 token 不得继续用于新请求。处理 401 时只在被拒绝的 token 仍是当前 token 时将其失效；如果并发刷新已经替换了 token，则直接使用新 token 重试，不能使新 token 失效或再次发起交换。

普通业务请求收到 gateway 返回的 401 后，必须使当前 token 失效，等待一次强制刷新，并使用新 token 重放原请求一次；重放后仍返回 401 时将错误交给上层，不再循环刷新。Runner 发出的 JSON 请求必须能够从内存中的结构重新编码，不能重用已经消费的请求体。watch 建连返回 401 时执行同样的单次强制刷新，然后重新执行 list/watch；已经建立的 watch 断开后按正常重连流程重新取得当前 token。403 不触发刷新，按权限或身份配置错误处理。

Runner 从 `--machine-credential-file` 指定的 JSON 文件同时读取 client ID 和 client secret：

```json
{
  "clientID": "runner-site-a",
  "clientSecret": "base64url-encoded-random-secret"
}
```

文件只允许上述两个必填字符串字段，拒绝未知字段、空值、重复 JSON key 和文件尾部附加内容。文件权限应限制为 `0600` 或等效的只读 Secret 挂载权限。Runner 启动时读取并校验一次凭据文件，随后仅使用内存中的 client ID 和 client secret，不监视或重新读取文件；凭据文件被替换后必须重启 Runner 才能生效。Runner 不接受通过其他启动参数直接覆盖文件中的 client ID 或 client secret，避免凭据两部分配置不一致。

### 3.2 Runner API

```text
GET    /apis/ebs/v1/runners/{name}
POST   /apis/ebs/v1/runners
PUT    /apis/ebs/v1/runners/{name}
PATCH  /apis/ebs/v1/runners/{name}
PUT    /apis/ebs/v1/runners/{name}/status
```

Runner 是集群级资源，`metadata.name` 在集群内唯一。Runner token 的 `sub` 以及请求对象或路径中的 Runner 名称必须完全相同；Runner 不能 list/watch Runner 集合或访问其他 Runner，并且禁止对所有资源执行 DELETE。

Runner 采用受限自注册模型。Runner 在首次启动时生成 UUID v4 作为安装实例 ID，以小写规范形式持久化到 `--root-dir/runner-instance-id`；文件必须使用原子创建并限制为 Runner 运行用户读写。进程重启和镜像升级必须复用该值，不能按进程重新生成，也不能在多个 Runner 实例之间复制同一数据目录。`instanceID` 只是实例标识，不是认证凭据，不能替代 MachineAccount token，也不得用于授权判断。

对象不存在时使用 Runner Token 通过 collection `POST` 自行注册；Gateway 不允许普通用户、Ops/Admin 或 Service Token 代为创建 Runner。对象已存在时先 GET 最新对象并比较 `spec.instanceID`：相同才视为同一安装实例并允许受限更新，不同则本地终止注册并报告同名冲突，不能覆盖已有对象。创建冲突和并发更新冲突返回 409，Runner 必须重新读取：若最新对象的 `instanceID` 与本地相同，视为前一次创建已成功或同实例并发注册并继续；不同则终止。gateway 不自动重放写请求。

`spec.instanceID` 创建后不可修改或清空。若本地 ID 文件丢失，Runner 必须停止并要求恢复原文件或由管理员删除旧 Runner 后重新注册，不能自动接管。删除旧对象前须使其处于 Offline 或 Evicted，其他状态由 apiserver 拒绝，详见 [apiserver 校验规则](ebs-apiserver.md)。删除对象不停止 Runner 进程；未停用的进程重启后仍可重新注册。

Runner 创建时可以声明 `spec.instanceID`。创建后可以更新的普通对象字段为：

```text
metadata.labels["ebs.io/runner-type"]
metadata.labels["ebs.io/runner-arch"]
metadata.labels["ebs.io/runner-capability.*"]
spec.type
spec.arch
```

`spec.instanceID` 必须是规范的小写 UUID，创建时必填，创建后不可修改或清空。`ebs.io/runner-type`、`ebs.io/runner-arch` 必须分别与 `spec.type`、`spec.arch` 一致。Runner 创建对象时 `status` 必须为空，且不能提供 annotations、finalizers、ownerReferences 或其他服务端 metadata。`spec.unschedulable`、`spec.taints`、`ebs.io/zone`、信任级别和安全域等调度管理字段由 Ops/Admin 维护；Runner 更新完整对象时必须保留这些已有字段，不能通过 PUT 字段缺失、Merge Patch 的 `null` 或 JSON Patch 删除父级字段绕过保护。

### 3.3 Job API

Runner 使用自身范围的 Job API执行 list-watch：

```text
GET /apis/ebs/v1/runners/{runner}/jobs
GET /apis/ebs/v1/runners/{runner}/jobs?watch=true
```

`{runner}` 必须与 Runner token 的 `sub` 完全一致。该接口由 apiserver强制按 `status.runner={runner}` 过滤；客户端不能提供或覆盖 `fieldSelector`。list返回当前已分配 Job 和 `metadata.resourceVersion`，watch从该版本继续。

Job 是 Project 级资源。Runner 从 list/watch 对象的 `metadata.namespace` 获取所属 Project，并通过 Project API回写 Job状态：

```text
GET /apis/ebs/v1/projects/{project}/jobs/{name}
PUT /apis/ebs/v1/projects/{project}/jobs/{name}/status
```

`{project}` 来自 Job 对象的 `metadata.namespace`。Job spec 中不重复保存 `projectName`。

Runner 仍从 Job 的 `metadata.uid` 获取执行实例标识，并用它核验 Watch/GET 所见的对象；本地结果、日志及上传目录按 Project 和 Job 名组织。归档流程假定同一 Project 下 Job 名不复用。Job UID 与[Linux 构建 UID](#build-uid)是不同的标识。

CT Job 的 `spec.scriptRefs` 非空时，Runner 使用自身 token 经 Gateway 按名称读取每个全局 Script：

```text
GET /apis/ebs/v1/scripts/{name}
```

Runner 不列举或修改 Script。数组为空时不访问 Script API，沿用镜像入口；数组第一项是主脚本，其余脚本供主脚本调用。具体拉取、缓存与容器入口规则见 8.1。

### 3.4 服务地址与 Artifact Manager API

Runner 启动时使用 Runner Token 请求 Gateway 的 `GET /apis/ebs/v1/service-endpoints` 获取 `artifactManagers` 和 `gitServer` 的 Runner 地址，此后每 600 秒加 ±30 秒随机抖动刷新；刷新失败保留最后一次成功的地址表。上传请求直接访问选中的 Artifact Manager，不经 Gateway：

```text
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks
GET  /artifacts/v1/projects/{project}/jobs/{job}/logs/status
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete
POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts
POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete
```

Manifest 封账包含 Artifact Manager 按部署配置自动执行的 RPM 签名及验签，具体契约见 [Artifact Manager Manifest 封账](artifact-manager.md#52-提交并完成-job-上传清单)。对于 RPM 封账签名，Runner 不查询签名开关、不传密钥或后端参数，也不调用独立签名接口。RPM 打包前的 EFI/KO/IMA 文件签名是另一条链路，薄代理实现见[构建阶段文件签名代理](#十三构建阶段文件签名代理)，不使用 PostRun 上传重试流程。

上述日志、产物和 Manifest 请求复用 3.1 节的并发安全 token provider，将当前 `type=runner` Token 作为 Bearer Token 直接交给 Artifact Manager。Artifact Manager 再通过 Gateway 校验 Token；Runner 不额外申请 Artifact Token。Artifact Manager 返回 401 时执行与普通业务请求相同的一次强制刷新和单次重放，但请求体必须可重建：日志 chunk 保留在本地待确认缓冲中，普通 Artifact 保留本地文件，JSON 请求从结构重新编码。403 不刷新 Token。[构建阶段文件签名代理](#十三构建阶段文件签名代理)的文件签名流式正文不可由 Runner 重建，使用单独的刷新与重传契约。

Runner 为 Gateway 和 Artifact Manager 分别配置 TLS。`--gateway-ca` 只用于 Gateway，`--artifact-manager-ca` 只用于 Artifact Manager；测试环境可以分别显式跳过校验，不能因为其中一个地址使用 HTTP 或跳过 TLS 而放宽另一个客户端。

地址列表不按 Job 查询，也不返回 Job 的上传实例。BuildInfo Controller 创建 Job 时，将 Project 的 `ebs.io/artifacts` annotation 固化到 Job 的同名 annotation；未设置时写入 `default`。Runner 据此选址：`internal` 模式使用 `runnerInternalURL`，`external` 模式使用 `runnerExternalURL`，不根据来源 IP 自动切换。运行中的 Job 固定已选地址，刷新只影响新启动的 Job。实例或对应地址不可用时等待配置恢复，不回退到其他实例或模式。内外网地址均允许 HTTP 或 HTTPS，由 apiserver 在 Config 创建、更新时校验地址格式，Runner 不逐项重复校验地址表；选址与客户端初始化错误仍正常处理。TLS 校验由独立的 Artifact Manager 客户端配置控制。

构建执行前，Runner 转换 JSON payload 的 `repo[].url`：`artifact://{instance}/repositories/...` 使用该实例在当前模式下的 Runner 地址，`artifact:///repositories/...` 使用 `default`；HTTP(S) URL 原样保留。转换结果写入本地 `payload.json`，不回写 `Job.spec.payload`。同一 Job 上传实例的地址使用已固定值，其他仓库实例从本次地址快照取值；实例缺失、地址为空或逻辑路径无效时，不启动构建容器并记录明确错误。

写入本地 `payload.json` 时，按 `--service-access-mode` 处理源码地址：

- `internal`：将 `clone_url` 中的 `git-server:///git/...` 解析为 `gitServer.runnerInternalURL` 下的地址，普通克隆 URL 保持不变。入口不附加 `/git`，拼接保留代理前缀与仓库路径编码。地址在 Job 启动时固定；地址缺失或逻辑路径无效时明确失败，不回退其他模式或管理地址。
- `external`：只要 payload 存在 `clone_url`，就将其替换为 `origin_url`，不依赖 `gitServer.runnerExternalURL`。`origin_url` 缺失、非字符串或为空白时明确失败，不启动容器；没有 `clone_url` 的自定义任务不受影响。

两种模式均保留 `origin_url`、`origin_ref` 和 `commit_id`，不修改服务端 Job。脚本仍检出固定提交；上游不可达、认证失败或上游已无法提供该提交（例如 PR 引用变化）时构建失败，不回退 Git Server、默认分支或其他提交。默认脚本在检出后逐仓自动识别 LFS 文件，按 [Script 契约](data-models~script.md#源码输入与获取)通过 `.lfsconfig` 或该仓库的 `origin_url` 下载对象，不依赖 Git Server 镜像 LFS。Git 克隆与 HTTPS 信任配置由构建镜像负责，不使用 Runner 的 Artifact Manager CA 配置。

## 四、Runner 资源模型

Runner 使用 `ebs/v1` 数据模型：

```go
type Runner struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   RunnerSpec   `json:"spec,omitempty"`
    Status RunnerStatus `json:"status,omitempty"`
}
```

### 4.1 RunnerSpec

```go
type RunnerSpec struct {
    InstanceID   string        `json:"instanceID,omitempty"`
    Type          string        `json:"type,omitempty"`
    Arch          string        `json:"arch,omitempty"`
    Unschedulable bool          `json:"unschedulable,omitempty"`
    Taints        []RunnerTaint `json:"taints,omitempty"`
}
```

| 字段 | 说明 |
|------|------|
| `instanceID` | Runner 安装实例持久化 UUID，用于识别同名对象是否属于同一安装实例 |
| `type` | 执行机类型：`ct` / `vm` / `hw` |
| `arch` | CPU 架构标识，必填但不限制枚举值 |
| `unschedulable` | 是否禁止调度新 Job |
| `taints` | 反亲和污点 |

`instanceID`、`type` 和 `arch` 由 Runner 自身声明；`instanceID` 创建后不可变。`unschedulable` 由 Ops/Admin 管理；
`taints` 允许 Runner 首次创建时声明，创建后由 Ops/Admin 管理，Runner 重新注册和心跳不得修改。

调度标签统一写入 `metadata.labels`，不在 `spec` 中重复定义。例如：

系统保留的 Runner 标签及其写入权限见 [EulerMaker 标签约定](./labels.md)。

Runner 通过 `--labels=ebs.io/runner-capability.kvm=true,ebs.io/runner-capability.network=internal` 声明能力标签，
允许重复传入参数。仅接受 `ebs.io/runner-capability.*` 键；标签名称和值遵循 Kubernetes 标签格式，名称和值最长
63 个字符，值可以为空，重复键或无效格式导致启动失败。类型和架构标签自动生成，不能通过此参数覆盖；
`ebs.io/pool` 等其他自定义标签由 Ops/Admin 通过管理接口或前端维护。

`--labels` 仅在首次创建 Runner 时写入，未传或空参数表示不设置初始能力标签；配置为空字符串值的键仍写入。
已有对象重新注册（包括创建返回 409 后确认同一 instanceID）时，不新增、修改或删除能力标签，
参数增删不改变已注册对象，也不恢复被管理员删除的标签。类型和架构标签继续与 spec.type、spec.arch 保持一致，
其他标签保持服务端值，心跳不修改标签。前端仍将能力标签设为只读；需要修改已有能力标签时由 Ops/Admin 通过管理接口操作。

Runner 通过 `--taints=ebs.io/dedicated=gating:NoSchedule` 声明初始污点，支持逗号分隔和重复参数，格式为 `key[=value]:effect`。
键遵循可选 DNS 前缀的标签键规则，值可为空且最多 63 字符；启动前校验键值、effect 枚举和 key/effect 组合唯一性。
允许的 effect 为 NoSchedule、PreferNoSchedule、NoExecute；缺省或空参数表示无初始污点。
仅 collection POST 创建 Runner 时提交 spec.taints。对象已存在或创建返回 409 后读取到同一 instanceID 时，
受限更新不包含 taints，保留运维设置；修改或移除启动参数不改变已有污点，心跳只更新 status。
测试覆盖首次创建携带污点、已有污点被修改或清空后的重启保留、创建冲突恢复，以及 Gateway 创建放行、更新拒绝。
心跳只更新 status，不写标签。标签变更供后续 Job 的 `nodeSelector` 匹配，不迁移已运行 Job，
也不会自动复制 Kubernetes Node/Pod 的标签。

```yaml
apiVersion: ebs/v1
kind: Runner
metadata:
  name: runner-ct-aarch64-01
  labels:
    ebs.io/runner-type: ct
    ebs.io/runner-arch: aarch64
    ebs.io/zone: local
spec:
  instanceID: 5d65d05e-37b6-4e7b-bfcb-264930f4436b
  type: ct
  arch: aarch64
```

### 4.2 RunnerStatus

```go
type RunnerStatus struct {
    ActiveJobs  int32              `json:"activeJobs,omitempty"`
    Phase       RunnerPhase        `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    Capacity    map[string]string  `json:"capacity,omitempty"`
    Allocatable map[string]string  `json:"allocatable,omitempty"`
    Addresses   []RunnerAddress    `json:"addresses,omitempty"`
    Info        RunnerInfo         `json:"info,omitempty"`
    Heartbeat   metav1.Time        `json:"heartbeat,omitempty"`
}
```

| 字段 | 说明 |
|------|------|
| `phase` | 公共 `ebs/v1` API 定义的 `RunnerPhase`，稳定取值为 `Online` / `Offline` / `Evicted` |
| `conditions` | 详细状态条件 |
| `capacity` | Runner 上报的总资源容量，当前包含 `cpu`、`memory`、`ephemeral-storage` |
| `activeJobs` | Runner 本地尚未退出的 Job 数量，包含执行前校验、PostRun 产物上传和已取消但仍在退出的 Job；心跳始终发送该字段（包括 0），不用于替代调度器资源核算 |
| `allocatable` | Runner 上报的可调度资源容量，当前 `cpu`、`memory` 与 `capacity` 一致，`ephemeral-storage` 为 runner 工作目录所在文件系统的可用空间 |
| `addresses` | 当前 runner agent 上报 Hostname，并在发现非 loopback 地址时上报 InternalIP |
| `info` | OS、内核、架构、agent 版本；当前 runner agent 暂不主动填充运行时版本 |
| `heartbeat` | 最后一次成功心跳时间 |

## 五、生命周期

Runner phase 表达在线与驱逐状态，不表达启动步骤或忙闲：

```text
Offline <-> Online
```

| Phase | 含义 |
|-------|------|
| `Online` | Runner 已完成本地初始化、心跳正常，可以接收新 Job |
| `Offline` | Runner 主动下线或心跳超时，不应继续接收新 Job |
| `Evicted` | 显式驱逐，停止新任务分配，已绑定任务继续；Agent 心跳和下线保留该状态 |

Runner 的启动、初始化和忙闲状态不写入 `status.phase`。具体执行阶段由 Job 的 `status.phase` 和 `status.stage` 表达，Runner 当前负载由绑定到该 Runner 的 Job 计算。

新建 Runner 由 apiserver 默认置为 `Offline`。Runner agent 必须先完成配置加载、工作目录和执行器初始化，并启动 Job list/watch 所需组件；确认具备接收任务能力后，才通过带有当前心跳的状态写入切换为 `Online`。初始化失败时不得上报 `Online`。

### Runner 驱逐状态

`status.phase=Evicted` 表示暂停向该 Runner 分配新 Job。Scheduler 的 PhaseFilter 仅接受 Online；已绑定 Job 继续执行，不因驱逐自动中止或迁移。Runner Controller 不把 Evicted 改为 Offline。

Job Controller 根据心跳判断被驱逐的 Runner 是否存活。心跳超时后进入失联宽限期，期满后向 API Server 确认 Runner 仍不可用，才将 Job 标记为失败。

Runner agent 上报心跳或主动下线前读取最新 Runner，保留 Evicted，并携带该对象的 resourceVersion 写入；发生冲突时不重放旧状态，下一次上报重新读取。解除驱逐需显式更新 phase 为 Online 或 Offline，后者由后续心跳恢复在线。此状态不代替 spec.unschedulable，恢复后仍需通过其他调度过滤。


## 六、心跳与状态上报

Runner 定期通过 `/status` 子资源上报状态，建议默认心跳间隔为 30 秒。心跳内容至少包括：

```yaml
status:
  phase: Online
  capacity:
    cpu: "32"
    memory: 65536Mi
    ephemeral-storage: 500Gi
  allocatable:
    cpu: "32"
    memory: 65536Mi
    ephemeral-storage: 450Gi
  addresses:
    - type: Hostname
      address: build-host-01
    - type: InternalIP
      address: 192.168.1.10
  info:
    os: openEuler
    kernelVersion: 5.10.0
    arch: aarch64
    runtimeVersion: docker://26.1.0
    agentVersion: 434dd25a7d6ea4984b15d1fec870d19ab80fe0e5 # 构建时注入的 Git commit；未注入时为 unknown
  heartbeat: "2026-06-09T10:00:00Z"
```

状态上报原则：

- `capacity` 表示执行机总容量，通常变化较少。
- `allocatable` 表示可调度容量；当前实现不按运行中 Job 扣减 `cpu` 或 `memory`，`ephemeral-storage` 反映工作目录所在文件系统的当前可用空间。
- Runner 的忙闲不由 `status.phase` 表达；具体 Job 与 Runner 的绑定关系以 Job 自身的 `status.runner` 为准。
- `heartbeat` 由 Runner 每次心跳刷新。
- 心跳超时后的 `Offline` 判定由 [Runner Controller](controller-manager~runner-controller.md) 完成；已绑定 Job 的失联失败收敛由 Job Controller 处理。

## 七、Job 执行流程

Runner 通过自身范围 API list-watch 已绑定到自己的 Job：

```text
list /apis/ebs/v1/runners/{runner}/jobs
  -> record list.metadata.resourceVersion
  -> process existing non-terminal Jobs
watch /apis/ebs/v1/runners/{runner}/jobs?watch=true&resourceVersion={rv}
  -> server guarantees event.object.status.runner == runnerName
  -> event.object.status.phase == Running
  -> execute
```

标准恢复流程如下：

1. Runner 启动或 resourceVersion 失效后先 list 自身已分配 Job，处理其中非终态对象并记录列表版本。
2. 使用该 resourceVersion 建立 watch，设置 `allowWatchBookmarks=true` 和服务端 `timeoutSeconds=300`。
3. `ADDED`、`MODIFIED`、`DELETED` 事件推进本地状态；`BOOKMARK` 只更新 resourceVersion，不触发执行。
4. watch 正常结束、请求超时或网络中断后，下一轮重新 List 并从列表版本建立 watch。服务端返回 410 时立即重新执行 list-watch。
5. 429 按 `Retry-After` 等待，网络错误使用带随机抖动的指数退避；401 按 3.1 节执行一次强制刷新和重试，重试仍失败时按身份配置错误处理；403 直接按权限或身份配置错误处理。
6. 每 30 秒单独 List 一次本机已分配 Job，单次查询最多 10 秒。扫描失败等待下一轮，不改变 Watch 的 resourceVersion。对仍绑定本机、未删除且 phase 为 Running 的 Job，即使没有完成记录，也复用 Watch 的执行登记和归属复核。这样，首次 GET、启动状态写入或旧容器清理暂时失败后，无需等待新事件即可重试。

按 UID 登记执行，同一工作目录正在清理或使用、已有同 UID 执行或有取消中的任务尚未退出时，本轮不启动。登记成功后 GET 最新 Job，复核 UID、Runner、Running 和删除标记，再检查受管旧容器和完成记录。已有完成记录按 8.6 恢复；无记录但已进入 PostRun 时只恢复收尾。扫描的查询超时不限制后续执行时长。

gateway 和 apiserver必须共同校验路径中的 Runner 身份。apiserver负责可信过滤，不能依赖 Runner 客户端收到事件后自行隐藏其他 Runner 的 Job。

典型流程：

```text
1. Runner watch 到绑定给自己的 Job
2. 根据 metadata.namespace 确定所属 Project
3. 更新 Job.status.stage=Running
4. 准备执行环境并开始业务执行；环境准备和业务运行统一属于 `Running` stage
5. 创建日志上传状态，查询 Artifact Manager 的日志状态并确定恢复 sequence
6. 启动容器和实时日志采集；按 Job.spec.timeoutSeconds 限制业务执行，将 Job.spec.payload 作为 JSON 参数提供给任务入口。若秒数转纳秒会溢出，执行计时器使用 `time.Duration` 可表示的最大时长。
7. 容器结束后等待日志采集 EOF，同步本地日志正文；停止并等待实时上传 worker 退出，不等待远端封账
8. 将执行结果及 PostRun 状态意图按 Job UID 持久化到本地，将 Job 保持为 phase=Running、推进到 stage=PostRun；随后从本地 spool 补传并封账日志，业务执行失败或超时也按此处理
9. 业务执行成功时收集并上传产物，完成 JobUploadManifest
10. 日志封账以及全部必需产物和清单完成后，更新 Job.status.phase=Succeeded 和 Artifact 摘要
11. 业务执行、必需日志封账、必需产物上传或清单封账失败时更新 phase=Failed，并保留明确的失败原因和已完成 Artifact 摘要
12. 服务端终态确认后清理本地完成记录及上传状态；产物上传失败时沿用原保留期。Runner 保持 `Online`
```

Job status 使用当前数据模型：

```go
type JobStatus struct {
    Phase              string      `json:"phase,omitempty"`
    Stage              string      `json:"stage,omitempty"`
    Result     *JobResult `json:"result,omitempty"`
    Runner             string      `json:"runner,omitempty"`
    StartTime          metav1.Time `json:"startTime,omitempty"`
    EndTime            metav1.Time `json:"endTime,omitempty"`
    Message            string      `json:"message,omitempty"`
}
```

Runner 执行和重启恢复时，按 `${rootDir}/results/{project}/{jobName}` 定位本地产物目录，不将本地路径写入 Job Status。Job 通过 `phase/stage` 表达执行进度，产物状态和文件数量由 Artifact Manager 的 Manifest 提供，不在 Job Status 中重复记录。Manifest 摘要只保存在 Artifact Manager 内部，不写入 Job Status。

构建脚本可写入 `/workspace/job-result.json`，内容为 `{"status":"Succeeded"}`、`{"status":"BuildFailed"}` 或 `{"status":"InstallFailed","missingDeps":{...}}`。Runner 在 PostRun 前读取并原样写入 `Job.status.result`，只有 InstallFailed 允许 missingDeps。文件不存在时保持 result 为空，不从退出码推断安装成功；文件格式或状态非法时记为执行错误。BuildFailed 使 Job 失败；InstallFailed 不阻止产物上传，上传封账成功后 Job phase 仍为 Succeeded。上传失败不覆盖 result。默认脚本的安装检查与结果生成规则见 [Script 契约](data-models~script.md)。`message` 只用于执行或上传错误。

Scheduler 负责选择 Runner，并更新 `Job.status.runner` 和 `Job.status.phase`。Runner 不主动抢占 Pending Job。

<a id="十四多源码地址解析"></a>

### 7.1 多源码地址解析

输入为 BuildInfo 下发的固定计划，字段见[数据模型](data-models.md#多源码快照与任务计划)，清单、输出限制及脚本消费规则见 [Script 契约](data-models~script.md#8-多源码清单与脚本消费)。

Runner 仅将源码计划中的逻辑地址转换为本 Job 可访问的地址，不拉取 Git 仓库、不核验 checkout、不处理 exports，也不读取源码清单。源码获取、固定提交检出及导出统一由默认 rpmbuild 脚本在业务构建容器内执行，详见 [Script 执行流程](data-models~script.md#83-脚本消费与软件包迁移)。不增加准备容器、Runner 内置准备程序或源码 ready 检查点。

1. 复用本 Job 固定的服务端点快照和 service-access-mode，对 `source_plan.sources[]` 的 main 及每个关联源分别处理 clone_url：internal 使用 Git Server 内网入口解析 `git-server:///git/...`；external 使用该来源自己的 origin_url，不复用 main 地址，也不依赖 Git Server 外网入口。
2. 仅修改写入 `/workspace/payload.json` 的本地副本；不回写 Job.spec.payload，不修改 origin_url、commit_id、manifest_present、exports 或来源顺序。同步转换顶层 clone_url，使其与计划中 main 的 clone_url 一致。沿用现有端点缺失、协议错误及重试处理，不把未解析的逻辑地址交给脚本，也不自动切换访问模式。
3. 不含 source_plan 的自定义 Job 不启用该扩展，保留现有 payload 处理。携带计划时若无法读取地址字段或缺少 main，应明确报错，不忽略计划后走旧主包路径。来源结构及导出规则的完整业务校验仍由 API Server 负责，Runner 不重复实现。

私有源仓库的凭据不随源码计划下发；internal 通过 Git Server 读取已同步的镜像，Git Server 同步上游时使用其自身凭据；external 需要构建容器具备独立的源站访问能力，不自动转发 Git Server 凭据。不得将 Gateway Token 或机器凭据交给脚本用于 Git 访问；地址转换错误只记录来源名和脱敏诊断，不打印完整 payload。

源码准备属于同一业务脚本的执行过程，不新增 Job API phase、容器阶段标签或专用恢复状态。Runner 继续按既有容器执行检查点恢复；已有容器运行时不重复启动脚本。中止时停止该容器及其子进程，确认执行和上传停止后再回收 Job 工作目录。Docker 与 containerd 使用相同的 payload 转换和执行协议。

脚本的源码准备和构建输出进入同一 Job 日志流，沿用现有日志封账和结果处理；准备失败由脚本记录失败并退出，不能继续执行 rpmbuild。PostRun 上传重试不重跑脚本，也不重新获取源码。源码临时目录和生成文件均位于现有 Job 工作目录内，由脚本退出清理与 Runner 目录回收兜底，不增加跨 Job 源码缓存。

验证要求：

- internal/external 逐源地址正确，main 与顶层 clone_url 一致；external 不依赖 Git Server 入口，固定 commit、exports 和服务端 Job 对象保持不变。
- 缺失端点、非法地址和无法读取计划时按既有错误规则处理，不静默降级；不向构建容器泄漏管理面凭据。
- 不额外创建准备容器；Docker/containerd、中止、重启和工作目录回收沿用现有执行链路；PostRun 重试不重跑源码准备。
- Git 拉取、固定提交核验及 exports 的测试归属脚本，见 [Script 验证要求](data-models~script.md#85-验证要求与参考)。

## 八、执行器与容器生命周期

Runner agent 的执行逻辑应按 kubelet 管理 Pod sandbox/container 的思路拆分：agent 负责 API watch、状态推进、超时控制和幂等清理；具体运行时由 executor 承接。单个 Runner 资源通过 `spec.type` 声明自身能力，Job 通过 `spec.runtime` 和 `spec.runtimeSpec` 声明本次任务需要的运行时配置。

| `spec.type` | 执行方式 | 说明 |
|-------------|----------|------|
| `ct` | 容器环境 | 常规包构建 |
| `vm` | 虚拟机环境 | 需要更强隔离的构建 |
| `hw` | 物理机环境 | 需要裸机能力的任务 |

`Job.spec.runtime` 默认值为 `ct`。Runner 应先判断自身 `spec.type` 是否能承接该 runtime，再把 `runtimeSpec` 交给对应 executor 解释。公共控制逻辑和执行器逻辑建议分离：

```text
runner agent
  ├── client: gateway API 访问、watch、status 更新
  ├── heartbeat: Runner.status 上报
  ├── job worker: Job 生命周期推进
  └── runtime manager
      ├── ct executor: 容器生命周期
      ├── vm executor: 虚拟机生命周期
      └── hw executor: 物理机/宿主机执行生命周期
```

如果一个进程需要管理多类执行能力，应注册多个 Runner 对象，或明确拆分为多个 runner 实例，避免单个 `Runner.spec.type` 同时表达多种能力。

### 8.1 CT 容器运行时

`ct` executor 负责启动实际业务容器，而不是在 runner agent 进程内直接执行构建命令。runner agent 容器自身只是控制面进程，业务容器应作为独立容器创建、启动、等待、停止和清理。

Agent 为执行器和启动恢复注入同一个运行时实例。Docker 后端使用 Docker Engine Go SDK，默认连接 `/var/run/docker.sock`，不依赖 Docker 可执行文件；containerd 后端使用原生 Go Client 和独立 namespace（默认 `eulermaker`），不经过 CRI 或创建 PodSandbox。

Docker 和 containerd 统一使用 `ebs-{jobUID}` 作为容器名，保留完整的 `Job.metadata.uid`，避免长工程名触发 containerd 的 76 字符限制。缺少 UID 时，执行器在准备工作目录前拒绝执行。重启恢复和清理按容器标签 `ebs.io/runner`、`ebs.io/project`、`ebs.io/job` 和 `ebs.io/job-uid` 核对归属，不解析容器名。

Docker 后端读取 SDK 的 `DOCKER_HOST`、`DOCKER_TLS_VERIFY`、`DOCKER_CERT_PATH` 等环境变量并自动协商 API 版本（最低 1.40）。镜像拉取读取 Runner 用户的 Docker 登录配置，credential helper 需自行安装；不读取 Docker CLI context。日志采集对非 TTY 的 stdout/stderr 复用流解码后交给日志收集器，保留现有时间戳与上传流程。

containerd 后端只接受 host 网络，不管理 CNI。镜像 config 提供默认入口、CMD、用户及环境变量，Job 的入口、命令、环境变量和挂载按既有 CT 规则覆盖。镜像采用原生 resolver 拉取公开仓库，不隐式使用 Docker 或 CRI 的仓库凭据。使用 `io.containerd.runc.v2`，快照驱动默认 `overlayfs`。

containerd 创建容器时显式设置 `RLIMIT_NOFILE` 的 soft/hard 均为 `65536`。这限定容器初始进程，不保证切换用户后的进程仍使用相同 soft limit；默认构建脚本直接通过 `runuser` 启动非 root 构建，没有恢复其 soft limit 的逻辑。排查构建测试限制时应检查实际构建进程，不能只依据 containerd 服务或容器初始进程的限制。

创建容器时持久化归属标签和可写快照；启动前订阅退出结果，stdout/stderr 由 shim 合并落盘到 `${rootDir}/containerd/{namespace}/{containerID}.log`。Runner 跟读并复用既有日志上传流程。进程退出后删除 task 以排空 shim 输出，再完成日志读取；执行器结束时清理容器元数据、可写快照和运行时日志，不删除镜像缓存。停止操作先发送 SIGTERM，宽限期结束后 SIGKILL 并确认退出；启动响应丢失时同样查询、停止并清理 task。

已确认进程退出后的 containerd task 删除最多尝试 3 次，每次使用独立的 30 秒超时；仅超时错误会在等待 1 秒后重试，NotFound 视为清理完成，父 context 取消时停止。清理失败保留原进程退出码并记录警告，不因该清理错误将成功执行改为失败；日志读取保留已经获取的内容，并提示尾部日志可能不完整。这一重试规则仅用于已退出 task 的删除，不代表容器元数据、快照或工作目录清理共用相同期限。

启动恢复仅处理所选后端、namespace 中属于本 Runner 的容器，沿用 8.6、8.7 的恢复规则。切换后端或 namespace 前应排空原后端任务。containerd 模式需要宿主机 socket、快照文件访问及挂载权限；容器部署须同路径挂载 Runner 根目录和 containerd 存储目录。namespace 不提供安全隔离，运行时日志无自动轮转，部署侧需监控磁盘。

推荐的容器生命周期：

```text
1. 解析 Job.spec.runtimeSpec，得到镜像、网络、权限、工作目录、挂载等容器配置
2. 为 Job 创建本地 workDir 和 resultDir
3. 按 3.4 的服务地址规则处理 `repo[].url` 和 `clone_url`，写入 workDir/payload.json；`origin_url`、`origin_ref`、`commit_id` 原样保留，不修改 Job.spec.payload。源码获取见 [Script 契约](data-models~script.md)。
4. `scriptRefs` 非空时按顺序解析全部脚本，写入 workDir/scripts/{name}；全部成功后才继续
5. 拉取或确认业务镜像可用
6. 创建容器，挂载 workDir、resultDir，并写入 Job / Project / Runner 标识 label
7. 启动容器：非空数组以第一项作为入口；空数组沿用镜像入口。业务入口读取 /workspace/payload.json 并执行任务
8. 流式采集或落盘容器日志
9. 等待容器退出，按退出码决定 Job 成功或失败
10. 超时时先 stop，超过 grace period 后 kill
11. 收集 resultDir，清理容器和临时目录
```

`scriptRefs` 中的名称不得重复，Runner 也要拒绝不安全的文件名。每个引用包含创建 Job 时观察到的 name、UID、resourceVersion；进程内缓存仅在名称及 UID、resourceVersion 均匹配时复用，否则 GET 当前 Script。响应必须是同名、无 namespace、具备 UID 和 resourceVersion 的有效 Script，正文需满足 UTF-8、无 NUL 和绝对路径 shebang 校验。引用是观测信息，不锁定内容：响应的 UID 或 resourceVersion 与 Job 不同不构成错误，缓存以响应的实际元数据保存；Runner 重启后缓存失效。缓存不持久化；全部脚本成功拉取后才启动容器，成功拉取的本次执行副本不再刷新。

脚本通过临时文件写入并原子替换为可执行的 `0555` 文件，在容器中位于 `/workspace/scripts/{name}`。非空数组时覆盖镜像 ENTRYPOINT 为 `/workspace/scripts/{scriptRefs[0].name}`，不传镜像默认 CMD 参数；此时 `runtimeSpec.command/args` 不能同时指定。Runner 拒绝遮蔽 `/workspace` 或脚本目录的额外挂载。空数组时不覆盖镜像入口，仍按 `runtimeSpec.command/args` 的原有方式执行。拉取和退避计入 Job 既有执行期限；取消时停止拉取，不启动容器。

启动前仍需检查取消和 Job 绑定状态。拉取或校验失败记录执行错误，不打印脚本正文；解释器缺失、脚本无法执行或退出非零按执行失败处理，不回退解释器。

`runtimeSpec` 对 `ct` runtime 可采用以下结构，字段由 ct executor 解释。API Server 在 Job 创建和普通更新时拒绝 `privileged=true`；该准入限制不替代 Runner 执行端隔离，也不会自动处理存量任务，边界见 [API Server 校验规则](ebs-apiserver.md)：

```yaml
runtime: ct
runtimeSpec:
  image: openeuler:22.03
  imagePullPolicy: IfNotPresent
  privileged: false
  networkMode: host
  workingDir: /workspace
  env:
    BUILD_ENV: production
  mounts:
    - name: work
      mountPath: /workspace
    - name: results
      mountPath: /results
```

首版可固定内置挂载：

| 宿主机目录 | 容器目录 | 说明 |
|------------|----------|------|
| `${rootDir}/work/{project}/{jobName}` | `/workspace` | `payload.json`、`scripts/{name}` 和执行工作目录 |
| `${rootDir}/results/{project}/{jobName}` | `/results` | 构建产物暂存目录；最终结果通过 Artifact Manager 定位 |

容器 label 建议至少包含：

| Label | 值 |
|-------|----|
| `ebs.io/project` | Job `metadata.namespace` |
| `ebs.io/job` | Job `metadata.name` |
| `ebs.io/runner` | Runner `metadata.name` |

### 8.2 状态与幂等

runner agent 应把容器生命周期映射到 Job status，而不是在 `Runner.status` 中维护运行中 Job 列表：

| 容器阶段 | Job status 建议 |
|----------|-----------------|
| 容器创建前 | `phase=Running, stage=Running` |
| 容器运行中 | 保持 `phase=Running, stage=Running` |
| 容器退出、日志采集到 EOF | `phase=Running, stage=PostRun` |
| 日志、必需产物和清单封账完成 | `phase=Succeeded, stage=PostRun` |
| 容器退出码非 0 | 先尝试封账已有日志，再置 `phase=Failed` 并保留最后到达的 stage；已进入后处理时为 `PostRun` |
| 执行超时 | 终止容器并尝试封账已有日志，再置 `phase=Failed`，stage 保留为 `Running` 或 `PostRun` |

`PostRun` 是业务执行结束后的真实阶段，包括排空实时日志、日志封账、产物上传和 JobUploadManifest 封账。进入 `PostRun` 时 Job 仍为 `phase=Running`；所有必需后处理完成后才能推进最终 phase。

容器清理应按 Job identity 幂等执行：runner 重启后可以根据容器 label 找回未完成容器，决定继续等待、终止或标记失败；重复 stop/remove 不应导致 Job 状态回退。

### 8.3 实时日志上传

首版每个 Job 只上传 `stream=combined`，按照 Runner 从容器运行时读取到的顺序合并 stdout 和 stderr。日志上传器位于 executor 和 Artifact Manager 客户端之间，不由容器运行时直接访问网络：

```text
container runtime logs
        |
        v
durable local spool -> chunk assembler -> one in-flight request -> artifact-manager
        |
        +-> final size / SHA-256
```

#### 8.3.1 本地状态

Runner 必须先把日志写入 `${rootDir}/logs/{project}/{jobName}/combined.log`，再从该文件生成上传 chunk。该文件既是网络故障时的有界溢写区，也是 Runner 重启后的恢复来源。不得只把未确认日志保存在进程内存中。

每次确定一个 chunk 边界时，Runner 还必须向 `${rootDir}/logs/{project}/{jobName}/chunks.jsonl` 追加一条完整 JSON Lines 记录并同步落盘：

```go
type LocalLogChunk struct {
    Sequence    int64  `json:"sequence"`
    StartOffset int64  `json:"startOffset"`
    Size        int64  `json:"size"`
    SHA256      string `json:"sha256"`
}
```

索引从 sequence 0 连续，offset 也必须连续。正文和索引采用与服务端相同的提交原则：先同步正文，再追加并同步完整索引行，随后上传，服务端确认后更新 checkpoint。日志采集的每次 Write 只追加正文，不逐次同步文件或写 checkpoint；上传 worker 按 chunk 批量同步，已落盘范围无需重复同步。正文同步失败时，不写入本块索引，也不发送本块。启动时截断不完整索引尾行；正文长于最后一条索引结束位置的部分是尚未组块的已生产日志，可以继续聚合；正文短于索引边界表示本地损坏，不能继续上传。

同目录原子保存 `upload.json`，至少包含：

```go
type LogUploadCheckpoint struct {
    SchemaVersion   int       `json:"schemaVersion"`
    Project         string    `json:"project"`
    JobName         string    `json:"jobName"`
    Stream          string    `json:"stream"`
    NextSequence    int64     `json:"nextSequence"`
    ConfirmedOffset int64     `json:"confirmedOffset"`
    ProducedBytes   int64     `json:"producedBytes"`
    State           string    `json:"state"` // Open, Draining, Completed, Failed
    UpdatedAt       time.Time `json:"updatedAt"`
}
```

`NextSequence` 是下一个待发送 sequence，`ConfirmedOffset` 是服务端已确认的连续字节边界，`ProducedBytes` 是本地日志文件已同步落盘的字节数，不包含同步后新追加的正文。同步和已落盘边界更新与 Write 使用同一把锁；checkpoint 只读取该边界，满足 `ConfirmedOffset <= ProducedBytes <= 当前正文长度`。恢复时先同步已有正文，再建立初始 checkpoint。checkpoint 使用临时文件、文件同步和原子 rename 更新。只有服务端确认 chunk 后才能同时推进 `NextSequence` 和 `ConfirmedOffset`。未同步、未上传的尾部日志在节点掉电时可能丢失；网络阻塞时不能将 500 ms 聚合间隔视为落盘时限。最终日志的完整 SHA-256 可以在采集时增量计算，但重启后必须能够从本地正文重新计算，不能把不可恢复的哈希内存状态作为唯一来源。

#### 8.3.2 聚合和发送

- 解压后的目标 chunk 大小默认为 256 KiB；未达到大小时最多等待 500 ms，日志 EOF 时立即刷新剩余字节。空 chunk 不发送。
- 一个日志流同一时间最多存在一个未确认请求。请求失败或结果未知时，使用相同 sequence、相同字节和相同 SHA-256 重试。
- `X-Content-SHA256` 对原始日志字节计算；启用 gzip 时只改变传输编码，不改变 sequence、size、摘要或本地 checkpoint。
- 上传器使用有界内存队列；未确认正文始终可从本地 spool 重新读取。单 Job 的 spool 总大小达到 `--log-spool-limit` 时暂停读取容器日志，让容器运行时或其日志文件承担背压，不能静默丢弃、跳过或伪造日志。服务端确认不会立即释放本地正文，因为封账和崩溃恢复仍需要完整文件；只有 8.3.5 节的终态清理才能回收。
- 采集 goroutine、chunk 上传 goroutine和容器等待 goroutine由同一 Job context 管理。业务超时取消容器执行，但日志读取使用独立的排空期限；必须先等待运行时日志 EOF，再关闭 chunk 输入，不能在 `Wait` 返回时立即取消日志读取。

追加请求严格使用 [Artifact Manager 日志追加协议](artifact-manager.md#621-追加日志块)定义的 header。200 响应只有在 `acceptedSequence` 等于请求 sequence、`nextSequence` 等于请求 sequence+1 且 `committedBytes` 等于本 chunk 结束 offset 时才算确认；响应字段不一致按结果未知处理并查询状态。

#### 8.3.3 启动与断线恢复

开始或恢复 Job 日志前，Runner 调用 `/logs/status?stream=combined`：

1. 服务端不存在日志流时，以 `nextSequence=0`、`committedBytes=0` 开始。
2. 服务端 `state=Open` 时，以服务端值为事实来源；校验本地 spool 至少包含 `committedBytes`，将 checkpoint 回退或前进到该边界，并从对应 sequence 继续。
3. 服务端 `state=Completed` 时，不再追加；记录其 `artifactID`。如果本地仍认为容器正在运行，这是不可继续写入的状态冲突，停止该 Job 并报告错误。
4. 服务端 `state=Failed` 时停止上传，Job 的 Artifact 状态标记为 Failed。

本地文件短于服务端 `committedBytes`、无法从本地索引确定 `nextSequence` 对应 offset，或未确认区间已经被删除时，日志不可恢复。Runner 必须保留已有数据、停止封账并将 Job 标记为失败，不能从新的 sequence 继续制造一份不连续日志。

本地 `chunks.jsonl` 必须保留至日志封账完成。Runner 使用服务端 `nextSequence` 查找相同 sequence 的本地记录，并验证此前所有本地记录的结束 offset 恰好等于服务端 `committedBytes`；不匹配时不能通过猜测固定 chunk 大小恢复，因为按时间刷新的 chunk 长度并不固定。

#### 8.3.4 错误处理

日志状态查询、chunk 上传、日志封账、普通产物上传和 Manifest 封账共用重试分类：

- 网络传输错误、响应提前结束（EOF）、5xx、429、服务端明确标记 `retryable=true` 的错误，以及 409 `UploadInProgress`，使用指数退避重试；`Retry-After` 比当前退避更长时优先采用。获取 Token 返回的 429/5xx 也按此处理。
- 其余 4xx、文件不存在或不可读、无效地址或 TLS 证书、响应 JSON 格式错误、回执不匹配等错误停止当前重试。不能把所有 409 或所有本地错误当成临时故障。
- 请求取消或上下文期限耗尽时退出；PostRun 各步骤共享上传总期限，重试不会重置期限。失败后的现场保留和清理见 8.5。

| 响应或错误 | Runner 行为 |
|------------|-------------|
| 网络中断、503 | 保留当前 chunk，指数退避后以相同 sequence 和正文重试 |
| 401 | 强制刷新一次 Token，以相同请求重放一次；再次 401 停止当前重试 |
| 403 | 不刷新 Token，标记身份/权限配置错误 |
| 429 | 即使响应未标记 `retryable=true` 也保留当前 chunk，按公共退避规则重试 |
| 409 `SequenceGap` | 读取响应 `details.nextSequence`，再查询 status；按服务端连续边界恢复 |
| 409 `SequenceConflict` | 查询 status 和本地 chunk 索引；摘要无法证明一致时将日志标记为不可恢复 |
| 409 `LogAlreadyFinalized` | 查询 status；Completed 视为可能的重复完成，其他状态按冲突失败 |
| 409 `JobIdentityConflict` | 不重试，标记本地 Job 身份错误 |
| 413/422 `LogChunkMismatch` | 校验本地 chunk 大小和摘要；实现错误或正文改变时停止上传，不能跳过该 sequence |
| 507 | 保留本地日志并低频重试；达到本地 spool 上限后暂停日志读取 |

#### 8.3.5 排空和封账

`--log-drain-timeout`（默认 30 秒）只限制容器结束后等待日志采集 EOF 的时间，不限制远端日志上传和封账。采集停止后先同步本地正文、持久化执行结果，关闭实时上传 worker 和文件句柄，再进入 PostRun。

PostRun 从本地 spool 和服务端已确认位置恢复，刷新最后一个非空 chunk、确认所有 sequence、计算完整正文的 size 和 SHA-256，然后调用 `/logs/complete`。日志状态查询、补传和封账与后续普通产物上传、签名及 Manifest 封账共用一次 `--artifact-upload-timeout`（默认 2 小时），不为各步骤单独重置期限。网络错误、5xx 和可重试错误使用现有退避策略，等待期间保持 `Running/PostRun`，不会因默认 30 秒采集期限而失败。空日志使用 `lastSequence=-1`、`size=0` 和 SHA-256 空输入。

不可重试错误或上传总期限耗尽后进入失败终态，并按失败保留期保留本地现场；业务执行错误不因重试成功而消失。Runner 停机取消时保留完成记录和 spool，恢复后重新进入 PostRun；Job 中止时取消后处理并按 8.7 节清理，不等待封账成功。

完成请求使用稳定的 `Idempotency-Key={jobName}-log-complete`。网络错误或结果未知时先查询 status；已 Completed 且返回的最终 size、SHA-256 与本地一致时视为成功。重复完成必须得到同一个 Artifact。封账摘要不匹配时保留 spool 和 checkpoint 供诊断，不重新从 sequence 0 上传，也不删除服务端活动日志。

首版所有 `ct` Job 都把封账后的 `logs/container.log` 作为 JobUploadManifest 的必需文件。业务执行失败时，日志封账成功不会把 Job 改为 Succeeded；Runner 保留业务失败原因，并提交只包含日志的清单。业务执行成功但日志无法封账时，Job 必须 Failed，不能先发布 Succeeded 再后台补日志。

### 8.4 首版普通产物策略

首版使用以下固定策略，不由构建镜像、文件内容或扩展名之外的隐式规则改变：

- 只有容器退出码为 0 时才扫描和上传普通产物。业务失败、超时或取消时只封账日志，不发布 `${rootDir}/results/{project}/{jobName}` 中的部分文件。
- 扫描根目录固定为 `${rootDir}/results/{project}/{jobName}`。递归遍历其中的目录并上传全部普通文件，包括点文件；目录本身不生成 Artifact。
- `relativePath` 是文件相对扫描根目录的清理后 slash 路径。Runner 不增加、删除或重命名一级目录，也不根据扩展名自动移动文件；构建脚本需要自行把 RPM 写入希望发布的目录，例如 `/results/packages/`。
- 所有普通文件使用 `category=artifact`、`required=true`。`fileName` 使用相对路径的最后一个路径段。
- `.rpm` 文件使用 `contentType=application/x-rpm`；其他普通文件统一使用 `application/octet-stream`。首版不嗅探文件正文，也不依赖宿主机 MIME 数据库。
- 遇到符号链接、socket、device、FIFO、无法读取的文件、非法 UTF-8 路径、路径规范化失败或路径逃逸时，整个普通产物阶段失败；不得静默忽略后继续封账清单。
- 单文件上限默认 25 GiB，单 Job 普通产物总大小上限默认 100 GiB，文件数量上限默认 10000，并发上传数默认 4；任一限制必须不高于 Artifact Manager 对应部署限制，超过限制时在上传任何新文件前终止扫描并将 Job 标记为 Artifact 失败。
- 扫描结果必须先完整排序并校验，再开始上传。排序键是规范化后的 `relativePath`，保证重试、回执和 Manifest 顺序确定。
- 封账日志始终以 `relativePath=logs/container.log`、`category=log`、`required=true` 加入该 Job 的唯一 Manifest。普通产物不得使用 `logs/container.log`，发生路径冲突时 Job 失败。
- 构建成功但结果目录没有普通文件时，仍提交只包含日志的 Manifest。
- Manifest 完成请求由原始上传回执生成，包含签名前大小和 SHA-256。Artifact Manager 自动签名后返回最终清单，其 RPM 摘要可能与本地文件不同；Runner 不据此判定上传损坏，也不覆盖原始回执。
- Manifest 完成请求结果未知时，Runner 查询相同 Project 和 Job 名的唯一清单；仅 `Completed` 且 `uploadDigest` 与本次规范化原始请求摘要一致才继续写回 Job。200 响应也必须做相同确认；404 不代表在途请求已取消，继续使用原请求重试。摘要算法由 [Artifact Manager 上传清单模型](artifact-manager.md#43-jobuploadmanifest)定义，Runner 与服务端使用同一组契约测试向量。接口以 Project 和 Job 名保证幂等，不使用独立幂等键。
- 签名期间 Job 保持 `Running/PostRun`。`ManifestInProgress`、`SigningBusy` 及其他 `retryable=true` 的签名错误按 `Retry-After` 或现有退避重试；签名等待和跨请求重试均计入 `--artifact-upload-timeout`。未能确认封账成功前不能把 Job 写为 Succeeded，不能因签名失败退化成只含日志的成功清单。
- 任何必需普通产物上传或 Manifest 封账最终失败都会令 Job `phase=Failed`，并在 `message` 中记录原因；已经成功上传的 Artifact 和本地回执保留用于幂等恢复，不提交缺少文件的降级清单。

### 8.5 上传回执与本地文件清理

Runner 不需要在 Artifact Manager 已可靠接管普通产物正文后继续保存本地副本。每个文件必须使用以下顺序处理：

1. 流式计算本地文件大小和 SHA-256，构造稳定的 `Idempotency-Key` 并上传。
2. 只在收到成功响应、Artifact ID 非空、`state=Completed`，且 category、relativePath、size 和 SHA-256 均与请求一致时，认为正文已被接管。Project 和 Job 归属由请求路径确定。
3. 将完整 Artifact 响应作为上传回执原子写入 `${rootDir}/uploads/{project}/{jobName}/artifacts/{relativePath}.json`；实际文件名使用安全编码或路径摘要，不能直接信任 relativePath 拼接。
4. JobUploadManifest 从持久化回执生成。Manifest 完成且最终 Job Status 成功写回后即视为上传成功，原子写入 `notBefore=now` 的成功清理标记并立即执行清理；清理失败时保留标记供后台重试，不设置成功保留期。
5. 后台清理器按 `notBefore` 处理有效清理标记；清理标记保存 Project 和 Job 名，并按该目录清理本地内容。Runner 本地目录所在文件系统使用率超过 85% 时，可提前清理尚未到期的失败标记，按标记的 `createdAt` 从早到晚处理，直至使用率不超过 85% 或候选耗尽；不清理无标记的运行中 Job。

写入清理标记时若遇到 `ENOSPC` 或 `EDQUOT`（包括创建标记目录失败），从已有失败标记中按创建时间由早到晚逐个清理，并在每次清理后重试写入；成功即停止。旧候选耗尽仍无法写入时，当前 Job 已确认终态，可作为最后兜底删除其本地结果、日志、上传回执和工作目录，不再写清理标记。其他写入错误不触发提前清理，也不删除没有有效失败标记的其他 Job 目录。

标记扫描、到期清理、磁盘压力清理和空间不足回收均隔离单项错误：损坏或无法读取的标记跳过，某个 Job 删除失败保留其标记并继续处理其他候选，最后汇总告警。文件系统使用率读取失败时停止本轮压力回收；剩余数据由后续扫描重试。

普通产物的幂等键固定为 `artifact-{sha256(normalizedRelativePath)}`；服务端以 Project 和 Job 名限定键的作用域。同一路径重试必须复用该键，路径或元数据变化属于不同请求并应作为冲突处理。回执保存 Artifact Manager 返回的 Artifact ID、文件类别、relativePath、size、SHA-256、状态、CompletedAt 和所用幂等键，保证重启后能验证并重建 Manifest 条目。归属由上传请求和本地回执的 Project/Job 目录确定，Artifact 响应不携带 Project、JobName 或 RunnerName。

幂等重放时，服务端可能在读完 multipart 正文前返回原 Completed Artifact。Runner 仅在回执通过上述校验后，忽略本次发送管道的 `io.ErrClosedPipe`；其他文件读取错误、无效响应或回执不匹配不能视为成功。确认后仍按相同顺序持久化回执，不因为正文发送被提前结束而重复失败。

上传返回错误或结果未知时，不得立即删除本地文件。按 8.3.4 分类重试，409 `UploadInProgress` 使用相同幂等键和元数据等待原请求完成；`IdempotencyConflict` 等冲突不盲目重试。如果重试返回原 Completed Artifact，则按上述顺序持久化回执。重试最终失败后，必须先将 Job 成功写为 `phase=Failed` 并记录失败原因，再写入失败清理标记；失败现场从该状态写回时间起默认保留 `--artifact-failed-retention=24h`，磁盘使用率超过 85% 时可能提前回收。最终状态写回失败或结果仍可能恢复时不得启动保留期。回收意味着放弃本地重试能力，服务端可能已经接管但响应未知的 Artifact 不由 Runner 猜测或删除。清理本地文件失败不改变 Job 或服务端 Artifact 状态，记录告警并由后台清理器重试。

该顺序允许在任意点崩溃后恢复：

| 本地现场 | 恢复动作 |
|----------|----------|
| 正文存在、无回执 | 使用稳定幂等键重新上传或确认结果 |
| 正文存在、Completed 回执存在 | 校验回执与本地文件元数据，不重复上传；Manifest 和最终状态成功后立即清理 |
| 正文缺失、Completed 回执存在 | 使用回执继续构造 Manifest |
| 正文和回执都缺失、Manifest 未完成 | 标记本地结果不可恢复，Job 不能进入 Succeeded |
| Manifest 已完成但本地回执残留 | 对照 Manifest 和最终 Job Status；成功终态立即清理，失败终态恢复失败清理标记 |

实时日志的 `combined.log`、`chunks.jsonl` 和 `upload.json` 同时承担追加恢复和最终摘要校验，不能在单个 chunk 确认后删除。日志完成接口返回匹配的 Completed Artifact 后先持久化日志完成回执；随后等待 Manifest Completed 和最终 Job Status 成功写回，成功后与普通产物一起立即清理。日志封账或上传最终失败时使用失败保留期，不在错误路径立即删除。

`${rootDir}/work/{project}/{jobName}` 中的 payload 和临时执行文件在容器退出、`job-result.json` 已读取且 PostRun 状态写入成功后立即清理；重启恢复 PostRun 时也清理，不受 Artifact 保留期影响。上传成功后立即统一删除 `${rootDir}/results/{project}/{jobName}`、`${rootDir}/logs/{project}/{jobName}` 和 `${rootDir}/uploads/{project}/{jobName}`。上传失败并成功写回终态后默认保留 24 小时；到期或磁盘压力清理时统一删除上述目录及失败清理标记，不按单文件提前删除。

中止与遗留目录清理遵循以下规则：

- 取消执行后，等待容器或进程停止、日志采集与上传 worker 退出、PostRun 产物上传返回，才移除本地活动执行记录。日志排空超时后取消采集并等待退出；执行器所有退出路径都停止日志上传 worker、关闭 spool 文件。
- 取消路径退出后使用独立超时 GET 确认 Job：`Aborted` 或 404 时立即删除当前 Job 的 `work`、`results`、`logs`、`uploads`、`executions` 和清理标记；不需要先写新标记，磁盘满也可执行。仅 Runner 停机或 context 取消不能证明 Job 已中止，非终态或查询失败时保留可恢复数据。
- 完成容器恢复后启动一次扫描，随后每 10 分钟扫描上述五类目录；按 Project + Job name 去重，即使 work 已不存在，也能发现其他残留。
- 查询状态前在互斥锁内确认无本地活动执行，并登记该 Project + Job name 正在清理；同名执行注册和重复清理暂不进入。GET、标记恢复和目录删除均在锁外进行，所有退出路径释放清理占用，不阻塞其他 Job 的注册或取消。
- `Aborted` 或 404 按上述规则清理；`Succeeded` 立即清理全部本地目录，即使没有清理标记。`Failed` 先清理 work，已有标记沿用原期限；无标记时按 `endTime` 恢复 `createdAt`，按 `endTime + artifact-failed-retention` 恢复 `notBefore`，到期后清理。重复扫描或重启不延长已有期限。缺少有效 `endTime` 或标记损坏时保留其余数据并告警，不猜测保留期。
- 清理失败只记录告警，保留剩余目录供下一轮扫描重试，不改变 Job 终态，也不删除 Artifact Manager 中已接收的数据。最终清理必须限定在当前 Job 的规范化目录内，禁止跟随符号链接或跨越 `rootDir`。

### 8.6 执行完成后的状态恢复

- 在容器退出且日志采集停止后、日志封账前，原子写入 `${rootDir}/executions/{project}/{jobName}/{jobUID}.json`，同步文件和父目录。记录包含版本、UID、Runner、执行结束时间、PostRun 状态意图（含脚本结果和错误）及日志是否仍需封账。执行器首次写入失败时记录告警，不把写入错误合并到容器退出或日志采集错误中。
- 执行器返回后，Agent 立即按原始执行结果写入完成记录。若写入失败，保留本地执行登记，每 30 秒重试写入，直到成功或执行被取消；期间不重跑脚本、不开始封账。落盘成功后按原始执行结果决定是否上传普通产物。
- 收尾结束后，先持久化最终 Failed/Succeeded 状态意图（含 endTime 和上传失败标记），再回写服务端。状态尚未确认时保留完成记录及恢复所需数据。
- List/Watch 启动任务时，先 GET 校验 UID、Runner、Running 和删除标记，再读取对应 UID 的完成记录。存在记录时只恢复日志、状态与产物收尾，不重新执行业务脚本，也不刷新 startTime。最终状态意图已经存在时只补写状态，不重复上传。记录损坏或身份不一致时停止恢复并告警，禁止回退到重新执行。
- 非终态完成记录先确认 `Running/PostRun` 状态，再按 8.3.5 节从原 spool 恢复日志和上传，不使用独立的 30 秒日志封账期限；远端已经 Completed，必须确认本地完整日志的大小、SHA-256 与远端封账信息一致，否则明确失败。已持久化最终状态的记录只补写状态，不重新执行或上传。
- PostRun 和最终状态采用 resourceVersion 条件写入；响应丢失先 GET 确认完整状态意图。暂时失败以 200ms 至 30s 的指数退避重试，每次重新写入前读取最新版本并核验身份、归属和终态。发现终态、删除或归属变化立即停止；400/403/422 结束本轮并保留记录，由第七章的周期扫描重试。
- 确认终态后删除完成记录；产物上传失败仍按原期限保留诊断数据。定期清理同时扫描 executions 目录，仅在 GET 确认终态或 404 且没有活动执行时清理遗留记录。
- 本方案依赖 Runner 本地磁盘持久保存。容器退出到完成记录成功落盘之间仍存在崩溃窗口，不承诺跨容器运行时与文件系统的严格恰好一次执行。旧版本没有生成完成记录的任务不能凭已封账日志推断脚本结果。

测试覆盖：封账前记录执行结果、写入失败暂停封账且恢复后保留原始结果和产物上传规则、502 后刷新版本重试、响应丢失后确认、403 后重启补写最终状态、中止/UID/归属/删除变化、损坏记录拒绝恢复，以及已封账日志摘要匹配与不匹配。

### 8.7 Job 主动中止

中止 API 和终态第一写入获胜规则以 [apiserver Job 主动中止](ebs-apiserver.md#job-主动中止) 为准。Runner 不调用 `/abort`，只消费服务端已经持久化的终态并执行停止/清理。

#### 感知与任务注册

- 继续使用 `/apis/ebs/v1/runners/{runner}/jobs` 的 List/Watch，服务端仅按 `status.runner` 过滤，不能增加只看 Running 的过滤条件。收到 Aborted 时必须处理，不能沿用“非 Running 一律忽略”的逻辑。
- 活动任务按 Job UID 记录 namespace/name、执行取消函数、产物上传取消函数、结束信号及已观察到的终态。注册、记录终态和移除条目由同一互斥锁保护；取消函数幂等，取消和等待退出在锁外执行，不在锁内调用 API 或容器运行时。
- 启动路径先注册可取消的活动条目，再 GET 当前 Job，核验 UID、runner 和 phase；仅同 UID、绑定本 Runner 且 Running 时继续。观察到终态即记录并取消。旧 Running 事件不得覆盖该活动条目已记录的终态或再次启动同一 UID。
- 启动前状态回写也使用 GET 返回的 resourceVersion；失败先确认最新状态，不得在未知结果下直接执行。执行器在创建/启动外部进程前检查 context，启动期间到达的取消同样进入 Stop/Kill 清理。
- GET 与真实进程启动之间不可能形成跨系统事务；接受中止后短暂启动再停止的窗口，不承诺“API 中止成功后绝不执行任何指令”。

#### 停止与状态回写

- Aborted 事件取消执行和普通产物上传（包含 PostRun），CT 执行器依次 Stop、等待既有宽限期、必要时 Kill；shell 执行器需终止整个任务进程组，不能只终止启动 shell 而遗留子进程。
- 运行时停止/清理使用独立、有上限的 context；Stop/Kill/Wait 都必须有退出边界，不能因后台 Wait 永不返回而永久阻塞。停止失败记录结构化告警，并保留可重试的本地任务/容器记录；实际进程未退出前不释放本地执行占用。
- Docker 的 `Stop`、`Kill`、`Remove` 收到运行时明确返回的 `NotFound` 时视为幂等成功，不再重试停止已消失的容器。删除前恢复内存统计时，若读取容器标签也返回 `NotFound`，同样视为已删除。其他错误仍按原流程处理；容器不存在不代表构建成功。
- 日志采集按 `--log-drain-timeout` 尽力排空，随后取消并等待上传 worker 退出；不启动新的日志封账或普通产物扫描/上传。已经提交的远端上传无法保证撤销，已完成 Manifest 不删除；RpmRepo Controller 按 Job phase 排除 Aborted 输入，不能只凭 Manifest Completed 纳入新批次。对已经冻结/发布的批次不承诺回滚。
- Runner 的 PostRun 与最终状态写入统一携带 resourceVersion；Conflict 或 Unknown 后 GET 确认，发现任一终态即停止全部业务 status 写入，不能将 Aborted 覆盖为 Failed/Succeeded，也不改 endTime/message/产物字段。终态之后的日志清理只更新本地状态或 Artifact Manager，不更新 Job status。
- 超时引发的执行失败仍按原执行失败流程写 Failed；用户中止以服务端 Aborted 为准，取消异常本身不决定 Job 必须为 Failed。最终写入与 `/abort` 并发时接受服务端先持久化的终态。

#### 断线与重启恢复

- Watch 重连先完整 List 并记录 resourceVersion，再 Watch；List 中终态 Job 也用于取消本地活动任务，而不只是筛选可启动任务。完整列表未出现的本地活动项逐一 GET：404 或 UID 不同则停止旧执行，读取失败保留并重试，不把一次 List 缺项当成确定删除。
- Runner 重启先扫描带 Runner、Project、Job name 和 Job UID 标签的受管容器，将这些标签作为持久化执行身份，与服务端核对；不得仅依赖内存执行表。已 Aborted/其它终态或已删除的旧任务停止并清理，不恢复执行或普通产物上传；不能误杀非本 Runner 管理的容器。当前 CT 执行器不重接旧进程：确认移除受管旧容器后才启动 List/Watch，优先按 8.6 的本地完成记录恢复；没有记录时才按最新 Running/PostRun 状态决定重新执行或继续上传。清理无法确认时启动失败，不接收新任务。
- Runner 失联期间无法立即感知中止。Scheduler 可能在 Job 逻辑终态后释放账面占用，但 Runner 必须在实际退出前保留本地占用，并继续执行本地容量准入，避免旧进程尚未退出就超额运行新 Job。

#### 测试

覆盖 Pending 未执行即中止、Running/启动中/PostRun 中止、取消早于启动确认、重复事件、旧 Running 事件、Watch 重连、Runner 重启遗留容器、进程组清理、Stop/Kill 超时、日志排空超时、上传已完成，以及中止与最终状态写入并发。验证中止后四类本地目录均清理、执行或上传未退出时扫描不删除、仅剩上传目录仍可发现、查询失败或停机取消保留数据，以及普通上传失败仍遵守保留期。验证清理期间同名 Job 无法注册、其他 Job 可正常注册和取消，清理成功或失败均释放占用。

<a id="十三构建阶段文件签名代理"></a>

### 8.8 构建阶段文件签名代理

<a id="131-职责与范围"></a>

#### 8.8.1 职责与范围

Runner 提供文件签名代理及 CT 执行器接入，支持 Docker、containerd 两种后端；构建环境使用 `brp-ebs-sign` 内嵌的签名客户端，真实签名环境验收仍待完成。服务端协议见 [Artifact Manager 文件签名](artifact-manager.md#十九构建阶段文件签名)。不增加 Project、Build、Job 字段，不扩展 shell/VM 执行器。

```text
spec → brp-ebs-sign → Job 专属 Unix Socket
                   → Runner 添加 Token 并流式转发 → Artifact Manager → Signatrust
```

| 参与方 | 职责 |
|---|---|
| `brp-ebs-sign` | 读取容器内文件、生成 multipart、计算摘要、重试、验证返回文件并交付 `.sig` |
| Runner | 固定 Job 与目标地址、提供 Socket、添加 Token、流式转发、限制单请求大小与期限、取消在途请求 |
| Artifact Manager | 实时核验 Job 归属和社区工程资格、执行签名、检查输出并同步返回 |

Runner 不接收需要其打开的文件路径，不做宿主机路径映射，不保存输入/输出正文，不计算文件摘要、不替换构建文件，也不建立签名任务记录或重试队列。即使 multipart 的 fileName 看起来像路径，也只是转发的元数据，由 Artifact Manager 校验，不能转换为本地文件操作。文件读写始终以构建容器内调用用户的权限执行。

<a id="132-job-隔离与容器入口"></a>

#### 8.8.2 Job 隔离与容器入口

CT 执行器为每次执行尝试建立独立代理，绑定 Project、Job name、Job UID 和已由 `service.Routes.Pin` 固定的制品实例地址。构建侧不能覆盖绑定值，不接受上游 URL、认证头或其他 Job 的路由参数。实例与 internal/external 地址选择沿用 3.4，刷新 endpoints 不改变本次代理目标。

宿主机目录为 `${rootDir}/signing/{随机目录}/`，仅包含 `sign.sock`。父目录 `signing` 权限为 `0700`，单次目录为 `0755`，Socket 为 `0666`；只将当前单次目录以只读方式挂载到该 Job 容器的 `/run/ebs-signing`。容器内 root 和非 root 构建用户均能连接 Socket，但无法通过只读挂载替换 Socket 入口。隔离依赖独立挂载与宿主机私有父目录，而不是把 Socket 名称作为凭据；不得把父目录或其他 Job 的目录挂入容器。

Socket 路径固定为 `/run/ebs-signing/sign.sock`，不依赖 `runuser` 传递环境变量。runtimeSpec 的额外挂载不得遮蔽签名目录；只读挂载由 Runner 内部装配，不向 Job 开放任意宿主机挂载能力。宿主机实际 Socket 路径超出系统限制时明确失败，不截断目录名。运行时必须能访问 Runner 创建的同路径目录，沿用现有 Runner 根目录同路径挂载要求。

代理在容器启动前就绪，随当前执行 context 运行；普通构建不调用该接口即可，不预先查询 Artifact Manager 是否启用签名，也不发送空文件探测权限。首版不新增 Runner 命令行开关；Artifact Manager 的启用开关仍由部署方控制。只有运行中的执行尝试提供代理，进入 PostRun 后关闭。UID 用于本地执行隔离，远端仍沿用现有按 name 寻址和请求内固定 UID 的协议；发现删除、终态或 UID 变化按 8.7 取消旧执行，不宣称消除远端状态变化与本地观察之间的窗口。

<a id="133-本地接口与流式转发"></a>

#### 8.8.3 本地接口与流式转发

仅监听 Unix Socket，不开放宿主机 TCP 端口。唯一业务接口为 `POST /sign`，拒绝 query、其他路径和方法，返回 404/405。请求是与 Artifact Manager 相同的 `metadata`、`file` multipart；metadata 仍只有 type、keyName、fileName、size、sha256，不包含 Project、Job、UID、Token 或 URL。Runner 不解析完整 multipart、不落盘暂存正文，仅检查 Content-Type 和请求总大小。

上游路径由绑定信息构造为 `/artifacts/v1/projects/{project}/jobs/{job}/signatures`，保留配置地址中的合法代理前缀，使用 Artifact Manager 专用 TLS 配置。禁止跟随上游重定向，不从容器提交的 Host、转发头或 Location 推导新目标。

请求仅转发 multipart Content-Type 和必要的 HTTP 长度信息；Runner 自行设置 Host、Bearer Token，并生成请求关联 ID，丢弃容器传入的 Authorization、Cookie、Forwarded、X-Forwarded-*、Range、条件请求及幂等头。流式传输使用有界缓冲，并将取消传播到上下游；不得使用把正文完整读入内存或磁盘的通用代理实现。

成功仅接受上游 200，保留 Content-Type、Content-Length、Content-Disposition、X-Content-SHA256、Cache-Control，正文流式传回；构建侧负责最终验证。错误正文最多读取 64 KiB，保留有效 APIError 的 code、message、retryable 和 Retry-After，不回传 Cookie、认证头或原始非 JSON 错误页。已经发送成功响应头后发生断流，只关闭连接，不追加 JSON 或返回未签名输入。

内部常量限定：请求头期限 10 秒；请求总大小 `512 MiB + 64 KiB + 1 MiB`。Runner 不设置签名并发、准入数量限制或本地等待队列，
完成协议检查和身份注入后直接流式转发，不生成本地容量不足的 429，也不占用 PostRun 上传并发槽。
容量控制由 Artifact Manager 负责；其排队、超载和重试提示按上游响应转发。Artifact Manager 默认并发为 8。
Job 中止或客户端取消会终止在途转发；请求正文不在 Runner 落盘。每个请求仍占用连接、文件描述符和缓冲区，
取消本地限额不代表 Runner 资源使用有界，部署须监控连接数、内存和文件描述符，不承诺固定吞吐或公平性。

每次代理请求总期限 11 分钟，覆盖取 Token、上传、上游响应头和正文转发，并受 Job context 约束；必须为 Socket 读写设置可执行的 deadline。Artifact Manager 的请求期限为 10 分钟，上游响应头超时不能沿用短于此期限的普通上传客户端默认值。非 JSON 的上游错误只返回相应 HTTP 状态和受控说明；网络失败返回 `502 SigningProxyUnavailable`、自身期限耗尽返回 `504 SigningProxyTimeout`，均可重试；证书无效或上游重定向返回不可重试的明确错误。大小超限返回不可重试 413，本地执行已结束返回不可重试 `409 JobNotSignable` 或关闭连接。

<a id="134-构建侧客户端与重试"></a>

#### 8.8.4 构建侧客户端与重试

新版 `openEuler-rpm-config` 和默认构建脚本的临时兼容版本均使用 Python 3 标准库，通过 Job 专属 Socket 提交文件。内核模块调用示例如下。

```sh
sh /usr/lib/rpm/brp-ebs-sign --module "$file"
```

文件路径仅供容器内脚本使用。客户端拒绝空文件、符号链接、特殊文件及超限输入；打开普通文件后计算 size/SHA-256，metadata.fileName 只使用 basename。每次尝试从原始输入开头重新生成 multipart，重试期间保留原输入，不将服务端返回或部分接收的正文再次作为待签文件。同一源文件不得并发签名，客户端持有文件锁并在交付前复核输入未变化；输入变化、不可读或输出目录不可写时明确失败。

客户端只接受 200、application/octet-stream、正值且不超过 512 MiB 的 Content-Length，以及合法的 X-Content-SHA256。返回正文流式写入输入文件同目录的随机临时文件，不采信 Content-Disposition 作为落盘路径；完整验证 HTTP 正文长度和摘要后，保留源文件权限及归属，原子替换为 `<原文件>.sig`。不能保持必要元数据时失败，失败清理临时输出并保留原文件；不自动把原文件替换掉。调用方只在 `brp-ebs-sign` 本次返回成功后消费 `.sig`，按原调用约定替换构建文件，不能误用上次遗留的 `.sig`。

一个文件的总重试预算为 30 分钟，构建侧每次请求最多 12 分钟，均使用绝对期限、不因读写有进展而重置；Runner 的 Job context 可更早终止请求。退避从 1 秒开始、上限 30 秒，加少量抖动，并等待不短于 Retry-After 的时间，超过剩余预算直接失败。异常或终止退出非零，不静默跳过签名。

| 情况 | 处理 |
|---|---|
| 有效 APIError 明确 `retryable=false` | 立即失败，包括 502 SigningFailed、InvalidSigningOutput 和关闭签名的 503 |
| `retryable=true`、429，或无有效 APIError 的 502/503/504 | 在总预算内重传原始文件；明确的 retryable=false 优先于 HTTP 状态 |
| 网络中断、响应截断 | 丢弃本次临时输出，退避后重传原始文件 |
| 完整响应摘要不符、缺失/非法成功响应头、输入变化、TLS 错误 | 立即失败，保留原文件，不把完整性错误伪装成成功 |
| 403、404、409 或其余不可重试输入错误 | 立即失败，不切换 Job、实例或凭据身份 |
| Job 中止、执行超时、客户端 SIGTERM/SIGINT | 关闭连接并清理临时输出，不继续重试 |

Token 由 Runner 复用现有并发安全 provider 获取，构建侧不持有 Token。遇到上游 401，Runner 终止本次正文转发，不保留或重放已经消费的输入，调用 `RefreshAfterUnauthorized`；刷新成功后返回本地 `401 SigningTokenRefreshed`、`retryable=true`，让构建侧从原始文件开头重新提交。每次客户端调用最多接受一次这种 401 重传，第二次 401 直接失败，避免无效凭据循环。刷新发生暂时故障时返回可重试 `503 SigningTokenUnavailable`；凭据被拒绝则返回不可重试 401。403 不触发刷新。两端均不得记录 Token、Cookie、文件正文或原始认证错误内容。

双方必须处理正文尚未发送完就收到拒绝响应的情况：停止发送并读取可用的错误响应，不等待剩余正文发送完成才处理 401/413；无法取得完整响应时按断连处理。重试前先结束上一请求的发送和接收，不能留下后台上传占用并发槽。

<a id="135-生命周期与实现位置"></a>

#### 8.8.5 生命周期与实现位置

`CTExecutor.Execute` 在启动容器前创建 Socket 并只读挂载其目录，确认代理可接受请求后启动容器；启动失败也要关闭代理。容器退出、中止、超时或 Runner 停机时，停止准入并取消全部在途代理请求，等待网络读写和代理 goroutine 退出后，删除本次 Socket 目录，再释放 Job 本地执行占用。不能仅关闭 listener 就认为已有连接结束；对阻塞上传和响应传输都需强制 deadline/关闭连接。清理失败保留待清理目录，不能复用于新 Job。

Runner 不为签名增加恢复记录。重启先按 8.7 停止受管旧容器，确认它们不能再使用旧 Socket，然后清理专属 signing 目录内的遗留实例目录；不跟随符号链接、不清理其他工作区。同一个 rootDir 不允许多个 Runner 进程同时使用。正常执行后的 `.sig` 和临时输出位于容器工作目录，沿用既有工作目录回收；客户端 SIGKILL 未清理的临时文件也由此兜底，不增加 Runner 的正文缓存或产物索引。

`pkg/signing` 实现本地代理；`pkg/service` 只提供当前 Job 已固定的签名目标，Agent 将绑定好的调用能力注入执行器。`pkg/executor` 管理代理生命周期和容器挂载，`pkg/container` 处理内部只读挂载，`pkg/gateway` 复用 Token 刷新。流式签名的重试由 `brp-ebs-sign` 负责。底层代理不反向引用 Agent，状态与正文处理各自只有一个归属模块。

<a id="136-验收与落地顺序"></a>

#### 8.8.6 验收边界

| 范围 | 验证重点 |
|---|---|
| 隔离 | 不同 Job Socket 互不可达；伪造路径、query、Host、Token 和上游 URL 无法越权；本地 UID 变化取消旧代理；不读取宿主机路径 |
| 流式与限额 | 单请求大小超限、慢上传/慢下载、超过旧准入及并发数量仍转发、上游 429 和 Retry-After 透传、客户端取消及 Job 关闭后终止在途请求；单请求内存不随文件大小增长；无 Runner 侧文件正文落盘 |
| 认证 | 401 刷新后由客户端重传，第二次 401 停止；并发刷新复用 provider；403 不刷新；认证失败不泄露凭据 |
| 完整性与重试 | false 优先于 5xx/429；截断重试、摘要不符失败；重试始终发送原始正文；只有完整成功生成 `.sig`，保留权限与原文件 |
| 容器与清理 | Docker/containerd、root/非 root、只读挂载、防遮蔽；创建/启动失败、签名中止、断连、停机与重启均不遗留活动连接或复用旧 Socket |
| 业务联调 | kernel 的 EFI/KO 及 IMA 在 RPM 打包前使用返回文件；RPM 封账签名仍独立运行；未触发文件签名的普通包不受影响 |

自动化测试覆盖本地 Socket 代理、执行器生命周期及两种运行时的只读挂载配置；真实 Docker/containerd 容器的 root/非 root 调用，以及 EFI/KO/IMA 签名文件可用性仍需部署验收。默认构建脚本的 kernel 临时适配及边界见 [Script 契约](data-models~script.md#构建阶段文件签名)。先更新已有的 `Script/rpmbuild` 和自定义调用，等待依赖独立客户端的任务结束后再升级 Runner。使用自定义构建脚本的环境需自行提供支持 Socket 的 `brp-ebs-sign`。

### 8.9 构建容器内存统计

CT 执行器使用现有运行时连接采集每次 Job 执行的内存摘要。Docker 使用 Engine Stats、Inspect 和退出时可查询到的容器 OOM 事件（事件历史可能截断），containerd 使用 `Task.Metrics()`。沿用现有部署模板和 socket 权限。

| 指标 | Docker | containerd |
| --- | --- | --- |
| 内存峰值 | cgroup v1 使用可用的 `memory_stats.max_usage`。v2 使用有效 `memory_stats.usage` 样本的最大值 | v1 使用可用的 `memory.usage.max`，v2 使用可用的 `memory.max_usage`。缺少内核峰值时使用有效样本的最大值 |
| OOM kill 次数 | 留空。用 `OOMKilled=true` 或 OOM 事件记录 `oomObserved=true` | v2 使用 `memory_events.oom_kill`，v1 使用正值的 `memory_oom_control.oom_kill`，零值因协议无法区分缺失而留空 |

完成记录与 Job API 在 `status.resourceUsage.memory` 保存以下摘要：

- `peakBytes` 以字节计，`peakSource` 取 `kernel` 或 `sampled`。采样峰值是观测下界；内核峰值截至最后一次成功读取。
- `oomKills` 记录该次执行容器中已观测到的 OOM 被杀进程累计数。计数无法确认时省略字段，确认的零值保留。用 `oomObserved` 保存运行时的正向 OOM 信号。事件条数、`failcnt` 和退出码均不用于推算进程数。
- `collectionStatus` 标记 `complete`、`partial` 或 `unavailable`。`complete` 要求最终快照中的内核峰值和 OOM kill 次数均可用。快照缺失、使用采样峰值或计数能力未知时，已有数据标为 `partial`，完全缺失时标为 `unavailable` 并记录原因。

容器启动后立即发起首次采集，再按 2 秒间隔读取指标（单次读取最多 3 秒）。运行期间用原子写入保存最新摘要至 `${rootDir}/memory/{project}/{jobName}/{jobUID}.json`，记录容器 ID 并在新容器创建时重置摘要。重启后按受管容器身份恢复检查点，避免将上一次执行的计数累加到新容器。

正常退出、失败、超时或取消时，使用独立的有界 context 尝试最终采集。containerd 在 `observeExit` 删除 task 前补采并持久化；Docker 退出后若无法读取指标，使用最后成功的运行期快照。短任务可能缺少有效样本，后端也可能在最终读取前释放统计数据。恢复清理遗留容器时同样先保存可用摘要，再移除容器。

最终摘要在移除容器前原子落盘并同步文件与父目录。写入失败时按独立期限重试，耗尽期限后保留已停止的容器、已有检查点及诊断，由恢复流程继续保存和移除。正常完成时摘要随已有 PostRun 和最终状态写入上报，采集错误单独记录，沿用 UID、归属、终态保护和重试规则。Job 已中止、终态或删除时仍先保存本地摘要，并按现有规则保护服务端状态。

部署验收时应覆盖两个运行时的成功、失败、超时与取消路径，以及短任务、指标缺失、重启恢复和写入重试。用受控内存负载与 cgroup 原始指标核对峰值和计数，验证普通 SIGKILL 不产生 OOM 计数，且统计保存先于运行时清理。

<a id="build-uid"></a>

### 8.10 为并发 Job 分配独立构建 UID

在多个容器的构建用户映射到同一宿主机真实 UID 时，其他构建的线程也可能占用该用户的 `RLIMIT_NPROC` 额度。由 Runner 分配数值 UID，[默认 rpmbuild 脚本](data-models~script.md#build-uid)在容器内使用它。保留 spec 自行设置的限制（如 ksh 的 `ulimit -u 1024`），不改变容器入口用户、PID 限制或调度策略。该方案不提供容器间安全隔离，也不能解决宿主机或 cgroup 的进程数限制。

#### 分配范围与传递

- 运维为每个 Runner 预留 `--build-uid-range`，例如 `20000-29999`（十进制，含两端）。空值关闭分配；非空时要求 `1 ≤ start ≤ end ≤ 2147483647`，格式错误或范围包含 65534 时拒绝启动。区间容量需覆盖并发执行、上传及失败保留中的 Job。
- 同一节点上的各 Runner 必须使用独立持久化根目录和互不重叠的宿主机 UID 区间，避开已有账号和其他工作负载。启用用户命名空间时，须确认整个区间可映射且映射后的宿主机 UID 仍互不冲突。Runner 不在宿主机创建用户，也不跨实例协调。
- Docker 和 containerd 共用同一分配逻辑。启用后，每个新执行的容器 Job 占用一个 UID；Runner 不解析脚本名或 `use_root`。保留环境变量 `EBS_BUILD_UID`，由 Runner 覆盖镜像和 Job 中的同名值，启用时写十进制 UID，关闭时显式写空串。不新增 API 字段或修改 Job payload。root 构建和不使用该变量的自定义命令不获得此隔离效果。

#### 占用、恢复与回收

1. **先占用，再创建容器。** 在初始化工作目录前，按 Job `metadata.uid` 查重，从空闲区间取一个 UID。将 `instanceID`、工程名、Job 名、Job UID、构建 UID 和本次分配 ID 写入 `${rootDir}/build-uids/{uid}.json`。仅 Runner 可读写，原子创建且不覆盖，同步文件和父目录后才允许创建容器。容器在现有归属标签外记录 `ebs.io/build-uid`，不把占用目录挂入容器。
2. **并发与耗尽。** 同一 Job 的重复事件不重复分配或并行启动。分配和回收互斥，等待时不持有 Agent 全局锁。池满时等待回收，最长 30 秒且受 Job 剩余期限及取消约束；耗尽时报 `BuildUIDExhausted`，沿用执行失败路径，不借用其他 Job 的 UID，不回退到共享用户或 root。
3. **重启先核对。** 接收新任务前，读取占用记录并与受管容器标签核对，沿用既有遗留容器停止和移除流程。创建结果未知、停止或移除未确认时保留占用；记录损坏、缺失或归属冲突且无法确定占用范围时，停止新分配并告警。恢复 PostRun 不重新分配；同一 Job 需重新执行时，先确认旧容器已移除且上次执行目录可安全重建，再复用原占用。同名不同 Job UID 不继承占用或目录。
4. **清理完成才归还。** 正常结束、创建失败、中止、删除和重启恢复共用回收检查。确认容器从未创建或已移除，执行、签名代理、日志和上传已停止，且按 8.5 清理完该 Job 的 `work`、`results`、`logs`、`uploads`、`executions` 和清理标记后，在该 Job 的清理互斥区内复核 Job UID 和分配 ID，最后删除占用记录并同步父目录。过期回调不得释放新占用。
5. **失败可重试。** 进入 PostRun、仅删除 `work`、写入终态或标记保留均不代表可归还 UID。上传失败保留期内继续占用，磁盘压力提前清理也遵循同一检查。启动及每 10 分钟扫描时将占用记录也作为候选，覆盖目录已删但记录未删的中断窗口。删除失败保留占用并告警重试，不按时间强制回收，不更改 Job 终态。

#### 部署与验收

Runner 必须能遍历并删除构建 UID 在绑定挂载中创建的私有目录（包括权限为 `0700` 的子目录）。部署前用预留 UID 验证实际存储卷的读写和清理权限；不依赖脚本退出时改回文件归属，也不按 UID 扫描或删除宿主机文件。

Runner 和 Script 可独立升级。`EBS_BUILD_UID` 缺失或为空时，默认脚本不指定 UID。启用区间前，确认 Runner、集群中实际生效的 Script 和构建镜像均已就绪。变更区间、关闭或回滚前先停止接单，排空占用并核对本地目录；不得直接删除记录。诊断日志记录 Job、构建 UID 和占用或回收失败原因。

在两个运行时分别验证并发构建的宿主机真实 UID 不同、重复事件幂等、环境变量覆盖、池耗尽及取消、创建响应丢失、重启恢复、同名 Job 重建、延迟回调和目录清理失败重试。用相同 spec 对照共享与独立 UID 下的线程计数和构建结果，并检查产物是否意外记录动态 UID。

## 九、故障处理

| 场景 | 处理方式 |
|------|----------|
| gateway 不可达或 watch 中断 | watch 按第七章的 list-watch 恢复流程处理；心跳使用带抖动的指数退避重试 |
| artifact-manager 暂时不可达 | 继续写入本地日志 spool，在上限内重试；不得阻塞心跳和 Job watch |
| 心跳超时 | 控制器将 Runner 标记为 `Offline`，scheduler 不再选择该 Runner |
| Runner 重启 | 重新注册 Runner，恢复心跳，根据 Job、容器 label、本地 spool/checkpoint 和服务端日志 status 恢复或明确失败 |
| 同名 Runner 注册 | `instanceID` 相同才允许恢复；不同则终止注册并报告冲突 |
| 本地 instance ID 丢失 | 不接管已有同名 Runner；恢复 ID 文件或由管理员删除旧对象后重新注册 |
| Script 读取网络失败、超时、429 或 5xx | 在 Job 剩余期限内指数退避重试；初始 1 秒、上限 30 秒并加抖动，429 遵循较长的 Retry-After；取消时停止 |
| Script 不存在、无读取权限、响应或内容非法 | 不启动业务容器，按 Job 执行失败流程记录原因；不回退到镜像入口或其他脚本 |
| `scriptRefs` 名称重复或路径不安全 | 拒绝执行；不能以后一项覆盖前一项或写出 Job 工作目录 |
| Job 执行失败 | 先排空并封账已有日志，再更新 `Job.status.phase=Failed` 和 `message` |
| Job 超时 | 终止执行进程并尝试封账已有日志，再更新 Job 为 Failed 或 Aborted |
| 本地日志不可恢复 | 保留诊断文件，Job 写入 Failed 并记录原因，不得进入 Succeeded |
| 日志已封账但 Job 状态更新失败 | 保留日志完成回执和 spool，按 resourceVersion 重新读取并幂等更新 Job，不重复创建日志 Artifact |
| 上传成功但立即清理失败 | 记录告警并异步重试，不改变 Job/Artifact 成功状态 |
| 失败清理标记尚未到期 | 默认保留 results、日志和上传回执；磁盘使用率超过 85% 时按标记创建时间从早到晚提前回收 |
| 清理标记已到期但本地删除失败 | 保留清理标记并异步重试删除，不重复上传或改变 Job/Artifact 状态 |
| 终态已写回但清理标记缺失 | 按 8.5 的终态恢复规则清理或补建标记，不以扫描时间延长失败保留期 |
| 单个标记异常或目录删除失败 | 汇总告警，继续扫描和处理其他 Job |
| 状态更新冲突 | 重新读取最新对象，核对 UID、归属、终态及写入意图后重新计算；不把新 resourceVersion 填入旧决策直接重放 |

状态更新应保持幂等：重复上报同一阶段、重复清理、重复标记失败不应破坏对象状态。

## 十、部署配置

Runner 作为独立组件容器化部署，至少需要以下配置：

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--gateway` | `https://ebs-gateway:8443` | gateway 地址 |
| `--service-access-mode` | `internal` | internal 使用内网服务地址；external 使用制品外网地址，并以 `origin_url` 替换本地 `clone_url` |
| `--machine-credential-file` | 无 | 包含 MachineAccount client ID 和 client secret 的 JSON 文件路径，必填 |
| `--name` | hostname | Runner 资源名称 |
| `--labels` | 空 | 逗号分隔的 `ebs.io/runner-capability.*=value`，可重复传入；仅首次创建对象时写入，重新注册和心跳不覆盖已有能力标签 |
| `--taints` | 空 | 逗号分隔的 `key[=value]:effect`，可重复传入；仅首次创建对象时写入，重新注册和心跳保留已有污点 |
| `--type` | `ct` | Runner 类型：`ct` / `vm` / `hw` |
| `--root-dir` | `/var/lib/ebs-runner` | Runner 工作目录和结果目录的根路径 |
| `--build-uid-range` | 空 | [构建 UID 区间](#build-uid)，留空关闭分配 |
| `--container-runtime` | `docker` | CT 后端：`docker` 或 `containerd` |
| `--containerd-address` | `/run/containerd/containerd.sock` | containerd socket 地址 |
| `--containerd-namespace` | `eulermaker` | containerd 对象 namespace |
| `--containerd-snapshotter` | `overlayfs` | containerd 可写 rootfs 快照驱动 |
| `--heartbeat-interval` | `30s` | 心跳上报周期 |
| `--gateway-ca` | 无 | gateway 服务端证书的 CA 文件 |
| `--insecure-skip-verify` | `false` | 跳过 gateway TLS 校验，仅用于测试环境 |
| `--artifact-manager-ca` | 无 | Artifact Manager 服务端证书的 CA 文件 |
| `--artifact-manager-insecure-skip-verify` | `false` | 跳过 Artifact Manager TLS 校验，仅用于测试环境 |
| `--log-chunk-size` | `256KiB` | 解压后单个日志 chunk 的目标和最大大小，不得超过服务端限制 |
| `--log-flush-interval` | `500ms` | 未达到目标大小时的最长聚合时间 |
| `--log-spool-limit` | 按部署配置 | 单 Job 完整本地日志 spool 的空间上限，至少应与服务端 `--max-log-size` 协调 |
| `--log-drain-timeout` | `30s` | 容器结束后等待日志采集 EOF 的期限，不包含远端上传和封账 |
| `--log-retry-max-backoff` | `30s` | 实时日志临时错误的最大退避间隔 |
| `--artifact-max-file-size` | `25GiB` | 单个普通产物大小上限，不能超过 Artifact Manager 配置 |
| `--artifact-max-job-size` | `100GiB` | 单 Job 普通产物总大小上限，不能超过 Artifact Manager 配置 |
| `--artifact-max-files` | `10000` | 单 Job 普通产物文件数量上限 |
| `--artifact-upload-concurrency` | `4` | 单 Job 普通产物并发上传数 |
| `--artifact-upload-timeout` | `2h` | 单次 PostRun 的日志补传及封账、普通产物上传、服务端签名等待、Manifest 查询及封账重试的共享总期限，超时后进入失败终态；Runner 恢复 PostRun 时重新计时 |
| `--artifact-retry-max-backoff` | `30s` | 普通产物和 Manifest 临时错误的最大退避间隔 |
| `--artifact-failed-retention` | `24h` | 上传失败、超时、结果未知或封账失败并成功写回失败终态后，本地现场的默认保留时间；磁盘压力下可提前回收 |

Runner 启动时根据运行环境获取架构：`GOARCH=amd64` 映射为 `x86_64`，`GOARCH=arm64` 映射为 `aarch64`。其他架构不受支持，Runner拒绝启动。检测结果写入`Runner.spec.arch`和`ebs.io/runner-arch` label，不提供启动参数覆盖。

示例：

```yaml
services:
  ebs-runner-ct-1:
    image: ebs-runner:latest
    command:
      - --gateway=https://ebs-gateway:8443
      - --machine-credential-file=/run/secrets/runner-machine-credential
      - --name=runner-ct-aarch64-01
      - --type=ct
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - runner-cache:/var/lib/ebs-runner
    secrets:
      - runner-machine-credential

secrets:
  runner-machine-credential:
    file: ./runner-machine-credential.json
```

## 十一、安全边界

- 长期 MachineAccount 凭据用于换取最长 24 小时的 Runner token；每个 Runner 或受控站点应使用独立账号以便独立审计和吊销，不应在镜像中内置全局共享 secret。
- `runner-instance-id` 必须与 `--root-dir` 一起持久化且只允许 Runner 运行用户读写；UUID 可出现在对象和诊断日志中，但它不是秘密或认证因子，任何授权判断仍以 token 为准。
- CT 类型 Runner 如需挂载 socket，应将运行环境视为高权限执行环境，并通过隔离网络、只读挂载、临时工作目录清理等方式降低风险。
- 日志 spool 和上传 checkpoint 可能包含敏感构建输出，只允许 Runner 运行用户访问；不得把日志正文、Bearer Token 或 MachineAccount secret 写入结构化运行日志。
- 普通产物回执不得包含 Token 或文件内容。Manifest 和最终 Job Status 成功后立即删除 results、日志 spool 和上传回执；上传失败且终态写入成功的现场按 24 小时失败保留期保存，结果未知且可恢复时保留。已确认中止或删除的 Job 按 8.5 的停止确认规则清理，不因取消异常单独启动保留期。
- 生产环境中 Runner 到 Artifact Manager 必须使用 TLS；使用 HTTP 的 Compose 地址只适用于受控测试网络。

## 十二、测试设计

### 验证范围

以下覆盖身份、执行、日志、产物、状态和清理的协议要求。多源码与签名的专属场景分别见 7.1 和 8.8.6；本表不是仅针对日志模块的测试清单：

| 模块 | 场景 |
|------|------|
| Runner identity | 首次启动原子生成规范 UUID v4；重启复用；同名同 ID 恢复；同名不同 ID 终止；POST 409 后 GET 并按 ID 分类；更新不能修改或清空 ID；ID 文件丢失时不接管已有对象 |
| Script 执行 | 空 `scriptRefs` 使用镜像入口；单脚本和多脚本均写入 `/workspace/scripts/{name}`，第一项作为入口；重复名称、路径逃逸、遮蔽挂载及与 `runtimeSpec.command/args` 冲突时拒绝 |
| Script 缓存与失败 | 同 name/UID/resourceVersion 命中缓存，UID 或 resourceVersion 变化时重新 GET；响应元数据变化、无效正文、404、401/403、429/5xx、超时和取消分别按契约处理，不执行未完整拉取的脚本集合 |
| Chunk | 256 KiB 聚合、500 ms 刷新、EOF 刷新、空日志不发送 chunk、SHA-256 针对原始字节、可选 gzip |
| 顺序与确认 | 单请求在途、200 响应字段校验、相同 sequence/正文重试不重复推进、checkpoint 只在确认后更新 |
| 本地持久化 | 正文先于索引、JSON Lines 残缺尾行恢复、正文未组块尾部继续聚合、正文短于索引时拒绝恢复 |
| 断线恢复 | status 为 Open/Completed/Failed；服务端领先、客户端 checkpoint 落后、结果未知、Runner 进程在各提交点崩溃 |
| 协议错误 | SequenceGap、SequenceConflict、LogAlreadyFinalized、JobIdentityConflict、LogChunkMismatch |
| 认证和退避 | 401 单次刷新重放、403 不刷新、429 未标记 retryable 时仍重试并遵循 Retry-After、503/网络错误指数退避；Token 请求失败按同类规则处理；本地文件错误、无效响应和取消停止重试；日志故障不阻塞心跳和 watch |
| 背压 | 慢服务端、内存队列满、本地 spool 达上限时不丢日志；Job 取消后仍能在 drain timeout 内排空 |
| 封账 | 正常日志、空日志、业务失败日志、超时日志、重复完成、完成结果未知、摘要不匹配及相同 Artifact 响应；PostRun 状态查询、补传及封账短暂 503 后恢复，上传总期限耗尽、不可重试错误和停机取消保留现场 |
| 普通产物扫描 | 空目录、嵌套目录、点文件、稳定排序、RPM MIME、普通 MIME、路径冲突、非法 UTF-8、不可读文件、符号链接和特殊文件拒绝、文件数及大小限制 |
| 普通产物上传 | multipart 流式上传、提前返回成功时校验 Completed 回执、无效回执不确认、UploadInProgress 后同键重试、其他冲突停止重试、并发上限、稳定幂等键、整文件重试、持久化回执复用、部分成功后恢复、业务失败时不上传普通产物 |
| Manifest | 日志必需项、只含日志的清单、普通产物全部 required、稳定排序、单次成功封账、uploadDigest 确认、签名前后摘要不同、签名等待与失败、完成结果未知查询和内容冲突处理 |
| 本地清理 | PostRun 后清理工作目录、成功后立即删除、立即删除失败重试、失败清理标记和 `notBefore`、无标记终态恢复及期限不延长、缺少 endTime 保留告警、24 小时到期统一删除、磁盘使用率超过 85% 时最旧失败标记优先回收、空间不足时清理旧候选并重试且必要时兜底回收当前终态 Job、各回收路径隔离损坏标记和单项删除错误、结果未知未终态不计时 |
| Job 状态 | PostRun 期间保持 Running；必需日志/产物完成后才 Succeeded；上传失败时 phase 为 Failed 且 message 记录原因 |
| 并发安全 | Token 刷新、心跳、watch、多个 Job 日志上传并发运行时通过 race detector |

端到端测试应启动 Gateway、Artifact Manager、Runner 和一个持续输出 stdout/stderr 并向 `/results/packages/` 写入文件的测试容器，验证日志可通过 SSE 读取，容器退出后生成唯一日志 Artifact、普通 Artifact 和包含全部必需项的 Manifest。关闭签名时下载正文与本地源文件一致；开启签名时 RPM 下载通过目标公钥验签、摘要与最终 Manifest 一致，原始回执仍匹配本地文件。只有封账确认后才推进 Job 成功终态，Job Status 不新增产物状态或数量字段。

### 验证入口与证据边界

| 范围 | 实现与测试位置 | 验证重点 |
|------|----------------|----------|
| Agent 生命周期 | `backend/runner/pkg/runner` | 注册、归属、中止、容器恢复、完成记录和清理 |
| 认证与服务地址 | `backend/runner/pkg/gateway`、`pkg/service` | Token 并发刷新、资源写入、端点固定及逐源地址转换 |
| 执行与运行时 | `backend/runner/pkg/executor`、`pkg/container` | Script 缓存、挂载、退出结果、Docker/containerd 差异 |
| 日志与产物 | `backend/runner/pkg/artifact` | chunk 确认、封账、回执、上传恢复和保留期 |
| 签名代理 | `backend/runner/pkg/signing` | Socket 隔离、流式正文、认证刷新、取消和目录清理 |

受影响模块的单元测试、并发检查与真实容器联调分别提供不同证据。仅通过客户端或运行时替身测试不能证明目标 Docker/containerd 环境、外部签名服务和磁盘故障恢复已验证；仅调整文档时不声称执行了这些业务测试。

### 构建容器资源限制

CT 执行器对 Docker 和 containerd 使用相同的 CPU 和内存规则。调度按请求计算资源。CPU 请求按每核 1024 shares 转换为相对权重，范围为 2 到 262144。未请求 CPU 时使用最小权重。内存请求不设置容器内存上限。

仅正数 `limits.cpu` 设置 CFS 配额，周期为 100000 微秒，配额下限为 1000 微秒。仅正数 `limits.memory` 设置内存字节上限，例如 `64Gi` 表示 64 GiB，裸值 `64` 表示 64 字节。缺省限额时容器仍受宿主机及父级 cgroup 约束。

Runner 仅在设置配额时向脚本提供 `EBS_CPU_QUOTA_US`。配额不改变 cpuset 或工具并行度，工具仍可能看到整机 CPU 数量。

升级前检查 `Config/build-resource`。需要硬上限的包须显式设置限额，并确认各架构请求不超过继承的限额。内置配置只设置请求，多任务并发时可能耗尽宿主机内存。停止分配新任务，等待在途构建和上传完成，保留原 rootDir 与 instance ID。先升级 API Server 和 Runner，再升级 Controller Manager。已有 Job 中写入的限额继续生效，运行中容器不会重新配置。
