# 概念

中文 | [English](../../en/concepts/README.md)

本节介绍 EulerMaker 的核心对象、它们之间的关系，以及影响构建行为的规则。
建议先阅读[组件架构](architecture.md)，了解各组件的职责与协作方式。

## 基础模型

| 主题 | 内容 |
| --- | --- |
| [组件架构](architecture.md) | 控制面、Runner、源码和产物服务如何协作 |
| [资源与对象](objects.md) | metadata、spec、status、作用域与异步调谐 |
| [工程](projects.md) | 发行版、架构、软件包集合、依赖仓库与工程配置 |

## 构建流程

| 主题 | 内容 |
| --- | --- |
| [源码与快照](sources.md) | Git 引用、固定提交、多源码清单与 source_plan |
| [构建](builds.md) | 构建类型、BuildInfo、BuildGraph、Job 与状态判断 |
| [调度与执行](scheduling.md) | Runner、资源需求、优先级、标签及门禁隔离 |
| [产物与仓库](artifacts.md) | 日志、上传清单、过程仓、发布仓与签名 |

## 访问边界

[身份与权限](access-control.md)介绍用户、个人访问凭证、Runner/Service 账号、工程成员关系和工程数量配额。

文中的资源名对应 EulerMaker API。相同名称在 Kubernetes 或其他系统中可能有不同含义，不能直接套用其他系统的操作命令或权限规则。
