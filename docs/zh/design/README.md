# 设计文档

设计文档面向开发和维护人员，说明组件为何这样协作，以及实现必须保证的状态、一致性和恢复约束。了解系统用途请先读概览，理解用户可见行为请读概念。

## 按业务链路阅读

| 环节 | 设计入口 |
| --- | --- |
| 整体边界与对象关系 | [架构](architecture.md)、[数据模型](data-models.md)、[标签](labels.md) |
| 接收请求与权限校验 | [Gateway](ebs-gateway.md)、[API Server](ebs-apiserver.md) |
| 固定源码输入 | [Snapshot Controller](controller-manager~snapshot-controller.md)、[Git Server](git-server.md) |
| 编排构建与依赖 | [Build Controller](controller-manager~build-controller.md)、[BuildInfo Controller](controller-manager~buildinfo-controller.md)、[BuildResult](data-models.md#build-result) |
| 分配和执行任务 | [Scheduler](scheduler.md)、[Runner 核心设计](runner.md)、[构建脚本](data-models~script.md) |
| 汇集产物与发布 | [RpmRepo Controller 核心设计](controller-manager~rpmrepo-controller.md)、[Artifact Manager](artifact-manager.md) |
| 生命周期维护 | [Job Controller](controller-manager~job-controller.md)、[Runner Controller](controller-manager~runner-controller.md) |
| 工程同步与管理入口 | [Release Management](release-management.md)、[前端](frontend.md)、[ebsctl](ebsctl.md) |

Runner 和 RpmRepo Controller 在同一文件内先介绍核心设计，再集中提供详细契约与验收参考。先读正常流程和关键不变量，再按问题查阅详细接口、故障分支和验收矩阵。其他组件仍保留完整单篇文档，可从其职责、状态机和主流程章节开始阅读。

## 公共规则的维护位置

| 规则 | 唯一主说明位置 | 组件文档保留什么 |
| --- | --- | --- |
| 资源字段、作用域和结果含义 | [数据模型](data-models.md)、`api/ebs/v1`、`api/iam/v1` | 消费哪些字段、拥有哪些写入职责 |
| 对象标签及编码 | [标签](labels.md) | 本组件的选择器和身份核验用途 |
| 队列、轮询、公共客户端与写入确认 | [Controller Manager](controller-manager.md) | 业务特有的恢复意图和分支 |
| Script 选择及构建输入输出 | [Script](data-models~script.md) | Runner 的执行机制、Controller 的派发时机 |
| 产物服务端协议与持久化 | [Artifact Manager](artifact-manager.md) | 调用方的检查点、请求时机与错误决策 |
| 服务发现及构建配置对象 | [Config](data-models~config.md) | 配置如何影响组件行为 |

组件特有的并发、权限、幂等和删除约束必须保留。跨文档简述边界后链接主说明，不复制完整字段表和错误矩阵。

## 核心设计的组织方式

组件主文档按以下顺序组织；篇幅较短的组件可以合并相邻章节，不为模板新增空章节：

1. **职责与边界**：谁调用它，它拥有哪些状态，哪些工作交给其他组件？
2. **核心流程**：一条正常业务链路如何完成？用流程图串联关键动作。
3. **状态与数据**：状态分别表示什么，哪些数据必须持久化？
4. **一致性与故障恢复**：重复请求、并发、重启和删除时必须维持什么不变量？
5. **安全与运行边界**：信任哪些输入，何时就绪，升级、停止、备份和恢复有什么前提？
6. **详细参考与验收**：接口、配置、错误分支和验证场景在哪里？哪些能力尚未实现或尚未验证？

在职责或核心流程之后，用简短段落说明关键选择及代价，例如为何采用调谐而非串行调用、为何选择单活动实例。只记录影响实现的取舍，不补写完整提案流程或历史方案流水账。

完整请求样例、错误分支表、配置和测试矩阵放在同一文档后部的详细参考分区，不为这些内容另拆文件。OAuth、签名、多源码等已实现能力归入认证、上传或执行流程，不持续追加“补充方案”。测试说明记录故障场景与关键不变量，不逐行复述实现；没有测试或部署验证记录时，不写成已经通过。

公共 Go 类型及生成的 OpenAPI 是字段结构参考；设计文档解释字段语义、写入归属和协议约束，不追求复制全部类型声明。规则变化时同步更新实现、生成结果、主说明及调用方引用，不能以文档为由忽略实现差异。

### 能力状态与演进

- **当前限制**：已经采用的边界及业务影响，例如单活动实例、软配额和非原子跨存储操作。
- **待实现**：尚不存在的能力及其前置条件；已完成的实施步骤删除或改成现行契约。
- **待验证**：实现已存在，但真实环境、安全边界、容量或故障恢复尚缺验证证据；明确验证条件，不与缺功能混写。
- **升级与回滚**：说明涉及的 API、持久化格式、凭据或脚本变化，以及旧版本是否能读取新数据；未验证回滚时不承诺可直接降级。

性能和恢复时间区分设计目标、配置默认值与实测结果。目标值必须注明待验证条件，不作为已达成的 SLA。章节调整保留仍被引用的链接锚点。

## 部署与操作

部署步骤和操作命令以 [Kubernetes 部署指南](../../../deploy/kubernetes/README.md)、[Compose 开发环境](../../../hacks/README.md)及 [ebsctl 使用说明](../../../tools/ebsctl/README.md)为准。部署架构的设计约束见 [Kubernetes 部署设计](kubernetes-deployment.md)。不在各组件设计中复制安装步骤。
