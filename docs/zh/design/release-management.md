# Release Management 软件包同步插件设计

中文 | [English](../../en/design/release-management.md)

## 1. 定位、目标与非目标 <a id="1-目标与范围"></a>

本文定义 `release-management` 独立插件。插件从发行版管理仓库提取软件包清单，经 Gateway 更新
`Project.spec.packageRepos`，不将发行版清单格式耦合到 EulerMaker 核心组件。
周期同步及 MachineAccount Service Token 接入已在 `backend/release-management` 实现。
GET Project 主动匿名读取，PATCH 使用机器凭据换取的短期 Token；Webhook 保持关闭。

插件内置 openEuler 清单解析逻辑，对接 [release-management 仓库](https://atomgit.com/openeuler/release-management)，
所有绑定使用相同解析规则，无需配置或选择解析器。
本文中的组件名指 EulerMaker 同步插件，“上游清单仓库”指该数据来源，两者独立部署和维护。
例如 `openEuler-24.03-LTS-Next:everything` 可以显式配置组合以下目录：

- `openEuler-22.03-LTS-Next/baseos`
- `openEuler-24.03-LTS-Next/everything-exclude-baseos`

组合关系由插件配置维护，不根据版本名称推测目录，也不要求目录所属版本相同。

当前范围与非目标：

- 单实例服务，先实现启动同步、周期校验和本地命令手动预览/触发。
- Webhook 默认关闭，真实投递契约确认后另行接入，不作为首版同步与恢复的前提。
- 一个绑定管理一个现有 Project 的完整软件包列表，不自动创建 Project。
- 同步仅影响工程配置，不自动创建 Build，不修改已创建的 Snapshot、BuildInfo、Job 或构建结果。
- 不新增 API 资源类型，不直接操作 ES/etcd，不在 Gateway 内拉取 Git、解析清单或运行同步队列。
- 不实现多副本选主、人工编辑与自动清单的三方合并、通用工作流引擎或源码镜像服务。

## 2. 组件边界与调用链

```text
启动同步 / 周期校验 / 手动触发（后续可接入 Webhook）
                         ↓
release-management：解析来源 ref → 固定 commit → 读取并合并清单 → 计算差异
                         ↓ HTTP(S)（GET 匿名；PATCH 携带 Service Token）
Gateway：机器账号身份核验、服务操作授权、PATCH 字段及候选对象检查
                         ↓ 现有内部连接
API Server：Project 校验、resourceVersion 并发控制、持久化
                         ↓
后续 Build 创建 Snapshot 时读取更新后的 Project
```

| 组件 | 职责 |
|------|------|
| release-management | 来源绑定、Git 同步、清单解析、列表归一、空列表保护、队列与重试、同步记录 |
| Gateway | 统一机器账号换取 Token，校验服务授权，复用资源入口，不包含 openEuler 特定逻辑 |
| API Server | 复用 Project 创建/更新校验及存储，不信任插件绕过校验 |
| Build/Snapshot Controller | 继续消费 Project/Snapshot，不感知插件或 Webhook |

后续“回调”分为两段：Git 平台通知插件清单可能变化；插件调用已有 Project API 写入结果。
Gateway 不新增专用回调路由，插件回调正文也不能直接指定 Project、仓库 URL、下载地址或软件包列表。

### 2.1 关键设计决策

| 决策 | 选择与理由 | 代价或限制 |
|------|------------|------------|
| 独立插件 | Git 与 openEuler 清单语义留在插件，复用 Gateway Project API | 需独立部署、配置与监控 |
| 完整列表所有权 | 规范化后替换整个 packageRepos，移除源清单已删除项 | 不保留逐包人工覆盖，启用前必须 plan |
| 固定来源提交 | 一轮所有目录来自同一 commit，避免读到混合清单 | 只能保证该来源版本，不把清单 commit 当作软件包 commitID |
| 周期驱动收敛 | 启动与周期扫描负责发现变化，手动命令复用队列 | 发现延迟受轮询、排队和退避影响，不承诺实时同步 |
| 单活动写入者 | 同绑定串行、同 source 仓库锁、状态目录进程锁 | 不支持多实例共同维护同一 Project；版本校验不是选主 |
| 写入结果确认 | UID/版本前置条件及未知结果 GET 确认 | 本地记录与 Project 不在同一事务，恢复必须重新核验 |

### 2.2 状态与数据归属

| 数据 | 权威来源 | 插件的使用边界 |
|------|----------|----------------|
| 来源 URL/ref、目录与生成规则 | 部署配置 | 重启加载；外部触发不能覆盖 |
| 清单文件 | 本轮解析的来源 commit | 同轮固定读取，不执行文件中的指令 |
| Project 当前身份与配置 | Gateway GET 返回的现有 Project | UID 和 resourceVersion 只约束本轮；其他字段保留 |
| 期望 packageRepos | 清单和绑定规则归一化的完整结果 | 与 packageURLTemplate 一起原子写入，空结果拒绝应用 |
| 最近同步记录 | dataDir 中的绑定记录 | 审计与恢复线索，不覆盖服务端事实 |
| MachineAccount 授权 | Gateway/API Server 当前账号状态 | 本地绑定不能扩大账号权限；Token 仅内存缓存 |

### 2.3 代码组织

```text
backend/release-management/
  cmd/main.go               # 命令入口
  cmd/app/command.go        # serve、plan、sync、status 装配
  pkg/syncer/config.go      # 配置模型与校验
  pkg/syncer/adapter.go     # 清单解析、列表生成和差异
  pkg/syncer/git.go         # 受限 Git 访问与固定提交读取
  pkg/syncer/client.go      # Project 读取、PATCH 与响应分类
  pkg/syncer/token.go       # 机器凭据读取、Token 交换与缓存
  pkg/syncer/engine.go      # 绑定调度、同步、确认与记录
  pkg/syncer/server.go      # 进程锁、本地控制通道、探针和指标入口
```

## 3. 配置与绑定

配置文件与凭据分开挂载。配置更新首版通过重启生效，启动前完整校验配置，不接受部分有效配置启动。

```yaml
gatewayURL: http://ebs-gateway:8080
machineCredentialFile: /etc/release-management/secrets/machine-credential.json
dataDir: /var/lib/release-management
listen: :8080
pollInterval: 10m
workers: 2
webhook:
  enabled: false

sources:
  - name: openeuler-release
    repository: https://atomgit.com/openeuler/release-management.git
    ref: refs/heads/master
    allowPrivateNetwork: false

bindings:
  - name: oe2403-next-everything
    project: openeuler-24-03-lts-next
    source: openeuler-release
    paths:
      - directory: openEuler-22.03-LTS-Next/baseos
      - directory: openEuler-24.03-LTS-Next/everything-exclude-baseos
    packageURLTemplate: https://atomgit.com/src-openeuler/{name}.git
```

- source、binding 名称唯一；同一 Project 名称只能有一个绑定。配置仅使用 project 名称，不固定 UID，
  同名工程重建后，允许下一轮继续同步；仍由 Gateway 校验当前调用方对该工程的权限。
- 一个绑定只引用一个 source；同一仓库的不同 ref 使用不同 source，首版不合并跨仓库版本。
- source ref 必须是完整的 `refs/...`，每轮解析为 commit 后读取，禁止直接使用浮动工作区文件。
- `paths` 为非空目录列表；目录必须是仓库内的规范相对路径，拒绝绝对路径、`..`、符号链接和子模块。
- 每个目录只读取直接子级 `.yaml`、`.yml` 普通文件；按路径排序，不隐式递归。目录不存在或没有清单文件时报错。
- `packageURLTemplate` 必须是经运维配置的 HTTP(S) 仓库地址模板，仅允许 `{name}` 占位；包名编码为单个路径段。
- 每个 path 可选设置 `packageRef: refs/heads/...`，用于显式覆盖该来源包的构建引用；未设置时 PackageRepo.ref 留空，
  使用 Project.defaultRef。缺少显式 ref 且 Project.defaultRef 为空时停止同步，不猜测默认分支。
- workers 为正整数，只允许不同绑定并发，同一绑定始终串行。
- `webhook.enabled` 缺省为 false；首版不实现通知接入，显式设置 true 时启动校验失败，不静默忽略。
  Webhook 密钥、监听及认证配置在后续接入阶段确定，不要求周期同步部署预先提供。
- `listen` 默认 `:8080`，仅对内部网络提供探针和指标。source 的 `allowPrivateNetwork` 默认为 false，
  受信任内网清单源需显式开启；不影响插件访问内网 Gateway。来源地址、CA、机器凭据文件均由部署方配置。

清单仓库的 ref、清单所在目录、软件包构建 ref 是三种独立信息。source 的 commit 仅用于追溯清单版本，
不得写入软件包的 `commitID`。YAML 中的 `source_dir`、`destination_dir` 不自动映射为 PackageRepo.ref；
例如 baseos 清单的来源分支可能不同于本次工程构建分支，必须通过 Project.defaultRef 或 packageRef 明确决定。

## 4. 清单解析与列表所有权

### 4.1 内置 openEuler 清单解析

输入为单文档 YAML，顶层必须是对象且具有 `packages` 数组，每项必须是对象并包含非空字符串 `name`。
`source_dir`、`destination_dir`、`obs_from`、`obs_to`、`date` 等字段不是本插件的执行指令，允许存在但不参与生成。
拒绝重复 YAML key、多文档内容及不符合结构的条目，不静默跳过坏文件或坏条目。

转换顺序：

1. 从同一个固定 commit 读取绑定中的所有清单，完成全部解析。
2. 根据 name、URL 模板及 path.packageRef 生成 PackageRepo。
3. 按区分大小写的 name 合并；同名且完整字段相同则去重，URL/ref/commitID 不同则报冲突。
   不以目录顺序决定覆盖关系；所有源数据冲突均报错。
4. 按 name 排序，规范化可选字段，校验完整候选列表，计算 SHA-256 内容摘要。

候选列表完全来自配置目录中的清单，不提供包级排除、补充或覆盖入口。生成的 URL 由模板决定，ref 由
path.packageRef 决定，未设置时留空；不生成 commitID。调整包范围需修改上游清单或绑定选择的目录。

写入时省略包级 URL，将绑定的 `packageURLTemplate` 与包列表原子写入 Project；Build Controller 在创建 Snapshot 时补全 URL。plan 展示新旧模板，摘要和成功确认均包含模板，仅模板变化也会触发更新。

摘要基于目标 packageURLTemplate 和规范化 PackageRepo 列表，不包含时间、同步次数或 Webhook delivery ID。模板和列表均一致但源 commit 改变时，
仅更新插件同步记录，不产生 Project 写入。

### 4.2 同步权威范围

绑定启用后，插件是 `spec.packageRepos` 和 `spec.packageURLTemplate` 的权威维护方，更新时替换整个数组，包括移除上游已删除的软件包。
不合并 Project 中临时手工增加的包，也不保留手工修改的 URL/ref/commitID；同步后统一使用清单生成结果。
首次启用前必须预览差异，确认接受人工配置被覆盖；需要保留逐包定制的工程不应启用该绑定。
这是部署操作前提：先执行 plan、人工确认，再启动服务；首版不持久化预览批准记录，也不设置运行时审批门禁。
plan 不是可直接应用的事务，源 ref 或 Project 在预览后变化时，启动同步会重新读取并计算差异、执行保护，
不保证实际写入与预览完全相同。新加绑定或调整来源、目录及 URL/ref 生成规则后重启服务，也应先执行相同预览流程。

Project 的 distro、buildArches、defaultRef、buildPayload、bootstrapRepos、所有 labels/annotations 和 status
均不由插件修改。新增与移除项按旧、新列表的包名集合计算；URL/ref/commitID 变化单独作为修改项展示。

保护规则：

- 候选列表为空始终拒绝自动应用；需要清空时先停用绑定，由 owner 手动处理。
- 不限制移除包的数量或比例；候选列表非空且通过其他校验后，可按源清单完整替换现有列表。
- 所有更新仍须满足输入规模、完整对象容量及 API 校验，不因移除包较多而跳过校验。

## 5. 同步流程与插件接口 <a id="5-触发与插件接口"></a>

### 5.1 触发机制

启动时为全部有效绑定入队；周期校验默认每 10 分钟触发，附加不超过周期 10% 的随机抖动。
首版不注册 Webhook 路由，对该路径的请求返回 404；周期校验独立负责来源变化、重启和配置漂移恢复。

| 插件入口 | 行为 |
|----------|------|
| `GET /healthz` | 进程存活 |
| `GET /readyz` | 配置有效、状态目录可用且后台 worker 已启动 |
| `GET /metrics` | 绑定级同步计数、最近成功时间、排队与执行累计耗时 |

Webhook 尚未实现，后续接入约束见[附录 A](#附录-awebhook-后续接入契约未实现)。

手动操作通过插件本地命令执行：

- `release-management plan --binding <name>`：生成差异和保护判定，不更新 Project、不推进成功检查点。
- `release-management sync --binding <name>`：请求运行中的服务执行同一同步流程，通过本地受限控制通道入队。
- `release-management status --binding <name>`：读取绑定状态及最近一次结果，不触发同步。

手动触发不得启动第二个独立写入进程；本地控制通道使用仅部署用户可访问的 Unix socket，不增加公开管理接口。
socket 路径为 `dataDir/control.sock`，权限为 0600。服务运行时，三个命令均通过该通道执行，
plan 与后台同步复用绑定串行执行和 source 仓库锁；plan 可更新 Git 缓存，但不写 Project 或同步成功记录。
服务未运行时，plan 必须先取得状态目录进程锁才能独立执行；取得锁后也不能自动执行同步。
不能仅因 socket 不可连接就绕过进程锁。sync/status 在服务未运行时返回错误，不启动服务或读取过期记录冒充实时状态。

本地通道采用 HTTP over Unix socket：`POST /plan`、`POST /sync`、`GET /status`，binding 分别通过 JSON 请求字段
或查询参数传递；不接受客户端提供仓库地址、凭据或候选清单。响应使用 JSON，plan 返回来源 commit、Project UID、
resourceVersion、差异及保护判定，sync 返回入队确认，status 返回当前状态与最近结果。
命令退出码 0 表示操作完成或入队成功，1 表示执行失败，2 表示配置/参数无效或 plan 被保护规则阻止；
sync 返回成功不表示工程已经更新，须通过 status 确认最终结果。plan 输出只供本地核对，不写入普通服务日志。

### 5.2 同步状态

内部运行状态为 Idle、Queued、Syncing、Retrying、Blocked；它们不是新的 EBS API 对象。
运行中再次收到周期或手动触发时保留 dirty 标记，本轮结束后重新检查最新来源，不为每次触发累计独立任务。
后续接入的 Webhook 复用同一机制。
状态与最近一次结果通过插件本地 status 命令、结构化日志和指标查看，不公开凭据或完整软件包正文。

| 状态 | 含义 | 后续动作 |
|------|------|----------|
| `Queued` | 初始待核验或等待绑定锁、执行槽位 | 取得执行权后进入 Syncing |
| `Syncing` | 正在读取来源、计算差异及执行确认 | 成功进入 Idle；失败按分类进入 Retrying 或 Blocked |
| `Idle` | 本轮成功完成，包含列表无变化 | 等待周期或手动触发；不是永久终态 |
| `Retrying` | 临时故障或本地同步记录写入失败 | 遵守退避后重新读取并计算，不重放旧请求 |
| `Blocked` | 输入、权限、目标或容量问题阻止当前同步 | 保留旧列表，后续周期或手动触发重新核验 |

以上 phase 是插件运行记录，不写入 Project.status。触发入队只合并唤醒信号，不表示 status 立即变为 Queued；实际轮次开始等待执行权时才更新该状态。成功记录必须在 Project 结果确认且本地记录持久化完成后推进。

### 5.3 每轮处理顺序 <a id="63-每轮处理顺序"></a>

1. 获取绑定的单写执行权；fetch 来源 ref，解析 commit C，并记录本轮配置摘要。
2. 按配置名称 GET Project，核验返回名称一致、UID 和 resourceVersion 非空且未删除；
   将本轮 UID 固定为 U、版本固定为 V，并读取 defaultRef。NotFound 不自动创建工程。
3. 从 C 读取并生成完整列表 L，与当前 packageRepos 归一比较；任一步失败都不写入。
4. 候选列表为空时停止同步；若模板和列表均一致，记录已核对 C 与内容摘要；否则计算差异并生成 PATCH。
5. PATCH 携带 U、V、目标模板和 L。成功响应须匹配本轮 U、目标模板，且返回列表与 L 语义一致，才记录成功。
6. 写入超时或连接中断等结果未知时，GET 确认：名称及 UID 匹配本轮目标、未删除、模板匹配且列表等于 L 才视为成功；
   UID 已变化时，即使列表相同也不能确认旧请求成功，下一轮重新读取并计算。
7. 版本冲突后重新 GET、重新生成/比较并重新执行保护，不直接把新 resourceVersion 填入旧请求。
   下一轮重新解析来源 ref；不保留可无限重放的旧 PATCH 请求。

除明确 401 后的单次认证恢复外，每轮最多尝试一次写入；后续重试重新入队。进程恢复后同样先读取来源与 Project，再决定是否需要更新。
同一个绑定只允许一个写入者，不会同时提交两个不同的期望列表；来源在本轮执行中发生变化时，下一轮继续收敛。
UID 只用于本轮更新及结果确认，不与配置或上轮检查点绑定；同名工程重建后重新执行差异计算、空列表保护。
若外部系统也维护 packageRepos，不保证双方最终一致，应停用其中一个写入者。

已创建 Snapshot 的内容保持不变；尚未完成 Snapshot 创建的 Build 可能读取更新后的 Project。
因此本插件不是“绑定 Build 创建时清单版本”的机制，需要该保证时另行扩展构建输入协议。

## 6. 更新 Project 的契约

### 6.1 认证与权限

插件使用 `type=service` 的 MachineAccount，不保存用户密码，不自动执行 OAuth 登录，也不冒充工程 owner。
交换及权限契约以 [Gateway 机器账号设计](ebs-gateway.md#machine-token) 为准，
机器账号由 Admin 创建，凭据由 apiserver 校验。
Gateway 按机器账号当前的工程范围与操作权限授权。插件账号的 `projects` 必须覆盖所有 bindings 的 project，最小权限为 `projects:update`，不需要 `builds:create`、`builds:abort` 或读取权限。工程范围支持单独使用 `*`，但为插件配置具名工程可以缩小授权范围。配置示例如下：

```yaml
spec:
  type: service
  projects:
    - openeuler-24-03-lts-next
  permissions:
    - projects:update
```

插件自身只修改绑定工程的 packageRepos 和 packageURLTemplate，不调用 Build 接口。`projects:update` 允许更新工程主资源，并非仅软件包列表；本地 bindings 和插件只提交 packageRepos 和 packageURLTemplate 的行为不构成服务端字段级安全边界。机器凭据应交给可信内部服务，Gateway 保留现有 owner、服务器元数据、版本及门禁标签保护。不增加 packageRepos 专用权限。

全局 `machineCredentialFile` 指向只读 Secret 文件，所有绑定共用同一个机器账号，不支持绑定级覆盖。
需要不同身份时部署独立实例，并确保它们管理不同的工程。凭据内容为：

```json
{"clientID":"release-management","clientSecret":"base64url-encoded-random-secret"}
```

使用 HTTP Basic 携带以上凭据，向 `POST /auth/machine-token` 发送 `{}`，取得
`accessToken`、`tokenType=Bearer`、`expiresIn`。GET Project 不带 Authorization；PATCH 只携带 Bearer Token，不携带长期 secret。
匿名 GET 是主动选择的请求方式，不是认证失败后的降级。
凭据换取与资源请求都使用配置的 Gateway HTTP(S) 地址，禁止重定向。
可信内网允许 HTTP，机器凭据与 Token 明文传输；跨公网或不可信网络必须使用 HTTPS。
HTTPS 默认验证系统 CA，私有 CA 通过 gatewayCAFile 指定，不提供跳过证书校验的选项。
交换响应须为非空 Token、Bearer 类型及 300～86400 的整数有效秒数；格式异常按上游故障退避，
不解析未验证的 JWT 来扩大权限或有效期，也不将错误响应当作可用 Token 缓存。

Token 仅保存在内存，使用请求开始时刻及 expiresIn 保守计算单调时钟到期时间，
到达提前 `min(5m, TTL/5)` 的刷新点后，在下次写入前刷新，不启动独立刷新线程；
所有绑定共享一个并发安全 Token 缓存，同一时刻只执行一次交换，等待者可响应取消。
每次写请求及 401 恢复时重新读取凭据文件，以摘要识别变更；部署方可原子替换 Secret，账号重建后需下发新 secret。
刷新失败停止本次写入，按错误分类阻塞或退避，不继续发送旧 Token。
只有仍为当前版本的被拒绝 Token 才失效，避免并发请求清除刚刷新的 Token。

PATCH 收到明确 401 时，Gateway 尚未转发写入，最多强制刷新一次并重试相同请求，正文和 UID/版本前置条件保持不变。
第二次仍为 401 时清除当前被拒绝 Token，进入 Blocked；403 不触发刷新，PATCH 的并发核验沿用 6.2。
GET 不换取 Token，401/403 直接按访问失败处理；网络错误或 5xx 不直接重放 PATCH，沿用结果确认与下一轮重算。
429 遵循 Retry-After，网络错误与可重试 5xx 使用带抖动退避；定时触发不能绕过退避。
凭据不可读或格式非法时阻塞对应写入，周期或人工触发恢复检查，不将 PATCH 降级为匿名请求。
匿名 plan/GET 不读取凭据；无变更同步无需换取 Token。配置不接受 `ownerTokenFile`，凭据文件必须是严格 JSON，
仅含 clientID/clientSecret；拒绝重复/未知字段、超限内容、非法账号名及无效 secret，错误不回显文件内容。
Token 过期续期不等于有权更新工程，最终权限始终由 Gateway 实时核验。

### 6.2 资源调用

除 `POST /auth/machine-token` 外，插件只调用以下资源路由，不调用 Project 创建、删除、status 或任何 Build 写接口：

| 方法与路径 | 用途 |
|------------|------|
| `GET /apis/ebs/v1/projects/{project}` | 匿名读取完整 Project，用于对象身份核验和差异计算 |
| `PATCH /apis/ebs/v1/projects/{project}` | 使用 JSON Merge Patch 原子更新 packageURLTemplate 和 packageRepos |

示例：

```http
PATCH /apis/ebs/v1/projects/openeuler-24-03-lts-next
Authorization: Bearer <service-token>
Content-Type: application/merge-patch+json

{
  "metadata": {
    "uid": "<本轮 GET 读取的 Project UID>",
    "resourceVersion": "<本轮读取的版本>"
  },
  "spec": {
    "packageURLTemplate": "https://atomgit.com/src-openeuler/{name}.git",
    "packageRepos": [
      {"name": "gcc_secure"}
    ]
  }
}
```

Gateway 按现有 PATCH 流程读取对象、合并候选、执行权限与字段检查，并向 apiserver 提交带版本的更新。
客户端提供的版本不能被静默替换成 Gateway 新读到的版本；版本不一致时按拒绝/冲突处理，插件重新读取后再计算，
不假设所有陈旧版本都会返回相同 HTTP 状态。

apiserver 写入版本冲突返回 409；Gateway 候选对象版本校验也可能返回 403。插件对 PATCH 403 最多补充一次匿名 GET 进行核验：

- GET 成功且 UID 相同、未删除、resourceVersion 已变化：按并发变化处理，下一轮重新计算，不重放旧 PATCH。
- GET 成功但版本未变化，或 GET 返回 401/403：按权限拒绝进入 Blocked；后续周期或手动触发再核验。
- GET 返回 404 或对象删除中：按目标不可用进入 Blocked。
- GET 成功但 UID 与本轮初次 GET 不同：终止本轮，延迟重新入队，下一轮重新读取并计算，不能重放旧 PATCH。
- GET 超时、429 或可重试 5xx：延迟重入，不因确认失败直接判定权限不足。

版本变化只表示允许重新核验，不证明调用者具有更新权限；每次写入仍由 Gateway 授权。
409 同样重新读取计算，401 按 6.1 处理，不进入上述冲突确认流程。业务冲突重试不得绕过退避。

插件不设置 Project 或 PATCH 的本地字节数上限，实际容量由 Gateway 和 apiserver 的部署配置控制。
服务端 413，或 Gateway 明确返回 `current object exceeds body limit` 的 502，归为容量阻塞，
不作为临时网络故障连续重试；其他 502 按暂时性错误处理。
升级时需从现有插件配置中删除 `maxProjectBytes`，否则未知字段校验会阻止启动。

## 7. 错误与恢复

| 场景 | 处理 |
|------|------|
| Git 网络失败、Gateway 超时、429/可重试 5xx | 保留旧列表；指数退避 5 秒起、最大 5 分钟，附加抖动；429 尊重有效 Retry-After |
| Project 版本不一致 | 重新读取与计算，短暂延迟后入队，不计为源数据错误 |
| PATCH 403 | 按 6.2 补充一次 GET 分类，不能一律当成权限失效或无限按冲突重试 |
| Token 失效、机器凭据或服务授权不足 | 按 6.1 单次刷新规则处理；仍失败则 Blocked 并告警，周期或手动触发重新核验 |
| Project 不存在或删除中 | Blocked；不创建工程，后续周期或人工触发重新核验 |
| 本轮写入或确认期间 Project UID 变化 | 终止本轮并延迟重入；下一轮允许使用同名新工程的 UID，重新计算后再写入 |
| 来源 ref/目录不存在、YAML 非法、同名配置冲突 | Blocked；保留旧列表，后续来源或配置更新后重新核验 |
| 空结果 | Blocked；输出差异摘要，不写入空列表 |
| 服务端 413、明确的旧对象超限 502 | Blocked；提示核对完整 Project 大小及部署上限，周期或人工触发重新核验 |
| apiserver 返回字段校验错误 | Blocked；记录字段路径及脱敏错误，不截断列表后重新提交 |
| 成功响应异常或请求结果未知 | 读取确认，不假定成功、不盲目重复写入 |
| 本地状态记录写入失败 | 不标记成功；恢复后根据 Project 实际内容确认，不回滚已生效更新 |

重试等待中收到新事件可以合并，但不得突破限流/退避造成请求风暴。某绑定失败不阻断其他绑定。

## 8. 持久化、并发与恢复 <a id="8-持久化部署与安全"></a>

### 8.1 持久化记录

```text
/var/lib/release-management/
├── repositories/{source}/       # 清单裸仓库缓存，不提供对外 clone
├── bindings/{binding}.json      # 最新确认/阻塞记录，不保存 Token
└── control.sock                 # 运行期间的本地命令通道，不是持久化记录
```

绑定记录包含配置摘要、最近确认成功的 Project UID、source commit、模板与列表的内容摘要、同步时间、变更计数及脱敏错误。
该 UID 仅供追溯成功结果，不是跨轮次身份约束；成功确认同名新工程后更新记录，未确认结果不推进成功记录。
记录采用临时文件、同步落盘、原子替换；只是恢复与审计检查点，不替代 Project 当前事实。
不保存可自动回滚的完整工程对象；回滚通过修正源清单/配置后重新同步，仍经过差异计算、空列表保护及其他校验。

### 8.2 单写者与并发边界

当前使用单副本 Deployment、持久化卷和 Recreate 更新策略，并对状态目录加进程互斥锁，防止同目录双进程。
不允许多套独立卷的插件实例同时管理同一 Project；API 版本检查只能避免单次覆盖，不能替代单写者约束。
不同绑定可并发，共用 source 的 Git fetch 与对象读取须协调，避免 fetch/prune 干扰本轮固定 commit 的读取。

## 9. 安全与可观测性

### 9.1 安全与容量边界

- 仅访问运维配置的来源 URL；Webhook 不允许改变地址、凭据或目标工程。首版拒绝 Git 与 Gateway 的 HTTP(S) 重定向。
- Git 通过参数数组执行，不拼接 shell，不执行仓库脚本、hook、submodule 或 LFS 下载；YAML 使用安全解析。
- 来源 URL 限定可访问的主机与端口，DNS 解析后校验并为 Git 固定本轮地址；禁用环境代理与全局 Git 配置。
  默认拒绝私网、回环、链路本地、共享地址段及非全局单播地址，内网源通过 allowPrivateNetwork 显式放行。
- 单个 YAML 上限 8 MiB、每轮清单总量 32 MiB、最多 1000 个文件；
  原始包条目最多 100000 条，单文档节点最多 200000 个、深度最多 64 层，首版拒绝 YAML 别名。
- 服务端超限处理遵循 6.2；不拆分数组分批写入以规避限制。
- Git 网络操作默认超时 2 分钟、单轮 5 分钟；子进程输出限长，退出时取消未开始任务并终止子进程。
- 部署 Secret 只读挂载，凭据文件更新通过原子替换；日志不打印 Authorization、Webhook 密钥、请求正文或带凭据 URL。
- 首版不需要来自 Git 平台的入站访问，仅对集群探针提供 healthz/readyz；本地命令使用 Unix socket。
  不因单个源故障使整个进程 readiness 失败，绑定异常通过状态和告警暴露。

### 9.2 日志与指标

结构化日志包含 binding、Project、source commit、结果、耗时和新增/删除/修改数量。
指标包含同步次数/失败次数、最近成功时间、队列等待和同步耗时；不将 commit、包名或错误正文用作指标标签。
重复失败限频记录，成功且无变化的周期校验使用 debug 日志。

当前实现暴露以下指标，仅使用配置中的 `binding` 作为标签：

| 指标 | 含义 |
|------|------|
| `release_management_attempts_total` | 已执行同步轮次累计数 |
| `release_management_failures_total` | 同步失败累计数，包含本地记录写入失败 |
| `release_management_last_success_timestamp_seconds` | 最近确认成功的 Unix 时间戳，尚未成功时为 0 |
| `release_management_duration_seconds_total` | 同步执行累计耗时 |
| `release_management_queue_seconds_total` | 获取绑定锁和执行槽位前的累计等待时间 |

指标来自绑定状态；匹配当前绑定及配置摘要的本地记录可在启动时恢复。它们用于观察同步进展，不代表 Project 的实时内容，也不提供跨配置变更的全局审计计数。

<a id="92-实施阶段"></a>

## 10. 运行、升级与回滚

### 10.1 部署与配置变更 <a id="92-运行与升级边界"></a>

周期同步、plan/sync/status、机器账号换 Token 及刷新已实现。部署前须配置 6.1 的工程范围与 `projects:update` 权限，人工核对 plan，确认接受对 packageRepos 的完整替换；不把 plan 输出当作后续可直接重放的写请求。

配置变更需重启加载；机器凭据按文件轮换协议读取。使用同一持久化目录和单活动实例，升级期间不能让新旧实例同时维护同一工程。恢复以重新读取 Project 和来源为准，本地检查点只记录已确认结果，不能覆盖服务端事实。就绪只代表 worker 可接收任务，绑定同步是否成功通过 status、日志和指标确认。

首版命令、镜像构建与部署步骤见 [组件 README](../../../backend/release-management/README.md)。服务认证复用 MachineAccount 和 Gateway，不改变 Project 模型或 Build/Snapshot Controller，不增加插件到 ES/etcd 的连接；Gateway 不承担清单解析和同步业务。

### 10.2 健康、停机与恢复

`/healthz` 表示进程存活；`/readyz` 表示服务已完成启动、可以接收工作，不检查每个绑定是否已成功同步。来源、权限或容量故障按绑定暴露，不使整个进程退出就绪。

停止时先撤销就绪并取消服务 context，停止后续同步，取消在途操作；HTTP 服务使用 10 秒关闭窗口，随后等待绑定工作退出。网络取消不能证明 PATCH 未生效，重启仍须重新读取来源和 Project，不能直接重放停止前的请求。

回滚分为插件版本回滚与软件包清单回退。前者必须核对配置、MachineAccount/Gateway 契约及本地记录格式；后者通过修正清单 ref、来源目录或生成规则后重新同步完成。两者都必须保持单活动实例，并重新执行差异、身份、空列表和容量保护，不从本地检查点恢复旧 Project 正文。

<a id="93-待完成事项"></a>

### 10.3 当前限制、待实现与待验证 <a id="93-当前限制待实现与待验证"></a>

- **当前限制**：单活动实例；同步会替换工程的完整软件包列表，不保留逐包人工覆盖，不自动创建工程或 Build。缺少工程或操作授权时保持 403 阻塞及后续核验流程，不降级写入。
- **待实现**：Webhook 的真实投递契约、认证及通知接入。当前默认关闭，显式启用会报配置错误；周期同步不依赖 Webhook。
- **待验证**：目标部署中的来源目录与引用、首次替换差异、凭据轮换、网络中断后的写入确认及告警。11.1 是验收场景清单，不代表所有环境均已完成联调。

<a id="9-验收与实施顺序"></a>

## 11. 测试与验收 <a id="9-验收与运行边界"></a>

### 11.1 协议与故障场景 <a id="91-测试覆盖"></a>

1. 两个目录从同一 commit 合并；合法未知 YAML 字段不影响输出；重复同值去重、重复冲突报错。
2. defaultRef 与显式 packageRef 的选择、所有上游包合并后的完整输出、URL 模板生成、输出顺序及摘要稳定。
3. 缺目录、无 YAML、坏文件、重复 YAML key、路径穿越、符号链接、过大输入时不更新工程。
4. 模板和列表均不变时不写；空结果禁止写入；非空候选允许大量移除现有包，不受数量或比例限制。
   首次 plan 完整展示人工内容被删除或 URL/ref/commitID 被覆盖的差异，
   不写 Project、不推进成功检查点；启动仍重新读取，不把预览结果作为可重放写入请求。
5. 配置只需 Project 名称；PATCH 携带本轮 GET 的 UID/resourceVersion，其他 Project 字段不变。
   覆盖同名重建后正常同步、重启后不受旧检查点 UID 限制、本轮 UID 变化不误确认成功，以及新工程仍执行空列表保护。
6. Service Token 交换、提前刷新、并发刷新合并、401 单次恢复、403 不刷新、Secret 文件轮换与账号删除重建；
   缺凭据和无权限时写入不降级，匿名读取独立执行。Webhook 缺省关闭、路由返回 404，首版显式启用时报配置错误。
7. 重复周期/手动触发、运行中收到新触发、来源新版本替代旧重试任务；Git SHA 不按字符串大小排序。
8. 写入冲突、PATCH 403 后版本变化/未变化/确认失败、超时后已成功/未成功、响应对象异常、本地检查点失败和重启恢复。
9. 单绑定失败不阻塞其他绑定；无 Webhook 时周期发现来源变化；同绑定不并发；限流与退避不被重复触发绕过。
10. 更新不触发 Build，已有 Snapshot 不变；凭据、请求正文及包清单不泄漏到普通日志。
11. 大于 1 MiB 的 Project 读取和 PATCH 写入、服务端 413、明确的容量 502 与其他 502 的分类。
12. 服务运行时 plan/sync/status 走同一本地通道；独立 plan 获取进程锁；plan 与 fetch 不竞争；
    socket 不可连接但进程锁被占用时禁止独立访问缓存；服务未运行时 sync/status 明确失败。
13. GET 不携带 Authorization，也不读取机器凭据；PATCH 使用 Service Token，确认与重试保留 UID/版本保护。
    插件仅提交 packageRepos 和 packageURLTemplate，Gateway 仍保留 owner、服务器元数据和门禁标签保护。

Webhook 接入阶段另补认证失败、仓库/ref 过滤、事件类型、重复/乱序投递、请求体与频率限制及漏通知补偿测试。

### 11.2 验证层次与证据边界

| 验证层次 | 当前对应位置 | 核心检查 |
|----------|--------------|----------|
| 配置与清单解析 | `pkg/syncer/config_test.go`、`adapter_test.go` | 配置拒绝、YAML 边界、归一化与冲突 |
| Git 读取 | `pkg/syncer/git_test.go` | 固定提交、文件类型及网络访问限制 |
| Project 与认证客户端 | `pkg/syncer/client_test.go`、`token_test.go` | UID/版本保护、响应分类、Token 刷新与轮换 |
| 同步与恢复 | `pkg/syncer/engine_test.go` | 绑定串行、退避、写结果确认、检查点失败与重建 |
| 服务与命令 | `pkg/syncer/server_test.go`、`cmd/app/command_test.go` | 探针、本地通道、进程锁与命令语义 |

以上路径表示仓库中的验证入口，不表示本次文档调整执行了测试，也不替代目标部署的真实网络、权限、Secret 挂载和故障恢复验收。

## 附录 A：Webhook 后续接入契约（未实现）

当前不注册该路由，以下为未来接入约束，不是已可用的接口。周期同步不依赖这一能力。

后续启用 `POST /webhooks/atomgit/{source}` 时，Webhook 仅作为加速信号，周期校验仍负责漏通知补偿。
接入前须明确认证 Header、签名算法与签名正文范围或 Token 校验方式、仓库身份和 ref 的事件字段、
支持的事件类型，以及请求体与频率限制，并提供真实投递样例和对应测试。
Webhook 校验采用所部署 AtomGit 版本实际支持的签名或 Token 机制；
不假设与 GitHub 的 Header/签名算法相同。入口强制 HTTPS、限制请求体和频率，并匹配配置中的仓库身份及 ref。
无效凭据返回 401/403，格式错误返回 400，未知 source 返回 404；已验证但无关的事件返回 204。
暂不能接入平台认证时关闭 Webhook，保留周期同步，不能匿名接受更新通知。

通知处理不在 HTTP 请求内等待 Git 或 Project 更新。重复事件合并到相同 source/binding 的 dirty 标记，
202 只表示通知已接收，不表示工程已更新；重启丢失通知由启动扫描补偿。
回调 payload 中的 commit 只作为审计线索，不决定写入版本，每轮始终 fetch 并解析配置 ref 的当前值。
因此乱序通知不会直接重放旧 commit；Git SHA 不作为可排序的版本号比较。
