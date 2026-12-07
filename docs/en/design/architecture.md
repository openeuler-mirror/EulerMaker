# EulerMaker Architecture Design

[中文](../../zh/design/architecture.md) | English

EulerMaker organizes package builds around resource objects and asynchronous control loops. The API stores build intent and state, controllers orchestrate the workflow, Scheduler allocates execution resources, and Runners execute jobs. Source and artifact services supply the data needed for builds.

This document describes system-level boundaries and the complete build lifecycle. Resource definitions are covered in the [data model](../../zh/design/data-models.md); component references are listed at the end. Component documents without English editions link to the Chinese originals.

## 1. Goals and principles

- **A unified resource API**: resource reads and writes go through API Server. Business components do not access etcd or Elasticsearch directly.
- **Explicit state ownership**: `metadata/spec/status` separates object identity, desired inputs, and observed results. Each component maintains the state it owns and coordinates through the API.
- **Asynchronous progress and recovery**: list/watch or periodic list operations drive reconciliation. Conditional writes, persistent checkpoints, and idempotent operations handle repeated events and restarts.
- **Separate control and data paths**: APIs handle resources and scheduling information; Git Server provides source access; Artifact Manager handles log, RPM, and repository content. Large files do not pass through the resource proxy path.
- **Pinned build inputs**: snapshots record source commits, and build configuration is captured at defined stages. Pinning source code alone does not make the entire build environment reproducible.

## 2. Overall architecture

![EulerMaker architecture](../../assets/architecture.png)

Arrows indicate the main call directions, not a serial execution sequence. Runner connections are grouped toward the access and artifact services: resource requests go through Gateway, while log uploads, artifact uploads, and file-signing requests go directly to Artifact Manager. Both internal and external Runners initiate requests. The arm64 / amd64 nodes are examples; supported architectures depend on the build images and execution environments. Additional paths for source retrieval, upstream repositories, and file persistence are described below.

The three main paths are:

| Path | Flow and boundary |
| --- | --- |
| Resource control | External callers and Runners access API Server through Gateway; Scheduler and controllers connect directly to API Server over the controlled internal network |
| Source preparation | Controllers use Git Server to resolve source information; build containers prepare sources at pinned commits. Build scripts define origin access, LFS handling, and external Source/Patch downloads |
| Artifact processing | Runners upload directly to Artifact Manager; RpmRepo Controller submits materialization and publication requests and queries their results; Artifact Manager validates manifests and RPMs before processing the data |

etcd and Elasticsearch are primary stores with different responsibilities, not a primary database and its search replica. Job and Runner use etcd's native resourceVersion and list/watch. Other resources use Elasticsearch CRUD, paginated queries, and periodic list operations; watch is not emulated. Artifact Manager persists artifact content and its private metadata separately from the resource stores.

## 3. Components and state ownership

| Component | Decisions or facts it owns |
| --- | --- |
| Gateway | External authentication, authorization, public-read boundaries, rate limiting, and resource proxying |
| API Server | Resource validation, defaults, conditional writes, subresources, persistence, and IAM account/credential consistency |
| Build Controller | Build stage progression, creation of Snapshot and BuildInfo and of RpmRepo for non-single builds, and aggregation of Build results |
| Snapshot Controller | Pinning the resolved source references |
| BuildInfo Controller | Dependency resolution, build sets, Job dispatch, result collection, and persistent BuildGraph checkpoints |
| RpmRepo Controller | Process-repository input batches, publication checkpoints, repository state, and cleanup coordination |
| Job / Runner Controller | Job lifecycle and history handling, and Runner availability assessment |
| Scheduler | Runner selection and Job assignment state |
| Runner | Registration, heartbeats, assigned-job execution, log/artifact uploads, result reporting, and recovery |
| Git Server | Git repository caching, reference resolution, and source queries |
| Artifact Manager | Log/file ingestion, manifest sealing, optional signing, repository materialization, and release activation |

Project defines a distribution build environment and its ownership boundary. Build, Snapshot, BuildInfo, BuildGraph, RpmRepo, and Job are project-scoped; Runner, Config, and Script are cluster-scoped. IAM uses a separate API group. See the [data model](../../zh/design/data-models.md) for complete field and scope definitions.

BuildInfo Controller maintains BuildGraph; there is no separate BuildGraph controller. Artifact Manager's manifest is the source of truth for the log and artifact collection, while Job is the source of truth for execution progress. Neither replaces the other. Artifact Manager does not write business API objects, and controllers do not scan its internal directories.

