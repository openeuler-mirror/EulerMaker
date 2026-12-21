# EulerMaker Data Models and API Conventions

[中文](../../zh/design/data-models.md) | English

## Overview

This document defines EBS field semantics, scopes, state ownership, and cross-component constraints, rather than maintaining a complete handwritten schema. Public structures are authoritative in [api/ebs/v1](../../../api/ebs/v1) and [api/iam/v1](../../../api/iam/v1); externally accessible APIs follow Gateway's generated OpenAPI. EBS resources here use `apiVersion: ebs/v1`. IAM resources and validation boundaries are covered by the [API Server design](ebs-apiserver.md).

## Common API conventions

- **Input versus observation:** spec represents input; status records observations and execution results. API Server validates main-resource and /status write boundaries per resource; Gateway may further restrict external methods.
- **Identity versus version:** names locate objects, UIDs distinguish same-name recreation, and resourceVersion protects conditional writes. Treat versions as opaque; do not compare versions across objects/stores or replace concurrency protection with generation.
- **Deletion versus completion:** deletionTimestamp starts deletion; finalizers represent outstanding cleanup. A business terminal state does not prove physical deletion or external-operation drainage.
- **Conditions versus phase:** phase describes the main workflow; Conditions describe specific decisions and reasons. Whether a Condition confirms an external operation depends on that resource's checkpoint/status protocol; Conditions are not universal transaction receipts.
- **Lists:** List types consistently embed TypeMeta/ListMeta and resource-typed items, without repeating identical wrappers in every section.

Resource sections define defaults, immutability, and creation/update validation. Write confirmation, projections, deletion, and storage-version details are in the [API Server design](ebs-apiserver.md).

## Common metadata

Top-level resources embed TypeMeta and ObjectMeta:

```go
metav1.TypeMeta   `json:",inline"`     // apiVersion + kind
metav1.ObjectMeta `json:"metadata,omitempty"`
```

| Field | Go type | JSON | Meaning |
|-------|---------|------|---------|
| apiVersion | string | apiVersion | ebs/v1 |
| kind | string | kind | Project / Snapshot / Build / BuildInfo / BuildGraph / BuildResult / RpmRepo / Config / Script / Job / Runner |
| name | string | name | Project/Runner/Config/Script names are cluster-unique; other resources are unique within Project. Project names must be DNS1123 labels: lowercase letters, digits, and hyphens. `default` is reserved and unavailable for Project |
| uid | string | uid | System-generated unique identity |
| resourceVersion | string | resourceVersion | Optimistic concurrency version |
| generation | int64 | generation | Increments on spec changes |
| creationTimestamp | Time | creationTimestamp | Creation time |
| labels | map[string]string | labels | Query/filter labels; reserved labels follow [label conventions](../../zh/design/labels.md) |
| annotations | map[string]string | annotations | Non-identifying metadata |
| deletionTimestamp | Time | deletionTimestamp | Deletion marker time |
| finalizers | []string | finalizers | Cleanup before deletion |

List resources embed TypeMeta and ListMeta:

```go
metav1.TypeMeta `json:",inline"`
metav1.ListMeta `json:"metadata,omitempty"`
Items           []Xxx `json:"items"`
```

| List type | items element |
|-----------|---------------|
| <a id="projectlist"></a>ProjectList | Project |
| <a id="snapshotlist"></a>SnapshotList | Snapshot |
| <a id="buildlist"></a>BuildList | Build |
| <a id="buildinfolist"></a>BuildInfoList | BuildInfo |
| <a id="rpmrepolist"></a>RpmRepoList | RpmRepo |
| <a id="joblist"></a>JobList | Job |
| <a id="runnerlist"></a>RunnerList | Runner |

BuildGraph, Config, and Script Lists follow the same rule. Nested routes make `{project}` the sole Project ownership source for Snapshot, Build, BuildInfo, BuildGraph, BuildResult, RpmRepo, and Job. Config and Script are cluster-scoped.

Schedulers/controllers can list most objects across Projects through global system APIs. Among Project-scoped resources, only Job's global API supports Watch. Cluster-scoped Runner also supports list/watch. User/Project-side calls use Project APIs.

GenericAPIServer rewrites Project routes to scoped storage paths, requiring DNS1123 Project names. Use Project.spec.displayName for names containing dots, spaces, or mixed case.

| Resource | Project API | Global API | Primary store | Object location |
|----------|-------------|------------|---------------|-----------------|
| Snapshot | /apis/ebs/v1/projects/{project}/snapshots | /apis/ebs/v1/snapshots | Elasticsearch | ebs-snapshots / {project}/{name} |
| Build | /apis/ebs/v1/projects/{project}/builds | /apis/ebs/v1/builds | Elasticsearch | ebs-builds / {project}/{name} |
| Job | /apis/ebs/v1/projects/{project}/jobs | /apis/ebs/v1/jobs | etcd | /registry/ebs/jobs/{project}/{name} |
| BuildInfo | /apis/ebs/v1/projects/{project}/buildinfos | /apis/ebs/v1/buildinfos | Elasticsearch | ebs-buildinfos / {project}/{name} |
| BuildGraph | /apis/ebs/v1/projects/{project}/buildgraphs | /apis/ebs/v1/buildgraphs | Elasticsearch | ebs-buildgraphs / {project}/{name} |
| BuildResult | /apis/ebs/v1/projects/{project}/buildresults | None | Elasticsearch | ebs-buildresults / {project}/{name} |
| RpmRepo | /apis/ebs/v1/projects/{project}/rpmrepos | /apis/ebs/v1/rpmrepos | Elasticsearch | ebs-rpmrepos / {project}/{name} |
| Config | None | /apis/ebs/v1/configs | Elasticsearch | ebs-configs / {name} |

Elasticsearch locations are index / document ID. Project-scoped IDs use {project}/{name}; Job uses the equivalent etcd hierarchy. Only Job and Runner reside in etcd and expose list/watch.

## Structure overview

```
Resources: Project Snapshot Build BuildInfo BuildGraph BuildResult RpmRepo Config Script Job Runner
List types: ProjectList SnapshotList BuildList BuildInfoList BuildGraphList BuildResultList RpmRepoList ConfigList ScriptList JobList RunnerList
Supporting structures: ProjectSpec ProjectStatus SnapshotSpec SnapshotStatus
                  BuildSpec BuildStatus BootstrapRepo JobSpec JobStatus
                  BuildInfoSpec BuildInfoStatus SpecResults SpecResult MissingDep
                  BuildGraphStatus BuildGraphNode
                  BuildResultStatus
                  RpmRepoStatus
                  ConfigSpec PackageResourceConfig
                  RunnerSpec RunnerTaint RunnerStatus RunnerAddress RunnerInfo
                  ResourceRequirements Toleration
                  PackageRepo PackageRepoStatus VersionConstraint
```

## 1. Project

**API:** `/apis/ebs/v1/projects`
**Elasticsearch:** `ebs-projects`, document ID `{name}`

