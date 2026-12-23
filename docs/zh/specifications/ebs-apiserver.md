# ebs-apiserver 功能规格说明书

## 1. 概述

### 1.1 功能定位

ebs-apiserver 为构建系统提供统一的资源读写、业务校验、并发控制和状态查询。调用方可通过资源版本识别并发修改，通过 UID 区分同名对象的不同实例，通过状态和删除标记判断异步操作进度。

### 1.2 适用范围

内部 EBS 和可选 IAM 接口。包含本地实现的 `Skipped` 和 `triggerSeeds`，部署前应核对目标版本。

| 调用方 | 主要任务 | 完成判据 |
| --- | --- | --- |
| Gateway | 代理用户和机器请求，调用 IAM，查询工程归属 | 获得资源、身份核验结果或可识别的失败原因 |
| Controller Manager | 创建关联资源，写入状态，执行中止、归档和清理 | 重新读取可确认目标 UID、最新状态和剩余清理事项 |
| Scheduler | 跨工程发现 Job，观察 Runner，提交任务分配结果 | 更新生效或收到版本冲突，可基于最新状态重新决策 |
| 运维人员 | 初始化存储、检查接口可用性、维护配置 | 默认对象可读，探针与业务请求可分别验证各项依赖 |

### 1.3 术语与定义

| 术语 | 说明 |
| --- | --- |
| UID / resourceVersion | 标识对象实例和该实例的某次版本，分别用于身份和并发校验 |
| finalizer | 删除前必须完成的清理事项标记 |
| Watch | 从指定资源版本开始订阅变更 |
| 种子 / 扩散包 | 本轮主动选中的软件包及因直接依赖种子而入选的软件包 |

### 1.4 功能边界

外部用户通过 Gateway 访问。Gateway 判断用户身份、工程角色和可写字段。API Server 校验对象是否符合业务约束并保存结果。构建集计算、任务调度、软件包编译、制品发布和删除清理由对应组件执行。创建 Build 成功只表示资源已受理。

## 2. 功能架构

### 2.1 功能组成

组件通过身份核验后，按资源作用域查询或提交变更。写入经过业务校验和版本检查，调用方再通过读取或订阅确认状态。归档操作还需要核对源任务和历史快照。

### 2.2 功能清单

功能编号由组件、功能域和域内序号组成，例如 `API-RESOURCE-001`。编号独立于章节顺序。支持情况描述当前实现范围，部署验收见第 8 章。

