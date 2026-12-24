# controller-manager Functional Specification

[Chinese](../../zh/specifications/controller-manager.md) | English

## 1. Overview

### 1.1 Purpose

controller-manager turns project build requests into pinned source snapshots, package Jobs and publishable RPM repositories. Check Build for overall results, BuildInfo for package execution, skips and failures, and RpmRepo for artifact inclusion and publication.

### 1.2 Scope

This document covers the six controllers and their operation for developers, testers and operators verifying execution, recovery and deletion. Incremental skip rules apply to graphs with recorded trigger seeds.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| Reconciliation | Read current resources, compare against desired state, take the next action and record its outcome |
| Direct baseline | Previous published build referenced for the same project and architecture |
| Seed | Package selected by incremental comparison or explicitly requested for an independent build |
| Downstream package | Direct consumer selected because of a capability supplied by a seed |
| Dispatch generation | Execution round for a spec within one BuildInfo, distinguishing initial builds and rebuilds |
| Intermediate repository | RPM repository updated in batches during a build for subsequent dependency resolution and installation |
| finalizer | Marker preventing final deletion until associated data has been cleaned up |

### 1.4 Responsibilities and boundaries

Gateway authenticates and authorizes users. API Server validates and stores resources. controller-manager creates Jobs and tracks results. Scheduler selects nodes and Runner executes builds. Git Server synchronizes sources. Artifact Manager generates repositories, publishes, rolls back and removes data.

## 2. Functional architecture

### 2.1 Functional areas

| Controllers | Main inputs | Responsibility |
| --- | --- | --- |
| Build | Project, build request and release baseline | Prepare direct children and summarize execution and publication |
| Snapshot | Repositories and source refs | Pinned commits, clone URLs and repository outcomes |
| BuildInfo | Snapshot, repository metadata and task status | Package results, dependency graph and Jobs |
| RpmRepo | Job artifacts, build details and publication policy | Repository versions, inclusion records, releases and rollbacks |
| Job | Node availability, Job status and retention policy | Disconnection handling, archival and deletion |
| Runner | Node state and heartbeat | Mark timed-out nodes offline |

