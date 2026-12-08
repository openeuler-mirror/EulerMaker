# Runner Controller Design

[中文](../../zh/design/controller-manager~runner-controller.md) | English

## 1. Role, Goals, and Non-goals

Runner Controller is the controller-manager component responsible for converging Runner health status. It follows the health-assessment approach of the Kubernetes Node Lifecycle Controller, but implements only the capabilities required by the current EBS data model: detect disconnected instances from their last persisted heartbeat and mark them `Offline`.

Responsibilities:

- Watch Runner creation, update, and deletion events.
- Calculate the next health check from `status.heartbeat`, `metadata.creationTimestamp`, and the current time.
- Perform an authoritative GET for eligible Runners whose heartbeat timeout has elapsed.
- After confirming that the Runner is still overdue, update only `status.phase` to `Offline`.
- Handle concurrent heartbeats, write conflicts, and unknown write outcomes.
- Expose structured logs and metrics.

The controller writes only `Runner.status.phase`; heartbeats determine health. The Runner agent registers itself and restores `Online` through a status report after local initialization. The apiserver validates `spec.instanceID`, and the controller checks its consistency when comparing response identity. Job Controller handles failure convergence for bound Jobs. Long-offline Runner objects are retained; deletion requires an explicit administrative operation.

Component relationships:

```text
Runner agent --heartbeat--> Runner.status
                              |
                              v
                    Runner Controller
                              |
                     phase = Offline
                              |
               +--------------+--------------+
               |                             |
               v                             v
          Scheduler                    Job Controller
    stops selecting Runner       bound Jobs enter lost-Runner
                                         grace period
```

The Runner Controller offline timeout and the Job Controller lost-Runner grace period are consecutive stages. The first detects a disconnected Runner; the second allows additional recovery time after the Runner is explicitly `Offline`. Combining them would make Job Controller responsible for heartbeat assessment again.

## 2. Dependencies and Code Organization

Implementation directory:

```text
backend/controller-manager/pkg/controllers/runner/
  client.go       # Minimal API client and shared-client adapter
  controller.go   # Initialization, event handling, and queue integration
  reconciler.go   # Timeout assessment, authoritative confirmation, and status updates
  metrics.go
```

Runner is a cluster-scoped resource with List/Watch support. The initializer must obtain the `source.CachedSource` for `source.RunnersGVR` from the shared `WatchSourceFactory` and register handlers before `Manager.Run`:

```go
type Controller struct {
    *controller.BaseController
    runners source.CachedSource
    client  Client
    clock   clock.Clock
    config  Config
}
```

Inject `clock.RealClock{}` in production and `clocktesting.FakeClock` in tests. Each `Sync` calls `clock.Now()` only once and uses that value for all subsequent decisions and status time boundaries. Business code must not call `time.Now()`, `time.Since()`, or `time.Until()` directly.

A Runner key is its `metadata.name`, without a namespace. `Sync` reads the latest deep copy from the cache using `runners.GetByKey(key)`. A type mismatch is an internal error. Retry `source.ErrCacheNotSynced` as a transient error; do not fall back to an API List.

The controller declares a minimal client interface:

```go
type Client interface {
    GetRunner(ctx context.Context, name string) (*ebsv1.Runner, error)
    UpdateRunnerStatus(ctx context.Context, runner *ebsv1.Runner) (*ebsv1.Runner, error)
}
```

The shared API client adapter calls:

```text
GET /apis/ebs/v1/runners/{name}
PUT /apis/ebs/v1/runners/{name}/status
```

`UpdateRunnerStatus` sends the complete latest Runner object with its current `metadata.resourceVersion`. The adapter must preserve the `apiserver.WriteError` categories `WriteRejected`, `WriteNotSent`, and `WriteUnknown`, along with HTTP status classification.

### 2.1 Field Ownership

Both the Runner agent and Runner Controller update `/status`, with distinct ownership:

