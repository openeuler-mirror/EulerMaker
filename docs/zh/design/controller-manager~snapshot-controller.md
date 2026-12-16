# Snapshot Controller 设计

中文 | [English](../../en/design/controller-manager~snapshot-controller.md)

## 1. 定位、目标与非目标 <a id="一定位与范围"></a>

源码清单解析与分阶段持久化见本文[多源码解析](#55-多源码解析)。完整成功由公共 SourcesReady() 方法从已保存的解析结果推导，主包 commit 固定后继续处理清单及关联源。

Snapshot Controller 是 `controller-manager` 中负责将 `Snapshot` 资源沿 `Pending → Processing → Active` 单向推进的控制器，完成 commit 解析。它是构建流程的前置环节，与 Build Controller、BuildInfo Controller 协同工作。

职责：

- 识别 `status.phase ∈ {Pending, Processing}` 的 Snapshot 资源；
- 调用 git-server API 解析 `PackageRepo` 的 commit；
- 推进 Snapshot 状态：`Pending → Processing → Active`；
- 将包级解析失败写入对应的 `status.packageRepoStatuses[package].error`，整体级异常写入 `status.conditions`；
- 保证状态更新幂等，并在并发更新时以 apiserver 中的最新对象为准；
- 暴露必要的结构化日志和指标。

Snapshot 的创建及 spec 固化由 Build Controller 完成；Snapshot Controller 只更新其 status。`PackageRepo.ref` 由 apiserver 执行权威准入校验，git-server 客户端执行安全复核并返回分类错误。首版采用单副本部署。

## 2. 依赖与组件边界 <a id="二依赖与组件边界"></a>

Snapshot Controller 运行在现有 `controller-manager` 框架内，实现目录为：

```text
backend/controller-manager/pkg/controllers/snapshot/
  controller.go       # 初始化、事件注册与失败 Tracker 清理
  reconcile.go        # 入口守卫、阶段推进、条件合并、状态写入与确认
  resolve.go          # 单次状态检查、异步同步提交及解析（固定 worker pool + 轮转派发 + budgetCtx）
  sources.go          # 固定提交下读取清单与关联来源解析
  tracker.go          # 包级失败预算与 UID 生命周期
  client.go           # 最小 API Client 及响应校验
  metrics.go
```

依赖关系如下：

```text
Snapshot PollingSource ---> Snapshot Controller queue ---> Snapshot GET/PUT
                                       |
Build --------------------------------> 构建类型与目标包范围判定
                                       |
git-server HTTP API -------> Commit 解析
```

**字段所有权**：

Build Controller 创建 single Snapshot 时，只复制 Build.spec.packages 指定且在 Project 中命中的仓库；其他类型复制全量仓库。Snapshot Controller 保留现有目标集合筛选与缺失目标处理，不回查 Project 补入仓库，也不要求 single Snapshot 包含工程全量 packageRepos。
输入字段和写入范围统一见第 2.1 节。

apiserver 在创建和更新 Project、Snapshot 时保证 `spec.packageRepos[].name` 非空且唯一。因此，Snapshot Controller 将名称非空和唯一视为输入不变量，不重复执行这两项校验。

Snapshot 不支持 watch，应使用 `PollingSourceFactory` 创建 Source。事件处理器必须在 `Manager.Run` 之前注册；控制器启动后不得再注册 handler。Manager 完成全部 Source 的首次同步后才启动 worker。PollingSource 仅负责通过 List 差异发现事件并将键加入队列，不向 Snapshot Controller 提供对象缓存读取接口；`Sync` 必须通过 API GET 获取最新 Snapshot，不能把事件携带的对象或 PollingSource 内部快照作为调和依据。

Initializer 保存 Factory 返回的 `source.Source`、共享 API 客户端及服务配置提供者：

需要解析仓库时，由服务配置提供者读取本轮配置，使用 `gitServer.internalURL` 取得固定地址的 `GitServerClient`，供本轮所有包任务共享。配置读取不属于包级同步尝试；失败分类和客户端缓存边界见 [服务配置消费规则](data-models~config.md#45-controller-manager-消费与更新边界)。提供者使用公共 API 客户端读取 Config，不扩充下面的 Snapshot 专用接口。

`clock.Clock` 使用 `k8s.io/utils/clock`。生产 initializer 注入 `clock.RealClock{}`，单元测试注入 `clocktesting.FakeClock`；业务代码不得直接调用 `time.Now()`、`time.Since()` 或 `time.Until()`。

### 2.1 字段所有权 <a id="三字段所有权"></a>

多个组件会更新 Snapshot，必须以字段所有权限制写冲突。

| 组件 | 拥有的 Snapshot 字段 |
|------|---------------------|
| Build Controller | 创建 Snapshot，写 `metadata`、`spec.packageRepos`（从 Project 继承） |
| Snapshot Controller | 写 `status.packageRepoStatuses`、`status.phase`、`status.conditions` |
| 其他组件 | 不写 Snapshot |

**禁止修改的字段**：
- `metadata.name`、`metadata.namespace`（创建后不可变）
- `metadata.labels`、`metadata.annotations`（由创建方管理）
- `spec.packageRepos`（由 Build Controller 创建 Snapshot 时固化，Snapshot Controller **只读不修改**）

**终态定义**：
```text
Active
```

Snapshot Controller 自身把 `Active` 视为终态：观察到该 phase 后不再更新其 status；PollingSource 的服务端过滤不再返回该对象，Worker 重读到 `Active` 时也直接结束。

## 3. 事件与本地索引 <a id="四事件与本地索引"></a>

### 3.1 队列键 <a id="41-队列键"></a>

工作队列键统一为：
```text
{namespace}/{name}
```

UID 不编码在字符串键中。`Sync` 通过 API Get 获取最新对象，并在写入前再次确认 UID 和 `resourceVersion`，防止同名 Snapshot 删除重建后旧周期更新新对象。

### 3.2 Snapshot 事件（PollingSource） <a id="42-snapshot-事件pollingsource"></a>

- `Add`：对服务端过滤后、未设置 `metadata.deletionTimestamp` 的 Snapshot 入队；`Active` 不在 List 结果中。
- `Update`：不比较新旧 `resourceVersion`；对服务端过滤后、未删除的对象入队。PollingSource 每轮扫描都会产生 Update，同一 resourceVersion 的 Update 也必须入队，作为丢事件、慢速重试和外部依赖恢复后的 resync 兜底；工作队列负责合并同一 key。Worker GET 最新对象后仍检查 phase 和删除时间。
- `Delete`：按事件对象 UID 清理 Tracker，不入队、不删除 API 对象。Add/Update 收到带 deletionTimestamp 的对象时同样清理；旧 UID 的迟到事件不得影响同名新对象。

事件处理器只做类型检查和入队，不调用外部 API，不执行状态机。

**查询优化**：ebs-apiserver 已支持 Snapshot 的 `status.phase` fieldSelector（支持 `=`、`==`、`!=` 操作符），使用 `status.phase!=Active` 在服务端过滤，并以 `includeFields=metadata` 只获取入队所需字段。缺少或异常 phase 的对象可能通过过滤，但会在 Worker GET 后被跳过：

```go
// 推荐：在 Initializer 中使用 PollingSourceFactory 创建带 fieldSelector 的 PollingSource
snapshots, err := init.Dependencies.PollingFactory.ForResource(
    snapshotsGVR,
    30*time.Second,
    metav1.ListOptions{FieldSelector: "status.phase!=Active"},
)
if err != nil {
    return nil, false, err
}
```

### 3.3 周期性重同步 <a id="43-周期性重同步"></a>

PollingSource 默认每 10s 轮询一次，作为丢事件和进程重启后的恢复兜底。延迟重入计划无需持久化；同步等待的判定与重新入队规则统一见 5.2 和第 6.5 节。

### 3.4 跨轮失败计数 <a id="44-跨轮失败计数"></a>

控制器维护并发安全的跨轮失败计数 map：

```go
type failureTracker struct {
    mu             sync.Mutex
    counts         map[failureKey]int       // failureKey = Snapshot UID + 包名
    uidByObjectKey map[string]types.UID      // objectKey = namespace/name
    cursors        map[types.UID]int         // 已观察 UID 的下一派发索引
}
```

- 计数仅存在于进程内，控制器重启清零、重新给予预算；
- Snapshot GET 成功后调用 `Observe(objectKey, uid)`；首次观察记录映射，UID 与已有映射不同时清除旧 UID 的全部计数并替换映射；
- Snapshot GET 404 时调用 `ClearObjectKey(objectKey)`，清除该键记录的 UID、该 UID 的全部计数；
- Snapshot 删除事件、GET 得到删除中或 `Active` Snapshot、父 Build 删除中时，清除该 Snapshot UID 的计数、游标和 objectKey 映射；不再处理的 Snapshot 也执行相同清理；
- 计数和游标只允许更新已观察的 UID。清理后迟到的解析或写入确认结果不得恢复旧状态；同名新对象使用新 UID 独立记录；
- GET 得到已有成功状态或不可重试 error 时，该状态已经由 apiserver 确认，可立即清除对应包的遗留计数；
- 本轮新产生 Resolved、Waiting 或终态 Skipped（包括确定性失败和 `RetryExhausted`）时，将清理动作作为候选变更；只有 status 写入成功或 WriteUnknown 确认写入意图已实现后才提交；如果 status 无变化，则在返回预先计算的 `postWriteResult/postWriteErr` 前直接提交；
- 未达到上限的非确定性 Failed 仅在 status 写入成功或 WriteUnknown 确认后增加计数；达到上限并成功持久化 `RetryExhausted` 后清除该包计数。Conflict、写入失败或确认未实现时丢弃候选增量和清理动作；
- Snapshot 成功推进 Active 后清除该 UID 的全部计数、游标和 objectKey 映射；写入返回 404 或 WriteUnknown 确认发现对象不存在、UID 已替换时，清理旧周期的 Tracker；
- 对本轮非确定性失败计算 `nextCount = currentCount + 1`。当 `nextCount >= failureRetryLimit` 时，本轮直接写入不可重试的 `PackageRepoStatus.error`（code=`RetryExhausted`）并跳过；否则写入可重试 error。默认 `failureRetryLimit=5` 表示第 1～4 次已确认失败仍可重试，第 5 次已确认失败转为 `RetryExhausted`；
- 只有实际调用返回的可重试错误才产生 Failed，同一包每轮至多增加一次计数（包括客户端内部重试）。Deferred 表示本轮未完成检查，不增加也不清零计数，并保留已有包级状态；不能把尚未派发、同步进行中或单轮预算耗尽计作包级失败。
- 锁内不得执行 API 请求或队列阻塞操作。

## 4. 状态判定 <a id="五状态判定"></a>

### 4.1 可处理 Snapshot <a id="51-可处理-snapshot"></a>

Snapshot 同时满足下列条件才进入处理流程：

```text
status.phase ∈ {Pending, Processing}
metadata.deletionTimestamp == nil
```

`Active` Snapshot 不处理；正在删除的 Snapshot 不产生新的状态写入。

### 4.2 关键设计决策 <a id="52-关键设计决策"></a>

| 决策编号 | 决策 | 选择 | 理由 |
|----------|------|------|------|
| DR-1 | `Processing` 状态不回退 | **不回退，保持 Processing，继续填充** | reconcile 取到 phase=Processing（异常重入）时不回退 Pending：回退会丢失"已在填充中"语义，保持 Processing 更符合"进行中"语义，避免抖动 |
| DR-2 | git-server 同步与 commit 获取 | **所有完整 ref 查状态后按需异步同步或解析** | 统一解析路径；客户端协议见附录 A，解析状态迁移见 5.2 |
| DR-3 | 本地镜像同步完成判定 | **baseline 时间戳比较** | 不依赖某次同步请求的操作 ID；判定契约见附录 A CheckSynced |
| DR-4 | 失败原因记录位置 | **包级 error 与整体 condition 分离** | 避免将不受控包名编码为 condition type；字段约束见 5.4 |
| DR-5 | 部分失败处理 | **允许部分成功** | 已完成包不重复解析，完成判定见 5.3 |
| DR-6 | 失败分类与重试预算 | **确定性失败跳过，非确定性失败跨轮重试，超限跳过** | 计数边界及提交、清理规则统一见 3.4；错误码见 5.4 |
| DR-7 | Snapshot 命名 | `<build-name>` | 与所属 Build 同名，通过 `metadata.name` 直接定位 Snapshot 与反查父 Build，无需 label 关联；由 Build Controller 创建时确定 |
| DR-9 | commit 冲突（同 repo 不同包） | **跳过并记录包级错误，不覆盖已接受结果** | 冲突比较与合并顺序见 5.2.1，错误码见 5.4 |
| DR-10 | git-server 客户端 | **Controller 仅依赖业务方法** | HTTP、重试和缓存封装在 pkg/clients/gitserver；接口与缓存约束见附录 A |
| DR-11 | CheckSynced 返回值 | **返回同步判定及 clone URL** | Controller 不解释底层 HTTP；完整返回值与错误契约见附录 A |
| DR-13 | 并发解析 | **固定 worker pool + 总预算** | 限制并发及单轮耗时；派发、取消和合并规则见 5.2.1，配置默认值见 7.1 |
| DR-14 | 单包检查与异步同步 | **每包每轮调用一次 `CheckSynced`；未就绪则发布一次 Sync 并立即返回 Waiting** | 不在 worker 内 sleep 或轮询同步结果；客户端内部 HTTP 重试不增加 Controller 方法调用次数，跨轮由工作队列重新检查 |
| DR-15 | 指定包构建 | **single 解析指定目标；其他类型解析全部仓库** | 目标筛选、缺失包处理及完成判定统一见 5.3 |
| DR-16 | 父 Build 生命周期 | **父 Build 必然存在** | Build 持久化后才创建 Snapshot，且 Snapshot 存续期间不删除父 Build；读取异常处理见 5.3 和 6.4.1 |

### 4.3 幂等性 <a id="53-幂等性"></a>

| 场景 | 幂等保证 |
|------|----------|
| 重复处理同一 Snapshot | 已完整就绪或存在不可重试 error 的包不重复解析；其他包从已持久化检查点继续 |
| 部分 repo 解析失败 | 保留主包、清单及已固定关联源；确定性失败或重试超限写入不可重试 error；未超限失败只重试未完成项 |
| 控制器重启 | 从 `Pending` / `Processing` 状态恢复（HandlerFuncs 放行两者），继续未完成工作；`Processing` 为异常重入，保持不回退（DR-1） |

## 5. Reconcile 流程 <a id="六reconcile-流程"></a>

### 5.1 状态机 <a id="61-状态机"></a>

`Snapshot.status.phase` 取值：`Pending` / `Processing` / `Active`。推进路径 `Pending → Processing → Active` 单向，**禁止回退**（`Active → 任何`、`Processing → Pending` 均非法）；`Processing → Processing` 为异常重入，保持继续填充（DR-1）。**不设 `Failed` 终态**——包级失败经 `PackageRepoStatus.error` 表达，整体级失败经 conditions 表达；确定性失败与重试超限的包被跳过后 Snapshot 仍推进 `Active`（DR-6）。

```
Build Controller 在 Pending 阶段创建 Snapshot
                         │
                         ▼
                    [ Pending ]
                         │
                         │ advancePhase：PUT /status
                         ▼
                    [ Processing ]
                         │     ▲
       尚未完成，保持状态 └─────┘
                         │
                         │ 全部目标包 Resolved 或 Skipped
                         │ updateSnapshot：写入
                         │ packageRepoStatuses、conditions 和 phase
                         ▼
                     [ Active ]
```

`Processing` 在存在 Waiting、Deferred 或未超限的可重试失败包时保持自循环；单轮预算耗尽不消耗包级失败预算。`Active` 是终态，HandlerFuncs 不再将其加入队列。

| 状态 | 含义 | 进入条件 | 外出条件 |
|------|------|----------|----------|
| `Pending` | 初始态，repo 输入待处理 | Build Controller 创建 Snapshot 时置入 | reconcile 取出后经 advancePhase 单 PUT /status → `Processing` |
| `Processing` | 填充进行中（异常重入保持，不回退） | `Pending → Processing` | 全部目标包 Resolved 或 Skipped（确定性失败/重试超限）→ `Active`；存在 Waiting、Deferred 或未超限可重试失败时保持（自循环） |
| `Active` | 终态，目标包均已处理 | 单轮 reconcile 汇总全部包成功或跳过 | 无（终态；不再入队） |

### 5.2 每仓库 commit 解析子状态机（reconcile 内瞬时状态，不持久化） <a id="62-每仓库-commit-解析子状态机reconcile-内瞬时状态不持久化"></a>

尚未固定的主包或关联源从 `CheckSynced` 开始。已满足 baseline 时解析 ref 或验证固定提交，不再提交 Sync；未就绪时调用 `PublishSyncTask`，成功后立即返回 Waiting 并释放 worker，由下一轮重新检查。git-server 异步完成同步，Controller 不创建脱离 reconcile 的后台轮询 goroutine，也不在 worker 内等待仓库同步完成。主包固定后改为读取清单、逐项固定关联源，具体见第 5.5 节。

提交输入统一按 `PackageRepo.commitID → PackageRepo.ref → Snapshot.spec.defaultRef` 选择。Build 的引用覆盖由创建方固化到包级 ref，规则见 [Build Controller](controller-manager~build-controller.md)。同步满足 baseline 后，commitID 调用 ResolveCommitID，完整 ref 调用 ResolveFullRef；成功时保存 commitID 和 cloneURL，不存在时记录不可重试 ResolveFailed，不回退其他输入。

成功持久化的 commitID/cloneURL 在后续 reconcile 和重启后沿用。

主包解析成功的内部 Resolved 结果仅代表该步骤完成，不表示包整体就绪；清单或关联源固定返回 Progress。只有完整就绪或不可重试 error 才参与最终完成判定。Progress 确认写入后立即重入，主包已有 commit 也不会跳过未完成的来源。

瞬时状态不持久化；进程重启后从 Snapshot 已持久化结果和 git-server 同步状态恢复，不需要持久化同步请求 ID。

| 瞬时状态 | 含义 | 迁移条件 |
|----------|------|----------|
| `Checking` | 查询已有同步结果 | `CheckSynced` 达标 → `Resolving`；未就绪 → `PendingSync`；错误按附录 A分类，不在检查失败后继续提交 Sync |
| `PendingSync` | 注册异步同步任务 | `PublishSyncTask` 成功 → `Waiting`；错误按附录 A分类；已排队或执行中的相同请求由 git-server 合并 |
| `Resolving` | 本地镜像 ref 解析中 | `rev-parse` 成功且无冲突 → `Resolved`；校验失败/ref 不存在/commit 冲突（确定性）→ `Skipped`；解析 I/O 失败（非确定）→ `Failed` |
| `Resolved` | commit 已解析 | 组装包含 `commitID` 且 `error=nil` 的只读解析结果，进入主 goroutine 的当轮汇总 |
| `Progress` | 清单或一个关联源已固定 | 确认状态写入后推进下一阶段；不是包级终态 |
| `Waiting` | git-server 正常同步中 | 不写包级 error、不增加 failure tracker；本轮结束后按 `syncRequeueDelay` 延迟重新入队 |
| `Deferred` | 未派发或被单轮预算中断 | 保留已有状态及失败次数，不生成 error；按 Waiting 的队列动作延迟重入，但不执行 Waiting 的清理动作 |
| `Failed` | 本轮失败（可重试） | 组装失败结果；由主 goroutine 根据跨轮失败计数决定继续重试或转为 `Skipped` |
| `Skipped` | 已跳过（不再重试） | `packageRepoStatuses[repo.name].error` 已持久化确定性失败或 `RetryExhausted`，且 `retryable=false`；后续轮次直接归入 skipped set |

#### 5.2.1 包级并发结果的合并规则 <a id="621-包级并发结果的合并规则"></a>

并发阶段采用“worker 只计算、主 goroutine 唯一合并”的模型。通过 `context.WithTimeout` 创建 `budgetCtx`，总预算为 `resolveBudget`，默认值见 7.1：

- 进入并发阶段前，主 goroutine 为目标 `PackageRepo` 分配其在 `Snapshot.spec.packageRepos` 中的稳定索引，并跳过已有成功结果或不可重试 error 的项。仓库名称非空且唯一由 apiserver 保证。
- 主 goroutine 创建容量等于待解析项数量的 `jobs` 和 `results` 通道，按下述轮转顺序写入任务后关闭 `jobs`。worker 数为 `min(resolveWorkers, 待解析项数量)`；没有任务时不启动 worker。
- 按 Snapshot UID 保存进程内派发游标，初始为索引 0；每轮从游标开始按稳定索引环形排列尚未完成项。所有 worker 退出后，由主 goroutine 将游标推进到本轮最后领取项的下一原始索引；未领取任何任务则保持不变。游标按领取顺序而非结果完成顺序计算，即使本轮因预算中断或 status 写入冲突也推进，避免队首慢请求长期阻塞队尾。它只影响调度顺序，不代表业务完成；重启丢失游标允许重新扫描，成功/跳过项仍由持久化 status 排除。游标与 failureTracker 使用同样的 UID 隔离、并发锁和对象删除/终态清理规则。
- 每个 worker 是一个固定 goroutine，循环从 `jobs` 领取任务。领取前以及领取后、发起外部请求前都检查 `budgetCtx.Err()`；context 已取消时立即退出，不再领取或处理后续任务。禁止为单个 PackageRepo 再创建子 goroutine。
- 每个 worker 只读取不可变的 `PackageRepo`、baseline 和 reconcile 上下文，调用 git-server 后返回一条不可变的 `packageResolveResult`。worker 不得修改 Snapshot、`status.packageRepoStatuses`、conditions、failure tracker、指标计数器或工作队列。
- 结果至少携带稳定索引、包名、解析状态（Resolved/Progress/Waiting/Deferred/Failed/Skipped）、当前阶段的 `PackageRepoStatus`，以及失败时的分类、reason 和已消毒 message。`results` 容量等于待解析项数量，worker 发送结果不得因主 goroutine 尚未读取而阻塞。
- 已经启动的 git-server 请求必须遵守 `budgetCtx` 并及时退出。一个专用收尾 goroutine 只负责 `WaitGroup.Wait()` 后关闭 `results`；主 goroutine range 读取结果直至通道关闭。所有 worker 退出前 reconcile 不得返回，不允许遗留 goroutine 在本周期结束后继续执行。
- 每包每轮最多调用一次 `CheckSynced`，随后根据结果调用一次 `PublishSyncTask`、`ResolveFullRef` 或 `ResolveCommitID`，不进行轮内重复检查。调用间预算到期，或请求因 `budgetCtx` 到期而中断，返回 Deferred；单请求自身超时且非总预算中断才返回 Failed。请求返回时即判定并记录分类，不因之后总预算到期改写已取得的 Resolved、Waiting、Skipped 或真实 Failed 结果。主 goroutine 根据稳定索引与已收到结果的差集为未领取/未返回结果项补充 Deferred，每个目标项恰好汇总一次。Manager context 取消直接结束，不生成业务结果。
- 主 goroutine 收齐结果后，按稳定索引升序合并，而不是按 goroutine 完成顺序合并。因此相同输入在不同调度时序下必须生成相同的 `packageRepoStatuses`、conditions 和日志结果。
- 合并以 API GET 得到对象的 DeepCopy 为基础。主包 URL 从不可变 spec 读取，关联源 URL 从已冻结清单读取。已有完整成功或不可重试 error 保持不变；Resolved/Progress 保存当前阶段结果并清空顶层旧 error。主包尚未固定时 Waiting 不创建条目，并清除旧可重试 error；关联源等待时保留主包、清单及其他已固定来源，只清除当前来源错误。Skipped/Failed 保留这些检查点，分别记录不可重试/可重试 error；达到跨轮预算时改写为不可重试 RetryExhausted。任何 worker 结果都不能覆盖其他组件拥有的字段。
- 主包并发结果身份为规范化 URL、有效 ref、commitID。同一身份已有持久化 commitID 时，以该值为基准；本轮解析结果不同则按 `CommitConflict` 跳过，不覆盖已有结果。同一身份在本轮产生多个结果且没有已有基准时，按稳定索引处理：第一个已接受的 commit 作为本轮基准；后续结果相同则正常接受，不同则按 `CommitConflict` 跳过。关联来源按包名与来源名隔离，同 URL 可选择不同提交，不套用主包跨包冲突规则。
- 主 goroutine 按 3.4 计算 failure tracker 的候选增量及清理项，用于生成目标 status；计数的提交和丢弃同样遵循 3.4。
- Deferred 不修改该包的 `packageRepoStatuses` 或失败计数，也不能作为 Resolved/Skipped 参与完成判定；它与 Waiting 一起触发延迟重入。
- 汇总完成后最多执行一次本轮最终 `/status` 写入；并发阶段不得执行状态写入。若在写入前发现 reconcile context 已取消，则丢弃尚未持久化的合并结果，由后续 List 重新触发。

### 5.3 Sync 流程 <a id="63-sync-流程"></a>

单个队列键的 `Sync(ctx, key)` 按以下顺序执行：

1. 通过 API Get 读取最新 Snapshot，404 时静默返回。检查是否为可处理 Snapshot；否则成功返回。
2. 仅当 `phase=Pending` 时，调用 `advancePhase` 以单次 PUT `/status` 推进 `Pending→Processing`（先持久化再进填充，避免内存状态与存储状态不一致；`Processing→Processing` 异常重入跳过本步）。
   - 成功时用 `advancePhase` 返回的服务端 Snapshot 替换当前工作对象，后续处理只能使用其 UID、status 和新 `resourceVersion`。
   - 写入错误按 6.4 处理；成功或确认成功后继续，其他结果结束本周期，不启动包级任务。
3. 通过 `client.GetBuild(namespace, snapshot.name)` 读取同名父 Build，用于确定构建类型和目标包范围。
   - 父 Build 按 DR-16 必然存在；404、5xx、网络错误等读取失败均返回临时错误并限速重试，本周期不得继续解析。
   - 父 Build 的 deletionTimestamp 非空时，本轮直接结束，等待 Build Controller 回收 Snapshot，避免启动新的包级解析；复用本次 Build GET，不增加请求。入口 Pending→Processing 可能先于父对象检查，但不启动 git-server 请求；已开始的解析轮次可以结束。该守卫用于减少无效工作，不作为删除完成的确认条件。
   - 不根据父 Build phase 中止 Snapshot 解析；Build 已进入终态也不改变已经固化的 Snapshot 输入。
   - 父 Build 查询不使用包级 `failureRetryLimit`，不允许失败超限后 fail-open。
4. 获取 PackageRepo 列表：从 `Snapshot.spec.packageRepos` 。
   - `Snapshot.spec.packageRepos` 为空 → 记 type=`InvalidPackageRepos`、reason=`NoPackageRepos` 的 condition，无包可解析 → 直接推进 Active。
5. 确定目标包集合：
   - 仅当 `Build.spec.buildType == "single"` 时，以 `Build.spec.packages` 中提取并去重后的仓库名（忽略 `/文件名.spec`）作为目标集合，并与 `Snapshot.spec.packageRepos[].name` 求交集。已找到目标进入待解析集合；未找到目标进入 missing set，在完成判定中按逻辑 Skipped 处理，但不得为其创建 `packageRepoStatuses` 条目。
   - missing set 非空时写 type=`TargetPackagesNotFound`、reason=`TargetPackagesNotFound` 的整体 condition，message 使用排序后的缺失包名生成稳定且经过消毒的摘要；missing set 为空时删除已有的同 type condition。
   - `single` 的非目标 PackageRepo 不解析，也不参与完成判定。其他所有非空 buildType 均以全部 PackageRepo 为目标集合、忽略 `Build.spec.packages`，missing set 为空。
   - 若 `single` 的全部目标都缺失，则不启动 worker；写入 condition 后直接推进 Active。
6. 按 5.2 的仓库解析与 5.5 的分阶段协议处理尚未完成的目标包；只有 SourcesReady() 已确认完整就绪或已有不可重试 error 的包才不再解析，不能仅凭主包 commitID 跳过关联源码。并发派发、预算取消和结果合并严格采用 5.2.1 的规则。
7. 汇总结果并应用 3.4 的跨轮失败计数，同时计算最终写入确认后的 `postWriteResult/postWriteErr`。两者必须满足 BaseController 契约：有 error 时 Result 必须为零值。
   - 全部已找到目标包完整就绪或具有不可重试 error，且所有缺失目标已经按 missing set 记为逻辑 Skipped → 推进 Active。包级错误保留在对应 PackageRepoStatus 中，缺失目标仅保留整体 condition，二者共同作为 Active 快照的质量记录。不得因为部分目标缺失而提前跳过仍需解析的已找到目标。
   - 尚有 Waiting、Deferred 或可重试 Failed 时保持 Processing；按第 6.5 节计算返回值（Waiting/Deferred 优先）。全部目标完成时返回零值 Result 和 nil。
   - 仅完成中间步骤、没有等待或失败时，确认写入后返回 Requeue=true，下一轮读取持久化状态再推进。
8. 回写（updateSnapshot，调用 PUT：PUT /status 写 packageRepoStatuses + phase + conditions）。
   - 脏检查：reconcile 入口 DeepCopy 快照，回写前 `reflect.DeepEqual` 对比 status，无变化跳过 PUT。
   - status 无变化时直接提交候选 failureTracker 变更，并返回第 7 步计算的 `postWriteResult/postWriteErr`。
   - 写入结果按 6.4 分类、按第 6.5 节决定返回动作。最终写入确认后按 3.4 提交候选计数变更，并返回第 7 步预先计算的结果；不得因写入确认而改变该队列动作。

### 5.4 错误记录 <a id="64-错误记录"></a>

包级错误写入 `status.packageRepoStatuses[repo.name].error`；整体异常使用下表固定的 condition type，不以包名、URL 或错误文本动态生成类型。

| type | reason | 触发时机 |
|------|--------|----------|
| `InvalidPackageRepos` | `NoPackageRepos` | `spec.packageRepos` 为空 |
| `TargetPackagesNotFound` | `TargetPackagesNotFound` | `buildType=single` 的 Build 指定的一个或多个包无法在 `spec.packageRepos` 中找到；缺失目标不创建 `PackageRepoStatus`，仅通过该整体 condition 记录 |

同一 type 同一时刻只保留当前 reason，对应问题消失时删除 condition。

| error.code | retryable | 触发时机 |
|------------|-----------|----------|
| `SyncFailed` | `true` | 发布同步任务或查询同步状态发生临时错误，且跨轮预算尚未耗尽 |
| `SyncTimeout` | `true` | 实际 git-server 请求自身超时，且跨轮失败预算尚未耗尽；单轮预算中断为 Deferred，正常同步等待为 Waiting，二者均不产生该错误 |
| `ResolveFailed` | `false` | 完整 ref 不存在或命令返回确定性失败 |
| `ResolveFailed` | `true` | `ResolveFullRef` 遭遇临时网络、服务端或响应错误，且跨轮预算尚未耗尽 |
| `ValidationFailed` | `false` | Git Server 拒绝输入，或仓库未提供可用的 commitID、ref 和默认引用 |
| `CommitConflict` | `false` | 同一 URL 与规范化 ref 得到不同 commitID |
| `RetryExhausted` | `false` | 非确定性失败达到跨轮预算 |

`PackageRepoStatus` 必须满足以下约束：

- 主包原始仓库地址只保留在 `Snapshot.spec.packageRepos[].url`，关联来源地址由冻结清单及 sources 状态记录；规范化 URL 仅用于内部比较和缓存；
- 所有引用在 Git Server 客户端确认同步完成后写入其返回的非空逻辑 `cloneURL`；后续解析成功或失败均保留该值；
- 同步确认前发生的失败允许 `cloneURL` 为空；
- 完整成功：主包、清单及全部关联源结果完整且无错误，由 SourcesReady() 方法推导；
- 失败：`error!=nil`；主包或其他来源已固定时保留其结果，不因关联源失败清空；
- 尚未处理：map 中不存在该包；
- 主包 `commitID` 与包级 `error` 可同时存在；单个关联源成功结果的 commitID 与其 error 互斥；
- `PackageRepoStatus.error.message` 与 Snapshot condition message 均需去除换行和控制字符，并截断至 200 runes；
- 包解析成功时清空旧 error 并重置跨轮失败计数；可重试 error 在下一轮被新结果替换；不可重试 error 在后续轮次保持不变。

整体 condition 使用 `meta.SetStatusCondition` 写入、`meta.RemoveStatusCondition` 清理。

<a id="十二多源码解析"></a>

### 5.5 多源码解析

主包固定后读取包根目录的清单，同步各关联仓库，优先核验清单指定的 commitID，否则将完整 ref 解析为 commit，持久化完整源码计划；仅声明 refFrom 时读取指定清单来源选择版本（仅清单不存在时回退 SOURCE），不递归解析 refFrom，spec 发现仍只发生在主包。清单输入、来源状态及就绪判定使用[公共源码清单契约](../../../api/ebs/v1/source_manifest.go)。

1. 按现有规则解析主包 commit，确认写入 Snapshot 后，再读取该 commit 的清单；写入结果未知时先 GET 确认，不能重新跟随主分支。
2. 由本 Controller 的 sources.go 实现 readSourceManifest：调用共享客户端 ExecCommand，先用 git-ls-tree -l -z 核对固定 commit 下的清单路径、普通 blob 类型及大小，再用 git-show 读取正文并核对字节数。只有树查询成功且结果为空才保存空清单；符号链接、gitlink、目录、网络/权限错误、超限或截断不能当作没有清单。文件名及 64 KiB 限制均由 Controller 使用公共契约校验，Git Server 与共享客户端不感知清单语义。
3. 确认规范化清单持久化，再同步关联仓库：有 commitID 时核验该提交，否则解析完整 ref（标签须解引用到 commit）。将结果 commitID、cloneURL 或错误按来源保存，后续只恢复未完成项。refFrom 来源先等待依赖提交固定，读取并持久化 refValue 后再解析目标提交；按依赖顺序推进，不依赖清单声明顺序；写入结果未知时先 GET 确认，不直接重新解析动态 ref。
4. 主包或任一关联源出现不可重试错误时，该包整体不可构建，不下发部分源码计划；其他包可继续。确定性清单错误、指定 commit/ref 不存在不回退默认分支或其他提交；commitID 和 ref 同时设置时，commitID 失败也不回退 ref。临时网络错误复用现有重试预算。
5. 最后一个解析步骤保存后，即可由现有结果判断完整就绪，不再额外写就绪标记。各包完整成功或最终跳过后，Snapshot 才按现有规则进入 Active；Active 仍允许包含失败包。
6. Snapshot 或父 Build 删除守卫沿用现有生命周期规则，不因父 Build 的 Aborted 状态停止解析；不增加后台解析 goroutine。重启通过状态恢复，所有 Git 任务共享有上限的 worker pool，不能按包再无界放大并发。

当 ref、commitID、refFrom 全部省略时，继承 Snapshot 主包的有效分支引用（packageRepos.ref 优先，否则使用已冻结的 Snapshot.defaultRef），只接受合法的 refs/heads/...。主包为标签、PR 引用或没有分支上下文时，须显式配置关联来源。显式引用或继承分支不存在均报错，不回退；解析出的 commit 持久化后不再跟随分支变化。

每包每轮最多固定一个中间步骤，成功进展确认后立即重入。关联源复用包级连续失败预算，进展或正常等待确认后清零；重启后计数重新开始，已持久化结果不变。执行侧由 Runner 转换计划地址、默认 rpmbuild 拉取固定提交并处理 exports；启用时须同步升级 Runner 和 Script，见 [Script 部署约束](data-models~script.md#84-实现顺序与部署约束)。

主包 commit 持久化前崩溃仍可能重新解析主包引用，持久化后只读取同一提交的清单。关联来源指定 commitID 时重试始终核验同一提交；仅指定 ref 时，结果持久化前崩溃可能重新解析，持久化后不再跟随引用变化。跨仓库解析不是上游原子快照；需要协同固定版本时应显式指定各 commitID。多个来源的版本兼容性由包维护者负责，控制器不推导跨仓库版本组合。

Git 对象保留边界见 [Git Server](git-server.md#12-多源码读取与保留边界)。结构与不可变性由 API Server 校验，本 Controller 负责清单专用读取和外部文件输入解析，不重复完整资源校验。共享客户端提供通用 ErrCommandOutput 分类，Controller 将命令失败或截断映射为包级清单错误，不把认证失败混入输入错误。

## 6. 并发与一致性 <a id="七并发与一致性"></a>

### 6.1 单键串行与共享状态 <a id="71-单键串行与共享状态"></a>

BaseController 保证同一队列键在一个时刻只由一个 worker 调和；不同 Snapshot 可以并发。跨轮失败计数 map 仍可能被 PollingSource handler 与 worker 并发访问，必须由 `sync.Mutex` 保护，锁内不得执行 API 请求或队列阻塞操作。

### 6.2 乐观并发 <a id="72-乐观并发"></a>

Snapshot Controller 写入前通过 API GET 获取最新对象，携带其 resourceVersion 更新 `/status`，不覆盖并发修改。Conflict、删除及鉴权等错误统一见 6.4；结果未知时按 6.4.4 确认原写入意图，不重放旧请求。

### 6.3 与 git-server 的竞态 <a id="73-与-git-server-的竞态"></a>

git-server 为外部服务，可能不可用或响应延迟。Controller 必须：
- 单请求自身超时与单轮预算中断按 5.2.1 区分，前者计失败、后者延后处理；
- Snapshot 状态收敛不依赖 git-server 返回某次请求的操作 ID；重复同步请求由 git-server 合并，Controller 自身仍须保证状态写入幂等；
- Controller 不直接解释 status HTTP 响应，只使用客户端的 `CheckSynced(originURL, baseline)` 结果；
- `CheckSynced` 的 baseline 判定及 Waiting 迁移遵循 5.2；git-server 的 HTTP、协议与传输错误统一由客户端转换为附录 A 定义的 `GitServerError`，Controller 只按该分类契约处理。

### 6.4 完整错误矩阵 <a id="74-完整错误矩阵"></a>

#### 6.4.1 API GET <a id="741-api-get"></a>

| 调用与结果 | 处理 |
|------------|------|
| Snapshot GET 404 | 目标 Snapshot 已不存在，本周期成功结束 |
| Build GET 404 | 违反父 Build 必然存在的不变量，按临时读取错误限速重试 |
| Snapshot GET 2xx 且对象、UID、resourceVersion 合法 | 使用返回对象继续调谐 |
| GET 401/403 | PermanentError，记录鉴权失败指标，不改变健康状态 |
| GET 408、429 或 5xx | 临时错误，`AddRateLimited` |
| GET 网络超时、EOF、连接重置或 DNS/TLS 临时错误 | 临时错误 `AddRateLimited` |
| GET 2xx 但响应为空、解码失败、类型错误或缺少 UID/resourceVersion | 内部临时错误，记录 `unexpected-read-response` 并 `AddRateLimited` |
| Manager context 已取消 | 原样返回 context 错误，由 BaseController 停止 worker，不重入队 |

#### 6.4.2 明确收到写响应 <a id="742-明确收到写响应"></a>

下表适用于 `UpdateSnapshotStatus`。非 2xx 行对应 `WriteRejected`：

非业务特有的拒绝响应按 [公共写错误分流](controller-manager.md#51-通用错误分流与业务确认边界) 处理；本表只保留调用点差异。

| HTTP 结果 | 处理 |
|-----------|------|
| 完整 2xx 且成功响应校验通过 | 本次写入已确认；`advancePhase` 返回服务端对象并继续本轮，最终 `updateSnapshot` 提交候选 failureTracker 变更并返回预先计算的 `postWriteResult/postWriteErr` |
| 2xx 但响应为空、解码失败或成功对象校验失败 | WriteUnknown，进入 6.4.4 |
| 404 | Snapshot 已删除，成功结束 |
| 409、412 | `Requeue=true`，下一周期重新 GET 并重算 |

#### 6.4.3 WriteNotSent <a id="743-writenotsent"></a>

按 [公共写错误分流](controller-manager.md#51-通用错误分流与业务确认边界) 区分确定性本地错误与可证明未发送的临时错误；不得解析错误字符串判断。没有发送证明时进入 6.4.4，不因 context 取消改报 NotSent。

#### 6.4.4 WriteUnknown 与确认读取 <a id="744-writeunknown-与确认读取"></a>

`WriteUnknown` 包括请求可能已发送但响应超时、EOF、连接重置、响应截断、异常 2xx，以及不能证明 NotSent/Rejected 的其他错误。Controller 必须先确认，不能原样重放请求对象。

发起状态写入前，Controller 必须保存本次写入意图，包括 Snapshot UID，以及 Snapshot Controller 拥有字段的目标值：`status.phase`、`status.packageRepoStatuses` 和 `status.conditions`。写入意图中的 map 和 slice 必须深拷贝，不能引用后续仍可能被修改的对象。确认比较采用语义比较：`packageRepoStatuses` 的 nil map 与空 map 等价；`conditions` 按 `type` 匹配并比较 `status`、`reason` 和 `message`，不依赖切片顺序，也不比较可能被服务端规范化的 `lastTransitionTime`。

若 Manager context 已取消，Controller 不在停止阶段启动确认请求，直接返回 context 错误；未确认的写入由进程重启后的初始 List 和正常调谐收敛。

status 更新结果未知后执行 Snapshot GET。仅当同一 UID 且 Snapshot Controller 拥有的全部目标字段均已达到本次写入意图时，才确认写入成功；否则不得重放旧请求，应以最新对象重新调和。确认成功只表示本次写入已持久化，不直接决定 reconcile 是否结束：`advancePhase` 返回确认 GET 的对象并继续处理，最终 `updateSnapshot` 则提交候选 failureTracker 变更并恢复写入前计算的 `postWriteResult/postWriteErr`。UID 不同或对象不存在时结束旧周期。

| 确认结果 | 处理 |
|----------|------|
| 404 | Snapshot 已消失，成功结束 |
| 同一 UID，`phase`、`packageRepoStatuses` 和 `conditions` 均与写入意图语义等价 | 本次写入意图已经收敛；按调用点继续：中间 phase 写入继续本轮，最终写入返回预先计算的后续动作 |
| UID 不同 | 原 Snapshot 已消失且同名对象已重建，成功结束，不更新新对象 |
| 同一 UID，但任一 Controller 所有字段未达到写入意图 | 不重放旧请求，返回 `Requeue=true`，按最新对象重新调谐 |
| GET 失败 | 严格按 6.4.1 的 GET 矩阵处理 |

### 6.5 错误与重试 <a id="八错误与重试"></a>

| 结果 | 队列行为 |
|------|----------|
| 对象不存在、无需处理、已经终态 | `ReconcileResult{}, nil`，BaseController Forget |
| `advancePhase` 成功或 GET 确认已达到预期 | 使用服务端返回或确认 GET 得到的 Snapshot 继续本轮，不在此处返回 |
| 最终 `updateSnapshot` 成功或 GET 确认已达到预期 | 提交候选 failureTracker 变更，返回汇总阶段预先计算的 `postWriteResult/postWriteErr` |
| 存在 Waiting 或 Deferred 包（包括同时存在可重试失败包） | `ReconcileResult{RequeueAfter: syncRequeueDelay}, nil` |
| 仅存在未超限可重试失败包 | 零值 Result 和临时错误，由 BaseController `AddRateLimited` |
| resourceVersion Conflict | `ReconcileResult{Requeue: true}, nil`，清除旧退避后立即重读 |
| 429/503 且 WriteError 带合法 RetryAfter | 零值 Result 和原始错误，由 BaseController Forget 后 AddAfter |
| 读取或写入临时错误 | 零值 Result 和临时错误，由 BaseController AddRateLimited |
| WriteUnknown | 先按 6.4.4 确认；确认成功后按写入调用点继续或返回预先计算的后续动作，确认未实现则立即重入，确认 GET 失败按读取错误处理 |
| 永久 HTTP、输入或客户端错误 | 零值 Result 和 PermanentError，记录分类指标，不改变 Controller 健康状态 |
| 无法解析对象或违反内部不变量 | 零值 Result 和错误，记录并限速重试；持续失败必须可观测 |

临时错误耗尽快速重试后，由 BaseController 转入慢速退避并自动重新入队；不依赖下一轮 resync 恢复。队列结果、退避参数和指标统一见 [公共框架设计](controller-manager.md)。

启动参数中的 TLS、超时和重试配置在启动装配阶段校验；Git Server 地址从 Config/services 按轮读取，读取失败不消耗包级解析预算。动态配置错误按服务配置契约结束本轮，不通过 HealthChecker 表达单个对象失败。

## 7. 配置与权限 <a id="九配置与权限"></a>

### 7.1 配置项 <a id="91-配置项"></a>

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--workers` | 6 | Snapshot reconcile worker 数（不是单个 Snapshot 内的仓库解析并发数） |
| `--poll-period` | 10s | PollingSource list 周期 |
| `--snapshot-resolve-workers` | 10 | 单 Snapshot 内包解析并发数 |
| `--snapshot-resolve-budget` | 120s | 单轮解析总预算（budgetCtx） |
| `--snapshot-sync-requeue-delay` | 30s | 存在 Waiting 或 Deferred 包时延迟重入的时间；轮内不等待同步 |
| `--snapshot-failure-retry-limit` | 5 | 非确定性失败跨轮重试预算，必须大于 0；`nextCount >= limit` 时写入不可重试的 `RetryExhausted` error 并跳过 |
| `Config/services` 的 `gitServer.internalURL` | `http://git-server:8080` | Git Server 管理地址 |
| `--git-server-timeout` | 30s | 单次请求超时 |
| `--git-server-retry` | 3 | 客户端固定尝试次数 |
| `--git-server-cache-ttl` | 30s | git-server 同步状态的 L1 缓存 TTL |

### 7.2 最小权限 <a id="92-最小权限"></a>

Snapshot Controller 所需最小权限：

```text
snapshots:        get, list, update
snapshots/status: update
builds:           get
configs:          get (services)
```

权限严格限制在上述操作：Controller 不能创建或删除 Snapshot。

## 8. 可观测性 <a id="十可观测性"></a>

### 8.1 日志字段 <a id="101-日志字段"></a>

日志至少包含：
- `controller`: "snapshot"
- `key`: `{namespace}/{name}`
- `snapshot_uid`: Snapshot UID
- `phase`: 原 phase 和新 phase
- `resourceVersion`: 写入前的 resourceVersion
- `result`: reconcile 结果
- `retries`: 重试次数
- `duration`: reconcile 耗时
- `error`: 错误信息（如有）
- `package_name`: 异常包名称（异常逐包记录）
- `package_names`、`package_count`、`omitted_count`: 本轮新确认解析成功的包按名称排序，仅显示前 3 个包名；保留成功总数及省略数量（未省略时为 0），合并为一条 `PackagesResolved` 日志；没有新增成功包时不输出
- `git_server_method`: git-server API 方法

不记录 payload、凭据或完整 packageRepos 列表。

### 8.2 指标 <a id="102-指标"></a>

沿用公共 metrics 包的无标签 Counter，以固定指标名区分结果，避免包名或 URL 产生高基数序列。框架提供通用 reconcile 指标，Snapshot 与 git-server 客户端补充：

```text
snapshot_controller_phase_transitions_total
snapshot_controller_conditions_total
snapshot_controller_conflict_requeues_total
snapshot_controller_unknown_writes_total
snapshot_controller_resolve_batches_total
snapshot_controller_resolve_duration_nanoseconds_total
snapshot_controller_resolved_total
snapshot_controller_waiting_total
snapshot_controller_deferred_total
snapshot_controller_failed_total
snapshot_controller_skipped_total
snapshot_controller_retry_exhausted_total
snapshot_controller_unexpected_git_server_errors_total
snapshot_controller_auth_failures_total
git_server_client_sync_requests_total
git_server_client_status_requests_total
git_server_client_resolve_requests_total
git_server_client_request_failures_total
git_server_client_cache_hits_total
```

Resolved、Waiting、Deferred、Failed 分别统计本轮解析结果；Deferred 不计入 failed 或 retry_exhausted 指标。阶段、condition、Skipped 和 RetryExhausted 仅在写入成功或 Unknown 确认后统计变更。耗时累计值除以批次数得到平均解析耗时。客户端请求数按业务方法调用统计（包含缓存命中），失败数在内部重试耗尽后统计，不按 HTTP 尝试次数重复累计。状态变更日志仅记录已确认且与原状态不同的结果，同一批包按名称排序输出；重复 resync 不重复输出相同包结果。

### 8.3 日志 reason <a id="103-日志-reason"></a>

| 行为 | 日志 reason |
|------|-------------|
| 推进 Pending → Processing | `PhaseAdvanced` |
| 推进 Processing → Active | `PhaseCompleted` |
| 本轮包解析成功汇总 | `PackagesResolved` |
| 包解析失败（确定性） | `PackageSkipped` |
| 包解析失败（非确定性） | `PackageFailed` |
| 重试超限 | `RetryExhausted` |
| git-server 不可达 | `GitServerUnavailable` |
| commit 冲突 | `CommitConflict` |
| 无 packageRepos | `NoPackageRepos` |

相同 reason 的日志必须限速或聚合，避免 git-server 不可用时产生日志风暴。

## 9. 运行边界、升级与回滚

目标是固定源码输入，不负责执行构建、递归解析关联仓库清单或判断多个仓库的版本兼容性。仅引用 ref 的来源在提交结果持久化前仍可能漂移；需要跨仓库版本组合稳定时，由包维护者提供明确 commitID。

当前仅支持单活动实例。Snapshot 或父 Build 删除时停止解析并清理其 UID 对应的失败 Tracker；父 Build Aborted 不等同删除，不因此中止解析。已持久化的源码结果用于恢复，失败计数仅在内存中，重启会重新开始未完成项的连续失败预算。

升级须核对 sourceManifest、sources 与 SourcesReady() 的公共契约，并同步验证 BuildInfo、Runner 和 Script 的消费能力。回滚不能把已固定的关联源码当作无清单处理；通用启动、健康和回滚限制见 [Controller Manager](controller-manager.md#9-运行边界升级与回滚)。

## 10. 测试要求 <a id="十一测试要求"></a>

### 10.1 单元测试 <a id="111-单元测试"></a>

- 提交输入按 `commitID → ref → defaultRef` 选择，先同步再解析；不存在时写 ResolveFailed，不回退；固化后远端 ref 更新与重启均沿用已保存 commit；

- Active Snapshot 不处理；
- Pending Snapshot 推进到 Processing；
- Processing Snapshot 继续填充（异常重入）；
- 已被删除的 Snapshot 静默返回；
- 父 Build 删除中：覆盖 Pending/Processing，重入时保持 Processing，不启动仓库解析或读取服务配置；仅 Pending 首轮允许入口阶段写入。
- PackageRepo 已完整就绪或存在不可重试 error 时不重复解析；主包已固定但计划未完成时继续，不重复解析已确认的提交；
- 包 ref 与 defaultRef 均使用完整 refs/...，覆盖分支、标签及 PR 引用的同步与解析；
- 包级确定性失败写入不可重试 error 并跳过；无 packageRepos 写整体 condition；
- `buildType=single` 部分目标缺失时，缺失目标写整体 condition 且不创建包级状态，已找到目标仍完成解析后才推进 Active；全部目标缺失时不启动 worker 并直接推进 Active；其他 buildType 即使填写 `spec.packages` 也解析全部仓库；
- 实际请求的非确定性失败（5xx/网络/单请求超时）跨轮重试，同一包每轮只计一次，超限后跳过；
- 已同步时只调用一次 CheckSynced 和一次 ResolveFullRef，不调用 PublishSyncTask；未就绪时只调用一次 CheckSynced 和一次 PublishSyncTask，成功后立即返回 Waiting，不 sleep 或轮询，按 `RequeueAfter=syncRequeueDelay` 重入；
- CheckSynced 返回错误时不继续提交 Sync，按错误分类返回；Sync 请求响应丢失时允许后续轮次通过查询确认同步完成或幂等重发；
- 全部目标包成功或跳过后推进 Active；
- WriteError 三分类处理（WriteRejected/WriteUnknown/WriteNotSent）；
- `advancePhase` 正常 2xx 或 WriteUnknown 确认成功后继续本轮解析，不提前返回；
- 最终 `updateSnapshot` 正常 2xx 或 WriteUnknown 确认成功后，均提交候选 failureTracker 变更并恢复相同的 `postWriteResult/postWriteErr`；
- PermanentError 清除退避；
- Conflict 重新入队（`Requeue=true`）；
- 404 静默返回；
- FakeClock 推进时间；
- `go test -race` 无竞态；
- 固定 worker 数不超过 `min(resolveWorkers, 待解析包数)`，且不会为每个包创建 goroutine；
- budgetCtx 取消后 worker 停止领取任务并全部退出；未派发及因预算中断的任务各生成一次 Deferred，已有完成结果保持不变；
- 所有引用成功同步后记录客户端生成的 `git-server:///git/...` 逻辑 CloneURL；原始仓库地址仅从 `spec.packageRepos` 读取；
- 跨轮失败计数 map 并发安全；
- condition 消毒（去除换行、截断至 200 runes）；
- Snapshot 整体 condition type 只产生 `InvalidPackageRepos` 或 `TargetPackagesNotFound`，包名不会进入 condition type；
- rev-parse 输出为空、格式非法、分支或标签不存在的确定性失败处理；
- L1 缓存命中减少 git-server 请求；
- 连续多轮预算耗尽不使 Deferred 包产生 RetryExhausted，也不清除其已有可重试 error/计数；仅有 Deferred 包时仍保持 Processing 并延迟重入；
- 5,000 个仓库场景，轮转游标保证队尾也能被派发；队首慢请求、乱序完成及 status Conflict 不阻止游标前进，稳定索引合并规则不变；
- 按 3.4 验证 Tracker 的 UID 替换、删除事件、删除中对象、父 Build 删除和终态清理；迟到结果不得恢复已清理计数或游标，旧 UID 删除事件不得清除新 UID 状态；
- 包成功、Waiting、确定性失败及重试超限时按 3.4 清理计数，写入冲突不提交候选计数变更；重启后游标可以从头开始，解析结果仍以持久化 status 为准；

### 10.2 集成测试 <a id="112-集成测试"></a>

- 初始 List 中已有 Pending Snapshot 时可以收敛；
- 初始 List 中已有 Processing Snapshot 时继续填充；
- git-server 不可达时跨轮重试；
- git-server 恢复后成功解析；
- 部分包成功部分失败时正确推进；
- Build GET 404 时不继续解析，并按临时错误重试；
- controller-manager 重启后从 Pending/Processing 恢复；
- PollingSource 轮询周期正确；
- L1 缓存命中减少 git-server 请求；
- 同名 Snapshot 删除重建时不误更新新对象；
- 认证失败不产生紧密重试，也不由单个对象错误改变 Controller 健康状态；
- 临时网络错误能够恢复；

### 多源码恢复验收

- Snapshot：主包固定后分支变化不改变清单；指定 commitID 始终不变，ref 成功持久化后漂移不重解析；覆盖分支、标签解引用、PR ref、commitID 优先及失败不回退；refFrom 清单优先，只有清单缺失才回退 SOURCE；覆盖来源缺失、URL 不匹配、嵌套引用拒绝；覆盖缺失、非法、超大文件、符号链接、歧义名称、依赖链、循环、固定 refValue 恢复；拒绝短 SHA 和非法 ref；指定提交不可获取、部分成功、并发冲突、写结果未知、重启恢复和删除守卫。
- 复用清单格式的边界测试，确认非法清单不可当作不存在、部分成功状态可以恢复，只有完整结果才判定就绪。

## 附录 A：客户端契约与写入衔接

Snapshot Controller 在包内声明最小客户端接口，共享 API Client 通过适配器实现它：

```go
type Client interface {
    GetSnapshot(ctx context.Context, namespace, name string) (*ebsv1.Snapshot, error)
    GetBuild(ctx context.Context, namespace, name string) (*ebsv1.Build, error)
    UpdateSnapshotStatus(ctx context.Context, snapshot *ebsv1.Snapshot) (*ebsv1.Snapshot, error)
}

type SyncCheckResult struct {
    Synced   bool
    CloneURL string
}

// GitServerClient 定义在 pkg/clients/gitserver/client.go，供多个 Controller 复用。
// HTTP 请求/响应结构和缓存均封装在实现内部。
type GitServerClient interface {
    // PublishSyncTask 调用 POST /api/v1/repo/sync，注册仓库同步任务
    PublishSyncTask(ctx context.Context, originURL string) error

    // CheckSynced 调用 POST /api/v1/repo/status，并在客户端内部判断
    // sync_time != nil && sync_time >= baseline。
    // 仓库尚无本地副本、尚未首次同步或同步时间早于 baseline 时返回
    // SyncCheckResult{Synced:false}, nil。
    // 确认同步完成时将响应 clone_path 转为 git-server:/// 逻辑地址并返回 CloneURL。
    CheckSynced(ctx context.Context, originURL string, baseline time.Time) (SyncCheckResult, error)

    // ResolveFullRef 通过 POST /command 从已就绪的镜像解析完整 refs/... 引用。
    // 使用 <ref>^{commit} 剥离到 commit，返回经过校验的完整 40 字符小写 SHA。
    ResolveFullRef(ctx context.Context, originURL, ref string) (string, error)

    // ResolveCommitID 验证完整 40 位 SHA 对应的 commit 已存在于已同步镜像中。
    ResolveCommitID(ctx context.Context, originURL, commitID string) (string, error)

    // ExecCommand 供 BuildInfo Controller 读取已就绪镜像中的 spec。
    ExecCommand(ctx context.Context, originURL, command string) (string, error)
}
```

Snapshot Controller 调用同步、状态查询、完整引用/提交解析，并通过 `ExecCommand` 读取固定提交下的清单；BuildInfo Controller 也使用该通用命令接口读取 spec。

`GitServerClient` 的失败必须返回可由 `errors.As` 识别的分类错误，Controller 不解析错误文本或底层 HTTP 状态：

```go
type GitServerErrorKind string

const (
    GitServerErrorValidation GitServerErrorKind = "Validation"
    GitServerErrorNotFound   GitServerErrorKind = "NotFound"
    GitServerErrorTemporary  GitServerErrorKind = "Temporary"
    GitServerErrorPermanent  GitServerErrorKind = "Permanent"
)

type GitServerError struct {
    Operation string
    Kind      GitServerErrorKind
    Err       error
}
```

各方法的 error 契约如下：

| error | 含义与 Controller 行为 |
|-------|-------------------------|
| `nil` | 调用成功；`CheckSynced` 的正常未就绪也返回 `Synced=false, nil` |
| `GitServerError{Kind: Validation}` | Controller 提供的 URL 或 ref 不符合约束，确定性包级 `ValidationFailed`，当轮进入 Skipped |
| `GitServerError{Kind: NotFound}` | `ResolveFullRef` 确认引用不存在，确定性包级 `ResolveFailed`，当轮进入 Skipped，不回退其他引用 |
| `GitServerError{Kind: Temporary}` | 408、429、5xx、临时网络错误、异常/不完整响应等；`PublishSyncTask`/`CheckSynced` 映射为 `SyncFailed`，`ResolveFullRef` 映射为 `ResolveFailed`，均设置 `retryable=true` 并计入跨轮失败预算 |
| `GitServerError{Kind: Permanent}` | 401、403 或无法通过重试修复的协议错误；Controller 返回 `PermanentError`，不得把基础设施配置错误固化成包级 Skipped |
| `context.Canceled` | 原样返回；Manager context 取消时停止本周期，不生成业务错误 |
| `context.DeadlineExceeded` | 单请求自身超时归入 `SyncTimeout` 并计失败；单轮 `budgetCtx` 到期导致的中断归入 Deferred，不计失败；Manager context 已取消时仍原样结束。客户端保留错误链，Controller 根据 context 取消原因区分，不能只检查错误字符串 |

客户端内部固定重试耗尽后只返回一次最终分类错误，并保留 `errors.Is(err, context.Canceled)`、`errors.Is(err, context.DeadlineExceeded)`，以及通过 `var gitErr *GitServerError; errors.As(err, &gitErr)` 读取分类的能力。Controller 对未知且无法分类的 error 按 `Temporary` 处理并记录 `unexpected-git-server-error` 指标，避免误把暂时故障永久固化到 Snapshot。

HTTP 及协议结果必须在客户端内按以下规则归一化：400/422 且明确表示输入 URL/ref 非法时为 `Validation`；`CheckSynced` 的仓库 404 为正常未就绪；`ResolveFullRef` 明确确认 ref 不存在时为 `NotFound`；401/403、接口不存在导致的 404/405 和其他不可恢复协议错误为 `Permanent`；408、429、5xx、网络错误及无法解析或字段不完整的成功响应为 `Temporary`。不得将服务端异常响应归为输入 `Validation`，避免把基础设施故障永久写入包状态。

接口边界约定：

- Snapshot Controller 通过共享客户端完成同步、查询、引用/提交核验和只读命令，不直接构造 `/status`、`/command` HTTP 请求，也不解析它们的原始响应结构。
- `PublishSyncTask` 只负责幂等发布同步任务，不等待同步完成。
- `CheckSynced` 返回 `SyncCheckResult{Synced:false}, nil` 是正常的“尚未就绪”结果，不计为一次 git-server 请求失败；HTTP 404、响应无 `sync_time` 或 `sync_time < baseline` 均归一化为该结果，此时 `CloneURL` 必须为空。
- `CheckSynced` 仅在 `sync_time >= baseline` 且响应包含合法 `clone_path` 时返回 `SyncCheckResult{Synced:true, CloneURL:...}, nil`；路径以 `/git/` 开头，无域名、查询参数、片段和路径穿越。客户端保留路径转义并加 `git-server://` 前缀；同步时间达标但路径缺失或非法时返回临时错误。
- `ResolveFullRef` 校验完整 `refs/...` 后解析 `<ref>^{commit}`，不补 heads/tags 前缀。通过参数数组调用只读 `/command` 并校验输出，不执行 shell；Controller 不自行拼接命令数组。
- `ResolveCommitID` 校验完整 40 位小写 SHA 后验证 `<commitID>^{commit}`，结果必须等于输入。错误分类与 ResolveFullRef 相同，不存在时记录 ResolveFailed，不回退 ref。固定提交同样先等待同步，沿用同步状态返回的 cloneURL。
- 相同仓库已经排队或正在执行同步时，git-server 合并重复发布；Controller 不依赖某次请求的操作 ID。
- `PackageRepo.url` 和完整 Git ref 均是不可信输入，客户端必须执行防御性校验；违反约束返回 `GitServerError{Kind: Validation}`。该复核不替代 apiserver 的权威准入校验。
- 所有方法都必须遵守传入 context；context 取消或超时后及时返回。
- L1 TTL 缓存属于客户端实现。同步状态缓存以规范化仓库 URL 为 key，同时缓存原始 `sync_time` 和 `clone_path`，每次调用仍使用本次 baseline 比较；不得仅缓存某次 `CheckSynced` 的布尔结果。`ResolveFullRef` 不跨调用缓存引用解析结果，避免仓库完成新一轮同步后仍返回旧引用结果。
- 客户端实现可以提供 `PublishSyncTask`、`GetSyncStatus`、`ExecuteCommand` 等底层私有方法，但这些方法不属于 Controller 接口。

`UpdateSnapshotStatus` 必须验证成功响应非 nil、UID 与请求对象一致、resourceVersion 非空。任一成功响应异常都包装为 `WriteUnknown`。

`advancePhase` 接收 API GET 得到的 Snapshot，构造 `Pending → Processing` 写入，并返回可供后续处理的服务端 Snapshot：

```go
func (c *Controller) advancePhase(
    ctx context.Context,
    snapshot *ebsv1.Snapshot,
) (*ebsv1.Snapshot, error)
```

- `/status` 返回完整成功响应时，`advancePhase` 校验响应后返回该响应对象；后续父 Build 读取、包解析、合并和最终状态写入都以该对象及其新 `resourceVersion` 为基础。
- `/status` 返回 Conflict 时，`advancePhase` 返回可被 `apierrors.IsConflict` 识别的错误；调用方立即结束本周期并返回 `ReconcileResult{Requeue: true}`，不得在当前周期继续解析，也不得在方法内部 GET、合并或重放。
- 写入结果为 `WriteUnknown` 时，按 6.4.4 GET 确认。若写入意图已实现，返回确认 GET 得到的最新 Snapshot；若未实现，结束本周期并重新入队。不得继续使用调用 `advancePhase` 前的对象。
- Snapshot 已是 `Processing` 时不调用 `advancePhase`，直接使用本周期 API GET 得到的对象。

`UpdateSnapshotStatus` 的写入失败必须能通过下列方式读取 Outcome，并保留 `apierrors.IsConflict`、`IsNotFound`、`IsUnauthorized`、`IsForbidden` 和 `IsTooManyRequests` 判断能力。`GetSnapshot`、`GetBuild` 不返回 `WriteError`，但必须保留对应的 `apierrors.Is*` 判断能力；git-server 方法遵循前述 `GitServerError` 契约：

```go
var writeErr *apiserver.WriteError
if errors.As(err, &writeErr) {
    outcome := writeErr.Outcome
}
```
