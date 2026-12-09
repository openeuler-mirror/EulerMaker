# 源码与快照

中文 | [English](../../en/concepts/sources.md)

源码引用描述“希望读取哪个版本”，Snapshot 则保存“本次构建实际采用哪个提交”。
分支会继续移动，快照中已解析成功的提交不会因此改变。

## 主源码引用

工程软件包条目可以指定固定的 `commitID` 或完整 Git `ref`。同时提供时以固定提交为准；没有包级引用时，使用工程的 `defaultRef`。
引用应使用完整形式，例如 `refs/heads/master` 或 `refs/tags/v1.0.0`，而不是省略前缀的分支名。

single 构建仅选择一个包时，可以通过 `ebs.io/git-ref` 注解覆盖主包引用，用于验证 PR 等版本。
该覆盖不自动传播到关联仓库；关联源仍按自己的清单声明解析。

## Snapshot 保存什么

Snapshot 保存主包输入、固定提交以及关联源码的解析结果。控制器分阶段解析并持久化结果，
只有所需主包和关联源全部就绪后，才允许相应包进入后续构建派发。

Snapshot 进入 Active 表示本轮解析已收敛，其中仍可能有不可重试的包级错误。判断某个包能否构建，还需检查它的源码结果，不能仅看快照整体阶段。

Snapshot 固定的是源码版本，不是所有外部依赖的完整副本。远端仍需能提供目标 Git 对象和 LFS 内容；
无法取得固定提交时应明确失败，而不是改用远端最新版本。

## 多源码清单

包维护者可在主仓库根目录添加 `.ebs-sources.yaml`。清单描述关联仓库及其版本，并定义要放入 RPM SOURCES 的目录或归档。
`main` 是主源码的保留名称，不需要在 `sources` 中重复声明。

下面是格式示例，URL、引用和归档名需要替换为软件包实际值：

```yaml
version: 1
sources:
  - name: library
    url: https://example.org/team/library.git
    ref: refs/heads/master
exports:
  - source: library
    archive:
      path: library-1.0.tar.gz
      prefix: library-1.0
  - source: main
    subdir: patches
    directory: source-patches
```

示例将关联源码打包为带顶层目录的归档，并将主仓库的 patches 内容导出到 source-patches 目录。
`archive.path` 必须与 spec 期望的实际文件名一致，清单不会展开 `%{version}` 等 RPM 宏。
导出文件不能覆盖主包中已经存在的同名文件。

关联源必须显式指定 commitID 或完整 ref，至少提供一个；两者同时提供时以 commitID 为准，不继承主包分支。维护分支变化时，需要同步检查清单中每个关联来源。

## 清单与执行计划

| 输入情况 | Job 执行方式 |
| --- | --- |
| 没有清单 | 不携带 `source_plan`，按顶层源码地址和固定提交走原有准备流程 |
| 有清单，仅导出 main | 携带计划，检出主包后执行导出 |
| 有清单，含关联源 | 携带计划，准备所有来源后执行导出 |
| 有空清单 | 仍携带计划，不自动触发旧包名适配或额外目录打包 |

清单是维护者提交的声明，`source_plan` 是控制器根据快照生成的固定执行输入。
运行时不重新解析分支来替换计划，也不允许通过工程 buildPayload 注入自己的计划。
有清单时，源码准备失败不会回退到无清单路径。

## Git LFS 与支持边界

构建配置可为包启用 `use_git_lfs`。在计划路径中，该开关作用于主包和全部关联来源：先检出并核验固定提交，再下载 LFS 内容，最后导出。
构建镜像必须安装 Git LFS，且能够访问各来源指定的 LFS 服务。清单本身不会自动开启该选项。

当前清单不支持递归读取其他清单、自动初始化 Git submodule 或执行任意源码准备命令。
它也不接管 spec 中所有远端下载；额外下载内容是否固定，仍取决于软件包的打包方式。

## 接下来

- [构建](builds.md)
- [产物与仓库](artifacts.md)
- 完整格式与约束：[多源码清单与脚本消费](../design/data-models~script.md#8-多源码清单与脚本消费)
