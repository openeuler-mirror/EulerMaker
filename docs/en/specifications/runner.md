# runner Functional Specification

[Chinese](../../zh/specifications/runner.md) | English

## 1. Overview

### 1.1 Purpose

Runner executes Jobs assigned by Scheduler on build nodes. It registers, watches Jobs and reports status through Gateway, runs build scripts through a container runtime and delivers logs and artifacts directly to Artifact Manager.

Check Job phase, script result and artifact manifest together. A successful build with a failed installation check can still deliver RPMs. Failure to finalize artifacts fails the Job even when the script succeeds.

### 1.2 Scope

This specification covers Runner Agent registration, assignment, container execution, delivery, recovery and cleanup for project maintainers, node administrators, developers and testers. Execution capabilities reflect the CT executor installed in the Agent.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| Agent | Process representing a Runner to the control plane on a build node |
| CT | Execution mode using Docker or containerd to start workload containers, corresponding to `ct` |
| Instance ID | Persistent local identity preventing takeover by another instance with the same name |
| Job UID | Resource identifier distinguishing same-name Jobs within one project |
| Build user UID | Numeric Linux user ID used by the build script independently of Job UID |
| PostRun | Phase after execution for confirming logs, delivering artifacts and reporting results |
| Log spool | Local file preserving output in order for resumable uploads |
| Finalization | Artifact Manager confirms complete receipt and processing of a log or artifact manifest |
| Manifest | One Job's log and regular artifact inventory with paths, sizes and digests |

### 1.4 Responsibilities and boundaries

Scheduler selects the node. Runner executes only its assignments. Scripts fetch pinned sources, prepare dependencies, build and report outcomes. Artifact Manager handles signing and storage. The Runner Controller detects offline nodes, the Job Controller handles prolonged disconnection and the RpmRepo Controller controls repository inclusion and publication.

## 2. Functional architecture

### 2.1 Functional areas

| Stage | Inputs | Observable outcome |
| --- | --- | --- |
| Node registration | Machine account, node configuration and persistent root | Registration, heartbeat and phase |
| Job intake | Assignment events, latest Job, service addresses and script references | Execution plan with verified ownership |
| Container execution | Payload, image, runtime and resources | Exit status, logs, memory summary and result file |
| Log and artifact delivery | Spool, output directory and receipts | Finalized log and manifest |
| Results and recovery | Completion record, script report and remote confirmations | Terminal status, errors and resumable progress |
| Cancellation and cleanup | Remote terminal state, cancellation and retention policy | Stopped execution, released resources or retained diagnostics |

Typical transitions follow. Read `status.phase` and `status.stage` separately to distinguish execution completion from delivery.

| Point in time | phase | stage | Evidence |
| --- | --- | --- | --- |
| Assigned, awaiting execution | Running | Pending | Scheduler recorded a target |
| Execution starts | Running | Running | Runner confirmed start time and phase |
| Execution complete, delivery underway | Running | PostRun | Result recorded pending log and manifest confirmation |
| Normal completion | Succeeded or Failed | PostRun | Terminal status persisted. Inspect result and message for details. |

