# Controller Manager Framework Design

[中文](../../zh/design/controller-manager.md) | English

## Responsibilities, goals, and non-goals

Controller Manager is implemented in Go, following Kubernetes controller organization. It creates shared dependencies, initializes Controllers, starts event sources and Workers, and coordinates health checks and graceful shutdown.

This document defines Manager and the shared Controller framework, not the state machines of Build, Snapshot, or other business objects. Each Controller decides which resources and changes to observe, how to reconcile them, and which state fields it owns.

### Framework principles

- Manager owns lifecycle management and does not directly invoke business reconciliation.
- Events trigger reconciliation; resource keys are the only queue data.
- Workers read current objects for each key instead of relying on old event payloads.
- All business side effects belong in `Sync`; event handlers must not write status or create/delete resources.
- `Sync` must be idempotent and tolerate repeated execution after duplicate events, restart, or timeout confirmation.
- Reuse client-go queue, cache, and concurrency conventions rather than reimplementing dirty/processing, backoff, and shutdown semantics.

### Goals

- Assemble shared dependencies for enabled Controllers, start Workers after initial source synchronization, and enforce one shutdown deadline.
- Support recovery through repeatable reconciliation, controlled backoff, and explicit write-outcome classification. One event or HTTP response does not guarantee business completion.
- Keep queues, sources, and lifecycle in the shared framework; resource Controllers own state machines, field ownership, and external-operation confirmation.

### Non-goals

- Perform Scheduler assignment or Runner build execution, or replace API Server business validation and atomic storage updates.
- Infer business terminal states centrally, clean up resources across ownership levels, or interpret external operation intent in Manager.
- Guarantee exactly-once events/side effects, cross-resource transactions, or mutual exclusion between multiple active instances.

### 1.1 API capability boundaries

Only `Job` and `Runner` currently support List/Watch in ebs-apiserver. All other resources, including Project, Snapshot, Build, BuildInfo, RpmRepo, Config, and Script, do not support Watch. The framework must not create Reflectors/SharedInformers or send `watch=true` for those resources.

| Source | Resources | Retrieval |
| --- | --- | --- |
| WatchSource | Job and Runner only | List/Watch, local cache, and lister |
| PollingSource | All other resources | Periodic List, snapshot comparison, and on-demand GET |

Consistency cannot depend on receiving an event once. Watch reconnection, relist, and repeated polling may enqueue the same key repeatedly.

## Core flows and design tradeoffs

![Controller Manager architecture](../../assets/controller-manager.png)

Manager creates shared clients and source factories, then constructs Controllers through explicit initializers. Each Controller has its own rate-limited queue and Workers. Sources pass changes to registered mappers, which only compute and enqueue reconciliation keys.

