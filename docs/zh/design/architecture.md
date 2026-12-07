# EulerMaker 架构设计

中文 | [English](../../en/design/architecture.md)

EulerMaker 将软件包构建组织为资源对象和异步控制循环。API 保存构建意图与状态，Controller 编排流程，Scheduler 分配执行资源，Runner 执行任务，源码与产物服务提供构建所需的数据。

本文说明系统级边界和完整构建链路。资源定义见[数据模型](data-models.md)，组件细节见文末阅读入口。

## 一、目标与原则

- **统一资源入口**：资源读写通过 API Server，业务组件不直接访问 etcd 或 Elasticsearch。
- **明确状态归属**：使用 metadata/spec/status 区分对象身份、输入与观测结果；各组件维护自身负责的状态，通过 API 协作。
- **异步推进与恢复**：list/watch 或周期性 list 驱动调谐，依靠条件写入、持久化检查点和幂等操作处理重复事件与重启。
- **控制面与数据面分离**：API 处理资源和调度信息，Git Server 提供源码服务，Artifact Manager 承载日志、RPM 和仓库正文，避免大文件经过资源代理链路。
- **固定构建输入**：快照记录源码提交，构建配置按阶段固化；不将固定源码等同于全部构建环境可复现。

## 二、整体架构

![EulerMaker 整体架构](../../assets/architecture.png)

图中箭头表示主要调用方向，不表示串行执行。Runner 连线汇总指向接入与制品服务：资源请求经 Gateway，日志、产物和文件签名请求直接访问 Artifact Manager。内网与外部节点均由 Runner 发起请求；图中的 arm64 / amd64 为节点示例，实际架构取决于构建镜像与运行环境。源码获取、上游仓库和文件持久化等辅助链路在下文说明。

三条主要链路分别是：

| 链路 | 路径与边界 |
| --- | --- |
| 资源控制 | 外部调用方和 Runner 经 Gateway 访问 API Server；Scheduler、Controller 在受控内部网络直连 API Server |
| 源码准备 | Controller 借助 Git Server 解析源码信息；业务容器按固定提交准备源码。按原站获取、LFS 和外部 Source/Patch 下载的规则由构建脚本定义 |
| 产物处理 | Runner 直接上传 Artifact Manager；RpmRepo Controller 提交物化与发布请求并查询结果；Artifact Manager 校验 Manifest 和 RPM 后执行数据操作 |

etcd 与 Elasticsearch 是分工不同的主存储，不是主库与搜索副本关系。Job、Runner 使用 etcd 的原生 resourceVersion 和 list/watch；其余资源使用 Elasticsearch 的 CRUD、分页查询和周期性 list，不模拟 watch。产物正文及其私有元数据由 Artifact Manager 持久化，不写入资源存储。

## 三、组件与状态归属

| 组件 | 负责的决策或事实 |
| --- | --- |
| Gateway | 外部身份认证、授权、公开读取边界、限流与资源代理 |
| API Server | 资源校验、默认值、条件写入、子资源及持久化；IAM 账号与凭据一致性 |
| Build Controller | 构建阶段推进，创建 Snapshot、BuildInfo、非 single 的 RpmRepo，汇总 Build 结果 |
| Snapshot Controller | 固化源码引用的解析结果 |
| BuildInfo Controller | 依赖解析、构建集、Job 派发和结果回填；持久化 BuildGraph 检查点 |
| RpmRepo Controller | 过程仓输入批次、发布检查点、仓库状态及清理协调 |
| Job / Runner Controller | Job 生命周期与历史处理、Runner 可用性判定 |
| Scheduler | 选择 Runner，写入 Job 分配状态 |
| Runner | 注册心跳、执行已分配任务、日志产物上传、执行结果回写和恢复 |
| Git Server | Git 仓库缓存、引用解析和源码查询服务 |
| Artifact Manager | 日志与文件接收、Manifest 封账、可选签名、仓库物化和发布激活 |

Project 是发行版构建环境和业务归属边界。Build、Snapshot、BuildInfo、BuildGraph、RpmRepo、Job 归属于 Project；Runner、Config、Script 为集群级资源。IAM 使用独立 API group。字段与作用域的完整定义见[数据模型](data-models.md)。

