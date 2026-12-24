# EulerMaker Label Conventions

[中文](../../zh/design/labels.md) | English

## 1. Purpose and scope

This document defines the label contract for EulerMaker, including applicable objects, value semantics, writers, modification rights and consumers. Component designs describe their workflows. Register new reserved labels here.

API object labels refer to `metadata.labels`. Keys and values must conform to Kubernetes label syntax. Unlisted labels are custom metadata with no implicit permissions or lifecycle semantics. A Job can explicitly match custom Runner labels through `spec.nodeSelector`.

## 2. API object labels

| Object | Label | Value | Writer | Purpose |
| --- | --- | --- | --- | --- |
| Project | `ebs.io/project-type` | `community` or `personal` | Creator, with `personal` as the API Server default | Project classification, Section 3.3 |
| Project | `ebs.io/member-user.<username>` | `owner` or `builder` | Gateway and project owners | Project membership and authorization |
| Project, Build, Job | `ebs.io/build-purpose` | `gating` or absent for ordinary builds | Ops/Admin owner on Project, API Server on Build, BuildInfo on Job | Gating placement, Section 3.4 |
| Build | `ebs.io/target-arch` | Target architecture | Build creator | Query Builds by target |
| Build | `ebs.io/build-type` | Build `spec.buildType` | Build creator | Query Builds by type |
| RpmRepo | `ebs.io/target-arch` | Same-name Build's `spec.arch` | Build Controller | Query and group repositories by target |
| Job | `ebs.io/build-name` | Parent Build's `metadata.name` | BuildInfo Controller | Find repository input Jobs by Build |
| Job | `ebs.io/spec-name` | Reversibly encoded SPEC name | BuildInfo Controller | Match results and group RpmRepo batches by decoded SPEC name |
| Job | `ebs.io/package-name` | Queryable value derived from `PackageRepo.name`, Section 7 | BuildInfo Controller | Filter Job history by package repository |
| Job | `ebs.io/target-arch` | Target architecture of the parent Build | BuildInfo Controller | Check repository metadata against the Job and Build |
| Job, OldJob | `ebs.io/job-retention-period` | Optional positive whole hours or days such as `12h` or `30d` | BuildInfo Controller copies the Project annotation. OldJob inherits it. | Immutable presence and value after creation. Select [history cleanup candidates](controller-manager~job-controller.md#job-retention). |
| Runner | `ebs.io/runner-type` | Matches `spec.type` | Runner | Execution type |
| Runner | `ebs.io/runner-arch` | Matches `spec.arch` | Runner | Architecture for exact `nodeSelector` matching |
| Runner | `ebs.io/runner-capability.<name>` | Defined per capability | Runner | Self-declared capability for exact `nodeSelector` matching |
| Runner | `ebs.io/zone` | Deployment-defined zone | Ops/Admin or system | Scheduling zone maintained by administrators |
| Runner | `ebs.io/pool` | `gating` identifies the gating pool | Ops/Admin or system | Select a pool for gating Jobs |

EulerMaker reserves the `ebs.io/` prefix. Unregistered labels under this prefix have no stable public semantics.

## 3. Project labels

### 3.1 Owners

```yaml
metadata:
  labels:
    ebs.io/member-user.alice: owner
    ebs.io/member-user.bob: builder
    ebs.io/member-user.carol: owner
```

When Gateway creates a project it assigns the current user the `owner` role. All owners have equal rights to manage the project, members and builds. Each uses one [project quota slot](ebs-apiserver.md#user-project-count-quota). Owners may leave or be demoted provided at least one enabled owner remains outside deletion. Disabling or deleting users must preserve the same invariant.

### 3.2 Members

One label per username assigns `owner` or `builder`. Both may create and abort builds, abort Jobs and watch project Jobs. Builders cannot edit the project, manage members or delete Builds. Service tokens cannot change membership. Project subresources inherit project permissions.

Back up labels and pause project and user changes before upgrading. Upgrade all API Server replicas first. Through the internal API replace `ebs.io/owner-user: alice` with `ebs.io/member-user.alice: owner` and change other members' legacy `"true"` values to `builder`. Review each former `editor` role and verify whether existing `owner` markers should grant ownership. Check ownership and quotas before switching Gateway and clients. There is no automatic migration or legacy format support.

### 3.3 Project classification

The reserved `ebs.io/project-type` label accepts only `community` and `personal`. There is no corresponding spec field.

- On creation and ordinary updates API Server supplies `personal` for a missing label. Explicit empty or unknown values return `422 Invalid`. Reads interpret missing labels as personal without writing back to old objects.
- Ordinary users can create only personal projects. They may add `personal` to an unlabeled legacy object but cannot change or remove an existing type. Ops and Admin can specify a type on creation and change it for projects they own.
- Gateway enforces these permissions. For ordinary users it applies JSON Patch or Merge Patch to the latest object, checks the full candidate's type and access labels and sends a PUT with the original resourceVersion. This protects against metadata/labels replacement, move/copy operations and concurrent edits.
- Project `/status` updates preserve stored labels and cannot change classification.
- Classification does not affect public reads or member permissions. A personal project need not belong to the current user.

The console defaults to the community tab. Switching tabs resets pagination and uses the existing `labelSelector`.

| Tab | Selector |
| --- | --- |
| Community projects | `ebs.io/project-type=community` |
| Personal projects | `ebs.io/project-type!=community` |

The inequality selector includes unlabeled legacy projects. Filtering precedes server pagination. Ignore outstanding responses from the previous tab. Ordinary users create personal projects through the form. Ops and Admin can select a type. YAML imports preserve explicit labels for server validation.

### 3.4 Gating builds

A Project may specify `ebs.io/build-purpose=gating`. Absence indicates an ordinary build. API Server rejects empty or unknown values.

Only Ops or Admin may set the label at creation. Gateway still assigns ownership to the creator. Adding, changing or removing it later requires both ownership and Ops or Admin privileges. Ordinary owners may preserve the label while editing other settings. Privileged owners may also edit spec, annotations and other permitted labels in the same request. Nonowners cannot change the purpose. PUT and PATCH validate the same candidate fields. `/status` cannot change labels.

For every Build type, API Server captures purpose from the same Project read used during creation, overriding any submitted purpose or removing the label for ordinary projects. Purpose becomes immutable. Later Project changes leave existing Builds unchanged. BuildInfo propagates the Build label to Jobs and retains it on redispatch.

A gating Runner needs both the pool label and the taint below. Ops and Admin can maintain them in the console.

```yaml
metadata:
  labels:
    ebs.io/pool: gating
spec:
  taints:
    - key: ebs.io/dedicated
      value: gating
      effect: NoSchedule
```

Initial registration can also set the taint with `--taints=ebs.io/dedicated=gating:NoSchedule`. Administrators manage the pool label separately from Runner capability arguments.
Gating Jobs keep their architecture selector, add `ebs.io/pool=gating` and tolerate the taint with Equal. Ordinary build Jobs receive no such toleration. Gating Jobs wait for capacity without falling back to ordinary Runners. The taint is necessary to keep ordinary Jobs off the pool.

These placement rules apply to controller-generated Jobs. Job API authorization is separate. Direct Job creators can explicitly supply selectors and tolerations.

## 4. Build query labels

Builds identify the target and type through these labels.

```yaml
metadata:
  labels:
    ebs.io/target-arch: x86_64
    ebs.io/build-type: full
```

`ebs.io/target-arch` and `ebs.io/build-type` must exactly match Build `spec.arch` and `spec.buildType` respectively. No case folding or alias conversion applies. API Server fills missing labels from spec on creation or update and returns `422 Invalid` for explicit inconsistencies.

Combine label and status selectors with the default descending creation order to find the latest Build for a target.

```text
labelSelector=ebs.io/target-arch=x86_64,ebs.io/build-type=full
fieldSelector=status.phase=Processing,status.stage=build
limit=1
```

`limit=1` selects one record across the entire filtered result. It performs no per-target aggregation.

## 5. Runner scheduling labels

Example Runner registration data

```yaml
metadata:
  labels:
    ebs.io/runner-type: ct
    ebs.io/runner-arch: x86_64
    ebs.io/runner-capability.rpmbuild: "true"
    ebs.io/zone: local
spec:
  type: ct
  arch: x86_64
```

- Creation requires `ebs.io/runner-type` and `ebs.io/runner-arch` matching `spec.type` and `spec.arch` respectively. API Server performs authoritative validation.
- Runner can declare or update only type, architecture and `ebs.io/runner-capability.*` labels.
- Ops, Admin or system maintain `ebs.io/zone` and custom management labels. Runner PUT/PATCH must preserve them. The console makes type, architecture and capability labels read-only. Ops and Admin can edit other labels.
- Runner `--labels` accepts only `ebs.io/runner-capability.*` and applies them on first creation. Reregistration and creation conflict recovery leave capabilities unchanged even if the argument changes, is absent or is empty. Type and architecture labels stay consistent with spec. Heartbeats leave labels untouched. Capabilities confer neither administrative permissions nor trusted pool membership.
- Scheduler's `NodeSelectorFilter` compares each Job `spec.nodeSelector` entry exactly against Runner labels.
- RuntimeFilter checks Job `spec.runtime` against Runner `spec.type` independently of `ebs.io/runner-type`.

The design introducing a capability must define the meaning and value domain of `<name>` in `ebs.io/runner-capability.<name>`. Unregistered capabilities participate only in generic `nodeSelector` matching.

## 6. Build container labels

Runner sets at least these labels when creating a build container.

| Label | Value |
| --- | --- |
| `ebs.io/project` | Job `metadata.namespace` |
| `ebs.io/job` | Job `metadata.name` |
| `ebs.io/runner` | Runner `metadata.name` |

These container runtime labels are separate from EBS API `metadata.labels`. Runner uses them to find containers after restart for idempotent recovery, stopping and cleanup. They cannot authorize API calls or influence scheduling.

## 7. Job build ownership labels

BuildInfo Controller sets the following labels when creating a Job.

| Label | Purpose |
| --- | --- |
| `ebs.io/build-name` | Parent Build name generated from a unique UUID. RpmRepo Controller uses it to identify repository inputs and isolate queues. |
| `ebs.io/spec-name` | Reversibly encoded SPEC name for result matching and RpmRepo batch grouping. Artifact metadata determines actual RPM replacement. |
| `ebs.io/package-name` | Associated `Project.spec.packageRepos[].name` for package history in project details. Jobs for different specs in one repository share the package label. |

`ebs.io/spec-name` has no fixed prefix. Preserve ASCII letters, digits and non-final `-` and `.` characters. Escape other UTF-8 bytes as `_HH` using uppercase hexadecimal, including `_` and trailing `-` and `.`. For an initial non-alphanumeric byte or literal `X`, encode the first byte as `X_HH` to keep the first character valid and the encoding reversible. Decode before use. The console applies the same encoding when building selectors from raw SPEC names. Encoded SPEC names over the label length limit are currently unsupported.

BuildInfo Controller derives `ebs.io/package-name` from `specDepends[specName].repoName` in the current parse result when creating the Job. Do not reread a possibly changed Project or infer ownership from the spec or Job name. If the mapping is missing, wait for parsing or report a deterministic error without creating a Job. Omit the same-name annotation.

`ebs.io/package-name` uses the same byte encoding as `ebs.io/spec-name`. If longer than 63 characters, keep the first 63 and strip trailing `-`, `_` and `.` to satisfy Kubernetes label syntax. Untruncated values decode to the original name. Truncation can lose information and create collisions, combining histories for distinct packages. Consumers encode the full `PackageRepo.name` for selectors. Job stores no separate original name. The UI displays the full name from Project. Existing Jobs retain their labels. If encoding changes for a name, queries using its new value omit the old Jobs.

BuildInfo Controller resolves `Job.spec.resources` from cluster-level `Config/build-resource` field `spec.content` at creation. No Job annotation records the configuration source. Scheduling uses the saved requirements.

The three ownership labels are mandatory for new build Jobs and immutable after creation. RpmRepo Controller selects candidates by `ebs.io/build-name` and decodes `ebs.io/spec-name` for spec ownership. Never infer either relationship from object names. API Server validates package label syntax and protects these fields on ordinary and `/status` updates. Existing Jobs receive no backfill. Package history excludes Jobs without the package label.

## 8. Queries and extensions

- ES-backed resources support Kubernetes-style label selectors. Job and Runner use the native etcd generic store selectors.
- Only Gateway authorization logic interprets access labels. Ordinary selectors cannot establish a security boundary.
- Match Job `spec.nodeSelector` to Runner labels explicitly. Never infer implicit scheduling labels from object names.
- Prefer the `ebs.io/` prefix for new system labels. Document target objects, writers, modification rights, values and consumers here.
- Removing or changing label semantics changes API behavior. Update producers, consumers, validation, permissions, query examples and tests together.
