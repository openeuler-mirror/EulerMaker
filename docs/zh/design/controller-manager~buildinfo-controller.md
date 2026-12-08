# BuildInfo Controller 设计

中文 | [English](../../en/design/controller-manager~buildinfo-controller.md)

## 1. 定位、目标与非目标 <a id="一定位与范围"></a>

BuildInfo Controller 负责组装 spec 依赖、构建和持久化依赖图、破环派发 Job，以及汇总构建结果。运行框架沿用 [controller-manager.md](controller-manager.md)，公共数据模型见 [data-models.md](data-models.md)，上游协作契约见第 2.5 节。

职责边界：

- 本控制器创建 Job 和 BuildGraph，更新 BuildInfo.status 与 BuildGraph.status；父 Build 中止时调用 Job `/abort`，资源访问矩阵见 B.1。
- Build Controller 创建同名 BuildInfo 并消费其终态；Snapshot Controller 解析并固定仓库 commit；Runner 执行 Job 并提供 install 结果；RpmRepo Controller 负责非 single 的物化和发布。
- 关联 Job 的独立回收机制见 7.2.2；首版单副本部署。

正常链路为：读取固定输入 → 解析 spec 并确定构建集 → 持久化依赖图与预建结果 → 按依赖及资源规则派发 Job → 回填结果并推进下游 → 汇总终态。single 复用固定源码和结果回填，但不建 BuildGraph、不做依赖排序；详细差异见 6.2.3。删除和父 Build 中止守卫先于正常阶段推进。