| Writer | Owned fields or transitions |
| --- | --- |
| Runner agent | Registration, startup, execution, and recovery transitions of `phase`; `conditions`, `capacity`, `allocatable`, `addresses`, `info`, and `heartbeat` |
| Runner Controller | Only the transition from the current `phase` to `Offline` after confirming heartbeat expiration |

Before updating, Runner Controller must DeepCopy the authoritative GET result and change only:

```go
request.Status.Phase = "Offline"
```

Preserve all other fields unchanged:

- `status.heartbeat`.
- `status.conditions`.
- `status.capacity` and `status.allocatable`.
- `status.addresses` and `status.info`.
- All spec fields, labels, annotations, and server metadata.

This includes immutable `spec.instanceID`. Runner Controller does not substitute `instanceID` for `metadata.uid` in optimistic concurrency checks or object recreation detection.

The controller neither resets the heartbeat to the current time nor clears old capacity information. `Offline` makes the old information ineligible for scheduling; it does not require deleting historical reports.

The Runner agent may restore `Offline` to `Online` through a status write carrying a new heartbeat. Runner Controller immediately finishes for `Offline` objects and does not block or overwrite later recovery.

`Evicted` is a valid Runner eviction state. Do not enqueue it for heartbeat timeout processing or restore it to Online. If encountered during a read, finish the current cycle and preserve the eviction state.

## 3. Event and Queue Semantics

Runner event handlers update the queue only; they do not write to the API:

- `Add`: calculate the health deadline from the heartbeat or creation time for eligible Runners. Enqueue immediately if overdue, otherwise schedule through the delaying queue. Do not enqueue `Offline`, `Evicted`, or deleting objects. Enqueue invalid phases or timestamps immediately so reconciliation can report the error.
- `Update`: schedule the new object using the same deadline rule only when `shouldEnqueueRunnerUpdate` below returns true. Heartbeat updates and informer resync do not immediately enqueue healthy Runners.
- `Delete`: no enqueue is necessary. Any existing queued key finishes naturally when its object can no longer be read.

Use the following enqueue predicate:

```go
func shouldEnqueueRunnerUpdate(oldRunner, newRunner *ebsv1.Runner) bool {
    return oldRunner.UID != newRunner.UID ||
        oldRunner.ResourceVersion == newRunner.ResourceVersion ||
        deletionTimestampChanged(oldRunner.DeletionTimestamp, newRunner.DeletionTimestamp) ||
        oldRunner.Status.Phase != newRunner.Status.Phase ||
        !oldRunner.Status.Heartbeat.Equal(&newRunner.Status.Heartbeat)
}

func deletionTimestampChanged(oldTime, newTime *metav1.Time) bool {
    if oldTime == nil || newTime == nil {
        return oldTime != newTime
    }
    return !oldTime.Equal(newTime)
}
```

The conditions mean:

- A changed UID identifies deletion and recreation under the same name; reschedule using the new object.
- `old.ResourceVersion == new.ResourceVersion` identifies informer resync. Reschedule the deadline even if business fields are unchanged.
- A nil/non-nil transition or changed value of `deletionTimestamp` triggers reassessment; deleting objects are no longer scheduled.
- A changed phase or heartbeat affects health or the deadline and requires rescheduling.
- `Heartbeat.Equal` handles zero values and time semantics correctly. Do not compare pointer addresses or formatted strings.

If resourceVersion changes normally but UID, deletionTimestamp, phase, and heartbeat are unchanged, do not enqueue. Changes only to capacity, allocatable, conditions, addresses, info, spec, labels, annotations, or other metadata do not affect the health deadline. Existing `AddAfter` entries and BaseController slow retries remain effective.

For nil or incorrectly typed Update objects, `oldRunner.Name != newRunner.Name`, or an empty new name, record an `UnexpectedRunnerUpdate` internal error and metric. Do not construct an unreliable key or attempt an API write. On the normal path, use `newRunner.Name` directly as the cluster-scoped key, without a namespace key helper.

