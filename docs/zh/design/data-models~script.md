# Script 数据模型与使用约定

## 1. 职责与更新模型

Script 管理可执行脚本；`Config/build-target` 管理镜像，`Config/build-resource` 管理资源需求。`Project.spec.buildPayload` 和 `BuildInfo.spec.buildPayload` 中的 `rpmbuild_script` 选择全局脚本；Job 通过 `spec.scriptRefs` 记录创建时观察到的 Script 元数据。对于 CT 构建，Runner 将 JSON 格式的 Job payload 写成 `/workspace/payload.json`，由脚本读取。

Script 的 spec 只包含 `content`，支持原地修改，通过 `resourceVersion` 防止并发覆盖，不另设 revision 对象或历史内容存储。Job 记录创建时观察到的名称、UID 和 resourceVersion，但不固定内容版本。Runner 缓存匹配该观测值时复用内容；不匹配时 GET 当前 Script。

BuildInfo Controller 从空对象组装 Job payload，只下发已识别的配置和派生字段；`buildPayload` 中的其他自定义字段不会自动提供给 Script。

### 源码输入与获取

所有构建类型统一传递 `origin_url`、`origin_ref`、`clone_url` 和 `commit_id`，来自 Snapshot 的固化输入及解析结果，不从用户 buildPayload 透传。`origin_ref` 优先取对应包的 `spec.packageRepos[].ref`，为空时取 `spec.defaultRef`，保留完整 `refs/...`；仅配置 commit 且没有引用时为空字符串。它用于向脚本提供引用上下文，不代表固定 commit 一定属于该分支，也不能将 tag 或 PR ref 当作分支名。Runner 按 [地址解析规则](runner.md)生成本地 payload.json；脚本使用其中的 `clone_url` 获取源码并检出固定 `commit_id`。缺失、非法或无法获取固定提交时明确失败，不回退远端默认分支或动态引用。

