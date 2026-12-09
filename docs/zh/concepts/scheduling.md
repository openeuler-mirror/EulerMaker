# 调度与执行

中文 | [English](../../en/concepts/scheduling.md)

Scheduler 决定 Job 在哪里执行，Runner 负责实际执行。一个任务能够运行，需要同时满足运行类型、架构、资源和调度约束。

## Runner

Runner 是注册到 EulerMaker 的执行服务，具有名称、架构、运行类型、资源容量和在线状态。
默认 RPM 构建通过容器类型的 Runner 使用 Docker 或 containerd 执行。

Runner 通过机器凭据换取自己的 Token，注册、发送心跳并读取已分配任务。它不会获得任意工程的通用用户权限。
新增执行机需要同时准备运行时、工作目录、网络连通性和机器身份。

## Job 的资源需求

Job 固定执行所需的镜像、脚本、payload、超时和资源需求。CPU、内存等需求来自构建资源配置，
Scheduler 根据 Runner 的可分配资源进行匹配。资源需求不足、Runner 离线或架构不符，都可能让任务保持等待。

增加优先级不能消除资源或标签约束。当前 Scheduler 不提供任务抢占，不能承诺高优先级任务会立即挤出正在执行的任务。

## 标签选择、污点与容忍

| 机制 | 作用 |
| --- | --- |
| Runner labels | 描述执行机属性或所属资源池 |
| Job nodeSelector | 要求 Runner 同时满足指定标签值 |
| Runner taints | 排斥不具备对应容忍的任务 |
| Job tolerations | 允许任务进入具有相应污点的执行机 |

容忍仅表示允许，不表示一定选择该 Runner；要把任务限定到某一资源池，还需匹配标签选择条件。
这些规则属于 EulerMaker 调度器，与部署 Runner 的 Kubernetes Pod 调度配置分开维护。

## 门禁资源池

门禁工程使用 `ebs.io/build-purpose=gating` 标记用途。系统将用途固定到 Build，并为其 Job 设置门禁资源池选择条件和污点容忍。

门禁 Runner 使用 `ebs.io/pool=gating` 标签及 `ebs.io/dedicated=gating:NoSchedule` 污点。
标签将门禁任务引导到指定池，污点阻止不具备容忍的普通任务使用该池。资源池标签需要由有权限的管理者维护。

## 优先级

Build 的 priority 传递给 Job，数值越高越优先参与调度。未指定时，社区工程默认 5，个人工程默认 0。
优先级只影响调度排序，不改变工程权限、资源需求或单个任务的执行时限。

## 从绑定到完成

Job 最初处于 Pending。Scheduler 成功绑定 Runner 后将其置为 Running，Runner 随后准备并执行任务。
因此 Running 可能表示任务已绑定，不能直接当作编译进程已经启动的证据。

Runner 还通过 stage 区分执行前准备、执行中和 PostRun。PostRun 用于处理执行后的结果、日志及产物上传。
上传恢复不等于重新编译；判断任务完成应结合 phase、stage 和结果，而不是只查看运行时容器。

## 执行环境边界

构建脚本和 RPM 宏会执行软件包提供的代码。Docker/containerd 提供执行环境，但不能仅凭“使用容器”认定已具备运行任意不可信构建的安全隔离。
Runner 的运行时访问、挂载、凭据和网络应由运维人员按部署模型配置。

## 接下来

- [产物与仓库](artifacts.md)
- [身份与权限](access-control.md)
- 运维配置：[Runner 使用说明](../../../backend/runner/README.md)
- 调度规则：[Scheduler 设计](../design/scheduler.md)