Project quota counts by `ebs.io/member-user.<username>=owner` and is defined by iam.ebs/v1 User.spec.quota.projects. New users explicitly receive 20; omission means unlimited. Each owner uses one slot; builders use none; all Project types use the same count. A Project stops counting after physical deletion becomes visible to ES queries. Project does not duplicate quota. This query-based soft quota allows concurrent excess; see [user Project quota](ebs-apiserver.md#user-project-count-quota). Admin can adjust it in frontend user management.

### Project

```go
type Project struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   ProjectSpec   `json:"spec,omitempty"`
    Status ProjectStatus `json:"status,omitempty"`
}
```

metadata.annotations["ebs.io/artifacts"] selects an existing artifactManagers key in Config/services; omission means default. API Server reads Config to validate existence on Project creation or annotation change, not unrelated updates. /status cannot change it. RpmRepo Controller uses it to select materialization/publication instances.

### Job history retention <a id="project-job-retention"></a>

Set this optional Project annotation to schedule cleanup of newly created Jobs:

```yaml
metadata:
  annotations:
    ebs.io/job-retention-period: "30d"
```

Use a positive integer followed by lowercase `h` (hours) or `d` (days), e.g. `12h` or `30d`. Each day is 24 hours. Retention starts at the Job's `status.endTime`. Archival does not restart the clock. This setting neither changes execution timeouts nor blocks explicit deletion. Changing or removing it affects only new Jobs; existing Jobs and OldJobs are not backfilled.

Omission preserves the global policy. In `archive` mode, unlabeled OldJobs do not expire automatically. In `delete` mode, a Project cannot extend the global deletion deadline. See [Job Controller expiry rules](controller-manager~job-controller.md#job-retention).

### ProjectSpec

One Project represents one distribution build environment. distro is a distribution identifier, not an image reference; all targets share it and specify architecture separately. Config/build-target maps images. Build exclusion, incremental baselines, and publication scope are Project + Arch, never inferred from image names.

```go
type ProjectSpec struct {
    PackageURLTemplate string `json:"packageURLTemplate,omitempty"`
    DisplayName      string                     `json:"displayName,omitempty"`
    Description      string                     `json:"description,omitempty"`
    DefaultRef       string                     `json:"defaultRef,omitempty"`
    BuildPayload     string                     `json:"buildPayload,omitempty"`
    Distro           string                     `json:"distro,omitempty"`
    BuildArches      []string                   `json:"buildArches,omitempty"`
    PackageRepos     []PackageRepo              `json:"packageRepos,omitempty"`
    BootstrapRepos    []BootstrapRepo            `json:"bootstrapRepos,omitempty"`
}
```

| Field | Go type | Required | Meaning |
|-------|---------|----------|---------|
| displayName | string | No | UI name; defaults to Project name at creation |
| description | string | No | Description |
| defaultRef | string | No | Complete Git ref, e.g. refs/heads/master or refs/tags/v1; empty defaults to refs/heads/master |
| buildPayload | string | No | YAML environment parameters. use_root, use_xz, and unuse_gcc_secure are repository-name lists that emit corresponding Job payload Booleans on a match. unparsable_spec is a spec-name list used only by BuildInfo dependency assembly |
| distro | string | Yes | Exact Config/build-target.spec.content.targets key; not an image; immutable after creation |
| buildArches | []string | Yes | Nonempty, unique, nonempty architecture names; on creation/change, all must exist under the distro in Config/build-target |
| packageURLTemplate | string | No | HTTP(S) repository URL with exactly one `{name}` in its path. Explicit URLs take precedence; omitted URLs require this template. API Server validates without expanding. Build Controller fills URLs with path-escaped package names when creating Snapshot, preserving Project and existing Snapshots. |
| packageRepos | []PackageRepo | No | Repository entries require nonempty, Project-unique names consisting of one path segment on creation/update, even when URL/ref differ |
| bootstrapRepos | []BootstrapRepo | No | Default bootstrap RPM repositories |

Changing/removing distro returns 422 Invalid at spec.distro. Create another Project to switch distributions, avoiding reuse of old incremental baselines/stable repositories. Creation/buildArches changes validate distro/architecture mappings; unrelated updates do not depend on current target configuration. See [Project/Build configuration validation](data-models~config.md#251-project-and-build).

```yaml
spec:
  distro: openEuler-24.03-LTS-SP4
  buildArches:
    - x86_64
    - aarch64
  buildPayload: |
    timeout_seconds: 21600
```

`buildPayload.timeout_seconds` sets the execution timeout for each Job in the Project across all build types. It accepts a positive integer in seconds and defaults to 7200 seconds (2 hours). In this example, each Job can execute for up to 6 hours, excluding scheduling and post-run uploads. This is not a deadline for the entire Build.

### ProjectStatus

```go
type ProjectStatus struct {
    Phase ProjectPhase `json:"phase,omitempty"`
}
```

phase is ProjectPhase: Active or Terminating. Project does not store latest build state. Query Builds through the Project route, filter ebs.io/target-arch, and use default descending creation-time order with limit=1; that Build's status is authoritative.

## 2. Snapshot

**API:** `/apis/ebs/v1/projects/{project}/snapshots`
**Global API:** `/apis/ebs/v1/snapshots`
**Elasticsearch:** `ebs-snapshots`, `{project}/{name}`

### Snapshot

```go
type Snapshot struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   SnapshotSpec   `json:"spec,omitempty"`
    Status SnapshotStatus `json:"status,omitempty"`
}
```

### SnapshotSpec

```go
type SnapshotSpec struct {
    DefaultRef   string               `json:"defaultRef,omitempty"`
    PackageRepos []PackageRepo        `json:"packageRepos,omitempty"`
}
```

| Field | Go type | Required | Meaning |
|-------|---------|----------|---------|
| defaultRef | string | No | Build Controller copies Project.defaultRef from the same GET as packageRepos; nonempty must be a full refs/... string; Snapshot does not default it |
| packageRepos | []PackageRepo | No | Copied from that Project: single keeps only the repositories referenced by Build.spec.packages; other types copy all. Omitted URLs are expanded from the Project template and frozen. Repository ref may remain empty |

Existing Snapshots do not follow Project changes. Snapshot Controller resolves using [PackageRepo](#packagerepo) precedence without rereading Project or writing spec.

### SnapshotStatus

```go
type SnapshotStatus struct {
    Phase               SnapshotPhase                `json:"phase,omitempty"`
    PackageRepoStatuses map[string]PackageRepoStatus `json:"packageRepoStatuses,omitempty"`
    Conditions          []metav1.Condition           `json:"conditions,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| phase | SnapshotPhase | Pending / Processing / Active |
| packageRepoStatuses | map[string]PackageRepoStatus | Per-package resolution of spec.packageRepos: commits on success, package errors on failure |
| conditions | []metav1.Condition | Snapshot-wide errors; package errors remain in packageRepoStatuses |

## 3. Build

metadata.name must be a canonical lowercase hyphenated UUID (8-4-4-4-12, not restricted to v4), validated on creation/main update. Callers must not reuse names.

Creation adds ebs.io/build-cleanup. DELETE sets deletionTimestamp without changing phase/stage. Build Controller deletes only direct children: wait for BuildInfo deletion, then clean Snapshot/RpmRepo. BuildInfo has ebs.io/buildinfo-cleanup; its controller cleans Job/OldJob and BuildGraph before releasing it. Missing BuildInfo does not trigger cross-level cleanup. Job/OldJob finalizers remain until archival/data cleanup; RpmRepo finalizer waits for both repository kinds. Parents wait rather than directly deleting files. No deletion phase is introduced. See [Build Controller](controller-manager~build-controller.md) section 7.7 and [API Server](ebs-apiserver.md) for admission: only terminal Builds without successful publication can enter deletion cleanup.

**API:** `/apis/ebs/v1/projects/{project}/builds`
**Global API:** `/apis/ebs/v1/builds`
**Elasticsearch:** `ebs-builds`, `{project}/{name}`

### Build

```go
type Build struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   BuildSpec   `json:"spec,omitempty"`
    Status BuildStatus `json:"status,omitempty"`
}
```

### BuildSpec

```go
type BuildSpec struct {
    BuildType          BuildType              `json:"buildType,omitempty"`
    Packages           []string               `json:"packages,omitempty"`
    Arch               string                 `json:"arch,omitempty"`
    Publish            *bool                  `json:"publish,omitempty"`
    Priority           *int64                 `json:"priority,omitempty"`
}
```

| Field | Go type | Required | Meaning |
|-------|---------|----------|---------|
| buildType | BuildType | Yes | full / incremental / specified / single |
| arch | string | Yes | Member of Project.spec.buildArches; immutable |
| priority | *int64 | No | All types; negatives allowed, higher first. API Server persists community default 5/personal 0; explicit values including zero remain unchanged. Passed to every dispatched Job; immutable |
| publish | *bool | No | Non-single only; defaults true. False skips formal publication but still builds process repositories. single must omit it |
| packages | []string | Conditional | User-selected for single/specified, controller-selected for incremental, empty for full. A repository name selects all specs; `repository/file.spec` selects one root file. Multiple files can coexist; duplicate selections collapse and a repository seed supersedes all its file seeds |

Build stores architecture, not a duplicated distro. API Server validates architecture and Config/build-target image mapping from the same Project read. Build Controller reads immutable Project.distro and pins the image reference into BuildInfo.spec.image. See [configuration workflow](data-models~config.md#25-build-workflow) for lookup timing and tag/digest boundaries.

After creation, only Build Controller may idempotently update incremental packages during Pending; all other spec fields are immutable. Empty packages can mean no seeds, but only Prepared establishes that seed selection is confirmed. Ordinary users cannot change controller results. Runtime state uses /status.

For example, `packages: [kernel/haoc-kernel.spec, kernel/kernel-rt.spec]` builds only these two files for single and includes their direct dependents for specified. Selection uses filenames, not RPM `Name`.

### Single-package Git ref override

Build Controller freezes the override into Snapshot's package ref; Snapshot Controller resolves and pins the commit. See [Build Controller](controller-manager~build-controller.md) section 4.2 and the [Script contract](data-models~script.md).

Build.metadata.annotations["ebs.io/git-ref"] overrides the complete ref for this build:

```yaml
metadata:
  annotations:
    ebs.io/git-ref: refs/merge-requests/501/head
spec:
  buildType: single
  packages:
    - gcc
```

- Allowed only for single with len(spec.packages)==1, using array length, not deduplicated count. The sole item may be a repository or a file; two files in the same repository count as two items. Without the annotation, ordinary single may name multiple repositories.
- Package must exist in Project at Build creation. One Project GET supplies target repository/defaultRef for Snapshot; copy override into the sole packageRepos[].ref and clear its commitID. Keep the Build annotation, without duplicating it on Snapshot. Do not modify Project or select a fork URL. Missing target is an input error, never a default-branch fallback.
- Annotation must be nonempty, start refs/, and satisfy full Git ref-name syntax. Reject HEAD, FETCH_HEAD, refspecs, wildcards, and revision expressions such as ^{commit}. Do not trim or prepend. Presence/value are immutable; /status preserves metadata.
- Once Snapshot exists, do not recopy Project/Build input. Successful commitID/cloneURL are never re-resolved; every batch uses that pinned commit.
- Job carries origin_url, clone_url, and commit_id, not a dynamic ref for checkout.
- refs/merge-requests/501/head identifies PR source; it neither merges the target nor becomes a merge ref. Hosting platforms define ref names.

Snapshot pins the successfully resolved and persisted commit, not necessarily the PR commit at Build creation. Before pinning, remote refs may change; afterward control-plane parsing and all Jobs use the pinned commit. Missing refs produce explicit package errors without fallback.

Authorization remains Project Build-create permission. rpmspec can execute shell/Lua macros; until BI-02 isolation is complete, accept only trusted reviewed sources, not arbitrary external PRs automatically. Acceptance covers ordinary multi-package single, one-element PR override, annotation admission/immutability, frozen Snapshot input, missing-ref no-fallback, and persistence across ref changes/restarts.

### BootstrapRepo

```go
type BootstrapRepo struct {
    Name      string           `json:"name,omitempty"`
    URL       string           `json:"url,omitempty"`
}
```

name is the repository name, such as everything. url is the external repository base without architecture; BuildInfo Controller appends /{arch}.

### BuildStatus

```go
type BuildStatus struct {
    Phase        BuildPhase         `json:"phase,omitempty"`
    Stage        BuildStage         `json:"stage,omitempty"`
    StartTime    metav1.Time        `json:"startTime,omitempty"`
    EndTime      metav1.Time        `json:"endTime,omitempty"`
    BaseBuildRef *BaseBuildRef      `json:"baseBuildRef,omitempty"`
    Conditions   []metav1.Condition `json:"conditions,omitempty"`
}

type BaseBuildRef struct {
    Name string `json:"name,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| phase | BuildPhase | Pending / Prepared / Processing / Success / Failed / Aborted; last three terminal |
| stage | BuildStage | build / publish; empty before entry. single and publish=false non-single converge through BuildSucceed to Success/build or Failed/build without publication |
| startTime / endTime | metav1.Time | Start/end timestamps |
| baseBuildRef | *BaseBuildRef | Non-single baseline Build name; single leaves it empty. Absent means not queried; {} means queried with no baseline. Repository UID/address come from same-name RpmRepo |
| conditions | []metav1.Condition | BuildInfo buildPayload errors produce BuildSucceed=False/reason=BuildPayloadParseFailed; details in same-name BuildInfo condition message |

## 4. BuildInfo

### BuildInfo

**API:** `/apis/ebs/v1/projects/{project}/buildinfos`
**Global API:** `/apis/ebs/v1/buildinfos`
**Elasticsearch:** `ebs-buildinfos`, `{project}/{name}`

```go
type BuildInfo struct {
    metav1.TypeMeta    `json:",inline"`
    metav1.ObjectMeta  `json:"metadata,omitempty"`
    Spec   BuildInfoSpec   `json:"spec,omitempty"`
    Status BuildInfoStatus `json:"status,omitempty"`
}
```

### BuildInfoSpec

```go
type BuildInfoSpec struct {
    Image string                       `json:"image"`
    BuildPayload string                `json:"buildPayload,omitempty"`
    BootstrapRepos []BootstrapRepo      `json:"bootstrapRepos,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| image | string | Required, pinned from Config/build-target using Project.distro + Build.arch; immutable. All Jobs reuse it; a tag does not guarantee immutable image content |
| buildPayload | string | YAML environment macros copied verbatim from Project at creation; empty if absent. Existing BuildInfo does not follow later Project updates |
| bootstrapRepos | []BootstrapRepo | DeepCopy of Project bootstrap repositories at creation; never overwritten on existing BuildInfo |

### BuildInfoStatus

```go
type BuildInfoStatus struct {
    Phase       BuildInfoPhase     `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    SpecResults SpecResults       `json:"specResults"`
}

type SpecResults map[string]SpecResult

type SpecResult struct {
    SpecName      string                `json:"specName,omitempty"`
    Status        SpecResultPhase       `json:"status"`
    Message       string                `json:"message,omitempty"`
    MissingDeps   map[string]MissingDep `json:"missingDeps,omitempty"`
    DispatchCount int64                 `json:"dispatchCount,omitempty"`
}
```

| Field | Meaning |
|-------|---------|
| phase | Pending / Processing / Completed / Failed / Aborted; object reconciliation lifecycle |
| conditions | Object diagnostics and stop-dispatch markers; Failed requires BuildPayloadInvalid=True/reason=BuildPayloadParseFailed |
| specResults | Preparation/build/install results keyed by repository/spec-file; currently only root-level specs are parsed |
| specName | Macro-expanded RPM Name: after successful parsing; may be empty after parse failure or stopping before parsing. Never infer from filename |
| status | One explicit result enum; empty is not an initial state |
| message | Sanitized diagnostic capped at 1024 bytes. Package download/parse failures remain per-entry, not aggregated into object conditions |
| missingDeps | Install-check missing dependencies for dynamic graph edges; clear old results for a new execution generation |
| dispatchCount | Maximum confirmed dispatch generation; verified Job generations update by max, never decrease after historical Job cleanup |

Repository ownership is the portion before the first slash; keys never change with parsing state. Multiple specs have separate entries. Repository-read failure or no root spec uses repository/ with PrepareFailed; known-file parse failure uses its real key without fabricating specName. When stopping dispatch, unfinished entries become BuildFailed; undiscovered specs use repository/, empty specName, and dispatchCount=0. Their message points to BuildInfo Conditions; see [BuildInfo Controller](controller-manager~buildinfo-controller.md) section 6.5. Preserve existing terminal results/diagnostics and persist both successful and failed parsing so partial success cannot hide failures.

| Result | Meaning |
|--------|---------|
| Pending | Preparation incomplete; nonterminal |
| Prepared | Parsed and waiting for dispatch; nonterminal |
| PrepareFailed | Repository/spec preparation failed; terminal |
| Running | Latest Job generation waiting/executing; nonterminal |
| RpmDependsMissing | Missing/incompatible build dependency; terminal failure without Job; message gives details |
| BuildFailed | Build failure or deterministic pre-dispatch failure; terminal |
| InstallFailed | Build succeeded but install check failed or lacked a valid result; artifacts usable; terminal |
| Succeeded | Build/install checks succeeded; terminal |
| Skipped | No triggering seed produced output. Terminal with zero dispatches and no Job. Excluded from failures and incremental retries. |
| ArchUnsupported | Unsupported architecture; terminal without Job |

Dependency advancement treats Succeeded and InstallFailed as build success, subject to confirmed process-repository publication and valid dispatch-count gates. Build Controller requires nonempty, all-Succeeded results for overall Completed success. Derive sorted, unique failed repositories from result keys without storing duplicate failure lists or spec-to-repository maps. `InstallFailed` and `ArchUnsupported` retain their terminal status but neither counts as a failed package or triggers an incremental retry.

Job feedback constructs keys from payload.package_name and spec_file_name, verifies Job creation identity and entry specName, then updates. Never reverse truncated labels into repository names or RPM Name into filename. Preparation failures create no Job.

```yaml
specResults:
  foo/foo.spec:
    specName: foo-runtime
    status: Succeeded
    dispatchCount: 1
  foo/broken.spec:
    status: PrepareFailed
  unreadable/:
    status: PrepareFailed
```

Build detail queries may use includeFields=status.phase,status.conditions,status.specResults. /status validates key format, enums, required/unique parsed specName, and nonnegative generations. Failed is irreversible; package failures do not imply object-level Failed. See [BuildInfo Controller](controller-manager~buildinfo-controller.md).

### MissingDep

```go
type MissingDep struct {
    NeededBy        string          `json:"neededBy,omitempty"`
    VersionRequests VersionConstraint    `json:"versionRequests,omitempty"`
}
```

neededBy identifies the upstream spec requiring this RPM; versionRequests holds VersionConstraint.

## BuildGraph

**API:** `/apis/ebs/v1/projects/{project}/buildgraphs`
**Global API:** `/apis/ebs/v1/buildgraphs`
**Elasticsearch:** alias `ebs-buildgraphs`, initial index `ebs-buildgraphs-v1`, ID `{project}/{name}`

```go
type BuildGraph struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Status BuildGraphStatus `json:"status"`
}

type BuildGraphStatus struct {
    Nodes map[string]BuildGraphNode `json:"nodes"`
}

type BuildGraphList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items []BuildGraph `json:"items"`
}
```

- A BuildInfo Controller dependency checkpoint, not user input: no spec or independent phase/stage.
- Same Project/name as BuildInfo; immutable controller ownerReference includes ebs/v1, kind, name, UID, and controller=true. BuildInfo stores no separate reference.
- Non-single POSTs the complete initial graph once. Later PUT /status only adds runtime install edges/cycle-break points. Empty initial build sets permit nodes: {}; existence, not node count, confirms persistence. single creates no graph.
- Routine BuildInfo feedback does not carry graph data; BuildGraph has its own UID/resourceVersion. Dependency existence still uses current parsed buildRequires; the graph governs dispatch/recovery.
- Retain after business completion for diagnosis. Explicit historical/Project cleanup verifies owner UID and object UID/resourceVersion preconditions. ownerReferences do not imply generic garbage collection. After local producers stop, graph deletion proceeds independently of Job/OldJob cleanup; release BuildInfo finalizer only when all are gone. Terminal state alone does not delete it.
- Retrieval, cache-version checks, write confirmation, and missing-graph handling follow [BuildInfo Controller](controller-manager~buildinfo-controller.md) section 15.9.

### BuildGraphNode

```go
type BuildGraphNode struct {
    TriggerSeeds   []string                `json:"triggerSeeds,omitempty"`
    Version        string                  `json:"version,omitempty"`
    OutDep         []string                `json:"outDep,omitempty"`
    InDep          map[string]VersionConstraint `json:"inDep,omitempty"`
    InstallInDep   map[string]VersionConstraint `json:"installInDep,omitempty"`
    BootstrapBreak bool                    `json:"bootstrapBreak,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| version | string | Full spec version, frozen after initial graph |
| outDep | []string | Downstream dependents; multiplicity matches build/install incoming edges, including two entries when a downstream has both kinds |
| inDep | map[string]VersionConstraint | Upstream build dependencies; frozen after initial graph |
| installInDep | map[string]VersionConstraint | Upstream install dependencies; runtime only adds missing edges |
| triggerSeeds | []string | Sorted, unique original seed spec names for a direct dependent. Immutable after creation. Omitted for seeds and full builds. |
| bootstrapBreak | bool | Preserve existing cycle-break marks; new cycles may add marks; restart does not reselect |

## BuildResult (cumulative results per release) <a id="build-result"></a>

[API Server storage and admission](ebs-apiserver.md#build-result) are implemented. The publication workflow below still requires Build Controller integration.

BuildInfo covers one build set. BuildResult captures cumulative results at publication. The parent Build's `Success/publish` commits visibility; neither repository activation nor persistence alone is sufficient. Each version is an immutable same-name object in the Build's Project. The parent supplies the architecture. No mutable latest pointer or new Build or BuildInfo fields are needed.

```yaml
apiVersion: ebs/v1
kind: BuildResult
metadata:
  namespace: demo
  name: 22222222-2222-4222-8222-222222222222
  ownerReferences:
    - apiVersion: ebs/v1
      kind: Build
      name: 22222222-2222-4222-8222-222222222222
      uid: aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa
      controller: true
status:
  specResults:
    kernel/kernel.spec: Succeeded
    kernel/haoc-kernel.spec: BuildFailed
```

`status.specResults` is a required `map[string]SpecResultPhase` and may be empty (`{}`). Use BuildInfo's `repository/root-file.spec` keys, keeping sibling files independent. A failure before file discovery uses `repository/` and permits only `PrepareFailed` or `BuildFailed`.

Each value is the latest effective terminal state: `Succeeded`, `InstallFailed`, `PrepareFailed`, `BuildFailed`, `RpmDependsMissing` or `ArchUnsupported`. Do not store intermediate states, `Skipped`, provenance or diagnostics. The result does not necessarily describe the RPM retained in the repository. Build Controller support for creation, inheritance and deletion is planned.

## 5. RpmRepo

### RpmRepo

**API:** `/apis/ebs/v1/projects/{project}/rpmrepos`
**Global API:** `/apis/ebs/v1/rpmrepos`
**Elasticsearch:** `ebs-rpmrepos`, `{project}/{name}`

```go
type RpmRepo struct {
    metav1.TypeMeta    `json:",inline"`
    metav1.ObjectMeta  `json:"metadata,omitempty"`
    Status RpmRepoStatus `json:"status,omitempty"`
}
```

RpmRepo is one-to-one with Build and has the same name. It is a progressing logical repository; each completed Job batch creates a new immutable physical version in Artifact Manager.

```go
type RepositoryInput struct {
    JobName            string `json:"jobName"`
    SpecName           string `json:"specName"`
}

type RepositoryTransition struct {
    Inputs             []RepositoryInput `json:"inputs"`
    BaseRepositoryUID  string `json:"baseRepositoryUID,omitempty"`
    RepositoryUID      string `json:"repositoryUID"`
}

type ReleaseTransition struct {
    SourceRepositoryUID string   `json:"sourceRepositoryUID"`
    ExcludeSpecs        []string `json:"excludeSpecs,omitempty"`
}
```

RepositoryTransition is persisted before materialization and may retain an abandoned failed batch. While present, never choose new inputs or recalculate baseline; failure closure retains inputs, baseRepositoryUID, and repositoryUID. ReleaseTransition freezes source repository and exclusions before publication; recovery must reuse it rather than recompute from current Project/BuildInfo.

| Field | Meaning |
|-------|---------|
| RepositoryInput.jobName | Input Job for lookup/diagnosis |
| RepositoryInput.specName | Produced spec for deduplication/error attribution |
| RepositoryTransition.inputs | Frozen batch in stable order |
| RepositoryTransition.baseRepositoryUID | Immutable inherited baseline; may be empty initially |
| RepositoryTransition.repositoryUID | Target physical version UID calculated from fixed inputs |
| ReleaseTransition.sourceRepositoryUID | Ready process-repository UID |
| ReleaseTransition.excludeSpecs | Normalized, deduplicated, lexically sorted exclusions |

### RpmRepoStatus

```go
type RpmRepoRepositoryStatus struct {
    RepositoryUID     string                `json:"repositoryUID,omitempty"`
    ContentURL        string                `json:"contentURL,omitempty"`
    SourceJobNames    []string              `json:"sourceJobNames,omitempty"`
    SkippedJobNames   []string              `json:"skippedJobNames,omitempty"`
    Transition        *RepositoryTransition `json:"transition,omitempty"`
    UpdatedAt         *metav1.Time          `json:"updatedAt,omitempty"`
}

type RpmRepoReleaseStatus struct {
    Phase               RpmRepoReleasePhase `json:"phase,omitempty"`
    SourceRepositoryUID string              `json:"sourceRepositoryUID,omitempty"`
    ContentURL          string              `json:"contentURL,omitempty"`
    Transition          *ReleaseTransition  `json:"transition,omitempty"`
    UpdatedAt           *metav1.Time        `json:"updatedAt,omitempty"`
}

type RpmRepoStatus struct {
    Repository *RpmRepoRepositoryStatus `json:"repository,omitempty"`
    Release    *RpmRepoReleaseStatus    `json:"release,omitempty"`
    Conditions []metav1.Condition       `json:"conditions,omitempty"`
}
```

repository contains current process-repository version/progress; release is independent formal-publication state. Process repositories have no phase. conditions record reasons and status judgments.

| repository field | Go type | Meaning |
|------------------|---------|---------|
| repositoryUID | string | Current published immutable physical version |
| contentURL | string | Immutable version address |
| sourceJobNames | []string | Cumulative successfully consumed Jobs, unique/sorted; excludes inherited baseline. Nonempty proves this object produced a version |
| skippedJobNames | []string | Artifact Manager-confirmed invalid inputs, unique/sorted; never reselected after restart and not counted as materialized |
| transition | *RepositoryTransition | Fixed in-flight inputs or unchanged abandoned failed batch |
| updatedAt | *metav1.Time | Last effective status write: submit, failure closure, or version promotion |

repositoryUID/contentURL form the last confirmed usable version pair, empty when none exists. Retain them while generating the next version; transition records unfinished intent/retries/confirmation. Success atomically promotes the version and clears transition through CAS. Manifest/artifact/RPM errors attributable to one Job add it to skippedJobNames, clear checkpoint, and regroup. Other terminal batch failures retain transition, set RepositoryReady=False, release.phase=Failed, and PublishSucceed=False, preserving usable versions.

Both repository.contentURL and release.contentURL store logical artifact:///repositories/.../ addresses, not deployment-specific URLs.

Only non-single creates RpmRepo; single uses the stable release entry without a placeholder. publish=false completes process repositories then sets release.phase=Skipped, retaining generated versions. Skipped requires no release.contentURL and forbids release.transition; Controller treats it as terminal publication, never publishes, and does not change it to Failed on Build abort. Skipped is not an Artifact Manager physical-state enum and does not mean Build completion.

Release phases are Pending, Creating, Ready, Failed, Skipped. Successful activation promotes transition input to sourceRepositoryUID, writes contentURL, and clears transition. Publication failure, Build abort, or BuildInfo failure sets Failed while retaining transition: terminal business state does not prove external operations stopped. Top-level conditions record ReleaseFailed, BuildAborted, BuildInfoFailed, etc.; repository fields remain. Ready/Failed/Skipped stop ordinary progression; Failed checkpoints clear only after external completion is confirmed.

/status validation requires a valid nonempty release phase; transition only in Pending/Creating/Failed; Ready requires contentURL. Repository UID/URL must pair, and nonempty sourceJobNames requires the version pointer. skippedJobNames forbids empty/duplicate/overlapping names. Repository transition requires nonempty repositoryUID/inputs. Empty status, inherited baselines, and retained failed batches are allowed. Conditions require exact Type/Status/Reason combinations below; empty/old reasons and duplicate types are rejected. CleanupReady appears only as True/OperationsDrained after both transitions clear. It cannot then be removed, made non-True, or followed by new transitions. Protected metadata is preserved.

Creation adds ebs.io/rpmrepo-cleanup. DELETE marks deletion without changing business state. On parent Build/BuildInfo deletion, RpmRepo Controller DELETEs formal publication in Artifact Manager, persistently stops both production kinds, waits for drainage, and cleans releases. After 204 it clears checkpoints and writes CleanupReady. Process repositories remain until BuildInfo finishes Job cleanup and RpmRepo itself is deleted. Both kinds must be confirmed deleted before main-resource PUT removes the finalizer. CleanupReady does not mean process-repository deletion. Validation forbids premature finalizer removal before deletion, confirmation, or checkpoint drainage. See [RpmRepo Controller](controller-manager~rpmrepo-controller.md) section 1 for instance choice/current protection/recovery.

Build/BuildInfo do not persist child-creation request registries. Cleanup converges on visible objects, accepting rare late-created orphans for operator ownership verification and cleanup. Finalizers are not cross-store creation barriers.

| Type | Status | Reason | Scenario |
|------|--------|--------|----------|
| CleanupReady | True | OperationsDrained | New operations stopped and all registered external operations finished; irreversible |
| PackageConflict | True | PackageConflict | RPM filename or NEVRA conflict in this Build. Skip only the file, include the Job in `sourceJobNames`, and keep the warning across batches |
| RepositoryReady | True | RepositoryCreated | Latest batch promoted |
| RepositoryReady | False | RepositoryCreationFailed | Nonretryable materialization failure or retries exhausted |
| PublishSucceed | True | ReleaseActivated | Publication activated |
| PublishSucceed | False | ReleaseFailed | Preparation/activation failed |
| PublishSucceed | False | RepositoryCreationFailed | Repository failure prevents publication |
| PublishSucceed | False | NoPublishableArtifacts | Completed build has no publishable artifacts |
| PublishSucceed | False | BuildAborted | Same-name Build aborted |
| PublishSucceed | False | BuildInfoFailed | Same-name BuildInfo failed configuration validation |

| release field | Go type | Meaning |
|---------------|---------|---------|
| phase | RpmRepoReleasePhase | Formal-publication phase; Ready/Failed/Skipped terminal |
| sourceRepositoryUID | string | Process-repository UID used for the published version |
| contentURL | string | Stable Project/architecture repository entry |
| transition | *ReleaseTransition | Frozen input being prepared/activated |
| updatedAt | *metav1.Time | Last publication-status update |

## 6. Config

**API:** `/apis/ebs/v1/configs`; **Elasticsearch:** alias ebs-configs, ID {name}. No Project-scoped API, Watch, or /status. See [configuration access and lifecycle](data-models~config.md#11-public-resource-and-access).

```go
type Config struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec              ConfigSpec `json:"spec"`
}

type ConfigSpec struct {
    Content string `json:"content"`
}


type ConfigList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items           []Config `json:"items"`
}
```

metadata.name is required and cluster-unique; built-ins are build-target, build-resource, and services. spec.content is required nonempty UTF-8 YAML; API Server validates built-in business structure by object name, and consumers parse it. Config has no namespace, status, or business-type field. Gateway allows only Ops/Admin access and prevents deletion of the three built-ins. API Server validates common fields, versions, and built-in content.

### Built-in content formats

build-target content decodes into internal, non-public types:

```go
type BuildTargetContent struct {
    Targets map[string]BuildTargetContentTarget `yaml:"targets"`
}
type BuildTargetContentTarget struct {
    Arches map[string]BuildTargetContentArch `yaml:"arches"`
}
type BuildTargetContentArch struct {
    Image string `yaml:"image"`
}
```

targets may be empty; each distro requires at least one architecture with a valid image reference. See [target validation](data-models~config.md#22-object).

build-resource content uses these internal types:

```go
type BuildResourceContent struct {
    Default  ResourceRequirements             `yaml:"default"`
    Packages map[string]PackageResourceConfig `yaml:"packages"`
}
type PackageResourceConfig struct {
    Default ResourceRequirements            `yaml:"default"`
    Arches  map[string]ResourceRequirements `yaml:"arches"`
}
```

Only cpu and memory keys are supported. Merge table defaults, package defaults and architecture overrides per field. Missing requests default to their corresponding limits after merging. Missing limits remain unset. Requests must not exceed corresponding limits. Package and architecture names follow the [resource configuration rules](data-models~config.md#3-build-resource-content). Reject unknown fields and duplicate YAML keys.

Build Controller pins the image from build-target into BuildInfo. BuildInfo Controller reuses it and pins build-resource quantities into Job. Existing objects do not follow configuration updates. Script is a separate resource, not Config content.

services uses public ServiceConfigContent with artifactManagers and one gitServer. Both use ServiceEndpoints for control-plane internalURL, internal-Runner runnerInternalURL, and external-Runner runnerExternalURL. See [service configuration](data-models~config.md#4-service-configuration-content).

## Script

Script is cluster-scoped at /apis/ebs/v1/scripts without namespace/status. Content can be updated in place with resourceVersion concurrency protection.

```go
type Script struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec ScriptSpec `json:"spec"`
}

