# 组件架构

中文 | [English](../../en/concepts/architecture.md)

EulerMaker 将资源管理、任务执行和文件服务分开部署。用户请求先成为持久化资源，再由控制器持续推进；源码、日志和 RPM 文件由专门的数据服务提供。

## 控制面

| 组件 | 职责 |
| --- | --- |
| Gateway | Web、CLI 和外部客户端的资源入口，处理认证、授权及请求限流 |
| API Server | 校验和保存资源，提供查询及状态更新接口 |
| Controller Manager | 推进快照解析、构建编排、结果汇总、仓库发布和资源清理 |
| Scheduler | 为尚未绑定的 Job 选择满足约束的 Runner |

控制器通过资源状态协作，不依靠一个长连接请求完成整次构建。组件重启后会根据持久化状态继续处理未完成工作。
这不表示每个执行步骤都能从任意位置续跑；源码准备失败后的重新执行通常需要重新准备源码。

## 执行面与数据服务

| 组件 | 职责 |
| --- | --- |
| Runner | 接收已分配的 Job，执行任务、上报状态并上传日志和产物 |
| Git Server | 同步 Git 对象，解析引用，提供源码查询与克隆入口 |
| Artifact Manager | 接收日志和产物，维护上传清单，物化 RPM 仓库并发布正式版本 |

Runner 的资源请求经过 Gateway，文件正文直接访问 Artifact Manager。
执行时的源码地址取决于服务访问模式：内部模式使用配置的 Git Server 入口，外部模式使用源仓库地址，均保留固定提交。
无清单包启用旧有 LFS 路径时仍按固定 src-openeuler 包仓库地址拉取，详见 [Script 契约](../design/data-models~script.md)。

## 用户入口与扩展

Web 控制台用于工程、构建、日志和运维管理；ebsctl 提供命令行入口。
可选的 Release Management 组件从发行版清单同步工程包列表，通过 Gateway 使用 Service 身份执行更新，
不参与 Job 调度或源码编译。

## 数据保存在哪里

| 数据 | 保存位置 | 访问特点 |
| --- | --- | --- |
| Job、Runner | etcd | 支持 List/Watch |
| 工程、构建、快照等其他业务资源及 IAM 对象 | Elasticsearch | 使用 List/Get 查询 |
| Git 仓库 | Git Server 持久化目录 | 保存 Git 对象，不等同于 LFS 对象缓存 |
| 日志、产物、仓库文件 | Artifact Manager 持久化目录 | 通过文件和仓库服务访问 |

备份数据库不能替代 Git 和产物目录的备份。部署时需要同时规划资源数据、文件数据和组件配置的持久化。

## 与 Kubernetes 的关系

EulerMaker 可以使用 Kubernetes 部署组件，也提供 Compose 开发环境。其资源 API、控制器和 Scheduler 属于 EulerMaker 自身。
Runner 通过 Docker/containerd 客户端管理构建容器，不能仅根据 Kubernetes Pod 是否运行来判断某个 EulerMaker Job 是否完成。

## 接下来

- [资源与对象](objects.md)
- [调度与执行](scheduling.md)
- [部署说明](../../../deploy/kubernetes/README.md)
- 实现细节：[架构设计](../design/architecture.md)
