# RpmRepo Controller 设计

中文 | [English](../../en/design/controller-manager~rpmrepo-controller.md)

## 1. 定位、目标与非目标 <a id="一定位与范围"></a>

RpmRepo Controller 是 controller-manager 中负责把构建产物物化为 RPM 仓库并驱动仓库正式发布的控制器。

职责：

- 消费 BuildInfo、Job、Build 的信息，维护 RpmRepo.status，推进构建产物物化与仓库正式发布；
- 支持重复调谐与重启恢复，提供结构化日志和指标。

业务状态写入范围为 `RpmRepo.status`；删除时通过主资源 PUT 移除自身 finalizer。Build Controller 根据发布结果推进 Build 状态。所有物化与发布动作通过 `ArtifactManagerClient` 的 HTTP 接口完成。

不直接操作仓库文件，不在选批阶段读取或验证 RPM，不处理 single 构建。只固化输入并调用 Artifact Manager；物化、激活和目录清理由该服务完成。

## 2. 依赖与组件边界 <a id="二依赖与组件边界"></a>

RpmRepo Controller 运行在现有 `controller-manager` 框架内，实现目录为：

```text
backend/controller-manager/pkg/controllers/rpmrepo/
  controller.go            # Controller 定义与 initializer：依赖注入、Source handler 注册、BaseController 组装
  reconciler.go            # Sync(ctx, key) 主流程：键分派、确保对象、选批、恢复、发布驱动、收口
  batch.go                 # 候选 Job 过滤、稳定排序、批次上限、repositoryUID 计算
  transition.go            # transition 状态机：写入、恢复、提升、失败收口
  cleanup.go               # 检查点排空、仓库删除和 finalizer 收敛
  publish.go               # 发布驱动与发布状态机：提交、轮询、结果收口
  publishpolicy.go         # PublishPolicy 接口、PublishPolicyInput、PublishDecision 与默认 DefaultPublishPolicy
  artifactclient.go        # ArtifactManagerClient 接口与 HTTP 实现
  artifactclient_fake_test.go   # ArtifactManagerClient 的内存 Fake
  client.go                # 类型化 Client 接口与共享 client 适配实现
  fake_test.go                  # Client 的内存 Fake
  conditions.go            # MergeCondition（条件 Type / Reason 常量复用公共 ebs/v1）
  metrics.go               # rpmrepo_controller_* 指标注册
```

依赖与注入：

- `Controller` 持有 `BaseController`（队列/Worker）、`Client`、`ArtifactManagerClient`、`PublishPolicy`、`clock.Clock` 与配置；
- 构造时注入 `clock.Clock`（`k8s.io/utils/clock`）：生产用 `clock.RealClock{}`，测试用 `k8s.io/utils/clock/testing.FakeClock`；业务代码不得直接调用 `time.Now()` / `time.Since()`；
- `const Name = "rpmrepo"`；initializer 构造客户端和 `DefaultPublishPolicy`，注册非终态 RpmRepo 及删除中 BuildInfo、RpmRepo 的 PollingSource handler，共用 `BaseController` 队列，不注册 Job Watch 源；
- reconcile 内所有 ebs-apiserver 访问只通过 `Client`，所有发布访问只通过 `ArtifactManagerClient`；单测注入包内 Fake。

### 2.1 装配与配置

- 队列只使用 `{project}/{buildName}`，分别对应 `RpmRepo.metadata.namespace` / `RpmRepo.metadata.name`；同一对象的过程仓和发布由同一轮调谐按状态推进。按既定约束，同一 `{project}/{arch}` 同时最多一个待处理的 RpmRepo；发布候选仍按 RpmRepo 的 `ebs.io/target-arch` 标签过滤并复核；
- 控制器自有配置项（启动阶段校验，非法即启动失败）：
  | 配置 | 默认值 | 校验规则 |
  | --- | --- | --- |
  | `--rpmrepo-max-jobs-per-batch` | `100` | 必须 `> 0` |
  | `--rpmrepo-materialize-retry-limit` | `3` | 必须 `> 0`；物化可重试失败的重试次数上限，首次提交不计入，判定见第 6.1 节 |