Outside single mode, BuildInfo creates runnable Jobs and RpmRepo accepts artifacts in batches. Dispatch proceeds against confirmed repository versions. When all details finish, Build uses the publication policy to decide whether to await release.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [CM-OPS-001](#cm-ops-001) | Operations | Select, start and stop controllers | Supported |
| [CM-OPS-002](#cm-ops-002) | Operations | Detect changes and retry | Supported |
| [CM-OPS-003](#cm-ops-003) | Operations | Check health and monitor operations | Supported |
| [CM-BUILD-001](#cm-build-001) | Build orchestration | Determine baseline and prepare resources | Supported |
| [CM-BUILD-002](#cm-build-002) | Build orchestration | Calculate incremental seeds | Supported |
| [CM-BUILD-003](#cm-build-003) | Build orchestration | Aggregate execution and publication outcomes | Supported |
| [CM-BUILD-004](#cm-build-004) | Build orchestration | Delete Builds and direct children | Supported |
| [CM-SNAPSHOT-001](#cm-snapshot-001) | Source snapshots | Select repositories and pin versions | Supported |
| [CM-SNAPSHOT-002](#cm-snapshot-002) | Source snapshots | Resolve multiple sources and partial failures | Supported |
| [CM-BUILDINFO-001](#cm-buildinfo-001) | Build details and dispatch | Parse specs and select packages | Supported |
| [CM-BUILDINFO-002](#cm-buildinfo-002) | Build details and dispatch | Persist dependencies and break cycles | Supported |
| [CM-BUILDINFO-003](#cm-buildinfo-003) | Build details and dispatch | Decide whether to skip downstream packages | Supported |
| [CM-BUILDINFO-004](#cm-buildinfo-004) | Build details and dispatch | Check dependencies and create Jobs | Supported |
| [CM-BUILDINFO-005](#cm-buildinfo-005) | Build details and dispatch | Record results and determine completion | Supported |
| [CM-BUILDINFO-006](#cm-buildinfo-006) | Build details and dispatch | Abort, stop on errors and clean up | Supported |
| [CM-RPMREPO-001](#cm-rpmrepo-001) | Repository management | Select inputs and persist batches | Supported |
| [CM-RPMREPO-002](#cm-rpmrepo-002) | Repository management | Confirm repository versions | Supported |
| [CM-RPMREPO-003](#cm-rpmrepo-003) | Repository management | Apply publication policy | Supported |
| [CM-RPMREPO-004](#cm-rpmrepo-004) | Repository management | Roll back releases and clean repositories | Supported |
| [CM-JOB-001](#cm-job-001) | Job management | Handle lost execution nodes | Supported |
| [CM-JOB-002](#cm-job-002) | Job management | Determine history retention | Supported |
| [CM-JOB-003](#cm-job-003) | Job management | Archive and clean Job data | Supported |
| [CM-RUNNER-001](#cm-runner-001) | Node management | Detect heartbeat expiry | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| ebs-apiserver | Read configuration, watch resources, submit changes and access history | Pause affected work on uncertain state. Initial sync may fail. |
| Git Server | Sync repositories, resolve refs and read files | Affected snapshot or spec processing stalls |
| Artifact Manager | Query RPM capabilities, process artifacts, publish and clean up | Dependency checks, inclusion, publication or deletion await results |
| rpmspec | Expand specs for target environment | Some errors permit fallback. Unresolvable specs record preparation failure. |
| Scheduler and Runner | Assign and execute Jobs | Dispatched Jobs can wait for placement or completion |

## 3. Functional requirements

### 3.1 Operations

<a id="cm-ops-001"></a>

#### 3.1.1 Select, start and stop controllers

| Property | Specification |
| --- | --- |
| Feature ID | `CM-OPS-001` |
| Actors | Operators |
| Trigger | Start process or signal shutdown |
| Preconditions | Valid API Server address, certificates and settings |
| Inputs | Selection, concurrency and sync deadline |
| Outputs and postconditions | Start the selected controllers. On shutdown, clear readiness and stop processing. |
| Error handling | Invalid settings or initial sync timeout fail startup |
| Acceptance criteria | [CM-AC-001](#cm-ac-001) |

**Business rules**

All six controllers run by default. Include or exclude with `--controllers`. Synchronize required sources before processing. Disabling a controller never delegates its duties.

<a id="cm-ops-002"></a>

#### 3.1.2 Detect changes and retry

| Property | Specification |
| --- | --- |
| Feature ID | `CM-OPS-002` |
| Actors | All controllers |
| Trigger | Resource change, poll or retry due |
| Preconditions | Controller and source started |
| Inputs | Resource key, latest state and prior outcome |
| Outputs and postconditions | Reconcile current state with one active worker per controller key |
| Error handling | Back off transient errors. Permanent errors end this retry chain. |
| Acceptance criteria | [CM-AC-002](#cm-ac-002) |

**Business rules**

Job and Runner use List/Watch. Build, Snapshot, BuildInfo and RpmRepo poll by page. Events prompt rechecks. Verify current state before writing. Switch to slow retries after the fast limit to prevent worker starvation.

<a id="cm-ops-003"></a>

#### 3.1.3 Check health and monitor operations

| Property | Specification |
| --- | --- |
| Feature ID | `CM-OPS-003` |
| Actors | Operators and deployment systems |
| Trigger | Probe or metrics scrape |
| Preconditions | Management port reachable |
| Inputs | Probe path or metrics request |
| Outputs and postconditions | Health, readiness or runtime metrics |
| Error handling | 500 on health failure and 503 when unready |
| Acceptance criteria | [CM-AC-003](#cm-ac-003) |

**Business rules**

Observe process health separately from controller readiness. Stale event sources can revoke readiness. Healthy probes cannot guarantee source access or publication for each project.

### 3.2 Build orchestration

<a id="cm-build-001"></a>

#### 3.2.1 Determine baseline and prepare resources

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILD-001` |
| Actors | Build Controller |
| Trigger | Pending Build discovered |
| Preconditions | Project and settings readable |
| Inputs | Type, architecture, release history and project settings |
| Outputs and postconditions | Determine inputs and enter Prepared when ready |
| Error handling | Leave pending on read failure. An unknown baseline cannot establish empty history. |
| Acceptance criteria | [CM-AC-004](#cm-ac-004) |

**Business rules**

Outside single mode record the direct release baseline for the project and architecture before ensuring a same-name Snapshot. Prepare RpmRepo after Snapshot becomes Active. Inherit baseline repository UID and URL together. A confirmed missing repository or incomplete version permits an empty baseline. Single builds create no new RpmRepo.

<a id="cm-build-002"></a>

#### 3.2.2 Calculate incremental seeds

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILD-002` |
| Actors | Build Controller |
| Trigger | Incremental Snapshot becomes Active |
| Preconditions | Direct baseline known and history verifiable |
| Inputs | Current and baseline sources and completed BuildInfo chain |
| Outputs and postconditions | Write sorted unique entries to Build.spec.packages |
| Error handling | Missing history, cycles or unfinished results prevent assuming empty history |
| Acceptance criteria | [CM-AC-005](#cm-ac-005) |

**Business rules**

Select entire new or source-changed repositories. Include unresolved failures by repository or spec. Trace specified baselines newest first through the first full or incremental build. Newer actual outcomes win. Skipped neither seeds retries nor clears previous failures. Whole repositories supersede individual specs. Exclude removed repositories.

<a id="cm-build-003"></a>

#### 3.2.3 Aggregate execution and publication outcomes

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILD-003` |
| Actors | Build Controller |
| Trigger | Build Prepared or Processing |
| Preconditions | BuildInfo or publication outcome readable |
| Inputs | Package results, publication setting and release.phase |
| Outputs and postconditions | Record execution and publication conditions and final phase |
| Error handling | Fail on missing required children during execution or Failed BuildInfo |
| Acceptance criteria | [CM-AC-006](#cm-ac-006) |

**Business rules**

From Prepared ensure same-name BuildInfo and enter Processing at build stage. Execution succeeds only with nonempty results all Succeeded. Finish here for single or disabled publication. Otherwise Completed BuildInfo enters publish even with failed packages. Ready maps to Build Success and Failed to Build Failed. Preserve the independent BuildSucceed condition.

<a id="cm-build-004"></a>

#### 3.2.4 Delete Builds and direct children

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILD-004` |
| Actors | Build Controller |
| Trigger | Build marked for deletion |
| Preconditions | Current instance holds cleanup finalizer |
| Inputs | Build UID, child states and repository cleanup conditions |
| Outputs and postconditions | Remove own finalizer after direct children disappear |
| Error handling | Wait for cleanup and stop stale operations on replacement |
| Acceptance criteria | [CM-AC-007](#cm-ac-007) |

**Business rules**

For published builds first await repository clearance. BuildInfo and Snapshot can clean independently. BuildInfo owns Jobs and graph cleanup. Delete RpmRepo after BuildInfo disappears. Recheck Build UID and deletion marker last.

### 3.3 Source snapshots

<a id="cm-snapshot-001"></a>

#### 3.3.1 Select repositories and pin versions

| Property | Specification |
| --- | --- |
| Feature ID | `CM-SNAPSHOT-001` |
| Actors | Snapshot Controller |
| Trigger | Pending or Processing Snapshot |
| Preconditions | Parent outside deletion and Git service available |
| Inputs | Project repositories, type, refs or pinned commits |
| Outputs and postconditions | Record actual commits and clone URLs per target |
| Error handling | Wait for synchronization and retain pins across branch movement |
| Acceptance criteria | [CM-AC-008](#cm-ac-008) |

**Business rules**

Only `single` narrows snapshots to selected repositories. Other modes need the full view for comparison and downstream discovery. Resolve refs after asynchronous Git Server synchronization and record logical clone URLs.

<a id="cm-snapshot-002"></a>

#### 3.3.2 Resolve multiple sources and partial failures

| Property | Specification |
| --- | --- |
| Feature ID | `CM-SNAPSHOT-002` |
| Actors | Snapshot Controller |
| Trigger | Primary repository resolved or sources pending |
| Preconditions | Snapshot has not terminated and service configuration is readable |
| Inputs | Manifest, external sources, ref inheritance and confirmed progress |
| Outputs and postconditions | Track per-source resolution. Snapshot may become Active after all repositories have definite results. |
| Error handling | Record a permanent error with diagnostics after retry exhaustion |
| Acceptance criteria | [CM-AC-009](#cm-ac-009) |

**Business rules**

Resolve referenced prerequisites first and reuse completed sources across cycles. Rotate remaining work when the cycle budget expires without consuming retries. Both ready and permanently failed repositories end waiting. Active can include failures.

### 3.4 Build details and dispatch

<a id="cm-buildinfo-001"></a>

#### 3.4.1 Parse specs and select packages

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-001` |
| Actors | BuildInfo Controller |
| Trigger | Begin build detail processing |
| Preconditions | Pinned sources and required configuration available |
| Inputs | Repository selections, specs, type and RPM capabilities |
| Outputs and postconditions | Package results and build scope |
| Error handling | Record PrepareFailed with source key on unresolved specs |
| Acceptance criteria | [CM-AC-010](#cm-ac-010) |

**Business rules**

Prefer rpmspec expansion. Selected expansion errors permit raw header fallback with warnings. Infrastructure failures do not. Full selects all and single only explicit packages. Incremental and specified include seeds and one direct downstream layer matched through build requirements and intermediate repository installation dependencies.

<a id="cm-buildinfo-002"></a>

#### 3.4.2 Persist dependencies and break cycles

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-002` |
| Actors | BuildInfo Controller |
| Trigger | Initial graph preparation outside single mode or runtime installation dependency update |
| Preconditions | Selected packages and valid repository metadata |
| Inputs | Build and installation dependencies, versions and providers |
| Outputs and postconditions | Persist BuildGraph nodes, edges and cycle breakers |
| Error handling | Never dispatch against an unconfirmed candidate graph |
| Acceptance criteria | [CM-AC-011](#cm-ac-011) |

**Business rules**

Persist before dispatch. Cycle breakers may bypass upstream waits on their first pass while still checking build requirements. Ordinary nodes typically run once and cyclic nodes twice. Missing direct upstream output may cancel rebuilds. Runtime installation edges can introduce more breakpoints. Reuse saved graph and breakers after restart.

<a id="cm-buildinfo-003"></a>

#### 3.4.3 Decide whether to skip downstream packages

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-003` |
| Actors | BuildInfo Controller |
| Trigger | First downstream dispatch in incremental or specified mode |
| Preconditions | Recorded triggerSeeds and no Job yet |
| Inputs | Seed outcomes, latest Job inclusion evidence and wait relationships |
| Outputs and postconditions | Dispatch when eligible, wait or record Skipped |
| Error handling | If no seed produced output record UpstreamBuildFailed and seed names with zero dispatches |
| Acceptance criteria | [CM-AC-012](#cm-ac-012) |

**Business rules**

A package that is itself a seed retains independent intent. Downstream packages await terminal seeds and confirmed inclusion for productive seeds. Succeeded and InstallFailed both produce output. Waive only seed waits that form a cycle. Existing RPMs alone cannot trigger downstream work when all seeds lack output.

<a id="cm-buildinfo-004"></a>

#### 3.4.4 Check dependencies and create Jobs

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-004` |
| Actors | BuildInfo Controller |
| Trigger | Spec eligible for dispatch |
| Preconditions | Results, execution image and resources available |
| Inputs | Architecture constraints, dependency versions, script references, source plan and resources |
| Outputs and postconditions | Create a Job with fixed inputs and record generation |
| Error handling | Record ArchUnsupported or, outside single mode, RpmDependsMissing without creating a Job |
| Acceptance criteria | [CM-AC-013](#cm-ac-013) |

**Business rules**

Outside single mode wait for terminal direct upstreams and inclusion of their outputs. Check actual dependencies against intermediate and bootstrap repositories. Full bypasses seed skipping. Single bypasses graph and dependency gates. New Jobs record script name, UID and version, defaulting to rpmbuild. On lost responses check BuildInfo identity, spec and generation.

<a id="cm-buildinfo-005"></a>

#### 3.4.5 Record results and determine completion

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-005` |
| Actors | BuildInfo Controller |
| Trigger | Job change or polling incomplete details |
| Preconditions | Job identity, source and generation verifiable |
| Inputs | Execution phase, build result, installation check and missing dependencies |
| Outputs and postconditions | Update specResults and enter Completed when all entries are terminal and effective dispatch counts satisfied |
| Error handling | Ignore stale instances and mismatched sources. Incomplete results cannot finish early. |
| Acceptance criteria | [CM-AC-014](#cm-ac-014) |

**Business rules**

Use the latest verified Job per spec and retain the highest confirmed generation. InstallFailed can add installation edges. Count PrepareFailed, BuildFailed and RpmDependsMissing as failed packages. Exclude Skipped, ArchUnsupported and InstallFailed. Completed indicates processing ended. Assess package success separately.

<a id="cm-buildinfo-006"></a>

#### 3.4.6 Abort, stop on errors and clean up

| Property | Specification |
| --- | --- |
| Feature ID | `CM-BUILDINFO-006` |
| Actors | BuildInfo Controller |
| Trigger | Parent aborted, input invalid or details deleting |
| Preconditions | Parent and current BuildInfo UID verified |
| Inputs | Parent phase, stop conditions, Jobs and cleanup status |
| Outputs and postconditions | Stop dispatch and record Aborted or Failed or complete cleanup |
| Error handling | Keep diagnostics on partial abort failure and prohibit further dispatch |
| Acceptance criteria | [CM-AC-015](#cm-ac-015) |

**Business rules**

On parent abort request cancellation of nonterminal Jobs by observed UID. For invalid buildPayload persist a stop marker then issue best-effort batched aborts and finish Failed without awaiting all exits. During deletion verify repository clearance and handle Job, OldJob and BuildGraph before removing the finalizer.

### 3.5 Repository management

<a id="cm-rpmrepo-001"></a>

#### 3.5.1 Select inputs and persist batches

| Property | Specification |
| --- | --- |
| Feature ID | `CM-RPMREPO-001` |
| Actors | BuildInfo Controller |
| Trigger | Unprocessed artifacts available |
| Preconditions | Matching RpmRepo outside single mode |
| Inputs | Build identity, architecture, Jobs and processed list |
| Outputs and postconditions | Persist batch inputs and repository version |
| Error handling | Exclude mismatched, incorporated or explicitly skipped Jobs |
| Acceptance criteria | [CM-AC-016](#cm-ac-016) |

**Business rules**

Accept only Succeeded Jobs matching build and architecture. Select at most one Job per spec per batch. Record the pending batch before submitting to Artifact Manager. Resume unfinished batches first.

<a id="cm-rpmrepo-002"></a>

#### 3.5.2 Confirm repository versions

| Property | Specification |
| --- | --- |
| Feature ID | `CM-RPMREPO-002` |
| Actors | BuildInfo Controller |
| Trigger | Repository generation result or retry due |
| Preconditions | Pending batch exists |
| Inputs | Processing outcome, repository UID and URL |
| Outputs and postconditions | Update available version and included Jobs |
| Error handling | Record attributable errors individually and retry batch failures within limits |
| Acceptance criteria | [CM-AC-017](#cm-ac-017) |

**Business rules**

Update available repository and sourceJobNames only after version confirmation. Submission alone cannot unblock downstream Jobs. Repository skippedJobNames tracks excluded inputs separately from BuildInfo Skipped.

<a id="cm-rpmrepo-003"></a>

#### 3.5.3 Apply publication policy

| Property | Specification |
| --- | --- |
| Feature ID | `CM-RPMREPO-003` |
| Actors | Build Controller |
| Trigger | Build details and inclusion complete |
| Preconditions | No pending submissions or active batches |
| Inputs | Publication flag and final intermediate repository |
| Outputs and postconditions | Record release status and successful address |
| Error handling | Record Failed on release failure. Ready requires a valid address. |
| Acceptance criteria | [CM-AC-018](#cm-ac-018) |

**Business rules**

Outside single mode `Build.spec.publish` defaults to publishing. Record Skipped when disabled. Publication can proceed despite package failures. Failed BuildInfo stops normal repository processing.

<a id="cm-rpmrepo-004"></a>

#### 3.5.4 Roll back releases and clean repositories

| Property | Specification |
| --- | --- |
| Feature ID | `CM-RPMREPO-004` |
| Actors | Build and BuildInfo controllers |
| Trigger | Build or repository deleting |
| Preconditions | Parent and repository identifiable |
| Inputs | Direct baseline, publication record and child cleanup progress |
| Outputs and postconditions | Confirm clearance and release repository deletion protection |
| Error handling | Keep protection and retry until rollback and cleanup confirmed |
| Acceptance criteria | [CM-AC-019](#cm-ac-019) |

**Business rules**

When deleting a successful release, request rollback to the direct baseBuildRef and verify release record removal before further deletion. Retain the intermediate repository through BuildInfo and descendant cleanup.

### 3.6 Job management

<a id="cm-job-001"></a>

#### 3.6.1 Handle lost execution nodes

| Property | Specification |
| --- | --- |
| Feature ID | `CM-JOB-001` |
| Actors | Build initiators |
| Trigger | Assigned node unavailable |
| Preconditions | Running assigned Job outside deletion |
| Inputs | Job UID, assignment, node state and first observed outage |
| Outputs and postconditions | Fail persistently disconnected Jobs |
| Error handling | Recovery within grace cancels the current outage decision |
| Acceptance criteria | [CM-AC-020](#cm-ac-020) |

**Business rules**

Start timing on missing or Offline nodes. Evicted nodes can finish assignments with valid heartbeats or during initial heartbeat grace. On expiry reread Job and node. Act only on the same running instance and assignment.

<a id="cm-job-002"></a>

#### 3.6.2 Determine history retention

| Property | Specification |
| --- | --- |
| Feature ID | `CM-JOB-002` |
| Actors | Project administrators and operators |
| Trigger | Startup or periodic scan |
| Preconditions | Terminal Job with end time and parent completion requirements satisfied |
| Inputs | Global retention, policy and project retention label |
| Outputs and postconditions | Archive or delete expired Jobs and delete OldJobs at project expiry |
| Error handling | Skip missing end times to prevent accidental deletion |
| Acceptance criteria | [CM-AC-021](#cm-ac-021) |

**Business rules**

Calculate from original endTime. Copy ebs.io/job-retention-period from project annotation to Job label at creation. Project expiry deletes and cannot extend a global deletion deadline. Global expiry applies only to Job. OldJob without project retention survives global scans.

<a id="cm-job-003"></a>

#### 3.6.3 Archive and clean Job data

| Property | Specification |
| --- | --- |
| Feature ID | `CM-JOB-003` |
| Actors | Project administrators and BuildInfo Controller |
| Trigger | Job archival or deletion |
| Preconditions | Source and history record verifiable |
| Inputs | Job, OldJob, artifact instance and log references |
| Outputs and postconditions | Queryable history after archive and associated cleanup on deletion |
| Error handling | Wait for confirmed migration or external deletion |
| Acceptance criteria | [CM-AC-022](#cm-ac-022) |

**Business rules**

For expired Jobs both `archive` and `delete` confirm history in Elasticsearch before releasing the source. Archive preserves history. Delete also removes history, artifacts and logs. Disabling scans leaves accepted operations active.

### 3.7 Node management

<a id="cm-runner-001"></a>

#### 3.7.1 Detect heartbeat expiry

| Property | Specification |
| --- | --- |
| Feature ID | `CM-RUNNER-001` |
| Actors | Scheduler and operators |
| Trigger | Node change or health deadline |
| Preconditions | Node online |
| Inputs | Last heartbeat, creation time and timeout settings |
| Outputs and postconditions | Mark Offline after confirming expiry |
| Error handling | Retry read failures. Leave evicted and offline nodes unchanged. |
| Acceptance criteria | [CM-AC-023](#cm-ac-023) |

**Business rules**

Measure from last heartbeat or creation for initial grace. Reread before writing to avoid overwriting a recent heartbeat. Decide node availability independently from Job failure.

## 4. Interface specification

### 4.1 External interfaces

`--health-bind-address` sets the management listener, default `:8080`. Users initiate builds, request aborts and query outcomes through EBS resources. This component exposes only operational endpoints.

| Method and path | Purpose | Evaluation |
| --- | --- | --- |
| `GET /healthz` | Process health | 200 healthy, 500 on failure |
| `GET /readyz` | Controller and event source readiness | 200 ready, 503 otherwise |
| `GET /metrics` | Scrape Prometheus metrics | Inspect queues, reconciliations and controller outcomes |

### 4.2 Internal interfaces

| Target | Inputs | Result or side effect |
| --- | --- | --- |
| API Server `/apis/ebs/v1` | Resource names, project scope, labels, versions and changes | Query or watch resources, create children, update status and request abort, archive or deletion |
| `Config/services` | Service name and artifact instance ID | Resolve internal endpoints from `gitServer.internalURL` and `artifactManagers` |
| Git Server | Repository, ref, commit and path | Sync progress, pinned commit and file content |
| Artifact Manager | Artifact instance, Job list, repository version and baseline | RPM metadata, progress, usable URL and cleanup confirmation |

### 4.3 Interface constraints

- Distinguish same-name resources by UID. On conflict reread before deciding whether a write remains necessary.
- Jobs carry logical addresses such as `git-server:///git/…` and `artifact://instance/repositories/…/` for execution-time resolution. Controllers select internal service endpoints from current configuration.
- Verify final outcomes for asynchronous operations. Check the resource or operation after sync, inclusion or deletion is accepted.

## 5. Capabilities and limits

### 5.1 Supported features

| Build type | Package scope | Graph and intermediate repository | Publication |
| --- | --- | --- | --- |
| `full` | All target packages | Graph and dependency checks allow existing version-compatible RPMs | By publication setting |
| `incremental` | Source changes and unresolved failures plus one downstream layer | Build graph and record downstream trigger seeds | By publication setting |
| `specified` | Specified seeds and one downstream layer | Build graph and record downstream trigger seeds | By publication setting |
| `single` | Explicit selection only | No graph or new intermediate repository | Disabled |

Controller selection is configurable. Disabling dependencies can stall workflows indefinitely. Without leader election run one active instance per scope and avoid overlap during upgrades.

### 5.2 Capacity and limits

These defaults and per-cycle limits govern processing. Worker count, page size and cache capacity do not cap project package counts.

| Item | Default or limit |
| --- | --- |
| Concurrency and retries | 6 workers per controller, 15 consecutive fast retries, slow delays from 30 seconds to 15 minutes with 0.2 jitter |
| Sync and shutdown | 2 minutes initial sync and 30 seconds shutdown |
| Event sources | Poll every 10 seconds, 500 per page, stale after 2 minutes, resync every 10 minutes |
| API Server client | 30-second timeout, 50 QPS and burst 100 |
| Source and artifact requests | 30-second timeout for both services, Git Server retry setting 3 and cache TTL 30 seconds |
| Snapshot resolution | Concurrency 10, 120 seconds per cycle, poll sync after 30 seconds and retry failures up to 5 times |
| Build details | 3 readiness retries each for Snapshot and repository, 10000 cached specs, up to 20 creation or 100 abort attempts per cycle |
| Intermediate repository | 100 Jobs per batch and up to 3 repository generation retries |
| Nodes and Jobs | Heartbeat expiry 2 minutes, first heartbeat grace 5 minutes and separate 5-minute Job grace after detecting node loss |
| Job history | Scan enabled at startup then 24 hours after completion, 500 per page, global retention 7 days and default policy `delete` |

### 5.3 Compatibility requirements

Existing graphs without `triggerSeeds` retain previous scheduling rules. Never reconstruct seeds from current repositories during recovery. Clients must recognize `Skipped` and display the reason and seed names in `message`. Retention uses saved Job labels. Later project edits have no retroactive effect.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Response | Evidence |
| --- | --- | --- |
| Service configuration read failure | Pause affected external calls and retry reconciliation without using package retries | Configuration and controller errors |
| Partial source resolution failure | Save failed source and reason and continue elsewhere | Snapshot repository results |
| All trigger seeds lack output | End eligible downstream packages without Jobs | Package status `Skipped`, for example `UpstreamBuildFailed: a, c` |
| Dependency version unsatisfied | Record missing requirements without dispatch | `RpmDependsMissing` and dependency details |
| Release failure | Report independently while preserving package results | Build conditions and RpmRepo release status |
| Lost node | Evaluate node timeout and Job grace separately | Runner status, Job assignment and failure reason |
| Unconfirmed external cleanup | Retain deletion protection and keep checking | Deletion time, finalizer and external results |

### 6.2 Recovery behavior

After restart sync resources and resume from saved commits, graphs, generations and batches. Check effects after timeouts before retrying. Stop stale writes on same-name replacement. Each controller releases its own protection after its cleanup requirements are met.

## 7. Security and permissions

### 7.1 Authentication

Configure mutual TLS with `--apiserver-ca`, `--apiserver-client-cert` and `--apiserver-client-key`. The component certificate URI SAN is `spiffe://eulermaker/internal/controller-manager`. Verify server certificates in production and restrict the management port to probes and monitoring.

### 7.2 Permission matrix

These are functional responsibilities. All six controllers share one identity without separate per-controller API Server authorization.

| Principal | Reads | Changes |
| --- | --- | --- |
| Build | Project, release history and direct children | Build inputs, phase, conditions and direct child lifecycle |
| Snapshot | Project repositories and sources | Snapshot status and resolution results |
| BuildInfo | Builds, snapshots, configuration, repositories and Jobs | Package status, graph, Job creation, aborts and cleanup requests |
| RpmRepo | Build, details and Job artifacts | Repository state, inclusion, release, rollback and cleanup |
| Job | Jobs, history and nodes | Loss failures, archival and Job cleanup |
| Runner | Heartbeats and node status | Mark expired nodes offline |

`rpmspec` macro expansion can execute shell or Lua. Parsing has no separate sandbox. Restrict sources, process credentials and accessible files.

### 7.3 Auditing

Correlate snapshots, details, repositories and Jobs by project, Build name and UID. Check spec, generation, Job UID and inclusion records for package issues. Use resource status for outcomes and logs and metrics for failed attempts. Trace users at ingress because component identity identifies only the internal caller.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Use an isolated project with controlled Git Server, Artifact Manager, API Server, Scheduler and nodes. Prepare reproducible dependencies, two releases and injectable timeouts and failures. Enable history storage for archival tests.

Record UIDs, phases, conditions, Job counts and external outcomes per run. Check intermediate and final asynchronous states. During restarts, retries and deletion verify dispatch uniqueness, finalizer timing and replacement safety.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="cm-ac-001"></a>CM-AC-001 | [CM-OPS-001](#cm-ops-001) | Enable only Runner Controller then restart with initial sync blocked | Only node health runs initially. Sync timeout prevents readiness. |
| <a id="cm-ac-002"></a>CM-AC-002 | [CM-OPS-002](#cm-ops-002) | Repeat events and inject transient read errors | Serialized writes resume from latest state without duplicate confirmed children |
| <a id="cm-ac-003"></a>CM-AC-003 | [CM-OPS-003](#cm-ops-003) | After sync interrupt polling beyond expiry then restore | Readiness reflects outage and recovery. Metrics identify affected controller. |
| <a id="cm-ac-004"></a>CM-AC-004 | [CM-BUILD-001](#cm-build-001) | Repeat full and single preparation on a published project | Full records baseline and creates same-name repository. Single prepares only its Snapshot without duplicates. |
| <a id="cm-ac-005"></a>CM-AC-005 | [CM-BUILD-002](#cm-build-002) | Skip a previously failed spec in a later specified build and change another repository | Failure remains selected and changed repository appears once. Replacing skip with success clears prior failure. |
| <a id="cm-ac-006"></a>CM-AC-006 | [CM-BUILD-003](#cm-build-003) | Use Completed results with failures, first without publication then with Ready release | First fails at build. Second succeeds at publish with BuildSucceed False. |
| <a id="cm-ac-007"></a>CM-AC-007 | [CM-BUILD-004](#cm-build-004) | Delete published Build and delay rollback and Job cleanup | Children await rollback. Repository remains during Job cleanup. Protection eventually clears. |
| <a id="cm-ac-008"></a>CM-AC-008 | [CM-SNAPSHOT-001](#cm-snapshot-001) | Run single and specified then move branch after pinning and reconcile | Single narrows sources, specified retains full view and pins remain unchanged |
| <a id="cm-ac-009"></a>CM-AC-009 | [CM-SNAPSHOT-002](#cm-snapshot-002) | Resolve one repository and exhaust another. Separately exhaust only cycle budget. | Active can retain failure details. Budget alone never fails unprocessed repositories. |
| <a id="cm-ac-010"></a>CM-AC-010 | [CM-BUILDINFO-001](#cm-buildinfo-001) | Seed A with B depending on A and C only on B. Run all modes. | Full selects all, both incremental modes A and B, single only A |
| <a id="cm-ac-011"></a>CM-AC-011 | [CM-BUILDINFO-002](#cm-buildinfo-002) | Restart after persisting a two-package cycle | Original breaker persists and eligible rebuild resumes. Single creates no graph. |
| <a id="cm-ac-012"></a>CM-AC-012 | [CM-BUILDINFO-003](#cm-buildinfo-003) | Fail one sole seed, all of several, then one with another incorporated output | First two produce no downstream Job or extra failure. Last dispatches if actual dependencies pass. |
| <a id="cm-ac-013"></a>CM-AC-013 | [CM-BUILDINFO-004](#cm-buildinfo-004) | Fail upstream in full mode with and without compatible old RPM. Lose a creation response. | Dispatch when satisfied, otherwise report missing dependencies. One Job per generation. |
| <a id="cm-ac-014"></a>CM-AC-014 | [CM-BUILDINFO-005](#cm-buildinfo-005) | Mix success, build failure, installation failure, unsupported architecture and skip with stale Jobs | Only build failure counts here. Stale results never overwrite current entries. Finish once eligible. |
| <a id="cm-ac-015"></a>CM-AC-015 | [CM-BUILDINFO-006](#cm-buildinfo-006) | Abort active Build, inject invalid payload separately and delete with active Jobs | Dispatch stops. First two reach Aborted and Failed respectively. Deletion awaits cleanup. |
| <a id="cm-ac-016"></a>CM-AC-016 | [CM-RPMREPO-001](#cm-rpmrepo-001) | Offer two successful generations per spec and wrong architecture then restart after batch persistence | Original batch resumes without duplicate specs or wrong architecture |
| <a id="cm-ac-017"></a>CM-AC-017 | [CM-RPMREPO-002](#cm-rpmrepo-002) | Return processing then success with valid UID and URL | No premature inclusion. Confirmed version and Job list agree. |
| <a id="cm-ac-018"></a>CM-AC-018 | [CM-RPMREPO-003](#cm-rpmrepo-003) | Disable and enable publication for identical completed details then force terminal publication failure | Skipped, Ready with URL and Failed respectively |
| <a id="cm-ac-019"></a>CM-AC-019 | [CM-RPMREPO-004](#cm-rpmrepo-004) | Publish twice, delete latest and temporarily block rollback | Protection persists until rollback to direct baseline. Current repository eventually disappears. |
| <a id="cm-ac-020"></a>CM-AC-020 | [CM-JOB-001](#cm-job-001) | Take node offline then test recovery during grace, persistent loss and reassignment | Only persistently lost unchanged Running assignment fails |
| <a id="cm-ac-021"></a>CM-AC-021 | [CM-JOB-002](#cm-job-002) | Use `archive`, global 7 days and project 10 days. Scan days 8 and 11 alongside unlabeled history. | Archive then delete. OldJob without project expiry remains. Missing end time prevents processing. |
| <a id="cm-ac-022"></a>CM-AC-022 | [CM-JOB-003](#cm-job-003) | Fail history write and external deletion separately. Disable scans and restore services. | Protection remains pending confirmation and accepted requests still complete |
| <a id="cm-ac-023"></a>CM-AC-023 | [CM-RUNNER-001](#cm-runner-001) | Test pending first heartbeat, expiry, heartbeat refresh on reread and eviction | Only confirmed expired online nodes become Offline. Jobs use separate grace. |

## 9. References

- [Controller Manager design](../design/controller-manager.md)
- [Build Controller design](../design/controller-manager~build-controller.md)
- [Snapshot Controller design](../design/controller-manager~snapshot-controller.md)
- [BuildInfo Controller design](../design/controller-manager~buildinfo-controller.md)
- [RpmRepo Controller design](../design/controller-manager~rpmrepo-controller.md)
- [Job Controller design](../design/controller-manager~job-controller.md)
- [Runner Controller design](../design/controller-manager~runner-controller.md)
- [Data model](../design/data-models.md)
- [ebs-apiserver functional specification](ebs-apiserver.md)
- [ebs-gateway functional specification](ebs-gateway.md)
- [controller-manager operations guide](../../../backend/controller-manager/README.md)