BaseController dirty/processing semantics coalesce duplicate Runner keys. Multiple workers may process different Runners concurrently, but two `Sync` calls never process the same key concurrently. The controller has no independent periodic scanning goroutine and does not call queue `Done`, `Forget`, or `AddRateLimited` directly.

For transient errors, BaseController first performs bounded fast rate-limited retries, then continues `AddAfter` with the framework's slow exponential backoff until success, deletion, or a permanent error. Runner Controller keeps no separate failure counter or backoff map. This is essential for convergence: a disconnected Runner produces no further heartbeats, so exhausted fast retries must not leave it waiting for another Watch event. New events schedule checks from the latest deadline; only a successful reconciliation clears slow-failure history.

Object updates call `Add` or `AddAfter` for the same key using the latest deadline. An old delayed entry may wake early after a new heartbeat. `Sync` must recalculate from the latest object and delay again if it is not overdue; a timer firing alone never justifies writing Offline. Use standard client-go delaying queue semantics, without a separate cancellable-timer map.

## 4. Health Assessment

### 4.1 Effective Time Basis

Only the following phase participates in heartbeat timeout assessment:

```text
Online
```

Finish immediately for `Offline` or `Evicted` Runners. An empty or unknown phase is an invalid object: record structured logs and metrics, return a permanent error, and neither calculate a deadline nor repair its status. Although the apiserver rejects new writes with invalid phases, the controller must safely handle historical data and abnormal responses.

For eligible Runners, calculate the deadline as follows:

| Condition | Deadline |
| --- | --- |
| Nonzero `status.heartbeat` | `heartbeat + HeartbeatTimeout` |
| Zero `status.heartbeat` and nonzero `creationTimestamp` | `creationTimestamp + StartupGracePeriod` |
| Both zero | Permanent object error with a metric; no status write |

If `heartbeat` is later than this cycle's `now`, treat it as not overdue and schedule for `heartbeat + HeartbeatTimeout`. The initial implementation does not infer clock drift or modify future timestamps. Record clock-offset metrics and rate-limited logs to help diagnose Runner and control-plane clock synchronization.

A normal `Online` write must carry a nonzero heartbeat. To handle abnormal or incomplete objects safely, an `Online` Runner with a zero heartbeat uses creation time and the startup grace period. Once that grace period expires, it may be marked `Offline`; it must not remain schedulable indefinitely.

### 4.2 Safe Deadline Calculation

Cache assessment, authoritative GET, and `WriteUnknown` confirmation reads must use the same pure function rather than separate time calculations:

```go
const maxHealthRequeueAfter = 24 * time.Hour

type DeadlineResult struct {
    Deadline     time.Time
    RequeueAfter time.Duration
    Expired      bool
    Basis        string // "heartbeat" or "creationTimestamp"
    FutureBasis  bool
}

func calculateHealthDeadline(
    runner *ebsv1.Runner,
    now time.Time,
    config Config,
) (DeadlineResult, error)
```

Calculation rules:

