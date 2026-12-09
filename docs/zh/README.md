# EulerMaker 文档

中文 | [English](../en/README.md)

EulerMaker 用于组织 openEuler 及衍生发行版的软件包构建，从 Git 源码准备到 RPM 构建、日志查看和仓库发布。

## 阅读文档

| 文档 | 适合解决的问题 |
| --- | --- |
| [概览](overview/README.md) | EulerMaker 提供什么能力，一次构建如何完成？ |
| [概念](concepts/README.md) | 工程、快照、构建、任务和仓库分别代表什么？ |
| [Architecture (English)](../en/design/architecture.md) | 英文架构说明与完整构建链路 |
| [Kubernetes 部署](../../deploy/kubernetes/README.md) | 如何部署组件、配置网络与存储？ |
| [Compose 开发环境](../../hacks/README.md) | 如何启动本地开发环境？ |
| [ebsctl](../../tools/ebsctl/README.md) | 如何通过命令行访问系统？ |
| [版本说明](../../CHANGELOG.md) | 升级有哪些功能、接口和配置变化？ |

初次使用建议先阅读概览，再依次了解[工程](concepts/projects.md)、[源码与快照](concepts/sources.md)和[构建](concepts/builds.md)。
运维人员还应了解[组件架构](concepts/architecture.md)、[调度与执行](concepts/scheduling.md)和[身份与权限](concepts/access-control.md)。

## 实现与设计

概念文档解释使用系统所需的模型和行为。需要了解字段校验、控制器状态机或恢复机制时，可继续阅读
[设计文档入口](design/README.md)，按业务链路找到核心设计与详细参考。

## 文档维护

在 `docs/` 中修改文档，新增页面时同步更新对应阅读入口。提交前检查内容、链接和格式；
设计文档的组织方式与维护约定见[设计文档入口](design/README.md)。
