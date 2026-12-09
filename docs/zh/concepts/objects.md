# 资源与对象

中文 | [English](../../en/concepts/objects.md)

EulerMaker 用资源表示工程、构建请求、源码快照和执行任务。一个对象是某种资源的具体实例，例如工程 `demo` 下的一次 Build。

## 对象结构

资源通常由以下部分组成；并非每种资源都有全部字段。

| 字段 | 含义 |
| --- | --- |
| `apiVersion`、`kind` | 对象所属 API 版本和资源类型 |
| `metadata` | 名称、UID、作用域、标签、注解和版本等元数据 |
| `spec` | 配置或请求输入，例如构建架构与包选择 |
| `status` | 系统记录的当前阶段、结果和诊断 |

用户通过受支持的接口提交输入，控制器和 Runner 更新进度。不要通过手工修改 status 把失败任务标记为成功；状态与产物、仓库和下级任务之间有一致性要求。
Config 和 Script 保存集群级配置及执行脚本；RpmRepo 主要记录仓库处理结果，不能假定所有资源都允许任意修改 spec。

## 名称、UID 与作用域

名称用于定位对象，UID 用于区分同名对象的不同实例。删除后重新创建的同名对象不是原对象，不能把旧任务或文件直接归到新对象。

Snapshot、Build、BuildInfo、BuildGraph、RpmRepo 和 Job 归属于 Project，其 `metadata.namespace` 对应工程名。
Runner、Config 和 Script 是集群级资源。这里的工程作用域不是 Kubernetes Namespace。

例如，下面是工程内单个 Build 的资源访问路径：

```text
/apis/ebs/v1/projects/{project}/builds/{name}
```

实际可执行的操作由 Gateway 路由和调用身份决定。API Server 支持的内部操作不一定对外开放。

## 标签与注解

标签用于标识、查询或匹配对象。工程 owner、工程分类、Runner 资源池以及 Job 的包归属都有对应标签。
注解保存不用于通用标签选择的附加信息，例如 single 构建的 Git 引用覆盖。

系统标签可能参与权限或调度判断，不能作为普通备注随意修改。
拥有某个标签也不会自动获得权限；Gateway 会检查调用身份以及允许修改的字段。

## 版本与并发更新

`metadata.resourceVersion` 表示对象的版本。更新时使用已读取版本，可以检测读取后对象是否发生变化。
遇到版本冲突，应重新获取对象并检查差异，不能用旧副本覆盖其他用户或控制器的修改。

## 调谐与状态

提交 Build 后，控制器会反复读取资源并执行必要步骤，使构建向完成或失败状态推进。这种持续检查和推进称为调谐。
请求成功、对象进入 Running、构建进程退出以及结果可供下载分别发生在不同时间。

有条件字段的资源会通过 conditions 补充状态原因。判断停滞问题时，应同时查看 phase、stage、conditions 和关联资源，
而不是只看一个状态字符串。各资源的状态枚举并不相同，例如 Build 的成功阶段是 `Success`，Job 使用 `Succeeded`。

## 删除与清理

部分资源使用 finalizer 等待关联任务停止、文件清理或仓库清理完成后再删除对象。
对象带有删除时间但仍可查询，通常表示清理尚未结束。直接移除 finalizer 可能绕过清理，留下文件或运行任务。

中止构建与删除构建是不同操作。中止用于停止业务执行，删除还涉及数据保留和关联资源清理；Gateway 当前不开放 Project 删除入口。

## 接下来

- [工程](projects.md)
- [构建与状态](builds.md)
- 字段与规则：[数据模型](../design/data-models.md)、[标签约定](../design/labels.md)