The frontend and ebsctl are clients of Gateway and the artifact APIs. The optional [Release Management](../../zh/design/release-management.md) component synchronizes project package lists through Gateway, keeping external distribution manifest formats out of the core build workflow.

## 4. Complete build lifecycle

![Complete build lifecycle](../../assets/build-lifecycle.png)

1. **Accept build intent**: a user creates a Build through Gateway. API Server validates the input, and Build Controller prepares child resources by stage. Build targets are identified by Project and architecture.
2. **Pin source and environment inputs**: Snapshot Controller resolves source references and records commits. Build Controller selects an image from `Config/build-target` and records it in BuildInfo. See [Build Controller](../../zh/design/controller-manager~build-controller.md) for when other inputs are captured.
3. **Resolve and dispatch**: BuildInfo Controller persists the dependency graph, selects packages ready to build, reads `Config/build-resource` and the selected Script, and creates Jobs. See [Script](../../zh/design/data-models~script.md) for source preparation and default RPM behavior.
4. **Schedule and execute**: Scheduler assigns a Runner. The Runner receives jobs through its own scoped list/watch, prepares the payload and scripts, starts the build container, and continuously collects logs.
5. **Seal uploads and report results**: after execution ends, Runner enters PostRun, seals logs, artifacts, and the manifest, then reports the final Job state. Build results, installation-check results, and upload outcomes are handled separately; retrying uploads does not rerun the build.
6. **Advance the process repository**: for non-single builds, RpmRepo Controller queries successful Jobs, freezes an input batch, and requests materialization from Artifact Manager. Artifact Manager validates the inputs and generates an immutable version. After confirming the result, the controller advances the process-repository pointer for subsequent dependent builds.
7. **Publish and finalize**: once builds and input consumption converge, non-single builds publish or skip publication according to policy, and Build Controller aggregates the result. Single builds do not create RpmRepo and do not depend on this build's process-repository or publication workflow for finalization.

“Build finished,” “job succeeded,” and “repository published successfully” are distinct conclusions. Some failed packages do not necessarily prevent publication for a non-single build; `publish=false` can retain the process repository while skipping release publication. Precise state transitions and publication gates are defined by [BuildInfo Controller](../../zh/design/controller-manager~buildinfo-controller.md), [Build Controller](../../zh/design/controller-manager~build-controller.md), and [RpmRepo Controller](../../zh/design/controller-manager~rpmrepo-controller.md).

## 5. Consistency and trust boundaries

### Asynchronous consistency

- **Object replacement and concurrent updates**: UID distinguishes recreated objects with the same name, and resourceVersion protects concurrent writes. When a write result is unknown, confirm the complete intent rather than replaying an old decision with a newer version number.
- **Persistence before external side effects**: process-repository and publication checkpoints must be confirmed persisted before external requests are submitted. Recovery reuses frozen inputs instead of selecting a different batch.
- **Separate execution from upload**: a Job whose execution has been confirmed complete resumes post-processing from local completion records and upload receipts. Interrupted uploads must not trigger duplicate build execution.
- **Deletion is a coordination protocol**: stop producing new work, drain in-flight operations, clean up inputs and repositories, then remove the finalizer owned by the responsible component. A terminal business state does not prove cleanup is complete or bypass deletion confirmation.

See [Controller Manager](../../zh/design/controller-manager.md) for the shared queue and write-confirmation model. Component designs define their own checkpoints and stop ordering. A user abort is a logical state change; it does not promise immediate process termination or rollback of an activated repository.

### Identity and access

External users, automation clients, and Runners access resource APIs through Gateway. Gateway authorizes user and machine identities; API Server performs full business validation. See [Gateway](../../zh/design/ebs-gateway.md) for public reads, management permissions, and Runner-scoped access.

