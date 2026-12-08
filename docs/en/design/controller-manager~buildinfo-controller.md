# BuildInfo Controller Design

[中文](../../zh/design/controller-manager~buildinfo-controller.md) | English

> This English installment covers sections 1–11, Appendix A, and B.1–B.2. For B.3–B.9 and algorithms/edge cases, see the [Chinese appendices](../../zh/design/controller-manager~buildinfo-controller.md#附录-b数据契约); references to B.10/B.11 correspond to Chinese sections 15.10/15.11 until their translation is published.

## 1. Role, goals, and non-goals

BuildInfo Controller assembles spec dependencies, constructs and persists dependency graphs, dispatches Jobs with cycle breaking, and aggregates build results. It uses the [Controller Manager framework](controller-manager.md) and public [data models](../../zh/design/data-models.md); Section 2.5 defines upstream contracts.

Responsibility boundaries:

- Create Jobs and BuildGraphs; update BuildInfo.status and BuildGraph.status. Call Job `/abort` when the parent Build is aborted. See B.1 for resource access.
- Build Controller creates the same-name BuildInfo and consumes its terminal result. Snapshot Controller resolves and pins repository commits; Runner executes Jobs and supplies install results; RpmRepo Controller materializes and publishes repositories for non-single builds.
- Section 7.2.2 describes independent Job reclamation. The initial deployment uses one active instance.

The normal path is fixed inputs → spec parsing and build-set selection → persisted graph and precreated results → dependency/resource-gated dispatch → result backfill and downstream progression → terminal aggregation. Single builds reuse fixed sources and backfill but create no BuildGraph and perform no dependency ordering (6.2.3). Deletion and parent-abort guards precede normal progression.

| Question | Rule entry |
| --- | --- |
| How does state advance and finish? | [State machine](#5-state-machine), [reconcile flow](#6-reconcile-flow) |
| How are duplicate dispatch and overwritten state prevented? | [Concurrency](#82-concurrency-and-consistency), restart recovery in 8.3 |
| How are children stopped and cleaned? | [Deletion coordination](#71-buildinfo-deletion-and-build-coordination), stopped-dispatch convergence in 5.5 |
| Where are reads, algorithms, and configuration defined? | Appendix B for fields/caches, Appendix C for algorithms, 9.1 for configuration |
| Which guarantees remain incomplete? | [Limitations](#10-assumptions-and-limitations), unverified targets in 9.4 |
| How will parsing environments be reused and isolated? | [Planned parsing environments and sandboxes](#102-reusable-parsing-environments-by-distribution-and-architecture-not-implemented) |

Persisted dependency graphs enable restart recovery. Parsing and graph caches accelerate processing without becoming a second source of truth. Job outcomes and repository-consumption confirmation are separate: asynchronous waiting is expected, and a successful build process does not prove its artifacts are available downstream. See 6.4.5.

Non-goals: do not resolve references already pinned by Snapshot, execute Jobs, directly materialize repositories, or delete child data. [Outstanding work](#211-遗留事项) describes artifact-error waiting and rpmspec isolation limitations; these are not implemented automatic recovery capabilities.

## 2. Dependencies and component boundaries

BuildInfo Controller runs within the existing `controller-manager` framework.

### 2.1 Assembly and configuration

- Queue key: `{BuildInfo.metadata.namespace}/{BuildInfo.metadata.name}`. Namespace is the Project name; BuildInfo and its parent Build share a name.
- Use global `--poll-period` (default 10s) and `--workers` (default 6). Controller-specific settings are in 9.1.1.
- Validate startup addresses, CA, timeouts, and retries during assembly. Read the Git Server address from Config/services each round and classify failures under that service-configuration contract. Invalid static configuration fails startup, not individual reconciliation or HealthChecker. Build Controller freezes the image in spec.image at creation; this controller uses it directly.

### 2.2 Component dependencies and framework interfaces

Implementation entry points are grouped by responsibility; code defines exact signatures.

| Responsibility | Main implementation |
| --- | --- |
| Assembly, entry guards, phase progression | `controller.go`, `reconcile.go`, `init.go`, `advance.go` |
| Dependency parsing, caches, persisted graph | `specparse/`, `specdepends.go`, `specdcache.go`, `dcg.go`, `graph.go`, `cache.go` |
| Job dispatch, backfill, child cleanup | `jobs.go`, `cleanup.go` |
| Repository metadata and single-build inputs | `rpmver/`, `single_repository.go`, `bootstrap_repo.go` |
| API adaptation and observability | `client.go`, `conditions.go`, `metrics.go`, `logging.go` |

These entry points are under `pkg/controllers/buildinfo/`, except shared clients in `pkg/clients/`.

**Client layers:** shared apiserver and git-server clients live in `pkg/clients/apiserver` and `pkg/clients/gitserver`. The controller's client.go defines its minimal `Client` and typed adapter. The injected `gitserver.GitServerClient` is used only for ExecCommand.

ExecCommand downloads specs under 6.2.2 using Snapshot.spec.packageRepos[].url and the corresponding status commitID. It does not check readiness or submit synchronization tasks: Snapshot Controller submits mirror synchronization and waits for freshness during source resolution; BuildInfo reuses the completed local mirror (A.2). GVR constants belong to `pkg/source`.

- `Controller` holds BaseController (queue/workers), Client, GitServerClient, clock.Clock, and configuration.
- Inject `k8s.io/utils/clock`: RealClock in production, testing.FakeClock in tests. Business code must not call time.Now()/time.Since() directly (8.1.2).
- The initializer constructs Client, registers buildinfos PollingSource handlers, and creates BaseController.

Sections 4 and 6.1 define enqueueing and reconciliation order.

### 2.3 PollingSource assembly semantics

Register buildinfos handlers before Source startup; Manager starts workers after initial Source synchronization. Section 4.2 defines filtering and cache invalidation. Reconciliation does not read Source's internal snapshot.

### 2.4 PollingSource API interactions

Use global `GET /apis/ebs/v1/buildinfos` with two paginated sources: business filtering uses `status.phase!=Completed,status.phase!=Failed,status.phase!=Aborted`; deletion filtering uses `metadata.deletionTimestamp!=null`. Both request metadata only and feed the same queue. Deleting terminal objects still reconcile. Pagination and failure recovery use the common PollingSource.

### 2.5 Coordination with Build Controller and cross-component contracts

BuildInfo and Build share Project and name; B.2 defines creation inputs.

- Build Controller reads BuildInfo in three steps, giving terminal-closing conditions precedence over specResults:
  1. Read phase: Completed means the build-stage flow ended, **not that it succeeded**.
  2. Read conditions: ReleaseUnavailable, RpmRepoUnavailable, and SnapshotUnavailable stop dispatch and converge under 5.5. SpecDependsFillFailed with SpecifiedBuildSetEmpty is only for single empty-set failure. Incremental/specified parsing failures create PrepareFailed entries with per-entry diagnostics; failed seeds or an empty build set do not directly terminate them as failures.
  3. Aggregate specResults. Non-single with publication enabled enters publication even with failed specs; BuildSucceed=False records incomplete build success. Ready publication can still produce Success/publish, with failed specs retried by the next incremental Build. Single or publish=false finishes Success/Failed at stage build according to BuildSucceed. A nonpublishing non-single RpmRepo still independently converges its staging repository. Empty incremental sets follow Build Controller's aggregation contract. BuildInfo is created only after Build Prepared, when seeds are confirmed.
  - Failed causes Build Failed/build without waiting for RpmRepo; Pending/Processing causes Build to wait for another round.
- Persist BuildPayloadInvalid=True before stopping new dispatch. Reuse the parent-abort Job scan and best-effort `/abort`; once every visible nonterminal Job has been attempted, write BuildInfo Failed without waiting for terminal Jobs or requiring abort success. Build then writes Failed/build without aggregation/publication. RpmRepo stops later staging/publication actions after observing Failed and closes its own failure path. Detailed configuration errors remain only in BuildInfo condition messages.
- Build `/abort` synchronously sets Build.status.phase=Aborted. Each reconciliation's guard stops new dispatch and lists Jobs by Project and ebs.io/build-name, with full pagination. Attempt at most 100 aborts per round (a fixed code constant), carrying observed UID; preserve terminal Jobs and treat 404 as absent. Log individual failures/unknown outcomes and continue. Between batches keep BuildInfo nonterminal and requeue after 1s, relisting each round. Track attempted names/UIDs and failure summaries in memory by BuildInfo UID, so failed Jobs do not monopolize later batches. Restart rescans and may repeat attempts, relying on idempotent abort. Deletion, terminal state, or cache expiry clears progress. After all batches, record failure count and at most three examples in JobAbortFailed=True/reason=JobAbortFailed when failures exist; List failure also records that condition. Do not write BuildInfo state during batches; finally write Aborted without waiting for failed Jobs or Runner to stop, and do not continue reconciliation because of those failures. Retry terminal writes through normal write-error handling. Context cancellation ends the attempt for later recovery. Jobs may remain running and require operational `/abort`; terminal BuildInfo provides no background compensation. A physically absent parent Build or Terminating Project follows direct-terminal rules. A deleting parent instead stops production and waits for reliable Build-driven cleanup. Already terminal BuildInfo keeps its business result but remains subject to Build deletion.

Public fields are defined by [data models](../../zh/design/data-models.md) and api/ebs/v1. Appendix B defines access and field consumption; Section 11 defines cross-component acceptance.

## 3. Invariants

| ID | Invariant and rule location |
| --- | --- |
| G-01 | Never modify Build; see B.1 for access |
| G-02 | Persist BuildGraph before updating the cache or creating Jobs based on it; version it independently of BuildInfo (B.9) |
| G-03 | Follow dispatch-count and failure-relaxation rules in 6.4.2; do not duplicate Jobs |
| G-04 | Do not share Jobs across BuildInfos; association is defined in 7.2.1 |
| G-05 | Terminal business states stop progression; see event/entry checks in 4.2/6.1 |
| G-06 | An aborted or physically absent parent causes Aborted under 6.1; deletion stops production and uses Build cleanup under 7.1 |
| G-07 | Never block waiting for Jobs; use queue results in 6.5 |
| G-08 | Job creation obeys B.3.1's label contract |
| G-09 | Never reselect existing cycle-break nodes; see 6.2.1/6.4.6 for initial selection and new cycles |

## 4. Events and local indexes

### 4.1 Queue key

```text
{namespace}/{name}
```

BuildInfo shares its name with Build; namespace identifies Project. UID is not encoded in the key. Reconciliation GETs the latest BuildInfo (6.1) and writes with resourceVersion optimistic locking (8.2.2), preventing an old round from updating a same-name replacement.

### 4.2 BuildInfo events (PollingSource)

- Add/Update first clear any DCG tombstone (4.4), then enqueue server-filtered objects. Normal Completed/Failed/Aborted objects are excluded (G-05); workers still check the latest phase after GET. Do not compare resourceVersions: every periodic Update, including an unchanged version, must enqueue to recover missed events, slow retries, and restored external dependencies. The queue coalesces keys.
- Delete only marks a DCG tombstone for later sweeping (4.4), without enqueueing or performing deletion. Disappearance from a filtered result is not physical deletion; reconciliation's GET 404 handles absent objects (E-10).

Handlers only check type, manage tombstones, and enqueue: no apiserver I/O or state-machine work. The business global List excludes terminal phases and requests includeFields=metadata. Objects without phase can enqueue, but workers skip according to the current phase after GET. A filtered Delete after terminal transition is only a tombstone event, not physical deletion.

### 4.3 Periodic resynchronization

PollingSource polls every 10s by default (`--poll-period`), covering lost events, slow retries, and restart recovery. Waits such as unconfirmed repository consumption or unavailable edge-expansion data return zero result + nil and rely on periodic OnUpdate (4.2/4.3).

### 4.4 Cache lifecycle and failure counters

B.9 defines DCG, B.10 RPM metadata, and B.11 specDepends/spec-file caches. They share these lifecycle rules.

**DCG acquisition:** whenever a graph is needed, check BuildGraph metadata first. Reuse memory only for matching UID/resourceVersion; otherwise GET the full graph. Only initial-creation NotFound permits creation (B.9). On load, recompute cycleNodes and read persisted bootstrapBreak flags without reselecting break nodes.

**Invalidation:** dcgDict, rpmMetaSources, and specDependsCache are scoped by namespace/name. Invalidate immediately when reconciliation observes terminal state or GET 404. OnDelete only marks a tombstone; Add/Update clears it during the grace period. A sweeper or lazy event cleanup removes expired entries. The grace period in 9.1.1 prevents a temporary empty list from causing a reconstruction storm. Global specFileCache uses LRU only and is not invalidated with BuildInfo terminal state.

**Counters:** rpmRepoReadyFailures and snapshotReadyFailures are per-BuildInfo in-memory maps protected by RWMutex. Each stores ConsecutiveFails, LastReason, and LastMessage, without TTL or persistence.

| Counter | Increment checkpoint | Reset in the current round | Scope |
| --- | --- | --- | --- |
| rpmRepoReadyFailures | Staging/bootstrap XML parsing failure | XML ready, or temporary absence/query/download failure rather than parsing failure | Consecutive parsing failures only; empty contentURL is not failure; also applies to single with prefer |
| snapshotReadyFailures | Current Snapshot GET 404/5xx/timeout in Pending or Processing | Current Snapshot GET succeeds | No historical Snapshot reads |

Increment at most once per round, retaining its first parsing-failure checkpoint. Defaults/thresholds are in 9.1.1; reasons in E-29/E-30. Temporary RpmRepo absence, network failure, and XML download failure continue waiting with RpmRepoRetrying=True, regardless of count. Invalid URLs and deterministic 4xx rejection stop immediately. Below threshold, parsing failure writes RpmRepoRetrying; at threshold atomically clear it and set RpmRepoUnavailable, then enter 5.5. Clear counters only after confirming the stop marker, or immediately on terminal/deletion without tombstone grace. Restart before persistence resets counts; a persisted marker resumes 5.5 without dispatch.

## 5. State machine

### 5.1 BuildInfo phase state machine

Phases are Pending / Processing / Completed / Failed / Aborted. Failed is configuration-validation failure for E-31 only. parentAbortGuard sets Aborted (G-06/E-03/E-20).

```text
Build Controller creates BuildInfo in Prepared
                      |
                   Pending
                      | assemble dcgDict, break cycles, submit Jobs
                   Processing
                      | list Jobs by labels["ebs.io/build-name"], backfill specResults
                      | advance downstream, create Jobs; all results terminal (5.4)
                   Completed

Parent Build Aborted/absent: parentAbortGuard -> Aborted; retain object
Project Terminating: parentAbortGuard -> Aborted; retain object
Single empty packages/build set: SpecifiedBuildSetEmpty -> Completed
Incremental/specified empty sets: normal completion, possibly with package-level degradation
Release Failed: ReleaseUnavailable -> wait for all existing Jobs terminal -> Completed (5.5/E-28)
Repository configuration/permission error or XML failure threshold: RpmRepoUnavailable -> wait -> Completed (5.5/E-29)
Current Snapshot query failure threshold: SnapshotUnavailable -> wait -> Completed (5.5/E-30)
Invalid buildPayload YAML/top-level type/rpmbuild_script: BuildPayloadInvalid -> best-effort abort -> Failed (E-31)
```

Pending → Processing → Completed is one-way. E-31 may reach Failed from Pending or Processing; **no rollback**. Completed/Failed/Aborted are terminal and excluded from normal business enqueueing (G-05); deletion is handled separately.

### 5.2 Unified result state machine

status.specResults keys are `repository/spec-file`; repository preparation failure or stopping before discovering specs uses `repository/`. See [BuildInfoStatus](../../zh/design/data-models.md#buildinfostatus). Successful parsing requires specName; failed parsing or stopping before parsing may leave it empty. Keys never migrate.

Normal results progress Prepared → Running → Succeeded / InstallFailed / BuildFailed. Preparation failure writes PrepareFailed; unsupported architecture writes ArchUnsupported; pre-dispatch missing dependencies write RpmDependsMissing; explicit creation rejection writes BuildFailed. Retryable input errors do not write PrepareFailed. A rebuild entering Running clears prior-generation diagnostics and missingDeps.

### 5.3 Install-check result semantics

InstallFailed means building succeeded but install checking failed; artifacts may still upload and materialize. Dependency progression treats Succeeded and InstallFailed as build success, subject to repository confirmation, effective required count, and rebuild consistency. InstallFailed missingDeps drives dynamic edge expansion. The next generation replaces the result; no separate install-state field is retained.

### 5.4 All-terminal predicate

Every result must be terminal. Succeeded and InstallFailed must also reach effective required (ordinary nodes 1, cycle nodes 2; deterministic upstream build failure may cancel rebuilding; single uses 1). PrepareFailed, BuildFailed, RpmDependsMissing, and ArchUnsupported do not wait for dispatch counts.

Persist Prepared entries for the parsed build set before creating any Job. Retain preparation failures so partial success in a repository cannot hide failures. Completed means reconciliation ended, not universal success. Parent Build requires nonempty results with every entry Succeeded. An individually Aborted Job backfills BuildFailed; parent Build abort uses the entry guard.

<a id="65-停止派发后的异常收敛"></a>

### 5.5 Convergence after dispatch stops

E-28/E-29/E-30 use **stop dispatch → wait for existing Jobs → Completed**, preserving Pending/Processing while PollingSource drives waiting. Completed does not guarantee package success.

E-31 does not wait this way. Stop new creation and first persist BuildPayloadInvalid=True/reason=BuildPayloadParseFailed while retaining Pending/Processing; never dispatch before confirmation. Then use the parentAbortGuard scan/progress mechanism: fully paginate Jobs by Project/build-name; skip terminal Jobs; attempt UID-qualified abort for at most 100 visible nonterminal Jobs per round. Treat 404 as absent, log individual failures/unknown outcomes, continue, and delay later batches 1s. Track attempted names/UIDs and summaries in memory by BuildInfo UID; restart rescans and relies on idempotent abort. List failure records JobAbortFailed, retains the stop marker, and retries; an incomplete list cannot finish attempts. Once all visible Jobs have been attempted, write Failed and, if failures exist, JobAbortFailed=True/reason=JobAbortFailed with count and at most three examples. **Neither actual Job termination nor abort success is required.** Confirm/retry Failed writes under 8.2.2/8.2.3, then clear progress and stop reconciliation. Keep specResults and PrepareFailed entries; do not backfill later/running results. Operators handle surviving Jobs. Parent abort/deletion and Project Terminating guards retain precedence. RpmRepo stops only actions after observing Failed; accepted Artifact Manager operations cannot be rolled back.

The following applies only to E-28/E-29/E-30:

1. Immediately stop all new Jobs, including bootstrap/rebuild, and persist ReleaseUnavailable / RpmRepoUnavailable / SnapshotUnavailable=True without changing phase. Keep the initial reason/message; recovery never clears this marker or resumes dispatch. Route writes under 8.2.2/8.2.3 and end on failure. Clear counters only after confirmation. E-31 messages also require sanitization/length limits, never the complete raw payload.
2. Entry first excludes absent/deleting/terminal objects and runs parentAbortGuard. A stop marker bypasses Snapshot/RpmRepo reads, parsing, graph creation, and edge expansion. Restart resumes from the marker without recounting.
3. Fully list associated Jobs and backfill each known spec's latest Job. Completion covers all generations and out-of-build-set Jobs, not only latest ones. Failed pagination forbids partial-result use or Completed; retry under 6.5.
4. Wait for any Pending/Running/unknown/empty Job phase. Once every created Job is terminal, mark unfinished entries BuildFailed with the short message “dispatch stopped; see BuildInfo conditions,” keeping details only in Conditions, then write Completed. Preserve existing terminal entries/diagnostics. In Pending or without parsed entries, add missing repository-level BuildFailed results (`repository/`, empty specName, dispatchCount=0): use Build.spec.packages for single/specified scope; otherwise read Snapshot metadata and spec.packageRepos.name, not live Project. Failed reads retain the marker and retry. See 5.5.1 for late creation.
5. Do not abort/delete existing Jobs, wait for materialization/sourceJobNames, or require cycle rebuild counts. Mark undispatched specs failed without fabricating Jobs. Completed preserves the cause; Build and RpmRepo follow existing contracts.
6. PUT only changed state while waiting; return zero + nil, with no timeout or false completion of running Jobs. Clear caches only after confirmed Completed. Failed writes retain the marker and relist next round. Parent abort/physical absence and Project Terminating still write Aborted; parent deletion takes precedence under 7.1.

#### 5.5.1 Batched creation confirmation and restart recovery

Dispatch uses deterministic Job names and at most 20 CreateJob requests per round. Immediately update dispatchCount and build state in this round's memory after confirmed creation for subsequent gates. Do not write the parent before each CREATE; persist one batch confirmation afterward. Any intermediate status write merges already confirmed creations. After failed persistence/crash, fully list Jobs next round and recover by identity/generation. Creation 409 requires GET identity verification. Unknown with a GET hit confirms; GET 404 returns a retryable error, then retries the original name/generation next round. E-28/E-29/E-30 wait through complete Job listings; E-31 only scans and attempts abort.

A confirmation 404 cannot prove an unknown CREATE ultimately failed. After stopping, handle only visible Jobs without new CREATE; Section 7.1 defines the late-creation remnant risk.

## 6. Reconcile flow

### 6.1 Main flow

```text
BuildInfoController
  PollingSource -> periodic lists -> Add/Update/Delete
  Handlers (memory only, no apiserver I/O)
    Add/Update -> clear DCG tombstone -> filter/enqueue Pending or Processing
    Delete -> mark tombstone for grace-period cleanup (4.4)
  reconcile(ctx, key)
    GET latest BuildInfo
      404 -> log, invalidate dcgDict, return nil (E-10)
    deleting -> finalizer cleanup (7.1)
    Completed/Failed/Aborted -> return nil
    parentAbortGuard
      GET Project: errors -> backoff; 404 -> log/return nil, no terminal write (E-21)
      Project Terminating -> Aborted, invalidate cache (E-20)
      GET Build: errors -> backoff
      Build absent -> Aborted, invalidate cache (E-03)
      Build deleting -> stop production, await BuildInfo deletion (7.1)
      Build Aborted -> best-effort Job abort, record failures, Aborted, invalidate cache (G-06)
    BuildPayloadInvalid marker -> best-effort abort, then Failed without terminal-Job wait
    other stop marker -> list/backfill only, Completed after all Jobs terminal (5.5)
    validate fixed buildPayload YAML/map/rpmbuild_script
      deterministic error -> persist BuildPayloadInvalid/BuildPayloadParseFailed -> abort -> Failed (E-31)
    releaseFailedGuard (after parent guard, before phase dispatch; skipped for single)
      reuse parent Build type; GET same-name RpmRepo once for this round (B.4)
      network/timeout/5xx/429 -> RpmRepoRetrying, error/backoff; no parse-failure count
      400/401/403/422 -> RpmRepoUnavailable/RpmRepoQueryRejected (E-29)
      404 -> RpmRepoRetrying, log, CONTINUE without held RpmRepo (E-16)
      release Failed -> ReleaseUnavailable/RpmRepoReleaseFailed -> stop/wait (E-28)
    deterministic repository error or XML parsing threshold -> RpmRepoUnavailable (E-29)
      clear RpmRepoRetrying atomically on escalation; transient nonparse errors reset counts
      clear RpmRepoRetrying after repository/required metadata recovery
    phase Pending -> initBuildInfo (B.11 inputs/cache, build set, DCG, cycle breaking, dispatch)
      single -> direct selected-repository assembly/dispatch, no graph/order (6.2.3)
    phase Processing -> advanceBuildInfo (backfill, downstream, completion)
    terminal -> defensive return nil and invalidate cache
    unknown phase -> log error, return nil
  ebs-apiserver REST API
```

A held RpmRepo is reused for init step 0 reverse lookup/step 2 and advance step 2.2 without another GET. Missing RpmRepo differs from a failed query: 404 continues this round with no initial graph, an empty RpmRepo reverse-lookup layer, deferred dependency decisions, and no install-edge expansion (E-16); 5xx ends the round with an error.

Business Sync returns `(ReconcileResult, error)`. “Return nil” above means zero ReconcileResult + nil. Section 6.5 defines normal waiting, fast/slow retry, and PermanentError (no error retry, but no permanent key suppression). Sections 8.2.2/8.2.3 define conflicts and unknown writes.

### 6.2 Initialization (Pending → Processing)

This section defines order; classify failures under 6.5 and writes under 8.2.2/8.2.3. Single differences are in 6.2.3.

0. **Assemble/select:** read current Snapshot and persisted parent Build.spec.packages; select under 6.2.2 without historical Build/BuildInfo/Snapshot queries. B.11 defines caches/source fetches. Current Snapshot failures use 4.4/E-30 and stop immediately under 5.5 at threshold. Transient source-fetch failures block later steps; deterministic failures use E-23/E-24.
1. **Read Jobs:** fully list by build-name for initial-graph eligibility and backfill; failure ends the round.
1.5. **Architecture:** reuse the parent-guard Build; E-19 defines empty-arch defense.
2. **Acquire/persist DCG:** verify/create BuildGraph under B.9. Initial creation requires a held RpmRepo and ready required metadata. C.1 defines edges and 6.2.1 selection. Graph construction errors record DcgBuildFailed and wait; persistence failure permits neither cache update nor Job creation. Clear DcgBuildFailed on acquisition success; unavailable graph objects record BuildGraphUnavailable. Single skips this step.
3. **Precreate/backfill/dispatch upstream-free specs:** derive the build set from persisted graph nodes, persist Prepared entries, then backfill by Job payload source key without overwriting confirmed states/counts. No dispatch after write failure. Validate architecture/dependencies/resources and create at most 20 Jobs per round using BuildInfo.spec.image.
4. **Bootstrap:** apply selected breaks and gate 3 of 6.4.5 for first dispatch; do not repeat bootstrap. Cycle-breaking errors record DcgBuildFailed and wait.
5. **Finish initialization:** an empty set not intercepted by step 0's deterministic failures becomes Completed. A nonempty set becomes Processing only after dispatch traversal in steps 3/4 finishes. Prepared entries created in step 3 define the completion baseline (5.4).
6. **Write:** PUT only real changes (6.3); subsequent Processing rounds advance the build.

Pending, Processing, and single share the 20-CreateJob budget. If another candidate remains after exhaustion, return `ReconcileResult{Requeue: true}` immediately; do not prematurely transition Pending → Processing or perform Processing completion. Batch-persist confirmations under 5.5.1 and resume from fresh state next round.

#### 6.2.1 Cycle-breaking algorithm

Cache.dcgDict holds the in-process DcgDict concrete struct/methods in pkg/controllers/buildinfo. Persist its result to BuildGraph.status.nodes (G-02); memory is only acceleration. See B.9 for acquisition, first creation, and restart loading. Node fields are in B.9; indegree is len(InDep)+len(InstallInDep), not a separate field.

**Cycle detection:** Kosaraju computes SCCs rather than enumerating elementary cycles. An SCC is cyclic if it has more than one node or a singleton self-edge in outDep. cycleNodes is the union of all original-graph SCC members with size >1 and all self-loop nodes, exactly the set of nodes on any elementary cycle.

**Break selection by iterative peeling:**

1. Run Kahn progression using only SCC-internal edges until stalled with unprocessed nodes. Select the unprocessed node with largest outDep (downstream list), breaking ties by lexicographically greatest spec name. Mark it processed and continue bookkeeping without mutating the real graph.
2. Stop when every SCC node is processed and the peeled graph is acyclic. Every elementary cycle must contain a selected node, or termination would be impossible; no cycle enumeration is required.
3. Removing one node breaks every cycle through it, so one selected intersection may cover several cycles.
4. Deduplicate selected nodes into GetBootstrapBreaks(). Process SCCs by lexicographically smallest member; fixed outDep/name tie-breaking gives deterministic selection across processes.
5. Incremental Kahn decrements each edge when its source is processed/removed. Per-SCC processing is O(V+E), independent of break count, with no exponential elementary-cycle enumeration, budget cap, or fallback branch.

Selection does not remove actual edges. Section 6.4.2 defines initial bootstrap, rebuilds, and failure relaxation; 6.4.5 defines dispatch gates.

#### 6.2.2 Complete specDepends assembly and build-set selection (step 0)

B.11 defines assembly/caching. Select the build set only in Pending, in two stages:

1. **Assemble the complete view.** Processing with a per-BuildInfo cache hit reuses the view without downloading/parsing. Pending reentry or a miss enumerates current Snapshot.packageRepoStatuses, downloads/parses every repository through git-server, applies unparsable_spec, and replaces the cache. The build-level source gate always passes; there is no repository-level eligibility filter. Global specFileCache deduplicates raw file downloads. Full/incremental/specified assemble all current repositories; single assembles only all selected repositories (6.2.3). This view is memory-only.
2. **Select specs.** Filter that complete view by build type. The build set is deterministic derived state, not a persisted spec field. BuildGraph.status.nodes covers parsed selected specs; specResults additionally retains preparation failures. Graph construction and dispatch consume selected SpecDepend entries.

**unparsable_spec:** BuildInfo.spec.buildPayload.unparsable_spec is a list of case-sensitive spec names matching specDepends map keys, not repoName. Download/parse normally and merge by specName first, then replace matched entries' in-memory BuildRequires with an empty map before caching. Raw specFileCache is unchanged. Processing reuses the overridden view; restart applies the frozen payload again. Missing/empty lists do nothing. A non-list value warns and disables the entire setting; non-string list entries warn and are ignored while valid names still apply. Unmatched names do nothing.

This removes only matched specs' build edges, reverse buildRequires selection, and pre-dispatch build-dependency checks. It does not remove requires/install edges, change other fields, suppress parse failure, or bypass actual rpmbuild dependency checks. It neither skips parsing nor guarantees Job success. Single already skips graph/dependency gates, so dispatch gains no additional exemption. This Controller-only key never enters Job payload; later Project changes do not affect existing BuildInfo.

**Incremental boundary:** after Snapshot Active, Build Controller uses the last successfully published baseBuildRef to compute changed repositories and repositories of failed specs, deduplicates them into Build.spec.packages, then enters Prepared before creating BuildInfo. BuildInfo neither selects historical rounds nor compares historical commits or reads historical BuildInfo. Empty packages is a valid incremental seed set. See [Build Pending](controller-manager~build-controller.md#52-pending).

**Failure ownership:** persist preparation errors by actual source key. Build Controller extracts/deduplicates/sorts repository names from non-Succeeded terminal keys for the next incremental round, not from condition messages or Job labels. Finally recovered entries are no longer failures.

For each assembly, enumerate packageRepoStatuses keys, using each repository's original Snapshot.spec.packageRepos URL and pinned status commitID. Defensive observation of missing/unready status is transient; permanent failures use E-24. Removed repositories are naturally absent. If any transient fetch fails, the view is incomplete: retain Pending, do not select a build set, and reassemble next round. Successful raw files remain cached so retries reparse locally without redownloading. With no transient failures, apply unparsable_spec and replace the complete cache. There is no PUT spec. Input/environment limitations in B.11 still apply to parsing reproducibility.

| buildType | Seeds | Downstream selection | Build set |
| --- | --- | --- | --- |
| full | Complete specDepends | None | Every parsed spec |
| incremental | All parsed specs from persisted parent packages | Direct dependents only | Seeds ∪ direct dependents, without recursion |
| specified | All parsed specs from named repositories | Same direct-dependent logic | Same selection as incremental; empty sets complete normally |
| single | All root specs in every selected repository | None | Selected repositories only; no graph/order, direct dispatch under 6.2.3 |

Empty incremental/specified sets become Completed, preserving preparation failures and package-degradation conditions. Build Controller supplies commit-change/new-repository/previous-failure seeds; this Controller does not recompute them or compare external bootstrap repositories. Runtime install dependency reverse lookup uses the RpmRepo layer below.

**Git reads and parsing:** do not submit synchronization tasks. Use original URL and pinned commit. Unready entries/transient requests keep Pending; permanent source/git-content/parse failures produce per-repository/spec PrepareFailed and skip the affected input under E-23/E-24. Single additionally applies its empty-set failure rule.

1. Enumerate with `ExecCommand(originURL, "git-ls-tree --name-only <commitID>")`; select `*.spec` lines from root entries only, never recursive subdirectories. Root basenames are unique; parse every root spec.
2. Look up raw content by commitID and basename including `.spec`. Hits make no git-server request. Misses use `ExecCommand(originURL, "git-show <commitID>:<path>")` and cache successful downloads immediately, independent of parse outcome. Parse under C.3. Specs within a repository are serial; one BuildInfo processes at most 20 repositories concurrently. Merge by repository/file lexicographic order for deterministic same-name overrides. Across all BuildInfos, at most 20 rpmspec subprocesses run concurrently.

A deterministic file failure skips only that file; a repository read failure skips that repository. All types share classification; only single fails closure when its final build set is empty.

**One-pass direct-downstream selection for incremental/specified:** use complete specDepends and this round's held RpmRepo (6.1). Without an inherited staging version, install reverse lookup is empty but spec buildRequires selection still runs. RpmMetaSources' RpmRepo layer parses the current contentURL, initially inherited and later advanced by materialization. It supplies RPM provides/requires/specName (sourcerpm-derived). A provider is a project output only if its specName belongs to the complete view; bootstrap layers are external and excluded from reverse lookup.

```text
buildSet = parsed specs belonging to repositories in Build.spec.packages
P        = { seed spec names, explicit seed spec.provides,
             RPM provides keys for seeds in the RpmMetaSources RpmRepo layer }
direct   = { spec in complete specDepends, outside buildSet,
             whose buildRequires keys intersect P }
         ∪ { rpm.specName in complete specDepends,
             where rpm is in the RpmRepo layer and rpm.requires keys intersect P }
buildSet = buildSet ∪ direct   # Do not repeat lookup using direct's provides
# Output: a subset of this round's complete SpecDepend entries
```

- Only original seeds contribute P. With A as seed, B depending on A, and C only on B, select A/B; select C too only if B was itself a seed.
- Key intersections are coarse recall without version filtering; extra rebuilds are acceptable. Version-aware provider selection belongs to graph construction (6.4.1/C.1).
- Seed names and explicit provides work even before a new seed has RPM outputs. RPM provides supplement them; install reverse lookup requires existing RpmRepo metadata. The in-memory pass adds no apiserver/git-server I/O.
- The buildRequires candidate pool is the complete current view, avoiding incomplete historical incremental candidate pools. Install candidates remain actual project-output RPM entries in the RpmRepo layer; external bootstrap packages cannot become project rebuild targets merely through a dependency match.
- Full/single do not expand; no type queries historical rounds here. Empty incremental seeds yield an empty set. E-23 defines parse failures.
- Throughout this document, “this round's complete specDepends” means the BuildInfo-level in-memory view held by reconciliation: reused on Processing hit, replaced on Pending reassembly/miss, never a persisted field.

#### 6.2.3 Single builds (single)

Single uses a **direct path**: assemble all selected repositories, skip graphs and dependency gates, persist all result entries, then dispatch directly in batches of at most 20 CreateJob requests. Specs have no ordering or upstream waits. This subsection governs all single exemptions.

**1. Assemble selected repositories:** use packages' current Snapshot status entries and the per-BuildInfo cache. Processing hits reuse; Pending/misses fetch all selected root specs from original URLs/pinned commits, using raw-file LRU, then replace the view. Do not traverse other repositories. Missing status/still resolving is defensive transient waiting, not permanent absence. A name absent from Snapshot.spec.packageRepos is deterministically skipped with SpecCommitMissing and a message identifying that absence. Permanently failed entries likewise skip the repository with SpecCommitMissing. Deterministic file failures skip only that spec with per-result diagnostics. A ready repository with no specs produces repository-level PrepareFailed. Empty packages writes SpecDependsFillFailed/SpecifiedBuildSetEmpty and Completed with empty results; Build's aggregation then fails. The view itself is the build set, with no expansion/PUT spec. B.11's input/environment validity still applies; URL+commit alone cannot guarantee arbitrary macro determinism.

**2. Direct dispatch:** skip graph acquisition/creation, cycle breaking, RpmRepo readiness, and releaseFailedGuard. Read neither current nor historical RpmRepo. After persisting all result entries, create Jobs without upstream-terminal, build-dependency, repository-confirmation, or rebuild-consistency gates. Retain deterministic architecture validation (E-19 → ArchUnsupported without dispatch) and resource-configuration pause semantics (E-27 → wait without package failure). Populate fields under B.3; calculate prefer per Job when configured without enabling graph gates. Increment DispatchCount and set Running normally.

**3. Job payload repo (stable release + bootstrapRepos):**

- Do not query historical Builds/baseBuildRef/RpmRepo. At first new dispatch in a round, select Project's ebs.io/artifacts instance (default `default`) and parent Project/Arch, matching that batch's upload annotation.
- Construct `artifact://{instance}/repositories/{project}/{arch}/` with safely encoded path segments and trailing slash. Resolve artifactManagers[instance].internalURL from this round's Config/services snapshot; GET the stable endpoint's `repodata/repomd.xml` over management HTTP(S). Do not scan publication history or directory listings.
- Only 200 with valid repomd.xml adds the stable repository at priority=10. Only `404 + code=ReleaseNotPublished` means no active publication and permits omission. Ordinary 404, ReleaseNotFound, network/timeout, 429/5xx, or a missing published file pauses new dispatch and retries after existing-Job backfill. Authentication/parameter/configuration errors return PermanentError, never silent fallback or package failure. See E-32 and Artifact Manager's stable-entry confirmation contract.
- Append architecture-expanded bootstrapRepos URLs in declared order at priority=99; do not append arch again to the stable entry. Before publication, use bootstrapRepos only, never buildPayload.repo. If no URL remains, persist RpmRepoUnavailable=True/reason=BootstrapRepoRequired and stop under 5.5: finish immediately if no Jobs, otherwise wait for terminal Jobs; unfinished entries become BuildFailed, BuildInfo Completed, and parent aggregation Failed. Recovery does not resume after the stop marker.
- Read instance configuration/confirm publication once per round when new creation is first needed, sharing it across at most 20 requests. Do not cache “not published” across rounds or confirm during result-only/backfill/convergence rounds. Existing Jobs retain payload; later batches reconfirm; retries keep deterministic names.
- Confirm only the entry, not all RPMs. Use shared `--artifact-manager-timeout` (30s default) and round context; bound repomd.xml to 1 MiB and error bodies to 64 KiB. Reject cross-origin redirects, missing repomd root/valid metadata references, and oversized/malformed responses.
- With prefer, read metadata from the selected stable and bootstrap repositories. Never indefinitely cache stable metadata by URL: fetch repomd at least each round and update from its actual references. Apply B.10 failures without stale-version fallback. Without prefer, no primary/filelists download is needed.
- The stable entry is mutable and contains only formally published packages. Different batches, or HTTP requests within one Job, may cross versions. Snapshot fixes sources, not repository contents. Artifact Manager defines switching-time metadata 404/retry behavior.

**4. Simplified Processing:** perform only ListJobs/backfill and completion (6.3 steps 1/2/5). Choose the latest Job under 6.4.3 and raise dispatchCount to the maximum verified generation. Skip dispatch-data reads, graph acquisition, dynamic install edges, and downstream progression. Required is always 1 without DispatchRequirements; use 5.4's terminal predicate.

**5. Failure and idempotency:** Job failure gives BuildFailed with no retry generation; all-terminal gives Completed with results preserved. ListJobs recovers creation-before-status-write failures without duplicates (E-11). Preparation errors use `repo/` when files are unknown/absent and `repo/file.spec` when known, never enter the graph, but participate in aggregation. If all selected repositories fail preparation, retain PrepareFailed entries and write SpecifiedBuildSetEmpty + Completed; parent fails and failed writes retry.

### 6.3 Build progression (Processing)

Entry guards are in 6.1; stopped objects use only 5.5. Single executes steps 1/2/5.

1. Empty specResults in Processing is anomalous: log error and wait for intervention, without phase rollback or automatic terminal state (E-01).
2. Fully list Jobs, select latest per spec (6.4.3), restore dispatch counts (6.4.2), and backfill results (6.4.4/6.4.6). List failure ends the round.
2.1. Reuse the parent-guard Project without another GET.
2.2. Read current Snapshot (4.4/E-30), obtain complete specDepends (B.11), reuse held RpmRepo, and refresh RPM metadata (B.10). Apply E-16/E-29 and stop under 5.5 at escalation; never dispatch from an incomplete view.
3. Acquire the persisted DCG under 4.4/B.9; failure blocks progression.
3.1. Create a candidate install-edge expansion, append new break nodes, and persist under 6.4.6. Replace memory only after success; no write for unchanged graph and no dispatch from an unconfirmed candidate.
4. Traverse SortedNodes plus remaining nodes. Skip specs that reached effective required or have a running Job. Handle failed upstreams, E-19 architecture, 6.4.5 gates, and 6.4.1 availability before B.3.1 creation, using frozen spec.image. Undispatched initial/new break nodes use the bootstrap exemption.
5. Check 5.4: write progress if incomplete, otherwise Completed while retaining results for parent aggregation. Periodic Update drives waiting.

Shared init/advance writes deep-copy the old status and use reflect.DeepEqual for dirty checking; no changes means no PUT. Never log success for failed writes. Apply conflict/Unknown rules in 8.2.2/8.2.3.

### 6.4 Key semantics

#### 6.4.1 Exact meaning of dependency satisfaction

Both conditions must hold for spec S:

1. Every upstream in InDep ∪ InstallInDep is terminal: Succeeded, InstallFailed, PrepareFailed, BuildFailed, RpmDependsMissing, or ArchUnsupported. Failed upstreams do not trigger a separate upstream-artifact decision. Rebuild cancellation follows 6.4.2; undispatched downstream specs instead decide their own availability under condition 2. Missing dependencies mark **S itself** RpmDependsMissing without creating a Job, not recursively propagating failure through outDep (E-17).
2. Every buildRequires entry in this round's specDepends, excluding buildRemoves, is available with its VersionConstraint in layered RpmMetaSources: RpmRepo first, then bootstrap sources in declared order. Within each source, try providesInfo capability lookup then RpmByName fallback (C.1/B.10). After successful upstream publication confirmation and terminal failed upstreams, remaining absence is real: set RpmDependsMissing with missing names. Existing v1/historical/alternative/bootstrap packages permit best-effort dispatch. Incomplete repository/metadata reads leave the decision pending, never “missing.” Empty contentURL is a normal empty RpmRepo layer: fall through to bootstrap without a failure count or pending decision. Install dependencies order builds but do not participate in this existence gate; runtime checking handles residual failures (6.4.6).

Graph edges derive from version-aware matches of buildRequires or install dependency names to provider outputs (C.1), producing merged outDep, build inDep, and installInDep. Capability names need not equal RPM names (virtual provides/sonames); both lookup stages remain within each source before falling through to later layers. Invalid comparison candidates such as empty versions are unavailable, but RpmDependsMissing may be decided only after successful metadata reads. VersionSatisfies uses RPM epoch:version-release comparison.

An upstream-free spec trivially satisfies condition 1 but still requires condition 2 in init: held RpmRepo and available dependencies, or missing-dependency failure/metadata wait. Single bypasses condition 2.

#### 6.4.2 Exact meaning of cycle breaking

During init, GetBootstrapBreaks supplies nodes whose first Job ignores indegree (bootstrap, count 0 → 1). During Processing, every cycle node, break or non-break, can rebuild after successful upstreams (count 1 → 2, back to Running). Normal required is 1; cycle required is 2. Selection occurs only during init, except appending breaks for new runtime install cycles (6.4.6); never reselect initial breaks. DispatchCount provides idempotency and prevents retaining an obsolete terminal result after dispatch.

Two failure relaxations apply:

1. `effectiveRequired(S)=1` if any direct build/install upstream is BuildFailed, RpmDependsMissing, PrepareFailed, or ArchUnsupported; otherwise use DispatchRequirements(S). Cancel S's rebuild because failed upstreams will produce no new final artifacts. A successful v1 does not flip to failure merely because its required count was reduced. Completion, dispatch-count checks, and consistency gates all use effective required.
2. If a final rebuild fails despite a successful earlier generation, the latest Job still yields BuildFailed with diagnostics—never retain the earlier result as the spec outcome. Downstream availability checks may nevertheless find usable published v1 artifacts and dispatch best-effort. Publication gates obtain the latest Job name from this round's listing, not a stored specResults name.

backfillJobs raises DispatchCount to max(current count, highest verified generation for this spec), recovering lost status writes. Jobs without generation annotation do not contribute.

#### 6.4.3 Selecting the latest of multiple Jobs

Choose the maximum `(metadata.creationTimestamp, metadata.name)`, with lexicographically greatest name breaking timestamp ties. Parse RFC3339 (including fractional seconds) into metav1.Time; invalid/zero timestamps sort first. Map the selected Job under 6.4.4; Pending must give Running, never the prior generation's terminal result.

Do not sort by status.startTime: a queued rebuild has no startTime and would incorrectly lose to an earlier Succeeded Job, prematurely satisfying allTerminal. Apiserver creationTimestamp is set at creation and supplies the generation ordering.

#### 6.4.4 Job phase backfill

| Latest Job | Unified result | Diagnostics |
| --- | --- | --- |
| Pending / Running | Running | Clear previous diagnostics/missingDeps |
| Succeeded with result Succeeded / InstallFailed | Corresponding result | See 6.4.6 |
| Succeeded with result BuildFailed | BuildFailed | Job reported build failure |
| Failed | BuildFailed | Identify failed Job, for initial/rebuild alike |
| Aborted | BuildFailed | Identify aborted Job; parent abort uses the entry guard |
| Empty/unknown phase | Preserve current result | Log anomaly; not completed |

#### 6.4.5 Dispatch gates (rebuild consistency, repository confirmation, bootstrap exemption)

advanceDownstream applies consistency and publication gates; failed gates wait without conditions. Init step 4 applies bootstrap exemption. Nodes with failed upstreams have effective required=1 and no rebuild gate. Install failure creates no special retry path: new-cycle second dispatch follows ordinary consistency, publication, and dependency checks. Single bypasses all these gates.

1. **Rebuild consistency (break nodes exempt):**
   - Non-break nodes' second/later dispatch waits for every upstream to reach its effective required count and successful build result, ensuring final rebuilt artifacts rather than bootstrap output.
   - A cycle node's direct downstream outside the cycle must, on its first dispatch, wait for all cycle upstreams to reach effective required and successful result. Noncycle upstreams use normal terminal/publication checks. This avoids consuming temporary v1 without introducing a wait cycle outside the SCC.
   - Break nodes' own rebuilds are exempt: requiring every upstream rebuild first would deadlock the cycle. They necessarily break the cycle using upstream v1.
2. **Repository-consumption confirmation:** for every direct build/install upstream with Succeeded or InstallFailed, its latest Job name must appear in the same-name RpmRepo.status.repository.sourceJobNames. Reuse held RpmRepo and Job list without extra queries. Failed upstreams do not wait for materialization; 6.4.1 decides availability, including failed best-effort rebuilds.
   - RpmRepo Controller accumulates consumed Job names after successful batches. Attributable invalid inputs go to skippedJobNames and are regrouped, not considered published. See [RpmRepo design](../../zh/design/controller-manager~rpmrepo-controller.md).
   - Batch failure with release.phase=Failed triggers E-28/5.5. Merely skipping one Job does not, so dependent specs may wait indefinitely (BI-01 in 10.1).
3. **Bootstrap exemption:** only BootstrapBreak=true with DispatchCount=0, including initial breaks still undispatched in Processing and newly added runtime breaks.
   - Init and Processing use the same rule. Skip all build/install upstream-terminal, consistency, and publication gates, regardless of upstream cycle membership. Retain only build-dependency availability (6.4.1 condition 2).
   - Missing dependencies, pending metadata, and empty repositories follow 6.4.1/B.10, with no special retry policy.
   - Already dispatched newly selected breaks are not exempt; with required=2, rebuild through ordinary gates.

Repository XML covers only the physical version currently referenced by contentURL. A successful Job can precede materialization; releasing downstream solely on Job terminal state would run against unavailable dependencies.

#### 6.4.6 Install-result backfill and dynamic runtime edges

Install edges order builds initially (C.1); runtime InstallFailed may add missing edges. Residual InstallFailed remains in Completed and becomes a next-round incremental seed via Build Controller's source-key extraction. This Controller does not query history.

The build script writes `/workspace/job-result.json`; Runner copies it into Job.status.result. Only install-dependency-check failures provide missingDeps, for example:

```json
{
    "status": "InstallFailed",
    "missingDeps": {
        "acl": {
            "neededBy": "glibc",
            "versionRequests": { "ge": "2.3.5", "le": "2.3.6" }
        }
    }
}
```

missingDeps uses public MissingDep; version operators are VersionConstraint's lowercase JSON fields. applyJobPhase backfills the latest Job:

| Job/script result | Action |
| --- | --- |
| phase Succeeded, result Succeeded | Succeeded; clear old missingDeps |
| phase Succeeded, result InstallFailed | InstallFailed; replace missingDeps and retain diagnostic message |
| phase Succeeded, result BuildFailed | BuildFailed; record reported failure |
| phase Succeeded, missing/invalid result | BuildFailed; distinguish missing/invalid result, never infer install success |
| Other phase | Map under 6.4.4; discard previous-generation missingDeps |

Backfill terminal script results only when the selected Job succeeds; do not rewrite them from a running Job. A new Running generation clears old diagnostics/missingDeps. InstallFailed is terminal with potentially usable artifacts and still participates in confirmation, effective required, and edge expansion. Failure repositories derive from keys rather than another stored list. Replace missingDeps/message from the latest result each round; repeated reconciliation accumulates no side effects.

##### Dynamic edges (install failure → added edge → cycle rebuild)

In advanceBuildInfo step 3.1, after latest-result backfill and graph acquisition but before dispatch, process every InstallFailed spec S:

1. Skip cycle S already dispatched at least twice. Noncycle S has no special retry; edges only correct the graph unless they create a cycle.
2. For each missing dependency, select provider P with C.1's version filter → single candidate → prefer → highest-version chain, using MissingDep.versionRequests and this round's layered RpmMetaSources. Newly materialized providers may now be discoverable. Missing/unreadable/unparseable RpmRepo records RpmRepoRetrying, adds no edge, and waits (8.1.1).
3. Add only if P is in the selected build set, P is nonterminal, and P is not already in S's installInDep. Terminal providers are skipped; availability/residual recovery handles them.
4. Modify a candidate graph, not the active cache: set `installInDep[S][P] = versionRequests` and add S to outDep[P]. Apply equally inside/outside cycles. Do not write a condition or directly raise required; graph semantics determine rebuilding.
5. Recompute SCCs over merged build/install edges. Append break nodes for newly appearing cycles using the same deterministic rule (largest internal outDep, lexicographically greatest tie); persist BootstrapBreak. Never reselect initial breaks (G-09). New cycle nodes naturally require 2; undispatched new breaks use bootstrap exemption, already dispatched ones use normal rebuild gates.
6. Persist candidate ToState() via BuildGraph `/status` only when changed. Confirm under B.9 before replacing DcgDict and dispatching. Failure preserves memory and forbids candidate-based dispatch; Conflict discards the candidate and recalculates from latest graph.
7. A new cycle raises required to 2, allowing count 1 → 2 through normal upstream-terminal/publication/dependency gates; the newly added nonterminal P naturally delays S. A new Job returns the result to Running and replaces the current Job association. Without a cycle, required remains 1 and **no retry occurs**; residual InstallFailed is a next-round seed.
8. No provider, terminal provider, or provider outside the build set means no edge/retry; retain next-round incremental recovery.
9. The intended recovery is a current-round rebuild for new-cycle residuals and next incremental selection for noncycle residuals. Initial graph decisions remain frozen despite RpmRepo/prefer changes; controlled install-edge addition is the only incremental graph update (G-02).

Section 5.3 is authoritative for install-result semantics and replacement.

### 6.5 Error classification and queue results

SyncFunc is `func(ctx context.Context, key string) (ReconcileResult, error)`. Business Sync returns only that pair. BaseController alone calls Done/Forget/Add/AddAfter/AddRateLimited; business code never directly manages the queue. See the [framework](controller-manager.md).

Zero result + nil waits for polling. RequeueAfter:1s handles conflicts or unconfirmed writes needing recomputation. Transient errors use framework backoff; PermanentError ends the current round without suppressing later polls. Complete required business-state writes first; classified write failure takes precedence over the business error.

Transient network requests (apiserver/git-server timeout, 5xx, network errors) have up to three in-process attempts. Git uses --git-server-retry (default 3); apiserver query retries are a fixed constant, not that flag. Business entries decide skip versus failure after exhaustion (E-02).

Route UpdateBuildInfoStatus/CreateJob errors using errors.As to inspect WriteError.Outcome. **Never replay stale requests for any outcome.**

| Outcome | Detail | Sync result |
| --- | --- | --- |
| NotSent | Local input/type/serialization validation | PermanentError |
| NotSent | Transient network failure proven unsent | Error; fast then slow backoff |
| Rejected | 409 stale resourceVersion | RequeueAfter:1s + nil; fresh GET/recompute next round |
| Rejected | 404, object deleted during write | Log, invalidate DCG, zero + nil (E-10) |
| Rejected | 408/429/5xx/otherwise unhandled response | Error; framework honors Retry-After for 429/503 |
| Rejected | BuildInfo status 400/401/403/422 | PermanentError |
| Rejected | CreateJob 400/422 specific to that Job | Mark its spec BuildFailed with rejection/status diagnostic; continue other candidates. No confirmation GET |
| Unknown | Sent request with broken connection/timeout/unparseable response | Confirm under 8.2.3: intent achieved → continue; not achieved → RequeueAfter:1s; 404/different UID → end; failed GET → classify read error |

| Read/business failure | Handling and return |
| --- | --- |
| PollingSource List | Source backoff from 1s capped at period; no Sync call |
| Reconcile apiserver GET / parent Build query | Log and return error for fast/slow backoff |
| BuildInfo status write / Job creation | Outcome table; deterministic Job identity confirmation for Unknown (E-11) |
| Initial DCG construction | Record DcgBuildFailed; zero result, wait |
| Invalid buildPayload (E-31) | Persist stop marker, best-effort abort, then Failed after all visible nonterminal Jobs attempted. Delay unfinished batches; confirmed Failed returns zero + nil. List/write errors follow normal rules; never leave Pending solely through PermanentError |
| RpmRepo query timeout/5xx (E-08) | RpmRepoRetrying/log; no XML failure count; return retryable error. Deterministic 4xx immediately stops under E-29 |
| Non-single RPM XML download/parse, including bootstrap | RpmRepoRetrying and wait; only consecutive parse threshold escalates. Invalid URL/deterministic 4xx stops immediately |
| Single prefer metadata | Retryable error writes RpmRepoRetrying (no rewrite for same reason, clear on recovery), returns error; no XML stop-count escalation. Configuration/deterministic request errors return PermanentError |
| Current Snapshot query, including defensive 404 | Log/count at most once per round; below --snapshot-ready-retry-limit (3 default), return retryable error |
| Snapshot threshold (E-30) | Persist SnapshotUnavailable; stop/wait under 5.5, then Completed. Normal waits return zero + nil; List/write errors remain classified |
| Deterministic spec download/parse (E-23) | Skip affected file/repository; PrepareFailed diagnostics only in its SpecResult.message. Other inputs continue; incremental/specified empty sets complete normally; single empty set follows 6.2.3 |
| Transient cache source-fetch/assembly failure | Log, retain Pending with incomplete view, zero result; reassemble next round |
| Permanently failed Snapshot entry (E-24) | Skip repository with SpecCommitMissing + PrepareFailed; still resolving means wait. Other specs continue; single empty-set rule remains distinct |
| Empty incremental/specified build set | Preserve package errors; write Completed without Jobs |
| No held RpmRepo for install reverse lookup (E-16) | No edges this round; zero result, wait |
| BuildGraph creation/edge write/confirmation | B.9; no cache update or dispatch based on unconfirmed graph. Use its special AlreadyExists/NotFound/lost-graph rules |

Generic Conflict, Unknown, and transient apiserver errors log and retry without conditions. RpmRepo query/metadata anomalies additionally use RpmRepoRetrying; an unchanged reason does not rewrite status.

## 7. Job association and deletion

### 7.1 BuildInfo deletion and Build coordination

Apiserver adds ebs.io/buildinfo-cleanup at creation. Deletion precedes Completed/Failed/Aborted guards, preserves business status, and removes only this finalizer. When Build is deleting but BuildInfo is not yet marked, stop parsing, dispatch/re-dispatch, and BuildGraph creation; wait for Build Controller's DELETE.

1. Business and deletion use one BuildInfo key. GET latest BuildInfo; confirm same UID, deletion marker, and own finalizer. Do not parse/create Jobs or graphs. Standalone BuildInfo deletion requires neither parent deletion nor parent existence.
2. Advance independent graph and Job branches in the same round, without extra goroutines. Graph cleanup verifies same-name BuildInfo owner UID and conditionally DELETEs without waiting for RpmRepo/Jobs. The Job branch first GETs RpmRepo and checks only CleanupReady=True; apiserver guarantees empty checkpoints. RpmRepo NotFound permits continuation; other read errors block this branch. Fully list same-Project/build-name Jobs and OldJobs without phase/retention filters: project Jobs as metadata,status.phase and OldJobs as metadata. Reuse list identity/ownership/state for UID/resourceVersion-conditional deletion; no per-item GET. Failed pagination forbids Job writes. Conflicts require relisting next round, not replay. Neither failed/waiting branch blocks attempting the other.
3. Abort nonterminal Jobs with observed UID; relist next round and DELETE only after terminal confirmation. Skip reads/writes on deleting Jobs/OldJobs but still count them incomplete. Job Controller handles archive/data/physical deletion; never remove its finalizer. Terminal API state alone does not prove Runner stopped writing; higher-level coordination remains responsible.
4. Fully relist each round, stably sort by kind/name, start from the beginning, and attempt at most 100 abort/delete requests. Continue later items within budget after individual failure. Controller methods perform cleanup directly, without a separate cleaner or cross-round cursor. Read/write errors use framework retry. CleanupReady/child-deletion waits return RequeueAfter=1s + nil if no other error. Persistent early failures may consume the budget and delay later items; fresh queries determine progress.
5. Confirm no Jobs/OldJobs and GET-confirm graph absence. Reread same-UID deleting BuildInfo and remove only its finalizer, preserving others, spec, and status. Both branches must finish.

cleanup.go orchestrates only owned Jobs/OldJobs/BuildGraph through client.go. Build Controller deletes/waits for direct BuildInfo, never takes over grandchildren. Standalone deletion leaves parent unchanged; parent ensure/missing-dependency behavior depends on its current phase.

When RpmRepo Controller observes Build/BuildInfo deletion, it DELETEs the release repository to persistently stop both repository production paths, drain accepted operations, and clean release versions. After 204 it writes irreversible CleanupReady=True/reason=OperationsDrained, without waiting for RpmRepo's own deletion. Keep staging storage until Job/OldJob cleanup finishes, avoiding circular waiting or premature deletion. BuildInfo only reads the marker. Release current protection still applies; failed cleanup keeps the Job branch waiting.

This protocol requires one active Controller Manager. Child creation has no durable preregistration; cancellation, timeout, or process exit does not prove server processing stopped. Cleanup converges visible objects and accepts exceptional late-created remnants for ownership-verified operational cleanup. Finalizers are not a cross-storage creation barrier.

### 7.2 Job association and reclamation

#### 7.2.1 Association and queries

BuildInfo and Build share Project/name. Query Jobs with ebs.io/build-name via labels.SelectorFromSet and public label constants. B.3 defines fields, encoding, creation, and readback.

#### 7.2.2 Reclamation

Jobs associate through labels, not ownerReference. Aborted alone does not cascade deletion. BuildInfo's deletion marker activates finalizer cleanup under 7.1.

## 8. Consistency and recovery

### 8.1 Conditions and time

#### 8.1.1 Conditions and per-package diagnostics

BuildInfo.status.conditions uses metav1.Condition: type/status/reason/message/lastTransitionTime. Types are PascalCase; this Controller writes status=True to indicate a currently applicable situation. Reason is machine-readable; message supplies context. Use meta.SetStatusCondition (preserving transition time if status is unchanged) and meta.RemoveStatusCondition.

Object-wide business outcomes, permanent errors, and intervention-required events use conditions. Retryable RpmRepo anomalies separately use RpmRepoRetrying, cleared on recovery/termination. Conditions are current state, not retry history. Preserve the first message for unchanged type/reason to avoid repeated writes; other transient events only log/retry.

| Type | Trigger | Semantics |
| --- | --- | --- |
| SpecDependsFillFailed | Single empty build set; SpecifiedBuildSetEmpty | Single empty-set failure; package details stay in SpecResult |
| SpecCommitMissing | Permanent Snapshot repository-entry error (E-24), naming repositories | Package degradation; init continues |
| BuildPayloadInvalid | Invalid YAML/map/rpmbuild_script type/name (E-31); BuildPayloadParseFailed | Persist before abort attempts, stop dispatch, then Failed; no recovery from later configuration changes. Message identifies field/error, not full payload |
| JobAbortFailed | List failure or individual abort failure/Unknown during parent abort/E-31 | Count and at most three examples; does not block Aborted/Failed and does not prove Job termination |
| BuildGraphUnavailable | Graph lost after initial creation, wrong owner, deleting, or invalid structure | Reasons BuildGraphMissing / BuildGraphOwnerMismatch / BuildGraphDeleting / BuildGraphInvalid. Pause new dispatch and graph-driven Completed; retain results and parent guards. Clear on valid graph recovery; no condition for network read failure |
| DcgBuildFailed | Initial graph construction or cycle-breaking error | Clear after valid graph acquisition (B.9); existing unavailable graphs use BuildGraphUnavailable and are not rebuilt |
| ReleaseUnavailable | Non-single release Failed (E-28) | Durable stop marker; wait under 5.5, retain through Completed and dependency recovery |
| ResourceConfigUnavailable | Config/build-resource GET 404; ResourceConfigMissing (E-27) | Recoverable dispatch pause, not permanent stop. No package failure/early completion; continue backfill and requeue after 5s. Clear after successful pre-dispatch read; no identical rewrites |
| RpmRepoRetrying | Non-single repository/query/metadata errors; retryable single prefer metadata errors | Retry diagnostic, not stop marker; B.10 defines counters/recovery. Single stable-entry confirmation errors only return classified errors |
| RpmRepoUnavailable | Invalid URL/deterministic rejection/XML threshold (E-29), or unpublished single with no bootstrap URL (E-32, BootstrapRepoRequired) | Durable stop; wait under 5.5 and retain explicit cause through Completed |
| SnapshotUnavailable | Current Snapshot GET 404/5xx/timeout reaches threshold, at most once per round (E-30) | Durable stop; no clearing on recovery; wait under 5.5, retain through Completed |

SpecResult has one status and current message, not Conditions or transition timestamps. Clear previous diagnostics/missingDeps before latest-result backfill; redispatch, Running, and Succeeded keep diagnostics empty. Sanitize messages and limit them to 1024 bytes. Do not store retry history or aggregate package details into object conditions.

Log-only events include retryable JobListFailed (normal flow; abort flow uses JobAbortFailed), BuildQueryFailed, EmptySpecResult; normal CycleDetected with selected break nodes; and nonblocking UnknownPhase/OrphanJob skips. RpmRepoRetrying is deliberately not log-only. These are log reasons, not condition types; BuildQueryFailed here is distinct from Snapshot Controller's same-name condition.

#### 8.1.2 Time sources

Inject clock.Clock (RealClock in production, FakeClock in tests); business code never calls time.Now()/time.Since(). Use it for log/metric time and DCG tombstone timestamps/grace expiry. specDepends/specFile caches have no TTL; specFile eviction is capacity-driven LRU.

meta.SetStatusCondition manages lastTransitionTime with its own clock; business code does not assign it. BuildInfo.status has no business start/end timestamps. Build Controller maintains Build's timestamps from Job/BuildInfo outcomes.

### 8.2 Concurrency and consistency

#### 8.2.1 Per-key serialization and shared state

BaseController allows one worker per namespace/name at a time (E-09), with parallel keys. Lock all six cache/counter families: dcgDict, rpmMetaSources, specDependsCache, specFileCache, rpmRepoReadyFailures, snapshotReadyFailures; RWMutex protects shared maps and the LRU has its own lock. Graph construction and XML/spec/git I/O occur outside locks; acquire locks only to publish results.

The first three caches are per-BuildInfo. Global specFileCache stores raw contents by commitID→specFileName, never business decisions. One reconciliation uses its current BuildInfo and this round's Job listing, not mixed cross-round snapshots.

#### 8.2.2 Optimistic concurrency

After every successful UpdateBuildInfoStatus, replace the entire current object with the validated server response. After successful Unknown confirmation, use the confirmation GET object. Deep-copy that current object for subsequent changes and send its resourceVersion; never retain the entry/old request object or merely swap a new version onto stale status. Write helpers must return/update the current object so backfill and final writes use it. BuildGraph has its own chain under B.9.

409 returns RequeueAfter:1s + nil. Next round GETs and **recomputes**; do not GET fresh and merge/replay a previously calculated status. That could overwrite new facts and undermine graph-before-dispatch reasoning.

This Controller owns BuildInfo.status and BuildGraph.status, with independent resourceVersions. Graph ownership metadata is set at creation and never changed. Even with a single business status writer, an earlier Unknown write that actually succeeded or administrative changes can cause conflicts; delay/recompute normally.

#### 8.2.3 Confirming unknown write outcomes

For UpdateBuildInfoStatus/CreateJob Unknown, never replay. Save UID and deep-copied target phase, complete source-keyed specResults, and object conditions before sending. Job creation saves its full identity, deterministic name, and labels (B.3.1); confirm creations in a batch, not through individual parent preregistration.

GET once with the still-valid context and compare semantic intent, excluding resourceVersion. Nil/empty maps are equivalent. Match conditions by type and status/reason/message, ignoring order and lastTransitionTime. Match specResults by source key and specName/status/message/missingDeps/dispatchCount. Confirm graph writes separately under B.9.

| Confirmation | Next action |
| --- | --- |
| Same UID, all target fields match | Success; replace current object with GET response (8.2.2) and continue this round, including metrics |
| Same UID, intent not reached | RequeueAfter:1s + nil; fresh entry GET/recompute next round |
| 404/different UID | Log, invalidate DCG, zero + nil; end old cycle (E-10) |
| GET fails | Read-error classification (6.5), with backoff |

Canceled context must not start background confirmation. For Job creation, GET the deterministic name: verify identity before reuse/backfilling count; absence returns a retryable error and retries the same name/generation after fresh reads next round. 409 requires identity verification. A 404 does not prove eventual failure; stopped-dispatch paths cannot send new CREATE (5.5.1).

### 8.3 Restart and availability

BuildInfo.status and BuildGraph.status.nodes persist business state. Sections 4.4/B.9–B.11 define cache/counter recovery; 5.5 restores stopped dispatch.

| Crash point | Restart behavior |
| --- | --- |
| During source fetch/specDepends assembly | Reassemble from fixed Snapshot URLs/commits under B.11's input/environment constraints. Any surviving raw-file cache avoids repeat download; failed entries do not fill cache |
| Before first BuildGraph POST response | GET same-name graph; validate/reuse if present. Create only after NotFound and initial-creation eligibility |
| Graph persisted, BuildInfo result-set write failed, or no Jobs yet | Load graph, fill BuildInfo results, dispatch batches; never roll back/rebuild graph |
| Graph lost/deleting/wrong owner after dispatch | BuildGraphUnavailable; pause graph-driven work, preserve parent guards |
| Job created before status write | ListJobs restores generation/count by labels/identity (E-11), avoiding duplicates |
| Before runtime edge persistence | No dispatch used the unpersisted candidate; recalculate/add next round (G-02) |
| After E-28/E-29/E-30 stop marker | Enter 5.5 directly, no dispatch/recount; fully list and await all terminal Jobs |
| After E-31 marker, before/Unknown Failed write | Resume paginated best-effort abort; in-memory attempts are lost, so idempotent abort may repeat. Write Failed after visible Jobs are attempted; confirm Unknown status and skip already terminal objects, without waiting for process exit |
| Before terminal write | Recompute from current state and idempotently reach the same terminal state |

Only one active Controller Manager is supported; no leader election. Optimistic locking is not cross-instance producer exclusion, and deletion does not support multiple active instances. Workers start only after PollingSource waitForSync. There is no custom HealthChecker; use the startup marker (9.2.1). NFR-05 is an unverified load-test target, not a restart deadline: initial sync, backlog, API, and external services determine actual recovery.

## 9. Configuration, observability, and operational boundaries

### 9.1 Configuration and permissions

#### 9.1.1 Configuration

| Setting | Default | Source | Meaning |
| --- | --- | --- | --- |
| `--workers` | 6 | Global flag | Worker goroutines per controller |
| `--poll-period` | 10s | Global flag | PollingSource interval |
| `--build-info-dcg-prune-grace` | 3×pollPeriod | Flag | DCG tombstone grace (4.4) |
| `--rpmrepo-ready-retry-limit` | 3 | Flag | Consecutive staging/bootstrap XML parse-failure stop threshold; not absence/query/download failures. Deterministic configuration/permission errors stop immediately |
| `--snapshot-ready-retry-limit` | 3 | Flag | Current Snapshot failure threshold; SnapshotUnavailable → stop/wait → Completed. Successful GET resets |
| `--specfile-cache-size` | 10000 | Flag | Raw-file LRU capacity, commitID→specFileName |
| `gitServer.internalURL` | `http://git-server:8080` | Config/services | Shared Git Server management address |
| `--git-server-timeout` | 30s | Flag | Per-request HTTP timeout |
| `--git-server-retry` | 3 | Flag | Maximum Git Server request attempts |

Framework retry uses --controller-max-retries (15 default), then --controller-slow-retry-* (30s initial, doubling to 15m, jitter [0.8,1.2]). Conflict/Unknown never replay in-process and have no corresponding replay setting. Apiserver query attempts are a fixed maximum of three, separate from the Git flag.

#### 9.1.2 Permissions

B.1 is authoritative for apiserver access. No Runner access. Single only reads Artifact Manager's stable release endpoint and required RPM metadata; no materialization, publication, or deletion calls. Git Server uses only read-only ExecCommand (A.2).

### 9.2 Observability

#### 9.2.1 Log fields

Common fields: controller=buildinfo, key, buildinfo_uid, old/new phase, resourceVersion, result, retries, duration, error. Add spec_name, job_name, repo (source repository), and git_server_method as needed. Never log full specs, Job payloads, or credentials.

After the first completed reconciliation, emit once per process: `controller=buildinfo event=reconciled-after-start key=<ns/name> phase=<phase>`, confirming post-deployment activity.

#### 9.2.2 Metrics

Register unlabeled counters through pkg/metrics.NewCounter. Never use high-cardinality spec/repository names as labels.

| Metric | Count when |
| --- | --- |
| `build_info_controller_phase_transitions_total` | Phase write succeeds, including Unknown confirmation |
| `build_info_controller_conditions_total` | Condition upsert/removal persists |
| `build_info_controller_conflict_requeues_total` | Returning delayed 409 reentry |
| `build_info_controller_unknown_writes_total` | Unknown enters confirmation |
| `build_info_controller_job_create_total` | Job creation request is sent |
| `build_info_controller_job_create_failures_total` | Creation finally fails, including Unknown confirmed absent |
| `build_info_controller_dispatch_total` | Successful dispatch is persisted; no bootstrap/rebuild distinction |
| `build_info_controller_bootstrap_break_total` | Selected break nodes persist, including runtime additions |
| `build_info_controller_edge_added_total` | Added runtime edges persist, by edge count |
| `build_info_controller_specdepends_cache_hits_total` | Processing reuses the per-BuildInfo view without reassembly; Pending reassembly is not a hit |
| `build_info_controller_specfile_cache_hits_total` | Raw-file LRU avoids Git download |
| `build_info_controller_specdepends_fill_total` | One step-0 assembly completes |
| `build_info_controller_rpmmeta_source_refresh_total` | A layer finishes redownload/parsing |
| `build_info_controller_gitserver_request_failures_total` | Git request exhausts retries |
| `build_info_controller_rpmrepo_unavailable_escalations_total` | E-29 stop finally persists Completed after all Jobs terminate |
| `build_info_controller_snapshot_unavailable_escalations_total` | E-30 stop finally persists Completed after all Jobs terminate |

Count state changes only after successful writes/confirmation to avoid counting retry attempts as changes.

#### 9.2.3 Log reasons

Condition-related reasons follow 8.1.1. A dispatch-stop log means entry to 5.5, not terminal completion. Operational reasons additionally include PhaseAdvanced, PhaseCompleted, PhaseFailed, Aborted, JobDispatched, BootstrapBroken, and EdgeAdded. Transient/skip events use the log-only list in 8.1.1.

Rate-limit/aggregate repeated reasons for the same key (for example, deduplicate within a round) so waits do not produce a log storm every poll.

### 9.3 Runtime assembly

The buildinfo initializer is registered and enabled by default with --controllers=*. Section 2 defines assembly, 9.1 configuration, and 11 acceptance.

There is no separate readiness endpoint: use Manager startup/Source synchronization. Process readiness does not imply every BuildInfo dependency is ready. Single-active recovery from persisted objects is not a multi-replica safety guarantee. Upgrade checks must cover BuildInfo/BuildGraph fields, Job payload, and Script contracts. Before rollback after protocol/data changes, confirm the older version can read and continue existing tasks.

### 9.4 Nonfunctional targets

Worker count and polling are configuration, not performance achievements. The following are **targets awaiting validation, not achieved SLAs**. Load tests must record hardware, object/graph sizes, cache hits, API/remote latency, and fault conditions. NFR-07 describes algorithm choice; runtime still requires measurement.

| ID | Metric | Target |
| --- | --- | --- |
| NFR-01 | Throughput | At least 10 BuildInfo reconciliations/second per worker |
| NFR-04 | Cache.dcgDict memory | Less than 2MB per BuildInfo for 2000 specs |
| NFR-05 | Recovery | Resume processing within two List periods after process restart |
| NFR-06 | DAG scale | At least 2000 specs per BuildInfo |
| NFR-07 | Cycles | Detect/break arbitrary-depth self/multiple/intersecting cycles using SCC and incremental Kahn peeling; O(V+E) per SCC independent of break count, without elementary-cycle enumeration or budget fallback |

## 10. Assumptions and limitations

- Single-instance deployment; Section 8 defines concurrency/recovery boundaries.
- Snapshot lifecycle and stable entries are input prerequisites (B.7/B.11).
- C.2 defines RPM comparison limits; C.3 defines rpmspec deployment dependencies/failure handling.
- Neither normal waits nor stopped-dispatch convergence have timeouts (4.3/5.5); 4.4 defines failure counters.

<a id="211-遗留事项"></a>

### 10.1 Recovery and isolation work not yet implemented

**BI-01: downstream convergence when a successful Job's artifacts are unavailable remains undecided.** Artifact Manager may report a manifest/artifact error attributable to a Succeeded Job. RpmRepo records skippedJobNames and regroups without adding sourceJobNames; BuildInfo does not consume that skip record. It continues waiting on 6.4.5, neither releasing nor failing downstream automatically. This can indefinitely block dispatch, Completed, and publication; operators must diagnose/resolve it. Future work must define skippedJobNames consumption or Manifest queries, downstream failure/degradation policy, and integration tests. This version adds no Manifest query, wait timeout, or automatic fallback.

**BI-02: isolate rpmspec execution of repository specs.** Local `rpmspec -P` can execute shell `%(...)`, Lua `%{lua:...}`, and executable buildPayload.macros --load input—even if parsing eventually fails. It currently runs as a non-root user inside controller-manager; Compose mounts neither host directories nor Docker socket for this service. The 30s call timeout is not network/filesystem/resource isolation and cannot guarantee no side effects or surviving child processes. Specs can access visible container files/environment and reachable internal networks, consume resources, or disrupt the controller. Direct exec without a shell wrapper and non-root container execution are not input trust validation.

Until isolation is implemented, parse only controlled, trusted repositories and Project macros; do not expose this controller to untrusted multi-tenant input. The planned solution reuses readonly distribution/architecture environments and creates a fresh lightweight sandbox for every invocation (10.2); trusted-source restrictions remain until then.

### 10.2 Reusable parsing environments by distribution and architecture (not implemented)

This is a target design. Current execution remains local rpmspec inside Controller Manager (C.3). This documentation adds no API fields, startup flags, or deployment components and claims no implemented isolation/cache/recovery capability.

#### 10.2.1 Responsibilities and environment selection

- Controller retains source reads, missing-Source fetches, expanded-output modeling, and dependency graphs. A parsing Worker only prepares environments, isolates rpmspec, and cleans sandboxes; it neither accesses business APIs nor creates Jobs.
- Select by immutable Project.spec.distro and current Build architecture, reading minimal fields through existing paths without rereading Project per spec. BuildInfo.spec.image remains the frozen Job image; do not infer distro from its name or reread Config/build-target to rewrite it.
- Operations controls recipes: distro, arch, trusted base rootfs, repositories, pinned package versions. A build-image rootfs may be reused only with explicit recipe compatibility; replacing host macro files while retaining host interpreters/libraries is insufficient.
- Initially use Workers matching target architecture. rpmspec --target selects an RPM target, not binary emulation. No matching Worker means unavailable, not silent parsing on another architecture; cross-architecture emulation is out of initial scope.

#### 10.2.2 Environment preparation and reuse

Deduplicate preparation by `(distro, arch, recipe version)`. Install that distribution's rpm-build, openEuler-rpm-config, Python, and explicitly listed parsing dependencies only during preparation, checking trusted origins/signatures. Specs cannot choose package sources or trigger arbitrary installation; do not automatically install all BuildRequires.

Prepare in a separate temporary directory; validate interpreters, RPM macros, and minimal spec expansion, generate a package-version manifest/content digest, then atomically publish readonly. Concurrent requests share preparation; never parse using partial, failed, or unchecked directories. Do not upgrade a published rootfs in place: changed recipes/dependencies produce a new identity, restorable by version/digest, not by reinstalling “latest.”

Bind environment identity before a BuildInfo's first parse and recover it after Controller/Worker restart. If binding is lost or the old version unavailable, pause; never silently mix new-environment results into an existing graph. The durable binding carrier and atomic confirmation protocol must be designed before implementation; no corresponding BuildInfo field is currently implied.

Isolation does not supply missing distro macros. If matching openEuler-rpm-config lacks `%python_extras_subpkg`, report unsupported and require recipe/repository repair. Do not silently mix another distro's RPMs or replace missing macros with empty definitions.

#### 10.2.3 A fresh lightweight sandbox per invocation

Reuse readonly rootfs, never a prior writable directory/process. Every invocation, including retry after missing-Source fetch, uses a fresh sandbox. Do not install packages, pull images, or create a Kubernetes Pod per spec. Workers may prewarm/batch by repository, but each execution remains isolated.

The sandbox implementation controls root switching; no particular mechanism is prescribed. Required constraints (see [namespaces(7)](https://man7.org/linux/man-pages/man7/namespaces.7.html)):

- Separate user/mount/PID/network/IPC/UTS namespaces, private mount propagation, cwd inside the new root, and no unnecessary inherited file descriptors.
- Readonly base rootfs; per-execution capacity-limited workdir, /tmp, and writable layers. Supply only this spec, macros, and bounded same-commit Source files. No Controller credentials, host paths, runtime sockets, or other tasks' data. /proc shows only sandbox processes; expose only necessary devices.
- Execute non-root after preparation, clear capabilities, set no_new_privs, restrict syscalls, and pass only a fixed environment allowlist without tokens/proxy credentials/management configuration.
- No external network during parsing. Controller performs Git downloads and C.3 bounded Source fetches outside the sandbox, then resubmits complete inputs; specs cannot fetch their own files.
- Per-execution cgroup CPU/memory/process limits plus output/temp-disk caps. Retain 30s execution timeout; separately bound queue/preparation waits without consuming execution time or blocking reconciliation workers indefinitely.
- On success/failure/timeout/cancellation, stop and reap every child, confirm exit, unmount, and clean temporary space. Killing only the parent or removing directories is insufficient. Unconfirmed cleanup withholds success, never reuses writable layers, and retries cleanup in background.

Cancel parsing on Build abort/deletion, BuildInfo terminal/deletion, or process shutdown. Workers use bounded leases/deadlines for disconnected tasks. Controller validates returned BuildInfo UID, bound environment, and round inputs, rejecting replaced objects, canceled rounds, and mismatched/late results.

#### 10.2.4 Caches, errors, and recovery

Keep raw-source and environment caches separate. Parsed-result validity depends on source repository/commit, spec/fetched Source contents, architecture, Project macros, and environment digest—not just commit/spec name. Per-BuildInfo eviction follows B.11; restart reparses using the original environment. Time/random macros can remain nondeterministic even with fixed inputs; arbitrary reproducibility is not guaranteed.

Bound environment cache disk/idle use. Do not evict versions executing or bound to active BuildInfos. Eviction removes cache only, not controlled recipes/version data needed for restoration. Worker restart identifies and cleans orphan sandboxes, mounts, and partial environments; writable remnants are not recovery state. Parsing makes no business writes and may retry identical inputs.

| Scenario | Target behavior |
| --- | --- |
| Environment preparing / no concurrency slot | Keep phase, delay reentry; no package failure or long-held reconcile worker |
| Transient download/Worker communication/sandbox infrastructure failure | Retry with diagnostics; no PrepareFailed or dispatch from partial results |
| Missing mapping / unrecoverable version / insufficient isolation | Pause parsing-dependent work and report environment error; no mass spec blame or local-execution fallback |
| Valid environment but rpmspec deterministically fails, returns empty output, or exceeds execution/resource limit | Per-source PrepareFailed with bounded diagnostics (C.3), no raw-text fallback; other specs continue |
| Canceled/stale request | Clean sandbox, discard result, not a spec error; current resource state decides future parsing |

#### 10.2.5 Deployment and observability boundaries

Parsing Worker is an execution-isolation boundary, not a reconciliation goroutine. Keep Controller Manager unprivileged and do not mount Docker/containerd sockets for parsing. If safe nested namespaces/mounts/cgroups are unavailable, use a separate parsing Worker/node; never make the entire controller privileged or silently weaken isolation. Workers hold no business API credentials; environment-source credentials never enter execution sandboxes.

Before implementation, define Worker deployment/restricted communication, recipe management, durable first binding, and host user-namespace/seccomp/SELinux/cgroup delegation support. Derive CPU/memory/process/output/disk/concurrency limits from stress tests before publishing configuration contracts. This design invents no CLI flags or fixed performance gains.

Measure preparation, queue, sandbox startup, execution, cleanup, environment hits, limit violations, and orphan cleanup. Logs may include distro/arch/environment digest/source key, never full specs/macros/credentials; bound diagnostics. BI-02 trust restrictions remain until rollout; passing boundary tests does not guarantee arbitrary malicious input cannot exploit a shared-kernel vulnerability.

## 11. Test plan

### 11.1 Unit tests

Use rule inputs, branches, and outcomes as assertions rather than defining separate business semantics.

| Group | Coverage |
| --- | --- |
| Events/state | 4.2 Add/Update/Delete; 5.1–5.4 transitions, precreated entries, empty sets, effective required |
| Build set | 6.2.2 all types, parent seeds, direct-only dependents including new seeds without RPMs/multiple seeds; unparsable_spec by spec name, multiple specs/repository, invalid/missing entries, restart/cache equivalence, parsing retained, build edges/gates removed but install edges retained; E-23/E-24 incremental/specified parsing/empty/degraded paths |
| Single | Stable release Ready/unpublished/request failure/corruption, one confirmation per batch, no-bootstrap error, result-only rounds with no probe; 6.2.3 assembly/dispatch/repo/convergence |
| Graph | 6.2.1 self/multiple/intersecting cycles and deterministic selection; 6.4.2 counts/failure relaxation; all 6.4.5 gates |
| BuildGraph | B.9 owner/version checks, metadata/full reads, empty/single, graph-before-state-before-dispatch, AlreadyExists/Conflict/Unknown, durable edges, lost-graph pause/recovery |
| Job backfill | 6.4.3 generation order, 6.4.4 phase mapping, 6.4.6 install branches/dynamic edges |
| Job construction | B.3.1/8.2.3 names, identity on AlreadyExists, confirmation 404/late persistence/restart, payload/labels/image reuse; E-19/E-27 architecture/configuration failure/recovery, single/full, repeated-wait write counts, existing backfill |
| Dispatch stop | 5.5/5.5.1 and E-28–E-31: pages, old/out-of-set Jobs, Pending/Processing, zero/running Jobs, Conflict/Unknown, individual abort failures, batches, restart. E-31 additionally YAML/type/script-list/invalid-name errors, empty default, sanitized diagnostics, later Project changes, Failed filtering, new-Job counts, terminal/wait distinctions |
| Caches | 4.4 lifecycle/counters; B.9 persistence order; B.10 refresh/layers; B.11 hits/LRU/fetch failures |
| Parsing | C.1–C.3 selection/version constraints/macros/architecture/buildRemoves and no raw fallback |
| Writes/queue | 6.5 classifications; 8.2.2 Conflict and current-object/version chaining across multiple writes and Unknown confirmation; 8.2.3 intent comparison, replaced UID, failed GET, cancellation |
| Conditions/metrics | 8.1.1 lifecycle, 8.1.2 FakeClock, 9.2.2 count timing |

Run unit tests with `go test -race`.

### 11.2 Integration tests

- All four types from first List through dispatch/backfill/Completed (Section 6).
- Downstream release after asynchronous materialization (6.4.5).
- E-28–E-31 cross-controller conditions/waits/terminal propagation to Build/RpmRepo, including partial abort failure in E-31.
- Every 8.3 crash point and same-name replacement isolation (8.2.3).
- Recover the same graph after graph persistence succeeds but BuildInfo write fails. Ordinary backfill transfers no nodes and does not update graph version. Explicit historical cleanup checks owner/preconditions.
- Config/build-target changes never alter existing BuildInfo's later Job image (B.3.1).

#### 11.2.1 Parsing environment and sandbox acceptance (not implemented)

- Distro/architecture selection, missing mappings, wrong architecture, Python ABI/macros; --target is not emulation.
- One preparation per concurrent recipe; no partial publication after install/validation/crash failure. Restore original digest after Worker restart/cache eviction, never silently upgrade. Unready environments cause no mass package failures or unrelated BuildInfo blockage.
- Real rpmspec ABI/extras/missing-macro cases; mismatched source/environment must error, without empty macros/raw-text fallback.
- Malicious shell/Lua cannot read host/Controller/other-task data or reach external/management networks. cwd, file descriptors, symlinks, and /proc cannot bypass the root boundary.
- CPU/memory/process/output/disk limits, background children, cancellation, and Worker crash all clean up. No success before cleanup; detect orphan sandboxes after restart; later tasks observe no prior writes.
- Fetch missing Sources outside the sandbox at the same commit, then run in a fresh sandbox. Different contents/macros/environment invalidate parsed results. Drop late results after replacement/abort/deletion.
- Measure cold preparation, warm parsing, and concurrent BuildInfo throughput; verify no per-spec install/Pod or writable-sandbox reuse for throughput.

### Deletion convergence acceptance

Deleting Completed objects still enqueue. Cover standalone deletion with a live parent, absent parent cleanup, graph deletion while RpmRepo is undrained but Jobs remain, independent branch failures/waits, terminal reread after abort, archive/OldJob waiting, pagination failure not treated as empty, graph owner UID, both branches complete before finalizer removal, preservation of business state/other finalizers, restart full scans, and checkpoint waits.

## Appendix A: Typed client and Fake (implemented within BuildInfo Controller)

The framework adds no full typed CRUD layer. The package implements its own boundary; B.1 is the authoritative resource/method/path/permission/use matrix. client.go declares Client and implements apiClient for business and deletion operations; tests are consolidated in client_test.go.

### A.1 Apiserver Client interface and paths

```go
package buildinfo

type Client interface {
    // BuildInfo main resource.
    GetBuildInfo(ctx context.Context, namespace, name string) (*ebsv1.BuildInfo, error)
    // /status writes BuildInfo.status without graph data; apiserver preserves spec.
    // specDepends is not persisted. Deletion removes only our finalizer through main-resource PUT.
    UpdateBuildInfoStatus(ctx context.Context, obj *ebsv1.BuildInfo) (*ebsv1.BuildInfo, error)

    // metadataOnly requests includeFields=metadata; full graph reads use no projection.
    GetBuildGraph(ctx context.Context, project, name string, metadataOnly bool) (*ebsv1.BuildGraph, error)
    CreateBuildGraph(ctx context.Context, project string, obj *ebsv1.BuildGraph) (*ebsv1.BuildGraph, error)
    UpdateBuildGraphStatus(ctx context.Context, obj *ebsv1.BuildGraph) (*ebsv1.BuildGraph, error)

    // Job creation, label-based listing, and deterministic-name confirmation of Unknown.
    CreateJob(ctx context.Context, project string, obj *ebsv1.Job) (*ebsv1.Job, error)
    GetJob(ctx context.Context, project, name string) (*ebsv1.Job, error)
    AbortJob(ctx context.Context, project, name string, uid types.UID, reason string) (*ebsv1.Job, error)
    ListJobs(ctx context.Context, project string, selector labels.Selector, includeFields ...string) ([]ebsv1.Job, error)
    ListOldJobs(ctx context.Context, project string, selector labels.Selector, includeFields ...string) ([]ebsv1.Job, error)

    // Read-only dependencies.
    GetBuild(ctx context.Context, project, name string) (*ebsv1.Build, error)
    GetRpmRepo(ctx context.Context, project, name string) (*ebsv1.RpmRepo, error)
    GetSnapshot(ctx context.Context, project, name string, includeFields ...string) (*ebsv1.Snapshot, error)
    GetProject(ctx context.Context, project string) (*ebsv1.Project, error)
    GetScript(ctx context.Context, name string) (*ebsv1.Script, error)
    // Read/decode configuration once for the current Job creation batch.
    GetBuildResourceContent(ctx context.Context) (*ebsv1.BuildResourceContent, error)

    // CleanupTarget stores Resource and Name; caller supplies Project.
    FinalizeBuildInfo(context.Context, *ebsv1.BuildInfo) error
    DeleteCleanupChild(context.Context, string, CleanupTarget, metav1.Object) error
}
```

Reuse shared Get/GetWithFields/ListPage/ListProjectPage/Create/UpdateStatus/PostSubresource capabilities and object resourceVersion for optimistic locking. Apiserver validates Config business content on creation/update; typed adapters read, validate responses, and deserialize. New Jobs in a round share parsed configuration.

ListJobs/ListOldJobs share pagination/response validation and return full objects without field selection. cleanup.go uses 7.1's projections and complete pagination, retaining listed objects for conditional writes. Cleanup reuses AbortJob with listed Project/name/UID and reason=BuildDeleted, including response identity/terminal validation; relist next round to confirm terminal state before deletion. Failed/Unknown abort retains the cleanup finalizer.

Cleanup reads GetBuildGraph(..., true), ListJobs, ListOldJobs, and GetRpmRepo with the same typed validation/ErrNotFound contract; no per-Job/OldJob GET. cleanup.go owns CleanupReady interpretation; the client only reads RpmRepo.

**Write-error contract:** UpdateBuildInfoStatus, CreateJob, CreateBuildGraph, and UpdateBuildGraphStatus must return errors.As-compatible WriteError. Do not infer Outcome from text/underlying HTTP. B.9's graph creation-conflict/Unknown rules take precedence.

```go
var writeErr *apiserver.WriteError
if errors.As(err, &writeErr) {
    outcome := writeErr.Outcome // NotSent / Rejected / Unknown
}
```

- NotSent: local input/type/serialization errors are permanent; transient network errors retry. If sending cannot be disproved, classify Unknown instead.
- Rejected: explicit response, HTTP classification under 6.5, no confirmation.
- Unknown: sent request with uncertain result; confirm first (8.2.3), never replay stale requests, recompute only from latest state.
- Reads do not return WriteError but preserve apierrors IsNotFound/IsConflict/IsUnauthorized/IsForbidden/IsTooManyRequests. 404 maps to ErrNotFound; 5xx/network to retryable errors. Empty/undecodable/wrong-type 2xx or missing UID/resourceVersion is an internal transient error.
- UpdateBuildInfoStatus success must be nonnil, same UID, with nonempty resourceVersion; anomalous success responses become Unknown.

### A.2 Git Server client

```go
// Use a fixed-address client resolved from this round's service configuration.
gitServer gitserver.GitServerClient
```

The shared interface also supports synchronization, status, and commit resolution; this controller calls only ExecCommand for readonly commands/stdout on ready mirrors. Server-side repository keys locate mirrors; clients hold no storePath. Use root `git ls-tree --name-only <commitID>` and `git show <commitID>:<path>`. Request repo must be the original Snapshot repository URL, with pinned status commitID. cloneURL is only for Job payload and must not be passed to `/command`.

Snapshot Controller owns synchronization/freshness. Transient network/timeout/5xx leaves assembly incomplete/Pending; deterministic missing Git content or parse failure degrades by repository/spec with PrepareFailed, allowing others to continue. Incremental/specified share these rules.

Resolve gitServer.internalURL from Config/services; retain timeout/retry flags in 9.1.1. Git and Artifact requests share one service-config read per round; see [service consumption rules](../../zh/design/data-models~config.md#45-controller-manager-消费与更新边界).

### A.3 Stable release endpoint client

`checkReleasePublished(ctx context.Context, baseURL string) (bool, error)` uses a separate HTTP Client with replaceable test Transport. baseURL already combines Config internalURL and a safely encoded target path. Return true,nil only for valid publication; false,nil only for explicit ReleaseNotPublished; otherwise a classified error, never false,nil to hide failure. Section 6.2.3 defines response checks, limits, and frequency. Unit tests cover all three results and context cancellation.

### A.4 Fake

The package-local Fake implements identity/version conflicts, malformed success responses, persisted writes with lost responses, failed confirmation reads, and complete pagination. It is test-only, not another production layer. Section 11 defines resource-specific assertions/fault injection.

## Appendix B: Data contracts

[Data models](../../zh/design/data-models.md) and api/ebs/v1 are authoritative; JSON wire fields use camelCase.

### B.1 Resource access matrix

Access ebs-apiserver through A.1's typed Client. This matrix defines paths, permissions, and purposes; subsequent sections define fields.

| Resource | Client methods | Apiserver path | Access and purpose |
| --- | --- | --- | --- |
| BuildInfo | GetBuildInfo / UpdateBuildInfoStatus / cleanup adapter | `GET /apis/ebs/v1/projects/{project}/buildinfos/{name}`, `PUT .../{name}/status`, `PUT .../{name}`; PollingSource performs global GET | Read/write business status; main PUT removes own finalizer after child cleanup |
| BuildGraph | GetBuildGraph / CreateBuildGraph / UpdateBuildGraphStatus / cleanup | `/apis/ebs/v1/projects/{project}/buildgraphs`, `/{name}`, `/{name}/status` | get/create/status/delete; persist graph and conditionally delete after owner validation |
| Job | CreateJob / GetJob / ListJobs / AbortJob / cleanup | `/apis/ebs/v1/projects/{project}/jobs`, `/{name}`, `/{name}/abort` | create/read/POST abort/conditional delete; dispatch/backfill/abort/finalizer cleanup |
| OldJob | ListOldJobs / DeleteCleanupChild | `/apis/ebs/v1/projects/{project}/oldjobs`, `/{name}` | list/delete; full archive scan, conditional deletion, wait for data cleanup |
| Build | GetBuild | `/apis/ebs/v1/projects/{project}/builds/{name}` | Read-only parent guard and persisted seed packages; no history (B.5) |
| RpmRepo | GetRpmRepo | `/apis/ebs/v1/projects/{project}/rpmrepos/{name}` | Read-only, non-single same-name release guard/dependencies/payload; reuse per round (B.4). Single uses stable entry |
| Snapshot | GetSnapshot | `/apis/ebs/v1/projects/{project}/snapshots/{name}` | Read-only current same-name URL/commit/cloneURL inputs; failures count toward E-30 (B.7) |
| Project | GetProject | `/apis/ebs/v1/projects/{project}` | Read-only metadata,status.phase once per round for guards/Artifact instance (B.6) |
| Config/build-resource | GetBuildResourceContent | `/apis/ebs/v1/configs/build-resource` | Read-only shared batch resource rules; [Config matching](../../zh/design/data-models~config.md#32-匹配与校验), E-27 recovery |
| Config/services | Shared provider | `GET /apis/ebs/v1/configs/services` | Read-only, shared Git/Artifact resolution per round |
| Script | GetScript | `GET /apis/ebs/v1/scripts/{name}` (cluster-scoped) | Read-only before first new Job in round; copy observed name/UID/resourceVersion to one scriptRefs element; failure blocks creation |

### B.2 BuildInfo (read/write main resource)

#### B.2.1 Consumed metadata

| Field | Type | Use |
| --- | --- | --- |
| metadata.name | string | Parent Build name, queue key, child association; Job names use B.3.1 |
| metadata.namespace | string | Project for Job creation/listing and dependency reads |
| metadata.resourceVersion | string | Optimistic lock, delayed Conflict recomputation, Unknown confirmation |
| metadata.creationTimestamp | metav1.Time | Not consumed; Job timestamps order generations |

#### B.2.2 Spec

specDepends is an in-memory parsed view, never written to BuildInfo.spec (6.2.2/B.11).

- **BootstrapRepos []BootstrapRepo:** deep-copied from Project at creation, never overwritten. Read-only here, not assembled in step 0. Supplies ordered payload repositories; upstream repository updates do not trigger project spec rebuilds.
- **Image string:** required, immutable, resolved/frozen by Build Controller. Use directly without Config/build-target reread. [Config design](../../zh/design/data-models~config.md) defines tag/digest immutability limits.
- **BuildPayload string:** copied at creation and unaffected by later Project edits. YAML supplies prefer (graph/per-Job calculation), macros (parsing), unparsable_spec (dependency override), and recognized Job settings. preinstall passes unchanged for default-script processing before dnf builddep. Repository-name lists use_kmod_libs/use_git_lfs/use_root/use_xz/unuse_gcc_secure become optional per-Job booleans. Unknown keys are not forwarded; resources come from Config/build-resource, not this payload. Invalid YAML/non-map stops under E-31, never an empty-map fallback. Empty string means unconfigured.

rpmbuild_script selects a global Script, defaulting to rpmbuild when absent/empty. Validate string type and DNS subdomain name in the entry guard, not at first dispatch; invalid values use E-31. Read Script only before the first new Job in each round, sharing name/UID/resourceVersion across the batch; reread next round. Existing-Job confirmation does not read Script. Transient Script GET errors retry as reads, not payload validation failures. Do not pass rpmbuild_script into payload. Observed references do not freeze the body Runner later executes.

SpecDepend is a controller-internal specparse/cache type, not public API:

| Field | Go type | Use |
| --- | --- | --- |
| repoName | string | Locate Snapshot cloneURL/commitID and source ownership |
| specName | string | Map key is authoritative; payload spec_name uses the key |
| specFileName | string | payload spec_file_name |
| version | string | DcgNode.Version display/provenance, empty normalized to NA; not a scheduling gate |
| release / epoch | string | Not separately consumed; version already carries full epoch:version-release |
| exclusiveArch | []string | Missing target → ArchUnsupported, no Job; downstream self-decides. Missing/empty parsed lists normalize to defaultExclusiveArch; reuse held Build.arch |
| provides | []string | Parsed explicit names are retained; graph provider lookup uses XML-derived ProvidesInfo (C.1/B.10); direct-seed capability selection is defined in 6.2.2 |
| requires | map[string]VersionConstraint | Union with same-spec RpmRepo RPM requires for install edges; intersect same-name constraints (C.1), residual runtime edges under 6.4.6 |
| buildRequires | map[string]VersionConstraint | Version-aware graph provider lookup and dependency availability after removing buildRemoves |
| buildRemoves | map[string]VersionConstraint | Exclusions derived from negative BuildRequires, not dependencies |

#### B.2.3 Status (sole business writer)

| Field | Contract |
| --- | --- |
| status.phase | Pending → Processing → Completed; configuration failure Failed; abort Aborted |
| status.conditions | Object diagnostics and stop markers (8.1.1) |
| status.specResults | [Source keys/unified fields](../../zh/design/data-models.md#buildinfostatus); persist the complete parsed build set and preparation failures before Job creation |

Backfill forms source keys from immutable payload package_name/spec_file_name and verifies result specName against validated Job identity. Missing/mismatched fields only log; never guess keys or overwrite PrepareFailed. A temporary specName→key index supports dependency calculations and is rebuilt from results after restart, not persisted.
