# EulerMaker 前端设计

## 一、文档状态

构建配置支持运维编辑发行版/架构/镜像映射；工程统一选择发行版，构建目标仅选择架构，选项读取 Gateway 的 `/apis/ebs/v1/build-targets` 投影，并保留旧工程已失效的目标值；规则见 [构建配置设计](data-models~config.md#26-前端与-ebsctl)。Project 的 `distro` 字段在前端统一显示为“发行版”。运维页面同时提供全局 Script 管理，脚本执行接入范围见 [Script 设计](data-models~script.md)。

构建目标投影按需加载：通过登录及操作权限检查后，打开创建工程、编辑构建架构或发起构建表单时请求，重新打开时刷新，并发加载合并为一次请求。浏览工程列表和详情不自动加载；YAML 导入不请求选项，构建目标合法性由 apiserver 校验。

本文定义 EulerMaker Web 控制台的首版产品范围、技术架构、页面结构、权限行为、API 对接、实时日志、安全边界、部署方式和验收标准。

本文记录当前页面与接口行为，性能、测试目标和待完善能力单独说明。资源访问以当前 `ebs/v1`、`iam.ebs/v1`、Gateway 和 Artifact Manager 契约为准；资源字段的权威定义位于 [`api/ebs/v1`](../../../api/ebs/v1) 和 [`api/iam/v1`](../../../api/iam/v1)。

API 文档页面见 5.10，文档发布契约由 Gateway 设计定义。

社区 OAuth/OIDC 登录、首次登录注册补全及回调已实现，社区基本注册和登录已验证，安全及异常场景仍需验收；不提供已有账号关联。交互和认证契约见 [OAuth 登录设计](ebs-gateway.md#oauth-login)。登录页通过 `/auth/providers` 选择本地密码模式或社区模式，查询失败不回退开放密码表单；社区模式隐藏本地注册入口和密码修改表单。业务 API 保持 Bearer Token，JWT 保存在 sessionStorage。

OAuth 回调 `/auth/callback` 和注册补全 `/auth/register` 是前端页面，代理需精确匹配后返回 SPA，其余 `/auth/` 继续转发 Gateway。回调页读取 code/state 后立即清除 URL，再通过同源 POST 交给 Gateway 验证；回调及注册提交携带加密 HttpOnly Cookie，不能沿用普通 API 的 `credentials: omit`。JWT 直接从成功 callback/register 响应写入 sessionStorage，不另设换票流程。需要补全注册时，先将回调返回的 registrationID、expiresAt、profile 保存到 sessionStorage；注册页刷新从该存储恢复信息和草稿，不提供服务端恢复接口，信息缺失或过期时重新登录。未知结果的只读确认按 [OAuth 前端交互](ebs-gateway.md#107-前端交互)实现，表单锁定只约束交互，不代替 IAM 并发唯一性校验。

---

## 二、背景与目标

目标资源模型包括 Project、Snapshot、Build、BuildInfo、RpmRepo、Config、Job 和 Runner 等 Kubernetes 风格资源，以及用户认证、Project 授权、产物下载和实时日志能力。当前需要一个面向社区用户、项目维护者和系统运维人员的 Web 控制台，把资源 API 组织成可理解、可操作的构建工作流。

首版目标：

- 匿名用户可以浏览 Project 及其公开构建资源。
- 注册用户可以创建 Project，管理自己拥有或参与的 Project，并发起构建。
- Ops 可以按 owner/member 关系管理 Project 并发起构建，同时管理 Config 和 Script，查看 Runner 运行状态并执行驱逐或取消驱逐。
- Admin 可以管理普通 User 和 MachineAccount，并具备系统级资源能力。
- 前端能力模型只根据用户权限和 Runner 身份展示功能。
- 用户可以查看 Build、Job、RPM 仓库和产物状态，并实时查看 Job 日志。
- 前端严格遵守 Gateway 的认证和授权边界，不直连 `ebs-apiserver`。
- API 类型、查询和错误处理集中管理，避免页面直接拼装后端请求。

首版不包括：

- 在浏览器中编辑任意资源 YAML 或 JSON。
- 提供任意 Job、Runner 或控制器维护的 `status` 编辑器；Runner 驱逐和取消驱逐使用下文定义的受控状态操作。
- 编排流水线、审批流和通知中心。
- 多集群切换。
- 在前端保存 Git、仓库或 Runner 凭据。
- AI 助手。

---

## 三、设计原则

### 3.1 Gateway 是资源访问边界

浏览器对 EBS 和 IAM 资源的请求统一发送到 `ebs-gateway`。前端、静态文件服务器和浏览器都不能持有 apiserver 的内部证书，也不能通过单独的匿名代理绕过 Gateway 的路由白名单、限流、审计和身份校验。

### 3.2 后端负责授权，前端负责解释能力

前端根据身份和 Project labels 控制导航、按钮和提示，让用户只看到合理操作；Gateway 仍是最终授权方。前端解析 JWT 只用于即时展示，不能把 JWT payload 视为授权结果。

### 3.3 资源模型优先

页面状态以服务端资源为准。创建、修改或中止请求成功后重新读取相关资源，不在浏览器中模拟控制器状态迁移。

### 3.4 URL 可恢复

Project、资源名称、页签、搜索条件、筛选条件和当前页应进入路由或 query。刷新页面、复制链接和浏览器前进后退后，用户仍能回到相同视图。

### 3.5 大数据按需加载

列表使用服务端分页。Project 详情按页签加载资源，不在进入页面时并发读取所有子资源。日志和大对象使用字段投影、Range 或下载接口，不一次性保存在 Pinia。

### 3.6 失败必须可见

实时请求失败时显示错误和重试入口，不能自动回退到 mock 数据。演示数据只能由开发或显式演示模式启用，并持续显示“演示数据”标识。

---

## 四、用户与权限

### 4.1 身份类型

| 身份 | Type | Scope | 前端职责 |
|------|------|-------|----------|
| 匿名用户 | 无 | 无 | 浏览公开 Project、Snapshot、Build、BuildInfo、RpmRepo 和 Job |
| 普通用户 | `user` | `ebs:user` | 创建 Project；操作自己拥有或参与的 Project |
| 运维用户 | `user` | `ebs:ops` | 继承普通用户的工程权限；管理 Config、Script 和 Runner，支持驱逐与取消驱逐 |
| 管理员 | `user` | `ebs:admin` | 管理非管理员 User 和 MachineAccount；具备系统级业务资源能力 |

用户 scope 互斥，不在令牌中组合。`ebs:ops` 通过 Gateway 授权策略继承普通用户的 owner/member 工程权限，同时保留额外的运维能力。正常交互式登录只会获得 `ebs:user`、`ebs:ops` 或 `ebs:admin`。Runner 是机机身份，不携带用户 scope，也不能通过 Web 控制台登录。

### 4.2 Project 关系

前端从 Project labels 解释普通用户与 Project 的关系：

```text
ebs.io/member-user.alice: owner
ebs.io/member-user.bob: builder
ebs.io/member-user.carol: owner
```

工程成员按 `owner`、`builder` 顺序展示，组内按用户名排序。仅 `owner` 可管理成员。添加时可在用户名旁直接选择角色，点击添加、按回车或直接保存均使用所选角色。每次添加后默认恢复为 `builder`。最后一名 `owner` 的角色选择和移除操作禁用。保存时由 apiserver 复核有效 owner 和新增 owner 的配额。

普通用户、Ops 和 Admin 创建 Project 时均由 Gateway 将当前用户的成员角色设为 `owner`。这些 labels 管理写权限，不表示 Project 的读取可见性；Gateway 白名单内的 Project 及其业务资源均允许匿名读取。

### 4.3 页面能力矩阵

| 能力 | 匿名 | User Owner | User Builder | Ops | Admin |
|------|------|------------|-------------|-----|-------|
| 浏览公开业务资源 | 是 | 是 | 是 | 是 | 是 |
| 查看 API 文档 | 是 | 是 | 是 | 是 | 是 |
| 创建 Project | 否 | 是 | 是 | 是 | 是 |
| 修改 Project spec | 否 | 是 | 否 | 仅 owner | 仅 owner |
| 管理 Project 成员 | 否 | 是 | 否 | 仅自己拥有的 Project | 仅自己拥有的 Project |
| 创建或中止 Build、中止 Job | 否 | 是 | 是 | 同普通用户 | 同普通用户 |
| 删除 Build | 否 | 是 | 否 | 仅 owner | 仅 owner |
| 读取 Config | 不允许 | 不允许 | 不允许 | 全部（含 list） | 全部（含 list） |
| 修改 Config | 否 | 否 | 否 | 是 | 是 |
| 查看 Runner | 否 | 否 | 否 | 是 | 是 |
| 管理 Runner | 否 | 否 | 否 | 是 | 是 |
| 管理 User/MachineAccount | 否 | 否 | 否 | 否 | 是 |

按钮是否显示由前端能力函数统一判断，例如 `canEditProject(identity, project)`；页面不得散落 scope 字符串比较。服务端返回 403 时，以服务端结果为准并刷新当前资源。

---

## 五、信息架构

### 5.1 路由

```text
/                              -> /projects
/login
/register
/projects
/projects/:name                 # tab=overview / builds / config
/operations                    # /runners 为别名
/admin                         -> /admin/users
/admin/users
/admin/machineaccounts
/settings
/api-docs                      # 公开只读 API 文档
```

工程详情通过页签组织软件包、构建历史、依赖图谱和工程配置。选中 Build 后在右侧展示构建详情，展开 spec 后展示 Job，再在 Job 条目内展示日志和产物；没有独立的 Build/Job 详情路由。全局 Config 和 Script 在运维页面管理。

### 5.2 全局导航

全局导航包括：

- 工程
- API 文档，匿名及登录用户均可查看
- 运维管理（含机器管理），仅 Ops 和 Admin 显示
- 账号管理，仅 Admin 显示
- 账号菜单：个人信息、语言、主题、退出

导航在小屏设备折叠为菜单。不得在固定宽度头部同时排列全部导航、法律链接和设置按钮。

### 5.3 默认入口

根路径重定向到工程列表，不另设首页或全局监控面板。

### 5.4 工程列表

工程列表展示：

- `metadata.name`
- `spec.displayName`
- `spec.description`
- `status.phase`
- owner、当前用户关系
- Build target 摘要
- `metadata.creationTimestamp`

工程列表按类型分页加载全部工程后，在前端进行文本搜索、发行版筛选、排序和分页；关系筛选按当前用户成员标签存在性查询，仅保留角色为 `owner` 或 `builder` 的工程。发行版筛选位于发行版表头，选项来自工程的 `spec.distro`；工程名表头使用上下箭头，点击后按工程名（`metadata.name`）在升序、降序间切换，初始仍按创建时间倒序。发行版表头使用下拉箭头展开筛选菜单。筛选、排序或每页数量变化时回到第一页。

工程列表提供两种创建入口：

- “创建工程”使用结构化表单填写工程名、显示名称、说明、默认 Git 引用、发行版 和首个目标架构。工程名在客户端按 DNS label 规则预检；普通用户、Ops 和 Admin 创建的工程均由 Gateway 注入当前用户作为 owner。
- “导入 YAML”读取或粘贴单个 `ebs/v1 Project` 清单。客户端解析 YAML，校验 `apiVersion`、`kind`、工程名、distro 和非空的 `buildArches` 字符串数组，架构值必须非空且不得重复；提交前移除 `status` 和服务器维护的 metadata 字段。该入口只用于创建 Project，不构成通用资源 YAML 编辑器。

两个入口共用 `POST /apis/ebs/v1/projects`。匿名用户点击后进入登录页并返回工程列表。409 冲突、校验错误和权限错误都在弹窗中保留输入并以当前界面语言展示。

### 5.5 工程详情

工程页面依次使用四个一级 Tab：“工程详情”展示软件包仓库、累计 Spec 结果和软件包的 Job 历史；“构建历史”展示 Build、运行中任务统计和构建详情；“依赖图谱”展示构建的 BuildGraph；“工程配置”维护基础配置、Build targets、Bootstrap repositories、成员及 buildPayload。默认 ref 和创建时间显示在顶部工程容器。页签状态写入 `tab` 查询参数，可刷新和分享。

工程摘要及软件包列表的字段投影均包含 `spec.packageURLTemplate`。同一 resourceVersion 的分段响应合并时保留已读取的字段；版本不一致时重新读取完整 Project。删除软件包仅移除对应的 `packageRepos` 条目，提交时保留模板和 UID/resourceVersion，避免省略 URL 的其他软件包失去仓库地址来源。

软件包仓库搜索仅按软件包名进行不区分大小写的子串匹配。搜索词会去除首尾空白，清空后显示全部软件包。

软件包列表及 URL 悬浮提示优先展示显式 `url`，省略时使用 `packageURLTemplate` 将 `{name}` 替换为路径段编码后的包名，两者都没有时显示“—”。补全仅用于展示，编辑框和提交数据保留原始 URL，不把模板生成的地址回写 Project，也不应用于 Bootstrap 仓库。

软件包 Git ref 列及悬浮提示按 `commitID`、包级 `ref`、工程 `defaultRef` 的优先级展示原始完整值，不转换为 Branch/Tag 简写；全部缺失时显示“—”。编辑和保存使用包级原始值，不回写继承的引用。

软件包列表操作列提供“构建”按钮，沿用工程的构建权限，不要求工程编辑权限。点击后复用构建目标选择弹窗，固定 `buildType=single`、`packages=[当前仓库名]`，不提供其他软件包选择；每个选中的目标分别创建 Build，成功后切换到构建历史。顶部单包构建入口仍支持选择多个仓库。

仅从软件包列表打开的固定仓库构建弹窗提供默认留空的 Git ref 输入框，顶部支持多仓库选择的单包构建弹窗不提供该选项。留空时不发送 annotation；非空时将完整 `refs/...` 引用原样写入每个新 Build 的 `metadata.annotations["ebs.io/git-ref"]`，例如 `refs/merge-requests/501/head`。该输入只覆盖本次构建，不修改 Project；每次打开弹窗均重置为空，引用合法性由 apiserver 最终校验。

依赖图谱按需加载，使用 `tab=graph`。构建选择仅展示非 single 构建，通过 `labelSelector=ebs.io/build-type!=single` 在服务端过滤后按 50 条分页，只读取名称、构建类型和目标摘要。构建历史选中非 single 构建时沿用该选择，否则默认选择列表第一项；图通过同 Project、同名 `buildgraphs/{buildName}` 获取。

图谱展示区域内提供统一查找栏，忽略大小写并按子串匹配全部直接上游、中心节点和直接下游，包括滚动区域外的节点。查找不筛除节点或连线，不改变当前中心节点或重新请求 API；高亮全部匹配项，显示当前位置及匹配总数，支持上一项/下一项循环跳转并自动滚动定位。Enter/Shift+Enter 切换匹配项，Esc 清空；焦点在图谱区域内时 Ctrl+F/Command+F 聚焦查找栏。切换中心节点时清空查找。

左侧节点列表支持搜索和分页，以选中 spec 为中心显示全部一跳上游/下游，不对邻居分页；上游、下游各为单列，支持列内独立上下滚动，中间节点保持固定，较短列表垂直居中。弧线跟随列内滚动，仅绘制可见邻居的连线；窄屏可横向滚动画布。箭头从依赖提供者指向使用者，实线表示构建依赖、虚线表示安装依赖，保留两类依赖的独立版本约束；标记破环节点并单独显示自依赖。点击节点继续探索并重置两侧滚动位置，刷新时重新获取数据；切换构建、Project 或离开 Tab 会取消过时请求。尚未建图、空图和读取错误分别显示对应提示。

构建历史采用主从布局：左侧分页展示构建名称、状态、类型、目标与开始时间，支持隐藏单包构建；右侧展示所选 Build 的状态与 BuildInfo 的 spec 构建状态，支持搜索、状态过滤和分页。点击 spec 展开对应 Job 列表，点击 Job 名展开日志和 RPM 下载列表。用户有权限且 Build 处于 `Pending`、`Prepared` 或 `Processing` 时，该条列表记录提供中止按钮；二次确认显示当前状态，操作后重新读取构建历史。窄屏设备按列表、详情的顺序改为上下布局。

Spec 状态列表展示包的 Commit ID：从 `BuildInfo.status.specResults` 条目 key 的第一段提取仓库名，再从同工程、同构建名称的 `Snapshot.status.packageRepoStatuses[repoName].commitID` 读取。列表显示前 12 位，悬停显示完整值。Snapshot 与 BuildInfo 并行读取，使用 `includeFields=status.packageRepoStatuses` 避免获取 Snapshot spec；刷新按钮仅显示图标，并重新加载两者。Snapshot 读取失败时单独提示，构建状态仍正常显示；切换构建时清空旧数据并取消旧请求。

工程详情默认采用等宽双栏布局，左侧展示软件包仓库列表，右侧默认展示所有构建架构的累计 Spec 结果总览，窄屏改为上下排列。点击软件包名称后，右侧切换为该包的构建历史。关闭历史后恢复之前的总览或架构详情，保留筛选条件和页码。

软件包构建历史按开始时间从新到旧展示任务名称、Git ref、Commit ID、架构、状态和开始时间，未开始的任务使用创建时间。Git ref 列展示 Job 的 `ebs.io/git-ref` 注解。Commit ID 列展示 Job 的 `ebs.io/git-commit` 注解前 12 位，悬停显示完整哈希。缺少对应注解时该列显示“—”。发行版在表格上方统一显示。点击任务名称可在该行下方查看 RPM 下载列表和展开日志。历史查询仅使用 `ebs.io/package-name` label selector：客户端使用[标签约定](labels.md#7-job-构建归属标签)中的规则从 `PackageRepo.name` 计算查询值，请求所属工程的 Job 列表；界面显示 Project 中的完整名称，不显示截断或编码后的 label 值。没有该标签的存量 Job 不出现在包级历史中。

软件包构建历史使用服务端分页，每次请求一页，传入 `sortBy=-status.startTime` 和 `limit`，默认每页 20 条，可切换为 50 或 100 条。前端保留已访问页的 `continue`，通过 `metadata.remainingItemCount` 计算总数和总页数。翻页时收起已展开的任务和日志，切换软件包或每页条数时从第一页重新查询。分页令牌无效或过期时重新加载第一页。部署时先更新 API Server，再更新前端。

一个 Project 对应一套发行版构建环境。工程创建时选择 `spec.distro`，创建后的工程配置仅以“发行版”只读展示，构建架构列表读写 `spec.buildArches` 字符串数组；架构选项取构建目标投影中该 distro 的 arches。工程 owner 可修改架构列表，至少保留一个非空且不重复的架构，并以包含当前 `resourceVersion` 的完整 Project 执行 PUT。发生 409 时保留弹窗内容并提示重新加载后处理冲突。

非 single 构建弹窗在每个架构目标旁显示“发布”及勾选框，每次打开默认勾选；所选目标各自创建 Build，独立的发布选项写入对应 `Build.spec.publish`，不写入 Project。single 弹窗不显示该选项，请求不携带 `publish`。

Bootstrap repositories 同样向工程 owner 提供列表编辑能力。每项包含名称与仓库地址，允许新增、删除、修改或保存空列表以清除配置，并复用 Project PUT、`resourceVersion` 和冲突处理流程。

工程页顶部的“前往下载 Repo 源”根据当前 Project 的 `metadata.annotations["ebs.io/artifacts"]` 选择发布仓。默认实例使用 `/repositories/{project}/`，编号实例使用带前缀的路径，例如 `/art-02/repositories/{project}/`。工程注解保存后链接随之更新，历史 Job 的日志和产物仍按各自的注解访问。实例名不受支持时显示提示并隐藏下载链接。

工程配置采用左右分区：左侧依次展示基础配置、构建架构、Bootstrap repositories、用户管理、工程注解和工程标签，右侧使用等高独立面板完整展示 `buildPayload`；Package repositories 位于工程详情 Tab。窄屏设备按左侧面板、Build payload 的顺序折叠为单列。

工程配置与软件包列表编辑要求当前用户为 owner，Ops/Admin 无跨工程特权。工程标签支持 owner 新增、修改和删除，成员标签由成员管理面板维护，在标签编辑器中只读；普通用户不能修改已有工程类型及构建用途，Ops/Admin owner 均可修改工程类型和用途。标签键值与重复键在前端预检，最终权限由 Gateway 校验。保存前读取最新 Project 并核对 UID，仅对变更的标签发送携带 UID/resourceVersion 的 Merge Patch，删除使用 null；保留无关标签的并发修改，同一键冲突时保留草稿并提示。保存成功后使用返回的 Project 更新页面。

工程注解支持 owner 以键值形式新增、修改和删除 `metadata.annotations`，值支持多行文本和空字符串。注解区位于用户管理下方、工程标签上方；`ebs.io/artifacts` 仅 Ops/Admin 且为工程 owner 可新增、修改或删除，普通 owner 对该项只读但仍可编辑其他注解。该项用于选择 Artifact Manager 实例，未设置时使用 default，已有 Job 保持原实例。保存前校验键格式与重复键，并读取最新 Project 核对 UID 和 owner；仅对改动键发送携带最新 UID/resourceVersion 的 Merge Patch，删除使用 null。无关并发修改保留，同一键冲突或请求失败时保留草稿，不自动重试；实例有效性由服务端校验。

具有工程编辑权限的用户可在 Build payload 面板内切换编辑状态。编辑时只读代码块替换为保留换行的多行文本框，并提供取消和保存操作；保存复用 Project PUT 与冲突处理，失败时保留草稿。

详情页提供“导出 YAML”操作，读取完整 Project 后下载为 `<metadata.name>.yaml`。导出包含 metadata、spec 和 status；再次导入创建时移除 status 和服务端维护的 metadata 字段。

Project 默认引用保留 Branch/Tag 类型选择及名称输入；软件包引用类型增加 Commit ID，共用同一输入框。选择 Branch/Tag 时补全为 `refs/heads/<name>` 或 `refs/tags/<name>` 并清空 commitID；选择 Commit ID 时要求完整 40 位小写 SHA，写入 commitID 并清空 ref。编辑时优先显示已有 commitID，否则从完整 ref 拆分类型与名称。已填写的完整 `refs/...` 原样提交，不重复添加前缀。Branch/Tag 输入留空时使用 Snapshot 中固化的 defaultRef。软件包列表维护 `spec.packageRepos` 的 name、URL、ref 和 commitID，引用列优先显示固定提交。包级历史按上述标签查询。

构建详情读取 BuildInfo 的 `status.specResults`，Spec 状态列按准备和构建结果展示：`InstallFailed` 在前端归入
`Succeeded`，计入成功数量并参与成功状态筛选，不单独提供安装失败筛选项，也不因此加入失败仓库列表。
后端安装检查状态不变，包级诊断仍直接展示 `message`。PrepareFailed、BuildFailed、RpmDependsMissing 计入失败，
RpmDependsMissing 展示“依赖不满足”并参与状态过滤，ArchUnsupported 和 Skipped 分别统计。Skipped 显示为“已跳过”，可按状态筛选并查看触发种子，不加入失败列表。解析失败时显示来源 key，
只有存在 specName 的条目可以展开 Job 列表。失败仓库列表仅从 PrepareFailed、BuildFailed、RpmDependsMissing
条目的 key 去重推导，ArchUnsupported 不加入失败列表，但仍保留独立计数、Spec 状态展示和筛选。
Snapshot、BuildInfo 和 RpmRepo 为控制器维护的只读资源，前端不提供创建入口。

**工程累计构建结果。** 按工程配置的架构顺序展示总览，每个架构独立查询最近一次未删除的发布 Build（`ebs.io/target-arch=<arch>`、`status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null`、`limit=1`），再按名称[读取 BuildResult](ebs-gateway.md#build-result)。点击“查看详情”展示对应架构的 Spec 列表，返回总览复用已加载的数据。删除构建完成后刷新总览，不在浏览器回放历史 BuildInfo。各架构分别提示尚无发布、该版本未保存结果、暂无 Spec 和查询失败，失败时可单独重试。

累计结果按完整 Spec 键和状态展示、筛选和分页。成功、失败、架构不支持分别计数，保留 `InstallFailed` 原始状态并计入失败。`仓库名/` 表示发现 Spec 前的仓库级失败，前端忽略这些条目。不从文件名推断包名，不提供来源构建跳转或 Job 展开。累计结果仅在工程详情页展示。构建历史通过所选构建的 BuildInfo 展示本轮 Spec 状态、诊断和 Job。

Project 普通配置使用结构化表单。复杂且可能丢失未知字段的对象不能通过“读取—局部表单—整体 PUT”更新，应发送 Merge Patch，并携带当前 `resourceVersion`。发生 409 时保留用户草稿，重新加载服务端对象并提示用户比较后重试。

只有工程 Owner 可删除终态构建。已标记删除、正在跟踪删除结果或缺少名称、UID、resourceVersion 的记录不显示删除按钮。single 构建自身的删除无需跨构建检查。

进入构建历史或切换列表页时，前端仅对当前页有非 single 删除候选的架构执行独立查询。按工程和架构筛选 `metadata.deletionTimestamp=null` 的 Build，每页最多 100 条，只读取名称、UID、阶段、状态和基线名称。查询从第一页开始，使用独立的分页令牌，包含被列表筛选隐藏的 single 构建。列表可先行展示，检查完成后才显示符合条件的删除按钮。

- 同架构存在任何非终态构建时，隐藏该架构全部非 single 构建的删除按钮。
- 其他构建的 `status.baseBuildRef.name` 引用了某条记录时，该记录不可删除。
- 已发布构建（`Success/publish`）仅允许删除同架构最新已发布的一条。
- 查询失败时隐藏受影响架构的非 single 删除按钮并提供重试。切换工程、页签或列表页时取消旧检查。最终资格由 API Server 校验。

删除确认框根据冻结的 baseBuildRef 显示具体回滚构建名；空引用明确提示撤销发布和仓库不可用，
缺失引用则禁止确认。请求携带原 UID/resourceVersion。409 按标准 Status.details.causes 中的
BuildNotLatestPublished、BuildDependency、BuildTargetBusy 分别提示非最新版本、依赖和并发占用，
并以文本展示后端具体说明。未知冲突仍展示后端说明，不统一当作记录已变化，也不自动换版本重试。

DELETE 成功只表示受理。前端每 5 秒按名称查询待删除 Build，离开当前历史页仍继续跟踪；
查询失败显示提示并重试，不推断完成。收到 404 或确认同名对象 UID 已替换才确认原对象删除完成，
重新从第一页查询，避免使用旧分页快照，并重新检查当前页的删除条件。
离开工程或卸载页面时停止旧任务的状态更新；再次加载列表时恢复对删除中对象的跟踪。


### 5.6 Build 创建流程

工程详情提供全量构建、增量构建、单包构建和指定增量四个入口。单包构建与指定增量弹窗从 `Project.spec.packageRepos` 展示可搜索的软件包多选列表，至少选择一个软件包，并将所选名称写入 `spec.packages`；全量和普通增量不提交该字段。四种类型均在弹窗中选择工程已配置的 Build target，默认全选；每个目标创建一条 Build 记录。

请求体严格使用当前 `BuildSpec`：

```yaml
apiVersion: ebs/v1
kind: Build
metadata:
  name: 0aa1fe2e-7d5d-46d1-9d2d-c31a331c1732
spec:
  buildType: specified
  packages:
    - kernel
  arch: x86_64
```

Build 创建请求提交 `arch`，不包含发行版字段；构建历史与详情统一从所属 Project 的 `spec.distro` 展示发行版。工程发布源的选择仅需 Project，生成 `/repositories/{project}/` 基础地址，由构建流程按目标 arch 追加；不再按发行版筛选。

引导仓在 Project 中配置，由 Build Controller 创建 BuildInfo 时复制到其 spec；基础构建关系从服务端 `status.baseBuildRef` 展示。

### 5.7 Runner 页面

机器管理顶部展示 Runner 总数、在线 Runner 数（`Online`）、活跃 Job 数、CPU 总量和内存总量。统计复用完整 Runner 列表，不受搜索和分页影响。容量按已上报的 `status.capacity` 汇总，包含离线和已驱逐的机器。活跃 Job 数累加最近一次上报的 `status.activeJobs`，离线数据可能过期，不等同于 `Job.status.phase=Running` 的数量。

Runner 列表使用单个搜索框，支持 `name:runner-01 labels:ebs.io/pool=gating` 组合查询，不带前缀时按名称搜索。
首次分批加载完整 Runner 列表，名称和标签筛选后在前端分页，默认每页 20 条，可切换为 50 或 100 条。输入、搜索和翻页均不触发 API 请求。
成功提交搜索或切换每页条数时回到第一页。刷新或移除机器后保留当前页，若页码超出范围则回到最后一页。
标签支持 `key`、`!key`、`=`、`==`、`!=`、`in`、`notin`，多条件以逗号分隔；格式错误时提示并保留上次筛选。
筛选不缩小补全范围，清空搜索框并搜索恢复全部范围。刷新或修改 Runner 后重新加载完整列表，保留已应用的筛选并更新补全候选。

运维列表中的 Runner 名称链接到 `/operations/runners/{name}`（别名 `/runners/{name}`），详情路由同样仅允许 Ops/Admin。
详情页按名称 GET 单个 Runner，展示基础信息、状态、CPU/内存及其他资源的 capacity/allocatable、Agent 版本、标签、
注解、污点、地址和 Conditions；可分配容量不解释为当前剩余资源。标签的 key/value 同行展示，Ops/Admin 可在详情页编辑普通标签，
采用标签键值校验和并发冲突处理，系统标签和能力标签保持只读。污点卡片支持编辑，其余信息只读，支持手动刷新、错误重试和空字段占位。
切换 Runner 或离开页面取消旧请求，迟到响应不能覆盖新对象。返回按钮定位 `/operations?section=runners`，直接显示 Runner 列表。

Runner 页面展示：

- 名称、`spec.instanceID`、类型、架构和是否不可调度。
- phase、heartbeat、capacity、allocatable。
- 地址、操作系统、内核、运行时和 Agent 版本。
- labels、taints 和 conditions。

Ops 和 Admin 均可进入运维页面查看 Runner，并编辑标签和污点、执行驱逐、取消驱逐和移除；普通用户不显示该入口，也不能通过前端路由直接进入。前端暂不提供创建或调度开关入口。

- 标签编辑区域展示全部标签，支持自定义管理标签的添加、修改和删除；`ebs.io/runner-type`、`ebs.io/runner-arch` 和 `ebs.io/runner-capability.*` 在前端只读。保存前校验键值格式和重复键；类型和架构由 Runner 维护，能力标签仅在首次创建时通过 `--labels` 初始化，重新注册不覆盖已有值，编辑区域明确提示此行为。
- 保存标签前 GET 最新 Runner 并核对 UID，只对相对开始编辑时发生变化的键提交 Merge Patch（删除写 null），保留并发新增或修改的无关标签。同一标签已被并发改为其他值时提示冲突，不覆盖；PATCH 携带最新 UID/resourceVersion，仅修改 metadata.labels，不修改 spec/status。请求失败保留草稿并显示错误，不自动重放。
- 污点支持添加、修改和删除，校验键值格式、效果和 key/effect 组合唯一性。保存前 GET 最新 Runner，核对 UID 和删除状态；污点数组被并发修改时提示冲突。PATCH 携带最新 UID/resourceVersion，仅替换 spec.taints，清空使用空数组；无修改不提交 PATCH，失败保留草稿，成功重新加载详情。删除中的 Runner 不提供编辑入口。
- 污点效果与调度器保持一致：NoSchedule、NoExecute 阻止不容忍该污点的新任务调度，PreferNoSchedule 降低调度优先度；当前 NoExecute 不触发运行中任务的驱逐。

- 非 `Evicted` Runner 显示“驱逐”，`Evicted` Runner 显示“取消驱逐”，操作均需二次确认。
- 提交前 GET 最新 Runner，确认 UID 与选中对象一致，并携带最新 resourceVersion PATCH `/runners/{name}/status`；驱逐写 `Evicted`，取消驱逐写 `Offline`，等待新心跳恢复 `Online`，不修改 `spec.unschedulable`。
- 最新对象已驱逐或已解除驱逐时，对应操作不重复写入；UID 不一致时提示冲突。404、403、409 等错误显示在确认弹窗中，不自动重放写请求。
- 仅 `Evicted` 或 `Offline` Runner 可移除；确认前 GET 最新 Runner 并再次检查状态和 UID，DELETE 时携带最新 resourceVersion 和 UID 作为前置条件。在线或状态已变化的 Runner 不执行删除。
- 不提供任意 status 编辑入口；按钮权限只用于交互，最终授权由 Gateway 执行。

### 5.8 用户与 MachineAccount 管理

Admin 用户管理页支持：

- 列出和读取 User，包括 Admin User。
- 修改非 Admin User 的 `enabled`、单一 scope、`displayName` 和 `email`。
- 删除非 Admin User。
- 修改自己的密码。

**工程数量配额管理**

- Admin 用户管理页增加“工程数量上限”，对应 `User.spec.quota.projects`；新注册用户为 20，未配置显示“未限制”。
  输入框接受 0–2147483647 的整数，0 显示为“禁止新建工程”；留空表示未限制，通过 Merge Patch 删除
  `spec.quota.projects`，保留其他配置。恢复默认值显式写入 20，不通过删除字段恢复。
- 所有账号统一使用“编辑”按钮；管理员账号的弹窗仅允许编辑配额，只提交 `spec.quota`，原有资料编辑和
  删除操作仍禁用。Ops 和普通用户不展示配额管理能力，后端授权不依赖按钮显隐。
- 打开编辑弹窗和保存前分别读取 User，使用 UID/resourceVersion 确认对象并提交；版本变化或 404/409 时
  保留输入，提示刷新，不自动覆盖。管理员账号只提交配额及 UID/resourceVersion，不携带其他资料字段。
  提示下调不会删除已有工程，仅限制后续新增归属。
- 根据 403 的 `details.causes[].reason` 显示原因：`ProjectQuotaExceeded` 提示新增所有者配额不足；`LastProjectOwner` 提示先指定其他有效所有者。权限不足仍显示通用提示。
- 首版展示配置上限，不新增实时用量 API，也不把分页工程列表的条数当成准确用量。字段和计数契约见
  [用户工程数量配额](ebs-apiserver.md#user-project-quota)。配额管理测试覆盖未配置、20、0、非法值、管理员窄例外及冲突。

User 只能通过 `/auth/register` 创建。前端不提供“管理员创建 User 并代设初始密码”的流程，因为 Gateway 的 User API 不接受 POST，Admin 也不能重置其他用户的密码。

MachineAccount 页面支持通过专用接口创建账号、列出和删除账号。创建时由浏览器 Web Crypto API 生成至少 32 字节随机值并编码为无填充 Base64URL client secret，再与账号配置一并提交。Gateway 成功响应不会回显 secret，因此页面只使用提交前的内存副本展示一次；离开结果页面后不再保留，不写入日志、Pinia、localStorage 或 sessionStorage。用户关闭一次性凭据页面前，界面必须明确提示其通过受保护渠道完成下发。

创建 service 账号时可填写工程名称列表，并独立勾选 `projects:update`、`builds:create`、`builds:abort`，分别提交为 `projects` 和 `permissions`。工程名支持换行、空格或逗号分隔，允许工程尚未创建；提交前检查名称格式、重复条目及权限枚举。任一列表为空时允许创建，但提示该账号没有资源操作权限。runner 类型不展示或提交这些字段；创建失败保留表单供重试，重新打开创建窗口重置配置。授权校验由 Gateway 和 apiserver 兜底。

工程范围输入支持特殊值 `*`，表示所有现有及未来工程，必须单独使用，不得与具名工程混用；不支持 `demo-*` 等部分匹配。创建和编辑使用相同校验及提示，`*` 仅扩大工程范围，不自动授予操作权限。

两类机器账号均提供“编辑”操作，名称和类型只读，可修改 Token 有效期（300～86400 秒）；Service 账号还可修改工程范围及权限。保存向具名 MachineAccount 发送 merge patch，包含有效期、适用的授权字段和当前 UID/resourceVersion；不生成或显示新密钥。账号冲突、删除或请求失败时保留草稿，不自动用新版本重试，提示用户刷新列表重新编辑。有效期变更仅影响之后换取的 Token，已签发 Token 的到期时间不变。空授权列表可撤销全部资源操作权限；保存成功后刷新列表，后续请求按最新授权判断。

### 5.9 配置与脚本管理

运维页面提供集群级 `Config/build-resource` 的资源配置页签，解析和编辑其 `spec.content` 中的软件包、架构规则；另有 `Config/build-target` 的构建目标编辑和全局 Script 列表、名称搜索、刷新、创建、正文编辑及删除。Ops 和 Admin 可管理脚本，但默认 `rpmbuild` 不显示删除入口；其他脚本删除前需要确认，并携带 UID/resourceVersion 前置条件。脚本正文按原文保存，不在浏览器中执行，不应包含凭据。

“服务配置”页签管理 `Config/services`，将 Git Server 与 Artifact Manager 实例列表作为同级区域展示，分别编辑控制面地址、内网 Runner 访问地址和外网 Runner 访问地址；支持增删 Artifact Manager 实例。原始配置仅 Ops/Admin 可管理；服务地址不包含认证凭据。字段及消费契约见 [服务配置](data-models~config.md#4-服务配置内容)。

编辑前读取最新对象并确认 UID，保存时携带读取到的 resourceVersion；冲突时保留草稿并提示重新打开，不自动重放更新。前端对三份内置 Config 的 YAML 内容做保存前预检；apiserver 在创建、更新时完整校验通用字段与对应业务内容，Gateway 负责访问权限。消费方读取并反序列化已校验的配置，不重复执行完整业务校验；仍处理接口读取失败、响应契约异常和实际使用项缺失。

当前页面管理 Script 对象；BuildInfo Controller 会在新建 Job 时记录脚本引用，Runner 按引用拉取并执行。修改或删除脚本不会改写已创建 Job 中记录的引用，脚本正文也不固定为历史版本。

### 5.10 API 文档

独立的 `/api-docs` 页面入口位于页脚右侧、“参与贡献”左侧，向所有身份开放。页面展示 Gateway 对外接口，提供业务分组、搜索、路径与方法、认证和权限说明、参数、请求示例、响应及 Schema 浏览；所有身份展示相同内容。

采用左侧目录、右侧详情布局：目录按资源分组，显示 HTTP 方法、名称与路径，可搜索全部接口；目录列表最大高度随外层浏览器窗口调整，超出部分独立滚动。右侧仅展开当前接口，保留路径级参数及完整组件 Schema。选中接口同步到 URL hash，支持复制链接、刷新及浏览器前进后退恢复选择。搜索仅过滤目录，不改变已选接口。移动端通过“接口目录”按钮展开列表，选择后自动收起。

文档唯一来源为同源 `GET /openapi.json`，内容范围、生成及发布由 [Gateway OpenAPI 契约](ebs-gateway.md#53-对外-openapi-文档) 定义。页面直接展示左对齐的文档内容，不另设标题和说明栏；下载 OpenAPI JSON 的入口位于“接口目录”标题右侧，移动端目录收起时仍可下载。前端不维护第二套接口清单，不直接访问 apiserver，也不查询业务资源来生成示例。

页面通过 `swagger-ui-dist` 的本地打包资源嵌入 Swagger UI。`/api-docs-viewer.html` 是独立的 Vite 构建入口，由文档页面的同源 iframe 加载，使 Swagger 的 JS/CSS 按页面加载，并隔离样式和生命周期。展示区域无外框，高度随内容自动调整，使用页面统一纵向滚动。iframe 与父页面同步操作深链接；离开页面即销毁展示环境及高度监听。独立请求完成 JSON 校验后，将文档作为 `spec` 传入，主要配置如下：

```javascript
{
  spec: document, // 固定同源 /openapi.json 的响应
  filter: false, // 搜索由左侧目录负责
  deepLinking: false, // 页面目录管理接口链接和历史记录
  docExpansion: "full", // 仅传入当前选中接口，直接展示详情
  supportedSubmitMethods: [],
  persistAuthorization: false,
  validatorUrl: null,
  queryConfigEnabled: false
}
```

`supportedSubmitMethods: []` 禁用全部 Try it out；插件移除 Authorize 凭据输入入口，但保留文档中的权限说明。文档请求使用 `credentials: omit`，不复用带 Authorization 的业务请求拦截器。Swagger 自身的请求拦截器禁止执行额外请求；仅从固定同源路径加载文档，不接受 URL 查询参数指定外部文档，不调用外部在线校验服务或 CDN。

Nginx 仅为 `/api-docs-viewer.html` 设置 CSP `frame-ancestors 'self'`，允许同源页面嵌入；其他页面仍保持 `frame-ancestors 'none'`。

加载期间显示占位；网络、HTTP 或文档解析失败显示错误和重试入口，不跳转登录页，也不降级显示 apiserver 的内部文档。导航、下载入口和加载/错误提示提供中英文；参数名与资源字段名保持 API 原文。移动端允许代码块横向滚动，搜索和操作展开支持键盘访问。

#### 首版验收

- 匿名及已登录用户都可从导航和直接 URL 打开页面，刷新页面可恢复。
- 文档加载、搜索、分组和深链接正常；加载失败可以重试。
- 页面不出现在线执行或凭据输入入口，不发送业务写请求、会话 Token 或外部校验请求。
- Nginx 与 Vite 均将 `/openapi.json` 转发到 Gateway；未知页面路径仍按原 SPA 规则处理。
- Swagger UI 资源按需加载，既有页面样式与首屏加载不受影响，类型检查和生产构建通过。

---

### 5.11 个人访问凭证

在现有 `/settings` 个人设置页增加“个人访问凭证”区域，供用户创建用于 ebsctl 的 PAT，不放入管理员账号列表，
也不创建 MachineAccount。密码和 OAuth 登录用户均可使用，不能因关闭本地密码登录而隐藏此区域。
前端已接入 Gateway；完整接口及权限规则见 [Gateway 个人凭证](ebs-gateway.md#personal-access-credentials)，命令行用法见 [ebsctl 登录](ebsctl.md#32-登录与-context)。

- 进入设置页时按需调用 `GET /auth/credentials`，仅展示本人有效凭证的名称、创建时间、到期时间和撤销操作。
  显示有效数量 `n/5`；不展示摘要、完整 Token、虚构的最后使用时间或已失效历史记录。
- 创建表单包含名称和有效期，默认 365 天，可选择 1～730 天；前端预检不代替服务端校验。
  已有 5 个有效凭证时禁用创建并提示先撤销；即使本地数量不足，也须处理并发创建导致的
  `409 CredentialLimitExceeded`，刷新列表并保留草稿。
- 明确说明凭证继承用户当前权限，不配置工程范围或细粒度权限；Ops/Admin 创建时额外提示其权限范围。
  自动化服务推荐使用具备最小工程范围和操作权限的 Service 账号。
- 创建成功弹窗仅展示一次完整 PAT，提供复制按钮及 `ebsctl login <gateway> --token-stdin` 使用提示。
  明文只保存在该弹窗的内存状态中，关闭、离开页面或退出登录后立即清除；不写入 localStorage/sessionStorage、
  URL、日志或前端错误监控，也不替换当前浏览器 JWT。复制失败时允许用户手动复制，不自动反复写剪贴板。
- 创建进行中禁止重复提交。超时、网络中断或不确定的错误响应不自动重试，重新读取列表，提示用户撤销未取得明文的
  凭证后再创建；名称不唯一，不能仅凭名称断言某次创建成功。核对提示需主动确认，重新成功读取列表前不允许创建。
- 撤销需确认名称和影响，调用 `DELETE /auth/credentials/{id}`，成功后刷新列表。
  撤销不保证终止已通过认证的在途操作或已建立 Watch；下一次请求或重连将重新核验。
- 所有标签、提示、额度/过期/冲突/失败信息提供中英文。401 沿用会话失效处理，403 不伪装成空列表，
  503 显示服务不可用并保留可恢复草稿。前端不提供找回或再次展示密钥的入口。
- 离开页面或切换账号会取消在途请求并忽略迟到结果，防止已清除的密钥被异步响应重新写入；列表每分钟按到期时间过滤，不将已到期记录计入本地额度。

组件和协议测试覆盖默认 365 天、5 个上限、并发额度冲突、OAuth 模式下入口可见、仅显示本人元数据、一次性明文及
关闭清理、重复点击阻止、创建未知结果不重试、撤销确认和刷新、服务失败与中英文提示。

## 六、技术方案

### 6.1 技术栈

| 技术 | 用途 |
|------|------|
| Vue 3 | 页面和组件框架，使用 Composition API |
| TypeScript | API、表单和视图模型类型约束，启用 strict |
| Vite | 开发服务器和生产构建 |
| Vue Router | 路由、权限守卫和 URL 状态 |
| Pinia | 会话、用户偏好和轻量跨页面状态 |
| 自有 Vue 组件与 CSS | 表单、表格、弹窗、分页和日志展示 |
| @element-plus/icons-vue | 图标 |
| yaml | 工程清单导入导出与配置内容解析 |
| vue-i18n | `zh-CN` 和 `en-US` 国际化 |
| swagger-ui-dist | API 文档页面的只读接口展示，按页面加载 |

首版代码放在仓库的 `frontend/` 目录，与 API 变更在同一 Pull Request 中完成契约更新和验证。

### 6.2 目录结构

```text
frontend/
├── Dockerfile
├── package.json
├── vite.config.ts
└── src/
    ├── main.ts
    ├── App.vue
    ├── api.ts
    ├── types.ts
    ├── router.ts
    ├── styles.css
    ├── assets/
    ├── components/
    ├── composables/
    ├── i18n/
    ├── stores/
    ├── utils/
    └── views/
```

请求封装集中在 `api.ts`，资源类型在 `types.ts`，路由在 `router.ts`；业务组件随页面职责拆分。

### 6.3 API 类型维护

当前前端手动维护 TypeScript 资源类型。API 变更时同步更新 Go 类型、生成的 DeepCopy/OpenAPI、前端类型及使用方，并执行 TypeScript 检查和生产构建。OpenAPI 自动生成 TypeScript 类型尚未接入。

### 6.4 状态管理

Pinia 只保存：

- 当前会话身份和 Token。
- 语言、主题、每页数量等用户偏好。
- 跨页面需要共享的少量资源摘要。

列表、详情、表单草稿和日志状态尽量由页面 composable 管理。资源缓存以完整 API 路径、query 和 `resourceVersion` 为键；写操作成功后失效相关列表和详情缓存。

不把全部 Project 子资源预加载进全局 store。

### 6.5 路由加载与构建产物

路由页面使用动态 import。当前没有接入 ECharts 或 xterm.js；日志以有限大小的纯文本窗口渲染。

首版性能目标：

- 初始入口 JS gzip 不超过 250 KiB。
- 100 行列表交互无明显阻塞。
- 10 MiB 日志不创建与总行数等量的永久 DOM 节点。

---

## 七、API 对接

### 7.1 同源路径

浏览器只访问当前站点：

| 路径 | 上游 | 用途 |
|------|------|------|
| `/auth/*` | ebs-gateway | 注册、登录、Token 检查、密码和 MachineAccount 操作 |
| `/apis/ebs/v1/*` | ebs-gateway | EBS 资源 |
| `/apis/iam.ebs/v1/*` | ebs-gateway | IAM 资源 |
| `/openapi.json`（精确匹配） | ebs-gateway | 匿名获取对外接口文档，不进入 SPA fallback |
| `/artifacts/v1/*` | 默认 Artifact Manager | 产物、Manifest 和日志读取 |
| `/art-<数字>/artifacts/v1/*` | 对应实例的 Artifact Manager | 指定实例的产物、Manifest 和日志读取 |
| `/repositories/*`、`/art-<数字>/repositories/*` | 默认或指定实例的 Artifact Manager | 发布仓浏览和下载 |
| 其他路径 | frontend | 静态资源和 SPA history fallback |

生产入口通过 Ingress 或反向代理按路径转发。Docker Compose 环境由前端 Nginx 容器提供等价的同源反向代理；它只转发请求，不实现业务 API，也不连接 apiserver。开发环境由 Vite 代理到 Gateway 和制品服务入口。Vite 转发 `/artifacts/` 和 `/repositories/` 请求时保留实例前缀，多实例环境需将 `VITE_EULERMAKER_ARTIFACT_MANAGER` 指向支持该路由的入口。

### 7.2 认证会话

登录：

```http
POST /auth/login
Content-Type: application/json

{"username":"alice","password":"..."}
```

Token 只保存在 `sessionStorage`。应用启动时如果存在 Token，调用 `POST /auth/check` 获取权威身份和 scopes；校验失败立即清理会话。内存中保存的身份结构包括：

```ts
interface SessionIdentity {
  name: string;
  scopes: Array<"ebs:user" | "ebs:ops" | "ebs:admin">;
}
```

前端只读取身份名称和 `scopes`；界面权限和路由守卫根据 `scopes` 判断，不依赖 Gateway 响应中的 `identity.type`。

不把密码、MachineAccount secret、完整 JWT payload 或认证响应写入日志。退出登录清除 Token、身份和用户私有缓存。

### 7.3 资源请求

统一 API client 负责：

- 附加 `Authorization: Bearer`。
- 序列化 `labelSelector`、`fieldSelector`、`limit` 和 `continue`。
- 解析 Kubernetes `Status` 错误。
- 生成或接收 request ID，便于排障。
- 处理超时和主动取消。
- 对 GET 做有限重试，对写请求不自动重试。

公开 GET 不附加空 Authorization header。存在 Token 时正常附加 Token，让 Gateway 校验已登录用户状态；非法 Token 不能静默降级为匿名请求。

### 7.4 分页

ES-backed 资源使用 `metadata.continue`，不使用页码换算 offset。分页组件维护已访问页的 continue token 栈：

```text
第一页 token=""
  -> 响应 continue=A
第二页请求 continue=A
  -> 响应 continue=B
```

筛选条件、排序条件或每页数量变化时清空 token 栈并回到第一页。`remainingItemCount` 只作为提示，不依赖它计算绝对总页数。

### 7.5 刷新与 Watch

| 数据 | 首版策略 |
|------|----------|
| Project、Snapshot、Build、BuildInfo、RpmRepo、Config | 用户主动刷新；运行中详情可每 10 秒轮询 |
| Job | Project 页面每 5 秒轮询；后续可接入 Project Job watch |
| Runner | Ops/Admin 页面进入时加载，手动刷新及驱逐/取消驱逐成功后重新加载；当前不自动轮询或 watch |
| Job 日志 | 展开后通过 Range 读取末尾 1 MiB；未 Completed 时每 5 秒刷新 |

页面隐藏时降低普通资源轮询频率。相同资源的上一请求未完成时不发起下一轮。路由离开时通过 `AbortController` 取消请求。

### 7.6 错误处理

| 状态 | 前端行为 |
|------|----------|
| 400/422 | 在表单顶部展示通用错误；可可靠映射时标记具体字段 |
| 401 | 清理失效会话并跳转登录；匿名公开读取则显示服务不可用 |
| 403 | 显示权限不足，刷新身份和资源，不自动重试写操作 |
| 404 | 显示资源不存在，提供返回列表入口 |
| 409 | 保留草稿，重新读取资源，提示版本冲突或当前状态不允许操作 |
| 429 | 显示限流提示，读取 `Retry-After` 后允许重试 |
| 5xx/网络错误 | 保留当前已加载内容，显示最后更新时间和重试入口 |

错误提示不得直接渲染未经筛选的 HTML。后端 message 以纯文本显示，并对长度做上限限制。

---

## 八、实时日志与产物

软件包历史、构建详情及运行中任务均使用 Job 自身的 `metadata.annotations["ebs.io/artifacts"]` 选择实例。工程切换实例后，历史 Job 仍从原实例读取。下文路径以默认实例为例，注解缺失、为空或为 `default` 时直接使用这些路径。值为 `art-` 加数字时，日志预览、完整日志下载、RPM 列表及下载统一添加实例前缀，例如 `/art-02/artifacts/v1/projects/{project}/jobs/{job}/logs/content`。其他实例名显示不支持的提示，不向默认实例发送请求。

### 8.1 日志读取

日志在 Job 条目内展示，不使用独立页面；组件挂载时请求 `/artifacts/v1/projects/{project}/jobs/{job}/logs/content?stream=combined`，携带 `Range: bytes=-1048576`。

- 读取末尾 1 MiB；通过 `X-Committed-Bytes` 判断截断并提示，通过 `X-Log-State` 展示状态。
- 未 Completed 时每 5 秒刷新；上一请求未结束时不重叠请求，组件卸载时取消请求和定时器。
- 日志框提供刷新和全屏按钮；失败时展示错误，404/416 展示空日志。
- 当前未接入 SSE、加载更早内容或日志内搜索。Artifact Manager 的 SSE 契约见其设计文档，不能将服务端支持视为前端已接入。

### 8.2 渲染约束

日志以 Vue 文本插值渲染到 `pre`，不解析 HTML；每次只保留末尾窗口，不累计全量日志。

### 8.3 产物

展开 Job 后，Succeeded Job 通过 `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts?category=artifact` 获取产物，筛选 Completed 的 RPM 并按文件名排序；其他状态展示空列表。

下载使用 `/artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content`，不暴露本地文件路径。

---

## 九、安全与隐私

### 9.1 信任边界

```text
Browser
   |
   | HTTPS，同源
   v
Ingress / Reverse Proxy
   |-- /auth, /apis ----------> ebs-gateway ----mTLS----> ebs-apiserver
   |-- /artifacts ------------> artifact-manager
   `-- /* --------------------> frontend static files
```

Gateway 到 apiserver 的客户端证书认证已支持显式配置；默认开发 Compose 仍关闭该校验。apiserver 尚未按组件细分接口权限，部署时须限制 apiserver 的网络访问。

外部网络不能访问 apiserver。生产环境禁止配置 `insecureSkipVerify`，内部服务使用受信任 CA。

### 9.2 浏览器安全

- 设置 CSP：默认只允许同源资源和连接；禁止 object；限制 frame ancestor。
- 设置 `X-Content-Type-Options: nosniff`、`Referrer-Policy` 和合理的 `Permissions-Policy`。
- 后端文本使用 Vue 文本插值，不使用 `v-html`。
- 外链只允许 `http:` 和 `https:`，新窗口同时设置 `noopener,noreferrer`。
- 不把 Token 放入 query、URL fragment、localStorage、错误监控或埋点。
- 不在客户端保存密码、Git 凭据、MachineAccount secret 或内部服务地址。
- 公开 EBS 对象的全部 `metadata/spec/status` 均可能被匿名读取，前端新增字段不能承载秘密。

### 9.3 写操作保护

- 删除 Project、User 和 MachineAccount 要求输入资源名称确认。
- 中止 Build 使用二次确认，并显示当前 phase。
- 表单提交期间禁用重复提交。
- 写请求超时后不得自动重放；先读取目标对象确认结果。
- Patch 携带 `resourceVersion`，冲突后由用户决定是否重新提交。

---

## 十、国际化、可访问性与响应式设计

### 10.1 国际化

首版支持 `zh-CN` 和 `en-US`。资源名称、后端 message、label key 和枚举原值不翻译；页面标题、操作、状态解释和时间格式使用当前语言。

文案按领域拆分：

```text
i18n/messages/zh-CN/{common,auth,project,build,job,runner,admin}.ts
i18n/messages/en-US/{common,auth,project,build,job,runner,admin}.ts
```

避免单个千行语言文件。CI 检查两种语言 key 集合一致。

### 10.2 可访问性

- 所有表单字段具有关联 label、错误说明和必填状态。
- 仅图标按钮必须提供可翻译的 `aria-label`。
- 状态不能只依靠颜色表达，同时显示文字或图标。
- 键盘可到达导航、表格操作、弹窗和日志工具栏。
- 焦点在弹窗关闭后回到触发按钮。
- 图表提供文字摘要或等价数据表。
- 正文与交互控件满足 WCAG 2.1 AA 对比度。

### 10.3 响应式

| 宽度 | 行为 |
|------|------|
| `>= 1200px` | 完整导航、双栏详情、宽表格 |
| `768px - 1199px` | 折叠次要导航，详情单栏，表格横向滚动 |
| `< 768px` | 抽屉导航、卡片式关键字段、表单单列 |

固定列和固定头部必须在 200% 浏览器缩放下验证，不能遮挡标题、导航或操作按钮。

---

## 十一、部署与配置

### 11.1 构建

前端使用多阶段镜像：Node LTS 构建静态文件，最终镜像使用受维护的非 root 静态服务器镜像。基础镜像必须固定明确版本或 digest，不能使用 `latest`。

构建产物包含 commit、构建时间和版本号，可在设置页查看，但不暴露内部路径、环境变量或凭据。

### 11.2 运行时配置

生产环境优先使用同源相对路径，不把后端 IP 编译进 JavaScript。需要可变配置时，由静态服务器输出不含秘密的 `/config.json`：

```json
{
  "apiBase": "",
  "artifactBase": "",
  "defaultLocale": "zh-CN"
}
```

允许配置的只是公共路径和 UI 默认值。内部 upstream 地址由 Ingress 或反向代理配置，不发送给浏览器。

### 11.3 健康检查

前端静态服务提供：

```text
GET /healthz
GET /readyz
```

`healthz` 只表示进程存活；`readyz` 检查入口文件存在。后端可用性在页面内分别展示，不能让 Gateway 暂时不可用导致静态前端容器退出。

---

## 十二、测试与质量门禁

### 12.1 单元测试

重点覆盖：

- scope 和 Project labels 到 UI 能力的映射。
- Kubernetes List、Status、continue token 和 selector 序列化。
- API 对象到表单草稿及 Patch 的转换。
- phase、conditions、时间和资源数量格式化。
- JWT 会话过期处理，但不在测试中把 payload 解析结果当成授权。
- 日志 Range 尾部窗口、截断提示、刷新、取消请求和空日志处理。

### 12.2 组件测试

重点覆盖登录、Project 表单、Build 创建、冲突处理、危险操作确认、分页、空状态和错误状态。

### 12.3 端到端测试

使用真实 Gateway 协议或协议级测试服务覆盖：

1. 匿名浏览 Project 和构建记录。
2. 注册、登录、刷新和过期退出。
3. User 创建 Project、添加成员并创建 Build，查看控制器生成的 Snapshot。
4. Member 可以修改子资源但不能删除。
5. Ops/Admin 可查看 Runner、驱逐和取消驱逐；覆盖普通用户路由拒绝、确认弹窗、UID 变化、resourceVersion 冲突和操作后刷新。Ops 相对于普通用户还可以额外管理 Config。
6. Admin 管理普通 User 和 MachineAccount。
7. Build 中止、409 冲突和 429 限流。
8. Job 内联日志加载、周期刷新、全屏和 RPM 下载。
9. API 文档页面按 5.10 验收，覆盖匿名/登录访问、只读展示及文档加载失败。

### 12.4 验证与目标门禁

当前可执行 `npm run typecheck` 和 `npm run build` 验证类型与生产构建。前述单元、组件和端到端测试为验收范围，不表示测试流水线已全部落地；后续补齐自动化测试、格式检查、依赖审计和 API 契约检查。

依赖升级同步维护锁文件。

---

## 十三、可观测性

前端错误记录包含页面、操作类型、HTTP 状态码和服务端 request ID，不记录请求/响应正文、Token、密码、secret、完整资源或用户输入。

页面提供最近一次成功刷新时间，并区分：

- Gateway 不可达。
- Artifact Manager 不可达。
- 当前身份无权限。
- 单个资源请求失败。

前端性能监测至少关注首屏加载时间、路由切换时间、大列表渲染时间、日志积压量和未处理异常数。

---

## 十四、待完善能力

- OpenAPI 到 TypeScript 的自动类型生成及契约差异检查。
- 按 12 章补齐单元、组件和端到端自动化测试。
- 按需求接入 SSE、历史日志分段加载和大日志虚拟渲染；当前读取方式见第八章。
- 全局监控和趋势图需要先明确后端聚合接口，不通过遍历全部工程拼装统计。

---

## 十五、验收标准

前端首版完成需同时满足：

- 所有浏览器资源请求符合 Gateway 和 Artifact Manager 的公开契约。
- 浏览器和前端容器均无法直连 apiserver。
- 匿名、User Owner、User Builder、Ops 和 Admin 五类访问场景的页面和操作与权限矩阵一致。
- 所有列表支持空、加载、错误、分页和刷新状态。
- 写操作处理 401、403、409、429 和请求结果未知场景。
- Job 内联日志按第八章加载和刷新，截断、请求失败与空日志均有明确提示。
- 中英文文案完整，桌面端和移动端主要流程可用。
- TypeScript 与生产构建检查通过；自动化测试及依赖审计按第十二章逐步纳入门禁。
- 生产构建不包含 mock 数据、内部地址、测试账号或凭据。