携带 `source_plan` 时，默认脚本按[多源码流程](#8-多源码清单与脚本消费)逐源拉取固定提交。未携带计划的原有主包路径先执行 `git clone --no-checkout`；本地不存在目标 commit 时，执行 `git fetch --no-tags origin <commit_id>`，最多尝试 3 次，失败后间隔 2 秒再试，再执行 detached checkout。获取成功仍依赖远端允许按 SHA 读取且保留目标对象，本流程不提供远端 commit 保留能力。

源码复制到 `rpmbuild/SOURCES` 和 `SPECS` 后，脚本安装构建依赖、完成下述软件包源码适配，再以容器内 root 身份清空 `/workspace/source` 的内容（含 `.git` 等隐藏文件），保留空目录。退出时再次清理，覆盖克隆失败、源码适配失败、后续构建失败和可处理的 INT/TERM；清理失败记录错误但不覆盖原执行结果。不跟随源码目录或其内部的符号链接，不删除构建目录和产物。SIGKILL、容器或宿主机故障无法保证执行退出清理，仍由 Runner 工作目录回收兜底。

PR 引用在 Snapshot 阶段解析，完整引用保留在 Job payload 的 `origin_ref` 中，不额外携带 `build_type`。默认脚本在 `load_payload` 中将该字段读取为同名 shell 变量，缺省或空字符串保持为空，非字符串报错，不将字段内容作为 shell 代码执行。默认脚本不使用 `origin_ref` 替代 `commit_id` 检出源码；自定义 Script 应遵循相同的固定提交契约，实际检出的 commit 可记录到日志。

下载 Source/Patch 时，默认脚本先执行 `rpmspec -P`。展开后的 HTTP(S) URL 若仍包含 `%{...}` 形式的未展开宏，则记录警告并跳过该项，继续处理其他下载；URL 编码如 `%20` 不受影响。`rpmspec` 执行失败及正常 URL 的下载失败仍使脚本失败，不回退原文解析。跳过下载不保证构建成功：所需源文件若未由源码仓库等途径提供，后续构建仍会报告缺失。

### 软件包源码适配

本节的临时包名适配仅用于未携带 source_plan 的任务；携带计划时不执行这些适配，也不读取 SOURCE 推导引用。新任务应使用[多源码清单与脚本消费](#8-多源码清单与脚本消费)，包仓库需随组件升级迁移清单。

默认脚本按 `package_name` 内置以下规则，不增加 Project 或 Job API 字段。适配在构建依赖安装后、Source/Patch 下载前执行，生成的压缩包写入 `rpmbuild/SOURCES`，普通软件包不受影响。

| 包仓库 | 源码准备 |
| --- | --- |
| `kernel` | 从当前固定提交的 `SOURCE` 读取内核引用，拉取 `https://gitcode.com/openeuler/kernel.git`，生成包含 `kernel/` 顶层目录的 `kernel.tar.gz`；存在 `patches/` 时生成 `patches.tar.bz2`。`origin_url` 包含 `kunpengcompute` 时跳过此适配。 |
| `kata-containers`、`kata-containers-go` | 按 `origin_ref` 拉取 `https://atomgit.com/src-openeuler/kernel.git`，读取其 `SOURCE` 并生成内核包；同样按 `origin_ref` 拉取 `https://atomgit.com/src-openeuler/kata_integration.git`，将仓库内容打包到展开后的 `Source0` 文件名；将当前包已检出的固定提交内容打包到 `Source1` 文件名。两个 Kata 压缩包均不附加仓库名顶层目录。 |
| `kuasar` | 按相同方式准备内核包；将当前固定提交的源码打包为包含 `kuasar-openeuler/` 顶层目录的 `kuasar-openeuler.tar.gz`，排除 spec 文件。 |

压缩源码时排除 `.git*`。Kata 的 Source 文件名通过 `rpmspec -P` 展开宏后提取，必须为有效的 `.tar.gz` 文件名且不能相互覆盖或覆盖内核包；不能解析时明确失败。内核 `SOURCE` 支持分支、标签、完整引用和 commit；短 SHA 使用完整克隆后解析，其余引用使用浅 fetch，不执行 `SOURCE` 内容。

Kata 的内核、Source0 和 Source1 归档全部生成并放入 SOURCES 后，移除工作目录中的 `SOURCES/kata_integration_clone`。部分 Kata spec 通过该文件是否存在选择 `%prep` 路径；移除后使用已有归档，避免再次联网克隆并依赖旧的 `spec_branch` 环境变量。只移除构建目录中的副本，不修改主包 checkout 或归档中的源码；准备失败时不移除，其他包不受影响。

关联的 `src-openeuler/kernel`、`kata_integration` 使用完整 `origin_ref`，不擅自转换 PR 引用或回退默认分支。引用为空、非法或远端不存在时构建失败；PR 构建因此要求关联仓库也存在同名 ref。当前包始终复用 Snapshot 固定提交的 checkout，不按 `origin_ref` 重新拉取；关联仓库与内核 `SOURCE` 的动态引用未纳入 Snapshot 固定，重试时可能漂移。构建容器必须能访问上述源站，内核 patches 打包还要求安装 `bzip2`。

适配使用独立临时目录，并在成功或失败退出时删除，不将关联仓库留在 SOURCES 中。SIGKILL 等不可处理故障由 Runner 工作目录回收兜底。

### 构建环境参数

`BuildInfo.spec.buildPayload.macros` 存在时原样下发为 Job payload 的 `macros`。默认脚本要求字符串数组；未配置、null 或空数组不修改用户宏文件，其他类型明确失败。每项作为 RPM 宏文件正文原样写入并追加换行，不补 `%define`/`%global`、不排序或去重，也不通过 shell `eval`/`source` 执行；空字符串和多行宏保持原义。

脚本在安装依赖和解析 spec 前，将宏追加到 `/root/.rpmmacros`，保留镜像已有宏，并在已有内容与新宏之间补换行。非 root 构建在用户创建后、执行 `rpmbuild` 前，将同一份宏追加到 `/home/eulermaker/.rpmmacros` 并调整文件归属。因此 root 执行的 `dnf builddep`、`rpmspec -P` 和实际构建用户执行的 `rpmbuild` 都加载项目宏；同名定义遵循 RPM 加载顺序，spec 内定义仍可覆盖它们。宏本身可能包含 RPM shell/Lua 展开，不应视为不可执行的普通数据；管理面解析风险边界见 BuildInfo Controller 设计的 21.1 节 BI-02。

默认 `rpmbuild` 脚本读取 Job payload 中的 `preinstall` 字符串数组（来自已固化的 `BuildInfo.spec.buildPayload`），使用 Job 配置的 RPM 仓库先执行 `dnf install`，再执行 `dnf builddep`。未配置、值为 null 或数组为空时跳过预装；其他非数组值或包含空包名时构建失败。此能力只处理工程级预装列表，不解释旧架构的 `exclude_*` 条件规则。

`BuildInfo.spec.buildPayload.use_kmod_libs` 是包仓库名列表。BuildInfo Controller 仅为匹配仓库的 Job 写入 `use_kmod_libs: true`；默认脚本在 `dnf builddep` 之后、`rpmbuild` 之前从相同 RPM 仓库安装 `kmod-libs`。未命中时 Job 不带此字段，脚本跳过安装。

`BuildInfo.spec.buildPayload.use_git_lfs` 是包仓库名列表，命中时 Job 携带 `use_git_lfs: true` 与 `package_name`。该开关可与 `.ebs-sources.yaml` 并存：携带 source_plan 时，先按计划检出固定提交，再对 main 和所有关联源码执行 LFS 下载，随后按 exports 打包，详见[多源码流程](#8-多源码清单与脚本消费)。未携带计划的旧主包路径从固定地址 `https://atomgit.com/src-openeuler/${package_name}.git` 获取源码，检出 Snapshot 的 commit_id 后执行 `git lfs pull`，非命中 Job 使用 clone_url。启用该开关时构建镜像必须预装 Git LFS；无法获取该 commit 或 LFS 对象时明确失败，不切换引用。

`BuildInfo.spec.buildPayload.use_root` 也是包仓库名列表。命中时 Job 携带 `use_root: true`，默认脚本直接以 root 运行 `rpmbuild -ba`；未命中时，在安装构建依赖和准备源码后，将 `/workspace/rpmbuild` 交给 `eulermaker` 用户，并以该用户运行 `rpmbuild -ba`。执行 `rpmbuild` 前，脚本为实际构建用户写入 Maven `settings.xml`：root 使用 `/root/.m2`，普通构建使用 `/home/eulermaker/.m2`；默认将全部 Maven 仓库请求转向华为云镜像，本地仓库位于对应的 `.m2/repository`，目录归构建用户所有。其他准备、产物拷贝和安装检查步骤仍以 root 运行。构建镜像需提供 `useradd` 和 `runuser`。

`BuildInfo.spec.buildPayload.use_xz` 也是包仓库名列表。命中时 Job 携带 `use_xz: true`；默认脚本在执行 `rpmbuild` 前，将 `SOURCES` 下每个非隐藏目录另打包为同名 `.tar.xz`，未命中时打包为 `.tar.gz`，原目录不删除。构建镜像需提供 `tar`，使用 `use_xz` 时还需提供 `xz`。

`BuildInfo.spec.buildPayload.unuse_gcc_secure` 也是包仓库名列表。命中时 Job 携带 `unuse_gcc_secure: true`；默认脚本通常在预装包及 `dnf builddep` 前从 Job 仓库安装 `gcc_secure`，但该标记为 true 或 `package_name` 为 `gcc-10` 时跳过。`package_name` 始终由 BuildInfo Controller 从包仓库名写入，`gcc-10` 例外只在脚本中判断。

默认脚本在 payload 校验后、准备源码和安装依赖前，将 `spec_file_name` 写入容器内的 `/.build.command`，权限设为 `0644`，供 root 和非 root 构建用户读取。`gcc_secure` 使用该文件与 `%gcc_secure_exclude` 匹配，沿用旧架构按 spec 文件名排除的规则；文件内容不是包仓库名，也不是待执行的 shell 命令。

缓存未命中时，尚未拉取脚本的 Job 可以使用更新后的内容；缓存命中时复用先前拉取的内容。已经启动的执行尝试使用本地副本，不热更新。同一 Build 的不同 Job，以及同一 Job 的不同执行尝试，可能使用不同内容，不承诺历史脚本可重放。

### 构建阶段文件签名

文件签名在 spec 的构建步骤或 `brp-ebs-sign` 中触发，必须在 RPM 打包前完成；不是 PostRun 的 RPM 封账签名。采用 [Runner 第十三章](runner.md#十三构建阶段文件签名代理) 的薄代理契约：构建侧客户端读写文件、重试及校验结果，Runner 只经当前 Job 的 Unix Socket 添加身份并流式转发。

Runner 将客户端挂载到 `/run/ebs-signing/client.py`。默认 Script 在 `dnf builddep` 完成后、执行 `rpmbuild` 前安装适配的 `brp-ebs-sign`，保留文件选择和调用参数语义，将文件提交改为调用该客户端；不要求修改 kernel spec 的正常调用位置。客户端使用 Python 3 标准库，root 与 `runuser` 启动的非 root 构建均使用固定路径，不依赖敏感环境变量。自定义 Script/构建镜像也需使用同一调用契约。

类型与密钥名只在 `brp-ebs-sign` 中维护，映射见 [Artifact Manager 19.2](artifact-manager.md#192-授权与策略配置)，Runner 不重复定义。客户端只在完整核验响应后交付 `<原文件>.sig`，脚本确认本次调用成功后才消费并按约定替换原文件；任何失败退出非零，使当前构建步骤失败，不把权限拒绝、服务未启用或重试耗尽当作成功。保留实际文件权限，不发送空文件探测权限，不伪造旧的 `/lkp/scheduled/job.yaml`，也不在构建容器注入 Runner Token 或 Signatrust 配置。

默认 `rpmbuild` 的临时兼容代码由 `BEGIN/END temporary signing compatibility` 注释隔开，直接安装 `/usr/lib/rpm/brp-ebs-sign`，不修改上游源码仓库。保留 `--efi`、`--kernel`、`--module`、`--ima-digestlist` 参数与 `.sig` 输出约定，EFI 解压和重新压缩、模块筛选及替换仍由原 spec 和源码脚本负责；模块输入必须为未压缩的 `.ko`。

对 kernel 已知的 `openEuler_check_EBS_perm` 空文件探测宏，仅修改本次构建的 spec 副本，使其选择远程签名路径，不发送假模块。宏内容不符或重复时明确失败；不强制开启 spec 原有的签名条件，也不跳过 Artifact Manager 对每个真实文件的授权。旧的 `brp-digest-list` 自动触发条件尚未迁移，本兼容层只支持已触发的 `--ima-digestlist` 调用。

兼容脚本调用前删除遗留 `.sig`，失败时清理输出、返回 1，并写入 `/workspace/rpmbuild/.file-signing-failed`。即使旧并行调用脚本吞掉退出码，默认 Script 也会在收集 RPM 前检查该标记并使构建失败，不回退为未签名构建。

对本次构建副本中的已知 `SOURCES/sign-modules-openeuler`，兼容层去掉签名输出的 `/dev/null` 重定向，保留客户端错误；
将每批并发调整为最多 8 个模块，与 Artifact Manager 的默认并发对齐；Runner 不额外限制签名并发。开始时打印模块总数，每批全部成功后打印累计完成数/总数。
逐个等待子进程并汇总退出码，任一签名或替换失败则等待本批其它任务结束后退出，不再派发下一批；修正批次边界，确保最后一个模块参与签名。
未识别的脚本内容明确报错，不做静默或部分替换；不修改上游仓库。原有模块筛选及签名检查仍保留。

已有部署须更新 `Script/rpmbuild` 内容；apiserver 初始化只创建缺失的默认对象，升级或重启不会覆盖已有脚本。Runner、Script 和 Artifact Manager 须配套更新。自动化测试覆盖参数映射、root/非 root 调用、探测宏及失败收敛；真实 EFI/KO/IMA 文件和 Signatrust 联调仍需验收。

## 2. 资源与 API

新增集群级 `ebs/v1 Script`、`ScriptList`，复数 `scripts`，通过 Elasticsearch 持久化。所有 Project 共用同一组脚本，不设置 namespace，也不设 Project 覆盖或 `default` 保留作用域。

```yaml
apiVersion: ebs/v1
kind: Script
metadata:
  name: rpmbuild
spec:
  content: |
    #!/bin/bash
    set -euo pipefail
    # 示例入口；具体构建工具由镜像提供。
    exec /usr/local/bin/build-rpm --config /workspace/payload.json
```

接口路径：

```text
GET/POST     /apis/ebs/v1/scripts
GET/PUT/PATCH/DELETE /apis/ebs/v1/scripts/{name}
```

删除请求可携带 `DeleteOptions.preconditions.uid` 和 `preconditions.resourceVersion`，对象已变化时返回 409，避免误删同名重建或更新后的脚本；不携带前置条件也允许删除。apiserver 不按脚本名称限制删除；前端不提供默认 `rpmbuild` 的删除入口。删除不会检查历史 Job 引用，引用该脚本且尚未成功拉取内容的 Job 可能执行失败。

提供集群级列表，不注册 `/status`。不自动回收脚本；前端删除操作由运维人员显式确认，且不会阻止已引用该脚本的 Job 后续读取失败。

apiserver 校验：

- `content` 为非空 UTF-8 文本，不允许 NUL，不设独立正文大小上限；不规范化换行或尾部空白。apiserver 使用通用请求体大小限制（当前默认 3 MiB），经 Gateway 访问还受其请求体限制。
- `content` 第一行必须以 `#!` 开头并指定非空的绝对解释器路径，例如 `#!/bin/bash`；解释器及其依赖由构建镜像提供。
- PUT/PATCH 允许更新脚本正文和允许修改的 metadata，更新时遵循现有 `resourceVersion` 冲突检查。
- 对象名称必填，使用 DNS subdomain 格式，集群内唯一；不允许设置 `metadata.namespace` 或 `generateName`。

脚本正文不存放密码、Token、私钥等凭据；凭据沿用独立的任务凭据机制，不通过脚本分发。

## 3. 选择与 Job payload

Project 可在 `spec.buildPayload` 中配置 `rpmbuild_script: custom-script`，只表示全局脚本名称，不定义 Project 私有脚本。Build Controller 创建 BuildInfo 时原样复制 `buildPayload`；Project 后续修改不影响已创建 BuildInfo。

BuildInfo Controller 在每轮新 Job 派发前校验已固化的 `BuildInfo.spec.buildPayload`：YAML 无法解析、顶层不是 map、`rpmbuild_script` 非字符串或不是合法 DNS subdomain 名称，均先持久化 `BuildPayloadInvalid=True/reason=BuildPayloadParseFailed` 以停止派发；message 写具体字段与错误，不回显完整 payload。然后按父 Build 中止路径的分页与批次规则，对已有非终态 Job 尽力发送 `/abort`；所有可见 Job 已尝试后写 `phase=Failed`，不等待 Job 终态、不以中止成功为前提，也不确认未决 Job 创建。已启动的 Job 仍可能继续运行，其最终结果不再回填。父 Build 随之进入 `Failed/build`，未终态的 RpmRepo 进入 `release.phase=Failed` 并停止后续过程仓和发布动作。同一 BuildInfo 即使输入后来被修改也不恢复派发，Project 配置修复仅作用于新创建的 BuildInfo。空 buildPayload 或未配置/配置空字符串的 `rpmbuild_script` 仍固定使用全局 `rpmbuild` 脚本。校验通过后，同一轮 reconcile 首次需要创建 Job 时 GET 对应 Script，并将响应的 name、UID、resourceVersion 复用于本轮后续新 Job 的 `spec.scriptRefs`（当前写入一个元素）；下一轮重新读取。Script GET 暂时失败不视为配置错误，确认已存在 Job 时不需要读取 Script。`rpmbuild_script` 由控制器解析为 Job 的 `spec.scriptRefs`。已创建 Job 的名称不因 Project 配置变化而改变；脚本内容乃至同名对象本身可以在执行前变化。

```yaml
spec:
  runtime: ct
  scriptRefs:
    - name: rpmbuild
      uid: 61304b92-72cf-4a41-8bf7-8e0a9d14f6a5
      resourceVersion: "v1:12:3"
```

`scriptRefs` 是创建时的观测记录，不是内容锁定。数组为空时使用镜像入口；非空时按顺序拉取所有脚本，第一项为主脚本和容器入口，其余脚本供主脚本调用。脚本名称不能重复。Runner 缓存未命中后 GET Script，不要求响应的 UID 或 resourceVersion 与观测值相同。Script 删除后同名重建，也可被尚未拉取脚本的 Job 使用。

## 4. Runner 拉取与执行

首版支持 CT executor。Scheduler 不读取脚本，调度规则不变；其他 executor 收到要求执行脚本的 Job 时明确返回不支持，不将正文当作宿主机命令执行。

Runner 接受已绑定给自己的 Job 后、启动业务容器前：

1. `scriptRefs` 为空时不拉取脚本，沿用镜像入口；非空时依次以每个引用的 name、UID、resourceVersion 检查 Runner 进程内缓存。同名缓存条目的 UID 和 resourceVersion 均匹配时复用，未命中时经 Gateway GET `/apis/ebs/v1/scripts/{name}` 获取当前内容。
2. 校验响应 GVK、name、namespace 为空、UID、resourceVersion 和内容限制（包括 shebang）。任一不符均禁止执行；响应的 UID/resourceVersion 可以与 Job 中的观测值不同。缓存使用实际响应元数据，下次遇到旧观测值会再次 GET。
3. 在该 Job 的工作目录下，将每个脚本写入 `scripts/{name}`，使用临时文件后原子替换；与 payload 分开保存，并设置 `0555` 权限。工作目录挂载于 `/workspace`，脚本路径为 `/workspace/scripts/{name}`，拒绝覆盖该目录的额外挂载。所有脚本成功拉取后才启动容器。
4. 容器入口明确设置为 `/workspace/scripts/{scriptRefs[0].name}`，清空镜像默认 CMD 参数，执行时按 shebang 启动容器内的解释器；不通过宿主机解释或执行脚本。需要覆盖镜像 ENTRYPOINT，而不只是向镜像追加 CMD。非空脚本数组与 `runtimeSpec.command/args` 同时设置时视为配置错误，不静默选择其中一个。
5. 脚本读取 `/workspace/payload.json`，按现有约定输出产物、日志和退出码；沿用 Job 超时、中止、产物上传及清理流程。

拉取和重试消耗 Job 既有执行期限，不重新计算超时；等待期间响应中止。启动容器前仍检查取消及 Job 绑定状态。拉取本身不新增 Job phase/stage。

缓存仅存在于 Runner 进程内，不持久化到磁盘；重启后重新 GET。相同 Script 名称但 Job 指定的 UID 或 resourceVersion 改变时重新 GET。成功拉取后本次执行不再刷新内容。

| 场景 | Runner 行为 |
|------|-------------|
| 网络失败、超时、429、5xx | 在 Job 剩余期限内指数退避重试，初始 1 秒、上限 30 秒，加抖动；超时后按现有 Job 超时规则结束 |
| 404、401/403、响应格式错误 | 明确失败并记录错误，不回退到镜像入口或其他脚本 |
| shebang 指定的解释器缺失、脚本无法执行或退出非零 | 按现有执行失败规则处理，不自动回退到其他解释器 |
| 中止或执行 context 取消 | 停止拉取/执行，沿用现有中止流程，不继续重试 |

拉取或校验失败时通过现有 Job 执行错误记录原因，不打印脚本正文。缓存不提供历史内容恢复能力。BuildInfo Controller 创建的构建 Job 写入一个脚本引用；其他 Job 可以使用空数组并沿用镜像入口。

## 5. 权限

Gateway 负责身份与操作权限校验，Script 访问不按 Project 成员关系过滤；apiserver 负责 Script 对象校验。

| 身份 | 权限 |
|------|------|
| Ops、Admin | 创建、读取、列表、更新全局脚本正文和允许的 metadata；删除脚本 |
| 普通登录用户 | 读取、列表全局脚本，不能写脚本；修改 Project 的脚本选择仍遵循 Project 更新权限 |
| 匿名调用方 | 不允许访问 |
| BuildInfo Controller 内部服务身份 | 按名称读取全局脚本，并将其元数据写入 Job |
| Runner 机器身份 | 读取、列表全局脚本，不能写脚本 |
| Service 机器身份 | 禁止读取和写入脚本 |
| Scheduler | 无新增权限 |

全局脚本向已认证 User（含 Ops/Admin）和 Runner 开放读取，不得存放 Project 私有数据或凭据。Service Token 不允许访问，返回 403；匿名请求及无效 Token 返回 401，读写统一使用已认证限流。读取脚本不授权执行任意 Job，Job 执行仍受已有绑定检查约束。

## 6. 初始化与落地范围

apiserver 内置 `rpmbuild` Script 模板，在服务就绪前初始化同名全局对象，无需命令行参数。仅在对象不存在时创建，已存在时不覆盖运维修改；升级脚本通过 PUT/PATCH 更新原对象完成。真实入口需与构建镜像的工具及 payload 契约匹配，不能直接把第 2 节的示例当作可用默认脚本。

当前已实现 Script 公共类型、deepcopy/OpenAPI、apiserver 接口、ES 存储、内容校验、更新冲突检查、内置 `rpmbuild` 初始化、Gateway 权限及前端运维脚本管理；BuildInfo Controller 已将创建时观察到的 Script 元数据写入新 Job 的 `scriptRefs`。Runner 已支持按该引用缓存或拉取脚本、校验内容并作为 CT 容器入口执行。

后续接入范围：

1. ebsctl 增加 Script 资源映射。
2. 补齐 Gateway HTTP 集成和异常中止场景测试。

## 7. 创建 Job 时的组合

接入 Script 后，BuildInfo Controller 创建新 Job 时：

1. 直接使用已固化的 `BuildInfo.spec.image`，见 [Config 构建流程](data-models~config.md#25-构建流程)。
2. 读取 `Config/build-resource`，按表级默认值、spec 软件包、架构逐字段解析，见 [Config 构建资源内容](data-models~config.md#3-构建资源内容)。
3. 解析 `buildPayload.rpmbuild_script`，未配置时选用 `rpmbuild`，读取 Script 并构造单元素 `scriptRefs`，见第 3 节。
4. 配置解析成功后，将镜像、资源需求、脚本观测信息和 payload 写入同一个 Job 创建请求；解析或读取错误时不派发该新 Job。
5. 已存在 Job 沿用，不因配置更新重写；创建结果未知时先确认原写入意图。

镜像在创建 BuildInfo 时固化，同一 Build 的全部 Job 使用相同镜像引用；资源需求和脚本观测信息在创建 Job 时记录，不提供跨对象原子快照。脚本正文在 Runner 执行前拉取，更新生效边界见第 1 节。具体权限、初始化和错误规则以各资源文档为准。

## 8. 多源码清单与脚本消费

公共类型、清单校验、Snapshot 解析、Job source_plan 准入、Build/BuildInfo 消费、Runner 地址转换及默认 rpmbuild 多源码准备均已实现。启用仍需更新运行中的 Runner 和 Script，并由包维护者提交清单、验证真实 RPM 构建。

### 8.1 目标与边界

一个 RPM 包可以由主包仓库和多个关联 Git 仓库共同构建。源码关系由包维护者在仓库中声明，Snapshot 固定全部提交，Runner 只解析访问地址，默认 rpmbuild 脚本按计划获取源码并处理 exports 后执行 RPM 构建。不在通用 rpmbuild 脚本中维护 kernel、Kata、kuasar 等包名分支，也不要求关联仓库跟随主包的 PR 引用。

首版范围：

- 主包仓库仍由 Project 的 PackageRepo 配置选择，spec 发现仍限于主包仓库，不从关联源码导入其他 spec 或构建节点。
- 关联 Git 来源直接声明 commitID 或完整 ref，由 Snapshot 固化最终提交；不读取 `SOURCE` 等文件推导版本，不支持递归加载关联仓库的清单、任意命令或模板表达式。
- 不新增独立 API 资源。扩展 Snapshot 的包级状态及 Job JSON payload，Project 不复制源码清单。
- Git 源码准备作为默认脚本中的前置步骤，与 RPM 构建在同一个业务容器内串行执行，不新增准备容器；不承诺整个构建离线。DNF 安装依赖、spec 中未纳入清单的 HTTP Source/Patch 下载仍按现有流程执行。
- 本文固定源码输入，不固定当前可更新的 Script 内容、构建镜像 digest、构建依赖及工具链，因此不宣称产物字节级可复现。

职责分工：包仓库维护声明；[Snapshot Controller](controller-manager~snapshot-controller.md#十二多源码解析)固定全部输入；[Build Controller](controller-manager~build-controller.md#多源码增量种子)比较完整源码输入；[BuildInfo Controller](controller-manager~buildinfo-controller.md#多源码任务下发)下发计划；[Runner](runner.md#十四多源码地址解析)转换访问地址；rpmbuild 脚本负责拉取、固定提交检出、exports 处理及后续构建。共享字段见[数据模型](data-models.md#多源码快照与任务计划)，Git Server 不解释打包规则。

### 8.2 包仓库源码清单

清单固定为根目录 `.ebs-sources.yaml`，不提供 Project 级路径覆盖。文件不存在表示没有关联源或额外导出；存在但内容非法必须失败，不当作未配置。只接受普通 Git blob，不跟随符号链接读取清单。

以下为 Kata 的示意，分别使用固定提交和分支引用；URL、引用及归档名称由包维护者填写，示例 SHA 为占位值，使用时须替换为真实完整提交：

```yaml
version: 1
sources:
  - name: kernel
    url: https://gitcode.com/openeuler/kernel.git
    commitID: "0123456789abcdef0123456789abcdef01234567"
  - name: integration
    url: https://atomgit.com/src-openeuler/kata_integration.git
    ref: refs/heads/openEuler-24.03-LTS-Next
exports:
  - source: kernel
    archive:
      path: kernel.tar.gz
      prefix: kernel
  - source: integration
    archive:
      path: kata-integration-1.2.tar.gz
  - source: main
    archive:
      path: kata-containers-1.2.tar.gz
```

#### 来源与引用

- `version` 首版仅接受整数 `1`；拒绝未知字段、重复 YAML key、多文档及别名展开，解析失败报告包级错误。
- `main` 为保留来源，指 Snapshot 已固定的主包仓库，不得在 `sources` 重复声明。关联来源 `name` 必须唯一，采用 DNS1123 label 格式，最多 63 字符。
- 每个关联来源必须提供 `url`，`commitID` 与 `ref` 至少一个非空；沿用 PackageRepo 语义，允许同时配置，两者都配置时优先使用 commitID，ref 仅作上下文。指定 commit 不可获取时不能回退 ref；两个字段只要填写就必须通过格式校验。
- `commitID` 为完整 40 位小写十六进制 SHA-1，不接受短 SHA；`ref` 必须为合法完整 `refs/...`，可使用分支、标签或 PR 引用，不接受短名称、refspec、通配符、revision 表达式或前后空白。不继承 Project.defaultRef、主包 origin_ref 或 Build 的 git-ref annotation。
- 清单不支持 `refFrom`，按未知字段拒绝；来源之间不存在版本解析依赖，不需要拓扑排序或读取额外引用文件。
- URL 沿用 Git Server 支持的受控仓库协议和凭据机制，不允许内嵌密码、Token、任意 Git remote helper 或本地路径。不在清单、Snapshot 或 Job 保存私钥。
- 同 URL 的不同来源可固定不同 commit；身份为“包名 + 来源名”，不能仅按 URL 合并或沿用主仓库跨包 commit 冲突规则。脚本在各 Job 私有工作目录中按来源隔离 checkout，首版不增加跨 Job 源码缓存。

Build 的 PR annotation 只影响 `main`。若要同时测试关联仓库的 PR，由维护者在清单中显式填写该 PR 的完整 ref 或 commitID，不自动复制主包 PR 编号。ref 在 Snapshot 中解析并持久化为 commit 后不再跟随 PR 更新；新 Snapshot 可重新解析该 ref。

#### 导出与布局

每个 `exports` 条目指定 `source`，可选 `subdir`（缺省为仓库根），以及互斥的 `directory` 或 `archive`：

- `directory`：将该目录的内容复制到 `SOURCES` 下指定的相对目录。
- `archive.path`：`SOURCES` 下的相对文件路径；根据 `.tar`、`.tar.gz`、`.tar.xz`、`.tar.bz2` 后缀推导归档格式，不单独配置 format；其他后缀拒绝。
- `archive.prefix`：归档成员的顶层相对目录；省略时直接打包目录内容。`subdir: patches` 配合 `prefix: patches` 可生成内核 patches 包。
- 可选 `exclude` 为相对所选 subdir 的文件或目录路径列表，按路径组件匹配自身及后代，不支持 glob、正则或 shell。例如 kuasar 可排除明确的 spec 文件。Git 元数据 `.git` 始终排除，不跟随 gitlink，不额外执行 submodule 初始化。

清单不解析 spec 的 `%{version}` 等宏；输出名必须为明确字面量，由维护者保持与 `Source0`、`Source1` 一致。这样 Snapshot 不需要执行 RPM 宏即可固化输出计划。

所有路径必须规范化为相对 POSIX 路径，拒绝绝对路径、反斜杠、空组件、`.`、`..` 和 NUL。省略 subdir 表示仓库根，不能使用 `..`。拒绝重复输出、目录与文件的祖先/后代冲突，以及对 `.git`、准备阶段内部文件的覆盖。

主包 spec 和普通文件仍按现有规则分别复制到 SPECS/SOURCES；导出目标与这些文件冲突时也失败，不静默覆盖。仓库应删除将被清单生成的重复归档。源码中符号链接不得导致读写越出所选源码树；归档可保留树内相对链接，不跟随链接读取外部文件。

首版不支持递归清单、Git submodule、任意下载 URL 或自定义准备命令。声明清单的包若需要这些能力，必须明确失败并提示暂不支持，不能产生缺内容的归档。Git LFS 按下述固定提交准备流程下载，不新增清单字段。

#### 固定限制

首版采用内部常量，不新增命令行配置：清单最大 64 KiB；每包最多 16 个关联来源、32 个导出；路径最大 512 字节。超限按包级输入错误处理。读取 Git 输出遇到截断不得继续解析；对源码体积和准备耗时另外受 Job 磁盘资源、执行超时与取消控制，不只依赖清单大小限制。

### 8.3 脚本消费与软件包迁移

默认 rpmbuild 脚本直接读取 `/workspace/payload.json` 中的 source_plan，按以下顺序执行，不请求服务配置、不持有 Runner 机器凭据，也不重新读取仓库清单来覆盖计划：

1. 读取 version、manifest_present、sources 和 exports；携带计划时，未知版本、缺失固定提交或尚未转换的逻辑 clone_url 必须明确失败，不能忽略计划后回退旧包名适配。API Server 负责完整输入校验，脚本保留执行所需的格式检查与文件系统安全检查，不通过 eval 或拼接 shell 执行清单值。
2. 使用各来源的 clone_url 拉取固定 commit_id，detached checkout 后核验实际 HEAD 与计划完全一致。main 放在 `/workspace/source`，关联源及中间输出放在本 Job 的 `/workspace/.ebs-sources` 下并按来源名隔离。不得按 origin_ref、远端默认分支或 SOURCE 重新选版本；指定提交无法获取时失败，不切换到另一个提交。
3. 校验源码树的符号链接和文件类型；声明清单时拒绝 submodule。Job 设置 use_git_lfs=true 时，对 main 和所有关联来源下载该固定提交的 LFS 内容；清单本身不隐式开启 LFS。下载完成后再次检查源码完整性、subdir、符号链接及输出冲突，不能仅依赖准入时对路径字符串的校验。声明清单但未启用 LFS 时，若仍有指针文件则明确失败并提示启用开关。
4. 将主包 spec/普通文件分别复制到本 Job 的 SPECS/SOURCES 暂存目录，按 exports 生成目录或归档，检查与主包已有文件的冲突后再发布准备结果。归档过滤 Git 元数据，按相对路径排序，uid/gid/mtime 设为 0，uname/gname 置空；gzip 不记录原文件名或当前时间，保留源码文件模式和树内相对符号链接。压缩工具版本仍属于构建环境约束。全部来源与导出完成后，才进入依赖安装、Source/Patch 下载及 rpmbuild 等后续流程。

Git 拉取和检出阶段禁用 LFS 自动 smudge，先核验 HEAD，再下载 LFS。Git Server 只镜像 Git 对象；LFS 阶段将该来源的 origin 设置为计划中的 origin_url，执行 `git lfs pull --include= --exclude= origin`，遵循固定提交中的 `.lfsconfig` 下载地址，并清空 include/exclude 过滤以避免遗漏。主包和关联源分别使用自己的地址，不切换分支、不更新固定提交。构建镜像须安装 Git LFS，并能访问对应 LFS 服务；下载失败、工具缺失或下载后仍有指针残留均终止准备，不执行 exports 或 rpmbuild，不输出 Git/LFS 原始错误中的敏感信息。

无清单的普通包也使用计划中的 main 走同一主仓库拉取路径，manifest_present=false 时仍由 use_git_lfs 控制 LFS 下载，并保留目录打包行为，但必须检出固定 commit。manifest_present=true 的空清单不等同于无清单：不启用隐式额外归档，也不回退旧包名适配。Git 源地址的选择由 Runner 完成，脚本不能再用硬编码源站覆盖 clone_url。自定义命令 Job 不自动执行本流程；声明消费该协议的自定义 Script 必须实现相同约束。

准备步骤与正常构建共用容器内的 Git、CA、归档工具和 Job 执行超时；不要求宿主机安装 Git，不额外提供 Runner 准备程序或 `/workspace/prepared-sources` 只读挂载。首版不缓存或恢复部分准备结果，不增加 ready 文件或摘要检查点；重新执行脚本时先清理本次脚本拥有的临时内容，再从固定计划完整准备，不能仅凭目录或归档存在跳过。Runner 恢复已有运行中容器时不得重跑脚本，PostRun 上传重试也不执行此步骤。

准备日志输出来源数、导出数及 LFS 开关；逐源记录固定 commit、fetch 完成耗时、checkout 核验、LFS 下载开始/完成和源码树检查。每项 exports 记录序号、来源名、转义后的相对输出路径、开始/完成及耗时；归档额外记录输出字节数。主包文件暂存、最终发布和总耗时也有独立日志，便于区分拉取、LFS 下载与打包耗时。不输出仓库/LFS URL、凭据或文件正文，不逐文件打印进度，也不将阶段日志视为下载百分比；失败步骤不打印对应成功完成日志。

任一拉取、检出、核验或导出失败，脚本记录来源名、阶段和脱敏诊断，沿用现有结果文件契约报告构建失败并非零退出，不进入 rpmbuild。不得输出 Token、凭据、完整清单或源码正文。源码准备和 RPM 构建进入同一容器日志流，不新增 Job phase。可处理的 INT/TERM 先终止并等待子进程，再清理临时文件；SIGKILL 或节点故障由 Runner 现有工作目录回收兜底。

生成的归档不得被后续 `archive_source_directories` 覆盖。声明清单时只按 exports 生成额外归档，不再自动把所有 SOURCES 子目录重复打包；无清单包保留原有目录打包规则。所有导出完成后，脚本才可清理 `/workspace/source` 及关联源码临时目录，不能提前删除仍被 exports 引用的 main 内容。清理不删除 SPECS/SOURCES 中供后续构建使用的文件；退出时再次清理脚本临时目录，失败不覆盖原构建结果。所有目录仍纳入 Runner 的 Job 工作目录回收，保留“执行和上传停止后再清理”的约束。

| 包 | 清单中的表达 |
| --- | --- |
| kernel | 直接声明 kernel 源码仓库的 commitID 或 ref，导出 `kernel.tar.gz`；main 的 patches 子目录导出 `patches.tar.bz2`。不需要适配的仓库不声明相应导出，不靠 URL 字符串识别 |
| kata-containers / kata-containers-go | 使用本节清单示例，直接声明 kernel、integration 的 commitID 或 ref；main 自身导出包的 Source1 文件，不再为选版本额外同步 kernel-packaging |
| kuasar | 直接声明 kernel 源码仓库的 commitID 或 ref；main 导出 `kuasar-openeuler.tar.gz`，prefix 为 kuasar-openeuler，显式排除不需要的 spec 文件 |

使用 commitID 时，更新关联版本须修改清单并随主包提交评审；仅使用 ref 时，新 Snapshot 可取得该引用的新提交，不要求主包清单变化。归档版本名由清单和 spec 同步维护，不把 spec 宏执行搬进管理面。清单流程不再使用 `SOURCE` 选版本；仓库中的该文件只有在 spec 和其他脚本也不再依赖时才能删除。

### 8.4 实现顺序与部署约束

1. 已实现公共 API/Snapshot 校验，以及 Snapshot Controller 通过通用 Git Server 客户端完成的清单读取、解析、分阶段持久化和完整成功判定；同步了 DeepCopy、OpenAPI 和测试。Snapshot ES status 使用 dynamic=false，无需新增可检索 mapping。
2. Job source_plan 的结构、固定提交、主包字段一致性及不可变性校验已实现，Project/BuildInfo 禁止通过 buildPayload 指定该字段。Build 的增量源码比较、BuildInfo 的失败/就绪判定及 source_plan 下发已实现，字段投影包含完整源码输入。
3. Runner 只实现 source_plan 的逐源地址转换；默认 rpmbuild 脚本实现计划读取、Git 拉取、固定提交检出、LFS 下载、exports 和失败清理，不增加准备容器或 Runner 源码检查点。构建镜像需包含所用 Git、CA、归档工具；启用 use_git_lfs 时还需安装 Git LFS。
4. 包仓库提交清单并验证 kernel/Kata/kuasar；已有环境须更新 Script/rpmbuild，不能依赖重启 apiserver 覆盖现有 Script。

正式启用前需要协调 Controller、Runner、Script 的协议升级，不允许旧 Runner 遗漏关联源地址转换，或旧 Script 忽略 source_plan 后执行不完整构建；部署时暂停派发、完成或取消旧任务，统一升级并以新 Snapshot 作为构建基准。具体存量处置在实施前确认，不自动增加旧对象兼容或批量改写逻辑。

未携带计划的任务保留[原有包名适配](#软件包源码适配)，携带计划时完全跳过。Controller 为无清单包也下发 main-only 计划，因此 kernel/Kata/kuasar 等依赖临时适配的包必须先迁移清单，不能期待 main-only 计划隐式获取关联源。

### 8.5 验证要求与参考

- 清单：不存在、非法 YAML、重复字段、未知版本、尺寸超限、重复来源、无效 URL/commit/ref、两种输入均缺失、commitID 优先且失败不回退 ref、拒绝间接引用字段、输出冲突、越界路径及符号链接。
- 脚本：固定提交与实际 HEAD 一致；同 URL 不同提交隔离；来源缺失、检出失败或任一导出失败均不执行 rpmbuild；拒绝越界链接和 gitlink；清单与 use_git_lfs 可并存，LFS 下载使用各来源原站和固定提交中的 .lfsconfig，先下载再导出，工具缺失、下载失败或指针残留不得进入构建；未启用开关不调用 LFS。导出目录、各压缩后缀、prefix、exclude 和主包文件冲突按契约处理。清单输入不得执行任意命令。
- 恢复与清理：部分目录、半成品归档不能视为准备成功；重新执行从固定计划重新准备；取消与超时终止子进程，普通失败保留原错误结果；Runner 重启不重复执行运行中的脚本，上传重试不重新拉取源码。
- RPM：本地 Git fixture 验证四类包无需读取 SOURCE 即可准备源码；真实镜像端到端验证固定提交获取、归档名称、spec 消费、SRPM 内容以及普通包、无清单和多源码 Git LFS 流程。单元测试通过不等同于实际 RPM 构建成功。

借鉴 OBS 的“包声明多个源码服务，先获取源码再由构建工具消费”的职责划分，不引入其 XML 服务执行器或允许任意源码服务代码：

- [OBS Source Services](https://openbuildservice.org/help/manuals/obs-user-guide/cha-obs-source-services)
- [obs_scm 与 tar 服务](https://github.com/openSUSE/obs-service-tar_scm)
