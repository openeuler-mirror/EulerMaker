# ebs-apiserver 设计

中文 | [English](../../en/design/ebs-apiserver.md)

<a id="概述"></a>

## 一、概述、目标与非目标

`ebs-apiserver` 是 EulerMaker 的资源 API 服务，代码位于 `backend/ebs-apiserver`。服务基于 `k8s.io/apiserver` 的 `GenericAPIServer`，提供 Kubernetes 风格的 REST API、`/status` 子资源，以及按资源类型选择的 etcd 或 Elasticsearch 持久化能力。

Job、Runner 使用 etcd 支撑调度、心跳和执行状态的 List/Watch，其余资源使用 Elasticsearch。`--enable-iam` 可启用 User、MachineAccount 及认证接口；资源清单和存储契约见第四、五章。

### 目标

- 为业务组件提供统一资源入口，集中默认值、完整业务校验、子资源语义与持久化，避免各组件直接读写数据库。
- 使用 UID、resourceVersion 和存储条件写入保护对象身份及并发更新；对结果未知的写入保留确认与恢复路径。
- 为调度、构建与清理提供可观察的资源状态，不把单次 HTTP 成功等同于整个业务流程完成。
- 在同一 API 服务内管理 IAM 账号、凭据及外部身份唯一性，保证公开资源与私有认证数据的边界。

### 非目标

- 不执行构建、不选择 Runner、不解析 Git 源码，不承担 Controller 的持续业务调谐。
- 不保存日志、RPM 和仓库正文，不直接清理 Artifact Manager 数据；删除由所属 Controller 和数据面服务协作完成。
- 不管理登录事务、处理浏览器 OAuth 跳转、签发 Gateway JWT 或判断最终用户的工程操作权限；这些属于 Gateway。当前不提供已有账号的外部身份关联接口。
- 不为所有资源模拟 Watch，不提供跨 etcd/ES 或跨对象的通用分布式事务。
- 不自动迁移历史业务数据，也不承诺任意版本可以混跑或直接降级。

本文先说明请求、数据与恢复边界，再提供具体协议；公共字段参考见[数据模型](data-models.md)，实现目录、参数及示例见文末附录。
资源路径属于 apiserver 内部契约，不表示 Gateway 对外开放相同的方法。

<a id="架构"></a>

## 二、总体架构与核心请求流程

```
ebs-gateway / controller-manager / scheduler
        │
        ▼
backend/ebs-apiserver
        │
        ├── k8s.io/apiserver GenericAPIServer
        │   ├── REST storage
        │   ├── status subresource
        │   ├── validation/defaulting
        │   └── list/get/create/update/delete
        ├── IAM module（--enable-iam）
        │   ├── User、MachineAccount REST storage
        │   └── 密码、OAuth、个人访问凭证与机器凭据认证
        │
        ├── etcd
        │   └── Job、Runner：对象、resourceVersion 与 watch
        │
        └── Elasticsearch
            └── 其余资源：对象、索引、过滤与搜索
```

### 请求入口与读取