1. `runner == nil`, `now.IsZero()`, `HeartbeatTimeout <= 0`, or `StartupGracePeriod <= 0` indicates a caller or startup configuration error. Reject invalid production configuration during controller initialization; the function still returns an error to protect tests and internal callers.
2. Select a nonzero `status.heartbeat` as `base`, with `HeartbeatTimeout` and `Basis="heartbeat"`. Otherwise use nonzero `creationTimestamp`, `StartupGracePeriod`, and `Basis="creationTimestamp"`. If both are zero, return a permanent object error.
3. Strip monotonic clock components and normalize to UTC: `base = base.UTC().Round(0)` and `now = now.UTC().Round(0)`. Persisted API timestamps should not carry process-local monotonic clocks; do not mix monotonic components from different sources.
4. Calculate `deadline = base.Add(timeout)`. A nonpositive timeout, `deadline.Before(base)`, or a result outside the RFC3339 year range `[1, 9999]` is an overflow or invalid time. Return a classifiable error without calling `AddAfter`. The caller converts object timestamp errors to permanent object errors and increments `runner_controller_invalid_timestamp_total`.
5. Expiration includes the boundary: `now >= deadline`. Implement `expired := !now.Before(deadline)`, not `now.After(deadline)`, which would wait an extra cycle at equality.
6. If expired, return `Expired=true` and `RequeueAfter=0`; never return a negative duration.
7. Otherwise calculate `remaining := deadline.Sub(now)`. If `remaining <= 0` despite `now < deadline`, return an internal time-calculation error.
8. Set `RequeueAfter = min(remaining, maxHealthRequeueAfter)`. This caps only the duration of an individual in-memory timer, without changing the actual `Deadline`. After 24 hours, reread the object and recalculate from the original timestamp; the cap must never cause an early Offline transition.
9. Set `FutureBasis=true` when `base.After(now)`, but still calculate from `base + timeout`. The initial implementation neither clamps future timestamps to now nor immediately marks them Offline. On the first observation within a Sync, increment `runner_controller_future_heartbeat_total` once and emit a rate-limited log. Later stages in that Sync must not count it again.

This function does not read a clock, access the API, mutate the Runner, or operate the queue. Each `Sync` obtains `now := clock.Now()` once and passes the same value to every stage. Network time spent on authoritative GET or unknown-outcome confirmation does not advance this cycle's now. The next reconciliation obtains a new value, so expiration is not postponed indefinitely.

Error classification is fixed: duration configuration errors detectable during initialization fail startup; zero or overflowing object timestamps are permanent object errors; nil Runner, zero now, or a result contradicting the function contract is a transient internal error with an alert. Permanent object errors wait for later Runner updates to reactivate processing. Internal errors enter BaseController fast and slow backoff.

### 4.3 Cache Stage

`Sync(key)` first reads the cached object:

1. Object absent: finish successfully.
2. Nonempty `deletionTimestamp`: finish successfully.
3. `phase == Offline` or `phase == Evicted`: finish successfully.
4. Empty or otherwise non-`Online` phase: return a permanent error.
5. Call `calculateHealthDeadline`.
6. `Expired=false`: return the safe `RequeueAfter` from the function.
7. Expired: proceed to authoritative confirmation.

The cache is only for early assessment and scheduling; it cannot be the final basis for an Offline write.

### 4.4 Authoritative Confirmation

After expiration, call `GetRunner`:

1. GET 404: the Runner was deleted; finish successfully.
2. Other GET error: follow the error matrix without writing status.
3. Validate a non-nil response, matching name, and nonempty UID and resourceVersion.
4. If the authoritative UID differs from the cached UID, the object was recreated under the same name; immediately requeue.
5. If deleting, `Offline`, or `Evicted`, finish successfully.
6. Empty or otherwise ineligible phase: return a permanent error without writing status.
7. Call `calculateHealthDeadline` with the authoritative object and the same `now`.
8. `Expired=false`: the heartbeat has recovered; return the safe `RequeueAfter`.
9. Construct the `/status` update only if still overdue.

An authoritative GET is necessary because the Watch cache may lag behind a heartbeat already persisted by the apiserver.

## 5. Concurrency and Write Outcomes

### 5.1 Concurrent Runner Heartbeats

The controller PUT carries the authoritative object's `resourceVersion`. If the Runner writes a new heartbeat after GET, the stale controller PUT should return Conflict. Do not overwrite the heartbeat; immediately requeue and reassess.

An unavoidable window remains: a new Runner heartbeat can arrive after the controller's Offline PUT succeeds. The agent's status write naturally restores health, without a compensating transaction.

To prevent an old instance from overwriting a recreated Runner, GET must return a valid UID and successful writes must return the request UID. If deletion and recreation changes resourceVersion or UID, use the new object.

