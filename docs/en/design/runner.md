# Runner Design

[中文](../../zh/design/runner.md) | English

Runner executes assigned Jobs, delivers logs and artifacts to Artifact Manager, and updates execution status through Gateway. This document describes execution and recovery boundaries; detailed interfaces, configuration, errors, and acceptance scenarios follow in the [reference](#detailed-contracts-and-acceptance).

## Role, Goals, and Non-goals

| Participant | Responsibility |
| --- | --- |
| Scheduler | Select a Runner and persist assignment |
| Runner | Register, heartbeat, watch its own Jobs, execute, upload, and recover |
| Gateway / API Server | Identity, authorization, validation, conditional writes, and list-watch |
| Build scripts | Consume payload, prepare sources/dependencies, build, and produce results/artifacts |
| Artifact Manager | Accept and finalize logs, artifacts, and Manifests; perform server-side signing |

Runner does not access etcd, Elasticsearch, or Artifact Manager internal files. Resource requests go through Gateway; log/artifact bodies go directly to Artifact Manager. Scripts download and export sources inside the business container; Agent does not execute build commands itself.

The goal is convergence from persisted facts despite duplicate events, process restarts, and network failures. Runner does not select tasks, parse distribution manifests, choose cross-repository version combinations, generate dependency graphs, or rerun scripts to repair failed uploads.

Runner Controller determines Offline after heartbeat expiration; Job Controller converges lost-Runner Jobs after its grace period. Agent owns registration, heartbeats, and execution outcomes, without taking over either controller's role.

## Core Flow

```mermaid
flowchart TD
    A[Register and send heartbeats] --> B[List-Watch assigned Jobs]
    B --> C[Check identity and ownership; recover or register execution]
    C --> D[Resolve endpoints, payload, and Scripts]
    D --> E[Start business container]
    E --> F[Execute and collect logs]
    F --> G[Persist execution result; enter PostRun]
    G --> H[Finalize logs, upload artifacts, finalize Manifest]
    H --> I[Write final status]
    I --> J[Clean local data according to outcome]
```

Before execution, check ownership, deletion, and terminal state. Script references record observations at Job creation, not immutable historical contents; see [CT execution](#81-ct-container-runtime). All preparation/execution follows Job timeout and cancellation context.

Deployment selects the backend. Docker uses Engine SDK; containerd uses its native client and independent namespace, host networking only, without CRI. Backend differences do not change the Job protocol.

Persist the business execution result before log/artifact post-processing. Upload retries never rerun builds. Endpoint refresh cannot move one Job's uploads to another destination.

### Key Design Decisions

| Decision | Choice and rationale | Cost or limitation |
| --- | --- | --- |
| Separate execution and post-processing | Persist execution result before PostRun upload/finalization | Job stays Running until required post-processing completes; no rebuild on upload failure |
| Separate status and body traffic | Gateway manages resources; Artifact Manager receives bodies | Independent authentication/retry/confirmation paths, not one transaction |
| Recoverable local records | Spool, receipts, and execution records retain confirmed progress | Local storage is a recovery dependency; phase alone cannot prove success after data loss |
| Pin endpoints per Job | New Jobs consume endpoint snapshots; running Jobs retain destinations | Refresh cannot move partially uploaded content elsewhere |
| UID and version checks | UID distinguishes recreation; resourceVersion protects concurrent writes | Unknown writes require complete intent confirmation, not version substitution |
| Scripts consume source plans | Agent converts addresses; scripts fetch commits and exports | Source availability/script behavior require deployment validation; no cross-Job source cache |
| Runtime adapters | Docker/containerd share CT execution and upload contracts | Namespace is not isolation; switching backend does not migrate active containers |

## State and Data

| Data | Purpose and owner |
| --- | --- |
| Runner object | Agent registration/heartbeat; Runner Controller judges availability |
| Job phase/stage | Progress; remains Running/PostRun during post-processing |
| Job result | Script-reported build/install result, independent of upload outcome |
| Local execution-completion record | Persist ended execution for upload/status recovery |
| Log spool and upload receipts | Recover confirmed progress after lost responses |
| Artifact Manager Manifest | Final artifact list and completion; not duplicated in Job |

The full chain completes only after required post-processing and final status persistence. InstallFailed does not block upload; after successful finalization, phase may still be Succeeded. Upload errors do not overwrite script result. See [Script contract](data-models~script.md).

Job UID distinguishes recreation; resourceVersion protects updates. Local Runner instance ID supports registration recovery, not authorization. See [resource models](#4-runner-resource-model) and sections 5–7.

### Field Ownership and Sources of Truth

| Object/data | Owner and boundary |
| --- | --- |
| Job.spec and source plan | Frozen upstream; Runner reads only and converts a local payload copy |
| Assignment | Scheduler persists it; Runner verifies before execution/recovery |
| Runner.spec.instanceID | Persisted local registration identity, not a substitute for UID/Token |
| Runner phase/heartbeat | Agent reports; Runner Controller times out; explicit administration controls Evicted, which Agent preserves |
| Execution status | Agent updates its own Job; cannot overwrite abort/deletion/another terminal result |
| Spool/checkpoint/receipts | Runner advances or cleans only against confirmed remote progress |
| Logs/Artifact/Manifest | Artifact Manager queries/finalization establish remote delivery; sending bytes alone does not |

## Consistency and Failure Recovery

- **Execution uniqueness:** duplicate events must not duplicate execution. Check server Job, managed containers, and local records after restart; uncertain outcomes are not success or justification for blind rebuilding.
- **Write confirmation:** GET and compare complete intent after unknown outcomes. Stop old writes when UID, ownership, or terminal state changes.
- **Upload recovery:** continue from spool, receipts, and remote acknowledgments. Post-processing shares the upload deadline; a short log-drain timeout must not truncate remote finalization.
- **Stop and cleanup:** stop execution/in-flight work before reclaiming data. Do not delete recovery data early or replace confirmed exit results with ordinary cleanup warnings.

Deleting an exited containerd task allows at most three attempts, each with an independent 30-second timeout; only timeout errors retry. Preserve the exit code on final cleanup failure and warn that tail logs may be incomplete. Other cleanup steps do not inherit this deadline.

See [completion recovery](#86-recovering-status-after-execution), [abort](#87-active-job-abort), [receipts/cleanup](#85-upload-receipts-and-local-cleanup), and [error handling](#9-failure-handling). Permission rejection, unknown outcomes, and cancellation are not generic network retries.

## Operations, Upgrades, and Rollback

### Startup and Readiness

Agent.Run prepares directories, loads/creates instance ID, obtains Token and endpoints, registers Runner, and handles old managed containers and signing sockets. It then starts Job watch, endpoint refresh, cleanup/recovery loops, attempts Online, and starts heartbeats. Initialization failure does not establish readiness; failed Online writes are logged and later heartbeats retry.

There is currently no dedicated HTTP /healthz, /readyz, or /metrics service. A running process does not prove registration, authentication, watch, or upload health. Use Runner heartbeat, Job progress, and Agent logs together; heartbeat success does not prove artifact finalization.

### Shutdown and Recovery

SIGINT/SIGTERM cancels execution context. A separate 10-second context attempts Offline, preserving Evicted when observed. That window covers the offline write only, not guaranteed completion of all Jobs, uploads, or cleanup.

Follow section 8.7 for abort/deletion/cancellation. Preserve recovery data after interruption or unknown writes and recheck Job, containers, and completion records at startup. Signals, connection closure, and process exit never prove remote finalization. Log EOF waiting, PostRun upload deadline, and failed-data retention are separate boundaries.

### Upgrade and Rollback Constraints

Only one active Agent may use a Runner name/rootDir. Preserve instance ID, completion records, spool, and receipts; deleting directories is not a registration-conflict remedy. Different Runners need separate names/directories.

Check compatibility of Gateway machine authentication, Job result/stage, log checkpoints, receipts, Manifest, and source plans. Signing requires coordinated Runner/Script/Artifact Manager compatibility; Agent image updates do not update existing Scripts. Credentials are read only at startup, so rotation requires restart.

Before runtime switching or rollback, stop new assignment and inspect active execution/PostRun work. A new backend cannot adopt old-backend containers. Preserve unknown-outcome recovery files and confirm rather than rerunning scripts. Image rollback does not undo frozen Job input or remote finalization.

## Current Limitations and Related Documents

- Runtime sockets are privileged interfaces; namespace is not security isolation. Restrict credential, log, and receipt access; see [security](#11-security-boundaries).
- containerd initial-process nofile soft/hard limits are 65536, not necessarily the limits after runuser; see [CT runtime](#81-ct-container-runtime).
- Scripts, images, and dependencies may change. Pinned source commits do not establish bit-for-bit reproducibility.
- **Implemented:** CT Docker/containerd, log/artifact recovery, abort, and build-stage signing follow this document.
- **Not implemented:** type/model allow vm/hw, but Agent currently wires only ct; VM/bare-metal execution is not available.
- **Deployment verification:** real-runtime recovery, credential rotation, disk-pressure reclamation, and EFI/KO/IMA file usability. Test requirements are not proof of completed deployment integration.

| Topic | Entry |
| --- | --- |
| APIs, identity, endpoints | [Section 3](#3-api-interactions) |
| Parameters/environment | [Configuration](#10-deployment-configuration), [Kubernetes](../../../deploy/kubernetes/README.md) |
| Signing | [Proxy contract](#88-build-stage-file-signing-proxy) |
| Multiple sources | [Address rules](#71-multiple-source-address-resolution) |
| Acceptance/fault injection | [Tests](#12-test-design) and recovery sections |
| Implementation | backend/runner/pkg/runner, pkg/executor, pkg/container, pkg/artifact |

## Detailed Contracts and Acceptance

The following reference retains detailed APIs, state transitions, configuration, and verification contracts.

## Implementation Modules

| Package | Responsibility |
| --- | --- |
| pkg/options | Compose Gateway/Container/Artifact config, defaults, flat CLI parsing/validation |
| pkg/runner | Agent wiring, registration/heartbeat, Jobs, startup recovery, cleanup |
| pkg/gateway | Resource client/types, machine credentials, Token exchange/refresh |
| pkg/executor | Selection, CT execution, Script cache, payload, log timestamps |
| pkg/container | Runtime interface, native Docker/containerd clients and queries |
| pkg/service | Endpoint snapshots, per-Job pinning, logical URLs, upload routing |
| pkg/artifact | Log/artifact upload, receipts, retention cleanup |
| pkg/signing | Job-isolated socket proxy and streaming |

Dependencies: runner → service/executor/artifact/gateway/container; service → artifact/gateway; executor → artifact/gateway/container; artifact → gateway. Agent refreshes endpoints and injects payload resolution, so executor need not depend directly on service. Gateway owns lightweight resource transfer types; container does not depend on business resources. Agent injects the signing capability; service fixes its destination and signing reuses Gateway Token support without depending on Agent. Deployment selects the CT backend, Docker by default.

## 3. API Interactions

Runner accesses ebs-gateway, which forwards unchanged ebs-apiserver resource paths.

Control-plane requests use the following fixed timeouts. Caller cancellation and earlier deadlines take precedence.

| Operation | Timeout and recovery |
| --- | --- |
| Ordinary GET, List, POST and PATCH | Up to 30 seconds per call, including Token lookup, one refresh and replay after a 401, and response body reads. Replay does not restart the timer. |
| Token exchange | Up to 10 seconds per exchange. A timeout wakes waiters; the Token reuse and refresh rules below still apply. |
| Runner status report | Up to 10 seconds per Online, heartbeat or Offline report, shared by the GET and PATCH. After a failed heartbeat, reread the Runner on the next tick. |
| Job Watch | Wait up to 30 seconds for response headers after sending the request. For non-2xx responses, allow another 30 seconds to read the error body and preserve the status code and `Retry-After`. The shared HTTP client has no overall timeout, so the ordinary request deadline does not truncate established streams. |

### 3.1 Obtaining a Runner Token

Use /auth/machine-token with a type=runner MachineAccount; service accounts cannot gain Runner identity. See [Gateway authentication](ebs-gateway.md#machine-token). Do not store a long-lived Runner JWT; exchange provisioned client ID/secret:

```text
POST /auth/machine-token
Authorization: Basic base64(<client-id>:<client-secret>)
Content-Type: application/json

{"runner":"runner-001"}
```

runner-001 must be a DNS1123 label. Success returns:

```json
{
  "accessToken": "<jwt>",
  "tokenType": "Bearer",
  "expiresIn": 3600
}
```

accessToken is a type=runner, scopes=[] JWT with at most 24-hour lifetime and sub exactly matching the local Runner name. tokenType is Bearer; expiresIn is an integer 300–86400 seconds from issuance. Validate types/values; calculate conservative expiry using monotonic request-start time plus expiresIn, without parsing JWT claims. Missing/invalid fields fail exchange. Keep short-lived Tokens only in memory; never log secrets, Basic headers, or complete Tokens or write them into status.

Acquire before first registration and refresh before expiry. Recommended refresh window is the smaller of 10 minutes and 20% of TTL, with jitter. Exchange 401 means invalid credentials; 400 means invalid name/request. Both use low-frequency backoff and configuration diagnostics, not tight retries. Respect Retry-After for 429 and jittered exponential backoff for network/503. No refresh token is used.

Heartbeat, Runner status, Job list/watch, and Job status share one concurrency-safe provider. Missing/expiring Tokens or 401 may trigger exchange, but only one exchange runs at once; waiters reuse it. Atomically replace Token/expiry after success. On refresh failure retain an unexpired old Token, but never reuse expired or rejected Tokens. Invalidate a rejected Token only if still current; if another exchange replaced it, use the new one without clearing or exchanging again.

Business-request 401 triggers at most one forced refresh and replay, then returns any repeated 401. Re-encode JSON bodies rather than reuse consumed readers. Watch connection 401 follows the same one-refresh rule before list/watch; an established watch reconnects with the current Token. 403 does not refresh and is an authorization/identity error.

Read both credentials from --machine-credential-file:

```json
{
  "clientID": "runner-site-a",
  "clientSecret": "base64url-encoded-random-secret"
}
```

Only these two nonempty string fields are allowed. Reject unknown fields, duplicate keys, and trailing data. Use mode 0600 or equivalent read-only Secret permissions. Read/validate once at startup, retain in memory, and do not watch/reread the file. Replacement requires restart. No separate CLI override of client ID/secret is supported.

### 3.2 Runner API

```text
GET    /apis/ebs/v1/runners/{name}
POST   /apis/ebs/v1/runners
PUT    /apis/ebs/v1/runners/{name}
PATCH  /apis/ebs/v1/runners/{name}
PUT    /apis/ebs/v1/runners/{name}/status
```

Runner is cluster-scoped with unique metadata.name. Token sub must exactly match object/path name. Runner cannot list/watch all Runners, access another Runner, or DELETE any resource.

Restricted self-registration generates a canonical lowercase UUID v4 on first startup and atomically persists it to --root-dir/runner-instance-id, accessible only to the runtime user. Reuse across restart/upgrades; never generate per process or copy one data directory among instances. instanceID is identity, not credentials or authorization.

If absent, register using collection POST with Runner Token. Gateway rejects creation on behalf of Runner by ordinary users, Ops/Admin, or Service Tokens. If present, GET and compare spec.instanceID; only a match permits restricted updates. A different ID terminates registration. Create/update 409 requires rereading: matching ID means prior creation succeeded or same-instance concurrency; a mismatch fails. Gateway does not replay writes.

instanceID is immutable and cannot be cleared. If the local file is lost, restore it or have an administrator delete the old object before registration; never adopt automatically. Deletion requires Offline or Evicted, per [API Server validation](ebs-apiserver.md). Deleting the object does not stop Agent; an enabled process may register again after restart.

After creation, the permitted ordinary-object fields are:

```text
metadata.labels["ebs.io/runner-type"]
metadata.labels["ebs.io/runner-arch"]
metadata.labels["ebs.io/runner-capability.*"]
spec.type
spec.arch
```

instanceID is required at creation. Type/arch labels must match spec. Initial status is empty, with no annotations, finalizers, ownerReferences, or other server metadata. Ops/Admin manage unschedulable, taints after creation, ebs.io/zone, trust, and security-domain fields. Preserve them in full updates; omitted PUT fields, Merge Patch nulls, or JSON Patch parent deletion cannot bypass protections.

### 3.3 Job API

```text
GET /apis/ebs/v1/runners/{runner}/jobs
GET /apis/ebs/v1/runners/{runner}/jobs?watch=true
```

The path Runner must equal Token sub. Apiserver enforces status.runner filtering; clients cannot provide/override fieldSelector. List returns assigned Jobs and metadata.resourceVersion; watch continues from that version.

Jobs are Project-scoped. Read project from metadata.namespace and update through:

```text
GET /apis/ebs/v1/projects/{project}/jobs/{name}
PUT /apis/ebs/v1/projects/{project}/jobs/{name}/status
```

Job spec does not duplicate projectName. metadata.uid identifies execution for Watch/GET validation; local results/logs/uploads are organized by Project and Job name. Archival assumes Job names are not reused within a Project. The Job UID is distinct from the [Linux build UID](#build-uid).

Nonempty CT spec.scriptRefs uses Runner Token to GET each global Script by name:

```text
GET /apis/ebs/v1/scripts/{name}
```

Runner neither lists nor modifies Scripts. Empty arrays retain image entrypoint without API access. The first reference is the main script; remaining scripts are callable helpers. See 8.1.

### 3.4 Service Endpoints and Artifact Manager API

At startup GET /apis/ebs/v1/service-endpoints with Runner Token for artifactManagers/gitServer Runner addresses. Refresh every 600 seconds with ±30-second jitter; retain the last successful map on failure. Upload directly, without Gateway body forwarding:

```text
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks
GET  /artifacts/v1/projects/{project}/jobs/{job}/logs/status
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete
POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts
POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete
```

Manifest finalization includes deployment-configured server-side RPM signing/verification. See [Manifest completion](artifact-manager.md#52-submit-and-complete-a-job-manifest). Runner does not query signing switches, send keys/backend settings, or call a separate RPM-signing endpoint. Pre-packaging EFI/KO/IMA signing uses the [separate proxy](#88-build-stage-file-signing-proxy), not PostRun retries.

These requests reuse the concurrent Token provider and send the Runner Bearer Token to Artifact Manager, which validates it through Gateway. No separate Artifact Token is requested. A 401 permits one refresh/replay only with reconstructible bodies: local chunks/files or re-encoded JSON. 403 does not refresh. The streaming signing proxy cannot reconstruct bodies and has its own contract.

Configure TLS separately: --gateway-ca and --artifact-manager-ca apply only to their respective client. Explicit test-only skip-verification for one client or HTTP use does not relax the other.

Endpoint maps are not queried per Job and do not select its upload instance. BuildInfo freezes Project ebs.io/artifacts into the Job annotation, defaulting to default. internal selects runnerInternalURL; external selects runnerExternalURL, never inferred from caller IP. Pin the selected address for running Jobs; refresh affects new Jobs only. Missing instance/address waits for configuration recovery without another instance/mode fallback. API Server validates configured HTTP(S) addresses; Runner does not repeat complete map validation, but still handles selection/client initialization errors.

Before execution, convert local payload repo[].url: artifact://{instance}/repositories/... uses that instance's address for the selected mode; artifact:///repositories/... uses default; HTTP(S) remains unchanged. Write only local payload.json. The upload instance uses its pinned address; other repository instances use this Job's endpoint snapshot. Missing instance/address or invalid logical paths prevent container startup.

For clone_url:

- internal resolves git-server:///git/... against gitServer.runnerInternalURL, retaining proxy prefixes/path escaping without adding another /git. Ordinary clone URLs remain unchanged. Missing/invalid endpoints fail without mode/management-address fallback.
- external replaces any clone_url with origin_url and does not use gitServer.runnerExternalURL. Missing, non-string, or blank origin_url fails before startup. Custom Jobs without clone_url are unaffected.

Keep origin_url, origin_ref, and commit_id unchanged and never modify server Job. Scripts checkout the pinned commit. Unreachable/auth-failing upstreams or unavailable commits fail without Git Server/default-branch/other-commit fallback. After checkout, the default script detects LFS files per repository and downloads objects via `.lfsconfig` or the repository’s `origin_url`, independently of the Git mirror. Build images own Git access/HTTPS trust, not Runner's Artifact CA. See [Script contract](data-models~script.md#source-inputs-and-retrieval).

## 4. Runner Resource Model

Runner uses ebs/v1:

```go
type Runner struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   RunnerSpec   `json:"spec,omitempty"`
    Status RunnerStatus `json:"status,omitempty"`
}
```

### 4.1 RunnerSpec

```go
type RunnerSpec struct {
    InstanceID   string        `json:"instanceID,omitempty"`
    Type          string        `json:"type,omitempty"`
    Arch          string        `json:"arch,omitempty"`
    Unschedulable bool          `json:"unschedulable,omitempty"`
    Taints        []RunnerTaint `json:"taints,omitempty"`
}
```

| Field | Meaning |
| --- | --- |
| instanceID | Persisted installation UUID for same-name recovery |
| type | ct / vm / hw |
| arch | Required CPU architecture identifier, not an enum |
| unschedulable | Prevent new scheduling |
| taints | Scheduling taints |

Runner declares instanceID/type/arch; ID is immutable. Ops/Admin manage unschedulable and post-creation taints. Runner may declare initial taints but preserves them on reregistration/heartbeat.

Scheduling labels live in metadata.labels, not duplicate spec fields. See [label conventions](labels.md).

--labels=ebs.io/runner-capability.kvm=true,ebs.io/runner-capability.network=internal accepts repeated flags and only ebs.io/runner-capability.* keys. Follow Kubernetes label syntax, name/value length at most 63, allowing empty values. Duplicate keys or invalid formats fail startup. Type/arch labels are generated; this flag cannot override them. Ops/Admin maintain other labels such as ebs.io/pool.

Write --labels only on first creation; absent/empty arguments add none, while explicitly empty values remain entries. Reregistration, including matching-ID recovery after 409, never adds/changes/removes capability labels or restores admin-deleted ones. Type/arch remain consistent with spec; retain other server labels. Heartbeats do not write labels. UI capability fields remain read-only; Ops/Admin use management APIs for changes.

--taints=ebs.io/dedicated=gating:NoSchedule supports comma-separated/repeated key[=value]:effect values. Validate optional-DNS-prefixed keys, values up to 63 characters (possibly empty), effects NoSchedule/PreferNoSchedule/NoExecute, and unique key/effect pairs. Empty/absent means no initial taints. Submit only during collection POST. Existing objects/matching-ID 409 recovery retain admin taints, including changes/clearing; changing CLI flags does not alter them. Test creation, restart preservation, conflict recovery, and Gateway create-allow/update-deny behavior. Label changes affect later nodeSelector matching, not running Jobs, and do not copy Kubernetes Node/Pod labels automatically.

```yaml
apiVersion: ebs/v1
kind: Runner
metadata:
  name: runner-ct-aarch64-01
  labels:
    ebs.io/runner-type: ct
    ebs.io/runner-arch: aarch64
    ebs.io/zone: local
spec:
  instanceID: 5d65d05e-37b6-4e7b-bfcb-264930f4436b
  type: ct
  arch: aarch64
```

### 4.2 RunnerStatus

```go
type RunnerStatus struct {
    ActiveJobs  int32              `json:"activeJobs,omitempty"`
    Phase       RunnerPhase        `json:"phase,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
    Capacity    map[string]string  `json:"capacity,omitempty"`
    Allocatable map[string]string  `json:"allocatable,omitempty"`
    Addresses   []RunnerAddress    `json:"addresses,omitempty"`
    Info        RunnerInfo         `json:"info,omitempty"`
    Heartbeat   metav1.Time        `json:"heartbeat,omitempty"`
}
```

| Field | Meaning |
| --- | --- |
| phase | Shared RunnerPhase: Online / Offline / Evicted |
| conditions | Detailed conditions |
| capacity | Reported total cpu, memory, ephemeral-storage |
| activeJobs | Local Jobs not yet exited, including prechecks, PostRun, and canceled-but-exiting work; always sent including 0; not scheduler resource accounting |
| allocatable | cpu/memory currently equal capacity; ephemeral-storage is free space on the working-directory filesystem |
| addresses | Hostname and a discovered non-loopback InternalIP |
| info | OS, kernel, architecture, agent version; Agent currently does not populate runtime version |
| heartbeat | Last successful heartbeat |

## 5. Lifecycle

Phase expresses availability/eviction, not startup steps or busy/idle:

```text
Offline <-> Online
```

| Phase | Meaning |
| --- | --- |
| Online | Initialized, healthy heartbeats, able to accept Jobs |
| Offline | Explicitly offline or heartbeat expired; no new assignments |
| Evicted | Explicit eviction blocks new assignment; bound Jobs continue; Agent preserves it |

Job phase/stage expresses execution progress. Bound Jobs determine Runner load. Apiserver defaults new Runner to Offline. Complete configuration, directory/executor initialization, and list/watch component startup before reporting Online with a current heartbeat. Failed initialization cannot report Online.

### Runner Eviction

Scheduler PhaseFilter accepts only Online. Evicted does not abort/migrate bound Jobs, and Runner Controller does not turn it Offline. Agent GETs the latest Runner before heartbeat/offline reporting, preserves Evicted, and uses resourceVersion. On conflict, reread next report without replaying stale status. Explicitly change phase to Online or Offline to lift eviction; later heartbeat restores Offline to Online. This does not replace unschedulable or other scheduling filters.

Job Controller checks heartbeat freshness for Evicted Runners. After a heartbeat timeout, Job Controller waits for the grace period and checks the Runner again through the API before marking a Job as failed.

## 6. Heartbeats and Status Reports

Report through /status, with a recommended default 30-second interval:

```yaml
status:
  phase: Online
  capacity:
    cpu: "32"
    memory: 65536Mi
    ephemeral-storage: 500Gi
  allocatable:
    cpu: "32"
    memory: 65536Mi
    ephemeral-storage: 450Gi
  addresses:
    - type: Hostname
      address: build-host-01
    - type: InternalIP
      address: 192.168.1.10
  info:
    os: openEuler
    kernelVersion: 5.10.0
    arch: aarch64
    runtimeVersion: docker://26.1.0
    agentVersion: 434dd25a7d6ea4984b15d1fec870d19ab80fe0e5 # Git commit injected at build time; unknown if unset
  heartbeat: "2026-06-09T10:00:00Z"
```

capacity is total capacity; allocatable does not subtract running Job cpu/memory, while ephemeral-storage reflects current free space. Busy/idle is not phase; Job.status.runner establishes bindings. Refresh heartbeat on every report. [Runner Controller](controller-manager~runner-controller.md) handles expiration; Job Controller handles bound-Job loss convergence.

## 7. Job Execution Flow

Use Runner-scoped list-watch:

```text
list /apis/ebs/v1/runners/{runner}/jobs
  -> record list.metadata.resourceVersion
  -> process existing non-terminal Jobs
watch /apis/ebs/v1/runners/{runner}/jobs?watch=true&resourceVersion={rv}
  -> server guarantees event.object.status.runner == runnerName
  -> event.object.status.phase == Running
  -> execute
```

1. Startup/expired resourceVersion: list assigned Jobs, process nonterminal work, retain list version.
2. Watch from that version with `allowWatchBookmarks=true` and a server-side `timeoutSeconds=300`.
3. ADDED/MODIFIED/DELETED update local state; BOOKMARK advances resourceVersion only.
4. After normal stream closure, request timeout or network interruption, list again and watch from the returned version. A 410 restarts list-watch immediately.
5. 429 respects Retry-After; network errors use jittered exponential backoff; 401 gets one refresh/retry, then identity diagnostics; 403 is authorization/identity failure.
6. Every 30 seconds, independently list this Runner's assigned Jobs with a 10-second request deadline. A failed scan waits for the next round and never changes the Watch resourceVersion. Running, non-deleting assignments for this Runner use the same admission and verification path as Watch, even without a completion record. A transient initial GET, start-status write or old-container cleanup failure no longer requires a new event.

Skip registration if the UID is active, the workspace is in use or being cleaned, or a cancelled execution is still stopping. After registration, GET the latest Job and verify UID, Runner, Running phase and absence of deletion before checking managed containers and completion records. Follow 8.6 for existing records. A Job already in PostRun without a record only resumes finalization. The scan request deadline does not apply to execution.

Gateway and apiserver must verify Runner path identity. Server-side filtering is authoritative; hiding other Jobs in the client is insufficient.

Typical execution:

1. Observe an assigned Job; use metadata.namespace for Project.
2. Set stage=Running; environment preparation and business execution both belong to Running.
3. Initialize log upload and query remote status for the next sequence.
4. Start container/log collection under timeoutSeconds, providing payload JSON to its entrypoint. If converting seconds to nanoseconds would overflow, use the longest duration representable by `time.Duration` for the execution timer.
5. After exit, wait for log EOF, sync local body, stop/wait for realtime uploader without waiting for remote finalization.
6. Persist execution result and PostRun intent by Job UID; keep phase=Running, stage=PostRun. Recover/upload/finalize logs even after execution failure/timeout.
7. On business success, upload regular artifacts and complete JobUploadManifest.
8. Required logs/artifacts/Manifest must finish before Succeeded. Execution or required delivery failure becomes Failed with a clear reason. Artifact summaries remain in Artifact Manager, not Job status.
9. After terminal confirmation, clean completion/upload state according to retention. Runner remains Online.

```go
type JobStatus struct {
    Phase              string      `json:"phase,omitempty"`
    Stage              string      `json:"stage,omitempty"`
    Result     *JobResult `json:"result,omitempty"`
    Runner             string      `json:"runner,omitempty"`
    StartTime          metav1.Time `json:"startTime,omitempty"`
    EndTime            metav1.Time `json:"endTime,omitempty"`
    Message            string      `json:"message,omitempty"`
}
```

Locate results at ${rootDir}/results/{project}/{jobName}; never write local paths into Job status. phase/stage describes progress; Manifest owns artifact state, counts, and digest, which are not duplicated in Job.

Scripts may write /workspace/job-result.json as {"status":"Succeeded"}, {"status":"BuildFailed"}, or {"status":"InstallFailed","missingDeps":{...}}. Before PostRun, copy this into Job.status.result unchanged; only InstallFailed permits missingDeps. Absence leaves result empty, never inferring installation success from exit code. Invalid format/status is an execution error. BuildFailed fails the Job; InstallFailed still uploads and may finish phase=Succeeded after delivery. Upload failure preserves result; message is for execution/upload errors. See [Script contract](data-models~script.md).

Scheduler assigns status.runner/phase; Runner never claims Pending Jobs itself.

### 7.1 Multiple-source Address Resolution

BuildInfo supplies a pinned plan; see [model](data-models.md#multi-source-snapshots-and-execution-plans) and [Script contract](data-models~script.md#8-multiple-source-manifests-and-script-consumption). Runner only converts logical addresses. It does not clone, verify checkout, apply exports, or read manifests. Default rpmbuild inside the business container handles source retrieval/checkout/export; no preparation container, Agent preparation program, or source-ready checkpoint is added.

1. Use the Job's pinned endpoint snapshot/mode independently for main and every source_plan.sources[] entry. internal resolves git-server:///git/... through the internal Git endpoint; external uses each source's own origin_url, not main's or Git Server's external endpoint.
2. Modify only local /workspace/payload.json. Preserve origin_url, commit_id, manifest_present, exports, and source order. Convert top-level clone_url consistently with main. Missing endpoints/invalid protocols follow existing retry/failure behavior, without unresolved logical URLs or automatic mode switching.
3. Custom Jobs without source_plan keep existing behavior. If a plan exists but addresses are unreadable or main is missing, fail explicitly rather than ignore it. API Server owns complete source/export business validation; do not duplicate it.

No private-source credentials travel in the plan. internal reads mirrors synchronized with Git Server's own credentials; external requires container-side upstream access and receives no forwarded Git credentials. Never give Gateway Token/machine secrets to scripts for Git. Log source names and sanitized diagnostics, not payload bodies.

Source preparation is part of the same script, with no new Job phase/container-stage/recovery state. Reuse existing execution checkpoints and never restart a running script. On abort stop container/children, then confirm execution/upload exit before cleanup. Docker/containerd use the same protocol.

Preparation/build output shares one Job log. Preparation failure must report/exit without continuing rpmbuild. PostRun retries never repeat scripts or source fetch. Temporary source files remain in Job work directories, covered by script cleanup and Runner reclamation, without cross-Job cache.

Verify per-source mode conversion, main consistency, unchanged commits/exports/server Job, explicit invalid-input failures, credential isolation, no extra preparation container, and existing abort/restart/cleanup behavior. Script tests own fetch/commit/export behavior; see [Script validation](data-models~script.md#85-validation-requirements-and-references).

## 8. Executors and Container Lifecycle

Following kubelet-style separation, Agent owns API watch, status, deadlines, and idempotent cleanup; executors own runtime behavior. Runner.spec.type declares capability and Job.spec.runtime/runtimeSpec selects requested execution.

| Type | Intended execution | Current availability |
| --- | --- | --- |
| ct | Containers for ordinary builds | Implemented |
| vm | Virtual machines for stronger isolation | Not wired into Agent |
| hw | Bare-metal tasks | Not wired into Agent |

runtime defaults to ct. Check compatibility before handing runtimeSpec to an executor. Agent client, heartbeat, and Job worker are separate from runtime management. Multi-type operation should register separate Runner objects/instances rather than overload one type.

### 8.1 CT Container Runtime

CT starts separate business containers, not build commands in Agent. Inject the same runtime instance into execution and startup recovery. Docker uses Engine Go SDK at /var/run/docker.sock, without Docker executable. containerd uses native Go client, namespace eulermaker by default, without CRI/PodSandbox.

Docker and containerd name containers `ebs-{jobUID}` using the full `Job.metadata.uid`. This keeps long project names from exceeding containerd's 76-character limit. The executor rejects Jobs without a UID before preparing the workspace. Recovery and cleanup verify ownership using the `ebs.io/runner`, `ebs.io/project`, `ebs.io/job`, and `ebs.io/job-uid` labels, not the container name.

Docker reads DOCKER_HOST, DOCKER_TLS_VERIFY, and DOCKER_CERT_PATH and negotiates API version (minimum 1.40). Image pulls use the Runner user's Docker login config; install credential helpers separately. It does not read Docker CLI contexts. Decode non-TTY stdout/stderr multiplexing before the existing timestamp/upload pipeline.

containerd supports host networking only, no CNI. Image config supplies default entrypoint/CMD/user/environment; Job overrides follow CT rules. Native resolver pulls public registries without implicit Docker/CRI credentials. Use io.containerd.runc.v2 and overlayfs by default.

Set initial-process RLIMIT_NOFILE soft/hard to 65536. This does not guarantee the limit after user switching: default scripts invoke runuser without restoring soft limit. Inspect the actual build process when diagnosing limits.

Persist ownership labels/writable snapshots at creation. Subscribe to exit before starting. Shim combines stdout/stderr in ${rootDir}/containerd/{namespace}/{containerID}.log, which Runner tails. After exit delete task to drain shim output, finish reading, then clean metadata/snapshot/runtime log, retaining image cache. Stop uses SIGTERM, grace period, SIGKILL, and exit confirmation. Lost start responses still require task lookup/stop/cleanup.

Exited-task deletion permits three independent 30-second attempts; retry only timeouts after one second, accept NotFound, stop on parent cancellation. Preserve original exit code after failure and warn about incomplete tail logs; this policy does not govern other cleanup deadlines.

Startup recovery touches only selected-backend/namespace containers owned by this Runner. Drain before changing backend/namespace. containerd deployment needs socket, snapshot access/mount permissions, and same-path mounts for Runner root and containerd storage. Namespace is not isolation; runtime logs have no automatic rotation, so monitor disk.

Container lifecycle:

1. Interpret image/network/privileges/workdir/mounts from runtimeSpec.
2. Create work/result directories; convert repo/source addresses into local payload.json, preserving origin_url/origin_ref/commit_id and server payload.
3. Resolve all scriptRefs in order and write scripts/{name}; continue only after all succeed.
4. Pull/check image, create container with directories and identity labels, and start with the first script or image entrypoint.
5. Collect logs, wait for exit, and stop/kill on timeout.
6. Collect results and clean container/temporary directories according to the completion/retention rules.

Reject duplicate or unsafe Script names. References contain observed name/UID/resourceVersion. Cache only exact metadata matches; otherwise GET current Script. Validate matching name, empty namespace, UID/resourceVersion, UTF-8 body without NUL, and absolute-path shebang. Different current UID/version is allowed because references do not lock history; cache actual response metadata. Cache is memory-only and lost on restart; a successfully fetched execution copy is not refreshed mid-run.

Atomically install scripts as mode 0555 at /workspace/scripts/{name}. Nonempty scriptRefs replaces ENTRYPOINT with the first script and suppresses image CMD; runtimeSpec.command/args cannot coexist. Reject extra mounts shadowing /workspace or scripts. Empty arrays preserve existing image/runtimeSpec command handling. Fetch/backoff consumes the Job execution deadline; cancellation prevents startup. Check cancellation/ownership again before starting. Fetch/validation/interpreter/nonzero-exit errors fail execution without body logging or interpreter/image fallback.

API Server rejects privileged=true on Job creation/update. This admission rule is not runtime isolation or retroactive handling of old Jobs; see [validation](ebs-apiserver.md).

```yaml
runtime: ct
runtimeSpec:
  image: openeuler:22.03
  imagePullPolicy: IfNotPresent
  privileged: false
  networkMode: host
  workingDir: /workspace
  env:
    BUILD_ENV: production
  mounts:
    - name: work
      mountPath: /workspace
    - name: results
      mountPath: /results
```

| Host directory | Container directory | Purpose |
| --- | --- | --- |
| ${rootDir}/work/{project}/{jobName} | /workspace | payload.json, scripts/{name}, workspace |
| ${rootDir}/results/{project}/{jobName} | /results | Temporary build outputs; remote access uses Artifact Manager |

Container labels include ebs.io/project=Job namespace, ebs.io/job=Job name, and ebs.io/runner=Runner name. Recovery also checks persisted Job UID identity.

### 8.2 Status and Idempotency

| Container stage | Job status |
| --- | --- |
| Before creation / running | phase=Running, stage=Running |
| Exited and log EOF collected | phase=Running, stage=PostRun |
| Required logs/artifacts/Manifest finalized | phase=Succeeded, stage=PostRun |
| Nonzero exit | Attempt log finalization, then Failed; retain latest stage, PostRun if entered |
| Execution timeout | Stop container, attempt logs, then Failed; retain Running/PostRun stage |

PostRun includes log draining/finalization, artifacts, and JobUploadManifest. Keep phase=Running until required processing completes. Cleanup is idempotent by Job identity; repeated stop/remove never regresses status. Recovery of old containers follows the concrete no-reattach behavior in 8.7.

### 8.3 Real-time Log Upload

One stream=combined merges stdout/stderr in runtime-read order. Runtime does not access the network directly:

```text
container runtime logs
        |
        v
durable local spool -> chunk assembler -> one in-flight request -> artifact-manager
        |
        +-> final size / SHA-256
```

#### 8.3.1 Local State

Write ${rootDir}/logs/{project}/{jobName}/combined.log before generating chunks. It is bounded spill storage and restart input; unconfirmed bytes cannot exist only in memory. Every established chunk boundary appends and syncs a complete chunks.jsonl record:

```go
type LocalLogChunk struct {
    Sequence    int64  `json:"sequence"`
    StartOffset int64  `json:"startOffset"`
    Size        int64  `json:"size"`
    SHA256      string `json:"sha256"`
}
```

Sequences start at zero and offsets are contiguous. Sync body first, then append/sync index, upload, and update checkpoint after acknowledgment. Collection Write appends without per-write fsync/checkpoints; uploader syncs in batches without resyncing persisted ranges. Body-sync failure prevents indexing/sending that chunk. On restart truncate an incomplete index tail. Body beyond the final indexed offset is unchunked produced data; body shorter than index is corruption and cannot continue.

Atomically store upload.json in the same directory:

```go
type LogUploadCheckpoint struct {
    SchemaVersion   int       `json:"schemaVersion"`
    Project         string    `json:"project"`
    JobName         string    `json:"jobName"`
    Stream          string    `json:"stream"`
    NextSequence    int64     `json:"nextSequence"`
    ConfirmedOffset int64     `json:"confirmedOffset"`
    ProducedBytes   int64     `json:"producedBytes"`
    State           string    `json:"state"` // Open, Draining, Completed, Failed
    UpdatedAt       time.Time `json:"updatedAt"`
}
```

NextSequence is next to send; ConfirmedOffset is the contiguous remote boundary; ProducedBytes is locally synced bytes, excluding subsequent appends. Body sync/boundary updates share the Write lock; checkpoint reads that boundary, satisfying ConfirmedOffset <= ProducedBytes <= body length. Sync existing body before initial recovery checkpoint. Update through temp file/fsync/atomic rename. Advance NextSequence and ConfirmedOffset together only after acknowledgment. Unsynced/unuploaded tail may be lost on power failure; 500 ms aggregation is not a persistence guarantee during network blockage. Incremental hashing is allowed, but restart must recompute full SHA-256 from body, not depend on unrecoverable hash memory.

#### 8.3.2 Aggregation and Sending

- Default target/max uncompressed chunk is 256 KiB, flushed within 500 ms or immediately at EOF. Never send empty chunks.
- At most one unconfirmed request per stream. Retry identical sequence, bytes, and SHA-256 after failure/unknown result.
- X-Content-SHA256 covers original bytes; gzip changes transport only, not sequence/size/digest/checkpoint.
- Use bounded memory with spool rereads. At --log-spool-limit, pause runtime log reading and apply backpressure; never discard/skip/fabricate logs. Acknowledgments do not free body needed for finalization/recovery.
- Collection, upload, and container wait follow the Job context. Execution timeout cancels the container, but log reading has an independent drain deadline. Wait for runtime log EOF before closing chunk input; Wait returning alone must not cancel collection.

Use the [append headers](artifact-manager.md#621-append-a-log-chunk). A 200 acknowledges only acceptedSequence=request sequence, nextSequence=sequence+1, and committedBytes=chunk end offset. Mismatch is unknown and requires status query.

#### 8.3.3 Startup and Reconnection

Call /logs/status?stream=combined before starting/recovering:

1. Absent stream starts nextSequence=0, committedBytes=0.
2. Open uses server truth: verify spool contains committedBytes, move checkpoint backward/forward to that boundary, continue at its sequence.
3. Completed prohibits append; retain artifactID. If local execution is still running, stop the Job and report state conflict.
4. Failed stops uploading and follows delivery-failure handling; no artifact status field is added to Job.

Spool shorter than committedBytes, an unresolvable sequence offset, or deleted unconfirmed bytes makes recovery impossible. Preserve data, stop finalization, and fail rather than produce discontinuous logs. Keep chunks.jsonl through completion. Locate the exact nextSequence entry and verify prior end offsets equal committedBytes; never assume fixed chunk length because time-based flushes vary.

#### 8.3.4 Error Handling

Log status/chunks/completion, ordinary artifacts, and Manifest share retry classification:

- Network errors, premature EOF, 5xx, 429, explicit retryable=true, and 409 UploadInProgress use exponential backoff, honoring longer Retry-After. Token 429/5xx follows the same policy.
- Other 4xx, missing/unreadable files, invalid addresses/TLS, malformed JSON, and receipt mismatches stop retries. Not every 409/local error is transient.
- Cancellation/deadline ends the operation. PostRun shares one upload deadline; retries do not reset it. See 8.5 for retention.

| Response/error | Behavior |
| --- | --- |
| Network break/503 | Preserve chunk; retry identical sequence/body after backoff |
| 401 | One forced Token refresh and replay, then stop on repeated 401 |
| 403 | No refresh; identity/permission error |
| 429 | Retry even without explicit retryable=true |
| SequenceGap (409) | Read details.nextSequence, then query status and recover contiguous boundary |
| SequenceConflict (409) | Query status/index; unprovable digest consistency is unrecoverable |
| LogAlreadyFinalized (409) | Query status; Completed may be duplicate completion, others conflict |
| JobIdentityConflict (409) | No retry; local identity error |
| LogChunkMismatch (413/422) | Check size/digest; stop on implementation/body change, never skip sequence |
| 507 | Preserve spool, retry slowly, and pause reading at spool limit |

#### 8.3.5 Draining and Finalization

--log-drain-timeout (30 seconds default) limits only waiting for collection EOF after container exit, not remote upload/finalization. Sync body, persist execution result, close realtime upload worker/file handles, then enter PostRun.

Recover from spool/server progress, flush final nonempty chunk, confirm every sequence, calculate complete size/SHA-256, and call /logs/complete. Log status/backfill/completion, artifacts, signing, and Manifest share --artifact-upload-timeout (2 hours), without per-step resets. Keep Running/PostRun through transient backoff; the short collection timeout does not truncate it. Empty logs use lastSequence=-1, size=0, and SHA-256 of empty input.

Permanent failure/total deadline produces failed terminal state and retention; successful retry does not erase a business execution error. Shutdown cancellation preserves completion/spool for recovery; user abort cancels post-processing and follows 8.7 without waiting for finalization.

Use stable Idempotency-Key={jobName}-log-complete. On unknown completion query status first; Completed counts as success only when final size/SHA-256 matches local data, and duplicates return the same Artifact. Digest mismatch preserves spool/checkpoint; never restart sequence zero or delete remote active logs.

Every CT Job requires finalized logs/container.log in its Manifest. Failed business execution remains Failed even if logs finalize and yields a log-only Manifest. Successful execution without required log completion cannot become Succeeded before background log repair.

### 8.4 Ordinary Artifact Policy

- Scan/upload ordinary files only after zero container exit. Failure/timeout publishes no partial results; cancellation follows abort rules.
- Recursively scan ${rootDir}/results/{project}/{jobName}, including dotfiles; directories are not Artifacts.
- relativePath is the cleaned slash path relative to that root. Do not rename/move top-level directories based on extensions. Scripts choose paths such as /results/packages/.
- Every ordinary file is category=artifact, required=true; fileName is the last path segment.
- .rpm uses application/x-rpm; all others application/octet-stream. No body sniffing/host MIME database.
- Symlink, socket/device/FIFO, unreadable file, invalid UTF-8, failed normalization, or escape fails the entire phase; never silently skip and finalize.
- Defaults: 25 GiB/file, 100 GiB/Job, 10000 files, four uploads concurrently, no higher than server limits. Finish sorted validation before any new upload; reject excess first.
- Sort by normalized relativePath for stable retry/receipt/Manifest order.
- Required category=log logs/container.log belongs to the unique Manifest. Ordinary artifacts cannot collide with that path.
- Successful builds with no ordinary files still finalize a log-only Manifest.
- Generate completion from original receipts with pre-signing size/SHA-256. Final server-signed RPM digests may differ; this is not corruption and does not overwrite original receipts.
- For unknown Manifest completion, query the unique Project/Job Manifest. Only Completed with matching uploadDigest of the normalized original request confirms it; apply the same check to 200. A 404 does not cancel an in-flight request: retry the same request. Use shared [digest contract vectors](artifact-manager.md#43-jobuploadmanifest); Project/Job identity provides idempotency without a separate key.
- Signing stays Running/PostRun. ManifestInProgress, SigningBusy, and retryable signing failures respect Retry-After/backoff and the shared upload deadline. Never downgrade signing failure to a successful log-only Manifest.
- Required artifact/Manifest failure makes phase=Failed with message. Preserve successful Artifacts/receipts; do not submit an incomplete fallback Manifest.

### 8.5 Upload Receipts and Local Cleanup

Per file:

1. Stream local size/SHA-256, derive stable Idempotency-Key, upload.
2. Confirm only a successful nonempty Artifact ID, state=Completed, and matching category/relativePath/size/SHA-256. Request path establishes Project/Job ownership.
3. Atomically store the complete response under ${rootDir}/uploads/{project}/{jobName}/artifacts/{relativePath}.json using safe encoding/path digest, never unchecked concatenation.
4. Build Manifest from persisted receipts. After Manifest and final Job status confirmation, atomically mark successful cleanup with notBefore=now and delete immediately. Failed cleanup retains its marker for background retry; success has no retention delay.
5. Process valid markers by notBefore. Above 85% filesystem usage, reclaim unexpired failure markers oldest createdAt first until usage <=85% or candidates exhaust. Never reclaim unmarked active Jobs.

ENOSPC/EDQUOT while writing a cleanup marker, including directory creation, triggers oldest-failure reclamation one at a time and retries marker writing after each. If candidates exhaust and the current Job is confirmed terminal, delete its results/logs/uploads/work as last resort without a marker. Other errors do not trigger early reclamation or removal of unrelated unmarked Jobs.

All scan/expiry/pressure/out-of-space paths isolate bad markers and per-Job deletion errors, retain failures, process other candidates, and aggregate warnings. Stop pressure reclamation if filesystem usage cannot be read; later scans retry.

Ordinary keys are artifact-{sha256(normalizedRelativePath)}, scoped by Project/Job. Reuse the key for retries; changed path/metadata is a different request/conflict, not a blind replay. Persist Artifact ID, category, relativePath, size, SHA-256, state, CompletedAt, and key to validate/reconstruct Manifest. Responses do not include Project/JobName/RunnerName; request and local directory establish ownership.

Idempotent replay may return original Completed before consuming multipart body. Ignore send-pipe io.ErrClosedPipe only after validating that receipt; other file errors/invalid responses/mismatches are not success. Persist the receipt in the same order.

Never delete local files after errors/unknown outcomes. Retry per 8.3.4; UploadInProgress waits with the same key/metadata, while IdempotencyConflict is not blindly retried. On final upload failure, first confirm Job phase=Failed with reason, then mark failed cleanup. Default --artifact-failed-retention=24h starts at confirmed failure status, may shorten under >85% pressure, and never starts while status is unconfirmed or recovery remains possible. Reclamation abandons local retry ability; do not guess/delete remote Artifacts after unknown responses. Local cleanup failure only warns/retries and changes no Job/Artifact state.

| Local state | Recovery |
| --- | --- |
| Body, no receipt | Upload/confirm with stable key |
| Body and Completed receipt | Validate metadata, avoid reupload; clean after Manifest/final status |
| No body, Completed receipt | Build Manifest from receipt |
| Neither body nor receipt, incomplete Manifest | Unrecoverable; cannot become Succeeded |
| Manifest complete, receipts remain | Confirm final Job; clean success or restore failed marker |

combined.log/chunks.jsonl/upload.json are needed for append recovery and final digest, so keep them after individual acknowledgments. Persist a matching log-completion receipt first; then await Manifest/final status before cleanup with ordinary artifacts. Final failure uses retention, not immediate deletion.

Clean work/{project}/{jobName} after container exit, reading job-result.json, and successful PostRun status; also clean when recovering PostRun, independent of artifact retention. Successful uploads immediately remove results/logs/uploads. Confirmed failed uploads retain them for 24 hours by default and remove all together with the marker at expiry/pressure, not per file.

Abort and orphan cleanup:

- Wait for process/container, log collection/uploader, and PostRun upload to exit before removing active execution. Drain timeout cancels collection and waits; every executor exit stops uploader and closes spool.
- After cancellation exits, use an independent bounded GET. Aborted/404 immediately removes work/results/logs/uploads/executions and markers without writing a new marker, even on full disk. Shutdown/cancellation alone does not prove abort; retain recoverable data on nonterminal/read error.
- Scan once after container recovery and every 10 minutes thereafter across all five directory types, deduplicated by Project/Job, including jobs with no work directory.
- Under mutex ensure no active execution and reserve the name for cleanup. Same-name registration/repeated cleanup waits; GET/marker recovery/deletion happens outside the lock. Release reservation on every exit without blocking unrelated registration/cancellation.
- Aborted/404 cleans as above; Succeeded removes all directories even without markers. Failed cleans work, retains existing deadlines, or reconstructs createdAt=endTime and notBefore=endTime+retention. Scans/restarts never extend retention. Invalid endTime/corrupt markers retain other data and warn rather than guess.
- Cleanup warnings leave remaining data for later scans without changing terminal/remote state. Restrict deletion to normalized Job directories, never following symlinks or escaping rootDir.

### 8.6 Recovering Status after Execution

- After exit/collection stop and before log completion, atomically write ${rootDir}/executions/{project}/{jobName}/{jobUID}.json and fsync file/parent. Record version, UID, Runner, execution end, PostRun intent including script result/error, and whether logs still need completion. If this initial write fails, the executor logs the error separately from container and log collection errors.
- On return, the Agent immediately persists the original execution result. If the write fails, keep the execution registered and retry every 30 seconds until successful or cancelled. Do not rerun the script or seal logs while waiting. After persistence succeeds, use the original result to decide whether to upload ordinary artifacts.
- After artifact processing persist final Failed/Succeeded intent, endTime, and upload-failure marker before server write. Keep records until confirmation.
- On list/watch startup, GET UID/Runner/Running/deletion before reading the matching UID record. Existing records resume only logs/status/artifacts, never scripts/startTime. Final intent only retries status, not upload. Corruption/identity mismatch halts recovery with alert, never fallback reexecution.
- Confirm Running/PostRun before resuming spool under 8.3.5, not a separate 30-second remote-finalization deadline. Remote Completed requires matching complete local size/SHA-256. Persisted final intent only writes status.
- Conditional PostRun/final writes confirm complete intent by GET after lost responses. Transient retry backoff is 200 ms–30 seconds; reread identity/ownership/terminal state before each write. Stop on terminal/deletion/reassignment. 400/403/422 ends the cycle but retains records for the periodic scan in section 7.
- Remove completion records after terminal confirmation; retain failed-upload diagnostics under original retention. Periodic executions cleanup requires confirmed terminal/404 and no active work.
- Local durable storage is required. A crash window remains between process exit and persisted completion; strict exactly-once execution across runtime/filesystem is not promised. Old tasks without records cannot infer script result from finalized logs.

Test record-before-finalization, preservation of the execution result and upload policy after a failed write, version refresh after 502, lost-response confirmation, restart after 403, abort/UID/ownership/deletion changes, corrupt records, and completed-log digest match/mismatch.

### 8.7 Active Job Abort

Follow [API Server abort and first-terminal-write rules](ebs-apiserver.md#explicit-job-abort). Runner never calls /abort; it consumes persisted terminal state and stops/cleans.

#### Detection and Registration

- Runner-scoped List/Watch filters only status.runner, not Running; process Aborted events.
- Track active UID, namespace/name, execution/upload cancellation, completion signal, and observed terminal state under one mutex. Cancel/wait outside locks; never call API/runtime under lock.
- Register a cancellable entry before GET. Proceed only with same UID, assigned Runner, and Running. Persist observed terminal state locally and cancel; old Running events cannot overwrite it or start the UID again.
- Pre-start status uses GET resourceVersion. Confirm failed/unknown writes before execution. Check context before create/start; cancellation during start enters Stop/Kill cleanup.
- GET and real process start are not atomic. A brief start-then-stop after abort is possible; no promise that no instruction executes after API abort success.

#### Stopping and Status Writes

- Aborted cancels execution and ordinary/PostRun uploads. CT Stop waits grace then Kill; shell execution must terminate the whole process group.
- Stop/Kill/Wait use bounded independent contexts. Failed stopping warns and retains retryable execution/container records; do not release local occupancy before actual exit.
- Docker `Stop`, `Kill` and `Remove` treat a typed `NotFound` as success, so a missing container does not trigger repeated stop attempts. The same applies if the container disappears during label lookup for memory recovery before removal. Other errors still propagate. A missing container does not imply a successful build.
- Best-effort log drain uses --log-drain-timeout, then cancel/wait uploader. Start no new completion or ordinary scanning/upload. Accepted remote uploads cannot always be revoked; do not delete completed Manifests. RpmRepo excludes Aborted by Job phase, not Manifest alone; already frozen/published batches are not guaranteed rollback.
- PostRun/final writes use resourceVersion. After Conflict/Unknown GET, any terminal state stops all business status writes; never replace Aborted with Failed/Succeeded or alter endTime/message/artifact-related state. Later log cleanup touches only local/Artifact Manager state.
- Timeout remains execution failure; server Aborted governs user abort. Cancellation exceptions alone do not dictate Failed. Concurrent final write and /abort accept the first server-persisted terminal state.

#### Reconnection and Restart

- Reconnect with full List/version then Watch. Terminal list entries cancel local work. GET each locally active item absent from the full list: 404/different UID stops old execution; read errors retain/retry rather than infer deletion.
- At restart scan managed containers labeled with Runner, Project, Job name, and UID, and verify server identity. Stop/clean terminal or deleted tasks, without restoring execution/uploads or touching foreign containers. Current CT does not reattach old processes: remove owned old containers before List/Watch, prefer completion-record recovery, and only without a record use latest Running/PostRun to decide execution/upload. Unconfirmed cleanup fails startup.
- Offline Agent cannot observe abort immediately. Scheduler may release logical accounting at terminal state, but local occupancy/capacity admission must remain until real exit to avoid oversubscription.

#### Tests

Cover pre-execution/Running/startup/PostRun abort, cancellation before start confirmation, duplicate/stale events, reconnect, restart containers, process-group cleanup, Stop/Kill/drain deadlines, already-completed uploads, and terminal-write races. Verify all local data cleanup only after workers exit, upload-only orphan discovery, retention on GET/shutdown failures, ordinary-failure retention, same-name cleanup reservations, unrelated concurrency, and release of reservations on success/failure.

### 8.8 Build-stage File Signing Proxy

#### 8.8.1 Role and Scope

Runner provides a proxy and CT integration for Docker/containerd. Build environments use the signing client embedded in `brp-ebs-sign`. Real signing-environment acceptance remains outstanding. See [Artifact Manager signing](artifact-manager.md#7-build-time-file-signing). No new Project/Build/Job fields or shell/VM executor expansion.

```text
spec -> brp-ebs-sign -> Job-specific Unix socket
                   -> Runner injects Token and streams -> Artifact Manager -> Signatrust
```

| Participant | Responsibility |
| --- | --- |
| `brp-ebs-sign` | Read container file, multipart/hash, retry, verify response, deliver .sig |
| Runner | Pin identity/target, socket, Token, streaming, per-request size/deadline, cancellation |
| Artifact Manager | Verify ownership/community eligibility, sign, validate output, return synchronously |

Runner accepts no host-file-open instruction/path mapping, saves no bodies, hashes no file, replaces no build file, and creates no signing task/retry queue. multipart fileName remains metadata validated upstream, never a local path. Container caller permissions govern file access.

#### 8.8.2 Job Isolation and Container Entry

Each execution attempt gets a proxy bound to Project/name/UID and service.Routes.Pin destination. Clients cannot override identity, upstream URL, authorization, or other-Job routing. Endpoint refresh never changes this proxy's internal/external target.

Host ${rootDir}/signing/{random-directory}/ contains only `sign.sock`. Parent mode 0700, attempt directory 0755, socket 0666. Mount only this attempt directory read-only at /run/ebs-signing. Root/non-root users can connect but cannot replace the socket. Isolation depends on exclusive mount and private host parent, not secret socket names. Never mount parent/other Jobs.

The fixed socket path `/run/ebs-signing/sign.sock` is independent of the runuser environment. Reject mounts shadowing the socket directory; internal runtime assembly does not grant arbitrary host mounts. Overlong host socket paths fail, never truncate. Runtime requires same-path access to the directory.

Proxy is ready before startup and follows execution context. Ordinary builds need not call it; no signing-enabled/empty-file permission probes. No new Runner flag; server enablement remains deployment-owned. Close on PostRun. UID isolates local attempts while remote paths use name and fixed request UID; deletion/terminal/recreation cancels old execution per 8.7 without claiming to eliminate observation races.

#### 8.8.3 Local API and Streaming

Unix socket only, no host TCP. Only POST /sign; reject query/other paths/methods with 404/405. multipart metadata/file matches server: type, keyName, fileName, size, sha256 only, without Project/Job/UID/Token/URL. Runner checks Content-Type/total size without parsing full multipart or spooling body.

Construct /artifacts/v1/projects/{project}/jobs/{job}/signatures from binding, preserve valid configured proxy prefix, and use Artifact TLS. Never follow redirects or derive targets from submitted Host/forwarding/Location.

Forward only multipart Content-Type/necessary length; set Host/Bearer/correlation ID internally and strip submitted Authorization, Cookie, Forwarded, X-Forwarded-*, Range, conditional/idempotency headers. Use bounded streaming buffers and propagate cancellation, never whole-body generic proxy buffering.

Accept success only as upstream 200; preserve Content-Type, Content-Length, Content-Disposition, X-Content-SHA256, Cache-Control and stream. Client performs final verification. Read error bodies up to 64 KiB; retain valid APIError code/message/retryable and Retry-After, never cookies/auth/raw non-JSON pages. After sending success headers, broken streaming closes the connection without appended JSON or unsigned-input fallback.

Internal limits: 10-second header deadline; total request size 512 MiB + 64 KiB + 1 MiB. Runner has no signing concurrency/admission count/queue and does not emit local capacity 429 or occupy PostRun slots. Artifact Manager controls capacity (default concurrency 8); forward overload/retry hints. Abort/client cancellation ends streams without disk persistence. Each request consumes connections/descriptors/buffers; removing local caps does not bound aggregate resources. Monitor these resources; no fixed throughput/fairness promise.

Proxy absolute deadline is 11 minutes across Token acquisition/upload/headers/body, also bounded by Job context, with enforceable socket deadlines. Server deadline is 10 minutes; do not reuse a shorter ordinary-upload header timeout. Non-JSON errors return status and controlled text. Network failure → retryable 502 SigningProxyUnavailable; local deadline → retryable 504 SigningProxyTimeout. Invalid certificates/redirects are non-retryable. Oversize → non-retryable 413; ended execution → non-retryable 409 JobNotSignable or connection closure.

#### 8.8.4 Build Client and Retries

The updated `openEuler-rpm-config` helper and the temporary copy in the default build script both use the build image’s Python 3 standard library. For example, sign an uncompressed kernel module with

```sh
sh /usr/lib/rpm/brp-ebs-sign --module "$file"
```

Only the build script opens the local input path. Reject empty files, symlinks, special files, and excess size. Open a regular file, calculate size/SHA-256, use basename as metadata.fileName. Regenerate multipart from original input for every attempt; never resign returned/partial output. Lock the source against concurrent signing and recheck unchanged input before delivery. Changed/unreadable input or unwritable output fails.

Require 200, application/octet-stream, positive Content-Length <=512 MiB, and valid X-Content-SHA256. Stream to a random same-directory temporary file; ignore Content-Disposition for path choice. After full length/hash validation, preserve source mode/ownership and atomically replace <original>.sig. Failure to preserve metadata fails; clean temporary output and retain original. Do not automatically replace original. Callers consume `.sig` only after `brp-ebs-sign` succeeds for the current invocation.

Per-file total retry budget is 30 minutes; each client request at most 12 minutes, absolute deadlines not extended by progress. Job context may stop earlier. Backoff starts at one second, caps at 30 seconds with jitter, and waits at least Retry-After. Exceeding remaining budget fails; any error/cancellation exits nonzero, never silently skips signing.

| Case | Handling |
| --- | --- |
| Valid APIError retryable=false | Immediate failure, including 502 SigningFailed, InvalidSigningOutput, and signing-disabled 503 |
| retryable=true, 429, or 502/503/504 without valid APIError | Retry original file within budget; explicit false overrides HTTP status |
| Network break/truncation | Discard temp output, back off, resend original |
| Complete digest mismatch, invalid/missing success headers, input change, TLS error | Immediate failure preserving original |
| 403/404/409 or other permanent input errors | Fail without changing Job/instance/identity |
| Abort, execution timeout, SIGTERM/SIGINT | Close and clean temp output; no more retries |

Runner owns the Token provider; build clients hold no Token. On upstream 401, terminate the stream without retaining/replaying consumed input and call RefreshAfterUnauthorized. Successful refresh returns local 401 SigningTokenRefreshed, retryable=true, so the client resends the original file from the beginning. A client invocation accepts at most one such retransmission; second 401 fails. Temporary refresh failure → retryable 503 SigningTokenUnavailable; rejected credentials → non-retryable 401. 403 never refreshes. Neither side logs Token/Cookie/body/raw authentication errors.

Handle early rejection before upload finishes: stop sending and read the available 401/413 rather than waiting for remaining bytes. Incomplete responses follow disconnection handling. End both send/receive before retry; leave no background upload behind.

#### 8.8.5 Lifecycle and Implementation

CTExecutor.Execute mounts the socket directory read-only and waits for proxy readiness before starting the container; startup failure also closes it. Exit/abort/timeout/shutdown stops admission, cancels requests, waits for network/proxy goroutines, removes this socket directory, then releases local execution occupancy. Closing listener alone does not end existing connections; force deadlines/closure for blocked I/O. Failed cleanup retains the directory and never reuses it.

No signing recovery record is added. Restart first stops owned old containers per 8.7, then cleans leftover signing attempt directories without symlinks/foreign workspaces. Never share rootDir among Agents. Normal .sig/temp outputs follow workspace cleanup; that also handles client SIGKILL residue. No Runner body cache/artifact index.

pkg/signing owns the proxy; pkg/service supplies pinned target; Agent injects capability. pkg/executor owns lifecycle/mounts, pkg/container internal read-only mounts, pkg/gateway Token refresh. The `brp-ebs-sign` helper handles retries for signing requests. Lower layers never depend on Agent.

#### 8.8.6 Acceptance Boundaries

| Area | Checks |
| --- | --- |
| Isolation | Other sockets inaccessible; forged paths/query/Host/Token/URL cannot escape; UID change cancels; no host-file reads |
| Streaming/limits | Oversize, slow upload/download, requests above old admission counts still forwarded, upstream 429/Retry-After, cancellation/Job close, bounded per-request memory, no body disk writes |
| Authentication | Client retransmission after one refresh, second 401 fails, concurrent provider reuse, no 403 refresh/leaks |
| Integrity/retry | false overrides 5xx/429; truncation retries/digest mismatch fails; always original input; .sig only after complete success with metadata preserved |
| Containers/cleanup | Docker/containerd, root/non-root, read-only/shadowing checks, start/signing/connection/shutdown/restart failures leave no active streams or reused sockets |
| Integration | EFI/KO/IMA consumed before RPM packaging; RPM finalization signing remains separate; ordinary nonsigning builds unaffected |

Automated coverage includes local proxy, executor lifecycle, and both backends' mount settings. Real root/non-root runtime calls and EFI/KO/IMA usability still require deployment acceptance. See [Script signing](data-models~script.md#build-stage-file-signing). Update existing `Script/rpmbuild` resources and custom callers, then let jobs that depend on the standalone client finish before upgrading Runner. Custom build scripts must provide a `brp-ebs-sign` helper that supports the socket.

### 8.9 Build Container Memory Statistics

The CT executor collects a memory summary for each Job execution through the existing runtime connection. Docker uses Engine Stats, Inspect, and container OOM events available at exit. Event history can be truncated. Containerd uses `Task.Metrics()`. Both use the existing deployment templates and socket permissions.

| Metric | Docker | Containerd |
| --- | --- | --- |
| Peak memory | Use `memory_stats.max_usage` when available on cgroup v1. On v2, take the maximum of valid `memory_stats.usage` samples | Use `memory.usage.max` on v1 or `memory.max_usage` on v2 when available. Fall back to the maximum of valid samples |
| OOM kills | Leave the count absent. Set `oomObserved=true` on `OOMKilled=true` or a container OOM event | Use `memory_events.oom_kill` on v2 or `memory_oom_control.oom_kill` when positive on v1. A zero v1 value remains absent because the protocol cannot distinguish missing support |

The completion record and Job API carry the following summary under `status.resourceUsage.memory`.

- `peakBytes` is measured in bytes. `peakSource` is `kernel` or `sampled`. A sampled peak is an observed lower bound. A kernel peak covers the container lifetime through the last successful read.
- `oomKills` counts observed processes killed by an OOM killer in that execution's container. Omit the field when the count cannot be established and retain a confirmed zero. Use `oomObserved` for positive runtime evidence of OOM. Event counts, `failcnt`, and exit codes cannot establish the process count.
- `collectionStatus` is `complete`, `partial`, or `unavailable`. Complete requires a confirmed final snapshot with both a kernel peak and an OOM kill count. Mark available data as partial when the final snapshot is missing, the peak is sampled, or counter support is unknown. Record a reason when no metrics are available.

Start collection as soon as the container starts and sample every 2 seconds with a 3-second per-read timeout. Atomically checkpoint the latest summary at `${rootDir}/memory/{project}/{jobName}/{jobUID}.json`, recording the container ID and resetting the summary when a new container is created. After restart, recover checkpoints by managed container identity so a new container starts with its own counters.

On exit, failure, timeout, or cancellation, use a separate bounded context for the final read. Containerd takes and persists this snapshot in `observeExit` before task deletion. When the Docker API cannot read metrics after exit, use the last successful running snapshot. Short tasks may have no valid sample, and runtimes may release metrics before the final read. Recovery also saves the available summary before removing an orphaned container.

Persist the final summary atomically and sync the file and parent directory before removing the container. Retry write failures within a separate deadline. If writes still fail, retain the stopped container, available checkpoints, and diagnostics for recovery to finish saving and removing it. Normal completion reports the summary through the existing PostRun and final status writes, with the same UID, ownership, terminal status, and retry rules. Record collection errors separately from the build outcome. For aborted, terminal, and deleted Jobs, save the summary locally and preserve the existing server status protections.

For deployment acceptance, exercise success, failure, timeout, and cancellation on both runtimes, including short tasks, missing metrics, restart recovery, and write retries. Compare peaks and counts against raw cgroup metrics under a controlled memory load. Verify that a regular SIGKILL leaves the OOM count unchanged and that the runtime cleanup follows persistence.

<a id="build-uid"></a>

### 8.10 Independent Build UIDs for Concurrent Jobs

When build accounts in multiple containers map to the same real host UID, threads from other builds can count against that user's `RLIMIT_NPROC`. Runner assigns a numeric UID and the [default rpmbuild script](data-models~script.md#build-uid) uses it inside the container. Keep spec-defined limits such as ksh's `ulimit -u 1024`. Do not change the container entry user, PID limits, or scheduling. This is not a security boundary between containers and does not address host or cgroup process limits.

#### Range and propagation

- Operators reserve a `--build-uid-range` per Runner, for example `20000-29999` (decimal, inclusive). An empty value disables allocation. Otherwise require `1 ≤ start ≤ end ≤ 2147483647` and reject malformed ranges or ranges containing 65534 at startup. Size the pool for concurrent execution, uploads, and retained failures.
- Runners on the same node must have separate persistent root directories and disjoint host UID ranges that exclude existing accounts and other workloads. With user namespaces, verify that the entire range is mapped and the resulting host UIDs remain distinct. Runner neither creates host accounts nor coordinates across instances.
- Docker and containerd share one allocator. When enabled, reserve one UID for every newly executed container Job without inspecting script names or `use_root`. Runner overrides any image or Job value of the reserved environment variable `EBS_BUILD_UID` with the decimal UID, or explicitly with an empty string when disabled. No API fields or Job payload changes are required. Root builds and custom commands that ignore the variable do not benefit from separate UIDs.

#### Reservation, recovery, and release

1. **Reserve before creating the container.** Before initializing the workspace, check for an existing reservation by Job `metadata.uid` and select a free UID if needed. Persist `instanceID`, project, Job name, Job UID, build UID, and a unique allocation ID in `${rootDir}/build-uids/{uid}.json`. Atomically create the record without overwriting, restrict access to Runner, and sync both file and parent directory before container creation. Add `ebs.io/build-uid` to the existing ownership labels on the container. Never mount the reservation directory into it.
2. **Concurrency and exhaustion.** Duplicate events must not allocate twice or launch concurrent executions of one Job. Serialize allocation and release without holding the Agent's global lock while waiting. If full, wait up to 30 seconds for a release, subject to the remaining Job deadline and cancellation. On exhaustion, report `BuildUIDExhausted` through the existing execution failure path. Never borrow another Job's UID or fall back to a shared account or root.
3. **Reconcile on restart.** Before accepting new work, compare reservations with managed container labels and follow the existing stop and removal procedure for leftover containers. Retain reservations if creation, stop, or removal is uncertain. If damaged, missing, or conflicting records make occupied UIDs indeterminate, suspend allocation and alert. PostRun recovery requires no new allocation. Re-execution of the same Job reuses its reservation only after confirming removal of the old container and safe recreation of its workspace. A different Job UID with the same name must not inherit the reservation or directories.
4. **Release only after cleanup.** Apply one release check to completion, creation failure, abort, deletion, and restart recovery. Confirm that the container was never created or has been removed, execution, signing proxy, logging, and uploads have stopped, and Section 8.5 cleanup has removed the Job's `work`, `results`, `logs`, `uploads`, `executions`, and cleanup marker. Under the per-Job cleanup lock, recheck the Job UID and allocation ID, then delete the reservation last and sync its parent directory. A stale callback must never release a new reservation.
5. **Retry failed cleanup.** Entering PostRun, deleting only `work`, reporting terminal status, or marking data for retention does not release a UID. Keep it through failed upload retention. Early cleanup under disk pressure uses the same checks. Include reservation records in startup and 10-minute scans so a crash after directory removal cannot strand a UID. On deletion failure, keep the reservation, warn, and retry without changing Job status. Never reclaim by age alone.

#### Deployment and acceptance

Runner must be able to traverse and remove private directories created by build UIDs on bind mounts, including subdirectories with mode `0700`. Before deployment, test read, write, and cleanup permissions on the actual volume using a reserved UID. Do not rely on the script restoring ownership on exit or search for and delete host files by UID.

Runner and Script can be upgraded independently. The default script leaves the UID unspecified when `EBS_BUILD_UID` is unset or empty. Verify Runner, the active cluster Script, and the build images before enabling allocation. Before changing the range, disabling allocation, or rolling back, stop accepting Jobs, drain reservations, and check local directories. Do not remove records manually. Log the Job, build UID, and reasons for reservation or release failures.

On both runtimes, verify distinct real host UIDs for concurrent builds, duplicate events, environment overrides, exhaustion and cancellation, lost create responses, restart recovery, same-name Job recreation, delayed callbacks, and retries after directory cleanup fails. Compare thread counts and build outcomes for the same spec with shared and separate UIDs. Check artifacts for unintended inclusion of dynamic UIDs.

## 9. Failure Handling

| Scenario | Handling |
| --- | --- |
| Gateway unreachable/watch break | Section 7 list-watch recovery; heartbeat jittered backoff |
| Artifact Manager unavailable | Spool/retry within limits without blocking heartbeat/watch |
| Heartbeat timeout | Controller marks Offline; Scheduler stops selecting |
| Restart | Register/heartbeat and recover or explicitly fail from Job/container/spool/checkpoint/remote log state |
| Same-name registration | Resume only matching instanceID; otherwise fail |
| Lost instance ID | Restore file or admin deletes old object; no adoption |
| Script network/timeout/429/5xx | Retry within Job deadline, 1-second initial/30-second cap plus jitter and longer Retry-After; cancel promptly |
| Missing/forbidden/invalid Script | No container or fallback entrypoint/script |
| Duplicate/unsafe scriptRefs | Reject without overwrite/path escape |
| Execution failure | Drain/finalize available logs, then Failed with message |
| Timeout | Stop process, attempt logs, then Failed or server-confirmed Aborted |
| Unrecoverable local log | Preserve diagnostics, fail, never Succeeded |
| Logs finalized, status write failed | Retain receipt/spool, reread/versioned idempotent status; no duplicate log Artifact |
| Successful upload, cleanup failure | Warn/background retry without changing success |
| Unexpired failed cleanup | Retain results/logs/receipts by default; >85% disk may reclaim oldest markers |
| Expired marker, delete failure | Keep marker/retry without reupload/state change |
| Terminal status, missing marker | Reconstruct/clean per 8.5 without extending retention |
| Bad marker/one delete failure | Aggregate warnings and continue others |
| Status conflict | Reread UID/ownership/terminal/intent and recompute; never insert a new version into stale intent |

Repeated status, cleanup, or failure reporting must remain idempotent.

## 10. Deployment Configuration

| Flag | Default | Meaning |
| --- | --- | --- |
| `--gateway` | `https://ebs-gateway:8443` | Gateway address |
| `--service-access-mode` | `internal` | internal uses private service addresses; external uses public artifact addresses and replaces clone_url with origin_url |
| `--machine-credential-file` | None | Required JSON file containing MachineAccount client ID and secret |
| `--name` | hostname | Runner resource name |
| `--labels` | Empty | Comma-separated ebs.io/runner-capability.*=value, repeatable; first creation only, never overwrites existing capabilities during registration/heartbeat |
| `--taints` | Empty | Comma-separated key[=value]:effect, repeatable; initial creation only, preserve existing taints afterward |
| `--type` | `ct` | Runner type: ct / vm / hw (only CT executor currently wired) |
| `--root-dir` | `/var/lib/ebs-runner` | Root of workspace and results |
| `--build-uid-range` | Empty | [Build UID range](#build-uid); empty disables allocation |
| `--container-runtime` | `docker` | CT backend: docker or containerd |
| `--containerd-address` | `/run/containerd/containerd.sock` | containerd socket |
| `--containerd-namespace` | `eulermaker` | containerd object namespace |
| `--containerd-snapshotter` | `overlayfs` | Writable rootfs snapshotter |
| `--heartbeat-interval` | `30s` | Heartbeat interval |
| `--gateway-ca` | None | Gateway server CA |
| `--insecure-skip-verify` | `false` | Skip Gateway TLS verification, tests only |
| `--artifact-manager-ca` | None | Artifact Manager server CA |
| `--artifact-manager-insecure-skip-verify` | `false` | Skip Artifact Manager TLS verification, tests only |
| `--log-chunk-size` | `256KiB` | Target and maximum uncompressed log chunk, no larger than server limit |
| `--log-flush-interval` | `500ms` | Maximum aggregation delay below target size |
| `--log-spool-limit` | Deployment-specific | Complete per-Job spool cap, coordinated with server --max-log-size |
| `--log-drain-timeout` | `30s` | Container-exit log EOF wait, excluding remote upload/finalization |
| `--log-retry-max-backoff` | `30s` | Maximum realtime-log transient-error backoff |
| `--artifact-max-file-size` | `25GiB` | Maximum ordinary file size, no higher than server setting |
| `--artifact-max-job-size` | `100GiB` | Maximum ordinary artifact bytes per Job, no higher than server setting |
| `--artifact-max-files` | `10000` | Maximum ordinary files per Job |
| `--artifact-upload-concurrency` | `4` | Concurrent ordinary uploads per Job |
| `--artifact-upload-timeout` | `2h` | Shared PostRun deadline for log backfill/finalization, artifacts, server signing, and Manifest query/retries; failure on expiry; restarted PostRun starts a fresh deadline |
| `--artifact-retry-max-backoff` | `30s` | Maximum ordinary-artifact/Manifest transient backoff |
| `--artifact-failed-retention` | `24h` | Default retention after upload failure/timeout/unknown/finalization failure and confirmed failed terminal status; disk pressure may reclaim earlier |

Detect architecture at startup: GOARCH=amd64 → x86_64, arm64 → aarch64. Reject other architectures. Persist Runner.spec.arch and ebs.io/runner-arch with no CLI override.

```yaml
services:
  ebs-runner-ct-1:
    image: ebs-runner:latest
    command:
      - --gateway=https://ebs-gateway:8443
      - --machine-credential-file=/run/secrets/runner-machine-credential
      - --name=runner-ct-aarch64-01
      - --type=ct
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - runner-cache:/var/lib/ebs-runner
    secrets:
      - runner-machine-credential

secrets:
  runner-machine-credential:
    file: ./runner-machine-credential.json
```

## 11. Security Boundaries

- Long-lived MachineAccount credentials exchange Runner Tokens valid at most 24 hours. Use independent accounts per Runner/controlled site for audit/revocation, never a shared embedded secret.
- Persist runner-instance-id with root-dir, restricted to the runtime user. UUID may appear in diagnostics but is not secret/authentication; Token remains authoritative.
- Runtime sockets make CT a privileged execution environment; apply network isolation, read-only mounts, and workspace cleanup.
- Spool/checkpoints may contain sensitive output; restrict access and never log body/Bearer/secret in structured service logs.
- Receipts contain neither Tokens nor file contents. Clean success after Manifest/final status. Confirmed failures retain 24 hours by default, unknown recoverable outcomes remain. Abort/deletion uses 8.5 stop confirmation, not a cancellation-triggered retention timer.
- Production Runner→Artifact Manager requires TLS; HTTP Compose examples apply only to controlled test networks.

## 12. Test Design

### Validation Scope

Cover identity, execution, logs, artifacts, state, and cleanup, not only realtime logs. Multiple-source and signing requirements are in 7.1 and 8.8.6.

| Module | Scenarios |
| --- | --- |
| Identity | Atomic canonical UUID v4, reuse, matching/mismatched ID, POST 409 recovery, immutable ID, loss refusing adoption |
| Scripts | Empty/image entrypoint; ordered scripts and primary; duplicates/escape/shadowing/command conflicts |
| Script cache/errors | Exact metadata cache, refresh on change, differing response metadata, bad body, 404/401/403/429/5xx/timeout/cancel, no partial-set execution |
| Chunks | 256 KiB/500 ms/EOF, no empty chunks, original-byte hash, gzip |
| Ordering/confirmation | One in-flight request, validated 200, identical retry, confirmed-only checkpoint |
| Persistence | Body before index, truncated JSONL recovery, unchunked tail, short-body rejection |
| Reconnection | Open/Completed/Failed, server ahead/checkpoint behind, unknown outcomes/crash windows |
| Protocol errors | SequenceGap/SequenceConflict/LogAlreadyFinalized/JobIdentityConflict/LogChunkMismatch |
| Auth/backoff | One 401 refresh, no 403 refresh, 429 even without retryable, Retry-After, network/503, Token errors, local/invalid/cancel stop, heartbeat/watch independent |
| Backpressure | Slow server/full queues/spool without loss; canceled Job drain boundary |
| Finalization | Normal/empty/failed/timeout logs, duplicates/unknown completion/digest mismatch, same Artifact, PostRun transient recovery, total deadline/permanent/shutdown retention |
| Artifact scan | Empty/nested/dotfiles, sorted MIME/path rules, UTF-8/read/symlink/special-file rejection, size/count bounds |
| Upload | Multipart streaming/early Completed/invalid receipt, UploadInProgress same key, other conflict stop, bounded concurrency/stable key/whole-file retries/receipt reuse/partial recovery, no business-failure artifacts |
| Manifest | Required logs/files, log-only, order/idempotency/uploadDigest, original vs signed digest, signing waits/failures, unknown/conflicting completion |
| Cleanup | PostRun workspace, immediate success, failed markers/notBefore, terminal reconstruction/no deadline extension, missing endTime, 24h/>85% oldest reclamation, ENOSPC fallback, isolated errors, no timer before terminal confirmation |
| Status | Running during PostRun; required completion before Succeeded; delivery failure phase/message |
| Concurrency | Race detector across Token refresh, heartbeats, watch, and multi-Job uploads |

End-to-end testing starts Gateway, Artifact Manager, Runner, and a container producing stdout/stderr plus /results/packages files. Verify SSE logs, unique log/ordinary Artifacts, and a complete required Manifest. Without signing, downloaded bodies match local input; with signing, RPMs verify against target keys and final Manifest digests while original receipts still match local files. Only confirmed completion advances success; Job status gains no artifact-state/count fields.

### Validation Entry Points and Evidence Limits

| Area | Location | Focus |
| --- | --- | --- |
| Agent lifecycle | backend/runner/pkg/runner | Registration, ownership, abort, container/completion recovery, cleanup |
| Auth/endpoints | pkg/gateway, pkg/service | Shared refresh, writes, endpoint pinning, per-source conversion |
| Execution/runtime | pkg/executor, pkg/container | Script cache, mounts, exit results, backend differences |
| Logs/artifacts | pkg/artifact | Chunk confirmation, finalization, receipts, recovery/retention |
| Signing | pkg/signing | Socket isolation, streaming, credential refresh, cancellation and cleanup |

Unit tests, race checks, and real-runtime integration provide different evidence. Client/runtime substitutes do not prove production Docker/containerd, external signing, or disk-failure recovery. Documentation-only work does not claim these business tests ran.

### Build container resource limits

The CT executor applies the same CPU and memory rules to Docker and containerd. Scheduling uses requests. CPU requests determine relative CPU shares at 1024 per CPU, clamped to 2–262144. Without a CPU request the container receives the minimum shares. A memory request alone does not cap memory use.

A positive `limits.cpu` sets a CFS quota with a 100000 microsecond period and a minimum quota of 1000 microseconds. A positive `limits.memory` sets a byte limit. For example, `64Gi` means 64 GiB and `64` means 64 bytes. Host and parent cgroup constraints still apply when limits are omitted.

Runner sets `EBS_CPU_QUOTA_US` only when a quota applies. A quota does not change tool parallelism or the cpuset. Tools may still see all host CPUs.

Before upgrading, review `Config/build-resource`. Set explicit caps where needed and check architecture requests against inherited limits. The built-in configuration sets requests only, so concurrent builds can exhaust host memory. Stop new assignments, drain builds and uploads, and preserve rootDir and instance ID. Upgrade the API server and Runners before Controller Manager. Limits stored in existing Jobs remain effective. Running containers are not reconfigured.
