# 概览

中文 | [English](../../en/overview/README.md)

EulerMaker 是面向 openEuler 及其衍生发行版的软件包构建系统。它把源码仓库、构建目标、依赖关系、执行资源和 RPM 产物组织为一套可查询的构建流程。
用户配置工程并发起构建，系统负责固定源码版本、安排构建任务、收集结果，以及在需要时发布软件仓库。

## 适用场景

- **维护发行版软件包集合**：按发行版和架构组织源码仓库，执行全量或增量构建。
- **验证软件包修改**：选择一个或多个包进行独立构建；仅选择一个包时，可以指定 PR 等完整 Git 引用。
- **建立门禁构建环境**：使用专用 Runner 资源池，隔离门禁任务与普通构建任务。
- **提供构建产物**：查看日志和 RPM 文件，为后续构建生成过程仓，或更新面向使用者的正式仓库。
- **对接自动化服务**：通过具有工程范围和操作权限的 Service 机器账号管理包列表、创建或中止构建。

## 核心能力

### 固定源码输入

[Snapshot](../concepts/sources.md) 记录构建采用的 Git 提交。对于依赖多个源码仓库的软件包，维护者可以通过
`.ebs-sources.yaml` 声明关联来源及导出方式。快照解析这些引用，执行时按已固定的提交准备源码。

固定 Git 提交并不意味着构建结果逐字节可复现。构建镜像、依赖仓库、外部下载内容和构建工具同样会影响结果。

### 按依赖推进构建

[Build](../concepts/builds.md) 表示一次构建请求。控制器解析 spec 和依赖关系，通过 Job 执行具体任务，
并将已完成的产物提供给后续构建使用。全量、增量、指定增量和 single 构建满足不同的包选择需求。

### 匹配执行资源

[Scheduler 和 Runner](../concepts/scheduling.md) 根据架构、运行类型、资源需求、标签和污点约束完成任务分配与执行。
构建优先级影响调度顺序；Docker 或 containerd 为默认 RPM 流程提供容器执行环境。

### 管理构建结果

[Artifact Manager](../concepts/artifacts.md) 保存日志和产物，生成构建过程仓及正式发布仓库。
RPM 签名与构建阶段文件签名可按部署需要独立配置。构建完成、产物上传完成和正式发布完成是不同的状态。

## 一次构建如何完成

```mermaid
flowchart LR
    P[工程配置] --> B[创建 Build]
    B --> S[Snapshot 固定源码]
    S --> I[BuildInfo 解析依赖与编排]
    I --> J[Job 调度到 Runner]
    J --> A[日志与产物]
    A --> R[过程仓]
    R --> I
    R --> F[按需正式发布]
```

这是非 single 构建的主要流程。single 构建使用已有发布仓库和 Bootstrap 仓库完成所选包的验证，不生成新的过程仓或正式发布。

用户可以在 Web 控制台中逐层查看 Build、包级结果和 Job 日志。提交请求成功仅表示资源已被接受，后续进度由控制器、调度器和 Runner 异步推进。

## 如何访问系统

Web 控制台和 ebsctl 通过 Gateway 访问资源 API。普通用户使用本地或 OAuth 账号登录；自动化客户端可以使用个人访问凭证或 Service 账号。
Runner 使用独立机器账号注册并接收任务。不同身份的适用范围见[身份与权限](../concepts/access-control.md)。

EulerMaker 使用 Kubernetes 风格的资源结构，但拥有独立的 API 和调度执行系统。EulerMaker 的 Job、Runner 和 Project 不等同于 Kubernetes Job、Node 或 Namespace；部署在 Kubernetes 上也不会自动将它们转换成这些对象。

## 使用边界

EulerMaker 主要围绕 RPM 软件包构建组织流程。spec、构建镜像、依赖仓库和目标架构需要由维护者提供并保持一致。
它不会自动修复软件包源码、补齐所有外部依赖或生成完整操作系统镜像。

源码构建会执行仓库中的脚本和 RPM 宏。生产部署需要受控网络、凭据管理及专用构建节点，
不能把开发用 Compose 环境直接当作面向不可信用户的隔离环境。

## 接下来

- 阅读[核心概念](../concepts/README.md)，了解资源之间的关系。
- 阅读[组件架构](../concepts/architecture.md)，了解控制面、执行面和数据服务。
- 按 [Kubernetes 部署说明](../../../deploy/kubernetes/README.md)或 [Compose 开发说明](../../../hacks/README.md)准备环境。
