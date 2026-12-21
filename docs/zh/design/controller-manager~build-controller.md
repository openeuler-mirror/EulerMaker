# Build Controller 设计

中文 | [English](../../en/design/controller-manager~build-controller.md)

<a id="一定位与范围"></a>

## 1. 定位、目标与非目标

Build Controller 根据 Snapshot、BuildInfo 和 RpmRepo 的状态推进 Build 生命周期。

职责：

- 周期轮询 Build，根据当前 phase/stage 和子资源状态推进构建与发布流程；终态对象停止业务推进，删除中的对象继续执行 5.7 的清理流程；
- 按阶段幂等创建所需的 Snapshot、RpmRepo、BuildInfo，后续阶段确认直接依赖缺失时记录异常并推进到 Failed；
- 支持重复调谐与重启恢复，提供结构化日志和指标。
- 维护 `ebs.io/build-cleanup` finalizer，发起派生 API 资源删除并等待完成；Job 必先归档，其数据由 Job Controller 清理，本构建的仓库由 RpmRepo Controller 清理。

职责边界：

- 仅编排 Build 生命周期；依赖解析和 Job 编排由 BuildInfo Controller 负责，仓库物化与发布由 RpmRepo Controller 驱动 Artifact Manager 完成；
- 通过包内 `Client` 访问 ebs-apiserver，更新 `Build.status`，并在增量 Build 的 Pending 阶段固化 `Build.spec.packages`；按需创建 Snapshot、BuildInfo、RpmRepo，不修改已有子资源的 spec/status；
- 仅为 Build 注册 PollingSource，子资源在 reconcile 中按确定性名称按需读取。

<a id="二依赖与组件边界"></a>

## 2. 依赖与组件边界

Build Controller 运行在现有 `controller-manager` 框架内，实现目录为：

```text
backend/controller-manager/pkg/controllers/build/
  controller.go         # 配置、initializer、PollingSource 事件入队与 BaseController 组装
  reconciler.go         # Sync 入口守卫、单轮时间获取与 phase/stage 分派
  phases.go             # Pending、Prepared、Processing/build、Processing/publish 的业务决策
  ensure.go             # 子资源 GET/POST、AlreadyExists 沿用、创建 Unknown 确认（仅用于创建阶段）
  cleanup.go            # 删除分支、派生资源清理与 finalizer 移除
  status.go             # Build 状态写入前并发检查、原写入意图保存、写入与 Unknown 确认
  client.go             # 类型化 Client、共享客户端适配、写错误分类、Build 查询/更新及子资源条件删除
  conditions.go         # condition 常量与 MergeCondition 纯函数
  metrics.go            # build_controller_* 指标注册
```

依赖与注入：

- `Controller` 持有 `BaseController`（队列/Worker）、`Client`、`clock.Clock` 与配置；
- 构造时注入 `clock.Clock`（`k8s.io/utils/clock`）：生产用 `clock.RealClock{}`，测试用 `k8s.io/utils/clock/testing.FakeClock`；业务代码不得直接调用 `time.Now()` / `time.Since()`；
- initializer 负责构造 `Client`、注册 `builds` PollingSource handler 并创建 `BaseController`；

### 2.1 装配与配置

- 队列 key 为 `{Build.metadata.namespace}/{Build.metadata.name}`，`Build.metadata.namespace` 即 Project 名。
- Controller 配置项：轮询周期沿用框架全局 `--poll-period`（默认 10s），worker 数沿用框架配置。
- 配置校验时机：所有静态配置（apiserver 地址与 CA、请求超时）必须在 initializer 阶段完成校验；配置非法时 controller-manager 直接启动失败，不得延迟到单个 Build 的 reconcile 中处理，也不通过 HealthChecker 表达。

### 2.2 组件依赖与框架接口

**组件依赖与数据流**

组件数据流如下：

```text
① 事件 / 上游状态                       ② Build Controller                    ③ 数据面
────────────────────────────          ────────────────────────────────        ────────────────────────────────
Build PollingSource ──key 事件──▶   key 队列 {namespace}/{name}
 （周期分页 List Build 摘要）             非终态或删除中的对象入队；Delete 仅日志
                                             │
                                             ▼
Snapshot/BuildInfo/RpmRepo            reconcile（仅经包内 Client）────────▶ ebs-apiserver
 Controller                                   │                            ├ GET 最新 Build / 子资源状态
 （写子资源 status ▶ ebs-apiserver）           │                            ├ POST 创建子资源
                                             └─ 只读 RpmRepo 发布收口结果      └ PUT /status
```

**框架接口与注册**

- 分页 List 的 fieldSelector 通过 `PollingSourceFactory.ForResource(gvr, period, options)` 注入；
- 项目级 List 与子资源创建使用共享 client 的 `ListProjectPage` 与 `Create`；
- 在 `backend/controller-manager/cmd/controller-manager/main.go` 的 `initializers` map 中加入 `build.Initializer(...)`。

### 2.3 PollingSource 装配语义

- 仅注册 builds PollingSource，在 Source 启动前完成 handler 注册；按 2.4 查询摘要，放行非终态或删除中的对象。
- Add/Update 均以 `{namespace}/{name}` 入队，包括 resourceVersion 未变化的周期 Update，以驱动等待中的 Build。
- Delete 仅记录日志、不入队；过滤结果中消失不等于对象被物理删除。
- reconcile 不读取 Source 内部快照，始终 GET 最新 Build；5.1 优先将删除中的对象转入清理分支。
- 分页扫描、失败退避及快照管理复用公共框架，不在本控制器重复实现。

### 2.4 PollingSource API 交互样例

使用两个服务端过滤的 Build PollingSource，共享同一工作队列：业务源选择非终态对象，删除源选择所有删除中对象。两者仅取 metadata，Add/Update 全量入队，重叠 key 由队列合并：

```text
GET /apis/ebs/v1/builds?fieldSelector=status.phase!=Success,status.phase!=Failed,status.phase!=Aborted&includeFields=metadata&limit=100
GET /apis/ebs/v1/builds?fieldSelector=metadata.deletionTimestamp!=null&includeFields=metadata&limit=100
```

两条查询分别完整分页，直到 `metadata.continue` 为空；worker 再 GET 最新完整对象。正常终态对象不扫描，删除中的终态对象仍入队。RpmRepo Controller 使用自己的 BuildInfo/RpmRepo 删除源继续收敛检查点，不订阅这条 Build 删除源。

### 字段归属

| 字段或操作 | Build Controller 的职责 |
| --- | --- |
| Build.status | 按子资源结果推进 phase/stage、条件及业务时间 |
| Build.spec.packages | 仅 incremental 的 Pending 阶段固化仓库和 spec 种子 |
| Build.metadata.finalizers | 删除完成后仅移除自身 build-cleanup |
| Snapshot、BuildInfo、RpmRepo | 确定性名称创建、读取和条件删除；不改已有子资源 spec/status |
| BuildResult | 按发布版本一次创建、读取与条件删除；不更新历史对象 |
| Job、OldJob、BuildGraph | 不直接清理，由 BuildInfo 与 Job Controller 负责 |

<a id="五状态机"></a>

## 3. 状态机

非终态 Build 指 `Build.status.phase` 不在终态集合 `{Success, Failed, Aborted}` 中。

