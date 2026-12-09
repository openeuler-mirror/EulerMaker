# 构建

中文 | [English](../../en/concepts/builds.md)

Build 表示在某个工程、某个目标架构上发起的一次构建。它记录包选择策略和是否发布等输入，
由系统创建源码快照、编排具体任务并汇总结果。一次 Build 可以涉及多个源码仓库、多个 spec 和多个 Job。

## 选择构建类型

| 类型 | 包选择方式 | 适用场景 |
| --- | --- | --- |
| `full` | 以工程全部软件包为构建范围 | 建立或验证完整软件包集合 |
| `incremental` | 根据基准快照的源码变化及历史失败结果选择种子，结合依赖关系推进 | 持续更新发行版软件包 |
| `specified` | 将指定的软件包作为种子，结合依赖关系推进 | 主动重建选定包及受影响部分 |
| `single` | 只构建明确选择的仓库中的 spec，不扩展工程下游构建集合 | 独立验证一个或多个包 |

single 可以选择多个包，不等于“只能构建一个软件包”。只有 single 且选择一个包时，才能使用 `ebs.io/git-ref` 覆盖主源码引用。
指定包名来自工程的 `packageRepos`，不是最终 RPM 文件名。

增量与指定增量首先选择种子及其直接下游，不把新选中的下游递归扩展为新的种子。
后续任务推进还取决于依赖解析、已有产物和构建结果，不能简单按输入包数预估 Job 数量。

## 构建与发布

非 single 构建默认启用发布，可以通过 `spec.publish=false` 只完成构建而不更新正式发布入口。
single 不填写 publish，也不创建 RpmRepo、生成新的过程仓或进行正式发布。

single 的构建依赖来自工程已有稳定发布入口及 Bootstrap 仓库。它适合验证所选包，不能替代需要逐步更新过程仓的发行版构建。

## 相关资源

| 资源 | 回答的问题 |
| --- | --- |
| Build | 本次构建选择了什么架构、范围和发布策略？整体推进到哪里？ |
| Snapshot | 本次使用哪些固定源码提交？ |
| BuildInfo | 哪些 spec 已准备、执行或失败？当前有哪些阻塞原因？ |
| BuildGraph | 构建依赖关系是什么？ |
| Job | 某次具体执行由哪个 Runner 负责，结果和日志在哪里？ |
| RpmRepo | 过程仓和正式发布推进到哪里？ |

BuildInfo 汇总构建业务结果，Job 记录一次执行。Job 进程结束后可能仍需上传日志和产物，
不能只凭容器退出码判断整次 Build 是否已完成。

## 理解构建状态

Build 通常经过 `Pending`、`Prepared`、`Processing`，最终进入 `Success`、`Failed` 或 `Aborted`。
Processing 还区分 `build` 和 `publish` 阶段。

查看结果时，应同时检查：

- Build 的 phase、stage 和 conditions，特别是构建与发布各自的结果。
- BuildInfo 中每个 spec 的准备、构建和安装验证结果。
- 相关 Job 的执行状态、脚本结果及日志。

非 single 构建即使存在失败 spec，也可能继续发布可用结果。当发布成功时，Build 可以显示 `Success/publish`，
同时 `BuildSucceed=False`。这表示发布流程完成，不表示所有软件包都成功。

安装验证失败与编译失败也应分别判断。界面可以显示构建已成功、安装验证失败，后端仍保留具体的安装结果和诊断。

## 等待、中止与重试

等待可能发生在源码解析、依赖准备、资源调度、上传或仓库发布阶段。遇到长时间无进展，应从 Build 条件和包级结果向下定位，
确认是没有可运行任务、没有合适 Runner，还是某次执行尚未结束。

中止通过受支持的构建或任务接口发起，由控制器与 Runner 收敛。中止请求被接受不表示所有容器和上传已经立即停止。
重新发起 Build 会重新确定输入；它与同一快照下的任务重试不是同一操作。

## 接下来

- [调度与执行](scheduling.md)
- [产物与仓库](artifacts.md)
- 实现细节：[Build Controller](../design/controller-manager~build-controller.md)、[BuildInfo Controller](../design/controller-manager~buildinfo-controller.md)
