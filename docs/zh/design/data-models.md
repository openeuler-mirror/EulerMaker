# EulerMaker 数据模型与 API 约定

中文 | [English](../../en/design/data-models.md)

## 概述

本文说明 EBS 资源的字段语义、作用域、状态归属和跨组件约束，不作为完整 Schema 的手工副本。公共结构以 [api/ebs/v1](../../../api/ebs/v1) 和 [api/iam/v1](../../../api/iam/v1) 为准，对外可访问接口以 Gateway 生成的 OpenAPI 为准。本文 EBS 资源使用 `apiVersion: ebs/v1`；IAM 资源及其校验边界见 [API Server 设计](ebs-apiserver.md)。

## 公共 API 约定

- **输入与观测分离**：`spec` 表达输入，`status` 记录组件观测和执行结果；主资源与 `/status` 的允许修改范围由 API Server 按资源校验，Gateway 可以进一步收紧对外方法。
- **身份与版本分离**：名称用于定位，UID 区分同名重建，resourceVersion 用于条件写入。客户端把 resourceVersion 当作不透明值，不比较不同对象或存储的版本大小，也不用 generation 替代并发保护。
- **删除与完成分离**：deletionTimestamp 表示进入删除流程，finalizer 表示仍需完成清理；业务终态不代表物理删除或外部操作排空。
- **Condition 与 phase 分工**：phase 表示对象主流程，Condition 表示具体判断及原因。Condition 是否足以确认外部操作，由对应资源的检查点和状态校验协议决定，不是所有对象的通用事务凭证。
- **列表约定集中维护**：List 类型统一使用 TypeMeta、ListMeta 与 items；items 的元素类型与资源对应，不在每个资源章节重复声明相同包装。

默认值、不可变字段及创建/更新校验由各资源章节说明；写入确认、投影查询、删除与存储版本细节见 [API Server 设计](ebs-apiserver.md)。

---

## 通用元数据

每个顶层资源内嵌 `metav1.TypeMeta` 和 `metav1.ObjectMeta`：

```go
metav1.TypeMeta   `json:",inline"`     // apiVersion + kind
metav1.ObjectMeta `json:"metadata,omitempty"`
```

| 字段 | Go 类型 | JSON | 说明 |
|------|---------|------|------|
| `apiVersion` | string | `apiVersion` | `ebs/v1` |
| `kind` | string | `kind` | Project / Snapshot / Build / BuildInfo / BuildGraph / BuildResult / RpmRepo / Config / Script / Job / Runner |
| `name` | string | `name` | 资源名称。Project/Runner/Config/Script 为集群内唯一；Snapshot/Build/BuildInfo/BuildGraph/BuildResult/RpmRepo/Job 在所属 Project 内唯一。Project 名需满足 DNS1123 label 约束，只能使用小写字母、数字和 `-`；`default` 是系统保留名称，不能用于 Project |
| `uid` | string | `uid` | 系统生成的唯一 ID |
| `resourceVersion` | string | `resourceVersion` | 乐观锁版本号 |
| `generation` | int64 | `generation` | spec 变更递增 |
| `creationTimestamp` | Time | `creationTimestamp` | 创建时间 |
| `labels` | map[string]string | `labels` | 查询/筛选标签；系统保留标签见 [EulerMaker 标签约定](./labels.md) |
| `annotations` | map[string]string | `annotations` | 非标识元数据 |
| `deletionTimestamp` | Time | `deletionTimestamp` | 删除标记时间 |
| `finalizers` | []string | `finalizers` | 删除前清理操作 |

List 资源内嵌 `metav1.TypeMeta` 和 `metav1.ListMeta`：

```go
metav1.TypeMeta `json:",inline"`
metav1.ListMeta `json:"metadata,omitempty"`
Items           []Xxx `json:"items"`
```

常用 List 类型的元素对应关系如下；BuildGraph、Config 和 Script 的 List 遵循相同规则。

| List 类型 | items 元素 |
| --- | --- |
| <a id="projectlist"></a>`ProjectList` | `Project` |
| <a id="snapshotlist"></a>`SnapshotList` | `Snapshot` |
| <a id="buildlist"></a>`BuildList` | `Build` |
| <a id="buildinfolist"></a>`BuildInfoList` | `BuildInfo` |
| <a id="rpmrepolist"></a>`RpmRepoList` | `RpmRepo` |
| <a id="joblist"></a>`JobList` | `Job` |
| <a id="runnerlist"></a>`RunnerList` | `Runner` |

Project 下的子资源使用嵌套路由，路径中的 `{project}` 是 Snapshot、Build、BuildInfo、BuildGraph、BuildResult、RpmRepo、Job 的唯一项目归属来源。Config 和 Script 为集群级资源。

调度器和控制器可使用全局系统 API 跨 Project list 大部分对象。在 Project 级资源中，只有 Job 的全局 API 支持 watch。集群级资源 Runner 的 API 同样支持 list/watch。用户侧和项目侧调用使用 Project API。

当前 apiserver 基于 `GenericAPIServer` 实现，Project API 会在服务端重写到 scoped storage 路径，因此 Project 名必须满足 DNS1123 label 约束。需要展示带点号、空格或大小写的项目名时，使用 `Project.spec.displayName`。

| 子资源 | Project API | 全局 API | 主存储 | 对象定位 |
|--------|-------------|----------|--------|----------|
| Snapshot | `/apis/ebs/v1/projects/{project}/snapshots` | `/apis/ebs/v1/snapshots` | Elasticsearch | `ebs-snapshots` / `{project}/{name}` |
| Build | `/apis/ebs/v1/projects/{project}/builds` | `/apis/ebs/v1/builds` | Elasticsearch | `ebs-builds` / `{project}/{name}` |
| Job | `/apis/ebs/v1/projects/{project}/jobs` | `/apis/ebs/v1/jobs` | etcd | `/registry/ebs/jobs/{project}/{name}` |
| BuildInfo | `/apis/ebs/v1/projects/{project}/buildinfos` | `/apis/ebs/v1/buildinfos` | Elasticsearch | `ebs-buildinfos` / `{project}/{name}` |
| BuildGraph | `/apis/ebs/v1/projects/{project}/buildgraphs` | `/apis/ebs/v1/buildgraphs` | Elasticsearch | `ebs-buildgraphs` / `{project}/{name}` |
| BuildResult | `/apis/ebs/v1/projects/{project}/buildresults` | 不提供 | Elasticsearch | `ebs-buildresults` / `{project}/{name}` |
| RpmRepo | `/apis/ebs/v1/projects/{project}/rpmrepos` | `/apis/ebs/v1/rpmrepos` | Elasticsearch | `ebs-rpmrepos` / `{project}/{name}` |
| Config | 不提供 | `/apis/ebs/v1/configs` | Elasticsearch | `ebs-configs` / `{name}` |

表中 Elasticsearch 对象定位格式为“索引 / 文档 ID”。Project scoped 对象统一使用 `{project}/{name}` 作为文档 ID；Job 使用相同层级的 etcd key。只有 Job 和 Runner 存入 etcd 并提供 list/watch。

---

## 结构体总览

```
主资源: Project Snapshot Build BuildInfo BuildGraph BuildResult RpmRepo Config Script Job Runner
列表类型: ProjectList SnapshotList BuildList BuildInfoList BuildGraphList BuildResultList RpmRepoList ConfigList ScriptList JobList RunnerList
辅助结构体: ProjectSpec ProjectStatus SnapshotSpec SnapshotStatus
                  BuildSpec BuildStatus BootstrapRepo JobSpec JobStatus
                  BuildInfoSpec BuildInfoStatus SpecResults SpecResult MissingDep
                  BuildGraphStatus BuildGraphNode
                  BuildResultStatus
                  RpmRepoStatus
                  ConfigSpec PackageResourceConfig
                  RunnerSpec RunnerTaint RunnerStatus RunnerAddress RunnerInfo
                  ResourceRequirements Toleration
                  PackageRepo PackageRepoStatus VersionConstraint
```

---

## 一、Project（项目）

**API**: `/apis/ebs/v1/projects`  
**Elasticsearch**: 索引 `ebs-projects`，文档 ID `{name}`

