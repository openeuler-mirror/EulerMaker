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

当 ref、commitID、refFrom 全部省略时，继承 Snapshot 主包的有效分支引用（packageRepos.ref 优先，否则使用已冻结的 Snapshot.defaultRef），只接受合法的 refs/heads/...。主包为标签、PR 引用或没有分支上下文时，须显式配置关联来源。显式引用或继承分支不存在均报错，不回退；解析出的 commit 持久化后不再跟随分支变化。

## 从清单选择关联源码版本

`refFrom` 与 `ref`、`commitID` 互斥，清单仍使用 `version: 1`。跟随 kernel 打包分支的示例：

```yaml
version: 1
sources:
  - name: kernel-package
    url: https://atomgit.com/src-openeuler/kernel.git
  - name: kernel
    url: https://atomgit.com/openeuler/kernel.git
    refFrom:
      source: kernel-package
      manifestSource: kernel
exports:
  - source: kernel
    archive:
      path: kernel.tar.gz
      prefix: kernel
```

`refFrom.source` 必须是 `main` 或已声明的来源；`manifestSource` 是该来源根目录 `.ebs-sources.yaml` 中要选择的来源名称，采用与来源名相同的规则（1–63 个小写字母、数字、连字符或下划线，首尾为字母或数字），不能为 `main`。声明顺序不限，同一清单内允许依赖链，拒绝未知来源、自引用及循环依赖。没有 exports 的 kernel-package 仅提供版本信息，不会导出到 RPM SOURCES。

先固定提供版本的来源提交，再读取该提交的清单（最多 64 KiB）。清单存在时必须通过完整校验，并包含指定来源。所选来源必须直接声明 `ref` 或 `commitID`，两者都有时优先 commitID，不能再使用 refFrom。所选来源与消费方的 URL 经 Git 客户端规范化后必须指向同一仓库；不同托管站点不会自动视为同一仓库。不导入提供方的其他来源或 exports，也不递归解析所选来源。

只有确认 `.ebs-sources.yaml` 不存在，才回退读取固定的根目录 `SOURCE`。清单非法、找不到指定来源、URL 不匹配或读取失败都直接报错，不回退。SOURCE 必须是不超过 4096 字节的普通 Git blob，不能为符号链接或目录。去除首尾空白后支持完整 40 位小写 SHA、完整 `refs/...` 引用、分支或标签简写。简写同时匹配分支和标签时失败；不支持 4–40 位纯十六进制简写、HEAD、revision 表达式或变量展开。

Snapshot 将选出的版本持久化为不可变的 `sources[name].refValue`，再固定目标提交。清单记录 source/manifestSource，来源状态记录提供方提交；重试及重启复用这些检查点，Runner 只消费最终固定计划。新 Snapshot 可取得新版本，本功能不监听变化，也不自动触发重建。

部署时更新 API Server、Controller Manager 及 Gateway 的接口定义。已移除 `refFrom.path`，现有声明需改为 `manifestSource`；不增加清单版本，Runner 的执行计划格式不变。当前 kernel 仓尚无清单时继续从 SOURCE 读取；以后添加包含对应直接来源的清单后即可删除 SOURCE。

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

无需为工程或软件包配置 Git LFS。默认脚本检出固定提交后，逐仓识别 LFS 文件，在复制源码或执行 `exports` 前下载真实内容。
`.gitattributes` 标记 LFS 文件，`.lfsconfig` 可指定 LFS 服务地址；否则从该仓库的 `origin_url` 推导。使用 LFS 的构建镜像须安装 `git-lfs` 并能访问对应服务。

当前清单不支持递归读取其他清单、自动初始化 Git submodule 或执行任意源码准备命令。
它也不接管 spec 中所有远端下载；额外下载内容是否固定，仍取决于软件包的打包方式。

## 接下来

- [构建](builds.md)
- [产物与仓库](artifacts.md)
- 完整格式与约束：[多源码清单与脚本消费](../design/data-models~script.md#8-多源码清单与脚本消费)
