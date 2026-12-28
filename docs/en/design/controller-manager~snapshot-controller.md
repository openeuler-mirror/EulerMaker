# Snapshot Controller Design

[中文](../../zh/design/controller-manager~snapshot-controller.md) | English

## 1. Role, Goals, and Non-goals

See [Multiple-source resolution](#55-multiple-source-resolution) for manifest parsing and staged persistence. The shared `SourcesReady()` method derives complete success from saved results. After pinning the primary package commit, processing continues with the manifest and associated sources.

Snapshot Controller is the controller-manager component that advances `Snapshot` resources in one direction through `Pending → Processing → Active` and resolves commits. It precedes build execution and works with Build Controller and BuildInfo Controller.

Responsibilities:

- Identify Snapshots with `status.phase ∈ {Pending, Processing}`.
- Resolve `PackageRepo` commits through the git-server API.
- Advance `Pending → Processing → Active`.
- Record package failures in `status.packageRepoStatuses[package].error` and snapshot-wide anomalies in `status.conditions`.
- Make status updates idempotent and defer to the latest apiserver object during concurrent updates.
- Expose structured logs and metrics.

Build Controller creates Snapshots and freezes their specs; Snapshot Controller updates only status. The apiserver performs authoritative admission validation of `PackageRepo.ref`, while the git-server client performs defensive validation and returns classified errors. The initial deployment uses one replica.

## 2. Dependencies and Component Boundaries

Snapshot Controller runs within the existing controller-manager framework:

```text
backend/controller-manager/pkg/controllers/snapshot/
  controller.go       # Initialization, event registration, and failure tracker cleanup
  reconcile.go        # Entry guards, phase advancement, conditions, status writes and confirmation
  resolve.go          # One status check, async sync submission, and resolution
                      # (fixed worker pool, round-robin dispatch, and budgetCtx)
  sources.go          # Manifest reads at pinned commits and associated-source resolution
  tracker.go          # Package failure budgets and UID lifecycle
  client.go           # Minimal API client and response validation
  metrics.go
```

Dependencies:

```text
Snapshot PollingSource ---> Snapshot Controller queue ---> Snapshot GET/PUT
                                       |
Build --------------------------------> Build type and target package selection
                                       |
git-server HTTP API -------> Commit resolution
```

**Field ownership:** when creating a single-build Snapshot, Build Controller copies only repositories named in Build.spec.packages and found in Project. Other build types copy all repositories. Snapshot Controller retains target selection and missing-target handling; it does not query Project to add repositories or require a single-build Snapshot to contain the complete project packageRepos list. Section 2.1 defines inputs and write ownership.

The apiserver guarantees nonempty, unique `spec.packageRepos[].name` values when creating or updating Projects and Snapshots. Snapshot Controller treats both properties as input invariants and does not repeat these validations.

Snapshot does not support Watch. Use `PollingSourceFactory` and register handlers before `Manager.Run`; no handlers may be registered after startup. Manager waits for initial synchronization of every Source before starting workers. PollingSource detects changes through List and enqueues keys; it exposes no object cache for Snapshot Controller. `Sync` must GET the latest Snapshot rather than reconcile from event objects or PollingSource's internal snapshots.

The initializer retains the factory's `source.Source`, shared API client, and service configuration provider. When repository resolution is needed, the provider reads configuration for this cycle and obtains a `GitServerClient` bound to `gitServer.internalURL`, shared by all package tasks in the cycle. Configuration reads are not package synchronization attempts. See [service configuration consumption](data-models~config.md#45-controller-manager-consumption-and-updates) for error classification and client caching boundaries. The provider reads Config through the shared API client without extending the Snapshot-specific interface.

Use `k8s.io/utils/clock`: inject `clock.RealClock{}` in production and `clocktesting.FakeClock` in tests. Business code must not directly call `time.Now()`, `time.Since()`, or `time.Until()`.

### 2.1 Field Ownership

Multiple components update Snapshot; ownership limits write conflicts.

| Component | Owned Snapshot fields |
| --- | --- |
| Build Controller | Creates Snapshot and writes `metadata` and `spec.packageRepos` inherited from Project |
| Snapshot Controller | Writes `status.packageRepoStatuses`, `status.phase`, and `status.conditions` |
| Other components | Do not write Snapshot |

Snapshot Controller must not modify:

- `metadata.name` or `metadata.namespace`, immutable after creation.
- `metadata.labels` or `metadata.annotations`, managed by the creator.
- `spec.packageRepos`, frozen by Build Controller at creation and read-only here.

The terminal phase is:

```text
Active
```

After observing `Active`, Snapshot Controller stops updating status. Server-side PollingSource filtering excludes the object; a worker that rereads an Active object also finishes immediately.

## 3. Events and Local Indexes

### 3.1 Queue Keys

Use the queue key:

```text
{namespace}/{name}
```

UID is not encoded in the string key. `Sync` fetches the latest object through API Get and checks UID and `resourceVersion` before writes, preventing an old cycle from updating a recreated Snapshot with the same name.

### 3.2 Snapshot Events (PollingSource)

- `Add`: enqueue server-filtered Snapshots without `metadata.deletionTimestamp`. Active objects are absent from List results.
- `Update`: do not compare resourceVersions; enqueue eligible, non-deleting objects. PollingSource emits Update on every scan, including unchanged resourceVersions, as a resync fallback for lost events, slow retries, and recovered dependencies. The queue coalesces keys. Workers still check phase and deletion time after GET.
- `Delete`: clear the tracker by event-object UID without enqueuing or deleting API objects. Add/Update of deleting objects also clears it. Late events for an old UID must not affect a recreated object.

Handlers perform type checks, queue operations, and the specified tracker cleanup only; they make no external API calls and execute no state machine.

**Query optimization:** ebs-apiserver supports Snapshot `status.phase` field selectors with `=`, `==`, and `!=`. Filter with `status.phase!=Active` and request only enqueue metadata via `includeFields=metadata`. Objects with missing or invalid phases may pass the filter but are skipped after worker GET:

```go
// In the initializer, use PollingSourceFactory with a fieldSelector.
snapshots, err := init.Dependencies.PollingFactory.ForResource(
    snapshotsGVR,
    30*time.Second,
    metav1.ListOptions{FieldSelector: "status.phase!=Active"},
)
if err != nil {
    return nil, false, err
}
```

### 3.3 Periodic Resynchronization

PollingSource defaults to a 10-second interval, providing recovery after lost events or process restart. Delayed requeue schedules need not be persisted. Sections 5.2 and 6.5 define synchronization waiting and requeue behavior.

### 3.4 Failure Counts Across Cycles

Maintain a concurrency-safe in-memory failure tracker:

```go
type failureTracker struct {
    mu             sync.Mutex
    counts         map[failureKey]int       // failureKey = Snapshot UID + package name
    uidByObjectKey map[string]types.UID      // objectKey = namespace/name
    cursors        map[types.UID]int         // Next dispatch index for an observed UID
}
```

- Counts are process-local; restart resets them and grants a fresh budget.
- After a successful Snapshot GET, call `Observe(objectKey, uid)`. Record a first observation; when UID changes, clear all counts for the old UID and replace the mapping.
- On Snapshot GET 404, call `ClearObjectKey(objectKey)` to remove the recorded UID and its counts.
- On Snapshot deletion events, GET of a deleting or Active Snapshot, deletion of the parent Build, or other ineligible Snapshots, clear that UID's counts, cursor, and object-key mapping.
- Update counts and cursors only for observed UIDs. Late resolution or write-confirmation results must not recreate cleared state. A recreated object has independent state under its new UID.
- A successful GET containing existing success or a non-retryable error already confirms persistence; clear leftover counts for those packages immediately.
- New Resolved, Waiting, or terminal Skipped results, including deterministic failures and `RetryExhausted`, produce candidate cleanup actions. Commit them only after a successful status write or confirmation of the full `WriteUnknown` intent. If status is unchanged, commit before returning the precomputed `postWriteResult/postWriteErr`.
- Increment a non-deterministic Failed result below the limit only after confirmed status persistence. Clear its count once `RetryExhausted` is persisted. Discard candidate increments and cleanup on Conflict, failed writes, or unconfirmed intent.
- After advancement to Active, clear all counts, cursor, and mappings for the UID. Write 404 or unknown-outcome confirmation of absence/replaced UID also clears the old cycle's tracker.
- Calculate `nextCount = currentCount + 1` for a non-deterministic failure. If `nextCount >= failureRetryLimit`, write a non-retryable `PackageRepoStatus.error` with code `RetryExhausted` and skip the package; otherwise write a retryable error. With the default limit of 5, confirmed failures 1–4 remain retryable and the fifth becomes RetryExhausted.
- Only retryable errors returned by actual calls produce Failed. Each package increments at most once per cycle, including client-internal retries. Deferred means the check did not complete this cycle: neither increment nor clear counts, and preserve existing package status. Undispatched work, normal synchronization waiting, and cycle-budget exhaustion are not package failures.
- Never perform API requests or blocking queue operations while holding the lock.

## 4. State Assessment

### 4.1 Eligible Snapshots

A Snapshot is processed only when both conditions hold:

```text
status.phase ∈ {Pending, Processing}
metadata.deletionTimestamp == nil
```

Do not process Active Snapshots or initiate new status writes for deleting Snapshots.

### 4.2 Key Design Decisions

| ID | Decision | Choice | Rationale |
| --- | --- | --- | --- |
| DR-1 | Processing rollback | Keep Processing and continue filling results | Reentry must not revert to Pending or lose the in-progress meaning |
| DR-2 | Git synchronization and commit lookup | Check sync state, then asynchronously sync or resolve full refs as needed | Unified resolution path; see Appendix A and section 5.2 |
| DR-3 | Mirror synchronization completion | Compare baseline timestamps | No dependency on a specific sync operation ID; see CheckSynced in Appendix A |
| DR-4 | Failure recording | Separate package errors and snapshot-wide conditions | Never encode uncontrolled package names in condition types; see 5.4 |
| DR-5 | Partial failure | Allow partial success | Do not re-resolve completed packages; see 5.3 |
| DR-6 | Failure classification and budget | Skip deterministic failures; retry non-deterministic failures across cycles, then skip at the limit | Count commit/cleanup rules are in 3.4 and error codes in 5.4 |
| DR-7 | Snapshot naming | `<build-name>` | Same name as parent Build; locate either directly without labels; assigned by Build Controller |
| DR-9 | Commit conflicts across packages sharing a repo | Skip with a package error; preserve accepted results | Stable merge and conflict comparison are defined in 5.2.1 |
| DR-10 | Git-server client boundary | Business methods only | HTTP, retries, and caching stay in pkg/clients/gitserver; see Appendix A |
| DR-11 | CheckSynced result | Synchronization decision and clone URL | The controller does not interpret HTTP; see Appendix A |
| DR-13 | Concurrent resolution | Fixed worker pool and total budget | Bound concurrency and cycle duration; see 5.2.1 and 7.1 |
| DR-14 | Per-package checks and asynchronous sync | One CheckSynced per cycle; if not ready, publish one sync and immediately return Waiting | No worker sleeps or polling; client HTTP retries do not add controller method calls |
| DR-15 | Selected-package builds | Resolve selected targets for single builds, all repos otherwise | Target selection, missing packages, and completion are in 5.3 |
| DR-16 | Parent Build lifecycle | Parent Build must exist | Build is persisted before Snapshot creation and remains while Snapshot exists; see 5.3 and 6.4.1 |

### 4.3 Idempotency

| Scenario | Guarantee |
| --- | --- |
| Repeated processing | Do not resolve fully ready packages or non-retryable errors again; resume other packages from persisted checkpoints |
| Partial repository failure | Preserve the primary commit, manifest, and pinned associated sources; retry only incomplete work unless deterministic failure or exhaustion makes the error final |
| Restart | Recover Pending/Processing through HandlerFuncs; continue incomplete work without reverting Processing to Pending |

## 5. Reconcile Flow

### 5.1 State Machine

`Snapshot.status.phase` is Pending, Processing, or Active. Only `Pending → Processing → Active` is allowed; `Active → any` and `Processing → Pending` are illegal. Processing reentry continues filling results (DR-1). There is **no Failed terminal phase**: package failures use `PackageRepoStatus.error`, while snapshot-wide failures use conditions. Once deterministic or exhausted failures are skipped, the Snapshot still advances to Active (DR-6).

```text
Build Controller creates a Pending Snapshot
                         |
                         v
                    [ Pending ]
                         |
                         | advancePhase: PUT /status
                         v
                    [ Processing ] <---+
                         |             |
                         +-- unfinished+
                         |
                         | all targets Resolved or Skipped
                         | updateSnapshot writes
                         | packageRepoStatuses, conditions, phase
                         v
                     [ Active ]
```

Processing loops while any package is Waiting, Deferred, or retryably Failed below its limit. Cycle-budget exhaustion does not consume the package failure budget. Active is terminal and HandlerFuncs no longer enqueues it.

| Phase | Meaning | Entry | Exit |
| --- | --- | --- | --- |
| Pending | Repository inputs await processing | Build Controller creates Snapshot | One advancePhase PUT /status advances to Processing |
| Processing | Filling results; reentry does not roll back | Pending → Processing | All targets resolved or finally skipped → Active; otherwise remain Processing |
| Active | Terminal; all targets handled | Aggregation confirms every package succeeded or was skipped | None; no further enqueue |

### 5.2 Per-repository Commit Resolution States

These states exist only within reconciliation and are not persisted. Unpinned primary or associated sources start with `CheckSynced`. If baseline is satisfied, resolve the ref or validate the pinned commit without publishing Sync. Otherwise call `PublishSyncTask`; on success, immediately return Waiting and release the worker. Git-server synchronizes asynchronously. No detached background polling goroutine or worker-side wait is allowed. After pinning the primary commit, read the manifest and pin associated sources as described in 5.5.

Select input in order: `PackageRepo.commitID → PackageRepo.ref → Snapshot.spec.defaultRef`. The creator freezes Build reference overrides into package refs; see [Build Controller](controller-manager~build-controller.md). Once sync satisfies baseline, use ResolveCommitID for commitID and ResolveFullRef for a full ref. Save commitID and cloneURL on success. Missing input targets produce non-retryable ResolveFailed without falling back to another input.

Reuse successfully persisted commitID/cloneURL across reconciliation and restart. A primary-step Resolved result does not mean the entire package is ready. Pinning the manifest or an associated source returns Progress. Only full readiness or a non-retryable error counts toward completion. Confirmed Progress immediately requeues; an existing primary commit does not skip incomplete sources.

Restart reconstructs work from persisted Snapshot results and git-server sync state; no sync request ID needs persistence.

| Transient state | Meaning | Transition |
| --- | --- | --- |
| Checking | Query existing sync results | CheckSynced satisfied → Resolving; not ready → PendingSync; classified error ends the check without submitting Sync |
| PendingSync | Register async sync | PublishSyncTask succeeds → Waiting; otherwise classified error; git-server coalesces queued/running duplicates |
| Resolving | Resolve from the local mirror | Valid, conflict-free rev-parse → Resolved; deterministic validation/missing-ref/conflict → Skipped; transient resolution I/O failure → Failed |
| Resolved | Commit resolved | Return immutable result with commitID and error=nil to main-goroutine aggregation |
| Progress | Manifest or one associated source pinned | After confirmed persistence, advance next stage; not a package terminal state |
| Waiting | Normal git-server sync in progress | No package error or failure increment; delayed requeue with syncRequeueDelay |
| Deferred | Undispatched or interrupted by cycle budget | Preserve status and counts; no new error; same delayed requeue as Waiting, without Waiting cleanup |
| Failed | Retryable failure this cycle | Main goroutine uses cross-cycle counts to retry or convert to Skipped |
| Skipped | Final, no more retries | Persisted deterministic error or RetryExhausted with retryable=false; later cycles add directly to skipped set |

#### 5.2.1 Merging Concurrent Package Results

Workers compute results; only the main goroutine merges them. Create `budgetCtx` with `context.WithTimeout` and `resolveBudget` (defaults in 7.1).

- Scan `Snapshot.spec.packageRepos` in spec order and keep only the original indices of incomplete targets. The apiserver guarantees unique, nonempty names. Count ready and non-retryable targets as complete here, excluding them from dispatch and later completion checks.
- Binary-search the ordered indices for the cursor position. Allocate one result slot per pending target and start `min(resolveWorkers, pending item count)` workers. With no work, skip both Git configuration lookup and worker startup.
- Keep an in-memory cursor per Snapshot UID, initially index 0. Each cycle visits incomplete items in circular stable-index order from that cursor. After every worker exits, advance to the original index after the last claimed item, or leave unchanged if nothing was claimed. Use claim order, not completion order. Advance even after budget interruption or a status Conflict so slow early items cannot starve the tail. The cursor controls scheduling, not completion; restart may reset it, while persisted status still excludes successful/skipped work. Apply the tracker's UID isolation, locking, deletion, and terminal cleanup rules.
- Workers check the budget and claim unique slots under a lock. Outside the lock they read immutable repository inputs, status and baseline, checking the budget again before external requests. Each worker writes only its own slot and never modifies the Snapshot, tracker, metrics or queue. Do not spawn per-repository goroutines.
- Requests honor `budgetCtx`. The main goroutine waits for all workers to exit, then uses the claim count to mark undispatched slots Deferred. Each target contributes exactly one result.
- Each package calls CheckSynced at most once per cycle, followed by one PublishSyncTask, ResolveFullRef, or ResolveCommitID as appropriate, without repeated checking. Budget expiration between calls or interrupting a request yields Deferred. A request's own timeout, independent of total-budget interruption, yields Failed. Classify at return time; a later budget expiration must not overwrite completed Resolved, Waiting, Skipped, or actual Failed results. Manager cancellation ends the cycle without business results.
- Merge slots in spec order, never completion order, without sorting tasks or results. Identical inputs must yield identical package statuses, conditions, and logs despite scheduling differences.
- Treat the complete Snapshot as read-only and prepare a shallow copy for writing. Copy conditions before editing them. Shallow-copy the status map on the first actual entry change and replace whole entries. Associated-source resolution copies only that package’s sources map and shares the immutable manifest. Primary URLs come from immutable spec; associated URLs come from the frozen manifest. Preserve existing full success and non-retryable errors. Resolved/Progress saves current-stage results and clears the old top-level error. Waiting before primary pinning creates no entry and clears an old retryable error. Waiting for an associated source preserves primary, manifest, and other pinned sources while clearing only the current source error. Skipped/Failed preserves checkpoints and records non-retryable/retryable errors; exhaustion converts to RetryExhausted. Never overwrite fields owned by another component.
- On the first Resolved/Progress result, index all previously pinned primary commits from the pre-merge state, including completed repositories. Primary-result identity uses normalized URL, effective ref, and commitID. For the same identity, an existing persisted commit is authoritative; a different new result is skipped as CommitConflict. Without a persisted baseline, the first accepted result in stable-index order becomes the cycle baseline; accept matching later results and skip differing ones. Associated sources are isolated by package and source name: the same URL may select different commits, without the primary cross-package conflict rule.
- Calculate candidate tracker increments/cleanup according to 3.4; commit or discard by the same rules.
- Deferred leaves package status and counts untouched and never counts as Resolved/Skipped. It triggers delayed requeue together with Waiting.
- Perform at most one final /status write after aggregation, never during concurrent work. If reconciliation context is canceled before writing, discard unpersisted results and let later List trigger recovery.

### 5.3 Sync Flow

For one key, `Sync(ctx, key)` proceeds in order:

1. GET the latest Snapshot. Silently finish on 404 or an ineligible object.
2. Only for Pending, call advancePhase with one PUT /status to persist Processing before filling results. Processing reentry skips this step. Replace the working object with the returned server object, using its UID, status, and new resourceVersion thereafter. Handle errors using 6.4; continue only on confirmed success, otherwise end without package tasks.
3. Read the same-name parent through `client.GetBuild(namespace, snapshot.name)`, projecting only `metadata,spec.buildType,spec.packages` for identity, deletion and target selection. DR-16 requires it to exist. Failed reads such as 404, 5xx, or network errors end this cycle with transient retry; authorization handling follows 6.4.1. If deletionTimestamp is set, stop and wait for Build Controller to reclaim Snapshot. Reuse this GET; no extra request is needed. Initial Pending → Processing may precede this guard, but no git-server call starts; an already running resolution cycle may finish. This guard reduces wasted work and does not confirm deletion completion. Parent phase, including terminal phases, does not cancel resolution or change frozen inputs. Parent lookup never uses the package failure budget or fails open after exhaustion.
4. Read repos from Snapshot.spec.packageRepos. If empty, set condition type InvalidPackageRepos, reason NoPackageRepos, and directly advance Active because there is no work.
5. Select targets. Only for `Build.spec.buildType == "single"`, extract and deduplicate repository names from Build.spec.packages (ignore `/file.spec`) and intersect with repository names. Found targets are resolved; missing names are logically Skipped for completion but receive no packageRepoStatuses entries. A nonempty missing set produces TargetPackagesNotFound type/reason with a sorted, sanitized stable summary; remove that condition when the set is empty. Non-target repos in single builds are neither resolved nor counted. Other nonempty build types target every repo and ignore spec.packages, with no missing set. If all single-build targets are missing, start no workers and advance Active after recording the condition.
6. Process incomplete targets using 5.2 and staged protocol 5.5. Skip only complete SourcesReady() results or non-retryable errors, never merely a pinned primary commit. Follow the dispatch, cancellation, and merge rules in 5.2.1.
7. Aggregate, apply 3.4, and precompute `postWriteResult/postWriteErr`. BaseController requires a zero Result when error is non-nil. Advance Active only when every found target is fully ready or has a non-retryable error and missing targets are logically Skipped. Keep package errors and the missing-target condition as quality records; missing targets must not bypass unfinished found targets. Otherwise stay Processing and select the 6.5 action, with Waiting/Deferred taking priority. Completed work returns zero Result and nil. If only an intermediate step completed with no waiting/failure, return Requeue=true after confirmed persistence.
8. updateSnapshot writes packageRepoStatuses, phase, and conditions via PUT /status. Check phase, conditions and only the repository entries touched this cycle. Initializing the status map still counts as a change. Skip PUT if unchanged. After confirmation, sort only changed repository names for logging. Without a status change, commit candidate tracker changes and return the precomputed result/error. Otherwise classify the write using 6.4 and 6.5; after confirmation, commit tracker changes and return the same precomputed queue action.

### 5.4 Error Recording

Package errors belong in `status.packageRepoStatuses[repo.name].error`. Snapshot-wide anomalies use fixed condition types, never types derived from package names, URLs, or error text.

| Type | Reason | Trigger |
| --- | --- | --- |
| InvalidPackageRepos | NoPackageRepos | Empty spec.packageRepos |
| TargetPackagesNotFound | TargetPackagesNotFound | Single-build targets absent from spec.packageRepos; no PackageRepoStatus is created for missing targets |

Keep only the current reason for each type and remove the condition when its problem disappears.

| error.code | retryable | Trigger |
| --- | --- | --- |
| SyncFailed | true | Transient sync submission/status query failure below the cross-cycle limit |
| SyncTimeout | true | Actual request timeout below the limit; budget interruption is Deferred and normal sync waiting is Waiting, neither creates this error |
| ResolveFailed | false | Full ref missing or deterministic command failure |
| ResolveFailed | true | Transient ResolveFullRef network, server, or response failure below the limit |
| ValidationFailed | false | Git Server rejects input or repo provides no usable commitID, ref, or default ref |
| CommitConflict | false | Different commitIDs for the same URL and normalized ref |
| RetryExhausted | false | Non-deterministic failure reaches the cross-cycle limit |

PackageRepoStatus constraints:

- The primary origin URL remains only in Snapshot.spec.packageRepos[].url. Associated URLs are recorded in the frozen manifest and sources status. Normalized URLs are only for internal comparison and caching.
- After the client confirms synchronization, save its nonempty logical cloneURL for every reference and retain it after later resolution success or failure. Failures before synchronization may have an empty cloneURL.
- Complete success requires primary, manifest, and all associated results without errors, as derived by SourcesReady().
- Failure has error!=nil; preserve any pinned primary or other source results rather than clearing them after an associated-source failure.
- An unprocessed package has no map entry.
- Primary commitID and package error may coexist. A successful individual associated-source commitID and that source's error are mutually exclusive.
- Strip newlines/control characters and truncate package error messages and Snapshot condition messages to 200 runes.
- Successful resolution clears the old error and resets cross-cycle failure counts. A retryable error is replaced by the next result; non-retryable errors remain unchanged in later cycles.

Use `meta.SetStatusCondition` to write snapshot-wide conditions and `meta.RemoveStatusCondition` to remove them.

### 5.5 Multiple-source Resolution

After pinning the primary package, read its root manifest, synchronize associated repositories, validate an explicit manifest commitID first, or resolve its full ref, and persist the complete source plan. Explicit refFrom declarations select a direct source from the supplying manifest, falling back to SOURCE only on confirmed manifest absence; nested selections are unsupported. Spec discovery remains confined to the primary package. Manifest inputs, source status, and readiness follow the [shared source manifest contract](../../../api/ebs/v1/source_manifest.go).

1. Resolve and persist the primary commit before reading its manifest. Confirm unknown writes through GET before proceeding; never follow the primary branch again after pinning.
2. Implement readSourceManifest in sources.go using shared-client ExecCommand. First use git-ls-tree -l -z to verify the fixed-commit path, regular blob type, and size; then git-show reads the body and verifies byte count. Only a successful empty tree query means no manifest. Symlinks, gitlinks, directories, network/permission errors, oversized output, and truncation are not absence. The controller validates the filename and 64 KiB limit from the shared contract; Git Server and its generic client do not interpret manifest semantics.
3. Confirm persistence of the normalized manifest before synchronizing associated repos. Validate commitID when present, otherwise resolve the full ref and peel tags to commits. Save commitID, cloneURL, or error per source and resume only incomplete items. A refFrom source waits for its dependency commit, reads and persists refValue, then resolves the target commit. Advance in dependency order regardless of declaration order. Confirm unknown writes by GET rather than re-resolving dynamic refs directly.
4. Any non-retryable primary or associated error makes the whole package unbuildable; do not dispatch a partial source plan. Other packages may continue. Deterministic manifest errors or missing commits/refs never fall back to a default branch or another commit. When both commitID and ref are set, commitID failure does not fall back to ref. Transient network failures reuse the existing retry budget.
5. After saving the last step, derive full readiness from existing results without an additional readiness marker. Advance Active only after all packages fully succeed or are finally skipped. Active may still contain failed packages.
6. Retain Snapshot/parent deletion guards; parent Aborted does not stop resolution. Add no background resolution goroutines. Recover from status after restart, and share a bounded worker pool across Git tasks without unbounded per-package concurrency.

Pin at most one intermediate step per package per cycle and immediately requeue after confirmed progress. Associated sources share the package's consecutive failure budget; confirmed progress or normal waiting resets it. Restart resets counts but preserves persisted results. Runner converts plan addresses; default rpmbuild fetches pinned commits and handles exports. Enabling this requires coordinated Runner and Script upgrades; see [Script deployment constraints](data-models~script.md#84-implementation-sequence-and-deployment-constraints).

When ref, commitID and refFrom are all omitted, inherit the Snapshot primary package’s effective branch (packageRepos.ref, otherwise frozen Snapshot.defaultRef), requiring a valid refs/heads/... reference. A primary tag, PR ref or missing branch context requires an explicit associated selector. Missing explicit or inherited refs fail without fallback; persisted commits never follow later branch movement.

A crash before primary-commit persistence may resolve the primary ref again; afterward, always read the manifest from that commit. Explicit associated commitIDs remain fixed through retries. For ref-only sources, a crash before result persistence may re-resolve the ref, but saved results never follow later ref movement. Cross-repository resolution is not an atomic upstream snapshot: explicitly specify every commitID when coordinated versions are required. Package maintainers own compatibility between source versions; the controller does not infer combinations.

See [Git Server retention boundaries](git-server.md#12-multiple-source-reads-and-retention-boundaries). API Server validates structure and immutability. This controller owns manifest-specific reads and external-file parsing without repeating complete resource validation. The shared client supplies generic ErrCommandOutput classification; the controller maps command rejection/truncation to package manifest errors, without treating authentication failures as input errors.

## 6. Concurrency and Consistency

### 6.1 Per-key Serialization and Shared State

BaseController serializes one queue key while different Snapshots may reconcile concurrently. PollingSource handlers and workers can still access the tracker concurrently; protect it with sync.Mutex and perform no API or blocking queue operations under the lock.

### 6.2 Optimistic Concurrency

GET the latest Snapshot and update /status with its resourceVersion without overwriting concurrent changes. Section 6.4 handles conflicts, deletion, and authorization errors. Confirm unknown outcomes against the original intent using 6.4.4; do not replay stale requests.

### 6.3 Races with Git-server

Git-server can be unavailable or delayed:

- Distinguish per-request timeout from cycle-budget interruption as in 5.2.1: the former counts as failure, the latter defers work.
- Convergence does not depend on a request operation ID. Git-server coalesces duplicate sync requests, while the controller still makes status writes idempotent.
- Consume CheckSynced(originURL, baseline), not raw status HTTP responses.
- Follow 5.2 for baseline/Waiting semantics. The client converts HTTP, protocol, and transport failures to Appendix A's GitServerError contract, which the controller uses for classification.

### 6.4 Complete Error Matrix

#### 6.4.1 API GET

| Call and result | Handling |
| --- | --- |
| Snapshot GET 404 | Target absent; finish successfully |
| Build GET 404 | Violates parent-existence invariant; transient rate-limited retry |
| Snapshot GET 2xx with valid object, UID, resourceVersion | Continue with returned object |
| GET 401/403 | PermanentError; authentication metric; no health-state change |
| GET 408, 429, or 5xx | Transient error; AddRateLimited |
| GET timeout, EOF, connection reset, transient DNS/TLS error | Transient error; AddRateLimited |
| GET 2xx but empty/undecodable/wrong-type response or missing UID/resourceVersion | Internal transient error; record unexpected-read-response and AddRateLimited |
| Manager context canceled | Return context error unchanged; BaseController stops the worker without requeue |

#### 6.4.2 Definite Write Responses

For UpdateSnapshotStatus, non-2xx rows are WriteRejected. General rejected responses follow [common write-error routing](controller-manager.md#51-common-error-routing-and-business-confirmation); the table retains call-site differences.

| HTTP result | Handling |
| --- | --- |
| Complete, validated 2xx | Write confirmed; advancePhase returns server object and continues this cycle; final updateSnapshot commits candidate tracker changes and returns precomputed postWriteResult/postWriteErr |
| 2xx with empty, undecodable, or invalid success object | WriteUnknown; follow 6.4.4 |
| 404 | Snapshot deleted; finish successfully |
| 409, 412 | Requeue=true; GET and recompute next cycle |

#### 6.4.3 WriteNotSent

Use [common write-error routing](controller-manager.md#51-common-error-routing-and-business-confirmation) to distinguish deterministic local errors from provably unsent transient failures. Do not parse error strings. Without proof of non-transmission, follow 6.4.4; cancellation alone does not turn an outcome into NotSent.

#### 6.4.4 WriteUnknown and Confirmation Reads

WriteUnknown covers potentially sent requests with timeout, EOF, reset, truncated responses, abnormal 2xx, or any outcome not provably NotSent/Rejected. Confirm before proceeding; never replay the original request unchanged.

Before writing, save intent containing Snapshot UID and all owned target fields: status.phase, status.packageRepoStatuses, and status.conditions. Keep the intent immutable through confirmation, sharing only read-only data. After an unknown outcome, fetch the full Snapshot again and verify its UID and all intended status fields. Compare semantically: nil and empty packageRepoStatuses maps are equivalent; match conditions by type and compare status, reason, message, independent of slice order and server-normalized lastTransitionTime.

If Manager context is canceled, do not initiate confirmation during shutdown. Return the context error; initial List after restart and normal reconciliation converge unconfirmed writes.

GET Snapshot after an unknown update. Confirm only when UID matches and **all** owned target fields satisfy intent. Otherwise reconcile the latest object rather than replaying the request. Confirmation establishes persistence, not necessarily completion of Sync: advancePhase returns the confirmation object and continues; final updateSnapshot commits tracker changes and restores the precomputed postWriteResult/postWriteErr. Absence or a different UID ends the old cycle.

| Confirmation | Handling |
| --- | --- |
| 404 | Snapshot absent; finish successfully |
| Same UID and semantically matching phase, packageRepoStatuses, conditions | Intent achieved; continue after intermediate phase write or return precomputed final action |
| Different UID | Old Snapshot gone and same-name replacement exists; finish without updating it |
| Same UID, any owned field differs | Do not replay; Requeue=true to reconcile current state |
| GET failure | Apply 6.4.1 strictly |

### 6.5 Errors and Retries

| Result | Queue behavior |
| --- | --- |
| Missing, ineligible, or terminal object | ReconcileResult{}, nil; BaseController Forget |
| advancePhase succeeds or is confirmed | Continue with the returned/confirmation Snapshot; do not return yet |
| Final updateSnapshot succeeds or is confirmed | Commit candidate tracker changes and return precomputed postWriteResult/postWriteErr |
| Any Waiting or Deferred, even alongside retryable failures | ReconcileResult{RequeueAfter: syncRequeueDelay}, nil |
| Only retryable failures below the limit | Zero Result plus transient error; BaseController AddRateLimited |
| resourceVersion Conflict | ReconcileResult{Requeue: true}, nil; clear old backoff and reread immediately |
| 429/503 with valid WriteError RetryAfter | Zero Result plus original error; BaseController Forget then AddAfter |
| Transient read/write error | Zero Result plus transient error; AddRateLimited |
| WriteUnknown | Confirm by 6.4.4; then continue/return according to write call site; unmet intent requeues immediately; confirmation GET failure uses read rules |
| Permanent HTTP/input/client error | Zero Result plus PermanentError; classified metric; no controller health change |
| Unparseable object or internal invariant violation | Zero Result plus error; log and rate-limit; repeated failure must be observable |

After fast retries are exhausted, BaseController automatically schedules slow backoff rather than relying on the next resync. See the [shared framework](controller-manager.md) for queue outcomes, backoff, and metrics.

Startup wiring validates TLS, timeout, and retry parameters. Read the Git Server address from Config/services per cycle; configuration read failures consume no package resolution budget. Dynamic configuration errors end the cycle under the service configuration contract; individual object failures are not expressed through HealthChecker.

## 7. Configuration and Permissions

### 7.1 Configuration

| Setting | Default | Meaning |
| --- | --- | --- |
| --workers | 6 | Snapshot reconcile workers, not per-Snapshot repository concurrency |
| --poll-period | 10s | PollingSource List interval |
| --snapshot-resolve-workers | 10 | Package resolution concurrency per Snapshot |
| --snapshot-resolve-budget | 120s | Total resolution budget per cycle (budgetCtx) |
| --snapshot-sync-requeue-delay | 30s | Delay for Waiting/Deferred; no in-cycle sync wait |
| --snapshot-failure-retry-limit | 5 | Positive cross-cycle failure budget; nextCount >= limit writes non-retryable RetryExhausted and skips |
| Config/services gitServer.internalURL | http://git-server:8080 | Git Server management address |
| --git-server-timeout | 30s | Per-request timeout |
| --git-server-retry | 3 | Fixed client attempt count |
| --git-server-cache-ttl | 30s | L1 synchronization-status cache TTL |

### 7.2 Minimum Permissions

```text
snapshots:        get, list, update
snapshots/status: update
builds:           get
configs:          get (services)
```

Restrict permissions to these operations. The controller cannot create or delete Snapshots.

## 8. Observability

### 8.1 Log Fields

Include at least:

- controller: snapshot.
- key: {namespace}/{name}.
- snapshot_uid: Snapshot UID.
- phase: old and new phase.
- resourceVersion: value before writing.
- result: reconcile outcome.
- retries: retry count.
- duration: reconciliation duration.
- error: error information when present.
- package_name: affected package, for per-package anomalies.
- package_names, package_count, omitted_count: aggregate newly confirmed successes in one PackagesResolved log, sorted by name and showing only the first three names. Retain total and omitted counts (zero when none omitted); emit nothing when no new package succeeded.
- git_server_method: git-server API method.

Do not log payloads, credentials, or the full packageRepos list.

### 8.2 Metrics

Use unlabeled counters from the shared metrics package and fixed metric names rather than high-cardinality package or URL labels. The framework provides generic reconcile metrics; Snapshot and the git-server client add:

```text
snapshot_controller_phase_transitions_total
snapshot_controller_conditions_total
snapshot_controller_conflict_requeues_total
snapshot_controller_unknown_writes_total
snapshot_controller_resolve_batches_total
snapshot_controller_resolve_duration_nanoseconds_total
snapshot_controller_resolved_total
snapshot_controller_waiting_total
snapshot_controller_deferred_total
snapshot_controller_failed_total
snapshot_controller_skipped_total
snapshot_controller_retry_exhausted_total
snapshot_controller_unexpected_git_server_errors_total
snapshot_controller_auth_failures_total
git_server_client_sync_requests_total
git_server_client_status_requests_total
git_server_client_resolve_requests_total
git_server_client_request_failures_total
git_server_client_cache_hits_total
```

Resolved, Waiting, Deferred, and Failed count this cycle's resolution results. Deferred counts neither as failed nor retry_exhausted. Count phase, condition, Skipped, and RetryExhausted changes only after successful or confirmed writes. Divide cumulative duration by batch count for mean resolution duration. Client requests count business-method calls including cache hits; failures count only after internal retry exhaustion, not each HTTP attempt. State-change logs include only confirmed differences from old state, sorted by package name. Repeated resync does not repeat identical package results.

### 8.3 Log Reasons

| Action | Reason |
| --- | --- |
| Pending → Processing | PhaseAdvanced |
| Processing → Active | PhaseCompleted |
| Aggregated package resolution successes | PackagesResolved |
| Deterministic package failure | PackageSkipped |
| Non-deterministic package failure | PackageFailed |
| Retry limit reached | RetryExhausted |
| Git-server unreachable | GitServerUnavailable |
| Conflicting commits | CommitConflict |
| No packageRepos | NoPackageRepos |

Rate-limit or aggregate repeated reasons to prevent log storms during git-server outages.

## 9. Operational Boundaries, Upgrades, and Rollback

The controller pins source inputs; it does not execute builds, recursively parse associated manifests, or determine compatibility among repositories. Ref-only sources may move before their resolved commits are persisted. Maintainers must provide explicit commitIDs when stable cross-repository version combinations are required.

Only one active instance is supported. Snapshot or parent Build deletion stops resolution and clears the UID's tracker. Parent Aborted is not deletion and does not stop resolution. Persisted source results provide recovery; failure counts are memory-only, so restart grants unfinished work a fresh consecutive-failure budget.

Upgrades must validate the shared sourceManifest, sources, and SourcesReady() contract together with BuildInfo, Runner, and Script consumers. Rollback must not interpret pinned associated sources as absence of a manifest. See [Controller Manager](controller-manager.md#security-and-operational-boundaries) for shared startup, health, and rollback constraints.

## 10. Test Requirements

### 10.1 Unit Tests

- Select commitID → ref → defaultRef, synchronize before resolving, record ResolveFailed without fallback, and retain pinned commits across remote-ref movement and restart.
- Ignore Active Snapshots; advance Pending to Processing; continue Processing reentry; silently finish for deleted Snapshots.
- Parent deletion: cover Pending/Processing; preserve Processing on reentry, start no resolution or service configuration reads. Only the first Pending entry may write its phase before the guard.
- Skip fully ready packages and non-retryable errors; continue incomplete plans with pinned primary commits without re-resolving confirmed commits.
- Full refs/... for both package and default refs, including branches, tags, and PR refs.
- Non-retryable errors for deterministic package failures; snapshot-wide condition for no packageRepos.
- Single-build partial missing targets: condition only, no status entries for missing packages, and finish found targets before Active. All missing targets: no workers, directly Active. Other build types resolve all repos even with spec.packages populated.
- Actual transient 5xx/network/request-timeout failures count once per package per cycle and skip only after exhaustion.
- Already synced: one CheckSynced and one ResolveFullRef, no PublishSyncTask. Not ready: one CheckSynced and one PublishSyncTask, immediately Waiting with no sleep/polling and RequeueAfter=syncRequeueDelay.
- CheckSynced errors never submit Sync. Lost sync responses allow later status confirmation or idempotent resubmission.
- Advance Active after all targets succeed or are skipped.
- Handle all WriteError outcomes: WriteRejected, WriteUnknown, WriteNotSent.
- Successful or confirmed advancePhase continues resolution in the same cycle.
- Successful or confirmed final updateSnapshot commits candidate tracker changes and returns identical precomputed postWriteResult/postWriteErr.
- PermanentError clears backoff; Conflict returns Requeue=true; target 404 quietly finishes.
- FakeClock time advancement and race-free execution under go test -race.
- Fixed worker count bounded by min(resolveWorkers, pending packages), without a goroutine per package.
- Workers stop taking work and all exit after budget cancellation; undispatched/interrupted tasks produce exactly one Deferred each, preserving completed results.
- Successful sync records client-generated git-server:///git/... logical CloneURL; origin URLs come only from spec.packageRepos.
- Thread-safe cross-cycle failure counts.
- Condition sanitization strips newlines and truncates to 200 runes.
- Snapshot-wide condition types are only InvalidPackageRepos and TargetPackagesNotFound, never package-derived.
- Deterministic handling of empty/invalid rev-parse output and missing branches/tags.
- L1 cache hits reduce git-server requests.
- Repeated budget exhaustion does not turn Deferred into RetryExhausted or clear old retryable errors/counts. Deferred-only cycles remain Processing and delay reentry.
- With 5,000 repos, round-robin cursors eventually dispatch the tail. Slow early requests, out-of-order completion, and status Conflict do not prevent cursor advancement or change stable-index merging.
- Tracker UID replacement, deletion events, deleting objects, parent deletion, and terminal cleanup follow 3.4. Late results cannot restore cleared counts/cursors; old-UID deletion cannot clear the new object.
- Success, Waiting, deterministic failure, and exhaustion clear counts under 3.4; conflicts discard candidate changes. Restart may reset the cursor while persisted status remains authoritative.

### 10.2 Integration Tests

- Converge Pending Snapshots from initial List and continue already Processing Snapshots.
- Retry across cycles while git-server is unavailable and resolve successfully after recovery.
- Correct advancement with mixed package successes and failures.
- Build GET 404 stops resolution and retries as a transient error.
- Recover Pending/Processing after controller-manager restart.
- Correct PollingSource interval and fewer requests on L1 cache hits.
- Never update a recreated same-name Snapshot using the old cycle.
- Authentication failure causes no tight retry loop or health change from an individual object error.
- Recovery from transient network failures.

### Multiple-source Recovery Acceptance

- After primary pinning, branch movement does not change its manifest. Explicit commitIDs remain unchanged; persisted ref results are never re-resolved after ref drift. Cover branches, tag peeling, PR refs, commitID precedence, and no fallback on failure. Verify manifest-first selection, SOURCE fallback only on absence, missing selections, URL mismatches and rejection of nested references. Cover missing/invalid/oversized files, symlinks, ambiguous names, dependency chains/cycles and frozen refValue recovery. Reject short SHAs and invalid refs. Cover unavailable pinned commits, partial success, conflicts, unknown writes, restart recovery, and deletion guards.
- Reuse manifest-format boundary tests: invalid manifests cannot be treated as absent, partial successful status must be resumable, and only complete results establish readiness.

## Appendix A: Client Contracts and Write Continuation

Snapshot Controller declares a minimal package-local API interface, implemented by an adapter over the shared client:

```go
type Client interface {
    GetSnapshot(ctx context.Context, namespace, name string) (*ebsv1.Snapshot, error)
    GetBuild(ctx context.Context, namespace, name string) (*ebsv1.Build, error)
    UpdateSnapshotStatus(ctx context.Context, snapshot *ebsv1.Snapshot) (*ebsv1.Snapshot, error)
}

type SyncCheckResult struct {
    Synced   bool
    CloneURL string
}

// GitServerClient is defined in pkg/clients/gitserver/client.go for reuse across controllers.
// HTTP request/response types and caching remain implementation details.
type GitServerClient interface {
    // PublishSyncTask registers synchronization through POST /api/v1/repo/sync.
    PublishSyncTask(ctx context.Context, originURL string) error

    // CheckSynced calls POST /api/v1/repo/status and evaluates
    // sync_time != nil && sync_time >= baseline inside the client.
    // If no local mirror exists, no sync has completed, or sync predates baseline, return
    // SyncCheckResult{Synced:false}, nil.
    // On completion, convert clone_path to a git-server:/// logical URL and return CloneURL.
    CheckSynced(ctx context.Context, originURL string, baseline time.Time) (SyncCheckResult, error)

    // ResolveFullRef resolves a full refs/... reference from a ready mirror through POST /command.
    // Peel <ref>^{commit} to a commit and return a validated full 40-character lowercase SHA.
    ResolveFullRef(ctx context.Context, originURL, ref string) (string, error)

    // ResolveCommitID verifies that the full 40-character SHA exists as a commit in the synced mirror.
    ResolveCommitID(ctx context.Context, originURL, commitID string) (string, error)

    // ExecCommand also lets BuildInfo Controller read specs from ready mirrors.
    ExecCommand(ctx context.Context, originURL, command string) (string, error)
}
```

Snapshot Controller uses synchronization, status queries, full-ref/commit resolution, and ExecCommand to read manifests at pinned commits. BuildInfo Controller also uses the generic command method to read specs.

GitServerClient failures must be classified and discoverable through errors.As. The controller must not parse error text or underlying HTTP status:

```go
type GitServerErrorKind string

const (
    GitServerErrorValidation GitServerErrorKind = "Validation"
    GitServerErrorNotFound   GitServerErrorKind = "NotFound"
    GitServerErrorTemporary  GitServerErrorKind = "Temporary"
    GitServerErrorPermanent  GitServerErrorKind = "Permanent"
)

type GitServerError struct {
    Operation string
    Kind      GitServerErrorKind
    Err       error
}
```

| Error | Meaning and controller behavior |
| --- | --- |
| nil | Success; normal CheckSynced not-ready also returns Synced=false, nil |
| GitServerError{Kind: Validation} | Invalid caller URL/ref; deterministic package ValidationFailed and Skipped this cycle |
| GitServerError{Kind: NotFound} | Confirmed missing reference in ResolveFullRef; deterministic ResolveFailed, Skipped without fallback |
| GitServerError{Kind: Temporary} | 408, 429, 5xx, transient network errors, abnormal/incomplete responses; PublishSyncTask/CheckSynced map to SyncFailed and ResolveFullRef to ResolveFailed, retryable=true and consuming the cross-cycle budget |
| GitServerError{Kind: Permanent} | 401/403 or irreparable protocol errors; return PermanentError, never persist infrastructure misconfiguration as package Skipped |
| context.Canceled | Return unchanged; Manager cancellation ends the cycle without a business error |
| context.DeadlineExceeded | A request's own timeout is SyncTimeout and counts as failure; budgetCtx expiration is Deferred without failure; Manager cancellation still ends unchanged. Preserve the error chain and inspect cancellation cause, not strings |

After fixed internal retries, return one final classified error while preserving errors.Is for context.Canceled/DeadlineExceeded and errors.As through `var gitErr *GitServerError`. Unknown unclassifiable errors are Temporary and record unexpected-git-server-error, avoiding permanent package failure from a transient outage.

Normalize HTTP/protocol outcomes inside the client: 400/422 explicitly identifying invalid URL/ref → Validation; repository 404 from CheckSynced → normal not-ready; confirmed missing ResolveFullRef reference → NotFound; 401/403, missing endpoint 404/405, and other irreparable protocol errors → Permanent; 408/429/5xx, network failures, and malformed or incomplete successful responses → Temporary. Server response anomalies must not become input Validation failures.

Interface boundaries:

- Use shared client methods for sync, query, ref/commit checks, and read-only commands. The controller does not construct /status or /command HTTP requests or parse raw response structures.
- PublishSyncTask idempotently registers work without waiting for synchronization.
- CheckSynced returning SyncCheckResult{Synced:false}, nil is normal not-ready, not a request failure. Repository HTTP 404, missing sync_time, or sync_time < baseline maps here with an empty CloneURL.
- Return Synced:true and CloneURL only for sync_time >= baseline and a valid clone_path. The path begins /git/ and contains no host, query, fragment, or traversal. Preserve path escaping and prepend git-server://. A sufficient timestamp with missing/invalid path is a transient error.
- ResolveFullRef validates full refs/... and resolves `<ref>^{commit}` without adding heads/tags prefixes. Use an argument array for read-only /command and validate output; execute no shell. The controller does not construct the command array itself.
- ResolveCommitID validates a full 40-character lowercase SHA and checks `<commitID>^{commit}` resolves exactly to the input. Use the same error categories as ResolveFullRef; absence is ResolveFailed without fallback to ref. Pinned commits still wait for sync and use its cloneURL.
- Git-server coalesces queued or running duplicate sync tasks; the controller needs no per-request operation ID.
- PackageRepo.url and full refs are untrusted; defensive client validation returns Validation on constraint violations, without replacing authoritative apiserver admission validation.
- Every method respects context and promptly returns on cancellation/timeout.
- L1 TTL caching belongs to the client. Cache raw sync_time and clone_path under normalized repository URL and compare against each call's baseline; never cache only an earlier boolean result. ResolveFullRef does not cache resolved refs across calls, avoiding stale results after new synchronization.
- The implementation may have private low-level PublishSyncTask, GetSyncStatus, or ExecuteCommand helpers, but private helpers do not extend the controller-facing interface.

UpdateSnapshotStatus validates a non-nil successful response, matching UID, and nonempty resourceVersion. Any anomalous success is wrapped as WriteUnknown.

advancePhase receives a Snapshot from API GET, writes Pending → Processing, and returns the server Snapshot for continuation:

```go
func (c *Controller) advancePhase(
    ctx context.Context,
    snapshot *ebsv1.Snapshot,
) (*ebsv1.Snapshot, error)
```

- On complete /status success, validate and return the response. Parent reads, package resolution, merging, and final status writes use that object and its new resourceVersion.
- On Conflict, return an error recognized by apierrors.IsConflict. The caller ends this cycle with ReconcileResult{Requeue: true}; no continued resolution, internal GET, merge, or replay.
- For WriteUnknown, confirm with GET as in 6.4.4. Return the confirmation object only if intent is achieved; otherwise end and requeue. Never reuse the pre-advancePhase object.
- Already Processing: do not call advancePhase; use the cycle's initial API GET object.

UpdateSnapshotStatus failures expose Outcome as below and preserve apierrors.IsConflict, IsNotFound, IsUnauthorized, IsForbidden, and IsTooManyRequests. GetSnapshot/GetBuild do not return WriteError but preserve the corresponding apierrors.Is* behavior. Git-server methods follow the GitServerError contract above.

```go
var writeErr *apiserver.WriteError
if errors.As(err, &writeErr) {
    outcome := writeErr.Outcome
}
```