工程数量配额按 `ebs.io/member-user.<username>=owner` 逐人统计，限制定义于 `iam.ebs/v1` 的 `User.spec.quota.projects`，
新注册用户显式设置为 20，缺失时不限制。共同所有者各占一个名额，builder 不占额度，所有工程类型使用同一计数口径，
实际删除并对 ES 查询可见后不再计入，不在 Project 中重复保存配额。采用查询计数的软配额，允许并发超额，详见
[用户工程数量配额](ebs-apiserver.md#user-project-quota)；Admin 可通过前端用户管理页面调整配额。

### Project

```go
type Project struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   ProjectSpec   `json:"spec,omitempty"`
    Status ProjectStatus `json:"status,omitempty"`
}
```

`metadata.annotations["ebs.io/artifacts"]` 指定 Project 使用的 Artifact Manager 实例，值须是 `Config/services` 的 `artifactManagers` 中已有的键；未设置时按 `default` 解释。创建 Project 或修改该 annotation 时，apiserver 实时读取 Config 确认实例存在；其他 Project 更新不重新校验。`/status` 更新不修改该 annotation。RpmRepo Controller 按该字段选择物化与发布请求的实例。

### Job 历史保留周期 <a id="project-job-retention"></a>

在 Project 上用可选注解设置该工程新建 Job 的历史清理期限：

```yaml
metadata:
  annotations:
    ebs.io/job-retention-period: "30d"
```

值为正整数加小写 `h`（小时）或 `d`（天），如 `12h`、`30d`，`1d` 等于 `24h`。从各 Job 的 `status.endTime` 起算，归档不重新计时。该值不影响执行超时，也不保护数据免于显式删除。修改或移除注解只影响后续新建的 Job，不回填已有 Job 或 OldJob。

未设置时沿用全局策略。全局 `archive` 模式下，未配置的 OldJob 不按时间自动清理；`delete` 模式下，工程配置不能延长全局删除期限。详见 [Job Controller 的到期判定](controller-manager~job-controller.md#job-retention)。

### ProjectSpec

一个 Project 对应一套发行版构建环境。`distro` 保存发行版标识，不保存镜像地址；所有构建目标共享该值，每个目标只指定架构。镜像映射继续由 `Config/build-target` 管理。构建互斥、增量基准和仓库发布范围统一为 Project + Arch，不从镜像名称推导发行版身份。

```go
type ProjectSpec struct {
    PackageURLTemplate string `json:"packageURLTemplate,omitempty"`
    DisplayName      string                     `json:"displayName,omitempty"`
    Description      string                     `json:"description,omitempty"`
    DefaultRef       string                     `json:"defaultRef,omitempty"`
    BuildPayload     string                     `json:"buildPayload,omitempty"`
    Distro           string                     `json:"distro,omitempty"`
    BuildArches      []string                   `json:"buildArches,omitempty"`
    PackageRepos     []PackageRepo              `json:"packageRepos,omitempty"`
    BootstrapRepos    []BootstrapRepo            `json:"bootstrapRepos,omitempty"`
}
```

| 字段 | Go 类型 | 必填 | 说明 |
|------|---------|------|------|
| `displayName` | string | 否 | 页面展示名称，默认使用创建时的 Project 名称 |
| `description` | string | 否 | 项目描述 |
| `defaultRef` | string | 否 | 默认完整 Git 引用，例如 `refs/heads/master`、`refs/tags/v1`；为空时默认 `refs/heads/master` |
| `buildPayload` | string | 否 | 构建环境参数，YAML 格式；`use_root`、`use_xz` 和 `unuse_gcc_secure` 是包仓库名列表，命中时向 Job payload 写入相应布尔标记；`unparsable_spec` 是 spec 名列表，仅供 BuildInfo Controller 组装依赖时使用 |
| `distro` | string | 是 | 工程统一的发行版标识，与 `Config/build-target.spec.content.targets` 的键精确匹配；不是镜像引用；创建后不可修改 |
| `buildArches` | []string | 是 | 非空构建架构列表；架构非空且唯一；Project 创建或该数组修改时，全部架构须存在于 `Config/build-target` 的对应 distro 下 |
| `packageURLTemplate` | string | 否 | HTTP(S) 仓库 URL 模板，路径中必须恰好包含一个 `{name}`；显式 URL 优先，省略 URL 时必须配置模板。API Server 校验但不展开；Build Controller 创建 Snapshot 时按路径段编码包名并补全 URL，不修改 Project，模板变更不影响已有 Snapshot。 |
| `packageRepos` | []PackageRepo | 否 | 包仓库列表；创建和更新时各条目 name 必须是单个非空路径段且在本 Project 内唯一，URL 或 ref 不同也不能使用同名条目 |
| `bootstrapRepos` | []BootstrapRepo | 否 | Project 默认使用的引导 RPM 仓库 |

`distro` 在 Project 创建后不可修改或删除；更新后的值与原值不一致时，apiserver 返回 `422 Invalid`，错误字段为 `spec.distro`。切换发行版环境必须创建新 Project，避免复用原工程的增量基准和稳定仓库。

创建 Project 或修改 `buildArches` 时，apiserver 校验发行版及架构的配置映射；未修改架构的更新不依赖当前目标配置。
错误返回与配置读取边界见 [Project 与 Build 的配置校验](data-models~config.md#251-project-与-build)。

```yaml
spec:
  distro: openEuler-24.03-LTS-SP4
  buildArches:
    - x86_64
    - aarch64
  buildPayload: |
    timeout_seconds: 21600
```

`buildPayload.timeout_seconds` 指定工程内每个 Job 的执行超时，适用于所有构建类型。取值为正整数，单位为秒，默认 7200 秒（2 小时）。示例中每个 Job 最多执行 6 小时，调度等待和执行结束后的产物上传不计入该时间。这不是整次 Build 的总时限。

### ProjectStatus

```go
type ProjectStatus struct {
    Phase ProjectPhase `json:"phase,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `phase` | `ProjectPhase` | 公共 `ebs/v1` API 定义的稳定取值：`"Active"` / `"Terminating"` |

Project 不保存最新构建状态。调用方按 Project 路径查询 Build，通过 `ebs.io/target-arch` label 过滤，并使用默认的创建时间倒序和 `limit=1` 获取目标下最新 Build；构建状态以该 Build 的 `status` 为准。

---

## 二、Snapshot（快照）

**API**: `/apis/ebs/v1/projects/{project}/snapshots`  
**全局 API**: `/apis/ebs/v1/snapshots`  
**Elasticsearch**: 索引 `ebs-snapshots`，文档 ID `{project}/{name}`

### Snapshot

```go
type Snapshot struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   SnapshotSpec   `json:"spec,omitempty"`
    Status SnapshotStatus `json:"status,omitempty"`
}
```

### SnapshotSpec

```go
type SnapshotSpec struct {
    DefaultRef   string               `json:"defaultRef,omitempty"`
    PackageRepos []PackageRepo        `json:"packageRepos,omitempty"`
}
```

| 字段 | Go 类型 | 必填 | 说明 |
|------|---------|------|------|
| `defaultRef` | string | 否 | Build Controller 创建时复制 `Project.spec.defaultRef`，与 packageRepos 来自同一次 Project GET；非空时必须为完整 `refs/...`，Snapshot 侧不填充默认值 |
| `packageRepos` | []PackageRepo | 否 | 创建 Snapshot 时从同一 Project 复制：single 仅保留 Build.spec.packages 指定的仓库，其他类型复制全部；省略的 URL 使用 Project 模板补全并固定；仓库 ref 允许为空，不自动补齐 |

已存在的 Snapshot 不因 Project 变化而更新 defaultRef 或 packageRepos。Snapshot Controller 按 [PackageRepo](#packagerepo) 的提交选择规则解析，不回查 Project、不回写 spec。

### SnapshotStatus

```go
type SnapshotStatus struct {
    Phase               SnapshotPhase                `json:"phase,omitempty"`
    PackageRepoStatuses map[string]PackageRepoStatus `json:"packageRepoStatuses,omitempty"`
    Conditions          []metav1.Condition           `json:"conditions,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `phase` | `SnapshotPhase` | 公共 `ebs/v1` API 定义的稳定取值：`Pending` / `Processing` / `Active` |
| `packageRepoStatuses` | map[string]PackageRepoStatus | Snapshot Controller 根据 `spec.packageRepos` 写入的各包解析状态；成功记录 commit，失败记录包级 error |
| `conditions` | []metav1.Condition | 记录 Snapshot 整体异常；包级错误记录于 `packageRepoStatuses` |

---

## 三、Build（构建）

`metadata.name` 必须为标准小写、带连字符的 UUID（`8-4-4-4-12`，不限定 v4），由 apiserver 在创建和普通更新时校验；调用方保证名称不复用。

删除契约：apiserver 创建时加入 `metadata.finalizers` 中的 `ebs.io/build-cleanup`；DELETE 设置 `deletionTimestamp`，不改变构建 phase/stage。Build Controller 只清理直接创建的资源：删除并等待 BuildInfo，再清理 Snapshot/RpmRepo。BuildInfo 创建时加入 `ebs.io/buildinfo-cleanup`，由 BuildInfo Controller 清理 Job/OldJob 和 BuildGraph 后移除；BuildInfo 缺失时 Build Controller 继续处理其余直接子资源，不跨级清理。Job/OldJob 各自 finalizer 保留至归档或数据清理完成；RpmRepo finalizer 等待本 Build 的过程仓和发布仓清理，上层只等待，不直接清理文件。不新增删除状态枚举。完整协议见 [Build Controller 7.7](controller-manager~build-controller.md#77-build-删除与派生-api-资源清理)。

删除资格由 [apiserver 删除入口](ebs-apiserver.md#build-删除-finalizer) 定义；仅允许非发布成功的终态 Build，受理后再进入 finalizer 清理流程。

**API**: `/apis/ebs/v1/projects/{project}/builds`  
**全局 API**: `/apis/ebs/v1/builds`  
**Elasticsearch**: 索引 `ebs-builds`，文档 ID `{project}/{name}`

### Build

```go
type Build struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   BuildSpec   `json:"spec,omitempty"`
    Status BuildStatus `json:"status,omitempty"`
}
```

### BuildSpec

```go
type BuildSpec struct {
    BuildType          BuildType              `json:"buildType,omitempty"`
    Packages           []string               `json:"packages,omitempty"`
    Arch               string                 `json:"arch,omitempty"`
    Publish            *bool                  `json:"publish,omitempty"`
    Priority           *int64                 `json:"priority,omitempty"`
}
```

| 字段             | Go 类型 | 必填 | 说明 |
|----------------|---------|------|------|
| `buildType`    | BuildType | 是 | 公共 API 枚举：`"full"` / `"incremental"` / `"specified"` / `"single"` |
| `arch` | string | 是 | 必须属于 Project.spec.buildArches；创建后不可修改 |
| `priority` | *int64 | 否 | 所有构建类型均可设置，允许负数，值越大越优先；省略时 apiserver 按 Project 类型补齐并持久化：社区工程为 `5`，个人工程为 `0`；显式 `0` 等配置值原样保留。BuildInfo Controller 将其传递给每次派发的 `Job.spec.priority`；创建后不可修改 |
| `publish` | *bool | 否 | 仅非 single 允许设置；创建时省略由 apiserver 补为 `true`，显式 `false` 跳过正式发布但仍生成过程仓。single 必须省略，否则拒绝请求 |
| `packages` | []string | 条件必填 | `single`、`specified` 由用户指定，`incremental` 由 Build Controller 固化，`full` 为空。`仓库名` 选择全部 spec，`仓库名/文件名.spec` 仅选择该根目录文件。同仓库支持多选，重复项只构建一次，整仓优先 |

Build 只记录目标架构，不重复保存发行版标识。apiserver 使用同一次 Project 读取完成架构归属校验，并以 `Project.spec.distro + Build.spec.arch` 检查 `Config/build-target` 的镜像映射。Build Controller 创建 BuildInfo 时从所属 Project 读取不可变的 `spec.distro`，解析并固化镜像至 `BuildInfo.spec.image`；镜像配置的读取时机和 tag/digest 边界见 [Config 构建流程](data-models~config.md#25-构建流程)。

Build 创建后，除 `incremental` 类型在 Pending 阶段由 Build Controller 幂等更新 `spec.packages` 外，其余 `spec` 字段不可修改。`packages` 允许为空数组表示没有构建种子；仅当 Build 进入 Prepared 后，才表示本轮种子已确认。普通用户不能修改 Controller 计算结果。运行状态通过 `/status` 子资源更新。

例如 `packages: [kernel/haoc-kernel.spec, kernel/kernel-rt.spec]`。`single` 只构建这两个文件；`specified` 还会纳入它们的直接下游。按文件名匹配，不使用 spec 中的 RPM `Name`。

### 单包构建的 Git ref 覆盖

本节定义单包构建的引用覆盖与固化边界。Build Controller 将引用覆盖值固化到 Snapshot 的包级 ref，由 Snapshot Controller 解析并固化提交。调谐见 [Build Controller 4.2](controller-manager~build-controller.md)，脚本执行见 [Script 源码获取契约](data-models~script.md)。

`Build.metadata.annotations["ebs.io/git-ref"]` 可覆盖本次构建的完整 Git ref：

```yaml
metadata:
  annotations:
    ebs.io/git-ref: refs/merge-requests/501/head
spec:
  buildType: single
  packages:
    - gcc
```

- 仅在 `buildType=single` 且 `len(spec.packages)==1` 时允许设置；按原始数组长度计数，唯一一项可以是仓库名或具体 spec，同仓库的两个文件仍算两项。未设置 annotation 时普通 single 仍允许指定多个包仓库。
- Build 创建时包名必须存在于所属 Project。Build Controller 创建 Snapshot 时，从同一次 Project GET 复制目标仓库和 defaultRef，再将 Build 的 `ebs.io/git-ref` 写入唯一目标仓库的 `packageRepos[].ref`，并清空该包的 commitID；Build annotation 保留，Snapshot 无需复制该 annotation。不修改 Project、不指定 fork URL。目标仓库缺失时报告输入错误，不回退默认分支。
- annotation 必须非空、以 `refs/` 开头并符合完整 Git ref 名称规则；不接受 `HEAD`、`FETCH_HEAD`、refspec、通配符或 `^{commit}` 等 revision 表达式，不自动 trim 或补前缀。创建后该键的存在性和值不可变，`/status` 保留原 metadata。
- Snapshot 创建后不重新复制 Project 或 Build 输入；Snapshot Controller 只消费 Snapshot 中固化的 packageRepos 和 defaultRef，成功写入的 commitID/cloneURL 后续不重新解析。所有批次 Job 均使用该 Snapshot 的固定提交。
- Job 不传递动态 ref，统一携带 origin_url、clone_url 和 commit_id。
- `refs/merge-requests/501/head` 表示 PR 源码，不自动合并目标分支、不改写为 merge ref。引用名称由托管平台决定。

**源码一致性边界**：Snapshot 固定的是成功解析并持久化的提交，不是 Build 创建瞬间的 PR 提交；固化前远端 ref 仍可能变化。固化后，管理面解析和所有 Job 均使用该 commit，引用后续更新不影响本次构建。引用不存在时记录明确的包级解析失败，不回退其他引用。

授权仍沿用 Project 内创建 Build 的权限。`rpmspec` 可执行 shell/Lua 宏，BI-02 隔离完成前仅接收受信任、经审核的源码，不自动接入任意外部 PR。

输入契约验收：普通 single 多包、PR 单元素覆盖、annotation 准入及不可变、Snapshot 输入固化、完整引用不存在时不回退、成功解析后引用变化与重启均沿用固定 commit。

### BootstrapRepo

```go
type BootstrapRepo struct {
    Name      string           `json:"name,omitempty"`
    URL       string           `json:"url,omitempty"`
}
```

| 字段     | Go 类型 | 说明                    |
|--------|---------|-----------------------|
| `name` | string | repo名称，如 `"everything"` |
| `url` | string | 外部软件源的基础地址，不包含架构目录；BuildInfo Controller 使用时追加 `/{arch}` |

### BuildStatus

```go
type BuildStatus struct {
    Phase        BuildPhase         `json:"phase,omitempty"`
    Stage        BuildStage         `json:"stage,omitempty"`
    StartTime    metav1.Time        `json:"startTime,omitempty"`
    EndTime      metav1.Time        `json:"endTime,omitempty"`
    BaseBuildRef *BaseBuildRef      `json:"baseBuildRef,omitempty"`
    Conditions   []metav1.Condition `json:"conditions,omitempty"`
}

type BaseBuildRef struct {
    Name string `json:"name,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `phase` | `BuildPhase` | 公共 `ebs/v1` API 定义的稳定取值：`"Pending"` / `"Prepared"` / `"Processing"` / `"Success"` / `"Failed"` / `"Aborted"`；后三项为终态 |
| `stage` | BuildStage | `"build"` / `"publish"`，标识构建阶段还是发布阶段；尚未进入时允许为空。single 及 `publish=false` 的非 single 构建，按 `BuildSucceed` 结果收敛为 `Success/build` 或 `Failed/build`，不进入 publish |
| `startTime` | metav1.Time | 开始时间 |
| `endTime` | metav1.Time | 结束时间 |
| `baseBuildRef` | BaseBuildRef | 仅非 single 使用的基础 Build 名称，single 保持为空；未设置表示尚未查询，`{}` 表示已查询但没有基础 Build；过程仓 UID 和地址从同名 RpmRepo 获取 |
| `conditions` | []metav1.Condition | 状态条件；BuildInfo 因 buildPayload 配置错误进入 `Failed` 时，`BuildSucceed=False/reason=BuildPayloadParseFailed`，错误详情见同名 BuildInfo 的 condition message |

---

## 四、BuildInfo（构建信息）

### BuildInfo

**API**: `/apis/ebs/v1/projects/{project}/buildinfos`
**全局 API**: `/apis/ebs/v1/buildinfos`
**Elasticsearch**: 索引 `ebs-buildinfos`，文档 ID `{project}/{name}`

```go
type BuildInfo struct {
    metav1.TypeMeta    `json:",inline"`
    metav1.ObjectMeta  `json:"metadata,omitempty"`
    Spec   BuildInfoSpec   `json:"spec,omitempty"`
    Status BuildInfoStatus `json:"status,omitempty"`
}
```

### BuildInfoSpec

```go
type BuildInfoSpec struct {
    Image string                       `json:"image"`
    BuildPayload string                `json:"buildPayload,omitempty"`
    BootstrapRepos []BootstrapRepo      `json:"bootstrapRepos,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `image` | string | 必填；Build Controller 创建时按 Project.spec.distro + Build.spec.arch 解析 Config/build-target 后固化，创建后不可修改；所有 Job 复用该镜像引用，tag 不保证内容不变 |
| `buildPayload` | string | Build Controller 创建时从所属 Project.spec.buildPayload 原样复制的构建环境宏（YAML）；未配置时为空，已有 BuildInfo 不覆盖，不跟随 Project 后续变更 |
| `bootstrapRepos` | []BootstrapRepo | Build Controller 创建时从所属 Project.spec.bootstrapRepos 深拷贝，已有 BuildInfo 不覆盖；供构建任务使用的引导 RPM 仓库 |

---

### BuildInfoStatus

```go
type BuildInfoStatus struct {
    Phase       BuildInfoPhase     `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    SpecResults SpecResults       `json:"specResults"`
}

type SpecResults map[string]SpecResult

type SpecResult struct {
    SpecName      string                `json:"specName,omitempty"`
    Status        SpecResultPhase       `json:"status"`
    Message       string                `json:"message,omitempty"`
    MissingDeps   map[string]MissingDep `json:"missingDeps,omitempty"`
    DispatchCount int64                 `json:"dispatchCount,omitempty"`
}
```

| 字段 | 说明 |
|------|------|
| `phase` | `Pending` / `Processing` / `Completed` / `Failed` / `Aborted`；对象级调谐生命周期 |
| `conditions` | 对象级诊断和停止派发标记；`Failed` 必须包含 `BuildPayloadInvalid=True/reason=BuildPayloadParseFailed` |
| `specResults` | 以 `仓库名/spec文件名` 为 key 的准备、构建及安装检查结果，当前只解析根目录 spec |
| `specName` | 解析成功后必须填写 RPM `Name:` 的宏展开值；解析失败或尚未解析就停止派发时允许为空，不从文件名推断 |
| `status` | 单一结果状态，枚举见下表；不得用空串表示初始状态 |
| `message` | 当前结果的诊断信息；经清洗并限制为 1024 字节。包级下载/解析失败仅记录在对应条目，不汇总到 BuildInfo conditions |
| `missingDeps` | 安装检查失败的缺失依赖，供 BuildInfo Controller 动态补边；新一代执行时清理旧结果 |
| `dispatchCount` | 已确认的最大派发代次；回填按核验后的 Job 代次取最大值，不因历史 Job 清理而回退 |

仓库归属始终取 key 中第一个 `/` 前的部分。key 不随解析状态改变；同仓库多个 spec 分别记录。
仓库读取失败或根目录没有 spec 时使用 `仓库名/` 的 `PrepareFailed` 条目。已知文件的解析失败使用真实文件 key，
不伪造 specName。停止派发收敛时，未完成条目统一置 `BuildFailed`；尚未发现 spec 的仓库使用 `仓库名/`、specName 为空、dispatchCount=0。包级 message 仅指向 BuildInfo Conditions，停止根因见 [BuildInfo Controller 6.5](controller-manager~buildinfo-controller.md#65-停止派发后的异常收敛)。已有终态及其诊断保留。解析成功、失败条目都必须持久化，防止部分成功掩盖同仓库的失败。

| 状态 | 含义 |
|------|------|
| `Pending` | 尚未完成准备，非终态 |
| `Prepared` | 解析成功，等待派发，非终态 |
| `PrepareFailed` | 仓库或 spec 准备失败，终态 |
| `Running` | 最新一代 Job 等待或执行中，非终态 |
| `RpmDependsMissing` | 构建依赖缺失或版本不满足，失败终态，不创建 Job；message 记录依赖详情 |
| `BuildFailed` | 构建失败或派发前确定性失败，终态 |
| `InstallFailed` | 构建成功，但安装检查失败或缺少合法安装结果；构建产物仍可用，终态 |
| `Succeeded` | 构建及安装检查成功，终态 |
| `Skipped` | 触发扩散的种子均未产出，终态，无 Job，派发次数为 0，不计入失败包或增量重试 |
| `ArchUnsupported` | 不支持目标架构，不创建 Job，终态 |

依赖推进中的“构建成功”包括 `Succeeded` 和 `InstallFailed`；它们均需经过过程仓发布确认及有效派发次数门禁。
Build Controller 对 Completed 的整体成功判定要求结果非空且全部为 `Succeeded`。
失败包列表按结果 key 归集仓库名、去重排序，不持久化重复的列表或 spec→仓库映射。`InstallFailed` 和 `ArchUnsupported` 均保留原始终态，不计入失败包或增量失败种子。

Job 回填从 `Job.spec.payload.package_name` 和 `spec_file_name` 拼接 key，核验 Job 创建身份及条目中的 specName 后更新；
不从可能截断的 label 反推仓库，不从 RPM Name 推断文件名。准备失败条目不创建 Job。

示例：

```yaml
specResults:
  foo/foo.spec:
    specName: foo-runtime
    status: Succeeded
    dispatchCount: 1
  foo/broken.spec:
    status: PrepareFailed
  unreadable/:
    status: PrepareFailed
```

构建详情可用 `includeFields=status.phase,status.conditions,status.specResults` 读取结果。
BuildInfo `/status` 校验 key 格式、状态枚举、解析后 specName 必填及唯一性、非负派发代次。
`Failed` 为不可回退终态；包级失败不映射为 BuildInfo Failed。调谐规则见 [BuildInfo Controller](controller-manager~buildinfo-controller.md)。

---

### MissingDep

```go
type MissingDep struct {
    NeededBy        string          `json:"neededBy,omitempty"`
    VersionRequests VersionConstraint    `json:"versionRequests,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `neededBy` | string | 依赖此 rpm 的上游 spec |
| `versionRequests` | VersionConstraint | 版本约束 |

---

---

## BuildGraph（构建依赖图）

**API**: `/apis/ebs/v1/projects/{project}/buildgraphs`

**全局 API**: `/apis/ebs/v1/buildgraphs`

**Elasticsearch**: 别名 `ebs-buildgraphs`，初始物理索引 `ebs-buildgraphs-v1`，文档 ID `{project}/{name}`

```go
type BuildGraph struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Status BuildGraphStatus `json:"status"`
}

type BuildGraphStatus struct {
    Nodes map[string]BuildGraphNode `json:"nodes"`
}

type BuildGraphList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items []BuildGraph `json:"items"`
}
```

- BuildGraph 是 BuildInfo Controller 生成的依赖图检查点，不是用户输入，因此不设 spec，也不维护独立 phase/stage。
- 与所属 BuildInfo 同 Project、同名；`metadata.ownerReferences` 指向该 BuildInfo 的 `ebs/v1`、kind、name、UID，标记 `controller=true`。所属关系创建后不可修改，不单独在 BuildInfo 中保存引用字段。
- 非 single 构建首次建图后一次 POST 创建完整对象；后续只有运行期 install 补边和追加破环点通过 `PUT /status` 更新。初始构建集为空时允许 `nodes: {}`，以对象存在性而非节点数量判断是否已持久化。single 不创建 BuildGraph。
- BuildInfo 的常规结果回填不携带图；BuildGraph 使用独立 UID 和 resourceVersion。构建依赖存在性校验仍消费本轮解析的 `buildRequires`，图负责派发顺序和恢复。
- BuildInfo 终态后保留图供诊断；历史构建或 Project 清理时，将 BuildGraph 纳入显式清理清单，核对 owner UID 并使用对象 UID/resourceVersion 删除前置条件。ownerReferences 只记录归属，不假定已有通用垃圾回收器；删除 BuildInfo 时，停止本地生产后即可删除图，与 Job/OldJob 清理独立推进；全部消失后才移除 BuildInfo finalizer。仅进入业务终态不触发删除。
- 获取、缓存版本核对、写入确认及丢失处理以 [BuildInfo Controller 15.9](controller-manager~buildinfo-controller.md#159-buildgraph-持久化与-dcg-缓存g-02) 为准。

### BuildGraphNode

```go
type BuildGraphNode struct {
    TriggerSeeds   []string                `json:"triggerSeeds,omitempty"`
    Version        string                  `json:"version,omitempty"`
    OutDep         []string                `json:"outDep,omitempty"`
    InDep          map[string]VersionConstraint `json:"inDep,omitempty"`
    InstallInDep   map[string]VersionConstraint `json:"installInDep,omitempty"`
    BootstrapBreak bool                    `json:"bootstrapBreak,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `version` | string | spec 完整版本号，初始建图后冻结 |
| `outDep` | []string | 依赖本 spec 的下游 spec 列表，与 build/install 入边的次数保持一致；同一下游同时具有两类入边时记录两次 |
| `inDep` | map[string]VersionConstraint | 本 spec 依赖的上游 spec → 版本约束，初始建图后冻结 |
| `installInDep` | map[string]VersionConstraint | 安装期依赖的上游 spec → 版本约束；运行期只追加缺失边 |
| `triggerSeeds` | []string | 直接扩散包的原始种子 spec 名，去重排序，创建后不可变。种子包与全量构建省略 |
| `bootstrapBreak` | bool | 破环点标记；已有标记保留，新环可追加，重启不重选 |

## BuildResult（发布版本累计构建结果） <a id="build-result"></a>

[API Server 存储与准入](ebs-apiserver.md#build-result) 已实现。以下发布流程待 Build Controller 接入。

BuildInfo 记录本轮构建集，BuildResult 保存截至该次发布的完整累计结果。以父 Build 的 `Success/publish` 为对外可见的提交点，仓库激活或结果写入本身不代表提交。每个版本对应同一 Project 下与 Build 同名的不可变对象，架构取自父 Build，不另设最新指针。不新增 Build、BuildInfo 字段。

```yaml
apiVersion: ebs/v1
kind: BuildResult
metadata:
  namespace: demo
  name: 22222222-2222-4222-8222-222222222222
  ownerReferences:
    - apiVersion: ebs/v1
      kind: Build
      name: 22222222-2222-4222-8222-222222222222
      uid: aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa
      controller: true
status:
  specResults:
    kernel/kernel.spec: Succeeded
    kernel/haoc-kernel.spec: BuildFailed
```

`status.specResults` 必填，类型为 `map[string]SpecResultPhase`，允许空表 `{}`。键沿用 BuildInfo 的 `仓库名/根目录文件名.spec`，同仓不同文件独立记录。发现文件前失败使用 `仓库名/`，仅允许 `PrepareFailed` 或 `BuildFailed`。

值只保存最近一次有效终态：`Succeeded`、`InstallFailed`、`PrepareFailed`、`BuildFailed`、`RpmDependsMissing` 或 `ArchUnsupported`。不保存中间态或 `Skipped`，也不记录来源构建和诊断。结果不等价于发布仓内实际保留的 RPM。创建、继承和删除流程待 Build Controller 接入。

## 五、RpmRepo（过程仓与正式发布状态）

### RpmRepo

**API**: `/apis/ebs/v1/projects/{project}/rpmrepos`
**全局 API**: `/apis/ebs/v1/rpmrepos`
**Elasticsearch**: 索引 `ebs-rpmrepos`，文档 ID `{project}/{name}`

```go
type RpmRepo struct {
    metav1.TypeMeta    `json:",inline"`
    metav1.ObjectMeta  `json:"metadata,omitempty"`
    Status RpmRepoStatus `json:"status,omitempty"`
}
```

RpmRepo 与 Build 一对一，`metadata.name` 与 Build name 相同。RpmRepo 是可持续推进的逻辑仓库，每批完成 Job 在 Artifact Manager 中产生一个新的不可变物理版本。

```go
type RepositoryInput struct {
    JobName            string `json:"jobName"`
    SpecName           string `json:"specName"`
}

type RepositoryTransition struct {
    Inputs             []RepositoryInput `json:"inputs"`
    BaseRepositoryUID  string `json:"baseRepositoryUID,omitempty"`
    RepositoryUID      string `json:"repositoryUID"`
}

type ReleaseTransition struct {
    SourceRepositoryUID string   `json:"sourceRepositoryUID"`
    ExcludeSpecs        []string `json:"excludeSpecs,omitempty"`
}
```

`RepositoryTransition` 是提交物化前先写入的恢复检查点，也可保留已放弃的失败批次。存在 transition 时不得选择新输入或重新计算基础仓；失败收口保留原 inputs、baseRepositoryUID 与 repositoryUID。
`ReleaseTransition` 在提交正式发布前固化源过程仓和排除集合；存在该字段时必须恢复原请求，不得根据最新 Project 或 BuildInfo 重新计算。

| 类型与字段 | 说明 |
|------------|------|
| `RepositoryInput.jobName` | 输入 Job 名称，用于 API 定位和诊断 |
| `RepositoryInput.specName` | Job 产出的 spec，用于批次去重和错误归属 |
| `RepositoryTransition.inputs` | 已冻结并按稳定顺序保存的本批输入 |
| `RepositoryTransition.baseRepositoryUID` | 本次物化继承的不可变基础仓；首次构建可为空 |
| `RepositoryTransition.repositoryUID` | 根据固定输入计算出的目标物理版本 UID |
| `ReleaseTransition.sourceRepositoryUID` | 正式发布使用的 Ready 过程仓 UID |
| `ReleaseTransition.excludeSpecs` | 已规范化、去重并按字典序保存的排除集合 |

### RpmRepoStatus

```go
type RpmRepoRepositoryStatus struct {
    RepositoryUID     string                `json:"repositoryUID,omitempty"`
    ContentURL        string                `json:"contentURL,omitempty"`
    SourceJobNames    []string              `json:"sourceJobNames,omitempty"`
    SkippedJobNames   []string              `json:"skippedJobNames,omitempty"`
    Transition        *RepositoryTransition `json:"transition,omitempty"`
    UpdatedAt         *metav1.Time          `json:"updatedAt,omitempty"`
}

type RpmRepoReleaseStatus struct {
    Phase               RpmRepoReleasePhase `json:"phase,omitempty"`
    SourceRepositoryUID string              `json:"sourceRepositoryUID,omitempty"`
    ContentURL          string              `json:"contentURL,omitempty"`
    Transition          *ReleaseTransition  `json:"transition,omitempty"`
    UpdatedAt           *metav1.Time        `json:"updatedAt,omitempty"`
}

type RpmRepoStatus struct {
    Repository *RpmRepoRepositoryStatus `json:"repository,omitempty"`
    Release    *RpmRepoReleaseStatus    `json:"release,omitempty"`
    Conditions []metav1.Condition       `json:"conditions,omitempty"`
}
```

| 字段             | Go 类型            | 说明                                           |
|----------------|------------------|----------------------------------------------|
| `repository` | *RpmRepoRepositoryStatus | 构建过程仓的当前版本和推进状态 |
| `release` | *RpmRepoReleaseStatus | 正式发布的独立状态；过程仓不定义 phase |
| `conditions` | []metav1.Condition | 状态条件（记录失败原因等） |

| `repository` 字段 | Go 类型 | 说明 |
|--------------------|---------|------|
| `repositoryUID` | string | 当前已发布不可变物理版本的 UID |
| `contentURL` | string | 当前物理版本的不可变仓库地址 |
| `sourceJobNames` | []string | 本对象已成功消费的累计 Job 名称集合，去重并按字典序保存；继承基线不计入，非空表示本对象已产出版本 |
| `skippedJobNames` | []string | Artifact Manager 确认为异常输入并已跳过的 Job 名称；去重排序，重启后不重新入选，不算作已物化产物 |
| `transition` | *RepositoryTransition | 在途版本的固定输入，或失败收口时原样保留的已放弃批次 |
| `updatedAt` | *metav1.Time | 过程仓 status 最近一次有效写入时间（提交批次、失败收口或提升版本） |

`repositoryUID` 与 `contentURL` 成对记录最近一次确认可用的不可变过程仓版本；没有可用版本时为空。生成下一版本期间保留这两个字段，以 `transition` 记录未完成的生成意图（包括重试和结果确认）；成功后以一次 CAS 替换当前版本并清空 `transition`。可定位到单个异常 Job 的清单、产物或 RPM 输入失败会把其名称加入 `skippedJobNames`、清空检查点并重新组批；其它批次失败收口保留 transition、写 RepositoryReady=False 与 release.phase=Failed、PublishSucceed=False，不清除已有可用版本。

RpmRepo 的 `repository.contentURL` 和 `release.contentURL` 保存 `artifact:///repositories/.../` 逻辑地址，不绑定 Artifact Manager 部署地址。

仅非 single 构建创建同名 RpmRepo；single 直接使用稳定发布入口，不创建占位对象。publish=false 的 RpmRepo 先完成过程仓处理，再写 release.phase=Skipped，保留已生成的过程仓。Skipped 不要求 release.contentURL，不允许 release.transition；RpmRepo Controller 将其视为发布终态，不执行正式发布、不因 Build 中止改写为 Failed。Skipped 不是 Artifact Manager 的物理仓库或发布记录状态，也不表示 Build 已完成。

`release.phase` 的稳定取值为 `Pending`、`Creating`、`Ready`、`Failed`、`Skipped`。`release.transition` 记录固定发布输入；激活成功后将输入提升到 `sourceRepositoryUID`，写入 `contentURL` 并清除 transition。发布失败、Build 中止或 BuildInfo 失败写 `phase=Failed`，但保留已有 transition，不能以业务终态推断 Artifact Manager 已停止。失败原因写入 RpmRepo 顶层 conditions，分别为 `ReleaseFailed`、`BuildAborted`、`BuildInfoFailed` 等；`repository.*` 保留。Ready/Failed/Skipped 结束正常业务推进，Failed 可保留在途检查点，待确认外部操作结束后清除。

RpmRepo 的 `/status` 校验：release 非空时 phase 必须为上述枚举；release.transition 仅允许处于 Pending / Creating / Failed，Ready 必须有 contentURL。repository 的 UID 与 URL 必须成对，sourceJobNames 非空要求版本指针非空；skippedJobNames 不允许空值、重复值或与 sourceJobNames 重叠；repository.transition 非空要求 repositoryUID 和 inputs 非空。允许空 status、继承基线以及失败时保留的批次。conditions 按下表校验 Type + Status + Reason 的合法组合，不能任意交叉搭配；空 reason 和旧 reason 不接受。`CleanupReady` 仅在确认时写入 `True/reason=OperationsDrained`，此前不写占位条件；确认时 repository/release transition 必须均为空，之后不得删除该条件、改为非 True 或登记新 transition。Condition type 不允许重复。`/status` 保留受保护 metadata。

删除契约：apiserver 创建时加入 `ebs.io/rpmrepo-cleanup` finalizer；DELETE 设置 `deletionTimestamp`，不改变业务状态。RpmRepo Controller 观察到父 Build/BuildInfo 删除时调用 Artifact Manager 的发布仓 DELETE，持久停止两类仓库生产，等待排空并清理发布版本；204 后清空检查点并写 CleanupReady。过程仓仍保留，待 BuildInfo 清理 Job 完成、RpmRepo 自身删除后再清理；两类仓库均确认删除才通过主资源 PUT 移除 finalizer。CleanupReady 不表示过程仓已删除。主资源校验禁止在删除前、未确认或检查点尚未排空时移除此 finalizer。实例选择、current 保护与恢复协议详见 RpmRepo Controller 第一章。

Build/BuildInfo 不持久化子资源创建请求登记。删除按当前可见对象收敛，接受极端故障下迟到创建导致子资源残留，由运维核对归属后清理；finalizer 不构成跨存储创建屏障。

| Type | Status | Reason | 场景 |
| --- | --- | --- | --- |
| `CleanupReady` | `True` | `OperationsDrained` | 已停止新操作，所有登记的外部操作已结束；确认不可撤销 |
| `PackageConflict` | `True` | `PackageConflict` | 本构建有 RPM 文件名或 NEVRA 冲突。仅跳过冲突文件，Job 计入 `sourceJobNames`，后续批次保留告警 |
| `RepositoryReady` | `True` | `RepositoryCreated` | 最近一次过程仓批次成功提升 |
| `RepositoryReady` | `False` | `RepositoryCreationFailed` | 过程仓不可重试失败或重试耗尽 |
| `PublishSucceed` | `True` | `ReleaseActivated` | 正式发布已成功激活 |
| `PublishSucceed` | `False` | `ReleaseFailed` | 正式发布准备或激活失败 |
| `PublishSucceed` | `False` | `RepositoryCreationFailed` | 过程仓失败导致无法发布 |
| `PublishSucceed` | `False` | `NoPublishableArtifacts` | 已完成构建没有可发布产物 |
| `PublishSucceed` | `False` | `BuildAborted` | 同名 Build 被中止 |
| `PublishSucceed` | `False` | `BuildInfoFailed` | 同名 BuildInfo 因配置校验失败而进入 Failed |


| `release` 字段 | Go 类型 | 说明 |
|----------------|---------|------|
| `phase` | RpmRepoReleasePhase | 正式发布状态（终态：`Ready` / `Failed` / `Skipped`） |
| `sourceRepositoryUID` | string | 已发布版本使用的过程仓 UID |
| `contentURL` | string | Project/架构稳定仓库入口 |
| `transition` | *ReleaseTransition | 正在准备或激活的固定发布输入 |
| `updatedAt` | *metav1.Time | 正式发布状态最近更新时间 |

---

## 六、Config（集群级配置）

**API**：`/apis/ebs/v1/configs`；**Elasticsearch**：alias `ebs-configs`，文档 ID `{name}`。不提供 Project-scoped API、Watch 或 `/status`。资源生命周期、访问权限及消费规则见 [构建配置设计](./data-models~config.md#11-config-公共资源与访问权限)。

```go
type Config struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec              ConfigSpec `json:"spec"`
}

type ConfigSpec struct {
    Content string `json:"content"`
}


type ConfigList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items           []Config `json:"items"`
}
```

| 字段 | 必填 | 说明 |
|------|------|------|
| `metadata.name` | 是 | 集群唯一；内置对象为 `build-target`、`build-resource` 和 `services` |
| `spec.content` | 是 | 非空 UTF-8 YAML 文本；apiserver 按内置对象名称校验业务结构，消费方解析使用 |

`Config` 不设置 namespace、status 或业务类型字段。Gateway 仅允许 Ops/Admin 读写 Config，三个内置对象不可经 Gateway 删除。apiserver 校验公共字段、资源版本及内置对象的业务内容。

### 内置内容格式

`build-target` 的 `content` 解码为以下内部结构（不是公开 API 类型）：

```go
type BuildTargetContent struct {
    Targets map[string]BuildTargetContentTarget `yaml:"targets"`
}
type BuildTargetContentTarget struct {
    Arches map[string]BuildTargetContentArch `yaml:"arches"`
}
type BuildTargetContentArch struct {
    Image string `yaml:"image"`
}
```

`targets` 可为空；每个 distro 下至少有一个架构，每个架构必须有合法镜像引用。完整校验见 [构建目标内容](./data-models~config.md#22-对象)。

`build-resource` 的 `content` 解码为以下内部结构（不是公开 API 类型）：

```go
type BuildResourceContent struct {
    Default  ResourceRequirements             `yaml:"default"`
    Packages map[string]PackageResourceConfig `yaml:"packages"`
}
type PackageResourceConfig struct {
    Default ResourceRequirements            `yaml:"default"`
    Arches  map[string]ResourceRequirements `yaml:"arches"`
}
```

仅允许 CPU、memory 资源键。按表级默认值、包级默认值、架构专属值逐字段合并。合并后缺失的请求取对应限额，缺失的限额保持未设置。请求不得超过对应限额。包名和架构名遵循[构建资源内容](./data-models~config.md#3-构建资源内容)的规则。解析器拒绝未知字段和重复 YAML 键。

Build Controller 读取 `Config/build-target` 固化镜像到 BuildInfo；BuildInfo Controller 复用该镜像，并读取 `Config/build-resource` 固化资源到 Job；已有对象不随配置变化回写。Script 是独立资源，不复用 Config 内容。

`services` 的内容由公共 `ServiceConfigContent` 解析，包含 Artifact Manager 实例表 `artifactManagers` 和单个 Git Server 配置 `gitServer`；两类服务共用 `ServiceEndpoints`，分别记录控制面 `internalURL`、内网 Runner 的 `runnerInternalURL` 和外网 Runner 的 `runnerExternalURL`。字段、默认对象和消费边界统一见 [服务配置内容](data-models~config.md#4-服务配置内容)。

## Script（全局脚本）

Script 为集群级资源，通过 `/apis/ebs/v1/scripts` 管理，不包含 namespace 或 status。脚本正文可以原地更新，使用 resourceVersion 控制写入冲突。

```go
type Script struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec ScriptSpec `json:"spec"`
}

type ScriptSpec struct {
    Content string `json:"content"`
}

type ScriptList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items []Script `json:"items"`
}
```

`content` 为非空 UTF-8 文本，不允许 NUL，不设独立正文大小上限，仍受请求体限制；首行通过 shebang 指定容器内解释器。名称为集群内唯一的 DNS subdomain，不支持 generateName。完整约定见 [Script 设计](data-models~script.md)。资源 API、BuildInfo Controller 的 Job `scriptRefs` 观测信息生成及 Runner 拉取执行均已接入。

## 七、Job（任务）

**API**: `/apis/ebs/v1/projects/{project}/jobs`  
**全局 API**: `/apis/ebs/v1/jobs`  
**etcd**: `/registry/ebs/jobs/{project}/{name}`

### Job

```go
type Job struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   JobSpec   `json:"spec,omitempty"`
    Status JobStatus `json:"status,omitempty"`
}
```

BuildInfo Controller 创建的 Job 在 `metadata.labels` 中记录所属 Build、spec 与软件包仓库：`ebs.io/build-name`、`ebs.io/spec-name`、`ebs.io/package-name`。包名 label 的值遵循[标签约定](labels.md#7-job-构建归属标签)中的截断及编码规则，从创建时的 BuildInfo Controller 本轮解析结果 `specDepends[specName].repoName` 取得。

Job 的 `metadata.annotations["ebs.io/artifacts"]` 固化创建时 Project 的 Artifact Manager 实例名，未配置时为 `default`。Runner 用该值从 Gateway 获取的实例地址列表中选择日志和产物上传目标；创建后该 annotation 不可修改。

创建 Job 时，BuildInfo Controller 将 Snapshot 解析出的软件包主仓库完整提交哈希写入 `ebs.io/git-commit` 注解。若父 Build 显式指定了 `ebs.io/git-ref`，还会原样复制该注解。软件包构建历史读取这两个注解，已有 Job 不回填。

按[工程保留周期设计](#project-job-retention)，仅配置了该策略的新 Job 写入 `metadata.labels["ebs.io/job-retention-period"]`。OldJob 归档时保留原标签和 `status.endTime`，两者均不写同名注解。

### JobSpec

```go
type ScriptRef struct {
    Name            string `json:"name"`
    UID             string `json:"uid"`
    ResourceVersion string `json:"resourceVersion"`
}

type JobSpec struct {
    Priority     int64                `json:"priority,omitempty"`
    Runtime      ExecutionType        `json:"runtime,omitempty"`
    RuntimeSpec  runtime.RawExtension `json:"runtimeSpec,omitempty"`
    ScriptRefs   []ScriptRef          `json:"scriptRefs,omitempty"`
    TimeoutSeconds int64              `json:"timeoutSeconds,omitempty"`
    Resources    ResourceRequirements `json:"resources,omitempty"`
    NodeSelector map[string]string    `json:"nodeSelector,omitempty"`
    Tolerations  []Toleration         `json:"tolerations,omitempty"`
    Payload      string               `json:"payload,omitempty"`
}
```

| 字段 | Go 类型 | 必填 | 说明 |
|------|---------|------|------|
| `priority` | int64 | 否 | Job 调度优先级，值越大越优先，默认：0 |
| `runtime` | ExecutionType | 否 | `ct`（容器）/`vm`（虚拟机）/`hw`（物理机）；省略时按 `ct` 调度。与 Docker/containerd 的容器运行时实现无关 |
| `runtimeSpec` | runtime.RawExtension | 否 | 运行时专属配置；创建和普通更新禁止解码后 `privileged=true`，其余字段由对应 runtime 解释 |
| `scriptRefs` | []ScriptRef | 否 | 为空时使用镜像入口；非空时按顺序拉取，第一项为主脚本，名称不得重复；记录创建 Job 时观察到的 Script name、UID、resourceVersion，不锁定执行时的脚本内容，见 [Script 设计](data-models~script.md) |
| `timeoutSeconds` | int64 | 否 | 最大运行秒数，默认 7200 |
| `resources` | ResourceRequirements | 否 | Job 资源请求与限制 |
| `nodeSelector` | map[string]string | 否 | Runner label 精确匹配条件，如通过 `ebs.io/runner-arch` 选择架构 |
| `tolerations` | []Toleration | 否 | 可容忍的 Runner 污点 |
| `payload` | string | 否 | CT 构建 Job 使用 JSON 格式记录业务输入；Runner 将其写入 `/workspace/payload.json`。其他运行时按各自入口约定解释该字段 |

### ResourceRequirements

```go
type ResourceRequirements struct {
    Requests map[string]string `json:"requests,omitempty"`
    Limits   map[string]string `json:"limits,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `requests` | map[string]string | 调度资源需求，如 `{"cpu": "4", "memory": "8Gi"}`。仅配置限额时，API Server 将对应请求补为限额值。CPU 请求还决定容器竞争时的相对权重 |
| `limits` | map[string]string | 资源上限，如 `{"cpu": "8", "memory": "16Gi"}`。用于限制 Job 最大资源使用量 |

### Toleration

```go
type Toleration struct {
    Key      string             `json:"key,omitempty"`
    Operator TolerationOperator `json:"operator,omitempty"`
    Value    string             `json:"value,omitempty"`
    Effect   TaintEffect        `json:"effect,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `key` | string | 匹配 Runner taint 的键 |
| `operator` | TolerationOperator | `Equal`（相等）、`Exists`（存在）；省略时按 `Equal` 匹配 |
| `value` | string | 匹配值，与 `key` 配合使用 |
| `effect` | TaintEffect | `NoSchedule` / `PreferNoSchedule` / `NoExecute`；省略时匹配所有效果。当前 `NoExecute` 与 `NoSchedule` 一样阻止新调度，不驱逐已运行的 Job |

### JobStatus

```go

type JobStatus struct {
    ResourceUsage *ResourceUsage `json:"resourceUsage,omitempty"`
    Phase      JobPhase    `json:"phase,omitempty"`
    Stage      JobStage    `json:"stage,omitempty"`
    Result     *JobResult `json:"result,omitempty"`
    Runner     string      `json:"runner,omitempty"`
    StartTime  metav1.Time `json:"startTime,omitempty"`
    EndTime    metav1.Time `json:"endTime,omitempty"`
    Message    string      `json:"message,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `phase` | `JobPhase` | 公共 `ebs/v1` API 定义的稳定取值：`"Pending"` / `"Running"` / `"Succeeded"` / `"Failed"` / `"Aborted"`；后三项为终态 |
| `stage` | `JobStage` | 公共 `ebs/v1` API 定义的稳定取值：`"Pending"` / `"Running"` / `"PostRun"`。失败时保留最后到达的执行阶段，不使用 `Failed` stage |
| `result` | `*JobResult` | 脚本结果：`Succeeded` / `BuildFailed` / `InstallFailed`；缺失表示尚无可靠结果。与执行、上传和封账后的 Job phase 独立 |
| `runner` | string | 实际执行的 runner 名称 |
| `startTime` | metav1.Time | 开始时间 |
| `endTime` | metav1.Time | 结束时间 |
| `message` | string | 执行或上传错误说明，不承载安装检查的结构化结果 |

### Job 内存统计

`status.resourceUsage.memory` 为可选字段。Gateway 仅允许该 Job 分配的 Runner 通过状态更新上报，终态 Job 的状态仍不可修改。已有 Job 缺少统计数据时仍然有效。此 API 契约本身不会启用运行时采集，Runner 的采集和上报单独实现。

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| peakBytes | *uint64 | 内存峰值，单位为字节；未知时省略 |
| peakSource | string | `kernel` 表示运行时 API 返回的内核记录峰值；`sampled` 表示采样最大值，可能遗漏瞬时峰值。有 peakBytes 时必填，无 peakBytes 时不可填写 |
| oomKills | *uint64 | 观测到的 OOM kill 次数；无法获取时省略，显式零值表示已知为零 |
| oomObserved | *bool | 运行时是否有 OOM 发生的证据；未知时省略，不替代 OOM kill 次数 |
| collectionStatus | string | 必填：`complete`、`partial` 或 `unavailable`。`complete` 要求内核峰值和 OOM kill 次数均已获取；仅有采样峰值或缺少部分指标时使用 `partial`；无可用指标时使用 `unavailable` |
| reason | string | 可选的采集限制或失败原因，最多 4096 字节 |

### JobResult

```go
type JobResult struct {
    Status      JobResultStatus        `json:"status"`
    MissingDeps map[string]MissingDep  `json:"missingDeps,omitempty"`
}
```

- `Succeeded`：构建及安装检查通过；默认脚本对非依赖类安装错误采用记录日志后忽略的策略。
- `BuildFailed`：脚本报告构建失败。
- `InstallFailed`：构建成功，安装依赖检查失败。仅此状态允许填写 `missingDeps`。
- 构建前的 BuildRequires 缺失不写入 `missingDeps`，由 BuildInfo 的诊断条件表达。
- 脚本成功但上传失败时，`result.status=Succeeded`、`phase=Failed`。
- 安装依赖失败但上传封账成功时，`result.status=InstallFailed`、`phase=Succeeded`，产物仍可物化。
- `result=nil` 不表示成功，也不因进程退出码为 0 自动补齐结果。

### Job 删除生命周期

Job 创建默认带 `ebs.io/job-archive`，仅终态允许删除；非终态由上层先调用 `/abort` 并确认终态，再发起 DELETE。删除必先迁移为 OldJob，源 Job 不执行制品清理或自动中止。OldJob 默认带 `ebs.io/job-cleanup`，其删除流程统一清理产物和日志。两类 finalizer 分属不同对象，不需要切换。

OldJob 不继承源删除标记、archive 或其它 finalizer。源 Job 的服务端专有 annotation 持久化 retain/delete 意图：retain 迁移后保留 OldJob；delete 迁移后继续删除 OldJob。源 Job 删除中且已终态时冻结业务内容，通过 UID 和快照摘要确认归档。delete 意图先确认 OldJob 的删除标记，再释放源 archive finalizer；真正的数据清理等待源消失及归档确认。OldJob 使用公共 ES Document，清理完成后 CAS 物理删除整个文档；上层保证归档写入及重试已结束，删除后不再重建。普通 Job/OldJob status 不增加删除或归档 phase；完整并发、恢复及版本契约见 [apiserver](ebs-apiserver.md#job-删除与归档-finalizer)。

### 历史 Job 快照（oldjobs）

到期策略及普通 Job 删除均先归档至 Elasticsearch，再移除源 Job。默认 delete 策略继续删除 OldJob 和制品，archive 策略保留；ES 不可用时源 Job 由 finalizer 保留。归档复用 Job/JobList，不新增 OldJob 类型。

| 项目 | 约定 |
| --- | --- |
| 工程内查询 | `GET /apis/ebs/v1/projects/{project}/oldjobs[/{name}]` |
| 内部跨工程查询 | `GET /apis/ebs/v1/oldjobs` |
| ES alias / 初始索引 | `ebs-oldjobs` / `ebs-oldjobs-v1` |
| 文档 ID | `{project}/{jobName}` |
| 快照内容 | 冻结的业务 metadata、spec、status，保留源 UID；生命周期 metadata 独立维护 |
| 版本 | OldJob resourceVersion 使用 ES 版本；源 resourceVersion 仅用于 CAS，归档快照通过 UID 和摘要确认 |

历史入口对 Gateway 调用方只读，内部提供具名条件 DELETE 和受控 finalizers 子资源；不参与调度和 Watch，普通 `jobs` 查询不自动合并历史对象。归档保留原产物和日志，其清理责任移交给 OldJob，不重新复制文件。接口、mapping、版本冲突及保留规则统一见 [历史 Job 归档](ebs-apiserver.md#历史-job-归档ebs-oldjobs)。

---

## 八、Runner（执行机）

**API**: `/apis/ebs/v1/runners`  
**etcd**: `/registry/ebs/runners/{name}`

### Runner

```go
type Runner struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   RunnerSpec   `json:"spec,omitempty"`
    Status RunnerStatus `json:"status,omitempty"`
}
```

| 字段 | Go 类型 | 必填 | 说明 |
|------|---------|------|------|
| `apiVersion` | string | - | `ebs/v1` |
| `kind` | string | - | `Runner` |
| `metadata` | ObjectMeta | 是 | 标准元数据 |
| `spec` | RunnerSpec | 是 | 执行机规格 |
| `status` | RunnerStatus | - | 执行机状态 |

当前 runner agent 注册 Runner 时会写入 `metadata.labels["ebs.io/runner-type"]` 和 `metadata.labels["ebs.io/runner-arch"]`，分别对应 `spec.type` 和 `spec.arch`。

### RunnerSpec

```go
type RunnerSpec struct {
    InstanceID   string        `json:"instanceID,omitempty"`
    Type          ExecutionType `json:"type,omitempty"`
    Arch          string        `json:"arch,omitempty"`
    Unschedulable bool          `json:"unschedulable,omitempty"`
    Taints        []RunnerTaint `json:"taints,omitempty"`
}
```

| 字段 | Go 类型 | 必填 | 说明 |
|------|---------|------|------|
| `instanceID` | string | 是 | Runner 安装实例持久化 UUID；规范小写 UUID v4，同名对象恢复时必须匹配 |
| `type` | ExecutionType | 是 | `ct` / `vm` / `hw`，与 Job.spec.runtime 共用公共 API 枚举；Runner agent 默认配置为 `ct` |
| `arch` | string | 是 | CPU 架构标识，不限制枚举值 |
| `unschedulable` | bool | 否 | 是否禁止调度新 Job |
| `taints` | []RunnerTaint | 否 | 反亲和污点 |

> 调度标签统一使用 `metadata.labels`，不在 `spec` 中重复定义。`spec.instanceID`、`spec.type` 和 `spec.arch` 创建后不可变；`instanceID` 不能修改或清空。

### RunnerTaint

```go
type RunnerTaint struct {
    Key    string      `json:"key"`
    Value  string      `json:"value,omitempty"`
    Effect TaintEffect `json:"effect"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `key` | string | 污点键 |
| `value` | string | 污点值 |
| `effect` | TaintEffect | 必填；`NoSchedule` / `PreferNoSchedule` / `NoExecute`，调度语义见 Toleration |

### RunnerStatus

```go
type RunnerStatus struct {
    Phase       RunnerPhase        `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    Capacity    map[string]string  `json:"capacity,omitempty"`
    Allocatable map[string]string  `json:"allocatable,omitempty"`
    Addresses   []RunnerAddress    `json:"addresses,omitempty"`
    Info        RunnerInfo         `json:"info,omitempty"`
    Heartbeat   metav1.Time        `json:"heartbeat,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `phase` | `RunnerPhase` | 公共 `ebs/v1` API 定义的稳定取值：`Online` / `Offline` / `Evicted` |
| `conditions` | []Condition | 详细状态条件，当前 runner agent 暂不主动填充 |
| `capacity` | map[string]string | Runner 上报的总资源容量。当前包含 `cpu`、`memory`、`ephemeral-storage`：`cpu` 为逻辑 CPU 数，`memory` 使用 `Mi`，`ephemeral-storage` 使用 `Gi` |
| `allocatable` | map[string]string | Runner 上报的可调度资源容量。当前 `cpu`、`memory` 与 `capacity` 一致，`ephemeral-storage` 为 runner 工作目录所在文件系统的可用空间，使用 `Gi` |
| `addresses` | []RunnerAddress | 执行机地址列表 |
| `info` | RunnerInfo | 执行机系统与 agent 信息 |
| `heartbeat` | Time | 最后心跳时间 |

Runner 创建时 apiserver 默认置为 `Offline`。Runner agent 完成本地初始化并具备接收任务能力后，通过首次心跳置为 `Online`；主动下线或心跳超时后置为 `Offline`。Runner 的忙闲状态由绑定 Job 计算，不通过 Runner phase 表达。

### Runner 驱逐状态

`status.phase=Evicted` 表示暂停向该 Runner 分配新 Job。Scheduler 的 PhaseFilter 仅接受 Online；已绑定 Job 继续执行，不因驱逐自动中止或迁移。Runner Controller 不把 Evicted 改为 Offline。
Runner agent 上报心跳或主动下线前读取最新 Runner，保留 Evicted，并携带该对象的 resourceVersion 写入；发生冲突时不重放旧状态，下一次上报重新读取。解除驱逐需显式更新 phase 为 Online 或 Offline，后者由后续心跳恢复在线。此状态不代替 spec.unschedulable，恢复后仍需通过其他调度过滤。


### RunnerAddress

```go
type RunnerAddress struct {
    Type    string `json:"type,omitempty"`
    Address string `json:"address,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `type` | string | 地址类型。当前 runner agent 上报 `Hostname`，并在发现非 loopback 地址时上报 `InternalIP` |
| `address` | string | 地址值 |

### RunnerInfo

```go
type RunnerInfo struct {
    OS             string `json:"os,omitempty"`
    KernelVersion  string `json:"kernelVersion,omitempty"`
    Arch           string `json:"arch,omitempty"`
    RuntimeVersion string `json:"runtimeVersion,omitempty"`
    AgentVersion   string `json:"agentVersion,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `os` | string | 操作系统 |
| `kernelVersion` | string | 内核版本 |
| `arch` | string | CPU 架构 |
| `runtimeVersion` | string | 执行运行时版本，当前 runner agent 暂不主动填充 |
| `agentVersion` | string | Runner 构建时注入的完整 Git commit；未注入时为 `unknown` |

---

## 九、公共子结构体

### PackageRepo

```go
type PackageRepo struct {
    Name          string          `json:"name,omitempty"`
    URL           string          `json:"url,omitempty"`
    Ref           string          `json:"ref,omitempty"`
    CommitID      string          `json:"commitID,omitempty"`
}
```

| 字段             | Go 类型         | 说明                       |
|----------------|---------------|--------------------------|
| `name`         | string        | spec 包名称                 |
| `url`          | string        | spec 仓库 Git URL          |
| `ref`          | string        | 完整 Git 引用，例如 `refs/heads/main`、`refs/tags/v1`、`refs/merge-requests/501/head`；为空时使用 Snapshot 的 defaultRef |
| `commitID`     | string        | 可选固定提交，完整 40 位小写十六进制 SHA-1；与 ref 可同时配置，优先选择该提交 |

`Project.spec.defaultRef`、`Snapshot.spec.defaultRef` 和 `PackageRepo.ref` 统一使用完整 `refs/...` 字符串。非空值按 Git ref-name 规则校验，不接受裸分支名、Commit ID 或 `{type, value}` 对象。固定提交使用独立的 `commitID`。Project 的 defaultRef 为空时默认为 `refs/heads/master`；Snapshot 不填默认值，仓库 ref 允许省略或为空字符串，创建和更新均不自动补齐。修改 Project 默认引用不会改写显式包 ref。Build Controller 从同一次 Project GET 复制 defaultRef 与所选 packageRepos（含 commitID），single 仅复制指定包，其他类型复制全部。

Snapshot 提交选择优先级为 PackageRepo.commitID > PackageRepo.ref > Snapshot.defaultRef。Build 的 Git ref 覆盖已在创建 Snapshot 时固化为包级 ref，解析阶段只消费 Snapshot.spec。Git Server 同步满足 baseline 后，普通引用解析 `<ref>^{commit}`；固定提交验证 `<commitID>^{commit}` 的结果必须等于输入 SHA，成功后写入 status 的 commitID 和 cloneURL。未配置任何提交或引用时记录 ValidationFailed；引用或提交不存在时记录 ResolveFailed，不回退其他来源。固定提交必须已存在于同步后的镜像中；不会通过任意 SHA 额外向上游抓取对象。

### PackageRepoStatus

包级主仓库与多源码状态统一保存在以下结构中；详细约束见[多源码快照与任务计划](#多源码快照与任务计划)。

```go
type PackageRepoStatus struct {
    CloneURL       string                  `json:"cloneURL,omitempty"`
    CommitID       string                  `json:"commitID,omitempty"`
    Error          *PackageRepoError       `json:"error,omitempty"`
    SourceManifest *SourceManifest         `json:"sourceManifest,omitempty"`
    Sources        map[string]SourceStatus `json:"sources,omitempty"`
}

type PackageRepoError struct {
    Code      PackageRepoErrorCode `json:"code,omitempty"`
    Message   string              `json:"message,omitempty"`
    Retryable bool                `json:"retryable,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `cloneURL` | string | Git Server 客户端由 `clone_path` 生成的 `git-server:///git/...` 逻辑克隆地址；仅完成本轮同步确认后填写 |
| `commitID` | string | 已固定的主包提交；关联源失败时仍保留 |
| `error` | *PackageRepoError | 主包或关联源解析错误。`retryable=true` 表示后续继续解析未完成项 |

`PackageRepoErrorCode` 的稳定取值为 `ValidationFailed`、`SyncFailed`、`SyncTimeout`、`ResolveFailed`、`CommitConflict` 和 `RetryExhausted`。map 中不存在对应包表示尚未处理；通过 SourcesReady() 方法判断完整成功；存在不可重试 error 表示已跳过。

---

### 多源码快照与任务计划

公共 API、Snapshot 准入及解析、Job source_plan 准入与下发、增量源码比较、Runner 地址转换及默认 rpmbuild 多源码准备已实现。不新增独立资源，Project 不复制清单。清单输入格式及升级约束统一见 [Script 契约](data-models~script.md#8-多源码清单与脚本消费)。

保留 `PackageRepoStatus.commitID`、`cloneURL` 作为主包源码标识，新增以下字段；公共类型放在 `api/ebs/v1/source_manifest.go`，名称和 JSON 契约统一维护：

| 字段 | 含义 |
| --- | --- |
| `sourceManifest` | 从主包固定 commit 读出的规范化清单及 `present` 标记；未读取为 null，确认无文件则保存 present=false、version=1 的空清单；有文件时 present=true。present 是状态字段，不是 YAML 输入字段 |
| `sources` | 按关联来源名索引的状态，包含 originURL、固化的 commitID、cloneURL、包级错误结构；清单指定 commitID 时结果必须与之相同，否则保存 ref 解析出的提交。未确认时 commitID 留空并从 sourceManifest 恢复输入，状态不重复保存声明的 ref。refFrom 的选出的 ref/commit（或去除首尾空白的 SOURCE 内容）保存为不可变的 refValue，先于目标 commitID 持久化；来源名和 manifestSource 由 sourceManifest 记录，提供方的提交由对应来源状态记录 |

Snapshot 不持久化就绪标记或派生摘要。公共方法 PackageRepoStatus.SourcesReady() 从主包 commit/cloneURL、非 nil 清单、完整关联来源结果及错误状态推导就绪；确认不存在清单的非 nil 空清单可正常就绪，nil 清单仍表示尚未读取。不以主包 commit 非空代替整包完成判断。增量比较按主包 originURL/commit、规范化清单及各关联来源的 originURL/commit 判断，不比较 cloneURL、时间戳或错误诊断。清单 sources 按 name、exports 按输出路径、exclude 按路径排序；顺序调整不视为变化，来源、固定提交或输出规则变化须触发构建。执行侧不新增源码 ready 标记、摘要字段或跨 Job 准备缓存。

主包已固定、关联源失败时保留主包 commit 和已成功来源，允许顶层包 error 同时存在，因此判定为未就绪。错误消息标识来源或清单读取阶段，不包含凭据或清单正文；具体失败记录在对应来源 error，顶层给出该包的失败摘要。

Job 执行协议使用公共 `SourcePlan`/`SourcePlanSource` 类型，由 API Server 校验、Controller 下发、Runner 转换地址、rpmbuild 消费：

- Job payload 保留主包 `origin_url`、`origin_ref`、`clone_url`、`commit_id`；仅有清单时下发 `source_plan`（包括空清单和仅导出 main），无清单时省略该字段。计划包含 `version`、`manifest_present`、`sources` 和 `exports`；来源字段使用 `name`、`origin_url`、`clone_url`、`commit_id`，sources 包含唯一 main 和关联源，仅下发已核验的固定提交。main 的 origin_url、clone_url、commit_id 与顶层字段保持一致。
- 完整声明保存在 Snapshot，Job 只携带执行所需的固定计划。origin_ref 只作上下文，不作准备阶段 checkout 依据。禁止用户 buildPayload 覆盖 source_plan。
- Runner 仅在本地 payload 中转换各来源的 clone_url，并保持 main 与顶层 clone_url 一致；不回写 API 对象，不改 origin_url、commit_id 或 exports。rpmbuild 在同一业务容器内按转换后的地址拉取并检出固定提交，再处理 exports；不重新解析 ref 或读取仓库清单覆盖计划。
- 同包多个 spec Job 使用相同源码计划，各自独立准备目录；同一 Snapshot 下的 Job 重试复用计划。自定义命令 Job 不自动启用此协议，仅默认 RPM/明确声明消费该计划的 CT 执行路径使用。

校验由 [API Server](ebs-apiserver.md#多源码状态与任务校验)负责；Git 读取及解析由 Snapshot Controller 执行。DeepCopy 和 API Server OpenAPI 已同步，Gateway OpenAPI 的生成结果另行提交。Snapshot 的 ES status 使用 dynamic=false，新字段完整存储在 _source、不参与检索，无需新增索引字段；Snapshot Controller 读取完整对象，BuildInfo 的字段投影包含完整包级源码结果，不自动兼容旧快照。

---

### VersionConstraint

```go
type VersionConstraint struct {
    GT string `json:"gt,omitempty"`
    GE string `json:"ge,omitempty"`
    EQ string `json:"eq,omitempty"`
    LE string `json:"le,omitempty"`
    LT string `json:"lt,omitempty"`
}
```

| 字段 | Go 类型 | 说明 |
|------|---------|------|
| `gt` | string | `>` |
| `ge` | string | `>=` |
| `eq` | string | `=` |
| `le` | string | `<=` |
| `lt` | string | `<` |

---

## 附录 A：状态枚举汇总

| 资源 | Phase 可选值                                                                             |
|------|---------------------------------------------------------------------------------------|
| Project | `Active` / `Terminating`                                                              |
| Snapshot | `Pending` / `Processing` / `Active`                                                   |
| Build | `Pending` / `Prepared` / `Processing` / `Success` / `Failed` / `Aborted` |
| BuildInfo | `Pending` / `Processing` / `Completed` / `Failed` / `Aborted`                         |
| RpmRepo | 过程仓无 phase；正式发布：`Pending` / `Creating` / `Ready` / `Failed` / `Skipped` |
| Job | `Pending` → `Running` → `Succeeded` / `Failed` / `Aborted`                            |
| Runner | `Offline` ↔ `Online`                                                               |

## 附录 B：结构体引用关系图

```
ProjectSpec
├── PackageRepo
└── BootstrapRepo

SnapshotSpec
└── PackageRepoStatus

BuildInfoSpec
└── BootstrapRepo

BuildInfoStatus
└── SpecResults
    └── SpecResult
        └── MissingDep ──▶ VersionConstraint

BuildGraphStatus
└── BuildGraphNode ──▶ VersionConstraint

RpmRepoStatus
├── RpmRepoRepositoryStatus
│   └── RepositoryTransition ──▶ RepositoryInput
└── RpmRepoReleaseStatus ──▶ ReleaseTransition

BuildResourceContent
├── ResourceRequirements (default)
└── PackageResourceConfig
    ├── ResourceRequirements (default)
    └── ResourceRequirements (arches)

JobSpec
├── ResourceRequirements
└── Toleration

RunnerSpec ──▶ RunnerTaint
RunnerStatus
├── RunnerAddress
└── RunnerInfo
```