| 当前 phase / stage | 动作与分支 | 下一 phase / stage |
| --- | --- | --- |
| `Pending` / 空 | 非 single 且 `Build.status.baseBuildRef` 为 nil：定位上一个发布成功的 Build 并写 `baseBuildRef`（结果为空写 `{}`），本轮即返回 | 仍 `Pending` / 空（下一轮继续） |
| `Pending` / 空 | 发布型增量或指定增量未通过[基线检查](#build-result-baseline) | 确认基线缺失或无效：`Failed` / 空；读取异常不推进 |
| `Pending` / 空 | ensure Snapshot 并等待 Active，incremental 确认 packages；仅非 single 再 ensure RpmRepo | 所需步骤成功后：`Prepared` / 空 |
| `Prepared` / 空 | ensure BuildInfo | `Processing` / `build` |
| `Processing` / `build` | BuildInfo GET 返回 NotFound | `Failed` / `build` |
| `Processing` / `build` | 等待 `BuildInfo.status.phase=Completed`；完成后按以下分支处理 | — |
|  | `Build.spec.buildType=single` 且结果汇总失败（build 或 install 非 Succeeded，汇总规则见 5.4） | `Failed` / `build` |
|  | `buildType=single` 且结果汇总成功 | `Success` / `build` |
|  | 非 single 且 `Build.spec.publish=false` | 按 `BuildSucceed` 收敛为 `Success` 或 `Failed` / `build` |
|  | 其余情况（非 single 且 `Build.spec.publish=true`） | `Processing` / `publish` |
| `Processing` / `publish` | RpmRepo GET 返回 NotFound | `Failed` / `publish` |
| `Processing` / `publish` | 等待 RpmRepo 发布收口：`RpmRepo.status.release` 缺失或 `release.phase` 不是 `Ready` / `Failed`；未收口时等待 | — |
|  | `release.phase=Ready` | `Success` / `publish`；先[确认 BuildResult](#build-result) |
|  | `release.phase=Failed` | `Failed` / `publish` |

规则：

- `Build.status.stage`：
  - Pending/Prepared 阶段为空；
  - 进入 Processing 时首次写 `build`；
  - 只允许从 `build` 推进到 `publish`；
- 发布收口见 5.5，不以仓库地址或单个 Spec 的成败判断。

<a id="六子资源-ensure"></a>

## 4. 子资源 ensure

`ensure <Object>` 用于幂等创建或获取 Snapshot / RpmRepo / BuildInfo：

1. **按确定性名称 GET**
   - 成功且 `metadata.deletionTimestamp` 为空：沿用现有对象，不修改 spec。
   - 成功但 `metadata.deletionTimestamp` 非空：视为该子资源不可用；本轮不推进（调用方按 5.6 「队列结果映射」的等待类返回零值 + `nil`），不重建、不覆盖、不删除，并记录日志与 `build_controller_ensure_terminating_total` 指标。
   - NotFound：在当前阶段允许 ensure 时进入创建流程。
2. **创建对象**
   - 按约定 spec 执行 POST；结果未知时按本节的确定性名称确认与重入规则处理。
   - POST 返回 `WriteError.Outcome=Rejected` 且为 409（AlreadyExists）：优先按创建冲突处理，GET 后沿用现有对象，不修改 spec；不直接返回通用 Conflict 的 `RequeueAfter: 1s`。GET 成功后仍检查 deletionTimestamp：未删除则沿用并继续本阶段，删除中则按第 1 步等待；GET NotFound 表示并发删除，返回 `RequeueAfter: 1s`，下轮重新 ensure，本轮不再次 POST；其他 GET 错误按读取错误分类返回。
   - POST 返回 404 表示目标路由或父对象暂不可用（apiserver 版本落后、Project 尚未创建等），按临时错误退避重试：既不按 AlreadyExists 沿用，也不按永久错误收口；每次创建拒绝输出 `controller` / `key` / `kind` / `name` / `operation` / `status` / `retryable` 日志。
3. **结果未知处理**
   - 仅当 `WriteError.Outcome=Unknown` 时：
     - 先 GET 确认实际结果；
     - 存在则沿用，不存在则返回可重试错误。
   - `NotSent` 与其他 `Rejected` 按 5.6 / 7.3 返回，不执行 Unknown 确认；明确收到的 5xx 拒绝响应仍为 `Rejected`，不能仅因状态码为 5xx 就进入确认流程。

ensure 不推进子资源状态、不等待子资源就绪、不覆盖已存在 spec、不删除其他 Build 的对象。

**按阶段创建与读取**：Pending 创建 Snapshot 及 RpmRepo（非 single），Prepared 创建 BuildInfo。Processing 不重建前序资源；BuildResult 仅在发布就绪后创建。

| 阶段 | 操作 | NotFound 处理 |
| --- | --- | --- |
| Pending | 非 single：固化 baseBuildRef → 按 5.2 检查基线 → ensure Snapshot → 等待 Active → incremental 固化 packages → ensure RpmRepo；single：ensure Snapshot 并等待 Active → 进入 Prepared | 在本阶段按顺序创建 |
| Prepared | ensure BuildInfo，存在且未删除后进入 Processing/build；不重新查询 Snapshot/RpmRepo | 从 Project 复制 bootstrapRepos、buildPayload，并按 Config/build-target 固化 image |
| Processing/build | GET BuildInfo，等待 Completed 或 Failed；Failed 时直接写 Failed/build，不查询 Snapshot/RpmRepo | 记录异常，不创建任何子资源，写入 Failed/build |
| Processing/publish（仅非 single） | GET RpmRepo 判断 release.phase，Ready 后的新增读取见 [BuildResult](#build-result) | RpmRepo 缺失时写 Failed/publish |

Processing/build GET BuildInfo 或 Processing/publish GET RpmRepo 返回 NotFound 时，输出结构化日志 `reason=ChildResourceMissing`，包含 controller、Build key/UID、phase/stage、子资源 kind/name；不重建，按第 7 节写入前校验与并发协议，通过一次 `/status` 写入 `phase=Failed`、保留当前 `stage`、填写 `endTime`。build 阶段写 `BuildSucceed=False/ChildResourceMissing`，publish 阶段写 `PublishSucceed=False/ChildResourceMissing`；保留其他状态字段与条件。终态写入成功（含 Unknown 确认成功）后返回业务 PermanentError，写入失败按 5.6 / 7.3 分类处理，不覆盖外部 Aborted。仅明确的 NotFound 触发此规则，读取超时、权限错误等不视为缺失。对象正在删除但仍存在时继续等待，不创建、不推进；正常终态 Build 结束业务推进；删除中的 Build 优先进入 5.7 清理分支。

创建阶段的幂等边界：仅凭 Pending/Prepared 无法区分“从未创建”与“创建成功但在阶段推进前被删除”，此时 ensure 允许 NotFound 后创建；新对象使用创建时的 Project 配置。已推进到后续阶段后不自动重建。AlreadyExists/Unknown 的确认 GET 若为 NotFound，结束本轮，下轮重新读取父对象及子对象，允许按相同确定性名称重试；观察到删除标记后不得再创建。

本版本不巡检前序子资源，不增加 annotation 或低频全链路检查；phase/stage 仅说明此前已完成相关步骤，不保证子资源现在仍存在。子 Controller 仍需检查自身运行时依赖。

Snapshot 的创建需要先读 Project：仅当 Snapshot NotFound 时才 `GetProject(Build.metadata.namespace)`，并以同一返回对象的 `spec.defaultRef` 和按 B.2 筛选后的 `spec.packageRepos` 构造 Snapshot spec 后创建；已有 Snapshot 时不读 Project、不覆盖 spec。`GetProject` 返回 NotFound 时按永久错误处理，不创建子资源、不写 `Build.status`。

<a id="七reconcile-流程"></a>

## 5. Reconcile 流程

<a id="71-主流程"></a>

### 5.1 主流程

统一 reconcile 主循环按以下顺序执行：

1. 读取最新 Build。
2. 若 `Build.metadata.deletionTimestamp` 非空，转入 5.7；该判断先于 phase/stage 校验和终态守卫，不继续正常构建流程。
3. 若 Build 已处于 Success、Failed 或 Aborted 终态，本轮直接成功返回（`Aborted` 由外部中止流程写入，reconcile 不负责推进）。
4. 校验 `(phase, stage)` 组合，合法集合为 `{(Pending,""), (Prepared,""), (Processing,"build"), (Processing,"publish")}`：
   - `buildType=single` 不允许 `(Processing,"publish")`：记录并返回永久错误，不写 status、不创建 RpmRepo。
   - 非终态 phase 但不在 Pending / Prepared / Processing 内：记录未知 phase 错误，返回永久错误。
   - phase 合法但组合不在合法集合内（例如 `Processing` + 空 stage、`Pending` + `publish`）：记录错误，返回永久错误，**不写 status、不推进终态**。非法组合只能由外部或人工修正；每轮 resync 会重新入队，因此该错误会周期性重复记录。
5. 根据状态机确定当前 phase/stage 对应的处理阶段。
6. 执行对应阶段处理逻辑。
7. 阶段处理结果与错误统一按 5.6 返回；写入结果未知先按 7.3 确认。
8. 若状态没有变化，不调用状态更新 API。

状态写入原子性：

- 每次状态迁移先构造完整的目标 `Build.status`，再调用一次 `UpdateBuildStatus` 提交。
- `5.2` 至 `5.5` 中“写：”块列出的字段是本次写入需要合并的字段清单，不是多次独立 API 调用。
- `Build.status.conditions` 的变更也合并到同一次 `/status` 写入，不单独更新 condition。
- 写入返回 `WriteError.Outcome=Unknown` 时不重放原 PUT，按第 7 节「写入结果未知确认」处理。

后续各小节只描述阶段内部逻辑；子对象的读取、创建及缺失处理统一遵循第 4 节。

<a id="72-pending"></a>

### 5.2 Pending

非 single 在 `status.baseBuildRef=nil` 时调用 `GetLastPublishedBuild(project, arch)`，固化最近一次未删除的 `Success/publish` Build 名称。查询成功但无记录时写 `{}`。写入后本轮返回零值 + `nil`，后续不重新选基线。

**发布基线检查** <a id="build-result-baseline"></a>

- 仅对开启发布的 `incremental` 和 `specified`，在固化引用后、ensure Snapshot 前检查。API Server 创建准入仍要求同目标有已发布的全量构建；此处检查的是**直接基线**，不要求它本身是全量。按引用读取同工程同架构、未删除的 `Success/publish` Build 及同名 BuildResult，核对 controller owner UID。预检只需元数据，不因结果表为 `{}` 报缺失。
- 已解析但无基线名称、具名基线 Build 或结果明确不存在时，一次 `/status` 写入 `phase=Failed`、`endTime` 和 `BuildSucceed=False/BuildResultMissing`；基线状态、架构或归属不符用 `BuildResultInvalid`。保留空 stage 和 startTime，不写 PublishSucceed，不创建子资源。按第 7 节确认终态后结束；运维修复归属异常，旧版本缺结果则重新全量发布，无需先中止本轮。
- 仅具名对象的明确 NotFound 表示缺失。路由不可用、鉴权失败、超时、响应类型错误或解码失败按 5.6 分类，不得推断对象不存在。`full` 不依赖旧结果；`single` 和 `publish=false` 全程不访问 BuildResult。

**构建输入准备**

- 按第 4 节 Pending 行先 ensure Snapshot 并等待 Active。`incremental` 在 ensure RpmRepo 前计算并固化增量种子；其他类型不执行此步骤。
- `incremental` 以已固化的 `Build.status.baseBuildRef.name` 为直接基准，即同 Project + Arch 最近一次 `Success` 且 `stage=publish` 的 Build。**不查询最新 `Success/Failed` 非 single Build**；未成功发布的 Failed 轮次不作为比较基准。读取直接基准 Snapshot，以及下述基线链中的 Build/BuildInfo。历史记录缺失、BuildInfo 未 Completed、specified 的 baseBuildRef 未解析或基线链成环，均不得当作空基准静默跳过；读取失败沿用错误分类重试，缺失或协议异常报告永久错误，本轮不写种子、不创建 RpmRepo、不进入 Prepared。
- 当前 Snapshot 为 Active 后读取其 `packageRepoStatuses`；与直接基准 Snapshot 按仓库名比较，当前新增或完整源码输入变化的仓库入种子。失败种子按下述基线链规则计算，两者合并后仅保留当前 Snapshot 中仍存在的仓库，去重并按名称字典序排序。完整源码比较规则见下节。
- **源码变更按仓库，历史失败按 spec**：新增、源码变化或仍有 `仓库/` 级失败时只写仓库名。否则直接使用未解决的 `仓库/文件名.spec` 结果 key，不使用解析后的 RPM 名。例如 `kernel/haoc-kernel.spec` 和 `kernel/kernel-rt.spec` 可同时入选；若 kernel 源码变化，则仅写 `kernel`。
- 回查时忽略 `Skipped`。跳过的扩散包没有执行构建，不新增失败种子，也不能覆盖较早的同一 spec 失败或仓库解析失败。
- 失败继承从直接基准开始，由新到旧读取同名 BuildInfo 的 `status.specResults`；遇到 `specified` 继续沿该 Build 的 `status.baseBuildRef.name` 回查，包含首个 `full` 或 `incremental` 的结果后停止，或在已解析的空引用 `{}` 处停止。不读取更早 Snapshot，不改变过程仓基线。按 `仓库/spec 文件` key 保留最新终态结果：`Succeeded`、`InstallFailed` 和 `ArchUnsupported` 均覆盖同 key 的旧失败，不作为失败种子；仅 `PrepareFailed`、`BuildFailed` 和 `RpmDependsMissing` 作为失败种子；未参与较新构建的条目继续继承。同仓库其他 spec 的失败独立保留。较新轮次已有该仓库的终态结果时，取代旧的 `仓库/` 级发现失败；同一轮仍保留所有失败。
- 源码变化独立触发增量构建，即使此前为 `ArchUnsupported`，也会重新判断架构支持情况。本规则只补齐失败继承，不将整个基线 Snapshot 视为逐包成功构建凭据：指定构建前已变更但未参与构建、又无失败记录的包，仍可能因与直接基准源码相同而不入种子。
- 每次 Pending 调和均重新计算种子；若与当前 `spec.packages` 相同（包括空列表），无需写入。否则用主资源 `UpdateBuild` 仅写 `spec.packages`，成功后以返回的 Build 为准；Conflict 放弃本轮决策并重新 GET 计算，Unknown 先 GET 确认写入意图，不用新 resourceVersion 重放旧决定。只有本轮计算结果已确认持久化，才继续 ensure RpmRepo；重启后仍处于 Pending 时幂等重算，进入 Prepared 后不再查询历史或改写 packages。
- 非 single 随后 ensure RpmRepo（按 B.3 固化基线），single 跳过。仅 incremental 的 BuildInfo 创建和进入 Prepared 以本轮种子确认持久化为门禁。`Build.spec.packages` 仅表示初始种子；最终 spec 构建集及下游依赖扩散仍由 BuildInfo Controller 依据本轮完整 specDepends 计算。
- 满足后写 `Build.status.phase=Prepared`。

#### 多源码增量种子

Build Controller 的增量种子比较从仅比较主包 commit，改为比较主包 URL/commit、规范化清单和全部关联来源 URL/commit；关联源码单独变化也必须触发构建，不需要 Snapshot 保存派生摘要。忽略 cloneURL 和错误诊断等非输入字段，保留既有失败包回补规则。解析最终失败的包纳入错误收敛范围，不把未就绪或缺少来源结果视为未变化。新基准使用该协议创建的 Snapshot，成功包要求 SourcesReady() 判定就绪；基准中的失败包仍按失败回补规则处理。

源码输入及完整就绪状态见[数据模型](data-models.md#多源码快照与任务计划)，主包及关联源码的提交核验、引用解析与固化由 Snapshot Controller 负责，本 Controller 不读取仓库清单。关联来源仅配置 ref 时，即使主包清单未变化，新 Snapshot 解析出不同 commit 也会触发增量构建。当前或基准 Active Snapshot 中，既未完整就绪又没有不可重试错误的条目视为契约错误，不当作相同输入；当前或基准的解析失败条目直接入种子。

验证主包不变但关联 commit 或导出规则变化的增量触发、清单顺序调整不触发、失败包回补、不完整成功基准拒绝和已删除仓库排除。

<a id="73-prepared"></a>

### 5.3 Prepared

仅 BuildInfo 不存在时读取 Project 与 `Config/build-target`，按 `Project.spec.distro + Build.spec.arch` 解析镜像并固化到 `BuildInfo.spec.image`。已有 BuildInfo 不重读配置、不覆盖镜像。读取和配置错误不写业务终态，分类及生效边界见 [Config 构建流程](data-models~config.md#25-构建流程)。

- 按第 4 节 Prepared 行 ensure BuildInfo；BuildInfo 存在且未删除后执行以下写入。
- 写：
  - `Build.status.phase=Processing`
  - `Build.status.stage=build`
  - `Build.status.startTime`

<a id="74-processingbuild"></a>

### 5.4 Processing/build

- 按第 4 节 Processing/build 行读取 BuildInfo，缺失时按第 4 节写 Failed/build 并结束；存在且为 Pending/Processing 时等待。若 `BuildInfo.status.phase=Failed`，优先于 specResults 汇总，一次 status 写入 `Build.status.phase=Failed`、`stage=build`、`endTime` 与 `BuildSucceed=False/reason=BuildPayloadParseFailed`，message 使用同名固定短语；配置错误详情留在 BuildInfo 的 condition message。single 与非 single 均不进入 publish，不以已有成功 spec 或 `publish` 覆盖该结果；写入遵守第 7 节并发规则，不覆盖外部 Aborted。
- 统一汇总规则（single 与非 single 共用）：`specResults` 非空，且全部条目的 `status == Succeeded` 才判定成功；构建集为空、任一结果缺失或非 `Succeeded` 均判定失败。结果不依赖 map 遍历顺序，目标 spec 的完整性由 B.4 的 Completed 契约保证。
- 若 `Build.spec.buildType=single`：
  - 结果汇总失败（build 或 install 非 Succeeded）：
    - 写：
      - `Build.status.phase=Failed`
      - `Build.status.stage=build`
      - `Build.status.endTime`
      - `BuildSucceed=False/BuildFailed`
  - 结果汇总成功（直接结束构建）：
    - 写：
      - `Build.status.phase=Success`
      - `Build.status.stage=build`
      - `Build.status.endTime`
      - `BuildSucceed=True/BuildSucceeded`
- 否则：
  - 按上述汇总结果写 `BuildSucceed`：成功为 `True/BuildSucceeded`，失败为 `False/BuildFailed`。
  - `BuildSucceed` 记录所有目标 spec 的构建与安装依赖是否全部成功，不作为发布门禁。
  - 若 `Build.spec.publish=false`（跳过发布），写：
    - `Build.status.phase=Success`（`BuildSucceed=True`）或 `Failed`（`BuildSucceed=False`）
    - `Build.status.stage=build`
    - `Build.status.endTime`
    - `BuildSucceed`（取上一步计算结果）
  - 否则写：
    - `Build.status.stage=publish`
    - `BuildSucceed`（取上一步计算结果）
    - `Build.status.phase` 保持 `Processing`，等待 RpmRepo 发布收口。

single 与非 single 的 `publish=false` 分支均不写 `PublishSucceed`，不等待发布收口；阶段入口的依赖读取与缺失处理仍遵循第 4 节。

<a id="75-processingpublish"></a>

### 5.5 Processing/publish

按第 4 节读取 RpmRepo。每次终态写入用同一次 `/status` 提交 phase、`stage=publish`、endTime 和 PublishSucceed，遵循第 7 节的并发确认规则。

| 发布状态 | 动作 |
| --- | --- |
| RpmRepo 不存在 | 按第 4 节写 Failed，原因 ChildResourceMissing。 |
| release 缺失或尚未 Ready / Failed | 等待周期调谐，不读取合并输入。 |
| Failed | 写 Failed、`PublishSucceed=False/PublishFailed`，不创建结果。 |
| Ready | 先确认累计结果，再写 Success、`PublishSucceed=True/PublishSucceeded`。即使 `BuildSucceed=False`，也要保留已发布版本的失败条目。 |

#### 发布版本累计结果 <a id="build-result"></a>

Build Controller 复用 Build 队列和 finalizer 创建、删除同名 [BuildResult](data-models.md#build-result)。正常终态 Build 不再入队，因此不能先写成功再补结果。

**合并规则。** 读取同名 Completed BuildInfo 的 `status.specResults`。按完整 key 合并，结果与遍历顺序无关：

1. `full` 从空表开始。`incremental` 和 `specified` 按 [5.2](#build-result-baseline) 复核并复制直接基线的完整结果，不改基线、不回查历史 BuildInfo。此规则仅用于累计展示，不替代增量选种。
2. 部分构建按本轮 Snapshot 的 `spec.packageRepos` 移除已退出工程的仓库，不读实时 Project。仅当 `Build.spec.packages` 包含整仓种子、本轮有该仓的文件条目且无 `仓库名/` 失败时，删除该仓在本轮完整文件集合中已不存在的旧键。仅选中部分文件或仅因依赖扩散入选时，未出现不代表删除，保留其余条目，直至整仓或全量重新确认。
3. 将 `BuildInfo.status.specResults[key].status` 的非 `Skipped` 终态直接写入 `BuildResult.status.specResults[key]`。未参与或 `Skipped` 的条目保留原状态；无旧值则不新增。空增量仍创建独立的完整结果。中间态不是有效输入。
4. `仓库名/` 表示仓库级失败，不能据此推断文件已删除。单独保留该状态，不把它复制给各文件；同仓出现新的有效文件判定时清除继承的仓库级失败，再合入本轮全部失败。仓库级失败与文件结果分开统计。

例如 A 全量构建时 `kernel/kernel.spec` 成功、`kernel/haoc-kernel.spec` 失败，B 仅重试后者并成功，C 跳过前者且未构建后者。C 中两个键的值均为 `Succeeded`，读取时不需要遍历 B、A。

**持久化与确认。** 每轮（包括重启后）先按名称 GET 本轮结果。仅明确不存在时，复查同 UID 的父 Build 仍在 `Processing/publish` 且未删除，再按 [API Server 契约](ebs-apiserver.md#build-result) 一次 POST 完整对象。以下规则优先于第 4 节的“存在即沿用”。

| 情况 | 处理 |
| --- | --- |
| POST 成功 | 核对返回对象；响应不完整按结果未知处理。 |
| 409 AlreadyExists 或写入结果未知 | 再 GET 一次确认；明确不存在则延迟 1 秒重入，不在本轮重放。确认读取失败按读取错误处理。 |
| 对象存在 | 校验工程、名称、controller owner 的类型、名称及 UID，且对象未删除。逐键比较完整 `status.specResults`，不比较顺序、服务端生成的 UID、resourceVersion 或时间戳。完全一致才可提交成功终态；不一致不得覆盖或删除。 |

Ready 后缺失输入、结果冲突或写入失败均保持 `Processing/publish`，不重复发布、不写 PublishSucceed。429、5xx、超时按 5.6 退避；归属或内容冲突、请求超限等确定性错误记录工程、构建、基线及原因并告警，修复后由周期调谐重试。同目标后续非单包构建须等待。若中止先提交，停止业务推进，已写结果不对外可见，删除时按 5.7 清理。

**升级。** 排空在途发布，依次部署 API Server 及索引、Controller Manager、查询入口。旧版本不自动回填；升级或回滚后直接基线缺结果时，先对该工程和架构完成一次全量发布。

<a id="76-错误分类与队列结果映射"></a>

### 5.6 错误分类与队列结果映射

`Sync` 返回 `(ReconcileResult, error)`，BaseController 据此决定该 key 的重入方式；`Requeue` 与 `RequeueAfter` 不得同时非零。各分支的映射如下：

写错误先按 `WriteError.Outcome` 分流（见 7.3），只有 `Rejected` 再按 HTTP 状态码匹配拒绝响应规则；`Unknown` 先走确认流程。下表中的 API 临时错误分类也适用于读取请求，但读取失败不进入写入确认流程。

| 场景 | 返回 |
| --- | --- |
| Build 不存在、已终态、状态无变化 | 零值 + `nil` |
| 写入 `baseBuildRef` 后本轮返回、等待 `Snapshot.status.phase=Active`、`BuildInfo.status.phase=Completed`、RpmRepo 发布收口（`RpmRepo.status.release.phase` 为 `Ready` / `Failed`） | 零值 + `nil`（依赖 PollingSource 周期 resync 复查） |
| 子资源 POST 返回 409 AlreadyExists | BuildResult 按 [5.5](#build-result) 核对完整结果，其他子资源按第 4 节确认；不套用通用 Conflict 规则 |
| `/status` 或其他写入返回 409 Conflict（不含上述 AlreadyExists） | `ReconcileResult{RequeueAfter: 1s}` + `nil`（下轮重新 GET 并按第 5 节重算目标 status，不使用立即重入，避免持续冲突形成热循环） |
| API 临时错误（404、408、429、5xx、网络错误或超时；写入 Unknown 先执行确认流程） | 零值 + 原始错误（BaseController 走 `AddRateLimited`；超过 `--controller-max-retries` 后转慢速指数退避并持续重入） |
| 429 / 503 且响应带 `Retry-After` | 零值 + 携带 RetryAfter 的 `client.WriteError`（框架按该延时重入） |
| API/配置永久错误、非法 `(phase, stage)`、输入或客户端错误 | 不写业务终态或失败条件；记录错误并返回零值 + `controller.NewPermanentError(err)`（框架 Forget 仅清除本次队列退避；后续仍会被 PollingSource 周期 resync 重新入队） |
| 5.2 基线检查失败、构建或发布确定性失败，或 Processing 直接依赖确认缺失，且终态与条件已通过一次 `/status` 写入 | 零值 + `controller.NewPermanentError(err)`（终态即该 key 的终点） |
| 写入结果未知 | 先按 7.3「写入结果未知确认」确认，再按确认结果落到上述对应行返回 |

约定：

- NotFound 按资源与操作语义处理；AlreadyExists 优先于通用 Conflict。API 永久拒绝（400/401/403/422）、配置、输入及客户端错误不得写业务终态或失败条件；静态配置在 2.1 的 initializer 阶段校验失败即停止启动。
- 业务失败只有在终态及条件写入成功（含 Unknown 确认成功）后才返回 PermanentError；否则按写错误分类返回。
- `err != nil` 时不返回非零 `ReconcileResult`，避免框架记录 `invalid-result-with-error`；
- "等待"类分支统一用零值 + `nil`，不用 error 表达正常等待，避免污染错误指标并叠加额外退避；
- 只有需要比轮询周期更快复查时才使用 `RequeueAfter`。


<a id="77-build-删除与派生-api-资源清理"></a>

### 5.7 Build 删除与派生 API 资源清理

删除不依赖 Kubernetes 通用垃圾回收器，也不将 ownerReferences 当作自动级联删除能力。

删除是现有 Build Controller 的独立 reconcile 分支，使用 2.4 的删除轮询源，不新增 Controller 或队列。删除标记优先于业务状态校验。

**生命周期与范围**

- 删除资格在 [apiserver 删除入口](ebs-apiserver.md#build-删除-finalizer) 校验：非终态先中止，发布成功构建仅允许删除同目标最新一版，并保留依赖与并发校验。Controller 只处理已受理的删除标记，不在清理过程中重新判定删除资格。
- apiserver 在 Build 创建时写入 `metadata.finalizers: [ebs.io/build-cleanup]`；dry-run 只返回默认值，不落库。Controller 开始正常编排前必须确认该 finalizer 存在。
- DELETE 只标记 `metadata.deletionTimestamp`；不把 Build 改为 Aborted/Failed，不改原 phase/stage，不清空 finalizers。重复 DELETE 幂等。清理优先于业务终态守卫。
- Build Controller 只清理自己创建的直属资源，顺序见下文。BuildInfo 缺失按该直接子资源已完成处理，不跨级扫描或清理 Job、OldJob、BuildGraph。single 未创建的 RpmRepo 按 NotFound 处理。Project、Config、Script、Runner、基准 Build 及其子资源不在清理范围。
- Build/BuildInfo Controller 不直接调用 Artifact Manager 或移除子对象 finalizer。Job Controller 负责 archive 和 OldJob 数据清理，见 [Job Controller 6.4](controller-manager~job-controller.md#64-oldjob-数据清理)。RpmRepo Controller 按构建作用域清理过程仓和发布仓；Artifact Manager 的普通 DELETE 仍保护 current；RpmRepo Controller 先显式回滚或撤销发布，再清理发布仓。
- 服务端先通过 `metadata.deletionTimestamp=null` 排除删除中的 Build，再选取最新发布基线。RpmRepo Controller 确认 `current` 不再指向待删除构建后即可请求释放准入占用，随后继续清理旧构建的子资源和 finalizer。

**直接子资源归属**

- Snapshot、BuildInfo、RpmRepo 使用同 Project、同 Build 名的确定性名称；Build 名全局不复用是前提。类型化 Client 的 GET 统一校验响应类型、名称、命名空间、UID 和 resourceVersion，清理分支不重复校验；DELETE 使用读取到的 UID/resourceVersion 前置条件。
- Job/OldJob 和 BuildGraph 的归属、分页扫描及清理预算由 [BuildInfo 删除协议](controller-manager~buildinfo-controller.md#buildinfo-删除与-build-删除协作)定义，Build Controller 不重复检查。

**执行顺序**

**发布删除门禁。** 开启发布的非单包 Build 删除时，只要同名 RpmRepo 仍存在，均须等到 `CleanupReady=True` 才能删除任何直接子资源，包括成功终态写入前被中止的情况。由 RpmRepo Controller 按[删除协议](controller-manager~rpmrepo-controller.md#删除收敛与父资源协作)确认发布入口已脱离；RpmRepo 明确不存在时不等待。

1. 同一 Build 的业务与删除调谐使用同一个队列 key。GET 最新 Build，确认 UID、deletionTimestamp 和 cleanup finalizer。NotFound 或 UID 改变结束旧周期；没有自身 finalizer 时不接管其他 finalizer。
2. 停止生产子资源，先检查上述门禁。等待时延迟重入；读取错误保留 finalizer，NotFound 视为对应子资源已不存在。删除分支不补发 CREATE。
3. GET 同名 BuildInfo，尚未删除时确认 `ebs.io/buildinfo-cleanup` 后条件 DELETE，不跨级编排其子资源删除。随后读取并条件 DELETE Snapshot，无需等待 BuildInfo 消失；BuildInfo 已删除中时仍继续处理 Snapshot。BuildInfo finalizer 独立推进 BuildGraph 与 Job/OldJob 两条清理分支，清理不依赖 Snapshot，详见 [BuildInfo 删除协议](controller-manager~buildinfo-controller.md#buildinfo-删除与-build-删除协作)。DELETE 受理不等于清理完成。
4. BuildInfo GET 或 DELETE 返回 NotFound 后，才读取并条件 DELETE RpmRepo，确保其仓库不再被下级任务使用；RpmRepo 的 `ebs.io/rpmrepo-cleanup` finalizer 由其 Controller 排空在途操作、确认 CleanupReady 并完成本构建的仓库清理后移除。各子资源清理方法遵循相同的确认语义：GET/DELETE 返回 NotFound 表示已消失，删除中或 DELETE 受理后等待后续读取确认。Build Controller 不移除子资源 finalizer。
5. 每轮 GET 最新的直接子资源，确认其均不存在后，再 GET Build，以最新 resourceVersion 移除自身 finalizer，保留其他 finalizers 和所有 spec/status 字段。最后一个 finalizer 移除后由 apiserver 物理删除 Build。

**BuildResult 清理。** 通过门禁后，与 BuildInfo、Snapshot 并行清理本轮同名结果，包括终态写入前遗留的对象。核对 controller owner UID 后按结果自身 UID/resourceVersion 条件删除；冲突或响应丢失重新读取，归属不符保留 finalizer 并告警。确认不存在后才视为完成。单包和关闭发布的构建跳过。

仅删除本轮结果。回滚后直接读取上一有效发布的结果，不重算历史、不修改其他版本。

**停止派发与并发边界**

- 不使用跨 Controller 的进程内锁。各 Controller 由 workqueue 串行处理自身同一 key 的业务与删除调谐；不同 Controller 通过 deletionTimestamp、RpmRepo 排空确认和 finalizer 协作。发布扫描只将其他候选入队，不能在当前 key 内推进另一个 RpmRepo。
- Controller 根据父对象状态控制生产。Build Controller 每轮读取直接子资源；BuildInfo Controller 重新完整扫描 Job/OldJob，不复用上轮分页快照。apiserver 保留 BuildGraph 的 owner UID 校验，不在通用创建路径重复读取父对象。
- Artifact Manager 操作须先持久化 RpmRepo 检查点。失败或中止保留检查点，由删除调谐继续排空。
- 子资源创建不持久化请求登记，正常调谐依靠确定性名称、AlreadyExists 身份核验及完整扫描恢复。删除时以当前可见对象为准；请求超时、取消或进程重启不证明服务端已停止处理。接受极端故障下 CREATE 在最终扫描之后落库、导致父对象删除后残留子资源的风险，由运维核对归属后清理。重复扫描可降低风险，但不是跨存储创建屏障，也不承诺零残留。
- 首版要求单 active Controller Manager；apiserver 可多实例，但不负责分布式生产者互斥。外部业务不得绕过 Controller 创建派生资源或直接提交 Artifact Manager 任务。
- Job 归档使用已有的源 archive finalizer、冻结快照和 OldJob 删除标记接力。新 retain 检查父 Build；已登记迁移继续，删除将 retain 升级为 delete。源 Job 消失前归档必须已持久化并对 Search 可见，因此按 Jobs 后 OldJobs 扫描，不形成两边同时不可见的窗口。

**错误与恢复**

- DELETE 返回 404 为成功；409 结束该对象的旧决策，下轮 GET 后重算。Unknown 后 GET：404 或 UID 已变化说明旧对象已消失；同 UID 仍存在时重新核验后重试，不只替换 resourceVersion 重放旧请求。
- 直接子资源读取或删除失败、对象仍删除中或含其它 finalizer、身份冲突，都不移除 Build finalizer。临时错误按 5.6 退避；确定性权限/契约错误记录结构化告警并保留删除对象，后续轮询允许配置修复后继续。下级中止、归档、数据清理由各自 finalizer 阻塞，不由 Build 越级处理。不得到期强制释放 finalizer。
- 移除 finalizer 的 Unknown 按原意图确认：同 UID 且自身 finalizer 已不存在，或 Build 已不存在，视为完成；UID 不同则结束旧对象周期，不修改新对象；其他情况基于最新对象重新调谐。不清空其他 finalizer，不恢复旧业务状态。
- 不新增删除 phase/stage 或业务结果 Condition。删除状态由 deletionTimestamp/finalizers 表达；成功发起子资源删除记录 `ChildDeletionRequested`，完成记录 `BuildCleanupCompleted`，异常由框架记录；正常等待不逐轮打印日志。进度从当前对象重建，不保存内存完成标记。

<a id="八条件与时间"></a>

## 6. 条件与时间

<a id="81-conditions-生命周期"></a>

### 6.1 Conditions 生命周期

`Build.status.conditions` 只记录构建与发布结果，不维护快照、构建信息、RPM 仓库等中间就绪状态；运行中的进度由 `Build.status.phase` / `Build.status.stage` 表达。只允许以下两个 type，结果确定前对应条件不出现，每轮 reconcile 内容变化时才通过 `/status` 写入：

| type             | 含义           | `status="True"` 的写入时机                                     | `status="False"` 的写入时机                                    |
| ---------------- | -------------- | ----------------------------------------------------------- | ------------------------------------------------------------ |
| `BuildSucceed` | 构建与安装依赖是否全部成功 | BuildInfo Completed 后，按 5.4 汇总成功（reason/message 为 BuildSucceeded） | 基线检查失败见 5.2；BuildInfo Completed 后，按 5.4 汇总失败（reason/message 为 BuildFailed）；BuildInfo Failed 时为 BuildPayloadParseFailed；Processing/build 的 BuildInfo NotFound 时为 ChildResourceMissing |
| `PublishSucceed` | 发布是否成功   | 5.5 成功收口，含累计结果确认（本控制器写 `reason/message=PublishSucceeded`） | `RpmRepo.status.release.phase=Failed`（本控制器写 `reason/message=PublishFailed`）；Processing/publish 的 RpmRepo NotFound 时为 ChildResourceMissing；对象存在且 `release.phase` 未到终态时不写 |

各阶段写入规则：

- 等待期间不写条件。基线检查直接进入 Failed 时仅写 BuildSucceed；跳过发布不写 PublishSucceed。
- 条件写入后保留到终态，不复制 RpmRepo.status.conditions。

condition merge helper：

```go
func MergeCondition(
    conditions []metav1.Condition,
    condType string,
    status metav1.ConditionStatus,
    reason, message string,
    observedGeneration int64,
    now metav1.Time,
) ([]metav1.Condition, bool)
```

- 按 `type` 定位并更新 `status`、`reason`、`message`、`observedGeneration`；
- `observedGeneration` 取 `Build.metadata.generation`（apiserver 仅在 spec 变化时递增该值）；
- `message` 使用与 `reason` 相同的固定短语；动态错误详情留在 BuildInfo condition 或日志；
- `now` 由调用方传入，取本轮 Sync 唯一一次 `clock.Now()` 的 UTC 值（见 6.2）；helper 是纯函数，不持有 Clock，也不调用 `time.Now()`；
- 首次插入该 type 时设置 `lastTransitionTime=now`，返回 `changed=true`；
- 已有该 type 且 `status` 变化时设置 `lastTransitionTime=now`；`status` 不变时保留原时间，即使 reason、message 或 observedGeneration 变化也不更新时间；
- 结果按 `type` 排序；
- 所有目标字段无变化时保留原 `lastTransitionTime` 并返回 `changed=false`，即使传入的 now 不同也不产生变化；Controller 在其他 status 字段也无变化时跳过 `/status` 写入。

<a id="82-时间来源"></a>

### 6.2 时间来源

本控制器所有主动时间来源都是构造时注入的 `clock.Clock`：

- `Build.status.startTime` 在进入 Processing 时写入，取本轮 `now`；
- `Build.status.endTime` 在进入终态时写入，取同一次调谐的 `now`；
- 新建 condition 或 condition.status 变化时，`lastTransitionTime` 使用传给 MergeCondition 的同一个 `now`；
- 已有的 `Build.status.startTime` / `endTime` 是 apiserver 中的业务数据，Controller 只读取，不使用本地时间覆盖或重写。

每次 `Sync` 开始时只调用一次 `clock.Now()` 并保存为 `now`，本周期内所有新时间戳复用该值；写入 API 消耗的时间不重新计入本周期，下一次调谐再取新的 `now`。写入 `metav1.Time` 时统一使用 `metav1.NewTime(now.UTC())`，持久化时间一律 UTC。

本控制器不设未就绪超时，见第 8.4 节。

测试必须通过 FakeClock 推进时间，不使用真实 `sleep`，也不依赖真实时钟。

<a id="九并发与一致性"></a>

## 7. 并发与一致性

<a id="91-单键串行与共享状态"></a>

### 7.1 单键串行与共享状态

BaseController 保证同一队列键 `{namespace}/{name}` 在任一时刻只由一个 worker 调和；不同 Build 可以并发。本控制器不维护跨 key 的共享业务状态，队列键之外没有需要加锁的内存结构。

<a id="92-乐观并发"></a>

### 7.2 乐观并发

本节的终态/删除中守卫适用于正常业务状态写入；删除 finalizer 的 metadata 更新使用 5.7 的专用确认条件，不能被该守卫提前跳过。

Build、子控制器与外部中止流程都可能更新同一对象。本控制器必须：

- 每次 Build status 写入前，再 GET 最新 Build，与本轮入口 GET 后用于计算决策的对象比较；依次执行以下检查：
  - NotFound、UID 不同、已处于终态或 `metadata.deletionTimestamp` 非空：放弃本轮写入并结束旧周期，返回零值 + `nil`。
  - 同 UID、仍非终态且未删除，但 `resourceVersion` 改变：放弃旧决策，返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`；下一轮从入口 GET 重新调和，本轮不继续写入或 ensure 子资源。
  - UID 与 resourceVersion 均未变化且守卫通过：基于该对象合并本轮目标 status，保留未涉及的字段，并提交一次 `/status` 写入。
  - GET 失败（除上述 NotFound）：按 5.6 的读取错误分类返回，不发起写入。
- 不得仅将旧目标对象的 resourceVersion 替换成最新值后提交；否则会绕过旧决策应触发的冲突，可能覆盖外部 Aborted。写入前 GET 与实际 PUT 之间仍可能发生并发更新，由 PUT 的 resourceVersion 乐观锁阻止覆盖；
- `/status` 冲突按 5.6 结束本轮并延迟重入，禁止用旧对象重放；
- 普通业务推进只更新 `Build.status`。增量构建在 Pending 阶段另行固化 `Build.spec.packages`；删除路径通过主资源更新移除自身 finalizer，保留其他 metadata、spec/status。两条路径均使用独立的最新对象和 resourceVersion，不复用旧 status 决策。

<a id="93-写入结果未知确认"></a>

### 7.3 写入结果未知确认

所有创建与状态写入失败统一以类型化客户端返回的 `WriteError.Outcome` 为分流依据，不根据 HTTP 状态码、错误文本或是否表现为超时再次推断 Outcome。客户端适配层负责返回写错误三分类，控制器分别处理：

- **NotSent**（请求未发出）：按错误原因决定是否重试，不执行 Unknown 确认。本地输入、对象类型、目标路径或 metadata 等客户端校验错误返回零值 + `controller.NewPermanentError(err)`；临时网络错误或请求超时返回零值 + 原始错误，由框架退避重入。Manager context 已取消时直接返回零值 + `ctx.Err()`，不继续请求或启动后台确认任务。Outcome 只决定写入结果的处理路径，不代表错误一定可重试。
- **Rejected**（收到明确响应）：按 5.6 的 HTTP 状态码规则分类处理，包括明确的 408、429 与 5xx 响应；不执行 Unknown 确认。创建时的 AlreadyExists 沿用规则仍优先于通用 Conflict 重入。
- **Unknown**（客户端无法确认写入结果，例如请求发出后连接中断或响应无法解析）：不得重放原 PUT，也不得用下一阶段重新计算的目标确认上一笔写入；按下述规则确认原写入意图。

**原写入意图与比较范围**

- 每次调用 `UpdateBuildStatus` 前，在本轮 reconcile 内保存独立、不可变的写入意图：Build 的 namespace/name、UID，以及本次需要达到的目标字段和值。
- 目标字段包括目标 `phase` / `stage`，以及本次写入的 `baseBuildRef`、`startTime`、`endTime`、`repo` 和按 type 定位的条件（以 5.2～5.5 的写入清单为准）。比较本次目标字段，不比较整个对象、整个 status 或其他未涉及的条件；不要求 `resourceVersion` 与请求相同。
- 条件比较其所有目标字段，按 type 匹配、不依赖列表顺序；时间按 API 序列化精度比较，不重新调用时钟。`baseBuildRef=nil`（未解析）与 `{}`（已解析但没有基础 Build）必须区分。

**确认与返回**

Unknown 后使用仍有效的 reconcile context GET 最新 Build，只执行一次确认读取，本轮不再发起状态写入或 ensure 子资源：

| GET 结果 | 处理与返回 |
| --- | --- |
| 同一 UID，全部目标字段已达到原写入意图 | 确认成功，结束本轮；返回原阶段成功写入后的结果。正常推进为零值 + `nil`；已确认写入构建/发布失败终态时，沿用 5.6 的业务失败返回，不返回原 Unknown 错误 |
| 同一 UID，但目标字段不一致，且对象仍非终态、未删除 | 不确认成功，也不重放原请求；返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`，下一轮从入口 GET 最新对象，重新检查守卫并计算当前阶段动作 |
| NotFound、UID 不同，或目标不一致但对象已终态/正在删除 | 结束旧周期，返回零值 + `nil`；不得覆盖外部 Aborted 或更新替代对象 |
| GET 失败 | 按读取错误分类返回：临时错误退避、永久错误返回 `controller.NewPermanentError`；不发起补偿写入。context 已取消时不创建脱离 Manager 生命周期的确认任务，交由后续轮询或重启恢复 |

例如 `Pending → Prepared` 已提交但响应丢失，GET 得到 `Prepared` 且本次目标字段一致，即确认该迁移成功并结束本轮；不能再推导 `Processing/build` 作为本次确认目标。

写入意图仅是本轮内存态，不跨周期缓存、不持久化。进程重启后无法确认崩溃前的原意图，也不需要恢复原请求：由 PollingSource 重新入队，GET 持久化对象后按第 5 节正常调和，已终态则结束。

子资源创建沿用相同的写错误分类。Snapshot、RpmRepo、BuildInfo 按第 4 节确认存在性，BuildResult 按 [5.5](#build-result) 确认归属和完整结果。

## 8. 运行边界与恢复

<a id="十二重启与可用性"></a>

### 8.1 重启与可用性

业务进度由 `Build.status`、增量构建的 `Build.spec.packages`、deletionTimestamp/finalizers 与子资源对象恢复。工作队列单键串行仅作进程内调度，不作为清理完成证据，因此：

- 启动时 manager 先运行 PollingSource 并通过 `waitForSync` 后才启动 worker，未完成首次同步前不产生 reconcile；
- 重启首轮扫描将非终态及删除中的 Build 入队，由 worker 数控制并发；删除顺序见 5.7。后续入队遵循 2.3；收敛时间取决于队列积压、API 可用性及子资源进度，不保证在一个 poll 周期内完成。
- 重启会清空框架的快速重试计数与慢速指数退避状态（BaseController 的内存态）；业务状态与终态判定不受影响，但同一 key 的退避会从初始值重新开始，因此重启后可能出现短暂的更密集重试。

崩溃点与重启后的结论：

| 崩溃点 | 重启后行为 |
| --- | --- |
| 崩在 ensure 之间（子资源已创建但未记录） | 首轮 reconcile GET 到已存在对象并沿用，不重复创建（见第 4 节） |
| 崩在 `/status` 写入之前 | 状态未变化，按当前 `Build.status` 重算并写入同一目标状态 |
| 崩在 `/status` 结果未知之后 | 原写入意图随进程丢失；重启后 GET 持久化 Build，按当前 phase/stage 正常调和，已终态则结束；不恢复旧请求、不比较重新生成的目标来确认旧写入 |
| 崩在读取发布结果或创建 BuildResult 前后 | 重新进入 5.5，按持久化状态确认结果；已终态则停止推进 |
| 崩在终态写入之前 | 按当前 phase/stage 重算，写入与未崩溃时相同的终态；观察到终态后不再更新 |

可用性：本轮仅运行单个 active controller-manager 实例，未实现 leader election。普通状态写入使用 resourceVersion 防止覆盖，但删除协调不支持多个活跃控制器；启用删除清理后不得把多副本视为受支持部署，需完成 5.7 的跨实例协调后再扩展。

本控制器不实现自定义 `HealthChecker`：对象是否就绪属于业务状态，不应令进程 `/healthz` 失败；Source 同步与陈旧状态由 manager 的 `/readyz` 负责。

升级与回滚遵循 [公共运行边界](controller-manager.md#9-运行边界升级与回滚)。需要同时核对 Build phase/stage、子资源输入及 finalizer 处理者；删除中对象不能通过移除 finalizer 绕过确认。


<a id="十五运行装配"></a>

### 8.2 运行装配

`build` initializer 已注册，默认随 `--controllers=*` 启用；客户端、时钟与 PollingSource 的装配见第 2 节，验证范围见第 10 节。


<a id="十三前置条件"></a>

### 8.3 前置条件

- Build 校验：apiserver 创建 `single` 或 `specified` Build 时，要求 `Build.spec.packages` 非空且每项（仓库名或 `仓库名/文件名.spec`）的仓库部分均存在于所属 `Project.spec.packageRepos`，允许多个包；`full`、`incremental` 创建时清空 packages。增量 Build 的主资源 Update 仅在 Pending 时允许修改 `spec.packages`，其他 spec 字段保持不变；Build Controller 保证更新值来自本轮 Snapshot，允许空数组。普通用户不能修改该字段；Prepared 后不可再改。`single` 的仓库选择仍按 B.2 的去重名称集执行，`specified` 仍复制全部仓库。
- RpmRepo Controller 负责过程仓和发布。Build Controller 在 5.5 消费 `status.release.phase`，不依赖 `release.contentURL`。

- 配套消费契约：RpmRepo Controller 的轮询与发布候选过滤、入口终态判断排除 Skipped、Ready、Failed；single 不创建 RpmRepo，不生成新过程仓版本或执行正式发布。


<a id="十六假设与限制"></a>

### 8.4 假设与限制

- `Build.metadata.name` 为 uuid，不存在同名重建。
- 配套 API 契约：使用 `RpmRepoReleaseSkipped` 枚举；创建 RpmRepo 时保留成对的 repositoryUID / contentURL，以及显式传入的 `release.phase=Skipped`。Skipped 不要求 release.contentURL，不允许 release.transition；未提供 repository 时保持 nil。创建保留规则与状态校验见 [apiserver 设计](ebs-apiserver.md)。
- `ebs.io/target-arch`、`ebs.io/build-type` 由创建方或 apiserver 补齐，且必须与 spec 一致；`GetLastPublishedBuild` 依赖 `ebs.io/target-arch` 标签 与 `status.phase` / `status.stage` 字段，`PollingSource` 只依赖 `status.phase` 字段，不依赖任何 label。
- 本轮不设未就绪超时。
- 启动入队、单副本和重启恢复的取舍见第 8.1 节；部署身份与授权的范围见第 9.1 节。

## 9. 权限与可观测性

<a id="十一权限与身份"></a>

### 9.1 权限与身份

Build Controller 所需最小权限：

```text
builds:         get, list, update
builds/status:  update
projects:       get
snapshots:      get, create, delete
rpmrepos:       get, create, delete
buildinfos:     get, create, delete
buildresults:   get, create, delete
configs:        get
```

控制器只读 Project；正常流程允许更新 Build.status，并仅在 incremental 的 Pending 阶段更新 Build.spec.packages。删除流程允许移除自身 Build finalizer、按 5.7 删除并确认直属资源；不直接写子资源 status，不访问 Runner，不发送 Build DELETE。

身份侧：复用 Controller Manager 的 mTLS 客户端身份，组件级接口授权尚未实现，认证及部署边界见 [apiserver 设计](ebs-apiserver.md#内部-mtls-认证与授权)；Build Controller 不调用发布后端、不持有发布凭据，发布后端的调用身份由 RpmRepo Controller 负责。


<a id="十可观测性"></a>

### 9.2 可观测性

日志在框架已输出的 `controller=<name> key=<key> duration=<duration> error=<error>` 之外，补充：`uid`、`resourceVersion`、`phase`、`stage`、`reason`、`result`，以及 ensure 与发布结果复制的具体原因。不记录 spec 全量与凭据。

进程内首次 reconcile 成功时输出一条启动打点：`controller=build event=reconciled-after-start key=<ns/name> phase=<phase> stage=<stage>`，用于确认恢复已开始处理；每条进程只输出一次。

指标通过 `pkg/metrics.NewCounter` 注册，命名沿用 job / runner 控制器体例：

```text
build_controller_status_update_conflicts_total
build_controller_status_update_unknown_total
build_controller_ensure_conflicts_total
build_controller_ensure_terminating_total
```

<a id="十四测试计划"></a>

## 10. 测试计划

<a id="141-单元测试"></a>

### 10.1 单元测试

- 删除生命周期：创建即有 finalizer；终态 Build 删除仍入队；正常终态不入队；删除分支先于状态校验，无业务状态覆盖。
- 直接子资源清理：覆盖 single/full、BuildInfo 缺失、Snapshot/RpmRepo 缺失、归属冲突、UID/resourceVersion 变化、其他 finalizer 阻塞及删除失败恢复；BuildInfo 缺失时不调用下级资源接口。
- 删除顺序：按 5.7 验证首次请求删除 BuildInfo 的同轮即可删除 Snapshot；BuildInfo 已删除中或被其他 finalizer 阻塞时，Snapshot 删除失败可独立重试。BuildInfo 消失前不读取或删除 RpmRepo，直接子资源全部消失前保留 Build finalizer。
- 恢复与竞态：重启后重新 GET 直接子资源；DELETE Unknown 分别模拟已落库/未落库，下轮重新 GET；移除 finalizer 的 Unknown 确认原意图；最终 GET 的 resourceVersion 改变时放弃旧决策。在途服务端写入和重启恢复另按 10.3 验收。
- 边界：Build 只清理自己直接创建的资源（含BuildResult）；Job/OldJob 数据清理由下级 Controller 负责，通过 BuildInfo finalizer 体现进度；仓库清理通过 RpmRepo finalizer 体现进度。Build 不直接操作文件，不删除基准构建资源。

- 状态机：Pending → Prepared → Processing/build → Processing/publish → 终态，覆盖各终态分支与等待态；
- 状态机守卫：非法 `(phase, stage)` 组合（如 `Processing` + 空 stage、`Pending` + `publish`）断言不调用 `UpdateBuildStatus`、对象保持原 phase/stage，并返回零值 + `controller.NewPermanentError`；
- 纯函数：`MergeCondition`（首次插入与 status 变化使用传入 now；同值且 now 变化仍返回 `changed=false`；仅 reason/message/observedGeneration 变化返回 `changed=true` 但保留原转换时间；`observedGeneration` 取 `metadata.generation`）、buildType 分支判定；
- 时间来源：断言 `startTime` / `endTime` / 新写入的 `lastTransitionTime` 取自注入的 FakeClock 且为 UTC，同一轮所有新时间戳复用同一次 `now`；断言业务代码及 helper 不调用 `time.Now()`；
- 类型化客户端与 fake：NotFound、AlreadyExists、409 Conflict、resourceVersion 自增、`/status` 保留 spec、写错误三分类（NotSent / Rejected / Unknown）；
- Outcome 分流：对 Create 与 UpdateBuildStatus 分别覆盖 `Rejected` 的 408/429/5xx，断言不触发 Unknown 确认 GET；覆盖 `Unknown` 的连接中断、超时与响应解析失败，断言执行对应确认流程。`NotSent` 不执行确认读取；控制器不得通过错误文本或状态码覆盖客户端给出的 Outcome；
- NotSent 原因分类：覆盖本地输入、对象类型、目标路径和 metadata 校验错误，断言返回 PermanentError；临时网络错误或请求超时返回原始错误供框架退避；Manager context 取消返回 ctx.Err()。所有分支均不执行 Unknown 确认、不写业务终态或失败条件，且返回的 ReconcileResult 为零值；
- 写入结果未知确认：模拟 `Pending → Prepared` 响应丢失后 GET 返回 Prepared，断言按原意图确认成功并结束本轮，不生成 Processing 目标、不 ensure 后续子资源；覆盖正常推进、baseBuildRef（含 nil/空对象区别）、时间序列化精度和失败终态的返回结果；
- 写入前并发校验：入口 GET 后、写入前 GET 时分别模拟 NotFound、UID 改变、外部 Aborted 和删除中对象，断言不调用 UpdateBuildStatus 且返回零值 + `nil`；同 UID 非终态对象仅 resourceVersion 改变时，断言不提交旧目标、返回 `RequeueAfter: 1s`，下一轮重新计算。UID/resourceVersion 均未变化时允许写入并保留无关字段；写入前 GET 后再发生并发更新时，由 PUT Conflict 结束本轮并延迟重入；
- 确认比较与异常：目标字段缺失或不一致时返回 `RequeueAfter: 1s`，下一轮重新 GET 调和；resourceVersion、无关 status 字段或条件顺序变化不影响确认；GET 返回 NotFound、不同 UID、外部 Aborted、删除中对象时不写入；GET 失败或 context 取消时不重放 PUT、不创建后台确认任务；
- 队列结果映射（见 5.6）：逐分支断言返回值形态——Build 不存在、已终态、状态无变化与全部等待类分支（等待 Snapshot Active / BuildInfo Completed / RpmRepo 发布收口）返回零值 + `nil`；409 Conflict 返回 `ReconcileResult{RequeueAfter: 1s}` + `nil`；临时错误（含子资源 POST 返回 404）返回零值 + 原始错误；永久错误返回零值 + `controller.NewPermanentError`；并断言任何 `err != nil` 的分支都不带非零 `ReconcileResult`；
- ensure 幂等：GET 命中直接沿用、创建返回 409 沿用现有对象、创建结果未知先 GET 确认；创建返回 404 断言按临时错误退避（零值 + 原始 `WriteError`）、不写 `Build.status`、不触发确认读取，且输出含 `kind`、`status=404`、`retryable=true` 的 `reason=CreateRejected` 日志；创建返回 400/401/403/422 断言返回 `PermanentError` 且日志 `retryable=false`；
- 阶段读取范围：Prepared 与 Processing/build 的 BuildInfo 存在时不 GET Snapshot/RpmRepo；等待发布或发布失败时不读取结果合并输入。
- BuildResult：覆盖全量重置、兄弟 Spec 独立继承、空增量、跳过、仓库移除及发现失败；单包与关闭发布零访问。
- 区分未解析引用、空引用、具名结果缺失、合法空表、归属异常和读取错误。验证基线失败一次写终态且无子资源；409、响应丢失及重启仅复用完全匹配的结果，超限不写成功。
- 分别在激活后、结果写入后中止，验证不覆盖 Aborted、不公开结果；删除等待 CleanupReady，覆盖回滚响应丢失、连续回滚、撤销首次发布及新版本已激活。
- Snapshot 就绪门禁：非 single 的 Pending 中 Snapshot 未 Active 时不 GET/Create RpmRepo；Active 后才 ensure RpmRepo；single 等待 Snapshot Active 后直接进入 Prepared。Prepared 只 ensure BuildInfo，不再检查前序对象；RpmRepo 没有可用过程仓版本不阻止正常阶段推进；
- RpmRepo 基线种入：非 single 构建在 `baseBuildRef.Name` 非空时断言只读取一次同名历史 RpmRepo、`CreateRpmRepo` 的对象不包含 `spec` 字段，且 `status.repository.repositoryUID` 与 `status.repository.contentURL` 都等于历史值、release 为空，conditions 为空；非 single 的 `baseBuildRef={}` 断言零次历史读取、repository 为 nil；历史对象 NotFound 或存在但 `status.repository` 缺失 / `repositoryUID` 为空 / `contentURL` 为空时断言仍创建 RpmRepo、两个字段都为空，并输出 `reason=BaseRepositoryUnavailable` 日志，且不写 Build 终态、不延迟重入；历史对象读取失败（网络错误、超时、408/429/5xx）断言返回可重试错误、`CreateRpmRepo` 与 `UpdateBuildStatus` 均为 0、Build 保持 Pending 并输出 `reason=BaseRepositoryReadFailed retryable=true`；`401/403/400/422` 与响应身份契约错误断言返回 `PermanentError`、同样不创建且日志 `retryable=false`；已有 RpmRepo（含 `metadata.deletionTimestamp` 非空）断言不读取历史、不覆盖基线字段；创建后重入与进程重启断言不重复查询、不改写这些字段；
- RpmRepo 目标标签：断言 `CreateRpmRepo` 请求的 `metadata.labels` **恰好**为 `{ebs.io/target-arch: <Build.spec.arch>}`（无多余标签），有/无继承基线两条创建路径都一致；非 single 覆盖标签断言，single 不创建该对象；已有 RpmRepo 命中时断言沿用对象且**不补写、不改写**其 labels；
- AlreadyExists 优先级：POST 返回 AlreadyExists 后 GET 命中正常对象，断言沿用并继续阶段，不覆盖 spec、不再次 POST、不直接返回通用 Conflict 重入；GET 命中删除中对象则等待，GET NotFound 则延迟 1s，其他读取错误按分类返回；
- 永久错误与业务失败隔离：覆盖 API 400/401/403/422、非法输入和客户端错误，断言不调用 UpdateBuildStatus、不写失败条件，只记录并返回 PermanentError；对照覆盖 single 结果汇总失败（build 或 install 非 Succeeded）、release.phase=Failed 和 Processing 直接依赖 NotFound，仅确认对应失败原因后才写 Failed，且状态写入失败不得被业务 PermanentError 覆盖；静态配置非法在 initializer 阶段启动失败；
- 删除中子资源：本轮读到 deletionTimestamp 时不调用 Create、不写 Build.status，返回零值 + nil；对象消失后，仅 Pending/Prepared 的创建职责允许 ensure 创建，Processing 记录缺失异常并写 Failed；
- 子对象缺失：Processing/build 的 BuildInfo 或 Processing/publish 的 RpmRepo 返回 NotFound 时，断言输出 ChildResourceMissing 日志，不调用任何 Create/GetProject、不恢复前序依赖；同一次 `/status` 写入 Failed、保留当前 stage、填写 endTime，并写对应条件 False/ChildResourceMissing，保留其他条件。写入成功后返回业务 PermanentError；覆盖 Conflict、Unknown 确认及外部 Aborted 保护，写入失败不得被业务 PermanentError 覆盖。重启后仍按此规则处理，已 Failed 后不再调和；读取超时、权限错误不触发该失败分支；
- single 依赖边界：Pending 等待 Snapshot Active 后进入 Prepared，Prepared 创建 BuildInfo；所有阶段均不查询历史 Build、不填写 baseBuildRef、不 GET/Create RpmRepo。BuildInfo 使用稳定发布入口及 bootstrapRepos，仓库访问失败仅阻止新派发，不阻止已有 Job 回填与收敛。
- `baseBuildRef` 写入即返回：`Build.status.baseBuildRef` 为 nil 时断言本轮只发生一次 `/status` 写入（写 `baseBuildRef`）、不调用 `CreateSnapshot` / `CreateRpmRepo`，且返回零值 + `nil`；下一轮以已写入的 `baseBuildRef` 继续 ensure 子资源；
- 增量种子固化：覆盖连续 specified 基线的失败继承、成功消除、成功后再次失败、同仓库多 spec、仓库级发现失败被后续结果取代，以及在 full/incremental 或空引用处停止。与直接基准 Snapshot 的源码变化取并集，成功包再次变更仍入种子，删除仓库不入集。覆盖基线成环、历史 Build/BuildInfo 缺失或读取失败、无种子的空数组、主资源 PUT Conflict/Unknown、PUT 后崩溃与 Pending 重入。确认本轮种子前不 ensure RpmRepo、不进入 Prepared、不创建 BuildInfo；Prepared 后不再重算；
- Snapshot 创建复制输入：覆盖 Project.defaultRef 为完整分支、标签或其他 refs/... 引用，断言只调用一次 `GetProject`，非 single 的 `CreateSnapshot` 收到的 `spec.defaultRef` 和 N 个 `packageRepos` 均与该返回对象一致；single 只包含 Build.spec.packages 命中的仓库，defaultRef 不变，修改构造出的 Snapshot 不影响 Project；已有 Snapshot（含缺少 defaultRef 的对象）存在时，不调用 `GetProject`、不调用 `CreateSnapshot`、不覆盖 spec；
- single 多包输入：覆盖多个包名及重复包名，断言 Snapshot 仅包含去重后命中的仓库并保持 Project 列表顺序；BuildInfo Completed 后按 5.4 汇总所有目标仓库的 spec 结果；
- Project 读取失败：`GetProject` 返回 NotFound 时断言不调用 `CreateSnapshot`、不写 `Build.status`，且返回零值 + `controller.NewPermanentError`；返回临时错误时断言零值 + 原始错误；
- BuildInfo 创建输入：覆盖所有构建类型、空引导仓及 Prepared 创建阶段重入，断言创建前读取 Project 与 Config/build-target，按 distro/arch 固化 image，并深拷贝 bootstrapRepos、原样复制 buildPayload；覆盖空 buildPayload，确认 Project 后续变更不影响已创建对象；修改创建对象不影响 Project。已有 BuildInfo 不因 Project 配置变化覆盖输入、不为其读取 Project；AlreadyExists 沿用服务端对象及其镜像；已有 BuildInfo 不重新读取 Config/build-target。配置缺失、读取失败、无对应镜像时不创建 BuildInfo，保持 Prepared、不写失败终态；修复后重新调和可继续。读取 Project 失败不调用 CreateBuildInfo、不写 Build.status；创建使用当前 Project 配置；
- 删除中守卫：`deletionTimestamp` 非空时断言转入 5.7，不调用 `UpdateBuildStatus` 或子资源 Create；清理完成前保留 finalizer，完成后仅移除自身 finalizer；
- PollingSource：非终态 fieldSelector 生效、Add/Update/Delete 事件映射正确、List 失败时退避重试且不替换旧快照；
- conditions 生命周期：只写 `BuildSucceed` 与 `PublishSucceed`，未确定时不出现，等待/重试阶段不写条件，`message` 取固定短语。
- BuildInfo 配置失败：`phase=Failed` 时，不论 specResults、buildType、publish，均写 `Build.phase=Failed/stage=build` 与 `BuildSucceed=False/BuildPayloadParseFailed`，不进入 publish、不写 `PublishSucceed`；覆盖状态写入 Conflict/Unknown 与外部 Aborted 竞态。

<a id="142-集成测试"></a>

### 10.2 集成测试

- 发布收口映射（成功）：5.5 成功条件全部满足时，断言同一次 `/status` 写入 `Build.status.phase=Success`、`stage=publish`、`endTime` 非空与 `PublishSucceed=True/PublishSucceeded`；
- 发布收口映射（失败）：`release.phase=Failed` 时，断言同一次 `/status` 写入 `phase=Failed`、`stage=publish`、`endTime` 非空与 `PublishSucceed=False/PublishFailed`，不覆盖已写入的 `BuildSucceed`；
- 等待语义：`RpmRepo.status.release` 缺失或 `release.phase` 为 `Pending` / `Creating` 时断言不写 `Build.status`、返回零值 + `nil`；收口完成后下一轮收敛到同一终态；
- 跳过发布：非 single 的 `spec.publish=false` 断言按构建结果写 `Success` 或 `Failed` / `build` + `endTime` + `BuildSucceed`、不写 `PublishSucceed`、不消费或等待发布结果；BuildInfo 已存在时不 GET RpmRepo；
- `Build.spec.buildType=single` 分支：验证所有阶段不创建或读取 RpmRepo；覆盖目标仓库含多个 spec、统一结果全部 Succeeded、部分 BuildFailed/InstallFailed、空 map、缺失结果，按 5.4 断言 Success/build 或 Failed/build，并写入 endTime 和 BuildSucceed，不写 PublishSucceed。Success/build 重入不再写状态或读取子资源。改变 map 插入顺序不改变结论；Completed 前即使已有部分成功结果也不得提前收口；与 BuildInfo Controller 联调验证结果范围仅限目标仓库，且 Completed 时目标 spec 结果齐全；
- API 交互：`/status` 保留 spec、AlreadyExists 与 Conflict 的处理、`GetLastPublishedBuild` 通过项目级 List 路径限定 Project；
- 崩溃恢复：分别模拟崩在 ensure 之间、崩在 `/status` 之前、崩在 `/status` 结果未知之后、崩在读 RpmRepo 发布收口结果前后、崩在终态写入前，断言重启后收敛到同一终态，且不产生重复子资源；
- 启动打点：断言进程内首次 reconcile 成功时只输出一次 `reconciled-after-start` 日志；
- 可观测性：断言第 9.2 节列出的指标已注册，且 Conflict、Unknown 等场景对应计数递增。

<a id="143-删除协议验收"></a>

### 10.3 删除协议验收

单元测试使用带 UID/resourceVersion 校验的 Fake，主资源更新保留 status，分页查询保留全部候选；不能用始终返回空列表或无条件成功的删除替身证明完整清理。

| 场景 | 验收要求 | 验证层级 |
|------|----------|----------|
| 删除入口状态校验 | 单个/批量 DELETE 及 dry-run 拒绝非终态；最新 Success/publish 在依赖与并发校验通过后允许删除 | apiserver 单元测试 |
| 允许删除的终态 Build、single 缺少 RpmRepo | 同一队列进入删除分支；保留业务状态及其它 finalizer | Controller 单元测试 |
| BuildInfo 存在且持有 cleanup finalizer | 仅发起 BuildInfo DELETE 并等待，不与 BuildInfo Controller 并行编排 Job 删除 | Controller 单元测试 |
| BuildInfo 缺失 | 继续处理 Snapshot/RpmRepo，不跨级访问 Job、OldJob、BuildGraph | Controller 单元测试 |
| 子资源在 GET 后、DELETE 前消失 | BuildInfo、Snapshot、RpmRepo 的 DELETE 404 均按已消失处理，当轮继续后续清理 | Controller 单元测试 |
| 子资源条件删除 | 统一 Client 传递正确资源路径及观察到的 UID/resourceVersion | Client 单元测试 |
| BuildInfo 已不存在但图仍在 | Build 不跨级清理图；该异常残留由运维核对 owner 后处理 | 运维异常场景验收 |
| 子对象仍删除中、其它 finalizer 阻塞 | 保留父 finalizer，等待对象真正消失；不调用 AM 或移除子对象 finalizer | Controller 单元测试 |
| Job 数据清理失败、OldJob 等待源迁移 | Job Controller 重试；Build 保持删除中，恢复后继续收敛 | 跨控制器集成测试 |
| Build 删除时已有 retain 迁移 | 升级为 delete，完成归档后由 OldJob 清理；不重复归档或形成等待环 | etcd/ES 集成测试 |
| Job 尚未归档、ES 故障 | 为删除建立归档意图，ES 恢复前保留源 Job 和父 finalizer | etcd/ES 集成测试 |
| 最终 Build 版本改变、DELETE/移除 finalizer 结果未知 | 放弃旧决策，重新读取；确认条件按 5.7 | Controller 单元测试 |
| Snapshot/BuildInfo/RpmRepo/归档生产者观察到删除 | 停止新操作；本地排空仅在所有生产者退出后完成 | 跨控制器单元测试及 race 检测 |
| 普通 CREATE 在客户端取消后延后落库 | 最终扫描前可见则按归属清理；扫描后才落库可能残留，不承诺阻塞父 finalizer | 可暂停服务端落库的故障注入 |
| 清理期间重启 Controller Manager | 根据删除标记重新扫描，等待持久化 RpmRepo 检查点，不使用旧分页或内存完成标记 | 进程重启集成测试 |
| ES 写入已确认但旧 PIT 尚不可见 | 新建扫描会话并验证 Search 可见性，不能提前释放 | 实际 ES 集成测试 |
| 发布扫描从 A 的 key 选择 B，B 同时进入删除 | 将 B 入队，在 B 自身 key 中重新读取删除状态，不以 A 的状态代替 | 并发故障注入 |
| 重复 DELETE、最后一个 finalizer 移除 | 仅实际删除触发占用释放；dry-run 不落库、不释放占用 | apiserver 集成测试 |

单元测试覆盖直属子资源的删除顺序、等待与确认；Job 批次和仓库检查点由对应 Controller 的测试覆盖。真实 etcd/ES、网络延迟及进程崩溃场景仍需上述集成验收，不以 Fake 测试通过代替；未知写入的保证边界见 5.7。

<a id="三类型化客户端与-fake在-build-controller-内实现"></a>

## 附录 A：类型化客户端与 Fake（在 build controller 内实现）

框架不新增完整类型化 CRUD；由 build controller 包自行实现。

<a id="31-接口定义"></a>

### A.1 接口定义

```go
package build

type Client interface {
    // Project 级资源读取
    // GetProject 读取 Project；用于构造 Snapshot 输入与 BuildInfo 的镜像解析、bootstrapRepos、buildPayload。
    GetProject(ctx context.Context, project string) (*v1.Project, error)
    // GetBuildTargetContent 读取创建 BuildInfo 所需的镜像映射。
    GetBuildTargetContent(ctx context.Context) (*v1.BuildTargetContent, error)
    GetBuild(ctx context.Context, project, name string) (*v1.Build, error)
    // GetLastPublishedBuild 返回最后一个发布成功的 Build。
    // 项目作用域与过滤契约见 A.2。
    GetLastPublishedBuild(ctx context.Context, project, arch string) (*v1.Build, error)
    // incremental 在 Snapshot Active 后读取 baseBuildRef 指向的子资源，计算仓库和 spec 种子。
    UpdateBuild(ctx context.Context, obj *v1.Build) (*v1.Build, error)
    GetSnapshot(ctx context.Context, project, name string) (*v1.Snapshot, error)
    GetRpmRepo(ctx context.Context, project, name string) (*v1.RpmRepo, error)
    GetBuildInfo(ctx context.Context, project, name string) (*v1.BuildInfo, error)
    GetResultSnapshot(ctx context.Context, project, name string) (*v1.Snapshot, error)
    GetBuildResult(ctx context.Context, project, name string, metadataOnly bool) (*v1.BuildResult, error)

    // 子资源创建（create-only）
    CreateSnapshot(ctx context.Context, project string, obj *v1.Snapshot) (*v1.Snapshot, error)
    CreateRpmRepo(ctx context.Context, project string, obj *v1.RpmRepo) (*v1.RpmRepo, error)
    CreateBuildInfo(ctx context.Context, project string, obj *v1.BuildInfo) (*v1.BuildInfo, error)
    CreateBuildResult(ctx context.Context, project string, obj *v1.BuildResult) (*v1.BuildResult, error)

    DeleteSnapshot(ctx context.Context, obj *v1.Snapshot) error
    DeleteRpmRepo(ctx context.Context, obj *v1.RpmRepo) error
    DeleteBuildInfo(ctx context.Context, obj *v1.BuildInfo) error
    DeleteBuildResult(ctx context.Context, obj *v1.BuildResult) error

    // UpdateBuild 同时承担 metadata.finalizers 的乐观锁更新，保留 spec/status；不使用 DeleteCollection。
    // Build 写操作
    // UpdateBuildStatus 走 /status：写 Build.status，apiserver 保留旧 Build.spec
    UpdateBuildStatus(ctx context.Context, obj *v1.Build) (*v1.Build, error)
}
```

<a id="32-路径约定"></a>

### A.2 路径约定

删除分支复用已有的 `GetBuildInfo`、`GetSnapshot`、`GetRpmRepo` 和 `GetBuildResult`，仅增加条件删除直接子资源的方法；DELETE 携带所观察的 UID/resourceVersion。Build Controller 不提供 Job、OldJob、BuildGraph 的清理接口。

- Project：`GET /apis/ebs/v1/projects/{project}`（Project 为集群级资源，namespace 段为空；共享 client 的 `Get` 对 `projects` 要求空 namespace）；
- 最后一个发布成功的 Build：`GET /apis/ebs/v1/projects/{project}/builds?labelSelector=ebs.io/target-arch={arch}&fieldSelector=status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null&limit=1`（apiserver 默认降序，路径即项目作用域）；
  - `arch` 取 `Build.spec.arch`，`{project}` 取 `Build.metadata.namespace`；
  - 通过共享 client 的项目级 List 发起，由路径把查询限定在该 Project 内；否则 `limit=1` 会取到其他 Project 的最新 Build，导致 base 误判。
- 子资源单对象：`GET /apis/ebs/v1/projects/{project}/{resource}/{name}`；
- 子资源创建：`POST /apis/ebs/v1/projects/{project}/{resource}`；
- Build status：`PUT /apis/ebs/v1/projects/{project}/builds/{name}/status`。
- 增量种子：`PUT /apis/ebs/v1/projects/{project}/builds/{name}` 仅更新 Pending Build 的 `spec.packages`；以 resourceVersion 乐观锁保护，进入 Prepared 后冻结。

HTTP 实现复用共享 client 的 `Get` / `ListProjectPage` / `Create` / `Update` / `UpdateStatus` 等能力；写请求使用对象 `metadata.resourceVersion` 触发乐观锁。

<a id="33-fake"></a>

### A.3 Fake

包内 Fake 实现上述客户端边界，支持身份/版本冲突、异常成功响应、写入已持久化但响应丢失、确认读取失败与完整分页。仅测试使用，不形成生产接口层。资源特有的断言及故障注入场景统一见测试计划。

<a id="四对象样例与字段来源"></a>

## 附录 B：对象样例与字段来源

`Snapshot`、`RpmRepo`、`BuildInfo` 通过同名的 `metadata.name` 与 Build 关联。

<a id="41-build"></a>

### B.1 Build

初始对象：

```yaml
apiVersion: ebs/v1
kind: Build
metadata:
  name: uuid
  namespace: ${project.metadata.name}
  labels:
    ebs.io/target-arch: aarch64
    ebs.io/build-type: full
spec:
  buildType: full
  publish: true
  arch: aarch64
status:
  phase: Pending
```

Build 的 `spec.arch` 指定本次构建架构，发行版统一从所属 Project 的不可变字段 `spec.distro` 读取，不在 Build 中保存。历史基准、RpmRepo 目标标签和发布范围使用 Project + Arch，不使用 distro 分区。各阶段与终态的 status 写入清单以第 5 节为准。

字段来源：

| 字段                                                                                                     | 来源/写入方           | 说明                                             |
| ------------------------------------------------------------------------------------------------------ | ---------------- | ---------------------------------------------- |
| `Build.metadata.name` / `Build.metadata.namespace`                                                     | 用户提交 / API 路径    | uuid，不复用同名                                     |
| `Build.metadata.labels`                                                                                | 用户或调用方           | 创建 Build 时写入                               |
| `Build.spec.buildType`                                                                                 | 用户提交             | Controller 只读；允许值 `full` / `incremental` / `specified` / `single`，控制器只对 `single` 特判，其余取值（含未枚举值）一律按非 single 处理 |
| `Build.spec.packages` | 用户提交（single/specified）或 Build Controller（incremental） | full 为空；incremental 创建时为空，当前 Snapshot Active 后由本控制器写入仓库名或 `仓库名/文件名.spec`，作为 BuildInfo 依赖扩散的种子；不是最终构建集 |
| `Build.spec.arch` | 用户提交 | 创建后不可修改 |
| `Build.spec.publish` | 用户提交，apiserver 默认填充 | 仅非 single，省略时默认 `true`，创建后不可修改；发布输入规则见数据模型 BuildSpec |
| `Build.status.phase` / `Build.status.stage` | Build Controller | 状态迁移见第 3 节，发布确认见 5.5 |
| `Build.status.startTime` / `Build.status.endTime` / `Build.status.baseBuildRef` | Build Controller | 进入 Processing 时写 `startTime`，进入终态时写 `endTime`；`baseBuildRef` 仅非 single 在 Pending 阶段写入，`nil` 表示未解析，`{}` 表示无上一个发布成功的 Build |
| `BuildSucceed` / `PublishSucceed`（`Build.status.conditions`） | Build Controller | 条件与原因见 6.1 |

<a id="42-snapshot"></a>

### B.2 Snapshot

**完整引用覆盖**：创建 single 的 Snapshot 时，将 Build 的 `ebs.io/git-ref` 写入唯一目标仓库的 `Snapshot.spec.packageRepos[].ref`，同时清空该条目的 `commitID`；输入边界见[数据模型](data-models.md#单包构建的-git-ref-覆盖)。Build 保留 annotation，Snapshot 只保存覆盖后的仓库输入。已有 Snapshot 不覆盖。Snapshot Controller 按普通包级引用解析并固定 commit，BuildInfo 仅消费解析结果。

创建 Snapshot 时，对所选仓库中为空的 URL，使用同一次 Project GET 的 `spec.packageURLTemplate` 替换 `{name}`，包名按 URL 路径段编码；显式 URL 保持不变。Project 不回写展开结果，已有 Snapshot 不随模板更新。

仓库选择规则：`Build.spec.buildType=single` 时，以 `Build.spec.packages` 中提取并去重的仓库名匹配 `Project.spec.packageRepos[].name`，只复制匹配条目，保持 Project 列表中的相对顺序；不补入其他仓库，也不为未找到的名称伪造 PackageRepo。所选条目完整 DeepCopy，包括 name、URL、ref 和 commitID，再应用上述引用覆盖，不改变 Project。其他 buildType 复制完整仓库列表。Snapshot.spec.defaultRef 始终从同一次 Project GET 复制；未指定覆盖时，包 ref 为空仍保持为空。创建阶段使用上述选择规则；已存在对象不重新筛选或覆盖。

正常 single 输入应满足第 8.3 节前置校验；若创建 Build 后 Project 变化导致目标缺失，只复制实际命中的条目，缺失目标沿用 Snapshot Controller 的整体 condition 处理规则，不替换成全量仓库。

Snapshot Controller 按 PackageRepo 的提交选择规则解析并写入 status。Build Controller 只等待 Active。Project 读取与错误处理见第 4 节。

```yaml
apiVersion: ebs/v1
kind: Snapshot
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
spec:
  defaultRef: refs/heads/master    # 复制同一 Project 的 spec.defaultRef
  packageRepos:   # single 仅复制 Build.spec.packages 命中的仓库；其他类型复制全量
    - name: gcc
      url: https://example.com/src-openeuler/gcc.git
      ref: refs/heads/master
status:
  phase: Pending
```

字段来源：

| 字段                                     | 来源/写入方              | 说明                                            |
| -------------------------------------- | ------------------- | --------------------------------------------- |
| `Snapshot.metadata.name` / `namespace` | Build Controller    | 与 `Build.metadata.name` 同名，namespace 来自 Build |
| `Snapshot.spec.defaultRef`             | Build Controller    | 创建时复制 `Project.spec.defaultRef`；与 packageRepos 来自同一次 Project GET；已有 Snapshot 不覆盖 |
| `Snapshot.spec.packageRepos`           | Build Controller    | 创建时 single 按 `Build.spec.packages` 筛选并复制；其他类型复制全部 `Project.spec.packageRepos`；已存在对象不覆盖 |
| `Snapshot.status.packageRepoStatuses`  | Snapshot Controller | 按 `Snapshot.spec.packageRepos` 逐项解析写入 |
| `Snapshot.status.phase`                | Snapshot Controller | Pending → Processing → Active                              |

<a id="43-rpmrepo"></a>

### B.3 RpmRepo

RpmRepo 的版本推进与发布收口语义以 RpmRepo Controller 为准，RpmRepo 没有对象终态；Build Controller 只消费下表字段，并仅在创建时按下表写初始 status 与目标标签。`RpmRepoStatus` 的结构（`repository` / `release` / `conditions`）与 `docs/zh/design/data-models.md` 一致。

骨架形态（仅非 single，Pending 阶段在 Snapshot Active 后 ensure）：

```yaml
apiVersion: ebs/v1
kind: RpmRepo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
  labels:
    ebs.io/target-arch: ${build.spec.arch}
status:
  repository:
    repositoryUID: DB3A8CE2-00CD-4C89-9C20-ADA417C83155
    contentURL: https://artifact-manager/repositories/{project}/builds/{buildName}/DB3A8CE2-00CD-4C89-9C20-ADA417C83155
    # 上一个发布成功 Build 同名 RpmRepo 的 status.repository.repositoryUID / contentURL；无历史发布时都省略
  release: null             # 创建时尚未进入发布阶段
  conditions: []
```

**基线初始化**

- 生效范围：仅非 single 构建创建 RpmRepo。初始 release 为 nil；若 publish=false，RpmRepo Controller 在完成过程仓处理后写入 Skipped。single 的 RPM 仓库来源见 [BuildInfo 单包构建](controller-manager~buildinfo-controller.md#723-单包构建single)。
- 只在 ensure 按确定性名称 GET 未命中、准备创建时读取一次历史对象，因此在创建那一刻固化一次：`Build.status.baseBuildRef.Name` 为空（`baseBuildRef={}`，即没有上一个发布成功的 Build）时不读取、不写入；已存在的 RpmRepo（含 `metadata.deletionTimestamp` 非空的对象）一律沿用，不重读、不覆盖，后续轮次也不再改写该字段。
- 取值来源是历史 Build 同名 RpmRepo 的 `status.repository.repositoryUID` 与 `status.repository.contentURL`，即过程仓的不可变版本标识与地址（形如 `https://artifact-manager/repositories/{project}/builds/{buildName}/{repositoryUID}`）；它们不是 `status.release.*`（正式发布信息）。两个字段都非空即可继承：种入后本轮过程仓的当前版本初期即继承版本，尚未产生本轮自己的版本。
- 只有在「确定没有可继承基线」时降级：历史对象 NotFound，或历史对象存在但 `status.repository` 缺失 / `repositoryUID` 为空 / `contentURL` 为空。此时降级为不带基线的创建（两个字段都不写入，避免版本 UID 与地址不匹配），输出结构化日志 `controller=build key=<ns/name> kind=RpmRepo name=<name> reason=BaseRepositoryUnavailable base_build=<name> error=<error>`，本轮继续正常推进，不写 Build 终态、不 requeue。
- 历史对象读取失败（网络错误、超时、408/429/5xx）不降级：本轮不创建 RpmRepo、不写 `Build.status`，把 `classifyReadError` 的分类结果返回给框架——临时错误走退避重试（依赖 10s 轮询复查，下一次读取成功后正常创建与推进），并输出结构化日志 `controller=build key=<ns/name> kind=RpmRepo name=<name> reason=BaseRepositoryReadFailed base_build=<name> retryable=<bool> error=<error>`；`401/403/400/422` 与响应身份契约错误按 `controller.NewPermanentError` 返回（同一日志 `retryable=false`）；Manager context 取消返回 `ctx.Err()`，同样不创建、不写 status。
- 创建请求携带成对的 `repositoryUID` / `contentURL`；不初始化 release、transition、sourceJobNames 或 conditions；无可继承基线时 repository 保持 nil。已有对象不补写或覆盖初始状态。
- 创建时同时写入目标标签 `ebs.io/target-arch`（值取 `Build.spec.arch`），使 RpmRepo 可按构建目标查询与归组；标签只在创建请求中携带一次，已存在的同名 RpmRepo 不补写、不修改其 metadata。

字段来源：

| 字段                                    | 来源/写入方             | 说明                                             |
| ------------------------------------- | ------------------ | ---------------------------------------------- |
| `RpmRepo.metadata.name` / `namespace` | Build Controller | 与 `Build.metadata.name` 同名，namespace 来自 Build |
| `RpmRepo.metadata.labels` | Build Controller（创建时写入） | 写入 `ebs.io/target-arch`，值取 `Build.spec.arch` ；仅创建时写入一次，已有对象不补写、不改写 |
| `RpmRepo.status.repository.repositoryUID` | Build Controller（创建时种入） | 创建时复制历史过程仓的不可变版本 UID 作为本轮过程仓的当前版本；已有对象不覆盖；随后由 RpmRepo Controller 推进版本 |
| `RpmRepo.status.repository.contentURL` | Build Controller（创建时种入） | 与 `repositoryUID` 同源同时种入，复制历史过程仓的不可变地址；已有对象不覆盖；随后由 RpmRepo Controller 推进版本 |
| `RpmRepo.status.release.phase` | RpmRepo Controller | publish=false 时在过程仓处理结束后写 Skipped，其余按 Ready / Failed 消费发布结果 |

single 不创建 RpmRepo，Build 等待 BuildInfo Completed 后按 5.4 汇总构建结果并直接结束，不进入发布阶段。

<a id="44-buildinfo"></a>

### B.4 BuildInfo

Build Controller 创建 BuildInfo 时，按 5.3 解析并固化 `spec.image`，读取所属 Project 并深拷贝 `Project.spec.bootstrapRepos` 到 `BuildInfo.spec.bootstrapRepos`，同时复制 `Project.spec.buildPayload`；不写 `status.specResults`，由独立 BuildInfo Controller 填充并推进。仅在 Prepared 阶段 BuildInfo NotFound、即将创建时读取 Project，已有 BuildInfo 不重新读取 Project，也不覆盖这些输入（包括已有空值）；Project 后续变更不影响已创建 BuildInfo。Project 未配置 bootstrapRepos 或 buildPayload 时保留为空。Project NotFound 返回 PermanentError，其他读取错误按 5.6 分类，不发送创建请求或写 Build.status。

single 的 BuildInfo 只包含选中 spec 的解析结果和准备失败记录，不包含其他仓库或依赖仓库的 spec；`Build.spec.packages` 可以指定多个目标仓库，每个仓库也可以包含多个 spec，不能假设 specResults 只有一个条目。BuildInfo Controller 保证进入 Completed 时所有选中的 spec 结果齐全，不得只记录已成功的部分 spec 就宣布完成。Build Controller 在 Completed 后按 5.4 的统一规则汇总结果。

**single 的执行契约**：Pending 按 B.2 完成源码准备并进入 Prepared，Prepared 创建 BuildInfo。BuildInfo 使用稳定 release 入口与已固化的 bootstrapRepos 下发 Job，尚未发布时只使用 bootstrapRepos；具体确认与错误处理见 [BuildInfo 单包构建](controller-manager~buildinfo-controller.md#723-单包构建single)。single 不查询当前或历史 RpmRepo，不依赖过程仓物化或正式发布完成；产物仍通过 Runner / Artifact Manager 上传与保存。

历史过程仓基线仅用于非 single，由 Build Controller 按 B.3 在创建 RpmRepo 时一次固化。single 不依赖该基线。

状态推进见第 3 节；非法阶段组合由 5.1 的入口守卫处理。

```yaml
apiVersion: ebs/v1
kind: BuildInfo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
spec:
  buildPayload: ${project.spec.buildPayload}
  bootstrapRepos:
    - name: everything
      url: https://example.com/repo/everything
status:
  phase: Pending
```

字段来源：

| 字段                                                                                       | 来源/写入方               | 说明                                   |
| ---------------------------------------------------------------------------------------- | -------------------- | ------------------------------------ |
| `BuildInfo.metadata.name` / `namespace` | Build Controller | 与 `Build.metadata.name` 同名，namespace 来自 Build |
| `BuildInfo.spec.buildPayload` | Build Controller | 创建时从 Project.spec.buildPayload 原样复制；已有对象不覆盖，不跟随 Project 变更 |
| `BuildInfo.spec.bootstrapRepos` | Build Controller | 创建时从 Project.spec.bootstrapRepos 深拷贝，已有对象不覆盖 |
| `BuildInfo.status.phase` / `BuildInfo.status.specResults` / `BuildInfo.status.conditions` | BuildInfo Controller | Pending → Processing → Completed，并回写各包状态          |