type ScriptSpec struct {
    Content string `json:"content"`
}

type ScriptList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items []Script `json:"items"`
}
```

content is nonempty UTF-8 without NUL. No separate content-size limit exists beyond request-body limits. The first-line shebang selects the in-container interpreter. Names are cluster-unique DNS subdomains; generateName is unsupported. See [Script design](data-models~script.md). Resource API, BuildInfo-generated observed scriptRefs, and Runner retrieval/execution are implemented.

## 7. Job

**API:** `/apis/ebs/v1/projects/{project}/jobs`
**Global API:** `/apis/ebs/v1/jobs`
**etcd:** `/registry/ebs/jobs/{project}/{name}`

### Job

```go
type Job struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   JobSpec   `json:"spec,omitempty"`
    Status JobStatus `json:"status,omitempty"`
}
```

BuildInfo-generated Jobs label Build, spec, and repository using ebs.io/build-name, ebs.io/spec-name, and ebs.io/package-name. Repository labels use [truncation/encoding rules](../../zh/design/labels.md#7-job-构建归属标签) and come from the current parsing result specDepends[specName].repoName.

Job annotation ebs.io/artifacts freezes Project's selected Artifact Manager name, defaulting to default. Runner chooses upload/log endpoints from Gateway's instance list using that name. The annotation is immutable.

When creating a Job, the BuildInfo Controller writes the full commit hash resolved by the Snapshot for the main package repository to `ebs.io/git-commit`. It also copies the parent Build’s `ebs.io/git-ref` annotation when present. Package build history reads both annotations. Existing Jobs remain unchanged.

Under the [retention policy](#project-job-retention), only newly created Jobs with a configured policy receive `metadata.labels["ebs.io/job-retention-period"]`. OldJob inherits the label and original `status.endTime`. Neither object carries a matching annotation.

### JobSpec

```go
type ScriptRef struct {
    Name            string `json:"name"`
    UID             string `json:"uid"`
    ResourceVersion string `json:"resourceVersion"`
}