- 每轮从 Project 的 `ebs.io/artifacts` annotation 选择 Artifact Manager 实例（未设置时为 `default`）；已有过程仓 `contentURL` 带实例名时沿用其实例，旧的无实例地址沿用 `default`。再从本轮 `Config/services` 快照读取 `artifactManagers[instance].internalURL`，配置读取与更新边界见 [服务配置消费规则](data-models~config.md#45-controller-manager-消费与更新边界)；BuildInfo 下载过程仓元数据时也从该 Config 解析逻辑 URL。`--artifact-manager-timeout` 默认 `30s`，必须大于零。Job 中保留 `artifact://{instance}/...` 逻辑地址，由 Runner 使用 Job 可访问的地址解析。首批物化尚未生成 `contentURL` 时，不应变更 Project 的实例 annotation。
- Artifact Manager 的相对内容路径统一按当前实例转换为 `artifact://{instance}/repositories/...`，包括 `default` 实例。读取已有无实例地址 `artifact:///repositories/...` 时按 `default` 解析；继承基础仓时保留原地址及实例，不按当前 Project 配置改写。
- 框架配置沿用 `controller-manager.md`，不单独覆盖 worker 数和轮询周期；`--controllers` 控制本控制器启停。
- 物化退避复用框架参数 `--controller-slow-retry-initial-delay`（30s）、`--controller-slow-retry-max-delay`（15m）、`--controller-slow-retry-jitter`（0.2）；计算、预算与等待规则统一见第 6.1 节。
- 配置校验时机：所有静态配置在 `options.Parse` 阶段完成校验，非法时 controller-manager 直接启动失败，不得延迟到单个对象的 reconcile 中处理；
- `ArtifactManagerClient` 使用配置地址构造失败时，该对象本轮调谐返回配置错误；不能使用其他实例地址兜底。
- 慢速重试参数从框架 `init.Config` 读取并传入 `controller.WithSlowRetry(...)`，同时供物化退避计算使用；控制器自有 Config 不重复承载这三项。

### 2.2 组件依赖与框架接入 <a id="22-组件依赖与最小框架改动"></a>

**组件依赖与数据流**

```text
① 事件源                              ② RpmRepo Controller                 ③ 数据面 / 外部依赖
──────────────────────────          ──────────────────────────────        ──────────────────────────────
PollingSources ─key────────▶   reconcile（经包内 Client）      ──────────▶  GET、PUT（主资源或 /status）
                                        │                                  Artifact Manager
                                        └─ 物化 / 查询 / 发布 ───────────▶  /internal/v1/projects/{project}/builds/{buildName}/repositories
                                                                           /internal/v1/projects/{project}/builds/{buildName}/releases
                                                                           /artifacts/v1/.../manifest
```

**框架接入**

- Source 装配复用 `PollingSourceFactory.ForResource(gvr, period, options)`，具体规则见 2.3。
- 复用共享 client 的 `Get` / `ListProjectPage` / `UpdateStatus`；
- 不为 `Retry-After` 修改共享客户端或控制器框架：带 `Retry-After` 的 `429` / `503` 由本控制器换算为 `ReconcileResult{RequeueAfter}`（见第 5 节）；
- `cmd/controller-manager/main.go` 的 initializer map 已注册 rpmrepo。

### 2.3 Source 装配语义

业务与删除 PollingSource 共用队列，周期沿用 `--poll-period`（默认 10s）。Job 完成由下一轮轮询发现；实际处理时间还受队列等待、请求耗时及错误重试影响。

- `rpmrepos`：注册 `PollingSourceFactory.ForResource(RpmReposGVR, period, metav1.ListOptions{FieldSelector: "status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped"})` 的 handler（`RpmReposGVR` 已由框架 `source` 包内置）。Add/Update 事件按 `{namespace}/{name}` 入队；Delete 事件仅记录日志；
  - 过滤语义：本源**只带** `fieldSelector`（由单个对象 key 重算），不带 `labelSelector`；只排除「发布终态（`release.phase ∈ {Ready, Failed, Skipped}`）」的 RpmRepo。过程仓不再有相位，apiserver 对 RpmRepo 的**字段**选择器只有 `metadata.name` / `metadata.namespace` / `metadata.deletionTimestamp` / `status.release.phase`（labelSelector 另行支持，发布候选查询见 §5.3），因此不能按过程仓状态过滤。字段缺失（`release` 为 null）视为「不等于任何具体相位」，不会被排除。RpmRepo 的 `ebs.io/target-arch` 标签由 Build Controller 在创建时写入、apiserver 创建校验强制存在；
  - 成本控制：物化在途与失败收口的对象都会每轮入队，但**重试路径完全不写 status**（计数在 Artifact Manager 侧，`attempt` 只通过响应读取），等待路径在状态未变化时也不写 status（见 5.2）；对象收敛到 `release.phase ∈ {Ready, Failed, Skipped}` 后即被本过滤排除；
  - RpmRepo 的 `status` 变化只用于触发重算，reconcile 内仍以最新 GET 的对象为准。
- 删除源：按第 7 节的删除选择器分别轮询 BuildInfo、RpmRepo，只读取 metadata，以同名 key 入队，不受业务终态过滤影响。Build 删除先标记 BuildInfo，若 BuildInfo 已不存在则直接标记 RpmRepo，因此由这两个删除源触发收敛；reconcile 仍读取父 Build 状态。
- 本控制器不注册 Job Watch 源，不按 buildType 分支；single 不创建 RpmRepo，其 RPM 源由 BuildInfo Controller 直接选择稳定发布入口。非 single 的 `publish=false` 对象继续处理过程仓，完成后才写入 `Skipped`。
- 满足发布条件时在当前对象的调谐中继续推进发布；后续轮询仍用相同 key 恢复在途工作，不需要独立的发布事件源。
- 首次同步：manager 等待全部 Source `HasSynced` 后才启动 Worker；重启后由业务与删除源的首轮 List 为所有待处理对象重建 `{namespace}/{name}` 键（Job 侧不做全量 List：候选按对象名逐一 `ListJobs` 过滤）。

### 2.4 上游契约 <a id="十三上游契约"></a>

1. **Build Controller**：仅非 single 创建与 Build 同项目、同名的 RpmRepo，继承基线保存到 repository.repositoryUID/contentURL，并写入与 Build.spec.arch 一致的 ebs.io/target-arch 标签。single 不创建对象。
2. **BuildInfo Controller**：创建 Job 时写入 `ebs.io/build-name`、`ebs.io/spec-name`、`ebs.io/target-arch`；`BuildInfo.status.phase=Completed` 表示不再创建 Job 且所有 Job 均已终态；`Failed` 表示配置校验失败后立即停止派发，已有 Job 可能继续运行或创建结果迟到，不能用 Failed 推断 Job 已收敛。只有 Completed 允许发布复核与“无可发布产物”判定，Failed 触发发布失败终局；过程仓在 Pending/Processing 期间仍可推进。
3. **Runner**：需要归档的 Job 在 Manifest 成功封账后才写 `Succeeded`；无需归档的 Job 可以没有 Manifest。每个 Job 只能成功封账一次，封账后内容不可变。可选 RPM 签名纳入封账，控制器无需增加签名调用或轮询；物化使用最终产物，契约见 [Artifact Manager Manifest 封账](artifact-manager.md#52-提交并完成-job-上传清单)。
4. **Artifact Manager**：提供检查点恢复所需的幂等提交、自动发布和过程仓 attempt 计数保证，具体契约统一见第 6.1 节。

## 3. 状态机 <a id="五状态机"></a>

```mermaid
flowchart TD
    A[读取对象与父资源，先处理删除和中止] --> B{已有检查点?}
    B -->|是| C[查询并恢复原操作]
    B -->|否| D[选择未消费的成功 Job]
    D --> E[CAS 固化批次检查点]
    E --> F[请求过程仓物化]
    C --> G[确认结果]
    F --> G
    G --> H[原子提升过程仓版本与消费记录]
    H --> D
    D -->|构建完成且输入收敛| I[检查发布策略与本轮产出]
    I --> J[固化发布检查点并请求发布]
    J --> K[确认激活结果，写入发布终态]
```

| 状态 | 含义 |
| --- | --- |
| `repository.transition` | 已冻结的本批输入、基础仓及目标仓库版本，用于重放和恢复 |
| `repository.repositoryUID / contentURL` | 已确认可读的过程仓版本 |
| `repository.sourceJobNames` | 已成功纳入本对象过程仓的 Job 记录 |
| `skippedJobNames` | 已定位到具体 Job 的不可用输入，避免反复选择 |
| `release.transition` | 已冻结的发布输入和排除规则 |
| `release.phase` | 发布进度或 Ready、Failed、Skipped 终态 |
| `CleanupReady` | 已确认停止生产并排空操作，允许清理 Job 输入；不代表过程仓已删除 |

`repositoryUID` 是仓库版本标识，不是 RpmRepo 的 `metadata.uid`。对象 UID 和 resourceVersion 用于防止同名重建与并发覆盖；仓库版本标识用于稳定重放同一物化请求。

### 3.1 发布状态机（`release.phase`） <a id="51-发布状态机releasephase"></a>

`Skipped` 由 RpmRepo Controller 在 publish=false 且过程仓处理完成后写入，可保留本轮生成的过程仓版本，但不正式发布。它与 Ready、Failed 同属发布终态，终态检查先于 Build 中止，不得将其改为 Failed。可用地址保存在 repository.contentURL，release.contentURL 不填写。Skipped 不写发布成功或失败条件、不计发布成功或失败指标，也不表示 Build 已完成。single 不创建 RpmRepo，不参与本状态机。


发布相位 `release.phase`（`release` 缺失表示尚未进入发布阶段）；在途与恢复判据是 `release.transition` 非空，`release.phase` 用于候选过滤（`∈ {Ready, Failed, Skipped}` 为终态）与对外提供发布结论：

| phase | 含义 | 允许的下一步 |
| --- | --- | --- |
| `Pending` | 检查点已写，尚未提交或提交结果未确认 | `Creating` / `Ready` / `Failed` |
| `Creating` | 已提交 `SubmitRelease`，Artifact Manager 处理中 | `Ready` / `Failed` |
| `Ready` | 已激活，稳定入口可读（`release.contentURL` 非空） | 终局；不再重复提交 |
| `Skipped` | publish=false 时由本控制器在过程仓处理结束后设置 | 终态；本控制器不再修改 |
| `Failed` | 发布不可重试失败、过程仓失败、Build 主动中止或 BuildInfo 配置失败时的终局登记（后两者分别使用 reason `BuildAborted`、`BuildInfoFailed`） | 终局；修正内容需新建 Build |

发布成功清空 `release.transition`，失败/中止保留检查点；业务终态不再推进发布，但 Build 或 BuildInfo 删除时仍按第 7 节排空。发布门禁、策略、候选扫描及普通在途恢复以 5.3 为准。

### 3.2 条件与时间 <a id="九条件与时间"></a>

条件允许以下 type；condition type 必须区分过程仓错误与正式发布错误（对齐 `docs/zh/design/data-models.md`）：

| type | 含义 | True 时机 | False 时机 |
| --- | --- | --- | --- |
| `CleanupReady` | 停止新增操作且所有登记的外部操作已结束，确认不可撤销 | 两类 transition 均已排空，reason=`OperationsDrained` | 不写 False/Unknown 占位；未确认时无此条件 |
| `PackageConflict` | 本构建已成功物化的批次中发生过 RPM 文件名或 NEVRA 冲突 | 首次收到本批 `PackageConflict` 告警，reason 同名 | 不写 False，后续批次保留告警 |
| `RepositoryReady` | **最近一次批次的结果**：`True` = 最近一次批次成功提升；`False/reason=RepositoryCreationFailed` = 最近一次批次失败收口；未设置 = 尚无批次结果（含仅继承基线、从未物化的对象） | 每次成功提升当前版本 | 过程仓失败收口（重试耗尽或不可重试失败） |
| `PublishSucceed` | 正式发布是否成功 | 发布 `Ready` 后写入 | 发布不可重试失败（`409` / `422` / `Failed{retryable=false}`）、过程仓失败收口（重试耗尽 / 不可重试失败）时的终局登记（由 §5.2 失败收口同次写入），"无可用版本"的发布失败终局（§5.2 第 5 步），已放弃批次被外部清空后的重新收口（§5.2 第 1 步），同名 Build 被中止（reason `BuildAborted`），或 BuildInfo 进入 `Failed`（reason `BuildInfoFailed`） |

condition merge helper：

```go
func MergeCondition(conditions []metav1.Condition, condType string, status metav1.ConditionStatus, reason, message string, observedGeneration int64, now time.Time) ([]metav1.Condition, bool)
```

- `now` 由调用方传入本轮 `Sync` 唯一一次 `clock.Now()` 的结果；helper 内部不读取系统时间或时钟。首次插入条件或 `status` 变化时，将 `lastTransitionTime` 设置为 `metav1.NewTime(now.UTC())`；仅 reason / message / observedGeneration 变化时保留原转换时间；
- `observedGeneration` 取 `RpmRepo.metadata.generation`；结果按 `type` 排序；所有字段无变化时返回 `changed=false` 并跳过 `/status` 写入，不能仅因传入的 `now` 不同而更新条件；
- Type / Reason 常量复用 `api/ebs/v1/status.go` 中的 `RpmRepoCondition*` / `RpmRepoReason*`；Status 复用 `metav1.ConditionTrue` / `ConditionFalse`，控制器不重复定义。
- Type、Status、Reason 的合法组合统一见 [RpmRepoStatus](data-models.md#rpmrepostatus) 条件表；过程仓成功使用 `RepositoryCreated`，正式发布成功使用 `ReleaseActivated`。失败详情只进日志。文件冲突告警同时写入 `PackageConflict` 条件的 `message`。
- 时间来源：每次 `Sync` 只调用一次 `clock.Now()`，写入统一为 `metav1.NewTime(now.UTC())`；`status.repository.updatedAt` 与 `status.release.updatedAt` 仅在对应字段有效写入时更新。

中止只表示控制器停止推进，不能取消 Artifact Manager 已接受的操作，也不会回滚已经发生的激活；Build 保留 `Aborted` 作为用户中止记录，RpmRepo 以 `Failed + BuildAborted` 表达原因，中止不计入发布失败指标。

## 4. 输入选择与批次 <a id="六输入选择与批次"></a>

**入选条件**

候选来自 `ListJobs(project, metav1.ListOptions{LabelSelector: labels.Set{ebsv1.JobBuildNameLabel: rpmRepoName}.String()})`，即 `labelSelector=ebs.io/build-name=<RpmRepo 名>`：只有 `ebs.io/build-name` 参与服务端过滤，归属键与 §2.3 的轮询触发同源；`Job.status.phase` 与 `ebs.io/spec-name` / `ebs.io/target-arch` 一律在控制器侧按下列规则校验，不附加 `status.phase` 字段选择器，因此同 Build 的非 `Succeeded` Job 也会被列出、并按规则 1 显式跳过。`ebs.io/build-name` 缺失的 Job 不会出现在任何列表、也不会被任何键看到（该 label 由 BuildInfo Controller 负责写入，缺失属上游契约问题，本控制器不额外告警）；取值不等于本 RpmRepo 名的 Job 归属到其 label 指向的键，不在本键处理。项目级路径已保证 `metadata.namespace` 等于 Project；它与 `ebs.io/build-name` 同属一次列表调用保证的条件，规则中不重复校验。

候选 Job 必须同时满足：

1. `Job.status.phase=Succeeded`；
2. `ebs.io/spec-name` 必须存在且可逆解码为非空原始 SPEC 名称；`ebs.io/target-arch` 必须等于 `Build.spec.arch`（防御性校验：Job 的 label 无服务端校验，用于拦截 BuildInfo 契约被破坏导致的跨目标 Job 混入）；`ebs.io/build-name` 已由服务端选择器保证，不重复校验。`ebs.io/spec-name` 缺失或编码无效、`ebs.io/target-arch` 缺失或取值不一致的 Job 不进入候选、不入队、记录 `reason=InputLabelMismatch` 告警日志，且**不阻塞发布触发**；
3. `metadata.name` 不在 `status.repository.sourceJobNames` 中，也不是当前 `status.repository.transition.inputs` 的成员；
4. `metadata.name` 不在 `status.repository.skippedJobNames` 中。选批与发布复核不查询 Manifest；Runner 在需要归档的 Job 封账完成后才写 `Succeeded`，Artifact Manager 在实际物化时对每个输入做权威校验。清单、产物或 RPM 输入错误若给出本批输入的 `jobName`，控制器持久跳过该 Job 并重新组批；无法定位的失败按原批次失败收口。`skippedJobNames` 不计入 `sourceJobNames`。

**批次构成**

Job 主动中止以 apiserver 持久化的终态为准：Aborted 即使已有 Completed Manifest，也不入候选、不加入 `sourceJobNames`，继续扫描其它成功 Job；单个 Job 中止不等同于父 Build 中止，不触发 `BuildAborted` 发布失败。Succeeded 先写入时 `/abort` 不改变其结果，仍按正常规则归档。终态 status 不可变，因此正常 `/abort` 不会使已冻结的成功输入变为 Aborted，也不新增批次回滚路径。最终发布仍遵循 BuildInfo Completed 和发布策略。

- 候选按 `creationTimestamp`、`metadata.name`、`metadata.uid` 升序稳定排序；
- 同一批次内每个 `specName` 至多选择一个 Job，其余留到下一批；
- 按顺序选取至多 `--rpmrepo-max-jobs-per-batch` 个 Job；同一批次内重复 spec 的 Job 留待下一批；
- Job 列表仍需完整分页读取并稳定排序；选满本批后无需继续扫描后续 Job。同 spec 的重复 Job 不计入本批容量；
- 不使用时间窗口等待更多 Job；存在可入选 Job 即组批，不受 `BuildInfo.status.phase=Completed` 门禁约束。

**基础仓与幂等键**

- 基础仓 `baseRepositoryUID`：
  - `status.repository.repositoryUID` 非空时使用它——该值由 Build Controller 在创建 RpmRepo 时预置为基础仓（上一个发布成功 Build 同名 RpmRepo 的 `repositoryUID`），物化提升后为本对象当前版本的 UID；基础仓由 Build Controller 按 `GetLastPublishedBuild(project, arch)` 选择，因此与本次请求的 Project / 架构一致；
  - 为空时表示无基础仓，由 Artifact Manager 从零物化；
  - 非空基础仓必须是 Ready 版本，不能引用本批 repositoryUID；不得以空版本冒充基础仓。基础仓有效性由 Artifact Manager 校验；
  - 若 Artifact Manager 因基础仓的 Project / 架构与请求不一致（或基础仓不是 `Ready`）返回 `422 BaseRepositoryNotReady`，按**不可重试失败**收口（本设计不自行校验该一致性），并记录 `reason=RepositoryCreationFailed` 告警日志；
- `repositoryUID` 是物化请求的幂等键，计算必须与 Artifact Manager 的计算保持一致。
- `SubmitRepository` 请求字段推导固定为：`repositoryName` 必须等于 `buildName`（Artifact Manager 校验两者相等，否则返回 `422 InvalidRepositoryRequest`）；`project` / `buildName` 取 RpmRepo 的 `metadata.namespace` / `metadata.name`；`targetArch` 取 `Build.spec.arch`；`baseRepositoryUID` 取本批冻结的基础仓（无基础仓时为空串）；`manifests` 由 `repository.transition.inputs` 映射，只含 `jobName`，并按 `jobName` 升序提交（Artifact Manager 会服务端排序并校验 `jobName` 不重复、标识符合法，否则返回 `422 InvalidManifestReference`）。
- 相同批次重试自然复用同一 `repositoryUID`；基础仓或批次成员变化必然产生不同的不可变版本。
- 恢复不依赖 Job 对象仍然存在：`SubmitRepository` 按 `jobName` 引用 Artifact Manager 侧已封账的 manifest，Job 被 history GC 回收后仍可按 `repository.transition` 重放；若输入已过期且 Artifact Manager 返回本批 `jobName`，按异常输入跳过并重新组批。

## 5. Reconcile 流程 <a id="七reconcile-流程"></a>

**状态写入原子性**：每次 status 迁移先构造完整目标 `RpmRepo.status`，再调用一次 `UpdateRpmRepoStatus`——`repository.*`、`release.*` 与 `conditions` 的变更合并到同一次写入；写入冲突（Rejected / 409）立即结束本周期，返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`；下一周期重新 GET 对象与依赖后计算。不得在本周期重做该步骤、继续提交，也不得仅替换 resourceVersion 重放旧目标。

**状态写错误分类**：仅适用于 `UpdateRpmRepoStatus`。先按共享 apiserver 客户端返回的 `WriteError.Outcome` 分流，不根据错误文本或“是否超时”覆盖 Outcome；Artifact Manager 错误按第 6.1 节处理，其 409 不是 apiserver CAS Conflict。成功响应违反 A.2 的契约时由适配层归为 Unknown。

| Outcome / 原因 | 返回与处理 |
| --- | --- |
| `NotSent`：本地输入、对象类型、目标路径或 metadata 校验错误 | 零值 + `controller.NewPermanentError(err)` |
| `NotSent`：临时网络错误或请求超时 | 零值 + 原始错误，框架退避重入 |
| `Rejected / 409` | 结束本周期，`ReconcileResult{RequeueAfter: 1s}` + `nil`；下一周期重新读取并计算 |
| `Rejected / 404` | 对象已不存在，结束旧周期，零值 + `nil`；不创建替代对象 |
| `Rejected / 408、429、5xx` | 零值 + 原始 `WriteError`，保留 Retry-After 交由框架处理 |
| `Rejected` 的其它拒绝响应（含 `400、401、403、422`） | 零值 + `controller.NewPermanentError(err)` |
| `Unknown` | 执行下述完整写入意图确认，不重放旧 PUT |

Manager context 已取消时返回零值 + `ctx.Err()`，停止后续请求，不启动后台确认。NotSent 与 Rejected 都不执行 Unknown 确认，不因写入错误额外写业务失败条件或终态。任何未确认成功的写入均停止当前推进链；尤其检查点未确认时不得提交外部操作，相位推进未确认时停止本轮处理。

写入结果未知（`WriteError.Outcome=Unknown`，如已发送请求后超时、连接中断、响应无法解析）时不重放原 PUT，先 GET 当前对象。仅在 UID 与原对象一致、且本次写入意图中的全部目标字段均已达成时确认成功；比较范围包括本次变更的版本字段、完整检查点、相位、条件与时间字段，不要求未修改的字段保持旧值。下表列出各类写入必须覆盖的业务字段，不能只比较相位或单个标识：

| 写入类别 | 达成判据 |
| --- | --- |
| 提交批次（写 `repository.transition`） | 完整 `repository.transition`（`repositoryUID` / `baseRepositoryUID` / `inputs`）与目标一致 |
| 过程仓成功收口 | `repository.repositoryUID` / `contentURL` / `sourceJobNames` 与目标一致、`repository.transition=nil`，且 `RepositoryReady` 和已有或新增的 `PackageConflict` 条件与目标一致，包括冲突摘要 |
| 过程仓失败收口 | 完整 `repository.transition` 与目标一致、`RepositoryReady` 条件与目标一致，且发布失败终局的全部目标字段一致 |
| 发布检查点（写 `release.phase=Pending` 与 `release.transition`） | `release.phase=Pending`，完整 `release.transition`（`sourceRepositoryUID` / `excludeSpecs`）与目标一致 |
| 发布收口 | 本次变更的 `release` 字段（含相位、版本标识、地址和清空的 transition）及 `PublishSucceed` 条件与目标一致 |

- 判定“已达成”：本次写入确认成功；后续步骤必须使用 GET 返回的最新对象重新检查前置条件，不继续使用旧目标对象。
- 同 UID 但目标未完全达成：放弃旧决策，返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`；下一周期重新读取对象及依赖、计算目标。即使 resourceVersion 未变化，也不得直接重放旧 PUT；尤其禁止只替换成新的 resourceVersion 后提交旧目标。
- NotFound 或 UID 不同：结束旧周期，返回零值 + `nil`，不对替代对象执行旧写入。
- GET 失败：按读取错误分类返回，不继续写入。最新对象已终态或删除中时结束旧周期，不尝试恢复旧目标。

以上规则也适用于发布相位推进、清空 `release` 和中止收口。Artifact Manager 基于已持久化检查点的幂等请求重放不属于旧 `/status` 决策重放；调用前仍须通过最新对象的状态与身份检查。

**依赖读取的统一语义**

本节的角色判定适用于同名 `Build`（`spec.arch`）与同名 `BuildInfo`（`status.phase` 门禁与策略输入）。本键 `RpmRepo` 缺失按 5.2 处理；Artifact Manager 的查询按 5.2、5.3 和 6.1 处理。Project 对象用于选择制品实例，其读取错误结束本轮，不降级为其他实例；`PublishPolicyInput.Project` 仍只传工程名。除 `NotFound`（按下方角色表处理）外，依赖读取错误按下列分类：

- 其它读取错误（网络、超时、`408` / `429` / `5xx`）→ 返回零值 + 原始错误（框架退避重试）；例外：若 `apierrors.SuggestsClientDelay(err) > 0`（仅 `429` / `503`，防御性分支——ebs-apiserver 当前不返回该提示），返回 `ReconcileResult{RequeueAfter: <提示值>}` + `nil`，不写 status、不叠加框架退避；
- 永久错误（`401` / `403` / `400` / `422` 或响应身份契约错误）→ 返回零值 + `controller.NewPermanentError`；Manager / round context 取消 → 返回 `ctx.Err()`；以上分支一律不写 `RpmRepo.status`、不写条件、不调用 Artifact Manager、不使用 `RequeueAfter`（返回形态见 5.4）。该分支**仅通过日志暴露**（框架 `result=permanent-error` 日志行已含 `key` 与错误内容；控制器不新增固定 reason、不新增计数、不写 status），RpmRepo 保留在轮询集合中，控制器权限 / apiserver 配置修复后下一轮自动继续；持续出现时按运维手册排查控制器权限与 apiserver 配置。

| 依赖 `NotFound` 的处置 | 计数 |
| --- | --- |
| `Build`（归属与目标来源）：对象键按 5.2——`RpmRepo` 不存在 → 零值 + `nil` 收敛；`RpmRepo` 存在（孤儿）→ 告警 + 零值 + `nil`、不推进。发布流程按 5.3 在读取选中对象的同名 Build 时 NotFound → 跳过该对象、告警，同目标其它对象照常推进；标签与 Build 目标不一致同样跳过该对象 | `rpmrepo_controller_build_missing_total`（仅对象键的孤儿收敛；发布侧读取 Build 失败或标签不一致的跳过只记 `reason=ReleaseGroupBuildMissing` / `reason=RpmRepoLabelMismatch` 告警日志，都不重复计数） |
| `BuildInfo`（Job 集合固定的门禁与策略输入）：视为未就绪——本轮不推进、零值 + `nil`、不计错，仅输出 `reason=BuildInfoNotReady` 告警日志 | — |
| `Project`（策略输入，字符串）：不读取对象，无 `NotFound` 语义 | — |

后续小节只描述各自特有规则（例如对象键的收敛 / 孤儿计数、发布流程读取选中对象 Build 失败或标签不一致时的跳过与 `reason=ReleaseGroupBuildMissing` / `reason=RpmRepoLabelMismatch` 告警），读取错误的通用分类不再重复。

### 5.1 主流程 <a id="71-主流程"></a>

主流程解析并校验唯一的 `{project}/{buildName}` key；格式错误时返回零值 + `controller.NewPermanentError`。读取同名 RpmRepo 与 Build 后，未进入发布的对象按 5.2 推进过程仓，已进入发布或满足发布条件的对象按 5.3 推进发布。

### 5.2 过程仓流程（`{project}/{buildName}`） <a id="72-过程仓流程projectbuildname"></a>

**入口**：先 GET 同名 RpmRepo，优先处理删除；父资源清理检查先于业务终态与中止判断：

- RpmRepo 读取失败（非 NotFound）→ 按读取错误分类返回，不写 status；
- RpmRepo NotFound → 仅 GET 同名 Build 判断缺失场景：Build 也 NotFound 或已删除中时本键收敛；Build 可读时返回可重试错误（前置创建尚未完成或对象被异常删除）；Build 读取失败按统一读取错误分类返回。即使 Build 已 Aborted，也不创建替代对象、不执行中止状态写入；
- `RpmRepo.metadata.deletionTimestamp` 非空 → 按第 7 节执行删除收敛，先于 CleanupReady 和业务终态退出检查；
- `CleanupReady=True` 且对象未删除 → 停止处理；
- GET 同名 Build：NotFound 表示孤儿 RpmRepo，记录 `reason=BuildMissing` 告警并计入 `rpmrepo_controller_build_missing_total`，按第 7 节排空检查点；其它错误按统一读取错误分类返回；
- Build 删除中 → 只收敛已有检查点，先于以下中止、失败和正常推进分支；
- 读取同名 BuildInfo，若已删除中则按第 7 节排空检查点；其它读取错误按统一分类处理。完成父资源清理检查后，发布终态对象停止业务推进。
- `Build.status.phase=Aborted` → 一次 CAS 写 `release.phase=Failed`、保留原 `release.transition`、`release.updatedAt` 与 `PublishSucceed=False`（reason `BuildAborted`）；`repository.*` 不变，输出 `reason=BuildAborted` 日志。写入成功返回零值 + `nil`，失败按 status 写错误分类处理；不调用 Artifact Manager、不另行入队。此分支仅处理存在、未删除且非终态的 RpmRepo，优先于后续在途恢复；
- 使用已读取的 `BuildInfo`：NotFound 视为未就绪，本轮等待并输出 `reason=BuildInfoNotReady` 日志。若 `phase=Failed`，先于过程仓组批、在途恢复及发布策略，按下述失败收口；`Pending` / `Processing` 不阻止已成功 Job 的过程仓推进，`Completed` 才允许正式发布及“无可用版本”判定；
- `BuildInfo.status.phase=Failed` → 一次 CAS 写 `release.phase=Failed`、保留原 `release.transition`、`release.updatedAt` 与 `PublishSucceed=False/reason=BuildInfoFailed`；保留 `repository.*`（包括在途的 `repository.transition` 和已有版本），不调用 Artifact Manager 或发布策略、不再提交过程仓批次或正式发布。写入成功返回零值 + `nil`，写错误按第 5 节分类；本路径不计发布或过程仓失败指标。终态 RpmRepo 优先于该检查；已经被 Artifact Manager 接受的在途请求不能取消或回滚，后续回调不得使本对象重新推进；
- `status.release` 非空且 BuildInfo 未 Failed → 进入 5.3 发布流程；否则执行下方过程仓推进。发布流程在读取最新 RpmRepo 后还须复核 BuildInfo，避免使用检查点期间过期的观察值。

普通依赖等待不写 status、不调用 Artifact Manager；删除、父资源清理、中止及失败收口按各自分支执行。

过程仓推进（无相位，按顺序执行）：

1. **在途判断**（`repository.transition != nil`；`status.release` 非空时入口已提前返回，因此"已放弃批次"分支只在 `release` 被外部清空后可达）：
   - 在途批次（`RepositoryReady` 不是 `False/reason=RepositoryCreationFailed`）→ 跳至第 3 步；
   - 已放弃批次（`transition != nil` 且 `RepositoryReady=False/reason=RepositoryCreationFailed`）→ 视为发布终局被外部清空：一次 CAS 重写发布终局 `release.phase=Failed` + `release.transition=nil` + `release.updatedAt` + `PublishSucceed=False`（reason `RepositoryCreationFailed`），不写 `repository.*`、不调用 Artifact Manager、**不重复计** `rpmrepo_controller_repository_failed_total`，记录 `reason=RepositoryCreationFailed` 告警日志，返回零值 + `nil`；
   - 无在途批次 → 第 2 步。
2. **提交候选批次**（候选规则见第 4 节）：有候选 Job → 按第 4 节选出 `inputs` / `baseRepositoryUID` / `repositoryUID`，以最新 `resourceVersion` 一次 CAS 写 `repository.transition` 与 `repository.updatedAt`（409 时结束本周期并延迟 1s 重新入队，下轮重算；本轮不调用 SubmitRepository），随后调 `SubmitRepository` 并把响应交给第 3 步；无候选 Job → 第 5 步。控制器不写任何重试计数（计数以响应 `attempt` 为准）。
3. **结果分流**（`SubmitRepository` 的响应，或 `GetRepository(project, buildName, repository.transition.repositoryUID)` 的响应；冻结 `repository.transition`，沿用 `inputs` / `baseRepositoryUID` / `repositoryUID`，不得重新选批、更换基础仓或重算）：

| 响应 | 处理 |
| --- | --- |
| `202` / `200 Creating` | 保留 `repository.transition`，按 `ReconcileResult{RequeueAfter: pollAfterSeconds}` + `nil` 延迟重入（不叠加框架退避），本轮不写 status；`202` 覆盖三种子情形：首次接受（`Creating, attempt=1`）；相同请求正在执行或排队（返回原 `Creating`，不重复入队、不增加 attempt）；相同请求处于可重试 `Failed`（服务端原子增加 attempt、清空旧 Failure、写为 `Creating` 后重新入队） |
| `404`（Artifact Manager 无该 `repositoryUID` 记录） | 用完全相同的 `repositoryUID` / `Manifests` / `baseRepositoryUID` 重放 `SubmitRepository`，再按本表分流；这是"`repository.transition` 已写、`SubmitRepository` 尚未被接受"崩溃窗口的恢复路径，不得直接失败收口。注意重放会新建记录并把 `attempt` 重置为 `1`（重试预算随之从零开始，见 §6.1） |
| `200 Ready` | 执行「成功收口」（第 4 步）。Artifact Manager 在组仓时逐文件跳过冲突 RPM，批次成功后相关 Job 仍计入 `sourceJobNames`。将 `warnings` 中属于本批 Job 的 `PackageConflict` 告警与版本一起写入，冲突不计入 `skippedJobNames` |
| 可重试失败（已落到记录）：`200 Failed{retryable=true}` | 按第 4 步的「重试」处理：响应 `attempt < limit + 1` 且在退避窗口（锚点为响应 `updatedAt`）之后则重放同一请求（不写 status）；窗口未过只返回剩余等待；`attempt >= limit + 1` 则按第 4 步的「失败收口」处理 |
| 可重试失败（未落到记录）：`429`、`503`、网络错误 / 超时 / 响应无法解析 | 服务端未接受新的执行尝试、`attempt` 不变，因此**不消耗重试预算**；保留 `repository.transition`，按 `Retry-After`（或退避）重放同一请求，不写 status；同一退避窗口内的重复入队不触发重放 |
| `200 Failed{retryable=false}` 且 `failure.code` 为清单、产物或 RPM 输入错误（`ManifestNotReady` / `ManifestInvalid` / `ManifestContainsNoPackages` / `MaterializationInputExpired` / `PackageMetadataInvalid` / `PackageArchitectureMismatch`），`failure.jobName` 属于当前冻结批次 | 一次 CAS 将该 Job 名称加入 `repository.skippedJobNames`（去重排序）、清空 `repository.transition`、更新 `repository.updatedAt`；不修改当前可用版本、条件或发布状态，返回 `Requeue: true`。下轮用剩余候选生成新 `repositoryUID`；WriteUnknown 仅在全部目标字段一致时确认，不重放旧决策 |
| 其它不可重试失败：`200 Failed{retryable=false}`、`409 RepositoryIdentityConflict`、`409 RepositoryDeleting`、`422 BaseRepositoryNotReady` / `InvalidRepositoryRequest` / `RepositoryUIDMismatch` / `InvalidManifestReference` 等 | 直接进入「失败收口」（不重试、不消耗预算；上述输入错误缺少有效 `jobName` 时同样如此） |
| `200 Deleting`（该 `repositoryUID` 的记录正在删除） | 直接进入「失败收口」（不等待删除收尾，与 `409 RepositoryDeleting` 同口径），并记录 `reason=RepositoryCreationFailed` 告警 |

4. **收口**（写入字段清单见附录 B 字段来源表，本节只列特有判定）：
   - **成功收口**：把本批 Job 名称并入 `repository.sourceJobNames`（去重排序），一次 CAS 提交目标 status——`repository.contentURL` 将 Artifact Manager 的 Ready 响应相对路径转为 `artifact://{instance}/` 逻辑地址、`repository.repositoryUID` 取本批 `repository.transition.repositoryUID`、`repository.transition=nil`、`repository.updatedAt` 与 `RepositoryReady=True/reason=RepositoryCreated` 条件；随后若仍有可入选 Job 则重新入队本键组下一批，否则进入第 5 步；
   - **重试**（`200 Failed{retryable=true}` 且响应 `attempt < --rpmrepo-materialize-retry-limit + 1` 且已过退避窗口，或 `429` / `503` / 网络 / 超时 / 未解析）：**不写 status**（`transition` 与版本字段原样保留），计一次 `rpmrepo_controller_materialize_retries_total`，按退避 `RequeueAfter` 用同一请求重放 `SubmitRepository`（`429`/`503` 优先按其 `Retry-After`；未落到记录的错误不影响预算）。退避窗口未过（锚点为响应 `updatedAt`）时本轮只返回剩余等待（`RequeueAfter`）+ `nil`：不调用 `SubmitRepository`、不写 status、不计 `rpmrepo_controller_materialize_retries_total`；
   - **冲突告警**：在成功收口的同一次 CAS 中合并 `PackageConflict=True`。按批次顺序追加 `jobName: message`，每条占一行，重复行只保留一次。摘要最多 4 KiB，截断时以 `…` 结尾。无新冲突时保留已有告警，不影响后续组仓或发布。

   - **失败收口**（可重试失败且响应 `attempt >= --rpmrepo-materialize-retry-limit + 1`，或遭遇不可重试失败）：一次 CAS 提交目标 status——`repository.transition` **原样保留**（`inputs` / `baseRepositoryUID` / `repositoryUID` 均为失败时刻取值）、`repository.updatedAt`、`RepositoryReady=False` 条件（reason `RepositoryCreationFailed`），并同次写发布失败终局 `release.phase=Failed`、`release.transition=nil`、`release.updatedAt` 与 `PublishSucceed=False` 条件（reason `RepositoryCreationFailed`）；计一次 `rpmrepo_controller_repository_failed_total`；不清空 `repository.repositoryUID` / `contentURL` 等版本字段；不调用 `SubmitRelease`、不再推进发布；本轮返回零值 + `nil`。
5. **发布触发**：`BuildInfo.status.phase=Completed`、本轮候选扫描为空且 `repository.transition=nil` 后，若 `Build.spec.publish=false`，一次 CAS 写 `release.phase=Skipped` 与 `release.updatedAt`，保留 `repository.*`，不写发布条件、不计发布成功或失败指标；`sourceJobNames` 为空也按此处理。若允许发布，则 `repository.sourceJobNames` 非空时在同一轮进入 5.3 发布流程；否则一次 CAS 写 `release.phase=Failed`、`release.transition=nil`（此前未登记发布）、`release.updatedAt` 与 `PublishSucceed=False` 条件（reason `NoPublishableArtifacts`），计一次 `rpmrepo_controller_release_failed_total`，不写 `repository.*`、不调用 Artifact Manager。前置条件未满足时等待，不写 status。

第 5 步观察到 `BuildInfo.status.phase` 为 `Pending` / `Processing` 时，仅跳过发布触发与“无可用版本”判定，不回退或撤销本轮已经完成的过程仓推进；`Failed` 必须优先按 5.2 入口失败收口；无下一批可处理时返回零值 + `nil`，等待后续轮询。

本键的等待、收敛与失败收口类分支统一返回零值 + `nil`（例外：带 `Retry-After` 的 `429` / `503` 返回 `ReconcileResult{RequeueAfter}` + `nil`）；错误分类与返回形态见 5.4。

### 5.3 发布流程（沿用 `{project}/{buildName}`） <a id="73-发布流程沿用-projectbuildname"></a>

`List rpmrepos`（项目级 List）：两个选择器同时下发、与 Project 路径隐含的 namespace 条件按 AND 组合：

- `fieldSelector=status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped`：该字段只支持 `Equals` / `NotEquals`、不支持 `NotIn`，因此用三个 `!=` 表达「非发布终态或无 `release`」；字段缺失（`release` 为 null）的对象会保留；
- `labelSelector=ebs.io/target-arch={arch}`：`{arch}` 取自同名 `Build.spec.arch`；标签由 Build Controller 在创建 RpmRepo 时写入、apiserver 创建校验强制存在。

返回集合即本键候选集、顺序不保证：集合内先取 `release.transition` 非空的在途对象（在途判据不受候选谓词约束），无在途对象时才用候选谓词筛出发布候选——`repository.transition==nil`、`repository.sourceJobNames` 非空（产出含义见附录 B）且 `release.phase` 不属于 `{Ready, Failed, Skipped}`。

选对象与前置判定（本键候选集内一律按 `creationTimestamp`、`metadata.name` 升序取第一个）：

**选对象**（每轮最多推进一个对象的发布，但允许按稳定顺序检查并跳过多个未开始发布的候选）：

本节的“跳过”对无检查点候选表示继续当前循环，不能直接返回 Sync；只有扫描完全部候选才按等待返回零值 + `nil`。在途对象优先且不适用该跳过规则：其依赖缺失或目标不匹配时告警并停止本轮，保留检查点，等待恢复或人工处理，不启动同目标的新发布。5.4 的等待类返回值以此区分为准。

- **优先处理在途**：在途判据为 `release.transition` 非空（相位可能是 `Pending` / `Creating`），该判据不受候选谓词约束（避免版本指针或 `sourceJobNames` 异常影响在途恢复）；存在在途对象时取之为本次对象；`metadata.deletionTimestamp` 非空（含在途对象）→ 转交该对象的队列 key 执行第 7 节的删除收敛，不启动新发布；存在多个在途 → 记录 `reason=MultipleReleaseInFlight` 告警日志，其余在途对象等待本次对象收口；
- **发布候选**：无在途对象时，在候选集内按序逐个检查对象，跳过删除中的对象；对当前对象执行下面的前置判定与完整复核，满足可跳过条件时继续检查下一个，通过全部检查后才作为本次推进对象（非发布终态、过程仓不在途、本对象已产出可发布版本已由上面的候选谓词保证）。BuildInfo 的读取与就绪检查严格区分：
  - NotFound，或成功读取但 `phase=Pending/Processing`：记录 `reason=BuildInfoNotReady`，跳过当前候选并继续扫描；后续轮询会重新检查该候选，全部候选均跳过时才返回零值 + `nil`；`phase=Failed` 按 5.3 失败收口，不当作未就绪；
  - 网络、超时、`5xx` 等临时读取错误：按统一读取错误分类返回可重试错误，不能当作未就绪吞掉；带有效 `Retry-After` 的 `429` / `503` 沿用统一延迟重入规则；
  - 权限、参数或响应契约错误（包括 `401` / `403` / `400` / `422`、对象身份不符）：返回 `controller.NewPermanentError`；
  - context 取消：返回 `ctx.Err()`。上述未通过分支均不写 status、不调用 Artifact Manager、不执行 `PublishPolicy`；相同分类适用于首次发布完整复核中的 BuildInfo 读取。
- 无候选或全部候选均跳过 → 本键本轮结束（零值 + `nil`）。不持久化跳过标记，后续轮询重新检查。该规则允许暂时不可用的旧候选被后续候选越过，不保证严格按 Build 创建时间发布；旧候选恢复后仍可参与发布，本版本不新增过期候选淘汰策略。

**选中后的前置判定**（在途对象与发布候选同等适用；未通过者不得进入「有检查点」/「无检查点」）：

- **先检查最新 RpmRepo**：GET 选中对象，NotFound、UID 改变、删除中或 `release.phase ∈ {Ready, Failed, Skipped}` 时结束当前对象处理，不写 status、不调用 Artifact Manager；无检查点候选继续扫描下一个，在途对象则结束本轮、不启动其他发布；其它读取错误按读取错误分类返回。通过后才读取 Build 并判断中止，所有后续写入以该最新对象为基础。
- **读取并校验同名 `Build`（按当前扫描对象读取）**：对本次对象 GET 一次同名 `Build`，它同时是 `PublishPolicyInput.Build` 与 `TargetArch` 的来源——`Build` NotFound → 跳过该候选；删除中 → 按第 7 节排空已有检查点并结束本轮，不启动新发布；`Build.spec.arch` 与对象 `metadata.labels[ebs.io/target-arch]` 不一致 → 跳过该对象、记录 `reason=RpmRepoLabelMismatch` 告警、不计数、不调用该对象的 Artifact Manager 接口；无检查点候选继续扫描，在途对象结束本轮并阻塞新发布；其它读取错误按章首「依赖读取的统一语义」处理（本轮不推进）；`Build.status.phase=Aborted` → 走下一行的「Build 中止收口」。目标 arch 与管理标签创建后不可变；增量构建在 Pending 阶段可由 Build Controller 固化 `spec.packages`，不影响此处目标一致性校验；
- **Build 中止收口（先于「有检查点」与「无检查点」两个分支；在途对象不因存在 `release.transition` 检查点而例外）**：本次对象（在途或发布候选）的同名 `Build.status.phase=Aborted` 时——一次 CAS 写 `release.phase=Failed`、保留原 `release.transition`、`release.updatedAt` 与 `PublishSucceed=False`（reason `BuildAborted`）；**不调用** Artifact Manager（不 `GetRelease`、不重放 `SubmitRelease`）、不做策略判定；`repository.*` 不写（在途 `repository.transition` 原样保留为已放弃批次）；输出 `reason=BuildAborted` 告警日志，返回零值 + `nil`；该对象随即被轮询过滤与发布候选排除，同目标其它候选不受阻塞；早中止（`BuildInfo` 未完成、`repository.sourceJobNames` 为空）的对象由对象键的同一分支收口；
- **BuildInfo 失败收口**：选中对象的最新 RpmRepo 与 Build 通过上述身份、删除及中止检查后，读取同名 BuildInfo；`phase=Failed` 时按 5.2 入口的一次 CAS 写 `release.phase=Failed`、保留 release 检查点并写 `PublishSucceed=False/BuildInfoFailed`，不进入有/无检查点分支，不调用 Artifact Manager。无检查点候选继续扫描同组其他对象，在途对象收口后结束本轮；`BuildInfo` 未完成时仅无检查点候选继续等待，在途对象仍遵守已有检查点恢复规则。

**首次发布的完整复核**（仅无 `release.transition` 时执行，在策略判定与检查点写入之前）：

- GET 最新 RpmRepo，确认与选中对象 UID 一致、未删除且未进入发布终态；对象不存在、UID 改变、删除中或已终态时跳过该候选并继续扫描。以该对象重新检查 `repository.transition=nil`、`repository.sourceJobNames` 非空；不满足时跳过该候选并继续扫描；若已有发布检查点则转入在途恢复，不重新决策。
- 读取并校验同名 Build 与 BuildInfo（复用本轮读取结果时，必须在上述最新 RpmRepo 读取之后读取），要求 Build 未中止、BuildInfo 为 `Completed`；若为 `Failed` 则按失败收口，不当作未就绪跳过。`Completed` 表示所有 Job 已收敛，完整契约见第 2.4 节第 2 条。
- 复用第 4 节的候选扫描规则，完整读取 Job 列表所有分页，基于最新 `sourceJobNames` 与 `skippedJobNames` 排除已消费或已跳过 Job，不查询 Manifest。存在未消费候选时重新入队同一对象 key，并暂缓发布；任意页或依赖读取失败按错误分类返回，不得把部分结果当作扫描为空。
- 只有候选为空时，才能执行发布策略并写检查点；CAS 必须使用上述最新 RpmRepo 的 resourceVersion，不得在扫描后仅刷新版本号。冲突则延迟重新入队，下一轮完整复核。对象键若先写批次检查点，发布 CAS 将冲突；发布检查点若先写入，旧过程仓 CAS 将冲突，下一轮按 `release` 分支停止组批。

已有 `release.transition` 的对象按持久化检查点恢复，不重新扫描选版本或计算发布策略；仍须遵守身份、删除与 Build 中止检查。

`推进状态`：

对上面已选定、并通过前置判定的本次对象，按检查点状态进入下面两个分支推进：

- 无检查点（条件：`release.transition` 为空且 `release.phase` 不属于 `{Ready, Failed, Skipped}`）：构造 `PublishPolicyInput`（`Project`、`Build`、`BuildInfo`、`SourceRepositoryUID=repository.repositoryUID`、`TargetArch` 取 `Build.spec.arch`）调 `PublishPolicy.Decide`（`Build` 已在上一步读取并校验，`BuildInfo` 的读取失败按章首统一语义处理，此处不再重复分类）——策略返回 error → 返回可重试错误，不写 status、不提交发布；不发布 → 记录 `reason=ReleasePolicySkipped` 告警日志，一次 CAS 写 `release.phase=Skipped` 与 `release.updatedAt`（清除残留 transition，不写 condition），本轮继续评估下一个候选、全部候选都不发布则返回零值 + `nil`；发布 → 一次 CAS 写检查点（`release.phase=Pending`、`release.transition.sourceRepositoryUID` 取 `repository.repositoryUID`、`release.transition.excludeSpecs` 为本次策略结果（去重并按字典序排序，不二次调用策略）、`release.updatedAt`；409 时结束本周期并延迟 1s 重新入队，下轮重算；本轮不调用 SubmitRelease），随后调 `SubmitRelease`（同 `buildName`、同 `sourceRepositoryUID`、同 `excludeSpecs`），按响应分流，返回形态见下表：

| 提交响应 | 处理 |
| --- | --- |
| `202` + `state=Creating` | 写 `release.phase=Creating` 与 `release.updatedAt`，按 `ReconcileResult{RequeueAfter: pollAfterSeconds}` + `nil` 延迟重入（不叠加框架退避） |
| `200` + `Ready` | 执行「成功收口」 |
| `200` + `Failed{retryable=false}` / `409 ReleaseIdentityConflict` / `422` | 执行「失败收口」 |
| `429` / `503` 且 Artifact Manager 返回 `Retry-After` | 保留检查点（相位保持 `Pending`），返回 `ReconcileResult{RequeueAfter: <Retry-After>}` + `nil`；不提交与检查点不同的请求（不重新决策 `excludeSpecs`） |
| 网络错误 / 超时 / 响应无法解析 / 响应契约错误（`attempt < 1`、`updatedAt` 缺失、响应身份不一致）/ 无 `Retry-After` 的 `429`、`503` | 保留检查点（相位保持 `Pending`），返回原始可重试错误（框架退避）；不提交与检查点不同的请求（不重新决策 `excludeSpecs`），结果未知时下一轮走「有检查点」分支 |

- 有检查点（条件：`release.transition` 非空）：冻结检查点——沿用 `sourceRepositoryUID` 与 `excludeSpecs`，不按最新 Project / BuildInfo 重算；`release.transition` 即请求的全部可变输入，摘要一致性由 Artifact Manager 保证（相同摘要幂等、不同摘要返回 `409`）。调 `GetRelease(project, buildName)`，按响应分流：

| 查询响应 | 处理 |
| --- | --- |
| `Creating` | 相位不一致时一次 CAS 补齐 `release.phase=Creating` 与 `release.updatedAt`；按 `ReconcileResult{RequeueAfter: pollAfterSeconds}` + `nil` 延迟重入（不叠加框架退避） |
| `Ready` | 执行「成功收口」 |
| `Failed{retryable=true}` | 用完全相同的请求重放 `SubmitRelease`，按提交响应分流 |
| `Failed{retryable=false}` | 执行「失败收口」 |
| `404`（提交未被确认或记录不存在） | 用完全相同的请求重放 `SubmitRelease`，按提交响应分流 |
| `Deleting`（发布记录正在删除） | 执行「失败收口」（不等待删除收尾），记录 `reason=ReleaseFailed` 告警 |
| `429` / `503` 且 Artifact Manager 返回 `Retry-After` | 保留检查点，返回 `ReconcileResult{RequeueAfter: <Retry-After>}` + `nil` |
| 网络错误 / `5xx` / 响应无法解析 / 响应契约错误（`attempt < 1`、`updatedAt` 缺失、响应身份不一致）/ 无 `Retry-After` 的 `429`、`503` | 保留检查点，返回原始可重试错误（框架退避） |

- 收尾动作（本节定义完整写入字段；字段含义见附录 B）：
  - 成功收口（条件：`SubmitRelease` 返回 `200`+`Ready`、`GetRelease` 返回 `Ready`）：一次 CAS 提交目标 status——`release.phase=Ready`、`release.sourceRepositoryUID`（取 `release.transition.sourceRepositoryUID`）、`release.contentURL`（将响应相对路径转为 `artifact://{instance}/` 逻辑地址）、`release.updatedAt`、`release.transition=nil` 与 `PublishSucceed=True` 条件（reason `ReleaseActivated`）；返回 `ReconcileResult{Requeue: true}` + `nil`，立即处理同目标下一个候选；
  - 失败收口（条件：不可重试失败）：一次 CAS 提交目标 status——`release.phase=Failed`、`release.updatedAt`、保留原 `release.transition`（业务终态停止普通轮询，检查点用于删除排空）与 `PublishSucceed=False` 条件（reason `ReleaseFailed`）；失败详情只进日志（`reason=ReleaseFailed`）；终态写入成功后返回零值 + `nil`，不因原始业务失败触发框架重试——发布终局已持久化，该对象随即被发布候选与轮询过滤排除，失败不会阻塞同 Project/Arch 的其他 Build（后续候选由对象键 resync 重新入队）。

重启恢复（任意阶段）：

| 崩溃点 | 恢复路径 |
| --- | --- |
| 无检查点且非终态 | 基于最新输入重新判定策略，`excludeSpecs` 去重排序；尚未持久化检查点，不保证决策与崩溃前一致 |
| 检查点已写、`SubmitRelease` 未被接受 | `GetRelease` 返回 `404`，用同一请求重放 |
| `SubmitRelease` 已接受、相位未补齐 | `GetRelease` 返回 `Creating`，补齐相位后继续等待 |
| 激活已成功、收口写入前 | `GetRelease` 返回 `Ready`，直接成功收口 |
| 失败收口写入前 | `GetRelease` 仍返回 `Failed{retryable=false}`（或不可重试错误码），重新收口 |
| 收口写入结果未知 | 按第 5 节统一 WriteUnknown 规则确认完整写入意图；未达成则结束本周期、延迟重新调谐，不仅凭相位确认成功或重放旧收口 |
| `Requeue: true` 丢失 | RpmRepo 轮询用同一对象 key 重新入队 |

约定：

- 发布只写 `status.release.*` 与顶层 `conditions` 中的发布条目，不改动 `status.repository.*`；
- 是否需要发布由 `PublishPolicy.Decide` 决定；`Publish=false` 时将本对象收敛到 `release.phase=Skipped`。发布请求摘要不落 `RpmRepo.status`——请求的全部可变输入已冻结在 `release.transition`，摘要在 Artifact Manager 侧计算并用于幂等，控制器不做本地摘要比对；`release.transition` 被外部改动导致的漂移由 AM 的 `409` 兜住并按失败收口；
- 同一 `{project}/{arch}` 同时最多一个待处理 RpmRepo；同一对象的过程仓与发布由一个队列 key 串行推进。已有发布检查点优先恢复；首版不引入在途超时，长期停留由日志与指标暴露、人工处理。

### 5.4 队列结果映射 <a id="74-队列结果映射"></a>

`Sync` 返回 `(ReconcileResult, error)`。业务判定与写入字段以 5.2 / 5.3 为准，本表只规定队列行为：

| 场景 | 返回 |
| --- | --- |
| 5.2 的等待或收敛分支；5.3 全部候选跳过或在途对象阻塞；无状态变化 | 零值 + `nil`。无检查点候选的“跳过”只继续扫描，不提前返回 Sync |
| BuildInfo 可读且为 Pending/Processing | 不阻止过程仓推进；只阻止该对象发布，按所在流程等待或继续候选扫描；Failed 按 5.2/5.3 失败收口 |
| 对象键 RpmRepo NotFound 且 Build 可读 | 零值 + 可重试错误 |
| 依赖读取失败 | 按本章“依赖读取的统一语义”；列表额外遵循 A.1 的完整分页契约 |
| 等待 Artifact Manager 的 Creating | `ReconcileResult{RequeueAfter: pollAfterSeconds}` + `nil`；缺失或非正值默认 5s |
| 过程仓可重试失败、预算未耗尽或响应契约错误 | `ReconcileResult{RequeueAfter: <退避或剩余等待>}` + `nil`，预算与退避规则见第 6.1 节 |
| 发布侧临时错误或响应契约错误 | 有效 Retry-After 转为 `RequeueAfter` + `nil`；其余返回零值 + 原始可重试错误 |
| 过程仓提升后仍有候选 Job；发布 Ready 后继续检查后续候选 | `ReconcileResult{Requeue: true}` + `nil` |
| Artifact Manager 指出当前批次的异常 Job 名称，控制器持久跳过该输入 | `ReconcileResult{Requeue: true}` + `nil`；下一周期重新组批 |
| 策略不发布 | 必要的状态清理成功后继续扫描；全部候选处理完返回零值 + `nil` |
| 检查点存在但 Artifact Manager 查询返回 404 | 按检查点重放对应提交，返回值由提交结果决定，不按 404 写业务失败 |
| 过程仓失败、发布失败、无可用版本、恢复被清空的失败终局或 Build 中止 | 终态写入成功后返回零值 + `nil`，不返回原始业务错误、不主动请求重入 |
| status 写入 Conflict | `ReconcileResult{RequeueAfter: 1s}` + `nil`，下一周期重新计算 |
| status 写入 Unknown | 按本章 WriteUnknown 确认规则处理，不重放旧决策 |
| 其它 status 写入错误 | 按本章“状态写错误分类”返回；不得被原始业务错误覆盖或误报为成功 |

`err != nil` 时不返回非零 `ReconcileResult`。正常等待不使用 error；显式 `RequeueAfter` 不叠加框架错误退避。依赖读取与 Artifact Manager 的有效 Retry-After 由控制器转换；status 写入的 `429/503` 则保留 `WriteError` 交由框架处理。

## 6. 并发与一致性 <a id="十并发与一致性"></a>

必须保持以下不变量：

1. **先持久化，后发请求**：检查点写入未确认前不得调用物化或发布接口。恢复已有检查点时使用冻结输入，不能重新选批或改变发布策略。
2. **版本提升是一次状态写入**：可读版本、消费记录、条件和检查点清理一起 CAS 写入，避免输入已消费而版本尚不可用。
3. **未知结果先确认**：API Server 写入结果未知时核对完整意图；Artifact Manager 查询返回记录不存在时按原请求恢复。不能仅凭相位或版本号相同认定整次写入成功。
4. **重试不丢预算**：过程仓重试使用 Artifact Manager 的 attempt 和 updatedAt，重启不重置已记录的预算和等待窗口。权限、非法输入和临时传输错误分别处理。
5. **失败保留可恢复证据**：可定位到本批具体 Job 的输入错误可持久跳过并重组批次；无法定位或不可重试的整体错误按失败收口。保留旧可读版本和必要检查点，不把失败当成空输入继续发布。
6. **先停止生产，再删除输入**：父 Build/BuildInfo 删除时先确认发布仓停止与排空，再允许清理 Job 输入；RpmRepo 自身删除时完成两类仓库清理后才能移除 finalizer。不按继承版本标识删除其他 Build 的仓库。

业务中止不能撤销 Artifact Manager 已接受的操作，也不保证回滚已经激活的仓库。删除完成必须取得明确确认，不能通过超时强制移除 finalizer。

### 6.1 Artifact Manager 契约 <a id="八artifact-manager-契约"></a>

接口路径与类型统一见 A.3，Artifact Manager 物化协议见 [RPM 仓库物化](artifact-manager.md#八rpm-仓库物化)；本节规定正常业务的响应、幂等与重试语义。删除路径见第 7 节，Controller 不直接操作仓库文件。

提交响应处理：

| 响应 | 含义 | 控制器动作 |
| --- | --- | --- |
| `202` | 首次接受；相同请求正在执行或排队（返回原 `Creating`，不重复入队、不增加 attempt）；相同请求处于可重试 `Failed`（原子增加 attempt、清空旧 Failure、写为 `Creating` 后重新入队） | 保留 `repository.transition`，按 `pollAfterSeconds` 延迟重入 |
| `200` + `Ready` | 相同请求已经 Ready | 直接提升 |
| `200` + `Failed{retryable=false}` | 相同请求处于不可重试 `Failed` | 不可重试失败收口 |
| `409 RepositoryIdentityConflict` | 同 `repositoryUID` 不同请求摘要 | 不可重试失败收口，并记录 `reason=RepositoryCreationFailed` 告警（程序错误或需人工介入） |
| `409 RepositoryDeleting` | 该 `repositoryUID` 的记录正在删除（`Deleting`） | 不可重试失败收口（`FailureInfo.retryable=false`）；删除完成后重放会新建记录，但本设计不用重放等待删除收尾 |
| `200` + `Failed/StorageError` | 清单、产物元数据或 RPM 正文读取异常，`retryable=true` | 即使带有本批 `failure.jobName`，也按原检查点和重试预算重试，不写入 `skippedJobNames` |
| `410 MaterializationInputExpired` | 输入已失效，或完整读取 RPM 后确认大小、摘要不符 | 物化记录带本批 `failure.jobName` 时跳过对应 Job 并重新组批；否则失败收口 |
| `422` | `InvalidRepositoryRequest` / `RepositoryUIDMismatch` / `InvalidManifestReference`（请求字段非法、UID 计算不一致、Manifest 引用重复）、`ManifestNotReady`、`BaseRepositoryNotReady`、`ManifestInvalid`、`ManifestContainsNoPackages`、`PackageMetadataInvalid`、`PackageArchitectureMismatch` | 已落盘的物化记录带本批 `failure.jobName` 且错误码属于清单或 RPM 输入错误时跳过对应 Job；其它情况失败收口 |
| `429 RepositoryQueueFull` | 服务端队列已满 | 保留 `repository.transition`，按 `Retry-After` 重入；服务端未接受新执行尝试，因此**不消耗**重试预算 |
| `503 RepositoryStorageUnavailable` | 服务不可用或停机中 | 保留 `repository.transition`，按 `Retry-After` 或指数退避重入；服务端未接受新执行尝试，因此**不消耗**重试预算 |

约定：

- `repositoryUID` 就是幂等键，不额外使用 `Idempotency-Key`；
- 发布依赖 Artifact Manager 保证：同一 buildName 与相同请求摘要幂等，不同摘要返回 409；发布目录生成与稳定入口切换由 Artifact Manager 自动完成，激活失败由其后台重试并在重启后恢复；Controller 只提交、查询及收口。
- 可重试执行失败的退避间隔为 `d = min(initial × 2^(attempt-1), max)`，施加配置的 jitter；返回 `ReconcileResult{RequeueAfter}`，不叠加框架退避。可重试执行失败受重试预算限制，不可重试错误直接收口；`Creating` 不设超时，长期停留需人工处理。
- 重试预算以 Artifact Manager 响应的 `attempt` 为**权威计数**（`attempt` 是"服务端已接受的执行尝试次数"，首次提交为 `1`，相同请求处于可重试 `Failed` 被重放时 `+1`，查询与 Ready 重放不递增）；控制器不写任何计数，判定式为 `attempt >= --rpmrepo-materialize-retry-limit + 1` 即预算耗尽；
- 预算边界：`429` / `503` / 网络超时（服务端未接受新尝试）不递增 `attempt`，因此不消耗预算；`404 RepositoryNotFound`（记录不存在）走"用同一请求重放 `SubmitRepository`"的恢复路径，重放会新建记录并把 `attempt` 重置为 `1`，即计数器从零开始；
- 退避锚点：退避窗口以 `RepositoryResponse.updatedAt`（服务端记录最近一次状态变更时间）为锚点；窗口未过时，任何重复入队（`rpmrepos` 轮询 resync、框架重入）都只返回剩余等待时间（`RequeueAfter`）+ `nil`，**不重放** `SubmitRepository`、不写 status、不消耗预算。未落到记录的错误若响应带 `Retry-After` 则按其等待；无 `Retry-After`（例如连接中断、响应无法解析）时以上一次成功 `GetRepository` 响应的 `updatedAt` 为锚点，仍无可用锚点则按初始退避（`--controller-slow-retry-initial-delay`，默认 30s）等待。该比较跨进程，允许由 jitter 覆盖的时钟偏差；偏差只会让重放略微提前或推迟，不影响预算与终局判定；
- 响应契约：`RepositoryResponse.attempt < 1`（首次提交必为 `1` 起）与 `updatedAt` 缺失均视为 Artifact Manager 响应契约错误，**按可重试处理**（与"响应无法解析"同类，服务端恢复后自动继续），不据此推进预算或收口、不写 status、不消耗重试预算，也不得用本地时间臆造退避锚点：
  - 过程仓路径（`SubmitRepository` / `GetRepository`）：按 `RequeueAfter` 表达（无可用锚点时用初始退避 `--controller-slow-retry-initial-delay`，默认 30s），保留 `repository.transition`，不进入 error 路径；
  - 发布路径（`SubmitRelease` / `GetRelease`）：返回零值 + 原始错误（框架退避），保留 `release.transition` 与相位；
- 只依赖稳定错误码与 `retryable`，不解析 `message`；
- 提交响应里不会出现 `200 + Failed{retryable=true}`：可重试失败被重放时服务端返回 `202` 且 `attempt` +1；`Failed{retryable=true}` 只通过 `GetRepository` 观察（查询不改变 `state` 与 `attempt`）；
- 结果未知一律按"先 GET 确认、不重放不同请求"处理；
- `Ready` 响应必须包含 `contentURL`；服务端在需要客户端轮询的响应中应返回 `pollAfterSeconds`，客户端在该字段缺失或非正值时按 5 秒兜底，不因此判定响应契约错误。该规则统一适用于过程仓与发布流程。响应体可能携带 `rpms`，控制器不解析、不持久化该字段；内容与发布摘要只由 Artifact Manager 服务端持有，不在响应中返回，控制器不做本地摘要比对。
- `GetRepository` 返回 `404 RepositoryNotFound` 表示 Artifact Manager 侧不存在该 `repositoryUID` 记录，控制器按"提交未被接受"用同一请求重放 `SubmitRepository`，请求仍使用持久化检查点中的完整冻结输入，不视为不可重试失败。

<a id="删除收敛与父资源协作"></a>

## 7. 删除收敛与父资源协作

**发布入口脱离。** 业务中止只停止调谐，不撤销已受理的激活。Artifact Manager 可能已经切换 `current`，而 Build 在确认结果或写成功终态前被中止。删除时不能用 `Success/publish`、release.phase 或 BuildResult 是否存在判断是否需要回滚。

1. 父 Build 删除中且开启发布时，即使是 Failed 或 Aborted，也先对本 Build 调用 [Artifact Manager 回滚接口](artifact-manager.md#104-按-build-删除过程仓和发布仓)。使用固化的 `status.baseBuildRef.name`，已解析的 `{}` 表示撤销首次发布；RpmRepo 已存在但引用仍为 nil 属于异常，保留检查点并告警，不能当作撤销。接口先停止接收并排空，再仅当 `current` 指向本 Build 时切换；已指向其他版本或不存在则不改动。
2. 202 等待重试；回滚目标不可用、请求失败或结果未知时保留准入占用与 finalizer，重试同一目标，不改选历史版本。只有回滚 204 才携带 Build UID 和 resourceVersion 调用 `POST builds/{name}/release-admission`，确认释放后再删除发布仓。响应丢失可重试，不覆盖新发布或释放新构建的占用。
3. `publish=false` 不调用回滚，发布仓 DELETE 确认后再释放删除占用。两条路径均须完成发布仓删除和准入释放才能写 `CleanupReady=True`；单独的回滚 204 不代表仓库已清理。仅 BuildInfo 删除或父 Build 已不存在时，不推断回滚目标或代为释放占用。

apiserver 创建 RpmRepo 时加入 `ebs.io/rpmrepo-cleanup` finalizer。上层 DELETE 只设置 `deletionTimestamp`；RpmRepo Controller 排空在途操作，调用 Artifact Manager 清理本 Build 的过程仓和发布仓，确认完成后移除自身 finalizer，其他 finalizer 保持不变。直接删除 RpmRepo 同样适用，不依赖父 Build/BuildInfo 是否存在或删除中。

对象自身未删除且未确认 CleanupReady 时，读取父 Build；NotFound、Build 或同名 BuildInfo 删除中均转入检查点排空，先于业务终态、BuildInfo 失败及普通恢复分支，不创建替代 RpmRepo。

按上述顺序在自身队列 key 内调用 `DELETE /internal/v1/projects/{project}/builds/{buildName}/releases`。Artifact Manager 在 DELETE 内持久化停止标记、拒绝两类仓库的迟到提交及自动激活，并等待已受理任务结束，再删除发布版本。202 保留检查点并延迟 5 秒重入；DELETE 返回 204 且满足上述准入释放要求后，在一次 CAS 中清空两个 transition 并写入 `CleanupReady=True`。此时过程仓仍保留供 Job 使用，BuildInfo 可以继续清理 Job/OldJob，不需要等待 RpmRepo 自身删除。无检查点或发布记录从未存在也必须执行 DELETE，以阻止迟到提交；404、冲突、网络或存储失败均不能确认完成。持久化、重启与错误契约见 [Artifact Manager Build 仓库清理](artifact-manager.md#104-按-build-删除过程仓和发布仓)。

CleanupReady 确认不可撤销，该 RpmRepo 后续不再提交新操作。apiserver 保证该条件为 True 时两个 transition 均为空，消费方只检查 Condition，不重复校验检查点。BuildInfo Controller 观察到确认后才可清理 Job/OldJob 输入；BuildGraph 不是物化输入，本地生产停止后即可独立清理。父资源删除阶段清理发布仓、保留过程仓；RpmRepo 删除阶段再清理过程仓。

业务失败/中止保留尚未排空的检查点，即使 release.phase=Failed。initializer 额外挂接 `metadata.deletionTimestamp!=null` 的 BuildInfo 和 RpmRepo PollingSource 到同一队列，确保终态或已写 CleanupReady 的删除对象仍能完成收敛。删除分支先于 CleanupReady 和业务终态退出判断：未确认时排空并写 status，下一轮读取最新对象。

RpmRepo 自身已删除中且 CleanupReady=True 后，按现有实例选择规则解析 Artifact Manager，使用 namespace 和对象 name 先调用 `DeleteBuildReleases`，收到 204 后才调用 `DeleteBuildRepositories`；不按当前 repositoryUID 删除继承基线。只有两个接口均以 HTTP 204 确认清理完成，才以最新 UID/resourceVersion 通过主资源 PUT 移除自身 finalizer；202 延迟 5 秒重入，404、409、网络或存储错误保留 finalizer。每轮从发布仓删除开始，已删除请求幂等返回 204，不持久化额外进度。current 保护由 Artifact Manager 的发布仓删除执行，完整目录范围与重试契约见 [Artifact Manager Build 仓库清理](artifact-manager.md#104-按-build-删除过程仓和发布仓)。

finalizer 写入冲突或未确认留待下一轮重新读取，不重放旧目标；Unknown 通过 GET 确认 finalizer 已移除或对象已不存在。再次调用仓库删除接口幂等，不要求单独持久化“文件已删除”字段。apiserver 只校验删除中、CleanupReady 和检查点为空；仓库清理完成由 Controller 确认。未决操作可能持续阻塞删除，不按超时强制移除。父资源协议见 [Build Controller 5.7](controller-manager~build-controller.md#57-build-删除与派生-api-资源清理)。

发布扫描选中其他 RpmRepo 时只将其实际 key 入队；开始、恢复及删除确认都在对象自己的队列 key 内执行，不借用其他 key 调谐，也不需要跨 Controller 锁。

## 8. 权限与可观测性

### 8.1 权限与身份 <a id="十二权限与身份"></a>

所需最小权限：

```text
rpmrepos:        get, list, update
rpmrepos/status: update
jobs:            get, list
builds:          get
buildinfos:      get, list
projects:        get
configs:         get
```

- 不能 create / update / delete Job，不能写 Build / BuildInfo / Job status，不能 create / delete RpmRepo；主资源 update 仅用于移除自身 finalizer（对象由 Build Controller 创建，见附录 B）；
- Artifact Manager 内部接口当前不校验 Token，只允许部署在受信任网络；控制器不得把该地址暴露给其他组件或用户；
- 复用 Controller Manager 的 mTLS 客户端身份；组件级接口授权尚未实现，认证及部署边界见 [apiserver 设计](ebs-apiserver.md#内部-mtls-认证与授权)。


### 8.2 可观测性 <a id="十一可观测性"></a>

框架日志行已包含 `controller` / `key` / `result` / `duration` / `error`（部分分支还含 `requeue` / `requeue-after` / `panic`）；本控制器在其之上补充：`reason`、`repositoryUID`、Artifact Manager 响应里的 `attempt`、本次退避时长、Project、Build name、本批输入 Job 名称、Artifact Manager 响应状态与稳定错误码。不记录 Artifact Manager 的内部路径与凭据。

日志 reason 取值固定（新增日志不改变任何判定与状态写入）：

| reason | 触发点 |
| --- | --- |
| `BuildInfoNotReady` | 同名 `BuildInfo` NotFound，或正式发布门禁检查时 `phase=Pending/Processing`；`Failed` 使用 `BuildInfoFailed`，不用于阻止未完成 BuildInfo 的过程仓推进 |
| `BuildMissing` | 对象键遇到孤儿 RpmRepo（同名 Build NotFound） |
| `ReleaseGroupBuildMissing` | 发布流程读取选中对象的同名 Build 时 NotFound，跳过该对象 |
| `InputLabelMismatch` | 输入 Job 的 `ebs.io/spec-name` 缺失或为空，或 `ebs.io/target-arch` 缺失或取值与 `Build.spec.arch` 不一致（`ebs.io/build-name` 已由服务端选择器过滤，不产生该告警） |
| `InputSkipped` | Artifact Manager 物化失败指出本批的异常 Manifest 输入，已持久跳过对应 Job |
| `InputObjectMissing` | 候选校验期间 `Job` 对象 NotFound |
| `MultipleReleaseInFlight` | 同一 `{project}/{arch}` 的候选集内出现多个在途发布 |
| `ReleasePolicySkipped` | 发布策略判定该候选不发布 |
| `BuildAborted` | 过程仓流程或发布流程读到同名 `Build.status.phase=Aborted`，把 `release.phase` 收口为 `Failed`，条件 reason 为 `BuildAborted` |
| `BuildInfoFailed` | 同名 `BuildInfo.status.phase=Failed`，把尚未终态的 release 收口为 `Failed`；配置详情见 BuildInfo condition |
| `RpmRepoLabelMismatch` | 选中对象的 `ebs.io/target-arch` 标签与同名 Build 的 `spec.arch` 不一致，跳过该对象 |

失败收口日志复用条件 reason：`RepositoryCreationFailed`（过程仓失败）、`ReleaseFailed`（正式发布失败）、`NoPublishableArtifacts`（无可发布产物）、`BuildAborted`（Build 中止），重试日志附 `attempt` 与本次退避时长。

指标通过 `pkg/metrics.NewCounter` 注册，只保留有独立递增点、用于速率与告警的口径；`pkg/metrics.NewCounter` 不带标签，对象级维度（key / `repositoryUID` / Build 名）只出现在日志中：

```text
rpmrepo_controller_repository_ready_total
rpmrepo_controller_repository_failed_total
rpmrepo_controller_materialize_retries_total
rpmrepo_controller_build_missing_total
rpmrepo_controller_release_ready_total
rpmrepo_controller_release_failed_total
rpmrepo_controller_status_update_conflicts_total
rpmrepo_controller_status_update_unknown_total
```

过程仓：`rpmrepo_controller_repository_ready_total` 在成功收口写入（`RepositoryReady=True/reason=RepositoryCreated`）时计一次；`rpmrepo_controller_repository_failed_total` 在每次**过程仓失败收口**（重试耗尽、不可重试失败，或 `GetRepository` 返回 `Deleting`）时计一次（不随轮次累加），**不含**已放弃批次被外部清空后的重新收口；`rpmrepo_controller_materialize_retries_total` 在每次因可重试失败而重放 `SubmitRepository` 时计一次——其中 `200 Failed{retryable=true}` 的重放与 Artifact Manager 响应里 `attempt` 的递增同步，`429` / `503` / 网络 / 超时 / 未解析这类未落到记录的重放不递增 `attempt`、仍计一次。

输入与归属：`rpmrepo_controller_build_missing_total` 统计对象键在 RpmRepo 已存在、但同名 Build NotFound 导致本键收敛（结束本轮、不写 status）的轮次；发布流程因选中对象的同名 Build 缺失（`reason=ReleaseGroupBuildMissing`）或标签与 Build 目标不一致（`reason=RpmRepoLabelMismatch`）而跳过对象只记告警日志、**不计入本计数**（由同一条告警定位，不重复计数），`Build` 读取的其它失败按可重试 / 永久错误分类、不计入本计数。标签异常的 Job 不入选，只输出 `InputLabelMismatch` 日志；物化失败后跳过的 Job 名称写入 `skippedJobNames`，输出 `InputSkipped` 日志，不计入过程仓失败指标。

发布：`rpmrepo_controller_release_ready_total` 在发布成功收口写入（`release.phase=Ready`）时计一次；`rpmrepo_controller_release_failed_total` 统计发布失败终局——发布流程自身的失败收口（含 `GetRelease` 返回 `Deleting`），以及"无可用版本"（`repository.sourceJobNames` 为空，本对象从未产出任何版本，含仅预置了继承基线的对象）时由 §5.2 第 5 步直接写入的发布失败终局，**不含**过程仓失败收口同次写入的发布失败终局登记（那一次计入 `rpmrepo_controller_repository_failed_total`），**也不含**同名 Build 被中止的 Failed 中止终局（它是用户中止而非发布失败，只由相位与 `reason=BuildAborted` 日志体现）。

状态写入：`rpmrepo_controller_status_update_conflicts_total` 统计 `/status` 写入因乐观并发被拒（409，结束本周期并延迟重新入队）的轮次；`rpmrepo_controller_status_update_unknown_total` 统计写入结果未知（超时 / 连接中断 / 响应无法解析，按第 5 节 GET 确认写入意图）的轮次；两者沿用 job / runner / build 控制器体例。

`BuildInfo` 未就绪只输出 `reason=BuildInfoNotReady` 告警日志、不新增计数；依赖读取失败的分类不计入任何计数、**仅通过框架日志暴露**（见第 5 节开篇「依赖读取的统一语义」）；持续出现需人工排查控制器权限 / apiserver 配置。在途批次或发布检查点长期未收口时只通过日志与 Artifact Manager 侧指标反映，不写额外收敛状态。

可观测性扩展（可选）：若需要"批次等待时长直方图"，需扩展 `pkg/metrics`（当前只提供 Counter）。

## 9. 运行边界、升级与回滚

当前只支持单活动实例，CAS 与远端幂等不能替代跨实例协调。正常等待通过轮询或 RequeueAfter 推进；未决检查点和删除错误可以持续阻塞收敛，不按超时清空检查点或移除 finalizer。

重启后先恢复 repository.transition/release.transition 的冻结输入，查询远端结果再决定提交或提升；物化重试预算和时间窗口使用 Artifact Manager 已持久化的 attempt/updatedAt，不从进程启动时间重新计算。完整分支见第 5 节和第 6.1 节。

升级同时核对 API Server 的检查点/CleanupReady 校验与 Artifact Manager 的提交、查询和删除契约。旧版本不能理解新检查点或停止标记时，不得直接回滚；业务中止不会撤销已受理请求，也不承诺回滚 current。公共生命周期和部署边界见 [Controller Manager](controller-manager.md#9-运行边界升级与回滚)。

## 10. 测试计划 <a id="十四测试计划"></a>

### 10.1 单元测试 <a id="141-单元测试"></a>

以下列出测试输入和关键不变量。状态字段、错误映射与队列返回值以第 3、5、6 节为准；测试应验证对应完整规则，不在此重复字段赋值清单。

- Job 中止与成功并发：仅已持久化为 Succeeded 的 Job 可入选；Aborted + Completed Manifest 不查询产物、不入选、不加入 `sourceJobNames`，不阻止扫描其它成功 Job，也不写 `BuildAborted`。

- Skipped：轮询与发布列表选择器均包含 `status.release.phase!=Skipped`；残留队列键直接调谐时只读取 RpmRepo 即结束，不读取 Build/BuildInfo/Job、不调用 Artifact Manager、不写 status、不另行入队。发布列表的旧快照在最新 GET 返回 Skipped 时跳过，不推进发布。覆盖有基线、无基线、Build 已 Aborted、重启与重复入队，断言版本指针不变、条件与指标不变。

- 非 single 且 `publish=false`：先完成所有过程仓批次，待 BuildInfo Completed 且候选扫描收敛后写 `release.phase=Skipped`；覆盖有产物和无产物两种情况，断言过程仓版本保留、不另行入队、不写 `PublishSucceed`，重入不重复写入。

**纯函数与客户端替身**

- 幂等键：`repositoryUID` 对相同输入稳定、对基础仓或批次成员变化敏感。
- 物化请求构造：按 A.3、5.2 核对字段来源和稳定排序；重放请求与首次请求逐字段一致，包括 jobName。
- 时间、退避与条件纯函数：每次 `Sync` 只取一次 `clock.Now()`；退避间隔按 Artifact Manager 响应的 `attempt` 计算（2 倍递增、上限 `--controller-slow-retry-max-delay`、含 jitter），并判定"退避窗口是否已过"（锚点为响应 `updatedAt`）；`MergeCondition` 首次插入与 status 变化使用传入 `now`、同值且 `now` 变化仍返回 `changed=false`、仅 reason / message / observedGeneration 变化返回 `changed=true` 但保留原转换时间、`observedGeneration` 取 `metadata.generation`；无变化时跳过 `/status` 写入。
- Fake：两个 Fake 的注入能力、调用次数、最后一次请求体与重置；包内 Artifact Manager Fake 可预设 `SubmitRepository` / `GetRepository` 的返回（含 `attempt`、`updatedAt`、`pollAfterSeconds` 与 `404`），并断言 `GetRepository` 不改变 `attempt`。

**过程仓：批次选择与提交**

- 候选扫描查询：断言 `ListJobs` 的 labelSelector 恰为 `ebs.io/build-name=<RpmRepo 名>` 且 FieldSelector 为空，且选择器取自 RpmRepo/Build 名而非 RpmRepo labels 或其它字段。
- 批次选择：`ebs.io/spec-name` 缺失或编码无效、`ebs.io/target-arch` 缺失或取值与 `Build.spec.arch` 不一致、Job 名称已在 `repository.sourceJobNames` 或 `skippedJobNames` 中的过滤；稳定排序；同 `specName` 去重；按 Job 数量限制批次。选批阶段不读取上传清单，由 Artifact Manager 校验本批输入；Fake 预置 phase 为 `Pending` / `Running` / `Failed` 的 Job 时断言它们被列出但不进入候选；label 校验失败断言输出 `InputLabelMismatch` 且不阻塞发布触发。
- 提交批次：验证先 CAS 持久化完整检查点，再调用 SubmitRepository；无候选不写 status，不产生多余中间状态写入。
- 批次数量：候选超过 `--rpmrepo-max-jobs-per-batch` 时，断言仅选择稳定排序后的前 N 个不同 `specName`，余下候选留待下一批。
- RPM 冲突：断言 Ready 响应中的冲突与版本在同一次写入中确认，受影响的 Job 进入 `sourceJobNames`。重复告警、重启和后续正常批次不得重复或丢失已有摘要。
- 异常输入定位：Artifact Manager 逐个校验清单、产物和 RPM；`ManifestNotReady` / `ManifestInvalid` / `ManifestContainsNoPackages` / `MaterializationInputExpired` / `PackageMetadataInvalid` / `PackageArchitectureMismatch` 的失败记录携带本批 `jobName` 时断言只将该 Job 名称加入 `skippedJobNames`，清空检查点并重新组批，不写失败条件或发布终态。无 Job 名称或名称不属本批时保守地走原失败收口。

**过程仓：在途结果、重试预算与收口**

- `repository.transition` 路径分流：非空时断言不重新选批、不重算 `repositoryUID`，只先调用 `GetRepository`。
- `GetRepository` 响应分流：`200 Ready` 提升；`200 Creating` 断言 `RequeueAfter` 等于 `pollAfterSeconds`（缺失或 ≤ 0 时缺省 5s）且不写 status；`200 Failed{retryable=true}` 用完全相同的请求重放；`200 Failed{retryable=false}` 先尝试上述异常输入定位，其余失败与 `200 Deleting` / `409 RepositoryIdentityConflict` / `409 RepositoryDeleting` / `422 BaseRepositoryNotReady` 均失败收口（`Deleting` 与 `BaseRepositoryNotReady` 额外断言输出 `reason=RepositoryCreationFailed` 告警）；`404` 用完全相同的请求重放 `SubmitRepository`；响应未知先 GET 比对再决定。
- 提交响应契约：断言 `SubmitRepository` **不返回** `200 + Failed{retryable=true}`——可重试失败被重放时返回 `202` 且 `attempt` +1；`Failed{retryable=true}` 只能通过 `GetRepository` 观察。
- 重试预算与退避：可重试失败断言**重试期间零 status 写入**、计一次 `rpmrepo_controller_materialize_retries_total`，返回 `ReconcileResult{RequeueAfter: <退避>}` + `nil`，且不与框架退避叠加；`200 Failed{retryable=true}` 按响应 `attempt` 判定——`attempt < --rpmrepo-materialize-retry-limit + 1` 时重放、`attempt >= limit + 1` 时直接失败收口；`429` / `503` / 网络 / 超时 / 未解析断言**不消耗预算**（`attempt` 不变）且按 `Retry-After`（有则优先）/ 退避重放；**退避窗口**以响应 `updatedAt` 为锚点——同一窗口内连续多轮轮询 resync 断言 `attempt` 不变、零 status 写入、不调用 `SubmitRepository`、只返回剩余等待；无 `Retry-After` 且无可用锚点时按初始退避（`--controller-slow-retry-initial-delay`，30s）等待；过程仓响应 `attempt < 1`，或过程仓/发布响应 `updatedAt` 缺失，断言按响应契约错误（**可重试**）处理：过程仓路径返回 `ReconcileResult{RequeueAfter: <初始退避或剩余等待>}` + `nil`、不写 status、不推进预算也不收口、不进入 error 路径，发布路径返回零值 + 原始错误（框架退避）并保留检查点与相位；不可重试失败断言不重试、不消耗预算、直接失败收口；重启后预算按 Artifact Manager 记录的 `attempt` 继续且仍需遵守剩余退避窗口。
- 字段级 `422` 收敛：`SubmitRepository` 返回 `422 InvalidRepositoryRequest` / `RepositoryUIDMismatch` / `InvalidManifestReference` 时断言按不可重试失败收口（`repository.transition` 原样保留、`RepositoryReady=False`、`release.phase=Failed`、`PublishSucceed=False`、计一次 `repository_failed_total`），不再返回 `controller.NewPermanentError`。
- 已放弃批次恢复：预置 `repository.transition` 非空 + `RepositoryReady=False/reason=RepositoryCreationFailed` + `release` 为空，断言一次 CAS 重写发布终局（`release.phase=Failed` + `release.transition=nil` + `release.updatedAt` + `PublishSucceed=False/reason=RepositoryCreationFailed`）、不写 `repository.*`、不调用 Artifact Manager、`repository_failed_total` 不增、输出 `reason=RepositoryCreationFailed` 告警、返回零值 + `nil`，且对象此后被轮询与发布候选排除。
- 收口写入与保留：按 5.2 验证成功提升与失败终局均原子写入完整状态；失败保留检查点和旧可读版本、停止发布；计数只增加一次。
- `repository.updatedAt` 更新时机：断言只在提交批次、失败收口与提升版本时更新，重试期间不更新（与"重试零 status 写入"一致）。

**入口与依赖读取**

- 依赖读取的统一语义（通用分类只在此断言）：`BuildInfo` NotFound 时，对象键断言返回零值 + `nil`；发布流程断言跳过当前无检查点候选并继续扫描，全部候选均跳过后才返回零值 + `nil`。两者均不写该对象 status、不调用该对象的 Artifact Manager 接口、不额外入队、不产生终局或条件，输出 `reason=BuildInfoNotReady` 日志，且 `rpmrepo_controller_build_missing_total` 不增；候选校验期间 `Job` 对象 NotFound 断言跳过该输入、不计候选、不阻塞发布触发、不写 status、输出 `reason=InputObjectMissing` 日志且不计数；`Build` / `BuildInfo` / `Job` 读取返回 `5xx` / 超时 / 无重试提示的 `429`、`503` 断言可重试（零值 + 原始错误）、不写 status、不推进，带 `apierrors.SuggestsClientDelay` 提示的 `429` / `503` 断言返回 `ReconcileResult{RequeueAfter: <提示值>}` + `nil`、不写 status、不推进；返回 `401` / `403` / `422` 或响应身份契约错误断言 `controller.NewPermanentError`；对照断言 Artifact Manager 的 `GetRepository` / `GetRelease` 返回 `404` 仍按各自状态机的"同请求重放"规则，不受本章统一读取语义影响。

**写错误分类（apiserver 侧）**

- status 写入 Rejected / 409 断言立即返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`，本周期不再次 GET 重算或 PUT、不继续提交，下一周期重新读取并计算，不用旧对象重放；status 写入返回字段非法（Rejected / 422）断言返回 `controller.NewPermanentError` 且不再写 status；status 写入返回 `429` / `503` 断言返回可重试错误并保留 `Retry-After`（由框架的 `WriteError` 路径识别；**与带 `Retry-After` 的依赖读取、Artifact Manager `429` / `503` 不同**：后者由控制器换算为 `RequeueAfter` 且不消耗重试预算，见「重试预算与退避」条）。

**发布**

- 发布触发：**RpmRepo 存在、未删除且非终态，同名 Build 未中止、BuildInfo 未 Failed 时**，`status.release` 非空则入口进入发布流程（不推进过程仓字段）；`release` 为空且 `BuildInfo=Completed`、`repository.transition==nil`、本轮候选扫描为空、`repository.sourceJobNames` 非空（本对象已产出可发布版本）时才首次推进发布；`sourceJobNames` 为空时即使 `repositoryUID` / `contentURL` 被预置了继承基线也不推进发布；候选非空或 `repository.transition` 非空时等待；符合上述 RpmRepo 前置条件且 Build 已 `Aborted` 时两条分支都不走，改为直接写 `release.phase=Failed` 中止终局（见「Build 被中止」断言）；
- 无可用版本的发布失败终局：`release` 为空且 `BuildInfo=Completed`、`repository.transition==nil`、候选扫描为空，但 `repository.sourceJobNames` 为空时（覆盖无基线与仅有继承基线两种形态），断言**只发生一次** CAS 写入 `release.phase=Failed` + `release.transition=nil`（此前未登记发布） + `release.updatedAt` + `PublishSucceed=False/reason=NoPublishableArtifacts`，计一次 `rpmrepo_controller_release_failed_total`；断言不写 `repository.*`、不调用 Artifact Manager（含不调用 `GetRepository` / `SubmitRepository` / `SubmitRelease`）、不另行入队，返回零值 + `nil`，且该对象之后被轮询过滤与发布候选同时排除；
- 发布候选查询与 Build 校验：断言 `ListRpmRepos` 透传的 `FieldSelector` 恰为 `status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped`、`LabelSelector` 恰为 `ebs.io/target-arch=<arch>`（取自发布流程，不同 Project 或不同 arch 的对象互不阻塞、也不会出现在本键候选集中）；断言按扫描顺序读取当前候选的 Build，允许同轮检查多个对象，但最多推进一个对象的发布；选中对象的同名 Build `NotFound` 时断言跳过该对象、输出 `reason=ReleaseGroupBuildMissing` 告警且不重复计数（同名 Build 缺失由对象键的 `rpmrepo_controller_build_missing_total` 暴露）、其它对象照常推进；选中对象的标签与 `Build.spec.arch` 不一致时断言跳过该对象、输出 `reason=RpmRepoLabelMismatch` 告警、不计数、不调用 Artifact Manager；Build 读取返回 `5xx` / 超时断言返回可重试错误且本轮不推进；构造一个不带目标标签的 RpmRepo（存量形态）断言它不进候选、不产生发布动作；
- 发布策略：注入 stub 策略断言 `Publish=false` 的候选不调发布接口、不写 condition、输出 `reason=ReleasePolicySkipped` 告警，一次 CAS 写 `release.phase=Skipped`，并继续评估下一候选（全部不发布 → 零值 + `nil`）；`DefaultPublishPolicy` 在 `Build.spec.publish=false` 时返回 `Publish=false`，其余返回 `Publish=true`（不特判 `buildType`）；`ExcludeSpecs` 去重并按字典序排序；策略返回 error 时返回可重试错误且不提交发布；
- 发布候选过滤：`repository.transition` 非空、`repository.sourceJobNames` 为空（无论 `repositoryUID` / `contentURL` 是否被继承基线预置）、`release.phase ∈ {Ready, Failed, Skipped}`、`metadata.deletionTimestamp` 非空（非在途对象）的对象不进入候选、不调用 `SubmitRelease`；
- 发布状态机（无检查点）：覆盖 SubmitRelease 的 202/200/409/422/429/503；验证持久化检查点先于提交，可重试错误保留冻结输入与相位（5.3）。
- 发布状态机（有检查点）：`GetRelease` 的 `Creating`（补齐相位并延迟重入）/ `Ready`（直接收口）/ `Failed{retryable=true}`（重放同一请求）/ `Failed{retryable=false}`（失败收口）/ `Deleting`（失败收口并输出 `reason=ReleaseFailed` 告警）/ `404`（重放同一请求）六条分支；断言有检查点时不再重新调用策略、不重算 `sourceRepositoryUID` / `excludeSpecs`；
- Retry-After 换算：Artifact Manager 发布提交 / 有检查点查询返回带 `Retry-After` 的 `429` / `503` 时，断言保留检查点与相位、返回 `ReconcileResult{RequeueAfter: <Retry-After>}` + `nil`、不消耗重试预算；无 `Retry-After` 时断言返回原始可重试错误；
- 发布收口写入：成功收口同一次 `/status` 写入包含 `release.phase=Ready`、`sourceRepositoryUID` / `contentURL` / `updatedAt`、`release.transition=nil` 与 `PublishSucceed=True/reason=ReleaseActivated`，并返回 `ReconcileResult{Requeue: true}` + `nil`；失败收口同一次写入包含 `release.phase=Failed`、`release.updatedAt`、保留原 `release.transition` 与 `PublishSucceed=False/reason=ReleaseFailed`（失败详情不落 status），断言写入成功后返回**零值 + `nil`**、不返回 `Requeue`，且 BaseController 不因该业务失败调用限速重试或慢速重入；注入收口写入 Conflict、Unknown 和其它写错误时，断言按 status 写错误分类处理，不返回原始发布错误；
- 构建中生成过程仓：`BuildInfo.status.phase=Processing` 且存在成功 Job 时，断言正常选批、提交并在 Ready 后提升版本；有在途批次时正常恢复。没有候选 Job 时只等待，不启动正式发布、不因 `sourceJobNames` 为空写“无可用版本”失败；批次重试耗尽或无法定位的不可重试失败仍正常失败收口，不等待 BuildInfo Completed；
- 等待与跳过返回形态：同名 BuildInfo NotFound 时对象键等待；无检查点发布候选的 BuildInfo NotFound、Pending/Processing 或候选删除中时，断言不写该对象 status、不调用该对象发布接口，并继续扫描后续候选，全部跳过才返回零值 + `nil`；Failed 不属于等待，须先写失败终局；在途对象删除中时结束本轮，不越过它启动新发布；
- 发布候选与首次发布完整复核分别覆盖 BuildInfo 错误分类：网络、超时、5xx 返回可重试错误（有效 Retry-After 按统一规则处理），权限、参数及响应契约错误返回 `PermanentError`，context 取消返回 `ctx.Err()`；均不写 status、不调用 Artifact Manager、不执行发布策略，且不能误记为正常的 `BuildInfoNotReady`；
- 基础仓不匹配：Artifact Manager 返回 `422 BaseRepositoryNotReady`（基础仓不存在、非 `Ready`，或 Project / 架构与请求不一致）时断言按不可重试失败收口（`RepositoryReady=False` + `release.phase=Failed` + `PublishSucceed=False`、`repository.transition` 原样保留）、输出 `reason=RepositoryCreationFailed` 告警，且本控制器不自行做该一致性校验；
- Build 被中止：RpmRepo 存在、未删除且非终态，同名 `Build.status.phase=Aborted` 时，分两组断言——① 对象键：断言不写 `repository.transition`、不调用 Artifact Manager、不另行入队，只发生一次 CAS 写 `release.phase=Failed` + 保留原 `release.transition` + `release.updatedAt` + `PublishSucceed=False/reason=BuildAborted`，输出 `reason=BuildAborted` 日志，返回零值 + `nil`；② 发布流程：在途对象（`release.transition` 非空）与发布候选对象都断言同一次 CAS 收口、不调用 `GetRelease` / `SubmitRelease`、不做策略判定（即中止判定先于在途恢复：在途对象不得进入「有检查点」流程）；两组都断言 `repository.*` 不被改动（在途 `repository.transition` 原样保留）、`rpmrepo_controller_release_failed_total` 不增、返回零值 + `nil`；早中止（`BuildInfo` 未完成、`repository.sourceJobNames` 为空）的对象由对象键的同一分支收口，不依赖发布流程的候选扫描；
- 发布幂等：按冻结的 `release.transition` 重放同一请求不产生第二个 release 提交（断言 Fake 的调用次数与最后请求体一致）；`release.transition` 被改动导致重放不同请求时断言按 AM 的 `409` 失败收口（`release.phase=Failed` + `PublishSucceed=False`）。

**条件、时间与观测**

- 条件与时间：按第 3.2 节验证 reason、observedGeneration 和时间更新规则；同值不产生 status 写入，重试不刷新 repository.updatedAt。
- 指标：断言 §8.2 列出的指标均已注册；过程仓失败收口、每次重放、发布失败终局（发布不可重试失败与"无可用版本"终局）分别使 `rpmrepo_controller_repository_failed_total` / `rpmrepo_controller_materialize_retries_total` / `rpmrepo_controller_release_failed_total` 各递增一次。

- status 写错误 Outcome：覆盖 NotSent 的本地校验错误与临时网络错误，分别断言 PermanentError 与框架重试；覆盖 Rejected 的 404（结束）、408/429/5xx（重试）、400/401/403/422（PermanentError），均不执行 Unknown 确认 GET、不额外写业务终态。检查点或相位写入未确认时，断言不继续 SubmitRepository 或 SubmitRelease；Manager context 取消时不发起后续请求。

### 10.2 集成测试 <a id="142-集成测试"></a>

- 首版生成：无基础仓时由多个 Completed Manifest 生成首个可读版本，再完成正式发布；每次提升或收口原子写入第 5 节规定的完整状态。
- 多批推进：提升成功后仍有候选 Job 时立即重入，并以前一版本为基础仓；
- WriteUnknown 确认：覆盖同 UID 且全部目标字段一致、仅相位或 repositoryUID 一致但其它目标字段不一致、resourceVersion 已改变、resourceVersion 未变但目标未达成、NotFound、UID 不同、删除中、其它终态与 GET 失败；仅完整意图一致确认成功，后续使用最新对象；未达成时断言本轮无第二次 PUT，下一周期重新计算目标。并发写入 Aborted 或推进新版本后，断言不会被旧决策覆盖；
- 列表完整分页：分别覆盖 `ListJobs` / `ListRpmRepos` 的多页聚合、空页带 Continue、短页带 Continue、首页即空、Limit 默认值与自定义值、调用方 Continue 被清空且原参数未变；断言每页选择器与项目作用域不变。第二页失败、410、解码失败或 context 取消时返回 nil 集合与错误，下一次调用从首页开始；重复游标终止扫描。后续页含未消费 Job 或在途发布时不得遗漏，第一页成功但后续页失败不得触发任何物化、发布或 status 写入；
- 首次发布完整复核：发布候选即使满足粗筛条件，只要还有未消费且未跳过的成功 Job（含后续分页中的 Job），就不得写发布检查点或提交发布；任意页读取失败不得按空候选处理。有未消费候选时断言重新入队同一对象 key；扫描期间过程仓版本变化时断言发布 CAS 冲突并重新调谐，不刷新 resourceVersion 重放。已有发布检查点时断言恢复原检查点、不重新选版本或调用发布策略；
- finalizer 收敛：覆盖创建时注入且不重复、清理未确认时拒绝移除、在途操作等待、重启恢复、其他 finalizer 保留、主资源写入 Conflict/Unknown 确认；确认失败保留 finalizer，下一轮使用最新对象重算。
- 发布中止竞态：覆盖已受理但未激活、已激活但未写 BuildResult、已写结果但未写成功终态。验证回滚 202、目标不可用、204 响应丢失时的重入；确认不覆盖后来版本，不提前写 CleanupReady。
- 仓库清理：父 Build/BuildInfo 删除时按第 7 节确认发布仓清理与适用的准入释放后写 CleanupReady，保留过程仓供 Job 清理；RpmRepo 自身删除时再清理过程仓。202/404/409/失败或未知结果保留检查点或 finalizer；两个接口均返回 204 后移除 finalizer。不按继承 repositoryUID 删除其它 Build 的仓库，重复请求可恢复。
- 停止确认：未提交成功和可重试 Failed 的检查点可在发布仓 DELETE 204 后清空；202 延迟重入，404、传输/存储错误保留检查点。覆盖确认响应丢失、Controller 重启后重试，以及原本没有检查点时仍建立停止标记。
- 候选跳过不阻塞：按时间排序构造多个无检查点候选，首个分别为 Build 缺失、标签不匹配、BuildInfo 未就绪或有未消费 Job，后一个已就绪；断言同轮跳过前者并推进后者。全部跳过时返回零值 + nil；临时读取错误或 PermanentError 不继续扫描；首个为异常在途对象时保留检查点并阻塞新发布。
- 幂等：相同 UID 相同请求并发提交只产生一个版本；相同 UID 不同摘要按 `409` 收口；
- 失败与保留：失败收口后旧版本仍可读，失败批次检查点保留。
- 账本：`repository.sourceJobNames` 去重排序、只增不减；
- 过程仓重启（逐崩溃窗口）：① 批次选定后未写 `repository.transition` → 重启后按确定性排序重选同一批、`repositoryUID` 一致；② `repository.transition` 写入结果未知后重启 → 不假设仍持有旧写入意图；读取最新对象，有持久化检查点则按检查点恢复，无检查点则基于最新候选与基线重新选批；③ `repository.transition` 已写、`SubmitRepository` 未被接受 → `GetRepository` 返回 `404` 时用同一请求重放，不得失败收口、不得丢批次；④ 提交已受理、物化中 → `GetRepository` 返回 `Creating` 时等待，不重复提交；⑤ `Ready` 后、提升 CAS 前 → 重启后提升，`repositoryUID` 与崩溃前一致；⑥ 提升 CAS 结果未知后重启 → 以最新对象恢复：已消费 Job 不再选批；仍有在途检查点则重新查询 Artifact Manager 并计算提升目标，不替换 resourceVersion 重放旧提升；⑦ 提升后、继续发布前 → 下一轮对象调谐继续推进发布；⑧ 重试期间重启 → 预算与退避都不丢：重启后仍遵守剩余退避窗口（锚点为 Artifact Manager 记录的 `updatedAt`），窗口过后由响应的 `attempt` 决定是否继续重试；重启不重置计数（除非该记录不存在、重放新建了记录）；⑨ 失败收口写入结果未知后重启 → 最新对象已终态则结束，否则按最新检查点与 Artifact Manager 结果重新调谐；进程未重启且仍持有写入意图时，按第 5 节完整字段规则确认，未达成则延迟重新入队；全部窗口均不产生分叉版本，也不丢批次、不重复消耗重试预算。
- 重试耗尽端到端：可重试失败（`200 Failed{retryable=true}`）逐轮按响应 `attempt` 退避重放、过程仓**零 status 写入**；`attempt >= --rpmrepo-materialize-retry-limit + 1` 时一次 CAS 失败收口（`repository.transition` 原样保留 + `RepositoryReady=False` + `release.phase=Failed` + `PublishSucceed=False`），Build 收敛 `Failed/publish`；断言重启后 `attempt` 不重置（除非记录不存在、重放新建）；
- 不可重试失败端到端：`409 RepositoryIdentityConflict` / `409 RepositoryDeleting` / `422 BaseRepositoryNotReady` 或缺少有效 `jobName` 的输入错误断言**不重放**、`attempt` 不变、同一轮完成失败收口，Build 收敛 `Failed/publish`；已存在旧版本时 `repository.contentURL` / `repositoryUID` 保持不变；可定位的输入错误断言跳过该 Job 后按剩余输入生成新批次，重启后仍不重复入选；
- 无产出场景（批次失败）：重试耗尽或遭遇不可重试失败、从未产出本对象版本（`repository.sourceJobNames` 为空）时，过程仓失败收口的同一次 CAS 写 `release.phase=Failed` 与 `PublishSucceed=False`，`repository.transition` 原样保留，不调用发布接口、不产生 release 记录；
- 无产出场景（无可发布内容）：该 Build 没有可入选成功 Job，或成功 Job 均已被持久跳过，且 `BuildInfo=Completed` 时，断言由 §5.2 第 5 步写 `release.phase=Failed` 与 `PublishSucceed=False`；`sourceJobNames` 保持为空。对象收敛后不再被轮询或发布候选驱动；无基线与仅预置继承基线两种形态收口一致；
- 继承基线与首批提升：RpmRepo 创建时预置了继承基线（`repositoryUID` / `contentURL` 非空、`sourceJobNames` 为空），首批候选 Job 成功提升后断言 `repository.repositoryUID` 被替换为本批 `transition.repositoryUID`（与基线 UID 不同）、`sourceJobNames` 含本批全部 Job 名称，且随后 `SubmitRelease` 的 `sourceRepositoryUID` 为本批 UID 而非基线 UID；
- 继承基线不参与发布门禁：仅有继承基线（`sourceJobNames` 为空）的对象断言不被选为发布候选、不另行入队、不调用 `SubmitRelease`，最终按无产出场景收口为发布失败终局；
- 目标标签隔离：同一 Project 下两个不同 `arch` 的 Build 各自只看到本目标的 RpmRepo（断言两次 `ListRpmRepos` 的 `LabelSelector` 分别为各自目标、返回集合不含对方对象），交叉目标对象既不阻塞发布、也不会被误提交；人工把某个 RpmRepo 的标签改成另一个目标后，断言它不再出现在原目标的候选集中，且新目标键在读取其同名 Build 时以 `reason=RpmRepoLabelMismatch` 跳过（不调用 Artifact Manager）；
- 发布策略不发布：同一 `{project}/{arch}` 中更早创建的 Build 被策略判定为不发布时，输出 `reason=ReleasePolicySkipped` 日志且不阻塞后续候选——本轮继续提交后面的 Build；
- Artifact Manager 侧记录被删除：在途 `GetRepository` 返回 `200 Deleting` 时断言一次 CAS 失败收口（`RepositoryReady=False` + `release.phase=Failed` + `PublishSucceed=False`）并输出 `reason=RepositoryCreationFailed` 告警；`GetRelease` 返回 `Deleting` 时断言发布失败收口并输出 `reason=ReleaseFailed` 告警；
- 运行兜底：外部清空 `release`（`repository.transition` 保留 + `RepositoryReady=False`）后，断言对象在下一轮轮询重新收敛为发布失败终局、不再零进展；`RepositoryUIDMismatch` 端到端断言对象按不可重试失败收口、Build 收敛 `Failed/publish`，而非持续空转。
- 永久错误仅日志暴露：撤销控制器读取权限（或注入 `401` / `403`）后断言对象不丢、`RpmRepo.status` 不变、每轮仅产生 `result=permanent-error` 日志且不新增计数；恢复权限后断言下一轮自动继续推进（自愈）。
- 发布重启（逐崩溃窗口）：① 策略判定后未写检查点 → 重启后重新判定得到相同 `excludeSpecs`，不产生第二个 release；② 检查点已写、`SubmitRelease` 未被接受 → `GetRelease` 返回 `404` 时用同一请求重放；③ 提交已受理、相位未补齐 → `GetRelease` 返回 `Creating` 时补齐相位后继续等待；④ 激活成功后收口写入前 → `GetRelease` 返回 `Ready` 时直接成功收口；⑤ 失败收口写入前 → `GetRelease` 仍不可重试失败时重新收口；⑥ 收口写入结果未知后重启 → 基于最新对象恢复，删除中则恢复第 7 节的清理流程；否则完成父资源清理检查后，业务终态停止推进，非终态重新读取依赖与发布结果计算决策；不沿用旧收口目标；⑦ `Requeue: true` 丢失 → 由 RpmRepo 轮询按同一对象 key 重新入队；全部窗口均不产生第二个 release 版本。

外部服务联调同时覆盖 [Artifact Manager 物化验收](artifact-manager.md#1242-过程仓物化)，验证已确认版本、失败保留和重复提交的端到端结果。

## 附录 A：类型化客户端与 Fake <a id="三类型化客户端与-fake"></a>

框架不新增完整类型化 CRUD；由 rpmrepo controller 包自行实现。

### A.1 Client 接口 <a id="31-client-接口"></a>

```go
package rpmrepo

type Client interface {
    // Project 级资源读取
    GetProject(ctx context.Context, project string) (*v1.Project, error)
    GetBuild(ctx context.Context, project, name string) (*v1.Build, error)
    GetBuildInfo(ctx context.Context, project, name string) (*v1.BuildInfo, error)
    GetResultSnapshot(ctx context.Context, project, name string) (*v1.Snapshot, error)
    GetBuildResult(ctx context.Context, project, name string, metadataOnly bool) (*v1.BuildResult, error)
    GetRpmRepo(ctx context.Context, project, name string) (*v1.RpmRepo, error)
    // ListJobs 按项目作用域读取全部分页；成功返回完整集合，失败返回 nil、error。
    // 调用方以 labelSelector=ebs.io/build-name=<RpmRepo 名> 做服务端归属过滤，相位、spec-name 与 target-arch 在控制器侧校验。
    ListJobs(ctx context.Context, project string, options metav1.ListOptions) ([]v1.Job, error)
    // ListRpmRepos 按项目作用域读取全部分页；成功返回完整集合，失败返回 nil、error。
    // 调用方以 labelSelector（ebs.io/target-arch）做服务端目标过滤，并按 fieldSelector 排除发布终态。
    ListRpmRepos(ctx context.Context, project string, options metav1.ListOptions) ([]v1.RpmRepo, error)

    // RpmRepo 状态与清理 finalizer 写入
    // UpdateRpmRepoStatus 走 /status：写 RpmRepo.status，apiserver 保留受保护 metadata
    UpdateRpmRepoStatus(ctx context.Context, obj *v1.RpmRepo) (*v1.RpmRepo, error)
    // UpdateRpmRepo 走主资源 PUT，仅用于移除自身清理 finalizer。
    UpdateRpmRepo(ctx context.Context, obj *v1.RpmRepo) (*v1.RpmRepo, error)
}
```

`ListJobs` / `ListRpmRepos` 通过共享 client 的 `ListProjectPage` 分别调用 `jobs` / `rpmrepos` 的项目级路径；Get 类方法在 404 时返回保留状态码的读取错误，不包装为写错误。`GetProject` 用于读取制品实例 annotation；实例地址通过公共服务配置提供者读取 Config/services。发布策略不因该读取而扩展为直接操作 Project。

**完整分页契约**（由类型化 Client 实现，不由 reconcile 手动翻页）：

- 每次调用从首页开始，复制 `ListOptions` 并清空 `Continue`，不修改调用方参数、不沿用上次调用的游标。`Limit > 0` 时作为每页大小，`Limit == 0` 时默认每页 500 条；负数为本地输入错误。`Limit` 不是结果总数上限，也不使用批次的 Job 数量上限截断列表。
- 循环调用 `ListProjectPage`，下一页 `Continue` 原样取上一页返回值。整个调用保持 resource、project、labelSelector、fieldSelector、Limit 及其它查询条件不变，不解析或自行构造游标。
- 仅当响应 `Continue` 为空时结束。空页或不足一页但仍有 Continue 时必须继续读取；不得根据页长度、当前已有候选数或找到在途对象提前返回。
- 所有页面读取成功后才返回完整集合；无对象返回空集合与 `nil`。完整结果的排序、候选选择与批次截断由 reconcile 执行；列表读取期间不得基于已读页面写 status、提交物化或启动发布。
- 任意页请求、解码或对象转换失败，丢弃本次已累计数据，返回 `nil, error`，保留读取错误的状态码、原因与重试提示，不包装为 `WriteError`。临时错误按读取错误规则重试；游标过期（410）同样结束本次调用并作为可重试读取错误返回，下一周期从首页重新读取，不拼接新旧扫描结果，也不在本次调用中无限重新扫描。
- 全部分页共用调用方 context；取消或超时立即结束并丢弃部分结果。响应重复返回已使用的非空游标时终止扫描，作为响应契约错误返回 `PermanentError`，不得无限翻页或返回部分集合。
- 只有完整成功的列表才能参与“没有剩余 Job”“没有在途发布”等判断。完整分页不等于跨资源事务快照：首次发布仍须遵守 BuildInfo Completed 契约、最新对象复核与 RpmRepo CAS 写入规则。

### A.2 路径约定 <a id="32-路径约定"></a>

- 子资源单对象：`GET /apis/ebs/v1/projects/{project}/{resource}/{name}`，`{resource}` 取 `builds` / `buildinfos` / `rpmrepos`；
- Job 列表：`GET /apis/ebs/v1/projects/{project}/jobs?labelSelector=ebs.io/build-name=<buildName>`（`buildName` 等于 RpmRepo 名；仅按归属 label 服务端过滤，不附加 `status.phase` 字段选择器）；
- RpmRepo 列表（发布候选）：`GET /apis/ebs/v1/projects/{project}/rpmrepos?fieldSelector=status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped&labelSelector=ebs.io/target-arch=<arch>`（两个选择器与 Project 路径隐含的 namespace 条件按 AND 组合）；
- RpmRepo finalizer：`PUT /apis/ebs/v1/projects/{project}/rpmrepos/{name}`。
- RpmRepo status：`PUT /apis/ebs/v1/projects/{project}/rpmrepos/{name}/status`。

Artifact Manager 的路径与 `ArtifactManagerClient` 一一对应，统一列在 A.3。

写请求必须携带对象的 UID 与 `metadata.resourceVersion`。成功响应必须校验非 nil、UID、name、namespace 一致且 `resourceVersion` 非空；任一不满足都按 `WriteUnknown` 处理。

### A.3 ArtifactManagerClient 接口 <a id="33-artifactmanagerclient-接口"></a>

```go
type ArtifactManagerClient interface {
    // SubmitRepository 幂等：相同 repositoryUID 与相同请求摘要是重试，不重复物化。
    SubmitRepository(ctx context.Context, req CreateRepositoryRequest) (RepositoryResponse, error)
    GetRepository(ctx context.Context, project, buildName, repositoryUID string) (RepositoryResponse, error)
    // SubmitRelease 幂等：相同 buildName 与相同请求摘要是重试，不重复发布。
    SubmitRelease(ctx context.Context, req CreateReleaseRequest) (ReleaseResponse, error)
    GetRelease(ctx context.Context, project, buildName string) (ReleaseResponse, error)
    // DeleteBuildRepositories 仅 204 返回 true；202 返回 false，其余异常返回 error。
    DeleteBuildRepositories(ctx context.Context, project, buildName string) (bool, error)
    DeleteBuildReleases(ctx context.Context, project, buildName string) (bool, error)
}
```

- `SubmitRepository` 对应 `POST /internal/v1/projects/{project}/builds/{buildName}/repositories`；
- `GetRepository` 对应 `GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}`；
- `SubmitRelease` 对应 `POST /internal/v1/projects/{project}/builds/{buildName}/releases`；
- `GetRelease` 对应 `GET /internal/v1/projects/{project}/builds/{buildName}/releases`；
- `DeleteBuildRepositories` 对应 `DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories`，不带请求体；
- `DeleteBuildReleases` 对应 `DELETE /internal/v1/projects/{project}/builds/{buildName}/releases`，不带请求体；两个删除接口分别清理过程仓和发布仓，仅 204 返回 true，202 返回 false，其余异常返回 error。
- 创建请求的 Project、BuildName 只编码到 URL 路径，不重复写入 JSON 正文。过程仓 GET 必须携带 Project、BuildName 和检查点中的 repositoryUID；发布 GET 携带 Project、BuildName，服务端核对记录归属。
- 客户端必须保留 Artifact Manager 的稳定错误码与 `retryable` 语义，并把 HTTP 状态、`Retry-After` 与稳定错误码映射为可分类错误（见第 6.1 节）；分类错误必须携带 HTTP 状态与 `Retry-After`（>0 表示服务端要求的最短等待），控制器据此换算为 `RequeueAfter`；不得解析 `message` 做判定。
- 发布接口的响应语义：`202` 表示首次接受、`Creating` 或可重试重放；`200` 表示已 `Ready` 的相同请求；`409 ReleaseIdentityConflict`（同 `buildName`、请求摘要不同；摘要由 Artifact Manager 服务端计算）与 `422`（非法集合或源仓不满足条件）为不可重试；`429` 为可重试并带 `Retry-After`。

`ArtifactManagerClient` 使用的类型与字段说明：

| 类型 | 字段说明 |
| --- | --- |
| `RepositoryState` | 过程仓状态：`Creating` / `Ready` / `Failed` / `Deleting` |
| `CreateRepositoryRequest` / `ManifestReference` | 物化请求：`repositoryUID`、`repositoryName`、`project`、`buildName`、`targetArch`、可选的 `baseRepositoryUID`，以及按 `jobName` 排序的 `manifests` |
| `RepositoryResponse` | 物化响应：`repositoryUID`、`state`、`attempt`（重试预算的权威计数）、可选的 `pollAfterSeconds`、`contentURL`、`warnings`、`failure` 与 `createdAt` / `updatedAt`（退避窗口锚点，见 §6.1）/ `completedAt`；RPM 元数据和内容摘要只保留在 Artifact Manager 内部，不在响应中返回 |
| `FailureInfo` | 失败详情：稳定错误码 `code`、诊断信息 `message`、是否可重试 `retryable` 与发生时间 |
| `ReleaseState` | 发布状态：`Creating` / `Ready` / `Failed` / `Deleting` |
| `CreateReleaseRequest` | 发布请求：`buildName`、`project`、`targetArch`、`sourceRepositoryUID`、`excludeSpecs` |
| `ReleaseResponse` | 发布响应：`buildName`、`state`、可选的 `pollAfterSeconds`、`contentURL`、`failure` 与 `createdAt` / `updatedAt` / `completedAt`（请求摘要与发布摘要由 Artifact Manager 服务端持有，不在响应中返回） |
| `Timestamp` | 统一的时间字段类型 |

"是否需要发布"与"排除哪些 spec"都由策略决定，控制器不内置业务判定：

```go
type PublishPolicyInput struct {
    Project             string
    Build               *v1.Build
    BuildInfo           *v1.BuildInfo
    SourceRepositoryUID string
    TargetArch          string
}

type PublishDecision struct {
    Publish      bool
    ExcludeSpecs []string
}

type PublishPolicy interface {
    Decide(ctx context.Context, input PublishPolicyInput) (PublishDecision, error)
}

// DefaultPublishPolicy 是首版默认实现：不排除任何 spec，并按内置规则决定是否发布。
type DefaultPublishPolicy struct{}
```

- `PublishPolicyInput` 覆盖当前可得的全部依据（Project、Build、BuildInfo、源过程仓 UID、目标架构），后续策略调整只需替换实现；
- `Decide` 一次返回两项决策：`Publish`（是否需要正式发布）与 `ExcludeSpecs`（发布时排除的 spec 集合），避免两次调用之间依据不一致；
- 首版默认实现 `DefaultPublishPolicy`：`Publish=false` **当且仅当** `spec.publish=false`；其余情形 `Publish=true`；`ExcludeSpecs` 恒为空；`buildType` 不参与判定；
- `ExcludeSpecs` 在构造请求前**去重并按字典序排序**，与 [Artifact Manager 发布接口](artifact-manager.md#九正式发布) 的服务端请求摘要规范化口径一致；
- 策略返回 error 时按**可重试错误**处理：不提交发布、不写 `PublishSucceed`，记录日志与指标；
- 策略在 initializer 注入；首版固定 `DefaultPublishPolicy`。

### A.4 Fake <a id="34-fake"></a>

包内 Fake 实现上述客户端边界，支持身份/版本冲突、异常成功响应、写入已持久化但响应丢失、确认读取失败与完整分页。仅测试使用，不形成生产接口层。资源特有的断言及故障注入场景统一见测试计划。

## 附录 B：对象样例与字段来源 <a id="四对象样例与字段来源"></a>

`RpmRepo` 与 `Build` 同名同 namespace，一对一，仅包含 metadata 与 status，由 Build Controller 在 Pending 阶段 ensure。

初始对象：

```yaml
apiVersion: ebs/v1
kind: RpmRepo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{baseBuildName}/<base-repositoryUID>/  # Build Controller 创建时预置：上一个发布成功 Build 同名 RpmRepo 的 contentURL
    repositoryUID: <base-repositoryUID>                                       # Build Controller 创建时预置：同上
    sourceJobNames: []       # 为空表示本对象尚未产出过版本；仅有继承基线时不可发布
    transition: null
  release: null             # 尚未进入发布阶段
  conditions: []
```

推进中与发布后示例：

```yaml
# 物化进行中（存在 repository.transition，尚无新版本）
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<previous-repositoryUID>/
    repositoryUID: <previous-repositoryUID>
    sourceJobNames: ["job-0"]
    transition:
      inputs:
        - jobName: job-gcc
          specName: gcc
      baseRepositoryUID: <previous-repositoryUID>
      repositoryUID: <next-repositoryUID>

# 重试耗尽（或不可重试失败）：transition 原样保留，发布终局同次写入
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<previous-repositoryUID>/
    repositoryUID: <previous-repositoryUID>
    sourceJobNames: ["job-0"]
    transition:
      inputs:
        - jobName: job-gcc
          specName: gcc
      baseRepositoryUID: <previous-repositoryUID>
      repositoryUID: <next-repositoryUID>
    updatedAt: "2026-09-14T09:30:00Z"
  release:
    phase: Failed
    transition: null
    updatedAt: "2026-09-14T09:30:00Z"
  conditions:
    - type: RepositoryReady
      status: "False"
      reason: RepositoryCreationFailed
    - type: PublishSucceed
      status: "False"
      reason: RepositoryCreationFailed

# 发布后
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<repositoryUID>/
    repositoryUID: <repositoryUID>
    sourceJobNames: ["job-1"]
    transition: null
    updatedAt: "2026-09-14T10:00:00Z"
  release:
    phase: Ready            # 发布完成；publish=false 时为 Skipped
    sourceRepositoryUID: <repositoryUID>
    contentURL: artifact://{instance}/repositories/<project>/<arch>/
    transition: null
    updatedAt: "2026-09-14T10:00:00Z"
  conditions:
    - type: PublishSucceed
      status: "True"
      reason: ReleaseActivated
```

字段来源：

| 字段 | 来源/写入方 | 说明 |
| --- | --- | --- |
| `RpmRepo.metadata.name` / `namespace` | Build Controller | 与 Build 同名同 namespace |
| `RpmRepo.metadata.labels` | Build Controller（创建时写入） | 写入 `ebs.io/target-arch`，值取 `Build.spec.arch` ；本控制器只读、不补写、不改写，用于发布候选的服务端 `arch` 过滤 |
| `RpmRepo.status.repository.contentURL` | Build Controller（创建时预置基础仓）/ RpmRepo Controller（物化提升时覆盖） | 创建时预置为上一个发布成功 Build 同名 RpmRepo 的 `contentURL`，即本对象的基础仓；提升后为本对象当前可读版本的地址；失败路径不清空。将 Artifact Manager 返回的相对路径记为逻辑地址 `artifact://{instance}/repositories/{project}/builds/{buildName}/{repositoryUID}/`；产出判据见 `sourceJobNames` |
| `RpmRepo.status.repository.repositoryUID` | Build Controller（创建时预置基础仓）/ RpmRepo Controller（物化提升时覆盖） | 创建时预置为基础仓的 `repositoryUID`（`SubmitRepository` 的 `baseRepositoryUID` 来源）；提升后为本对象当前版本的物理标识。产出判据见 `sourceJobNames` |
| `RpmRepo.status.repository.sourceJobNames` | RpmRepo Controller | 已成功纳入当前版本的 Job 名称；写入时去重并按字典序排序；不记录失败 Job。为空表示本对象尚未产出过版本（Build Controller 预置的继承基线不计入），其非空是「本对象已产出可发布版本」的唯一判据，不以 repositoryUID / contentURL 或 RepositoryReady 条件代替 |
| `RpmRepo.status.repository.transition` | RpmRepo Controller | 在途批次或已放弃批次的固定输入（`inputs`）、`baseRepositoryUID` 与 `repositoryUID`；不承载重试计数（计数以 Artifact Manager 的 `attempt` 为准，见 §6.1）。成功提升时随 `transition=nil` 一起清除，失败收口时原样保留 |
| `RpmRepo.status.repository.updatedAt` | RpmRepo Controller | 过程仓 status 最近一次有效写入时间（提交批次、失败收口、提升版本时更新）；**不用作退避锚点**（退避以 Artifact Manager 响应的 `updatedAt` 为准，见 §6.1） |
| `RpmRepo.status.release` | RpmRepo Controller | 发布状态：`phase`（`Pending` / `Creating` / `Ready` / `Failed` / `Skipped`）/ `sourceRepositoryUID` / `contentURL`（Project / 架构的稳定仓库入口，将 Artifact Manager 返回的相对路径记为 `artifact://{instance}/repositories/{project}/{arch}/`）/ `transition`（`sourceRepositoryUID` + 规范化 `excludeSpecs`）/ `updatedAt`；提交前先写 `release.transition`，它即请求的全部可变输入，重启后据此重放同一请求（请求摘要由 Artifact Manager 服务端计算，不落本状态） |
| `RpmRepo.status.conditions` | RpmRepo Controller | 过程仓、正式发布条件及 CleanupReady 清理确认（见第 3.2 节） |