Scheduler, controllers, and Gateway use internal component identities to connect to API Server. **Client-certificate authentication is implemented, but resource and operation permissions are not yet separated by component.** mTLS authentication is not equivalent to least-privilege authorization. Network access to API Server and internal IAM endpoints must be restricted. Development configurations that disable client-certificate verification are not suitable for production. See [API Server internal authentication and authorization](ebs-apiserver.md#internal-mtls-authentication-and-authorization) for the constraints.

Artifact Manager verifies caller identities through Gateway and enforces its own endpoint-specific authorization. Ordinary uploads and build-time signing have different rules: file signing also checks the Job identity, Runner assignment, running state, and Project conditions. See [Artifact Manager](../../zh/design/artifact-manager.md). Runner does not expose machine-account credentials to build containers; build-time signing uses a controlled proxy.

Build containers execute code supplied by package repositories and should be deployed separately from the control plane. Runtime sockets, persistent directories, and network access require deployment-level protection. A runtime namespace is not a security isolation boundary.

## Design tradeoffs

| Choice | Problem addressed | Cost and constraints |
| --- | --- | --- |
| Reconciliation and durable checkpoints | Resume progress after restarts or ambiguous request results | Distinguish rejected writes from unknown outcomes; convergence is asynchronous, and external effects are not guaranteed exactly once |
| Resource writes through API Server | Centralize validation, conditional updates, and field semantics | Control-plane progress depends on API availability; cross-object and cross-storage operations still need business protocols, not a global transaction |
| Separate etcd and Elasticsearch responsibilities | Watch active Jobs/Runners and query other resources through pagination | Controllers need both event and polling recovery paths; resources do not share identical query, Watch, or version-ordering semantics |
| Local filesystem storage in Artifact Manager | Organize artifacts and repositories with hard links and atomic replacement | Requires filesystem and single-writer guarantees; capacity, backups, and shared replicas need explicit design, and object storage is not a drop-in replacement |
| Synchronous build-time file signing | Return files directly to build scripts without durable signing tasks | Interrupted requests require client retransmission; results are not cached, and repeated signing may produce different bytes |

These are current implementation choices, not a general ranking of technologies. New capabilities should first define inputs, state ownership, outcome confirmation, and recovery boundaries in their owning component before extending APIs.

## Operational and delivery boundaries

- **Readiness is not end-to-end availability**: distinguish process startup, cache synchronization, and external dependencies. Artifact Manager probes do not continuously prove storage or signing-service availability; Release Management readiness does not mean every binding has synchronized successfully.
- **Recovery is not a guarantee of lossless upgrades or arbitrary downgrades**: check resource fields, mappings, disk records, scripts, and inter-component protocols together. A rollback must establish that the older version can read current data, not merely restore an older image.
- **Backups cover multiple sources of truth**: etcd, Elasticsearch, Git mirrors, and artifact directories have different recovery boundaries. Cross-storage consistency and recovery times require deployment exercises; a component's retry mechanism does not establish a system-wide SLA.

See the [deployment guide](../../../deploy/kubernetes/README.md) for procedures. Component designs retain their own readiness, shutdown, persistence, and acceptance constraints without duplicating installation instructions.

## 6. Current limitations and further reading

- **Internal least-privilege authorization is incomplete**: component-certificate authentication exists; operation authorization still depends on future implementation and current network restrictions.
- **Retries do not imply multi-replica safety**: each component defines its active-instance, shared-storage, and recovery constraints. For example, RpmRepo Controller currently guarantees only a single active instance.
- **Pinned source code does not guarantee reproducible builds**: scripts, images, dependency repositories, and external downloads may still change.
- **Control-plane state is not immediate proof of external side effects**: process termination, file sealing, release activation, and deletion have separate confirmation points.

References without an English edition link to the Chinese documents:

| Topic | Documentation |
| --- | --- |
| Resource fields, labels, and configuration | [Data models](../../zh/design/data-models.md), [labels](../../zh/design/labels.md), [Config](../../zh/design/data-models~config.md) |
| APIs, authentication, and authorization | [API Server](ebs-apiserver.md), [Gateway](../../zh/design/ebs-gateway.md) |
| Sources and dependency orchestration | [Git Server](../../zh/design/git-server.md), [Snapshot Controller](../../zh/design/controller-manager~snapshot-controller.md), [BuildInfo Controller](../../zh/design/controller-manager~buildinfo-controller.md) |
| Scheduling and execution recovery | [Scheduler](../../zh/design/scheduler.md), [Runner](../../zh/design/runner.md), [Script](../../zh/design/data-models~script.md) |
| Artifacts and publication | [Artifact Manager](../../zh/design/artifact-manager.md), [RpmRepo Controller](../../zh/design/controller-manager~rpmrepo-controller.md) |
| Deployment constraints and procedures | [Kubernetes deployment design](../../zh/design/kubernetes-deployment.md), [deployment guide](../../../deploy/kubernetes/README.md), [Compose development environment](../../../hacks/README.md) |

Deployment guides and repository manifests are authoritative for commands, ports, certificates, and storage volumes. This architecture document does not maintain a duplicate configuration list.