### 5.2 Successful Response Validation

The shared API client first validates the generic successful response: non-nil object; name, namespace, and UID matching the request; and nonempty resourceVersion. Runner Controller then applies resource-specific validation:

```go
func validateOfflineStatusResponse(response, request *ebsv1.Runner) error {
    if response == nil || request == nil {
        return fmt.Errorf("runner status response and request are required")
    }
    if response.Name != request.Name ||
        response.Namespace != request.Namespace ||
        response.UID != request.UID ||
        response.ResourceVersion == "" {
        return fmt.Errorf("runner status response identity is invalid")
    }
    if !apiequality.Semantic.DeepEqual(response.Spec, request.Spec) {
        return fmt.Errorf("runner spec changed in status response")
    }
    if response.Status.Phase != "Offline" ||
        !apiequality.Semantic.DeepEqual(response.Status.Conditions, request.Status.Conditions) ||
        !apiequality.Semantic.DeepEqual(response.Status.Capacity, request.Status.Capacity) ||
        !apiequality.Semantic.DeepEqual(response.Status.Allocatable, request.Status.Allocatable) ||
        !apiequality.Semantic.DeepEqual(response.Status.Addresses, request.Status.Addresses) ||
        !apiequality.Semantic.DeepEqual(response.Status.Info, request.Status.Info) ||
        !response.Status.Heartbeat.Equal(&request.Status.Heartbeat) {
        return fmt.Errorf("runner status response differs outside phase")
    }
    return nil
}
```

Here `request` is the actual request object: a DeepCopy of the authoritative GET result with only `Status.Phase` set to `Offline`. Response requirements are:

| Field | Successful response requirement |
| --- | --- |
| `metadata.name`, `metadata.namespace`, `metadata.uid` | Exact match with the request; Runner namespace should be empty |
| `metadata.resourceVersion` | Nonempty; the server may update it, so equality with the request is not required |
| `metadata.managedFields` and other server-maintained metadata | Excluded from resource-specific semantic comparison; do not apply `reflect.DeepEqual` to all metadata |
| `spec`, including `instanceID`, type, arch, unschedulable, and taints | Compare the complete spec with `apiequality.Semantic.DeepEqual`; any change is abnormal |
| `status.phase` | Must be `Offline` |
| `status.conditions` | Semantically equal to the request |
| `status.capacity`, `status.allocatable` | Semantically equal to the request |
| `status.addresses`, `status.info` | Semantically equal to the request |
| `status.heartbeat` | Equal to the request using `metav1.Time.Equal` |

Do not validate only phase or apply `reflect.DeepEqual` to the entire Runner. Use `apiequality.Semantic.DeepEqual` for the specified fields, without custom normalization of nil maps/slices to empty maps/slices. Unexpected apiserver changes to these fields must trigger confirmation.

HTTP 2xx does not unconditionally establish success. A failed generic client validation returns `WriteUnknown` directly. A failed resource-specific validation is also handled as `WriteUnknown` through section 5.4. Neither case may be treated as `WriteRejected` and replayed directly, or counted as a successful Offline update.

### 5.3 Write Outcome Matrix

| Outcome | Handling |
| --- | --- |
| 2xx with valid response | Finish successfully and increment the Offline counter |
| 404 | Object deleted; finish successfully |
| 409 / 412 | Return `Requeue=true` and read the latest object |
| 408 / 429 | Transient error; queue rate-limited retry |
| 401 / 403 | Permanent error; no automatic retry for this key; visible logs and metrics required |
| Other 4xx | Permanent error |
| 5xx | Transient error; rate-limited retry |
| Request definitely not sent, retryable cause | Transient error |
| Request definitely not sent, configuration or encoding error | Permanent error |
| Request sent, but response timeout, disconnected connection, or abnormal response | Confirm the unknown outcome |