| 功能编号 | 一级功能 | 二级功能 | 支持情况 |
| --- | --- | --- | --- |
| [API-RESOURCE-001](#api-resource-001) | 资源访问 | 组件认证与接口发现 | 已支持 |
| [API-RESOURCE-002](#api-resource-002) | 资源访问 | 资源寻址与工程隔离 | 已支持 |
| [API-RESOURCE-003](#api-resource-003) | 资源访问 | 写入、并发与删除 | 已支持 |
| [API-QUERY-001](#api-query-001) | 查询与订阅 | 条件查询与字段投影 | 已支持 |
| [API-QUERY-002](#api-query-002) | 查询与订阅 | 排序与分页 | 已支持 |
| [API-QUERY-003](#api-query-003) | 查询与订阅 | Job 与 Runner 订阅 | 仅 Job 和 Runner |
| [API-PROJECT-001](#api-project-001) | 工程与构建 | 工程配置和成员保护 | 已支持 |
| [API-PROJECT-002](#api-project-002) | 工程与构建 | 固定源码快照 | 已支持 |
| [API-BUILD-001](#api-build-001) | 工程与构建 | 创建构建与目标准入 | 已支持 |
| [API-BUILD-002](#api-build-002) | 工程与构建 | 构建结果、依赖图与发布状态 | 已支持，需核对部署版本 |
| [API-BUILD-003](#api-build-003) | 工程与构建 | 构建中止、删除与目标释放 | 已支持 |
| [API-JOB-001](#api-job-001) | 任务与节点 | 任务创建与状态保护 | 已支持 |
| [API-JOB-002](#api-job-002) | 任务与节点 | 主动中止任务 | 已支持 |
| [API-JOB-003](#api-job-003) | 任务与节点 | 任务归档与清理 | 已支持 |
| [API-RUNNER-001](#api-runner-001) | 任务与节点 | Runner 生命周期 | 已支持 |
| [API-CONFIG-001](#api-config-001) | 配置与身份 | 配置和脚本管理 | 已支持 |
| [API-IAM-001](#api-iam-001) | 配置与身份 | IAM 账号资源管理 | 需启用 IAM |
| [API-IAM-002](#api-iam-002) | 配置与身份 | 注册、认证与个人凭据 | 需启用 IAM |
| [API-OPS-001](#api-ops-001) | 运行保障 | 启动与可用性检查 | 已支持 |
| [API-OPS-002](#api-ops-002) | 运行保障 | 错误处理与恢复 | 已支持 |

### 2.3 外部依赖

| 依赖 | 用途 | 不可用时的影响 |
| --- | --- | --- |
| etcd | Job、Runner 和变更订阅 | 任务、节点读写和订阅受影响 |
| Elasticsearch（ES） | 工程资源、构建准入、归档、配置和 IAM | 对应业务操作失败，已有探针可能仍通过 |
| 组件客户端 CA | 校验内部组件证书 | 无法确认身份时拒绝业务访问 |

## 3. 功能规格

EBS 路径均相对于 `/apis/ebs/v1`。本文以 `P` 表示 `/projects/{project}`。子资源路径接在具名对象之后，例如 `P/builds/{name}/abort`。ES 代表 Elasticsearch。

### 3.1 资源访问

<a id="api-resource-001"></a>

#### 3.1.1 组件认证与接口发现

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-RESOURCE-001` |
| 使用对象 | 内部组件 |
| 触发方式 | 建立连接并查询 API 发现入口 |
| 前置条件 | 已建立受信 TLS 连接，业务接口需有效组件身份 |
| 输入 | 客户端证书、发现路径 |
| 输出与后置条件 | 返回已安装的 API 组及资源能力 |
| 异常处理 | 证书无效或身份未获授权时拒绝请求 |
| 验收标准 | [API-AC-001](#api-ac-001)、[API-AC-002](#api-ac-002) |

**业务规则**

默认 HTTPS 端口为 8443。常规部署须配置 `--internal-client-ca-file`。客户端证书须由受信 CA 签发，用途仅为 `clientAuth`，URI SAN 对应以下组件之一。

| 组件 | URI SAN |
| --- | --- |
| Gateway | `spiffe://eulermaker/internal/ebs-gateway` |
| Controller Manager | `spiffe://eulermaker/internal/controller-manager` |
| Scheduler | `spiffe://eulermaker/internal/scheduler` |

- 使用 `GET /apis` 和 `GET /apis/ebs/v1` 发现已安装的资源及支持的操作。启用 IAM 后可查询 `GET /apis/iam.ebs/v1`。内部认证接口独立注册，不通过资源发现公开。
- 正常认证模式下，匿名访问仅允许第 4.2 节列出的三个精确探针 GET 路径。用户 JWT、PAT 和自定义身份头不能替代组件证书。
- 当前普通资源操作尚未按组件细分权限。表中的调用职责不构成服务端最小权限策略。PAT 和 OAuth 内部操作额外要求 Gateway 身份。
- `--insecure-allow-unauthenticated-clients=true` 会关闭上述内部身份检查，包括 PAT 和 OAuth 的 Gateway 限制，仅适用于隔离开发环境。

<a id="api-resource-002"></a>

#### 3.1.2 资源寻址与工程隔离

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-RESOURCE-002` |
| 使用对象 | 内部组件 |
| 触发方式 | 按工程或全局路径读取资源 |
| 前置条件 | 调用方通过组件认证 |
| 输入 | 资源类型、工程、名称与子资源 |
| 输出与后置条件 | 返回目标作用域中的资源或集合 |
| 异常处理 | 路径与筛选范围冲突时不返回其他工程的对象 |
| 验收标准 | [API-AC-003](#api-ac-003) |

**业务规则**

| 资源 | 集合路径 | 存储 | Watch | 具名对象子资源 |
| --- | --- | --- | --- | --- |
| Project | `/projects` | ES | 否 | `status` |
| Snapshot | `P/snapshots` | ES | 否 | `status` |
| Build | `P/builds` | ES | 否 | `status`、`abort`、`release-admission` |
| BuildInfo | `P/buildinfos` | ES | 否 | `status` |
| BuildGraph | `P/buildgraphs` | ES | 否 | `status` |
| RpmRepo | `P/rpmrepos` | ES | 否 | `status` |
| Job | `P/jobs` | etcd | 是 | `status`、`abort`、`archive`、`finalizers` |
| 历史 Job | `P/oldjobs` | ES | 否 | `finalizers` |
| Runner | `/runners` | etcd | 是 | `status`、`jobs` 查询入口 |
| Config | `/configs` | ES | 否 | 无 |
| Script | `/scripts` | ES | 否 | 无 |

工程内的七类集合还支持去掉 `P` 前缀跨工程列举，例如 `GET /jobs`。具名对象按工程寻址。工程路径确定命名空间，查询条件不能扩大该范围。历史 Job 复用 Job 和 JobList 类型，只提供查询、删除及专用清理入口，不能通过普通 POST、PUT 或 PATCH 写入历史快照。

<a id="api-resource-003"></a>

#### 3.1.3 写入、并发与删除

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-RESOURCE-003` |
| 使用对象 | 资源写入方 |
| 触发方式 | 创建、更新或删除对象 |
| 前置条件 | 目标支持所选操作 |
| 输入 | 资源对象、补丁、版本或删除前置条件 |
| 输出与后置条件 | 返回写入结果或已登记的删除意图 |
| 异常处理 | 拒绝过期版本，已有状态不得被普通更新覆盖 |
| 验收标准 | [API-AC-005](#api-ac-005) |

**业务规则**

| 场景 | 调用约定 | 结果与限制 |
| --- | --- | --- |
| 创建 | 对支持创建的集合 POST 对象 | 校验名称、作用域、必填字段及引用，应用资源默认值。已存在的同名对象不会被覆盖 |
| 普通更新 | 对具名对象 PUT 或 PATCH | 有状态子资源的对象保留已有状态。禁止借普通更新绕过不可变字段约束 |
| 状态更新 | 对支持的 `/{name}/status` 提交更新 | 保留原有业务配置，校验阶段、终态及资源专属约束。BuildGraph 的节点按 AS-08 处理 |
| 并发写入 | 读取最新对象，使用服务端返回的 `metadata.resourceVersion` | 版本冲突返回 409。重新读取后重算变更，不能把旧候选对象直接套用到新版本 |
| 删除 | 使用 DELETE，敏感操作携带 UID 和版本前置条件 | 有 finalizer 时先设置 `deletionTimestamp`。收到成功响应后仍可能查询到对象，直到清理完成 |

通用资源请求体上限为 5 MiB。专用操作可使用更小的限制。资源版本由所属存储生成，客户端应作为不透明值使用，不跨资源、跨存储比较。请求超时或连接中断后，先按工程、名称和 UID 查询实际结果，再决定是否重试。

### 3.2 查询与订阅

<a id="api-query-001"></a>

#### 3.2.1 条件查询与字段投影

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-QUERY-001` |
| 使用对象 | 资源查询方 |
| 触发方式 | 按条件检索并裁剪返回字段 |
| 前置条件 | 使用目标资源支持的查询条件 |
| 输入 | 标签、字段选择器和投影路径 |
| 输出与后置条件 | 仅返回匹配对象及选定字段 |
| 异常处理 | 不支持的投影返回 400 |
| 验收标准 | [API-AC-003](#api-ac-003)、[API-AC-004](#api-ac-004) |

**业务规则**

- `labelSelector` 可按标签值、集合或键是否存在筛选。多个条件与工程范围共同生效。ES 查询不识别的字段或操作符返回 400。
- `fieldSelector` 按资源支持的字段筛选。例子包括 Build 的 `status.phase`、`status.stage`，RpmRepo 的 `status.release.phase`，Job 的 `status.runner`。BuildGraph 没有阶段字段。
- GET 和 List 的 JSON 响应可先用 `includeFields` 选择字段，再用 `excludeFields` 排除字段。字段路径相对于单个对象，列表保留顶层分页信息。字段投影不改变匹配的对象集合。
- Watch 和非 JSON 表格响应不支持字段投影。客户端更新前应读取写入所需的完整对象，避免把投影中缺失的字段误当作空值。

例如，以下请求列出工程 demo 中正在处理的构建，只返回用于定位和观察进度的字段。

```http
GET /apis/ebs/v1/projects/demo/builds?fieldSelector=status.phase%3DProcessing&includeFields=metadata.name,status.phase,status.stage&limit=20
```

<a id="api-query-002"></a>

#### 3.2.2 排序与分页

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-QUERY-002` |
| 使用对象 | 分页查询方 |
| 触发方式 | 请求首个结果页或续页 |
| 前置条件 | 集合支持所请求的排序方式 |
| 输入 | 页大小、排序字段和续页令牌 |
| 输出与后置条件 | 返回有序结果及可用的下一页令牌 |
| 异常处理 | 令牌与原查询不符时拒绝续页 |
| 验收标准 | [API-AC-004](#api-ac-004)、[API-AC-013](#api-ac-013) |

**业务规则**

| 场景 | 行为 |
| --- | --- |
| ES 资源列表 | 默认按创建时间倒序，同一时间按文档 ID 倒序。分页通过 PIT 和 `search_after` 保持查询视图，客户端使用 `metadata.continue` 读取下一页 |
| 工程 Job 排序列表 | `GET P/jobs?sortBy=-status.startTime&limit=20`。排序模式要求 limit 为 1～100。无开始时间时使用创建时间，同一时间按 Job 名升序 |
| 排序 Job 续页 | 保持原查询条件并使用服务端返回的 continue。不能另行指定资源版本、修改排序参数或同时发起 Watch |
| 历史 Job | 支持工程内和全局分页，不接受非空 `resourceVersion`、`resourceVersionMatch` 或启用 Watch 的查询 |

分页令牌不可自行拼接。查询条件改变或令牌失效时应重新列举。ES 对象的版本用于单对象并发控制，不提供从该版本开始的事件流。

<a id="api-query-003"></a>

#### 3.2.3 Job 与 Runner 订阅

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-QUERY-003` |
| 使用对象 | Scheduler、Controller Manager、Gateway |
| 触发方式 | 列举后订阅任务或节点变化 |
| 前置条件 | 已列举资源并取得当前版本 |
| 输入 | 订阅路径、起始版本和超时参数 |
| 输出与后置条件 | 返回资源变更事件，专用入口仅返回指定节点任务 |
| 异常处理 | 版本过期需重新列举，非法专用查询返回 400 |
| 验收标准 | [API-AC-012](#api-ac-012)、[API-AC-013](#api-ac-013) |

**业务规则**

调用方先列举当前对象，记录列表的资源版本，再以该版本订阅变化。连接中断时从已处理的版本恢复。版本已过期时重新列举。Scheduler 可使用全局 Job 和 Runner 集合，单个 Runner 使用以下专用入口。

```http
GET /apis/ebs/v1/runners/runner-a/jobs?watch=true&timeoutSeconds=120&allowWatchBookmarks=true
```

API Server 校验 Runner 名称并强制加入 `status.runner=runner-a` 过滤条件。该入口只接受 `watch`、`resourceVersion`、`timeoutSeconds`、`allowWatchBookmarks`、`includeFields`、`excludeFields`。后两项仅用于普通读取。

**跨组件限制**　Gateway 的参数检查还允许 `limit`、`continue`、`resourceVersionMatch` 和 `labelSelector`，当前 API Server 专用入口收到这些参数会返回 400。调用方也不能传入自定义 `fieldSelector`。该限制不适用于普通工程 Job 列表。

### 3.3 工程与构建

<a id="api-project-001"></a>

#### 3.3.1 工程配置和成员保护

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-PROJECT-001` |
| 使用对象 | Gateway、Controller Manager |
| 触发方式 | 提交工程配置或成员变更 |
| 前置条件 | 目标已配置，账号联动校验需启用 IAM |
| 输入 | 发行版、架构、成员、用途和制品实例 |
| 输出与后置条件 | 保存合法工程，按 owner 分别核算配额 |
| 异常处理 | 拒绝非法角色、超额新增或移除最后一名有效 owner |
| 验收标准 | [API-AC-006](#api-ac-006)、[API-AC-007](#api-ac-007) |

**业务规则**

| 对象 | 规则 | 拒绝或保护行为 |
| --- | --- | --- |
| 工程目标 | 发行版和目标架构须符合 `Config/build-target`，制品服务实例须符合服务配置 | 不支持的目标拒绝写入。创建后 `spec.distro` 不可变 |
| 成员 | `ebs.io/member-user.<username>` 取值为 `owner` 或 `builder`，允许多个 owner | 缺少 owner 或成员格式非法时拒绝写入。启用 IAM 后还检查新增 owner 的有效性和配额 |
| 工程配额 | 每个 owner 分别占用一个工程名额，builder 不占用。配额为 0 时无新增名额，未设置时不限 | 超限返回 403，原因 `ProjectQuotaExceeded`。减少配额不追溯删除已有工程 |
| 最后一名有效 owner | 启用 IAM 后，检查工程移除或降级成员、停用或删除用户对工程的影响 | 不允许工程失去最后一名有效 owner。涉及有效性保护时可返回 `LastProjectOwner` |
| 构建用途 | 工程用途标签 `ebs.io/build-purpose` 可缺省或为 `gating` | 创建 Build 时从工程固化用途，普通工程会清除调用者伪造的用途。已有 Build 不随工程变更 |

<a id="api-project-002"></a>

#### 3.3.2 固定源码快照

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-PROJECT-002` |
| 使用对象 | Snapshot Controller |
| 触发方式 | 创建源码快照并记录解析进度 |
| 前置条件 | 已有工程及源码声明 |
| 输入 | 仓库、提交、克隆地址和多源码清单 |
| 输出与后置条件 | 保存已解析的源码版本及状态 |
| 异常处理 | 拒绝覆盖已确认的来源信息 |
| 验收标准 | [API-AC-019](#api-ac-019) |

**业务规则**

| 对象 | 规则 | 拒绝或保护行为 |
| --- | --- | --- |
| 源码快照 | Snapshot 的 spec 创建后不可改写。状态按仓库记录固定提交、克隆地址、清单和多源码解析结果 | 已确认的主仓提交及克隆地址、已记录的清单不能被后续状态覆盖。校验源码引用与清单的一致性 |

<a id="api-build-001"></a>

#### 3.3.3 创建构建与目标准入

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-BUILD-001` |
| 使用对象 | Gateway、构建提交方 |
| 触发方式 | 为指定工程及架构创建 Build |
| 前置条件 | 工程和目标架构有效，按类型检查基线 |
| 输入 | 构建类型、架构、软件包范围和发布选项 |
| 输出与后置条件 | 受理后创建 Pending 构建 |
| 异常处理 | 目标忙返回 409，缺少全量基线返回 412 |
| 验收标准 | [API-AC-008](#api-ac-008)、[API-AC-009](#api-ac-009) |

**业务规则**

创建 Build 前，目标架构须同时存在于工程和对应发行版的构建目标配置。Build 使用规范的小写 UUID 名称。创建后初始阶段为 `Pending`，目标和类型标签需与 spec 一致。

| 构建类型 | 创建时的软件包范围 | 基线、并发和发布 |
| --- | --- | --- |
| `full` | 清空调用方提交的 packages | 参与目标互斥，无需已有全量基线 |
| `incremental` | 创建时清空 packages，由 Build Controller 在 Pending 阶段固化增量种子 | 参与目标互斥，要求可用全量基线 |
| `specified` | 至少一个仓库名或 `仓库/根目录文件.spec` | 参与目标互斥，要求可用全量基线 |
| `single` | 至少一个指定条目。使用 Git ref 覆盖时仅允许一个条目且须提供完整 `refs/...` | 不占用非单包构建目标，必须省略 `spec.publish` |

对非单包构建，未指定 `spec.publish` 时默认为 true。同一工程和架构同时最多接受一个非终态非单包构建，不同目标可并行。增量和指定增量要求同目标存在未进入删除流程、`phase=Success` 且 `stage=publish` 的全量构建，否则返回 412 和 `FullBuildRequired`。目标忙时返回 409。全量基线准入检查与控制器随后选择直接基准是两个步骤。

<a id="api-build-002"></a>

#### 3.3.4 构建结果、依赖图与发布状态

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-BUILD-002` |
| 使用对象 | BuildInfo、RpmRepo 等控制器 |
| 触发方式 | 保存逐包结果、依赖关系或发布状态 |
| 前置条件 | 已创建对应构建，建图须有有效的 BuildInfo 归属 |
| 输入 | 逐包状态、图节点、触发种子或仓库状态 |
| 输出与后置条件 | 可分别读取构建结果、依赖关系和入仓情况 |
| 异常处理 | 拒绝非法结果、图结构及不可变字段变更 |
| 验收标准 | [API-AC-011](#api-ac-011)、[API-AC-023](#api-ac-023) |

**业务规则**

| 关联对象 | 写入与查询约束 |
| --- | --- |
| BuildInfo | 构建镜像必填且不可变。按来源键记录 spec 结果，已解析条目使用 `仓库/文件.spec`。校验结果状态、spec 名唯一性和非负派发次数。终态不能切换到其他阶段 |
| BuildGraph | 同工程同名 BuildInfo 是控制型 owner，创建时核对 UID。节点集合可以为空对象。入边必须引用图内节点，出边与构建、安装入边的数量一致。允许环和自环 |
| 图更新 | 使用图自身的资源版本。节点集合、版本、初始构建入边、原有破环点和既有安装边受保护。运行中允许补充安装边、对应出边及新增破环点 |
| 增量扩散 | 可选 `triggerSeeds` 保存有序、去重的原始种子名，只能引用图中其他无触发种子的节点，创建后不可变。`Skipped` 结果要求 `dispatchCount=0`。是否跳过由 BuildInfo Controller 判定 |
| RpmRepo | 过程仓基线的 `repositoryUID` 与 `contentURL` 必须成对提供。通过 `status.repository` 查询过程仓及来源 Job，通过 `status.release` 查询发布结果。Job 完成不等于产物已经入仓 |

<a id="api-build-003"></a>

#### 3.3.5 构建中止、删除与目标释放

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-BUILD-003` |
| 使用对象 | Gateway、Build Controller |
| 触发方式 | 请求中止或删除构建，清理时释放目标 |
| 前置条件 | 已定位目标构建并满足操作阶段要求 |
| 输入 | 构建名称，释放准入限制还需 UID 和版本 |
| 输出与后置条件 | 返回中止结果、删除标记或准入释放确认 |
| 异常处理 | 有依赖或对象身份变化时拒绝对应操作 |
| 验收标准 | [API-AC-010](#api-ac-010)、[API-AC-020](#api-ac-020) |

**业务规则**

| 操作 | 前置条件 | 可观察结果 |
| --- | --- | --- |
| `POST P/builds/{name}/abort` | Build 处于 Pending、Prepared 或 Processing | 设置 Aborted 和结束时间。对已中止对象重复调用返回原对象，其他终态返回 409 |
| `DELETE P/builds/{name}` | Build 已终态 | 进入带 finalizer 的删除流程。非单包构建还须通过目标和基线保护检查 |
| `POST P/builds/{name}/release-admission` | 仅内部清理流程使用，提交顶层 `uid`、`resourceVersion`，对象须已终态并带删除标记 | 确认删除状态对基线查询可见后释放准入限制。身份、版本或可见性不满足时返回冲突。关联资源可能尚在清理 |

非单包构建删除时，目标上仍有活动构建、该基线仍被引用，或试图删除非最新的已发布构建，均可能返回 409。可根据 `BuildTargetBusy`、`BuildDependency`、`BuildNotLatestPublished` 区分原因。单包构建删除跳过目标互斥和跨构建基线检查，仍须满足终态约束。

### 3.4 任务与节点

<a id="api-job-001"></a>

#### 3.4.1 任务创建与状态保护

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-JOB-001` |
| 使用对象 | BuildInfo Controller、Scheduler、Gateway |
| 触发方式 | 创建任务、提交分配或更新执行状态 |
| 前置条件 | 构建输入、执行资源和脚本引用有效 |
| 输入 | Job 对象或状态更新 |
| 输出与后置条件 | 创建待执行任务，保存执行结果 |
| 异常处理 | 拒绝篡改固定输入或覆盖终态 |
| 验收标准 | [API-AC-021](#api-ac-021) |

**业务规则**

Job 创建时将 phase 和 stage 初始化为 Pending。API Server 校验构建输入、资源要求、脚本引用和源码计划。写入方应在创建时固定任务所用的脚本版本、制品实例与源码信息。

- 脚本引用需要对应的名称、UID 和资源版本。已有任务不得通过普通更新替换脚本观测结果、制品实例或源码计划。
- 工程保留周期使用 annotation `ebs.io/job-retention-period`。Job 使用同名 label 记录创建时的策略，拒绝同名 annotation。周期取正整数小时或天，例如 `24h`、`7d`，不接受 `0d` 或 `1d2h`。Job 创建后不得改变该标签。
- Job 的 `/status` 写入保留原有 spec 和受保护元数据。任务已进入 Succeeded、Failed 或 Aborted 后，迟到的执行结果不能覆盖终态。

<a id="api-job-002"></a>

#### 3.4.2 主动中止任务

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-JOB-002` |
| 使用对象 | Gateway、Controller Manager |
| 触发方式 | 向指定任务提交中止请求 |
| 前置条件 | 持有目标 Job 的当前 UID |
| 输入 | 工程名、任务名、UID 和可选原因 |
| 输出与后置条件 | 写入中止结果或返回已有终态 |
| 异常处理 | 新旧实例 UID 不一致返回 409 |
| 验收标准 | [API-AC-014](#api-ac-014) |

**业务规则**

调用 `POST P/jobs/{name}/abort` 时必须携带当前 Job UID，可选 reason 最长为 1024 个 Unicode 字符。请求体最多 16 KiB，只接受一个 JSON 对象。

```json
{
  "uid": "c1be76c1-e216-4ce9-b452-84878077d436",
  "reason": "Cancel superseded build"
}
```

| 目标状态 | 响应和副作用 |
| --- | --- |
| Pending、Running 且 UID 匹配 | 200，写入 Aborted、结束时间和中止消息 |
| 已终态且 UID 匹配 | 200，原样返回已有结果，不覆盖原消息和时间 |
| 同名对象已被重建 | 409，保留新对象 |
| 缺少 UID 或 reason 过长 | 422，任务不变 |
| 对象不存在 | 404 |

中止过程中遇到版本冲突会重新读取并核对 UID，最多尝试五次。API 返回 Aborted 后，实际执行进程的停止及环境清理由 Runner 和控制器继续处理。

<a id="api-job-003"></a>

#### 3.4.3 任务归档与清理

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-JOB-003` |
| 使用对象 | Controller Manager |
| 触发方式 | 归档终态任务、确认迁移或完成清理 |
| 前置条件 | 归档对象已终态且有结束时间 |
| 输入 | 任务身份、版本和保留或删除操作 |
| 输出与后置条件 | 可查询迁移结果和历史快照 |
| 异常处理 | 未确认归档时不得提前完成保留路径的源清理 |
| 验收标准 | [API-AC-015](#api-ac-015) |

**业务规则**

普通删除和保留历史记录是两种不同意图。非终态 Job 不能直接删除。首次归档要求任务已终态且有结束时间，所属 Build 存在并且没有进入删除流程。

| 方法与路径 | 功能 | 核验方式 |
| --- | --- | --- |
| `POST P/jobs/{name}/archive` | 记录保留意图，冻结源 Job，向历史存储写入快照 | 核对来源 UID 和快照内容，冲突时不得覆盖另一实例 |
| `GET P/jobs/{name}/archive` | 查询迁移结果 | 源 Job 已消失时仍可通过持久化记录确认迁移 |
| `PUT P/jobs/{name}/finalizers` | 完成源任务的清理步骤 | 保留路径须先确认快照，禁止未确认即移除源对象保护 |
| `GET/DELETE P/oldjobs/{name}` | 读取归档对象或发起历史删除 | 读取返回 Job，删除先登记意图 |
| `PUT P/oldjobs/{name}/finalizers` | 完成历史任务清理 | 源任务迁移未完成时拒绝提前清理 |

归档 POST 和两类 finalizers PUT 都要求嵌套前置条件。以下结构与 Build 的 `release-admission` 顶层参数不同。调用时替换为当前目标对象的实际值。

```json
{
  "preconditions": {
    "uid": "c1be76c1-e216-4ce9-b452-84878077d436",
    "resourceVersion": "12345"
  }
}
```

归档跨越 etcd 与 ES。响应丢失时，先查询迁移状态并核对 UID，再决定继续归档还是完成清理。不能仅因源 Job 返回 404 就判定归档成功。

<a id="api-runner-001"></a>

#### 3.4.4 Runner 生命周期

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-RUNNER-001` |
| 使用对象 | Gateway、Controller Manager |
| 触发方式 | 登记执行节点或更新节点状态 |
| 前置条件 | 已获得节点身份与实例信息 |
| 输入 | 名称、实例 ID、类型、架构及状态 |
| 输出与后置条件 | 创建离线节点，支持状态维护和受限删除 |
| 异常处理 | 拒绝修改实例 ID 或删除在线节点 |
| 验收标准 | [API-AC-016](#api-ac-016) |

**业务规则**

| 操作 | 判定规则 |
| --- | --- |
| 注册 | 名称、执行类型、架构和实例 ID 必填。实例 ID 使用规范小写 UUID v4。类型和架构标签须与 spec 一致。初始状态为 Offline |
| 更新 | 实例 ID 不可替换。校验污点及标签的一致性。普通更新保留已有状态 |
| 上报 | 通过 `/status` 维护 Online、Offline、Evicted 等运行状态。Runner 是否允许修改目标对象由 Gateway 另行判定 |
| 删除 | 只允许删除 Offline 或 Evicted 节点。在线节点不得直接删除 |

### 3.5 配置与身份

<a id="api-config-001"></a>

#### 3.5.1 配置和脚本管理

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-CONFIG-001` |
| 使用对象 | 服务初始化流程、配置维护方 |
| 触发方式 | 启动时补齐默认项或提交配置变更 |
| 前置条件 | 配置存储可用 |
| 输入 | 配置或脚本名称、内容 |
| 输出与后置条件 | 补齐缺失默认项，保存通过校验的内容 |
| 异常处理 | 非法内容不覆盖原对象 |
| 验收标准 | [API-AC-017](#api-ac-017) |

**业务规则**

启动时按缺失创建 `Config/build-target`、`Config/build-resource`、`Config/services` 和 `Script/rpmbuild`。已有对象不会被新镜像内置内容覆盖。升级后应读取实际对象确认配置和脚本版本。

| 对象 | 校验或使用规则 |
| --- | --- |
| Config | 集群级对象。名称符合 DNS 子域规则，内容须为非空、不含 NUL 的 UTF-8 文本。三类内置配置额外执行严格 YAML 解析和业务校验 |
| build-target | 描述发行版及架构。Project 写入和 Build 创建会校验配置中是否存在所选目标 |
| build-resource | 校验各层级资源配置及合并后生效的资源要求 |
| services | 校验服务实例与访问地址。工程引用制品实例时核对配置 |
| Script | 集群级对象。内容须为非空、不含 NUL 的 UTF-8 文本。首行以 `#!` 指定绝对路径解释器，不接受带回车符的解释器行 |

Config 和 Script 的细节见 [Config 数据模型](../design/data-models~config.md)和 [Script 数据模型](../design/data-models~script.md)。Gateway 另行限制内置 Config 删除和脚本读写身份。

<a id="api-iam-001"></a>

#### 3.5.2 IAM 账号资源管理

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-IAM-001` |
| 使用对象 | Gateway |
| 触发方式 | 查询或更新用户和机器账号 |
| 前置条件 | 启用 IAM |
| 输入 | 用户资料、角色、配额或机器账号授权 |
| 输出与后置条件 | 维护账号公开信息和当前授权 |
| 异常处理 | 不得借公开资源操作读取私有凭据 |
| 验收标准 | [API-AC-006](#api-ac-006)、[API-AC-007](#api-ac-007)、[API-AC-022](#api-ac-022) |

**业务规则**

服务启动参数 `--enable-iam` 默认关闭。启用后安装 `/apis/iam.ebs/v1` 和 `/internal/iam/v1`，初始化 IAM 使用的 ES 索引，并启用工程 owner 与用户状态的联动保护。

| 资源路径 | 能力 | 约束 |
| --- | --- | --- |
| `/apis/iam.ebs/v1/users` | 管理用户公开资料、启用状态、系统角色和工程配额 | 私有凭据不进入普通资源响应。禁用或删除用户前检查其负责的工程 |
| `/apis/iam.ebs/v1/machineaccounts` | 管理 Runner、Service 机器账号、Token 有效期和授权范围 | 注册走内部接口。普通更新保留私有凭据。Service 工程范围和操作权限分别校验 |

Service 的 `projects` 可列出工程名，或单独使用 `["*"]`。权限包括 `projects:update`、`builds:create` 和 `builds:abort`。由 Gateway 根据当前账号授权判断实际请求，机器账号认证通过不代表具有任意资源访问权。

<a id="api-iam-002"></a>

#### 3.5.3 注册、认证与个人凭据

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-IAM-002` |
| 使用对象 | Gateway |
| 触发方式 | 提交注册、身份核验或凭据维护请求 |
| 前置条件 | 启用 IAM，PAT 和 OAuth 操作需 Gateway 身份 |
| 输入 | 认证方式及其对应的凭据或注册资料 |
| 输出与后置条件 | 返回核验结果、注册结果或凭据摘要 |
| 异常处理 | 拒绝混用不同认证方式的输入 |
| 验收标准 | [API-AC-002](#api-ac-002)、[API-AC-022](#api-ac-022) |

**业务规则**

以下路径相对于 `/internal/iam/v1`。这些接口供内部组件调用，用户登录和机器 Token 签发入口见 [Gateway 设计](../design/ebs-gateway.md)。

| 方法与路径 | 功能 | 结果与边界 |
| --- | --- | --- |
| `POST /users/register` | 密码注册或 OAuth 首次注册 | 校验身份与资料，处理用户名和外部身份冲突。禁止使用 credential 方式注册 |
| `POST /users/authenticate` | 密码、OAuth 身份或 PAT 核验 | 按 method 选择输入。OAuth 可返回需要注册，PAT 核验读取账号当前状态和角色 |
| `PUT /users/{name}/password` | 设置用户密码 | Gateway 负责验证改密调用者及当前密码，内部接口负责校验和保存新凭据 |
| `POST /users/{name}/credentials` | 创建 PAT | 仅在创建成功时返回明文，不接受调用方指定密钥、角色或工程权限 |
| `GET /users/{name}/credentials` | 列出凭据摘要 | 不返回可用于认证的明文 |
| `DELETE /users/{name}/credentials/{id}` | 撤销 PAT | 成功返回 204，目标凭据已不存在时也可安全重试 |
| `POST /machineaccounts/register` | 注册机器账号 | 保存公开资源和私有认证信息 |
| `POST /machineaccounts/authenticate` | 核验机器凭据 | 返回认证结果及签发所需账号信息，Gateway 负责生成 Token |

用户禁用期间 PAT 不可用。删除账号后，同名新账号不会继承旧凭据。OAuth 提供方交互、浏览器上下文和回调校验由 Gateway 处理，API Server 负责外部身份与本地用户的对应关系及唯一性。

### 3.6 运行保障

<a id="api-ops-001"></a>

#### 3.6.1 启动与可用性检查

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-OPS-001` |
| 使用对象 | 运维人员、部署系统 |
| 触发方式 | 启动服务、读取探针或验证依赖 |
| 前置条件 | 服务启动，按检查目标准备组件凭据 |
| 输入 | 探针、业务读取或指标请求 |
| 输出与后置条件 | 分别反映进程、依赖或业务路径的可用性 |
| 异常处理 | 单个探针成功不能证明全部存储可用 |
| 验收标准 | [API-AC-001](#api-ac-001)、[API-AC-018](#api-ac-018)、[API-AC-024](#api-ac-024) |

**业务规则**

| 检查方式 | 可验证内容 | 仍需另行验证 |
| --- | --- | --- |
| `GET /healthz`、`GET /livez` | 框架健康检查，包含 etcd 检查 | ES、IAM 和实际构建服务是否可用 |
| `GET /readyz` | 已注册就绪检查和启动钩子 | 构建目标占用恢复扫描是否已完成 |
| 读取 Config 和工程，列举 Job | 分别检查 ES、etcd 的业务读取 | 写权限、归档链路、外部服务可用性 |
| `GET /metrics` | 观察服务指标和构建目标占用冲突等 | 需要组件认证，不能按匿名探针接入 |

etcd 故障会影响 Job、Runner 及其 Watch。ES 故障会影响工程、构建准入、配置、历史任务和已启用的 IAM。归档依赖两种存储。运行时 ES 故障未必使就绪探针失败。

构建目标占用恢复在后台执行。占用状态无法确认时，运维人员应结合目标、Build UID、删除标记和恢复日志排查。单次超时不能证明原请求未落盘，也不能作为删除占用记录的依据。

<a id="api-ops-002"></a>

#### 3.6.2 错误处理与恢复

| 属性 | 规格 |
| --- | --- |
| 功能编号 | `API-OPS-002` |
| 使用对象 | 内部调用方 |
| 触发方式 | 读写失败、请求超时或订阅中断 |
| 前置条件 | 操作被拒绝、依赖失败或响应中断 |
| 输入 | 当前状态、操作条件和失败原因 |
| 输出与后置条件 | 返回可识别的错误或由调用方读回确认结果 |
| 异常处理 | 未知结果不能视为写入失败 |
| 验收标准 | [API-AC-005](#api-ac-005)、[API-AC-008](#api-ac-008)、[API-AC-018](#api-ac-018) |

**业务规则**

对于已收到响应的请求，按第 6 章区分参数错误、授权失败、状态冲突和依赖故障。网络中断时不得将未收到响应视为操作未生效。

## 4. 接口规格

### 4.1 对外接口

面向最终用户的 HTTP 入口由 [Gateway](../design/ebs-gateway.md) 提供。API Server 的服务接口面向内部调用方，外部客户端不能根据内部资源目录推断其可用权限。

### 4.2 内部接口

| 路径前缀 | 用途 | 约束 |
| --- | --- | --- |
| `/apis/ebs/v1` | 工程、构建、任务、节点和配置管理 | 资源目录见 [API-RESOURCE-002](#api-resource-002) |
| `/apis/iam.ebs/v1` | 用户和机器账号管理 | 启用 IAM 后可发现 |
| `/internal/iam/v1` | 注册、认证及凭据管理 | 独立接口，PAT 与 OAuth 要求 Gateway 身份 |
| `/healthz`、`/livez`、`/readyz`、`/metrics` | 探针与观测 | 仅前三个精确路径的 GET 可匿名访问 |

### 4.3 接口约束

| 操作 | 请求中用于核验对象的字段 |
| --- | --- |
| 普通更新和状态更新 | 使用读取目标时取得的对象版本，按各资源的更新约束提交 |
| Job 中止 | 顶层 `uid`，可选 `reason` |
| Build 释放准入限制 | 顶层 `uid` 和 `resourceVersion` |
| Job 归档及两类 finalizers 更新 | `preconditions.uid` 和 `preconditions.resourceVersion` |

## 5. 规格与限制

### 5.1 功能支持范围

| 能力 | 支持情况 | 边界 |
| --- | --- | --- |
| 工程内资源查询与跨工程列举 | 已支持 | 跨工程集合不能代替具名对象的工程路径 |
| 资源 Watch | 部分支持 | Job 和 Runner 支持，ES 资源不支持 |
| 字段投影 | 部分支持 | JSON GET 和 List，排除 Watch 和表格响应 |
| 内置 IAM | 已支持，默认关闭 | 须显式启用，owner 配额和有效性联动依赖 IAM |
| 按组件逐资源授权、持续 ES 就绪检查 | 暂不支持 | 需配合网络隔离和独立业务探测 |

### 5.2 数量与容量限制

| 项目 | 当前值 | 适用范围 |
| --- | --- | --- |
| 通用资源请求体 | 5 MiB | 专用操作另有限制 |
| Build 释放准入请求体 | 4 KiB | 单个 JSON 对象 |
| Job 中止、归档及 finalizers 写入请求体 | 16 KiB | 每次请求 |
| Job 中止原因 | 最长 1024 个 Unicode 字符 | reason 字段 |
| 工程 Job 排序分页 | 1～100 条 | 指定开始时间倒序时必须提供 limit |
| 非单包构建占用 | 每工程、每架构 1 个 | full、incremental、specified 共享 |

### 5.3 兼容性要求

按部署版本的资源发现结果检查支持的操作。升级涉及 `triggerSeeds` 和 `Skipped` 的控制器前，先部署支持这些字段和枚举值的 API Server。已有图缺少触发种子时保留原调度行为。旧客户端应能识别新状态，不能把跳过计作构建失败。

## 6. 异常处理与恢复

### 6.1 异常场景

| HTTP 状态 | 常见原因 | 调用方处理 |
| --- | --- | --- |
| 400 | 查询参数、字段投影、JSON 或专用操作前置条件格式错误 | 修正请求，核对接口专用参数 |
| 401、403 | 身份核验失败、组件未获授权、工程配额或最后 owner 保护 | 检查身份及 `details.causes`。TLS 握手失败可能没有 HTTP 响应 |
| 404 | 目标不存在或接口未安装 | 核对服务版本、工程、名称及 IAM 开关 |
| 409 | 同名创建、版本或 UID 冲突、目标忙、状态不允许操作 | 重新读取对象，按具体原因决定等待或重算 |
| 410 | 订阅版本或分页上下文失效 | 从列表起点重新读取，建立新订阅或分页上下文 |
| 412 | `FullBuildRequired` | 在相同工程和架构完成全量构建并发布后重试 |
| 413、422 | 通用请求过大或资源内容校验失败 | 缩小请求或依据字段错误修正对象 |
| 5xx 或网络中断 | 存储不可用、依赖超时或操作结果未知 | 读请求可退避重试，写请求先核对当前状态 |

### 6.2 恢复行为

- 状态冲突时重新读取对象，UID 改变即停止原操作。持有旧版本时不能直接重放更新。
- 创建或删除 Build 超时后先核对目标占用、构建状态和删除标记。归档结果不明时查询迁移状态并核对来源 UID。
- Watch 关闭后从已确认的版本重连，版本过期则重新列举。业务恢复应分别验证 Job、工程及启用的 IAM 接口。

## 7. 安全与权限

### 7.1 身份认证

常规部署以客户端证书识别组件。用户登录令牌由 Gateway 核验。内部组件不能依靠请求头声明自己是 Gateway。探针匿名豁免不覆盖子路径和指标入口。

### 7.2 权限矩阵

| 身份 | 普通业务 API | 内部 PAT 与 OAuth | 探针 GET |
| --- | --- | --- | --- |
| 已认证 Gateway | 允许 | 启用 IAM 时允许 | 允许 |
| 已认证 Controller Manager、Scheduler | 允许 | 拒绝 | 允许 |
| 未提供组件证书 | 拒绝 | 拒绝 | 仅精确路径 |

矩阵描述启用组件认证时的服务端检查。用户对某个工程是否有写权限由 Gateway 判定。普通业务 API 仍会执行对象和状态校验。

### 7.3 操作审计

排查跨组件操作时，从 Gateway 的请求记录定位调用主体，再按工程、资源名称和 UID 核对实际对象、事件时间与迁移结果。目标占用冲突指标可用于发现异常。资源当前状态和聚合指标不能还原完整的用户操作历史。

## 8. 验收标准

### 8.1 环境与判定

在隔离环境准备两个工程 p、q，两个可用架构，两个 Runner 和启用 IAM 的测试实例。除专门验证并发或重试的用例外，各用例应使用独立资源。所有写入均须通过读回对象核验结果。 每项用例均需核对响应和表中列出的副作用。拒绝写入时应读回目标，确认受保护数据未改变。

### 8.2 验收矩阵

| 验收编号 | 关联功能 | 操作 | 预期结果 |
| --- | --- | --- | --- |
| <a id="api-ac-001"></a>API-AC-001 | [API-RESOURCE-001](#api-resource-001)、[API-OPS-001](#api-ops-001) | 在正常认证模式下不带客户端证书访问健康探针、工程列表和指标 | 探针可访问，资源和指标不允许匿名访问 |
| <a id="api-ac-002"></a>API-AC-002 | [API-RESOURCE-001](#api-resource-001)、[API-IAM-002](#api-iam-002) | 分别使用 Gateway 和 Scheduler 的组件身份查询测试用户 PAT 列表 | 只有 Gateway 通过组件身份检查，响应不含凭据明文 |
| <a id="api-ac-003"></a>API-AC-003 | [API-RESOURCE-002](#api-resource-002)、[API-QUERY-001](#api-query-001) | 在 p、q 创建同名工程内对象，在 p 的列表中指定 q 的命名空间 | 不返回 q 的对象，跨工程列表可区分两个对象 |
| <a id="api-ac-004"></a>API-AC-004 | [API-QUERY-001](#api-query-001)、[API-QUERY-002](#api-query-002) | 分页查询 Build，选择名称和阶段，再排除阶段 | 返回对象保留名称，排除阶段，列表仍保留续页信息 |
| <a id="api-ac-005"></a>API-AC-005 | [API-RESOURCE-003](#api-resource-003)、[API-OPS-002](#api-ops-002) | 两个客户端基于同一版本分别更新同一 Config | 首次写入成功，第二次返回 409，先前更新未丢失 |
| <a id="api-ac-006"></a>API-AC-006 | [API-PROJECT-001](#api-project-001)、[API-IAM-001](#api-iam-001) | 为配额已满的用户增加 owner 角色，再尝试将其设为 builder | 增加 owner 被拒绝。其他条件合法时 builder 不消耗工程配额 |
| <a id="api-ac-007"></a>API-AC-007 | [API-PROJECT-001](#api-project-001)、[API-IAM-001](#api-iam-001) | 禁用唯一有效 owner，再增加另一有效 owner 后重试 | 首次受保护，第二次不再因该工程阻塞 |
| <a id="api-ac-008"></a>API-AC-008 | [API-BUILD-001](#api-build-001)、[API-OPS-002](#api-ops-002) | 无成功发布的全量基线时创建 incremental 和 specified | 两者均返回 412。相同目标完成全量发布后通过该项检查 |
| <a id="api-ac-009"></a>API-AC-009 | [API-BUILD-001](#api-build-001) | 并发创建同工程同架构的两个 full，再提交合法 single | 同目标仅一个 full 获准，single 不受该占用阻塞 |
| <a id="api-ac-010"></a>API-AC-010 | [API-BUILD-003](#api-build-003) | 对 Processing Build 中止两次，再尝试改回 Processing | 重复中止保留原结束时间，终态回退被拒绝 |
| <a id="api-ac-011"></a>API-AC-011 | [API-BUILD-002](#api-build-002) | 写入重复的 triggerSeeds、修改已有触发种子、提交派发次数为 1 的 Skipped | 三项分别被拒绝。合法的零派发 Skipped 可写入并读回 |
| <a id="api-ac-012"></a>API-AC-012 | [API-QUERY-003](#api-query-003) | 用 Runner 专用入口订阅两个 Runner 的任务，分别尝试传入 fieldSelector 和 limit | 每条订阅只返回本节点任务。两个额外参数各自触发 400 |
| <a id="api-ac-013"></a>API-AC-013 | [API-QUERY-002](#api-query-002)、[API-QUERY-003](#api-query-003) | 在工程 Job 列表按开始时间排序并翻页，再将排序参数用于 Watch | 正常分页顺序稳定，排序 Watch 返回 400 |
| <a id="api-ac-014"></a>API-AC-014 | [API-JOB-002](#api-job-002) | 对已重建的同名 Job 使用旧 UID 中止，再用当前 UID 中止并重复提交 | 旧 UID 返回 409，新实例只发生一次终态变更 |
| <a id="api-ac-015"></a>API-AC-015 | [API-JOB-003](#api-job-003) | 归档带结束时间的终态 Job，确认快照后完成源清理，再查归档状态 | 源 Job 消失后仍能核验迁移并读取历史快照 |
| <a id="api-ac-016"></a>API-AC-016 | [API-RUNNER-001](#api-runner-001) | 修改既有 Runner 的实例 ID，删除在线 Runner，再离线删除 | 前两项被拒绝，离线后可删除 |
| <a id="api-ac-017"></a>API-AC-017 | [API-CONFIG-001](#api-config-001) | 更新内置脚本后重启服务，另提交无有效解释器行的脚本 | 已有脚本未被覆盖，非法脚本被拒绝 |
| <a id="api-ac-018"></a>API-AC-018 | [API-OPS-001](#api-ops-001)、[API-OPS-002](#api-ops-002) | 分别模拟 ES 和 etcd 服务不可用，核对探针及对应资源请求 | 业务请求反映实际依赖故障，不能只依据 readyz 判定 ES 可用 |
| <a id="api-ac-019"></a>API-AC-019 | [API-PROJECT-002](#api-project-002) | 读取已确认提交的快照，分别修改主仓提交和已固定的源码清单 | 两次写入都被拒绝，读回快照仍保留原提交和清单 |
| <a id="api-ac-020"></a>API-AC-020 | [API-BUILD-003](#api-build-003) | 对已进入删除流程的终态构建先提交错误 UID，再用最新 UID 和版本释放准入限制 | 错误 UID 返回 409。满足基线可见性条件后释放成功，不解除其他构建的占用 |
| <a id="api-ac-021"></a>API-AC-021 | [API-JOB-001](#api-job-001) | 创建合法 Job，检查初始状态，完成任务后尝试写回 Running | 初始 phase 和 stage 均为 Pending，终态不能回退 |
| <a id="api-ac-022"></a>API-AC-022 | [API-IAM-001](#api-iam-001)、[API-IAM-002](#api-iam-002) | 启用 IAM，通过 Gateway 身份为测试用户创建、列出、撤销 PAT，再用该凭据认证 | 明文只在创建时返回，撤销后认证失败，公开账号响应中无私有凭据 |
| <a id="api-ac-023"></a>API-AC-023 | [API-BUILD-002](#api-build-002) | 提交只含 repositoryUID 的过程仓基线，再补齐有效 contentURL | 缺少配对字段的请求被拒绝，合法基线可读回，发布状态仍需独立确认 |
| <a id="api-ac-024"></a>API-AC-024 | [API-OPS-001](#api-ops-001) | 预置自定义配置和脚本，重启后逐项读取 | 已有内容保留，缺失的内置项得到补齐 |

## 9. 参考文档

- [Gateway 设计](../design/ebs-gateway.md)
- [API Server 设计](../design/ebs-apiserver.md)
- [资源模型](../design/data-models.md)
- [访问控制](../concepts/access-control.md)

回归测试入口包括[服务路由与投影](../../../backend/ebs-apiserver/pkg/server/)、[对象校验](../../../backend/ebs-apiserver/pkg/apis/ebs/validation/)、[资源生命周期](../../../backend/ebs-apiserver/pkg/registry/ebs/)、[IAM](../../../backend/ebs-apiserver/pkg/iam/) 和 [ES 存储](../../../backend/ebs-apiserver/pkg/storage/esstore/)。真实证书链、双存储故障、跨副本并发与重启恢复还需部署环境验收。