External cancellation can occur in any active phase. Respect the terminal state confirmed by the server.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [RUN-NODE-001](#run-node-001) | Node registration | Initialize identity and obtain credentials | Supported |
| [RUN-NODE-002](#run-node-002) | Node registration | Register and restore a node | Supported |
| [RUN-NODE-003](#run-node-003) | Node registration | Report heartbeats and preserve eviction | Supported |
| [RUN-JOB-001](#run-job-001) | Job intake | Watch Jobs and verify ownership | Supported |
| [RUN-JOB-002](#run-job-002) | Job intake | Select services and translate source plans | Supported |
| [RUN-JOB-003](#run-job-003) | Job intake | Resolve scripts and entry point | Supported |
| [RUN-EXEC-001](#run-exec-001) | Container execution | Prepare and start containers | Supported |
| [RUN-EXEC-002](#run-exec-002) | Container execution | Apply CPU and memory limits | Supported |
| [RUN-EXEC-003](#run-exec-003) | Container execution | Allocate distinct build user UIDs | Supported |
| [RUN-EXEC-004](#run-exec-004) | Container execution | Proxy build-time file signing | Supported |
| [RUN-EXEC-005](#run-exec-005) | Container execution | Collect and persist memory summaries | Supported |
| [RUN-DELIVERY-001](#run-delivery-001) | Log and artifact delivery | Collect, resume and finalize logs | Supported |
| [RUN-DELIVERY-002](#run-delivery-002) | Log and artifact delivery | Validate and upload regular artifacts | Supported |
| [RUN-DELIVERY-003](#run-delivery-003) | Log and artifact delivery | Submit and verify the manifest | Supported |
| [RUN-STATUS-001](#run-status-001) | Results and recovery | Record script outcomes and begin post-processing | Supported |
| [RUN-STATUS-002](#run-status-002) | Results and recovery | Confirm terminal status | Supported |
| [RUN-STATUS-003](#run-status-003) | Results and recovery | Resume delivery and status writes | Supported |
| [RUN-STOP-001](#run-stop-001) | Cancellation and cleanup | Handle cancellation, deletion and timeout | Supported |
| [RUN-STOP-002](#run-stop-002) | Cancellation and cleanup | Reclaim containers and local data | Supported |
| [RUN-STOP-003](#run-stop-003) | Cancellation and cleanup | Stop the Agent and report offline | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| ebs-gateway | Machine authentication, nodes, Jobs, discovery and scripts | Registration, assignment checks or reporting may stall |
| Docker or containerd | Pull images, manage containers and read runtime data | Cannot run new work or verify old containers |
| Git Server or upstream source | Let scripts fetch pinned commits | Affected builds cannot prepare sources |
| Artifact Manager | Receive logs, files, manifests and signing requests | Delivery waits or fails. Success cannot be reported early. |
| Persistent node storage | Identity, workspace, completion records and upload progress | Safe recovery or delivery verification may be impossible |

## 3. Functional requirements

### 3.1 Node registration

<a id="run-node-001"></a>

#### 3.1.1 Initialize identity and obtain credentials

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-NODE-001` |
| Actors | Node administrators |
| Trigger | Start Agent |
| Preconditions | Writable persistent root and Runner machine account |
| Inputs | Node name, root, Gateway URL and credential file |
| Outputs and postconditions | Load or generate instance ID and obtain token and service snapshot |
| Error handling | Do not accept normal work until identity and services are verified |
| Acceptance criteria | [RUN-AC-001](#run-ac-001) |

**Business rules**

Persist the instance ID at first startup and restore it from the same root. The credential file supplies `clientID` and `clientSecret`. Gateway issues tokens refreshed according to expiry. The instance ID only verifies node ownership.

<a id="run-node-002"></a>

#### 3.1.2 Register and restore a node

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-NODE-002` |
| Actors | Node administrators |
| Trigger | Initial identity and service addresses acquired |
| Preconditions | Named Runner readable |
| Inputs | Instance ID, type, architecture, capability labels and taints |
| Outputs and postconditions | Create a node or refresh the same instance |
| Error handling | Reject takeover of another instance with the same name |
| Acceptance criteria | [RUN-AC-002](#run-ac-002) |

**Business rules**

Capability labels use `ebs.io/runner-capability.`. Startup capability labels and taints apply only on creation. Registration subsequently updates type, architecture and corresponding labels while preserving administrator scheduling changes.

<a id="run-node-003"></a>

#### 3.1.3 Report heartbeats and preserve eviction

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-NODE-003` |
| Actors | Node administrators and Scheduler |
| Trigger | Startup, heartbeat interval or Job completion |
| Preconditions | Current Runner registered |
| Inputs | Resources, system information, addresses, heartbeat time and phase |
| Outputs and postconditions | Report Online during normal operation and refresh resources and heartbeat |
| Error handling | Log failed online updates and wait for later heartbeats. Preserve Evicted. |
| Acceptance criteria | [RUN-AC-003](#run-ac-003) |

**Business rules**

Handle old managed containers and stale signing sockets before watches and recovery. Read latest status before heartbeat or offline writes to preserve eviction. Assigned work may continue with healthy heartbeats. Scheduler prevents new assignments.

### 3.2 Job intake

<a id="run-job-001"></a>

#### 3.2.1 Watch Jobs and verify ownership

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-JOB-001` |
| Actors | Scheduler, Runner |
| Trigger | Watch startup, Job event, disconnect or periodic scan |
| Preconditions | Gateway permits this node's assignment list |
| Inputs | Assignment list, resource version, Job UID, phase and node |
| Outputs and postconditions | Execute or recover verified Running assignments only |
| Error handling | End this attempt on failed readback, deletion or identity change |
| Acceptance criteria | [RUN-AC-004](#run-ac-004) |

**Business rules**

List first and watch from the list version. Relist and reconcile active work on disconnect. Before processing reread UID, deletion flag, phase and `status.runner`. Track active executions by UID to coalesce duplicate events.

<a id="run-job-002"></a>

#### 3.2.2 Select services and translate source plans

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-JOB-002` |
| Actors | Build scripts and operators |
| Trigger | Verified Job received |
| Preconditions | Configured artifact instance exists |
| Inputs | Access mode, artifact instance and source `clone_url`, `origin_url` and `commit_id` |
| Outputs and postconditions | Pin the destination for this Job and pass usable source URLs to the container |
| Error handling | Missing required addresses or invalid logical paths stop preparation without switching modes |
| Acceptance criteria | [RUN-AC-005](#run-ac-005) |

**Business rules**

`internal` converts `git-server:///git/…` to internal Git Server URLs and preserves ordinary URLs. `external` replaces each supplied `clone_url` with a required nonempty `origin_url`. Both modes retain pinned commits. Service refresh cannot redirect uploads for the same Job.

<a id="run-job-003"></a>

#### 3.2.3 Resolve scripts and entry point

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-JOB-003` |
| Actors | Build maintainers |
| Trigger | CT Job references Script |
| Preconditions | References contain name, UID and version |
| Inputs | `spec.scriptRefs`, runtime entry configuration and local cache |
| Outputs and postconditions | Prepare referenced scripts and use the first as entry point |
| Error handling | Reject duplicate or invalid names, incomplete references and scripts combined with command or args |
| Acceptance criteria | [RUN-AC-006](#run-ac-006) |

**Business rules**

Reuse cached scripts only on exact name, UID and `resourceVersion` match. Otherwise retrieve and validate the current named script, which may contain updated content. The reference records the version observed at Job creation without pinning history.

### 3.3 Container execution

<a id="run-exec-001"></a>

#### 3.3.1 Prepare and start containers

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-EXEC-001` |
| Actors | Build initiators and Runner |
| Trigger | Prepare fresh execution |
| Preconditions | Ownership verified and no completion record takes precedence |
| Inputs | Runtime, image, workspace, mounts, environment and payload |
| Outputs and postconditions | Confirm `Running/Running` and start time before execution and collect exit results |
| Error handling | Stop on unconfirmed status, runtime mismatch or image or container preparation failure |
| Acceptance criteria | [RUN-AC-007](#run-ac-007) |

**Business rules**

An empty runtime defaults to `ct`. Docker uses the Engine API. containerd uses its native client and a dedicated namespace. Scripts fetch sources and populate results inside containers. Runner manages container and log lifecycles.

<a id="run-exec-002"></a>

#### 3.3.2 Apply CPU and memory limits

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-EXEC-002` |
| Actors | Resource administrators |
| Trigger | Create CT container |
| Preconditions | Final resources supplied |
| Inputs | `spec.resources.limits.cpu` and `limits.memory` |
| Outputs and postconditions | Apply positive CPU quotas and memory limits |
| Error handling | Unspecified limits add no hard cap. Host and parent cgroups still apply. |
| Acceptance criteria | [RUN-AC-008](#run-ac-008) |

**Business rules**

Scheduler accounts for requests. Runner enforces explicit limits only. CPU period is 100000 microseconds with a minimum quota of 1000 microseconds. Parse memory as bytes and distinguish `64` from `64Gi`.

<a id="run-exec-003"></a>

#### 3.3.3 Allocate distinct build user UIDs

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-EXEC-003` |
| Actors | Node administrators and scripts |
| Trigger | Prepare a Job configured with `--build-uid-range` |
| Preconditions | Reserved host UID range and environment-aware script |
| Inputs | Range, Job identity and local allocations |
| Outputs and postconditions | Pass distinct numeric UIDs through `EBS_BUILD_UID` to concurrent Jobs |
| Error handling | Bound the wait on exhaustion and report `BuildUIDExhausted` on timeout without borrowing a UID |
| Acceptance criteria | [RUN-AC-009](#run-ac-009) |

**Business rules**

Disabled by default. Persist allocations when enabled. Retained Jobs may still occupy slots. Scripts switch users to reduce interference from per-user process quotas. Container entry users and placement policy remain unchanged.

<a id="run-exec-004"></a>

#### 3.3.4 Proxy build-time file signing

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-EXEC-004` |
| Actors | Scripts and signing service |
| Trigger | Container submits to a dedicated Unix socket |
| Preconditions | Signing enabled on selected Artifact Manager with valid project and Job ownership |
| Inputs | Signing type, file stream and Job identity |
| Outputs and postconditions | Forward to pinned artifact service and return signature |
| Error handling | Propagate denials and retry guidance. Cancel proxy requests on abort. |
| Acceptance criteria | [RUN-AC-010](#run-ac-010) |

**Business rules**

Mount `/run/ebs-signing` read-only and access the proxy through `sign.sock`. Runner supplies identity and streams without caching the body or replaying requests. The client verifies the response and creates a neighboring `.sig` file without modifying the original.

<a id="run-exec-005"></a>

#### 3.3.5 Collect and persist memory summaries

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-EXEC-005` |
| Actors | Build initiators and node administrators |
| Trigger | Periodic sampling and before cleanup |
| Preconditions | Runtime exposes memory data |
| Inputs | Docker Stats, Inspect or containerd Task.Metrics and container ID |
| Outputs and postconditions | Write `Job.status.resourceUsage.memory` and checkpoint locally |
| Error handling | Leave unknown OOM counts unset. Retain stopped containers if final persistence fails. |
| Acceptance criteria | [RUN-AC-011](#run-ac-011) |

**Business rules**

`peakSource=kernel` identifies kernel peak and `sampled` the sampled maximum. Docker can report an observed OOM without guessing a count. Resume summaries by container ID and reset for new executions.

### 3.4 Log and artifact delivery

<a id="run-delivery-001"></a>

#### 3.4.1 Collect, resume and finalize logs

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-DELIVERY-001` |
| Actors | Build initiators and Artifact Manager |
| Trigger | Output arrives, chunk threshold reached or execution ends |
| Preconditions | Writable spool and pinned destination |
| Inputs | stdout, stderr, spool and acknowledged offset |
| Outputs and postconditions | Upload in order and obtain finalization details for `logs/container.log` |
| Error handling | Report spool overflow or I/O errors without treating missing data as complete |
| Acceptance criteria | [RUN-AC-012](#run-ac-012) |

**Business rules**

Spool first and resume from the confirmed remote offset. Drain output after execution and confirm finalization in post-processing. For already completed logs verify total size and SHA-256 before allowing success.

<a id="run-delivery-002"></a>

#### 3.4.2 Validate and upload regular artifacts

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-DELIVERY-002` |
| Actors | Build scripts and Artifact Manager |
| Trigger | Log finalized and execution successful |
| Preconditions | Readable results directory |
| Inputs | Results, limits and confirmed receipts |
| Outputs and postconditions | Upload regular files by relative path and persist receipts |
| Error handling | Reject the batch on symlinks, special files, invalid or reserved paths and limit violations |
| Acceptance criteria | [RUN-AC-013](#run-ac-013) |

**Business rules**

Recursively scan `results/{project}/{jobName}` including dotfiles. Validate and sort before concurrent upload. Preserve directories and reserve `logs/container.log` for logs. Execution failure excludes partial build files.

<a id="run-delivery-003"></a>

#### 3.4.3 Submit and verify the manifest

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-DELIVERY-003` |
| Actors | Artifact Manager and repository controllers |
| Trigger | Log and required file receipts available |
| Preconditions | One unique Job manifest can be generated |
| Inputs | Log receipt, relative paths, original sizes and digests |
| Outputs and postconditions | Completed manifest matching this upload |
| Error handling | Query after lost responses. Retry signing contention and similar transient errors within the shared deadline. Never omit a failed file to claim success. |
| Acceptance criteria | [RUN-AC-014](#run-ac-014) |

**Business rules**

Require `Completed` with `uploadDigest` matching the original request. Signing can change RPM digests. Submit logs alone for successful Jobs without regular files. Remain in `Running/PostRun` while waiting for signing.

### 3.5 Results and recovery

<a id="run-status-001"></a>

#### 3.5.1 Record script outcomes and begin post-processing

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STATUS-001` |
| Actors | BuildInfo Controller and build initiators |
| Trigger | Container execution ends |
| Preconditions | Writable local completion record |
| Inputs | Exit result, `job-result.json`, memory summary and log progress |
| Outputs and postconditions | Persist execution outcome then confirm `Running/PostRun` without setting end time |
| Error handling | Invalid results or explicit `BuildFailed` fail execution. Retry failed completion writes without finalizing or changing the execution result. |
| Acceptance criteria | [RUN-AC-015](#run-ac-015) |

**Business rules**

Scripts may report `Succeeded`, `BuildFailed` or `InstallFailed`. Only installation failure allows nonempty `missingDeps`. Missing files leave the outcome unknown. A successful process reporting only installation failure can still upload artifacts.

<a id="run-status-002"></a>

#### 3.5.2 Confirm terminal status

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STATUS-002` |
| Actors | Build initiators and BuildInfo Controller |
| Trigger | Post-processing complete or definitively failed |
| Preconditions | Still assigned here without external termination |
| Inputs | Execution errors, delivery results, end time, UID and version |
| Outputs and postconditions | Persist pending final status and report `Succeeded` or `Failed` with script result |
| Error handling | Reread full status after response loss. Preserve newer identity, ownership or terminal outcomes. |
| Acceptance criteria | [RUN-AC-016](#run-ac-016) |

**Business rules**

When execution and required delivery succeed, Job phase can be `Succeeded` with script result `InstallFailed`. Execution or upload failure produces `Failed`. Preserve both errors if concurrent. Confirm only a complete status match on the same instance.

<a id="run-status-003"></a>

#### 3.5.3 Resume delivery and status writes

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STATUS-003` |
| Actors | Operators and Runner |
| Trigger | Restart, relist or periodic recovery |
| Preconditions | Same root and instance identity available |
| Inputs | Remote Job, local completion record, spool and receipts |
| Outputs and postconditions | Resume confirmed steps with original start time |
| Error handling | Stop and report corrupt or mismatched records without rerunning |
| Acceptance criteria | [RUN-AC-017](#run-ac-017) |

**Business rules**

Prioritize completion records by UID. Replay only status when final state is recorded, otherwise continue logs and artifacts. Recover delivery from server PostRun even without a record. Never rebuild to repair uploads.

### 3.6 Cancellation and cleanup

<a id="run-stop-001"></a>

#### 3.6.1 Handle cancellation, deletion and timeout

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STOP-001` |
| Actors | Build initiators and Runner |
| Trigger | Terminal event, deletion or execution deadline |
| Preconditions | Execution or delivery active |
| Inputs | Job UID, latest owner, `timeoutSeconds` and cancellation |
| Outputs and postconditions | Cancel execution or transfer, stop the container and preserve confirmed terminal status |
| Error handling | Transient read failure does not establish deletion. Timeout fails execution. External abort stays distinct. |
| Acceptance criteria | [RUN-AC-018](#run-ac-018) |

**Business rules**

Runner observes server `Aborted` without calling abort. After relisting, reread active Jobs and cancel on confirmed 404, replacement, reassignment or termination. Positive execution timeouts include preparation and execution. Post-processing has its own deadline.

<a id="run-stop-002"></a>

#### 3.6.2 Reclaim containers and local data

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STOP-002` |
| Actors | Node administrators |
| Trigger | Container exit, terminal confirmation, periodic scan or restart |
| Preconditions | Verified container ownership and local Job identity |
| Inputs | Managed containers, results, receipts, completion records and UIDs |
| Outputs and postconditions | Reclaim obsolete state while preserving unconfirmed progress and failure diagnostics |
| Error handling | Skip expiry cleanup for unknown or active Jobs. Warnings never replace confirmed exit codes. |
| Acceptance criteria | [RUN-AC-019](#run-ac-019) |

**Business rules**

At startup handle only this node's old containers on the current backend. Retry timed-out exited containerd task deletion and warn of possible missing log tails on persistent failure. Clear completion records after terminal confirmation. Apply retention to failed uploads.

<a id="run-stop-003"></a>

#### 3.6.3 Stop the Agent and report offline

| Property | Specification |
| --- | --- |
| Feature ID | `RUN-STOP-003` |
| Actors | Node administrators and deployment systems |
| Trigger | SIGINT or SIGTERM |
| Preconditions | Agent running |
| Inputs | Signal, node identity and server phase |
| Outputs and postconditions | Cancel context and attempt Offline without overriding eviction |
| Error handling | Log failures and exit after timeout. The server may retain the previous phase. |
| Acceptance criteria | [RUN-AC-020](#run-ac-020) |

**Business rules**

Use an independent 10-second window for offline reporting after cancellation. Shutdown never confirms outstanding delivery. For maintenance stop new assignments, drain execution and delivery, then stop the Agent.

## 4. Interface specification

### 4.1 External interfaces

Runner Agent has no separate `/healthz`, `/readyz` or `/metrics` HTTP service. Check node heartbeat, Job progress and errors via Gateway and verify delivery through the artifact service.

| Container interface | Direction | Constraints |
| --- | --- | --- |
| `/workspace/payload.json` and `/workspace/scripts/` | Runner supplies script inputs | Default work mount `/workspace` is preserved with referenced scripts |
| `/workspace/job-result.json` | Script reports results | Result file under the default workspace. Absence implies no installation conclusion. |
| `/results/` | Script submits files | Default result mount with script-defined relative directories |
| `/run/ebs-signing/sign.sock` | Script sends `POST /sign` to its Job proxy | Exact path only, no query parameters. Closes on completion or cancellation. |

### 4.2 Internal interfaces

Machine authentication uses Gateway `POST /auth/machine-token`. Remaining Gateway paths are relative to `/apis/ebs/v1`, where `J` represents `/projects/{project}/jobs/{name}`.

| Method and path | Purpose |
| --- | --- |
| `POST /runners`, `GET /runners/{name}`, `PATCH /runners/{name}` | Register, read and update this node |
| `PATCH /runners/{name}/status` | Write heartbeat, resources and node status |
| `GET /runners/{name}/jobs` | List and watch assignments including terminal Jobs requiring cancellation |
| `GET J`, `PATCH J/status` | Verify identity and conditionally report execution status |
| `GET /scripts/{name}`, `GET /service-endpoints` | Retrieve scripts and reachable service endpoints |

Paths below are relative to Artifact Manager `/artifacts/v1/projects/{project}/jobs/{name}`. Send file and log bytes directly to the selected instance.

| Method and path | Purpose |
| --- | --- |
| `GET /logs/status`, `POST /logs/chunks`, `POST /logs/complete` | Check progress, upload chunks and finalize logs |
| `POST /artifacts` | Upload regular files and receive receipts |
| `POST /manifest/complete`, `GET /manifest` | Submit and verify manifests |
| `POST /signatures` | Forward build-time signing requests for this Job |

### 4.3 Interface constraints

- Use identity and version for concurrency control. Reread the same instance on uncertain writes. Never replay old status by merely replacing its version.
- Include terminal events in watches and reconcile local work after relisting to catch aborts and deletions.
- Use acknowledged offsets, receipts and manifest digests. Verify business status and Job identity even after HTTP success.
- Translate source addresses by mode while preserving commits and relationships. Keep the selected artifact target throughout.

## 5. Capabilities and limits

### 5.1 Supported features

| Capability | Scope or limits |
| --- | --- |
| Execution type | Only `ct` registered. Configuration accepts `vm` and `hw` without executors. |
| Docker | Default backend. Docker Engine SDK creates, monitors and reclaims containers through the runtime connection. |
| containerd | Native client, dedicated namespace and host network. Public images supported without automatic Docker credentials or CRI image settings. |
| Source access | Default `internal` uses internal services. `external` uses external artifacts and original upstreams. Scripts fetch content. |
| Build signing | Requires server support and a compatible client. The server manages admission and concurrency. |
| Job recovery | Depends on local persistence and remote status. A crash between container exit and durable completion can lead to repeat execution. |

### 5.2 Capacity and limits

Defaults and fixed deadlines follow. Deployments can override startup settings. Keep file counts and sizes within Artifact Manager limits.

| Item | Default or constraint |
| --- | --- |
| Node and storage | Hostname by default and root `/var/lib/ebs-runner`. Only one active Agent per name and directory. |
| containerd | Default address `/run/containerd/containerd.sock`, namespace `eulermaker` and snapshotter `overlayfs` |
| Control-plane requests | Up to 30 seconds per ordinary call including 401 replay, 10 seconds per Token exchange. Watch waits up to 30 seconds for headers and requests a 300-second server timeout. |
| Heartbeat | Every 30 seconds by default. Each Online, heartbeat or Offline report shares 10 seconds across the status read and update. |
| Build user UID | Inclusive positive range through 2147483647 excluding 65534. Wait up to 30 seconds subject to cancellation and remaining Job time. |
| Memory sampling | Every 2 seconds with a 3-second read deadline |
| Logs | 256 KiB chunks, 500 ms flush, 4 GiB spool per Job and 30 seconds to drain container logs |
| Regular artifacts | 25 GiB per file, 100 GiB and 10000 files per Job, 4 concurrent uploads |
| Post-processing | 2 hours shared by log finalization, uploads and manifest verification. Log and file retry delays cap at 30 seconds. |
| Recovery | Every 30 seconds, check assigned Jobs for missed starts or unfinished finalization without restarting active work. Back off transient status retries from 200 ms to 30 seconds. |
| Failed upload data | 24 hours by default |
| Exited containerd tasks | 30 seconds per deletion attempt. Retry only timeouts after 1 second, up to 3 attempts total. |

Positive `timeoutSeconds` begins at preparation. Log draining, remote delivery and failure retention have separate deadlines. Offline reporting does not guarantee complete cleanup.

### 5.3 Compatibility requirements

- Stop new assignments before upgrades. Check execution and delivery and retain root, instance ID, completion records, logs and receipts. Drain the previous backend before changing runtime or containerd namespace.
- Confirm API Server and Gateway support `status.resourceUsage.memory` before enabling memory reporting. Review explicit limits in `Config/build-resource` when upgrading. Existing Jobs keep their configuration.
- Before socket signing verify compatible `brp-ebs-sign` and Python 3 in the image and review existing Script invocations. Agent upgrades leave stored scripts unchanged.
- Containerized deployments require the same absolute root on the host. For containerd also mount its storage at the same path with file and mount permissions.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Response | Evidence |
| --- | --- | --- |
| Same node name with different instance | Reject takeover and retain registration | Instance ID and local root |
| Watch disconnect | Relist and reconcile active work | UID, assignment, phase and deletion flag |
| Timeout or nonzero exit | Stop execution and deliver only logs during normal failure handling | Execution error, logs and manifest |
| Spool exhausted | Report error without silently finalizing truncated logs | Spool size, remote progress and reason |
| Lost upload response | Verify remote progress or manifest and resume from confirmation | Log offset, receipts and `uploadDigest` |
| Signing busy | Follow retry guidance or back off within the delivery deadline | `Running/PostRun`, signing response and manifest |
| 400, 403 or 422 on status recovery | End attempt and retain record for inspection | Server status, authorization and pending write |
| Exited task cleanup fails | Warn of potentially incomplete log tail | Exit code and actual log I/O |

### 6.2 Recovery behavior

On restart verify managed container ownership and handle stale resources before confirming assignments. For Jobs still assigned here use the following steps.

| Confirmed fact | Next step |
| --- | --- |
| Final status recorded | Verify or write final status only and remove record after confirmation |
| Execution recorded with delivery pending | Confirm PostRun, verify logs and receipts and finish uploads |
| No record and server in PostRun | Recover delivery from status and results |
| No record and still executing | Execution may resume after checking and clearing old containers. Logs alone cannot prove script success. |
| Corrupt or mismatched record | Stop recovery and preserve diagnostics |

Stop writes after external termination or reassignment. Periodic cleanup requires known Job state and no active execution.

## 7. Security and permissions

### 7.1 Authentication

Specify credentials via `--machine-credential-file` and restart after rotation. Configure trust through `--gateway-ca` and `--artifact-manager-ca`. Verify TLS and restrict credential access in production.

### 7.2 Permission matrix

| Principal | Allowed actions | Boundary |
| --- | --- | --- |
| Runner machine identity | Maintain own node, read assignments, report status and read scripts and service endpoints | No work for other nodes or abort calls |
| Agent upload client | Deliver logs and artifacts and confirm manifests as current Job | Only the assigned target |
| Build scripts | Read payloads, produce files and request signing via dedicated socket | Proxy withholds Runner tokens and signing service settings |
| Node administrators | Configure runtime, storage, host UID range and mounts | Separate directories and disjoint UID ranges for colocated instances |

Runtime sockets are highly privileged. Neither containerd namespaces nor build UIDs provide security isolation. Restrict privileged containers and host mounts and protect logs, receipts and checkpoints.

### 7.3 Auditing

Correlate control plane status, Agent logs and Manifest by project, Job name, UID and Runner. Inspect `executions/{project}/{jobName}/{jobUID}.json` and `memory/{project}/{jobName}/{jobUID}.json` during recovery. Remove credentials and sensitive payloads before sharing diagnostics. Avoid raw request bodies in audits.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare an isolated project, Runner account, controlled sources and images and observable Gateway and Artifact Manager. Test Docker and containerd separately. Use authorized test signing services and controlled memory and OOM loads on isolated nodes.

Record UID, assignment, execution count, transitions, log digest and Manifest. Preserve the root during recovery tests and inject disconnects, restarts or response loss. Record actual runtime and integration results separately.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="run-ac-001"></a>RUN-AC-001 | [RUN-NODE-001](#run-node-001) | Restart with original root and start an isolated instance with bad credentials | ID persists. Invalid credentials cannot establish a valid watch. |
| <a id="run-ac-002"></a>RUN-AC-002 | [RUN-NODE-002](#run-node-002) | Edit taints after registration, restart with original root and try the same name from another root | Taints persist and takeover fails |
| <a id="run-ac-003"></a>RUN-AC-003 | [RUN-NODE-003](#run-node-003) | Evict during long work, wait two heartbeats and stop normally | Heartbeat and shutdown preserve eviction. Eviction alone leaves work running. |
| <a id="run-ac-004"></a>RUN-AC-004 | [RUN-JOB-001](#run-job-001) | Duplicate an assignment, disconnect and assign another before relisting | No concurrent duplicate. Relist finds the second Job and excludes other nodes' work. |
| <a id="run-ac-005"></a>RUN-AC-005 | [RUN-JOB-002](#run-job-002) | Test logical and ordinary URLs in both modes and omit a required origin externally | Internal mode converts only logical URLs. External mode replaces both and preserves commits. Missing origin prevents startup. |
| <a id="run-ac-006"></a>RUN-AC-006 | [RUN-JOB-003](#run-job-003) | Match cache exactly then change version and supply updated script. Test entry conflict. | Cache hit then fresh read. Conflicting entry prevents execution. |
| <a id="run-ac-007"></a>RUN-AC-007 | [RUN-EXEC-001](#run-exec-001) | Run known-output CT Jobs on both backends and submit an incompatible runtime | Both retain output and exit result. No fallback to host execution. |
| <a id="run-ac-008"></a>RUN-AC-008 | [RUN-EXEC-002](#run-exec-002) | Compare requests alone with added `cpu=2500m` and `memory=8Gi` in backend parameters | First has no additional caps. Second uses 250000 microseconds CPU quota and 8589934592 bytes memory. |
| <a id="run-ac-009"></a>RUN-AC-009 | [RUN-EXEC-003](#run-exec-003) | Run three Jobs with two UIDs held beyond the wait deadline | Distinct first two UIDs. Third fails without root or shared fallback. |
| <a id="run-ac-010"></a>RUN-AC-010 | [RUN-EXEC-004](#run-exec-004) | Sign with an authorized Job, compare original digest and simulate rejection or 429 | Separate signature and unchanged file. Denial and throttling distinguishable without exposing Runner token. |
| <a id="run-ac-011"></a>RUN-AC-011 | [RUN-EXEC-005](#run-exec-005) | Supply kernel, sample-only and OOM-only data and fail final checkpoint | Peak source correct, unknown counts unset and container retained on persistence failure |
| <a id="run-ac-012"></a>RUN-AC-012 | [RUN-DELIVERY-001](#run-delivery-001) | Interrupt chunk response then recover. Separately restore a completed log with wrong digest. | Resume without gaps or overlaps. Digest mismatch prevents success. |
| <a id="run-ac-013"></a>RUN-AC-013 | [RUN-DELIVERY-002](#run-delivery-002) | Test nested RPM and dotfile, symlink, oversize and partial files after script failure | Relative paths preserved. Invalid batches fail before upload and partial builds stay unpublished. |
| <a id="run-ac-014"></a>RUN-AC-014 | [RUN-DELIVERY-003](#run-delivery-003) | Lose response after signing changes RPM digest but upload digest matches. Test conflicting digest and empty directory. | First confirmed, conflict rejected and empty results produce log-only manifest |
| <a id="run-ac-015"></a>RUN-AC-015 | [RUN-STATUS-001](#run-status-001) | Exit zero with installation failure, build failure, missing result or malformed result. Also simulate a transient completion write failure after execution. | Installation failure retains missing dependencies and permits delivery. Build failure and malformed data fail. Missing result stays unknown. After recovery successful Jobs upload artifacts and logs; failed Jobs upload only logs and retain the original error. |
| <a id="run-ac-016"></a>RUN-AC-016 | [RUN-STATUS-002](#run-status-002) | Test failed installation with delivery, successful script with failed finalization and lost final status response | Success with installation failure, failure preserving script result and confirmed terminal readback respectively |
| <a id="run-ac-017"></a>RUN-AC-017 | [RUN-STATUS-003](#run-status-003) | Restart after PostRun and after persisting final status. Count script runs and uploads. | Neither reruns scripts. Second only checks or writes terminal status. |
| <a id="run-ac-018"></a>RUN-AC-018 | [RUN-STOP-001](#run-stop-001) | Abort during execution, delete during upload and time out another Job | Aborted remains stopped, deletion stops delivery and timeout excludes regular artifacts |
| <a id="run-ac-019"></a>RUN-AC-019 | [RUN-STOP-002](#run-stop-002) | Seed own and other containers, time out exited task removal and fail uploads | Other containers untouched, warning preserves exit code and retained data remains inspectable |
| <a id="run-ac-020"></a>RUN-AC-020 | [RUN-STOP-003](#run-stop-003) | Send SIGTERM with responsive Gateway and with blocked offline write | Offline visible normally. Independent deadline bounds blocked write and outstanding delivery cannot become success. |

## 9. References

- [Runner design](../design/runner.md)
- [Runner operations guide](../../../backend/runner/README.md)
- [Build script contract](../design/data-models~script.md)
- [Artifact Manager design](../design/artifact-manager.md)
- [Gateway functional specification](ebs-gateway.md)
- [API Server functional specification](ebs-apiserver.md)
- [Controller Manager functional specification](controller-manager.md)
- [Scheduler design](../design/scheduler.md)