type JobSpec struct {
    Priority     int64                `json:"priority,omitempty"`
    Runtime      ExecutionType        `json:"runtime,omitempty"`
    RuntimeSpec  runtime.RawExtension `json:"runtimeSpec,omitempty"`
    ScriptRefs   []ScriptRef          `json:"scriptRefs,omitempty"`
    TimeoutSeconds int64              `json:"timeoutSeconds,omitempty"`
    Resources    ResourceRequirements `json:"resources,omitempty"`
    NodeSelector map[string]string    `json:"nodeSelector,omitempty"`
    Tolerations  []Toleration         `json:"tolerations,omitempty"`
    Payload      string               `json:"payload,omitempty"`
}
```

| Field | Go type | Required | Meaning |
|-------|---------|----------|---------|
| priority | int64 | No | Higher first; default 0 |
| runtime | ExecutionType | No | ct/container, vm/virtual machine, hw/physical host; omitted means ct. Independent of Docker/containerd implementation |
| runtimeSpec | runtime.RawExtension | No | Runtime-specific configuration; creation/main update rejects decoded privileged=true; runtime interprets remaining fields |
| scriptRefs | []ScriptRef | No | Empty uses image entrypoint; otherwise fetch in order with first as main, unique names. Records observed name/UID/resourceVersion at Job creation, not execution-time content pinning; see Script design |
| timeoutSeconds | int64 | No | Maximum runtime seconds; default 7200 |
| resources | ResourceRequirements | No | Requests/limits |
| nodeSelector | map[string]string | No | Exact Runner label matches, such as ebs.io/runner-arch |
| tolerations | []Toleration | No | Accepted Runner taints |
| payload | string | No | CT build JSON business input written to /workspace/payload.json; other runtimes follow their own entrypoint conventions |

### ResourceRequirements

```go
type ResourceRequirements struct {
    Requests map[string]string `json:"requests,omitempty"`
    Limits   map[string]string `json:"limits,omitempty"`
}
```

The scheduler uses requests such as {"cpu":"4","memory":"8Gi"}. CPU requests also determine relative CPU shares. Explicit limits such as {"cpu":"8","memory":"16Gi"} cap container usage. The API server defaults each missing request to its corresponding limit. Both maps use string keys and values.

### Toleration

```go
type Toleration struct {
    Key      string             `json:"key,omitempty"`
    Operator TolerationOperator `json:"operator,omitempty"`
    Value    string             `json:"value,omitempty"`
    Effect   TaintEffect        `json:"effect,omitempty"`
}
```

key matches a Runner taint; operator is Equal or Exists, default Equal; value works with key. effect is NoSchedule, PreferNoSchedule, or NoExecute; omission matches all effects. Currently NoExecute blocks new scheduling like NoSchedule and does not evict running Jobs.

### JobStatus

```go

