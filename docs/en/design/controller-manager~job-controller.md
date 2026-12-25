# Job Controller Design

[中文](../../zh/design/controller-manager~job-controller.md) | English

## 1. Role, goals, and non-goals

Job Controller handles Job control-plane convergence and historical-object reclamation within controller-manager. Scheduler binds Jobs to Runners; Runner handles execution, timeouts, logs, and artifact sealing. Job Controller converges stranded bound Jobs whose execution agent is unavailable, and deletes or archives then deletes terminal Jobs beyond their retention period. By default, archival is followed by deletion of OldJob and its data.

Responsibilities:

- Watch Job and Runner changes.
- Identify nonterminal Jobs bound to deleted or explicitly Offline Runners.
- After an offline grace period and renewed confirmation, mark stranded Jobs Failed.
- Process Succeeded, Failed, and Aborted Jobs once their retention period expires (7 days by default). Archive then delete by default, or optionally archive and retain OldJob. A [Project retention period](#job-retention) can set a cleanup deadline.
- Make updates idempotent and defer to the latest apiserver object during concurrent updates.
- Expose structured logs and metrics.

Boundaries:

- Preserve the Runner binding. Lost Jobs converge directly to failure without automatic rescheduling, avoiding concurrent builds while the old Runner may still be executing.
- Runner Controller owns Runner health; the respective controllers aggregate Build and BuildInfo state.
- Archive through apiserver, never directly through ES. This controller calls Artifact Manager for Job/OldJob data cleanup and retains recovery entry points through finalizers. Build Controller only initiates child deletion and waits.

Job/OldJob finalizers and archival handoff follow the [apiserver deletion and archival protocol](ebs-apiserver.md#job-archival-and-deletion-ebs-oldjobs). Upper-level business workflows must stop uploads and drain input consumers. This controller adds no Runner-stop acknowledgment protocol.

## 2. Dependencies and component boundaries

Job Controller uses the existing controller-manager framework. Its implementation is organized as follows:

```text
backend/controller-manager/pkg/controllers/job/
  controller.go       # Initialization, event registration, and enqueueing
  reconciler.go       # Runner loss, safe deletion, and write confirmation
  history.go          # Startup and daily paginated cleanup loop
  lifecycle.go        # Deleting-object polling, archival handoff, OldJob cleanup
  client.go           # Typed API adapter
  index.go            # runner -> Job Key reverse index
  metrics.go
```

Dependencies:

```text
Job Watch Source ---------> Job Controller queue
                                  |
Runner Watch Source ------> runner -> jobs index
                                  |
                                  v
                         Job status subresource

Daily history scan -------> paginated Job List -------> start deletion or archive
Lifecycle polling --------> scoped work queue --------> archive / data cleanup / finalizer completion
```

Job and Runner support watch. Create and share Sources through WatchSourceFactory. Register handlers before Manager.Run; never register them after controller startup. Manager starts workers only after every Source completes initial synchronization, so Sync may rely on both local caches having completed their initial List.

Live Job List/Watch uses `status.phase!=Succeeded,status.phase!=Failed,status.phase!=Aborted`, caching only nonterminal objects. Daily paginated scans select expired history. Independent lifecycle polling (5.4) discovers deletion and registered archival, enqueueing candidate identities without adding complete historical objects to informer caches.

The initializer retains both source.CachedSource instances returned by the Factory:

```go
type Controller struct {
    jobs    source.CachedSource
    runners source.CachedSource
    clock   clock.Clock
    // Queue, reverse index, and grace-period state omitted.
}
```

Use k8s.io/utils/clock. The production initializer injects clock.RealClock{}; tests inject clocktesting.FakeClock. Business code must not directly call time.Now(), time.Since(), or time.Until().

Job lookup uses `{namespace}/{name}` with jobs.GetByKey; cluster-scoped Runner lookup uses `{runnerName}` with runners.GetByKey. CachedSource already returns deep copies, but the controller must still assert the object type and return an internal error on mismatch. Do not assert a concrete source type to obtain its informer or Indexer.

Workers start after cache synchronization. If GetByKey nevertheless returns source.ErrCacheNotSynced, retry as a transient error with rate limiting; do not fall back to direct API List. Authoritative GET before writing serves a different purpose and remains required by section 5.

Declare a package-local typed client whose adapter combines the common API client and Artifact Manager client. The common client need not acquire Job-specific business types. Provide methods for:

- Paginated projected queries for expired candidates and deleting Job/OldJob objects.
- GET Job, OldJob, and Runner; update Job status; DELETE terminal Job or OldJob with UID/resourceVersion preconditions.
- Invoke Job archive, recover persisted intent, GET archive identity/phase, and update lifecycle state through finalizers subresources.
- DeleteJobData, selecting the service from the object's frozen instance annotation, exclusively in cleanup rather than archival branches.

The typed client validates GET response types, path identity, UID, and resourceVersion. Controllers do not repeat structural validation; they check candidate UID, current state, and business preconditions. UpdateJobStatus must validate a non-nil success response, matching UID, and nonempty resourceVersion. For Runner-loss writes it also verifies phase=Failed, unchanged runner, and unchanged stage. Any anomalous success response becomes WriteUnknown.

ArchiveJob sends UID/resourceVersion preconditions without a Job body. Success and unknown-outcome handling follow 5.3. Source Job and OldJob lifecycle metadata/resourceVersion differ, so whole-object equality is not valid confirmation. Use complete live GET responses, not projections. The persisted apiserver migration record is authoritative for archival identity and the frozen business snapshot.

DeleteJob requires both UID and resourceVersion; expose no unconditional deletion. GET preserves standard Kubernetes read errors. Apiserver write errors expose Outcome as below while retaining apierrors.IsConflict, IsNotFound, IsUnauthorized, IsForbidden, and IsTooManyRequests classification. DeleteJobData follows the [Artifact Manager Job-data deletion contract](artifact-manager.md#103-synchronous-job-data-deletion); do not disguise its errors as apiserver WriteError.

```go
var writeErr *apiserver.WriteError
if errors.As(err, &writeErr) {
    outcome := writeErr.Outcome
}
```

### 2.1 Field ownership

Several components update Job status. Use ownership to constrain conflicts: send the complete latest status to /status, changing only owned fields.

| Component | Owned Job status fields/transitions |
| --- | --- |
| Scheduler | Sets phase=Running and runner=<name> when binding |
| Runner | Sets stage, startTime, endTime, message, and terminal phases from normal execution |
| Job Controller | On Runner loss only: phase=Failed, endTime, and message; preserve current stage |

Job Controller never changes runner or startTime. Lifecycle handling removes only Job's archive or OldJob's cleanup finalizer, without changing spec/status or other finalizers. Callers first abort nonterminal Jobs, confirm a terminal phase, then delete. Job Controller does not call abort. Jobs carry the archive finalizer from creation.

Terminal phases are:

```text
Succeeded | Failed | Aborted
```

Job Controller never updates terminal Job status. Historical cleanup follows the daily scan in 5.2.

## 3. Events and local indexes

### 3.1 Queue key

The Job Controller uses one work queue keyed by `{action}/{project}/{name}`. The first segment selects the action. Unknown actions, empty segments and incorrect segment counts are permanent errors.

| Action | Enqueued by | Processing |
|---|---|---|
| `running` | Job and Runner events | Check whether a running Job has lost its assigned Runner |
| `archive` | Job deletion marker or lifecycle poll | Archive the Job, request OldJob deletion if required, and finalize the source Job |
| `cleanup` | Lifecycle poll | Delete artifacts and logs for a deleting OldJob and remove its cleanup finalizer |

The action distinguishes queue entries and their retries only. The Job cache, Runner reverse index and Runner-loss observations still use `{project}/{name}`. Project names never determine the action. Queue keys omit the UID; writes still check the latest UID and `resourceVersion` to avoid modifying a replacement Job with the same name.

### 3.2 Job events

- Live processing, enqueueing, and reverse indexing share one predicate: not deleting, phase=Running, and nonempty status.runner.
- Add indexes and immediately enqueues an eligible Job.
- Update maintains the index from the new object. Leaving scope clears index and grace-period state. Reevaluate enqueueing on UID, phase, runner, endTime, deletion-state changes, or informer resync; unrelated changes do not repeatedly enqueue.
- Jobs marked for deletion are enqueued for `archive`, not Runner-loss processing.
- Delete removes index and grace-period state without an API write. Leaving the nonterminal selector also produces a delete event; this does not imply physical API deletion.

Handlers only check types, maintain indexes, and enqueue. They neither call external APIs nor execute state machines.

### 3.3 Runner events

Maintain a concurrency-safe `runnerName -> set(JobKey)` reverse index. Relevant Runner phase, UID, or deletion changes enqueue associated Jobs. Online heartbeats do not enqueue associated Jobs. A heartbeat change on an Evicted Runner enqueues its Jobs so the controller can clear the grace period when the Runner recovers.

Handle informer tombstones. Store string keys, not mutable Job pointers, in index sets.

### 3.4 Periodic resynchronization

Watch resync recovers missed events but does not replace grace-period RequeueAfter. An independent scan drives historical cleanup; do not retain delayed entries for every terminal Job. Rescan after restart.

## 4. State decisions

### 4.1 Eligible Jobs

Runner-loss handling requires all of:

```text
status.phase == Running
status.runner != ""
metadata.deletionTimestamp == nil
```

Scheduler owns Pending Jobs. Skip terminal Jobs; do not issue new status writes for deleting Jobs.

### 4.2 Runner availability

| Runner state | Action |
| --- | --- |
| Exists, Online | Leave Job unchanged; clear local grace-period observation |
| Evicted with a fresh heartbeat | Continue existing Jobs, clear grace observations, and recheck at the heartbeat deadline |
| Evicted with an expired heartbeat | Start or continue grace without changing eviction status |
| Exists, Offline | Start or continue the grace period |
| Absent | Start or continue the grace period |
| Recreated with the same name and Online | Treat the logical Runner as recovered; leave Job unchanged |

The initial design explicitly accepts name-only binding. Job.status.runner contains only a name, treated by Scheduler, Runner, and Job Controller as stable logical identity. Job Controller does not store or compare Runner UID for binding decisions. An Online Runner reappearing under the same name during the grace period counts as recovery even with a new UID.

This cannot distinguish reregistration from a different execution instance reusing the name, and cannot guarantee that the latter will not take over old Jobs. This intentionally accepted consistency boundary resembles ordinary Kubernetes Pods binding Nodes through spec.nodeName; it is not a temporary-cache defect.

Operations must keep Runner names logically stable. While old Running Jobs remain nonterminal, do not assign the name to an instance unauthorized to recover them. Use a new name when replacing an instance that must not take over old Jobs. Future instance-level isolation would require runnerUID in Job status and joint enforcement by Scheduler binding, Runner authentication, and Job Controller. It is not implemented in the initial version.

### 4.3 Offline grace period

The grace period defaults to five minutes (`--job-runner-lost-grace-period=5m`). Record the first observation of a missing or Offline Runner, or an Evicted Runner whose heartbeat has expired.

```go
type LostRunnerObservation struct {
    JobUID   types.UID
    Runner   string
    FirstSeen time.Time
}
```

This state is in memory under a controller lock:

- Discard it when Job UID or runner changes.
- Discard it immediately when Runner recovers.
- Before expiry, return ReconcileResult{RequeueAfter: remaining}.
- At expiry, perform authoritative confirmation under section 5.

The grace period absorbs normal Runner restarts and temporary watch inconsistency. Runner Controller persists Online heartbeat loss as Offline. For Evicted Runners, Job Controller preserves eviction and checks the same --runner-heartbeat-timeout (default 2 minutes), falling back to creation time and --runner-startup-grace-period before the first heartbeat. Only after expiry does the Job loss grace period (default 5 minutes) begin. Missing both timestamps returns an error rather than authorizing failure.

Restart loses FirstSeen and can restart the grace period, including for an absent Runner. This delays failure convergence rather than incorrectly terminating a still-running Job; the initial version accepts that tradeoff. Persisting exact deadlines across restarts would require a Job Condition, not inference from process-local time.

### 4.4 Time source

All active time decisions use the injected clock.Clock:

- FirstSeen uses clock.Now().
- Runner-loss endTime uses the same now captured for that reconciliation.
- Grace/retention deadlines and RequeueAfter derive from this Clock.
- Existing Job endTime is persisted business data: read it without overwriting it with local time.

Call clock.Now() once at the start of Sync and reuse now for all comparisons and new timestamps. API-write duration does not refresh this cycle's time; the next reconciliation captures a new value. Persist UTC via metav1.NewTime(now.UTC()).

```text
lostDeadline = firstSeen + gracePeriod
globalDue    = endTime + historyRetention
remaining    = deadline - now
```

remaining <= 0 means expired; do not call AddAfter. Forward wall-clock jumps can advance processing and backward jumps can delay it. This is accepted because GC compares persisted endTime. Tests advance FakeClock rather than sleeping.

## 5. Reconcile flow

Three entry points have distinct responsibilities. Do not turn the daily scan into a complete history cache or perform cleanup in event callbacks.

| Entry | Decision | Follow-up |
| --- | --- | --- |
| Job/Runner Watch | Has a nonterminal Job lost its Runner? | Authoritatively confirm after grace, then write Failed |
| Startup/daily history scan | Check terminal Jobs and labeled OldJobs for expiry | Register deletion/archive intent; no direct data cleanup |
| Lifecycle polling | Is registered deletion/archival incomplete? | Archive handoff, OldJob data cleanup, finalizer convergence |

### 5.1 Runner-loss convergence

For one queue key, Sync(ctx, key) proceeds as follows:

1. Read Job cache. If absent, clear index/observation state and succeed.
2. Deep-copy and check eligibility (section 4); otherwise clear the observation and succeed.
3. Read job.status.runner from Runner cache.
4. If available, clear the observation and succeed. For Evicted Runners, return RequeueAfter at the heartbeat deadline so expiry is detected even without further events.
5. If absent/Offline or Evicted with an expired heartbeat, establish or reuse the observation for this Job UID and Runner.
6. Before expiry, return ReconcileResult{RequeueAfter: remaining}, nil. Scheduled reentry is not an error and does not increase rate-limit counts.
7. After expiry, GET the latest Job from apiserver; never write cached status directly.
8. Recheck name, namespace, UID, deletionTimestamp, phase, and runner. Stop if terminal, replaced, no longer Running, or rebound.
9. Check the latest Runner cache again and stop if recovered. If still unavailable, GetRunner from apiserver is mandatory before Failed: Online or Evicted with a fresh heartbeat means recovery; Offline, Evicted with an expired heartbeat, or 404 permits the update; 401/403 returns PermanentError and logs authentication/authorization failure; 429, 5xx, timeouts, or other failures to obtain authority return errors under the matrix in 6.4.1, without updating Job.
10. Deep-copy the latest Job, preserve unowned status, and change only:

```yaml
status:
  phase: Failed
  stage: <preserve the current execution stage>
  endTime: <UTC time from clock.Now() at the start of this Sync>
  message: "runner <name> is unavailable after 5m grace period"
```

11. Update /status with resourceVersion.
12. On success, clear the observation and record logs/metrics. Conflict immediately requeues to reread; transient errors use framework rate-limited retries.

message is a stable user-facing summary. Do not append low-level HTTP errors or overwrite Runner diagnostics on already-terminal Jobs. Logs may carry more detail.

### 5.2 Historical Job cleanup

A separate serial loop scans at startup and waits 24 hours after each round. It scans Succeeded, Failed, and Aborted Jobs in order, then OldJobs with a retention label. Each stage reads its own pages of up to 500 objects, projects only `metadata,status.phase,status.endTime`, and releases each page without using the nonterminal Watch cache.

When a continuation token expires (HTTP 410), retry that page once from the same position using the new `metadata.continue` in the error response. Each successful page allows another recovery on a later page. Resuming can change the snapshot, so the controller rechecks each candidate before writing. The next scan picks up missed objects. A missing replacement token, a repeated token within a stage, consecutive expirations, or another List error ends only that stage. The controller runs the remaining stages and reports errors together at the end of the round. Cancellation stops the scan immediately.

1. Select expired objects using [Project and global retention rules](#job-retention). Log missing endTime; never substitute creation time.
2. Deleting objects belong to lifecycle reconciliation. Do not register new intent. Every Job has an archive finalizer by default; its presence does not mean archival has started.
3. GET and recheck namespace/name/UID, terminal phase, endTime, deletion state, and deadline.
4. In delete mode, DELETE Job with latest UID/resourceVersion to register action=delete. Archival precedes OldJob data cleanup. The scan never removes files directly.
5. In archive mode, invoke archive to register action=retain and migrate under 5.3. Retain OldJob/artifacts; do not finish migration with ordinary Job DELETE.
6. Definite 404 ends the old candidate. Log other errors and continue. Unknown retains diagnostics/metrics without an extra confirming GET or replay that round. Lifecycle polling recovers registered intent from fresh state. Unregistered candidates wait for the next daily scan, which GETs and revalidates before building a new request. The scan returns errors, not queue retry results.

`--job-history-gc-enabled=false` stops only daily expiry selection, not Runner-loss handling or accepted deletion/archival. Changing history-action affects new candidates, not registered action. A later explicit DELETE may upgrade retain to delete under apiserver's contract. Use Manager context and wait for the local loop on shutdown; cancellation does not prove remote non-execution.

#### Project retention and global policy <a id="job-retention"></a>

Use the **label** `ebs.io/job-retention-period` frozen from the [Project annotation](data-models.md#project-job-retention) without rereading Project. Capture `now` once per scan. Compute `projectDue = status.endTime + label duration (h or d)`. Archival preserves this deadline. An object becomes eligible at `now >= deadline`; processing waits for a scan and the safety checks below.

Use the first matching row. Hourly periods use the same daily scan without additional timers.

| Object | Condition | Action |
| --- | --- | --- |
| Job | `projectDue` reached, including a tie with the global deadline | Conditional Job DELETE registers `delete`; archive before cleanup |
| Job | `globalDue` reached, Project deadline absent or still in the future | Follow `--job-history-action`: `archive` migrates and retains; `delete` continues through deletion |
| OldJob | `projectDue` reached and migration for the same UID is `Transferred` | Conditional OldJob DELETE without rearchiving |
| Other | No match | Retain; unlabeled OldJobs never expire automatically |

With `168h + archive`, `30d` means archive after 7 days and clean up 30 days after the original end time. With `3d`, start deletion after 3 days. In global `delete` mode, the earlier deadline wins. Explicit and cascading Build deletion do not wait for retention.

**Selection and safeguards:**

1. Continue paging through all terminal Jobs to include unlabeled global candidates. Separately page through `GET /apis/ebs/v1/oldjobs?labelSelector=ebs.io/job-retention-period` with the same pagination and failure rules. Request only `metadata,status.phase,status.endTime`. The selector tests existence; the controller compares deadlines. Disabling history GC stops both expiry scans.
2. Skip deleting objects, nonterminal phases, and missing or invalid endTime. Warn and retain on malformed labels. Before writing, GET and recheck identity, label, and deadline. Use the target's latest UID/resourceVersion. Do not delete an OldJob while migration is incomplete.
3. Before automatic archival or deletion, use `ebs.io/build-name` to verify that both Build and BuildInfo are terminal so status backfill no longer needs the source Job. For non-single builds, also require RpmRepo `release.phase` Ready, Failed, or Skipped and no `repository.transition` or `release.transition`. Read only required fields. Defer to cascading cleanup for deleting parents. Retain and log missing state, read errors, or unconfirmed drain. Terminal state does not replace the stopped-writer prerequisite in 5.4.
4. Reuse intent recovery and finalizers in 5.3 and 5.4. The scan never deletes ES documents, artifacts, or logs directly and never deletes Builds, process repositories, or releases.

### 5.3 Archival reconciliation and recovery

The archive finalizer protects source migration before deletion; it indicates neither started archival nor permission to clean data. Action, frozen snapshot, and upper-level write-quiescence requirements follow [apiserver archival](ebs-apiserver.md#job-archival-and-deletion-ebs-oldjobs).

1. Process deleting source Jobs carrying archive. If only other finalizers remain, wait for their owners. If finalizers are empty but the source still exists, validate archival and use the controlled finalizers endpoint to finish physical deletion. Removing the finalizer and deleting the body are separate writes. GET the latest source and migration record; confirm UID/action. Missing records violate the contract; never infer retain/delete from deletionTimestamp.
2. Verify terminal phase and nonzero endTime before requesting archival. Apiserver rejects nonterminal deletion; callers must abort and confirm terminal state first. Log and retain anomalous nonterminal deleting objects without automatically aborting. Upper layers ensure writing has stopped. Parent Build deletion/absence must not block archival required for deletion.
3. Invoke archive to freeze or recover the same snapshot; confirm ES create-only persistence and matching content. Keep source protection. This branch never calls DeleteJobData.
4. Read the latest action. retain keeps OldJob; delete conditionally DELETEs the matching-UID OldJob. After confirmed acceptance, finish the source in the same round. Do not repeat deletion if OldJob is already deleting. Read failure, identity mismatch, or unconfirmed deletion stops progress and retains the source.
5. Use this round's source UID/resourceVersion with the controlled finalizers endpoint to remove archive while preserving other entries. Do not substitute OldJob's version or send another ordinary Job DELETE. If a concurrent DELETE upgrades retain to delete, stale source completion must conflict and retry so OldJob deletion is not missed.
6. Wait for actual source disappearance. Persisted OldJob deletion continues under 5.4, including after restart following source removal.

| Result | Handling this round |
| --- | --- |
| Complete 200 with a client-validated archive response | Immediately requeue; reread persisted migration state, retain/mark OldJob according to latest action, and advance source finalization |
| Source Job 404 | Stop modifying the source; only the persisted migration result can confirm archival |
| Conflict | Discard the old version, reread, and recover the same intent |
| WriteRejected permission/input/contract error | Alert and retain archive; future polling permits recovery after repair |
| Transient error, including transient WriteNotSent | Back off; never fall back to direct deletion |
| WriteUnknown or anomalous success | Next round rereads source and migration phase and recovers the same snapshot if needed; keep archive until confirmed |

Server-side snapshot freezing, create-only writes, and UID/content checks provide idempotency. Before cleanup, upper layers must ensure all archival writes and retries have finished; client timeout or source absence does not prove in-flight work has drained. No ES deletion receipt is retained. Restart resumes the original intent rather than replacing its snapshot under a changed GC policy.

Parent Build deletion closes admission for new retain requests but permits deletion-required archival and recovery of existing migrations. BuildInfo Controller waits for Job and OldJob disappearance without bypassing cleanup. Build Controller waits only for BuildInfo deletion, without handling Job/OldJob across ownership levels. See [Build deletion](controller-manager~build-controller.md#57-build-deletion-and-derived-api-resource-cleanup) for producer shutdown/draining.

<a id="64-oldjob-数据清理"></a>

### 5.4 OldJob data cleanup

Same-name Jobs and OldJobs use separate `archive` and `cleanup` entries with independent retries. Each action reads the corresponding object directly from the API server and checks its deletion marker before proceeding.

Scan at startup and 10 seconds after each polling round; the interval is an internal constant. Separately page through Job/OldJob objects with nonempty deletionTimestamp, 500 per page, metadata only. Both migration entry points mark the source deleting, so no whole-history archive-finalizer/terminal-phase scan is needed. Keep no full history cache and register no OldJob Watch. Query failure restarts from the first page next round without affecting queued objects.

1. GET the current resource and verify UID. Absence/replacement ends the old cycle. Deleting Jobs go only to 5.3, never file cleanup.
2. Process OldJob only when deleting and carrying cleanup. Without the owned finalizer, do not take over other cleanup. Job carrying cleanup or OldJob carrying archive is a contract violation: retain and alert.
3. Upper layers must stop uploading/signing and drain materialization and other input consumers. Terminal Job state—especially Aborted/RunnerLost—does not prove containers or in-flight uploads have stopped. There is no separate stop-acknowledgment field; deleting files is not a way to abort work.
4. GET archive and confirm same-UID migration phase Transferred: archival confirmed and source absent. Upper layers must ensure archival writes/retries have finished. Missing records, read failures, or incomplete transfer retain the object; source GET 404 alone never authorizes cleanup.
5. Resolve the instance using frozen ebs.io/artifacts and Config/services, then call [Artifact Manager Job-data deletion](artifact-manager.md#103-synchronous-job-data-deletion). Only complete 204 confirms completion. Unknown may repeat the idempotent DELETE; HTTP 404 is not a successful data-absence receipt.
6. After cleanup, call finalizers using this round's UID/resourceVersion. The server rechecks deletion and migration completion. Conflict/Unknown requires fresh GET next round; repeating idempotent cleanup is allowed. Do not merely replace the version and replay the old object.
7. Preserve other finalizers, business status, and instance ownership. Do not delete process/release repositories or current. Cleanup followed by API-update failure may temporarily leave the API object without files; repeat cleanup next round.

Confirmed archival returns Requeue=true for an immediate reread. Confirmed OldJob deletion intent allows source completion in the same round (5.3). Waiting for source disappearance, other finalizers, or completed cleanup returns an empty result and relies on periodic scans, not a universal 10-second delayed requeue. Transient failures retain queue backoff and valid Retry-After. Permanent permission/contract errors alert and preserve finalizers; polling allows recovery after repair. One Job's failure does not block others. Log intent acceptance, successful data cleanup, and actual API deletion separately: DELETE 2xx is not final cleanup.

Stopping writes remains an upper-layer prerequisite. Artifact Manager's idempotent DELETE does not isolate uploads. OldJob is eventually physically deleted; there is no isolation guarantee against late archival or uploads.

## 6. Concurrency and consistency

### 6.1 Per-key serialization and shared state

BaseController allows only one worker per queue key at a time; different Jobs may run concurrently. Source handlers and workers still share the reverse index and observation map. Protect each with an RWMutex; never perform API calls or blocking queue operations while holding the lock.

### 6.2 Optimistic concurrency

Job, Runner, and upper-level controllers may update objects. Job Controller must:

- GET the latest Job before writing.
- Update /status with the latest resourceVersion.
- Change only its three owned fields on a copy.
- Treat Conflict as precedence for current state: requeue rather than overwrite.
- Treat 404 as successful completion because the object is gone.
- Treat 401/403 as permanent for this reconciliation. Log and count authentication/authorization failures without rate-limited retries for that object. Wait for resync, a new event, or restart after configuration repair. One authentication failure does not change controller health.
- Confirm network timeouts/unknown outcomes through GET before constructing another status request. An already-Failed Job means convergence; otherwise reevaluate the latest object.

### 6.3 Races with Runner

Runner may finish as grace expires. resourceVersion ensures that at most one concurrent update based on the same old version succeeds:

- Runner writes terminal state first: Controller conflicts, reads terminal state, and stops.
- Controller writes Failed first: a conforming Runner rereads after conflict and stops on terminal state; it must not change Failed back to Running or Succeeded.
- Runner recovered but its Watch event is delayed: mandatory authoritative GET after grace prevents failure caused solely by stale cache.

A race remains between Runner GET and Job status update. Runner may recover after GET confirms the Runner is unavailable but before the Controller successfully writes Failed. GET eliminates stale-cache decisions; it is not a transactional precondition linking Runner state to the Job write, and does not guarantee unavailability at the instant of writing.

Once Failed is persisted, recovery cannot revert it. Do not GET Runner after writing and compensate the Job, or reschedule automatically: the controller cannot prove the old execution stopped. If Runner recovery is observed after a status Conflict, reconcile current Job/Runner state without overwriting concurrent results.

Eliminating this window would require an apiserver transition endpoint that atomically validates Runner identity, phase, or version. More client GETs cannot create that transaction.

See [Job abort](ebs-apiserver.md#explicit-job-abort) for terminal-status protection. Recheck Job before RunnerLost writes and during Conflict/Unknown handling; terminal state preserves its original reason and endTime. Deletion does not abort; terminal preconditions follow 5.3.

### 6.4 Complete error matrix

Never infer outcomes from error strings. Return the queue results defined in 6.5 rather than manipulating workqueue directly.

#### 6.4.1 Cache reads and GET

| Call/result | Handling |
| --- | --- |
| Job cache miss | Clear index/observation for the key; succeed |
| Runner cache miss | Start/continue grace only; authoritative GET remains mandatory at expiry |
| Cache ErrCacheNotSynced | Transient error; AddRateLimited |
| Wrong cache type/internal invariant violation | Internal transient error and metric; AddRateLimited |
| Valid Job GET 2xx with object, UID, resourceVersion | Continue with returned object |
| Valid Runner GET 2xx with name, UID, resourceVersion | Check the returned phase and, for Evicted Runners, the heartbeat or startup deadline |
| Job GET 404 | Job absent; succeed |
| Runner GET 404 | Authoritative absence; Failed is permitted after grace |
| GET 401/403 | PermanentError; count authentication/authorization failure without changing health |
| GET 408, 429, or 5xx | Transient; AddRateLimited. Reads do not use WriteError's RetryAfter branch |
| GET 409, 410, 412, 422, other 4xx, or final 3xx | PermanentError; record unexpected read-protocol failure |
| GET network timeout, EOF, reset, temporary DNS/TLS error | Reads have no write side effects; transient AddRateLimited |
| GET 2xx with empty/undecodable/wrong-type response or missing UID/resourceVersion | Internal transient error; record unexpected-read-response and AddRateLimited |
| Manager context canceled | Return the context error unchanged; BaseController stops workers without requeueing |

Only a valid Runner response with enough information to determine availability or a 404 can establish Runner availability. Read errors and missing timestamps required for eviction checks prevent a Job status update.

#### 6.4.2 Definite write responses

This table concerns live Job status updates. Non-2xx entries are WriteRejected. History scans return errors and continue under 5.2; registered deletion/archival recovers under 5.3–5.4.

Use [common write-error classification](controller-manager.md#51-common-error-routing-and-business-confirmation) for rejections without business-specific handling. Call-site differences are:

| HTTP result | Status update handling |
| --- | --- |
| Complete 2xx passing response validation | Clear observation, record success logs/metrics, succeed |
| 2xx with empty/undecodable/invalid success object | WriteUnknown; follow 6.4.4 |
| 404 | Job deleted; succeed |
| 409, 412 | Requeue=true; GET and recompute next cycle |

2xx succeeds only after the typed-client checks in section 2. HTTP 1xx, truncated responses, and anything that cannot establish a complete 2xx are WriteUnknown.

#### 6.4.3 WriteNotSent

Follow [common write-error classification](controller-manager.md#51-common-error-routing-and-business-confirmation) for deterministic local errors versus provably unsent transient errors. Do not parse error strings. Without proof of non-transmission, use 6.4.4; cancellation does not justify relabeling the request NotSent.

#### 6.4.4 WriteUnknown and confirmation reads

WriteUnknown includes possible transmission followed by timeout, EOF, reset, truncation, anomalous 2xx, and any error not provably NotSent/Rejected. Confirm before doing anything else; never replay the request object unchanged.

If Manager context is canceled, return its error without starting confirmation during shutdown. Initial List and normal reconciliation after restart recover unconfirmed writes. The client must still classify the original write factually as WriteUnknown, not NotSent.

After unknown status writes, GET Job:

| Confirmation | Handling |
| --- | --- |
| 404 | Job gone; succeed |
| Same UID, already Failed | Converged; clear observation and succeed |
| Different UID | Original gone and replaced; succeed without updating replacement |
| Same UID but terminal, no longer Running, rebound, or deleting | Succeed according to current state; do not overwrite |
| Same UID and still eligible for Runner-loss handling | Requeue=true; next cycle repeats Job GET and mandatory Runner GET, then builds a fresh request using the latest resourceVersion |
| GET failure | Apply 6.4.1 strictly |

Historical-delete Unknown recovers through scanning/polling under 5.2, not this immediate status-confirmation flow. If confirmation GET fails, return that read error while retaining the original WriteUnknown in log context. Inability to confirm does not imply write failure.

#### 6.4.5 Client contract violations

Apiserver writes should return *apiserver.WriteError accessible through errors.As. Conservatively treat a plain error as unknown: status writes confirm under 6.4.4; history scans log and defer to later scans; lifecycle retries reread source and migration state. Typed clients wrap `(nil, nil)` or anomalous success objects as WriteUnknown; controllers do not duplicate response validation.

### 6.5 Errors and retries

This table applies only to live Job reconciliation. History scan errors/retries follow 5.2 and do not enter the BaseController queue.

| Result | Queue behavior |
| --- | --- |
| Absent, no work, or terminal with GC disabled | ReconcileResult{}, nil; BaseController Forget |
| Grace not expired | ReconcileResult{RequeueAfter: remaining}, nil |
| Successful status write or confirmed target state | ReconcileResult{}, nil |
| resourceVersion Conflict | ReconcileResult{Requeue: true}, nil; clear old backoff and reread immediately |
| 429/503 with valid WriteError RetryAfter | Zero Result and original error; BaseController Forget then AddAfter |
| Transient read/write error | Zero Result and transient error; AddRateLimited |
| WriteUnknown | Confirm under 6.4.4, then succeed, immediately requeue, or classify confirmation GET failure |
| Permanent HTTP/input/client error | Zero Result and PermanentError; count classification without changing health |
| Unparseable object/internal invariant violation | Zero Result and error; log and rate-limit. Persistent failures must remain observable |

Exceeding --controller-max-retries must not silently drop the key. BaseController switches to shared slow exponential backoff and continues requeueing. Resync/Watch can wake it earlier but neither replaces slow retries nor clears failure history before successful reconciliation.

Validate static addresses, TLS, and authentication during initialization. Invalid configuration fails Controller Manager startup; do not defer it to a Job reconciliation or express it through HealthChecker.

## 7. Configuration and permissions

| Flag | Default | Meaning |
| --- | --- | --- |
| --job-runner-lost-grace-period | 5m | Grace before failing Jobs when the Runner is absent, Offline, or Evicted with an expired heartbeat |
| --job-history-gc-enabled | true | Scan terminal Jobs and labeled OldJobs for expiry |
| --job-history-retention | 168h | Retention from terminal Job endTime; must be positive |
| --job-history-action | delete | Both modes archive and remove the source. delete also deletes OldJob/data; archive retains them. Other values fail startup |

Validate options even when GC is disabled. Global retention controls the source Job's time in etcd, not an ES archival TTL.

Minimum permissions:

```text
jobs:        get, list, watch, delete
jobs/status: get, update
jobs/archive: get, create  # Migration confirmation and intent recovery
oldjobs:     get, list, delete # Archive confirmation and deletion-intent handoff
jobs/finalizers: update
oldjobs/finalizers: update
builds:      get           # Check completion and deletion before historical cleanup
buildinfos:  get           # Verify completion before historical cleanup
rpmrepos:    get           # Verify drained operations for non-single builds
runners:     get, list, watch
```

The controller neither creates Jobs nor updates Runners. Archive writes use the dedicated subresource. Job DELETE only registers deletion intent; source migration finishes through finalizers. OldJob DELETE hands off delete intent, and only the OldJob branch cleans data.

## 8. Observability

Logs include at least controller, Job key/UID, Runner, previous phase, resourceVersion, grace deadline, and reconciliation outcome. Never log payload, credentials, or full runtimeSpec.

Suggested metrics:

```text
controller_reconcile_total{controller="job",result}
controller_reconcile_duration_seconds{controller="job"}
job_controller_runner_lost_observations
job_controller_runner_lost_failures_total
job_controller_status_update_conflicts_total
job_controller_status_update_unknown_total
job_controller_history_gc_scheduled
job_controller_history_delete_requests_total
job_controller_history_missing_end_time_total
job_controller_history_delete_unknown_total
job_controller_history_archive_confirmed_total
job_controller_history_archive_conflict_total
job_controller_history_archive_unknown_total
job_controller_history_archive_error_total
```

The initial version creates neither Kubernetes Events nor EBS business-event objects and does not depend on EventRecorder. Use stable reasons and metrics:

| Behavior | Log reason |
| --- | --- |
| First Runner-unavailable observation | RunnerUnavailable |
| Recovery within grace | RunnerRecovered |
| Grace expiry and Failed convergence | RunnerLost |
| Accepted expired-Job deletion intent | HistoryJobDeletionRequested |
| Confirmed archival, allowing conditional deletion to proceed | HistoryJobArchived |
| Failed/conflicting/unconfirmed historical candidate | HistoryJobDeferred |

Only the scan layer logs candidate failure, once, with action/key/UID/error; internal handlers update classified metrics. Success logs use the source resourceVersion from that attempt, never a full Job. HistoryJobArchived means archival was confirmed this round, not that a document was newly created. Log deletion success separately.

Rate-limit or aggregate repeated reasons to avoid storms during Runner outages. Events are a separate future capability requiring a Recorder interface, storage, RBAC, aggregation, and write-failure semantics, without changing current reconciliation outcomes.

## 9. Operational boundaries, upgrades, and rollback

Before rolling out Project retention, check existing Project annotations and Job/OldJob labels for key collisions so custom values do not trigger deletion. Deploy API Server validation before enabling label propagation and expiry scans. Removing the Project annotation cannot revoke frozen deadlines. Disable history GC to pause new selections; registered intents still complete.

[API Server](ebs-apiserver.md#job-archival-and-deletion-ebs-oldjobs) defines migration storage atomicity, identity, and Search visibility. This controller rereads persisted intent and advances it, never directly accesses ES, and never equates source absence with completed data cleanup.

Terminal Job state does not prove uploads stopped. Upper layers must stop writers and process-repository consumers. No new execution-stop acknowledgment is added. Permission failures, Artifact Manager outages, or unknown deletion results preserve recovery entry points; never forcibly release finalizers.

After restart, initial List restores nonterminal Job/Runner views; paginated scans and lifecycle polling rediscover history. In-memory grace state cannot replace authoritative GET. Upgrades must verify archive/finalizers endpoints, migration records, and data-deletion contracts. Rollback requires the old version to handle already-registered archival/cleanup. Only one active instance is supported; see [Controller Manager upgrades and rollback](controller-manager.md#upgrades-and-rollback).

## 10. Test requirements

### 10.1 Unit tests

- Runner-loss handling skips Pending, terminal, unbound, and deleting Jobs; lifecycle handling still processes terminal deletion and registered archival.
- Recovery clears the grace period. An absent or Offline Runner starts the grace period and returns the remaining time in `RequeueAfter`.
- Eviction regression tests cover sustained heartbeats beyond the loss grace period, heartbeat expiry followed by grace, recovery through cache and authoritative reads, and scheduled checks without subsequent events.
- FakeClock deterministically drives grace/history GC without real sleep. Each Sync reads Clock once; failure endTime equals that now in UTC.
- If the cache still shows the Runner as unavailable after grace expires, confirm with a Runner GET. A fresh heartbeat clears the observation. Only Offline, an expired Evicted heartbeat, or 404 permits failure. 401/403, 429, 5xx, and unavailable authoritative results never mark Failed and take their specified branches.
- After grace, only owned status fields change. Job UID/runner/phase changes invalidate old observations.
- Job/Runner tombstones are handled correctly; same-name Runner recreation with a new UID still means recovery, without binding-UID branches.
- Job/Runner GET covers 2xx, 404, 401/403, 408/429, all 5xx, other 4xx, network errors, and anomalous 2xx under 6.4.1.
- Status HTTP errors follow 6.4.2. History-delete failure returns only an error and continues candidates, without invalid queue results.
- WriteNotSent distinguishes permanent local, provably unsent transient, and classification-contract failures under 6.4.3.
- Invalid status success fields produce Unknown. Confirmation handles 404, expected Failed, replacement UID, no-longer-eligible state, and still-eligible state correctly.
- GC distinguishes nonterminal, missing endTime, unexpired, and expired Jobs and always uses UID/resourceVersion deletion preconditions.
- Delete WriteUnknown performs no extra GET/replay that round. Polling recovers registered intent; later scans revalidate unregistered candidates.
- Typed clients validate reads/writes and classify invalid successful writes as Unknown; controllers retain business UID/state checks.
- Canceled Manager context starts no Unknown confirmation; restart's initial List permits convergence.
- Disabled GC starts no history scan. Cover startup, 24-hour intervals, pagination, subsequent scans after failures, and cancellation.
- Both delete/archive invoke archival, then respectively delete/retain OldJob; unconfirmed writes retain the source.
- Archive success followed by source-removal failure reenters safely. Lifecycle version changes do not replace frozen snapshots; concurrent scans/restarts preserve conditional deletion.
- Job defaults to archive and OldJob to cleanup without switching finalizer types. Persistent ES failure in either policy retains the source without blocking others.
- Multiple workers and go test -race reveal no index/observation-map races.

### 10.2 Integration tests

- Initial List containing Running Job and Offline Runner converges.
- Recovery within grace leaves Job Running. Delayed Watch recovery with stale Offline cache is corrected by authoritative Runner GET.
- Explicitly accept recovery between authoritative Offline GET and status write: Job may become Failed, and a conforming Runner never reverses terminal state.
- Same-name Runner recreation with a different UID within grace counts as recovery.
- Loss beyond grace produces Failed while preserving existing result/count fields.
- Job/Runner Watch reconnects, 410 relists, and resyncs do not overwrite status repeatedly.
- With Scheduler, Runner, and Controller respecting terminal-state protection, concurrent completion/failure remains terminal.
- Watch caches only nonterminal Jobs; history selection is daily, while independent lifecycle polling discovers deletion/registered archival and stores candidate keys only.
- At or after the retention deadline, terminal Jobs follow the configured history action. Unexpired Jobs and those without endTime remain.
- Project retention: cover annotation changes/removal, redispatch, same-name confirmation, immutable labels, and archive inheritance. Use FakeClock for both actions with shorter, equal, and longer periods; archival must not reset the clock.
- Cover paginated OldJob selection, absent and malformed labels, incomplete migration, active builds, outstanding repository operations, concurrent deletion, and recovery with GC disabled.
- Same-name Job replacement or state changes before deletion are protected by deletion preconditions.
- Unknown historical deletion recovers through subsequent scans/polling, without same-scan confirmation or repeated DELETE.
- Restart rebuilds indexes and safely restarts grace from initial List.
- Authentication failures neither spin nor change controller health because of one object; transient network faults recover.

<a id="113-删除与归档协议验收"></a>

### 10.3 Deletion and archival protocol acceptance

| Scenario | Acceptance criterion | Validation layer |
| --- | --- | --- |
| Object defaults and intent registration | Job archive, OldJob cleanup; defaults alone do not migrate; intent and source deletion marker persist atomically | Apiserver transaction integration |
| DELETE first, retain first, concurrent source completion | delete never downgrades; retain can upgrade; source branch never calls Artifact Manager | Concurrency tests |
| Ordinary Job/OldJob deletion | Job archives first; only OldJob cleans data; ordinary DELETE does not change business status | Controller unit tests |
| Nonterminal Job or unavailable ES | Reject nonterminal DELETE; caller aborts and confirms terminal state first. ES outage retains source; recovery resumes | Integration tests |
| AM 204, 503, 404, lost response | Only 204 advances; other results retain recovery; retry the same Job scope | HTTP fault injection |
| Terminal Job with uploads/input consumers still active | Upper layer stops/drains them before deletion; no Runner-stop acknowledgment protocol | Cross-component integration |
| ES archival succeeds, source finalization fails | Recover the same snapshot; do not clean artifacts/logs while source exists | etcd/ES/AM integration |
| Early OldJob deletion, source has other finalizers | OldJob waits for source disappearance; source archival does not wait for OldJob cleanup; no deadlock | Controller integration |
| Build deletion overlaps archival | Block new retain, permit deletion-required archival, upgrade existing retain to delete, release parent finalizer last | Cross-controller integration |
| Same-name source/archive | Queue keys distinguish resources; UID/instance mismatch retains and alerts | Unit tests |
| Lifecycle progress/waiting | Immediately requeue confirmed archival; confirmed OldJob deletion permits same-round source completion; Conflict/Unknown stops progress; external waits/completed cleanup do not schedule delayed retries | Unit tests |
| Live processing scope | Enqueue/index/reconcile share Running-and-bound predicate; leaving scope clears observations; Jobs marked for deletion are enqueued for `archive` | Unit tests |
| Historical candidate failure logs | Each archive/delete candidate failure logs HistoryJobDeferred once and retains classified metrics | Unit tests |
| Source finalizer removed but physical deletion fails | Poll rediscovers empty-finalizer source; controlled completion uses latest UID/resourceVersion and survives restart; OldJob waits for disappearance before cleanup | Controller/apiserver unit tests |
| Terminal deletion and retain migration | Both mark source deleting and are discoverable by polling; default Job finalizer alone does not enqueue; disabled GC still advances registered intent | Polling integration |
| Restart after OldJob deletion marker and source disappearance | Recover cleanup from OldJob; retain continues retaining, without memory-only decisions | Process restart tests |
| Restart during intent freeze, ES write, data cleanup, or finalization | Restore original intent; confirm frozen snapshot by UID/digest; cleanup can repeat; reread unknown physical deletion, where 404 means absent | Restart fault injection |
| Delayed archival persistence across multiple apiservers | Upper layer permits OldJob cleanup only after all in-flight archival writes/retries finish | Upper-layer acceptance |
| Data files and repository hard links | Delete only the Job directory; process/release repositories remain downloadable and repodata unchanged | Artifact Manager integration |

Unit tests cover state machines and failure recovery. Actual multiprocess behavior, etcd/ES fault injection, and business guarantees for stopping uploads still require deployment-environment acceptance.