BuildGraph 由 BuildInfo Controller 维护，不增加独立控制器。日志和产物集合的事实来源是 Artifact Manager 的 Manifest，执行进度的事实来源是 Job；两者不能相互替代。Artifact Manager 不写业务 API 对象，Controller 不扫描其内部目录。

前端和 ebsctl 是 Gateway 与产物 API 的客户端。可选的 [Release Management](release-management.md) 经 Gateway 同步工程软件包列表，不把外部发行版清单格式引入核心构建流程。

## 四、一次构建的完整链路

![一次构建的完整链路](../../assets/build-lifecycle.png)

1. **接收构建意图**：用户通过 Gateway 创建 Build。API Server 校验输入，Build Controller 按阶段准备派生资源，构建目标以 Project 和架构区分。
2. **固定源码与环境输入**：Snapshot Controller 解析源码引用并记录提交；Build Controller 读取 `Config/build-target` 选择镜像并固化到 BuildInfo。其他输入的固化时机见 [Build Controller](controller-manager~build-controller.md)。
3. **解析与派发**：BuildInfo Controller 保存依赖图，选择可执行的软件包，读取 `Config/build-resource` 和选定 Script，创建 Job。源码获取与默认 RPM 行为见 [Script](data-models~script.md)。
4. **调度与执行**：Scheduler 分配 Runner；Runner 通过自身范围的 list-watch 接收任务，准备 payload 和脚本后启动业务容器，持续采集日志。
5. **封账与结果回写**：执行结束后 Runner 进入 PostRun，完成日志、产物和 Manifest 封账，再回写最终 Job 状态。构建结果、安装检查结果与上传结果分别处理，上传重试不重新构建。
6. **推进过程仓**：非 single 构建中，RpmRepo Controller 查询成功 Job，冻结批次并请求 Artifact Manager 物化。Artifact Manager 校验输入，生成不可变版本；Controller 确认结果后提升过程仓指针，供后续依赖构建使用。
7. **发布与收口**：构建和输入消费收敛后，非 single 按策略发布或跳过发布，Build Controller 汇总结果。single 不创建 RpmRepo，也不通过本轮过程仓和发布流程收口。

“构建结束”“任务成功”“仓库发布成功”是不同结论。非 single 的部分软件包失败不必然阻止正式发布；`publish=false` 可以保留过程仓而跳过正式发布。精确状态与门禁见 [BuildInfo Controller](controller-manager~buildinfo-controller.md)、[Build Controller](controller-manager~build-controller.md)和 [RpmRepo Controller](controller-manager~rpmrepo-controller.md)。

## 五、一致性与信任边界

### 异步一致性

- **对象替换与并发更新**：UID 区分同名重建对象，resourceVersion 保护并发写入。结果未知时确认完整意图，不能只换版本号重放旧决策。
- **持久化先于外部副作用**：过程仓与发布检查点确认写入后才能提交外部请求；恢复时复用冻结输入，避免重新选批造成分叉。
- **执行与上传分离**：已确认执行结束的 Job 从本地完成记录和上传回执继续后处理，不能因上传中断重复执行构建。
- **删除是协作协议**：先停止生产、排空在途操作，再清理输入和仓库，最后移除所属组件的 finalizer。业务终态不代表删除已完成，也不能绕过删除确认。

通用队列与写入确认模型见 [Controller Manager](controller-manager.md)，业务检查点及停止顺序由各组件设计定义。用户中止是逻辑状态变化，不承诺进程即时停止或回滚已激活的仓库。

### 身份与访问

外部用户、自动化客户端和 Runner 通过 Gateway 访问资源。Gateway 负责用户及机器身份授权；API Server 负责完整业务校验。公开资源读取、管理权限和 Runner 自身范围访问的具体规则见 [Gateway](ebs-gateway.md)。

