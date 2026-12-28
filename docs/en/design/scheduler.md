# Scheduler Design

[中文](../../zh/design/scheduler.md) | English

Scheduler assigns unbound Pending Jobs to eligible Runners. This document describes responsibilities, design decisions, data ownership, and operational boundaries before the [detailed contracts](#detailed-contracts-and-acceptance). Detailed requirements define implementation and acceptance criteria; known gaps are listed separately under [current implementation and limitations](#current-implementation-and-limitations).

## 1. Purpose, goals, and non-goals

Scheduler watches `ebs/v1` Jobs and Runners and assigns unbound Pending Jobs:

```text
scheduler -> ebs-apiserver -> etcd
```

All Job and Runner requests go through ebs-apiserver. Scheduler does not access etcd directly, execute Jobs, or maintain Runner-local execution state. `Job.status.runner` is the persistent binding authority.

Current scope and non-goals:

- Schedule individual Jobs independently; no PodGroup, Gang Scheduling, or Project Queue.
- No preemption, reclamation, or resource reservation.
- Only one active Scheduler per set of Jobs, either standalone or elected using a Kubernetes Lease.
- An event-driven queue; each popped Job gets an independent scheduling cycle.
- A fixed Allocate Action and static plugins; no runtime hot loading.

The Cache, Session, Action, Plugin, and Statement layers draw on Volcano Scheduler. Volcano's batch-oriented Queue, PodGroup, Gang, Preempt, Reclaim, and Backfill capabilities are outside the initial scope.

## 2. Design goals

| Goal | Description |
|------|-------------|
| Watch-driven scheduling | React to global Job and Runner changes |
| Cache snapshots | Run Filter and Score against a consistent read-only view per cycle |
| Policy separation | Actions orchestrate; plugins filter and score |
| Atomic assumption | Account for resources locally before Bind to prevent ordinary concurrent oversubscription; the BindUnknown recovery window remains an accepted limitation |
| Idempotent binding | Bind only unbound Pending Jobs, using resourceVersion for conflicts |
| Recovery | Watch reconnection, full relist, and exponential backoff |
| Observability | Queue, cycle, plugin, Bind, and assumption signals |

## Core flow

```mermaid
flowchart LR
    AP[ebs-apiserver] -->|List/Watch| C[Scheduler Cache]
    C -->|Job events| Q[Scheduling Queue]
    C -->|Runner/Job conditions improve| Q
    Q -->|Pop Job Key| W[Worker]
    W --> S[Session]
    C -->|Snapshot| S
    S --> A[Allocate Action]
    A --> F[Filter Plugins]
    A --> P[Score Plugins]
    A --> ST[Statement]
    ST -->|Commit: Assume + Bind| AP
    A -->|CycleResult| W
    W -->|Done / AddBackoff| Q
```

A normal cycle filters and scores a cache snapshot, then commits with Assume and a conditional Bind. Unknown outcomes enter confirmation instead of immediate rebinding. Local assumptions coordinate a single active instance; they do not provide a transaction across replicas. Section 8 defines the BindUnknown recovery limitation.

| Question | Reference |
|----------|-----------|
| Which Jobs and Runners are eligible? | [API interaction](#3-api-interaction), [resources](#5-resource-model), [plugins](#6-scheduling-plugins) |
| How are unknown writes and restarts handled? | [Assumed Cache](#8-assumed-cache-and-concurrency), [results](#9-scheduling-results-and-error-handling), [Watch and shutdown](#10-watch-resync-and-shutdown) |
| How do queues and internal interfaces cooperate? | Sections 4, 7, and 13 |
| How is Scheduler deployed and verified? | Sections 11–14; exclusions in sections 1 and 15 |

## Key design decisions

| Decision | Choice and rationale | Cost or limitation |
|----------|----------------------|--------------------|
| One active instance, local assumptions | Assume recalculates capacity under the cache lock to coordinate workers | No capacity transaction across replicas; resourceVersion is not leader election |
| Separate snapshot and commit | Filter/Score read a snapshot; commit checks UID, Runner Revision, and current capacity | A stale snapshot requires a new cycle, not binding with an old score |
| Events and backoff | Object updates activate the queue; temporary failures back off | ActivateAll currently wakes all backed-off Jobs; no Project fairness queue |
| Conditional writes and confirmation | Bind includes resourceVersion; unknown outcomes retain assumptions for Watch/GET confirmation | A late successful write after confirmation releases capacity can undercount usage |
| Status ownership by responsibility | Scheduler sets phase and runner only when binding | No execution, heartbeat timeout, abort, or deletion reconciliation |
| Static plugins | Fixed Allocate and Filter/Score; startup settings control concurrency and backoff | No hot loading; policy changes require a process upgrade |

## State and data ownership

| Data | Authority and writer | Scheduler boundary |
|------|----------------------|--------------------|
| Job.spec, priority, requests, constraints | Upstream creator; API Server validates business rules | Read-only; unparseable input does not cause a failed terminal status write |
| Job.status.runner / phase | API Server persistence; Scheduler conditional binding | Same UID, Pending, unbound only; preserve other status fields |
| Execution progress, startTime, result | Runner execution workflow | Binding time is not execution start time |
| Runner capability, capacity, heartbeat | Runner reports; Runner Controller detects loss | Consume API state; no host probing or heartbeat ownership |
| Lost-Job failure and deletion | Job Controller | Do not reassign bound Jobs |
| Running resource usage | Running Jobs observed in Cache | Update by Job Key and UID; duplicate events do not accumulate usage |
| assumed, Revision, Generation | Current Scheduler process | Concurrency and confirmation only; neither API writes nor cross-process persistence |
| activeQ / backoffQ / inFlight | Current Scheduler process | Rebuild from events; retries and queue positions do not survive restart |

The full Job Key separates Projects; UID separates same-name recreations; resourceVersion prevents overwriting concurrent changes. Runner Revision and assumed Generation constrain only local snapshots and assumptions. These identifiers are neither interchangeable nor authorization credentials.

## Operations, upgrades, and rollback

An independent client connects directly to API Server for Job/Runner List-Watch and Job status writes. See [configuration](#11-configuration) and the [Scheduler README](../../../backend/scheduler/README.md) for configuration, certificates, deployment, and builds.

- **Election:** standalone and Compose deployments do not require Kubernetes. With `--leader-elect`, all replicas must share the same Kubernetes cluster and the `scheduler` Lease in the Pod namespace, separate from Controller Manager. Each identity combines the hostname and a process UUID. The lease duration is 15s, renew deadline 10s, retry period 2s, and Kubernetes request timeout 5s.
- **Credentials:** election uses the in-cluster ServiceAccount. The [manifest](../../../deploy/kubernetes/scheduler.yaml) grants get/update on the named Lease and create on Leases in the namespace. Job and Runner requests keep using the separate EBS client. Invalid configuration stops startup; failed acquisition requests are retried without falling back to standalone mode.
- **Takeover:** a standby does not List/Watch EBS resources, schedule Jobs, or confirm assumptions. On acquisition it withdraws readiness and waits for both Job and Runner Informers and both handler registrations to synchronize before scheduling. In election mode, initial sync times out after two minutes and the process exits.
- **Operation:** Jobs remain Pending without eligible Runners. Diagnose queue depths, results, Runner conditions, and API errors; do not force binding by manually editing status.
- **Shutdown:** loss of leadership or a terminal scheduling client error causes an error exit and Kubernetes restart. SIGINT/SIGTERM stop the process normally. Cancellation does not release the Lease early; takeover includes lease expiry and cache synchronization.
- **Upgrade/rollback:** versions participating in the same election can roll. Before enabling or disabling election or changing the Lease cluster or namespace, scale the old deployment to zero and wait for every old Pod to exit.
- **Recovery:** initial List and event delivery rebuild Running usage and pending work. Local assumptions and backoff state are lost. Committed Binds are not rolled back; in-flight writes at shutdown still have an unknown-outcome window. A Lease cannot fence writes already sent by a former leader. UID and resourceVersion checks protect one Job, not aggregate capacity across different Jobs, so late writes can temporarily overcommit a Runner.
- **Certificate/configuration rotation:** update deployment configuration or mounted files and restart. CA hot reload is not implemented. Fine-grained API authorization remains separate work; certificate identity recognition does not establish verified permission isolation.

## Current implementation and limitations

Static plugin scheduling, snapshots, local Assume, conditional Bind, queue backoff, and expiration confirmation are implemented. The following gaps reflect current source. Detailed contracts retain target requirements and do not establish completed acceptance.

| Area | Current implementation and verification boundary |
|------|-------------------------------------------------|
| Startup checks | `pkg/scheduler/scheduler.go` waits for Informers and handlers, but does not perform section 4's separate cache-invariant check |
| Confirmation errors | `confirmOne` counts all GET errors as error and retains the record; section 8's NotFound cleanup and 401/403 confirmation stop/readiness withdrawal are not distinguished |
| Probes | `/healthz` does not check individual workers; `/readyz` does not continuously verify Watch freshness, Lease connectivity, or all authentication failures |
| Metrics | Basic cycle, queue, Bind, and confirmation counts exist; plugin duration, filter rejection, and overcommit metrics are fixed-zero placeholders. Unknown-release counts include all confirmation releases, not precisely the BindUnknown window |
| Configuration validation | Workers, batch size, QPS, Burst, and some timeouts are checked; positive `assume-retry-interval` is not yet enforced in parsing |
| Concurrency | Local usage protects ordinary single-instance concurrent Assume and Watch delays; late BindUnknown success, restarts, and multiple active instances do not have equivalent guarantees |
| Unsupported capabilities | Project quotas/fairness, Gang, preemption, reservation, and dynamic plugins |

## Detailed contracts and acceptance

The following API, collaboration, queue, and error contracts retain the Chinese document's section numbering. Interface examples describe responsibility boundaries; section 13 gives actual files. The implementation-gap table above governs claims about completion.

## 3. API interaction

### 3.1 List/Watch Job

Use the global Job API:

```text
GET /apis/ebs/v1/jobs
GET /apis/ebs/v1/jobs?watch=true&resourceVersion={resourceVersion}
```

The initial implementation filters locally without relying on field selectors:

```text
job.status.phase == "Pending" && job.status.runner == ""
```

The Job Key is always:

```text
{metadata.namespace}/{metadata.name}
```

Cache, queue, backoff, and assumed records must use the complete key and retain `metadata.uid` to distinguish deletion and same-name recreation.

### 3.2 List/Watch Runner

```text
GET /apis/ebs/v1/runners
GET /apis/ebs/v1/runners?watch=true&resourceVersion={resourceVersion}
```

Scheduler consumes `metadata.name`, `metadata.labels`, `spec.type`, `spec.arch`, `spec.unschedulable`, `spec.taints`, `status.phase`, and `status.allocatable`. The Runner cache key is `metadata.name`.

### 3.3 Bind Job

Jobs are Project-scoped. Obtain Project from `metadata.namespace` and bind through status:

```text
PUT /apis/ebs/v1/projects/{project}/jobs/{name}/status
```

During binding Scheduler owns `status.phase` and `status.runner`:

```yaml
status:
  phase: Running
  runner: runner-ct-aarch64-01
```

It neither owns nor changes `status.message`, and does not mark invalid or unschedulable Jobs Aborted. Section 5.2 defines defensive handling of invalid input.

Runner sets `startTime` when execution actually begins. DeepCopy the latest Job for every status update, change only owned fields, preserve all other status fields, and include current `metadata.resourceVersion`. Do not replace complete status with a partial object.

Binding requires unchanged Job UID, Pending phase, an empty runner, and no resourceVersion conflict.

The initial design accepts a race where Runner disappears or becomes unschedulable after Assume and before the status write. Scheduler does not GET Runner immediately before Bind, and API Server provides no transactional Runner-existence check for this update. Successful UpdateStatus is a successful Bind; later Runner changes do not roll it back. Offline Runners and recovery of bound Jobs belong to execution-state management. Apart from section 8's BindUnknown window, this choice preserves local concurrent capacity control, but does not guarantee Runner existence at Bind time.

### 3.4 Client interface contract

`pkg/client` encapsulates ebs-apiserver REST calls and exposes these minimal contracts to Cache and Statement:

```go
type JobInterface interface {
    List(ctx context.Context, opts metav1.ListOptions) (*ebsv1.JobList, error)
    Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error)
    Get(ctx context.Context, project, name string, opts metav1.GetOptions) (*ebsv1.Job, error)
    UpdateStatus(
        ctx context.Context,
        project, name string,
        job *ebsv1.Job,
        opts metav1.UpdateOptions,
    ) (*ebsv1.Job, error)
}

type RunnerInterface interface {
    List(ctx context.Context, opts metav1.ListOptions) (*ebsv1.RunnerList, error)
    Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error)
}

type Interface interface {
    Jobs() JobInterface
    Runners() RunnerInterface
}

type WriteOutcome string

const (
    WriteNotSent  WriteOutcome = "NotSent"
    WriteRejected WriteOutcome = "Rejected"
    WriteUnknown  WriteOutcome = "Unknown"
)

type WriteError struct {
    Outcome WriteOutcome
    Err     error
}

func (e *WriteError) Error() string
func (e *WriteError) Unwrap() error
```

`WriteError` applies only to failed writes. `Outcome` is a stable client/Statement contract:

- `WriteNotSent`: validation, serialization, DNS, TLS handshake, or connection establishment failed with proof that the request was not sent.
- `WriteRejected`: a complete HTTP/Kubernetes Status response establishes rejection; underlying `Err` preserves `APIStatus` for checks such as `apierrors.IsConflict`.
- `WriteUnknown`: the request may have been sent without a complete response establishing its outcome.

Successful UpdateStatus returns object and nil; failure returns nil and `*WriteError`. Use `errors.As` to inspect Outcome, not error strings or isolated EOF/timeout types. Anything not reliably provable as NotSent or Rejected is WriteUnknown.

| Method | HTTP request |
|--------|--------------|
| `Jobs().List` | `GET /apis/ebs/v1/jobs` |
| `Jobs().Watch` | `GET /apis/ebs/v1/jobs?watch=true` |
| `Jobs().Get(project, name)` | `GET /apis/ebs/v1/projects/{project}/jobs/{name}` |
| `Jobs().UpdateStatus(project, name, job)` | `PUT /apis/ebs/v1/projects/{project}/jobs/{name}/status` |
| `Runners().List` | `GET /apis/ebs/v1/runners` |
| `Runners().Watch` | `GET /apis/ebs/v1/runners?watch=true` |

Project and name must come from cached `metadata.namespace` and `metadata.name`, be nonempty, and use URL path escaping. Never derive them from payloads, labels, or flags. Reject List with `ListOptions.Watch=true`; Watch always sets it true.

Use `k8s.io/client-go/rest.RESTClient` and the `ebs-api/ebs/v1` Scheme for parameter encoding, JSON, and watch decoding. No generated ClientSet, Informer, or Lister is required initially. Register `ebsv1.AddToScheme` and metav1 types and use a stable User-Agent such as `eulermaker-scheduler/{version}`.

#### Informer adaptation

The cache integration requires `cache.ListerWatcher` adaptation for each type:

```go
type jobListerWatcher struct {
    client JobInterface
    ctx    context.Context
}

func (l *jobListerWatcher) List(opts metav1.ListOptions) (runtime.Object, error)
func (l *jobListerWatcher) Watch(opts metav1.ListOptions) (watch.Interface, error)

type runnerListerWatcher struct {
    client RunnerInterface
    ctx    context.Context
}

func (l *runnerListerWatcher) List(opts metav1.ListOptions) (runtime.Object, error)
func (l *runnerListerWatcher) Watch(opts metav1.ListOptions) (watch.Interface, error)
```

Derive request contexts from Scheduler's lifecycle and cancel active list/watch on shutdown. Informer owns reconnection and relist after resourceVersion expiration; do not add a separate reconnect loop inside REST client.

#### Request and response semantics

- Pass standard ListOptions unchanged, including resourceVersion, timeoutSeconds, allowWatchBookmarks, and selectors. Scheduler itself initially sets no Job field selector.
- Ordinary List/Get/UpdateStatus use `--request-timeout`. Watch uses `ListOptions.TimeoutSeconds` and lifecycle cancellation instead of that short timeout.
- Send a complete Job in UpdateStatus. Namespace/name must match method arguments, and UID/resourceVersion must be nonempty; reject invalid input before transmission.
- Return the latest persisted Job. Statement uses response UID, runner, phase, and resourceVersion to establish binding, never the request object alone.
- Preserve Kubernetes Status as `apierrors.APIStatus` for IsConflict, IsNotFound, IsUnauthorized, IsForbidden, IsTooManyRequests, and SuggestsClientDelay; do not reduce it to formatted text.
- Callers own response objects; informer-cache objects remain read-only. Do not cache or reuse mutable request/response objects.

#### Retry ownership

REST client transports requests without automatically replaying writes:

- Informer owns list/watch reconnection.
- Statement classifies Bind conflicts, 429, 5xx, and network errors; workers finalize queue entries according to section 9.
- Never retry UpdateStatus internally with an old resourceVersion.
- Only client-go connection handling that cannot produce a second application-level write is permitted.

Track whether transmission began throughout the transport lifecycle. Explicit Conflict, 429, other 4xx, or 5xx responses are definite failures. Validation, serialization, TLS, DNS, and connection failures before sending are also definite. Deadline exceeded, read timeout, EOF, unexpected EOF, connection reset, or ambiguous transport errors after sending are unknown outcomes, never ordinary errors for immediate replay.

Tests inject thread-safe fake clients through the same interfaces, supporting conflicts, NotFound, delayed/closed watches, and cancellation. Do not simulate these by directly reaching into concrete RESTClient.

## 4. Internal collaboration

### 4.1 Cache

Cache mirrors API objects using `client-go/tools/cache`:

- Separate Job and Runner ListWatch, SharedIndexInformer, and Indexer.
- Job keys are `{namespace}/{name}`; status.runner and status.phase indexes support Running usage accounting.
- Runners use the default name index.
- Informer objects are read-only; DeepCopy before modification.

Do not implement another Reflector, DeltaFIFO, or generic Indexer.

Active Scheduler startup (start Informers only after acquiring the Lease when election is enabled):

1. Create empty SchedulerCache and SchedulingQueue.
2. Register event handlers before starting Informers; retain both ResourceEventHandlerRegistration values.
3. Start both Informers. Initial List events incrementally populate SchedulerCache and enqueue unbound Pending Jobs.
4. Wait for both Informer HasSynced and both registration HasSynced checks. Registration sync means initial events reached the handler, not merely the Indexer.
5. Verify cache indexes and usage invariants; start the assumed confirmer and workers.
6. Report readiness.

An active Scheduler must never start workers or report ready before all four sync checks pass. Waiting honors lifecycle cancellation; cancellation/sync failure exits without using incomplete Cache. The separate invariant check remains an implementation gap noted above.

Do not rebuild from Indexer and replace SchedulerCache wholesale at startup, or add an independent Reconcile. Event handlers are the only input for Jobs, Runners, and Running usage. Initial List, Watch, relist, and resync use idempotent old/new deltas against stored state; never repeatedly accumulate callback objects or overwrite newer events with an older unlocked snapshot. Assumed state starts empty.

#### Cache data model

Scheduling cycles read Scheduler's own tables, not Informer Indexer directly. Event handlers populate those tables; snapshots and assumptions use them. Pure models live in `pkg/framework`; `pkg/cache` defines internal/assumed state and operation arguments and constructs `framework.Snapshot`. Some examples omit the framework prefix for brevity.

```go
type SchedulerCache struct {
    mu sync.RWMutex

    jobs            map[string]*JobState
    runners         map[string]*RunnerState
    runningUsage    map[string]framework.Resource
    runningJobCount map[string]int64
    assumedByJob    map[string]*AssumedJob
    assumedByRunner map[string]map[string]*AssumedJob
    nextAssumeGeneration uint64
}

type JobState struct {
    Job      *ebsv1.Job
    Requests framework.Resource
    Invalid  error
}

type RunnerState struct {
    Runner      *ebsv1.Runner
    Allocatable framework.Resource
    Invalid     error
    Revision    uint64
}

```

RunnerSnapshot/Snapshot appear in 4.2; Resource in 5.2. JobState and RunnerState parse resources on insertion instead of every cycle. DeepCopy on insertion and snapshot return; callers must never retain mutable pointers to internal objects.

RunnerState.Revision is process-local and never written to API. Increment it for scheduling-related changes to phase, spec, labels, allocatable, or the Runner's Running Job set. Heartbeat/address-only changes do not increment it. Assumed changes use atomic capacity checks rather than Revision increments.

#### Cache interface

Expose only synchronous operations:

```go
type Cache interface {
    Snapshot(jobKey string, uid types.UID) (*framework.Snapshot, error)
    Assume(request AssumeRequest) (generation uint64, err error)
    Forget(jobKey string, uid types.UID, generation uint64) bool
    GetAssumed(jobKey string, uid types.UID) (*AssumedJob, bool)
    ClaimExpiredAssumed(
        now time.Time,
        retryAfter time.Duration,
        limit int,
    ) []*AssumedJob
}

type AssumeRequest struct {
    JobKey                string
    JobUID                types.UID
    RunnerName            string
    RunnerUID             types.UID
    RunnerRevision        uint64
    Requests              framework.Resource
    JobResourceVersion    string
}
```

Snapshot checks Job Key/UID and copies the Job, all Runners, Running usage, and assumed usage under RLock. The result is a consistent read-only view at that instant. Informers need not share API resourceVersion, but all events already applied to SchedulerCache share one lock boundary.

Assume executes within one write-lock critical section:

1. Validate cached Job Key, UID, resourceVersion, phase, and runner. Version must equal JobResourceVersion; Job must remain Pending and unbound.
2. Require Runner existence and matching RunnerUID/RunnerRevision; otherwise return ErrStaleSnapshot for a new complete Filter/Score cycle.
3. Recompute available from current allocatable, Running usage, and all assumptions.
4. If capacity fits, allocate a new Generation and insert both assumedByJob/assumedByRunner indexes; otherwise return ErrStaleSnapshot.

An existing assumption for the same Job UID is idempotent only with identical Runner UID, Revision, requests, and Job resourceVersion; return its Generation. Any difference is ErrStaleSnapshot. Forget deletes only matching Job Key, UID, and Generation and returns true, preventing old cycles from deleting newer assumptions. Informer handlers use internal cleanup under the write lock based on observed state, rather than external Forget.

Commit need not rerun plugins on an old Session: relevant Runner/usage changes invalidate Revision, while new assumptions from other workers are covered by capacity recalculation.

#### Informer event updates

A Job handler atomically, under one Lock:

- Updates/deletes jobs by full key and UID.
- Subtracts old requests from the old Runner and adds new requests to the new Runner; only Running Jobs with nonempty runner count.
- Removes a matching assumption in the same critical section that adds Running usage when the same UID is observed bound to the assumed Runner, preventing double accounting or a gap.
- Clears old assumptions on deletion, UID change, or binding to another Runner.
- Increments affected Runner Revisions when Running Job sets change.

Runner handlers update/delete runners under one Lock and increment Revision only for relevant changes. Deletion retains existing assumptions for in-flight Bind/confirmation. Records retain Runner UID; never transfer reserved capacity to a same-name recreated Runner.

If deletion happens after Assume, a Statement already entering REST Bind may continue. The handler does not proactively Forget it. Definite failure releases through Statement; success/unknown outcome uses normal Watch/confirmation. New cycles no longer select a deleted Runner.

#### Locks and call order

One SchedulerCache.mu protects all state; no per-Runner or separate assumed lock. Critical sections permit only memory copies, comparisons, resource arithmetic, and map updates:

- No REST, plugins, log formatting, or metrics under Cache lock.
- No Queue calls under Cache lock. Handlers record queue actions, unlock, then execute them.
- Workers complete Queue operations before calling Cache; never hold both locks.
- Statement saves Assume Generation, unlocks, then GETs/updates. Definite failure calls Forget with that Generation; unknown outcomes retain assumptions.
- Confirmation copies records while locked, GETs unlocked, then rechecks key/UID/Generation before mutation.

All writes use idempotent old/new deltas, including resync. Lock order is Queue operation complete → Cache operation → unlock Cache → external calls, without reverse nested locking.

| Operation | Lock | Work inside lock |
|-----------|------|------------------|
| Snapshot, GetAssumed | RLock | Find and copy; no internal pointers returned |
| Job/Runner handler | Lock | Apply deltas; update state, usage, Revision, and indexes |
| Assume | Lock | Validate versions, recalculate capacity, allocate Generation, insert both indexes |
| Forget | Lock | Match UID/Generation and delete both indexes |
| ClaimExpiredAssumed | Lock | Claim expired records, advance NextCheckAt, return copies |
| Filter, Score, REST, Queue, metrics | No Cache lock | Operate on snapshots or external components |

### 4.2 Session

A Session is a read-only view of one Job's scheduling cycle, analogous to a Volcano scheduling session but limited to one Job:

```go
type RunnerSnapshot struct {
    Runner          *ebsv1.Runner
    Allocatable     Resource
    Available       Resource
    RunningJobCount int64
    AssumedJobCount int64
    Revision        uint64
    Invalid         error
}

type Snapshot struct {
    Job      *ebsv1.Job
    Requests Resource
    Runners  map[string]*RunnerSnapshot
    Invalid  error
}

type Session struct {
    Snapshot
    TolerationError error
    FilterPlugins   []FilterPlugin
    ScorePlugins    []ScorePlugin
}
```

The Session uses the cache snapshot directly, including parsed `Requests` and any parse error in `Invalid`. Validate Job tolerations once when creating the Session and store the result in `TolerationError`. Filter and Score use the same snapshot without rereading informer objects.

Do not retain objects after Session closure. Before Bind, reread Job and validate UID, phase, runner, and resourceVersion; Statement Commit atomically verifies Runner identity/version/capacity through Assume.

### 4.3 Action

Action orchestrates; plugins decide algorithms. Initially only the fixed Allocate Action exists:

```go
type Action interface {
    Name() string
    Execute(context.Context, *Session) *CycleResult
}

type QueueAction string

const (
    QueueDone       QueueAction = "Done"
    QueueAddBackoff QueueAction = "AddBackoff"
)

type CycleResult struct {
    Code              ResultCode
    JobKey            string
    JobUID            types.UID
    RunnerName        string
    Reason            string
    Err               error
    QueueAction       QueueAction
}
```

JobUID and QueueAction are required. QueueAction is only QueueDone or QueueAddBackoff; see section 9 for finalization.

Allocate proceeds as follows:

1. Check the cached resource parse error without parsing requests again. An error returns `UnschedulableError/QueueDone`.
2. Iterate over the Runner snapshot directly. Neither snapshot creation nor allocation sorts Runner names.
3. For each Runner, run Filter plugins in order and score it only if it passes.
4. Keep the highest-scoring Runner seen so far. On ties, keep the lexicographically smallest name so the result is independent of iteration order.
5. Create a Statement and attempt Commit.
6. Normalize and return CycleResult.

### 4.4 Plugin

Interfaces are statically registered; no configurable tiers or dynamic loading:

```go
type StatusCode string

const (
    Success       StatusCode = "Success"
    Unschedulable StatusCode = "Unschedulable"
    Error         StatusCode = "Error"
)

type Status struct {
    Code    StatusCode
    Plugin  string
    Reason  string
    Err     error
}

type FilterPlugin interface {
    Name() string
    Filter(context.Context, *Session, *RunnerSnapshot) *Status
}

type ScorePlugin interface {
    Name() string
    Score(context.Context, *Session, *RunnerSnapshot) (int64, *Status)
    Weight() int64
}
```

Unschedulable means this snapshot cannot satisfy requirements and may recover after Runner changes. Error means plugin/input-processing failure. Plugins never mutate Cache, Session, Job, or Runner.

### 4.5 Statement

`pkg/statement` manages local assumptions and Job status submission using Commit/Discard semantics inspired by Volcano. It only calls Cache Assume/Forget and Job GET/UpdateStatus, never SchedulingQueue. Constructor-injected cache.Cache and client.JobInterface avoid dependence on Scheduler, Action, Plugin, or Queue:

```go
type Request struct {
    JobKey             string
    JobUID             types.UID
    RunnerName         string
    RunnerUID          types.UID
    RunnerRevision     uint64
    Requests           framework.Resource
    JobResourceVersion string
}

type State string

const (
    StateNew       State = "New"
    StateAssumed   State = "Assumed"
    StateCommitted State = "Committed"
    StateUnknown   State = "Unknown"
    StateDiscarded State = "Discarded"
)

type Statement struct {
    cache            cache.Cache
    jobs             client.JobInterface
    request          Request
    assumeGeneration uint64
    state            State
    commitErr        error
}

func (s *Statement) Commit(ctx context.Context) error
func (s *Statement) Discard()

func New(
    schedulerCache cache.Cache,
    jobs client.JobInterface,
    request Request,
) (*Statement, error)
```

New validates dependencies and required Request fields, returning nil/error on failure or StateNew on success. Only the creating cycle goroutine uses a Statement serially; no internal mutex is needed.

| State | Assumed owner | Repeated Commit | Discard |
|-------|---------------|-----------------|---------|
| New | Not created | First Commit | Discarded without Forget |
| Assumed | Statement | No reentry; first Commit is progressing serially | At most one Forget, then Discarded |
| Committed | Job Watch/confirmer | Saved nil | Idempotent no-op; never Forget |
| Unknown | Job Watch/confirmer | Saved ErrBindOutcomeUnknown | Idempotent no-op; never Forget |
| Discarded | None | Saved error | Idempotent no-op |

Transitions are New → Assumed or Discarded, then Assumed → Committed, Unknown, or Discarded. The last three are terminal. commitErr preserves the terminal Commit or early-Discard result.

Commit order:

1. Only StateNew begins. Assume atomically checks Job, Runner UID/Revision, and capacity and inserts both indexes. Save Generation and enter Assumed; failure enters Discarded with ErrStaleSnapshot.
2. After unlocking the cache, GET the latest Job. Return `ErrJobNoLongerSchedulable` if the UID changed or the Job is no longer Pending or is already bound. If the same Job is still Pending and unbound but its `resourceVersion` differs from the snapshot, return `ErrConflictRetryable`, release the assumption and select again after backoff. Metadata-only changes refresh the cache without re-enqueuing the Job.
3. Update status using the returned Job only if its version also matches.
4. GET/validation failure or a definite write rejection invokes Forget with Generation and enters Discarded with the error. False from Forget means already cleaned/replaced; do not reclassify or clean again.
5. Unknown write outcome enters Unknown with ErrBindOutcomeUnknown without Forget. Watch/confirmation owns the assumption.
6. Validate successful response: non-nil object, matching UID, Running phase, target runner, nonempty resourceVersion. If valid, enter Committed with nil and retain assumption for Watch. Otherwise enter Unknown with a wrapped ErrBindOutcomeUnknown and reason `unexpected-success-response`.

An anomalous success response must not trigger Forget, cache insertion, replay, or a synthetic Running Job built from the request. Action returns BindUnknown/QueueDone; only authoritative Watch or confirmer GET results may confirm/clean the assumption.

For explicit UpdateStatus Conflict, first Forget, then GET again. Same UID, Pending, and unbound returns ErrConflictRetryable; deleted, changed UID, non-Pending, or bound returns ErrJobNoLongerSchedulable. Temporary second-GET errors map through Action to InternalError/QueueAddBackoff; 401/403 stops scheduling under section 9. Action does not call the Job client itself to decide.

Discard before first Commit saves ErrStatementDiscarded. In Assumed it calls Forget with UID/Generation at most once. `defer statement.Discard()` is safe because Committed/Unknown do not release assumptions. Queue finalization belongs solely to workers under section 9.

## 5. Resource model

### 5.1 Initial resource scope

Only cpu and memory participate in capacity filtering/scoring. Runner reports ephemeral-storage as live free space, unlike CPU/memory capacity baselines; exclude it until reporting and usage models are unified. Parse and compare all quantities with `k8s.io/apimachinery/pkg/api/resource.Quantity`, never floating point.

### 5.2 Resource

Resource is a shared value type in pkg/framework, used by Cache, Statement, and plugins without per-package aliases/conversion structures:

```go
type Resource struct {
    CPU    resource.Quantity
    Memory resource.Quantity
}
```

| Situation | Handling |
|-----------|----------|
| Job omits a resource | Request is zero |
| Invalid/negative Job request | Log/count invalid input; UnschedulableError/QueueDone without status write |
| Runner omits a requested resource | Insufficient capacity |
| Invalid/negative Runner allocatable | Filter Runner and record error metric |
| Running Job has invalid requests | Runner resource view is invalid; filter it for this cycle |
| Calculated available is negative | Clamp to zero and record overcommit metric |

Zero requests are valid. Zero allocatable supports only Jobs requesting none of that resource.

The API Server validates requests and tolerations. For invalid resource requests, Scheduler increments `scheduler_invalid_jobs_total{reason="invalid-job-resources"}` and waits for a scheduling-related update to requeue the same UID. Invalid Runner fields exclude only that Runner. Toleration errors follow the filtering rules in section 6.1.

### 5.3 Available resources

```text
available(runner) = runner.status.allocatable
                  - sum(requests of Running Jobs bound to runner)
                  - sum(requests of unconfirmed assumed Jobs on runner)
```

Transfer assumed usage into Running usage atomically through the Job handler rules in 4.1.

## 6. Scheduling plugins

### 6.1 Filter Plugin

Run in this order. Stop filtering a Runner on the first non-Success:

| Order | Plugin | Rule |
|-------|--------|------|
| 1 | PhaseFilter | Runner must be Online; Evicted is unschedulable |
| 2 | UnschedulableFilter | spec.unschedulable must be false |
| 3 | RuntimeFilter | Job spec.runtime equals Runner spec.type |
| 4 | NodeSelectorFilter | Iterate over Job selectors without sorting keys and reject on the first Runner label mismatch |
| 5 | TaintFilter | Job tolerations tolerate all hard taints |
| 6 | CapacityFilter | CPU/memory available satisfies requests |

Reserved scheduling labels are defined in [EulerMaker label conventions](labels.md). API Server defaults spec.runtime to ct. RuntimeFilter compares structured fields, not the ebs.io/runner-type label.

TaintFilter rules:

- NoSchedule and NoExecute are hard filters.
- PreferNoSchedule reduces Score instead of filtering.
- Support Kubernetes Equal and Exists semantics; empty operator means Equal.
- TaintFilter checks the session's validation result only for Runners that pass earlier filters. An invalid operator or effect returns a plugin error and leaves the Job Pending with backoff. If no Runner reaches TaintFilter, earlier filters still determine the outcome. TaintPreference scores only eligible Runners without revalidating tolerations.
- Empty effect matches all effects for the key; Exists ignores value, while Equal requires both key and value equality.

Gating pools reuse NodeSelectorFilter/TaintFilter without a dedicated purpose plugin. BuildInfo-generated gating Jobs match architecture and `ebs.io/pool=gating`, and tolerate `ebs.io/dedicated=gating:NoSchedule`; ordinary builds lack that toleration. No eligible Runner means ordinary Unschedulable waiting, not dropping pool constraints. See [label conventions 3.4](labels.md#34-gating-builds).

### 6.2 Score Plugin

Individual scores range from 0 to 100; higher is preferred.

#### LeastAllocated

```text
cpuScore = floor((availableCPU - requestedCPU) * 100 / allocatableCPU)
memoryScore = floor((availableMemory - requestedMemory) * 100 / allocatableMemory)
score = floor(sum(resourceScore for eligible resources) / number of eligible resources)
```

Clamp each resourceScore and the final score to [0, 100]. Include only declared resources with positive allocatable; score zero if none qualify. Weight is 60.

Preserve Quantity decimal precision: normalize remaining and allocatable to the same decimal scale, then use math/big.Int for nonnegative multiplication, division, and floor. Never use float64, AsApproximateFloat64, Value(), or MilliValue() for ratios, avoiding precision loss and remaining * 100 overflow. CapacityFilter ensures available capacity covers the request; if defensive calculation nevertheless finds negative remaining capacity, score zero and record an internal error metric.

#### BalancedJobs

```text
jobCount = runningJobCount + assumedJobCount
score = 100 / (1 + jobCount)
```

Weight is 40.

#### TaintPreference

Deduct 20 for each untolerated PreferNoSchedule taint, down to zero. Weight is 10.

#### Aggregation and selection

```text
finalScore = sum(pluginScore * pluginWeight) / sum(pluginWeight)
```

Use integer arithmetic and clamp to [0, 100]. Highest score wins; ascending metadata.name breaks ties deterministically.

## 7. Scheduling Queue

### 7.1 Data structures

```go
type QueuedJob struct {
    Key         string
    UID         types.UID
    Priority    int64
    Sequence    uint64
    Retries     int
    ReadyAt     time.Time
    Schedulable bool
}

type SchedulingQueue interface {
    Add(*ebsv1.Job)
    AddBackoff(*QueuedJob, error)
    ActivateAll()
    Delete(key string, uid types.UID)
    Pop() (*QueuedJob, bool)
    Done(*QueuedJob)
    ShutDown()
}
```

AddBackoff finalizes one Pop: under a single Queue lock, remove the matching Key/UID inFlight entry and choose activeQ, backoffQ, or completion based on dirty/activated state. Do not call Done afterward. Done and AddBackoff are mutually exclusive; every successful Pop must finish through exactly one. Both are idempotent no-ops for finalized entries or stale mismatched UIDs.

Internals:

- activeQ: max-heap by Priority, FIFO by Sequence within equal priority.
- backoffQ: min-heap by ReadyAt.
- inFlight: popped entries not yet finalized.
- dirty: `map[string]*QueuedJob` retaining the latest snapshot received while processing, not a Boolean flag.
- activated: `map[string]types.UID` for entries still inFlight during ActivateAll; UID prevents activation leaking to a recreated object.
- notifyCh: capacity-one, nonblocking wakeup channel for Pop to recheck state.
- shutdownCh: broadcast closed exactly once by ShutDown, waking all Pops.

Handlers derive Schedulable from Pending and empty status.runner. If the key is inFlight, Add leaves that entry untouched and replaces dirty with the latest UID, priority, and schedulability.

Priority comes directly from Job.spec.priority: omitted is Go zero, compared as int64 without offsets/conversion. Priority changes are scheduling-related; repair same-UID active entries in place, and apply the event-precedence rules below for backoff/inFlight.

Build.spec.priority defines build priority. API Server defaults omitted Build priority by Project type: community 5, personal 0, preserving explicit values. BuildInfo Controller copies it to Job; later Project-type changes do not alter it. Priority affects only dequeue order of dispatched, eligible Jobs; it neither changes build dependencies, bypasses constraints, nor preempts running tasks. Configuration currently uses Build API; no frontend entry exists.

Add runs under one Queue lock; at most one primary entry per key exists across activeQ, backoffQ, and inFlight:

| Current state | Latest Job | Add behavior |
|---------------|------------|--------------|
| Closed | Any | Idempotent no-op |
| Absent | Schedulable | New entry: Retries=0, zero ReadyAt, new Sequence, activeQ |
| Absent | Unschedulable | No entry |
| activeQ, same UID | Schedulable | Update priority/latest fields and repair heap; preserve Sequence/Retries, no duplicate |
| activeQ, same UID | Unschedulable | Remove |
| backoffQ, same UID | Schedulable | Latest event overrides backoff: remove, reset Retries/ReadyAt, new Sequence, activeQ |
| backoffQ, same UID | Unschedulable | Remove |
| inFlight, same UID | Any | Leave inFlight; replace dirty for Done/AddBackoff |
| Any, different UID | Schedulable | Clear old active/backoff/dirty/activated; if old UID is inFlight, save new object as dirty until completion; otherwise enqueue fresh with Retries=0 |
| Any, different UID | Unschedulable | Clear old active/backoff/dirty/activated; if old UID is inFlight, store dirty with new UID and Schedulable=false to prevent requeue |

Call Add only for new Jobs or scheduling-related changes. Resync and unrelated-field/resourceVersion-only updates must not cancel backoff; compare UID, priority, spec, phase, and runner. Adding/moving into activeQ wakes waiting workers.

Delete(key, uid) neither interrupts a worker nor cancels its context. Under one lock:

- Remove matching Key/UID entries from activeQ/backoffQ and clear corresponding dirty/activated state.
- For matching inFlight, retain it, clear activated, and store a same-key/UID dirty tombstone with Schedulable=false. Completion then cannot requeue it.
- UID mismatch is a no-op: late deletion of an old object cannot remove its replacement.

Cycles do not rely on Queue Delete for interruption. Snapshot, Assume, and pre-Bind GET verify key, UID, phase, runner, and resourceVersion. Deleted/recreated/ineligible Jobs stop Bind, Forget with Generation when needed, and return QueueDone. Worker finalization remains safe and idempotent even after Delete processed queue state.

Done removes inFlight and reads/deletes dirty and activated under the same lock. It means the cycle needs no result-driven retry: activated alone cannot requeue. Latest dirty state decides:

- No dirty, or dirty Schedulable=false: complete without requeue.
- Dirty Schedulable=true: use latest UID/priority and a new Sequence in activeQ. Same UID means an update during processing; different UID is a new object and discards old retries/state.

Thus a Bind-success cycle does not requeue an already Running/bound Job merely because an update arrived during processing.

AddBackoff also consumes dirty/activated atomically, prioritizing newer events over the old result:

- Neither dirty nor matching activated: increment Retries, calculate ReadyAt, enqueue in backoffQ.
- Same-UID schedulable dirty: ignore this failure's backoff, use latest priority, reset Retries/ReadyAt, allocate new Sequence, and enqueue activeQ.
- Unschedulable dirty: complete without requeue.
- Different-UID schedulable dirty: old result cannot affect the replacement; use its UID/priority with Retries=0 and new Sequence in activeQ.
- No dirty but matching activated: preserve existing Retries, skip new backoff, clear ReadyAt, assign new Sequence, and enqueue activeQ.

Every branch finalizes the Pop; never call Done afterward. A key has one logical entry across these states. UID changes mean a new object and require cleanup of old queued, backed-off, and assumed state.

### 7.2 Backoff

```text
duration = min(initial * 2^(retries-1), max)
```

Use section 11's initial/max settings with [0.8, 1.2] random jitter. No candidate, stale snapshot, Bind conflict, and transient API errors enter backoffQ. Cancellation/shutdown does not increase retries.

#### Advancing expired backoff entries

Pop is the only time-driven mover from backoffQ to activeQ; no separate backoff goroutine:

1. Lock Queue; return nil/false if closed.
2. Move all ReadyAt <= now entries into activeQ, clearing ReadyAt while preserving Retries and their backoff-entry Sequence.
3. If activeQ is nonempty, pop its highest-priority entry into inFlight, unlock, and return.
4. If both heaps are empty, unlock and wait on notifyCh/shutdownCh.
5. If only backoffQ is nonempty, capture its earliest ReadyAt, unlock, and wait on timer/notifyCh/shutdownCh. Stop/drain the timer on any wakeup and restart at step 1. Never move entries using a stale deadline retained outside the lock.

AddBackoff assigns a new Sequence when inserting into backoffQ. After locked mutations, operations that can change Pop's decision send a nonblocking notify:

- Add inserts active work.
- AddBackoff inserts the first backoff entry or an earlier deadline.
- ActivateAll moves entries to activeQ.
- Delete removes the earliest backoff entry.
- ShutDown marks closed under lock and uses sync.Once to close shutdownCh, broadcasting to all Pops rather than relying on capacity-one notifyCh.

Duplicate notifications may be dropped when one is already pending: Pop recalculates everything under lock. Never block on send/timer under Queue lock. One notification need wake only one worker; if it advances multiple entries and activeQ remains nonempty, notify again for another worker.

### 7.3 Events and activation

| Event | Queue action |
|-------|--------------|
| New Pending Job | Add |
| Pending spec/priority update | Add, update and activate immediately |
| Job leaves Pending | Delete |
| Job deletion | Delete and clear assumed records |
| New schedulable Runner | ActivateAll |
| Runner becomes schedulable | ActivateAll |
| Runner type/labels/taints/allocatable improve | ActivateAll |
| Running Job terminates and releases resources | ActivateAll |

Initially ActivateAll ensures correctness; precise indexes by failed Filter reason can follow.

ActivateAll semantics:

1. Under one lock, move all backoffQ entries immediately to activeQ.
2. Preserve Retries and clear ReadyAt, retaining failure history through repeated condition changes.
3. Assign new Sequence to every moved entry and wake waiting workers afterward.
4. Do not move/duplicate inFlight entries. Mark their Key/UID activated. Done consumes and ignores this mark; AddBackoff uses it to reenter activeQ under the rules above.

Repeated ActivateAll is idempotent: no duplicate active entries or duplicate inFlight activation marks for the same Key/UID.

## 8. Assumed Cache and concurrency

```go
type AssumedJob struct {
    JobKey             string
    JobUID             types.UID
    RunnerName         string
    RunnerUID          types.UID
    RunnerRevision     uint64
    Requests           framework.Resource
    JobResourceVersion string
    Generation         uint64
    AssumedAt          time.Time
    NextCheckAt        time.Time
}
```

Assumed state is part of SchedulerCache, protected by the same mutex, indexed by Job Key and Runner name. Read available, check capacity, allocate Generation, and insert both indexes within one write lock. Monotonically increasing nextAssumeGeneration prevents old confirmations deleting newer assumptions.

Initial Assume sets:

```text
AssumedAt   = now
NextCheckAt = now + assumeTimeout
```

Lifecycle:

1. Statement atomically assumes before Bind.
2. Definite failure/conflict immediately forgets with cycle Generation; unknown writes retain assumptions.
3. Watch confirms same UID, Runner, and Running phase, then forgets.
4. Deletion, UID change, or inconsistent binding forgets.
5. Process exit discards local state; Running Jobs rebuild usage after restart.

#### Claiming expired records

assumeTimeout controls initial expiration. Confirmer never accesses assumedByJob directly; call:

```go
ClaimExpiredAssumed(now, retryAfter, limit)
```

Under one SchedulerCache.mu write lock:

1. Select NextCheckAt <= now.
2. Claim at most limit; limit <= 0 returns empty. Startup validation must ensure assumeBatchSize > 0 and assumeRetryInterval > 0.
3. Set claimed NextCheckAt to now + retryAfter.
4. Return DeepCopy records, never internal pointers.

Advancing NextCheckAt is the claim marker; no separate checking flag is needed. Failed confirmation does not roll it back; retry at the next time.

#### Confirmation workers

The contract starts one assumed confirmer after Informers/registrations sync and before scheduling workers. One scanning goroutine calls ClaimExpiredAssumed at assumeScanInterval and submits a batch to bounded confirmation workers. Finish the entire batch before claiming another; even GETs exceeding assumeRetryInterval cannot cause duplicate concurrent confirmation. On shutdown stop claiming and await GET responses or cancellation. Section 11 controls intervals, batch size, and concurrency.

Never hold Cache/Queue locks during GET. Required result handling:

- Same Job Running on target Runner: retain assumption until the Job handler atomically takes over usage under 4.1.
- Pending and unbound: Forget with key/UID/Generation; Queue.Add only if Forget returns true.
- NotFound or different UID: Forget with Generation; no requeue.
- Bound elsewhere or otherwise non-Pending: Forget with Generation; no requeue.
- 401/403: retain, fail readiness, and stop claiming confirmations.
- 429, 5xx, network error, or deadline exceeded: retain until advanced NextCheckAt.
- Lifecycle cancellation: retain local assumption and exit; process termination discards it, and Running Jobs rebuild usage on restart.

Current error handling gaps are listed above. A GET showing target Running must not immediately Forget before informer usage catches up. Every post-GET mutation carries original Generation. If a handler deleted/replaced the record during GET, Forget returns false and the confirmer must not change Queue.

ErrBindOutcomeUnknown uses this same confirmation mechanism. Until confirmation/cleanup, do not start another Bind or replay UpdateStatus for that Job.

The initial design explicitly accepts a temporary undercount window: confirmation sees Pending and successfully Forgets, but the original UpdateStatus later succeeds at API Server. Until Running Watch arrives, the Job counts in neither assumed nor Running usage, potentially oversubscribing resources. This is outside the initial consistency guarantee. scheduler_bind_unknown_release_total has a basic counter but does not distinguish ordinary releases from this window. Diagnostic logging should use Job Key, Runner, Generation, and original resourceVersion, not Job UID. Never immediately replay UpdateStatus to address this. A future Bind API with a cycle idempotency key could remove the limitation.

## 9. Scheduling results and error handling

ResultCode and constants belong to pkg/framework alongside CycleResult/QueueAction:

```go
type ResultCode string

const (
    Scheduled          ResultCode = "Scheduled"
    BindUnknown        ResultCode = "BindUnknown"
    Unschedulable      ResultCode = "Unschedulable"
    UnschedulableError ResultCode = "UnschedulableError"
    Conflict           ResultCode = "Conflict"
    InternalError      ResultCode = "InternalError"
)
```

ErrStaleSnapshot, ErrBindOutcomeUnknown, ErrConflictRetryable, ErrJobNoLongerSchedulable, and ErrStatementDiscarded are stable errors recognizable through errors.Is. REST client classifies HTTP status, transmission, and response completeness; Action/workers never infer unknown outcomes from strings.

Action maps ErrConflictRetryable to Conflict/QueueAddBackoff, ErrJobNoLongerSchedulable to Conflict/QueueDone, and ErrBindOutcomeUnknown to BindUnknown/QueueDone. Other definite transient errors become InternalError/QueueAddBackoff; 401/403 and shutdown become InternalError/QueueDone. Workers need not understand error types.

The following Queue action must be carried in CycleResult.QueueAction. ResultCode alone must not override it:

| Scenario | ResultCode | Assumed handling | Status/API handling | Queue finalization | Retries |
|----------|------------|------------------|---------------------|--------------------|---------|
| Bind succeeds | Scheduled | Retain for Watch/confirmation | None | Done | Unchanged |
| Sent Bind has unknown outcome | BindUnknown | Retain/confirm under section 8 | No replay | Done | Unchanged |
| No eligible Runner | Unschedulable | None | Keep Pending | AddBackoff | +1; early ActivateAll preserves history |
| All Runner data invalid | Unschedulable | None | Keep Pending; metric | AddBackoff | +1 |
| Invalid Job resource request | UnschedulableError | None | Log/count; no status write | Done | Unchanged; await relevant same-UID update |
| ErrStaleSnapshot | Conflict | Forget if Generation exists | No Bind | AddBackoff | +1; no separate immediate-retry path |
| Pre-bind GET finds a new version of the same unbound Pending Job | Conflict | Forget | No status write or second GET | AddBackoff | +1 |
| UpdateStatus returns a version conflict | Conflict | Forget | GET latest and reevaluate | AddBackoff if same UID and Pending/unbound, otherwise Done | +1 only for AddBackoff |
| Explicit 429/5xx or network failure before sending | InternalError | Forget | No client replay | AddBackoff | +1 |
| No eligible Runner and a plugin error, including invalid tolerations | Unschedulable | None | Keep Pending with reason `runner-or-plugin-error` | AddBackoff | +1 |
| Transient internal error | InternalError | Forget if assumed | Record error | AddBackoff | +1 |
| API 401/403 | InternalError | Forget if assumed | Fail readiness; stop taking new entries | Done current inFlight | Unchanged; restart required for recovery |
| NotFound, changed UID, non-Pending, or bound Job | Conflict | Forget if assumed | Do not overwrite latest state | Done | Unchanged |
| Context canceled or Queue closed | InternalError | Forget if assumed | No new requests | Done | Unchanged |

After every successful Pop, finalize exactly once with the specified action. Statement completes necessary Forget/status/API work before Action returns; worker then finalizes. Any reevaluation GET happens inside Action/Statement before return: same UID/Pending/unbound means QueueAddBackoff, otherwise QueueDone. Worker does not perform that GET.

Validate results before finalization. Unknown QueueAction or empty Job UID is an internal contract error: release the inFlight entry with Done, withdraw readiness, and exit with an error. Never guess AddBackoff. Valid QueueDone calls only Done; valid QueueAddBackoff calls only AddBackoff.

<a id="operational-reference"></a>

## 10. Watch, resync, and shutdown

- Start Watch at the List resourceVersion.
- On expiration, relist and refresh informer cache with Replace semantics.
- Default informer resync is 60 seconds, retriggering event handling without another full-cache refresher.
- Support DeletedFinalStateUnknown tombstones for DELETED events.
- Use client-go watch/retry recovery for temporary API unavailability.

On leadership loss, shutdown, or a fatal scheduling error, withdraw readiness and close the queue to wake blocked Pops. Informers, workers, and the assumed confirmer share a cancellation signal and have up to 30 seconds to stop. HTTP shutdown has its own five-second deadline.

Check cancellation before Assume and before submitting UpdateStatus. Discard unsent decisions and release their assumptions. Classify writes already sent by their Bind outcomes; never roll back successful writes or replay unknown ones.

## 11. Configuration

| Flag | Default | Description |
|------|---------|-------------|
| `--apiserver` | Required | ebs-apiserver address |
| `--apiserver-ca` | Conditionally required | Server CA; may be omitted with insecure-skip-verify |
| `--apiserver-client-cert` / `--apiserver-client-key` | Conditionally required | Provide together when internal certificate authentication is enabled |
| `--insecure-skip-verify` | `false` | Explicit development-only bypass of server certificate validation |
| `--leader-elect` | `false` | Elect one active scheduler using a Kubernetes Lease in the Pod namespace |
| `--workers` | `4` | Scheduling workers |
| `--resync-period` | `60s` | Informer resync interval |
| `--backoff-initial` | `1s` | Initial backoff |
| `--backoff-max` | `300s` | Maximum backoff |
| `--assume-timeout` | `30s` | Initial Bind Watch confirmation timeout |
| `--assume-scan-interval` | `5s` | Expiration scan interval; no greater than assume-timeout |
| `--assume-retry-interval` | `5s` | Recheck interval after claiming/failing confirmation |
| `--assume-batch-size` | `100` | Maximum records per scan; positive |
| `--assume-workers` | `4` | Concurrent confirmation GET workers; positive |
| `--client-qps` | `20` | API client QPS |
| `--client-burst` | `40` | API client Burst |
| `--request-timeout` | `30s` | Non-Watch timeout |
| `--health-address` | `:8080` | Health/metrics listener |

Independent mTLS client certificates are supported; API Server can identify Scheduler by URI SAN. Restricting permissions to required Job/Runner/status operations remains unimplemented. Default development Compose does not enable client-certificate verification.

Server verification requires apiserver-ca unless insecure-skip-verify is explicitly enabled; otherwise startup fails. Bypassing verification emits a conspicuous warning and must remain false in production.

CA file changes are not watched. Update mounted files and restart Scheduler while preserving one active instance. Do not log certificates or sensitive TLS handshake information.

## 12. Observability

Current probes:

- `/healthz`: served by all replicas. Listener failure stops the process.
- `/readyz`: initially false. A standby becomes ready after observing another holder. An active or standalone Scheduler becomes ready after initial sync and withdraws readiness on leadership loss or shutdown. Readiness alone does not indicate active scheduling.
- `/metrics`: Prometheus metrics.

Metric contracts follow; [current limitations](#current-implementation-and-limitations) distinguish actual counters from placeholders. Fixed zero does not prove that rejection or overcommit never occurred.

- `scheduler_queue_depth{queue="active|backoff|inflight"}`
- `ebs_scheduler_leader`: 1 for the Lease holder or standalone process, 0 otherwise. Scrape per Pod and check `/readyz` to distinguish active scheduling from initialization.
- `scheduler_scheduling_attempts_total{result}`
- `scheduler_scheduling_duration_seconds`
- `scheduler_plugin_duration_seconds{plugin,extension_point}`
- `scheduler_filter_rejections_total{plugin,reason}`
- `scheduler_bind_total{result}`
- `scheduler_bind_unknown_release_total`
- `scheduler_assumed_jobs`
- `scheduler_assume_confirmation_total{result}`
- `scheduler_invalid_jobs_total{reason}`
- `scheduler_resource_overcommit_total{resource}`

Cycle logs include jobKey, runner, result, and reason, but not Job UID.

## 13. Go implementation structure

```text
backend/scheduler/
├── cmd/scheduler/main.go          # entry point, signals, and wiring
├── cmd/scheduler/leader.go        # Kubernetes Lease election
├── pkg/
│   ├── action/allocate/allocate.go # Allocate Action
│   ├── cache/cache.go             # internal state, snapshots, and assumptions
│   ├── client/client.go           # ebs-apiserver REST client
│   ├── framework/
│   │   ├── framework.go           # snapshots, Session, Plugin, and result types
│   │   └── resource.go            # CPU/memory arithmetic
│   ├── statement/statement.go     # Assume/Forget and Job status orchestration
│   ├── plugin/plugins.go          # static Filter and Score
│   ├── queue/queue.go             # activeQ, backoffQ, inFlight
│   ├── scheduler/
│   │   ├── scheduler.go           # Informer wiring, events, lifecycle, and workers
│   │   ├── health.go              # probes and metrics server
│   │   └── metrics.go             # current metric collection and output
│   └── options/options.go         # flag parsing, validation, and REST configuration
├── Dockerfile
├── go.mod
├── go.sum
└── README.md
```

Dependency direction:

```text
cmd -> scheduler -> action/framework
                -> cache/client
                -> queue
                -> statement
action -> framework/statement
statement -> cache/client/framework
plugin -> framework
cache -> framework/API types
framework -> API types
```

framework must not import other Scheduler packages. plugin and queue do not depend on concrete HTTP clients. Only client constructs RESTClient; statement depends on client.JobInterface. scheduler currently assembles Informers and calls client, while cache constructs framework snapshots. Section 3.4's ListerWatcher examples define adaptation contracts, not two independent adapters already implemented in client. Dependencies remain one-way: no framework → cache or cache/client → statement.

## 14. Testing and acceptance

These are verification scenarios and acceptance criteria, not evidence of completed deployment testing. Retain fault injection for BindUnknown, Watch reconnection, and shutdown write confirmation. Measure capacity and recovery time in the target environment.

### 14.1 Unit tests

- go list ./... loads all packages; framework imports only standard library, public API module, and Kubernetes base types, never other Scheduler packages.
- Every Filter's success, rejection, and invalid input; every Score's bounds, weights, and ties.
- Quantity CPU/memory parsing and subtraction; LeastAllocated decimal-scale/big.Int floors and final average without floating-point loss or overflow.
- activeQ priority, FIFO, deduplication, dirty handling, and shutdown; backoff growth, cap, jitter, and ActivateAll.
- Pop waits for earliest ReadyAt, advances expired batches, resets for earlier entries, and all waiting Pops wake on shutdown.
- Concurrent Pops neither lose nor duplicate expired entries; remaining active work wakes more workers.
- Atomic Assume, confirmation, timeout, UID changes; ClaimExpiredAssumed limits, nonpositive-limit empty results, advanced NextCheckAt, and DeepCopy.
- A batch finishes before another claim; no record is confirmed concurrently by two workers.
- During confirmation GET, handler deletion/replacement prevents old Generation from cleaning Queue/new records.
- GET of target Running does not release assumptions before informer Running usage catches up.
- Two workers assuming the same snapshot cannot oversubscribe; changed Runner UID/Revision yields ErrStaleSnapshot.
- Delayed Forget cannot delete a newer Generation; initial delivery/resync cannot double-count Running usage.
- Informer HasSynced without registration HasSynced does not start workers/report ready; handlers do not hold Cache and Queue locks together.
- Statement permits only valid New/Assumed/Committed/Unknown/Discarded transitions.
- Repeated Commit/Discard cannot repeat Assume, GET, UpdateStatus, or Forget; defer Discard preserves successful/unknown assumptions; definite failure/Discard forgets at most once.
- Every state obeys ownership rules; no Statement method Forgets after Committed/Unknown.
- Nil or invalid successful UpdateStatus responses (UID, phase, runner, version) enter Unknown with errors.Is-compatible ErrBindOutcomeUnknown and retain assumptions.
- Anomalous success never updates Cache or replays; Action returns BindUnknown/QueueDone for Watch/confirmer resolution.
- Change only a Job annotation after reservation. The first GET detects the version change without writing status. Once the informer refreshes the cache, backoff expiry alone triggers one bind using the new version.
- Explicit conflict triggers Statement's second GET: eligible same-UID Job → ErrConflictRetryable/QueueAddBackoff, otherwise ErrJobNoLongerSchedulable/QueueDone.
- REST write failures preserve APIStatus and classify NotSent/Rejected/Unknown, defaulting unprovable outcomes to Unknown.
- Action returns CycleResult; Action, Plugin, and Statement never call Queue. Each Pop gets exactly one worker finalization.
- Every result includes JobUID and valid QueueAction; worker performs no extra GET. Invalid action safely Dones inFlight and fails readiness.
- Priority maps directly from spec.priority and follows event precedence in active/backoff/inFlight states.
- Invalid resource requests return QueueDone. Invalid tolerations do not override earlier filter results. Neither case writes status; correcting the same UID permits rescheduling.
- Tombstone deletion handling.

Run tests in the `backend/scheduler` module. `cmd/scheduler/leader_test.go` covers takeover, initial sync, usage recovery, and failed renewal with a fake Lease client. `pkg/statement/statement_test.go` checks cancellation before binding. Verify RBAC, Watch interruptions, and late writes from former leaders separately in a real cluster.

Concurrency tests must pass:

```bash
go test -race ./...
```

### 14.2 Integration tests

- No scheduling before initial sync; same-name Jobs in different Projects remain distinct.
- Concurrent workers do not oversubscribe one Runner; Bind conflict preserves other status fields.
- Successful Bind with delayed Watch retains assumed accounting.
- Timed-out response after actual write success retains assumption without repeating UpdateStatus. If success arrives after confirmation release, record the undercount window and eventually correct usage through Running Watch.
- Timed-out Bind without server write is released/requeued by confirmation.
- Runner deletion between Assume and Bind may still allow success; later cycles exclude it and assumptions clean up normally.
- Deleted/recreated Job UID does not inherit assumptions.
- New Runner, increased capacity, or Running completion activates backed-off Jobs.
- Expired Watch resourceVersion relists and resumes; restart rebuilds Running usage.

### 14.3 Acceptance criteria

- Bind only to Runners matching runtime, selectors, taints, and capacity.
- No oversubscription during ordinary concurrent scheduling or simple Watch delay; section 8's late BindUnknown-success undercount remains accepted.
- Preserve status fields not owned by Scheduler.
- Jobs without candidates remain Pending and resume when conditions improve.
- Recover from API failures/restarts without manual assumed-state cleanup.
- Unit, integration, and race tests pass.

## 15. Future extensions

- Unified capacity model for ephemeral-storage and extended resources.
- Precise unschedulable activation indexes.
- Project Queue, quotas, and fair scheduling.
- Reservation, preemption, and reclamation.
- Configurable Actions, Plugins, and tiers.
- Cache, image, and ccache affinity.