Gateway、Scheduler、Controller Manager 通过受控内部连接调用 apiserver。GenericAPIServer 提供基础 HTTP 处理、组件认证、授权及资源分派；Project 别名路由将路径中的工程名写入请求作用域，再进入对应 REST storage。生产环境的直接调用方必须满足[内部认证边界](#内部-mtls-认证与授权)，不能从客户端传入的用户身份头推导权限。

普通 GET/List 在校验作用域与查询参数后读取所属存储，按请求处理 selector、分页及字段投影，返回公开 API 对象而不是 ES 私有文档。Watch 仅对 Job/Runner 开放；Runner 范围的 Job 查询由服务端固定添加分配条件，不能交给客户端自行过滤。

工程 Job 列表 `GET /apis/ebs/v1/projects/{project}/jobs` 可选 `sortBy=-status.startTime`，按开始时间倒序，缺少开始时间时使用创建时间，同一时间按 Job 名称升序。该模式使用 `limit`（1 至 100）和 `continue`，不能与 Watch 或显式指定的 `resourceVersion`、`resourceVersionMatch` 一起使用。省略排序参数时沿用原生列表行为。

etcd 按键读取。每次请求在同一版本下分批扫描符合 selector 的 Job，保留当前页候选并统计剩余数，分页后再做字段投影。响应中的 `metadata.continue` 记录版本和最后一项的排序位置，校验时绑定工程与其余查询参数。令牌无效返回 400，版本已压缩返回 410，客户端应从第一页重新读取。响应通过 `metadata.remainingItemCount` 返回剩余条数。

### 正常创建与更新

1. 按路由解码请求，确定资源类型和 Project 作用域；使用资源策略准备默认值、系统字段及允许修改的字段。
2. 更新时读取当前对象，基于旧、新对象校验不可变字段及状态转换；引用 Project、Config 或 IAM 数据的 Hook 负责读取并处理接口错误，业务校验模块不自行联网。
3. 校验通过后执行相应存储写入。etcd 使用原生版本控制；ES 更新携带 seq_no/primary_term 条件。需要额外协调的非 single Build 创建、OAuth 注册及归档按专属协议执行，不简化为一条普通写请求。
4. 成功后返回对象或操作结果；写入冲突要求重新读取后决策。超时或断连可能发生在存储已经提交之后，调用方必须按具体接口确认，不能直接当作未执行并重放。

主资源更新与 `/status` 使用不同的策略和字段范围。PATCH 应用到当前对象后仍须通过对应校验，不是绕过不可变字段、终态或并发保护的入口。dry-run 进行适用的校验，但不能创建占用、归档或其它持久化副作用。

### 中止、删除与认证的分支

- **中止**：专用 `/abort` 原子更新逻辑状态，不证明 Runner 进程已停止；后续由执行与调谐链路响应。
- **删除**：先检查删除资格和前置条件；带 finalizer 的资源进入删除中，所属 Controller 完成外部清理后移除其条目。Job 的归档迁移另有跨存储确认点，不允许跳过归档直接删除源对象。
- **IAM**：凭据认证和注册走内部接口，不等同于资源 CRUD；成功返回已核验的账号结果，OAuth 唯一性与个人凭证更新遵守各自并发协议。

这些流程的提交点、结果未知和重启恢复规则以第六、七章为准，正常流程概述不替代协议细则。

## 三、关键设计取舍

| 选择 | 目的 | 代价与风险边界 |
| --- | --- | --- |
| 复用 GenericAPIServer | 复用版本注册、REST storage、子资源及 API 基础设施 | Kubernetes 风格不等于实现 Kubernetes 全部能力；ES 查询、身份及资源校验仍需自行定义 |
| Job/Runner 用 etcd，其余资源主要用 ES | 活动任务使用原生 Watch，其他资源使用查询与分页 | 两种存储的可见性和版本语义不同；Job 归档必须处理跨存储部分成功 |
| ES CAS 与 create-only 占位 | 保护并发更新及需要严格唯一性的操作 | 不能把实时 GET、搜索结果或进程内锁当作跨文档事务；结果未知可能需要保留记录并人工处置 |
| finalizer 与分层清理 | 避免 API 对象先消失而丢失清理入口 | 删除可能因依赖故障持续等待；不能用超时强制移除 finalizer 代替业务确认 |
| 工程数量使用查询计数软配额 | 避免为额度增加占位及回收协议 | 接受并发创建短暂超额，不能推断为严格的全局资源额度保证 |
| IAM 公开对象与私有认证数据分离表达 | 普通资源访问不暴露凭据，认证写入保留一致性 | 资源更新必须保护私有字段；OAuth 身份唯一性仍依赖独立占位及恢复规则 |

<a id="api-版本与资源"></a>

## 四、API 与资源契约

API group 定义为：

```text
Group: ebs
Version: v1
apiVersion: ebs/v1
```

资源契约如下；Config 内容及服务地址定义见 [Config 设计](data-models~config.md)。

| 资源 | 主存储 | Project API | 全局 API | Watch | 子资源 |
|------|--------|-------------|----------|-------|--------|
| Project | Elasticsearch | `/apis/ebs/v1/projects` | - | 否 | `/status` |
| Snapshot | Elasticsearch | `/apis/ebs/v1/projects/{project}/snapshots` | `/apis/ebs/v1/snapshots` | 否 | `/status` |
| Build | Elasticsearch | `/apis/ebs/v1/projects/{project}/builds` | `/apis/ebs/v1/builds` | 否 | `/status`, `/abort` |
| BuildInfo | Elasticsearch | `/apis/ebs/v1/projects/{project}/buildinfos` | `/apis/ebs/v1/buildinfos` | 否 | `/status` |
| BuildGraph | Elasticsearch | `/apis/ebs/v1/projects/{project}/buildgraphs` | `/apis/ebs/v1/buildgraphs` | 否 | `/status` |
| BuildResult | Elasticsearch | `/apis/ebs/v1/projects/{project}/buildresults` | - | 否 | - |
| RpmRepo | Elasticsearch | `/apis/ebs/v1/projects/{project}/rpmrepos` | `/apis/ebs/v1/rpmrepos` | 否 | `/status` |
| Job | etcd | `/apis/ebs/v1/projects/{project}/jobs` | `/apis/ebs/v1/jobs` | 是 | `/status`, `/abort`, `/archive`, `/finalizers` |
| 历史 Job（oldjobs） | Elasticsearch | `/apis/ebs/v1/projects/{project}/oldjobs` | `/apis/ebs/v1/oldjobs`（仅 List） | 否 | `/finalizers` |
| Runner | etcd | - | `/apis/ebs/v1/runners` | 是 | `/status` |
| Config | Elasticsearch | - | `/apis/ebs/v1/configs` | 否 | - |
| Script | Elasticsearch | - | `/apis/ebs/v1/scripts` | 否 | - |

[BuildResult](data-models.md#build-result) 仅支持集合 POST、按 Build 名称 GET 和条件 DELETE。GET 支持 `includeFields=metadata`。结果不存在时返回 404，响应标明资源和名称。ES 索引不可用时返回 503，调用方不能据此判定基线缺失。Build Controller 在确认结果后写入发布成功状态。[Gateway](ebs-gateway.md#build-result) 只开放已发布且未删除的 Build 的具名结果查询。

历史 Job 提供 `oldjobs` 读删入口，Gateway 仅开放读取。Job `/archive` 及 finalizers 子资源供内部生命周期处理使用；接口与存储契约见 [历史 Job 归档](#历史-job-归档ebs-oldjobs)。Job 的主存储仍为 etcd。

其中 `Snapshot`、`Build`、`BuildInfo`、`BuildGraph`、`BuildResult`、`RpmRepo`、`Job` 是 Project 下的子资源，路径中的 `{project}` 是项目归属来源。Job 的全局 API 用于调度器跨 Project list/watch；Snapshot、Build、BuildInfo、BuildGraph 和 RpmRepo 的全局 API 用于跨 Project list 和查询。`Project`、`Runner`、`Config` 和 `Script` 为集群级资源。

`Config` 和 `Script` 与其他资源一起注册到 `ebs/v1` APIGroup，共用通用资源路由、请求处理规则与 ES 存储能力；两者均不支持 Watch，通用路由不注册 HEAD。删除可选用 UID 与 resourceVersion 前置条件来避免误删，Gateway 另行限制内置 Config 的删除权限。

apiserver还为 Runner提供服务端过滤的 Job list-watch：

```text
GET /apis/ebs/v1/runners/{runner}/jobs
GET /apis/ebs/v1/runners/{runner}/jobs?watch=true
```

该路由在服务端固定添加 `status.runner={runner}` 过滤条件，不接受客户端提供的 `fieldSelector`。它支持 `resourceVersion`、`timeoutSeconds` 和 `allowWatchBookmarks`，list响应提供后续 watch使用的 resourceVersion。Gateway 在转发前校验 Runner token 身份与路径名称一致；apiserver 不再依赖用户身份头判断 Runner 身份，服务端过滤仍不能由客户端自行完成。

Project API 内部会重写为 scoped storage 请求，因此 Project 名需要满足 DNS1123 label 约束，只能使用小写字母、数字和 `-`，不能包含 `.`。`default` 保留给全局默认资源，apiserver 拒绝创建同名 Project。页面展示名称使用 `Project.spec.displayName`。

<a id="存储设计"></a>

## 五、存储与一致性

### 存储路由

REST storage 按第四章资源矩阵静态路由：etcd 使用 generic store，ES 业务资源使用 ESStore；User 和 MachineAccount 使用专用 IAM store，在同一 ES 文档中保存公开对象和私有认证数据，接口范围见 [IAM API](#iam-api)。

Job、Runner 的 `/status` 子资源必须使用对应的 etcd store；ES-only 资源的 `/status` 和 Build 的 `/abort` 必须使用对应的 ESStore。子资源不能回退到另一种存储。

Job、Runner 与 Project、Script 等资源通过 `scopedresource.Config` 声明默认值、字段保护和校验规则，统一返回 `Resource`、`Status`。Job、Runner 调用公共 `CompleteWithOptions` 装配原生 etcd store，沿用配置的资源 key 前缀、List/Watch 和版本控制；主资源与受限的 `/status` 共享底层存储，仅由主资源负责销毁。Job 通过公共 `AttrFunc` 配置向 List/Watch predicate 和底层缓存提供相同的字段集合，装配时不修改共享 StoreOptions；其 `/status` 保留 spec 和受保护 metadata，`/abort`、`/archive` 仍由 Job 资源包提供。Runner 删除状态校验通过公共 `ValidateDelete` 回调接入实际删除路径，Job 的终态删除限制由生命周期包装器在同一次 etcd CAS 中校验。Project、Script 等资源继续由 ESStore 装配，不改变存储后端。

Job etcd store的 selection predicate至少暴露 `metadata.name`、`metadata.namespace`、`status.runner` 和 `status.phase`。Runner范围 Job路由使用该 predicate对 list和 watch执行相同过滤；Job从其他 Runner转入当前 Runner时产生 ADDED，从当前 Runner转出时产生 DELETED，仍匹配时的变化产生 MODIFIED。过滤在 apiserver/watch cache中完成，不能把全局事件流转发给 gateway或 Runner后再过滤。

ESStore 不实现 `rest.Watcher`，API discovery 不为 ES-only 资源声明 `watch` verb。对这些资源请求 `watch=true` 应返回不支持该操作的错误，而不是轮询 ES 模拟 watch。

### etcd 存储

apiserver 使用 `k8s.io/apiserver/pkg/registry/generic/registry.Store` 将资源对象写入 etcd，默认前缀为：

```text
/registry/ebs
```

只有 Job 和 Runner 写入 etcd：

```text
/registry/ebs/jobs/{project}/{name}
/registry/ebs/runners/{name}
```

Job 按 `{project}/{name}` 存在全局资源前缀下。全局 list/watch 监听 `/registry/ebs/jobs`，Project API 的 list/watch 监听 `/registry/ebs/jobs/{project}`。Runner 是集群级资源，list/watch 监听 `/registry/ebs/runners`。

etcd store 继续使用 Kubernetes 原生 label selector、field selector、resourceVersion、冲突检测和 watch 语义。

### etcd 传输与客户端证书认证

本节定义 `ebs-apiserver` 与 etcd 的存储连接，以及 etcd 成员间通信的证书边界；不改变 Job、Runner 的存储路径或 API 语义。基础 Compose 使用 HTTP 明文 etcd，TLS 覆盖配置启用双向 TLS；Kubernetes Manifest 已为 apiserver → etcd 的客户端入口和成员间 peer 连接启用双向 TLS。此处的 etcd CA 和客户端证书与前述 Gateway 等组件访问 apiserver 的内部 mTLS 证书相互独立，不复用私钥或信任域。

| 连接 | 服务端证书与信任 | 客户端证书与信任 |
| --- | --- | --- |
| apiserver → etcd `:2379` | 三个 etcd 成员共用一套由 etcd 服务端 CA 签发的 `serverAuth` 证书；apiserver 信任该 CA 并校验连接地址的 DNS SAN | apiserver 持有 `clientAuth` 证书，由专用 etcd 客户端 CA 签发；etcd 用该 CA 强制验证客户端证书 |
| etcd 成员 ↔ 成员 `:2380` | 三个成员共用一套 `serverAuth`、`clientAuth` 双用途 peer 证书，由专用 peer CA 签发；双向验证 peer 证书与连接地址 | 同左；peer CA 不签发 apiserver 客户端证书 |

- apiserver 使用 `https://etcd-0.etcd:2379`、`https://etcd-1.etcd:2379`、`https://etcd-2.etcd:2379` 连接三个成员。共用服务端证书和 peer 证书均包含 `etcd-N.etcd`、`etcd-N.etcd.ebs.svc`、`etcd-N.etcd.ebs.svc.cluster.local` DNS SAN（N 为 0、1、2）；不带 Namespace 的短名仅用于同 Namespace 内访问。若使用其他 Namespace、集群域名或 IP 直连，必须按实际连接地址签发相应 SAN，不关闭主机名校验。CA 私钥不进入 Pod。
- [签发脚本](../../../deploy/kubernetes/generate-etcd-apiserver-certs.sh)已覆盖客户端入口服务端、apiserver 客户端及成员间 peer 的三套 CA 和对应证书；[CCE Manifest](../../../deploy/kubernetes/README.md#22-创建-secret)通过 Secret 挂载。脚本固定 `ebs` Namespace 与 `cluster.local` 域名，适配其他环境时须调整 SAN。
- CCE Manifest 的 etcd 客户端入口和成员间 peer URL 均使用 `https://`。客户端入口配置 `--cert-file`、`--key-file`、`--trusted-ca-file`、`--client-cert-auth=true`；成员间配置 `--peer-cert-file`、`--peer-key-file`、`--peer-trusted-ca-file`、`--peer-client-cert-auth=true`。三个 Pod 共用客户端入口及 peer 私钥；任一副本泄露时须轮换全部成员对应的密钥。共用 peer 证书只能认证集群身份，不能区分具体成员；按成员隔离私钥需另行设计每个 Pod 独立的 Secret 分发。
- apiserver 已通过 `RecommendedOptions.Etcd.AddFlags` 暴露 `--etcd-servers`、`--etcd-cafile`、`--etcd-certfile`、`--etcd-keyfile`，无需新增 etcd 客户端参数。Compose 可继续使用 HTTP；CCE Manifest 已配置 HTTPS 地址、etcd 服务端 CA、apiserver 客户端证书及私钥，不跳过服务端证书校验。入站的 `--insecure-allow-unauthenticated-clients` 与 etcd 连接无关。
- etcd 客户端证书证明连接者持有受信任的密钥，但**不提供逐 key 的访问授权**：获信任的客户端实际上可读写 etcd 数据。客户端 CA 只给 apiserver 和受控的备份/恢复任务签发证书；备份凭据单独保管，etcd `:2379` 只允许 apiserver 和受控运维任务访问。健康与 metrics 端口不作为业务数据入口，限制在内部网络。

Kubernetes 部署中，CA bundle 与叶子证书/私钥分别以只读 Secret 或受控证书卷挂载；apiserver 只挂载 etcd 服务端 CA 和自己的客户端证书/私钥，不挂载任何签发 CA 私钥。证书到期前轮换：先让服务端和客户端同时信任新旧 CA，再换发各成员及 apiserver 证书，确认新连接与 watch 重连正常，最后撤销旧 CA；首版允许逐实例重启加载，不要求热更新。三个 etcd 成员逐个重启并保持多数派，apiserver 在成员轮换期间应通过其他成员地址重连。

新集群先部署具备证书的 etcd，再启动仅使用 HTTPS 的 apiserver。存量明文集群切换前暂停写入并取得可验证的 etcd snapshot；优先恢复到独立的 TLS 集群，校验 `/registry/ebs` 下的 Job、Runner、List/Watch 后切换 apiserver，最后关闭旧明文入口。不要对运行中的三成员集群直接批量替换 peer URL、证书或 PVC，也不要用空集群覆盖原数据。

验收至少覆盖：正常读写与 List/Watch；无客户端证书、错误客户端 CA、过期或错误用途证书被拒；apiserver 对错误服务端 CA、错误 DNS SAN 拒绝连接；无 peer 证书或错误 peer CA 不能入群；单成员轮换后集群仍有 quorum；备份和恢复任务在 TLS 下可执行。证书错误应体现在就绪状态和结构化日志中，但日志不得输出私钥、证书正文或 Job/Runner 数据。etcd [传输安全模型](https://etcd.io/docs/v3.5/op-guide/security/)与 Kubernetes [etcd 安全配置](https://kubernetes.io/docs/tasks/administer-cluster/configure-upgrade-etcd/)是上述参数的依据。

### Elasticsearch 存储

ESStore 直接实现 GenericAPIServer 所需的 REST storage 接口：

- `Get/Create/Update/Delete` 直接读写 Elasticsearch。
- `List` 将 `ListOptions` 转换为 ES 查询，并还原为对应的 Kubernetes List 对象。
- 根据资源策略实现 `/status` 和 `/abort`，继续保证普通更新保留旧 `status`、`/status` 更新保留旧 `spec`。
- 不实现 Watch。

Project scoped 对象写入 ES 时使用 `{project}/{name}` 作为文档 ID，HTTP 请求中会对 `/` 做 URL escape。

ES-only 资源使用以下索引：

```text
# 全局资源
ebs-projects
ebs-configs
ebs-scripts
ebs-users
ebs-machineaccounts

# 工程级资源
ebs-builds
ebs-snapshots
ebs-buildinfos
ebs-buildgraphs
ebs-buildresults
ebs-rpmrepos
ebs-oldjobs
```

此外，内部索引 `ebs-build-target-claims` 用于构建目标互斥，`ebs-oauth-identity-claims` 用于外部身份唯一性占位，均不作为 API 资源暴露。物理索引使用 `-v1` 后缀，业务请求通过同名无版本别名访问。

`ebs-users` 使用 User 名称作为文档 ID，公开对象存放在 data 中，credential 与 externalIdentity 为同层私有字段。密码注册仅创建 credential，OAuth 注册仅创建 externalIdentity，后续设置密码可使两者并存。
个人访问凭证保存在 `credential.personalCredentials`，不新增顶层字段，见[个人访问凭证](#personal-access-credentials)。
以下为同时具备密码和外部身份的文档示意：

```json
{
  "apiVersion": "iam.ebs/v1",
  "kind": "User",
  "documentID": "alice",
  "metadata": {
    "name": "alice"
  },
  "data": {
    "apiVersion": "iam.ebs/v1",
    "kind": "User",
    "metadata": {"name": "alice", "uid": "<user-uuid>"},
    "spec": {
      "enabled": true,
      "scopes": ["ebs:ops"],
      "displayName": "Alice",
      "email": "alice@example.com"
    }
  },
  "credential": {
    "passwordHash": "$argon2id$...",
    "passwordUpdatedAt": "2026-08-08T00:00:00Z",
    "failedAttempts": 0,
    "lockedUntil": null
  },
  "externalIdentity": {
    "issuer": "https://provider.example.com",
    "subject": "123",
    "linkedAt": "2026-11-07T00:00:00Z"
  }
}
```

User 复用 ES REST Storage；GET/LIST 只返回 data 中的公开对象，PUT/PATCH 保留私有字段。密码设置、失败计数及锁定更新保留 externalIdentity，并使用 ES 的 `seq_no`、`primary_term` 执行乐观并发更新。DELETE 删除 User 文档，但保留外部身份占位，具体约束见“私有存储与一致性”。

`ebs-machineaccounts` 使用 MachineAccount 名称作为文档 ID，公开对象保存在 `data` 中，`credential` 为同层私有字段：

```json
{
  "apiVersion": "iam.ebs/v1",
  "kind": "MachineAccount",
  "documentID": "runner-site-a",
  "metadata": {
    "name": "runner-site-a"
  },
  "data": {
    "apiVersion": "iam.ebs/v1",
    "kind": "MachineAccount",
    "metadata": {"name": "runner-site-a", "uid": "<machine-account-uuid>"},
    "spec": {
      "type": "runner",
      "tokenTTLSeconds": 3600
    }
  },
  "credential": {
    "secretHash": "$argon2id$...",
    "secretCreatedAt": "2026-08-08T00:00:00Z",
    "failedAttempts": 0,
    "lockedUntil": null
  }
}
```

MachineAccount 的 REST Storage 复用 ESStore，并限制公共创建入口。内部注册写入完整文档，认证读取 `credential`；GET/List 仅返回 `data` 中的公开对象，PUT/PATCH 保留私有凭据。资源更新、认证失败计数和锁定时间更新均使用 ES 的 `seq_no`、`primary_term` 执行乐观并发控制。DELETE 删除单个文档，删除成功后账号不能继续认证。

apiserver 启动时检查并创建全部 ES-only 资源索引。RpmRepo 使用独立 mapping，Build 等其余业务资源使用基础 mapping；内部构建目标互斥索引使用专用协调 mapping。User 和 MachineAccount 使用独立的 IAM mapping，单独定义不建立索引的 `credential` 字段，避免认证数据字段出现在业务资源 mapping 中。
物理索引使用 `-v1` 版本后缀，例如 `ebs-builds-v1`，并在创建时绑定无版本的稳定 alias `ebs-builds`。alias 设置 `is_write_index: true`，所有读写和 PIT 操作只使用 alias。生产环境不依赖动态 mapping 或首次写入自动建索引。

#### ES 文档与 mapping

ES 文档在 `data` 中保存完整 API 对象，并对需要过滤的字段建立显式 mapping：

```json
{
  "apiVersion": "ebs/v1",
  "kind": "Build",
  "documentID": "openeuler-22-03-lts/123e4567-e89b-42d3-a456-426614174000",
  "metadata": {
    "name": "123e4567-e89b-42d3-a456-426614174000",
    "namespace": "openeuler-22-03-lts",
    "labels": [
      {"key": "arch", "value": "x86_64"}
    ],
    "creationTimestamp": "2026-01-01T00:00:00Z"
  },
  "data": {
    "apiVersion": "ebs/v1",
    "kind": "Build",
    "metadata": {"...": "完整对象元数据"},
    "spec": {
      "arch": "x86_64"
    },
    "status": {
      "phase": "Processing",
      "stage": "build"
    }
  }
}
```

mapping 约束：

- `documentID`、`metadata.name`、`metadata.namespace`、`kind`、`apiVersion` 使用 `keyword`。
- `metadata.creationTimestamp` 使用 `date`。
- `metadata.labels` 使用包含 `key/value` 两个 `keyword` 字段的 `nested` 数组。这样既避免 label key 动态展开导致 mapping 膨胀，也能正确处理包含 `.`、`/` 的 Kubernetes label key。
- 所有 ES 文档的 `data` 使用 `object` 且 `dynamic: false`：完整对象保留在 `_source` 中。通用 mapping 将 `data.status.phase`、`data.status.stage` 建立为 `keyword`；RpmRepo 使用独立 mapping，仅将 `data.status.release.phase` 建立为 `keyword`。Build 的构建目标暂不建立字段 mapping，调用方通过 Build label 表达并过滤架构；Project.spec.distro 保存构建环境的发行版标识，不作为目标互斥或仓库分区条件。
- BuildResult 复用通用 mapping。别名 `ebs-buildresults` 指向初始索引 `ebs-buildresults-v1`，文档 ID 为 `{project}/{buildName}`。完整结果保存在 `_source.data.status.specResults`，不按 Spec 文件名动态建索引。
- GET/LIST 的字段选择可在查询时使用 ES `_source` filtering；它只控制本次响应中的字段，不修改 mapping 或已存文档，无需重建索引。`dynamic: false` 不影响保留在 `_source` 中的字段被选择。
- 需要查询的业务字段必须显式定义 mapping，禁止将整个 `spec/status` 动态索引。

Build 查询字段直接来自待持久化的完整 API 对象，不生成额外的查询投影。Create、Update、Patch、`/status` 和 `/abort` 更新 `data` 后，对应的索引字段随同一次 ES 写入更新。`status.stage` 为空时不写 `data.status.stage`。

#### Label 和 field selector

EulerMaker 系统保留标签及其适用对象见 [EulerMaker 标签约定](./labels.md)。

ESStore 从 `internalversion.ListOptions` 读取已经解析的 selector，并转换为 ES bool query。基础 label selector 支持：

| Selector | ES 查询 |
|----------|---------|
| `key=value`、`key==value` | 同一 nested 元素内匹配 `key` 和 `value` |
| `key!=value` | 排除同一 nested 元素内的 `key/value` 匹配，并遵循 Kubernetes 对缺失 label 的语义 |
| `key in (a,b)` | 同一 nested 元素内匹配 `key` 和 `terms(value)` |
| `key notin (a,b)` | 排除对应 nested 匹配，并遵循 Kubernetes 对缺失 label 的语义 |
| `key` | nested 查询匹配 `key` |
| `!key` | `must_not` nested 查询匹配 `key` |

Project、Snapshot、Build 和 BuildInfo 使用通用状态字段；Config 无 status，RpmRepo 的过程仓与正式发布各自使用独立状态字段：

| API 字段 | ES 字段 | 操作符 |
|----------|---------|--------|
| `status.phase` | `data.status.phase` | `=`、`==`、`!=` |
| `status.release.phase`（仅 RpmRepo） | `data.status.release.phase` | `=`、`==`、`!=` |
| `status.stage` | `data.status.stage` | `=`、`==`、`!=` |

IAM 资源和 BuildGraph 不支持 `status.phase` 和 `status.stage`。多个 requirement 以及 label selector、Project 路径隐含的 namespace 条件均按 AND 组合；客户端提供与路径不同的 namespace 时返回空列表，不能查询到其他 Project。无法识别或不支持的字段、操作符和语法必须返回 `BadRequest`，不能静默忽略。

BuildGraph 复用通用资源 mapping，别名 `ebs-buildgraphs` 指向初始索引 `ebs-buildgraphs-v1`；图存储在 `_source.data.status.nodes`，不为 spec 名或图的边动态建索引。支持通用 metadata/label 查询及 `includeFields=metadata` 投影，查询不支持按节点或边过滤。

`status.stage` 具有特殊的存在性语义：只有字段存在且非空的对象才参与 stage requirement 匹配。`status.stage=publish` 只匹配明确处于 publish 阶段的对象；`status.stage!=publish` 也只匹配 stage 存在、非空且不等于 publish 的对象。缺少 stage、值为 `null` 或空字符串的对象对两种查询都不匹配。ES 查询必须为两种操作符都附加 `exists(data.status.stage)`；不等值查询不能只生成 `must_not term`。

#### 分页、版本与一致性

- `ListOptions.limit` 映射为 ES `size`。
- `continue` token 封装排序字段和 `search_after`，禁止使用深分页 `from + size`。
- 所有 ES-backed 资源默认按 `metadata.creationTimestamp desc` 排序，缺少创建时间的历史对象排在最后；时间相同时按 `documentID desc` 稳定决胜。
- continue token 保存创建时间和 documentID 两个 `search_after` 值；排序策略版本必须进入 token fingerprint，分页 token 还必须带格式版本并进行完整性校验。
- List 返回值设置 `metadata.continue`；可可靠取得时设置 `remainingItemCount`。
- Create/Update 使用 `refresh=wait_for`，保证写请求成功后紧随其后的 List/Search 能看到结果。
- ES-only 对象的 `metadata.resourceVersion` 由 ES `_seq_no` 和 `_primary_term` 编码生成；OldJob 同样使用 ES 编码，归档快照通过 UID 和摘要确认，见归档章节。
- Update、Patch、Delete 使用 `if_seq_no` 和 `if_primary_term` 做乐观并发控制，版本不匹配返回 `409 Conflict`。
- 普通更新只比较更新策略处理后的新旧 `spec`，不转换完整对象。仅 `spec` 变化时递增 `metadata.generation`；省略与空集合等价，可选字段显式设置的 `false`、`0` 与省略不同。`/status` 更新和没有 `spec` 的资源跳过比较，保留原 generation。
- `resourceVersion` 只用于单对象并发控制，不承诺 etcd watch revision 语义；ES-only 资源不接受基于 resourceVersion 的 watch。
- ES 批量查询应使用 Point in Time 与 `search_after` 保持同一分页过程的一致视图；PIT 标识封装在 continue token 中并设置有限有效期。

#### 字段投影

GET/LIST 的 `includeFields` 先选择、`excludeFields` 再排除，路径相对于单个 API 对象。两者均未指定时返回完整对象；不存在的路径略过，数组内对象支持字段选择。保留类型信息及 List 顶层 metadata（含分页 token）。Watch 和非 JSON 表格响应不支持投影；投影不等同于服务端过滤用的 `fieldSelector`。

安全的投影下推到 ES `_source` filtering，响应端仍执行最终裁剪：

1. 只读请求进入存储前解析投影计划。无投影的请求、写入和删除时读取的目标对象保持完整；Job/Runner 的 etcd 读取与 IAM 资源暂不下推。
2. API 字段映射到 `data.*`，GET 使用 `_source_includes/excludes`，PIT Search 使用 `_source.includes/excludes`。ES 版本、排序值、总数和分页 token 不受投影影响。
3. 保留解码所需的类型与身份字段，resourceVersion 仍由 ES 版本生成。响应端移除仅为解码而读取的字段，不将排除字段重新输出为零值；不修改 ES 原始文档。
4. 支持排除 `spec`、`status.specResults`，以及选择完整的 `spec`、`status` 或已知安全路径，如 Build 的类型、架构与基线，Snapshot 的仓库状态，RpmRepo 的过程仓与发布检查点，OldJob 的 payload 与结果。
5. `metadata` 和选中的 `spec.packageRepos` 整体读取后再裁剪，避免子字段缺失导致数组错位。选择未支持的路径或动态 map 子键时回退到完整读取；未下推的排除项仍在响应端处理。

扩展下推范围须验证与完整读取后的响应等价，覆盖空值、数组、组合投影、Config、分页和选择器，并确认写入路径不受影响。`_source` filtering 减少响应传输及解码量，不承诺减少 ES 对完整 `_source` 的加载和解析。

## 六、默认值、校验及生命周期协议

本章定义资源服务端的准入、状态保护和提交点。Controller 负责后续调谐；返回成功、进入终态、收到删除标记和完成外部清理分别确认，不能互相替代。

### 默认值与校验

Config 创建和更新完整校验 `build-target`、`build-resource` 和 `services` 的内容；引用配置的 Project、Build 准入规则见下文。

Project 创建和普通更新时将缺失的 `ebs.io/project-type` 补为 `personal`，显式值仅允许 `community` / `personal`；状态更新保留原 labels。存量缺失标签的读取及筛选语义见 [标签约定](labels.md#33-工程分类)。

各资源 storage strategy 负责在创建和更新时保护 `spec/status` 边界：

- 普通资源更新会保留旧 `status`。
- `/status` 更新会保留旧 `spec`。
- `Project` 创建默认 `status.phase = Active`。
- `Snapshot` 创建默认 `status.phase = Pending`。
- `Build` 创建默认 `status.phase = Pending`。
- `BuildInfo` 创建默认 `status.phase = Pending`。
- `BuildGraph` 创建时保留完整 `status.nodes`，不默认 phase/stage。其字段及归属见 [数据模型](data-models.md#buildgraph构建依赖图)，校验要求如下：
  - 不含 spec；nodes 必须为对象，可为 `{}`。必须有同 Project、同名 BuildInfo 的 controller ownerReference，创建时核验其 UID，创建后 owner 不可变。
  - 可选的 `triggerSeeds` 按 spec 名严格升序排列，只能引用图中其他未设置触发种子的节点，创建后不可变。BuildInfo 的 `Skipped` 结果必须满足 `dispatchCount=0`。
  - 每个节点的边必须引用图内节点，outDep 与 build/install 入边对应；允许环和自环，不按 DAG 拒绝。
  - `/status` 使用图自身 resourceVersion，保留 metadata；普通更新不得修改 status。状态更新保持节点集合、Version、初始 InDep 和既有 BootstrapBreak，不删除已记录 install 边，仅允许运行期补边、对应 outDep 更新和新增破环点。
  - 复用通用请求大小限制。拆分降低 BuildInfo 高频写入的正文大小，但不取消完整图创建、更新的大小限制。
- <a id="build-result"></a>`BuildResult` 创建后不可修改。重名创建返回 409，保留已有结果。
  - 创建时核对同工程、同名父 Build 的 UID 与 controller ownerReference 一致。父 Build 必须是开启发布的非单包构建，且处于 `Processing/publish`。父 Build 和同名 RpmRepo 均不得处于删除中，RpmRepo 的 `status.release.phase` 必须为 `Ready`。
  - 校验 `status.specResults` 的键和终态，允许空表 `{}`，完整保存映射，不默认填充 phase 或 stage。基线合并待 Build Controller 接入，API Server 不逐 Spec 查询历史对象。
  - 创建时禁止携带 finalizer。删除时须在 `DeleteOptions.preconditions` 中同时指定结果自身的 UID 和 resourceVersion，缺项返回 400，不匹配返回 409。删除结果不影响父 Build。
- `RpmRepo` 创建时仅保留 `status.repository.repositoryUID` 与 `status.repository.contentURL` 作为过程仓基线，两者必须成对提供，否则返回 422；未提供 `status.repository` 时保持 `nil`。显式传入的 `status.release.phase=Skipped` 保留；`repository`、`release` 的其余字段及 `status.conditions` 清空。过程仓没有 phase 字段，创建后的 status 由 RpmRepo Controller 维护。
- `RpmRepo` 创建时还要求 `metadata.labels[ebs.io/target-arch]` 存在且非空（由 Build Controller 写入，取值等于同名 Build 的 `spec.arch`），缺失或为空返回 422；该校验只在创建路径生效，不影响普通更新与 `/status` 更新。
- `Job` 创建默认 `status.phase = Pending`。
- `Runner` 创建默认 `status.phase = Offline`。Runner agent 完成本地初始化并具备接收任务能力后，通过首次状态上报将其更新为 `Online`。

Runner `/status` 更新保留旧 spec，并通过 `ResetObjectMetaForStatus` 保留 labels、annotations、finalizers、ownerReferences、generation 和 deletionTimestamp 等受保护元数据；对象身份及其余不可变元数据由通用更新校验保护。保留请求中的 resourceVersion 供原生存储执行版本冲突校验，不用旧值覆盖客户端前置条件。状态值及 activeJobs 非负约束由 Runner 状态校验执行。

Runner `/status` 支持 `Evicted` 驱逐状态。该状态禁止 Scheduler 分配新 Job，但不触发已有 Job 中止；通过显式状态更新解除驱逐，Runner agent 的心跳与下线上报保留该状态。

- 新建 Runner 的 `spec.instanceID` 必须是规范小写 UUID v4，创建后不可修改或清空。同名 POST 继续使用标准 create-only 语义并返回 409，apiserver 不把创建转换为更新。
- `User.spec.enabled` 默认为 `true`，`User.spec.scopes` 默认为 `["ebs:user"]`，并按字典序规范化。

默认值还包括：

- `Project.spec.displayName` 默认为创建请求中的 Project 名称；`spec.defaultRef` 是完整 `refs/...` 字符串，为空时默认 `refs/heads/master`。Project、Snapshot 的 defaultRef 与仓库 ref 使用相同的完整引用校验；不接受裸分支名、Commit ID 或旧对象格式。Snapshot 的 defaultRef 不自动默认，仓库 ref 允许为空且创建/普通更新不补齐。PackageRepo.commitID 可选，非空时必须为完整 40 位小写十六进制 SHA；Project 和 Snapshot 创建、更新均校验，允许与 ref 同时配置。解析规则见数据模型 PackageRepo。
- `Build.spec.buildType` 必填，不设置默认值；缺失时返回 422。
- `Build.spec.publish` 仅非 single 允许设置，创建时省略则补为 `true`，显式 `false` 保持不变。single 携带该字段时返回 422；创建后遵循 Build spec 不可变规则。Project 的构建目标只包含 arch，不保存发布策略。
- `Job.spec.runtime` 默认为 `ct`，`spec.timeoutSeconds` 默认为 `7200`。
- `Build.spec.priority` 省略时，复用创建阶段的 Project 查询，按 `ebs.io/project-type` 补齐并持久化：`community` 为 `5`，个人工程为 `0`；显式数值（包括 `0`）不覆盖。dry-run 返回相同的默认结果但不写入存储；该字段创建后不可修改，不随工程类型变化重算。
- `Runner.spec.type` 默认为 `ct`。

当前校验逻辑位于 `pkg/apis/ebs/validation/validation.go`，主要包括：

- API 请求使用严格解码：`apiVersion`、`kind`、对象结构或字段类型不合法时直接拒绝，未知字段不会被静默丢弃。

- Job 的 `spec.runtimeSpec` 是运行时扩展配置，创建及主资源 PUT/PATCH 必须通过公共 `ValidateJob` 校验：禁止解码后 `privileged=true`，返回 `422 Invalid`，字段为 `spec.runtimeSpec.privileged`、cause 为 `FieldValueForbidden`；不区分调用方权限或 runtime。允许省略配置、`null`、省略 privileged 或显式 `false`/`null`。非法 JSON、非对象配置或 privileged 类型错误返回 `422 Invalid`，字段为 `spec.runtimeSpec`；错误响应不回显配置正文。
  - 特权字段采用与 Runner 相同的 Go JSON struct 解码语义，覆盖大小写变体、转义字段名和重复字段，按解码结果判断，不能只检查 JSON map 中精确拼写的键。其余运行时字段仍由 executor 解释，本规则不是完整的运行时配置白名单。
  - `/status` 保留原 spec，不允许借状态更新修改运行时配置。该准入校验不会追溯拒绝已存储的 Job 或撤销已运行容器的权限；上线时须核查存量特权任务。此处仅约束 API 准入，不代表 Runner 执行端、网络或 seccomp 的额外隔离保证。
  - 回归测试覆盖正常构建配置、显式关闭特权、大小写及重复字段、错误类型，并通过 Job storage 的创建与更新 strategy 验证规则已接入实际资源存储入口。

- Project 名称必须满足 DNS1123 label、不能是系统保留名称 `default`，`spec.distro` 必填、符合发行版标识语法，创建后不可修改或删除（更新值与原值不一致返回 `422 Invalid`，错误字段为 `spec.distro`），`spec.buildArches` 为非空字符串数组，架构值非空且不得重复。
- Project 创建或修改 `spec.buildArches` 时，在写入前校验 `Config/build-target` 中的发行版及全部目标架构；无对应映射返回 `422 Invalid`，配置读取或解析异常返回 `503 ServiceUnavailable`。其他更新不触发该配置查询，详细规则见 [Project 与 Build](data-models~config.md#251-project-与-build)。
- Build 创建时根据默认化后的 spec 补齐缺失的 `ebs.io/target-arch`、`ebs.io/build-type` 标签；显式提供但与 spec 不一致的标签返回 `422 Invalid`。创建后除 Build Controller 在 `incremental` 的 Pending 阶段固化 `spec.packages` 外，Build `spec` 不可修改；普通 Update 不能改变受保护的标签，`/status` 更新保留原对象 metadata。
- Job 创建时若带有 `ebs.io/build-name`（由 BuildInfo Controller 创建的构建 Job），还必须带有 `ebs.io/spec-name` 和 `ebs.io/package-name` label；apiserver 校验标签存在且值符合 Kubernetes label 规则，缺失或非法返回 `422 Invalid`。包名标签由 BuildInfo Controller 按[标签约定](labels.md#7-job-构建归属标签)从 BuildInfo Controller 本轮解析结果 `specDepends[specName].repoName` 计算。普通更新不得修改已有归属标签，`/status` 更新保留原 metadata。没有 `ebs.io/build-name` 的通用 Job 不强制要求这些字段；存量构建 Job 即使缺少包名标签，普通更新和状态更新仍允许，且不会自动回填。
- Snapshot 的 `status.packageRepoStatuses` 由 Snapshot Controller 根据 `spec.packageRepos` 写入：`cloneURL` 记录 Git Server 客户端在同步确认后由 `clone_path` 生成的 `git-server:///git/...` 逻辑地址；包解析成功时记录 commitID，失败时记录包级 error。原始仓库地址始终从 `spec.packageRepos[].url` 读取，不在 status 中重复保存。创建请求不能直接设置该字段。Snapshot conditions 记录整体级异常。
- 创建 Build 时只读取一次 Project，选择 labels、`spec.distro`、`spec.buildArches`；仅 single 和 specified 额外读取 `spec.packageRepos.name` 用于集合校验，不依赖数组位置。校验目标 arch 属于工程，并以 `Project.spec.distro + Build.spec.arch` 检查 Config 镜像映射。Build 不包含 distro 字段。上述检查在申请非 single 目标占用之前完成；Project 不存在或读取失败时返回对应 API 错误，不创建 Build、不申请占用。
- Build 必须包含 `buildType` 和非空的 `arch`；`packages` 的要求按下述构建类型区分。创建和普通更新时，`metadata.name` 必须为标准小写、带连字符的 UUID（`8-4-4-4-12`，不限定 v4）；缺失或格式非法返回 `422 Invalid`，错误字段为 `metadata.name`。UUID 格式校验不替代调用方对名称不复用的保证。
- **单包 Git ref 覆盖**：`metadata.annotations["ebs.io/git-ref"]` 仅允许用于 `buildType=single` 且 `len(spec.packages)==1` 的 Build，按数组长度判断，不按去重后的数量判断；未设置该 annotation 的 single 仍允许多个包仓库。值必须非空、以 `refs/` 开头并符合完整 Git ref 名称规则，不接受 refspec、通配符、revision 表达式或前后空白，不自动规范化。违反类型、包数量或引用格式规则返回 `422 Invalid`，字段定位到该 annotation；包名是否存在复用下面的 Project 校验，不为同一请求重复读取 Project。准入只校验输入，不联网确认引用是否存在。
- 普通 Build Update 比较旧、新 `ebs.io/git-ref` annotation 的键存在性和值，增加、删除或修改均返回 `422 Invalid`；PATCH 合并后的对象执行同一校验。`/status` 保留旧 metadata，不能绕过保护。其他 annotation 的更新规则不变。
- `single` 和 `specified` 创建时（含 dry-run）要求 `spec.packages` 非空，支持仓库名和 `仓库名/文件名.spec` 混选。每项只允许选择根目录文件，仓库名不得含路径分隔符。复用本次 Project 读取，按仓库部分检查是否存在于 `Project.spec.packageRepos`；格式错误或仓库不存在返回 `422 Invalid`，定位到 `spec.packages[i]`。不访问 Git，文件存在性由 BuildInfo Controller 按 Snapshot 固定提交检查。
- `full` 和 `incremental` 创建时（含 dry-run）清空 `packages`。仅 `incremental` 允许 Build Controller 在 Pending 阶段通过主资源 Update 幂等写入同格式种子或空数组，仓库范围来自当前 Snapshot。进入 Prepared 后冻结；普通用户不能修改。
- 创建 `full`、`incremental` 或 `specified` Build 时，按 Project + Arch 执行下节的 ES 目标占用协议。single 不参与占用。跨实例互斥由 ES 占用文档保证；最新一条非 single Build 查询仅作为历史数据门禁，不作为互斥依据。
- 创建 `incremental` 或 `specified` Build 时，同一 Project + Arch 必须已有 `status.phase=Success && status.stage=publish` 的 full Build；没有则返回 `412 FullBuildRequired`，错误信息为 `No complete full build exists yet for this project and target`。占用文档只表示当前进行中的构建，不能作为已完成全量构建的依据。
- Runner 的 `instanceID` 创建时必须是规范小写 UUID v4，创建后不可变；类型必须为 `ct`、`vm` 或 `hw`，`arch` 必填，type/arch labels 必须分别与 spec 字段一致。etcd generic store 负责校验 `resourceVersion` 并返回更新冲突。
- Runner 创建和普通更新统一校验 `spec.taints`：key 使用 Kubernetes qualified name 格式（可选 DNS 前缀，名称非空且最多 63 字符），value 使用 label value 格式（可为空，最多 63 字符）；effect 只能是 NoSchedule、PreferNoSchedule、NoExecute。key/effect 组合不得重复，即使 value 不同；同一 key 使用不同 effect 允许。非法内容返回 `422 Invalid`，格式错误定位 `spec.taints[i].key/value/effect`，重复定位后出现的 `spec.taints[i]`。空污点数组允许。Gateway 保留 Runner 自身操作范围、首次创建可声明污点和更新时不得修改污点的权限校验；Ops/Admin 更新也须通过 apiserver 数据校验。
- User 名称必须满足 DNS1123 label；`spec.email` 必须是合法邮箱格式。`spec.scopes` 只允许且必须恰好包含 `ebs:user`、`ebs:ops` 或 `ebs:admin` 中的一项，不得组合或重复；单独的 `ebs:ops` 即表示运维人员。Runner 由 Token 的 `type` 区分，不是 User scope。User 的 `metadata.name` 是全局唯一的稳定用户标识，与用户 JWT 的 `sub` 一致。User labels 是普通扩展元数据，不参与身份和资源权限判定。
- Runner 删除仅允许 `status.phase=Offline` 或 `Evicted`，Online、空值及其他状态返回 `409 Conflict`。校验接入存储删除回调，依据实际删除时的对象状态执行，并保留调用方删除校验及 UID/resourceVersion 前置条件。单对象删除、DeleteCollection 的逐项删除和 dry-run 均适用；批量删除不是原子操作，遇到拒绝时其他对象可能已删除。本规则只检查 Runner 状态，不检查关联 Job，也不停止 Runner 进程或清理其本地文件。
- MachineAccount 名称必须满足 DNS1123 label；`tokenTTLSeconds` 只能为 300～86400。

User 角色统一由 `spec.scopes` 表达，不使用 `spec.admin`。存量对象的数据修正由运维显式执行，不能依赖创建默认值或 storage strategy 隐式迁移。

#### 多源码状态与任务校验

共享字段见[数据模型](data-models.md#多源码快照与任务计划)，清单格式与限制见 [Script 契约](data-models~script.md#8-多源码清单与脚本消费)。apiserver 校验持久化计划及其不可变性；Runner 的本地访问地址转换不回写 Job。

API Server 校验清单/状态字段、来源集合和输出边界；整包就绪由 SourcesReady() 方法根据主包、非 nil 清单、完整关联来源 commit/cloneURL 及错误状态推导，不保存独立标记。已确认的主包 commit、规范化清单、各来源 commit 不可改写；完成后的源码计划不可变。Controller 负责仓库文件的读取、清单语义和解析结果，不能让 API Server 发起外部 Git 请求。

关联来源可配置 refFrom、commitID 或完整 ref；三者均省略时由 Controller 从 Snapshot 主包继承分支；refFrom 与二者互斥，同时填写时 commitID 优先且两者均须格式合法。清单指定 commitID 时状态结果必须与其相同，仅指定 ref 时允许写入解析出的完整 commit；已固化结果不可改写。refFrom 校验来源存在、依赖无环和 manifestSource 名称；refValue 只能属于 refFrom 来源，读取前须固定依赖提交，写入后不可改写；若值为完整 SHA，目标提交必须与之相同。Snapshot 创建时清空调用方 status；普通更新禁止修改 spec，状态更新验证来源归属、完整性和分阶段不可变性。主包固定后发生关联源失败允许保留主包 commit 与 error；Active 中的包结果必须完整就绪或不可重试失败。

Job 创建/更新时，`spec.payload` 中的 `source_plan` 使用公共 `SourcePlan` 类型，校验如下：

- 计划可缺省，不强制自定义 Job 启用多源码；以 `{` 开始的 payload 必须为合法 JSON 对象。携带计划时拒绝重复 JSON 字段、计划内未知字段、错误字段类型及非规范的 `source_plan` 大小写拼写；显式 null 计划非法。
- `version` 仅为 1；`manifest_present` 必须显式为布尔值。sources 必须包含唯一 main，以及最多 16 个唯一命名的关联源；每项必须有安全 origin_url、`git-server:///git/...` 逻辑 clone_url 和完整 40 位小写 commit_id，不接受执行时 ref。manifest_present=false 时只能包含 main，且不能有 exports。
- 导出复用清单的目录/归档互斥、来源引用、路径边界、输出冲突和数量限制；压缩格式仅由 archive.path 后缀确定。payload 顶层 origin_url、clone_url、commit_id 必须与 main 一致。
- 创建后禁止增加、删除或修改 source_plan。JSON 对象键顺序、空白和计划之外的字段修改不影响计划比较；来源和导出数组顺序属于固定计划。`/status` 仍由存储策略保留原 spec，不能改写计划。

Project 和 BuildInfo 创建、普通更新时，apiserver 对 `spec.buildPayload` 顶层字段执行以下校验：

- 禁止声明 `source_plan`，包括 null 和大小写变体。
- `timeout_seconds` 可省略；显式配置时必须为正整数，单位为秒。非法值返回 `422 Invalid`，错误字段为 `spec.buildPayload.timeout_seconds`。
- `skip_check` 可省略或设为空列表，否则必须是非空 Spec 名称组成的字符串列表，或仅含通配符的 `["*"]`。名称不能包含空白、路径分隔符或 `*`。布尔值等非法配置返回 `422 Invalid`，错误字段为 `spec.buildPayload.skip_check` 或具体元素 `spec.buildPayload.skip_check[i]`。

YAML 解析失败或顶层不是 map 时，仍由 BuildInfo Controller 处理。

错误返回 Invalid/Forbidden 字段错误，不回显 payload、URL 或凭据。准入只验证输入结构和自洽性，不查询 Git 或读取 Snapshot 来证明提交真实存在；来源解析及固定由 Controller 保证，实际检出由 rpmbuild 脚本核验。Job payload 仍为字符串，不新增可检索 mapping 字段。

测试覆盖创建、更新、commitID/ref 输入组合及格式、指定提交与状态结果一致性、不可变字段、来源集合和路径冲突、就绪推导与错误/完整提交的约束；同步生成 DeepCopy/OpenAPI，核对 mapping 及最小字段查询包含新增字段。

#### 门禁用途准入

- Project 创建、普通更新时，`ebs.io/member-user.<username>` 的用户名须符合 DNS1123 label，值仅允许 `owner` 或 `builder`，且至少保留一名 owner，否则返回 422。有效性校验见[用户工程数量配额](#user-project-quota)。
- Project 创建、更新时校验 `metadata.labels["ebs.io/build-purpose"]`：可缺省，存在时只能为 `gating`。身份权限由 Gateway 校验。
- Build 创建（含 dry-run）复用目标及包范围校验中的 Project 查询，将 Project 用途写入 Build 标签；普通工程移除调用方提供的用途标签，不增加额外查询。
- Build 普通更新禁止增删或修改用途标签；`/status` 保留旧 metadata。Project 后续调整仅影响新 Build，所有构建类型执行同一规则。

### 非 single Build 的 ES 目标占用

apiserver 使用 ES 内部目标占用文档实现跨实例互斥，不依赖进程内锁或 etcd。Build Controller 更新 Build 状态，并在 incremental 的 Pending 阶段固化 `spec.packages`；不读写占用索引。占用编排和恢复位于 `pkg/registry/ebs/build/claims.go`，底层复用 `pkg/storage/es` 的 create-only、实时 GET、CAS 与 PIT 扫描能力。

创建准入中的最新非 single Build 查询保留创建时间排序、`Limit=1`，只返回 `data.metadata.name` 和 `data.status.phase`。成功 full Build 的存在性检查使用内部 `ESStore.Exists`，复用 List 的 Project、labelSelector 和 fieldSelector 转换；发送单次普通 `_search`，设置 `size=1`、`_source=false`、`track_total_hits=false`，不创建 PIT、不排序、不解码 Build 对象。根据 hits 是否为空判断存在性；查询超时、分片失败或响应不完整按错误返回，不当作不存在。这些优化不改变准入条件、Mapping 或对外 API。

#### 范围与存储

- 目标键为 Project 名、`spec.arch` 二元组；不同目标可并行，同一目标最多有一个通过本协议创建的非终态 full/incremental/specified Build。single 创建和完成均不影响占用。
- 内部 alias 为 `ebs-build-target-claims`，初始物理索引为 `ebs-build-target-claims-v1`，只允许一个写索引，不暴露为公共 EBS 资源。所有实例必须访问同一索引及一致的 routing；禁止在在线创建期间无协调地切换占用索引，否则同 ID 可能在两个物理索引同时存在。
- 文档 ID 为二元组 UTF-8 JSON 数组紧凑编码后的 SHA-256 小写十六进制串；不使用有歧义的字符串拼接。读取后核对原始二元组，不一致时拒绝并告警。
- Mapping 使用 `dynamic: strict`；身份与 state 为 keyword，时间为 date。不保存 Project 凭据或完整 Build spec。

内部记录字段：

| 字段 | 含义 |
| --- | --- |
| `project` / `arch` | 目标原始二元组 |
| `claimID` | 本次抢占的随机 UUID，用于区分同一目标的不同占用 |
| `buildName` | UUID 形式且不复用的 Build 名称，作为占用归属标识 |
| `state` | `Reserved`、`Creating`、`Bound`、`Releasing` |
| `createdAt` / `updatedAt` | UTC 观测时间，只用于诊断与扫描，不能作为抢占期限 |
| `releaseReason` | Releasing 时记录 `CreateNotSent`、`CreateRejected`、`Terminal` 或 `Deleted` |

不设 TTL，不因心跳、请求超时或占用年龄直接释放。占用文档更新和删除全部携带当前 `_seq_no`、`_primary_term`；每次先核对 claimID 与 Build 身份。版本冲突后重新 GET，不把旧决定套到新版本上。

#### 创建协议

1. 执行认证授权、默认值、字段和 Project 包名校验及 admission；确定 Build name。相同 Build 名称已存在时维持标准 `409 AlreadyExists`，不得当作本次请求成功或转换为更新。后续持久化不得重新生成 UID 或改变目标。
2. 按确定 ID 使用 `_create` 抢占 Reserved 文档。存在其他占用时返回 `409 Conflict`，附带占用 Build 名称；读取失败返回临时错误，禁止绕过。
3. 抢占成功后执行历史门禁：按 Project + Arch 查询创建时间降序最新一条非 single Build（`ebs.io/build-type!=single`，`limit=1`，不按 phase 过滤）。不存在或已为 Success/Failed/Aborted 时继续；否则拒绝创建并释放本次 Reserved 占用。空/未知 phase 视为非终态，查询失败也不创建。仅查最新一条，不承诺排除更早的历史非终态对象。
4. 对 incremental/specified 另查同目标下至少一条 `ebs.io/build-type=full` 且 `status.phase=Success && status.stage=publish` 的 Build（`limit=1`）。查询为空返回 `412 FullBuildRequired` 并释放 Reserved；查询失败返回原错误，不得当作没有历史记录。full 不需要此门禁。
5. CAS 将 Reserved 改为 Creating。只有成功完成这次状态迁移的请求能够发送一次 Build create-only 写入；其他实例和恢复任务不得替它重新发送创建。ES 客户端也不得自动重试这笔写请求。
6. Build 创建确认成功后，CAS 将占用改为 Bound，再返回正常创建结果。若记录 Bound 失败但 Build 已确认成功，仍返回已创建 Build，记录错误并交由恢复任务补齐；Creating 仍阻塞其他创建。

Reserved 与 Creating 是写入分界：请求尚在 Reserved 时不可能发送 Build 创建。恢复任务可以 CAS 将 Reserved 改为 Releasing 后删除；原请求随后 CAS Creating 必然失败，必须结束且不发送 Build 写入。扫描提前取消一个仍存活的 Reserved 请求属于可重试竞争，不影响互斥。

dry-run 只检查现有占用和历史门禁，不创建占用、不写 Build，也不预留后续执行资格；返回成功不保证真实提交仍可通过。由无 dry-run 的真实 POST 执行原子抢占。

#### 写入结果与返回

| 操作与结果 | 处理 |
| --- | --- |
| 占用 `_create` 结果未知 | 按固定 ID 实时 GET；claimID 一致才继续，其他 claimID 返回 Conflict。不存在或读取失败时返回临时错误，不创建 Build；可能迟到的 Reserved 记录由扫描安全清理 |
| Reserved → Creating CAS 结果未知 | 本请求不得发送 Build 创建，即使 GET 看到 Creating 也不再接续发送；保留占用等待人工确认，避免与恢复流程形成第二个发送者 |
| Build 写入确定未发送 | CAS 到 Releasing/CreateNotSent 后删除；保留原始请求错误 |
| Build 写入明确被拒绝且未持久化 | CAS 到 Releasing/CreateRejected 后删除；保留原始请求错误。仅客户端能证明未提交时使用此分类，ES 超时/5xx 不默认视为未写入 |
| Build 写入结果未知 | 实时 GET 固定 Build ID；同名称、同 Project、同目标则确认持久化并补 Bound；不存在或读取失败则保持 Creating、返回临时错误，不重放 POST、不释放 |
| Bound CAS 或占用删除结果未知 | GET 占用确认；已达目标或删除后不存在则完成，属于其他 claimID 时结束旧清理，仍为自己的记录则按最新版本继续对应恢复流程 |

进程可能在标记 Creating 后、真正发送前崩溃，这与“请求已发送但尚未可见”无法通过一次 GET 区分。因此 Creating + Build NotFound 不自动解除：持续确认并告警。人工释放前必须隔离原发送实例并排除 ES 仍在处理的迟到创建；仅关闭进程或等待固定时间不构成该证明。无法证明时保持阻塞。此方案优先保证互斥，不承诺所有崩溃窗口自动恢复可用。

#### 终态与删除释放

占用释放由 apiserver 完成，覆盖 `/status`、`/abort`、DELETE 与 DeleteCollection 的逐项删除路径：

- Build 成功持久化终态后，实时 GET 核实同名称、同 Project、同目标且 phase 为 Success/Failed/Aborted，将自己的占用 CAS 为 Releasing/Terminal 后删除。若占用还在 Creating 但同名称、同 Project、同目标 Build 已存在，可先确认 Bound。不得在 Build 写入成功前释放。
- Build DELETE 先完成权限、UID/resourceVersion 前置条件和删除校验。实际删除成功后，使用被删对象的名称、Project 和目标核实占用归属，CAS 为 Releasing/Deleted 后删除。仅设置 deletionTimestamp、finalizer 尚未完成时不得释放。
- 对 Bound 记录实时 GET Build 返回 NotFound，也可 CAS 到 Releasing/Deleted 后删除：Bound 已证明该次唯一创建写入曾完成，且协议禁止重发该创建。Creating + NotFound 不适用此规则。名称、Project 或目标不匹配属于身份异常，保留占用并告警，不更新或删除替代对象。
- Build 状态/删除已成功，但释放失败时，不把成功的业务操作改报失败；输出结构化错误，由扫描补偿。占用漏释放只会暂时阻止新构建，不会放行两个构建。
- Releasing 记录由任意实例按版本条件删除；旧清理遇到新 claimID 时立即停止。

为使终态释放安全，必须同步增加 Build 终态不可回退校验：旧 phase 已终态时，`/status` 只允许保留原 phase，不得改回非终态或另一终态；可继续完善其他允许的 status 字段。仅有 resourceVersion 校验不足以防止读取最新对象后的主动回退。Build 名称为 UUID 形式且不复用是本协议前提，删除后不得重建同名 Build。调用方保证名称不复用，apiserver 不保存历史名称使用记录，也不校验已删除对象的历史名称。


此互斥限定 Build 对象生命周期：Aborted 或删除不代表对应 Job/Runner 已停止执行；停止旧任务、避免旧任务继续发布由各业务控制器负责，不由占用释放协议保证。

#### 多实例恢复与上线

- apiserver 启动 ES 索引就绪后运行恢复扫描，默认每 30s 一轮、分页 100 条，使用服务生命周期 context 和现有 ES 请求超时；停止时取消扫描，不派生脱离生命周期的后台任务。
- 各实例均可扫描，无需 leader。搜索结果只作为候选，处理前按 ID 实时 GET 取得最新状态与版本；CAS 冲突结束本条，下一轮重试。搜索 refresh 延迟只延后清理，不用于授权创建。
- Reserved：CAS 到 Releasing/CreateNotSent 并删除。Creating：GET 同名称、同 Project、同目标 Build，存在则补 Bound 后继续判断，NotFound 则保留并告警。Bound：非终态保留、终态释放、NotFound 按删除规则释放。Releasing：条件删除。任意读取错误不释放；每条失败不阻断本页其他记录。
- 新请求看到占用统一返回 Conflict，不在请求内无限等待恢复。日志包含目标、claimID、Build name、state、操作和结果，避免记录 spec；指标记录抢占冲突、恢复错误、Creating 未确认数量与持续时间，目标和 Build 名称不作为指标 label。
- 上线需暂停创建，停用所有旧版实例，按目标检查并处理已有非终态 Build，为需继续运行的非 single 构建建立 Bound 占用，然后启用新版本。历史门禁本身不能处理多个存量非终态对象；禁止新旧协议混跑，也禁止绕过 apiserver 直接写 Build。
- 备份恢复必须同时考虑 Build 和占用；恢复后在重新开放创建前执行一致性检查，不能只清空占用索引来解除阻塞。

#### 实现边界与验证

- `pkg/storage/es` 提供内部索引 mapping、alias 校验及 create-only、实时 GET、CAS 更新/删除、分页扫描；`claims.go` 封装占用记录与原始 ES 版本，与公共 EBS 资源隔离。
- Build 创建编排统一封装在 build storage，拆开本地校验与最终持久化，避免校验/admission 被重复执行；本地目标锁可移除，或仅作为减少竞争的优化，不参与正确性证明。
- 终态与删除释放使用持久化成功后的回调，不能复用“删除前必须成功”的清理 hook；扫描器由 server 生命周期管理。Build Controller 不新增 ES 权限或释放调用。
- 测试至少覆盖：两个 apiserver 同目标同时创建仅一方成功、不同目标并行、single 绕过、缺失 buildType 拒绝、dry-run 无写入、历史门禁拒绝、各步骤崩溃与 Unknown、迟到写入不误释放、Reserved 清理与 Creating CAS 竞争、终态不可回退、删除前置条件失败不释放、释放 CAS 防误删、多实例重复扫描和重启恢复。

### Job 主动中止

#### 接口与状态转换

```http
POST /apis/ebs/v1/projects/{project}/jobs/{name}/abort
Content-Type: application/json

{"uid":"<Job metadata.uid>","reason":"人工停止本次任务"}
```

- 请求体只接受 `uid`（必填、非空）和 `reason`（可选，最多 1024 个 Unicode 字符）。格式错误返回 400，字段校验错误返回 Kubernetes Status 422。用户中止权限由 Gateway 校验；apiserver 校验 Job UID 和当前状态并执行状态更新，本接口不记录操作者身份。
- 返回 200 和当前完整 Job。Pending/Running 原子改为 Aborted，`endTime` 使用服务端当前时间，`message` 使用 reason（空时为 `job aborted by user`）；保留 spec、metadata、runner、startTime、stage 及产物字段。不增加 Aborting phase。
- 已为 Aborted/Succeeded/Failed 时幂等返回当前对象，不改终态、message 或 endTime。未知/空 phase 返回 409，不推导状态。对象不存在返回 404；UID 不同返回 409，防止同名重建后误中止新对象。
- 使用 Job 所在 etcd 存储的原子更新/CAS，不使用无前提的 GET 后覆盖。每次冲突重读后重新核验 UID、phase，再决定返回终态或写 Aborted；有界重试仍冲突时返回 409。成功完成与中止并发时，先持久化的终态获胜；绑定先成功则中止保留绑定的 runner，反之绑定不得覆盖 Aborted。
- 请求超时属于结果未知：调用方 GET 同名 Job 并核验 UID，终态则展示实际结果；仍非终态可使用相同 UID 重试此幂等接口，不以超时宣告中止失败或成功。

#### 终态保护与写入方契约

- 本能力实施时补齐服务端 Job 终态保护：旧 phase 为 Succeeded/Failed/Aborted 时，禁止任何 status 变化，语义等价的重复写入允许；拒绝返回 422。该限制覆盖 `/status` 的 PUT/PATCH，不允许通过普通 PUT/PATCH 绕过（普通更新保留旧 status）。不扩展为完整的非终态迁移矩阵。
- Scheduler、Runner、Job Controller 写 status 必须携带读取对象的 resourceVersion；缺少前提不得执行无条件更新。Conflict 后 GET 最新对象并重新判断，不只换 resourceVersion 重放旧 status；若最新对象已终态，停止状态推进。
- `/abort` 是 apiserver 自有的原子状态操作，不要求前端先取最新 resourceVersion；UID 前提不可省略。普通 Job 写接口不能替代 `/abort` 绕过 gateway 的授权。
- Aborted 与 endTime 表示逻辑中止，不是进程已停止的证明。Runner 通过既有 Watch 异步停止执行，见 [Runner 主动中止](runner.md#87-job-主动中止)。Runner 离线时可能继续执行；本接口不承诺物理停止时限，不负责级联中止父 Build、BuildInfo 或其它 Job。

<a id="验证要求-1"></a>

#### Job 中止验证要求

- Pending/Running 中止、重复中止、已有三种终态不变、404、UID 不匹配、非法请求和原因长度边界。
- 中止与绑定、Runner 完成、Job Controller 写 Failed 并发；终态第一写入获胜，PUT/PATCH 均不能覆盖终态。
- 中止响应丢失后的 GET 确认和同 UID 重试；返回对象保留 runner，使已分配 Job 的 Watch 能感知 Aborted。

### Build 删除 finalizer

删除入口由 apiserver 校验当前存储的 Build 状态：仅允许终态，拒绝 `Pending`、`Prepared`、`Processing`；`phase=Success && stage=publish` 仅允许删除同 Project、同架构的最新已发布构建。单包或未开启发布构建的 `Success/build`、`Failed`、`Aborted` 可删除。非终态须先调用 `/abort` 并确认 Build 已终态，再发起删除；Build 终态不代表 Job 已停止，子任务仍由清理流程收敛。

单个 DELETE、DeleteCollection 的逐对象删除及 dry-run 共用该校验；拒绝返回 `409 Conflict`，不写 deletionTimestamp、不触发派生资源清理。批量删除不是原子操作，遇到拒绝时停止，之前已受理的对象不回滚。校验与删除标记使用同一次 GET 的对象及 ES 版本 CAS，状态并发变化时返回冲突，调用方重新读取后决策。删除资格与权限分离，Gateway 不重复实现状态门卫。

所有构建（含 single）的创建，以及非 single 构建的删除，共用 Project/Arch 准入占用；创建持有至写入确认；非 single 删除在发布入口安全脱离后可提前释放，剩余物理清理继续。占用通过 ES create-only/CAS 协调多个 apiserver，重启后扫描恢复；dry-run 仅读取。非 single 删除校验分页检查同目标其它未删除 Build：非终态或 baseBuildRef 引用待删除构建时返回 409；删除中的 Build 不参与最新发布版及依赖判断，其尚未完成的入口切换由准入占用保护。终态的 stage 与 baseBuildRef 不可变。最新已发布构建删除后按冻结的 baseBuildRef 回滚；空引用撤销发布，最后一版也允许删除。

内部 `POST /apis/ebs/v1/projects/{project}/builds/{name}/release-admission` 接受 `uid`、`resourceVersion`。仅受信任 Controller 在 Artifact Manager 确认旧构建停止提交/激活且 current 已不再指向它后调用，Gateway 不开放该路由。API Server 校验 Build 身份、版本、终态和删除标记，确认 ES 搜索不再把它视为未删除对象，再按 claimID/ES 版本释放本构建的 Deleting 占用。查询失败或删除标记尚未被搜索观察到时保留占用重试。占用不存在或已属于另一构建时幂等成功，不释放新拥有者的占用。释放 CAS 响应丢失时沿用 Releasing 扫描恢复，无需新增回滚完成标记。

基线选择、成功 full 基线存在性检查及最新非 single 准入查询均在查询阶段添加 `metadata.deletionTimestamp=null`，先过滤再取最新记录，避免删除中的新版遮蔽更早有效基线。

single 不参与发布基线选择，终态 single 删除不读取或创建目标准入占用，不因同目标其它构建正在创建、运行或删除而拒绝，也不在清理期间阻止新构建创建。无需查询其他构建或检查基线引用；自身终态、UID/resourceVersion、dry-run、finalizer 和子任务排空保护保持不变。单包创建仍经过准入占用，在发布入口脱离确认后可以与旧构建清理并行。已标记删除的请求重试不重新申请占用，也不触碰新构建的占用。

删除拒绝保留 HTTP 409/Conflict，通过标准 Status.details.causes[].reason 返回稳定原因：BuildNotLatestPublished（非最新发布）、BuildDependency（仍被引用）、BuildTargetBusy（目标占用）。message 保留涉及的构建名；UID/resourceVersion 冲突仍使用通用 Conflict。

先升级 Artifact Manager，再升级全部 API Server 实例，最后升级 Controller Manager。新 Controller 依赖 `release-admission`，旧 Artifact Manager 会在新版本发布后拒绝旧构建的回滚重试。

升级前已进入删除流程的 Build 若已标记 RpmRepo `CleanupReady=True` 或 RpmRepo 已不存在，将跳过提前释放步骤。清理完成、Build 物理删除时会释放其仍持有的准入占用。若释放回调失败，API Server 会通过扫描恢复。

Build 创建时由服务端加入 `ebs.io/build-cleanup` finalizer，保留调用方其它合法 finalizer；DELETE 和 DeleteCollection 的逐对象删除只设置 deletionTimestamp，含该 finalizer 时不物理删除。重复删除不改变原构建结果；带删除标记的成功响应表示受理，不表示派生资源已清理。

Controller Manager 通过带 resourceVersion 的 Build 主资源更新移除自身 finalizer，保留 spec/status 与其它 metadata；普通更新仍禁止修改 status。删除中禁止更改 spec、清除 deletionTimestamp 或新增 finalizer。最后一个 finalizer 被移除时走实际删除及占用释放回调；仅标记删除不能释放非终态 Build 的目标占用。已终态 Build 的运行占用此前按终态规则释放；非 single 删除另持有持久化准入占用，发布入口脱离确认后提前释放；物理删除仍兜底释放自己的占用。Gateway 不开放 Build PUT/PATCH，所以用户不能借该入口绕过清理。

完整清理流程由 [Build Controller 5.7](controller-manager~build-controller.md#77-build-删除与派生-api-资源清理) 定义：服务端不在 DELETE 请求中同步遍历子对象，也不调用 Artifact Manager。没有通用 ownerReferences 垃圾回收能力，不把 propagationPolicy 解释为已实现的级联承诺。

BuildInfo 创建时同样加入 `ebs.io/buildinfo-cleanup`。BuildInfo Controller 持有该 finalizer，清理所属 Job、OldJob、BuildGraph 后通过主资源 Update 移除；DELETE 不改变业务终态。单独删除 BuildInfo 不删除父 Build；删除期间由 Controller 停止该对象的派发与图生产。

派生资源生产与清理由 Controller 协调：

- Controller 读取父对象状态，观察到删除标记后停止创建子资源和启动新的仓库操作；apiserver 不在通用子资源创建路径重复读取父 Build/BuildInfo。
- BuildGraph 保留原有 BuildInfo owner UID 和删除状态校验，用于确认资源归属。
- RpmRepo 的生产排空通过不可撤销的 `CleanupReady=True` Condition 确认，校验规则见 [RpmRepo 删除 finalizer](#rpmrepo-删除-finalizer)。
- 停止生产、等待已有仓库操作以及重复扫描由 Controller 完成，边界见 [Build Controller 7.7](controller-manager~build-controller.md#77-build-删除与派生-api-资源清理)。
- Job 新 retain 意图检查父 Build，已有迁移及 delete 归档不受阻断；归档仍使用下文的源 finalizer 和 OldJob 删除标记恢复。

Build/BuildInfo/RpmRepo 的初始 mapping 包含 `data.metadata.deletionTimestamp`，支持删除轮询的 `metadata.deletionTimestamp!=null`。BuildGraph 清理不等待 Job；Job/OldJob 清理前须观察到 RpmRepo 的 `CleanupReady=True` Condition 确认，不能仅根据检查点暂时为空推断生产已经停止。

关键验证覆盖 phase/stage 删除资格、单个/批量删除及 dry-run 的一致性、删除与状态更新的 CAS 竞争，以及最后一个 finalizer 移除后的物理删除与占用释放。端到端故障注入见 [Build Controller 删除协议验收](controller-manager~build-controller.md#143-删除协议验收)。接受极端故障下迟到创建导致子资源残留，不承诺跨存储原子删除。

### RpmRepo 删除 finalizer

RpmRepo 创建时加入 `ebs.io/rpmrepo-cleanup`；DELETE 只设置删除标记。主资源更新仅在旧对象已删除中、`CleanupReady=True` 且两个 transition 均为空时允许移除此 finalizer，`/status` 保留 finalizer。

`CleanupReady` 仅允许 `True/reason=OperationsDrained`，写入时 repository/release transition 必须均为空；确认后不得删除、改为非 True 或登记新 transition，condition type 不允许重复。初始 mapping 为 `data.metadata.deletionTimestamp` 建立 date 索引，支持删除轮询。

apiserver 不直接连接 Artifact Manager。RpmRepo Controller 负责排空、确认本构建仓库文件清理完成并移除 finalizer，执行流程见 [RpmRepo Controller 删除协议](controller-manager~rpmrepo-controller.md#删除收敛与父资源协作)。

<a id="job-删除与归档-finalizer"></a>
<a id="历史-job-归档ebs-oldjobs"></a>

### Job 归档与删除（ebs-oldjobs）

apiserver 负责 API 生命周期与归档存储，不调用 Artifact Manager；Job Controller 负责数据清理和 finalizer 推进。上层业务保证停止上传、输入使用者及归档写入排空；没有 Runner 停止确认协议，Job 终态不是停止上传的证明。

所有源 Job 删除先归档为 OldJob，再删除源对象；归档只迁移 API 数据，不复制日志、RPM 或 Manifest。retain 保留 OldJob，delete 继续经 OldJob 清理制品并删除归档。ES 不可用时保留源 Job，不降级为直接清理文件。

| Finalizer | 所属对象 | 移除前提 |
| --- | --- | --- |
| `ebs.io/job-archive` | 源 Job | 完整归档已确认；delete 意图已交给 OldJob |
| `ebs.io/job-cleanup` | OldJob | 源 Job 已消失、迁移完成且对应数据清理成功 |

创建时分别加入上述 finalizer，保留其它合法条目；默认 finalizer 不启动迁移，普通更新和 status 更新不得绕过生命周期约束。历史扫描只登记意图，`--job-history-action=delete|archive` 默认 delete；关闭 GC 或更改策略不撤销已有意图，也不自动清理已保留的 OldJob。

#### 接口与边界

| 方法与路径 | 用途 | 返回 |
| --- | --- | --- |
| `POST /apis/ebs/v1/projects/{project}/jobs/{name}/archive` | 登记保留意图或恢复已有删除/归档，设置源删除标记并幂等保存冻结快照 | `200 Job` 表示冻结快照已确认；源对象仍受 finalizer 保护 |
| `GET /apis/ebs/v1/projects/{project}/jobs/{name}/archive` | 内部查询持久化迁移结果，不依赖源 Job 仍存在 | `200` 返回迁移身份与阶段；没有记录返回 404 |
| `GET /apis/ebs/v1/projects/{project}/oldjobs/{name}` | 实时读取归档 | `200 Job` 或 `404 Status` |
| `GET /apis/ebs/v1/projects/{project}/oldjobs` | 工程内分页查询 | `200 JobList` |
| `GET /apis/ebs/v1/oldjobs` | 内部跨工程分页查询 | `200 JobList` |
| `DELETE /apis/ebs/v1/projects/{project}/oldjobs/{name}` | 发起普通删除 | `200 Job` 含删除标记；不存在返回 404，前置条件冲突返回 409 |
| `PUT /apis/ebs/v1/projects/{project}/oldjobs/{name}/finalizers` | 内部完成清理 | 返回最新 Job；最后一个 finalizer 移除时通过 ES CAS 物理删除文档 |

oldjobs 复用 Job/JobList，不新增 Go 类型或 GVK。discovery 声明 get/list/delete 及独立 finalizers 子资源，不开放普通创建更新、Watch、DeleteCollection、status 或 abort。Gateway 仍只开放 Project-scoped GET/LIST，不新增任何写入口；归档、finalizers 和全局 List 供内部组件使用。jobs 查询不自动合并 oldjobs。

实现职责：`pkg/registry/ebs/job` 编排源 Job 的冻结与迁移；`pkg/registry/ebs/oldjob` 管理归档快照、内容确认、OldJob 删除意图及 finalizer 规则，并提供受限的 REST 包装；`pkg/storage/esstore` 仅提供通用读取、分页、保留对象身份的 create-only 快照写入及 CAS 生命周期持久化。生命周期写入与普通更新共用 finalizer 完成后的物理删除逻辑，不将通用 Store 的全部写接口暴露给 OldJob。

#### 删除意图与 finalizer 更新

1. Job DELETE 接收标准 DeleteOptions，校验提供的 UID/resourceVersion，并在同一 etcd CAS 事务中核验 phase 为 Succeeded、Failed 或 Aborted。非终态（包括空值、未知状态）返回 409，保持对象不变；终态才记录 `action=delete` 并设置 deletionTimestamp，保留 archive finalizer、spec/status。DeleteCollection 逐项遵循同一限制，dry-run 也执行校验。重复删除幂等；成功受理不表示源对象或数据已经删除。
2. 上层调用方对非终态 Job 先调用 `/abort`，确认终态后再 DELETE。Job Controller 核验终态及非零 endTime 后推进归档，不在删除流程中调用 `/abort`；异常的非终态删除对象保留并报错。
3. delete 意图须先确认已持久化的 OldJob 收到删除标记，再移除源 archive finalizer；真正的数据清理等待源消失，防止重启丢失删除意图。
4. OldJob DELETE 仅设置 deletionTimestamp 并保留 cleanup finalizer。Job Controller 按 [数据清理流程](controller-manager~job-controller.md#64-oldjob-数据清理) 清理成功后移除 cleanup，最终物理删除遵循下节 CAS 规则。
5. 任一阶段失败或结果未知均保留对应对象和恢复记录，不通过超时强制移除 finalizer。dry-run 仅校验，不写意图、归档或数据面。

内部提供 Project-scoped PUT jobs/{name}/finalizers 与 PUT oldjobs/{name}/finalizers，请求体与 archive 相同，携带 preconditions.uid/resourceVersion，仅在删除中移除自身条目，保留业务字段、删除标记和其它 finalizer。源 Job 移除 archive 前，服务端检查持久化归档的 UID 和摘要与冻结快照一致；若当前 action=delete，还须确认同 UID OldJob 已删除中，不能用旧 retain 决策完成收尾。OldJob finalizer 移除还要求源迁移为 Transferred。普通归档收尾不再发送 Job DELETE，以免升级保留意图。

Gateway 不开放这些内部入口。组件细粒度授权仍待实现，当前 mTLS 身份识别不等于已经限制上述调用。

#### 工程保留周期校验

对 [`ebs.io/job-retention-period`](data-models.md#project-job-retention) 使用同一格式校验：值须匹配 `^[1-9][0-9]*[hd]对 [`ebs.io/job-retention-period`](data-models.md#project-job-retention) 使用同一格式校验：值须匹配 ，且能安全换算为 `time.Duration`（`1d` 等于 `24h`）。显式空值、`0d`、`-1d`、`1.5d`、`1d2h` 或溢出均返回 `422 Invalid`，指出对应的 metadata 键。缺省不填默认值。

- Project 创建及普通更新按现有工程写权限校验 **annotation**，允许移除；不从同名 label 读取策略。
- Job 创建只接受该键的 **label**，拒绝同名 annotation。创建后普通更新禁止增删或改变该标签，`/status` 保留原 metadata。校验不回读 Project，避免与新一轮配置竞争。
- OldJob 从冻结快照继承标签，纳入摘要及现有 ES 标签索引；不新增字段、mapping 或 ES TTL。到期判定归 [Job Controller](controller-manager~job-controller.md#job-retention)，不改变 DELETE 的准入条件。

#### 归档意图与快照

归档请求只接受两个必填前置条件，不接收客户端 Job 正文：

```json
{
  "preconditions": {
    "uid": "3ba54647-c46c-4361-93c3-d5874a4c4faa",
    "resourceVersion": "123456789"
  }
}
```

迁移状态分布在两个已有对象中，不另建协调资源：

- 源 Job 的服务端专有 annotation `ebs.io/job-archive-action` 保存 retain/delete。普通创建会清除该输入，普通更新不允许修改；/status 保留原 metadata。
- 意图与 deletionTimestamp 在同一次 etcd CAS 中更新；Job 处于删除中且达到终态时，业务内容冻结。源 Job 自身就是不可变业务快照，仅允许受控生命周期更新和其它 finalizer 的移除。删除入口要求终态，归档前在 CAS 内核验终态及非零 endTime。
- OldJob 使用公共 `Document`，完整 Job 存在 `data`，不额外保存归档记录。UID 从 Job metadata 读取，digest 按规范化后的业务内容动态计算；源消失后，action 由 OldJob 的 deletionTimestamp 推导（存在为 delete，否则为 retain）。OldJob 对外 resourceVersion 使用 ES 并发版本；源 resourceVersion 只用于 CAS，不作为快照标识。

| action | 登记入口 | OldJob 处理 |
| --- | --- | --- |
| retain | 历史 archive 策略首次调用 POST archive | 迁移后保留，直到收到 OldJob DELETE（含工程到期清理） |
| delete | 普通 Job DELETE、历史 delete 或 Build 删除 | 迁移后继续删除 OldJob |

首次 retain 要求源 Job 终态、endTime 非零、未删除，并检查 build-name 对应的父 Build 存在且未删除。已有 delete 意图的归档不检查父 Build 是否仍存在。已有意图恢复不受父对象删除阻断。

DELETE 可将 retain 单向升级为 delete，不能反向降级。升级与源 finalizer 收尾竞争同一源版本：DELETE 先成功，旧 retain 收尾发生冲突；源对象先消失，DELETE 返回 404，调用方可显式删除 OldJob。

冻结快照保留身份、creationTimestamp、generation、labels、业务 annotations、ownerReferences、spec/status。OldJob 清除源 resourceVersion、删除时间、managedFields、迁移 annotation 和所有源 finalizer，重新初始化 cleanup finalizer；其它 finalizer 的拥有者仍在源对象上完成收尾。快照摘要不包含可变的生命周期 metadata，因此意图升级或移除其它 finalizer 不改变冻结内容。

#### 归档提交与删除并发

每次归档只构建一次源 Job 的规范化快照，计算摘要后再为该快照设置 cleanup finalizer，以 create-only 方式写入 ES。写入成功或发生创建冲突后都实时 GET OldJob，只有 UID 和快照摘要一致才确认归档，不覆盖已有归档的删除标记或 finalizer。

delete 意图先条件 DELETE OldJob，再通过源 finalizers 接口收尾。每次收尾请求实时读取一次 OldJob，从同一份数据取得 UID、摘要和删除标记。在源 Job 的 CAS 内核对 UID 和摘要；若源当前意图为 delete，还须确认 OldJob 已有删除标记。物理删除源 Job 时再次核对 UID/resourceVersion。其它 finalizer 未完成时源对象继续保留。

源 finalizer 移除与物理删除是两次写入。若前者成功、后者失败，源 Job 会以空 finalizers 保留；Job Controller 重新读取最新 UID/resourceVersion 后调用同一 finalizers 接口，服务端仍校验归档及删除意图，再完成物理删除。此时归档阶段仍为 Stored，不能提前清理 OldJob 数据。

OldJob 最后一个 finalizer 移除时，ES 按当前 seq_no/primary_term 通过 CAS 物理删除整个文档，不保留删除凭据。上层业务须保证清理前所有归档写入及重试（包括已发出但尚未完成的请求）已结束，删除后不再发起归档；源 Job 不存在本身不能证明在途请求已排空。apiserver 不额外实现跨实例写入排空或阻止迟到重建的协议。源 Job 消失后，etcd 不保留完整归档副本。

内部 GET archive 返回 `{uid, action, digest, phase}`，不返回正文：

| phase | 含义 |
| --- | --- |
| Pending | 源意图已登记，尚未确认 ES 归档；不返回 digest |
| Stored | 同 UID、同快照摘要的 ES 归档已确认；源 Job 尚存在 |
| Transferred | 归档已确认，实时读取源 Job 返回 NotFound |

源存在时 action 以源对象为准，并重新计算源 Job 与 OldJob 的规范化摘要进行核对；源消失后 action 从 OldJob 的 deletionTimestamp 推导。GET 不触发归档写入，读取失败不报告迁移完成，身份或摘要不一致返回冲突。OldJob 与源 Job 都删除后，GET archive 返回 404，不再提供迁移确认。

| 场景 | 处理 |
| --- | --- |
| ES 写失败、结果未知或服务重启 | 保留冻结源；下轮读取迁移阶段，必要时对同一快照重试 create-only |
| ES 已保存、源删除失败 | 确认已有归档后重试 finalizer，不写入另一个快照 |
| OldJob 提前收到 DELETE | 可以标记删除，但清理与 finalizer 收尾都等待 Transferred |
| retain 被升级为 delete | 先将删除意图交给 OldJob，再释放源 finalizer |
| OldJob 已删除中 | 同一归档只确认，不覆盖删除状态 |
| OldJob 已最终删除 | GET OldJob 与 GET archive 返回 404；上层保证不会再有归档写入 |
| 权限、参数或接口契约错误 | 报错并保留恢复入口，修复后继续 |

写入遵循 UID/resourceVersion CAS。Unknown 后重新读取原对象和迁移状态，不用新 resourceVersion 重放旧决定。POST archive 的 200 表示不可变快照已持久化且内容核对通过，不表示源对象已经删除。

#### 文档、mapping 与查询

稳定 alias 为 ebs-oldjobs，初始索引为 ebs-oldjobs-v1，1 shard、1 replica，使用独立 oldJobIndexMapping。文档 ID 为 `{project}/{jobName}`，同一 Project 下 Job 名不复用；UID 仍须核验。

| ES 字段 | mapping / 语义 |
| --- | --- |
| apiVersion、kind、documentID、metadata.name、metadata.namespace | keyword |
| metadata.creationTimestamp、data.metadata.deletionTimestamp | date |
| metadata.labels | nested，key/value 为 keyword |
| data | object, dynamic: false；保存完整归档 Job |
| data.status.phase、data.status.stage、data.status.runner | keyword |
| data.status.startTime、data.status.endTime | date |

根 mapping 使用 dynamic: strict，业务正文保存在 data，不动态索引 payload、message 等字段。所有生命周期写入同步 metadata 投影和 data，使用 ES seq_no/primary_term CAS 及 refresh=wait_for。OldJob 的公开 resourceVersion 采用通用 ES 编码，不再保留源 etcd 版本作为公开版本。

GET 使用实时 ES 文档接口。GET/LIST 支持 includeFields/excludeFields，labelSelector 沿用公共规则；fieldSelector 保留 metadata.name、metadata.namespace、status.phase、status.stage、status.runner，并增加 `metadata.deletionTimestamp!=null` 筛选删除中的对象，其语义为字段存在且非空。Job 的 etcd List 同样提供该删除筛选；两种 Job 意图登记时均设置删除标记，生命周期轮询只需查询删除中的 Job/OldJob，不需要按默认 finalizer 扫描全部历史 Job。

List 按 creationTimestamp desc、documentID desc 排序，使用 PIT、limit/continue；token 绑定资源、Project、过滤与投影。拒绝 watch=true、resourceVersion 和 resourceVersionMatch，不将单对象 ES 版本解释为 Watch 游标。物理删除后的文档不再参与查询。

OldJob 不设置 TTL。DELETE 不判断父 Build 或保留期，只执行生命周期与并发控制；内部调用方使用最新 OldJob UID/resourceVersion。

<a id="验证要求-2"></a>

#### 归档与删除验证要求

通用校验见 [统一验证要求](#统一验证要求)。归档与删除专项验证如下：

| 场景 | 断言 |
| --- | --- |
| 意图登记或冻结事务失败 | 不发生部分提交、不写 ES，源 finalizer 保留 |
| retain/delete、Build 删除与源收尾竞争 | retain 只能升级为 delete；父对象缺失不阻断删除归档；删除意图不丢失、不形成等待环 |
| ES 成功、失败、响应丢失及多实例接管 | create-only 与 UID/摘要确认幂等；未知时保留源，不凭同名或 phase 确认 |
| 生命周期版本及 metadata 变化 | OldJob 使用 ES 版本；快照摘要不受生命周期字段影响，旧请求不覆盖删除标记 |
| 其它 finalizer 阻塞、OldJob 提前删除 | 不清空其它条目，数据清理等待 Transferred |
| 非终态删除或 ES 持续故障 | 非终态返回 409 且不写意图；ES 故障不跳过归档 |
| 意图登记、ES 写入、源 finalizer 移除及物理删除前后重启 | 从持久化阶段恢复；源 finalizer 已空仍可收尾；OldJob 接续删除，无保留策略漂移 |
| 迁移完成与最终清理 | 源消失后 etcd 不留完整副本；上层排空在途归档及重试后，OldJob 通过 CAS 物理删除 |
| 分页、投影及删除筛选 | 无漏页，删除中 Job/OldJob 可被发现；无 Watch 或历史全量常驻缓存 |

跨实例及未知写入必须以实际 etcd/ES 和可延迟落库的故障注入测试验证，不能以 Fake、进程内锁或取消 context 代替。

## 七、IAM 与内部安全边界

本章定义公开资源、内部认证和组件访问契约；职责分工见第一章。

### IAM API

启用 IAM 模块后注册集群级 User 和 MachineAccount 资源：

```text
GET    /apis/iam.ebs/v1/users
POST   /apis/iam.ebs/v1/users
GET    /apis/iam.ebs/v1/users/{name}
PUT    /apis/iam.ebs/v1/users/{name}
PATCH  /apis/iam.ebs/v1/users/{name}
DELETE /apis/iam.ebs/v1/users/{name}

GET    /apis/iam.ebs/v1/machineaccounts
GET    /apis/iam.ebs/v1/machineaccounts/{name}
PUT    /apis/iam.ebs/v1/machineaccounts/{name}
PATCH  /apis/iam.ebs/v1/machineaccounts/{name}
DELETE /apis/iam.ebs/v1/machineaccounts/{name}
```

MachineAccount 不开放公共 POST；对象与初始凭据通过内部注册接口原子创建。PUT/PATCH 可更新 `spec.tokenTTLSeconds`，service 类型还可更新 `spec.projects` 和 `spec.permissions`，类型不可修改。

User 对象保存账号资料、状态及工程数量配额：

```yaml
apiVersion: iam.ebs/v1
kind: User
metadata:
  name: alice
spec:
  enabled: true
  scopes:
    - ebs:ops
  displayName: Alice
  email: alice@example.com
  quota:
    projects: 20
```

<a id="user-project-quota"></a>

#### 用户工程数量配额

当前仅限制用户拥有的 Project 数量，配额存放在 `User.spec.quota`，不新增公共配额对象。
不限制 Build/Job 数量、CPU、内存、构建时长或制品容量，也不调整 Scheduler。

| 字段 | 类型 | 注册初始值 | 语义 |
|------|------|--------|------|
| `spec.quota.projects` | 可选 int32 | `20` | 用户同时拥有的工程数量上限；未设置不限制，`0` 禁止新增工程，负数和非整数非法 |

- 密码和 OAuth 注册显式写入 `projects: 20`，均不接受调用方自定义配额。普通 User 创建、读取、更新不会
  补齐缺失配额；`quota` 或 `projects` 缺失即不限制，不为存量数据提供默认值或自动迁移。
- User PUT/PATCH 可更新配额：删除配置解除限制，恢复 20 须显式写入，未涉及字段保持不变。
  Gateway 仅允许 Admin 登录 JWT 管理配额；apiserver 负责数值和版本校验。认证、改密、凭证管理及普通资料更新不得意外重置配额。
- 下调至当前拥有量以下可以成功，不删除已有工程；在数量降至新上限以下之前，拒绝新建工程或成为其他工程的 owner。
  已有工程的更新、构建和删除不受数量超限影响。Admin、Ops 和普通 User 使用相同计数规则，Admin 身份不隐含无限配额。

**计数与归属**

- 以 `ebs.io/member-user.<username>=owner` 跨所有工程类型计数。共同所有者各占一个名额，builder 不计入。Gateway 自动将创建者设为 owner，apiserver 不承担调用方授权。
- 降级或移除 owner 后，ES 查询可见时释放其名额；删除中的工程仍计入，直到实际删除。同名重建用户会继承仍保留的成员标签，账号回收前应先清理成员关系。

**创建与成员变更校验**

1. 创建、添加 owner 或将 builder 提升为 owner 时，逐一读取新增所有者的名称、UID、启用状态、删除标记和配额。不存在、已停用或正在删除时返回 422。已有 owner 不重复检查配额。
2. 对有配额的新增 owner，使用 ES `_count` 匹配同一个 nested label 的键和值，不加载工程正文。任一用户已达上限则拒绝整个请求。dry-run 执行同样校验，不预留名额。
3. 移除或降级 owner 时须保留至少一名有效 owner。停用或删除有效 User 时，按该用户的 owner 标签查询全部所属工程，只投影名称和标签；逐个确认还有其他已启用、未进入删除流程的 owner。任一工程不满足时返回 403（`LastProjectOwner`），查询异常或结果不完整时拒绝写入。
4. 同一 apiserver 进程通过读写锁协调工程与用户写入，覆盖校验至持久化。不同副本之间没有跨文档事务，运维应避免经多个副本并发移除、停用或删除同一工程的所有者。

这是软配额：接受多副本并发创建、ES 查询可见性延迟及配额并发调整导致的超额。
例如两个请求同时查到已有 19 个工程、上限为 20 时，两个请求都可能成功，最终达到 21 个。
超额工程不会自动删除；后续查询看到数量达到上限后拒绝新建，直到删除工程或提高配额。
删除后不需要释放名额或后台恢复，下一次创建直接重新计数。

初始 Mapping 增加 User 的 `data.spec.quota.projects` 整数类型。已部署环境的 Mapping、
User 配额和缺失 owner 由运维刷新；已有工程自然参与计数，无需额外初始化占用数据。
直接操作 ES 不属于受支持的日常配额写入路径。

**接口与错误**

不新增配额管理接口；复用 `PUT/PATCH /apis/iam.ebs/v1/users/{name}`，保留 resourceVersion 冲突检查。
创建工程或新增 owner 达到上限返回 Kubernetes Status：HTTP `403 Forbidden`、reason=`Forbidden`，
message 使用稳定前缀 `ProjectQuotaExceeded`，包含 owner、limit 和 used。配额超限和最后所有者保护分别通过 `details.causes[].reason` 返回 `ProjectQuotaExceeded` 和 `LastProjectOwner`。
这属于资源额度拒绝，不使用请求限流的 `429`。非法配额数值返回 `422 Invalid`，
JSON 类型或解码错误返回 400，版本冲突返回 `409 Conflict`；
User 或计数查询暂不可用返回 `503 ServiceUnavailable`，不提交变更。

**关键验证**：覆盖 owner/builder 计数差异、删除中工程计入、同名用户重建、并发创建允许超额，以及 User/计数查询失败时拒绝创建；确认查询只取必要字段且不写入 User。通用输入、默认值、版本和 dry-run 检查见 [统一验证要求](#统一验证要求)。

#### 机器账号

MachineAccount 保存账号用途、Token 有效期及 service 账号的授权配置。apiserver 校验并存储字段；Token 交换和请求授权见 [Gateway 机器账号认证](ebs-gateway.md#machine-token)。

```yaml
apiVersion: iam.ebs/v1
kind: MachineAccount
metadata:
  name: runner-site-a
spec:
  type: runner
  tokenTTLSeconds: 3600
```

`metadata.name` 是 client ID，满足 DNS1123 label 且全局唯一。`tokenTTLSeconds` 范围为 300～86400 秒，创建时省略默认为 3600 秒，Admin 可后续更新；客户端不能在交换请求中指定或扩大有效期。有效期变更仅影响之后签发的 Token，已签发 Token 的到期时间不变。

<a id="machineaccount-type"></a>

**MachineAccount 类型**

`spec.type` 区分账号用途：

```yaml
apiVersion: iam.ebs/v1
kind: MachineAccount
metadata:
  name: release-management
spec:
  type: service
  tokenTTLSeconds: 3600
  projects:
    - openeuler-24-03-lts-next
  permissions:
    - projects:update
```

| type | 用途 |
|------|------|
| `runner` | Runner 接入，通过统一机器账号交换入口取得 Runner Token |
| `service` | 自动化服务账号，统一用于软件包同步、门禁触发等服务，不按业务分别定义类型 |

- 类型使用固定枚举；创建时省略 type 默认 `runner`，显式空值和未知值拒绝。已存储的无 type 账号按 runner 读取和认证，GET 不触发回写。
- 类型在创建时确定且不可修改；可更新字段见 [IAM API](#iam-api)。
- 内部注册请求接收 `type`、`tokenTTLSeconds`、`projects` 和 `permissions`，写入对应 spec 字段；对象与凭据仍单文档原子创建。
- `projects` 是去重的工程范围列表，支持精确 Project 名称和特殊值 `*`。`*` 覆盖所有现有及未来工程，但不跳过操作权限校验；普通条目按 Project 名称规则校验，不支持 `demo-*` 等部分匹配。`*` 必须单独使用，不得与具名工程混用；重复条目仍拒绝。
  不要求注册时工程已存在；授权按名称绑定，同名工程重建后仍在范围内，写入仍须校验当轮 UID 和版本。
- `permissions` 仅支持 `projects:update`、`builds:create`、`builds:abort`，三个权限相互独立，无隐含继承；权限适用于 `projects` 内每个工程，不增加独立 RBAC 对象或逐工程权限映射。需要不同工程权限组合时使用不同账号。
- `projects:update` 授权更新完整 Project 主资源，不限制为软件包列表；仍遵守现有字段和并发版本校验。`builds:create` 授权创建 Build，`builds:abort` 授权调用已有 Build `/abort`，具体路由及检查顺序以 Gateway 设计为准。公开读取主动使用匿名请求，不增加读取权限，也不要求写权限依赖读取权限。
- service 账号任一授权列表为空时没有资源访问权限，但可以换取 Token；runner 账号禁止配置非空服务授权列表。
  未知权限、重复条目或字段类型错误均在占用账号名称、写入凭据前返回 400。
- 注册和更新仅由 Gateway 的 Admin 入口调用。更新沿用 `/apis/iam.ebs/v1/machineaccounts/{name}`，复用有效期及授权内容校验，保持类型、元数据及凭据不变；存储保留私有凭据字段。PUT 需携带当前 resourceVersion，PATCH 可携带 resourceVersion 或 JSON Patch test；版本冲突返回 409，不自动覆盖。Gateway 按名称实时核验账号，更新授权不需更换 Token，对后续请求生效，不中止已受理操作。同名 service 账号重建后，
  未过期的旧 Token 恢复有效，并按当前授权配置处理请求。
- 内部认证请求仍只接收 name、clientSecret，成功响应返回账号名称、有效 type 和有效期，不能由调用方声明或覆盖。
- MachineAccount 的严格 ES mapping 将 `data.spec.type`、`data.spec.projects`、`data.spec.permissions` 定义为 keyword；已有索引通过 [Mapping 升级](#mapping-升级) 补齐。缺失授权字段按空列表处理。

注册与资源更新复用字段校验，不静默过滤未知权限或重复条目。重点验证两类账号的字段隔离、`*` 不得与具名工程混用，以及有效期和授权更新不覆盖私有凭据；Gateway 的授权行为由其设计文档约束。

#### 内部注册与认证接口

IAM 模块还注册仅供 Gateway 使用的内部接口：

```text
POST /internal/iam/v1/users/register
PUT  /internal/iam/v1/users/{name}/password
POST /internal/iam/v1/users/authenticate
POST /internal/iam/v1/users/{name}/credentials
GET  /internal/iam/v1/users/{name}/credentials
DELETE /internal/iam/v1/users/{name}/credentials/{id}
POST /internal/iam/v1/machineaccounts/register
POST /internal/iam/v1/machineaccounts/authenticate
```

注册请求和成功响应：

```json
{
  "username": "alice",
  "password": "user supplied password",
  "displayName": "Alice",
  "email": "alice@example.com"
}
```

```json
{"username":"alice"}
```

注册接口以 201 返回成功结果，并提供“创建 User 和初始凭据”的单一原子语义。`username` 必须满足 DNS1123 label 约束且不超过 63 个字符，密码长度为 12 到 128 个字符，非空 email 必须合法；新 User 的 `spec.enabled` 固定为 `true`，用户名为 `admin` 时 `spec.scopes` 为 `["ebs:admin"]`，其他用户名为 `["ebs:user"]`。请求不能设置 metadata、labels、scopes、enabled 或其他权限相关字段。用户名已存在返回 409，非法请求返回 400。部署时应在开放匿名注册入口前由运维人员注册 `admin`，避免该名称被他人抢注。

apiserver 将 User 对象和 Argon2id 密码哈希通过一次 create-only 请求写入同一 ES 文档。创建成功后账号即可认证；名称已存在返回 409，不需要注册中状态或补偿流程。

MachineAccount 和初始 client secret 通过单一内部接口创建。请求为：

```json
{
  "name": "runner-site-a",
  "clientSecret": "base64url-encoded-random-secret",
  "type": "runner",
  "tokenTTLSeconds": 3600
}
```

接口以201返回`{"name":"runner-site-a"}`，不回显secret。`name`满足DNS1123 label；client secret由管理端使用密码学安全随机源生成，采用无`:`的base64url编码，原始熵不少于32字节且编码长度不超过256字符；`tokenTTLSeconds`范围为300～86400，省略时默认为3600。apiserver将MachineAccount对象和Argon2id凭据哈希通过一次create-only请求写入同一ES文档；名称已存在返回409，非法请求返回400。

注册 service 账号时，在注册请求中设置 `type=service`，并增加与 spec 同名的 `projects`、`permissions`。
普通资源读取只返回账号及授权配置，不返回凭据哈希；认证响应不复制授权列表。

机机认证请求为：

```json
{"name":"runner-site-a","clientSecret":"base64url-encoded-random-secret"}
```

认证成功返回账号名称、有效类型和 Token 有效期：

```json
{
  "authenticated": true,
  "name": "runner-site-a",
  "type": "runner",
  "tokenTTLSeconds": 3600
}
```

认证接口不签发 JWT。对象不存在、credential 不存在、secret 错误或账号锁定均返回相同的 401 响应；同一账号连续失败 5 次后锁定 15 分钟，成功后清零失败次数。Gateway 使用认证成功响应中的 `tokenTTLSeconds` 决定有效期，Runner 名称由交换请求提供并由 Gateway 独立校验；service 的主体名称来自凭据认证结果，不传递或比较账号 UID。

设置密码请求：

```json
{"password":"user supplied password"}
```

认证请求和成功响应：

```json
{"username":"alice","password":"user supplied password"}
```

```json
{"authenticated":true,"username":"alice"}
```

内部接口不加入 API discovery。OAuth 分支已校验经过认证的 Gateway 组件身份；密码和 MachineAccount 内部接口的细粒度组件授权仍待实现，部署时必须阻止外部直连 apiserver。请求体、密码、client secret及其哈希不得写入日志、审计事件或错误响应。

用户密码和 MachineAccount client secret 均使用 Argon2id 自描述哈希保存，随机 salt、算法版本和参数编码在哈希字符串中。固定参数为 `memory=19456 KiB`、`iterations=2`、`parallelism=1`。密码长度为 12 到 128 个字符；两类凭据分别维护失败次数，同一主体连续失败 5 次后锁定 15 分钟，成功认证后清零失败次数。认证失败返回统一结果，不区分主体不存在、凭据错误、未设置凭据或账号被锁定。

<a id="personal-access-credentials"></a>

### 个人访问凭证

apiserver 提供 User 个人访问凭证（PAT）的内部管理与认证，供 ebsctl 等客户端访问 Gateway。
不新增公共资源类型、MachineAccount 或 ES 索引，也不将凭证加入 `User.spec`。
Gateway 使用核验后的 User 身份授权，不将 PAT 交换为 JWT；前端及 ebsctl 的交互由各组件文档定义。

#### 私有存储与生命周期

在 `ebs-users` 文档已有的私有 `credential` 对象中增加 `personalCredentials` 数组：

```json
{
  "personalCredentials": [
    {
      "id": "<random-id>",
      "name": "开发机",
      "secretHash": "<sha256-hex>",
      "createdAt": "2026-11-28T00:00:00Z",
      "expiresAt": "2027-02-26T00:00:00Z"
    }
  ]
}
```

- 每个 User 最多 **5 个有效凭证**；有效指记录存在且 `now < expiresAt`。默认有效期 **365 天**，一天按
  24 小时计算。允许通过 `expiresInDays` 指定 1～730 的整数，不支持永久凭证或延长已有凭证。
  默认值及上限仅影响新建凭证，已有凭证继续按已保存的 `expiresAt` 到期，不自动延长。
  上限和默认值作为内部常量，不增加部署参数；仅省略字段时应用默认值，显式 null、0 或非整数均拒绝。
- 创建时间、到期时间和 ID 由 apiserver 生成；名称去除首尾空白后为 1～64 个 Unicode 字符，不允许控制字符。
  名称仅作用途说明，可以重复；撤销按 ID 精确定位。
- 列表只返回有效凭证的 `id/name/createdAt/expiresAt`，按创建时间和 ID 排序；不保存 `lastUsedAt`，认证只读。
  创建时在同一次条件写入中移除过期项，再检查额度和追加记录，不增加后台清理任务。
- 撤销直接移除记录，不增加 revoked 状态或墓碑。到期即失效，不依赖清理；轮换采用创建新凭证后撤销旧凭证，
  两者同时有效时都占额度。已满 5 个时先撤销一个。
- User 删除时凭证随文档删除，同名重建不继承旧凭证。禁用账号时所有 PAT 不可用；重新启用后未撤销且未过期的
  PAT 恢复可用。密码修改不自动撤销 PAT，也不覆盖凭证数组；PAT 操作保留密码、失败计数和外部身份。
- `credential` 已为 `enabled:false` 的对象，本方案无需新增 Mapping 字段。普通 User GET/List、字段投影和
  资源 OpenAPI 均不包含私有凭证。公共 User 更新必须保留私有字段，不能借 PUT/PATCH 写入 PAT。
  无密码的 OAuth User 可以只包含 `personalCredentials`；密码认证须显式检查密码哈希是否存在。

#### 格式与核验

```text
ebs_pat_v1.<base64url(username)>.<credentialID>.<secret>
```

用户名采用无填充 Base64URL；ID 为 16 字节安全随机数的十六进制表示，secret 为 32 字节安全随机数的
无填充 Base64URL 表示。解析须检查固定版本、段数、规范编码和长度，整体最长 512 字节。
定位信息不代表可信身份，不能只凭用户名或 ID 认证。

存储完整规范 PAT 的 SHA-256 摘要，并用恒定时间比较；不保存可还原的 secret 或明文 PAT。
该摘要方案仅用于服务端生成的高熵随机凭证，密码仍使用 Argon2id。凭证不使用 Gateway JWT 签名密钥，
不受 JWT 的 24 小时验证上限约束。创建成功且持久化确认后仅返回一次明文，后续无法查询或重新展示。

认证以用户名执行实时 GET，不通过 ES Search 查找。核验记录 ID、摘要、到期时间，以及同一文档内 User
存在、未删除、已启用、恰好具有一个合法角色。认证返回当前角色，不在 PAT 内固化权限。
PAT 失败不读写密码失败计数或锁定状态；密码临时锁定不影响 PAT，账号禁用影响所有认证方式。

#### 内部接口

以下接口及 `method=credential` 分支采用与 [OAuth 内部接口](#职责与接口) 相同的 Gateway 组件身份检查。Gateway 核验最终用户本人身份，apiserver 校验目标 User 和凭证内容，不信任客户端身份头。

| 方法与路径 | 输入 | 成功响应 |
| --- | --- | --- |
| `POST /internal/iam/v1/users/{name}/credentials` | `name`（凭证用途名称）、可选 `expiresInDays` | 201，凭证元数据和一次性 `token` |
| `GET /internal/iam/v1/users/{name}/credentials` | 无正文 | 200，`{"items":[...]}`，仅有效凭证元数据 |
| `DELETE /internal/iam/v1/users/{name}/credentials/{id}` | 无正文 | 204，目标凭证已不存在也返回成功 |
| `POST /internal/iam/v1/users/authenticate` | `{"method":"credential","token":"<PAT>"}` | 200，`authenticated/username/uid/scopes/credentialID/expiresAt` |

认证响应的 `scopes` 来自当前 User，且只有一个合法角色；其余认证方式的响应不变。
创建接口不能指定 ID、secret、时间戳、角色或工程权限。认证分支不接受 password、externalIdentity 或另传 username；
未知字段、混用字段、非法 JSON 和输入超限在访问存储前拒绝。注册接口不接受 `method=credential`。
沿用内部 IAM 正文大小限制，凭证管理和认证响应设置 `Cache-Control: no-store`。

| 场景 | HTTP / 错误码 |
| --- | --- |
| 输入结构、名称或有效期非法 | 400 `InvalidRequest` |
| PAT 格式或密钥错误、已过期/撤销、User 不存在/删除/禁用/角色非法 | 401 `InvalidCredential`，不区分具体原因 |
| 无内部认证身份 / 已认证但非 Gateway | 401 `Unauthorized` / 403 `Forbidden` |
| 管理接口目标 User 不存在 | 404 `UserNotFound` |
| 管理接口目标 User 不可用 | 403 `UserUnavailable` |
| 已有 5 个有效凭证 | 409 `CredentialLimitExceeded` |
| 条件写入冲突重试耗尽或 User 被同名替换 | 409 `CredentialConflict` |
| ES 不可用、响应异常或写入结果无法确认 | 503 `CredentialServiceUnavailable` |

业务错误沿用 OAuth IAM 的 `{"code":"...","error":"..."}` 结构，不返回输入、密钥或存储原始错误。

#### 并发与未知结果

创建和撤销使用 ES `seq_no/primary_term` 条件更新同一个 User 文档；冲突后重新读取，重新检查 User UID、状态、
有效凭证数量和目标记录，最多执行 3 次条件写入。UID 与首次读取不一致时停止，不能把操作应用到同名新 User。
生成的凭证 ID 在本次操作重试间保持不变。不能先检查数量再无条件写入，也不能丢失并发新增的其他凭证。

网络超时不当作确定的版本冲突自动重试。创建结果未知时，客户端先重新列表查看记录；未拿到明文的记录由用户撤销，
再显式重新创建，服务端不补发 secret。创建未确认成功不能向客户端交付 PAT。撤销可按相同 ID 重试，
但只有明确确认写入成功或记录不存在才返回 204。读取最新 User 后修改密码及其他凭据，也须保留 PAT 并遵守条件写入。

#### 关键验证

- 多副本并发不突破 5 个有效凭证的上限；到期瞬间拒绝认证，过期和撤销释放额度。
- 创建/撤销与改密、User 更新不互相覆盖；同名重建及删除竞争不复活凭证；无密码 OAuth User 可使用 PAT。
- 响应丢失、存储超时、冲突耗尽不交付未确认凭证；撤销可安全重试；认证使用当前角色和账号状态。
- 格式与摘要校验、普通资源不暴露私有字段及日志脱敏纳入 [统一验证要求](#统一验证要求)。

### OAuth IAM 扩展

#### 职责与接口

OAuth 输入仅接受 Gateway 已验证的外部身份，不接受授权码、第三方 Token 或浏览器自报的 issuer/subject，也不连接认证平台。登录及注册上下文见 [Gateway OAuth 设计](ebs-gateway.md#1041-cookie-上下文与跨副本)。

Gateway 不保证注册凭据一次性消费，IAM 必须通过本节的身份唯一性及重试协议防止重复开户。

| 方法与路径 | 调整 | 职责 |
| --- | --- | --- |
| `POST /internal/iam/v1/users/authenticate` | 扩展现有接口 | 密码认证，或按已验证外部身份查找并核验本地 User |
| `POST /internal/iam/v1/users/register` | 扩展现有接口 | 密码注册，或一次创建带外部身份的无密码普通 User |

注册通过 `method=password|oauth` 分流，认证另支持 `method=credential`；省略时按 password 处理，混用字段及未知字段均拒绝。
`method=credential` 仅用于认证，契约见[个人访问凭证](#personal-access-credentials)，不扩展注册方式。
各方式分别校验，复用底层账号存储。密码模式沿用前述协议；MachineAccount 接口不变。

两个接口的 OAuth 分支仅允许已认证的 `spiffe://eulermaker/internal/ebs-gateway` 身份调用，从 apiserver 认证上下文取得身份，不信任请求头自报值；只有显式开启 `--insecure-allow-unauthenticated-clients=true` 的隔离开发模式跳过该身份检查，PAT 内部接口采用相同规则。对外 Gateway 路由不能允许调用方通过提交 method 或 externalIdentity 绕过外部认证或注册上下文校验。

#### 外部身份校验与身份键

两个 OAuth 分支使用相同校验：externalIdentity 必须是非 null 对象，且只接受 issuer、subject；两者均为必填、非空的有效 UTF-8 字符串。issuer 最长 2048 字节，subject 最长 1024 字节，按解码后的 UTF-8 字节数计算；拒绝 Unicode 控制字符（Go `unicode.IsControl`）。不做 trim、大小写转换、URL 解码或 Unicode 规范化，精确比较原值。issuer 是 Gateway 已验证的认证源标识；IAM 不根据该值访问网络，也不以 URL 格式推断其可信性。

身份键固定为以下字节序列的 SHA-256，使用完整的 64 位小写十六进制结果作为占位文档 `_id`：

```text
uint64BE(len(UTF8(issuer))) || UTF8(issuer) || uint64BE(len(UTF8(subject))) || UTF8(subject)
```

`uint64BE` 为 8 字节无符号大端整数，`||` 表示直接拼接，不添加分隔符。认证、注册及恢复共用此编码；长度前缀避免拼接歧义，读取占位后仍须核对原始 issuer/subject。

#### OAuth 认证

```json
{
  "method": "oauth",
  "externalIdentity": {"issuer": "https://provider.example.com", "subject": "123456"}
}
```

认证只查询，不写入或补全 externalIdentity，也不按第三方用户名、邮箱自动匹配已有账号。按精确 issuer/subject 查询身份归属，并核对 User 的 UID、完整外部身份、启用状态及合法权限。成功返回 200：

```json
{"authenticated":true,"username":"alice","uid":"user-uid"}
```

仅确认身份索引可用且该身份没有唯一性占位时，返回 200 和 `{"authenticated":false,"registrationRequired":true}`，不自动开户。占位存在但目标 User 缺失、UID 或身份不符时按下文错误表返回，不当作首次注册；索引缺失、ES 读取失败不得当作身份不存在。账号不可登录返回受控的 401 响应。

密码凭据的 FailedAttempts、LockedUntil 仅影响密码认证，OAuth 认证不读取或修改这些计数，不清除密码锁定。User 被禁用或权限配置非法时，两种登录方式都不能获得登录权限；无密码凭据不阻止 OAuth 登录。

#### OAuth 注册

```json
{
  "method": "oauth",
  "username": "alice",
  "displayName": "Alice",
  "email": "alice@example.com",
  "externalIdentity": {"issuer": "https://provider.example.com", "subject": "123456"}
}
```

Gateway 核验注册上下文后调用本接口，apiserver 不接收 registrationID。用户名、显示名称和邮箱沿用账号资料规则；不接受 password、scopes、enabled 或客户端指定 UID。新用户固定启用、权限固定为 `ebs:user`，即使用户名为 admin 也不进入密码注册的管理员初始化分支。

注册按以下顺序执行：

1. 先完成整个请求的解码和输入校验：JSON 结构、字段类型、method、未知及禁止字段、username、displayName、email，以及“外部身份校验与身份键”规定的 externalIdentity。用户名和资料使用与最终 User 创建一致的校验规则；不能等取得占位后才发现输入非法。校验失败返回 `400 InvalidRequest`，不查询或写入身份占位、不创建 User。合法请求再生成身份键，实时 GET 占位；已有占位时读取目标 User，按下文重试规则返回。不能使用 ES Search 的空结果判定不存在。
2. 仅当身份索引可用、占位文档明确不存在时，服务端生成目标 User UID 和 operationID，以该身份键执行 ES `op_type=create`。查询只用于提前判断，create-only 才是跨副本唯一性门禁。
3. 只有明确收到占位创建成功响应的请求，才能以占位固定的用户名和 UID 发起一次 User create-only 写入。User 与私有 externalIdentity 同次保存，不创建密码凭据；通用创建逻辑不能重新生成该 UID。用户名被其他 User 占用时不能补写身份或覆盖对象。
4. 占位创建返回 409 时读取胜出占位并按重试规则判断，不重新生成 UID 或对另一用户名写入。冲突后 GET 占位暂时返回 404 时返回可重试错误，本次请求不把它当成重新占位授权。
5. 写入结果未知或执行中断时，按“私有存储与一致性”的确认规则处理，返回值见错误表。

新建确认成功返回 201 和 `{"username":"alice","uid":"user-uid"}`；成功重试返回相同结构的 200。返回成功不等于登录完成，Gateway 仍按其注册上下文协议完成登录。

#### 注册重试与错误返回

请求不携带客户端 operationID。重试以精确外部身份和 username 定位原目标，服务端 operationID 只用于占位写入确认及安全释放，不是 Gateway 的登录凭据。处理已有占位时，先核对占位原始身份及目标 User 的完整身份、UID，再判断请求用户名；不能仅凭用户名相同返回成功。

**判定优先级：** 原执行者明确收到本次 User create-only 的用户名冲突响应，且读取确认用户名属于其他 UID 时，走安全释放后的 UsernameAlreadyExists 分支；这不表示本次身份绑定已完成。认证、并发请求和普通重试读取已有占位时，没有这一确定拒绝依据，发现 UID 或身份不一致则返回 IdentityStateInvalid，不能代替原执行者释放占位。ES 读取失败优先返回 IAMUnavailable，不根据不完整读取推断身份冲突。

| 查询或写入结果 | 注册处理 |
| --- | --- |
| 请求的身份、username 与占位匹配，User 的身份、用户名及 UID 与占位一致，账号可用 | 200，返回原 username/uid；忽略本次 displayName/email 差异，不覆盖资料、不创建新凭据 |
| 占位及 User 一致且已归属另一个 username | `409 IdentityAlreadyLinked`；不允许以新用户名再次注册，提示重新登录 |
| 占位存在但目标 User 尚不存在，不能确认原写入已结束 | `409 RegistrationInProgress`；只允许原目标的确认，不重放创建、不改名、不自动释放占位 |
| 占位原始身份不符，或已存在的目标 User UID/外部身份不符 | `500 IdentityStateInvalid`；拒绝认证或注册并记录内部告警，不替换占位或补写身份 |
| 首次 User create-only 被确定拒绝，用户名由另一 User 占用 | 按下文释放规则确认占位已安全释放后返回 `409 UsernameAlreadyExists`；Gateway 才可允许改名重试 |
| 占位删除结果未知、冲突后暂时读不到占位，或 ES 读写结果仍无法确认 | `503 IAMUnavailable`；不得解释为未注册或允许改名 |

成功重试仍须核验账号状态，账号不可用时返回 `403 AccountUnavailable`。目标 User 缺失无法区分进行中、故障或已删除时，使用表中的 RegistrationInProgress。

由 IAM Handler 处理的 OAuth 分支错误统一为 `{"code":"<stable-code>","error":"<safe-message>"}`，不回显第三方凭据、ES 原始响应或其他用户资料。非法请求返回 `400 InvalidRequest`。认证复用上表的未决、一致性和存储错误分类，账号不可用返回 `401 AuthenticationFailed`。错误响应不包含 registrationRequired；只有认证明确查无占位时才能返回该标记。

进入 IAM Handler 前，被通用认证、授权、请求大小限制或其他中间件拒绝的请求沿用该层的标准状态码与响应格式，不保证包含上述字符串 code/error。无有效内部身份的 HTTP 请求返回 401，已认证但非 Gateway 返回 403；TLS 握手失败不产生 IAM HTTP 响应。Gateway 须先判断传输结果和 HTTP 状态，再识别 IAM 错误结构及已知业务 code；标准 apiserver Status、非 JSON 响应、缺少或未知业务 code 均按受控上游错误处理，不推断为身份未注册、占位已释放或允许改名。

Gateway 的表单保留、重新登录及错误提示见 [OAuth 设计的 IAM 调用契约](ebs-gateway.md#1062-两个-iam-内部接口)。

#### 私有存储与一致性

- User 的私有 externalIdentity 保存 issuer、subject、linkedAt，与 credential 同层存储，不进入公开 User.spec、普通 GET/LIST、字段选择或资源 OpenAPI。普通用户更新和改密保留该字段，不能通过通用资源接口写入。
- 用户名由 User create-only 保证唯一；外部身份由 ES 私有索引 `ebs-oauth-identity-claims-v1` 保证唯一。占位键遵循前述编码，正文保存原始身份、目标用户名/UID、服务端 operationID，不依赖 ES Search 可见性或进程内锁。
- 认证通过实时 GET 读取占位及 User，以 User 中的完整身份为事实依据。身份占位不是登录事务，不自动过期；User 删除后保留占位，防止同名重建接管外部身份。
- 占位与 User 是不同 ES 文档，不保证跨文档原子性。只有持有原操作且收到确定 User 写入拒绝、没有未决写入并确认未产生目标身份的执行者，才可核对 operationID 及原占位版本，通过 CAS 删除占位。删除冲突或结果未知均返回 IAMUnavailable，不能用新版本重放旧删除决策，也不能把一次 GET 404 当作释放成功；后续请求仍按实时读取结果确认原目标，不重放旧删除。只有明确收到本次删除成功响应才返回 UsernameAlreadyExists。成功写入的占位不释放，其他并发请求不能撤销占位。
- 未知写入仅实时读取原占位及 User 确认，不重发 User 创建、不换用户名或 UID。占位写入结果未知时，即使读到匹配 operationID 的占位，也不据此继续发起 User 写入。ES 客户端不得对占位/User 创建及占位删除自动重试，避免隐藏未决写入；确认到完整匹配的 User 时按成功重试处理。
- 进程退出、占位成功但尚未发送 User 写入就退出，均可能留下无法自动恢复的占位。无法确认时保留并告警，由维护流程确认旧执行者及未决写入已结束后修复，不因超时或一次 GET 404 释放。首版接受该情况下注册暂时不可用。ES CAS、冲突及确认封装在 apiserver，不向 Gateway 暴露 ES 版本或占位 CRUD。

#### ES mapping 与初始化

User 的 ES 文档在 data、credential 同层增加以下私有字段；公开资源编解码仍只读取 data，不把外层私有字段混入对象或字段选择结果：

```json
"externalIdentity": {"type": "object", "enabled": false}
```

该字段正文为 issuer、subject、linkedAt，linkedAt 由服务端生成 UTC RFC3339 时间。字段不参与检索，认证按占位定位 User 后读取完整正文。User 更新、Patch、密码重置及密码失败计数更新均必须保留它。User 与 MachineAccount 使用各自的 Mapping；MachineAccount 不定义或保存 externalIdentity。两者均使用 dynamic=strict，User Mapping 需显式增加属性，不能仅修改 Go 存储结构。

身份占位是独立的私有 ES 文档，不使用公共资源封装。初始 mapping 为：

```json
{
  "settings": {"number_of_shards": 1, "number_of_replicas": 1},
  "mappings": {
    "dynamic": "strict",
    "properties": {
      "issuer": {"type": "keyword"},
      "subject": {"type": "keyword"},
      "userName": {"type": "keyword"},
      "userUID": {"type": "keyword"},
      "operationID": {"type": "keyword"}
    }
  }
}
```

User UID 和 operationID 均为服务端生成的 UUID，先固定到占位，再按该 UID 创建 User；不向客户端暴露 operationID。占位无 TTL 或后台自动清理，不参与普通资源 GET/LIST 和 API discovery。

启用 IAM 时，启动初始化负责创建 User 索引及身份占位索引，并确认所需字段 mapping 可用后再进入 Ready。新建索引直接使用已调整的默认 mapping；已有索引缺少所需属性或类型不匹配时启动失败并明确提示 mapping 问题，不静默忽略或在请求中临时建索引。已有索引的新增字段由运维显式执行 [Mapping 升级子命令](#mapping-升级)，不纳入启动自动修复。ES API Key 必须具备相关索引的初始化、mapping 读取及业务读写权限。运行期区分文档不存在与 index_not_found_exception，后者返回 IAMUnavailable。

<a id="验证要求"></a>

#### OAuth 验证要求

- 非法输入在占位前拒绝，断言没有占位读写或 User 创建；身份键编码精确、无规范化歧义。
- 并发查询不存在后仅一方取得占位；验证两类 UID 冲突的优先级、固定 UID、未知写入及响应丢失恢复，重试不覆盖资料。
- 密码锁定不影响 OAuth，账号禁用影响所有认证；注册 admin 不提权，认证只读且不自动关联。
- 新建及已有索引分别验证初始化；通用字段保护、内部身份及错误格式检查见 [统一验证要求](#统一验证要求)。

### 内部 mTLS 认证与授权

本节只覆盖 `ebs-gateway`、`scheduler`、`controller-manager` 到 `ebs-apiserver` 的连接。用户和 Runner 仍经 Gateway 访问资源 API；Git Server、Artifact Manager 及存储链路不在本节范围内。mTLS 证明直接调用组件的身份，不代替 Gateway 对最终用户的认证和 Project 权限判断。

#### 证书与连接

- 部署环境使用专用的内部客户端 CA，为三个组件分别签发证书，不共用私钥。apiserver 的服务端证书可以由另一 CA 签发；客户端信任其 CA，并校验所连接域名与服务端 DNS SAN 一致。证书、私钥和 CA bundle 通过只读密钥卷提供，不写入 Config、镜像或命令行参数值。
- 客户端证书必须具备 `clientAuth` EKU，且恰好包含一个用于组件身份的 URI SAN：`spiffe://eulermaker/internal/ebs-gateway`、`spiffe://eulermaker/internal/scheduler` 或 `spiffe://eulermaker/internal/controller-manager`。apiserver 验证证书链、有效期、用途、信任域和完整 URI；不使用 CN、User-Agent、来源 IP 或请求头推导组件身份。受信任 CA 签发的其他身份也不得自动获得权限。
- apiserver 的资源 API 和 `/internal/iam/*` 必须在认证、授权之后执行。未提供有效客户端证书的请求不能访问这些接口；有效证书但未获相应权限的请求返回 403。健康检查可单独放行，但不得借健康检查访问资源、IAM 或 API 发现信息。
- 继续使用一个 HTTPS apiserver 地址；生产部署不将其端口暴露给公共网络。现有 generic apiserver 的 loopback 客户端、启动钩子及健康检查必须在启用认证后保持可用，不得通过给外部请求开放匿名资源访问来迁就 loopback。

三个客户端统一增加 `--apiserver-client-cert`、`--apiserver-client-key`，沿用 `--apiserver-ca` 验证服务端。证书和私钥必须成对提供，启动时检查可读取、可解析且匹配；缺少或错误时启动失败。`--insecure-skip-verify` 只适用于隔离开发环境，不能代替客户端证书，也不得出现在生产配置中。apiserver 默认要求 `--internal-client-ca-file`；只有隔离开发环境可显式设置 `--insecure-allow-unauthenticated-clients=true`，两者不可同时使用。证书身份采用 URI SAN，因此不能直接把 Kubernetes 默认的 CN 用户名映射当作组件身份实现；认证结果应以已验证的 URI SAN 写入请求上下文，供所有路由共用。

#### 授权规则

配置 `--internal-client-ca-file` 后，generic apiserver 的认证器验证证书并识别组件身份；临时授权器只放行三个已识别组件和 apiserver loopback 身份，不区分业务资源和操作，拒绝客户端请求身份冒用。以下细粒度组件授权仍待实现，不能把当前证书认证视为已完成最小权限控制。后续应按已认证的组件身份，以及 API group、resource、verb、subresource 授权；非资源接口按规范化后的路径和方法授权。未列出的操作默认拒绝，集合 List/Watch、Project-scoped 路径、别名路由和手工注册的 `/internal/iam/*` 均经过同一套检查，不能只保护 generic REST storage。初始权限如下；实现时将每项落实为显式规则，并以实际客户端请求核对，不使用整个 `/apis/ebs/v1/*` 通配放行。

| 身份 | 允许的操作 |
| --- | --- |
| Gateway | 仅转发 Gateway 已注册的资源与 IAM 路由；可调用 `/internal/iam/v1/*` 中注册、认证、改密等接口。资源写入继续受 Gateway 的用户/Runner 权限判断约束。 |
| Scheduler | Job 的 List、Watch、Get 和 `/status` 更新；Runner 的 List、Watch。不得调用 IAM、创建 Job 或修改 Runner。 |
| Controller Manager | 按下表访问业务资源；不授予 IAM 或 Config/Script 写权限。 |

Controller Manager 的目标权限逐项列出如下。`update/status` 与普通 `update` 是不同权限；`watch` 仅用于 Job 和 Runner。普通更新还用于移除 Build、BuildInfo、RpmRepo 的清理 finalizer，删除权限用于清理所属派生对象。

| 资源 | 允许的 verb / subresource |
| --- | --- |
| Project | get |
| Build | get、list、update、update/status |
| Snapshot、BuildGraph | get、list、create、update/status、delete |
| BuildResult | get、create、delete |
| BuildInfo、RpmRepo | get、list、create、update、update/status、delete |
| Job | get、list、watch、create、update/status、create/abort、get/archive、create/archive、update/finalizers、delete |
| oldjobs（历史 Job 归档） | get、list、delete、update/finalizers |
| Runner | get、list、watch、update/status |
| Config、Script | get |

目标授权中，Gateway 的证书只允许访问当前已注册且经过 Gateway 策略检查的上游路由；apiserver 维护独立的静态操作白名单，不因 Gateway 将来新增路由而自动扩大权限。`/internal/iam/v1/*` 的每个方法和路径单独列入 Gateway 白名单。

Gateway 不注入最终用户或 Runner 身份头。用户、Runner 和 Project 权限由 Gateway 在转发前检查；apiserver 只根据 mTLS 组件身份进行内部授权，不从 HTTP 头推导组件或最终用户身份。Gateway 的无用户身份操作（如密码认证）仍必须持有 Gateway 证书。Gateway 被攻陷时仍可能越过其用户级授权，这是本设计明确的信任边界。

#### 轮换、上线与验证

- 服务端和客户端证书均需支持到期前轮换；首版允许通过滚动重启加载新证书，不要求热加载。更换 CA 时先发布同时信任新旧 CA 的 bundle，再换发叶子证书，最后移除旧 CA。长连接（含 Watch）在切换后重连；任一阶段不得退回跳过服务端校验或匿名 API。
- 使用 `hacks/generate-internal-certs.sh` 可为开发验证签发有效期均为 3650 天（约 10 年）的内部组件、etcd 和 Elasticsearch 证书。`hacks/docker-compose.tls.yml` 覆盖基础 Compose，启用内部组件到 apiserver、apiserver 到 etcd 的 mTLS，以及 apiserver 到 ES 的 HTTPS/API Key；部署顺序见 [Compose TLS 部署说明](../../../hacks/README.md)。生成的 CA 私钥不得挂载到容器，运行时私钥按服务单独挂载。生产环境应使用受控 CA 签发，不使用该脚本生成的长期共享测试 CA。
- 先签发证书并让三个客户端使用 `--apiserver-ca` 验证服务端，再部署客户端证书，最后通过 `--internal-client-ca-file` 启用 apiserver 的强制认证。过渡期间保持 apiserver 网络隔离；细粒度授权上线前，不得将“持证可调用所有业务 API”视为最小权限。最终移除生产部署中的 `--insecure-skip-verify=true` 和对外端口映射。
- 集成测试覆盖三类组件的实际 API 请求、证书轮换及 Watch 重连；无证书、错误 CA、错误 URI SAN、过期证书和组件越权均必须失败。apiserver 不得把请求头当作组件或最终用户身份。审计日志记录组件身份、资源、verb 和授权结果，不记录私钥、JWT、密码或 client secret。

## 八、启动、运行与可观测性

### 启动与初始化

服务启动依次完成连接配置和内部认证校验、GenericAPIServer 配置、ES 连接及业务索引初始化、EBS 资源安装、默认 Config/Script 初始化；启用 IAM 时还须完成 IAM 索引及 mapping 校验、资源和内部路由安装，然后进入 `PrepareRun/Run`。

Ready 前以 create-only 方式初始化 `Config/build-target`、`Config/build-resource`、`Config/services` 和 `Script/rpmbuild`；已有对象只读取确认，不由模板覆盖，升级镜像也不更新其内容。普通启动只在 alias 不存在时初始化 `v1` 物理索引，不修改已有 mapping，维护入口见 [Mapping 升级](#mapping-升级)。ES 连接、索引或默认资源初始化失败会阻止启动，不以空对象或匿名访问降级。

`build-target-claim-recovery` 启动钩子只启动后台恢复扫描后返回，不等待首次扫描完成或所有占用已确认。扫描使用服务生命周期 context，立即执行并每 30 秒继续；就绪不能证明不存在未确认占用。

### 探针与依赖故障

当前复用 GenericAPIServer 的健康检查，etcd 选项注册 `etcd` 检查和 `etcd-readiness` 就绪检查，没有为 ES 增加持续健康检查。

| 信号 | 当前含义 | 不能据此推断 |
| --- | --- | --- |
| GET `/healthz`、`/livez` | 框架健康检查；当前也包含 etcd 检查 | 不只是进程存活，也不覆盖 ES 和所有业务依赖 |
| GET `/readyz` | 已注册的就绪检查和启动钩子通过，停机时由框架切换 | ES 运行期可用、占用已全部恢复、业务调谐已完成 |
| ES 资源请求及 IAM 请求 | 反映对应索引、连接和操作的实际结果 | 单次成功不保证后续可用，也不代表 etcd 正常 |
| Build 占用恢复日志及指标 | 反映扫描错误和未确认的 Creating 记录 | 扫描启动或完成不意味着可安全删除未知记录 |

正常内部认证模式下，仅这三个精确健康路径的 GET 可无需组件证书访问；其它路径、探针子路径及 `/metrics` 不因此开放匿名访问。探针接入仍须校验服务端 TLS 并限制网络可达范围。

etcd 故障会影响 Job/Runner 访问、Watch 和归档迁移；ES 故障会影响 ES 资源、IAM、引用查询、构建占用及归档。单个操作可能同时依赖两种存储，不能仅按资源主存储判断其可用性。运行期 ES 故障不保证使 readyz 失败，需结合 API 错误和存储监控判断；无论哪种故障，都不能绕过占用、唯一性校验或归档继续写入。

### 停机与在途操作

进程信号通过 `SetupSignalContext` 传入 GenericAPIServer，使用框架的停止接收、就绪切换及在途普通请求排空机制。后台占用扫描在启动钩子的 StopCh 关闭后取消；当前没有单独等待业务占用全部修复的停机屏障。

当前没有设置专门的 Watch 排空宽限期，客户端须处理 Watch 关闭与重新 List/Watch。进程终止、context 取消或客户端未收到响应均不能证明存储没有写入；恢复遵循各协议的实时读取与条件写入确认。部署终止宽限期应为请求收尾留出空间，不能承诺强制终止或网络中断时无未知结果。

### 日志、指标与容量

服务使用 Kubernetes 日志设施；GenericAPIServer 提供 `/metrics`，Build 占用额外注册：

- `ebs_build_claim_conflicts_total`：目标占用冲突。
- `ebs_build_claim_recovery_errors_total`：恢复及清理错误。
- `ebs_build_claim_unconfirmed`：最近一次完整扫描观察到的未确认 Creating 数量。
- `ebs_build_claim_oldest_unconfirmed_seconds`：该扫描中最老未确认记录的持续时间。

指标采集使用受控内部身份，不能借采集开放业务写入。审计策略和后端按部署配置启用，不因使用 GenericAPIServer 就宣称已有完整审计。排障结合启动错误、API 状态码、存储连接、索引及占用身份；日志和指标不得收集凭据、完整对象正文或高基数业务明细。

常规资源请求正文上限当前为 5 MiB，专用 IAM、归档等接口另有自身限制；这不是每个后端都能存入 5 MiB 对象的承诺，仍受 etcd 请求大小和 ES 文档处理开销约束。ES HTTP 客户端超时为 10 秒，多步协议可能涉及多次请求，不能将其解释成整个 API 操作的固定总时限。

容量评估至少覆盖大型 Project/BuildGraph/BuildInfo、并发条件写入、分页/PIT、Watch 数量与重连、IAM 密码核验和占用恢复扫描。记录请求延迟与错误率、RSS、存储空间及恢复耗时；字段投影可减少读取量，但不能代替对象容量限制。当前不承诺未经目标环境压测的 QPS、启动时限或 SLA。

## 九、升级、回滚与数据恢复

### 服务级升级边界

| 变更 | 上线前核对 | 回滚边界 |
| --- | --- | --- |
| 资源字段、默认值和校验 | 同步公共 API、生成 Schema、调用方及历史对象适用性 | 创建默认值不修复存量对象；新数据须能被旧版本读取和校验，不能只退回镜像 |
| ES mapping | 先 check，再按需 apply | 兼容性及历史数据限制见 [Mapping 升级](#mapping-升级) |
| Build 占用或归档/finalizer 协议 | 检查持久化中间状态和新旧实例是否使用同一协议；不兼容时停写并协调切换 | 旧版本必须理解中间状态，不能清空占用或强制移除 finalizer 来完成降级 |
| IAM 及内部证书 | 保持凭据文档、身份唯一性和客户端信任配置配套 | 不能降级为匿名或跳过 TLS 校验；证书轮换遵循内部认证章节 |
| 默认 Config 与 Script | 按 [启动与初始化](#启动与初始化) 核对已部署对象，必要时显式更新 | 恢复对象内容与镜像回滚是不同操作 |

不声明跨版本无条件兼容。存在非兼容协议变更时，先按对应章节确认旧实例停止、新写入受控以及在途请求已处理，再启用新版本；支持条件写入或多实例恢复不意味着任何版本都可以混跑。上线和回滚的具体命令以部署指南为准。

### 数据恢复边界

etcd 和 ES 是不同资源的主存储，不能把其中之一当作另一个的可重建缓存。备份应覆盖资源、IAM 私有凭据和 OAuth 身份占位、Build 占用、mapping/alias 及部署密钥；Artifact Manager 文件数据由其自身备份协议负责。

恢复前明确停写或一致性边界，恢复后核对 Build 与占用、Job 与 OldJob、User 与身份占位，以及资源 UID 和 finalizer 的关系。单库快照不提供跨存储原子恢复；不能删除“看起来遗留”的占用或源 Job 来消除不一致。RPO、RTO 及恢复后继续写入的安全性需通过目标环境演练验证，当前没有通用自动回滚工具。

### Mapping 升级

`mapping` 子命令对比和补充已部署索引的字段，与服务启动共用当前二进制内置的索引定义，不维护第二份升级模板。

#### 范围与命令

第一版仅对比并新增 mapping 字段，不负责文档内容迁移、删除或重命名字段、修改已有字段参数、索引重建、alias 切换及自动回滚。命令独立运行，只连接 ES，不启动 API 服务、不连接 etcd、不执行默认资源初始化或索引创建。

```bash
# 仅查看差异，不写入 ES
ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es-api-key \
  --resources=user,oldjob

# 重新计算差异并应用新增字段
ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es-api-key \
  --resources=user,oldjob \
  --apply
```

| 参数 | 默认值 | 契约 |
| --- | --- | --- |
| `--es-servers` | `http://elasticsearch:9200` | 复用服务的 ES 连接配置 |
| `--es-api-key-file` | 空 | 复用服务的 API Key 文件读取和认证规则；HTTPS 使用受信任 CA 验证服务端 |
| `--resources` | 未指定 | 逗号分隔的内部资源键，例如 `user,oldjob,oauthidentityclaim`；显式空值或未知键报错，重复键去重 |
| `--apply` | `false` | 默认只对比；设为 true 才允许提交新增字段补丁 |

资源键取自现有 ES 资源映射表，包括业务资源、IAM 资源和辅助索引，不接受任意索引名或通配符。省略 `--resources` 时检查全部已知资源：alias 不存在的资源报告 `Missing` 并跳过，支持未启用 IAM 的部署；显式指定的资源缺失时按错误处理。两种模式均不创建缺失索引或修复 alias，鉴权失败或连接错误不能解释成资源未部署。

通过稳定 alias 解析实际物理索引，要求只指向一个索引且 `is_write_index=true`；多个目标、只读 alias 或 alias 异常都拒绝执行。物理索引版本可以不是 v1，命令不拼接固定版本名，也不修改 alias 的过滤或路由配置。

#### Build 协调记录 scope 升级

构建创建/删除准入记录使用 data.scope，协调索引根级与 data 均保留 dynamic=strict，scope 显式映射为 keyword。已有索引必须补充该字段；重启不会更新已有 mapping，也不需要重建索引或迁移文档。

以下命令按仓库 Kubernetes 部署配置使用现有 ES API Key 与 SSL_CERT_FILE。先部署包含此 mapping 修复的 ebs-apiserver 镜像，并确认所有副本滚动更新完成；旧二进制不会发现缺失的 scope。

```bash
# Check only
kubectl -n ebs exec deploy/ebs-apiserver -c ebs-apiserver -- \
  /app/ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es/api-key \
  --resources=buildclaim

# Apply the additive mapping change
kubectl -n ebs exec deploy/ebs-apiserver -c ebs-apiserver -- \
  /app/ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es/api-key \
  --resources=buildclaim --apply
```

检查发现新增字段时退出码为 2，这是预期结果。应用后重跑检查，应不再显示 Add，退出码为 0，然后重试构建创建或删除。本操作仅修改 buildclaim 对应 alias 指向的实际索引字段，不修改严格模式。

#### 差异分类

从内置索引定义中只取 `mappings`，不比较或更新 `settings` 和 `aliases`。按字段路径递归比较 `properties`，同时检查根级和字段级定义参数；JSON 键顺序不影响结果。有 `properties` 且省略 type 的对象按 object 处理；`enabled`、`dynamic`、`index`、`doc_values` 等已支持参数按明确的 ES 默认值及父级继承规则规范化。不得将缺省值一律视为相等，也不得忽略不认识的参数差异。

| 差异 | 分类 | `--apply` 行为 |
| --- | --- | --- |
| 目标字段不存在，父级结构兼容 | `Add` | 添加完整字段定义；包含新 object 下的子字段 |
| 已有 object 或 nested 下缺少子字段 | `Add` | 仅补充缺少字段，保留父级原有类型和参数 |
| 字段定义规范化后相同 | `Unchanged` | 不写入 |
| type 不同、object/nested 冲突，或已有字段参数不同 | `Conflict` | 拒绝执行；首版不自动更新 ES 允许修改的参数 |
| 根级 mapping 参数不一致，或无法确认参数等价 | `Conflict` | 拒绝执行，不改变索引的整体解析规则 |
| ES 中存在但内置定义不再声明的字段 | `Legacy` | 报告并保留，不发送字段删除请求 |
| 已有字段需要新增 multi-field，或其他非 properties 结构调整 | `Conflict` | 首版不处理，单独制定迁移方案 |

`Legacy` 本身不阻止新增字段，但保留字段仍可能约束以后写入的同名数据，不能据此断言任意旧版本与新版本兼容。例如已部署的 OldJob `archive` 字段报告为 Legacy，新代码可以停止写入；本命令不会移除它，也不会删除现有文档中的 archive 正文。

输出按资源键和字段路径稳定排序，包含资源键、alias、实际物理索引、差异分类，以及变更前后的字段定义。参数校验失败输出明确错误；不输出 API Key、认证请求头或文档内容。执行结束输出各资源的结果及总计，全部匹配时明确显示无须更新。

#### 更新与失败处理

1. 先校验全部参数，建立不带索引初始化副作用的 ES 客户端。
2. 读取所有选定资源的 alias 和 mapping，生成完整差异计划。仅预览时至此结束，整个流程不能发送写请求。
3. `--apply` 在所有资源预检完成后才允许写入。任一资源存在 Conflict、显式选择的资源缺失或读取失败，本轮不更新任何索引。Legacy 和默认扫描时跳过的 Missing 单独列出。
4. 按稳定顺序逐个处理需新增字段的索引。提交前重新读取 alias 与 mapping；alias 目标变化时停止，mapping 变化时重新比较，已由其他执行者添加的相同字段不重复写入，出现新冲突时停止。
5. 使用 `PUT /{实际物理索引}/_mapping` 提交最小新增补丁，保留需要的父级 properties 层级，不携带 settings、aliases 或 Legacy 字段。没有新增字段的资源不发送 PUT。
6. 写入后重新读取 alias 与 mapping，确认目标未变且计划新增字段已生效，才报告 `Updated`。超时、连接中断或未获确认时仍尝试读回；能够确认则视为成功，不能确认则报告 `Unconfirmed` 并以非零状态退出，不盲目重放 PUT。

mapping 更新没有本方案可用的版本 CAS，alias 的前后核验也不是原子保护。运维须保证本命令执行期间不并行进行索引重建、alias 切换或不兼容的 mapping 修改；复查只是检测变化，不提供跨进程互斥保证。HTTP 请求须绑定命令取消上下文并设置有限超时。

跨索引更新不具备整体事务性。预检通过后仍可能在后续写入遇到 ES 错误或并发变化；此时停止后续更新，保留已完成的结果，列出 `Updated`、`Unconfirmed`、`Failed` 和 `NotAttempted`，不宣称全部失败或自动回滚。重新执行从 ES 当前状态计算剩余差异，不依赖本地执行记录；相同目标重复执行应无写入。

| 退出码 | 含义 |
| --- | --- |
| `0` | 预览无 Add/Conflict，或 apply 后全部新增字段已确认；允许存在已报告的 Legacy、默认扫描跳过的 Missing |
| `2` | 预览发现可新增字段，且没有错误或 Conflict；未写入 |
| `1` | 输入错误、Conflict、显式资源缺失、连接或权限错误、部分更新失败或结果无法确认 |

仅预览需要 alias/mapping 读取权限，apply 还需要目标索引的 mapping 更新权限；权限不足明确失败，不自动放宽业务 API Key。命令不依赖运行中 apiserver 已经 Ready，可用于修复启动时报告缺失字段的部署。

#### 历史数据与回滚边界

新增 mapping 不会自动为历史文档补建索引项。之前仅保存在 `_source`、未建立索引的字段，即使新增 mapping，历史数据也不能立即按该字段完整查询；是否执行受控文档重写或 reindex，需要另行评估，本命令不执行 `_update_by_query` 或 reindex。

已有字段类型改变、字段删除或其他不兼容调整，需要单独创建新版本物理索引、迁移并验证数据，再通过一次 `_aliases` 请求切换读写目标，新目标保持 `is_write_index=true`。旧索引保留并不等于能直接安全回滚：切换后产生的写入必须另行处理，切换和回滚方案须定义停写或增量同步边界。

新增字段也不承诺可反向删除。旧版本服务能否继续使用新增字段后的索引，需结合其文档读写格式及校验逻辑验证；本命令不是 apiserver 程序或业务数据的回滚工具。ES 能力边界参见 [Update mapping API](https://www.elastic.co/docs/manage-data/data-store/mapping/update-mappings-examples) 与 [Explicit mapping](https://www.elastic.co/docs/manage-data/data-store/mapping/explicit-mapping)。

#### 实现划分与验证

命令由 `cmd/mapping` 注册，只接收 ES 连接和比较参数；`pkg/storage/es` 提供 alias/mapping 读取、差异计算及补丁应用。ES 客户端连接与索引初始化分离，命令不调用 `ensureIndices` 或 `EnsureIAMIndices`，以保证预览只读且不受服务启动的 mapping 校验阻断。

- 单元测试覆盖新增根字段/嵌套字段、object/nested 区分、缺省参数规范化、Legacy、Conflict、资源选择、只读预览和退出码；确认预检冲突发生时全部索引零写入。
- 故障测试覆盖 alias 目标变化、并发新增相同字段、PUT 成功但响应丢失、结果无法确认、部分成功后失败以及重复执行；确认补丁不包含索引设置或文档内容。
- 使用实际部署版本 ES 验证 IAM `externalIdentity` 新增、父级 dynamic=false 下新增查询字段及历史文档行为；确认命令可在 apiserver 因 mapping 不满足而尚未 Ready 时独立运行。

<a id="统一验证要求"></a>

## 十、测试与验收

各章节的字段、错误和状态表是测试依据；通用要求按下表验收，协议章节仅补充独有的并发及恢复场景。

### 分层验收

| 层次 | 验证重点 |
| --- | --- |
| 单元测试 | 创建、更新及内部注册的输入边界、未知/混用字段；区分省略、null、零值和空集合，读取不隐式回填默认值；覆盖不可变字段、状态转换、选择器及 mapping 差异计算 |
| 组件集成：接口与存储 | discovery、OpenAPI、路由方法和子资源范围，CRUD、分页和投影，未开放的写入与 Watch 不可用；在实际 etcd/ES 上验证 UID/resourceVersion、CAS、create-only 及查询可见性；区分不存在、索引缺失、读取失败、确定拒绝与结果未知，并分别检查 Handler 和前置中间件错误 |
| 组件集成：字段与身份 | spec/status 隔离、私有凭据保留、dry-run 无持久化或数据面副作用；内部组件身份及开发模式例外、账号状态、角色和凭据摘要核验；公开响应及日志不暴露凭据、摘要或存储原始错误。最终用户和 Service Token 授权由 Gateway 测试覆盖 |
| 故障与并发 | 提交点前后崩溃、响应丢失、多实例竞争、迟到写入及恢复扫描；重复删除幂等，默认 finalizer 不启动清理，只移除本组件条目，不改写业务终态，物理删除遵循资源协议；失败不得自动放行或释放未知记录 |
| 部署与升级 | TLS 及证书轮换、存储故障与探针表现、进程退出与 Watch 重连、mapping 变更、备份恢复、版本回滚和容量上限 |

BuildResult 的接口与存储测试还须覆盖归属不符、发布未就绪、非法条目和合法空表。验证大小恰好为 5 MiB 的合法请求能完整写入，超限请求返回 413 且不留下部分结果。

以上是验收要求，不代表全部场景已有自动化覆盖或生产验证。Fake 不能证明 ES/etcd 的真实并发和迟到写入行为；性能、恢复时限与版本混跑须记录目标环境及实测结果。

<a id="待完善项"></a>

## 十一、当前限制与待完善事项

| 限制或缺口 | 影响与详细约束 |
| --- | --- |
| ES 资源无 Watch、工程数量为软配额 | 依赖分页查询，接受并发创建短暂超额；见 [存储路由](#存储路由)和 [用户工程数量配额](#user-project-quota) |
| 跨对象及跨存储操作非原子 | 等待、残留与迟到写入边界见 [Build 占用](#非-single-build-的-es-目标占用)、[Build 删除](#build-删除-finalizer)及 [Job 归档与删除](#历史-job-归档ebs-oldjobs) |
| 组件资源级最小权限尚未完成 | 组件证书不能替代细粒度授权，apiserver 不得暴露给不可信调用方；见 [内部 mTLS 认证与授权](#内部-mtls-认证与授权) |
| ES 持续就绪检查尚未实现 | 就绪不保证 ES 运行期可用；见 [探针与依赖故障](#探针与依赖故障) |
| 自动索引重建及业务数据迁移尚未实现 | 超出增量 mapping 更新范围的升级需另行制定方案；见 [历史数据与回滚边界](#历史数据与回滚边界) |

故障恢复、升级和容量的待验证项统一见第十章。

## 附录：实现与操作参考

以下目录和命令帮助定位实现及验证接口，不另行定义业务协议。部署步骤见 [Kubernetes 部署指南](../../../deploy/kubernetes/README.md)和 [Compose 说明](../../../hacks/README.md)。

### 项目结构

公共 API 路径相对于仓库根目录，其余路径相对于 `backend/ebs-apiserver`。

| 位置 | 职责 |
| --- | --- |
| `api/ebs/v1`、`api/iam/v1` | 公共类型、DeepCopy 和版本注册 |
| `cmd/app`、`cmd/mapping` | 服务启动装配与 mapping 维护命令，入口和信号处理位于 `cmd/main.go` |
| `pkg/apis` | 内部版本注册与业务校验；校验只依赖传入对象，不读取外部资源 |
| `pkg/registry` | REST storage、资源策略与 Hook；Hook 读取 Config/Project 并处理接口错误，再交给校验模块。公共装配位于 `ebs/scopedresource`，工程配额位于 `ebs/project/quota.go` |
| `pkg/iam` | 内部认证、注册与凭据管理，公开 IAM 资源存储位于 `pkg/registry/iam` |
| `pkg/server` | API 安装、作用域路由和 OpenAPI 装配；`defaults/` 保存内置 Config/Script |
| `pkg/storage/es`、`pkg/storage/esstore` | ES 客户端、mapping 能力及通用 REST storage |
| `hacks/` | 代码生成脚本 |

### 启动参数

入口为：

```text
backend/ebs-apiserver/cmd/main.go
```

本节为服务启动参数；独立维护命令的参数及退出码见 [Mapping 升级](#mapping-升级)。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--etcd-servers` | `http://etcd:2379` | etcd 地址 |
| `--secure-port` | `8443` | HTTPS 监听端口 |
| `--es-servers` | `http://elasticsearch:9200` | Elasticsearch 地址 |
| `--enable-iam` | `false` | 启用内置 User、MachineAccount API和凭据认证模块 |
| `--internal-client-ca-file` | 空 | 验证内部组件客户端证书的 CA bundle；非开发模式必填 |
| `--insecure-allow-unauthenticated-clients` | `false` | 仅隔离开发环境可启用；与内部客户端 CA 配置互斥 |

IAM 模块只增加 `--enable-iam` 这一项启动配置。User、MachineAccount索引名称、Argon2id参数、失败计数及锁定策略使用模块固定值；Elasticsearch连接复用`--es-servers`。

隔离本地开发示例（etcd、Elasticsearch 已启动，仅监听本机）：

```bash
cd backend/ebs-apiserver
go run ./cmd \
  --etcd-servers=http://localhost:2379 \
  --es-servers=http://localhost:9200 \
  --enable-iam \
  --bind-address=127.0.0.1 \
  --insecure-allow-unauthenticated-clients=true \
  --secure-port=8443
```

生产环境使用 `--internal-client-ca-file` 并配置服务端 TLS 证书，不启用上述开发选项；etcd 和 ES 的认证配置见 [Kubernetes 部署说明](../../../deploy/kubernetes/README.md) 与 [Compose TLS 部署说明](../../../hacks/README.md)。

### 镜像构建

Dockerfile 使用 Go 镜像编译、openEuler 镜像运行。构建上下文必须是仓库根目录，以包含公共 `api` 模块：

```bash
# 在 EulerMaker 仓库根目录执行
docker build -f backend/ebs-apiserver/Dockerfile -t ebs-apiserver:dev .
```

### API 示例

以下为直连 apiserver 的内部接口示例，不代表 Gateway 对外开放相同的写入或 Watch 能力。示例中的 `curl -k` 仅配合上述隔离本地开发模式；启用 mTLS 时应改用 `--cacert <服务端 CA> --cert <组件证书> --key <组件私钥>`，并使用证书覆盖的服务域名。

创建 Project 前，需已有启用 IAM 的服务、有效的 owner User `alice` 及可用配额，且 `Config/build-target` 包含示例 distro 和 arch。下列仓库 URL 是占位值，应替换为实际地址：

```bash
curl -k -X POST https://localhost:8443/apis/ebs/v1/projects \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "ebs/v1",
    "kind": "Project",
    "metadata": {
      "name": "openeuler-22-03-lts",
      "labels": {"ebs.io/member-user.alice": "owner"}
    },
    "spec": {
      "displayName": "openEuler 22.03 LTS",
      "description": "openEuler 22.03 LTS",
      "defaultRef": "refs/heads/master",
      "buildPayload": "debug_package: false",
      "distro": "openEuler-22.03-LTS",
      "buildArches": ["aarch64"],
      "packageRepos": [{
        "name": "gcc",
        "url": "https://example.com/src-openeuler/gcc.git",
        "ref": "refs/heads/master"
      }],
      "bootstrapRepos": [{
        "name": "base",
        "url": "https://repo.example.com/openEuler/22.03-LTS/OS/aarch64/"
      }]
    }
  }'
```

创建 Build。Snapshot 等派生对象由对应 Controller 按归属协议创建，无需手工创建：

```bash
curl -k -X POST https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "ebs/v1",
    "kind": "Build",
    "metadata": {"name": "123e4567-e89b-42d3-a456-426614174000"},
    "spec": {
      "buildType": "full",
      "publish": true,
      "arch": "aarch64"
    }
  }'
```

查询 Project 下的 BuildInfo、BuildGraph 和 RpmRepo：

```bash
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/buildinfos'
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/buildgraphs'
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/rpmrepos'
```

更新 Job 状态：

写入方先 GET 当前 Job，核对 UID、Runner 归属、当前状态及中止意图，再携带 `metadata.resourceVersion` 更新。以下 merge patch 仅示意已分配给 `runner-001` 的非终态 Job 进入 Running；不得借此修改分配或覆盖中止结果：

```bash
curl -k -X PATCH https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/jobs/job-001/status \
  -H "Content-Type: application/merge-patch+json" \
  -d '{
    "metadata": {"resourceVersion": "<resourceVersion from GET>"},
    "status": {
      "phase": "Running"
    }
  }'
```

使用 `PUT` 时应基于 GET 返回的完整对象修改 status，保留 UID、resourceVersion 及其它状态字段。冲突后重新读取并核对状态，不盲目重放旧请求；完整规则见 [Job 主动中止](#job-主动中止)。

Watch Job：

```bash
curl -k -N 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/jobs?watch=true'
```

Watch 全局 Job：

```bash
curl -k -N 'https://localhost:8443/apis/ebs/v1/jobs?watch=true'
```

Watch Runner：

```bash
curl -k -N 'https://localhost:8443/apis/ebs/v1/runners?watch=true'
```

按 label 查询 ES-only 资源：

```bash
curl -k --get \
  --data-urlencode 'labelSelector=arch=x86_64,channel in (stable,testing)' \
  'https://localhost:8443/apis/ebs/v1/builds'
```

分页查询 ES-only 资源：

```bash
curl -k --get \
  --data-urlencode 'limit=100' \
  'https://localhost:8443/apis/ebs/v1/builds'

# 使用上一页响应 metadata.continue 的原值请求下一页
curl -k --get \
  --data-urlencode 'limit=100' \
  --data-urlencode 'continue=<metadata.continue>' \
  'https://localhost:8443/apis/ebs/v1/builds'
```

按构建目标 label、phase 和 stage 查询 Build：

```bash
curl -k --get \
  --data-urlencode 'labelSelector=ebs.io/target-arch=x86_64' \
  --data-urlencode 'fieldSelector=status.phase=Processing,status.stage=build' \
  --data-urlencode 'limit=100' \
  'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds'
```

对象 GET/LIST 可用 `includeFields` 选择返回字段、`excludeFields` 隐藏返回字段，字段路径相对于单个对象，使用 JSON 字段名和点号分隔；两个参数同时出现时先选择再排除。例如：

```bash
curl -k --get \
  --data-urlencode 'includeFields=metadata.name,status.phase,status.stage' \
  --data-urlencode 'excludeFields=status.stage' \
  'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds'
```

此例的每个 Build 只返回 `metadata.name`、`status.phase` 和类型信息，List 顶层 metadata 保持完整。投影范围、ES 下推及回退规则见 [字段投影](#字段投影)。

所有 ES-backed 资源默认按创建时间倒序，因此通过 `ebs.io/target-arch` 完整指定构建目标后配合 `limit=1` 可以取得该 target 最新创建的 Build。Project status 不缓存最新 Build 或其状态，调用方应使用该查询读取最新 Build，并以返回对象的 `status` 为准。未完整限定 target 时，`limit=1` 只表示整个过滤结果中的最新一条，不表示每个 target 各返回一条。