Scheduler、Controller 和 Gateway 使用内部组件身份连接 API Server。**当前已实现客户端证书认证，但尚未按组件划分资源和操作权限**，不能把 mTLS 认证等同于最小权限授权。API Server 和内部 IAM 接口必须限制网络可达范围；开发环境关闭客户端证书校验的配置不适用于生产。详细限制见 [API Server 内部认证与授权](ebs-apiserver.md#内部-mtls-认证与授权)。

Artifact Manager 经 Gateway 校验调用身份，各接口还执行自身的授权规则。普通上传与构建阶段签名不能使用同一概括：构建文件签名还检查 Job 身份、Runner 绑定、运行状态及 Project 条件，见 [Artifact Manager](artifact-manager.md)。Runner 不向业务容器暴露机器账号凭据，构建阶段签名通过受控代理调用。

构建容器可执行包仓库提供的代码，应与控制面隔离部署。运行时 socket、持久化目录和网络访问需要部署侧保护，运行时 namespace 不等于安全隔离。

## 设计取舍

| 选择 | 解决的问题 | 代价与约束 |
| --- | --- | --- |
| 状态调谐与持久化检查点 | 组件重启或调用超时后可根据事实继续推进 | 必须区分请求失败与结果未知；状态收敛有延迟，不能承诺外部副作用恰好一次 |
| API Server 统一资源写入 | 集中校验、条件更新和字段语义，隔离业务与存储实现 | API 可用性影响控制面推进；跨对象、跨存储仍依赖业务协议，不构成全局事务 |
| etcd 与 Elasticsearch 分工 | 活动 Job/Runner 使用 Watch，其他资源使用查询和分页 | Controller 同时维护事件与轮询恢复路径；不能假设所有资源都支持同样的查询、Watch 或版本排序 |
| Artifact Manager 使用本地文件系统 | 通过硬链接、原子替换组织产物与仓库 | 依赖文件系统及单写者边界，扩容、备份和副本共享须单独设计，不能直接替换为对象存储 |
| 构建文件签名同步返回 | 构建脚本直接消费结果，不增加持久化签名任务 | 请求中断由构建侧重传；不缓存结果，也不保证重复签名得到相同字节 |

以上是当前实现选择，不是通用技术优劣排序。新增能力先在所属组件明确输入、状态所有权、失败确认和恢复边界，再扩展 API。

## 运行与交付边界

- **就绪不等于业务可用**：分别核对进程启动、缓存同步和外部依赖；例如 Artifact Manager 的探针不代表运行期存储及签名服务始终可用，Release Management 就绪不表示每个绑定已同步成功。
- **恢复不等于无损升级或任意降级**：发布时检查字段、Mapping、磁盘记录、Script 和组件间协议是否配套；回滚需确认旧版本能读当前数据，不能仅回退镜像。
- **备份有多个事实来源**：etcd、Elasticsearch、Git 镜像及制品目录的恢复边界不同。跨存储一致性与恢复时间须通过部署演练验证，不从单组件重试机制推导整体 SLA。

具体操作以[部署指南](../../../deploy/kubernetes/README.md)为准；组件文档保留自身就绪、停止、持久化和验收约束，不复制整套安装步骤。

## 六、当前限制与阅读入口

- **内部最小权限尚未完成**：组件证书认证已存在，操作授权仍依赖后续实现和当前部署网络限制。
- **不能从重试能力推断多副本安全**：各组件的活动实例、共享存储和恢复边界分别定义；例如 RpmRepo Controller 当前仅保证单活动实例。
- **固定源码不保证可复现构建**：Script、镜像、依赖仓库和外部下载内容仍可能变化。
- **控制面状态不是外部副作用的即时证明**：进程停止、文件封账、发布激活和删除各有独立确认点。

| 需要了解 | 文档 |
| --- | --- |
| 对象字段、标签与配置 | [数据模型](data-models.md)、[标签](labels.md)、[Config](data-models~config.md) |
| API、认证与授权 | [API Server](ebs-apiserver.md)、[Gateway](ebs-gateway.md) |
| 源码与依赖编排 | [Git Server](git-server.md)、[Snapshot Controller](controller-manager~snapshot-controller.md)、[BuildInfo Controller](controller-manager~buildinfo-controller.md) |
| 调度和执行恢复 | [Scheduler](scheduler.md)、[Runner](runner.md)、[Script](data-models~script.md) |
| 产物与发布 | [Artifact Manager](artifact-manager.md)、[RpmRepo Controller](controller-manager~rpmrepo-controller.md) |
| 部署约束和操作步骤 | [Kubernetes 部署设计](kubernetes-deployment.md)、[部署指南](../../../deploy/kubernetes/README.md)、[Compose 开发环境](../../../hacks/README.md) |

部署命令、端口、证书配置和存储卷参数以部署指南及随仓配置为准，不在架构文档中维护第二份清单。