### 5.4 Unknown Outcome Confirmation

On `WriteUnknown`:

1. If context is canceled, return the context error without another request.
2. Call `GetRunner`.
3. 404: finish successfully.
4. GET failure: return the read error.
5. Changed UID: the old write is no longer relevant; return `Requeue=true`.
6. `phase == Offline`: the target state is effective; finish successfully. Preserve `Evicted` and finish if that state is encountered.
7. Empty or otherwise ineligible phase: return a permanent error without writing status.
8. Eligible object with `Expired=false` from `calculateHealthDeadline`: return its safe `RequeueAfter`.
9. Eligible object still overdue: return `Requeue=true` and repeat the complete process.

Never directly replay the original PUT during unknown-outcome confirmation: that could repeat the write without checking the latest heartbeat.

### 5.5 Error Classification

Read error matrix:

| Operation and result | Classification |
| --- | --- |
| Cache not synchronized | Transient error |
| Incorrect cached object type | Transient internal error with an alert |
| GET 404 | Object absent; finish successfully |
| GET 408 / 429 / 5xx / transient network error | Transient error |
| GET 401 / 403 | Permanent error |
| GET other 4xx | Permanent error |
| GET 2xx with invalid identity or required metadata | Transient internal error with an alert; no status write |
| Empty or unknown Runner phase | Permanent object error; no status write |
| Missing heartbeat and creationTimestamp | Permanent object error; no status write |

A permanent error ends only the processing cycle initiated by the current event. Later Runner updates can enqueue and reconcile again. Authentication or authorization failures affect all Runners. They do not automatically fail process health checks, but require highly visible logs and metric alerts.

Transient errors are not discarded after `--controller-max-retries`. Once fast retries end, BaseController continues slow retries using `--controller-slow-retry-initial-delay`, `--controller-slow-retry-max-delay`, and shared jitter configuration. This applies equally to GET, status writes, and `WriteUnknown` confirmation reads.

## 6. Configuration

| Flag | Default | Description |
| --- | --- | --- |
| `--runner-heartbeat-timeout` | `2m` | Allowed time without a new heartbeat since the last persisted heartbeat |
| `--runner-startup-grace-period` | `5m` | Maximum startup time before a newly created Runner sends its first heartbeat |

Both durations must be positive, and `Config.MaxRetries` must be nonnegative. The default Runner heartbeat interval is 30 seconds; `2m` tolerates several missed heartbeats and brief network disruptions. Production heartbeat timeout should substantially exceed the normal heartbeat interval.

The fast retry limit comes from `--controller-max-retries`. Slow backoff is passed to BaseController through `InitContext.Config`, without duplicating it in the business Config. Startup wiring belongs in `cmd/controller-manager`; Runner Controller neither reads flags nor depends on `options.ManagerOptions`. Tests inject clock, jitter, and BaseController options to validate timing boundaries; this document does not duplicate constructors.

There is no independent polling interval. Events calculate `RequeueAfter` from object timestamps, subject to the safe timer cap in section 4.2. After restart, the initial List recalculates remaining time rather than restarting the heartbeat timeout.

## 7. Permissions

Minimum permissions:

```text
runners:        get, list, watch
runners/status: update
```

No Runner create, ordinary-object update/patch/delete, Job, or other business-resource permissions are required. Controller Manager accesses ebs-apiserver directly. Its service identity must be isolated from Runner agent identities and must not reuse a Runner token.

## 8. Logs and Metrics

Key logs consistently include:

```text
controller=runner key=<runner> uid=<uid> resourceVersion=<rv> reason=<reason>
```

Recommended metrics:

```text
runner_controller_heartbeat_checks_total
runner_controller_heartbeat_timeouts_total
runner_controller_offline_updates_total
runner_controller_status_update_conflicts_total
runner_controller_status_update_unknown_total
runner_controller_future_heartbeat_total
runner_controller_invalid_timestamp_total
```