type JobStatus struct {
    ResourceUsage *ResourceUsage `json:"resourceUsage,omitempty"`
    Phase      JobPhase    `json:"phase,omitempty"`
    Stage      JobStage    `json:"stage,omitempty"`
    Result     *JobResult `json:"result,omitempty"`
    Runner     string      `json:"runner,omitempty"`
    StartTime  metav1.Time `json:"startTime,omitempty"`
    EndTime    metav1.Time `json:"endTime,omitempty"`
    Message    string      `json:"message,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| phase | JobPhase | Pending / Running / Succeeded / Failed / Aborted; last three terminal |
| stage | JobStage | Pending / Running / PostRun; failure retains last reached stage, never a Failed stage |
| result | *JobResult | Succeeded / BuildFailed / InstallFailed; absent means no reliable script result. Independent of overall phase after execution/upload/sealing |
| runner | string | Executing Runner name |
| startTime / endTime | metav1.Time | Start/end timestamps |
| message | string | Execution/upload error, not structured install-check results |

### Job memory usage

`status.resourceUsage.memory` is optional. Gateway allows only the assigned Runner to report it through Job status updates; terminal Job status remains immutable. Existing Jobs without a summary remain valid. This API contract does not enable runtime collection by itself; Runner collection and reporting are implemented separately.

| Field | Go type | Meaning |
|-------|---------|---------|
| peakBytes | *uint64 | Peak memory usage in bytes; omitted when unknown |
| peakSource | string | `kernel` for a kernel-recorded peak exposed by the runtime API; `sampled` for the largest observed sample, which may miss short spikes. Required with peakBytes and absent without it |
| oomKills | *uint64 | Observed OOM kill count; omitted when unavailable, explicit zero means a known zero |
| oomObserved | *bool | Runtime evidence that OOM occurred; omitted when unknown. Does not substitute for an OOM kill count |
| collectionStatus | string | Required: `complete`, `partial`, or `unavailable`. `complete` requires both a kernel peak and an OOM kill count; sampled peaks or missing metrics use `partial`; no usable metrics use `unavailable` |
| reason | string | Optional collection limitation or failure explanation, at most 4096 bytes |

### JobResult

```go
type JobResult struct {
    Status      JobResultStatus        `json:"status"`
    MissingDeps map[string]MissingDep  `json:"missingDeps,omitempty"`
}
```

- Succeeded: build/install check passed; default script logs and ignores non-dependency installation errors.
- BuildFailed: script reports build failure.
- InstallFailed: build succeeded, install dependencies failed; only this result permits missingDeps.
- Pre-build missing BuildRequires belongs to BuildInfo diagnostics, not missingDeps.
- Script success plus upload failure means result.status=Succeeded and phase=Failed.
- Install failure plus successful upload/sealing means result.status=InstallFailed and phase=Succeeded; artifacts remain materializable.
- nil result is not success; exit code zero does not synthesize it.

### Job deletion lifecycle

Jobs default to ebs.io/job-archive and permit deletion only at terminal phase. Upper layers abort nonterminal Jobs through /abort and confirm termination first. Deletion archives into OldJob before removing source; source Job neither cleans artifacts nor auto-aborts. OldJob defaults to ebs.io/job-cleanup and owns artifact/log cleanup. These finalizers belong to separate objects without switching.

OldJob inherits neither source deletion markers nor archive/other finalizers. A server-only source annotation persists retain/delete intent: retain keeps OldJob; delete continues its deletion. A deleting terminal Job freezes business content; UID and snapshot digest confirm archival. For delete intent, confirm OldJob's deletion marker before releasing source archive finalizer. Actual cleanup waits for source disappearance and archival confirmation. OldJob uses the common ES Document and CAS-deletes the whole document after cleanup; upper layers ensure archival writes/retries ended and never recreate it afterward. No deletion/archive phase is added. See [API Server](ebs-apiserver.md) for concurrency, recovery, and versions.

### Historical Job snapshots (oldjobs)

Expiration and ordinary deletion archive to Elasticsearch before source removal. Default delete policy continues OldJob/artifact deletion; archive policy retains them. ES failure leaves source protected by finalizer. Reuse Job/JobList without an OldJob type.

| Item | Contract |
|------|----------|
| Project query | GET /apis/ebs/v1/projects/{project}/oldjobs[/{name}] |
| Internal cross-Project query | GET /apis/ebs/v1/oldjobs |
| ES alias / initial index | ebs-oldjobs / ebs-oldjobs-v1 |
| Document ID | {project}/{jobName} |
| Snapshot | Frozen business metadata/spec/status with source UID; independent lifecycle metadata |
| Version | OldJob uses ES resourceVersion; source version is only for CAS, archival confirmed by UID/digest |

Gateway exposes history read-only. Internally, named conditional DELETE and controlled finalizers are available. Historical objects do not participate in scheduling/Watch and are not implicitly merged into jobs queries. Archival retains original files and transfers cleanup ownership without copying them. See [API Server](ebs-apiserver.md) for mappings, version conflicts, and retention.

## 8. Runner

**API:** `/apis/ebs/v1/runners`
**etcd:** `/registry/ebs/runners/{name}`

### Runner

```go
type Runner struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   RunnerSpec   `json:"spec,omitempty"`
    Status RunnerStatus `json:"status,omitempty"`
}
```

apiVersion is ebs/v1; kind is Runner. metadata is required ObjectMeta, spec required RunnerSpec, and status RunnerStatus. Registration sets ebs.io/runner-type and ebs.io/runner-arch labels from spec.type/arch.

### RunnerSpec

```go
type RunnerSpec struct {
    InstanceID   string        `json:"instanceID,omitempty"`
    Type          ExecutionType `json:"type,omitempty"`
    Arch          string        `json:"arch,omitempty"`
    Unschedulable bool          `json:"unschedulable,omitempty"`
    Taints        []RunnerTaint `json:"taints,omitempty"`
}
```

| Field | Go type | Required | Meaning |
|-------|---------|----------|---------|
| instanceID | string | Yes | Persistent installation UUID, canonical lowercase v4; must match for same-name recovery |
| type | ExecutionType | Yes | ct / vm / hw, shared with Job runtime; Agent defaults ct |
| arch | string | Yes | CPU architecture, not restricted to an enum |
| unschedulable | bool | No | Block new assignments |
| taints | []RunnerTaint | No | Scheduling taints |

Scheduling labels reside only in metadata.labels. instanceID/type/arch are immutable; instanceID cannot be changed or cleared.

### RunnerTaint

```go
type RunnerTaint struct {
    Key    string      `json:"key"`
    Value  string      `json:"value,omitempty"`
    Effect TaintEffect `json:"effect"`
}
```

key/value describe the taint. effect is required TaintEffect: NoSchedule / PreferNoSchedule / NoExecute; see Toleration for scheduling semantics.

### RunnerStatus

```go
type RunnerStatus struct {
    Phase       RunnerPhase        `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    Capacity    map[string]string  `json:"capacity,omitempty"`
    Allocatable map[string]string  `json:"allocatable,omitempty"`
    Addresses   []RunnerAddress    `json:"addresses,omitempty"`
    Info        RunnerInfo         `json:"info,omitempty"`
    Heartbeat   metav1.Time        `json:"heartbeat,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| phase | RunnerPhase | Online / Offline / Evicted |
| conditions | []metav1.Condition | Detailed conditions; Agent does not currently populate them |
| capacity | map[string]string | cpu logical count, memory in Mi, ephemeral-storage in Gi |
| allocatable | map[string]string | cpu/memory currently equal capacity; ephemeral-storage is free space on Agent work-directory filesystem in Gi |
| addresses | []RunnerAddress | Host addresses |
| info | RunnerInfo | System/Agent information |
| heartbeat | metav1.Time | Last heartbeat |

API Server creates Runner Offline. After initialization and readiness for tasks, the initial heartbeat sets Online. Explicit shutdown or heartbeat timeout sets Offline. Busy/idle derives from bound Jobs, not Runner phase.

### Runner eviction state

Evicted stops new assignments: Scheduler PhaseFilter accepts only Online. Bound Jobs continue without automatic abort/migration. Runner Controller does not change Evicted to Offline. Agent rereads latest Runner before heartbeat/offline writes, preserves Evicted, and includes resourceVersion. On conflict, do not replay stale state; reread on next report. Explicitly set Online/Offline to remove eviction; subsequent heartbeat restores Offline to Online. Evicted does not replace spec.unschedulable or other filters.

### RunnerAddress

```go
type RunnerAddress struct {
    Type    string `json:"type,omitempty"`
    Address string `json:"address,omitempty"`
}
```

type currently reports Hostname and, when a non-loopback address is found, InternalIP. address is the address value.

### RunnerInfo

```go
type RunnerInfo struct {
    OS             string `json:"os,omitempty"`
    KernelVersion  string `json:"kernelVersion,omitempty"`
    Arch           string `json:"arch,omitempty"`
    RuntimeVersion string `json:"runtimeVersion,omitempty"`
    AgentVersion   string `json:"agentVersion,omitempty"`
}
```

os, kernelVersion, and arch describe the host. runtimeVersion is not currently populated by Agent. agentVersion is the full build-injected Git commit or unknown when absent.

<a id="shared-structures-and-appendices"></a>

## 9. Shared structures

### PackageRepo

```go
type PackageRepo struct {
    Name          string          `json:"name,omitempty"`
    URL           string          `json:"url,omitempty"`
    Ref           string          `json:"ref,omitempty"`
    CommitID      string          `json:"commitID,omitempty"`
}
```

| Field | Go type | Meaning |
|-------|---------|---------|
| name | string | Spec package name |
| url | string | Spec repository Git URL |
| ref | string | Complete Git ref such as refs/heads/main, refs/tags/v1, refs/merge-requests/501/head; empty uses Snapshot.defaultRef |
| commitID | string | Optional full 40-character lowercase hexadecimal SHA-1; may coexist with ref and takes precedence |

Project.defaultRef, Snapshot.defaultRef, and PackageRepo.ref use full refs/... strings validated by Git ref-name rules. Reject bare branches, commit IDs, and {type,value} objects; fixed commits use commitID. Empty Project defaultRef defaults refs/heads/master; Snapshot has no default. Repository ref may be omitted/empty without automatic filling. Changing Project defaultRef does not rewrite explicit package refs. One Project GET supplies defaultRef/selected packageRepos including commitID to Build Controller; single selects named packages, others copy all.

Resolution precedence is PackageRepo.commitID > PackageRepo.ref > Snapshot.defaultRef. Build override was already frozen into package ref at Snapshot creation; resolution consumes only Snapshot.spec. After Git Server sync satisfies baseline, resolve ordinary ref^{commit}; fixed commitID^{commit} must equal input SHA. Success writes status commitID/cloneURL. No configured ref/commit yields ValidationFailed; missing ref/commit yields ResolveFailed without fallback. Fixed commits must already exist in the synchronized mirror; no arbitrary-SHA upstream fetch is added.

### PackageRepoStatus

Main and associated-source state share this structure; see [multi-source snapshots and execution plans](#multi-source-snapshots-and-execution-plans).

```go
type PackageRepoStatus struct {
    CloneURL       string                  `json:"cloneURL,omitempty"`
    CommitID       string                  `json:"commitID,omitempty"`
    Error          *PackageRepoError       `json:"error,omitempty"`
    SourceManifest *SourceManifest         `json:"sourceManifest,omitempty"`
    Sources        map[string]SourceStatus `json:"sources,omitempty"`
}

type PackageRepoError struct {
    Code      PackageRepoErrorCode `json:"code,omitempty"`
    Message   string              `json:"message,omitempty"`
    Retryable bool                `json:"retryable,omitempty"`
}
```

cloneURL is a logical git-server:///git/... address generated from Git Server clone_path only after this round's sync confirmation. commitID is the pinned main commit, retained if associated sources fail. error describes main/associated resolution; retryable=true continues unfinished work.

Stable PackageRepoErrorCode values are ValidationFailed, SyncFailed, SyncTimeout, ResolveFailed, CommitConflict, and RetryExhausted. Missing map entry means unprocessed; SourcesReady() establishes full success; nonretryable error means skipped.

### Multi-source snapshots and execution plans

Public API, Snapshot admission/resolution, Job source_plan admission/delivery, incremental comparison, Runner address conversion, and default rpmbuild preparation are implemented. No separate resource or Project manifest copy is added. Input/upgrade rules follow the [Script manifest contract](data-models~script.md#8-multiple-source-manifests-and-script-consumption).

Main commitID/cloneURL remain. api/ebs/v1/source_manifest.go owns public types and JSON contracts:

| Field | Meaning |
|-------|---------|
| sourceManifest | Normalized manifest read at the main pinned commit plus present flag. null means unread; confirmed absence stores an empty version=1/present=false manifest; a file means present=true. present is status, not YAML input |
| sources | State by associated source name: originURL, pinned commitID, cloneURL, package-error structure. Explicit manifest commitID must match; otherwise persist resolved ref commit. Unconfirmed commit stays empty and input is recovered from sourceManifest, without duplicating declared ref in status. refFrom stores the selected ref/commit or trimmed SOURCE content as immutable refValue before target commitID; sourceManifest records source/manifestSource and the supplying source status records its commit |

Snapshot persists neither readiness flags nor derived digests. SourcesReady() derives readiness from main commit/cloneURL, non-nil manifest, complete associated results, and errors. Confirmed absent-file empty manifest is ready; nil is unread. Main commit alone does not establish completion. Incremental comparison uses main originURL/commit, normalized manifest, and associated originURL/commit, excluding cloneURL, timestamps, and diagnostics. Sort sources by name, exports by output path, and excludes by path: order-only changes do not rebuild; source/commit/output-rule changes do. Execution adds no source-ready flags, digests, or cross-Job preparation cache.

If main resolves but associated sources fail, retain main/successful sources alongside a top-level package error and remain unready. Messages identify source or manifest-read stage, never credentials/manifest content. Per-source errors hold specifics; the top-level error summarizes.

SourcePlan/SourcePlanSource is validated by API Server, emitted by controllers, address-converted by Runner, and consumed by rpmbuild:

- Retain top-level origin_url, origin_ref, clone_url, commit_id. Emit source_plan only when a manifest exists, including empty/main-only-export manifests; omit when absent. Plan contains version, manifest_present, sources, exports. Each source has name, origin_url, clone_url, commit_id; include exactly one main plus associated sources and only verified pinned commits. Main origin_url/clone_url/commit_id match top-level values.
- Snapshot retains full declarations; Job carries only the fixed execution plan. origin_ref is context, not checkout input. User buildPayload cannot override source_plan.
- Runner rewrites each clone_url only in local payload, keeping main/top-level consistent; never change API objects, origin_url, commit_id, or exports. In the same business container, rpmbuild fetches/checks out pinned commits and applies exports without re-resolving refs or rereading repository manifests to replace the plan.
- Same-package multi-spec Jobs share a plan but prepare independent directories. Retries in one Snapshot reuse it. Custom-command Jobs do not automatically enable it; default RPM or explicitly participating CT paths consume it.

[API Server](ebs-apiserver.md) owns validation; Snapshot Controller owns Git reads/resolution. DeepCopy and API Server OpenAPI are synchronized; the Chinese source tracks Gateway-generated OpenAPI as a separate submission. ES Snapshot status uses dynamic=false: fields persist fully in _source without search indexing or new index fields. Snapshot Controller reads complete objects; BuildInfo projections include complete package source results. No automatic compatibility with old Snapshots is added.

### VersionConstraint

```go
type VersionConstraint struct {
    GT string `json:"gt,omitempty"`
    GE string `json:"ge,omitempty"`
    EQ string `json:"eq,omitempty"`
    LE string `json:"le,omitempty"`
    LT string `json:"lt,omitempty"`
}
```

| Field | Go type | Operator |
|-------|---------|----------|
| gt | string | > |
| ge | string | >= |
| eq | string | = |
| le | string | <= |
| lt | string | < |

## Appendix A: Phase summary

| Resource | Phases |
|----------|--------|
| Project | Active / Terminating |
| Snapshot | Pending / Processing / Active |
| Build | Pending / Prepared / Processing / Success / Failed / Aborted |
| BuildInfo | Pending / Processing / Completed / Failed / Aborted |
| RpmRepo | No process-repository phase; release Pending / Creating / Ready / Failed / Skipped |
| Job | Pending → Running → Succeeded / Failed / Aborted |
| Runner | Offline ↔ Online; Evicted pauses new assignment as described above |

## Appendix B: Structure references

```
ProjectSpec
├── PackageRepo
└── BootstrapRepo

SnapshotSpec
└── PackageRepoStatus

BuildInfoSpec
└── BootstrapRepo

BuildInfoStatus
└── SpecResults
    └── SpecResult
        └── MissingDep ──▶ VersionConstraint

BuildGraphStatus
└── BuildGraphNode ──▶ VersionConstraint

RpmRepoStatus
├── RpmRepoRepositoryStatus
│   └── RepositoryTransition ──▶ RepositoryInput
└── RpmRepoReleaseStatus ──▶ ReleaseTransition

BuildResourceContent
├── ResourceRequirements (default)
└── PackageResourceConfig
    ├── ResourceRequirements (default)
    └── ResourceRequirements (arches)

JobSpec
├── ResourceRequirements
└── Toleration

RunnerSpec ──▶ RunnerTaint
RunnerStatus
├── RunnerAddress
└── RunnerInfo
```