Shared `pkg/serviceconfig` supplies Git Server and Artifact Manager addresses from `Config/services` for each reconciliation round. Controllers share the provider without requiring a startup configuration read or mutating client addresses across concurrent reconciliations. See [service configuration consumption](data-models~config.md#45-controller-manager-consumption-and-updates) for timing, updates, and errors. References without an English edition link to Chinese documents.

### Reconciliation flow and responsibilities

1. A source discovers a change or completes a periodic scan and notifies resource keys; the queue coalesces duplicate notifications.
2. A Worker reads the current object; its business Controller decides whether to wait, write, or call an external service.
3. Confirmed writes continue with the server-returned object. Unknown outcomes require reading to confirm the original intent, not replaying an old decision.
4. Normal waiting uses RequeueAfter or a later scan; temporary failures use framework backoff. Restart recovery uses persisted resources.

Manager does not interpret business state machines, field ownership, or object stop/deletion protocols:

| Controller | Responsibility | Design |
| --- | --- | --- |
| Build | Direct-child orchestration and build terminal state | [Build](controller-manager~build-controller.md) |
| Snapshot | Pin primary and associated source inputs | [Snapshot](controller-manager~snapshot-controller.md) |
| BuildInfo | Dependency graph, Job dispatch, and result propagation | [BuildInfo](controller-manager~buildinfo-controller.md) |
| RpmRepo | Process repositories, publication, and repository cleanup | [RpmRepo](controller-manager~rpmrepo-controller.md) |
| Job | Lost-agent convergence, archival, and data cleanup | [Job](controller-manager~job-controller.md) |
| Runner | Heartbeat timeout confirmation and Offline transition | [Runner](controller-manager~runner-controller.md) |

BuildInfo spec parsing runs in the Controller Manager container without independent network, filesystem, or resource isolation. Parse only controlled, trusted repositories and macro definitions.

### Key choices and costs

| Choice | Reason | Cost and boundary |
| --- | --- | --- |
| Watch or Polling according to resource capability | Only Job/Runner support Watch; other changes still need discovery | Polling adds scan cost and discovery delay, not a uniform real-time event stream |
| Shared Source, separate queues and Workers | Reduce duplicate reads while isolating Controller progress | Shared cache is read-only; slow Controllers may still consume shared client/service capacity |
| Queue keys and read during reconciliation | Avoid updating from old events; tolerate coalescing/repetition | Failed reads require retries; conflicts require recomputation; cached reads are not strongly consistent |
| client-go queue and two-stage backoff | Reuse per-key serialization/shutdown and keep recovering temporary failures | Backoff/delayed work are process-local; restart loses delays and failure counts |
| One active instance | A Kubernetes Lease can elect one active process | Standby replicas rebuild caches on takeover, not share reconciliation work |

## State and data ownership

| State/data | Owner and purpose | Restart/recovery boundary |
| --- | --- | --- |
| Queue, dirty/processing, delayed entries, slow-backoff records | Each Controller's memory | Not persisted; sources rediscover objects without restoring queue order/retry counts |
| Watch cache, indexes, resourceVersion | Source's read-only local view | Rebuilt with List/Watch; not business checkpoints or database backups |
| Polling snapshot, last success time, sync state | Change detection and readiness | Rebuilt by complete scans; failed/incomplete pages cannot replace snapshots or imply deletion |
| Business spec/status, UID, resourceVersion | API Server persistence; Controllers access owned fields | Identity, concurrency, and recovery evidence; a new UID at the same name cannot inherit old intent |
| Checkpoints, ownerReferences, finalizers | Business resources, interpreted by the owning Controller | Stopping a process neither cancels issued work nor removes cleanup responsibility |
| External tasks, source, artifacts | Git Server, Artifact Manager, Runner, and other owners | Manager cannot roll back/back up these alone; query according to business protocols |
| Startup flags, certificates, service addresses | Deployment configuration and Config/services | Restore version-compatible configuration/credentials; queues/caches cannot reconstruct them |

The framework does not directly persist business resources. Controller-specific temporary caches and execution directories follow their own designs; local files are not automatically a recoverable source of truth. Business Controller designs remain authoritative for state machines and deletion.

## Consistency and failure recovery

### Duplicate events and concurrent writes

Events request reevaluation, not execution of a stored write command. One queue serializes each key, without mutual exclusion across Controllers/processes. Workers decide from current reads and never mutate cached objects in place. API Server uses UID, resourceVersion, and resource validation to accept writes. On Conflict, discard the old decision, reread, and recompute.

### Write outcomes and external side effects

The shared Client distinguishes only NotSent, Rejected, and Unknown. Controllers determine retry, business success, and operation intent. Confirm unknown outcomes before recreating children or repeating external calls. Normal waiting, temporary failures, and permanent errors have different queue completion rules. Permanent errors end only the current cycle, not all future processing. See [Workers](#4-workqueue-and-workers) and [Client write contracts](#5-api-client-and-write-outcomes).

### Restart, shutdown, and deletion

Initial synchronization rebuilds source views before Workers start. Recovery follows persisted resources and external state rather than replaying the old queue. Accepted deletion does not prove resource/file cleanup; the owning Controller advances finalizers. Missing targets, missing dependencies, and uncreated external operations require different recovery decisions.

Shutdown cancels lifecycle context, stops new work, and waits for active Workers. Local cancellation does not prove remote non-execution. After shutdown timeout, the next reconciliation must still confirm remote outcomes before clearing checkpoints/finalizers. See [lifecycle](#6-lifecycle).

## Security and operational boundaries

### Component identity and input trust

Controller Manager accesses API Server using its own client certificate, not end-user or Gateway identity. Production verifies server TLS; configure certificate/key together with restricted file access. Disabling verification is development-only. Component mTLS exists, but API Server authorization by Controller responsibility remains unimplemented; deployment must restrict internal network access.

Events and caches are notification/read views, not substitutes for identity, version, and response-type checks. API Server owns full business validation; Controllers retain read, response-type, deserialization, and business-success checks. Consume service addresses and business inputs under their contracts without inferring additional privileges from object contents.

Health/metrics endpoints serve internal probes and observation; deployment should restrict access. Never log full objects, payloads, authentication data, or keys. BuildInfo currently parses spec inside Manager's container; there is no per-invocation isolation.

### Readiness, shutdown, and observation

`/healthz` reflects process and registered HealthChecker state. `/readyz` requires an observed holder on standby or initialized, synchronized Sources on the active instance; it does not prove business convergence or external-service availability. WatchSource has no time-based staleness check after initial sync; PollingSource uses last successful scan time. They do not provide the same freshness guarantee.

An individual object error is not overall Controller failure. Disabling a Controller can leave the process ready while its state/deletion stops converging. See [lifecycle](#6-lifecycle) and [health/observability](#8-health-and-observability) for details. Align shutdown deadline with container termination grace and verify unknown-operation recovery. Default timeouts are not recovery SLAs.

### Upgrades and rollback

Election is off by default; run only one process in this mode. The Kubernetes manifest enables `--leader-elect=true`. All replicas must use the same namespace, lock and Controller selection. Before changing the Lease name or switching to or from standalone operation, scale the old Deployment to zero and wait for all Pods to exit. Only roll between versions that participate in the same election.

Before upgrading, check public API, checkpoints, finalizers, and Job payload/Script contracts. Before rollback, verify the old version can interpret persisted states and continue incomplete operations. Unreadable states or finalizers without handlers cannot be fixed by reverting the image alone. Process shutdown does not cancel remote tasks; restart must confirm persisted outcomes.

### Kubernetes Lease election

The whole process participates in one election. A separate client-go in-cluster client accesses the `coordination.k8s.io/v1` Lease `controller-manager` in the Pod namespace. The holder identity combines the Pod hostname with a fresh UUID per process. The ServiceAccount, Role and RoleBinding are also named `controller-manager`. They permit Lease creation within the namespace and restrict reads and updates to the named Lease. EBS requests continue to use mTLS. Missing credentials or namespace fail startup; neither election nor renewal errors enable standalone mode.

The lease lasts 15 seconds, with a 10-second renewal deadline and a 2-second retry period. Standbys serve probes and metrics and participate in election without starting Controllers, Sources, queues or history scans. On acquisition, clear standby readiness and rebuild caches. Recovery includes lease expiry, election and initial synchronization.

On leadership loss, client-go cancels the active context. Stop reconciliation and exit with an error so Kubernetes restarts the Pod. Do not re-enter the election in the same process. Keep `ReleaseOnCancel=false` even on normal shutdown to avoid explicitly handing over before Workers stop. Election cannot fence old requests or guarantee zero overlap during partitions. Retain resourceVersion checks, durable checkpoints, idempotency and confirmation of unknown outcomes. Multi-active reconciliation remains unsupported.

### Failure and capacity boundaries

| Scenario | Current behavior and investigation |
| --- | --- |
| Initial synchronization fails | Workers do not start; inspect Source errors/cache-sync timeout |
| API unavailable at runtime | Sources/Workers retry under their protocols; stale Polling affects readyz |
| External operation remains incomplete | Preserve checkpoints/finalizers; inspect the owning Controller and external service rather than forcibly releasing |
| Queue backlog | Check API limits, Worker count, per-round budgets, remote capacity; more Workers do not change per-key serialization |
| Controller disabled | Its state/deletion no longer converges; process readiness is not business readiness |

Measure throughput, memory, and recovery latency with realistic object counts/dependencies. No fixed SLA is claimed.

### Backup and recovery responsibilities

Queues, caches, and backoff records are not backup data. Resources/checkpoints belong to API Server data backups; source, artifacts, and operation records belong to their services. Preserve deployment parameters, certificates, and credentials under access control. Before restoring Manager, verify dependencies, data/protocol compatibility, and absence of another active instance.

After restoration, resynchronize and confirm incomplete operations using UID, checkpoints, and external state. Restoring an image/process alone does not ensure consistency between resources and external files. Coordinate service recovery points, missing external data, and unknown finalizers under business protocols; clearing queues or deleting finalizers is not proof of recovery.

## Detailed protocols and operational reference

The following sections retain their reference numbers and define Source, Worker, Client, lifecycle, and configuration contracts. The overview does not replace error branches or field constraints. Interface examples illustrate semantics; source code defines the complete implementation.

## 3. Event sources

### 3.1 Common constraints

```go
type Source interface {
    Name() string
    AddEventHandler(handler ResourceEventHandler) error
    Run(ctx context.Context) error
    HasSynced() bool
    Ready() bool
}

// CachedSource is the read-only cache view exposed by WatchSource.
// PollingSource does not implement this interface.
type CachedSource interface {
    Source
    GetByKey(key string) (obj runtime.Object, exists bool, err error)
    ByIndex(indexName, indexedValue string) ([]runtime.Object, error)
}

type ResourceEventHandler interface {
    OnAdd(obj runtime.Object)
    OnUpdate(oldObj, newObj runtime.Object)
    OnDelete(obj runtime.Object)
}

var ErrSourceStarted = errors.New("source already started")
var ErrWatchUnsupported = errors.New("resource does not support watch")
```

- Name is stable and unique for logs, metrics, and error identification.
- AddEventHandler subscribes a Handler; multiple subscribers may share a Source.
- Run starts and blocks on List/Watch or Polling until context cancellation or an unrecoverable error.
- HasSynced means the first complete synchronization succeeded, not permanent health thereafter.
- Ready reports current usability for Manager's readiness aggregation.
- Normal cancellation returns nil; unrecoverable initialization, protocol, or data errors return from Run.
- Sources recover temporary List/Watch/network errors internally with backoff. These do not directly terminate Run; unexpected underlying-loop termination while context remains active is unrecoverable.

Register every Handler before Run. Starting a Source freezes subscribers; later AddEventHandler and repeated Run return ErrSourceStarted. Registration/start must check and mutate started under the same lock. Initializer is the only business-handler registration phase.

Handlers may only validate/extract keys, compare lightweight enqueue-related fields, and enqueue one or more target keys. They must not write APIs, call external services, or perform expensive computation. Related-resource events may find affected primary keys through indexes or one List; business Controllers own mapping rules.

Source isolates subscriber panics: one Handler panic must not prevent delivery to others. Log handler/source/resource and stack, then continue dispatch. Later Watch relist or Polling resync retriggers events.

Handlers intentionally return no error, following informer notification semantics. Type errors, key extraction failures, and mapping failures are logged/counted and drop the current notification without blocking/terminating Source. Later relist/resync provides another trigger.

### 3.2 Source Factory and sharing

Identify Sources with Kubernetes `schema.GroupVersionResource`, not Go type names or URL strings.

```go
type WatchSourceFactory interface {
    ForResource(gvr schema.GroupVersionResource) (CachedSource, error)
    Sources() []Source
}

type PollingSourceFactory interface {
    ForResource(
        gvr schema.GroupVersionResource,
        period time.Duration,
        options metav1.ListOptions,
    ) (Source, error)
    Sources() []Source
}
```

- Repeated ForResource requests with the same GVR, labelSelector, and fieldSelector share one Source; different filters create separate Sources.
- Different group/version/resource never share a Source.
- WatchSourceFactory accepts only ebs/v1 jobs/runners; other GVRs return ErrWatchUnsupported.
- PollingSourceFactory constructs paginated List calls through the shared API Client.
- Only ListOptions.LabelSelector/FieldSelector configure PollingSource. Source manages page size/token; other caller List options do not configure it.
- Before startup, differing periods for one PollingSource merge to the shortest. Do not call ForResource after startup to change periods.
- Sources returns a stable deduplicated snapshot, called only by Manager after all initializers. The first call freezes Factory; subsequent ForResource returns ErrSourceStarted.
- Creation/reuse/period merging must be concurrency-safe; this version still runs initializers serially for deterministic registration.

Manager merges both factories' Sources, starts only those requested by enabled Controllers, and waits for all of them to HasSynced. No Controller-to-Source dependency graph or sources for disabled Controllers are required.

### 3.3 Job and Runner WatchSource

Use client-go Reflector/SharedIndexInformer semantics:

- HasSynced becomes true only after successful initial List and local cache replacement.
- Resume disconnected Watch from the latest resourceVersion; relist after version expiry.
- Add/Update/Delete may all enqueue keys; Delete must handle cache.DeletedFinalStateUnknown.
- Updates with identical resourceVersion may be skipped. Business Controllers decide whether to compare generation/spec/status further.
- Resync may enqueue duplicates without affecting correctness.

Multiple Controllers may subscribe, each using its own mapper/queue. Never mutate informer objects; DeepCopy when retaining or modifying them.

#### 3.3.1 Read-only cache interface

Controllers access WatchSource only through CachedSource, not concrete *source.WatchSource, SharedIndexInformer, Indexer, or Store. This keeps cache ownership, copying, and synchronization checks inside Source.

GetByKey follows cache.MetaNamespaceKeyFunc:

```text
namespace-scoped: {namespace}/{name}
cluster-scoped:   {name}
```

A hit returns DeepCopyObject(), true, nil. A miss returns nil, false, nil and is not an error. Before initial synchronization return ErrCacheNotSynced. Invalid keys/Indexer read failures return explicit wrappable errors. Returned objects never share mutable cache memory and may be safely modified.

ByIndex uses registered indexes. Unknown indexName returns an error, never a full scan fallback. No matches returns a non-nil empty slice and nil. Both slice and objects are fresh copies. Ordering is unspecified; callers sort if needed. Before initial sync return ErrCacheNotSynced.

```go
var ErrCacheNotSynced = errors.New("source cache has not synced")

func (s *WatchSource) GetByKey(key string) (runtime.Object, bool, error) {
    if !s.HasSynced() {
        return nil, false, ErrCacheNotSynced
    }
    obj, exists, err := s.informer.GetIndexer().GetByKey(key)
    if err != nil || !exists {
        return nil, exists, err
    }
    value, ok := obj.(runtime.Object)
    if !ok {
        return nil, false, fmt.Errorf("cached object %T is not runtime.Object", obj)
    }
    return value.DeepCopyObject(), true, nil
}

func (s *WatchSource) ByIndex(indexName, indexedValue string) ([]runtime.Object, error) {
    if !s.HasSynced() {
        return nil, ErrCacheNotSynced
    }
    values, err := s.informer.GetIndexer().ByIndex(indexName, indexedValue)
    if err != nil {
        return nil, err
    }
    result := make([]runtime.Object, 0, len(values))
    for _, obj := range values {
        value, ok := obj.(runtime.Object)
        if !ok {
            return nil, fmt.Errorf("cached object %T is not runtime.Object", obj)
        }
        result = append(result, value.DeepCopyObject())
    }
    return result, nil
}
```

This illustrates semantics; actual errors should include Source name, key, or index context. Reads hold only Indexer's own read lock and must not call APIs, Handlers, or business code while holding it.

WatchSource initially registers only cache.NamespaceIndex. Controllers needing reverse relationships maintain their own concurrency-safe indexes in event handlers, as Job Controller does. Runtime Indexer registration is not exposed, avoiding shared-name conflicts/startup races.

Run starts SharedIndexInformer and waits for cancellation. Reflector backoff/relist handles temporary failures; ordinary disconnects do not return errors from Run. After initial sync, Ready remains true: Reflector does not expose a reliable stale signal distinguishing a quiet healthy Watch from disconnected retries. Therefore no time threshold applies. Only unexpected informer-goroutine exit with active context returns an unrecoverable Source-named error.

### 3.4 PollingSource for non-Watch resources

Resources without Watch use a shared PollingSource, with independent Controller mappers. Paginated retrieval uses:

```go
type ListPage struct {
    Items           []runtime.Object
    Continue        string
    ResourceVersion string
}

type ListFunc func(
    ctx context.Context,
    gvr schema.GroupVersionResource,
    options metav1.ListOptions,
) (ListPage, error)
```

Factory constructs ListFunc from the shared Client. Every page preserves registered labelSelector/fieldSelector and follows returned continue until empty. Default configurable limit is 500. Build/BuildInfo/RpmRepo/Snapshot polling uses includeFields=metadata for mapping only; Worker GET still reads complete objects. Historical Job summary projection follows the Client contract; other resources omit includeFields. Use meta.Accessor for metadata; unreadable name/namespace/UID/resourceVersion fails the whole scan.

Each round lists all pages, compares UID identity and resourceVersion changes with the last successful snapshot, emits Add/Update/Delete, atomically replaces the read-only snapshot, records success time, and waits for the next round.

- First complete List sets HasSynced; an empty list counts as success.
- Any page failure fails the round without replacing the snapshot or emitting Delete.
- Same-name UID replacement emits old Delete plus new Add.
- DeepCopy snapshot objects; subscribers cannot mutate them.
- Successful scans may resync all objects, enabled by default, to repair missed events/side effects.
- List failures use independent exponential backoff; success restores the normal period.
- Cancellation stops waiting/further scans; already issued HTTP requests carry that context.
- Polling notifications are not Watch events and provide no strong real-time guarantee.

Temporary List failures retry continuously. Exceeding stale threshold makes readiness false; a successful complete scan restores it. Temporary failures do not terminate Run or replace snapshots. Fixed configuration errors, undecodable protocol responses, or unexpected loop exit with active context are unrecoverable.

Default period is 10 seconds, configurable by resource/Controller. Shared identical resource/filter requests use the shortest subscriber period. Scans never overlap; waiting begins after the previous scan completes. Entering filters emits Add, changing while matching emits Update, and leaving emits Delete.

Workers use API Get for current non-Watch objects. Polling snapshots support change detection, indexes, and mapping, not write concurrency preconditions. Only where the API lacks a corresponding Get may business Controllers read snapshots, documenting the eventual-consistency limitation.

## 4. WorkQueue and Workers

Each Controller owns a client-go rate-limited queue. The repository pins client-go v0.28.4, so this version uses the non-generic interface:

```go
workqueue.RateLimitingInterface
```

BaseController.Enqueue accepts only strings. Workers assert string items, logging a framework error and calling Forget for other types. A future client-go upgrade supporting typed queues can replace this with workqueue.TypedRateLimitingInterface[string] without changing queue semantics.

Queue stable keys only: `{namespace}/{name}` for Project-scoped resources, `{name}` for cluster-scoped resources. Failed key generation logs and drops the event. client-go dirty/processing ensures that multiple Workers in one queue never process a key concurrently. Add during processing schedules it once again after processing completes.

### 4.1 Standard Worker loop

Workers Get keys and call Done exactly once on every exit path; cancellation stops requeueing. See [BaseController](../../../backend/controller-manager/pkg/controller/controller.go) and appendix A for result validity. Completion rules:

- Success with zero result: Forget.
- Requeue=true: Forget, then Add for a new reconciliation without old backoff.
- RequeueAfter>0: Forget, then AddAfter; delayed waiting is not a failed retry.
- Confirmed deleted object with no cleanup remaining: success.
- API Conflict requiring immediate refresh: return ReconcileResult{Requeue: true}, nil. Persistent contention may instead return an error for AddRateLimited.
- Temporary network/dependency-read failure: error and AddRateLimited. Confirmed normal not-ready state uses delayed requeue or the next event, not an error.
- Permanently invalid input: write condition/event, return permanent error, and Forget.
- Fast retry limit reached: clear fast RateLimiter count, enter slow exponential backoff, and keep requeueing through AddAfter; never silently discard the key.
- Every result still requires exactly one Done.

Forget precedes Add/AddAfter to clear accumulated rate-limit failures. Event-handler Add during processing is preserved by dirty/processing. A delayed entry may later cause one extra idempotent reconciliation; correctness cannot depend on cancelling old AddAfter entries.

The fast phase combines client-go exponential backoff and overall rate limiting, starting at 5 ms with 15 consecutive retries by default. At the limit, the framework enters a slow phase starting at 30 seconds, doubling up to 15 minutes with random jitter in [0.8, 1.2]. Each temporary failure in the slow phase computes the next slow delay without another fast phase, avoiding repeated request bursts during persistent failures.

Slow-state rules:

- Success, valid Requeue/RequeueAfter, permanent error, invalid Result, or confirmed object absence clears both fast and slow state.
- RetryAfter takes precedence over local backoff. It selects this delay without incrementing slow failures or clearing existing slow state.
- Ordinary event Enqueue immediately wakes a slow-waiting key without clearing its failure history. Success clears it; another temporary failure stays in the slow phase.
- Cancellation prevents new entries; Controller exit releases instance-local slow state.
- Completion paths promptly delete slow records, preventing unbounded growth from deleted/successful objects.

Inject jitter and clock for deterministic delay tests. Slow counters/phase markers must be concurrency-safe across different keys; workqueue still serializes each key. Slow backoff supports eventual convergence but does not replace Watch/Polling resync.

### 4.2 Error classification

Permanent errors remain detectable through wrapping with errors.Is/errors.As:

```go
type PermanentError interface {
    error
    Permanent() bool
}

func NewPermanentError(err error) error
func IsPermanent(err error) bool
```

A permanent error ends this reconciliation and clears queue backoff, without permanently blocking the key. New Watch events/Polling resync may enqueue it again.

RetryAfter(err) uses errors.As to find *WriteError. It returns the duration only for WriteRejected with status 429 or 503 and positive RetryAfter; otherwise zero. BaseController records one reconcile error and executes Forget + AddAfter without stacking local rate limiting. PermanentError takes precedence over RetryAfter.

The framework does not write permanent-error conditions. Business Sync first performs any required idempotent status/Event write, then returns the permanent error. A failed write must return a retryable error. Context cancellation is not a retry; a stopping Controller ends the current Worker.

### 4.3 Current state and concurrent writes

- Watch Workers read the latest cached object through a lister; non-Watch Workers use API Get.
- Status updates require resourceVersion.
- Conflict requires rereading/recomputing, not blind replay of an old patch.
- Deterministic child creation returning AlreadyExists requires reading and confirming owner/UID and other idempotency identifiers.
- A sent write with a timed-out response requires Get/List confirmation before repeating external side effects.

## 5. API Client and write outcomes

The shared Client provides Source List/Watch plus business Get, ordinary/status updates, and conditional deletion:

```go
type DeletePreconditions struct {
    UID             types.UID
    ResourceVersion string
}
```

See [API Server client](../../../backend/controller-manager/pkg/clients/apiserver/client.go) for complete signatures. It supports paginated List, projected GET, Watch parsing, Create/Update/UpdateStatus, subresource POST, and conditional DELETE. Business adapters expose only needed methods.

ListPage reads cluster collection paths. ListProjectPage accepts only namespace-scoped resources with a nonempty Project and reads `/projects/{project}/{resource}`. Both preserve pagination/selector ListOptions.

Cluster Job ListPage supports historical cleanup with `metadata,status.phase,status.endTime` projection; Project Job lists remain complete. Initial Watch List and incremental Job Watch exclude Succeeded, Failed, and Aborted, keeping historical objects out of cache. Historical cleanup separately paginates by day; see Job Controller design.

Namespace-scoped writes require a nonempty namespace; cluster-scoped writes require it empty. Validate name, GVR, object type, and deletion preconditions before sending. Create object's namespace must match the target without preset UID/resourceVersion. Update carries server-returned UID/resourceVersion. Controller deletion requires both nonempty UID and resourceVersion; no unconditional delete interface is provided.

Non-Watch requests derive child contexts from shared --request-timeout and honor earlier caller cancellation. Watch uses ListOptions.timeoutSeconds and lifecycle context instead of this short timeout.

Successful Get returns the API Server response object. Read failures such as 404 preserve Kubernetes apierrors status/Reason, without WriteError wrapping. Successful Create/Update/UpdateStatus returns the persisted server object, not a fabricated copy of the request, and validates response identity. Create sends collection POST, Update sends main-resource PUT, and UpdateStatus sends /status PUT. A complete 2xx Delete is successful acceptance; with finalizers, subsequent Get/Watch must observe actual disappearance.

Write errors use:

```go
type WriteOutcome string

const (
    WriteNotSent  WriteOutcome = "NotSent"
    WriteRejected WriteOutcome = "Rejected"
    WriteUnknown  WriteOutcome = "Unknown"
)

type WriteError struct {
    Operation  string
    Resource   schema.GroupResource
    Outcome    WriteOutcome
    StatusCode int
    RetryAfter time.Duration
    Err        error
}

func (e *WriteError) Error() string
func (e *WriteError) Unwrap() error

func RetryAfter(err error) time.Duration
```

Classification answers whether the server might have accepted the intended write, not whether to retry:

| Outcome | Evidence | Caller constraint |
| --- | --- | --- |
| WriteNotSent | Local argument, serialization, or request-construction failure proving no transport submission | Retry after correction where appropriate; do not retry permanent invalid input |
| WriteRejected | Complete recognizable non-2xx HTTP response, such as 401/403/404/409/422/429/5xx | Intended write was not accepted; status determines termination, reread, or limited retry |
| WriteUnknown | Possibly sent without conclusive response, such as deadline, EOF, reset, truncation, or undecodable 2xx | Confirm through Get/List/Watch before replay |

Any error not provably NotSent or Rejected is Unknown. DNS/connect/TLS/proxy errors are NotSent only when transport reliably proves no request was sent; otherwise Unknown. Context cancellation alone proves nothing about transmission.

Non-2xx responses, including 5xx, classify as Rejected, which does not mean permanent failure. Fill StatusCode when a response exists and parse valid Retry-After for 429/503. Preserve wrapped Kubernetes StatusError detection through errors.Is/errors.As and apierrors.IsConflict.

Empty/undecodable 2xx object responses or success objects lacking UID/resourceVersion are Unknown. Business adapters also check resource-specific success. For example, a Job status response with the wrong Job UID must become Unknown rather than ordinary business validation failure.

Each Controller declares its minimal typed client in its own package, adapted from shared apiserver.Interface for testing and to avoid repeated GVR arguments. GetWithFields reads a complete object when includeFields is empty, otherwise a read-only projection that cannot directly support full-object updates. Include metadata needed for identity validation. Business interfaces preserve WriteError rather than collapsing unknown outcomes into ordinary errors.

PostSubresource JSON-encodes body, POSTs to a single-segment subresource, and returns runtime.Object of the parent resource type. The shared layer checks response name/namespace and UID/resourceVersion completeness, retaining outcome classification. Typed adapters validate business semantics. BuildInfo AbortJob constructs /abort uid/reason, then checks UID and terminal Job state; a success response violating these conditions becomes Unknown.

### 5.1 Common error routing and business confirmation

The Client classifies outcomes; business Controllers decide retries. Job/Snapshot status writes share the routing below. Build/BuildInfo delayed requeue and RpmRepo external retry budgets follow their own protocols.

| Result | Common handling |
| --- | --- |
| NotSent: deterministic argument/type/path/serialization error | PermanentError; record client contract error |
| NotSent: temporary connection failure proven unsent | Temporary backoff; absent proof, use Unknown |
| Rejected: 400/405/410/422, other unlisted 4xx, final 3xx | PermanentError; 401/403 additionally record authentication/authorization failure without changing health |
| Rejected: 408, 5xx | Temporary backoff |
| Rejected: 429/503 | Framework delay for valid RetryAfter; otherwise temporary backoff |
| 409/412 | Discard old object/decision, reread and recompute; Controller selects requeue delay |
| Complete 2xx | Business success checks still apply; failure is Unknown |
| Manager context cancelled | Stop this cycle; do not launch confirmation tasks outside the lifecycle |

404, post-success in-memory commits, and Unknown intent comparison cannot be inferred globally. Missing target, missing dependency, and uncreated remote operation differ and remain in business protocols. Normal waiting is not failure. Permanent errors end only the current cycle; later events/scans reactivate repaired objects.

## 6. Lifecycle

### 6.1 Startup order

1. Parse configuration, create the EBS API client and independently start /healthz, /readyz and /metrics.
2. Wait for the Lease if election is enabled; otherwise become active immediately.
3. Create Source factories, run initializers, construct enabled Controllers and register Source handlers.
4. Register custom or default ping checkers with the running health service.
5. End Source registration; each subsequent Run atomically marks its Source started and freezes subscribers.
6. Merge both factories' Sources and run them under one errgroup.WithContext.
7. Wait for every created Source to HasSynced within cache-sync timeout.
8. Start Controller Workers in the same errgroup.
9. Set readiness true after Controllers start and dependencies synchronize.
10. Wait for root cancellation or an unrecoverable Source/Controller error.

Default configurable cache-sync timeout is 2 minutes. Timeout, initialization failure, unrecoverable Source error, or unexpected Controller exit cancels errgroup context. Manager waits for peers, returns the original error, and exits for orchestrator restart; never silently continue with a permanently missing source/Controller. Normal root cancellation with normal component exits returns nil.

Startup order does not encode business dependencies. Controllers coordinate through resource state, not assumptions that another Controller starts first.

### 6.2 Shutdown order

main uses signal.NotifyContext for SIGINT/SIGTERM. Leadership loss also cancels the active context. Shutdown proceeds as follows:

1. Set readiness false immediately.
2. Cancel runtime context; sources stop Watch, Polling, and new API requests.
3. Each Controller calls queue.ShutDownWithDrain(), refusing new keys.
4. Skip queued keys and cancel active Sync calls. BuildInfo respects cancellation while waiting for a parser slot and running rpmspec.
5. Manager waits up to --shutdown-timeout for the errgroup.
6. If the group finishes in time, return its original result. Otherwise return shutdown timeout; container termination grace supplies the final bound.

Only Manager owns process-level shutdown timeout. Sources/Controllers must not create separate process exit deadlines, detached goroutines, or unmanaged background work. External business calls require timeouts and runtime context and should return promptly after cancellation.

### 6.3 Controller panic

Worker boundaries recover panics, logging controller/key/stack. The key is a retryable failure: repeated panics progress from fast retries to slow exponential backoff, never a tight loop. Unexpected top-level Controller Run exit is unrecoverable and terminates Manager.

## 7. Configuration

The framework configuration includes:

| Flag | Default | Meaning |
| --- | --- | --- |
| --apiserver | Required | ebs-apiserver address |
| --apiserver-ca | Empty | Server CA |
| --apiserver-client-cert / --apiserver-client-key | Empty | Paired client certificate/private key for internal certificate authentication |
| --insecure-skip-verify | false | Disable TLS verification for development only |
| --client-qps | 50 | Sustained API request rate |
| --client-burst | 100 | API burst allowance |
| --leader-elect | false | Elect the active instance using a Kubernetes Lease in the Pod namespace |
| --controllers | `*` | Enabled/disabled Controller set |
| --workers | 6 | Default reconciliation Workers per Controller |
| --controller-max-retries | 15 | Consecutive fast retries before slow phase |
| --controller-slow-retry-initial-delay | 30s | First slow requeue delay |
| --controller-slow-retry-max-delay | 15m | Maximum slow exponential delay |
| --controller-slow-retry-jitter | 0.2 | Positive/negative jitter fraction in [0, 1) |
| --poll-period | 10s | Default non-Watch polling period |
| --poll-page-size | 500 | Objects per polling page |
| --cache-sync-timeout | 2m | Initial synchronization timeout |
| --shutdown-timeout | 30s | Graceful exit limit |
| --source-stale-threshold | 2m | Minimum readiness staleness threshold after unsuccessful source synchronization |
| --health-bind-address | :8080 | Health/metrics listener |

Controllers may override Worker counts/polling periods. Counts, periods, and timeouts must be positive; fast retries nonnegative; slow initial delay no greater than maximum; jitter in [0, 1). Invalid configuration fails startup. Manager supports its own mTLS certificate separate from Gateway/Scheduler; API Server authorization by Controller responsibility remains unimplemented.

## 8. Health and observability

### 8.1 Health checks

- /healthz returns 200 for a healthy lifecycle and successful registered HealthCheckers, otherwise 500 identifying the failed Controller. Controllers without HealthCheckable use always-successful ping checkers.
- /readyz returns 200 for a standby that has observed another holder or an active instance after initial synchronization while PollingSources remain fresh. It returns 503 before the first election result, during takeover synchronization, for stale Sources and during shutdown.
- /metrics exposes `ebs_controller_manager_leader`: 1 for the active instance (including standalone), 0 otherwise. Scrape each Pod and check readiness to confirm synchronization.
- Failed initial Polling/Watch List may retry while readiness stays false until success or sync timeout.
- Temporary runtime List/Watch/Reconcile errors do not change healthz; retries, logs, and metrics expose them. Prolonged Polling failure changes readiness only.
- Object-level 401/403, validation errors, Conflict, retry exhaustion, or permanent errors must not automatically mark a Controller unhealthy; they do not prove main-loop failure.
- Failed HealthChecker affects endpoints only. Manager does not exit from the callback; deployment liveness policy decides restart. Endpoint health recovers when checks recover.

Polling effective stale threshold is max(--source-stale-threshold, 3 × pollPeriod). Atomically maintain lastSuccessfulSync; probes read state without API calls. A successful scan restores readiness. WatchSource retains informer synced state after initial sync, without time-based staleness.

Current Controllers have only Workers managed by Run, not independent critical loops invisible through Run's result, so they do not implement custom HealthCheckers. HealthCheckable remains available for future independent-loop failures. Never use the last reconciliation's success as checker input.

### 8.2 Log fields

Structured logs include controller, key, source, resource, result, retries, duration, and error. Never log payloads, authentication information, or full objects that may contain secrets.

### 8.3 Metrics

In addition to client-go workqueue metrics, the observability requirements include:

- Controller startup state and Worker counts;
- reconciliation totals, errors, retries, and duration;
- Watch reconnect and relist counts;
- Polling success/failure counts, duration, and last success time;
- cache synchronization state;
- permanent errors, keys entering slow backoff, slow requeue count, and current slow-key count.

## 10. Testing requirements

These are verification scenarios and acceptance requirements, not evidence that every item is automated or passed deployment acceptance. Check existing tests, execution records, and target-environment verification separately, recording version/environment/results. Unexecuted cases remain pending.

### 10.1 Framework unit tests

- Initializer success, disabled selection, failure, and duplicate names.
- Source naming, first/repeated Run, and Handler registration before/after Run.
- Internal recovery of temporary source errors, unrecoverable returns, and Manager propagation.
- Default named ping checkers and custom-checker failure/recovery reflected in healthz.
- Permanent errors, 401/403, and retry exhaustion do not automatically change healthz.
- Permit health registration after election, reject duplicates, and verify standby readiness, takeover and resynchronization, cancellation on renewal failure, and Controller error propagation.
- GVR sharing, rejection of non-Job/Runner Watch, polling-period merging, and factory freeze.
- Multi-handler dispatch and isolation of subscriber panic.
- Cache-sync success/failure/timeout/cancellation; staleness readiness failure and successful-scan recovery.
- Key deduplication, Add during processing, fast backoff, slow-phase entry, and capped delay.
- Zero/immediate/delayed ReconcileResult and invalid combinations.
- Error plus result ignores result and retries temporary failure with rate limiting.
- Requeue/RequeueAfter clear previous rate-limit counts before enqueueing.
- Valid WriteError RetryAfter uses Forget + AddAfter; permanent error takes precedence.
- RetryAfter preserves slow phase without increasing failures; ordinary Enqueue wakes without clearing history.
- Success/permanent error/deletion/valid business requeue clear slow state; shutdown prevents new delayed entries.
- Wrapped permanent errors, Forget, and later event reactivation.
- Panic recovery, unexpected Controller exit, and tombstone Delete.
- Empty first Polling List; Add/Update/Delete, UID replacement, complete pagination, failed pages preserving snapshots, and serial rounds.
- No enqueue during shutdown, Worker exit waiting, Manager-owned shutdown deadline, and readiness transitions.

### 10.2 Controller contract tests

Each business Controller verifies:

- Sources respect API capabilities: Job/Runner WatchSource, others PollingSource without Watch requests.
- Event mapping enqueues only, with no write side effects.
- Repeated same-key reconciliation is idempotent.
- Conflict, NotFound, timeout/unknown result, and temporary external dependency failure.
- Client NotSent/Rejected/Unknown, StatusCode, RetryAfter, and Unwrap contracts.
- Invalid 2xx Update/UpdateStatus and unknown Delete outcomes are neither success nor immediate replay.
- Recovery after process restart.

For framework/business implementation changes, run checks in the backend/controller-manager module. Documentation-only changes require content/link/format checks and do not imply these business tests were run. From repository root:

```bash
cd backend/controller-manager
go test ./...
go test -race ./...
go vet ./...
```

## Current limitations and outstanding work

### Current limitations

| Boundary | Effect |
| --- | --- |
| One active instance | Queue serialization is not cross-process exclusion; upgrades cannot overlap reconciliation |
| Different source capabilities | Job/Runner Watch versus periodic scans means different discovery latency/read costs |
| In-memory queues/caches/backoff | Restart resynchronizes without restoring delayed work or in-memory failure budgets |
| Readiness is not business completion | Watch has no post-sync time staleness check; disabled duties/remote failures require separate observation |
| No unified cross-resource/remote transaction | UID, versions, checkpoints, and idempotent confirmation drive gradual convergence |

### Capabilities not implemented

Multi-active reconciliation and API Server authorization by Controller responsibility remain unsupported.

### Scenarios awaiting verification

Check automated evidence against the testing chapter, then validate in the target deployment: initial-sync failure/recovery, Watch disconnect/version expiry, interrupted polling pages/staleness recovery, API limits/unknown remote results, same-name recreation, forced process termination/recovery, upgrades without overlap, old-version readability, coordinated service backup/recovery, and queue/memory/API pressure as object count grows.

Record version, scale, fault injection, invariants, and results. Without records, do not claim capacity, recovery-time, or production SLA compliance. Framework test success does not replace business state-machine and external-side-effect acceptance.

## Appendix A: Package structure and assembly interfaces

Current implementation is organized by these responsibilities; source code defines the complete file list:

```text
backend/controller-manager/
  cmd/controller-manager/
  pkg/options/           # Flag parsing and static validation
  pkg/manager/           # Initialization and Source/Worker lifecycle
  pkg/controller/
    controller.go
  pkg/source/
    watch.go
    polling.go
  pkg/clients/           # API Server and Git Server clients
  pkg/serviceconfig/     # Service addresses for each reconciliation round
  pkg/metrics/
  pkg/health/
  pkg/controllers/
    build/
    buildinfo/
    snapshot/
    rpmrepo/
    job/
    runner/
```

Shared API types remain in the separate api module. Framework packages must not depend on concrete Controllers. cmd/controller-manager/main.go explicitly assembles them; pkg/manager runs the common lifecycle.

### A.1 Controller

```go
type Controller interface {
    Name() string
    Run(ctx context.Context, workers int) error
}

type HealthChecker interface {
    Check(ctx context.Context) error
}

type HealthCheckable interface {
    HealthChecker() HealthChecker
}
```

Name is stable/unique for configuration, logs, and metric labels. Run starts Workers and blocks until cancellation or unrecoverable failure; call it only once per instance.

Following Kubernetes controller-manager, health checks are optional extensions, not mandatory Controller methods. After initialization, Manager checks HealthCheckable: a non-nil custom checker is registered under the Controller name; otherwise an always-successful named ping checker is registered. Duplicate Controller/checker names are startup errors.

Checks read atomically maintained memory only: no API calls, queue waiting, or potentially long-held business locks. Each receives a short health-service timeout context; timeout means failure. Controllers without critical background state independent of Run should not implement HealthCheckable.

The standard Controller implementation uses:

```go
type ReconcileResult struct {
    Requeue      bool
    RequeueAfter time.Duration
}

type SyncFunc func(ctx context.Context, key string) (ReconcileResult, error)

type BaseController struct {
    // Holds a non-generic workqueue.RateLimitingInterface; only string keys are enqueued.
    // Queue, slow-backoff counters, and locks are framework internals, not business interfaces.
}
```

BaseController implements Workers, queue completion, two-stage backoff, and shutdown without interpreting business objects. Sync returns structured result/error only; it must not directly call Done, Forget, AddRateLimited, or AddAfter. BaseController alone owns slow-phase markers/counters; do not call queues, RateLimiter, or Sync while holding their lock.

| Result | Meaning |
| --- | --- |
| Zero value | Cycle complete; wait for new events |
| Requeue=true | Clear backoff and enqueue immediately |
| RequeueAfter>0 | Clear backoff and enqueue after the delay |

Requeue/RequeueAfter are mutually exclusive; RequeueAfter cannot be negative. Violations are Controller programming errors: log and end the cycle without guessing intent. A non-nil error requires a zero result; if both are returned, ignore result, handle error, and increment invalid-result metrics.

### A.2 Initializer

```go
type Dependencies struct {
    Client         Client
    WatchFactory   WatchSourceFactory
    PollingFactory PollingSourceFactory
    Recorder       EventRecorder
}

type InitContext struct {
    Dependencies Dependencies
    Config       ControllerConfig
}

type InitFunc func(ctx context.Context, init InitContext) (Controller, bool, error)
```

(controller, true, nil) means successful construction; (nil, false, nil) means explicitly disabled. Every other combination is initialization failure. Initializers construct/register handlers only, without starting goroutines. NewControllerInitializers explicitly builds the name-to-InitFunc map; no import side effects or mutable global registry.

### A.3 Manager

```go
type Manager struct {
    controllers []Controller
    sources     []Source
    health      HealthServer
}

func (m *Manager) Run(ctx context.Context) error
```

Manager knows no business Controller types and never calls Sync. It waits for all created Sources' initial synchronization centrally; Controllers do not duplicate synchronization status APIs.

Manager registers/invokes explicit HealthCheckers without inferring health from reconciliation results, retries, HTTP status, or metrics. Unexpected Controller Run exit while context remains active is an unrecoverable lifecycle failure and terminates the process directly, without waiting for a probe to detect it.