Do not use Runner names as metric labels, to avoid high cardinality. Put object-specific details only in structured logs.

## 9. Restart and Availability

Runner Controller keeps no process-local business health observations. BaseController may retain slow-backoff counters for transient retries, but these do not affect health deadlines; losing them on restart does not change the business deadline. All deadlines derive from persisted objects:

- Restart does not reset the heartbeat timeout.
- Already overdue Runners in the initial List immediately enter authoritative confirmation.
- Runners not yet overdue are scheduled for their remaining time.

Currently, Controller Manager supports only one active instance. Runner status resourceVersion protection does not establish multi-replica safety for all controllers. See [Controller Manager](controller-manager.md#security-and-operational-boundaries) for deployment boundaries.

Runner Controller needs no custom `HealthChecker`. The Manager's default ping checker is sufficient to represent worker lifecycle. Runner existence, Offline status, and transient API failures are business states and must not fail process `/healthz`. Shared Source synchronization and staleness remain the responsibility of Manager `/readyz`.

Before upgrading or rolling back, check Runner heartbeat fields, phase, and instanceID identity semantics. Timeout changes recalculate deadlines from the same persisted heartbeat; assess the combined effect of network jitter and the Job offline grace period. The controller does not evict containers, automatically delete Runners, or directly terminate Jobs.

## 10. Test Requirements

Unit tests must cover at least:

- Accurate `RequeueAfter` before the deadline for a Runner with a heartbeat.
- Immediate expiration at `now == deadline`, without negative durations or extra waiting.
- A 24-hour cap on an individual `RequeueAfter` for far-future timestamps, while rechecks retain the original deadline and never mark Offline early.
- Permanent object errors for deadline overflow or years outside RFC3339 range, without entering the delaying queue.
- Consistent cache, authoritative, and unknown-outcome assessments after UTC normalization and monotonic-component removal.
- Creation time and startup grace for zero-heartbeat Runners.
- No status write when both heartbeat and creationTimestamp are absent.
- Permanent errors without status writes for empty or unknown phases.
- Immediate completion for Offline, Evicted, or deleting Runners.
- No Offline write when the cache is overdue but authoritative GET contains a new heartbeat.
- Reconciliation of the new object when cached and authoritative UIDs differ.
- Modification of only phase, preserving all other fields, when the authoritative object remains overdue.
- Rereading after a heartbeat causes Conflict before the controller PUT.
- Acceptance of changed resourceVersion and server metadata in successful responses, but `WriteUnknown` confirmation for changes to spec or any status field other than phase.
- `WriteUnknown` confirmation outcomes: already Offline, recovered, still overdue, and failed GET.
- Classification of 401/403, 429, 5xx, network errors, and abnormal successful responses.
- Slow backoff after fast retry exhaustion, capped exponential delay during continued failure, and cleared slow state after successful recovery.
- Enqueue behavior for Add, UID replacement, deletion timestamp, phase, heartbeat, same-resourceVersion resync, and no enqueue for unrelated-field-only changes.
- Internal-error reporting without enqueue for Update type mismatches, nil objects, changed names, or empty names; no enqueue for Delete.
- Deadline reconciliation triggered by FakeClock advancement, without real sleeps.
- No data races under `go test -race` with concurrent Runners and duplicate events for one key.

Integration tests must cover at least:

1. A continuously heartbeating Runner is never marked Offline.
2. Stopping the Runner agent leads to Offline after the heartbeat timeout.
3. Scheduler stops selecting the Runner after the Offline event.
4. Job Controller subsequently marks a bound Running Job Failed according to its own grace period.
5. A heartbeat restored before the controller write prevents incorrect overwrite through resourceVersion conflict or authoritative GET.
6. Restarting Controller Manager does not grant an already overdue Runner a fresh timeout window.
7. After the agent recovers and reports a new heartbeat, it can restore Offline to a valid running state.