| 阅读问题 | 规则入口 |
| --- | --- |
| 状态如何推进、何时完成 | [状态机](#5-状态机)、[调谐流程](#6-reconcile-流程) |
| 如何避免重复派发和状态覆盖 | [并发与写入](#82-并发与一致性)、第 8.3 节的重启恢复 |
| 如何停止并清理子资源 | [删除协作](#71-buildinfo-删除与-build-删除协作)、5.5 的停止派发收敛 |
| 具体读取、算法和配置 | 附录 B 字段与缓存、附录 C 算法、第 9.1 节配置 |
| 还有哪些边界未保证 | [当前限制](#10-假设与限制)、第 9.4 节待验证目标 |
| 发行版解析环境如何复用和隔离 | [解析环境与轻量沙箱（待实现）](#102-按发行版和架构复用解析环境待实现) |

设计取舍：依赖图持久化用于重启恢复，解析和图计算缓存仅作加速，不成为第二份事实来源；Job 结果和过程仓确认分开，接受异步等待，不能把“构建进程成功”视为产物已可供下游使用。具体确认门禁见 6.4.5。


非目标：不重新解析 Snapshot 已固定的引用，不执行 Job、不直接物化仓库，也不承担子资源的实际数据删除。当前产物异常等待与 rpmspec 隔离限制见 [待完善事项](#211-遗留事项)，不将它们描述为已实现的自恢复能力。

## 2. 依赖与组件边界 <a id="二依赖与组件边界"></a>

BuildInfo Controller 运行在现有 `controller-manager` 框架内。

### 2.1 装配与配置

- 队列 key 为 `{BuildInfo.metadata.namespace}/{BuildInfo.metadata.name}`，`BuildInfo.metadata.namespace` 即 Project 名，`BuildInfo.metadata.name` 与父 Build 同名。
- Controller 配置项：轮询周期沿用框架全局 `--poll-period`（默认 10s），worker 数沿用框架全局 `--workers`（默认 6）；本控制器专有配置见 9.1.1。
- 配置校验时机：启动参数中的地址、CA、超时和重试配置必须在启动装配阶段完成校验；Git Server 地址由 Config/services 按轮读取，失败按服务配置契约处理。静态配置非法时 controller-manager 直接启动失败，不得延迟到单个 BuildInfo 的 reconcile 中处理，也不通过 HealthChecker 表达。构建镜像由 Build Controller 创建 BuildInfo 时固化为 spec.image，本控制器直接使用。

### 2.2 组件依赖与框架接口

实现入口按职责分为以下几组；具体函数签名以代码为准，不在设计中逐文件复制：

| 职责 | 主要实现位置 |
| --- | --- |
| 装配、前置守卫与阶段推进 | `controller.go`、`reconcile.go`、`init.go`、`advance.go` |
| 依赖解析、缓存与持久化图 | `specparse/`、`specdepends.go`、`specdcache.go`、`dcg.go`、`graph.go`、`cache.go` |
| Job 派发、回填与子资源回收 | `jobs.go`、`cleanup.go` |
| 仓库元数据及 single 输入 | `rpmver/`、`single_repository.go`、`bootstrap_repo.go` |
| API 适配及可观测性 | `client.go`、`conditions.go`、`metrics.go`、`logging.go` |

除共享客户端位于 `pkg/clients/` 外，上述入口均在 `pkg/controllers/buildinfo/`。

> **客户端分层**：通用 apiserver 与 git-server 客户端位于 `pkg/clients/apiserver`、`pkg/clients/gitserver`，供多个控制器复用。`controllers/buildinfo/client.go` 定义本控制器所需的最小 `Client` 接口及 typed 适配层；git-server 侧注入共享的 `gitserver.GitServerClient` 接口，本控制器仅调用其中的 `ExecCommand` 方法。
>
> 本控制器仅消费 `ExecCommand`（6.2.2 spec 下载，以 `Snapshot.spec.packageRepos[].url` 和对应状态的 `commitID` 请求；**不做就绪判定、不发布同步任务**——镜像同步任务发布与新鲜度等待由 Snapshot Controller 在 Snapshot 解析期完成，本控制器直接复用其同步完成的本地镜像，接口见 A.2）。资源 GVR 常量统一由 `pkg/source` 维护，不在本控制器重复定义。

依赖与注入：

- `Controller` 持有 `BaseController`（队列/Worker）、`Client`（apiserver）、`GitServerClient`、`clock.Clock` 与配置；
- 构造时注入 `clock.Clock`（`k8s.io/utils/clock`）：生产用 `clock.RealClock{}`，测试用 `k8s.io/utils/clock/testing.FakeClock`；业务代码不得直接调用 `time.Now()` / `time.Since()`（见 8.1.2）；
- initializer 负责构造 `Client`、注册 `buildinfos` PollingSource handler 并创建 `BaseController`；

事件进入队列及 reconcile 的执行顺序分别见第 4 节、6.1。

### 2.3 PollingSource 装配语义

initializer 在 Source 启动前注册 buildinfos handler；manager 完成 Source 首次同步后启动 Worker。事件过滤及缓存失效规则见 4.2，reconcile 不读取 Source 内部快照。

### 2.4 PollingSource API 交互

使用全局 GET /apis/ebs/v1/buildinfos，注册两路分页轮询：业务源使用 `status.phase!=Completed,status.phase!=Failed,status.phase!=Aborted`，删除源使用 `metadata.deletionTimestamp!=null`。均仅请求 metadata，并将结果送入同一队列；终态对象有删除标记时仍调谐。分页与失败恢复复用公共 PollingSource。

### 2.5 与 Build Controller 的协作与跨组件契约 <a id="26-上游公共-api-与协作契约"></a><a id="十七上游契约"></a><a id="261-公共-api"></a><a id="171-公共-api"></a><a id="262-协作契约"></a><a id="172-协作契约"></a>

BuildInfo 与父 Build 同项目、同名；创建输入字段见 B.2。

**关键约定：**
- Build Controller 对 BuildInfo 的读取分为三步（终态收口 condition 优先于 specResults 判定）：
  1. 读 `BuildInfo.status.phase`：`Completed` 表示构建阶段流程终结（**不代表成功**）。
  2. 读 `BuildInfo.status.conditions`：`ReleaseUnavailable`、`RpmRepoUnavailable`、`SnapshotUnavailable` 为停止派发标记，按 5.5 收敛；`SpecDependsFillFailed` 的 `SpecifiedBuildSetEmpty` 仅用于 `single` 空集失败收口。`incremental` 与 `specified` 的包级解析失败只记录 PrepareFailed 条目及条目内诊断，不因种子失败或构建集为空直接失败收口。
  3. 读 `BuildInfo.status.specResults` 汇总包级 build/install 结果：启用发布的非 single 构建即使有失败 spec 也进入发布阶段，`BuildSucceed=False` 记录构建不完全成功；若发布 Ready，Build 仍可为 `Success/publish`，其失败 spec 供下一轮增量构建重试。`single` 或 `publish=false` 按 BuildSucceed 直接收口为 Success/Failed，stage 保持 build；未发布的非 single RpmRepo 仍独立完成过程仓收敛。增量构建集为空时按当前 Build Controller 的汇总契约处理；BuildInfo 只会在父 Build 进入 Prepared 后创建，此时种子已确认。
  - `Failed` → Build 直接进入 `Failed/build`，不等待 RpmRepo；`Pending` / `Processing` → Build 重新入队等待。
- `BuildPayloadInvalid=True` 先持久化并停止新 Job 派发；复用父 Build 中止时的 Job 扫描和尽力 `/abort` 机制，所有可见非终态 Job 均尝试发送中止请求后写 `BuildInfo.status.phase=Failed`，不等待 Job 实际进入终态，也不以中止成功作为前提。父 Build 读到 `Failed` 时写 `Failed/build`，不按 `specResults` 汇总、不进入发布；RpmRepo 读到 `Failed` 时停止后续过程仓与正式发布，按自身失败终局收口。具体配置错误只在 BuildInfo condition message 中暴露。
- 中止契约：Build `/abort` 同步写入 `Build.status.phase=Aborted`。BuildInfo Controller 在每轮前置守卫中发现该状态后停止新 Job 派发，按 Project 和 `ebs.io/build-name` 分页查询 Job，对非终态 Job 每轮最多发起 100 次中止请求（固定代码常量），逐个调用 `/abort`（携带所观察的 UID）；已终态 Job 保持原状，404 视为已删除。采用尽力中止：单个请求失败或结果未知时记录结构化日志并继续其余 Job，批次之间保持 BuildInfo 非终态并延迟 1 秒重新入队，每轮重新列出 Job；已尝试的 Job（名称和 UID）及失败摘要按 BuildInfo UID 保存在进程内，避免失败 Job 占满后续批次。重启后重新扫描，可能再次尝试失败 Job，依靠 `/abort` 的幂等语义恢复；对象删除、终态或缓存过期时清理进度。全部批次尝试结束后，把累计失败数量及最多三个示例写入 `JobAbortFailed=True/reason=JobAbortFailed` condition；列表读取失败也记录同一 condition。批次处理中不写 BuildInfo 状态；最终写 BuildInfo 为 `Aborted`，不等待失败 Job 或 Runner 实际停止，也不因这些失败继续调谐。BuildInfo 终态写入失败按通用写错误规则重试；进程 context 取消时结束当前尝试，留待恢复。该策略可能留下继续运行的 Job，由运维通过 Job `/abort` 单独处理；终态后的 BuildInfo 不承担后台补偿。父 Build 已物理删除及 Project Terminating 沿用直接终态规则；父 Build 正在删除时按下述删除协作契约停止生产，由 Build Controller 完成可靠清理，不能套用尽力中止后退出的规则。已经 Completed/Failed/Aborted 的 BuildInfo 不改业务终态，但其资源仍由 Build 删除流程回收。


公共字段以 [数据模型](data-models.md) 和 api/ebs/v1 为准；本 Controller 的访问矩阵与字段消费见附录 B，跨组件验收见第 11 节。

## 3. 强约束 <a id="三强约束"></a>

本章仅列不变量，完整规则在对应章节维护。

| 编号 | 不变量与规则位置 |
|------|------------------|
| G-01 | 禁止修改 Build；访问权限见 B.1。 |
| G-02 | BuildGraph 持久化先于缓存更新及基于该图的 Job 创建；与 BuildInfo 分别进行版本控制，见 B.9。 |
| G-03 | 派发计数与失败放宽按 6.4.2，不重复创建 Job。 |
| G-04 | Job 不跨 BuildInfo 共享，关联规则见 7.2.1。 |
| G-05 | 终态不再推进，事件与入口检查见 4.2/6.1。 |
| G-06 | 父 Build 中止或已物理删除时按 6.1 写 Aborted；删除中停止生产并由 Build Controller 清理，见 7.1 删除协作。 |
| G-07 | 不阻塞等待 Job，等待返回值见 6.5。 |
| G-08 | Job 创建须满足 B.3.1 标签契约。 |
| G-09 | 已选破环点不重选；初始选点及新环追加见 6.2.1/6.4.6。 |

## 4. 事件与本地索引 <a id="五事件与本地索引"></a>

### 4.1 队列键 <a id="51-队列键"></a>

工作队列键统一为：

```text
{namespace}/{name}
```

BuildInfo 与父 Build 同名、namespace 即 Project。UID 不编码在字符串键中；reconcile 入口经 `client.GetBuildInfo` 重新 GET 最新对象（6.1），写入前携带 resourceVersion 乐观锁（8.2.2），防止同名 BuildInfo 删除重建后旧周期更新新对象。

### 4.2 BuildInfo 事件（PollingSource） <a id="52-buildinfo-事件pollingsource"></a>

- `Add` / `Update`：先撤销 dcg 缓存 tombstone（若存在，见 4.4），再将服务端过滤后的对象入队；终态 `Completed` / `Failed` / `Aborted` 不在 List 结果中（G-05），worker GET 最新对象后仍检查 phase；不比较新旧 `resourceVersion`——PollingSource 每轮扫描都会产生 Update，同一 resourceVersion 的 Update 也必须入队，作为丢事件、慢速重试和外部依赖恢复后的 resync 兜底；工作队列负责合并同一 key。
- `Delete`：仅对 key 打 dcg 缓存 tombstone（宽限期后由 sweeper 清扫，见 4.4），不入队、不处理删除；过滤结果中消失不等于对象被物理删除，删除中的对象由 reconcile 入口 re-get 404 兜底（E-10）。

事件处理器只做类型检查、缓存 tombstone 管理和入队，零 apiserver I/O、不执行状态机。PollingSource 的全局 List 使用 `status.phase!=Completed,status.phase!=Failed,status.phase!=Aborted` 排除终态，并以 `includeFields=metadata` 获取入队所需字段；缺少 phase 的对象也会进入队列，但 worker GET 后会按当前 phase 跳过。终态转换导致对象离开过滤结果时产生的 Delete 只执行上述 tombstone 处理，不代表物理删除。

### 4.3 周期性重同步 <a id="53-周期性重同步"></a>

PollingSource 默认每 10s（`--poll-period`）轮询一次，作为丢事件、慢速重试与进程重启后的恢复兜底；等待类分支（发布确认未兑现、补边待数据源等）统一返回零值 + nil，依赖周期 OnUpdate 重驱动（4.2/4.3）。

### 4.4 缓存生命周期与失败计数 <a id="54-缓存生命周期与失败计数"></a>

缓存结构与读写策略分别见 B.9（DCG）、B.10（RPM 元数据）、B.11（specDepends 与 spec 文件）。本节定义它们共享的生命周期及两个失败计数器。

**DCG 获取顺序**：每轮需要图时先核对 BuildGraph 元数据；同 UID/resourceVersion 的内存命中直接复用，否则完整 GET 加载。仅满足首次建图条件的 NotFound 可以创建，具体边界见 B.9。加载时重算 cycleNodes、直读 bootstrapBreak 标记，不重选破环点。

**共享失效规则**：dcgDict、rpmMetaSources、specDependsCache 按 namespace/name 隔离。reconcile 观察到终态或 GET 404 时立即失效；OnDelete 仅记录 tombstone，在宽限期内 OnAdd/OnUpdate 撤销标记，超时由 sweeper 或事件惰性清扫。宽限期见 9.1.1，用于避免一次空列表引发缓存重建风暴。全局 specFileCache 仅按 LRU 淘汰，不随 BuildInfo 终态失效。

**失败计数器**：rpmRepoReadyFailures 与 snapshotReadyFailures 为 RWMutex 保护的 per-BuildInfo 内存 map；条目保存 ConsecutiveFails、LastReason、LastMessage，无 TTL、不落库。

| 计数器 | 递增检查点 | 本轮成功清零条件 | 适用范围 |
|--------|------------|------------------|----------|
| rpmRepoReadyFailures | 过程仓或 bootstrap 仓 XML 解析失败 | XML 就绪，或本轮遇到暂时缺失、查询失败、下载失败等非解析错误 | 仅记录连续解析失败；contentURL 空不计失败；single 配置了 prefer 时也适用 |
| snapshotReadyFailures | 当前 Snapshot GET 404/5xx/超时，覆盖 Pending 与 Processing | 当前 Snapshot GET 成功 | 本控制器不读取历史 Snapshot |

每轮至多递增一次，记录本轮首个解析失败检查点；阈值与默认值见 9.1.1，reason 见 E-29/E-30。RpmRepo 暂时缺失、网络错误、XML 下载失败持续等待，写 `RpmRepoRetrying=True` 而不因次数停止；无效 URL 或确定性 4xx 请求拒绝立即写停止标记。解析失败未达阈值时写 `RpmRepoRetrying`，连续达阈值时原子清除它并写 `RpmRepoUnavailable`，转入 5.5。标记确认写成功后清除计数；终态或删除时也清除，无 tombstone 宽限。停止标记尚未持久化时进程重启重新计数；已持久化时直接恢复 5.5，不恢复派发。

## 5. 状态机 <a id="六状态机"></a>

### 5.1 BuildInfo phase 状态机 <a id="61-buildinfo-phase-状态机"></a>

`BuildInfo.status.phase` 取值 `Pending` / `Processing` / `Completed` / `Failed` / `Aborted`（`Failed` 为配置校验失败终态，仅用于 E-31；`Aborted` 为中止终态，由 reconcile 阶段 parentAbortGuard 置入，见 G-06/E-03/E-20），本控制器推进：

```
              Build Controller 在 Prepared 阶段创建 BuildInfo
                              ↓
                        ┌─────────┐
                        │ Pending │  ← 初始态，待提交任务
                        └────┬────┘
                             │
                             │  构建 dcgDict、破环、提交 job
                             ▼
                       ┌────────────┐
                       │ Processing │
                       └────┬───────┘
                            │
                            │  按 labels["ebs.io/build-name"] list Job → 回写 BuildInfo.status.specResults
                            │  推进下游 → 创建 Job
                            │  所有 spec 条目达到终态（见 6.4）
                            ▼
                       ┌───────────┐
                       │ Completed │  ← 终态
                       └───────────┘

中止路径: 任意 phase 下，父 Build Aborted/不存在 → reconcile 阶段 parentAbortGuard 置 BuildInfo 为 Aborted 终态（保留对象）
级联路径: 任意 phase 下，Project Terminating → reconcile 阶段 parentAbortGuard 置 BuildInfo 为 Aborted 终态（保留对象）
init 确定性失败路径：仅 `single` 的 packages 为空或指定包全部跳过后构建集为空时，以 `SpecifiedBuildSetEmpty` 收口 `Completed`；`incremental` 与 `specified` 空集均正常完成（可保留包级降级条件）。
发布失败路径: release.phase=Failed → ReleaseUnavailable 停止标记 → 等待已有 Job 全部终态 → Completed（6.5/E-28）
确定性错误路径: RpmRepo 配置或权限错误立即停止；XML 连续解析失败达阈值 → RpmRepoUnavailable 停止标记 → 等待已有 Job 全部终态 → Completed（6.5/E-29）
快照不可用升级路径: 当前 Snapshot 连续查询失败达阈值 → SnapshotUnavailable 停止标记 → 等待已有 Job 全部终态 → Completed（6.5/E-30）
配置校验失败路径: `BuildInfo.spec.buildPayload` YAML 无法解析、顶层不是 map，或 `rpmbuild_script` 类型/名称无效 → BuildPayloadInvalid=True 停止派发 → 尽力中止已有 Job → Failed，不等待 Job 终态（E-31）
```

推进路径 `Pending → Processing → Completed` 单向，E-31 可由 `Pending` 或 `Processing` 收敛到 `Failed`，**禁止回退**；`Completed`、`Failed` 与 `Aborted` 均为终态，HandlerFuncs 不放行，不再入队（G-05）。

### 5.2 统一结果状态机 <a id="62-统一结果状态机"></a>

`status.specResults` 按 `仓库名/spec文件名` 保存条目；仓库级准备失败或尚未发现 spec 就停止派发时使用 `仓库名/`。
字段和枚举以 [数据模型](data-models.md#buildinfostatus) 为准。解析成功必须填写 specName；解析失败或解析前停止派发时允许为空，key 不迁移。

正常流程为 Prepared → Running → Succeeded / InstallFailed / BuildFailed。
准备失败写 PrepareFailed，架构不支持写 ArchUnsupported，下发前依赖缺失写 RpmDependsMissing，创建 Job 被明确拒绝写 BuildFailed。
可重试输入错误不写 PrepareFailed；重建进入 Running 时清除上一代诊断及 missingDeps。

### 5.3 安装检查结果语义 <a id="63-安装检查结果语义"></a>

InstallFailed 表示构建成功、安装检查失败，产物仍可上传和物化。
依赖推进中的“构建成功”同时包括 Succeeded、InstallFailed，两者都须满足发布确认、有效 required 和重建一致性门禁。
InstallFailed 的 missingDeps 用于动态补边；下一代结果覆盖旧状态，不保留独立的安装状态。

### 5.4 全部终态判定 <a id="64-全部终态判定"></a>

所有结果必须为终态；Succeeded 和 InstallFailed 还需达到有效 required（普通节点 1、环内节点 2，确定性构建失败上游可取消重建；single 为 1）。
PrepareFailed、BuildFailed、RpmDependsMissing、ArchUnsupported 不等待派发次数。创建任何 Job 前，先为已解析构建集持久化 Prepared 条目，
准备失败条目也必须保留，防止同仓库部分成功掩盖失败。BuildInfo Completed 表示调谐结束，不表示全部成功。
父 Build 按结果非空且全部 Succeeded 判断成功。Job 单独 Aborted 回填 BuildFailed；父 Build 中止走前置守卫。


<a id="65-停止派发后的异常收敛"></a>

### 5.5 停止派发后的异常收敛

E-28/E-29/E-30 统一采用：**停止派发 → 等待已有 Job 收敛 → Completed**。等待期间保留 Pending 或 Processing，由 PollingSource 继续驱动；`Completed` 只表示流程收敛，不保证包级成功。

E-31 不进入上述等待路径：前置校验失败后停止本轮新 Job 创建，先持久化 `BuildPayloadInvalid=True/reason=BuildPayloadParseFailed`，保留 Pending/Processing；写入确认前不得派发。随后按 parentAbortGuard 的同一 Job 列表与进度机制尽力中止已有 Job：按 Project 与 `ebs.io/build-name` 完整分页 List，跳过已终态 Job，对可见非终态 Job 调用携带所观察 UID 的 `/abort`，每轮最多尝试 100 个；404 视为已删除，单个中止失败或结果未知时记录日志并继续，其余批次延迟 1 秒重新入队。进程内按 BuildInfo UID 保留已尝试的 Job 名称/UID 和失败摘要；重启后重新扫描，可能重复尝试，依赖 `/abort` 幂等。List 失败时记录 `JobAbortFailed`，仍保留停止标记并重试扫描，不因一次不完整列表宣告尝试结束。全部可见 Job 均已尝试后，将失败数量与最多三个示例写入 `JobAbortFailed=True/reason=JobAbortFailed`（存在失败时），并写 `phase=Failed`；**不等待 Job 实际终态，也不以中止成功为条件**。Failed 写入失败按 8.2.2/8.2.3 确认与重试，成功后清理进度并停止调谐。已有 `specResults` 和 PrepareFailed 条目 保留，运行中或迟到的 Job 结果不再回填；可能残留仍在运行的 Job，由运维单独处理。父 Build Aborted、父 Build 删除与 Project Terminating 的前置守卫仍优先。RpmRepo 只停止观察到 Failed 之后的动作，已被 Artifact Manager 接受的操作不能回滚。以下 1～6 步仅适用于 E-28/E-29/E-30。

1. 触发时立即停止本轮所有新 Job 创建（含 bootstrap、重建），持久化对应 condition（ReleaseUnavailable / RpmRepoUnavailable / SnapshotUnavailable，status=True），保留原 phase。condition 是停止派发标记，保留首次触发 reason/message，不因依赖恢复而清除或恢复派发。写入按 8.2.2/8.2.3 分流，失败即结束本轮，禁止继续下发；确认写成功后才清除相关内存计数。E-31 的 condition message 也须经长度限制和清洗，不写入完整原始 payload。
2. 入口先排除不存在、删除中及终态对象，再执行 parentAbortGuard。发现停止标记后直接进入本路径，不再读取 Snapshot/RpmRepo，不解析 spec、建图或补边；重启按持久化标记恢复，不重新计数。
3. 按 ebs.io/build-name 完整分页 List 全部关联 Job，回填已有 spec 的最新 Job 状态。完成检查覆盖所有代际及构建集外的关联 Job，不只检查最新 Job；任一页失败不得使用部分结果或写 Completed，按 6.5 重试。
4. 任一 Job 为 Pending/Running 或未知、空 phase 时继续等待。已创建 Job 全部终态后，将所有未完成条目置 `BuildFailed`，message 简述“dispatch stopped; see BuildInfo conditions”，具体停止原因仅保留在 BuildInfo Conditions 中；再写 Completed，已有终态及其诊断保留。尚在 Pending 或没有已解析条目时，为尚未记录的仓库补 `BuildFailed`（key=`仓库名/`、specName 为空、dispatchCount=0，使用相同的简短 message）：single/指定范围取 Build.spec.packages，其余读取 Snapshot 的 `metadata,spec.packageRepos.name`，不使用实时 Project；读取失败保留停止标记并重试。未决创建的迟到窗口见 5.5.1。
5. 不中止或删除已有 Job，不等待物化/sourceJobNames，不要求环内重建次数；未派发 spec 写 BuildFailed 并记录停止原因，不伪造失败 Job。Completed 保留停止原因；父 Build 和 RpmRepo 按原契约处理。
6. 等待期间仅有状态变化才 PUT，返回零值 + nil 等下一轮；不设等待超时，不将运行中的 Job 当作已完成。Completed 写入成功（含 Unknown 确认成功）后才清理缓存；写失败保留停止标记，下轮重新 List 判断。父 Build 中止或已物理删除、Project Terminating 仍按原规则写 Aborted；父 Build 删除中优先执行第 3 节删除协作。

#### 5.5.1 批量创建确认与重启恢复 <a id="651-批量创建确认与重启恢复"></a>

派发使用确定性 Job 名称。每轮最多发起 20 次 CreateJob；已确认创建的 Job 在本轮内存态中立即更新 `dispatchCount` 与 build 状态，供后续门禁判断。不在每次 CREATE 前写父对象；整批结束后统一写入一次确认。本轮中途如需写入其他状态，该次写入合并已创建 Job 的确认。写入失败或进程崩溃时，下轮完整 List Job，按身份与代次回填；同名创建返回 409 时 GET 核验，Unknown 时 GET 命中则确认、404 则返回可重试错误，下轮按原确定性名称和代次重试。E-28/E-29/E-30 停止派发后仍通过完整 Job List 等待已有 Job 终态；E-31 仅扫描并尽力中止，不等待终态。

创建请求结果未知时，404 不能证明原请求最终失败。停止派发后只处理当前可见 Job，不补发创建请求；迟到创建的残留风险见第 3 节删除协作。

## 6. Reconcile 流程 <a id="七reconcile-流程"></a>

### 6.1 主流程 <a id="71-主流程"></a>

```
BuildInfoController:
    │
    ├─ PollingSource: 周期 list 全量 BuildInfo → diff 分发 OnAdd/OnUpdate/OnDelete
    │
    ├─ HandlerFuncs（纯内存，零 apiserver I/O）:
    │     ├─ OnAdd/OnUpdate 先撤销 dcg 缓存 tombstone（若存在），再按 phase 过滤入队 phase ∈ {Pending, Processing}
    │     │     → Enqueue(key)
    │     └─ OnDelete: dcg 缓存打 tombstone（宽限期后清扫，见 5.4）
    │
    └─ reconcile(ctx, key)（BaseController sync）:
          │
          ├─ client.GetBuildInfo 重新 get 最新 BuildInfo（回写前取最新版本, 乐观锁基础）:
          │     └─ 404（已被外部删除）→ 记录日志 + 失效 dcgDict 缓存，返回 nil 静默退出 (E-10)
          │
          ├─ BuildInfo 删除中 → 执行7.1 的 finalizer 清理
          ├─ 已 Completed/Failed/Aborted → 返回 nil
          │
          ├─ parentAbortGuard 前置守卫:
          │     ├─ client.GetProject（BuildInfo.metadata.namespace）:
          │     │     ├─ 查询失败（5xx）→ 返回 error 退避重试；不存在（404）→ 记录日志，返回 nil（404 不触发置终态，E-21）
          │     │     └─ Project = Terminating            → 置 Aborted 终态 + 失效 dcgDict 缓存（Project 级联回收, E-20）
          │     ├─ client.GetBuild（BuildInfo.metadata.name，与父 Build 同名）:
          │     │     ├─ 父 Build 查询失败（apiserver 错误）→ 返回 error 退避重试
          │     │     ├─ 父 Build 不存在（404，已删除）      → 视同中止，置 Aborted 终态 + 失效 dcgDict 缓存 (E-03)
          │     │     ├─ 父 Build 删除中                    → 停止生产，等待 BuildInfo 删除标记（7.1）
          │     │     ├─ 父 Build = Aborted        → 尽力中止已下发 Job，记录失败后置 Aborted 终态 + 失效 dcgDict 缓存 (G-06)
          │     │     └─ 父 Build 正常                      → 继续
          │
          ├─ 已有 BuildPayloadInvalid condition → 尽力中止已有 Job，尝试结束后写 Failed，不等待 Job 终态
          ├─ 已有其他停止派发 condition → 按 6.5 仅 List/回填已有 Job，全部终态后 Completed
          ├─ 校验已固化的 buildPayload（YAML、顶层结构、rpmbuild_script 类型与名称）:
          │     └─ 确定性错误 → 写 BuildPayloadInvalid=True/reason=BuildPayloadParseFailed，停止派发并尽力中止已有 Job，再写 Failed（E-31）
          │
          ├─ releaseFailedGuard 发布失败守卫（parentAbortGuard 之后、phase 分派之前，每轮执行；
          │     `single` 豁免——single 不创建 RpmRepo，不参与过程仓物化或正式发布，
          │     见 7.2.3；buildType 复用 parentAbortGuard 同轮持有的父 Build
          │     对象，无额外查询）:
          │     client.GetRpmRepo（与 Build 同名，结果为本轮持有对象，供 init 步骤 0
          │     扩散反查/步骤 2、advance 步骤 2.2 复用，不重复 GET，见 15.4）:
          │     ├─ 查询失败（网络/超时/5xx/429）→ RpmRepoRetrying=True，
          │     │     返回 error 退避重试，不计解析失败次数
          │     ├─ 查询确定性拒绝（400/401/403/422 等）→ RpmRepoUnavailable=True
          │     │     （reason=RpmRepoQueryRejected），按 E-29 收口终态
          │     ├─ 不存在（404）→ RpmRepoRetrying=True，并记录日志，
          │     │     本轮不持有 RpmRepo、**流程继续**（非整轮返回——区别于 5xx 的
          │     │     error 整轮退出），各消费点按"未持有"分支处理（首次建图不进行、
          │     │     RpmRepo 层反查为空、依赖裁决待定跳过、install 补边
          │     │     不补，各消费点明细见 E-16），等待下一轮
          │     └─ status.release.phase = Failed → 持久化 ReleaseUnavailable=True
          │           （reason=RpmRepoReleaseFailed），停止派发并转入 6.5；
          │           全部已有 Job 终态后才 Completed（E-28）
          │
          ├─ RpmRepo 确定性错误或连续 XML 解析失败（E-29）:
          │     配置/权限错误立即停止；解析失败每轮至多计一次，连续达阈值
          │     清除 RpmRepoRetrying 并持久化 RpmRepoUnavailable=True，转入 6.5；
          │     暂时缺失、查询/下载失败写 RpmRepoRetrying，不停止并清零解析失败计数；
          │     仓库及所需元数据恢复后清除 RpmRepoRetrying
          │
          ├─ 判断 BuildInfo.status.phase:
          │   ├─ "Pending"     → initBuildInfo()   (组装 specDepends（per-BuildInfo 缓存 + specFileCache/git-server 补源，15.11）、判定构建集、构建 dcgDict、破环、提交任务；single 走直通路径：指定包仓库集直组装 + 全量直接下发（无下发顺序），不建图不破环，见 7.2.3)
          │   ├─ "Processing"  → advanceBuildInfo() (回写 BuildInfo.status.specResults + 推进下游 + 完成检查)
          │   ├─ "Completed"   → 返回 nil (终态, 防御性检查 G-05, 失效 dcgDict 缓存)
          │   ├─ "Failed"      → 返回 nil (配置失败终态, 防御性检查 G-05, 失效 dcgDict 缓存)
          │   ├─ "Aborted"     → 返回 nil (中止终态, 防御性检查, 失效 dcgDict 缓存)
          │   └─ else (未知 phase) → 返回 nil (记录 error 日志)
          │
          ▼
ebs-apiserver (REST API)
```

> **错误返回约定**：业务 `Sync` 返回 `(ReconcileResult, error)`。「零值 `ReconcileResult{}` + `nil`（= 等下一轮）」「`error`（快速退避，达 `maxRetries` 转慢速退避）」「`controller.NewPermanentError(err)`（不重试、不屏蔽 key）」的语义与"保持 Pending / 等下一轮"落地规则，以 6.5 引言为唯一权威；流程图中的"返回 nil"即零值 `ReconcileResult{}` 的简写。写入冲突与写入结果未知的处理分别见 8.2.2/8.2.3。

### 6.2 初始化详细流程（Pending → Processing） <a id="72-初始化详细流程pending--processing"></a>

本节只定义执行顺序；各步骤失败按 6.5 返回，写入按 8.2.2/8.2.3 处理。single 的差异以 6.2.3 为准。

0. **组装与构建集判定**：读取当前 Snapshot 和父 Build 已固化的 `spec.packages`，按 6.2.2 判定构建集；不查询历史 Build、BuildInfo 或 Snapshot。specDepends 补源和缓存见 B.11。当前 Snapshot 查询失败计数见 4.4/E-30；触发停止条件立即转 5.5。瞬态补源失败不进入后续步骤；确定性失败按 E-23/E-24 分流。
1. **读取既有 Job**：按 build-name 完整 List，供首次建图判定及后续回填共用。List 失败结束本轮。
1.5. **确定目标架构**：复用 parentAbortGuard 持有的 Build；arch 为空时的防御行为见 E-19。
2. **取得并持久化 DCG**：按 B.9 核对或创建 BuildGraph；首次建图要求本轮持有 RpmRepo 且所需元数据就绪。建边算法见 C.1、选点见 6.2.1。构图异常记录 DcgBuildFailed 并等待；持久化失败不更新缓存、不创建 Job。获取成功清除 DcgBuildFailed；图对象不可用按 B.9 记录 BuildGraphUnavailable。single 跳过此步。
3. **预建、回填并派发无上游 spec**：DCG 落盘后按图节点确定构建集；先持久化 Prepared 条目，再按 Job 的 payload 来源 key 回填，不覆盖已确认状态和派发计数。写入失败不派发。对无上游候选执行架构、依赖和资源校验后派发，每轮最多 20 次 CreateJob 请求，使用 BuildInfo.spec.image。
4. **派发 bootstrap**：按 6.2.1 的破环点和 6.4.5 第 3 条门禁执行首次下发；已下发的不重复 bootstrap。破环异常记录 DcgBuildFailed 并等待。
5. **完成初始化**：构建集为空且未被步骤 0 的确定性失败分支截获时，直接 Completed。构建集非空时，只有步骤 3、4 的派发遍历完成后才置 Processing；未派发条目已在步骤 3 预建，作为 5.4 完成判定的遍历基准。
6. **写入**：仅实际状态变化才 PUT（见 6.3 回写约定），成功后由后续 Processing 调谐推进。

每轮 reconcile 最多发起 20 次 `CreateJob` 请求，Pending、Processing 和 single 派发路径共用该预算。预算耗尽后遇到下一个待派发 spec，返回 `ReconcileResult{Requeue: true}` 立即重入；本轮不得提前执行 Pending → Processing 的阶段切换或 Processing 的完成判定。已确认派发批量写入 status；创建结果确认与重入规则见 5.5.1，下一轮从最新对象继续。

#### 6.2.1 破环算法设计 <a id="721-破环算法设计"></a>

`Cache.dcgDict` 是 BuildInfo Controller 进程内缓存的 spec 依赖关系图，Go 实现为 `pkg/controllers/buildinfo/` 内 `DcgDict` 类型（普通 struct + 方法，非接口）；建图结果持久化至 `BuildGraph.status.nodes`（G-02），进程内缓存仅为加速层。获取、首次建图和重启加载规则见 B.9。

节点字段见 B.9；入度按 len(InDep) + len(InstallInDep) 计算，无独立 inDegree 字段。

**环检测（SCC 环组，不枚举初等环）**：Kosaraju 分解强连通分量（SCC），"依赖环组" = SCC。含环判定：SCC 节点数 > 1，或单节点存在自环（`outDep` 含自身）。环内节点集合 `cycleNodes` = **原图** SCC>1 全体成员 ∪ 自环节点——一次 SCC 计算即得，数学上恰等于"在任一初等环上的节点集"，无需枚举任何初等环。

**破环节点选择（迭代剥离，一点破多环）**：
1. 循环执行直到全 SCC 节点全部处理：Kahn 拓扑推进（仅计 SCC 内边）至**僵局**——队列空且仍有未处理节点，即残余未处理节点均处于环上——在未处理节点中选 **`outDep`（下游列表）最大**的节点，并列时取 **spec 名字典序最大** 者为破环点，标记处理后继续推进（仅簿记选点计算，真实 dcgDict 不动）；
2. 终止条件 = 剥离后图无环 ⟹ 任一初等环必有 ≥1 个节点被选为破环点（否则该环仍在、剥离不终止），"无一环漏破"由终止条件保证、不依赖环枚举；
3. 移除一个节点即同时杀死所有经过它的环——落在多个交叉环上的同一点一次选定即同时解开这些环（贪心覆盖语义，无需环清单）；
4. 剥离全过程选出的破环点（去重）构成 `GetBootstrapBreaks()`；SCC 处理顺序按各 SCC 最小节点名字典序、选点并列规则固定（`outDep` 最大 → spec 名字典序最大），保证跨进程确定性；
5. 复杂度多项式：增量 Kahn 每条边恰在其源节点处理/移除时递减一次，单 SCC 一次处理总复杂度 **O(V+E)**（与破环点数无关），无初等环枚举的指数风险、无预算上限与回退分支。

选点不删除实际依赖边；首次 bootstrap、二次重建和失败放宽规则见 6.4.2，派发门禁见 6.4.5。

#### 6.2.2 specDepends 全量组装与构建集判定（步骤 0） <a id="722-specdepends-全量组装与构建集判定步骤-0"></a>

specDepends 的组装与缓存见 B.11；构建集只在 Pending 阶段判定，分为全量解析和构建集筛选两阶段：

- **阶段一：specDepends 全量组装**——per-BuildInfo 缓存（B.11）命中且 phase=Processing → 直接复用全量视图（本轮不下载不解析）；Pending 重入 / miss（首次组装 / 进程重启后）→ 遍历当前 Snapshot `packageRepoStatuses`（构建门禁为 build 级判断、恒通过无 repo 级过滤，见下文），逐仓经 git-server 下载解析补源（spec 文件内容经全局 `Cache.specFileCache` 去重：命中不下载，miss 经 git show 下载写入 LRU，B.11），按下述 `unparsable_spec` 规则覆盖依赖后写回全量视图缓存，得到**当前 Snapshot 全部包仓库的 spec 依赖全集**（纯内存视图，不落库；`full`/`incremental`/`specified` 适用；`single` 直通组装 `packages` 全部指定包仓库条目，即构建集语义；指定包仓库集直组装见 6.2.3）。
- **阶段二：构建集判定**——按构建类型的"构建选 spec 规则"从本轮组装的全量 specDepends 中筛选需要构建的 spec 集合（**构建集**）。构建集为派生概念：内存中按确定性规则重算、不落库，DCG（BuildGraph.status.nodes）仅覆盖已解析构建集；`status.specResults` 还包含准备失败条目；步骤 2 建图与步骤 3 下发的输入均为构建集筛选后的 specDepends 条目。

**`unparsable_spec` 规则**：`BuildInfo.spec.buildPayload.unparsable_spec` 是 spec 名列表，按 `specDepends` 的 map key 精确匹配（区分大小写），不按 `repoName` 匹配。每次重新组装时，先正常下载和解析所有 spec、按 specName 合并，再对命中的条目将内存视图中的 `BuildRequires` 置为空 map，最后写入 per-BuildInfo 缓存；全局 specFileCache 只保存原始文件，不受覆盖影响。Processing 缓存命中直接复用已覆盖的视图；重启后按已固化的 BuildInfo payload 重组装，得到相同结果。列表缺失或为空时不覆盖；键值不是列表时记录 warning 且整体不生效；列表中的非字符串项记录 warning 并忽略，其余有效项仍参与匹配；列表中不存在的 spec 名无效果。

该覆盖只取消命中 spec 的构建依赖边、`buildRequires` 下游反查和派发前的构建依赖可用性校验；`requires`/安装依赖、其他解析字段、spec 解析失败与实际 rpmbuild 的依赖检查均保持原规则。它不跳过 spec 解析，也不保证缺少构建依赖时 Job 能构建成功。`single` 已跳过建图和依赖门禁，配置对其派发结果无额外影响。该键仅供 BuildInfo Controller 使用，不透传到 Job payload；Project 后续修改不影响已创建 BuildInfo。

**增量输入边界**：Build Controller 在 Snapshot Active 后，使用 `Build.status.baseBuildRef` 指向的最近一次成功发布 Build 计算变更仓库和上轮失败 spec 所属仓库，并将去重结果固化到本轮 `Build.spec.packages`，进入 Prepared 后才创建 BuildInfo。BuildInfo Controller 不再选择历史轮次、不比较历史 commit、不读取历史 BuildInfo。`incremental` 即使 `packages=[]` 也可表示合法的无种子结果；BuildInfo 只消费已进入 Prepared 的父 Build 输入。详细基准与写入规则见 [build-controller.md](controller-manager~build-controller.md) 6.2。

**失败仓库归属**：准备失败按真实来源 key 持久化。Build Controller 从非 Succeeded 的终态结果 key 提取仓库名、去重排序，作为下一轮增量种子；不从 condition message 或 Job label 反推。最终恢复成功的条目不再计为失败。

**specDepends 全量组装（per-BuildInfo 缓存查找 + specFileCache/git-server 补源 + 写回）**：先以 `<namespace>/<buildinfo.name>` 查 per-BuildInfo 缓存（B.11）：命中且 phase=Processing → 直接复用全量视图（本轮不下载不解析）；Pending 重入 / miss（首次组装 / 进程重启后丢失）→ 遍历当前 Snapshot 的每个包仓库 R（以 `packageRepoStatuses` 键集合为枚举基准——构建门禁为 build 级判断、恒通过无 repo 级过滤，见下文）：

- 经 git-server 按当前 `Snapshot.spec.packageRepos[R].url` 与 `status.packageRepoStatuses[R].commitID` 下载解析该仓库全部 `*.spec`（机制见下文「spec 下载解析」，spec 文件内容经全局 specFileCache 去重；条目就绪不变式（「解析中」不出现，防御性观察到 → 视同瞬态失败保持 Pending 重试）与确定性失败分流见 E-24）；
- 已从当前 Snapshot 删除的仓库天然不在组装结果中（以当前 Snapshot 枚举为基准，无需显式移除）。

本轮全部仓库处理完成（无瞬态失败）→ 全量视图按上述 `unparsable_spec` 规则覆盖后写入 per-BuildInfo 缓存；存在瞬态失败仓库 → 本轮组装不完整、保持 Pending 返回（不推进构建集判定），下轮 Pending 重入重新组装（已成功 spec 文件的原始内容经 specFileCache 全局命中，不重复下载；重组装开销仅为本地解析）。组装结果 = 当前 Snapshot 全部包仓库的 spec 条目全集（不落库、无 PUT spec）。幂等：Processing 缓存命中不重复下载解析、Pending 重组装经 specFileCache 不重复下载；同 url+commit 解析结果确定（B.11）。

**按构建类型的构建选 spec 规则与构建集**：

| buildType | 构建集种子 | 直接下游选择 | 构建集 |
|-----------|-----------|----------|--------|
| `full` | 全量 specDepends（全集） | 无（构建集即全集） | 全部 spec |
| `incremental` | 父 Build 已固化的 `spec.packages` 所列仓库中的全部已解析 spec；变更仓库和上轮失败仓库由 Build Controller 计算，不在本控制器重算 | 仅查找种子的直接下游 | 种子 ∪ 直接依赖种子的 spec，不递归扩散 |
| `specified` | `Build.spec.packages` 指定仓库中的全部已解析 spec | 仅查找种子的直接下游 | 与 `incremental` 使用同一筛选逻辑；空构建集正常完成 |
| `single` | `Build.spec.packages` 所列**全部**包仓库的 `*.spec`（不走全量组装流程，specDepends 即构建集） | 无 | 只构建指定包，其他包不关注；无扩散、无下发顺序——init 一次性全量直发（直通路径：不建图、门禁全免，见 6.2.3） |

（`single` 之外的类型：种子仓库在全量组装阶段处理；`incremental` 的种子仓库已由 Build Controller 固化。）

`incremental` 与 `specified` 的构建集为空时，均直接写入 `Completed`；保留已有的包级降级条件和 PrepareFailed 条目。

**增量诱因边界**：commit 变化、新增仓库和上轮失败 spec 所属仓库均由 Build Controller 合并为 `Build.spec.packages`；本控制器只把这些仓库在本轮组装出的 spec 作为种子。已删除仓库不进入本轮组装。安装期依赖变化仍由下文的 RpmRepo `requires` 反查扩散覆盖；不额外比较外部 bootstrapRepos。

**spec 下载解析**：以当前 Snapshot 的 `packageRepoStatuses` 定位仓库版本；条目未就绪或请求瞬态失败时保持 Pending。条目不可重试失败、git 内容缺失或 spec 解析失败时，`incremental` 与 `specified` 均按仓库/spec 降级，记录 PrepareFailed 条目；`single` 仍按 6.2.3 的空集规则收口。

**git-server 读取**：BuildInfo 不发布同步任务，使用 Snapshot 中对应仓库的原始 `url` 和已固化的 `commitID` 读取；瞬态失败等待下轮重试，确定性失败按 E-23 记录并跳过受影响 spec 或仓库。

1. **枚举 spec 文件**：`ExecCommand(originURL, "git-ls-tree --name-only <commitID>")`，按行过滤 `*.spec` 后缀路径（**仅枚举仓库根目录直接条目，不递归子目录**——子目录 spec 不枚举不解析；根目录内文件名唯一，specFileCache 第二层 basename key 无碰撞，B.11.2；根目录可含多个 spec 文件，全部解析）。
2. **读取 spec 内容**：逐路径以 `commitID` + 路径 basename（含 `.spec`，即 `specFileName`）查全局 `Cache.specFileCache`（B.11，两层 key）：命中 → 直接取缓存的文件原始内容（不发起 git-server 请求）；miss → `ExecCommand(originURL, "git-show <commitID>:<path>")` 下载，下载成功即写入 specFileCache（LRU；写入与解析成败解耦——内容按 commit 定位且确定，解析失败的 spec 其内容对同 commit 的后续访问仍有效），内容按 C.3 规则解析为 `SpecDepend`。单仓库内的 spec 串行解析；单个 BuildInfo 最多并行处理 20 个仓库，结果按仓库及文件名字典序合并，保持同名 spec 的覆盖顺序确定。所有 BuildInfo 调谐合计最多同时运行 20 个 `rpmspec` 子进程。

单个 spec 下载/解析的确定性失败按 spec 粒度跳过，不影响同仓库其余 spec；仓库级读取失败跳过该仓库。`incremental`、`specified` 与 `single` 的包级错误分类一致，唯 `single` 构建集最终为空时执行 6.2.3 的失败收口。

**直接下游选择（incremental / specified，种子就绪后单次反查，纯内存计算）**：

反查数据源为本轮组装的全量 specDepends 与本轮 RpmRepo；无继承过程仓时 RpmRepo 层无可解析 XML，安装期反查为空，但仍须执行基于 spec `buildRequires` 的直接下游选择：

- 本轮 RpmRepo：与 Build 同名（`RpmRepo.metadata.name = Build.metadata.name`，data-models.md 一对一约定），复用 6.1 前置守卫持有的本轮对象（守卫 404 → 本轮未持有，安装期反查数据源为空，E-16）；RpmMeta 消费经 **RpmMetaSources RpmRepo 层**（`status.repository.contentURL` 对应仓库 XML 的解析产物，B.10——增量轮 contentURL 创建即指向继承版本、随本轮物化批次版本提升更新）：rpm → provides / requires / specName（specName 由 XML `sourcerpm` 派生，B.10）；**specName ∈ 本轮全量 specDepends = 本工程产出包**——本工程/上游继承判定依据（bootstrap 层为外部上游包，不参与反查，B.10）

```text
buildSet = 构建集种子（Build.spec.packages 所列仓库在本轮全量 specDepends 中对应的 spec）
P        = { 种子 spec 名、种子 spec.provides、RpmMetaSources RpmRepo 层中属于种子的 rpm.provides 键 }
direct   = { spec : spec ∈ 本轮全量 specDepends（候选池）且 spec ∉ buildSet
               且 buildRequires(spec) 键集合 ∩ P ≠ ∅ }                     # 反向构建期依赖
         ∪ { rpm.specName : rpm ∈ RpmMetaSources RpmRepo 层
               且 rpm.specName ∈ 本轮全量 specDepends                       # 仅本工程产出 spec
               且 rpm.requires 键集合 ∩ P ≠ ∅ }                           # 反向安装期依赖
buildSet = buildSet ∪ direct                                                # 不以 direct 的 provides 再次反查
# 本阶段产出：buildSet = 构建集（specDepends 条目的子集）；条目直接取自本轮全量 specDepends
```

要点：

- **只选直接下游**：`P` 只包含原始种子的能力；反查命中的 spec 不再成为新种子。若 A 是种子、B 依赖 A、C 仅依赖 B，本轮只选 A 和 B；若 B 本身也是种子，则 C 也会入选。
- **键集合交集，不做版本约束过滤**：扩散是粗粒度召回（宁多勿漏——多召回的包仅多一次不必要的重建）；精细的版本感知反查在建边阶段进行（6.4.1），两者职责分离。
- 种子能力来自本轮已解析的 spec 名及显式 provides，并补充 RpmMetaSources RpmRepo 层（含继承版本，B.10）中属于种子的 RPM provides；构建期反查使用本轮 specDepends，安装期反查仅使用 RpmRepo 层。单次反查不产生 apiserver/git-server I/O。
- **buildRequires 反查候选池为本轮全量 specDepends**（不再是历史落库形态下的上一轮 BuildInfo.specDepends）：上一轮为增量构建时原候选池可能不全、未入池的包无法被反查发现的缺陷**由全量组装后全集候选池天然修复**；requires 反查候选仍限 RpmMetaSources RpmRepo 层本工程产出的 rpm 条目（specName 有 rpm 条目即基准轮次实际构建产出或本轮已合并产物）。
- **requires 扫描候选限定本工程产出 spec**：rpm 的 `specName ∈ 本轮全量 specDepends`（本轮 specDepends 即本工程产出全集）才可因依赖命中被选入本工程构建集——上游继承包不因依赖命中被选入（其更新由上游 repo 直接提供、经 bootstrapRepos 注入构建环境），避免把上游包误当本工程下游重建。
- 新增种子包即使在 RpmRepo 层尚无产物，仍以 spec 名和显式 provides 进行构建期直接反查；安装期反查依赖已有 RpmRepo 元数据。
- `full` 与 `single` 不做扩散；所有类型均不由本控制器查询历史基准轮次。`incremental` 种子为空时扩散结果为空，构建集可为空。spec 下载/解析失败的处理见 E-23。
- 本节及全文「本轮全量 specDepends / 本轮组装的 specDepends」均指本轮调谐持有的 BuildInfo 级 specDepends 视图（per-BuildInfo 内存缓存 `Cache.specDependsCache`，B.11——Processing 命中轮直接复用；Pending 重入 / miss 轮组装写入并覆盖写回），非落库字段。

#### 6.2.3 单包构建（single） <a id="723-单包构建single"></a>

`single` 类型走**直通路径**：specDepends 仅组装 `Build.spec.packages` 所列**全部**指定包仓库的条目，跳过建图与全部下发门禁；先持久化构建集全部 `specResults` 条目，再按每轮最多 20 次 `CreateJob` 请求分轮直接下发。各 spec 之间无构建排序、无上下游等待。本节为 `single` 的语义总纲；其余章节通用流程对 `single` 的豁免均以本节为准。

**1. specDepends 指定包仓库集直组装（步骤 0）**：

- 仅定位 `Build.spec.packages` 各包（即包仓库名）对应的当前 Snapshot `packageRepoStatuses` 条目，以 `<namespace>/<buildinfo.name>` 查 per-BuildInfo specDepends 缓存：命中且 phase=Processing → 直接复用；Pending 重入 / miss 经 git-server 按各包在 `Snapshot.spec.packageRepos` 中的原始 `url` 和状态条目的 `commitID` 下载解析**全部指定包仓库**的 `*.spec`（spec 文件内容经全局 specFileCache 去重，下载完成后全量视图覆盖写回 per-BuildInfo 缓存，B.11；下载解析机制与条目就绪不变式同 6.2.2/E-23/E-24：任一条目不存在或仍解析中 → 条目就绪不变式下不出现（防御性观察到 → 视同瞬态失败：本轮跳过该仓库、保持 Pending 重试，6.2.2）；**指定包不在当前 Snapshot `spec.packageRepos`**（拼写错误/已删除，snapshot 层面确定性不存在——区别于在 packageRepos 但 statuses 无条目的瞬态等待）→ 按包**确定性**跳过该仓库（不进组装结果，记 condition `SpecCommitMissing`，message 注明"不在 packageRepos"）；**单个**包条目不可重试失败（E-24）→ 按包降级跳过该仓库（不进组装结果，记 condition `SpecCommitMissing`，语义同 `full`/`incremental` 降级分支）；**单个** spec 下载/解析确定性失败（E-23）→ 按 spec 粒度跳过（不影响同仓库其余 spec 与其他仓库，仅在对应 SpecResult 写诊断 message）；仓库就绪但无 `*.spec` → 记录 `repo/` 的 PrepareFailed 条目和条目内诊断；跳过后构建集为空 → init 确定性失败收口（见第 5 条））；
- 不遍历其余仓库、构建门禁为 build 级判断且恒通过（6.2.2），无 repo 级门禁概念，`single` 与其余类型一致；
- `packages` 为空 → init 确定性失败收口（写 condition `SpecDependsFillFailed`，reason=`SpecifiedBuildSetEmpty` + 直接置 `Completed` 终态，数据异常，specResults 保持空——父 Build 由 Build Controller 汇总规则收口 Failed）；
- 组装结果即构建集（无扩散），BuildInfo 级内存视图不落库（无 PUT spec）；single 与非 single 均遵循 B.11 的输入、环境和缓存有效性边界，不能只凭 url+commit 假定任意宏展开结果不变。

**2. 直通下发（跳过中间步骤与全部门禁依赖）**：

- **跳过步骤 2（dcg 建图）**：不创建或读取 BuildGraph，不检查 RpmRepo 就绪、不执行 6.1 发布失败守卫。single 不创建也不读取当前或历史 RpmRepo；RPM 仓库输入按第 3 条从稳定 release 与 bootstrapRepos 取得。
- **跳过步骤 4（破环）**：无图无环；
- **步骤 3 预建全部 specResults 条目后直接创建 Job**（无入度概念、无上游语义；仍遵守每轮 20 次创建请求的上限）：
  - **跳过的门禁**（不校验任何门禁依赖）：构建依赖统一存在性裁决（6.4.1 条件 2，含 RpmRepo 查询——守卫豁免，6.1）、发布确认门禁（6.4.5 第 2 条）、重建一致性门禁（6.4.5 第 1 条）、上游终态检查；
  - **保留的确定性校验**（非门禁依赖）：E-19 架构白名单（exclusiveArch 不含目标架构 → spec 标 `ArchUnsupported` 不下发）；**E-27 资源配置错误为暂停语义**（读取失败 → 本轮不创建 Job 等待配置恢复，不标 Failed）；
  - Job 字段填充照常按 B.3；payload `repo` 注入按本节第 3 条；配置了 `prefer` 时仍按 B.3.1 逐 Job 计算，不因此启用建图或依赖门禁；
  - `ss.DispatchCount += 1`、`ss.Build.Status = Running` 照常。

**3. Job payload `repo` 注入（稳定正式仓 + bootstrapRepos）**：

- single 不读取当前/历史 RpmRepo、历史 Build 或 baseBuildRef。首次需要派发新 Job 时，使用本轮 Project 的 `ebs.io/artifacts`（缺省 default），与父 Build 的 Project、Arch 组成目标；实例选择与本批 Job 的上传 annotation 一致。
- 构造逻辑入口 `artifact://{instance}/repositories/{project}/{arch}/`，路径段逐项安全编码，保留末尾斜线。从本轮 `Config/services` 快照读取 `artifactManagers[instance].internalURL`，拼接管理面 HTTP(S) 地址并 GET 稳定入口的 `repodata/repomd.xml`。不遍历发布历史、不解析目录页。
- 确认接口、错误码与响应校验见 Artifact Manager 9.3「稳定入口的发布可用性确认」。200 且 repomd.xml 有效才注入稳定仓，priority=10；仅 `404 + code=ReleaseNotPublished` 表示当前没有已激活发布，此时省略稳定仓。普通 404、ReleaseNotFound、网络/超时、429/5xx 或已发布仓缺文件均不是“尚未发布”，本轮暂停新派发并重试，先回填已有 Job；认证/参数/配置错误返回 PermanentError，不能静默降级或标包失败。完整分类见 E-32。
- 按声明顺序追加 `BuildInfo.spec.bootstrapRepos[].url` 经目标架构展开的 URL，priority=99。稳定入口已含目标架构，不再追加架构。尚未发布时只使用 bootstrapRepos；single 不回退到 buildPayload.repo。最终没有任何 URL 时写入 `RpmRepoUnavailable=True`（reason=`BootstrapRepoRequired`），停止派发并按 5.5 收敛：没有已下发 Job 时直接完成，否则等待已有 Job 终态；未完成条目标为 `BuildFailed`，BuildInfo 置 `Completed`，父 Build 汇总为 `Failed`。停止标记持久化后不因仓库恢复重新派发。
- 每轮首次需要创建 Job 时执行一次实例配置读取与发布确认，结果供本轮最多 20 次创建共用；不跨 reconcile 缓存“尚未发布”。仅确认既有 Job、结果回填或收敛时不发送发布确认请求。已创建 Job 保持原 payload，后续批次重新确认；创建重试沿用确定性名称。
- 只确认发布入口，不扫描全部 RPM。HTTP 使用公共 `--artifact-manager-timeout`（默认 30s）与本轮 context；repomd.xml 上限 1 MiB，错误正文上限 64 KiB。拒绝跨源重定向；缺少 repomd 根元素或有效元数据引用、内容超限等响应异常不得按成功使用。
- 配置 prefer 时基于本轮选定的稳定仓与 bootstrapRepos 读取 RPM 元数据；single 的稳定仓元数据不按 URL 永久复用，至少每轮重新获取 repomd，并按其实际引用更新元数据。元数据失败沿用 B.10，不静默使用旧版本。未配置 prefer 时无需下载 primary/filelists。
- 接受稳定入口随正式发布更新：它只包含已正式发布的软件包，不含未发布过程仓产物；不同批次乃至同一 Job 的不同 HTTP 请求可能跨版本。源码仍由 Snapshot 固定，RPM 仓库使用可变的稳定入口。切换期间的元数据 404 及重试边界见 Artifact Manager 9.3。

**4. Processing 简化路径（advanceBuildInfo）**：

- 仅执行：ListJobs 回填（步骤 1/2，按 6.4.3 选择最新 Job；按 6.4.2 将 DispatchCount 回填为当前值与已核验 Job 最大派发代次的较大值）+ 完成度检查（步骤 5）；
- 跳过：步骤 2.1/2.2（Project 复用确认 / Snapshot / RpmRepo 获取——无建图与 payload 注入需求）、步骤 3（不读取 BuildGraph，`DispatchRequirements` 不被调用）、步骤 3.1（**install 运行期补边不适用**——无图；install 失败仅回填状态）、步骤 4（构建集 spec 已在 init 直通下发完毕，本步骤无操作）；
- 完成度判定：全部 spec 有效 required **恒为 1**（无环无重建语义；无 dcgDict/`DispatchRequirements` 调用，`required` 缺省按 1 判定），allTerminal 语义同 5.4。

**5. 失败与幂等**：

- Job 失败 → spec `BuildFailed`（6.4.4 映射照常），无重发（required=1）；BuildInfo 全部终态后置 `Completed`，构建结果由 specResults  表达；
- E-11 场景（Job 创建成功但回写失败）由步骤 1 ListJobs 回填兜底，不重复创建（8.2.3）；
- 单个仓库/spec 的确定性失败写 PrepareFailed 并继续其他输入；无法列举文件或根目录没有 spec 时使用 `repo/`，已知文件时使用 `repo/file.spec`。准备失败不进入依赖图，但参与结果汇总。
- **全部指定包仓库准备失败**：保留 PrepareFailed 条目，写 SpecifiedBuildSetEmpty 条件及 Completed；父 Build 判为失败，写入失败下轮重试。

### 6.3 构建推进详细流程（Processing，核心） <a id="73-构建推进详细流程processing核心"></a>

入口守卫见 6.1；已停止派发的对象只走 5.5，不进入本流程。single 仅执行步骤 1、2、5（6.2.3）。

1. **检查 specResults**：Processing 下为空属于异常，记录 error 后等待人工处理，不回退 phase、不自动置终态（E-01）。
2. **同步 Job 结果**：本轮 List 全部关联 Job，按 6.4.3 选择每个 spec 的最新 Job；按 6.4.2 回填 dispatchCount、按 6.4.4 和 6.4.6 更新 build/install 结果。List 失败结束本轮。
2.1. **复用 Project**：使用 parentAbortGuard 的本轮对象，不重复 GET。
2.2. **准备派发数据**：读取当前 Snapshot（失败计数见 4.4/E-30），按 B.11 获取完整 specDepends；复用前置守卫的 RpmRepo，按 B.10 刷新 RPM 元数据。缺失与下载失败分别按 E-16/E-29 处理，达到停止条件转 5.5；不基于不完整视图继续派发。
3. **取得 DCG**：按 4.4/B.9 获取持久化图；失败不推进。
3.1. **处理 install 补边**：按 6.4.6 生成候选图、追加新环破环点并持久化；写入成功后才替换内存图。无边变更不写入，写入失败不得基于候选图派发。
4. **推进下游**：按 SortedNodes 加 remaining 遍历全部图节点。跳过已达有效 required 或已有进行中 Job 的 spec；按 6.4.2 处理失败上游，执行 E-19 架构校验、6.4.5 门禁及 6.4.1 依赖裁决，再按 B.3.1 创建 Job。本轮新 Job 复用 BuildInfo.spec.image；初始或运行期追加的未派发破环点均走 bootstrap 豁免。
5. **完成检查**：按 5.4 判定；未完成只回写进展，完成则置 Completed，保留各条目的统一结果；父 Build 据此汇总结果。等待由下一轮 PollingSource Update 驱动。

**回写约定（init/advance 共用）**：保存 status 深拷贝，以 reflect.DeepEqual 做脏检查，无变化不 PUT；写入失败不输出成功日志。Conflict 与 Unknown 分别按 8.2.2/8.2.3 处理。

### 6.4 关键语义 <a id="74-关键语义"></a>

#### 6.4.1 "依赖满足"的精确定义 <a id="741-依赖满足的精确定义"></a>

一个 spec S 的依赖满足，当且仅当**两个条件同时满足**：

1. **上游 spec 全部终态（Succeeded/InstallFailed/PrepareFailed/BuildFailed/RpmDependsMissing/ArchUnsupported）**：`Cache.dcgDict.nodes[S].InDep ∪ Cache.dcgDict.nodes[S].InstallInDep`（build/install 边合并后的上游全集）中的所有上游 spec 均达终态。全部 `Succeeded` → 正常路径；存在 `Failed` 上游 → **不做上游级产物可用性裁决**（已下发的下游重建取消见 6.4.2；未下发的下游 Failed 上游跳过——失败的 Job 产物凭据不存在），其影响统一经下方条件 2 的依赖存在性裁决表达（缺失 → **S 自身**标 `RpmDependsMissing`，不创建 Job）——**自判非传播**（不沿 outDep 递归标记，其下游在各自判定时逐跳传导），见 E-17。
2. **构建依赖统一可用性裁决**：S 的全部 `buildRequires`（取自本轮组装的 specDepends（B.11），剔除 `buildRemoves` 排除项）逐项在 RpmMetaSources 分层缓存中可查到（先 RpmRepo 层、后 BootstrapRepo 层按声明顺序兜底，两阶段匹配：provide 能力名反查 → rpm 名兜底，见 C.1；缓存机制见 B.10），且满足对应 `VersionConstraint` 版本约束。发布确认门禁通过（Succeeded 直接上游产物已发布，6.4.5）、Failed 上游不再产出 → 此时仍不可用即**真缺失**，标 `RpmDependsMissing`（message 记缺失依赖名），不创建 Job——依赖存在（上轮/v1 产物、替代提供方或 bootstrap 基础包已可用）则照常下发（best-effort）。仓库查询及元数据读取错误统一按 B.10 分类处理，未完成读取时依赖裁决保持待定；contentURL 为空（首轮/全量构建本轮首个物理版本物化前，B.4）为正常空态——RpmRepo 层无 XML 可解析、视为空数据源，分层查询自然短路至 BootstrapRepo 层照常裁决，不构成待定、不计入失败计数。install 依赖不参与本校验（不阻断下发，残余由 6.4.6 运行期 install 校验兜底）；install 边仅承担构建排序（把提供方纳入本批构建，见 C.1）。

> **spec 级依赖边推导**（dcgDict 构建依据）：spec S 依赖 spec U，当且仅当 S 的 `buildRequires`（build 边）或 install 依赖集（install 边，见 C.1）声明的 RPM 名命中了 U 的 `provides` 产出的 RPM 名（版本感知反查：providesInfo + prefer + 版本约束过滤；算法细则见 C.1）。由此得到 `outDep[S]`（S 的下游，两类边合并）、`inDep[S]`（S 的 build 边上游）与 `installInDep[S]`（S 的 install 边上游）。
>
> **RPM 可用性的两阶段匹配**：buildRequire 声明的是 provide 能力名，与 rpm 名不总是相等（虚拟 provide / 库 soname 等）：第一阶段经 providesInfo 反查能力名（版本约束过滤已内置）；未命中时第二阶段按 rpm 名兜底（经各来源 `RpmByName` 直接索引，B.10，覆盖最常见的自提供场景，版本约束仍需满足）；两阶段均在层内执行，层间按 RpmRepo → BootstrapRepo 声明顺序短路（B.10 分层查询）。
>
> **RpmRepo 脏数据防御**：可用性检查/`providesInfo` 生成中遇到版本为空等无法完成比较的数据，该候选按不可用处理；仓库及元数据成功读取后，才可依据缺失依赖判定 `RpmDependsMissing`。查询、下载和 XML 解析错误的重试及停止规则统一见 B.10，不按包级依赖缺失处理。
>
> **版本比较**：`VersionSatisfies` 为 RPM 版本比较的 Go 实现，（epoch:version-release 分段比较）。
>
> **推论**：对入度 0（`inDep` 为空）的 spec，条件 1 天然满足；条件 2（构建依赖）仍需校验——`initBuildInfo` 阶段仅在 `RpmRepo` 存在且构建依赖全部可用时才创建 Job，否则按缺失依赖标 `RpmDependsMissing`，或在元数据尚不可用时等待下一轮。`single` 类型直通路径不执行条件 2（不校验任何门禁依赖，见 6.2.3）。

#### 6.4.2 "破环"的精确语义 <a id="742-破环的精确语义"></a>

破环 = 在 `initBuildInfo` 阶段从 `GetBootstrapBreaks()` 取得破环点集合，对每个破环点**无视入度**首次下发 Job（bootstrap），随后在 `Processing` 阶段环内所有节点其所有上游 `Succeeded` 后再次下发（重建）。下发次数由 `specResults[key].dispatchCount`（条目内字段，int64）累计，以 `required`（普通 spec = 1，环内所有节点 = 2）为门禁：

- 首次下发（bootstrap）：`initBuildInfo` 阶段，破环点 `DispatchCount` 0 → 1（破环的死锁解开）。
- 第二次下发（重建）：`Processing` 阶段，环内节点（含破环点与非破环节点）上游全部 `Succeeded` 且 `DispatchCount < required` 时再次创建 Job，`DispatchCount` 1 → 2，状态回到 `Running`。

破环的**选点**只发生在 `initBuildInfo` 阶段（见 6.2.1）；`advanceBuildInfo` 阶段不再重新选点破环（G-09；**唯一例外**：运行期 install 补边引入的新环按同一选点规则追加破环点、初始已选破环点不重选，见 6.4.6/G-09），仅按已确定的 `DispatchRequirements()` 推进第二次下发。Job 下发次数的幂等边界由 `DispatchCount` 承担（G-03）；重建/普通下发后退出终态回到 `Running`，等待新 Job 回写，避免被误判为仍 `Succeeded`。

**失败场景的两条放宽规则（G-03 例外）**：

1. **重建取消（有效 required）**：定义 `effectiveRequired(S) = 1` 当 S 的任一直接上游（`inDep ∪ installInDep`）为 `BuildFailed`、`RpmDependsMissing`、`PrepareFailed` 或 `ArchUnsupported`，否则 `DispatchRequirements(S)`（环内 2 / 普通 1）。任一上游构建失败或架构不支持 ⟹ S 的重建（第 2 次下发）取消、v1 即终——重建的目的是"基于上游最终产物重建"，Failed 上游不会再产出新产物，重建无意义；已 `Succeeded` 未达 required 的节点**不翻转 Failed**。allTerminal（5.4）、6.3 步骤 4 的"未达下发次数"判断、6.4.5 一致性门禁均按**有效 required** 判定。
2. **best-effort 末代**：重建 Job 自身失败（`DispatchCount >= required` 的末代）且存在前代 `Succeeded` 产物 → 统一结果 **以最后一个 Job 为准标 `BuildFailed`**（spec 状态无"保持前代"例外），首次和重建失败均在 message 中记录失败 Job（见 6.4.4/8.1.1）；下游按 E-17 自判——构建依赖统一存在性裁决（6.4.1 条件 2）见 v1 产物已发布可用则照常下发（best-effort 效果由依赖存在性裁决承担）。发布确认门禁（6.4.5）从本轮 Job 列表取得最新一代 Job 名称，不依赖 `specResults` 保存名称。

`backfillJobs` 回填时将 `DispatchCount` 提升到当前值与同 spec 已核验 Job 最大派发代次的较大值，避免状态写入丢失后重复下发；Job 缺少派发代次 annotation 时不参与回填。


#### 6.4.3 "多 Job 取最新"的精确语义 <a id="744-多-job-取最新的精确语义"></a>

当同一 spec 对应多个 Job 时（多代 Job 共存，如 bootstrap + 重建），回填逻辑按 **`metadata.creationTimestamp` 最新**者取值（并列时取 `metadata.name` 字典序最大者）：

1. 排序键为 `(CreationTimestamp.Time, Name)`，取最大者为目标 Job——`creationTimestamp` 为 RFC3339（可能带小数秒），反序列化为 `metav1.Time` 后直接比较（解析失败/零值按最早处理），name 字典序为次键兜底；
2. 按目标 Job 的 `status.phase` 经 6.4.4 映射回写 `specResults[key].status`；目标 Job 为 `Pending`时强制置 `Running`——最新一代 Job 尚未开始，spec 处于进行中，**不得沿用上一代终态**，否则完成度误判。

> **为什么不用 `Job.status.startTime`**：重建 Job 在 runner 启动前 `startTime` 为空，若按 startTime 比较会被判为"最早"而回退到上一代 `Succeeded`，导致 `allTerminal` 提前成立、第二次下发（重建）永不发生。`creationTimestamp` 由 apiserver 在创建时写入，恒非空且单调，是代际判定的可靠依据。

#### 6.4.4 Job 状态回填 <a id="745-job-状态回填"></a>

| 最新目标 Job | 统一结果 | 诊断 |
|-------------|----------|------|
| Pending / Running | Running | 清除上一代诊断及 missingDeps |
| Succeeded 且 result.status 为 Succeeded / InstallFailed | 同名结果状态 | 见 6.4.6 |
| Succeeded 但 result.status=BuildFailed | BuildFailed | message 记录 Job 报告构建失败 |
| Failed | BuildFailed | message 记录失败 Job，首次和重建统一处理 |
| Aborted | BuildFailed | message 记录被中止的 Job；父 Build 中止由前置守卫处理 |
| 空或未知 phase | 保持原结果 | 记录异常，不认为已完成 |

#### 6.4.5 下发门禁（重建一致性 + 发布确认 + bootstrap 豁免） <a id="746-下发门禁重建一致性--发布确认--bootstrap-豁免"></a>

重建一致性门禁与发布确认门禁均在 `advanceDownstream`（6.3 步骤 4）内判定，不满足则跳过等待下一轮（不写 condition）；bootstrap 豁免门禁在 `initBuildInfo` 步骤 4（破环点首次下发）判定。存在 Failed 上游的节点其重建已取消（有效 required=1，见 6.4.2），不进入重建一致性门禁。install 失败不产生专属重发路径（见 6.4.6）——补边引入新环节点的第 2 次下发按重建语义走上述正常门禁（重建一致性按第 2+ 次下发适用、发布确认、依赖存在性裁决——新补 install 边上游未终态则自然等待，无额外豁免）。`single` 类型不适用本节任何门禁（直通路径直接下发，见 6.2.3）。

1. **重建一致性门禁**（破环点豁免；两类适用）：
   - ① **非破环节点的第 2+ 次下发**：必须等待全部上游均已完成其**有效 required** 次下发且处于 `Succeeded`（`upstreamsFullyDispatched`，有效 required 定义见 6.4.2——上游因自身上游 Failed 而取消重建时其有效 required=1，按 1 判定，否则该门禁永不能满足），保证重建基于上游重建后的最终产物，而非上游 bootstrap 的临时产物。
   - ② **环内节点的环外直接下游的首次下发**：直接上游含环内节点（cycleNodes 判定，build/install 边合并上游全集）的环外下游，首次下发即须等待其全部**环内上游**完成有效 required 次下发且 `Succeeded`（环外上游仍按正常门禁：终态 + 发布确认），保证环外下游基于环内上游重建后的最终产物构建，而非其 bootstrap 的临时产物 v1——环外下游不在环上，等待关系无环，不构成活锁。
   - 破环点自身的重建豁免——按定义它只能基于上游 v1 产物破环重建，若同样等待上游完成重建，环内节点互相等待形成活锁。
2. **发布确认门禁**（除第 3 条 bootstrap 豁免外，适用于首次下发和重建，破环点重建不豁免）：
   - 对 build/install 边合并后的直接上游，若其 SpecResult 为构建成功状态（`Succeeded` 或 `InstallFailed`），则最新一代 Job 的名称必须已在同名 RpmRepo 的 `status.repository.sourceJobNames` 中；否则本轮等待。复用本轮已读取的 RpmRepo 和 Job 列表，不增加查询。构建失败上游不等待其产物物化，依赖是否满足仍由 6.4.1 条件 2 裁决；best-effort 重建失败同样适用。
   - 批次成功后，RpmRepo Controller 累计写入已消费 Job 名称；可定位到具体 Job 的输入错误则记入 `skippedJobNames` 并重新组批，不视为已发布。批次选择、跳过和失败收口统一见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md) 第 5 节与 6.2。
   - 整批失败收口写入 `release.phase=Failed` 时，由 E-28 守卫触发 5.5 的停止派发流程。仅跳过异常 Job 时不会触发该守卫，依赖其产物的下游仍可能持续等待；当前收敛限制见 10.1 的 BI-01。
3. **bootstrap 豁免门禁**：仅适用于 `BootstrapBreak=true` 且 `DispatchCount=0` 的破环点，包括初始破环点、进入 Processing 后仍未派发的初始破环点，以及运行期 install 补边追加的破环点。
   - Pending 的 `initBuildInfo` 步骤 4 与 Processing 的推进步骤使用同一判据。
   - 跳过全部 build/install 上游的终态检查、重建一致性及发布确认门禁，不区分环内和环外上游；仅保留 6.4.1 条件 2 的构建依赖存在性校验。
   - 依赖满足后创建首次 Job；依赖缺失、元数据待定及空仓的处理分别遵循 6.4.1 和 B.10，不另设 bootstrap 重试规则。
   - 运行期追加的破环点若已派发过，不再适用此豁免；required 升为 2 后按本节第 1、2 条及 6.4.1 推进重建。

> **为什么需要发布确认门禁**：RpmRepo 层 XML 元数据仅覆盖 `contentURL` 指向的**当前已发布物理版本**，"Job `Succeeded` 但产物尚未物化为当前版本（contentURL 未提升，XML 中无该条目）"是异步发布竞态，若仅凭 Job 终态放行重建，重建 Job 会在依赖未兑现的环境中运行。

#### 6.4.6 install 状态回填与运行期动态补边（Job status.result → SpecResult） <a id="747-install-状态回填与运行期动态补边job-statusresult--specresult"></a>

> **前置消解与残余双层兜底**：spec 的安装期依赖参与建图（install 边，见 C.1），用于构建排序；运行期 install 失败后，先按本节规则动态补边。未修复的 InstallFailed 保留在 Completed 结果中，由下一轮 Build Controller 从 key 提取仓库纳入增量种子（见 build-controller 6.2）；本控制器不查询历史轮次。

构建脚本将统一结果写入 `/workspace/job-result.json`，Runner 回写 `Job.status.result`。
仅安装依赖检查失败填写 missingDeps，例如：

```json
{
    "status": "InstallFailed",
    "missingDeps": {
        "acl": {
            "neededBy": "glibc",
            "versionRequests": { "ge": "2.3.5", "le": "2.3.6" }
        }
    }
}
```

`missingDeps` 使用公共 MissingDep 结构，版本操作符使用 VersionConstraint 的小写 JSON 字段。
Controller 在 applyJobPhase 中回填最新一代 Job：

| 目标 Job 状态与脚本结果 | 回填动作 |
|-----------------------|----------|
| phase=Succeeded 且 result.status=Succeeded | Succeeded，清除旧 missingDeps |
| phase=Succeeded 且 result.status=InstallFailed | InstallFailed，替换 missingDeps，保留诊断 message |
| phase=Succeeded 且 result.status=BuildFailed | BuildFailed，message 记录 Job 报告构建失败 |
| phase=Succeeded 但 result 缺失或非法 | BuildFailed，message 区分结果缺失或无效，不推断安装成功 |
| phase!=Succeeded | 按 6.4.4 映射整体结果，不保留上一代 missingDeps |


规则：

1. **回填时机**：目标 Job（多代取最新，6.4.3）`phase=Succeeded` 时按上表回填；运行中不改写。
2. **代际覆盖**：最新一代进入 Running 清理旧诊断和 missingDeps；Job 失败写 BuildFailed；Job 成功时按统一 result 映射。
3. **安装失败不等于构建失败**：InstallFailed 是终态且构建产物可用，仍参与发布确认、有效 required 和动态补边；最终失败由结果 key 推导，不重复存储仓库列表。
4. **幂等性**：每次按最新 Job 结果覆盖 `missingDeps`，同步覆盖 `message`；reconcile 重复执行无副作用累积（8.2.3）。

##### 运行期动态补边（install 失败 → 补边 → 成环重建重发）

`advanceBuildInfo` 步骤 3.1（6.3，位于取得 dcgDict 之后、推进下发之前；install 状态已在步骤 2 回填最新）对 **`specResults[key].status == InstallFailed`** 的每个 S（含环内/环外）执行：

1. **终止条件**：环内 S 已达 2 次下发（`DispatchCount >= 2`）→ 跳过（终态不再处理，维持第二层兜底）；环外 S 无重发语义（见第 7 条），补边仅修正图。
2. **反查提供方**：对 `specResults[key].missingDeps` 逐项，经 providesInfo 选择链反查提供方 P——选择链与 C.1 四步完全一致（版本过滤 → 单候选 → prefer → 最高版本），版本约束取该条目 `MissingDep.versionRequests`（data-models.md「MissingDep」）；**数据源为当轮 reconcile 时点的 RpmMetaSources 分层缓存**（RpmRepo 层随 contentURL 变化重新解析、天然含最新物化批次——提供方刚物化才可能被反查命中，这正是补边优于初始建图的原因；B.10）。RpmRepo 未存在/查询失败/XML 下载解析失败 → 写 `RpmRepoRetrying`，本轮不补边，返回 nil 等下一轮（见 8.1.1）。
3. **补边条件（三者同时满足才补入）**：
   - P ∈ 本轮待构建 spec；
   - P 的统一结果 **非终态**（所有终态均跳过——已终态不补边不重发，提供方产物凭据已定，交由依赖存在性裁决/第二层兜底表达）；
   - P ∉ S 的现有 `installInDep[S]`（真漏边；幂等判据——已补过的边自然跳过）。
4. **补边计算（候选图，不动内存图）**：`installInDep[S][P] = versionRequests`、`outDep[P] += S`（**出度入度统一补入**，环内/环外 S 一视同仁）；**不写 condition、不提升有效 required**——补边仅修正图，重发与否由图语义决定（补边成环 → 环内节点 required=2 经重建重发，见第 5 条；不成环 → 环外不重发，第二层兜底，见第 7 条）。
5. **新环处理**：图变更后对 build/install 合并图**重跑 SCC**（`cycleNodes` 为边集确定性纯函数，重算即得初始环 ∪ 新环）；对**新出现**的环按 B.9 同一选点规则（环内 outDep 最大、并列字典序最大者）**追加破环点**，以 `BuildGraphNode.BootstrapBreak` 标记持久化；**初始已选破环点不重选**（G-09——重选会漂移已按 0→1 下发过的初始破环点）。新环内节点 `DispatchRequirements()` 自然返回 2；追加破环点的 bootstrap 下发适用 6.4.5 第 3 条豁免（破环点已下发过则 required 升 2 后经正常门禁再下发一次）。
6. **落盘与推进顺序**：补边候选经 `ToState()` 写入 BuildGraph `/status`（无图变更不写）；按 B.9 确认成功后才更新内存 DcgDict 并进入步骤 4 下发。失败按图写入错误分类返回，不更新内存、不基于候选图下发；Conflict 后丢弃候选并基于最新图重算。
7. **S 的重发（完全由图语义决定，无 install 专属重发路径）**：补边引入新环 → 环内节点（含 S 及新追加破环点）`DispatchRequirements()` 返回 2，`DispatchCount` 1 → 2 经步骤 4 正常门禁推进（上游全终态——新补 install 边上游 P 未终态则自然等待，语义正确：P 构建完成才重发 S；发布确认；依赖裁决），创建 Job 后 status 回 Running、jobName 覆盖（与 6.4.2 重建路径同机制）。补边不成环（环外 S）→ required 仍为 1、`DispatchCount` 已达，**不重发**；若 install 仍失败，由下一轮 Build Controller 纳入增量种子。
8. **无边可补**（提供方不可寻/已终态/不在 specDepends）→ 不补边、不重发，维持第二层兜底（下轮 incremental 自愈）。
9. **收敛保证**：补边成环的残余本轮收敛（重建基于新补上游产物）；不成环残余至多下轮 incremental 收敛（InstallFailed 并入种子）；初始建图仍冻结（不随 RpmRepo/prefer 变化重建），install 补边为唯一受控增量（G-02）。

**安装检查语义**：统一结果与覆盖规则见 5.3（状态机章为唯一权威）。

### 6.5 错误分类与队列结果映射 <a id="75-错误分类与队列结果映射"></a>

统一约定（以 [controller-manager.md](controller-manager.md) 4.1/4.2 与 `pkg/controller.BaseController` 为准）：`SyncFunc` 签名为 `func(ctx context.Context, key string) (ReconcileResult, error)`，业务 `Sync` **只返回结构化结果 `ReconcileResult` 与 `error`**；`Done`/`Forget`/`Add`/`AddAfter`/`AddRateLimited` 一律由 `BaseController` 唯一执行，业务侧不得直接调用队列。

队列操作与退避统一由 [公共框架](controller-manager.md) 定义。本控制器用零值结果等待下一轮轮询，用 `RequeueAfter: 1s` 处理冲突或确认后需重算的写入；临时错误交框架退避，永久错误只终结当前周期，不屏蔽后续轮询。全文“返回 nil 等下一轮”均指零值 `ReconcileResult` + nil。必要的业务状态写入须先完成；写入失败按下表分类返回，不被业务错误覆盖。

- 网络请求瞬时失败（apiserver/git-server 超时、5xx、网络错误）在进程内重试最多 3 次（git-server 侧经 `--git-server-retry` 配置，默认 3；apiserver 查询为固定代码常量 3 次，无独立配置项——区别于 git-server 的 `--git-server-retry`，9.1.1/E-02），重试上限后报错退出；跳过还是失败由各业务条目裁决（全局边界 E-02）。

**写错误分流（`WriteError.Outcome` 三分类）**：`UpdateBuildInfoStatus` / `CreateJob` 的失败先经 `errors.As` 取 `WriteError.Outcome`（客户端契约见 A.1），按下表分流；**禁止对任何 Outcome 重放旧请求**（8.2.2/8.2.3）：

| Outcome | 细分 | sync 返回 |
|---------|------|-----------|
| `NotSent`（请求未发出） | 本地输入/对象类型/序列化等客户端校验错误 | `controller.NewPermanentError` |
| `NotSent` | 临时网络错误（连接失败等，可证明未发出） | error（快速退避，达上限转慢速退避） |
| `Rejected`（收到明确响应） | 409 Conflict（resourceVersion 过期） | `ReconcileResult{RequeueAfter: 1s}` + nil：延迟重入，下轮从入口 GET 最新对象重算目标 status（8.2.2，禁止重放合并） |
| `Rejected` | 404（写入时对象已被外部删除） | 记录日志 + 失效 dcgDict 缓存，返回 nil（与 E-10 一致） |
| `Rejected` | 408 / 429 / 5xx / 其他未单独处理的响应 | 返回 error；429/503 含 `Retry-After` 时由公共框架采用服务端延迟 |
| `Rejected` | BuildInfo status 写入返回 400 / 401 / 403 / 422 | `controller.NewPermanentError` |
| `Rejected` | CreateJob 返回 400 / 422（仅该 Job 的确定性拒绝） | 将对应 spec 的 `status` 写为 `BuildFailed`，message 记录 Job 创建拒绝及 HTTP 状态码，继续派发其他可用 spec；拒绝响应已证明 Job 未创建，无须 GET 确认 |
| `Unknown`（无法确认写入结果） | 请求发出后连接中断/响应超时/响应无法解析 | 先按 8.2.3 执行确认读取：意图已实现 → 按成功继续本轮后续动作；未实现 → `ReconcileResult{RequeueAfter: 1s}` 下轮重算；404/UID 不同 → 返回 nil 结束本轮；确认 GET 失败按读取错误分类 |

读取与业务错误分类：

| 错误类型                                          | 处理方式 | sync 返回（`ReconcileResult` / `error`） |
|-----------------------------------------------|----------|------------|
| PollingSource list 失败                         | 框架内退避重试（PollingSource 自带 backoff 1s→period 封顶），不进入 reconcile | -（不经 Sync） |
| apiserver get 失败（reconcile 内）                 | 记录日志 | error（快速退避，达上限转慢速退避） |
| BuildInfo status 写入失败                          | 按上表 WriteError 三分类分流 | 见上表 |
| Job 创建失败                                      | 按上表 WriteError 分类；Unknown 使用确定性 Job 名确认，见 8.2.3 / E-11 | 按错误范围处理：单 Job 的 400/422 拒绝记录该 spec 失败并继续，其余按写错误分类返回 |
| dcgDict 构建失败                                  | 记录 condition `DcgBuildFailed` | `ReconcileResult{}`（等下一轮） |
| 父 Build 查询失败                                  | 记录日志 | error（快速退避，达上限转慢速退避） |
| buildPayload 配置校验失败（E-31） | 先写 `BuildPayloadInvalid=True/reason=BuildPayloadParseFailed` 停止派发，再尽力中止已有 Job；所有可见非终态 Job 已尝试后写 `phase=Failed`，不等待中止成功或 Job 终态，不以 `PermanentError` 留下 Pending | 批次未结束时延迟重入；Failed 成功写入返回零值 + nil；List/写入失败按 6.5、8.2.2/8.2.3 分流 |
| RpmRepo 查询失败（6.1 前置守卫，apiserver 5xx/超时，E-08） | 写 `RpmRepoRetrying` 并记录日志，不计 XML 解析失败次数；后续轮次继续重试。确定性 4xx 拒绝立即按 E-29 停止 | error（快速退避，达上限转慢速退避） |
| 非 single 的 RpmMeta XML 下载/解析失败（B.10，含 bootstrap 层） | 未达停止条件时写 `RpmRepoRetrying` 并继续重试；连续 XML 解析失败达阈值才按 E-29 停止；无效 URL 或确定性 4xx 请求立即停止 | `ReconcileResult{}`（等待下轮） |
| single prefer 元数据下载/解析失败（B.10，含 bootstrap 层） | 可重试错误写 `RpmRepoRetrying`，相同 reason 不重复写入，恢复后清除；不计 XML 解析停止次数 | error（快速退避，达上限转慢速退避）；配置或确定性请求错误返回 `PermanentError` |
| 当前 Snapshot 查询失败（Pending 步骤 0a / Processing 步骤 2.2，与本 Build 同名，含 404 异常瞬态） | 记录日志；计入当前 Snapshot 连续失败计数（`Cache.snapshotReadyFailures`，E-30），未达阈值（`--snapshot-ready-retry-limit`，默认 3）时返回可重试错误 | error（快速退避，达上限转慢速退避） |
| 当前 Snapshot 查询连续失败达阈值（E-30） | 持久化 SnapshotUnavailable，停止派发并按 5.5 等待已有 Job 收敛后 Completed | 等待返回零值 + nil，List/写入失败按 6.5、8.2.2/8.2.3 分流 |
| spec 下载/解析确定性失败（E-23） | 所有构建类型均跳过受影响 spec 或仓库，记录 PrepareFailed 条目，诊断仅写入该条目的 `SpecResult.message`，不汇总到 BuildInfo conditions；`single` 全部跳过导致空集时按 6.2.3 失败收口 | 其余可用 spec 继续推进；`incremental`/`specified` 空集正常完成 |
| specDepends 缓存补源/组装失败（git-server 瞬态失败，B.11） | 记录日志，该仓库条目本轮视同暂不可用（组装不完整保持 Pending，下轮重入重新组装；写回与否不影响正确性——下轮覆盖，6.2.2） | `ReconcileResult{}`（等下一轮） |
| packageRepoStatuses 条目不可重试失败（E-24） | 所有构建类型均跳过受影响仓库，记录 `SpecCommitMissing` 和 PrepareFailed 条目；条目仍在解析时保持 Pending；`single` 空集按 6.2.3 收口 | 其余可用 spec 继续推进；`incremental`/`specified` 空集正常完成 |
| `incremental` / `specified` 构建集为空 | 种子为空、均无可用 spec 或全部降级；保留已记录的包级错误 | 直接写 `Completed`，不生成 Job |
| install 补边反查的 RpmRepo 未持有（守卫 404，E-16） | 见 6.4.6 子节第 2 条（本轮不补边） | `ReconcileResult{}`（等下一轮） |
| BuildGraph 创建、补边或确认失败 | 见 B.9，不更新图缓存、不基于未确认图下发 | 按 WriteError 分类；创建 AlreadyExists、确认 NotFound 和图丢失使用 B.9 专用规则 |

> 说明：`409 Conflict`、写入结果未知（Unknown）与一般瞬时 apiserver 错误属于"可重试异常"，不写 condition，仅日志 + 延迟重入/退避重试；RpmRepo 查询和元数据读取异常按 8.1.1 写 `RpmRepoRetrying`，同一 reason 重试不重复写 status。

## 7. Job 关联与删除

### 7.1 BuildInfo 删除与 Build 删除协作 <a id="buildinfo-删除与-build-删除协作"></a>

apiserver 创建 BuildInfo 时加入 `ebs.io/buildinfo-cleanup` finalizer。删除分支先于 Completed/Failed/Aborted 守卫，保留业务 status，只移除自身 finalizer。父 Build 删除中而 BuildInfo 尚未标记删除时，仅停止解析、Job 派发、重派及 BuildGraph 创建，等待 Build Controller 发起 BuildInfo DELETE。

BuildInfo 删除顺序：

1. 业务与删除调谐使用同一 BuildInfo 队列 key；读取最新 BuildInfo，确认同 UID、删除中且具有自身 finalizer。删除分支不再解析、创建 Job 或 BuildGraph。单独删除 BuildInfo 不要求父 Build 已删除，也不依赖父 Build 存在。
2. 独立推进两条分支：BuildGraph 核对同名 BuildInfo owner UID 后条件 DELETE，不等待 RpmRepo 或 Job/OldJob；Job 分支先 GET RpmRepo，只检查 `status.conditions` 中的 `CleanupReady=True`，检查点为空由 apiserver 校验保证；RpmRepo NotFound 时直接继续，其余读取错误阻止 Job 清理。随后完整分页 List 同 Project、`ebs.io/build-name={BuildInfo.name}` 的 Job 和 OldJob，不带 phase 或保留期过滤。Job 投影 `metadata,status.phase`，OldJob 仅投影 `metadata`；直接复用列表中的身份、归属与状态，不逐项 GET，使用列表中的 UID/resourceVersion 条件删除。任一列表分页失败均不执行 Job 写操作；删除冲突后下一轮重新 List，不重放旧对象。图分支失败或仍删除中，不阻止 Job 分支；Job 分支等待或失败，也不阻止图分支。两者在同一轮分别尝试，不需要并发 goroutine。
3. 非终态 Job 先调用携带 UID 的 `/abort`，下一轮重新 List 确认终态后 DELETE。删除中的 Job/OldJob 直接跳过读写但仍计为未完成；Job Controller 负责归档、数据清理和物理删除，BuildInfo Controller 不移除它们的 finalizer。这里的终态只证明 Job API 状态，上层仍负责保证 Runner 已停止写入。
4. 每轮完整查询 Job/OldJob，按类别/名称稳定排序后从头扫描，最多发起 100 次中止或删除请求；单项失败仍继续处理本轮预算内的后续项。清理直接由 Controller 方法执行，不维护独立 cleaner 或跨轮游标。读取或写入失败返回错误并由框架重试；等待 `CleanupReady` 或子资源删除属于正常等待，无其他错误时返回 `RequeueAfter=1s` 和 nil，不触发错误退避。接受前序任务持续失败并占满预算时，后续任务等待其恢复的行为；每轮通过重新查询确认清理进度。
5. 重新扫描确认 Job/OldJob 均不存在，并 GET 确认 BuildGraph 消失后，重新 GET 同 UID、删除中的 BuildInfo，仅移除自身 finalizer，保留其他 finalizer、spec 和 status。任一分支未完成均不能释放 finalizer。

本包的 `cleanup.go` 只编排清理所属 Job/OldJob 和 BuildGraph，资源访问统一通过 `client.go`；Build Controller 负责删除并等待其直接子资源 BuildInfo，不跨级接管。单独删除 BuildInfo 不修改父 Build；其后续行为仍按当前 phase/stage 的 ensure 或依赖缺失规则执行。RpmRepo Controller 观察到 Build/BuildInfo 删除后，先调用发布仓 DELETE，完成持久停止两类仓库生产、排空在途任务和发布版本清理；204 后写入不可撤销的 `CleanupReady=True/reason=OperationsDrained`，无需等待 RpmRepo 自身删除。过程仓保留到 BuildInfo 的 Job/OldJob 清理完成后再删除，避免循环等待或提前删除仍被 Job 使用的过程仓。BuildInfo Controller 只读取此确认，不代写；发布仓的 current 保护仍生效，清理失败时 Job 分支继续等待。

删除协议要求单 active Controller Manager。子资源创建不做持久化预登记；超时、取消或进程退出不能证明服务端已停止处理。删除仅按当前可见对象收敛，接受极端故障下迟到创建导致子资源残留，由运维核对归属后清理；finalizer 不是跨存储创建屏障。


### 7.2 Job 关联与回收 <a id="八job-关联与回收"></a>

#### 7.2.1 关联与查询 <a id="81-关联与查询"></a>

BuildInfo 与 Build 同项目、同名；关联 Job 通过 ebs.io/build-name 过滤查询（labels.SelectorFromSet）。标签常量统一复用公共定义，字段、编码与创建/回读规则见 B.3。

#### 7.2.2 回收说明 <a id="84-回收说明"></a>

Job 与 BuildInfo 通过 label 关联，无 ownerReference；仅进入 Aborted 不触发级联删除。BuildInfo 删除标记触发 7.1 的 finalizer 清理。

## 8. 一致性与恢复

### 8.1 条件与时间 <a id="九条件与时间"></a>

#### 8.1.1 Conditions 与包级诊断 <a id="91-conditions-与包级诊断"></a>

`BuildInfo.status.conditions` 采用 `metav1.Condition` 结构（`type` / `status` / `reason` / `message` / `lastTransitionTime`）。`type` 采用 PascalCase；本控制器写 condition 时 `status` 恒为 `True`（表示"该情形当前成立"）；`reason` 为机器可读子原因，`message` 记录上下文（如阻断的上游 spec 名）。写入统一经 `meta.SetStatusCondition`（`k8s.io/apimachinery/pkg/api/meta`：status 未变化时保留原 `lastTransitionTime`，幂等）；清除经 `meta.RemoveStatusCondition`。

**对象级写入原则**：影响整个 BuildInfo 的业务性结果、不可重试错误和需人工介入事件写 condition；RpmRepo 的可重试异常另写 `RpmRepoRetrying`，恢复或构建终止时清除。同一 type 只保存当前状态，不作为逐次重试的事件历史；reason 不变时保留首次 message，避免每轮重写 status。其他瞬时事件仍只记录结构化日志并重试。

**BuildInfo.status.conditions（BuildInfo 级）**：

| type | 触发时机 | 性质 |
|------|---------|------|
| `SpecDependsFillFailed` | `single` 构建集为空时记录 `SpecifiedBuildSetEmpty`，不包含逐包错误详情 | `single` 空集失败收口；包级诊断见各 SpecResult |
| `SpecCommitMissing` | 步骤 0 组装阶段，当前 Snapshot 的包仓库条目不可重试失败（`packageRepoStatuses[R].error` 且 `retryable=false`，E-24，message 列出仓库名），按包降级跳过 | 业务性（降级结果，init 继续推进） |
| `BuildPayloadInvalid` | E-31：`BuildInfo.spec.buildPayload` YAML 解析失败、顶层不是 map，或 `rpmbuild_script` 非字符串/名称非法；统一 `reason=BuildPayloadParseFailed`，message 写字段路径及具体错误，不回显完整 payload | status=True 先于 Job 中止尝试持久化，立即停止派发；尝试结束后写 Failed，同一 BuildInfo 不因配置变化恢复 |
| `JobAbortFailed` | 父 Build 中止或 E-31 尽力中止 Job 时，列表读取失败或个别 `/abort` 失败/结果未知；`reason=JobAbortFailed`，message 记录失败数量与最多三个示例 | status=True 记录尽力中止未完全成功，不阻止最终写 Aborted 或 Failed；不代表 Job 已终态 |
| `BuildGraphUnavailable` | 已过首次建图阶段图丢失、归属不匹配、删除中或图结构无效；reason 分别为 `BuildGraphMissing`、`BuildGraphOwnerMismatch`、`BuildGraphDeleting`、`BuildGraphInvalid` | 暂停新 Job 派发和依赖图驱动的 Completed 判定，保留已有结果；父级中止守卫仍执行。相同原因不重复写，恢复到有效图后清除；读取网络失败不写此条件 |
| `DcgBuildFailed` | 从构建集筛选后的 specDepends 条目首次建图失败（数据异常）；破环算法异常兜底亦复用此 type | 恢复即清除：按 B.9 取得有效图后移除该 condition；已有图不可用使用 `BuildGraphUnavailable`，不重建 |
| `ReleaseUnavailable` | E-28：非 single 的 release.phase=Failed，reason/message 见对应错误条目 | status=True 为持久化停止派发标记，不因依赖恢复移除；按 5.5 等待已有 Job 收敛后 Completed，保留条件 |
| `ResourceConfigUnavailable` | E-27：Config/build-resource GET 404，reason 为 `ResourceConfigMissing` | 可恢复的派发暂停条件，不是永久停止标记；不写包级失败、不提前结束 BuildInfo，继续回填已有 Job，5 秒后重新入队。派发前成功读取配置后清除此条件并继续，相同条件不重复写入 |
| `RpmRepoRetrying` | 非 single 的 RpmRepo 查询或仓库元数据错误，以及 single prefer 元数据可重试错误 | status=True 仅描述可重试异常，不是停止派发标记；具体计数与恢复见 B.10。single 的稳定入口确认错误仍只返回分类错误，不写此条件 |
| `RpmRepoUnavailable` | E-29：无效 URL、确定性请求拒绝，或过程仓/bootstrap 仓 XML 连续解析失败达阈值（默认 3 轮）；E-32：single 确认尚未发布且 bootstrap 仓为空（reason=BootstrapRepoRequired） | status=True 为持久化停止派发标记；按 5.5 等待已有 Job 收敛后 Completed，保留明确 reason/message |
| `SnapshotUnavailable` | E-30：当前 Snapshot GET 404/5xx/超时连续失败达阈值（默认 3 轮，每轮至多计一次），reason/message 见对应错误条目 | status=True 为持久化停止派发标记，不因依赖恢复移除；按 5.5 等待已有 Job 收敛后 Completed，保留条件 |

**SpecResult 包级诊断**：

单一 `status` 表示结果，`message` 保存当前诊断，不使用 Condition 数组或转移时间。
每次回填先清空旧诊断和 missingDeps，再写入最新 Job 结果；重新派发、运行中或结果为 Succeeded 时保持为空。
message 经清洗并限制为 1024 字节，不保存逐次重试历史，也不汇总到对象级 conditions。

**不写 condition 的瞬时/非阻断事件（仅结构化日志）**：

- 可重试、由下一轮自愈：`JobListFailed`（正常构建路径 list Job 失败；中止路径按上表记录 `JobAbortFailed`）、`BuildQueryFailed`（父 Build 查询失败）、`EmptySpecResult`（specResults 为空）。RpmRepo 可重试异常写 `RpmRepoRetrying`，不在此清单中。
- 正常操作信息：`CycleDetected`（`initBuildInfo` 破环，message 记录破环节点）。
- 跳过即不影响主流程：`UnknownPhase`（phase 未知值，跳过该 BuildInfo）、`OrphanJob`（Job 的 spec-name 指向不存在 spec，跳过该 Job）。

> 注：以上为日志事件名而非 condition type；其中 `BuildQueryFailed` 与 Snapshot Controller 写入 Snapshot 的同名 condition 语义不同，勿混淆。

#### 8.1.2 时间来源 <a id="92-时间来源"></a>

- 构造时注入 `clock.Clock`（`k8s.io/utils/clock`）：生产 initializer 注入 `clock.RealClock{}`，单元测试注入 `clocktesting.FakeClock`；业务代码不得直接调用 `time.Now()` / `time.Since()`。
- 时钟消费点：日志与指标时间戳；dcg 缓存 tombstone 删除时间戳与 sweeper 宽限期（`dcgCachePruneGrace`，4.4）到期判定（tombstone 打入时记录删除时间戳、清扫时对比当前时刻是否超宽限期，消费注入 clock）。（`specDependsCache`/`specFileCache` 均无 TTL、无时钟判定，见 4.4/B.11；`specFileCache` 由 LRU 容量淘汰驱动。）
- condition 的 `lastTransitionTime` 由 `meta.SetStatusCondition` 内部管理（其自身时钟），业务代码不直接赋值。
- `BuildInfo.status` 无业务时间字段（区别于 Build 的 `startTime`/`endTime`——构建起止时间由 Build Controller 依据 Job/BuildInfo 终态写入 Build，本控制器不维护）。



### 8.2 并发与一致性 <a id="十并发与一致性"></a>

#### 8.2.1 单键串行与共享状态 <a id="101-单键串行与共享状态"></a>

- **单键串行**：`BaseController` 保证同一 key（`{namespace}/{name}`）同一时刻只有一个 worker 在执行 reconcile（E-09）；不同 key 之间可并行（worker 数见 9.1.1）。
- **共享进程内状态**：六类缓存（`dcgDict`、`rpmMetaSources`、`specDependsCache`、`specFileCache`、`rpmRepoReadyFailures`、`snapshotReadyFailures`，机制见 4.4）均由锁保护（前四者与两计数器 `sync.RWMutex`、`specFileCache` LRU 自带锁）；建图、XML 下载解析、spec 下载、git-server 补源等 I/O 在锁外执行，仅结果装配时持锁写入（B.9/B.10/B.11）。
- 跨 key 无共享业务状态：`dcgDict`/`rpmMetaSources`/`specDependsCache` 均按 `<namespace>/<buildinfo.name>` 隔离（per-BuildInfo 生命周期，失效/tombstone/prune 复用 dcgDict 机制，B.11）；`specFileCache` 为全局共享只读视图（两层 key `commitID→specFileName` 存 spec 文件原始内容，不携带任何单 BuildInfo 的决策状态）。
- 单轮 reconcile 内的全部判定基于入口 GET 的同一 BuildInfo 对象与本轮一次 list 的 Job 集合，不混用跨轮快照。

#### 8.2.2 乐观并发 <a id="102-乐观并发"></a>

- **写入对象衔接**：入口 GET 的 BuildInfo 是本轮初始对象；每次 `UpdateBuildInfoStatus` 成功后，以通过响应校验的服务端返回对象整体替换本轮当前对象。Unknown 按 8.2.3 确认成功后，以确认 GET 返回的对象整体替换当前对象。后续步骤从当前对象深拷贝并计算下一次变更，写 `/status` 时携带其 `metadata.resourceVersion`；不得继续使用入口对象、旧请求对象，或只替换 resourceVersion 后提交旧 status。写入辅助方法须将该对象返回给调用方，或更新本轮共享的当前对象，确保 Job 回填和最终状态写入使用最新 BuildInfo。BuildGraph 持久化单独按 B.9 衔接图对象。
- **409 Conflict → 延迟重入重算**：返回 `ReconcileResult{RequeueAfter: 1s}` + nil，下一轮从入口重新 GET 最新对象、基于最新状态**重新计算**目标 status 再写；**禁止重 GET 后把本轮已算好的 status 重放合并到 fresh 对象上重试**（旧请求的目标值可能已基于过期输入，重放会覆盖他方已写入的新事实，且破坏 G-02 落盘不变量的可推理边界）。
- 本控制器维护 `BuildInfo.status` 和 `BuildGraph.status`；创建 BuildGraph 时写入归属 metadata，之后不修改归属。两者分别携带自己的 resourceVersion，图的对象衔接与冲突处理见 B.9。
- 本控制器是这两个 status 的业务写方（Build Controller 仅创建 BuildInfo）；自身上一轮 Unknown 写入实际成功或管理性变更均可能产生版本冲突，按延迟重入重算处理。

#### 8.2.3 写入结果未知确认 <a id="103-写入结果未知确认"></a>

`UpdateBuildInfoStatus` / `CreateJob` 返回 `WriteError{Outcome: Unknown}`（请求已发出但无法确认结果：连接中断、响应超时、响应无法解析）时，**禁止重放旧请求**，必须先执行确认读取再决定后续动作：

- **写入意图**：发送前保存对象 UID 和深拷贝的目标 phase、按来源 key 定位的完整 specResults、对象级 conditions；Job 创建保存完整创建身份、确定性名称及标签。按 B.3.1 核验 Job，本轮创建结果整批确认，不逐 Job 预登记。
- **确认读取**：用仍有效的 reconcile context GET 一次当前持久化对象，按语义比较（不比较 `resourceVersion`）：
  - map 字段 nil 与空 map 等价；
  - `conditions` 按 type 定位比较 `status`/`reason`/`message`，不依赖数组顺序，`lastTransitionTime` 不参与比较；
  - specResults 按来源 key 比较 specName、status、message、missingDeps 及 dispatchCount；
  - BuildGraph 图写入确认独立按 B.9 执行。

| 确认结果 | 后续动作 |
|---------|---------|
| 同 UID 且全部目标字段已匹配意图 | 视为写入成功，以确认 GET 返回的对象按 8.2.2 衔接，继续本轮后续动作（含指标统计），不沿用旧请求对象 |
| 同 UID 但未达到意图 | `ReconcileResult{RequeueAfter: 1s}` + nil，下轮从入口 GET 重算目标 status（不基于旧意图重放） |
| 404 或 UID 不同（对象已删除重建） | 记录日志、失效 dcgDict 缓存，返回 nil 结束本轮（与 E-10 一致） |
| 确认 GET 本身失败 | 按 6.5 读取错误分类返回（快速退避） |

- reconcile context 已取消时不启动后台确认 goroutine，直接结束本轮。
- **Job 创建的 Unknown**：以创建时确定性 Job 名 GET 确认存在性——存在则按 B.3.1 核验身份后沿用该 Job 回填 dispatchCount，不存在则返回可重试错误；下轮重新读取对象并按原确定性名称和代次重试，409 时核验已有对象。404 不证明原请求最终失败；停止派发路径不得借此补发新请求，创建结果未知的迟到窗口按 5.5.1 处理。



### 8.3 重启与可用性 <a id="十三重启与可用性"></a>

恢复所需业务状态分别由 BuildInfo.status 和 BuildGraph.status.nodes 持久化；缓存丢失和失败计数恢复规则统一见 4.4、B.9～B.11，已停止派发的恢复入口见 5.5。

崩溃点与重启后行为：

| 崩溃点 | 重启后行为 |
|--------|-----------|
| 崩在 specDepends 补源/组装（步骤 0） | 缓存丢失，首个到达轮按 Snapshot 各仓库 url+commit 重新组装回填（解析结果确定，内容与首次一致）；specFile 缓存命中部分不重复下载，失败条目不写回缓存（B.11） |
| 崩在首次 BuildGraph POST 返回前 | 下轮 GET 同名图；存在则核验归属后沿用，NotFound 且满足 B.9 首次创建条件才允许建图 |
| 图已持久化，BuildInfo 构建集写入失败或尚未创建 Job | 加载已有图，继续回填 BuildInfo 构建集并分批派发；不回滚或重建图 |
| 已派发后图丢失、删除中或归属异常 | 记录 `BuildGraphUnavailable`，暂停图驱动动作；父级中止守卫仍执行 |
| 崩在 Job 创建后、回写前 | 下轮 `ListJobs` 按 label 回填 dispatchCount 兜底（E-11），不重复创建 |
| 崩在运行期补边落盘前 | 补边未持久化、未基于新图下发；下轮重反查重补（6.4.6 第 6 条，G-02 不变量） |
| 崩在 E-28/E-29/E-30 停止派发标记写入后 | 按 condition 直接进入 5.5，不恢复派发、不重新计数；完整 List 等待所有已有 Job 终态 |
| 崩在 E-31 停止标记写入后、Failed 写入前或写入结果未知 | 按持久化的 BuildPayloadInvalid 恢复分页扫描和尽力中止；重启后已尝试记录丢失，可能重复发送幂等 `/abort`。全部可见 Job 已尝试后写 Failed；写入结果未知先确认最新 status，已终态则不重复处理，不等待 Job 实际退出 |
| 崩在终态（Completed/Failed/Aborted）写入前 | 下轮按当前 status 重算写入同一终态（幂等） |

可用性约定：

- 单 active Controller Manager 部署，无 leader election；乐观锁不等价于跨实例的生产者排他，删除协议不支持多个 active 实例。
- Manager 完成 PollingSource 首次同步（`waitForSync`）后才启动 worker。
- 不实现自定义 HealthChecker；通过启动打点日志（9.2.1）确认已恢复处理。NFR-05 是待压测目标，实际恢复时间还受首次同步、队列积压、API 和外部服务可用性影响，不是重启时限保证。

## 9. 配置、可观测性与运行边界

### 9.1 配置与权限 <a id="十二配置与权限"></a>

#### 9.1.1 配置项 <a id="121-配置项"></a>

| 配置项 | 默认值 | 来源 | 说明 |
|--------|--------|------|------|
| `--workers` | 6 | flag（全局） | 各 controller 使用的 worker goroutine 数 |
| `--poll-period` | 10s | flag（全局） | PollingSource list 周期 |
| `--build-info-dcg-prune-grace` | 3×pollPeriod | flag | dcg 缓存 tombstone 宽限期（4.4） |
| `--rpmrepo-ready-retry-limit` | 3 | flag | 过程仓/bootstrap 仓 XML 连续解析失败的停止阈值（E-29）；暂时缺失、查询/下载失败不受该阈值限制，确定性配置或权限错误立即停止 |
| `--snapshot-ready-retry-limit` | 3 | flag | 当前 Snapshot 查询连续失败计数升级阈值（E-30）：连续失败达阈值触发 condition `SnapshotUnavailable` + BuildInfo 停止派发，按 5.5 等待已有 Job 全部终态后写 `Completed`；本轮 GET 成功自动清零 |
| `--specfile-cache-size` | 10000 | flag | 全局 spec 文件内容 LRU 缓存容量上限（B.11）：两层 key（`commitID`→`specFileName`），超限按 LRU 淘汰 |
| `gitServer.internalURL` | `http://git-server:8080` | Config/services | Git Server 管理地址（共享客户端 `pkg/clients/gitserver`） |
| `--git-server-timeout` | 30s | flag | 单次 git-server HTTP 请求超时 |
| `--git-server-retry` | 3 | flag | git-server 请求尝试次数上限 |

框架级重试沿用全局配置：快速退避 `--controller-max-retries`（默认 15），慢速退避 `--controller-slow-retry-*`（默认 30s 起 2 倍增长至 15m 封顶、`[0.8, 1.2]` 抖动，见 6.5）。409 冲突与 Unknown 不做进程内重放重试（8.2.2/8.2.3），无对应配置项。apiserver 查询的进程内重试上限为固定代码常量 3 次，无独立配置项（区别于 git-server 的 `--git-server-retry`，E-02）。

#### 9.1.2 权限 <a id="122-权限"></a>

apiserver 权限以 B.1 资源访问矩阵为准；本控制器不访问 Runner；single 只读 Artifact Manager 的稳定发布入口及所需 RPM 元数据，不调用物化、发布或删除接口。git-server 仅调用 A.2 的只读 ExecCommand。



### 9.2 可观测性 <a id="十一可观测性"></a>

#### 9.2.1 日志字段 <a id="111-日志字段"></a>

结构化日志公共字段：`controller=buildinfo`、`key`（`{namespace}/{name}`）、`buildinfo_uid`、`phase`（原/新）、`resourceVersion`、`result`、`retries`、`duration`、`error`；按需附加：`spec_name`、`job_name`、`repo`（仓库名，解析/补源相关日志）、`git_server_method`。不记录 spec 全量内容、Job payload 与任何凭据。

启动打点：进程内首次 reconcile 完成后输出 `controller=buildinfo event=reconciled-after-start key=<ns/name> phase=<phase>`，每进程一次，用于部署后活性确认。

#### 9.2.2 指标 <a id="112-指标"></a>

经 `pkg/metrics.NewCounter` 注册无标签 Counter（禁止以 spec 名、仓库名等高基数值作标签）：

| 指标 | 统计时机 |
|------|---------|
| `build_info_controller_phase_transitions_total` | phase 写入成功（含 Unknown 确认成功）后 |
| `build_info_controller_conditions_total` | condition upsert/remove 落盘成功后 |
| `build_info_controller_conflict_requeues_total` | 409 延迟重入返回时 |
| `build_info_controller_unknown_writes_total` | 写入返回 Unknown 进入确认读取时 |
| `build_info_controller_job_create_total` | Job 创建请求发出时 |
| `build_info_controller_job_create_failures_total` | Job 创建最终失败（含 Unknown 确认不存在）时 |
| `build_info_controller_dispatch_total` | 下发成功回写后（区分不出 bootstrap/重建，仅计数） |
| `build_info_controller_bootstrap_break_total` | 破环点选定（含运行期追加）落盘后 |
| `build_info_controller_edge_added_total` | 运行期补边落盘后按补入边数计 |
| `build_info_controller_specdepends_cache_hits_total` | per-BuildInfo specDepends 缓存命中（Processing 步骤 2.2 读取直接复用，未触发重组装；Pending 步骤 0 每轮重组装不计入）时 |
| `build_info_controller_specfile_cache_hits_total` | 全局 specFile LRU 缓存命中（未触发 git-server 下载）时 |
| `build_info_controller_specdepends_fill_total` | 步骤 0 组装完成一轮时 |
| `build_info_controller_rpmmeta_source_refresh_total` | RpmMetaSources 任一层重新下载解析完成时 |
| `build_info_controller_gitserver_request_failures_total` | git-server 请求最终失败（重试耗尽）时 |
| `build_info_controller_rpmrepo_unavailable_escalations_total` | RpmRepo 确定性错误或连续 XML 解析失败使 BuildInfo 停止派发，已有 Job 全部终态后成功写入 `Completed` 时（E-29） |
| `build_info_controller_snapshot_unavailable_escalations_total` | 当前 Snapshot 查询连续失败达阈值、BuildInfo 升级停止派发，按 5.5 等待已有 Job 全部终态后成功写入 `Completed` 时（E-30） |

状态变更类指标仅在写入成功或 Unknown 确认成功后统计，避免重试轮次重复计数。

#### 9.2.3 日志 reason <a id="113-日志-reason"></a>

日志 reason 与 8.1.1 condition 目录对齐；RpmRepo 可重试异常还写 `RpmRepoRetrying`，其他不写 condition 的瞬时/正常事件仅以日志 reason 出现（8.1.1「不写 condition」清单）。全集：

condition 对应的 reason 及含义以 8.1.1 为准；停止派发日志只表示进入 5.5，不表示已到终态。额外操作日志为 PhaseAdvanced、PhaseCompleted、PhaseFailed、Aborted、JobDispatched、BootstrapBroken、EdgeAdded；瞬时错误和跳过事件使用 8.1.1 的不写 condition 清单。

同一 key 相同 reason 的高频重复日志做限速/聚合（如按轮去重），防止等待类分支每轮 poll 刷日志造成风暴。



### 9.3 运行装配 <a id="二十运行装配"></a>

`buildinfo` initializer 已注册，默认随 `--controllers=*` 启用；装配依赖见第 2 节，配置见第 9.1 节，验收范围见第 11 节。

本控制器没有独立就绪接口，沿用 Controller Manager 的启动和 Source 同步流程；进程就绪不表示所有 BuildInfo 依赖已可用。当前单活动实例，重启后由持久化对象重建缓存，不能把重启恢复能力当作多副本安全保证。升级需核对 BuildInfo/BuildGraph 字段和 Job payload、Script 契约；数据或协议改变时，回滚必须先确认旧版本能正确读取和继续已有任务。


### 9.4 非功能指标 <a id="十八非功能指标"></a>

Worker 数和轮询周期属于运行配置，统一见 9.1，不作为性能达成指标。下表仅保留待验证目标；压测应记录硬件、对象规模、依赖图结构、缓存命中率、API/远端延迟及故障条件，不代表当前已经达到的 SLA。NFR-07 描述算法选择，实际耗时仍需测试。

| 编号     | 指标 | 目标值 |
|--------|------|--------|
| NFR-01 | 吞吐量 | 单 worker 每秒可处理 ≥ 10 个 BuildInfo reconcile |
| NFR-04 | `Cache.dcgDict` 内存占用 | 单 BuildInfo < 2MB（2000 spec 场景，与 NFR-06 基准一致） |
| NFR-05 | 可用性 | 控制器进程崩溃重启后，2 个 list 周期内恢复处理 |
| NFR-06 | DAG 规模 | 支持单 BuildInfo 内 ≥ 2000 个 spec 的依赖图 |
| NFR-07 | 环深度 | 支持检测和破除任意深度的环（含自环、多重环、交叉环）；SCC 分解 + 增量 Kahn 迭代剥离为多项式算法（单 SCC 总 O(V+E)，与破环点数无关），不枚举初等环、无指数风险，无需预算上限与回退分支 |

## 10. 假设与限制 <a id="二十一假设与限制"></a>

- 单副本部署；并发与恢复边界见第 8 节。
- Snapshot 生命周期与条目稳定性是输入前提，见 B.7/B.11。
- RPM 版本比较的精度边界见 C.2；rpmspec 的部署依赖与失败行为见 C.3。
- 正常等待与停止派发后的收敛均无等待超时，分别见 4.3/5.5；依赖失败计数见 4.4。

<a id="211-遗留事项"></a>

### 10.1 待实现的恢复与隔离能力 <a id="211-待实现的恢复与隔离能力"></a>

**BI-01：成功 Job 的产物不可用时，下游收敛策略待定。**

- **触发场景**：上游 Job 为 Succeeded，但 Artifact Manager 物化时返回可定位到该 Job 的清单或产物错误。RpmRepo Controller 将其记入 `skippedJobNames` 并重新组批，不纳入 `sourceJobNames`；BuildInfo Controller 当前不消费该跳过记录。
- **当前行为与影响**：仍按 6.4.5 发布确认门禁等待，不自动放行或判定下游失败。依赖该产物的下游可能永久无法派发，进而阻塞 BuildInfo Completed 与后续发布；当前不保证该异常场景自动收敛，需人工排查、处置。
- **后续待定**：明确 BuildInfo Controller 对 `skippedJobNames` 的消费契约，或引入 Manifest 查询；确定下游失败或降级策略，并补充跨组件集成测试。
- **范围**：作为后续事项跟踪，不阻塞当前版本主体开发；本版不增加 Manifest 查询、等待超时或自动降级逻辑。

**BI-02：隔离 `rpmspec` 对仓库 spec 的执行。**

- **触发场景**：BuildInfo Controller 固定调用本地 `rpmspec -P` 解析包仓库中的 spec；`%(...)` 可以运行 shell 命令，`%{lua:...}` 可以执行 Lua。`buildPayload.macros` 的 `--load` 文件也属于可执行输入。即使解析最终返回错误，宏仍可能已执行。
- **当前边界**：`rpmspec` 以 controller-manager 容器内的非 root 用户身份运行；当前 Compose 未为该服务挂载宿主机目录或 Docker socket。单次调用有 30 秒超时，但没有独立的网络、文件系统或资源隔离；超时也不能作为阻止宏产生副作用或子进程继续运行的安全保证。spec 内容可读取该容器可见的文件与环境、访问其可达的内部网络，并可能消耗资源或干扰控制进程。不能将“未使用 shell 包装 `exec.Command`”或“容器非 root”视为可信输入校验。
- **使用前提**：在隔离能力落地前，只允许解析受控可信的包仓库和宏定义；不得把允许任意用户修改的仓库内容视为安全输入。此要求是部署约束，不是代码已执行的权限检查。
- **后续方案**：按发行版和架构复用只读解析环境，每次 `rpmspec` 调用创建轻量沙箱；具体边界与恢复约束见 10.2，未实现前仍遵循上述可信包源限制。

### 10.2 按发行版和架构复用解析环境（待实现） <a id="212-按发行版和架构复用解析环境待实现"></a>

本节为目标方案，当前仍按 C.3 在 Controller Manager 容器内直接执行 `rpmspec`。本轮不新增 API 字段、启动参数或部署组件，也不把本节的隔离、缓存和恢复能力描述为已实现。

#### 10.2.1 职责与环境选择 <a id="2121-职责与环境选择"></a>

- BuildInfo Controller 保留源码读取、缺失 Source 补取、展开结果建模和依赖图计算；解析 Worker 只负责准备环境、隔离执行 `rpmspec` 和回收沙箱，不读写业务 API，不创建构建 Job。
- 以 Project 不可变的 `spec.distro` 和当前 Build 的构建架构选择解析环境；通过现有读取路径按需取得最小字段，不为每个 spec 重读 Project。`BuildInfo.spec.image` 继续作为已固化的 Job 镜像，不根据镜像名称猜测发行版，也不重新读取 Config/build-target 改写已有 BuildInfo 的镜像。
- 环境配方由运维控制，包含发行版、架构、可信基础 rootfs、软件源及固定的软件包版本。可以复用与构建镜像一致的基础 rootfs，但必须显式确认配方匹配；不能只替换宿主环境的宏文件而继续使用宿主解释器和库。
- 首版采用与目标架构一致的解析 Worker；`rpmspec --target` 只指定 RPM 目标，不承担二进制仿真。没有对应架构 Worker 时保持环境不可用，不在其他架构上静默解析；跨架构仿真不在首版范围内。

#### 10.2.2 环境准备与复用 <a id="2122-环境准备与复用"></a>

按 `(distro, arch, 配方版本)` 去重准备完整 rootfs，安装该发行版的 `rpm-build`、`openEuler-rpm-config`、Python 及配方明确列出的解析依赖。软件包安装仅发生在环境准备阶段，校验可信来源与包签名；不得由 spec 指定安装源或触发任意安装，也不自动安装全部 `BuildRequires`。

准备在独立临时目录内完成，经解释器、RPM 宏和最小 spec 展开检查后生成包版本清单及内容摘要，再原子发布为只读环境。相同配方的并发请求合并等待；半成品、失败目录及未经检查的缓存不得供解析使用。运行期不得原地升级已发布 rootfs；配方或依赖升级生成新环境身份，按固定版本或摘要恢复，不能重新安装“最新包”冒充原环境。

同一 BuildInfo 的环境身份须在首次解析前固定，并能在 Controller/Worker 重启后恢复。绑定丢失或旧版本暂不可取时暂停解析，不能自动换用新版本混合计算已有依赖图。首次绑定的持久化载体与原子确认协议需在开发前落实，不以进程内缓存代替；该要求不表示当前 BuildInfo 已有对应字段。

发行版自身缺少宏时，隔离不会自动补齐。例如匹配到的 `openEuler-rpm-config` 不提供 `%python_extras_subpkg`，应明确报告不支持；需要运维修正该发行版的解析配方或包源，不静默混装其他发行版的 RPM，不用空宏绕过错误。

#### 10.2.3 每次解析的轻量沙箱 <a id="2123-每次解析的轻量沙箱"></a>

复用的是只读 rootfs，不是上一次解析留下的可写目录或进程。每次 `rpmspec` 调用，包括缺失 Source 补取后的再次执行，都创建新的沙箱；不为每个 spec 安装软件包、拉取镜像或创建 Kubernetes Pod。Worker 可以预热并按仓库批量接收任务，但批次内每次执行仍独立隔离。

沙箱以缓存的只读 rootfs 作为根文件系统，根文件系统切换由沙箱实现负责，不限定底层机制。实施时必须同时满足以下约束（namespace 语义参见 [namespaces(7)](https://man7.org/linux/man-pages/man7/namespaces.7.html)）：

- 创建独立的 user、mount、PID、network、IPC 和 UTS namespace；挂载传播设为私有，切换根后工作目录置于新根内，关闭不需要的继承文件描述符。
- 只读挂载基础 rootfs；每次执行独享有容量限制的工作目录、`/tmp` 和必要的可写层。只提供本次 spec、宏文件和同提交的受限 Source 文件，不挂载 Controller 凭据、宿主机目录、运行时 socket 或其他任务数据；`/proc` 仅反映沙箱内进程，设备仅开放必需项。
- 准备完成后以非 root 身份执行，清除 capabilities，启用 `no_new_privs` 及受限系统调用策略；只传入固定白名单环境变量，不继承 Token、代理凭据或管理面配置。
- 解析阶段禁用外部网络。Git Server 下载和 C.3 的受限补源由 Controller 在沙箱外完成；补源后重新提交完整输入，不让 spec 自行联网取文件。
- 每次执行受独立 cgroup 的 CPU、内存、进程数限制及输出、临时磁盘容量上限约束。沿用单次 `rpmspec` 30 秒执行超时；排队及环境准备另设有界等待，不挤占执行时间，也不占住 Controller worker 长时间同步等待。
- 无论成功、失败、超时或取消，均终止并回收该沙箱的全部子进程，确认退出后卸载并清理临时空间。只杀父进程或删除目录不算回收完成；清理未确认时不交付成功结果、不复用可写层，并由后台重试回收。

Controller 观察到 Build 中止或删除、BuildInfo 终态或删除，以及进程退出时，应取消仍在进行的解析请求。Worker 对断连任务使用有限租约和执行期限兜底；Controller 按 BuildInfo UID、固定环境身份与本轮输入核验返回结果，拒绝同名重建对象、已取消轮次或不同环境的迟到结果。

#### 10.2.4 缓存、错误与恢复 <a id="2124-缓存错误与恢复"></a>

原始 spec 内容缓存继续按固定源码复用，不与环境缓存混淆。解析结果的有效性必须同时受来源仓库和 commit、spec/已补取 Source 内容、架构、项目宏及解析环境摘要约束；不能仅凭 commit 或 spec 名复用。per-BuildInfo 缓存仍按 B.11 回收，重启后的重新解析使用原环境身份；即使输入固定，时间、随机数等宏仍可能导致非确定结果，不能承诺任意 spec 都可重复。

只读环境缓存设置磁盘容量与空闲回收上限；正在执行或被活动 BuildInfo 绑定的版本不参与淘汰。回收只影响缓存，不删除受控配方与恢复所需的版本信息。Worker 重启先识别并回收遗留沙箱、卸载点和环境准备半成品，不使用可写残留恢复任务；解析本身无业务写入，可以用相同输入重试。

| 场景 | 目标处理 |
| --- | --- |
| 环境正在准备、并发槽满 | 保留当前阶段，延迟重入；不标记包失败，不长时间占用调谐 worker |
| 环境下载、Worker 通信或沙箱基础设施暂时失败 | 重试并保留诊断，不写包级 `PrepareFailed`，不使用不完整解析结果派发 Job |
| 环境映射缺失、版本无法恢复或隔离能力不满足 | 暂停需要解析的推进并报告环境级异常，修复后重试；不批量归罪于 spec，也不回退到本地执行 |
| 环境已通过检查，`rpmspec` 确定报错、输出为空或触及任务执行/资源上限 | 按 C.3 记录该来源的 `PrepareFailed` 和受限诊断，不回退原文解析；批次中其他 spec 可继续 |
| 请求取消或结果过期 | 回收沙箱、丢弃结果，不当作 spec 错误；后续按资源当前状态决定是否重新解析 |

#### 10.2.5 部署与观测边界 <a id="2125-部署与观测边界"></a>

解析 Worker 是执行隔离的职责边界，不等同于 Controller 的调谐 goroutine。Controller Manager 保持非特权，不为解析挂载宿主机 Docker/containerd socket。若部署环境不能允许容器内安全创建 namespace、挂载和 cgroup，需使用独立解析 Worker/节点提供这些能力；不得通过给整个 Controller Manager 开启特权来绕过，也不得降级为未满足上述隔离约束的执行方式。解析 Worker 不持有业务 API 凭据，环境准备所需的源凭据不得进入执行沙箱。

开发前需确定 Worker 的部署与受限通信方式、环境配方管理及首次绑定持久化协议，并验证宿主机 user namespace、seccomp/SELinux 和 cgroup 委派能力。CPU、内存、进程、输出、磁盘及并发限额应经压力测试确定，再形成具体配置契约；本设计不预设不存在的命令行参数，也不承诺固定性能提升。

观测分别记录环境准备、排队、沙箱启动、执行和清理耗时，以及环境命中、任务超限和遗留回收数量。日志可记录发行版、架构、环境摘要和来源 key，不输出完整 spec、宏文件或凭据；诊断按长度限制保存。隔离上线前仍遵循 BI-02 的可信来源约束，完成边界测试也不等于保证任意恶意代码无法利用共享内核漏洞。

## 11. 测试计划 <a id="十九测试计划"></a>

### 11.1 单元测试 <a id="191-单元测试"></a>

测试以规则章节的输入、分支和结果为断言依据，不另行定义业务语义。

| 测试组 | 覆盖点与规则位置 |
|--------|----------------|
| 事件与状态 | 4.2 Add/Update/Delete；5.1～5.4 状态迁移、预建条目、空构建集、有效 required |
| 构建集 | 6.2.2 各构建类型、父 Build 种子、仅选择直接下游（含新种子无既有 RPM 产物、多种子）而不选择传递下游；`unparsable_spec` 按 spec 名命中、多 spec 同仓库、缺失/无效项、重启重组装与缓存命中一致性，断言解析仍执行、buildRequires 边及门禁消失而 install 边保留；E-23/E-24 增量与指定增量共用的解析失败、空集和降级分支 |
| single | 稳定发布确认的 Ready/尚未发布/请求失败/损坏输入、一次确认供本批共用、无 bootstrapRepos 的配置错误、仅回填无确认请求；6.2.3 的组装、派发、repo 注入与收敛 |
| 依赖图 | 6.2.1 自环、多环、交叉环、确定性选点；6.4.2 计数及失败放宽；6.4.5 三类门禁 |
| BuildGraph | B.9 同名归属与版本校验、metadata 投影/完整加载、空图和 single、先图后状态再派发、AlreadyExists/Conflict/Unknown 分流、补边持久化、图缺失后的暂停与恢复 |
| Job 回填 | 6.4.3 多代排序、6.4.4 phase 映射、6.4.6 install 三分支和动态补边 |
| Job 构造 | B.3.1 / 8.2.3：确定性名称、AlreadyExists 身份核验、确认 GET 404、迟到写入、重启恢复、payload 与标签编码、镜像跨轮复用；E-19/E-27：架构门禁及配置缺失/恢复，覆盖 single/full、重复等待的写入次数和已有 Job 回填 |
| 停止派发 | 5.5/5.5.1、E-28～E-31：覆盖多页、旧代与构建集外 Job，Pending/Processing、零 Job/仍有运行中 Job，Conflict/Unknown、单项中止失败、分页及批次边界、重启恢复。E-31 另覆盖 YAML/顶层类型错误、脚本列表或非法名称、空 payload 默认值、诊断脱敏、Project 配置变更后的停止标记，以及 Failed 对象的轮询过滤；按对应规则断言新 Job 数量、最终状态及终态等待差异 |
| 缓存 | 4.4 生命周期与计数边界；B.9 持久化顺序；B.10 刷新与分层；B.11 命中、LRU 淘汰、补源失败 |
| 解析 | C.1～C.3 版本选择、约束比较、宏、架构归一、buildRemoves 与 rpmspec 失败不回退 |
| 写入与队列 | 6.5 所有错误分类；8.2.2 Conflict 及同轮连续写入的对象/resourceVersion 衔接（普通成功与 Unknown 确认成功）；8.2.3 Unknown 意图比较、UID 变化、确认失败及 context 取消 |
| condition 与观测 | 8.1.1 生命周期、8.1.2 FakeClock、9.2.2 指标计数时机 |

全部单测使用 go test -race。

### 11.2 集成测试 <a id="192-集成测试"></a>

- 四种构建类型从首轮 List 到 Job 派发、回填、Completed 的完整链路（第 6 节）。
- 产物异步物化后的下游放行（6.4.5）。
- E-28～E-31 的跨 Controller 收敛：按 5.5 及异常场景表断言 BuildInfo 的条件、等待边界和终态，并验证父 Build 与 RpmRepo 的结果传播；E-31 中止部分失败时仍验证整个链路。
- 8.3 各崩溃点恢复；同名删除重建隔离（8.2.3）。
- 图已写入但 BuildInfo 写失败时恢复同一 BuildGraph；常规结果回填不传输 nodes、不更新图版本；显式历史清理按 owner 和删除前置条件处理图。
- 修改 Config/build-target 不影响已有 BuildInfo 的后续 Job 镜像（B.3.1）。

#### 11.2.1 解析环境与沙箱验收（待实现） <a id="1921-解析环境与沙箱验收待实现"></a>

- 环境选择覆盖不同发行版、相同发行版不同架构、缺失映射与错误架构；验证发行版 Python ABI 和宏版本，不把 `--target` 当作仿真。
- 同配方并发只准备一次；安装失败、校验失败和进程崩溃不发布半成品；Worker 重启和环境缓存淘汰后仍按原摘要恢复，不能静默升级。环境未就绪不生成批量包失败，也不阻塞无关 BuildInfo。
- 用真实 `rpmspec` 验证 ABI、extras 子包和缺失宏错误；运行环境与包源不匹配时明确报错，不引入空宏或原文解析降级。
- 恶意 shell/Lua 宏不能读取宿主文件、Controller 凭据或其他任务数据，不能访问外网及管理面；工作目录、文件描述符、符号链接及 `/proc` 均不能绕过根目录边界。
- CPU/内存/进程/输出/磁盘超限、后台派生进程、请求取消和 Worker 崩溃均能回收；未完成清理不交付成功，孤儿沙箱在重启后被识别并清理，后续任务不观察到前次写入。
- 缺失 Source 在沙箱外按同 commit 补取，再执行使用新沙箱；内容、项目宏或环境摘要不同不能命中旧解析结果。BuildInfo 同名重建、中止和删除时丢弃旧请求的迟到结果。
- 分别测量冷准备、热环境解析及多 BuildInfo 并发吞吐，验证没有逐 spec 安装依赖或创建 Pod，也没有为提高吞吐复用可写沙箱。


### 删除收敛验收

Completed 对象仍入队；单独删除 BuildInfo、父 Build 未删除；父 Build 已缺失时仍可清理所属子对象；RpmRepo 未排空时图可删除但 Job 保留；图失败/删除中不阻塞 Job 分支；中止后重新读取终态；等待 Job 归档与 OldJob 清理；失败分页不作为空列表；BuildGraph owner UID 核验；两条分支都完成才移除 finalizer，并保留业务状态及其它 finalizer；重启后的完整扫描及检查点等待。

## 附录 A：类型化客户端与 Fake（在 buildinfo controller 内实现） <a id="四类型化客户端与-fake在-buildinfo-controller-内实现"></a>

框架不新增完整类型化 CRUD；由 buildinfo controller 包自行实现，资源 × 方法 × 路径 × 权限 × 用途的唯一清单见 B.1。业务与删除能力统一在 `client.go` 中声明于 `Client` 并由 `apiClient` 实现，对应测试集中在 `client_test.go`。

### A.1 apiserver Client 接口与路径约定 <a id="41-apiserver-client-接口与路径约定"></a>

```go
package buildinfo

type Client interface {
    // BuildInfo（主资源）
    GetBuildInfo(ctx context.Context, namespace, name string) (*ebsv1.BuildInfo, error)
    // UpdateBuildInfoStatus 走 /status：写 BuildInfo.status，不携带依赖图，
    // apiserver 保留旧 spec；specDepends 不落库，不修改 spec；删除时仅通过主资源 PUT 移除自身 finalizer
    UpdateBuildInfoStatus(ctx context.Context, obj *ebsv1.BuildInfo) (*ebsv1.BuildInfo, error)

    // metadataOnly=true 时使用 includeFields=metadata，完整读图时不设置投影。
    GetBuildGraph(ctx context.Context, project, name string, metadataOnly bool) (*ebsv1.BuildGraph, error)
    CreateBuildGraph(ctx context.Context, project string, obj *ebsv1.BuildGraph) (*ebsv1.BuildGraph, error)
    UpdateBuildGraphStatus(ctx context.Context, obj *ebsv1.BuildGraph) (*ebsv1.BuildGraph, error)

    // Job（创建 + 按 label list 回读 + 创建 Unknown 按确定性名称 GET 确认）
    CreateJob(ctx context.Context, project string, obj *ebsv1.Job) (*ebsv1.Job, error)
    GetJob(ctx context.Context, project, name string) (*ebsv1.Job, error)
    AbortJob(ctx context.Context, project, name string, uid types.UID, reason string) (*ebsv1.Job, error)
    ListJobs(ctx context.Context, project string, selector labels.Selector, includeFields ...string) ([]ebsv1.Job, error)
    ListOldJobs(ctx context.Context, project string, selector labels.Selector, includeFields ...string) ([]ebsv1.Job, error)

    // 只读依赖
    GetBuild(ctx context.Context, project, name string) (*ebsv1.Build, error)
    GetRpmRepo(ctx context.Context, project, name string) (*ebsv1.RpmRepo, error)
    GetSnapshot(ctx context.Context, project, name string, includeFields ...string) (*ebsv1.Snapshot, error)
    GetProject(ctx context.Context, project string) (*ebsv1.Project, error)
    GetScript(ctx context.Context, name string) (*ebsv1.Script, error)
    // 读取并反序列化配置，同一 Job 创建批次共享解析结果。
    GetBuildResourceContent(ctx context.Context) (*ebsv1.BuildResourceContent, error)

    // 删除清理；CleanupTarget 保存 Resource 和 Name，Project 由调用方传入。
    FinalizeBuildInfo(context.Context, *ebsv1.BuildInfo) error
    DeleteCleanupChild(context.Context, string, CleanupTarget, metav1.Object) error
}
```

资源访问路径与用途统一见 B.1。HTTP 实现复用共享 client 的 `Get` / `GetWithFields` / `ListPage` / `ListProjectPage` / `Create` / `UpdateStatus` / `PostSubresource` 等能力；写请求使用对象 `metadata.resourceVersion` 触发乐观锁。Config 的业务内容由 apiserver 在创建、更新时完整校验，类型化适配方法负责读取、响应校验和反序列化，本轮新 Job 共享已解析配置。

`ListJobs` 与 `ListOldJobs` 共用分页读取和响应校验；不传字段选择时返回完整对象。`cleanup.go` 按第 3 节的字段投影和完整分页规则组合清理目标，保留列表对象供条件写入使用。

删除清理复用 `AbortJob`，传入列表中 Job 的 Project、名称、UID 和 `reason=BuildDeleted`，沿用响应身份与终态校验；中止后下一轮重新 List，确认终态再删除。中止失败或结果未知时保留清理 finalizer，并基于下一轮列表的最新状态继续处理。

清理读取复用 `GetBuildGraph(..., true)`、`ListJobs`、`ListOldJobs` 和 `GetRpmRepo`，沿用类型化客户端的响应校验、完整分页及 `ErrNotFound` 契约；不单独 GET Job/OldJob。`CleanupReady` 判断归属 `cleanup.go`，客户端只负责读取 RpmRepo。

**写错误契约**：`UpdateBuildInfoStatus`、`CreateJob`、`CreateBuildGraph` 与 `UpdateBuildGraphStatus` 的失败必须返回可由 `errors.As` 识别的 `WriteError`，Controller 不解析错误文本或底层 HTTP 状态自行推断 Outcome。BuildGraph 的同名创建冲突和结果未知确认优先按 B.9 处理：

```go
var writeErr *apiserver.WriteError
if errors.As(err, &writeErr) {
    outcome := writeErr.Outcome // NotSent / Rejected / Unknown
}
```

- `NotSent`（请求未发出）：按错误原因分类——本地输入/对象类型/序列化等客户端校验错误为 PermanentError；临时网络错误为可重试错误；无法证明是否发送时不得返回 NotSent，必须归为 `Unknown`；
- `Rejected`（收到明确响应）：按 HTTP 状态码分类（6.5），无需确认；
- `Unknown`（无法确认写入结果，如请求发出后连接中断、响应超时或无法解析）：必须先按 8.2.3 执行确认读取，**不允许重放旧请求**，仅基于最新对象重新计算；
- 读取方法不返回 `WriteError`，但必须保留 `apierrors.IsNotFound` / `IsConflict` / `IsUnauthorized` / `IsForbidden` / `IsTooManyRequests` 判定能力；404 → 哨兵错误 `ErrNotFound`（调用方区分"不存在"与"查询失败"）；5xx/网络 → 普通 error（退避重试）；2xx 但响应为空、解码失败、类型错误或缺少 UID/resourceVersion → 内部临时错误；
- `UpdateBuildInfoStatus` 必须验证成功响应非 nil、UID 与请求对象一致、resourceVersion 非空；任一成功响应异常都包装为 `Unknown`。

### A.2 git-server 客户端 <a id="42-git-server-客户端"></a>

```go
// 本轮从服务配置取得地址，使用固定地址的客户端。
gitServer gitserver.GitServerClient
```

- 共享接口包含同步任务发布、同步状态检查、Commit 解析和命令执行；本控制器仅调用 `ExecCommand`，在已就绪的本地镜像上执行只读命令并获取 stdout。镜像定位由 git-server 服务端按仓库 key 完成，客户端不持有 storePath。6.2.2 spec 下载使用 `git ls-tree --name-only <commitID>` 枚举仓库根目录 spec 文件、`git show <commitID>:<path>` 读取内容。请求中的 `repo` 必须是 `Snapshot.spec.packageRepos` 对应仓库的原始 `url`，`commitID` 取自 `status.packageRepoStatuses`；`cloneURL` 只用于 Job payload 的 `clone_url`，不能传给 `/command`；
- **不做就绪判定、不发布同步任务**：镜像同步任务发布与新鲜度等待由 Snapshot Controller 在 Snapshot 解析期完成，本控制器直接复用其同步完成的本地镜像；
- 请求错误按性质二分：网络/超时/5xx 类瞬态失败使本轮组装不完整，保持 Pending；git 内容缺失或 spec 解析失败类确定性失败按仓库/spec 降级，记录 PrepareFailed 条目，其余可用 spec 继续处理。`incremental` 与 `specified` 采用相同规则。
- 地址取自 `Config/services` 的 `gitServer.internalURL`；保留 `--git-server-timeout` / `--git-server-retry`（见 9.1.1）。同轮 Git 与 Artifact 请求共享一次配置读取，客户端固定地址和错误分类见 [服务配置消费规则](data-models~config.md#45-controller-manager-消费与更新边界)。

### A.3 稳定发布入口客户端 <a id="43-稳定发布入口客户端"></a>

BuildInfo 的 `checkReleasePublished(ctx context.Context, baseURL string) (bool, error)` 通过独立 HTTP Client 探测发布入口，测试可替换 Transport。baseURL 已按 Config 中的 internalURL 与安全目标路径解析；成功可用返回 true,nil，仅明确 ReleaseNotPublished 返回 false,nil，其余返回分类错误，不返回 false,nil 掩盖故障。响应校验、读取上限和调用频率以 6.2.3 第 3 条为准。单元测试覆盖三种结果及 context 取消。

### A.4 Fake <a id="44-fake"></a>

包内 Fake 实现上述客户端边界，支持身份/版本冲突、异常成功响应、写入已持久化但响应丢失、确认读取失败与完整分页。仅测试使用，不形成生产接口层。资源特有的断言及故障注入场景统一见测试计划。

## 附录 B：数据契约 <a id="十六核心算法细则"></a><a id="十五数据契约"></a>

本章给出 BuildInfo Controller 触达的全部资源的字段级数据契约。**字段以 [data-models.md](data-models.md) 为准**（Go 类型以 `api/ebs/v1` 为准）；JSON 线格式字段名为 camelCase。

### B.1 资源访问矩阵 <a id="151-资源访问矩阵"></a>

依赖的 API 统一经 A.1 的类型化 `Client` 适配层访问 ebs-apiserver。下表集中定义各资源的 HTTP 路径、权限与用途；接口签名及共享客户端能力不在此重复。字段消费明细见后续小节。

| 资源 | client 方法 | apiserver 路径 | 访问权限 | 用途 |
|------|-----------|---------------|----------|------|
| `BuildInfo` | `GetBuildInfo` / `UpdateBuildInfoStatus` / 清理适配器 | `GET /apis/ebs/v1/projects/{project}/buildinfos/{name}`、`PUT .../{name}/status`、`PUT .../{name}`；全局 GET 由 PollingSource 执行 | **读写** | 业务状态更新；删除时清理子资源并通过主资源 PUT 移除自身 finalizer |
| `BuildGraph` | `GetBuildGraph` / `CreateBuildGraph` / `UpdateBuildGraphStatus` / 公共清理适配器 | `/apis/ebs/v1/projects/{project}/buildgraphs`、`/{name}`、`/{name}/status` | **读写**（get + create + /status 写 + delete） | 持久化依赖图；BuildInfo 删除时核验 owner 后条件删除 |
| `Job` | `CreateJob` / `GetJob` / `ListJobs` / `AbortJob` / 公共清理适配器 | `/apis/ebs/v1/projects/{project}/jobs`、`/{name}`、`/{name}/abort` | **读写**（创建、读取、POST /abort、条件删除） | 派发和回填；中止及 BuildInfo finalizer 清理 |
| `OldJob` | `ListOldJobs` / `DeleteCleanupChild` | `/apis/ebs/v1/projects/{project}/oldjobs`、`/{name}` | **读写**（list/delete） | 完整分页扫描本轮归档，条件删除并等待数据清理完成 |
| `Build` | `GetBuild` | `/apis/ebs/v1/projects/{project}/builds/{name}` | **只读** | parentAbortGuard 按名读取本轮父 Build；步骤 0 使用已固化的 `spec.packages`，不查询历史 Build；字段消费明细见 B.5 |
| `RpmRepo` | `GetRpmRepo` | `/apis/ebs/v1/projects/{project}/rpmrepos/{name}` | **只读** | 仅非 single 读取同名对象，供发布失败守卫、依赖裁决和 payload 仓库地址使用；本轮复用，字段消费见 B.4。single 的稳定发布入口见 6.2.3 |
| `Snapshot` | `GetSnapshot` | `/apis/ebs/v1/projects/{project}/snapshots/{name}` | **只读** | 仅读取本轮同名 Snapshot，用 `spec.packageRepos[].url` 与 `status.packageRepoStatuses[].commitID` 定位 git-server 命令输入，`cloneURL` 用于 Job payload；其 GET 失败计入连续失败计数，达阈值按 E-30 收口；字段消费明细见 B.7 |
| `Project` | `GetProject` | `/apis/ebs/v1/projects/{project}` | **只读** | 以 `includeFields=metadata,status.phase` 每轮读取一次，用于终止守卫和 Artifact Manager 实例选择；字段消费见 B.6 |
| `Config/build-resource` | `GetBuildResourceContent` | `/apis/ebs/v1/configs/build-resource` | **只读** | 本轮 Job 批次共享资源规则；合并规则见 [Config 设计](data-models~config.md) 3.2，读取失败与恢复见 E-27 |
| `Config/services` | 公共服务配置提供者 | `GET /apis/ebs/v1/configs/services` | **只读** | 同轮 Git Server 与 Artifact Manager 请求共用一次配置读取，见 A.2 |
| `Script` | `GetScript` | `GET /apis/ebs/v1/scripts/{name}`（集群级） | **只读** | 本轮首次创建 Job 前读取所选脚本，将响应的 name/UID/resourceVersion 写入新 Job 的单元素 `spec.scriptRefs`；读取失败不创建 Job |

### B.2 BuildInfo（读写，主资源） <a id="152-buildinfo读写主资源"></a>

#### B.2.1 metadata（本 controller 消费的字段） <a id="1521-metadata本-controller-消费的字段"></a>

| 字段 | 类型 | 消费点 |
|------|------|--------|
| `metadata.name` | string | 与父 Build 同名，用于队列 key 和子资源关联；Job 的确定性名称另见 B.3.1 |
| `metadata.namespace` | string | 即 project；Job 创建/查询、Build/RpmRepo/Project 查询的命名空间 |
| `metadata.resourceVersion` | string | 乐观锁；409 冲突延迟重入重算、Unknown 确认读取（8.2.2/8.2.3） |
| `metadata.creationTimestamp` | metav1.Time | 不消费（仅 Job 侧用于多代 Job 排序，见 B.3.2） |

#### B.2.2 spec <a id="1522-spec"></a>

specDepends 作为内存解析视图，不写 BuildInfo.spec；组装与缓存规则见 6.2.2/B.11，公共字段以 [数据模型](data-models.md) 为准。

`BuildInfoSpec.BootstrapRepos: []BootstrapRepo`：Build Controller 创建 BuildInfo 时从 `Project.spec.bootstrapRepos` 深拷贝写入，已有 BuildInfo 不覆盖（data-models.md「BuildInfoSpec」）；本 controller **只读**、不参与组装（非步骤 0 组装对象）——Job payload `repo` 注入来源之一（按声明顺序，见 B.3.1）；上游 repo 源更新不触发本工程 spec 重新构建。

`BuildInfoSpec.Image: string`：创建时由 Build Controller 解析并固化，必填且不可修改；本控制器直接用于 Job 镜像，不再读取 Config/build-target。tag 与 digest 的内容固定边界见 [Config 设计](data-models~config.md)。

`BuildInfoSpec.BuildPayload: string`：Build Controller 创建 BuildInfo 时从 `Project.spec.buildPayload` 深拷贝写入，已有 BuildInfo 不覆盖（与 BootstrapRepo 同一固化语义，data-models.md「BuildInfoSpec」）；本 controller **只读**，BuildInfo 生命周期内不随 Project 后续变更。其 YAML 输入用于 `prefer` 建边选择与逐 Job 计算（C.1/B.3.1）、`macros` spec 解析（C.3）、`unparsable_spec` 依赖覆盖（6.2.2），并提供 Job payload 的已识别配置（B.3.1）；`preinstall` 原样下发，由默认构建脚本在 `dnf builddep` 前处理；`use_kmod_libs`、`use_git_lfs`、`use_root`、`use_xz` 和 `unuse_gcc_secure` 列表按包仓库名匹配后转为单 Job 的可选布尔标记。未识别字段不下发，Job `spec.resources` 不取自本字段（由 Config/build-resource 解析，见 B.3.1）。YAML 解析失败或顶层不是 map 不得按空配置继续，按 E-31 写停止标记；空字符串仍表示未配置。

`BuildInfo.spec.buildPayload.rpmbuild_script` 可选择全局 Script；未配置或为空时固定选用 `rpmbuild`。BuildInfo Controller 在每轮前置校验此字段的字符串类型和 DNS subdomain 名称，不等到首个可派发 spec；错误按 E-31 停止派发。校验通过后，本轮首次需要创建 Job 时读取 Script；同一轮创建的 Job 共用观察到的 name、UID、resourceVersion，下一轮重新读取。确认已存在 Job 时不读取 Script。Script GET 的暂时失败仍按读取错误重试，不视为 buildPayload 配置错误。`rpmbuild_script` 不下发到 Job payload。观测值不锁定 Runner 执行时的脚本正文。

`SpecDepend` 字段（控制器内部类型，不属于公共 API：`*.spec` 解析产物与 per-BuildInfo 缓存条目类型，C.3/B.11；下表"消费点"同时标注了组装时的来源；条目取自缓存命中的 specDepends 内存视图）：

| 字段 | Go 类型 | 本 controller 消费点 |
|------|------|----------------------|
| `repoName` | string | Job payload 注入：定位当前 Snapshot `packageRepoStatuses[repoName]` 取 `cloneURL`/`commitID`（见 B.3.1；其余为溯源信息） |
| `specName` | string | 不消费（以 map key 为准；payload `spec_name` 取 map key，见 B.3.1） |
| `specFileName` | string | Job payload 注入 `spec_file_name`（见 B.3.1） |
| `version` | string | 写入 `DcgNode.Version`（展示/溯源，不参与调度判定；空按 `"NA"`） |
| `release` | string | 不消费（version 已含完整 epoch:version-release） |
| `epoch` | string | 不消费 |
| `exclusiveArch` | []string | **架构白名单过滤**：目标架构（`Build.spec.arch`）不在列表内 → 该 spec 标 `ArchUnsupported`，不提交 Job，下游按 E-17 自判规则处理（见 E-19）。**未声明/空列表在步骤 0 解析期归一为默认架构全集 `defaultExclusiveArch`**（见 C.3，运行期不出现空列表，无"免查询快路径"——父 Build 由 parentAbortGuard 同轮查询持有、arch 直接复用） |
| `provides` | []string | 不消费（建边/反查的数据源为 RpmMetaSources providesInfo——仓库 XML 解析产物，C.1/B.10；本字段为 C.3 spec 解析留存产物，无消费点） |
| `requires` | map[string]VersionConstraint | **install 边建边输入**（安装期依赖）：与 RpmMetaSources RpmRepo 层中同 specName 的 `RpmMeta.requires`（rpm 真实运行时依赖，B.10 解析生成——RpmRepo 不再存储 RpmMeta）取**并集**构成 install 依赖集，同名依赖版本约束按交集收紧（权威定义见 C.1「install 边建边」；残余由 6.4.6 运行期补边兜底） |
| `buildRequires` | map[string]VersionConstraint | **建边发起方**：版本感知反查 providesInfo，命中本批 spec 则建边；同时为构建依赖统一存在性裁决（6.4.1 条件 2）的校验对象（剔除 buildRemoves 后逐项两阶段匹配，缺失 → `RpmDependsMissing`） |
| `buildRemoves` | map[string]VersionConstraint | 构建依赖统一校验的排除项（以 `-` 开头的 BuildRequires，非依赖，校验时剔除） |

#### B.2.3 status（本 controller 唯一写入方） <a id="1523-status本-controller-唯一写入方"></a>

| 字段 | 写入契约 |
|------|----------|
| `status.phase` | Pending → Processing → Completed；配置失败为 Failed，中止为 Aborted |
| `status.conditions` | 对象级诊断及停止派发标记，见 8.1.1 |
| `status.specResults` | 来源 key、统一状态及字段定义见 [数据模型](data-models.md#buildinfostatus)；创建 Job 前持久化完整已解析构建集及准备失败条目 |

Job 回填从不可变 payload 的 package_name、spec_file_name 拼接 key，再核验条目 specName 与已验证 Job 的 spec 身份。
字段缺失或不匹配仅记录异常，不猜测 key，不覆盖 PrepareFailed 条目。
依赖计算使用每轮临时 specName→key 索引；索引不落库，重启从结果重建。

### B.3 Job（创建 + 按 label list 回读） <a id="153-job创建--按-label-list-回读"></a>

#### B.3.1 创建时写入的字段（`dispatchSpec` / `jobForSpec`） <a id="1531-创建时写入的字段dispatchspec--jobforspec"></a>

**Job 命名与创建幂等**：

- 创建身份为 `(BuildInfo.UID, specName, dispatchGeneration)`。派发代次从 1 开始，取回填既有 Job 后的 `DispatchCount + 1`；同一代的重试、Unknown 确认和 AlreadyExists 沿用均不增加代次。新创建的 Job 在本轮内存态确认，整批合并写入 status；落盘失败由下轮 List 回填。
- hash 输入固定为 `json.Marshal([]string{string(buildInfo.UID), specName, strconv.FormatInt(dispatchGeneration, 10)})` 的字节结果；使用 SHA-256，新建 Job 只取摘要前 8 字节，输出 16 位小写十六进制字符串。不得加入时间、resourceVersion、随机数或会变化的 payload。
- Job 名为 `EncodeSpecName(specName) + "-" + hash`；派发代次仅参与 hash 计算，不直接显示在名称中。`EncodeSpecName` 不添加固定前缀；通常保留 ASCII 字母数字和非末尾的 `-`、`.`，其余 UTF-8 字节转义为 `_HH`（大写十六进制）。为保证标签首字符合法，以非字母数字或字面 `X` 开头时，首字节转义为 `X_HH`；`_` 本身及末尾的 `-`、`.`同样转义。编码可逆，当前暂不处理超长名称。
- Job annotation 写入 `ebs.io/dispatch-generation`（十进制字符串）和从 Project 固化的 `ebs.io/artifacts`（未配置时为 `default`），原始 specName 由 spec label 可逆解码得到。创建成功、Unknown GET 命中和 AlreadyExists GET 命中时，核验 namespace、build/spec labels、派发代次 annotation 及基于 BuildInfo UID 重算的名称；不匹配返回 PermanentError，不覆盖对象、不另起随机名称。只接受不显示代次的 16 位 hash 名称。AlreadyExists 的核验沿用优先于通用 Conflict 重入规则；确认读取失败按读取错误分类返回。
- **AlreadyExists 后 GET 返回 404**：返回可重试错误，由框架退避重新入队；不得套用主对象 NotFound 的结束规则，也不增加派发计数。后续重新调和仍需该代 Job 时，使用同一创建身份和名称，不生成替代名称；是否允许再次创建仍遵循停止派发及终态守卫。
- 重启后通过完整 List 回填已有 Job；确定性命名 Job 按派发代次 annotation 和基于 BuildInfo UID 重算的名称核验，DispatchCount 至少恢复到已确认的最大派发代次，不因旧代 Job 被清理而回退。未找到本次目标代时再次计算同名 Job，保证同一创建身份不会生成第二个名称。缺少派发代次 annotation 的 Job 不参与身份匹配，也不作为同名创建冲突的可沿用对象。

一次完整生命周期后的 Job 实例（行内注释标注各字段写入方）：

```yaml
apiVersion: ebs/v1
kind: Job
metadata:
  uid: 7f3a2b10-9c4e-4d21-8b6a-1e5f0a2c3d44         # apiserver 写入
  name: ${jobName}                                  # controller：specName-hash，见下方命名规则
  namespace: ${project.metadata.name}               # controller：同 BuildInfo
  resourceVersion: "102457"                         # apiserver 写入
  generation: 1                                     # apiserver 写入
  creationTimestamp: "2026-09-01T08:30:15Z"         # apiserver 写入（多代 Job 排序主键，见 7.4.4）
  labels:                                           # controller：G-08 五 label
    ebs.io/build-name: ${build.metadata.name}
    ebs.io/spec-name: ${EncodeSpecName(specName)}   # controller：可逆编码的 specName
    ebs.io/package-name: ${本轮组装的 specDepends[${specName}].repoName}   # controller：spec 所属包仓库名（= Snapshot.spec.packageRepos[].name；值按 labels.md 第 7 节编码后写入，非原样 repoName）
    ebs.io/target-arch: ${build.spec.arch} # controller：同 Build.spec.arch
  annotations:                                      # controller：创建身份
    ebs.io/dispatch-generation: "${dispatchGeneration}"
    ebs.io/artifacts: "${project.metadata.annotations['ebs.io/artifacts'] 或 default}"
spec:
  priority: ${build.spec.priority}                  # apiserver 创建 Build 时补齐：社区 5、个人 0
  runtime: ct                                       # controller 常量；apiserver 同值兜底
  runtimeSpec:
    image: ${buildInfo.spec.image}                   # 复用创建 BuildInfo 时固化的镜像
    networkMode: host                                 # controller：构建容器使用宿主机网络
  timeoutSeconds: 10800                             # controller 常量（3 小时）；apiserver 同值兜底
  resources:                                        # controller：查集群级 Config/build-resource 解析（逐层覆盖见 15.3.1 契约表）
    requests:
      cpu: "8"
      memory: 16Gi
    limits:                                         # 各级 limit 缺省取同级 request（data-models~config.md 3.2）
      cpu: "16"
      memory: 32Gi
  nodeSelector:
    ebs.io/runner-arch: ${build.spec.arch}                     # controller：Build.spec.arch
  payload: |                                        # controller：构造 JSON 字符串（见下方"payload 构造契约"）
    {"spec_name":"example","spec_file_name":"example.spec","repo":[{"url":"http://.../repositories/{project}/builds/{buildName}/<uid>/","priority":10},{"url":"http://.../everything/aarch64","priority":99}],"origin_url":"https://atomgit.com/src-openeuler/example.git","origin_ref":"refs/heads/master","clone_url":"git-server:///git/atomgit.com/src-openeuler/example.git","commit_id":"<commit>"}
status:                                             # 创建时恒 Pending/Pending（apiserver 强制覆写）；以下值为执行侧回写示例
  phase: Pending
```

**controller 显式填充的字段**：

| 字段 | 取值 | 契约说明                                                                                                                          |
|------|------|-------------------------------------------------------------------------------------------------------------------------------|
| `apiVersion` / `kind` | `ebs/v1` / `Job` | 固定值（`ebsv1.SchemeGroupVersion` / TypeMeta）                                                                                    |
| `metadata.name` | `{EncodeSpecName(specName)}-{hash}` | 确定性命名及同名核验见本节命名规则；冲突或超时后不得改用随机名称 |
| `metadata.namespace` | BuildInfo 所在 namespace | 与 BuildInfo 同 project                                                                                                         |
| `metadata.labels["ebs.io/build-name"]` | 父 Build 名（= `BuildInfo.metadata.name`） | G-08 必写；list 过滤、状态归属的依据                                                                                                       |
| `metadata.labels["ebs.io/spec-name"]` | `EncodeSpecName(specName)` | G-08 必写；回填时先解码，再按原始 specName 归组 |
| `metadata.labels["ebs.io/package-name"]` | `specDepends[specName].repoName`（= `Snapshot.spec.packageRepos[].name`，spec 所属包仓库名）按 labels.md 第 7 节使用与 spec-name 相同的编码，超过 63 字符时截断并去掉末尾的 `-`/`_`/`.`；不写同名 annotation | G-08 必写；必填归属标签（新建 Job 缺失不可创建，值语法由 apiserver 校验，labels.md 第 7 节）；供工程详情按软件包查询 Job 构建历史（同一仓库多 spec 共享同值）；本控制器查询不消费（list 仅按 build-name/spec-name，7.2.1） |
| `metadata.labels["ebs.io/target-arch"]` | `Build.spec.arch` | G-08 必写；RpmRepo 候选 Job 的目标架构校验字段，见 [RpmRepo Controller 设计](controller-manager~rpmrepo-controller.md) 第 5 节 |
| `metadata.annotations["ebs.io/dispatch-generation"]` | 十进制派发代次 | 与基于 BuildInfo UID 计算的 Job 名共同核验创建身份；资源配置来源不写入 Job annotation，调度以 `spec.resources` 为准 |
| `metadata.annotations["ebs.io/artifacts"]` | Project 选定的实例名；缺省为 `default` | 创建时固化，Runner 据此选择日志和产物上传地址，创建后不可修改 |
| `spec.priority` | `Build.spec.priority` | 从本轮已读取的父 Build 传递；apiserver 创建 Build 时按工程类型补齐默认值（社区 `5`、个人 `0`）。所有构建类型及重派发 Job 均沿用相同值，不在 BuildInfo spec 中重复保存 |
| `spec.runtime` | `"ct"` | 常量；apiserver `SetDefaults_Job` 同值兜底（见下"apiserver 默认与覆写"）                                                                      |
| `spec.runtimeSpec` | `{"image": BuildInfo.spec.image, "networkMode":"host"}` | RawExtension；镜像直接取自 BuildInfo.spec.image，同一 Build 的所有 Job 使用相同引用。Runner 按所选 Docker/containerd 后端配置宿主机网络，运行时契约见 [Runner 设计](runner.md) |
| `spec.scriptRefs` | 创建时 Script 的 name、UID、resourceVersion，当前写入一个元素 | 从 `buildPayload.rpmbuild_script` 选名，未配置时使用 `rpmbuild`；GET Script 后写入观测值，不下发 `rpmbuild_script` 到 Job payload。读取失败不创建 Job；观测值不锁定 Runner 执行时的正文 |
| `spec.timeoutSeconds` | `10800` | 常量（3 小时）；apiserver `SetDefaults_Job` 同值兜底                                                                                     |
| `spec.resources` | 按解析结果填写 `requests` 与 `limits` 的 `cpu`/`memory`（均深拷贝写入） | 创建 Job 时 GET `Config/build-resource` 并解析 `spec.content`；配置不可用时按 E-27 暂停本轮新 Job 派发，恢复后继续。内容按 `default` → `packages[specName].default` → `packages[specName].arches[arch]` 逐字段覆盖（[构建配置设计](data-models~config.md#32-匹配与校验)） |
| `spec.nodeSelector` | `{"ebs.io/runner-arch": Build.spec.arch}`；门禁构建另加 `ebs.io/pool=gating` | 用途取父 Build 固化的 `ebs.io/build-purpose`，不读取 Project 当前标签；所有类型及重派发一致 |
| `spec.tolerations` | 普通构建为空；门禁构建为 `key=ebs.io/dedicated,value=gating,operator=Equal,effect=NoSchedule` | 与资源池选择器共同作用；门禁 Job 同时携带 `ebs.io/build-purpose=gating` 标签，约定见 [标签文档](labels.md#34-门禁构建用途) |
| `spec.payload` | 构造 JSON 字符串（见下"payload 构造契约"） | 按白名单解析 `BuildInfo.spec.buildPayload` 并填充派生字段                                                                                        |
| `status.phase` / `status.stage` | `"Pending"` / `"Pending"` | 初始状态；apiserver `PrepareForCreate` 强制覆写同值（服务端为权威）                                                                              |

**payload 构造契约**：

1. **输入与白名单**：`BuildInfo.spec.buildPayload`（Build Controller 创建时从 `Project.spec.buildPayload` 固化，见 B.2.2）经前置校验并 YAML 解码 → map；解析失败或非 map 按 E-31 停止派发，不回退 `{}`。从空 Job payload 开始，只读取 `macros`、`preinstall`、`prefer`、`disable_check_path`、`use_kmod_libs`、`use_git_lfs`、`use_root`、`use_xz`、`unuse_gcc_secure` 和 `repo`；`macros`、`preinstall` 存在时原值写入，由脚本校验类型。`macros` 在默认脚本中供 root 和非 root 构建用户统一加载，具体规则见 [Script 构建环境参数](data-models~script.md#构建环境参数)。`prefer` 按当前 spec 计算，不原样下发；六个包仓库名列表按下述规则转为单 Job 可选布尔值；`repo` 按下述规则归一。`unparsable_spec`、`rpmbuild_script`、`cpu`、`memory` 等其他键不进入 Job payload，未知自定义键也不透传。
2. **字段组装**：
   - per-spec 字段（`specDepends` 统一为本轮组装的内存视图，B.11，不读主资源字段）：
     - `spec_name` = 本轮组装的 specDepends **map key**（条目内 `specName` 字段以 key 为准，不直读）；
     - `package_name` = 当前条目的 `repoName`，始终写入，供脚本判断包仓库名相关规则；
     - `spec_file_name` = `本轮组装的 specDepends[spec].specFileName`；
     - `origin_url` = 当前 Snapshot `spec.packageRepos` 中按 `entry.repoName` 匹配的仓库 `url`。所有构建类型均传递，包含启用 Git LFS 的 Job；使用 Snapshot 固化值，不从实时 Project 或用户 buildPayload 取值；
     - `origin_ref` = 同一仓库的 `ref`，为空时取 Snapshot `spec.defaultRef`，两者均为空时写入空字符串。保留完整 branch、tag 或 PR 引用，不受用户 buildPayload 覆盖；该字段仅提供引用上下文，源码仍按 `commit_id` 固定，详见 [Script 源码契约](data-models~script.md#源码输入与获取)；
     - `source_plan` 从本轮 Snapshot 的完整源码输入生成，规则见[多源码任务下发](#多源码任务下发)；
     - `clone_url` = 当前 Snapshot `status.packageRepoStatuses[entry.repoName].cloneURL`（Git Server 客户端生成的 `git-server:///git/...` 逻辑地址，原样下发；Runner internal 模式解析内网 Git Server 地址，external 模式用 `origin_url` 替换本地值，均保留 `commit_id`）；
     - `commit_id` = 当前 Snapshot `status.packageRepoStatuses[entry.repoName].commitID`；
     - 缺 `repoName` 条目、清单未读取或关联源未就绪时不创建 Job，延迟重试；即使复用 specDepends 缓存也重新检查源码就绪。包级不可重试错误将对应条目标为 `PrepareFailed` 并保留诊断。
   - `specDepends[specName].repoName` 在 `BuildInfo.spec.buildPayload.disable_check_path` 列表中时写入 `disable_check_path: true`，否则不写该键；同仓库的多个 spec 得到相同结果。该字段仅向构建脚本传递意图，构建脚本负责落实 RPATH 检查开关；Runner 不解析它。
   - `use_kmod_libs` 同样按 `specDepends[specName].repoName` 匹配：命中时写入 `use_kmod_libs: true`，否则不写该键；默认脚本在 `dnf builddep` 后、`rpmbuild` 前用 Job 仓库安装 `kmod-libs`，Runner 不解析它。
   - `use_git_lfs` 同样按 `specDepends[specName].repoName` 匹配：命中时写入 `use_git_lfs: true`，否则不写。该标记与 source_plan 清单独立，可同时启用；脚本在 main 和所有关联来源固定提交检出后下载 LFS 真实内容，再执行 exports，不要求关联源名称出现在包仓库名列表中。无清单时不下发 source_plan，沿用原有固定 src-openeuler 包仓库检出 commit_id 后下载 LFS 的路径。Runner 不解析此标记，地址选择及完整性检查见 [Script 契约](data-models~script.md#8-多源码清单与脚本消费)。
   - `use_root` 同样按 `specDepends[specName].repoName` 匹配：命中时写入 `use_root: true`，否则不写。默认脚本仅对 `rpmbuild -ba` 切换身份：命中时直接以 root 运行，未命中时以普通用户 `eulermaker` 运行；准备源码、安装依赖和拷贝产物仍以 root 执行。构建目录均为 `/workspace/rpmbuild`，Maven 配置随构建用户写入 `/root/.m2` 或 `/home/eulermaker/.m2`。
   - `use_xz` 同样按 `specDepends[specName].repoName` 匹配：命中时写入 `use_xz: true`，否则不写。默认脚本在构建前把 `SOURCES` 下每个非隐藏目录另打包为同名 `.tar.xz`，未命中时打包为 `.tar.gz`；原目录保留。
   - `unuse_gcc_secure` 同样按 `specDepends[specName].repoName` 匹配：命中时写入 `unuse_gcc_secure: true`，否则不写。默认脚本在预装包和 `dnf builddep` 前安装 `gcc_secure`；标记为 true 或 `package_name` 为 `gcc-10` 时跳过。`gcc-10` 特例只由脚本判断，不由管理面写入标记。
   - `prefer` 按当前 spec 的 `buildRequires` 逐项计算，排除 `buildRemoves`；仅在当前优先级仓库层中满足版本约束的提供者至少有两个、并按 C.1 的候选名归一与配置顺序命中项目级 `prefer` 时，记录实际命中的 RPM 基名。按依赖名字典序遍历、首次出现保留以去重，多个名称以空格连接为 JSON 字符串写入当前 Job；无命中或配置为空则不写 `prefer` 键。计算复用 C.1 的分层候选选择与版本比较，不另建一套规则；选择结果须能区分 `prefer` 命中和单候选/最高版本兜底，后两者不写入。只考虑 buildRequires，不将 install 依赖写入 Job `prefer`。Runner 不负责计算。
   - 构建级仓库字段：
     - 非 single：`repo` = **本轮 RpmRepo 当前已发布物理版本的 `status.repository.contentURL`**（非空时保留 `artifact://{instance}/repositories/...` 逻辑地址并置首；无实例标识的旧地址继续有效；若为 `/repositories/...` 路径，则规范化为 `artifact:///repositories/...`；首批 Job 创建时：首轮/全量构建 `contentURL` 为空即省略该项；增量轮创建即指向继承版本（B.4）；后续批次 Job 注入当前已发布版本地址） + 本 BuildInfo `spec.bootstrapRepos[].url` 追加目标架构目录后的 URL（按声明顺序；Build Controller 创建时从 Project 深拷贝写入，本控制器只读），写成有序 `{url, priority}` 对象数组；结果为空时使用配置中的 `repo` 字符串或列表并归一，仍为空则不写该键；
     - single：稳定 release 的确认、bootstrapRepos 追加、优先级与错误处理统一见 6.2.3 第 3 条，不读取 RpmRepo、不回退 buildPayload.repo；
     - `repo` 每项的 `priority` 由来源固定：过程仓为 10，bootstrap 仓与配置回退仓为 99。Job payload 不包含顶层 `repo_priority`；默认脚本将每项 `priority` 配置到 DNF，供 builddep 和构建后安装检查共同使用。
3. **序列化**：将组装后的白名单字段转为 JSON 字符串写入 Job `spec.payload`；Project/BuildInfo 的 `buildPayload` 输入仍为 YAML。Job 中的 `artifact://...` 不包含管理面内网地址；Runner 使用其可访问的 Artifact Manager 地址解析该引用，再写入 `/workspace/payload.json`，构建脚本按 JSON 解析。
4. **来源对象**：已识别配置键取自 reconcile 持有的本 BuildInfo 对象（自身字段，无额外查询，见 B.2.2）；Project 复用 parentAbortGuard 已读取对象，其 metadata 用于选择 Artifact Manager 实例，不额外 GET；父 Build 为 parentAbortGuard 已持有对象；当前 Snapshot（与本 Build 同名）——`initBuildInfo` 轮为步骤 0 已持有对象、Processing 轮经 6.3 步骤 2.2 显式获取（查询失败返回 error 退避重试，404 视为异常瞬态，不静默跳过注入）；非 single 的 `contentURL` 注入来源的本轮 RpmRepo 亦经步骤 2.2 按需获取（重建分支随建图上下文已持有；同一次持有亦用于 B.10 RpmMetaSources 缓存刷新）。非 single 逐 Job `prefer` 取相同 `contentURL` 与 `BuildInfo.spec.bootstrapRepos` 的元数据，创建 Job 前刷新到本轮仓库视图，不使用初始建图时可能已过期的缓存；XML 不可用时不创建新 Job，也不透传全局 `prefer`。single 的稳定发布入口选择与 prefer 输入见 6.2.3 第 3 条。

**apiserver 默认与覆写的字段（非 controller 写入，列明以免歧义）**：

| 字段 | 行为 |
|------|------|
| `spec.runtime` / `spec.timeoutSeconds` | `PrepareForCreate` 经 `SetDefaults_Job` 兜底：空 → `"ct"`、`0` → `10800`（与 controller 显式填充同值） |
| `status` | `PrepareForCreate` **整体强制覆写**为 `{phase: "Pending", stage: "Pending"}`——controller 写入的 status 不生效，以服务端为准 |
| `metadata.uid` / `resourceVersion` / `generation` / `creationTimestamp` | apiserver 创建时写入；`creationTimestamp` 恒非空且单调，为多代 Job 排序主键（见 6.4.3） |

**执行侧回写的字段（controller 只读不写）**：

| 字段 | 写入方与时机 |
|------|------|
| `status.runner` / `startTime` / `endTime` / `message` | runner 执行期/终态回写；`message` 仅记录执行或上传错误 |
| `status.phase` / `status.stage` | runner 推进 stage：`Pending → Running → PostRun`；phase 终态：`Succeeded` / `Failed` / `Aborted`（PostRun 为 `status.stage` 值、非 phase，见 data-models.md；phase 映射见 6.4.4） |
| `status.result` | runner 从脚本结果读取并回写；buildinfo 依据结构化结果回填（见 6.4.6） |

#### B.3.2 回读消费的字段（`backfillJobs`） <a id="1532-回读消费的字段backfilljobs"></a>

| 字段 | 消费点 |
|------|--------|
| `spec.payload.package_name` / `spec.payload.spec_file_name` | 拼接 `仓库名/spec文件名` 定位 `specResults`；条目必须存在且 specName 与已核验 Job 一致，不能从截断的标签值恢复仓库名 |
| `metadata.labels["ebs.io/spec-name"]` | 归组 key；缺失或指向本轮构建集外 spec（init 轮 = 步骤 0 构建集外、Processing 轮 = 已解析 specResults 的 specName 集合外；specDepends 为超集不作基准）→ 跳过该 Job（E-05，仅日志） |
| `metadata.creationTimestamp` | 多代 Job 排序键主键：`metav1.Time` 直接比较（零值按最早），apiserver 创建时写入，恒非空且单调（见 6.4.3） |
| `metadata.name` | 排序键次键（并列时字典序最大）；失败诊断 message 记录该名；Succeeded 上游 Job 的名称用于查询 RpmRepo `sourceJobNames` 发布凭据 |
| `status.phase` | 经 6.4.4 映射回写 `specResults[key].status`；`Pending` → 强制 `Running`（不得沿用上一代终态） |
| `status.result` | `phase=Succeeded` 时回填 `specResults[key]`，缺失结果不得视为安装成功（见 6.4.6） |
| `status.startTime` | **不消费**（重建 Job 未调度时为空，用于代际排序会误判，见 6.4.3） |
| `status.stage` / `runner` / `endTime` | 不消费 |

#### 多源码任务下发

BuildInfo 仅对 SourcesReady() 判定完整就绪的条目解析 spec、建立依赖关系并下发 Job。源准备失败不混入架构不支持；该包按现有 PrepareFailed 收敛，诊断指明来源。

只消费完整成功的包级 Snapshot，不重读 Project 或仓库清单、不重新解析引用。每轮查询使用 `includeFields=metadata,spec.defaultRef,spec.packageRepos,status.packageRepoStatuses`；其中必须保留 sourceManifest 和 sources。Job 的 `source_plan` 字段、不可变计划和同包多 spec 规则见[数据模型](data-models.md#多源码快照与任务计划)。main 固定排在首位，关联源按名称排序，exports 及 exclude 使用规范化顺序，构造计划不修改 Snapshot。确认无清单的包不下发 source_plan，使用顶层 clone_url、commit_id 走原有拉取路径；有清单时下发计划并设置 `manifest_present=true`，包括空清单和仅导出 main 的清单。Runner 仅转换本地 payload 的访问地址，rpmbuild 脚本在同一业务容器中完成拉取、固定提交检出和 exports。默认 RPM/声明消费协议的 CT 路径使用计划，自定义命令 Job 不自动启用。Runner 地址转换及默认 rpmbuild 消费已实现；启用时须同步升级 Runner 和 Script，不能仅升级 Controller。

测试覆盖主包 commit 非空但清单或关联源尚未完整就绪时不派发、包级失败按 PrepareFailed 收敛、用户 buildPayload 不能覆盖计划，以及同一 Snapshot 的多个 spec 和 Job 重试使用相同计划。

### B.4 RpmRepo（只读） <a id="154-rpmrepo只读"></a>

本节只适用于非 single。定位方式：与 Build 同名，按 name 直接 GET（RpmRepo.metadata.name = Build.metadata.name）。404 为暂时未就绪，等待后续轮次；网络/超时/5xx 返回可重试错误，确定性 4xx 按 E-29 停止。single 的 RPM 仓库输入见 6.2.3 第 3 条。

| 字段 | Go 类型 | 消费点 |
|------|------|--------|
| `status.repository.contentURL` | string | 本轮当前已发布物理版本的 `artifact://{instance}/repositories/.../` 逻辑地址；无实例标识时使用 `default`。Job payload 保留逻辑地址，BuildInfo 仅在下载 RpmMeta 层 XML 时查询 `Config/services` 并解析为管理面内网 HTTP(S) URL |
| `status.repository.repositoryUID` | string | 当前物理版本标识（溯源；初始内容继承自上一轮已发布版本时为该版本 UID）；本控制器不做发布判定依据（发布判据为 `sourceJobNames`，见下行） |
| `status.repository.sourceJobNames` | []string | 当前 Build 已成功物化的累计 Job 名称，作为 6.4.5 发布确认门禁的凭据；不含跳过的输入或继承基线中的 Job |
| `status.release.phase` | string | reconcile 前置守卫（6.1）判定正式发布失败：值为 `Failed`（稳定终态，E-28）→ 按 5.5 停止派发，等待已有 Job 全部终态后写 `Completed`；其余取值（含 `release` 缺失——整个 `release` 结构为 nil，如尚未进入发布流程）不触发、正常推进；`single` 不查询（6.2.3）。`release` 其余字段（`contentURL` 稳定入口等）不消费（属 Build Controller 消费域） |
| `status.conditions` | []metav1.Condition | 不消费（发布凭据为 `status.repository.sourceJobNames`，见 6.4.5/上行） |

`RpmMeta` 字段语义（version/specName/provides/requires 各消费点）与 XML 解析规则见 B.10（RpmRepo 不存储 RpmMeta 数据——本控制器经 B.10 自行下载解析仓库 XML 生成）。

### B.5 Build（只读） <a id="155-build只读"></a>

| 字段 | 消费点 |
|------|--------|
| `metadata.name` | 与 BuildInfo 同名，经 `BuildInfo.metadata.name` 反查 |
| `spec.buildType` | 步骤 0 构建类型分派（`full` / `incremental` / `specified` / `single`，见 6.2.2；`single` 分派至直通路径，见 6.2.3） |
| `spec.arch` | 填充 `spec.nodeSelector["ebs.io/runner-arch"]`（见 B.3.1）；复用 exclusiveArch 校验/parentAbortGuard 的同一 Build 查询对象 |
| `spec.packages` | `incremental` 的种子仓库名由 Build Controller 固化；`single`/`specified` 为用户指定仓库名。步骤 0 将对应仓库的已解析 spec 纳入构建集种子，`single` 不做扩散（6.2.2/6.2.3） |
| `status.phase` | parentAbortGuard 判定：`Aborted` → 置 BuildInfo 为 `Aborted` 终态 + 失效 dcg 缓存（G-06）；不存在（404）→ 视同中止（E-03）；查询失败 → 返回 error 退避重试 |
| `status.stage` 及其余 status 字段 | 不消费（stage 由 Build Controller 推进，本 controller 不写 Build，G-01） |

### B.6 Project（只读） <a id="156-project只读"></a>

以 `includeFields=metadata,status.phase` 投影读取，全轮复用；源码输入来自 Snapshot，bootstrapRepos 与 buildPayload 来自 BuildInfo，不读取 Project.spec。守卫顺序见 6.1。

| 字段 | 消费点 |
|------|--------|
| `metadata.annotations["ebs.io/artifacts"]` | 选择新 Job 的产物上传实例；single 同时用该实例确认稳定发布入口，见 6.2.3 |
| `status.phase` | parentAbortGuard 判定（E-20/E-21）：`Terminating` → 置 `Aborted` 终态（Project 级联回收）；查询失败（5xx）→ 返回 error 退避重试；不存在（404）→ 返回 nil 下一轮重评估。Project 名 = `BuildInfo.metadata.namespace` |

### B.7 Snapshot（只读） <a id="157-snapshot只读"></a>

| 字段 | 消费点 |
|------|--------|
| `spec.packageRepos` | 指定包仓库存在性判定输入；处理规则见 6.2.2/6.2.3。仓库解析枚举使用 status.packageRepoStatuses，不使用本字段 |
| `spec.defaultRef` | 包仓库未指定 ref 时填充 Job payload 的 `origin_ref` 上下文；不用于重新解析提交 |
| `status.packageRepoStatuses[].sourceManifest` / `sources` | 与主包结果共同判定 SourcesReady；由已固定来源及规范化 exports 构造 source_plan，不读取清单或重新解析引用 |
| `status.packageRepoStatuses` | 本轮 spec 下载使用其中的 `commitID`，配合 `spec.packageRepos[].url` 调用 git-server；`cloneURL` / `commitID` 是 Job payload `clone_url` / `commit_id` 的数据源。不与历史 Snapshot 比较。条目三态语义见 data-models.md「PackageRepoStatus」：不存在或 `retryable=true` 为防御性瞬态失败，`retryable=false` 按 E-24 降级或收口。`packageRepos` 在 SnapshotSpec、`packageRepoStatuses` 在 SnapshotStatus |
| `status.phase` | 不消费（Snapshot 就绪由 Build Controller 的 Prepared 门禁保证：Active 前不会创建 BuildInfo） |

### B.8 公共子结构 <a id="158-公共子结构"></a>

- `metav1.Condition`（`k8s.io/apimachinery/pkg/apis/meta/v1`）：字段结构见 data-models.md；本 controller 写入/清除约定（type PascalCase、status 恒 `True`、`meta.SetStatusCondition` upsert 幂等等）以 8.1.1 引言为唯一权威。
- `VersionConstraint`（版本约束，RPM 比较操作符）：`GT` / `GE` / `EQ` / `LE` / `LT`（均 string，omitempty）；空约束表示无版本要求。用于 buildRequires/requires 约束表达与 `VersionSatisfies` 判定。

<a id="159-buildgraph-持久化与-dcg-缓存g-02"></a>

### B.9 BuildGraph 持久化与 DCG 缓存（G-02）

BuildGraph 与 BuildInfo 同 Project、同名，由本控制器单独持久化；结构和生命周期以 [数据模型](data-models.md#buildgraph构建依赖图) 为准。single 不创建或查询 BuildGraph，不新增独立 Controller 或轮询源。

#### 获取与缓存

- `DcgCache` 用 `sync.RWMutex` 保护，key 为 `<namespace>/<buildinfo.name>`；条目保存 BuildInfo UID、BuildGraph UID/resourceVersion 和解析后的 DcgDict。I/O 与图计算在锁外，缓存不承担持久化职责，失效策略沿用 4.4。
- 每轮需要图时调用 `GetBuildGraph(metadataOnly=true)`，请求 `includeFields=metadata`，核对归属、删除标记和图 UID/resourceVersion。同版本缓存可复用；未命中或版本变化时完整 GET，核对完整响应后替换缓存，本轮后续步骤共用同一图快照。投影响应不参与完整图校验或写入。
- 首次创建只允许：BuildInfo 为 Pending，已解析 specResults 为空（PrepareFailed 不阻止首次建图），所有 dispatchCount 为 0，本轮完整 Job List 为空，且没有已确认图的缓存记录或 `BuildGraphUnavailable` 条件。此时 GET NotFound 才可按当前输入建图。初始构建集为空也可持久化空 nodes；不能以 `len(nodes)==0` 判定未创建。
- 不满足首次创建条件的 NotFound、归属不匹配、删除中或完整图无效，均按 `BuildGraphUnavailable` 暂停派发，不基于最新 RpmRepo 重建。已有缓存不能掩盖明确的图丢失。父级中止/配置失败等前置守卫优先，避免图不可用阻碍这些终态路径。
- 创建成功但尚未写入任何 BuildInfo 构建状态时，如果图被外部删除并且进程重启，仅靠现有状态无法识别其曾存在；这个狭窄窗口允许按首次创建规则重建，此时按 G-02 尚未派发任何 Job。开始写入构建集或进入 Processing 后不再自动重建。

#### 首次创建与补边

1. 首次建图通过 `POST buildgraphs` 原子写入 metadata.ownerReferences 和完整 `status.nodes`；确认成功后保存服务端图对象及缓存，再写 BuildInfo 的构建集状态，最后派发 Job。
2. 已存在的同归属对象是权威图，不随 RpmRepo/prefer 变化重新构建。恢复时以图节点集合恢复构建集，重新组装的 specDepends 仅提供对应节点的解析数据，不增删图节点；所需节点解析数据缺失时等待恢复或按既有解析错误规则处理，不派发图外 spec。POST 的 AlreadyExists 优先于通用 Conflict：完整 GET，核验身份后沿用已有图，而不是用新计算的图覆盖；确认 GET NotFound 延迟 1s 重入，本轮不再次 POST。
3. 运行期补边从已确认图深拷贝出候选，通过 `PUT buildgraphs/{name}/status` 携带图自己的 resourceVersion 提交；只修改 installInDep、对应 outDep 和新增破环点，节点集合、版本、初始 build 边及既有破环点保持不变。无图变更不写。
4. 成功响应必须包含预期 Project/name、有效 UID/resourceVersion、正确 owner 和语义匹配的完整图。更新还要求 UID 与原图相同；创建采用服务端生成 UID。异常成功响应按 Unknown 处理。写入成功或确认成功后，均使用服务端对象继续，不能只替换版本重放旧图。
5. BuildInfo 与 BuildGraph 没有跨对象事务：图先写成功、BuildInfo 回填失败时保留图，下轮加载它并回填，不回滚图；Job 列表与派发计数的恢复仍按 6.4.2。补边后崩溃只会延后派发，不得凭未落盘候选派发。

#### 图写入错误与确认

| 结果 | 处理 |
|------|------|
| NotSent | 按 6.5 区分本地永久错误与临时错误，不执行 Unknown 确认 |
| PUT 409 Conflict | 丢弃候选并失效图缓存，延迟 1s 重入；下轮读取最新图重新计算 |
| PUT 404 或确认发现 UID 改变 | 失效图缓存并停止本轮图驱动动作；下轮重新 GET，按上述图不可用/归属规则处理，不重建旧图 |
| 400/401/403/422 | PermanentError，不基于失败图派发，不将此错误转换成 spec 构建失败 |
| 408/429/5xx 或读取网络/超时错误 | 可重试错误，使用框架退避；429/503 遵循 Retry-After |
| Unknown | 使用仍有效的 reconcile context 完整 GET 同名 BuildGraph 一次，按下述原意图确认；失败不重放旧请求 |

Unknown 写入前保存身份和目标 nodes：创建用 Project/name + owner BuildInfo UID 确认身份，更新另外要求原 BuildGraph UID。只有身份匹配且**全部目标图字段**按节点、边集、版本约束和 bootstrapBreak 语义等价时才成功；map nil/空等价，outDep 按多重集合比较（保留重复次数），不要求数组顺序。相同身份但目标不匹配时失效缓存、延迟 1s，基于最新对象重算；创建确认 NotFound 也延迟重入，下轮重新 GET 后允许按同名重试创建。owner 不匹配按图不可用记录异常。确认 GET 失败按读取错误分类，context 取消后不启动后台确认。

#### 派生状态

`DcgNode` 是 `BuildGraphNode` 的内存镜像，Version 默认规范化为 `"NA"`；入度为 `len(InDep) + len(InstallInDep)`。字段定义只在数据模型维护。

DcgDict 派生状态（供流程消费）：

| 成员 | 语义 |
|------|------|
| `cycleNodes: map[string]struct{}` | 环内节点集合（build/install 合并图上原图 SCC>1 全体 ∪ 自环节点）；`DispatchRequirements()` 据此返回 required=2，普通节点 required=1；**纯函数可惰性重算**（边集确定，加载后经 `ensureCycleDetection` 重算，install 补边后重跑 SCC 即得初始环 ∪ 新环） |
| `bootstrapBreaks: []string` | 破环点集合——**持久化为准**（`BuildGraphNode.BootstrapBreak` 标记，初始建图 `ToState()` 写入、运行期新环追加写入、加载直读**不重选**）；选点规则：每 SCC 增量 Kahn 推进至僵局时取未处理节点中 outDep 最大、并列字典序最大者，标记后继续推进直至全部处理，去重字典序稳定 |

> 环数据处理分为两类：`cycleNodes` **不持久化**——SCC 为边集确定性纯函数，处理序（各 SCC 最小节点名字典序）与选点全序规则（outDep 最大、并列 spec 名字典序最大）保证跨进程确定，加载后经 `ensureCycleDetection` 惰性重算，与重建等价（install 补边后重跑 SCC 即得初始环 ∪ 新环）；`bootstrapBreaks` **持久化**（`BuildGraphNode.BootstrapBreak`）——运行期新环追加选点后，全图重选会漂移初始已选破环点（已按 0→1 下发过），故以持久化标记为准、加载直读不重选（G-09）。install 边（installInDep）**随 BuildGraphNode 持久化**——其输入含 RpmMetaSources RpmRepo 层继承版本的 RpmMeta.requires（B.10），该数据会被本轮构建产物覆盖，重启后重建将得到不同结果、破坏幂等（G-02）。构建依赖统一校验的输入取自本轮组装的 specDepends 的 buildRequires（B.2.2/B.11），不依赖 BuildGraph.status.nodes，单层节点集持久化充分。

### B.10 Cache.rpmMetaSources：RpmMeta 内存分层缓存 <a id="十五rpm-元数据与-spec-解析缓存"></a><a id="1510-cacherpmmetasourcesrpmmeta-内存分层缓存"></a>

本控制器下载解析仓库 XML 生成 RpmMeta，并在进程内存中缓存。该缓存是可重新生成的加速层；dcgDict 则通过 `BuildGraph.status.nodes` 持久化，两者的恢复方式不同。

**分层结构（结构体定义）**：

```go
// Cache.rpmMetaSources：sync.RWMutex 保护的 map[string]*RpmMetaSources
// key = <namespace>/<buildinfo.name>（与 Cache.dcgDict 同构；失效/清扫规则复用，见 5.4/15.9）

// 单个 URL 来源的解析结果（来源间不合并——保留查询优先级语义）
type rpmMetaSource struct {
    URL          string                              // 本来源仓库地址（RpmRepo 层 = status.repository.contentURL；Bootstrap 层 = BootstrapRepo.repo）
    RpmByName    map[string]RpmMeta                  // rpm 名直接索引（rpm 名兜底匹配数据源）
    ProvidesInfo map[string]map[string]ProvideEntry  // 二级索引：provide 能力名 → rpm 名 → {version, specName}
}

// 单个 BuildInfo 的 RpmMeta 分层缓存
type RpmMetaSources struct {
    RepoLayer      *rpmMetaSource    // RpmRepo 层：contentURL 对应仓库 XML 解析产物
    BootstrapLayer []*rpmMetaSource  // BootstrapRepo 层：按 BuildInfo.spec.bootstrapRepos 声明顺序
}
```

顶级 key 与 `Cache.dcgDict` 一致；单个 BuildInfo 内分两层：`RepoLayer`（RpmRepo 层，`contentURL` 对应仓库）+ `BootstrapLayer[]`（按 bootstrap 声明顺序），保持查询优先级与构建环境 repo 注入顺序（B.3.1）一致。每个来源独立维护 `RpmByName` 与 `ProvidesInfo` 两个索引，**来源间不合并**——保留逐层短路查询语义（见下）。

**XML 下载与解析（两步寻址，repomd.xml → primary 元数据）**：每来源先下载仓库索引 `<URL>/repodata/repomd.xml`（createrepo_c 标准仓库元数据入口，非压缩 XML），解析出 `type="primary"` 的 data 记录、取其 `location href` 得 primary 元数据的真实文件路径（按 repomd 寻址，不假设固定文件名——路径可能为 `repodata/<checksum>-primary.xml.gz` 或 `.zst`，带校验和前缀且随仓库重新生成变化）；再按该路径下载 primary 元数据（按 `.gz` / `.zst` 后缀解压，解压后仍受大小限制；`checksum` 校验可选），逐 rpm 条目生成 `RpmMeta`：

- `name` → rpm 名（`RpmByName` key；同源内同名不同 arch 并存时取目标 arch 条目）；
- `version` = `epoch:version-release` 拼接（版本约束比较输入）；
- `specName` 由 `sourcerpm` 派生：剥离 `-<version>-<release>.src.rpm` 后缀；sourcerpm 缺失/异常时以 rpm 名兜底。Artifact Manager 物化侧的 RPM 归属提取规则见 [Artifact Manager 设计](artifact-manager.md) 8.7 第 5 步；
- `provides` → map[string]string（能力名 → 版本）：合并 `rpm:provides/rpm:entry` 和 `format/file`，文件路径使用所属 RPM 的完整版本。普通文件以及带 `type="dir"`、`type="ghost"` 的条目均按路径建立提供能力；同名路径使用文件条目的 RPM 版本。完成架构和同名 RPM 版本筛选后，再生成 `ProvidesInfo`，供过程仓及 bootstrap 仓的路径依赖匹配共用。
- `requires` → map[string]VersionConstraint（XML requires 条目的 flags/ver 映射为 VersionConstraint）。

解析完成即生成该来源的 `RpmByName` 与 `ProvidesInfo` 两个索引。

`RpmMeta` 定义于 `pkg/controllers/buildinfo/rpmver/rpmcache.go`，属于控制器内部类型而非公共 API；其字段各消费点：`version`（epoch:ver-rel，版本约束比较输入）、`specName`（产出方 spec 名；步骤 0 扩散中用于归属 rpm 至 spec——`specName ∈ 本轮全量 specDepends` 即本工程产出 rpm，定位其 provides/requires；**仅 RpmRepo 层参与该判定**，bootstrap 层为外部上游包、其 sourcerpm 派生 specName 可能与 specDepends 同名，不得据此误判为本工程产出）、`provides`（map[string]string，生成 providesInfo 反查索引；步骤 0 扩散的 provides 收集来源）、`requires`（map[string]VersionConstraint，rpm 元数据 Requires 声明，安装期依赖；步骤 0 扩散的 requires 交集扫描来源，数据源为 RpmMetaSources RpmRepo 层（含继承版本），见 6.2.2）。

**填充 / 刷新 / 失效**：

- **惰性填充**：首次需要 RpmMeta 的 reconcile 轮（建图 / 依赖裁决 / 补边反查）触发下载解析，无需专门预热。
- **RpmRepo 层刷新**：**每轮调谐开始**（推进流程持有 RpmRepo 后，6.3 步骤 2.2）对比缓存内 `RepoLayer.URL` 与当轮持有的 RpmRepo `contentURL`——**有变化才重新下载解析覆盖，无变化直接复用缓存**（不发起下载）。刷新触发器 = `contentURL` 值变化（rpm-repo-controller 版本提升时更新；增量轮创建即指向继承版本，首轮物化提升后切换到本轮版本）。XML 元数据天然只覆盖**当前已发布物理版本**。
- **BootstrapRepo 层（外部 repo，不刷新）**：`spec.bootstrapRepos` 在 BuildInfo 生命周期内不变（Build Controller 创建时深拷贝写入、已有 BuildInfo 不覆盖）→ **不参与每轮对比与刷新**，一次解析终身复用（仅首次需要时惰性补齐一次）。
- **整体生命周期**：复用 `Cache.dcgDict` 的失效/清扫规则（BuildInfo 终态/删除 → tombstone、宽限期 `dcgCachePruneGrace` 清扫，见 4.4/B.9），无独立生命周期管理、无持久化。

**查询顺序与消费点矩阵**：逐层顺序查询（先 `RepoLayer`、后 `BootstrapLayer` 按声明顺序），**任一层命中即止**；每层内部独立执行 C.1 选择链（版本过滤 → 单候选 → prefer → 最高版本），不做跨层候选合并——与构建环境 repo 优先级、payload `repo` 注入顺序（B.3.1）天然对齐。

| 消费点 | 数据源 |
|--------|--------|
| 建边反查（C.1 build/install 边）、构建依赖统一存在性裁决（6.4.1 条件 2）、运行期补边反查（6.4.6）、逐 Job `prefer`（B.3.1） | **分层查询**（RpmRepo 层 → BootstrapRepo 层按序） |
| 直接下游选择中的 RPM 能力及安装期依赖（6.2.2）、install 依赖集的 RpmMeta.requires（C.1） | **仅 RpmRepo 层**（构建期还使用已解析 spec；bootstrap 层为外部上游包，不参与本工程产出判定） |

**错误语义**：

- 非 single 的仓库查询及元数据读取统一按下表处理；停止派发后的收敛见 5.5。升级停止时，在同一次 status 写入中清除 `RpmRepoRetrying` 并写入 `RpmRepoUnavailable`；仓库及所需元数据恢复后清除重试条件。暂时缺失、查询或下载失败以及成功读取均重置连续解析失败计数。`contentURL` 为空是正常空态，不计失败。

| 输入或错误 | 处理 |
|---|---|
| 仓库暂时缺失、查询或 XML 下载暂时失败（404、网络/超时、429/5xx） | 写 `RpmRepoRetrying`，保持依赖裁决待定并继续重试，不因次数停止 |
| 无效 URL、确定性请求拒绝 | 立即停止；reason 使用 `RpmRepoConfigInvalid`、`BootstrapRepoConfigInvalid` 或 `RpmRepoQueryRejected` |
| XML 解析失败 | 未达阈值时写 `RpmRepoRetrying`；连续达到 `--rpmrepo-ready-retry-limit`（默认 3）后停止，reason 为 `RpmRepoXmlParseFailed` 或 `BootstrapRepoXmlParseFailed` |

- single 的发布确认与 RPM 元数据读取是两步：每轮新派发前按 6.2.3 确认稳定入口，仅配置非空 prefer 时继续读取选定仓库的 RPM 元数据；不建图、不执行构建依赖门禁。元数据下载或解析失败先写 `RpmRepoRetrying=True`，再返回可重试错误，按 8.1.1 去重。所需元数据恢复后先清除该条件，再派发 Job；条件写入或清除未确认时按写错误协议退出本轮，不继续派发。配置或确定性请求错误仍返回 `PermanentError`，不写重试条件；single 不计 XML 解析停止次数、不因此写业务终态。
- 性能注：bootstrap 仓（如 everything）primary 元数据文件较大，per-BuildInfo 一次解析终身复用；跨 BuildInfo 不共享（后续可按 URL 全局共享优化，非本期范围）。repomd.xml 体积很小，两步寻址的额外开销可忽略。

### B.11 Cache.specDependsCache 与 Cache.specFileCache：specDepends 与 spec 文件内容内存缓存 <a id="1511-cachespecdependscache-与-cachespecfilecachespecdepends-与-spec-文件内容内存缓存"></a>

specDepends 使用 per-BuildInfo 解析结果缓存和全局 spec 文件内容 LRU；均为纯内存加速层，不写 spec/status。

#### B.11.1 Cache.specDependsCache（per-BuildInfo） <a id="15111-cachespecdependscacheper-buildinfo"></a>

**数据结构（结构体定义）**：

```go
// Cache.specDependsCache：sync.RWMutex 保护的 map[string]map[string]SpecDepend
// key = <namespace>/<buildinfo.name>（与 dcgDict/rpmMetaSources 同构）
// value = 该 BuildInfo 的全部 specDepends（BuildInfo 级全量视图），内层 key = specName
```

**生命周期**：与 dcgDict/rpmMetaSources **完全同构**——per-BuildInfo 生命周期（key 为 `<namespace>/<buildinfo.name>`，buildinfo.name 即 `BuildInfo.metadata.name`，与父 Build 同名）：Pending/initBuildInfo 步骤 0 **每轮重新组装并覆盖写回**（Pending 重入不消费缓存命中——瞬态失败仓库下轮重试，6.2.2），进入 Processing 后命中**直接复用**；进程重启后缓存丢失，首个到达轮按 Snapshot 各仓库 `url+commit` 重新组装回填；恢复时的解析环境与输入约束见下文及 10.2.4。失效（BuildInfo 终态/re-get 404）与 tombstone 宽限清扫规则**完整复用** dcgDict 机制（4.4/B.9，含 `--build-info-dcg-prune-grace` 宽限期），**无 TTL、无过期时间**。

#### B.11.2 Cache.specFileCache（全局 LRU） <a id="15112-cachespecfilecache全局-lru"></a>

**数据结构**：

```go
// Cache.specFileCache：两层 key 的 LRU 缓存（自带锁，容量上限 --specfile-cache-size，默认 10000）
// 第一层 key = <commitID>，第二层 key = <specFileName>（basename 含 .spec，与 SpecDepend.specFileName 对齐；
// 枚举仅根目录（7.2.2），basename 在同一 commit 内唯一，无键碰撞）
// value = spec 文件原始内容（string）
// 实现要点：标准 LRU（如 hashicorp/golang-lru），读/写均更新条目热度
```

**生命周期**：**跨 BuildInfo / 跨 Snapshot / 跨 Project 全局共享**，key 与单个 BuildInfo 无关——不同 BuildInfo 引用相同 commit 相同 spec 文件时直接复用同一份原始内容，**不随 BuildInfo 终态失效**，条目生命周期仅由 **LRU 容量淘汰**驱动（插入超限条目时淘汰最久未使用条目；第二层某 commit 下全部 spec 条目随 LRU 逐条独立淘汰，无整 commit 级清除）。**解耦设计**：spec 文件**原始内容**缓存（本缓存）与解析**产物**缓存（specDependsCache per-BuildInfo 条目）分离——原始内容全局共享，解析产物按 BuildInfo 隔离，两层各自独立命中/回填。

#### B.11.3 组装流程（6.2.2 步骤 0；Pending 重入每轮执行，Processing 仅缓存 miss（进程重启回填）时执行） <a id="b113-组装流程722-步骤-0pending-重入每轮执行processing-仅缓存-miss进程重启回填时执行"></a><a id="15113-组装流程722-步骤-0pending-重入每轮执行processing-仅缓存-miss进程重启回填时执行"></a>

1. **缓存查找**：以 `<namespace>/<buildinfo.name>` 为 key 读 specDependsCache（RLock）；命中且 phase=Processing → 直接复用条目作为本轮 specDepends 视图，跳过步骤 2~5（Pending 重入不命中跳过——每轮重新组装，6.2.2）；
2. **枚举**：遍历当前 Snapshot `status.packageRepoStatuses` 键集合（构建门禁为 build 级判断、恒通过无 repo 级过滤，6.2.2），逐仓处理；
3. **锁外补源**：**在锁外**逐仓经 git-server 按原始 `url` 和已解析的 `commitID` 获取全部 `*.spec`（仅根目录，6.2.2）——**每个 spec 文件先查 `Cache.specFileCache`**（两层 key：`commitID` → `specFileName`）：命中直接取原始内容（不重复下载，`build_info_controller_specfile_cache_hits_total` 计数）；miss 经 git-server `git show` 下载后**先写入 specFileCache 再解析**（写入与解析成败解耦：解析失败的文件内容仍在缓存中，同 commit 重复解析不再下载）；下载的原始内容解析为 `map[string]SpecDepend`（解析语义同 C.3，含 spec 文件级 warning 义务）——锁外执行避免慢速下载阻塞其他 key 的读写；
4. **统一刷新回缓存**：一轮补源**全部完成后**（无瞬态失败），按 6.2.2 的 `unparsable_spec` 规则覆盖合并视图中的 `BuildRequires`，再加 Lock 将结果统一写回 specDependsCache（key = `<namespace>/<buildinfo.name>`，value = 各仓 `map[string]SpecDepend` 按 specName 合并的 BuildInfo 级全量视图）；存在瞬态失败仓库 → 本轮不判组装完成、保持 Pending（写回与否不影响正确性：Pending 下轮重新组装覆盖；进入 Processing 的前提是最近一轮组装无瞬态失败缺口——确定性失败降级仓库为有意排除，不算缺口）；
5. **组装完成**：写回后的缓存条目即本轮 specDepends 视图，供本轮构建集判定、建图、统一校验与 Job payload 注入消费（B.3.1）；Processing 后续轮次回到步骤 1 直接命中（Pending 轮重入则每轮重新组装，6.2.2）。

Snapshot 固定 url/commit 只保证源码输入不变，不保证任意宏展开结果确定。重组装还依赖相同架构、项目宏及解析环境，且不能消除 spec 对时间、随机数等外部因素的依赖；目标方案中的环境绑定和结果缓存边界见 10.2.4。已持久化的 BuildGraph.status.nodes 仍是依赖图的事实来源（G-02），缓存失效不能改写已经确认的图决策。


**错误语义**：

- git-server 下载/解析失败（超时/5xx/网络错误，瞬态）→ 该仓库本轮条目缺失（不误标 Failed、不写 condition）：Pending 阶段组装不完整 → 保持 Pending，下轮重入重新组装；Processing 阶段（仅进程重启后回填场景命中）→ 返回 error 退避重试，不基于不完整视图推进下发；
- 单个 spec 文件解析失败 → 仓库级结果仍参与合并（跳过失败 spec + warning，语义同 C.3），不因单文件失败丢弃整仓；

**消费点矩阵**：

| 消费点 | 数据形态 |
|--------|----------|
| 构建集判定（6.2.2 阶段二）、DCG 建图输入、构建依赖统一校验（6.4.1 条件 2）、Job payload per-spec 注入（B.3.1） | **per-BuildInfo 缓存条目**（`Cache.specDependsCache` 命中视图，Pending 组装写入、Processing 跨轮复用） |
| 跨轮次 specDepends 复用（避免每轮重组装） | **per-BuildInfo 缓存条目**（`Cache.specDependsCache`） |
| 跨 BuildInfo / 跨 Snapshot 相同 commit+spec 文件内容复用、git-server 下载去重 | **全局 LRU 条目**（`Cache.specFileCache`） |

## 附录 C：核心算法细则 <a id="附录-b核心算法细则"></a>

本章把前文"引用式"表述的四块核心算法落实为文档内定义的算法细则（规则条目 + Go 伪代码表述），Go 实现语义必须与本章一致。

### C.1 版本感知建边与依赖反查 <a id="161-版本感知建边与依赖反查"></a><a id="b1-版本感知建边与依赖反查"></a>

> Go 落地点：`dcg.go` / `rpmrepo.go` / `rpmcache.go`。

**providesInfo 生成**：输入为各来源 XML 解析产物（B.10：每个 `rpmMetaSource` 解析时独立生成 `ProvidesInfo`，来源间不合并），输出二级索引 `{provide能力名: {rpm名: {version, specName}}}`：

```go
providesInfo := map[string]map[string]ProvideEntry{}
for rpmName, meta := range source.RpmByName {
    for provideName, version := range meta.Provides {
        providesInfo[provideName][rpmName] = ProvideEntry{Version: version, SpecName: meta.SpecName}
    }
}
```

同一 provide 能力名被多个 rpm 提供时逐条登记；生成过程遇数据异常视同该来源 XML 解析失败（B.10 错误语义：连续达到解析失败阈值才按 E-29 收口，未达阈值等待下一轮，不误标 Failed）。

**建边反查选择链**：对 spec S 的每条 buildRequire `(name, versionConst)`，在 RpmMetaSources 分层缓存中**逐层执行同一选择链**（先 RpmRepo 层、后 BootstrapRepo 层按声明顺序，任一层命中即以该层结果为准——层间短路，与构建环境 repo 优先级对齐，B.10）：在当前层的 providesInfo 中查 `name` 的候选集，按以下顺序裁决提供方：

1. **版本约束过滤**：有版本的 `Provides` 按 `VersionConstraint` 中非空的 gt/ge/eq/le/lt 约束逐项比较；无版本的 `Provides` 仅按能力名匹配，不比较提供方 RPM 包版本；0 候选 → 未命中。
2. **单候选**：1 候选 → 直选。
3. **prefer 命中**：多候选时按 BuildInfo `spec.buildPayload` 的 `prefer` 列表**顺序**匹配——候选 key 先按 `@` 前 base 名归一化（无 `@` 的 key base 名即自身），首个命中 prefer 项的候选即中选；无命中进入下一步。
4. **最高版本**：迭代候选，`vrCompare(当前最高, "LT", 候选)` 为真则替换最高；有版本的 `Provides` 使用能力版本排序，无版本的 `Provides` 使用提供方 RPM 包版本排序。若排序所需版本仍为空串（S3 脏数据），该 provide 整体判未命中；此查询级判定不计入 E-29 就绪性失败计数。

同一选择链还用于 B.3.1 的逐 Job `prefer` 计算：返回提供方时同时标明选择是否由第 3 步触发，并返回命中的 RPM 基名；不得把第 2、4 步的结果当作 `prefer` 命中。Job 创建使用当前仓库元数据重新裁决，初始 DCG 仍按 G-02 冻结，不因当前物化版本更新而重建。

命中即得提供方 `specName`：提供方 ∈ 本批待构建 spec 时建边（`outDep[提供方] += S`，`inDep[S][提供方] = versionConst`）；提供方为 S 自身时形成自环，视为环交破环处理（与 6.2.1/E-14 一致，破环时直接为该 spec 创建 Job）；Bootstrap 层命中且提供方 specName ∉ 本批待构建 spec → 不建边（仅作可用性依据）；未命中（分层全部未命中）则不建边（该依赖的可用性由构建依赖统一校验裁决，见 6.4.1 条件 2）。

**install 边建边**：除 buildRequires 外，spec 的**安装期依赖**同样参与建边（双层消解框架——建图期前置 + 运行期补边、残余来源与收敛闭环、G-02/G-09 例外声明见 6.4.6 引言）：

1. **install 依赖集(S)** = `SpecDepend.requires`（本轮 specparse 显式声明）∪ RpmMetaSources RpmRepo 层（含继承版本产物，B.10）中 `specName == S` 的全部 rpm 的 `RpmMeta.requires`（rpm 真实运行时依赖，含 soname 等 spec 中不可见的自动生成项）。数据定位与 6.2.2「扩散数据源」同源（仅本轮 RpmRepo 层，B.10 消费点矩阵）；无继承数据（RpmRepo 层无 specName == S 的条目，即新包）→ 仅显式集。同名依赖取两集约束的**交集合并**（须同时满足两集约束，`VersionConstraint` 各比较字段并存时按交集收紧；两集约束矛盾时以`RpmMeta.requires`数据为准）。
2. **反查**：与 buildRequires 完全同一 providesInfo 选择链（上述四步裁决不变）。
3. **命中处理**：
   - 提供方 ∈ 本批待构建 spec → **install 边**：`installInDep[S][提供方] = versionConst`，`outDep[提供方]` 追加 S（与 build 边共用 outDep，下游推进/入度合并计算）；
   - 提供方 == S 自身 → **过滤不建边**：同 spec 子包互依赖（如 libfoo-devel requires libfoo）是 rpm 打包常态，单次构建内自洽。**与 build 边自提供的处理不同**（build 自提供形成自环、视为环交破环，见 E-14）；
   - 未命中 → **不建边、不作为下发门禁**：install 依赖的职责是把提供方纳入本批构建排序，其自身在 RpmRepo 缺失**不阻断下发**（构建产物可运行性由 6.4.6 运行期 install 校验兜底）。
4. **数据来源**：RpmMeta.requires 来自本控制器对标准仓库 XML 的解析（B.10）。
5. **残余与收敛**：见 6.4.6 引言（残余来源、可补残余经运行期动态补边修正图、补边成环/不成环残余的两段收敛闭环）。

**buildPayload 解析**：`BuildInfo.spec.buildPayload` 经 YAML 解码 → map；解析失败或非 map 按 E-31 写 `BuildPayloadInvalid` 并停止派发，不回退 `{}`（避免 prefer 静默失效导致建边偏差）；本节仅消费 `prefer` 键（`macros` 键由 C.3 spec 解析消费，见 C.3），`prefer` 非 list → `[]` 的既有宽容规则不属于本次校验范围。

**RPM 可用性两阶段匹配**（构建依赖统一存在性裁决复用）：

```go
func rpmAvailable(sources []rpmMetaSource, name, constraint) bool {
    // 分层顺序: RpmRepo 层在前, BootstrapRepo 层按声明顺序 (15.10)
    for _, src := range sources {
        // 第一阶段: provide 能力名反查(版本约束过滤已内置, prefer 传 nil)
        if getProvideInfo(name, src.ProvidesInfo, nil, constraint).SpecName != "" { return true }
        // 第二阶段: rpm 名兜底(自提供场景, rpmByName 直接索引)
        if meta, ok := src.RpmByName[name]; ok {
            if meta.Version != "" && versionSatisfies(meta.Version, constraint) { return true }
            // 兜底命中脏条目(version 空串) -> 继续查下一来源
        }
    }
    return false
}
```

整体脏数据兜底（无 try/recover，各校验点空串短路 + 解析失败判 false 落地）：任何数据异常（如 `version` 为空导致版本解析/比较失败）一律判不可用（S3 毒丸防护；分层查询下脏条目仅终止当前来源的兜底、继续尝试后续来源，全部来源失败方判不可用）——统一校验在 repo 就绪后统一落 `RpmDependsMissing` 确定性终态，避免 reconcile 每轮出错永久挂起。

**buildRemoves 排除项**：key 以 `-` 开头的 buildRequires（`lstrip("-")` 后不参与匹配）；构建依赖统一校验对象 = `buildRequires` 键集 − `buildRemoves` 键集，逐项经两阶段匹配裁决可用性（6.4.1 条件 2）。

### C.2 RPM 版本比较 <a id="162-rpm-版本比较"></a><a id="b2-rpm-版本比较"></a>

> Go 落地点：`rpmver.go`。

**`vrCompare(x, op, y)`**：op ∈ `{GT, GE, EQ, LE, LT}`，非法 op 返回 error：

1. **release 预处理**：任一侧不含 `-` 时，两侧都截去首个 `-` 及之后部分（仅当两侧都含 `-` 时 release 段才参与比较；该规则使 `1.0-2` 与 `1.0` 判**相等**——真实 rpmvercmp 中 `1.0-2 > 1.0`，`EQ 1.0` 约束可被 `1.0-2` 满足，属已声明接受的偏差）；
2. **epoch 预处理**：不含 `:` 的一侧补 `0:` 前缀；
3. **切段**：按 `.` / `:` / `-` 切为段数组；
4. **逐段比较**（公共前缀长度内）：两段均纯数字且均不以 `0` 开头时转 int 按数值比较（无前导零时的数值语义），否则按字符串字典序比较——即前导零段 `"02"` 与 `"2"` 判不相等；首个决定性差异段即按 op 出结论；
5. **公共前缀相等**：段数长者更大（`1.0.1 > 1.0`）；
6. **段数相等且逐段（数值意义）相等**：按 `EQ`/`GE`/`LE` 为真收尾。

> **RPM 版本比较声明**：本算法**非完整 rpmvercmp**——不做数字/字母交替段切分，混合段（如 `10a` vs `9b`）按整段字符串比较，结果可能与 rpm 包管理器不一致；**前导零数字段按字符串比较**——`"02"` 与 `"2"` 判不相等（真实 rpmvercmp 按数值相等），`1.05` < `1.5` 类似（`"05"` 与 `"5"` 字典序比较时 `"0" < "5"`），均为已声明接受的偏差（仅当两段均纯数字且均不以 `0` 开头时才走数值比较）。

**`versionSatisfies(actual, constraint)` 三态语义**（S3 脏数据防护）：

| constraint | actual | 结果 |
|---|---|---|
| 全空字段（五字段均为空串，Go 值类型无 nil） | 任意非空 | `true`（无约束全通过） |
| 非空 | 空串（产物版本缺失，如 RpmRepo 脏数据 version 为空串） | `false`（判不可用：统一依赖校验落 `RpmDependsMissing`） |
| 非空 | 非空 | `isResolvable`：逐操作符 `vrCompare` AND 校验 |

### C.3 *.spec 解析规则 <a id="163-spec-解析规则"></a><a id="b3-spec-解析规则"></a>

> Go 落地点：`specparse.go`（解析产物为 `SpecDepend`）。

本节描述当前本地解析实现。按发行版和架构复用环境、逐次沙箱执行的目标方案见 10.2；该方案落地后仍保留本节的命令参数、受限补源、结果建模及不回退原文解析规则，环境级失败与包级失败的区别按 10.2.4 处理。

> **解析产物去向（B.11）**：spec 文件原始内容先写入全局 `Cache.specFileCache`（两层 key `commitID`→`specFileName`，LRU，写入与解析成败解耦），解析结果（`map[string]SpecDepend`）按 specName 合并为 BuildInfo 级全量视图后写入 per-BuildInfo 缓存 `Cache.specDependsCache`（key = `<namespace>/<buildinfo.name>`，6.2.2），不再落库至 `BuildInfo.spec`。

**解析流程**：固定使用 `rpmspec --target=<arch> -P <spec路径> --load=<宏定义文件> --define "_sourcedir <隔离SOURCES目录>"` 展开，再按下述行语法建模。执行前静态扫描原始 spec 的 `SourceN` 声明，仅对 `%{load:%{SOURCEN}}` 和 Lua `io.open(rpm.expand("%SOURCEN"))` / `io.lines(...)` 中明确引用的根目录文本文件预取；文件名只允许字面量或使用字面量 `Name` 展开 `%{name}`，不解释任意宏或 Lua。普通 `SourceN` 声明不触发预取。报错包含 `No such file or directory` 或 Lua 的 `Unable to open`，且指向隔离 `SOURCES` 目录内文件时，可补取同一仓库、同一 commit 的根目录文件后重试。预取与重试合计最多 3 个文件、每个不超过 1 MiB；其他路径或解析错误不补取。命令不可用、超时、最终非零退出码或 stdout 为空均视为该 spec 解析失败，不回退到原始文本解析；跳过该 spec，按来源 key 写 PrepareFailed 条目，错误仅保存在 `SpecResult.message` 中，不汇总到 `BuildInfo.status.conditions`；`No compatible architectures found for build` 同样按解析失败处理，不特殊转换为 `ArchUnsupported`，不阻断同仓库其余 spec。controller-manager 镜像必须安装提供 `rpmspec` 的 `rpm-build`。

`rpmspec` 是本地子进程，`exec.Command` 不包装 shell，但 RPM 宏解析本身会执行 `%(...)` 和 `%{lua:...}`。包仓库中的 spec 与 `--load` 宏文件因此能以 controller-manager 身份执行代码；当前实现要求全部包源可信，尚未提供解析隔离。

**Python 解析依赖**：镜像显式安装 `python3` 和 `python3-unversioned-command`，后者提供运行 Python 3 的 `/usr/bin/python`，支持 spec 在展开时计算 `python(abi)` 等依赖版本。`%{__python}`、`%{__python3}` 和 `%{python3_version}` 等宏由 `rpm-build` 依赖的 `openEuler-rpm-config` 提供，不硬编码 ABI 版本。解析使用 Controller Manager 镜像内的 Python，不等同于目标发行版的完整构建环境；不提供 Python 2，也不自动安装全部 `BuildRequires`。缺少其他解析依赖仍按上述解析失败规则处理，不忽略错误或伪造版本。

**`--load` 宏定义文件行语法**：

- 文件为 **UTF-8 纯文本、非 JSON**；行内容来源为 `BuildInfo.spec.buildPayload`（YAML）解析后的 `macros` 键（**宏定义行列表**），**逐项原样写入并追加 `\n`**——不补 `%define`/`%global` 前缀、不做转义/排序/去重/校验，行内容语义完全交由 rpmspec 解释；
- 列表项为空串 → 写出空行（rpmspec 忽略）；`macros` 缺失或非 list → **文件仍须创建但为空**，表示没有额外的构建宏定义；
- 该文件的生命周期为单次解析调用，调用结束即删除临时目录；
- `--load` 文件由 rpmspec 消费；展开后的文本由包内解析器提取字段。

**输入文本行格式语法**（输入为 rpmspec stdout）：

- **行切分与续行**：按行独立解析；**不支持续行**——行尾 `\` 不做拼接，作为普通字符保留在值内；空行与 `#` 注释行不命中任何 tag，直接忽略（仅「多行累积」期间例外）。
- **tag 命中**：每行按固定顺序尝试固定模式表，**首个命中的 tag 生效**（`%package`/`%define`/`%global`/`%description`/`%changelog` 优先，最后是"任意 `%<小写字母或下划线>` 开头宏行"兜底）；模式锚定行首，**tag 名大小写不敏感**（`Name:`/`name:`/`NAME:` 等价），tag 名与 `:` 之间允许任意空白；**值大小写敏感、原样保留**；既不命中 tag 模式、又不命中兜底宏行的行（如 `%Package devel`、纯文本行）整行丢弃（「多行累积」期间除外，见下）。
- **值提取**：单值 tag（`Name`/`Version`/`Epoch`/`Release`/`URL` 等）只取 `:` 后首个非空白连续串，行内其余内容丢弃；约束/列表类 tag（`BuildRequires`/`Requires`/`Provides`/`ExclusiveArch`/`ExcludeArch`）取 `:` 后整行（含内部空白；尾部空白由后续 tokenizer / 字段切分消化）。
- **分节边界**：`%package <name>` 与 `%package -n <name>`（**区分大小写**）切换"当前子包"上下文——`-n` 形式取该行**最后一个空白分隔字段**为子包名，其余形式为 `<主包名>-<name>`；`%prep`/`%build`/`%install`/`%files`/`%check`/`%setup`/`%ifarch`/`%if`/`%endif` 等宏行**不构成结构、整行忽略**，故 tag 采集**不受 section 与条件块边界限制**；`%changelog` 复位"当前子包"上下文。
  - **子包归属**：`%package` 之后命中的 `Requires`/`BuildRequires`/`Provides`/`ExclusiveArch`/`ExcludeArch` 记在**子包对象**上、**不并入 spec 级结果**（与老实现只消费 spec 级属性的行为一致，不合并子包属性）；`Source\d*`/`Patch\d*` 为老实现补丁的例外（子包场景回落到 spec 级）——该类字段本控制器不消费。
- **重复 tag 归并**（同一 spec 内同名 tag 多次出现）：

  | tag 类别 | 归并语义 |
  |---|---|
  | 单值 tag（`Name`/`Version`/`Epoch`/`Release`/`URL`/`Summary` 等） | **后者覆盖**（直接赋值） |
  | `ExclusiveArch`/`ExcludeArch` | 逐行**累加**；同一行内再按空白切分为多项，后出现行的各项整体排在已有列表之前（老实现补丁 `split(None)` + `extend()` 语义；本控制器仅做白名单判定，顺序不敏感） |
  | `Requires`/`BuildRequires`/`Provides` | 逐行**追加**（保序，多行均生效）；行内按「requirement 解析」归并，同名同操作符的版本**后者覆盖** |
  | `Source\d*`/`Patch\d*` | 列表追加 + 按 tag 名（含序号）建字典，同序号后者覆盖（本控制器不消费） |
  | `%define`/`%global` | 写入 spec 宏表，**同名后者覆盖**；宏名不属于既有 tag 名时同时写为 spec 属性 |
- **多行累积**：`%description`/`%changelog` 行**不产出同名值**，而是开启多行模式；直到下一个命中 tag 的行结束。本控制器不消费这两个字段。

**残留宏展开（`rpmspec -P` 后的包内字段解析）**：

- 可识别形式仅 `%{...}` 且花括号内**不含空白**（`%{name}` ✓；`%{ name }` 不识别、原样保留）；不支持 `$(...)`/`%(...)` 与无花括号 `%name`；
- 取值来源与优先级：spec 宏表（`%define`/`%global` 定义，覆盖同名 `buildPayload.macros` 简单定义）→ `buildPayload.macros` 简单定义 → spec 同名属性（`Name`/`Version`/`Release`/`Epoch` 等）；
- **未定义或取值为空 → 原样保留字面量**（不删空）；RPM 系统宏由前置 `rpmspec` 展开；
- 条件宏：`%{?x}` 在 x 已定义时取 x 的值，否则为空串；`%{?x:body}` 在 x 已定义时展开 body，否则为空串；`%{!?x:body}` 与 `%{!x:body}` 在 x 未定义时展开 body，否则为空串。body 可包含嵌套 `%{...}`，按配对花括号解析；`%{!x}` 无 body 且 x 未定义时按现有规则视为 parseFailed；
- 递归展开：替换结果若仍含 `%{...}` 继续展开，直至一轮替换无变化为止；
- 应用点两处：约束/列表类整行值（在 tokenize **之前**）、各字段取值（`version`/`release`/`epoch`/`provides.name`/`specName`/`exclusiveArch` 逐项/版本约束值）。

**解析产物模型（pyrpm 等价）**：

`rpmspec -P` 展开后的文本按上述行格式建模，本控制器仅消费下列 tag（**只取 spec 级取值**，子包 section 内的同类 tag 不并入）：

| tag / 属性 | 产出字段 | 说明 |
|---|---|---|
| `name` | `specName` | 见「specName」 |
| `version` / `release` / `epoch` | `version` | 经「版本拼接」得到最终值 |
| `requires` | `requires` | 见「requirement 解析」 |
| `buildRequires` | `buildRequires` / `buildRemoves` | 见「buildRequires 分流」 |
| `provides` | `provides` | 仅 name，见「provides」 |
| `exclusiveArchList` / `excludeArchList` | `exclusiveArch` | 见「exclusiveArch 归一」 |

- 各字符串取值（`name` / `version` / `release` / `epoch` / `provide.name` / 版本约束）对残留宏引用调用 `expandMacros(value, spec)`；
- 每个 spec 文件产出一条 `specparse.SpecDepend`（类型定义随生产者置于 specparse 包，不属于 API schema），附加 `specFileName`（`git show` 输出路径的 basename，含 `.spec`）与 `repoName`（包仓库名）；
- 同仓库/跨仓库多 spec 按 `specName` 归并（同名后者覆盖，即 `depends[specName] = depend`）；

**requirement 解析**（requires 与 buildRequires 共用；两阶段，由 `tokenizeRequirements` 与 `parseRequirement` 完成；输入仅为 spec 级集合）：

*阶段 A：行值 → token 序列 → `{name, operator, version}`*

1. **先宏展开、后切分**：对整行值先做宏展开，故宏展开结果中新增的空白/逗号会产生额外 token；
2. **切分边界仅为空白与逗号**：按 `[\t\n, ]` 切分并丢弃空串（`Requires: gcc, gcc-c++` → 两个 token）；`\r`、`\f`、`\v`、全角空格**不是**分隔符，会黏附在 token 上；
3. **操作符三元组合并**：token 为 `>=`/`!=`/`>`/`<`/`<=`/`==`/`=` 之一时，与前一 token 合成 `"<name> <op>"`，再把紧随的下一个 token 合成 `"<name> <op> <version>"`；若操作符 token 无前置 token（老实现对空列表 `pop()`）直接抛错 → 该 spec 整体 parseFailed（E-23）；
4. **拆解正则**为 `(.*?)\s+([<>]=?|=)\s+(\S+)`（**操作符两侧须为空白**，version 为不含空白的连续串）；不匹配则整串作为 name、无 operator/version；
5. 因此 **`=>` / `=<` 不在阶段 A 的合并集合内**（老实现集合仅 `>= != > < <= == =`），raw spec 中的 `binutils => 2.31`、`x =< 1` 会被切成三个独立 token，由阶段 B 的 flag 机制收敛；`name==version` 无空白形式也不在正则内拆解（由阶段 B 兜底）；`!=` 虽可合并但正则不含 `!`，会整体落入 name。

*阶段 B：`{name, operator, version}` 序列 → `{name: {op: version}}`*

- 操作符映射（唯一映射表，未列出的操作符不识别）：`>` → GT，`=`/`==` → EQ，`<` → LT，`>=`/`=>` → GE，`=<`/`<=` → LE；
- name 恰为 `with` 的项**整项跳过**（rich dependency `(pkg with other)` 的拼接词；精确匹配，非前缀匹配）；
- name 为裸操作符（命中上表）→ 记 flag，**下一个** token 的 name 作为版本回填到上一条已入集的 name（LIFO `pop()`）；典型来源为阶段 A 未合并的 `=>`/`=<`；
- `==` 内联形式（`name==version`，无空白）拆分为 `{name: {EQ: version}}`，**整键替换**（覆盖该 name 已有结果）；
- `(` 前缀剥离（分组语法 `(name >= ver)`，仅剥离 name 首字符）；version 尾部**单个** `)` 剥离；
- 其余项：name 首次出现即登记空字典；无 version → 仅登记；有 version → `res[name][operatorToWord(op)] = 宏展开(version)`（同名同操作符**后者覆盖**）。

**buildRequires 分流**：解析结果中 key 以 `-` 前缀的项 → `buildRemoves`（去除前缀后作为 key），其余 → `buildRequires`。

**版本拼接**：`epoch` 非空且非 `"0"` 时 `epoch:version`；`release` 非空时追加 `-release`。

**provides**：仅取 provide 的 name 并宏展开（列表，不带版本）。

**exclusiveArch 归一**：`exclusiveArchList` 逐项宏展开，**未声明或为空 → 平台默认架构全集** `var defaultExclusiveArch = [...]string{"x86_64", "aarch64", "loongarch64", "riscv64", "ppc64le", "sw_64"}`（Go 侧以包级数组定义于 `specparse.go`，使用时复制，剔除架构不修改原数组）；`excludeArchList` 同样逐项宏展开，并先做 `x86` → 追加 `x86_64` 归一（老实现对专属/排除两侧统一执行该归一），再逐项从专属结果中移除；专属侧归一后含 `x86` 时同样追加 `x86_64`。归一后列表恒非空（架构白名单判定依据）。

**specName**：`spec.name` 宏展开。

## 附录 D：边界情况处理 <a id="十四边界情况处理"></a><a id="附录-c边界情况处理"></a>

每条边界情况在本表仅做索引（场景 + 一句话处理 + 权威位置），完整判定规则、失败分支与门禁语义以权威小节为准。

| 编号 | 场景 | 一句话处理 | 权威位置 |
|------|------|-----------|----------|
| E-01 | Processing 下 specResults 为空 | 记录错误并等待人工处理，不回退或自动完成 | 6.3 步骤 1 |
| E-02 | 网络瞬时错误 | 调用内重试及耗尽后的返回统一按 6.5 | 6.5 / 9.1.1 |
| E-03 | **父 Build 不存在（已删除）** | 视同父 Build 已中止，置 BuildInfo 为 `Aborted` 中止终态并保留对象 | 6.1 中止路径 / 5.4 |
| E-04 | **Job list 返回空列表** | 正常情况（initBuildInfo 阶段首次执行），不报错，继续后续逻辑 | 6.2 步骤 1 |
| E-05 | Job 缺失 spec-name 或不属于构建集 | 回填跳过并记录 OrphanJob；停止派发的完成检查仍覆盖所有关联 Job | B.3.2 / 5.5 |
| E-06 | **Cache.dcgDict 构建失败（specDepends 数据异常）** | 记录 condition `DcgBuildFailed`，返回 nil 等下一轮，不推进 phase | 6.2 步骤 2 / 8.1.1 |
| E-07 | 环内节点达到派发次数 | 不再下发；未达到的按有效 required 推进 | 6.4.2 / 5.4 |
| E-08 | RpmRepo GET 5xx/超时 | 写 `RpmRepoRetrying=True`（reason=`RpmRepoQueryFailed`）后整轮返回 error 并退避重试，不累计停止次数；确定性 4xx 请求拒绝按 E-29 处理 | 6.1 / 6.5 / E-29 |
| E-09 | 同 key 重复入队 | 单键串行，状态写冲突按统一协议处理 | 8.2.1 / 8.2.2 |
| E-10 | **BuildInfo 在 reconcile 过程中被外部删除** | 更新 status 时返回 404，捕获并静默退出本次 reconcile（返回 nil，不退避重试） | 6.5 写错误分流 / 8.2.2 |
| E-11 | Job 创建结果未知 | 按创建意图确认，后续 List 回填兜底 | 8.2.3 |
| E-12 | **BuildInfo.phase 为未知值（非 Pending/Processing/Completed/Failed/Aborted）** | reconcile 中跳过（返回 nil），记录 error 日志 | 8.1.1 瞬时事件（`UnknownPhase`） |
| E-13 | 所有节点均在环中且未下发 | 选择破环点并执行 bootstrap 门禁 | 6.2.1 / 6.4.5 |
| E-14 | 节点存在自环 | 按环节点参与选点及派发门禁 | 6.2.1 / 6.4.5 |
| E-15 | 多代 Job 时间字段缺失或非法 | 按多代排序规则处理 | 6.4.3 |
| E-32 | single 稳定发布入口确认 | 仅 404/ReleaseNotPublished 正常省略稳定仓；网络、超时、408/429/5xx、其他 404 及损坏/不完整响应均可重试，不消耗包级失败预算；401/403、非法请求、Config 缺失/实例缺失等配置错误返回 PermanentError。这些请求错误暂停新派发但不阻止已有 Job 回填；恢复后重新确认，不使用过期探测结果。确认尚未发布且 bootstrap 仓为空时，写 RpmRepoUnavailable=True（reason=BootstrapRepoRequired），按 5.5 停止派发并失败收敛，不再等待仓库恢复 | 6.2.3 / Artifact Manager 9.3 |
| E-16 | **RpmRepo 资源不存在** | 非 single 写 `RpmRepoRetrying=True`（reason=`RpmRepoNotFound`）并记录日志，本轮不持有 RpmRepo；首次建图与依赖裁决等待后续轮次，已有 Job 仍可回填。资源及所需元数据就绪后清除该条件，不因 404 次数停止。single 不调用 RpmRepo GET。contentURL 为空也是正常空态；XML 下载失败继续重试，连续解析失败与确定性错误按 E-29 处理 | 6.1 / B.4 / B.10 / E-29 |
| E-17 | 直接上游 Failed | 不递归传播失败；按有效 required 和依赖存在性裁决 | 6.4.2 / 6.4.1 |
| E-18 | 构建依赖缺失或版本不满足 | 依赖不可满足与数据暂不可用分别处理 | 6.4.1 / B.10 / E-29 |
| E-19 | **目标架构不在 spec 的 exclusiveArch 白名单内** | `specResults[key].status=ArchUnsupported`，message 留空，不提交 Job；其下游按 E-17 自判（不传播标记）；已有进行中 Job 的 spec 不回溯标记。判定基准/空列表解析期归一（运行期不出现空列表）/父 Build 同轮持有与查询失败处理/挂载点（initBuildInfo 步骤 3、advanceDownstream 步骤 4 创建 Job 前，`single` 同样在创建前执行）见权威节；**arch 为空**（Build/标签缺失或 arch 值为空，异常数据）→ 本轮跳过 exclusiveArch 校验（视为通过，数据缺失不误杀构建）+ 告警日志，后续轮次数据恢复后恢复校验 | 6.2 步骤 1.5 / 6.2 步骤 3 / C.3 / 8.1.1 |
| E-20 | **所属 Project 处于 `Terminating`** | parentAbortGuard 置 BuildInfo 为 `Aborted` 中止终态并保留对象（Project 级联回收）+ 失效 dcgDict 缓存；Project 名 = `BuildInfo.metadata.namespace`（无 project-name label，取值来源唯一） | 6.1 级联路径 |
| E-21 | **Project 查询失败（5xx）/ 不存在（404）** | 5xx → 返回 error 退避重试；404 → 记录日志返回 nil，下一轮重评估；404 **不触发置终态**，与 E-03 的 Build 404 语义不同 | 6.1 parentAbortGuard |
| E-23 | spec 下载/解析确定性失败 | `full`、`incremental`、`specified` 和 `single` 均按 spec 粒度跳过；仓库级读取失败跳过该仓库，记录 PrepareFailed 条目，诊断仅写入该条目的 `SpecResult.message`，不汇总到 BuildInfo conditions。`incremental`/`specified` 空集正常完成；`single` 空集按 6.2.3 失败收口。瞬态失败保持 Pending。 | 6.2.2 / 6.2.3 / 8.1.1 |
| E-24 | Snapshot 的包仓库条目不可用 | 条目缺失但仓库仍在 `spec.packageRepos`，或 `retryable=true` 时保持 Pending；确定性失败或种子仓库已不在 `spec.packageRepos` 时，`incremental`/`specified` 同样降级并记录 `SpecCommitMissing`、PrepareFailed 条目。`single` 空集按 6.2.3 收口。 | 6.2.2 / 8.1.1 |
| E-27 | **`Config/build-resource` 不可用** | GET 404 按 8.1.1 的 `ResourceConfigUnavailable` 生命周期处理。其他读取错误、响应契约错误或内容反序列化失败时不创建本轮新 Job，记录错误并按 6.5 重试，不写包级失败；内容有效时按 B.3.1 合并资源规则 | 8.1.1 / B.3.1 / [Config 设计](data-models~config.md) 第 3 章 |
| E-28 | 非 single 的 release.phase=Failed | 写 ReleaseUnavailable=True（reason=RpmRepoReleaseFailed，message 记录 RpmRepo 名），按 5.5 停止派发并等待已有 Job 收敛 | 5.5 / 2.5 |
| E-29 | RpmRepo 确定性错误或 XML 连续解析失败 | 按 B.10 的错误分类验证暂时错误重试、连续解析失败计数及恢复清零；升级时以一次 status 写入清除 `RpmRepoRetrying` 并写入 `RpmRepoUnavailable`，按 5.5 停止派发并收敛 | B.10 / 5.5 |
| E-30 | 当前 Snapshot GET 404/5xx/超时连续失败达阈值（默认 3 轮，每轮至多计一次） | 持久化 SnapshotUnavailable=True（reason=SnapshotNotFound / SnapshotQueryFailed，message 记录对象名、最后错误及连续失败次数），停止派发并按 5.5 等待已有 Job 全部终态后写 Completed。未触发停止时检查整体成功清零；停止标记写成功后清除计数，重启按标记恢复、不重新计数。Completed 后父 Build 按 2.5 对应 condition 收口 | 4.4 / 5.5 / 6.1 / 8.1.1 |
| E-31 | `BuildInfo.spec.buildPayload` 配置校验失败 | YAML 语法或顶层结构错误，以及 `rpmbuild_script` 类型/名称错误均在新 Job 创建前写 `BuildPayloadInvalid=True/reason=BuildPayloadParseFailed`；message 写具体错误，不回显完整 payload。复用父 Build 中止的分页扫描与每轮最多 100 次 `/abort` 尽力尝试，失败记 `JobAbortFailed`；尝试结束即写 `phase=Failed`，无需等待 Job 终态，保留现有状态快照。父 Build 和 RpmRepo 按该 phase 收口；修正 Project 配置仅影响新 Build | 2.5 / 5.5 / 6.1 / 8.1.1 / B.2.2 |
