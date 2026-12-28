# Build Controller Design

[中文](../../zh/design/controller-manager~build-controller.md) | English

## 1. Role, goals, and non-goals

Build Controller advances the Build lifecycle from the states of Snapshot, BuildInfo, and RpmRepo.

Responsibilities:

- Poll Builds periodically and advance building and publishing according to the current phase/stage and child resources. Stop business progression for terminal objects; continue cleanup under Section 5.7 for deleting objects.
- Idempotently create Snapshot, RpmRepo, and BuildInfo in their designated phases. If a direct dependency is confirmed missing in a later phase, record the anomaly and transition to Failed.
- Support repeated reconciliation and restart recovery, with structured logs and metrics.
- Maintain the `ebs.io/build-cleanup` finalizer, request deletion of derived API resources, and wait for completion. Jobs must be archived first; Job Controller cleans their data, and RpmRepo Controller cleans this Build's repositories.

Responsibility boundaries:

- Orchestrate only the Build lifecycle. BuildInfo Controller resolves dependencies and orchestrates Jobs; RpmRepo Controller drives Artifact Manager to materialize and publish repositories.
- Access ebs-apiserver through the package-local `Client`, update `Build.status`, and persist `Build.spec.packages` during Pending for incremental Builds. Create Snapshot, BuildInfo, and RpmRepo as needed without modifying existing children's spec/status.
- Register PollingSource only for Builds; read children by deterministic names as needed during reconciliation.

## 2. Dependencies and component boundaries

Build Controller runs in the existing `controller-manager` framework. Its implementation is organized as follows:

```text
backend/controller-manager/pkg/controllers/build/
  controller.go         # Configuration, initializer, PollingSource enqueueing, and BaseController assembly
  reconciler.go         # Sync entry guards, per-round time, and phase/stage dispatch
  phases.go             # Decisions for Pending, Prepared, Processing/build, and Processing/publish
  ensure.go             # Child GET/POST, AlreadyExists reuse, and Unknown creation confirmation (creation phases only)
  cleanup.go            # Deletion branch, derived-resource cleanup, and finalizer removal
  status.go             # Pre-write concurrency checks, original write intent, writes, and Unknown confirmation
  client.go             # Typed Client, shared-client adapter, write errors, Build queries/updates, conditional child deletion
  conditions.go         # Condition constants and pure MergeCondition function
  metrics.go            # Registration of build_controller_* metrics
```

Dependencies and injection:

- `Controller` holds `BaseController` (queue/workers), `Client`, `clock.Clock`, and configuration.
- Inject `clock.Clock` (`k8s.io/utils/clock`) at construction: use `clock.RealClock{}` in production and `k8s.io/utils/clock/testing.FakeClock` in tests. Business code must not call `time.Now()` / `time.Since()` directly.
- The initializer constructs `Client`, registers the `builds` PollingSource handler, and creates `BaseController`.

### 2.1 Assembly and configuration

- The queue key is `{Build.metadata.namespace}/{Build.metadata.name}`; `Build.metadata.namespace` is the Project name.
- The polling interval uses the framework-wide `--poll-period` (default 10s); worker count follows framework configuration.
- Validate all static configuration (apiserver address and CA, request timeout) during initialization. Invalid configuration must fail controller-manager startup, not be deferred to an individual Build's reconciliation or represented through HealthChecker.

### 2.2 Component dependencies and framework interfaces

**Component dependencies and data flow**

```text
1. Events / upstream state         2. Build Controller                  3. Data plane
──────────────────────────        ─────────────────────────────        ───────────────────────────
Build PollingSource ──key event──▶ key queue {namespace}/{name}
 (periodic paginated summaries)    enqueue nonterminal/deleting objects;
                                  Delete events only log
                                             │
                                             ▼
Snapshot/BuildInfo/RpmRepo         reconcile (package-local Client) ──▶ ebs-apiserver
 Controllers                                 │                        ├ GET latest Build / children
 (write child status to apiserver)            │                        ├ POST children
                                             └ read RpmRepo release   └ PUT /status
                                               outcome only
```

**Framework interfaces and registration**

- Inject the paginated List fieldSelector through `PollingSourceFactory.ForResource(gvr, period, options)`.
- Use the shared client's `ListProjectPageWithFields` and `Create` for project-scoped listing and child creation.
- Register `build.Initializer(...)` in the `initializers` map in `backend/controller-manager/cmd/controller-manager/main.go`.

### 2.3 PollingSource assembly semantics

- Register only builds PollingSource handlers, before the sources start. Query summaries as in Section 2.4 to include nonterminal or deleting objects.
- Add/Update enqueue `{namespace}/{name}`, including periodic Updates with unchanged resourceVersion, to drive waiting Builds.
- Delete only logs; it does not enqueue. Disappearance from filtered results does not imply physical deletion.
- Reconciliation never reads Source's internal snapshot: always GET the latest Build. Section 5.1 routes deleting objects to cleanup first.
- Reuse the common framework for paginated scans, failure backoff, and snapshot management.

### 2.4 PollingSource API examples

Two server-filtered Build PollingSources share one work queue: the business source selects nonterminal objects, and the deletion source selects all deleting objects. Both request metadata only and enqueue every Add/Update; the queue coalesces overlapping keys:

```text
GET /apis/ebs/v1/builds?fieldSelector=status.phase!=Success,status.phase!=Failed,status.phase!=Aborted&includeFields=metadata&limit=100
GET /apis/ebs/v1/builds?fieldSelector=metadata.deletionTimestamp!=null&includeFields=metadata&limit=100
```

Paginate each query independently until `metadata.continue` is empty; workers then GET the latest complete object. Normal terminal Builds are not scanned, but deleting terminal Builds remain eligible. RpmRepo Controller uses its own BuildInfo/RpmRepo deletion sources to reconcile checkpoints; it does not subscribe to this Build deletion source.

### Field ownership

| Field or operation | Build Controller responsibility |
| --- | --- |
| Build.status | Advance phase/stage, conditions, and business timestamps from child outcomes |
| Build.spec.packages | Persist the repository and spec seeds only during incremental Pending |
| Build.metadata.finalizers | Remove only its own build-cleanup finalizer after cleanup |
| Snapshot, BuildInfo, RpmRepo | Create by deterministic name, read, and conditionally delete; do not change existing spec/status |
| BuildResult | Create once per release, read and conditionally delete; never update earlier versions |
| Job, OldJob, BuildGraph | No direct cleanup; owned by BuildInfo and Job Controllers |

## 3. State machine

A nonterminal Build has a `Build.status.phase` outside `{Success, Failed, Aborted}`.

| Current phase / stage | Action and branch | Next phase / stage |
| --- | --- | --- |
| `Pending` / empty | Non-single with nil `Build.status.baseBuildRef`: find the last successfully published Build and write `baseBuildRef` (`{}` if none); end this round | `Pending` / empty (continue next round) |
| `Pending` / empty | [Baseline check](#build-result-baseline) for publication-enabled incremental and specified Builds | Confirmed missing or invalid baseline: `Failed` / empty. Read errors do not advance the Build. |
| `Pending` / empty | Ensure Snapshot and wait for Active; confirm packages for incremental; then ensure RpmRepo only for non-single | `Prepared` / empty once required steps succeed |
| `Prepared` / empty | Ensure BuildInfo | `Processing` / `build` |
| `Processing` / `build` | BuildInfo GET returns NotFound | `Failed` / `build` |
| `Processing` / `build` | Wait for `BuildInfo.status.phase=Completed`, then apply the branches below | — |
| | `Build.spec.buildType=single` and aggregate result fails (build or install not Succeeded; Section 5.4) | `Failed` / `build` |
| | `buildType=single` and aggregate result succeeds | `Success` / `build` |
| | Non-single with `Build.spec.publish=false` | `Success` or `Failed` / `build`, according to `BuildSucceed` |
| | Otherwise (non-single with `Build.spec.publish=true`) | `Processing` / `publish` |
| `Processing` / `publish` | RpmRepo GET returns NotFound | `Failed` / `publish` |
| `Processing` / `publish` | Wait while `RpmRepo.status.release` is absent or `release.phase` is neither `Ready` nor `Failed` | — |
| | `release.phase=Ready` | `Success` / `publish`; first [confirm BuildResult](#build-result) |
| | `release.phase=Failed` | `Failed` / `publish` |

Rules:

- `Build.status.stage` is empty in Pending/Prepared, first becomes `build` on entering Processing, and may advance only from `build` to `publish`.
- See 5.5 for publication outcomes. Neither the URL nor individual spec verdicts determine publication success.

## 4. Ensuring child resources

`ensure <Object>` idempotently creates or retrieves Snapshot / RpmRepo / BuildInfo:

1. **GET by deterministic name**
   - If successful with no `metadata.deletionTimestamp`, reuse the existing object without changing its spec.
   - If successful with a deletion timestamp, treat the child as unavailable. Do not advance, recreate, overwrite, or delete it. Return zero result + `nil` as a wait under Section 5.6, and record a log and `build_controller_ensure_terminating_total` metric.
   - On NotFound, create only if the current phase permits ensure.
2. **Create the object**
   - POST the specified inputs; handle an unknown outcome using deterministic-name confirmation and reentry below.
   - For `WriteError.Outcome=Rejected` with 409 (AlreadyExists), prioritize creation-conflict handling: GET and reuse without changing spec. Do not immediately apply the generic Conflict `RequeueAfter: 1s`. Check deletionTimestamp again: reuse a live object and continue the phase, or wait for a deleting one. GET NotFound indicates concurrent deletion: return `RequeueAfter: 1s`, ensure again next round, and do not POST again this round. Classify other GET errors as read errors.
   - POST 404 means that the target route or parent is temporarily unavailable (for example, an older apiserver or a Project not yet created). Retry with transient-error backoff; do not reuse as AlreadyExists or close as a permanent error. Log `controller` / `key` / `kind` / `name` / `operation` / `status` / `retryable` for every rejected creation.
3. **Handle unknown outcomes**
   - Only for `WriteError.Outcome=Unknown`, GET to confirm the actual result: reuse an existing object; return a retryable error if absent.
   - Route `NotSent` and other `Rejected` outcomes under Sections 5.6 / 7.3 without Unknown confirmation. An explicit 5xx rejection remains `Rejected`; its status code alone does not trigger confirmation.

Ensure does not advance child status, wait for readiness, overwrite an existing spec, or delete another Build's objects.

**Phase-specific creation and reads:** create Snapshot and (non-single) RpmRepo in Pending, and BuildInfo in Prepared. Processing does not recreate earlier resources. BuildResult is created only after release readiness.

| Phase | Operation | NotFound handling |
| --- | --- | --- |
| Pending | Non-single: persist baseBuildRef → check the baseline under 5.2 → ensure Snapshot → wait for Active → persist incremental packages → ensure RpmRepo. Single: ensure Snapshot → wait for Active → Prepared | Create sequentially within this phase |
| Prepared | Ensure BuildInfo; enter Processing/build once it exists and is not deleting. Do not requery Snapshot/RpmRepo | Copy bootstrapRepos and buildPayload from Project; resolve and persist image using Config/build-target |
| Processing/build | GET BuildInfo and wait for Completed or Failed; on Failed write Failed/build without querying Snapshot/RpmRepo | Log an anomaly, create no children, write Failed/build |
| Processing/publish (non-single only) | GET RpmRepo and inspect release.phase. For additional reads after Ready see [BuildResult](#build-result) | Missing RpmRepo: write Failed/publish |

When GET BuildInfo in Processing/build or GET RpmRepo in Processing/publish returns NotFound, log `reason=ChildResourceMissing` with controller, Build key/UID, phase/stage, and child kind/name. Do not recreate it. Apply Section 7's pre-write checks and concurrency protocol, then use one `/status` write to set `phase=Failed`, preserve `stage`, and set `endTime`. Set `BuildSucceed=False/ChildResourceMissing` in build, or `PublishSucceed=False/ChildResourceMissing` in publish; preserve other status fields and conditions. After a successful terminal write (including successful Unknown confirmation), return a business PermanentError. Classify write failures under Sections 5.6 / 7.3 without overwriting an external Aborted. Only explicit NotFound triggers this rule; read timeouts and authorization errors do not mean absence. A child that still exists but is deleting causes a wait, with no creation or progression. Normal terminal Builds stop business progression; deleting Builds enter Section 5.7 first.

Idempotency in creation phases cannot distinguish “never created” from “created successfully but deleted before the phase advanced.” Pending/Prepared therefore allow creation after NotFound, using Project configuration at creation time. Later phases do not recreate children. If the confirmation GET for AlreadyExists/Unknown returns NotFound, end this round and reread parent and child next round; retrying the same deterministic name is allowed. Do not create after observing a deletion marker.

This version does not inspect earlier children, add annotations, or run periodic full-chain checks. Phase/stage records steps completed previously, not continued existence of those children. Child Controllers must still check their own runtime dependencies.

Read-only requests use `includeFields` and retain metadata for identity, deletion and version checks. Read the full Build before updating it or confirming an unknown Build write outcome.

- Snapshot creation reads `defaultRef`, `packageURLTemplate` and `packageRepos` from one Project response (filtering under B.2). BuildInfo creation reads only `distro`, `bootstrapRepos` and `buildPayload`. An existing child requires no Project read. A missing Project is a permanent error without child creation or Build status changes.
- Poll Snapshot and BuildInfo for metadata and phase only. Only incremental builds fetch repository names, URLs and resolution statuses after Snapshot becomes Active. Aggregation fetches `specResults` after BuildInfo reaches Completed. Recheck UID and phase before using either response. Historical seed selection and BuildResult merging read their required inputs directly.
- Read metadata only for the latest published Build, RpmRepo/BuildInfo existence checks and child deletion. In addition to metadata, repository inheritance needs only repository UID and content URL, publication polling needs `release.phase`, and cleanup readiness needs conditions.

## 5. Reconcile flow

### 5.1 Main flow

Each reconciliation follows this order:

1. Read the latest Build.
2. If `Build.metadata.deletionTimestamp` is set, enter Section 5.7 before phase/stage validation or the terminal guard; do not continue normal building.
3. Return success immediately for Success, Failed, or Aborted. An external abort flow writes `Aborted`; reconciliation does not advance it.
4. Validate `(phase, stage)` against `{(Pending,""), (Prepared,""), (Processing,"build"), (Processing,"publish")}`:
   - `buildType=single` cannot use `(Processing,"publish")`: log and return a permanent error without writing status or creating RpmRepo.
   - Log any nonterminal phase outside Pending / Prepared / Processing and return a permanent error.
   - For an invalid combination (such as Processing with empty stage, or Pending with publish), log and return a permanent error **without writing status or a terminal state**. External intervention must correct it; periodic resync requeues it and repeats the error.
5. Select the handler for the current phase/stage.
6. Execute that handler.
7. Map results and errors under Section 5.6; confirm unknown writes under Section 7.3 first.
8. Do not call the status update API if status has not changed.

Status-write atomicity:

- Construct the complete target `Build.status` for each transition, then submit one `UpdateBuildStatus` call.
- “Write” lists in Sections 5.2–5.5 describe fields merged into that single write, not separate API calls.
- Merge changes to `Build.status.conditions` into the same `/status` write; do not update conditions separately.
- If the write returns `WriteError.Outcome=Unknown`, do not replay the original PUT; follow Section 7.3.

The following subsections describe phase logic only; Section 4 governs child reads, creation, and absence.

### 5.2 Pending

For a non-single Build with nil `status.baseBuildRef`, call `GetLastPublishedBuild(project, arch)` and freeze the latest non-deleting `Success/publish` Build name. Write `{}` only for a successful empty query. Return zero result + `nil` after the write; never reselect the baseline.

**Publication baseline check** <a id="build-result-baseline"></a>

- Only for publication-enabled `incremental` and `specified`, check the frozen reference before ensuring Snapshot. API Server admission still requires a published full Build for the target. The **direct baseline** need not itself be full. Verify a non-deleting `Success/publish` Build in the same Project and architecture and its same-name BuildResult with a matching controller owner UID. Only result metadata is needed here. An empty result map is valid.
- For a resolved empty reference or confirmed missing baseline Build or result, write `phase=Failed`, `endTime` and `BuildSucceed=False/BuildResultMissing` in one `/status` update. Use `BuildResultInvalid` for incorrect state, architecture or ownership. Leave stage and startTime empty. Do not write PublishSucceed or create children. Confirm the terminal write under Section 7. Repair ownership errors or publish a new full Build for a legacy baseline without a result; no manual abort is needed.
- Only a named object's definitive NotFound indicates absence. Classify unavailable routes, authorization failures, timeouts, unexpected response types and decoding failures under 5.6. A full Build needs no old result. Neither `single` nor `publish=false` ever accesses BuildResult.

**Build inputs**

- Ensure Snapshot and wait for Active as in Section 4. For `incremental`, calculate and persist incremental seeds before ensuring RpmRepo; other types skip this step.
- Incremental uses the persisted `Build.status.baseBuildRef.name` as its direct baseline: the latest Build in the same Project + Arch with `Success` and `stage=publish`. **Do not query the latest Success/Failed non-single Build.** A Failed round that did not publish successfully is not a comparison baseline. Read the direct baseline Snapshot and the Builds/BuildInfos in the chain below. Missing history, non-Completed BuildInfos, unresolved specified baseline references and cycles must not silently become empty history. Preserve read-error classification; missing records and contract violations are permanent errors. Do not persist seeds, create RpmRepo or enter Prepared on incomplete history.
- Once the current Snapshot is Active, compare `packageRepoStatuses` with the direct baseline Snapshot by repository name. Seed new repositories and those whose complete source input changed. Merge with unresolved historical failures calculated below, keep only repositories present in the current Snapshot, deduplicate, and sort lexicographically. Complete source comparison is described below.
- Seed the whole repository for new or changed sources or an unresolved `repository/` failure. Otherwise retain each failed `repository/file.spec` key, not the parsed RPM name. For example, `kernel/haoc-kernel.spec` and `kernel/kernel-rt.spec` may coexist; if kernel sources change, emit only `kernel`.
- Ignore `Skipped` during history traversal. A skipped dependent adds no retry seed and cannot clear an earlier failure for the same spec or repository discovery.
- Inherit failures newest first, reading each baseline's same-name BuildInfo `status.specResults`. Follow `status.baseBuildRef.name` through specified rounds, including the first full/incremental round before stopping, or stop at a resolved empty reference `{}`. Do not read older Snapshots or change the process-repository baseline. Keep the latest terminal verdict per repository/spec-file key: `Succeeded`, `InstallFailed`, and `ArchUnsupported` supersede older failures for the same key without seeding a retry. Only `PrepareFailed`, `BuildFailed`, and `RpmDependsMissing` seed failure retries. Entries absent from newer rounds remain inherited. Failures of other specs in the same repository remain independent. Any newer terminal result for a repository supersedes its older repository-wide discovery failure (`repository/`); failures within the same round remain.
- Source changes independently seed a build, allowing architecture support to be reassessed even after `ArchUnsupported`. This fixes failure inheritance, not per-package build provenance: a package changed before a specified build but omitted from its build set and without a failure record can still be missed if its source matches the direct baseline Snapshot.
- Recalculate seeds on every Pending reconciliation. If equal to current `spec.packages` (including an empty list), do not write. Otherwise update only `spec.packages` through main-resource `UpdateBuild`, then use the returned Build. On Conflict, discard the decision and GET/recalculate next round. On Unknown, GET to confirm the original intent; do not replay an old decision with a new resourceVersion. Ensure RpmRepo only once this round's calculated seeds are confirmed persisted. Recalculate idempotently after a restart in Pending; stop historical queries and package updates after Prepared.
- Non-single then ensures RpmRepo, persisting its baseline under B.3; single skips it. For incremental only, confirmed persistence of this round's seeds gates entry to Prepared and BuildInfo creation. `Build.spec.packages` contains initial seeds, not the final spec set; BuildInfo Controller computes the final build set and downstream dependency expansion from this round's complete specDepends.
- Once these requirements are met, write `Build.status.phase=Prepared`.

#### Incremental seeds for multiple sources

Incremental comparison covers the main package URL/commit, normalized manifest, and every associated source URL/commit, rather than only the main commit. An associated-source-only change must trigger building; Snapshot need not store a derived digest. Ignore non-input fields such as cloneURL and error diagnostics, while retaining failed-package retry selection. Include packages whose resolution failed permanently in error convergence; never interpret incomplete or missing source results as unchanged. New baselines use Snapshots created with this protocol: successful packages must satisfy SourcesReady(), and failed baseline packages still follow the failed-package selection rule.

See [data models](data-models.md#multi-source-snapshots-and-execution-plans) for source inputs and complete readiness. Snapshot Controller verifies commits, resolves references, and persists the main and associated source inputs; Build Controller does not read repository manifests. When an associated source specifies only a ref, a newly resolved commit triggers an incremental build even if the main manifest is unchanged. An entry in either Active Snapshot that is neither fully ready nor permanently failed is a contract error, not equivalent input. Resolution failures in either Snapshot directly enter the seed set.

Validate triggers for associated commit or export-rule changes with an unchanged main package, no trigger for manifest reordering, failed-package selection, rejection of incomplete successful baselines, and exclusion of removed repositories.

### 5.3 Prepared

Only when BuildInfo is absent, read Project and `Config/build-target`, resolve the image by `Project.spec.distro + Build.spec.arch`, and persist it in `BuildInfo.spec.image`. Existing BuildInfo objects do not cause configuration rereads or image replacement. Read/configuration errors do not write a business terminal state; see [Config build flow](data-models~config.md#25-build-workflow) for classification and when changes take effect.

- Ensure BuildInfo as in Section 4; proceed once it exists and is not deleting.
- Write `Build.status.phase=Processing`, `Build.status.stage=build`, and `Build.status.startTime` together.

### 5.4 Processing/build

- Read BuildInfo as in Section 4. On absence, write Failed/build and stop. Wait while Pending/Processing. `BuildInfo.status.phase=Failed` takes precedence over specResults aggregation: write `Build.status.phase=Failed`, `stage=build`, `endTime`, and `BuildSucceed=False/reason=BuildPayloadParseFailed` in one status update. Use that same fixed phrase as message; retain configuration details in BuildInfo's condition message. Neither single nor non-single may enter publish or override this outcome using successful specs or the publish flag. Follow Section 7 and protect external Aborted.
- Under the Completed contract in B.4, success requires nonempty `specResults` with every entry `Succeeded`. Scan once without sorting. A `Skipped` entry prevents success but is not a diagnostic candidate. Among non-successful, non-skipped entries, report the `specName` of the lexically smallest key, falling back to the key itself. Leave the diagnostic empty if there is no candidate.
- Record `BuildSucceed` as `True/BuildSucceeded` or `False/BuildFailed`.
  - Single builds and builds with `publish=false` finish in `stage=build`. Write `phase=Success` or `Failed` and `endTime` without writing `PublishSucceed` or waiting for publication.
  - Non-single builds with publishing enabled remain in `phase=Processing` and enter `stage=publish` regardless of aggregation success. Wait for the RpmRepo release outcome.

### 5.5 Processing/publish

Read RpmRepo as in Section 4. Commit phase, `stage=publish`, endTime and PublishSucceed together in one `/status` write under Section 7.

| Release state | Action |
| --- | --- |
| Missing RpmRepo | Write Failed with ChildResourceMissing under Section 4. |
| Missing release or neither Ready nor Failed | Wait for periodic reconciliation without reading merge inputs. |
| Failed | Write Failed and `PublishSucceed=False/PublishFailed`. Do not create a result. |
| Ready | Confirm the cumulative result before writing Success and `PublishSucceed=True/PublishSucceeded`. Retain published failures even when `BuildSucceed=False`. |

#### Cumulative results per release <a id="build-result"></a>

Build Controller uses the Build queue and finalizer to create and delete the same-name [BuildResult](data-models.md#build-result). Normal terminal Builds leave the polling set, so persistence must precede success.

**Merge.** Read `status.specResults` from the same-name Completed BuildInfo. Merge by full key, independently of iteration order:

1. Start `full` from an empty map. For `incremental` and `specified`, recheck and copy the complete direct baseline result under [5.2](#build-result-baseline). Never mutate it or traverse historical BuildInfos for this merge. This display logic does not replace incremental seed selection.
2. For partial builds, prune repositories absent from the current Snapshot's `spec.packageRepos`, not the live Project. Only when `Build.spec.packages` selects the entire repository and this round has file entries for it but no `repository/` failure, prune old files absent from its complete file set. A partial file selection or downstream expansion does not prove removal; keep unmentioned files until a whole-repository or full build confirms removal.
3. Copy each non-`Skipped` terminal state from `BuildInfo.status.specResults[key].status` directly to `BuildResult.status.specResults[key]`. Unselected and skipped keys retain their previous state, if any. Even an empty increment creates a separate complete result. Reject nonterminal input.
4. A `repository/` discovery failure does not prove file removal. Keep its state separately, never duplicate it across files. A new effective file verdict clears an inherited repository-wide failure before merging all current failures. Count repository failures separately from file verdicts.

Suppose A succeeds for `kernel/kernel.spec` but fails for `kernel/haoc-kernel.spec`. B retries only the latter and succeeds. C skips the former without rebuilding the latter. Both keys in C map to `Succeeded`, with no history traversal on read.

**Persistence and confirmation.** GET this round's result by name on every pass, including after restart. Only on confirmed absence, recheck the same parent UID, `Processing/publish` and no deletion marker, then POST the complete object once under the [API Server contract](ebs-apiserver.md#build-result). These checks override Section 4's reuse by existence.

| Outcome | Action |
| --- | --- |
| Successful POST | Verify the response object; treat an incomplete response as unknown. |
| 409 AlreadyExists or unknown outcome | GET once more to confirm. On confirmed absence requeue after 1s, never replay in the same round. Classify failed confirmation reads as read errors. |
| Existing object | Verify Project, name, controller owner kind, name and UID, and no deletion marker. Compare every key and value in `status.specResults`, ignoring order, server-generated UID, resourceVersion and timestamps. Only a full match permits success. Never overwrite or delete a mismatch. |

After Ready, missing inputs, conflicting results and failed writes leave the Build in `Processing/publish`. Neither republish nor set PublishSucceed. Back off 429, 5xx and timeouts under 5.6. For deterministic errors such as ownership or content mismatches and oversized requests, log the Project, Build, baseline and reason, alert and retry on periodic reconciliation after repair. The next non-single Build on this target waits. If abort commits first, stop business progression. Any persisted result stays hidden until cleanup under 5.7.

**Rollout.** Drain in-flight publications. Deploy API Server and its index, then Controller Manager, then enable reads. Do not backfill automatically. After an upgrade or rollback to a baseline without a result, first publish a full Build for that Project and architecture.

### 5.6 Error classification and queue results

`Sync` returns `(ReconcileResult, error)`, which BaseController uses to schedule reentry. `Requeue` and `RequeueAfter` must not both be nonzero.

Route write errors by `WriteError.Outcome` first (Section 7.3). Only `Rejected` uses HTTP rejection rules; `Unknown` requires confirmation first. Transient API error classification below also applies to reads, but failed reads never enter write confirmation.

| Scenario | Return |
| --- | --- |
| Build absent, terminal, or unchanged | Zero result + `nil` |
| Return after writing `baseBuildRef`; wait for Snapshot Active, BuildInfo Completed, or RpmRepo release Ready/Failed | Zero result + `nil`; periodic PollingSource resync checks again |
| Child POST returns 409 AlreadyExists | Verify complete BuildResult under [5.5](#build-result); for other children use Section 4 instead of generic Conflict handling |
| `/status` or another write returns 409 Conflict, excluding AlreadyExists above | `ReconcileResult{RequeueAfter: 1s}` + `nil`; GET and recompute next round. Avoid immediate reentry and conflict hot loops |
| Transient API error (404, 408, 429, 5xx, network failure, timeout; confirm Unknown writes first) | Zero result + original error; BaseController uses `AddRateLimited`, then ongoing slow exponential backoff after `--controller-max-retries` |
| 429 / 503 with `Retry-After` | Zero result + `client.WriteError` carrying RetryAfter; framework reenters after that delay |
| Permanent API/configuration error, invalid `(phase, stage)`, input or client error | Do not write a business terminal state or failure condition. Log and return zero result + `controller.NewPermanentError(err)`. Forget clears this queue backoff only; periodic resync can reenqueue |
| Baseline rejection under 5.2, deterministic build/publication failure or confirmed missing Processing dependency, after terminal state and condition are written together | Zero result + `controller.NewPermanentError(err)`; terminal state ends this key's business progression |
| Unknown write outcome | Confirm under Section 7.3, then return according to the applicable row |

Conventions:

- Interpret NotFound by resource and operation; AlreadyExists precedes generic Conflict. Permanent API rejection (400/401/403/422), configuration, input, and client errors must not write business terminal states or failure conditions. Invalid static configuration stops initialization under Section 2.1.
- Return a business PermanentError only after the terminal state and conditions are written or confirmed. Otherwise return the classified write error.
- If `err != nil`, return a zero `ReconcileResult`, avoiding the framework's `invalid-result-with-error` log.
- Normal waits return zero result + `nil`, not errors that inflate error metrics and add backoff.
- Use `RequeueAfter` only when a check must occur sooner than periodic polling.

<a id="77-build-删除与派生-api-资源清理"></a>

### 5.7 Build deletion and derived API resource cleanup

Deletion does not rely on Kubernetes generic garbage collection or treat ownerReferences as automatic cascading deletion.

Deletion is a separate reconciliation branch within Build Controller, using Section 2.4's deletion source and the existing queue. The deletion marker takes precedence over business-state validation.

**Lifecycle and scope**

- The [apiserver deletion entry](ebs-apiserver.md#build-deletion-finalizers) validates eligibility: abort nonterminal Builds first; only the latest published Build of a target can be deleted, subject to dependency and concurrency checks. The Controller handles accepted deletion markers without reevaluating eligibility during cleanup.
- At Build creation, apiserver sets `metadata.finalizers: [ebs.io/build-cleanup]`; dry-run returns defaults without persistence. The Controller must confirm this finalizer before normal orchestration.
- DELETE only marks `metadata.deletionTimestamp`; it does not change phase/stage to Aborted/Failed or clear finalizers. Repeated DELETE is idempotent. Cleanup precedes the business terminal guard.
- Build Controller cleans only its direct children in the order below. Missing BuildInfo means that direct child is finished; do not scan or clean Job, OldJob, or BuildGraph across ownership levels. Treat a single Build's uncreated RpmRepo as NotFound. Project, Config, Script, Runner, the baseline Build, and its children are outside scope.
- Build/BuildInfo Controllers never call Artifact Manager directly or remove child finalizers. Job Controller owns archive and OldJob data cleanup; see [Job Controller 5.4](controller-manager~job-controller.md#54-oldjob-data-cleanup). RpmRepo Controller cleans build-scoped staging and release repositories. Artifact Manager ordinary DELETE still protects current. RpmRepo Controller explicitly rolls back or withdraws publication first.
- The server filters out deleting Builds with `metadata.deletionTimestamp=null` before selecting the latest published baseline. Once `current` no longer points to the deleting Build, RpmRepo Controller can request admission release while child and finalizer cleanup continues.

**Direct-child ownership**

- Snapshot, BuildInfo, and RpmRepo use the same Project and deterministic name as Build. Build names must never be reused globally. Typed Client GET validates response type, name, namespace, UID, and resourceVersion; cleanup does not duplicate validation. DELETE carries the observed UID/resourceVersion preconditions.
- [BuildInfo deletion](controller-manager~buildinfo-controller.md#71-buildinfo-deletion-and-build-coordination) defines Job/OldJob and BuildGraph ownership, pagination, and cleanup budgets; Build Controller does not recheck them.

**Execution order**

**Deletion gate.** For publication-enabled non-single Builds, wait for `CleanupReady=True` on an existing same-name RpmRepo before deleting any direct child, including after an abort before terminal success. RpmRepo Controller confirms detachment under its [deletion protocol](controller-manager~rpmrepo-controller.md#删除收敛与父资源协作). A confirmed absent RpmRepo does not block cleanup.

1. Use the same queue key for business and deletion reconciliation of a Build. GET the latest Build and confirm UID, deletionTimestamp, and cleanup finalizer. NotFound or changed UID ends the old cycle; without its own finalizer, do not take over another finalizer.
2. Stop producing children and check the gate above. Requeue with delay while waiting. Preserve the finalizer on read errors. NotFound means the corresponding child is absent. Never CREATE during deletion.
3. GET same-name BuildInfo. If not deleting, confirm `ebs.io/buildinfo-cleanup` and issue conditional DELETE without orchestrating its children. Then read and conditionally DELETE Snapshot, without waiting for BuildInfo to disappear; continue Snapshot handling even when BuildInfo is already deleting. BuildInfo's finalizer independently advances BuildGraph and Job/OldJob cleanup; neither depends on Snapshot. See the [BuildInfo deletion protocol](controller-manager~buildinfo-controller.md#71-buildinfo-deletion-and-build-coordination). Accepted DELETE is not completed cleanup.
4. Read and conditionally DELETE RpmRepo only after BuildInfo GET or DELETE returns NotFound, ensuring lower-level tasks no longer use its repositories. RpmRepo Controller drains in-flight operations, confirms CleanupReady, cleans this Build's repositories, and removes `ebs.io/rpmrepo-cleanup`. All cleanup methods use the same confirmation rules: GET/DELETE NotFound means gone; deleting objects or accepted DELETE require subsequent reads. Build Controller never removes child finalizers.
5. GET the latest direct children each round. Once all applicable direct children are absent, GET Build again and remove only its own finalizer using the latest resourceVersion, preserving other finalizers and all spec/status fields. Apiserver physically deletes Build when the last finalizer is removed.

**BuildResult cleanup.** Once the gate clears, delete this Build's same-name result alongside BuildInfo and Snapshot, including any result left before the terminal write. Verify controller owner UID and condition DELETE on the result's own UID/resourceVersion. Reread on conflict or lost response; preserve the finalizer and alert on ownership mismatch. Confirm absence before declaring completion. Skip single and publication-disabled Builds.

Delete only this version's result. After rollback, read the previous effective release's result without replaying history or modifying other versions.

**Stopping dispatch and concurrency boundaries**

- Do not use cross-Controller in-process locks. Each Controller's workqueue serializes business and deletion reconciliation for its own key. Controllers cooperate through deletionTimestamp, RpmRepo drain confirmation, and finalizers. Publication scans only enqueue other candidates; they must not advance another RpmRepo inside the current key.
- Controllers gate production on parent state. Build Controller rereads direct children each round; BuildInfo Controller fully rescans Job/OldJob without reusing previous pagination snapshots. Apiserver retains BuildGraph owner-UID validation but does not reread parents in generic creation paths.
- Persist the RpmRepo checkpoint before submitting an Artifact Manager operation. Failure or abort retains checkpoints for deletion reconciliation to drain.
- Child creation does not persist a request registration. Normal recovery relies on deterministic names, AlreadyExists identity checks, and complete scans. Deletion uses currently visible objects; timeout, cancellation, or process restart does not prove the server stopped processing. Under extreme failures, CREATE may persist after the final scan and leave children after parent deletion. Operations staff must verify ownership and clean such remnants. Repeated scans reduce this risk but are not a cross-storage creation barrier or a zero-remnant guarantee.
- The initial version requires one active Controller Manager. Apiserver may run multiple instances but does not provide distributed producer exclusion. External business flows must not bypass Controllers to create derived resources or submit Artifact Manager tasks directly.
- Job archival uses the existing source archive finalizer, frozen snapshot, and OldJob deletion-marker handoff. New retain checks the parent Build; registered migrations continue, and deletion upgrades retain to delete. Before the source Job disappears, the archive must be persisted and Search-visible. Scan Jobs before OldJobs to avoid a window where both are invisible.

**Errors and recovery**

- DELETE 404 succeeds; 409 discards that object's old decision and requires GET/recalculation next round. After Unknown, GET: 404 or changed UID means the old object is gone. If the same UID remains, revalidate before retrying; do not merely replace resourceVersion and replay.
- Retain the Build finalizer when direct-child reads/deletes fail, children remain deleting or blocked by other finalizers, or identity conflicts occur. Back off transient errors under Section 5.6. Log structured alerts for deterministic permission/contract errors and retain the deleting object so later polling can resume after configuration repair. Lower-level abort, archive, and data cleanup are blocked by their own finalizers; Build must not bypass them or force-release finalizers after a timeout.
- Confirm Unknown finalizer removal against the original intent: the same UID without this finalizer, or an absent Build, means complete. A different UID ends the old lifecycle without modifying the replacement. Otherwise reconcile from the latest object. Never clear other finalizers or restore old business state.
- Add no deletion phase/stage or business-result Condition. deletionTimestamp/finalizers express deletion state. Log `ChildDeletionRequested` when requesting child deletion and `BuildCleanupCompleted` on completion; the framework logs errors. Do not log every normal wait. Reconstruct progress from current objects without in-memory completion flags.

## 6. Conditions and time

### 6.1 Condition lifecycle

`Build.status.conditions` records build and publication outcomes only, not intermediate Snapshot, BuildInfo, or RpmRepo readiness. `Build.status.phase` / `stage` expresses ongoing progress. Only the following types are allowed; each is absent until its result is known, and `/status` is written only when content changes:

| Type | Meaning | When to write `status="True"` | When to write `status="False"` |
| --- | --- | --- | --- |
| `BuildSucceed` | All build and install dependencies succeeded | Successful aggregation after BuildInfo Completed under 5.4; reason/message BuildSucceeded | Baseline rejection under 5.2; failed aggregation after Completed: BuildFailed; BuildInfo Failed: BuildPayloadParseFailed; BuildInfo NotFound in Processing/build: ChildResourceMissing |
| `PublishSucceed` | Publication succeeded | Successful completion under 5.5 including result confirmation; fixed reason/message PublishSucceeded | `release.phase=Failed`: PublishFailed; RpmRepo NotFound in Processing/publish: ChildResourceMissing. No condition while an existing release is nonterminal |

Phase rules:

- Write no conditions while waiting. Terminal baseline rejection sets only BuildSucceed. Skipping publication sets no PublishSucceed.
- Preserve written conditions through terminal state. Do not copy RpmRepo.status.conditions.

Condition merge helper:

```go
func MergeCondition(
    conditions []metav1.Condition,
    condType string,
    status metav1.ConditionStatus,
    reason, message string,
    observedGeneration int64,
    now metav1.Time,
) ([]metav1.Condition, bool)
```

- Match by `type` and update `status`, `reason`, `message`, and `observedGeneration`.
- Set `observedGeneration` to `Build.metadata.generation`; apiserver increments it only on spec changes.
- Use the same fixed phrase for message and reason. Keep dynamic details in BuildInfo conditions or logs.
- The caller supplies `now`, the UTC value of this Sync round's single `clock.Now()` call (Section 6.2). The helper is pure: no Clock and no `time.Now()`.
- On first insertion, set `lastTransitionTime=now` and return `changed=true`.
- For an existing type, update `lastTransitionTime` only when `status` changes. Preserve it when only reason, message, or observedGeneration changes.
- Sort results by `type`.
- If all target fields match, preserve `lastTransitionTime` and return `changed=false`, even with a different now. Skip `/status` when other status fields are also unchanged.

### 6.2 Time sources

All actively generated timestamps come from the injected `clock.Clock`:

- Write `Build.status.startTime` on entry to Processing using this round's `now`.
- Write `Build.status.endTime` on entry to a terminal state using the same round's `now`.
- New conditions and condition.status changes use that same `now` for `lastTransitionTime` via MergeCondition.
- Existing `startTime` / `endTime` values are business data in apiserver; read them without replacing or rewriting them from local time.

Take one `clock.Now()` value per Sync round and reuse it for every new timestamp in that round. API write latency does not advance this value; the next reconciliation takes a new value. Use `metav1.NewTime(now.UTC())` for `metav1.Time`; persisted timestamps are UTC.

There is no readiness timeout (Section 8.4). Tests advance FakeClock, without real sleeps or wall-clock dependencies.

## 7. Concurrency and consistency

### 7.1 Per-key serialization and shared state

BaseController guarantees that only one worker reconciles `{namespace}/{name}` at a time; different Builds may run concurrently. This controller has no cross-key shared business state or additional in-memory structures requiring locks.

### 7.2 Optimistic concurrency

The terminal/deleting guards here apply to normal business-status writes. Finalizer metadata updates use Section 5.7's dedicated confirmation rules and must not be skipped by these guards.

Build completion, publication and prerequisite failures share the same terminal write. Preserve the current stage and commit phase, endTime and the corresponding condition together. When a business error is permanent, return it only after confirming the write; otherwise follow the conflict or recovery rules below.

- Before each Build status write, GET the latest Build again and compare it with the entry object used for the decision, in this order:
  - NotFound, different UID, terminal state, or nonempty `metadata.deletionTimestamp`: discard the write, end the old cycle, return zero result + `nil`.
  - Same UID, still nonterminal and not deleting, but changed `resourceVersion`: discard the decision and return `ReconcileResult{RequeueAfter: 1s}` + `nil`. Start again with the entry GET next round; do not write or ensure children this round.
  - Unchanged UID/resourceVersion and passed guards: merge target status into this object, preserve unrelated fields, and submit one `/status` write.
  - Other GET errors: classify under Section 5.6 without writing.
- Never replace only the old target object's resourceVersion with the latest version. That bypasses the conflict needed to invalidate a stale decision and can overwrite external Aborted. A concurrent update between pre-write GET and PUT is still blocked by PUT's resourceVersion lock.
- `/status` Conflict ends the round and delays reentry under Section 5.6; do not replay the old object.
- Normal business progression updates only `Build.status`. Incremental Pending separately persists `Build.spec.packages`; deletion updates the main resource to remove only its own finalizer, preserving other metadata and spec/status. Both paths use an independently refreshed object and resourceVersion rather than an old status decision.

### 7.3 Confirming unknown write outcomes

Use the typed client's `WriteError.Outcome` for all failed creations and status writes. Do not infer Outcome again from HTTP code, error text, or a timeout symptom. The client adapter classifies writes:

- **NotSent:** the request was not sent. Retryability depends on the cause; do not confirm. Local input, object-type, target-path, or metadata validation errors return zero result + `controller.NewPermanentError(err)`. Transient network errors/timeouts return zero result + the original error for framework backoff. If the Manager context is canceled, return zero result + `ctx.Err()` without further requests or background confirmation. Outcome selects handling, not retryability.
- **Rejected:** an explicit response was received, including explicit 408, 429, and 5xx. Apply Section 5.6 without confirmation. Creation AlreadyExists reuse still precedes generic Conflict reentry.
- **Unknown:** the client cannot establish the write outcome, for example after a connection break or unparseable response. Do not replay the original PUT or confirm a previous write against a target calculated for the next phase. Confirm the original intent below.

**Original write intent and comparison scope**

- Before each `UpdateBuildStatus`, retain a separate immutable intent within this reconciliation: namespace/name, UID, and the exact target fields/values.
- Targets include phase/stage and any `baseBuildRef`, `startTime`, `endTime`, `repo`, and conditions by type written in Sections 5.2–5.5. Compare only these fields, not the whole object/status or unrelated conditions. resourceVersion need not match the request.
- Compare every target condition field by type, independent of list order. Compare timestamps at API serialization precision without rereading the clock. Distinguish `baseBuildRef=nil` (unresolved) from `{}` (resolved with no baseline Build).

**Confirmation and return**

After Unknown, use the still-valid reconciliation context for one GET of the latest Build. Do not write status or ensure more children in this round:

| GET result | Handling and return |
| --- | --- |
| Same UID and every target field matches the original intent | Confirm and end the round; return the original phase's successful-write result. Normal progression returns zero result + `nil`; confirmed build/publication failure uses Section 5.6's business failure, not the original Unknown error |
| Same UID, target mismatch, still nonterminal and not deleting | Do not confirm or replay. Return `ReconcileResult{RequeueAfter: 1s}` + `nil`; GET again at next entry, recheck guards, and recompute the current phase |
| NotFound, different UID, or mismatched target on a terminal/deleting object | End the old cycle with zero result + `nil`; never overwrite external Aborted or update a replacement |
| GET fails | Classify read errors: back off transient errors; return `controller.NewPermanentError` for permanent ones. No compensating write. A canceled context must not spawn confirmation work outside Manager's lifecycle; later polling or restart recovers |

For example, if Pending → Prepared persisted but its response was lost, a GET of Prepared with matching target fields confirms the transition and ends the round. Do not derive Processing/build as its confirmation target.

Write intent is in-memory state for this round only; it is neither cached across rounds nor persisted. After restart, there is no need to reconstruct or confirm the pre-crash request: PollingSource requeues, GET reads persisted state, and Section 5 reconciles normally or stops if terminal.

Child creation uses the same write-error classification. Confirm Snapshot, RpmRepo and BuildInfo existence under Section 4; confirm BuildResult ownership and full contents under [5.5](#build-result).

## 8. Operational boundaries and recovery

### 8.1 Restart and availability

Recover business progress from `Build.status`, incremental `Build.spec.packages`, deletionTimestamp/finalizers, and child objects. Per-key queue serialization only schedules work within the process; it is not evidence of completed cleanup.

- At startup, Manager runs PollingSource and completes `waitForSync` before starting workers; no reconciliation occurs before initial sync.
- The first restart scan enqueues nonterminal and deleting Builds, with concurrency limited by worker count. See Section 5.7 for deletion order and 2.3 for later enqueueing. Convergence depends on queue backlog, API availability, and child progress; completion within one poll interval is not guaranteed.
- Restart clears BaseController's in-memory fast-retry counts and slow exponential backoff. Business state and terminal decisions are unchanged, but per-key backoff restarts from its initial value and may temporarily increase retry frequency.

| Crash point | Behavior after restart |
| --- | --- |
| Between ensure operations, after a child was created | GET and reuse it on the first reconciliation; no duplicate creation (Section 4) |
| Before `/status` write | Recalculate from unchanged persisted status and write the same target |
| After an unknown `/status` outcome | Original intent is lost; GET persisted Build and reconcile its current phase/stage, or stop if terminal. Do not restore the old request or compare a newly generated target to confirm it |
| Before/after reading the release or creating BuildResult | Resume under 5.5 and verify persisted state; stop if Build is terminal |
| Before a terminal write | Recalculate from current phase/stage and write the same terminal state as without the crash; stop after observing terminal state |

Availability: follow the [Controller Manager](controller-manager.md#kubernetes-lease-election) single-active model. Recover from persisted objects on takeover. resourceVersion protects ordinary writes but does not make deletion safe with multiple active Controllers.

There is no custom `HealthChecker`: object readiness is business state and should not fail process `/healthz`. Manager's `/readyz` covers Source synchronization and staleness.

Follow the [common operational boundaries](controller-manager.md#upgrades-and-rollback) for upgrade/rollback. Check Build phase/stage, child inputs, and finalizer handlers together; never bypass deletion confirmation by removing finalizers.

### 8.2 Runtime assembly

The `build` initializer is registered and enabled by default with `--controllers=*`. Section 2 describes client, clock, and PollingSource assembly; Section 10 defines validation scope.

### 8.3 Preconditions

- Build validation: apiserver requires nonempty `Build.spec.packages` for single/specified, with the repository portion of every selector present in `Project.spec.packageRepos`; multiple names are allowed. It clears packages when creating full/incremental. Main-resource Update permits incremental `spec.packages` changes only in Pending, with all other spec fields unchanged. Build Controller derives values from this round's Snapshot; an empty array is allowed. Ordinary users cannot modify this field, and it becomes immutable after Prepared. Single selects by the deduplicated name set in B.2; specified still copies all repositories.
- RpmRepo Controller manages staging and publication. Build Controller consumes `status.release.phase` under 5.5 and does not depend on `release.contentURL`.
- Companion consumption contract: RpmRepo Controller's polling/publication candidate filters and entry terminal checks exclude Skipped, Ready, and Failed. Single creates no RpmRepo, new staging-repository version, or formal publication.

### 8.4 Assumptions and limitations

- `Build.metadata.name` is a UUID; same-name recreation does not occur.
- Companion API contract: use `RpmRepoReleaseSkipped`; RpmRepo creation preserves the repositoryUID/contentURL pair and explicitly supplied `release.phase=Skipped`. Skipped requires no release.contentURL and forbids release.transition. Omitted repository remains nil. See [apiserver design](ebs-apiserver.md) for creation-preservation and status validation rules.
- The creator or apiserver supplies `ebs.io/target-arch` and `ebs.io/build-type`, matching spec. `GetLastPublishedBuild` relies on target-arch and status.phase/stage; PollingSource relies only on status.phase, not labels.
- No readiness timeout is defined.
- Section 8.1 covers startup enqueueing, single-instance operation, and recovery tradeoffs; Section 9.1 covers identity and authorization.

## 9. Permissions and observability

### 9.1 Permissions and identity

Required resource operations:

```text
builds:         get, list, update
builds/status:  update
projects:       get
snapshots:      get, create, delete
rpmrepos:       get, create, delete
buildinfos:     get, create, delete
buildresults:   get, create, delete
configs:        get
```

Project is read-only. Normal operation updates Build.status and, only during incremental Pending, Build.spec.packages. Deletion removes the Controller's own Build finalizer and deletes and confirms the absence of direct children under Section 5.7. It never writes child status directly, accesses Runner, or sends Build DELETE.

Reuse Controller Manager's mTLS client identity. Component-level API authorization is not implemented; see [apiserver authentication and deployment boundaries](ebs-apiserver.md#internal-mtls-authentication-and-authorization). Build Controller neither calls the publication backend nor holds publication credentials; RpmRepo Controller owns that caller identity.

### 9.2 Observability

Extend the framework's `controller=<name> key=<key> duration=<duration> error=<error>` logs with `uid`, `resourceVersion`, `phase`, `stage`, `reason`, `result`, and specific reasons for ensure and release-result copying. Do not log complete specs or credentials.

On the first successful reconciliation in a process, emit once: `controller=build event=reconciled-after-start key=<ns/name> phase=<phase> stage=<stage>`, confirming that recovery has begun processing.

Register metrics with `pkg/metrics.NewCounter`, following job / runner naming:

```text
build_controller_status_update_conflicts_total
build_controller_status_update_unknown_total
build_controller_ensure_conflicts_total
build_controller_ensure_terminating_total
```

## 10. Test plan

### 10.1 Unit tests

- Deletion lifecycle: finalizer present at creation; deleting terminal Builds enqueue while normal terminal Builds do not; deletion precedes state validation and never overwrites business state.
- Direct-child cleanup: single/full, missing BuildInfo/Snapshot/RpmRepo, ownership conflicts, UID/resourceVersion changes, other blocking finalizers, and recovery from deletion failures. Missing BuildInfo must not trigger lower-level resource APIs.
- Deletion order: under 5.7, the first BuildInfo DELETE and Snapshot DELETE may occur in the same round. Snapshot deletion retries independently while BuildInfo is deleting or blocked. Do not read/delete RpmRepo before BuildInfo disappears; retain Build's finalizer until all direct children are gone.
- Recovery and races: reread direct children after restart; simulate DELETE Unknown both with and without persistence; GET again next round. Confirm original intent for Unknown finalizer removal. Discard stale decisions when the final GET's resourceVersion changes. Validate in-flight server writes and restart recovery separately under 10.3.
- Ownership boundaries: Build cleans only its direct children, including BuildResult. Lower-level Controllers clean Job/OldJob data, reflected by the BuildInfo finalizer; RpmRepo's finalizer reflects repository cleanup. Build performs no file operations and deletes no baseline Build resources.
- State machine: Pending → Prepared → Processing/build → Processing/publish → terminal, including every terminal branch and waiting state.
- State guards: invalid `(phase, stage)` (such as Processing with empty stage or Pending with publish) must leave phase/stage unchanged, never call `UpdateBuildStatus`, and return zero result + `controller.NewPermanentError`.
- Pure functions: test `MergeCondition` insertion/status transitions with supplied now; identical values with changed now still return `changed=false`; reason/message/observedGeneration-only changes return `changed=true` but preserve transition time. observedGeneration comes from metadata.generation. Cover buildType branches.
- Time: startTime, endTime, and new lastTransitionTime values come from FakeClock in UTC; every new timestamp in a round shares now. Business code/helpers never call `time.Now()`.
- Typed client and fake: NotFound, AlreadyExists, 409 Conflict, resourceVersion increments, `/status` spec preservation, and NotSent / Rejected / Unknown write classification.
- Outcome routing: for Create and UpdateBuildStatus, Rejected 408/429/5xx must not trigger a confirmation GET. Unknown connection breaks, timeouts, and response parse failures must enter the appropriate confirmation flow. NotSent never confirms; controllers must not override the client's Outcome using text or HTTP codes.
- NotSent causes: local input, object type, target path, and metadata validation return PermanentError; transient network errors/timeouts return the original error for backoff; canceled Manager context returns ctx.Err(). All return zero ReconcileResult without confirmation, business terminal state, or failure conditions.
- Unknown confirmation: lose the Pending → Prepared response, then GET Prepared; confirm original intent and end the round, without deriving Processing or ensuring later children. Cover normal progression, baseBuildRef including nil versus `{}`, timestamp serialization precision, and failure-terminal return values.
- Pre-write checks: simulate NotFound, changed UID, external Aborted, and deletion between entry GET and pre-write GET; no UpdateBuildStatus and zero result + `nil`. A same-UID nonterminal resourceVersion change returns `RequeueAfter: 1s` without the stale write, then recalculates next round. Unchanged UID/version permits writing while preserving unrelated fields. A race after pre-write GET must cause PUT Conflict and delayed reentry.
- Confirmation comparisons and failures: missing/mismatched target fields return `RequeueAfter: 1s` and force a fresh reconciliation. Changed resourceVersion, unrelated status, or condition ordering must not invalidate confirmation. NotFound, different UID, external Aborted, or deletion must not cause a write. Failed GET or canceled context must not replay PUT or launch background confirmation.
- Queue mapping under 5.6: absent/terminal/unchanged Builds and all waits (Snapshot Active, BuildInfo Completed, RpmRepo release) return zero + `nil`; 409 returns `ReconcileResult{RequeueAfter: 1s}` + `nil`; transient errors including child POST 404 return zero + original error; permanent errors return zero + PermanentError. Every non-nil error must accompany a zero result.
- Ensure idempotency: reuse GET hits and creation 409, and GET-confirm Unknown. Creation 404 returns zero + original WriteError with backoff, no Build.status write or confirmation GET, and a `reason=CreateRejected` log containing kind, `status=404`, `retryable=true`. Creation 400/401/403/422 returns PermanentError and logs `retryable=false`.
- Phase read scope: existing BuildInfo in Prepared/Processing/build must not cause Snapshot/RpmRepo GET. Do not read merge inputs while waiting for a release or on release failure.
- BuildResult: cover full reset, independent sibling specs, empty increments, skipped entries, removed repositories and discovery failures. Verify zero access for single and publication-disabled Builds.
- Distinguish unresolved and empty references, missing named results, valid empty maps, ownership mismatches and read errors. Verify terminal baseline rejection without children, exact-match reuse after 409, lost responses or restart, and no success on oversized writes.
- Abort after activation and after result creation. Verify Aborted is preserved and results stay hidden. Deletion waits for CleanupReady; test lost rollback responses, consecutive rollbacks, first-release withdrawal and newer activation.
- Snapshot readiness gate: non-single Pending does not GET/Create RpmRepo until Snapshot is Active. Single enters Prepared after Active. Prepared only ensures BuildInfo, without rechecking earlier children. An unavailable staging-repository version must not block normal phase progression.
- RpmRepo baseline seeding: for non-single with nonempty baseBuildRef.Name, read the historical same-name RpmRepo exactly once. CreateRpmRepo has no spec, copies both status.repository.repositoryUID and contentURL, and leaves release/conditions empty. With `{}`, perform no historical read and keep repository nil. Historical NotFound or missing repository/UID/URL still creates without either field, logs `BaseRepositoryUnavailable`, and neither terminates Build nor delays reentry. Network/timeout/408/429/5xx read failures are retryable, make zero CreateRpmRepo/UpdateBuildStatus calls, retain Pending, and log `BaseRepositoryReadFailed retryable=true`. 401/403/400/422 and response identity errors return PermanentError with no creation and `retryable=false`. Existing RpmRepo, including deleting objects, never causes baseline rereads or overwrite; reentry/restart after creation does not repeat them.
- RpmRepo target labels: CreateRpmRepo metadata.labels is **exactly** `{ebs.io/target-arch: <Build.spec.arch>}`, with or without inherited baseline. Non-single covers both; single creates no RpmRepo. Existing RpmRepo is reused **without adding or changing** labels.
- AlreadyExists precedence: a normal confirmation GET hit reuses and continues without overwriting spec, another POST, or generic Conflict reentry. A deleting hit waits; NotFound delays 1s; other read errors are classified.
- Permanent errors versus business failure: API 400/401/403/422, invalid input, and client errors only log/return PermanentError, with no status/failure condition. Contrast confirmed single aggregation failure (build/install not Succeeded), release Failed, and missing Processing dependencies: only these confirmed causes write Failed. Never replace a failed status write with a business PermanentError. Invalid static configuration fails initialization.
- Deleting children: observed deletionTimestamp prevents Create and Build.status writes and returns zero + nil. After disappearance, only Pending/Prepared creation responsibilities allow ensure; Processing logs missing dependency and writes Failed.
- Missing dependencies: BuildInfo NotFound in Processing/build or RpmRepo NotFound in Processing/publish logs ChildResourceMissing, calls no Create/GetProject, and does not restore earlier dependencies. One `/status` writes Failed, retained stage, endTime, and the corresponding False/ChildResourceMissing condition, preserving other conditions. Return business PermanentError only after success; cover Conflict, Unknown confirmation, and external Aborted. The same rule applies after restart; Failed stops further business reconciliation. Timeouts/permission errors do not trigger this failure branch.
- Single dependency boundaries: Pending waits for Snapshot Active, then Prepared creates BuildInfo. No phase queries historical Builds, fills baseBuildRef, or GETs/creates RpmRepo. BuildInfo uses the stable release endpoint and bootstrapRepos; repository access failures block only new dispatch, not result backfill or convergence of existing Jobs.
- Return after baseBuildRef write: when nil, this round performs exactly one `/status` write for baseBuildRef, no CreateSnapshot/CreateRpmRepo, and returns zero + `nil`. Next round continues ensure using the persisted reference.
- Incremental seeds: cover consecutive specified rounds, inherited failures, successful repairs, later regressions, multiple specs per repository, superseded repository-wide discovery failures and stopping at full/incremental or an empty reference. Union with direct-baseline source changes, including repaired packages changed again; exclude removed repositories. Cover cyclic chains, missing/unreadable historical Builds/BuildInfos, empty seed arrays, main PUT Conflict/Unknown, crash after PUT, and Pending reentry. Do not ensure RpmRepo, enter Prepared, or create BuildInfo before confirming this round's seeds; no recalculation after Prepared.
- Snapshot inputs: cover complete branch/tag/other refs/... Project.defaultRef values and exactly one GetProject. Non-single copies defaultRef and all N packageRepos from that response. Single copies only selected packages, preserving defaultRef. Mutating the constructed Snapshot must not affect Project. An existing Snapshot, including one without defaultRef, causes no GetProject/CreateSnapshot or spec overwrite.
- Multiple single packages: cover multiple names and duplicates; Snapshot includes only deduplicated matching repositories in Project order. Aggregate all target repositories' spec results after BuildInfo Completed under 5.4.
- Project read failures: NotFound causes no CreateSnapshot or Build.status write and returns zero + PermanentError; transient errors return zero + original error.
- BuildInfo inputs: cover every build type, empty bootstrap repositories, and Prepared creation reentry. Read Project and Config/build-target before creation, resolve image by distro/arch, deep-copy bootstrapRepos, and copy buildPayload unchanged, including empty payload. Later Project changes and mutations of the created object must not affect one another. Existing BuildInfo preserves inputs and causes no Project/Config reread; AlreadyExists reuses the server object and image. Missing/unreadable configuration or a missing image prevents creation, retains Prepared, and writes no failure terminal state; repair permits later progress. Failed Project read permits neither CreateBuildInfo nor status write. Creation uses current Project configuration.
- Deletion guard: deletionTimestamp routes to 5.7 without UpdateBuildStatus or child Create. Retain the finalizer until completion, then remove only this Controller's finalizer.
- PollingSource: nonterminal fieldSelector, Add/Update/Delete mapping, and backoff on List failure without replacing the previous snapshot.
- Conditions: only BuildSucceed and PublishSucceed, absent before a known result; none added during waits/retries; fixed message phrases.
- BuildInfo configuration failure: phase Failed always writes Build Failed/build and `BuildSucceed=False/BuildPayloadParseFailed`, irrespective of specResults, buildType, or publish. Never enter publish or write PublishSucceed. Cover status Conflict/Unknown and external Aborted races.

### 10.2 Integration tests

- Successful publication: meeting all success criteria in 5.5 causes one `/status` write with Build Success, stage publish, nonempty endTime, and `PublishSucceed=True/PublishSucceeded`.
- Failed publication: release Failed writes Failed/publish, nonempty endTime, and `PublishSucceed=False/PublishFailed` together, preserving BuildSucceed.
- Waiting: absent release or Pending/Creating writes no Build.status and returns zero + `nil`; after publication settles, the next round reaches the same terminal state.
- Skipped publication: non-single publish=false writes Success or Failed/build according to build result, with endTime and BuildSucceed; no PublishSucceed and no consumption/wait for release. Existing BuildInfo causes no RpmRepo GET.
- Single: no RpmRepo creation/read in any phase. Cover multiple specs per target repository, all Succeeded, partial BuildFailed/InstallFailed, empty map, and missing results. Under 5.4 write Success/build or Failed/build with endTime and BuildSucceed, but no PublishSucceed. Reentry after Success/build reads no children and writes no status. Map insertion order must not matter. Partial successes before Completed cannot finish the Build. Jointly verify with BuildInfo Controller that results contain only target repositories and are complete on Completed.
- API interactions: `/status` preserves spec; AlreadyExists and Conflict follow their rules; GetLastPublishedBuild uses the project-scoped List path.
- Crash recovery: crash between ensure operations, before `/status`, after an unknown status outcome, before/after reading the RpmRepo release result, and before a terminal write. Restart must converge to the same terminal state without duplicate children.
- Startup marker: exactly one reconciled-after-start log on the process's first successful reconciliation.
- Observability: Section 9.2 metrics are registered; Conflict/Unknown increment corresponding counters.

<a id="143-删除协议验收"></a>

### 10.3 Deletion protocol acceptance

Unit tests use a Fake with UID/resourceVersion validation, main-resource updates that preserve status, and pagination retaining all candidates. A stub that always returns an empty list or unconditionally succeeds at deletion cannot prove complete cleanup.

| Scenario | Acceptance requirement | Validation level |
| --- | --- | --- |
| Deletion entry validation | Single/batch DELETE and dry-run reject nonterminal; the latest Success/publish is allowed after dependency and concurrency checks | Apiserver unit tests |
| Deletable terminal Build; single without RpmRepo | Same queue enters deletion; preserve business state and other finalizers | Controller unit tests |
| BuildInfo exists with cleanup finalizer | Request its DELETE and wait; do not orchestrate Job deletion alongside BuildInfo Controller | Controller unit tests |
| BuildInfo missing | Continue Snapshot/RpmRepo; no cross-level Job/OldJob/BuildGraph access | Controller unit tests |
| Child disappears between GET and DELETE | BuildInfo/Snapshot/RpmRepo DELETE 404 means gone; continue subsequent cleanup in this round | Controller unit tests |
| Conditional child deletion | Shared Client sends the correct path and observed UID/resourceVersion | Client unit tests |
| BuildInfo gone but graph remains | Build does not clean across levels; operations staff verify owner and handle the remnant | Operational anomaly acceptance |
| Child deleting or blocked by another finalizer | Retain parent finalizer until actual disappearance; no AM call or child-finalizer removal | Controller unit tests |
| Job data cleanup fails; OldJob waits for source migration | Job Controller retries; Build remains deleting and resumes after recovery | Cross-controller integration tests |
| Retain migration already exists at Build deletion | Upgrade to delete; OldJob cleans after archive, without duplicate archive or wait cycle | etcd/ES integration tests |
| Job not archived and ES unavailable | Establish archive intent; retain source Job and parent finalizer until ES recovers | etcd/ES integration tests |
| Final Build version changes; DELETE/finalizer removal outcome unknown | Discard stale decisions, reread, and confirm under 5.7 | Controller unit tests |
| Snapshot/BuildInfo/RpmRepo/archive producers observe deletion | Stop new work; local draining completes only after all producers exit | Cross-controller unit tests and race detection |
| Ordinary CREATE persists after client cancellation | If visible before final scan, clean by ownership; persistence after the scan may leave remnants and is not guaranteed to block parent finalizer removal | Fault injection with pausable server persistence |
| Controller Manager restarts during cleanup | Rescan deletion markers, wait for persisted RpmRepo checkpoints, and discard old pagination/in-memory completion flags | Process-restart integration tests |
| ES acknowledges a write but an old PIT cannot see it | Open a new scan session and verify Search visibility; do not release early | Real ES integration tests |
| Publication scan under key A selects B as B starts deletion | Enqueue B and reread deletion state under B's own key; never substitute A's state | Concurrent fault injection |
| Repeated DELETE and last-finalizer removal | Only physical deletion releases occupancy; dry-run neither persists nor releases occupancy | Apiserver integration tests |

Unit tests cover direct-child deletion order, waits, and confirmation. The corresponding Controllers test Job batches and repository checkpoints. Real etcd/ES, network-delay, and process-crash scenarios still require the integration acceptance above; passing Fake tests is not a substitute. Section 5.7 defines the guarantee boundary for unknown writes.

## Appendix A: Typed client and Fake (implemented within Build Controller)

The framework does not add a full typed CRUD layer; the build controller package implements its own boundary.

### A.1 Interface definition

```go
package build

type Client interface {
    // Project-scoped reads.
    // GetProject supplies Snapshot inputs and BuildInfo image resolution, bootstrapRepos, and buildPayload.
    GetProject(ctx context.Context, project, fields string) (*v1.Project, error)
    // GetBuildTargetContent reads the image mapping needed to create BuildInfo.
    GetBuildTargetContent(ctx context.Context) (*v1.BuildTargetContent, error)
    GetBuild(ctx context.Context, project, name, fields string) (*v1.Build, error)
    // GetLastPublishedBuild returns the last successfully published Build.
    // See A.2 for project scope and filtering.
    GetLastPublishedBuild(ctx context.Context, project, arch string) (*v1.Build, error)
    // Incremental reads baseBuildRef children after Snapshot Active to calculate repository seeds.
    UpdateBuild(ctx context.Context, obj *v1.Build) (*v1.Build, error)
    GetSnapshot(ctx context.Context, project, name, fields string) (*v1.Snapshot, error)
    GetRpmRepo(ctx context.Context, project, name, fields string) (*v1.RpmRepo, error)
    GetBuildInfo(ctx context.Context, project, name, fields string) (*v1.BuildInfo, error)
    GetBuildResult(ctx context.Context, project, name string, metadataOnly bool) (*v1.BuildResult, error)

    // Child creation (create-only).
    CreateSnapshot(ctx context.Context, project string, obj *v1.Snapshot) (*v1.Snapshot, error)
    CreateRpmRepo(ctx context.Context, project string, obj *v1.RpmRepo) (*v1.RpmRepo, error)
    CreateBuildInfo(ctx context.Context, project string, obj *v1.BuildInfo) (*v1.BuildInfo, error)
    CreateBuildResult(ctx context.Context, project string, obj *v1.BuildResult) (*v1.BuildResult, error)

    DeleteSnapshot(ctx context.Context, obj *v1.Snapshot) error
    DeleteRpmRepo(ctx context.Context, obj *v1.RpmRepo) error
    DeleteBuildInfo(ctx context.Context, obj *v1.BuildInfo) error
    DeleteBuildResult(ctx context.Context, obj *v1.BuildResult) error

    // UpdateBuild also updates metadata.finalizers with optimistic locking, preserving spec/status; no DeleteCollection.
    // Build writes.
    // UpdateBuildStatus uses /status to write Build.status; apiserver preserves the previous Build.spec.
    UpdateBuildStatus(ctx context.Context, obj *v1.Build) (*v1.Build, error)
}
```

### A.2 Path conventions

Deletion reuses GetBuildInfo, GetSnapshot, GetRpmRepo and GetBuildResult, adding only conditional deletion methods for direct children. DELETE carries observed UID/resourceVersion. Build Controller exposes no Job, OldJob, or BuildGraph cleanup interfaces.

- Project: `GET /apis/ebs/v1/projects/{project}`. Project is cluster-scoped; the shared client's Get requires an empty namespace for projects.
- Last successfully published Build: `GET /apis/ebs/v1/projects/{project}/builds?labelSelector=ebs.io/target-arch={arch}&fieldSelector=status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null&limit=1`. Apiserver defaults to descending order; the path defines project scope.
  - `arch` comes from Build.spec.arch, and `{project}` from Build.metadata.namespace.
  - Use the shared client's project-scoped List; otherwise limit=1 could select another Project's latest Build and derive the wrong baseline.
- Single child: `GET /apis/ebs/v1/projects/{project}/{resource}/{name}`.
- Child creation: `POST /apis/ebs/v1/projects/{project}/{resource}`.
- Build status: `PUT /apis/ebs/v1/projects/{project}/builds/{name}/status`.
- Incremental seeds: `PUT /apis/ebs/v1/projects/{project}/builds/{name}` updates only Pending Build.spec.packages under resourceVersion optimistic locking; packages freeze after Prepared.

The HTTP adapter reuses the shared client's Get / ListProjectPageWithFields / Create / Update / UpdateStatus. Write requests use object metadata.resourceVersion for optimistic locking.

### A.3 Fake

The package-local Fake implements this client boundary, supporting identity/version conflicts, malformed success responses, persisted writes with lost responses, failed confirmation reads, and complete pagination. It is test-only, not another production interface layer. Resource-specific assertions and fault injection are listed in the test plan.

## Appendix B: Object examples and field sources

Snapshot, RpmRepo, and BuildInfo are associated with Build through the same `metadata.name`.

### B.1 Build

Initial object:

```yaml
apiVersion: ebs/v1
kind: Build
metadata:
  name: uuid
  namespace: ${project.metadata.name}
  labels:
    ebs.io/target-arch: aarch64
    ebs.io/build-type: full
spec:
  buildType: full
  publish: true
  arch: aarch64
status:
  phase: Pending
```

Build.spec.arch specifies the build architecture. Read the distribution from the owning Project's immutable spec.distro; do not store it in Build. Historical baselines, RpmRepo target labels, and publication scope use Project + Arch, without distro partitioning. Section 5 defines status writes for each phase and terminal outcome.

| Field | Source / writer | Notes |
| --- | --- | --- |
| `Build.metadata.name` / `Build.metadata.namespace` | User submission / API path | UUID; names are not reused |
| `Build.metadata.labels` | User or caller | Written at Build creation |
| `Build.spec.buildType` | User submission | Read-only to Controller. Allowed values: full / incremental / specified / single. Controller special-cases only single; all other values, including unrecognized ones, follow non-single handling |
| `Build.spec.packages` | User (single/specified) or Build Controller (incremental) | Empty for full. Incremental starts empty; after Snapshot Active, this Controller writes repository names or `repository/file.spec` keys as dependency-expansion seeds, not the final build set |
| `Build.spec.arch` | User submission | Immutable after creation |
| `Build.spec.publish` | User submission, defaulted by apiserver | Non-single only; defaults to true when omitted and is immutable after creation. See data-model BuildSpec for publication inputs |
| `Build.status.phase` / `Build.status.stage` | Build Controller | See Section 3 for transitions and 5.5 for publication confirmation |
| `Build.status.startTime` / `Build.status.endTime` / `Build.status.baseBuildRef` | Build Controller | startTime on entering Processing; endTime on terminal entry. baseBuildRef only during non-single Pending: nil means unresolved, `{}` means no previously published Build |
| `BuildSucceed` / `PublishSucceed` (`Build.status.conditions`) | Build Controller | See 6.1 for conditions and reasons |

### B.2 Snapshot

**Full-reference override:** when creating a single Build's Snapshot, copy Build's `ebs.io/git-ref` into the sole target repository's `Snapshot.spec.packageRepos[].ref` and clear that entry's commitID. See [data-model input boundaries](data-models.md#single-package-git-ref-override). Build retains the annotation; Snapshot stores only overridden repository inputs. Do not overwrite existing Snapshots. Snapshot Controller resolves the ordinary package-level reference and pins its commit; BuildInfo consumes only the resolved result.

When creating Snapshot, fill omitted repository URLs using `spec.packageURLTemplate` from the same Project GET, replacing `{name}` with the path-escaped package name. Keep explicit URLs unchanged. Do not write expanded URLs back to Project or update existing Snapshots when the template changes.

For single, extract and deduplicate repository names from Build.spec.packages, match Project.spec.packageRepos[].name, and copy only matching entries in their original Project order. Do not add other repositories or fabricate PackageRepo entries for missing names. DeepCopy each selected entry, including name, URL, ref, and commitID, then apply the override without modifying Project. Other build types copy the full repository list. Always copy Snapshot.spec.defaultRef from the same Project GET. Without an override, an empty package ref stays empty. Apply selection only during creation; do not refilter or overwrite an existing object.

Normal single inputs satisfy Section 8.3 validation. If Project changes after Build creation and a target disappears, copy only actual matches and leave missing-target handling to Snapshot Controller's overall condition rules; do not substitute all repositories.

Snapshot Controller resolves inputs according to PackageRepo commit-selection rules and writes status. Build Controller only waits for Active. Section 4 covers Project reads and errors.

```yaml
apiVersion: ebs/v1
kind: Snapshot
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
spec:
  defaultRef: refs/heads/master    # Copy spec.defaultRef from the same Project
  packageRepos:   # Single copies selected Build.spec.packages repositories; other types copy all
    - name: gcc
      url: https://example.com/src-openeuler/gcc.git
      ref: refs/heads/master
status:
  phase: Pending
```

| Field | Source / writer | Notes |
| --- | --- | --- |
| `Snapshot.metadata.name` / `namespace` | Build Controller | Same name as Build; namespace from Build |
| `Snapshot.spec.defaultRef` | Build Controller | Copied at creation from the same Project GET as packageRepos; never overwrite an existing Snapshot |
| `Snapshot.spec.packageRepos` | Build Controller | Single filters by Build.spec.packages at creation; other types copy all Project.spec.packageRepos; no overwrite |
| `Snapshot.status.packageRepoStatuses` | Snapshot Controller | Resolves each Snapshot.spec.packageRepos entry |
| `Snapshot.status.phase` | Snapshot Controller | Pending → Processing → Active |

### B.3 RpmRepo

RpmRepo Controller defines repository-version progression and release completion. RpmRepo has no object-level terminal state. Build Controller consumes only the fields below and writes initial status/target labels only at creation. `RpmRepoStatus` (repository / release / conditions) matches [data models](data-models.md).

Skeleton (non-single only; ensured in Pending after Snapshot Active):

```yaml
apiVersion: ebs/v1
kind: RpmRepo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
  labels:
    ebs.io/target-arch: ${build.spec.arch}
status:
  repository:
    repositoryUID: DB3A8CE2-00CD-4C89-9C20-ADA417C83155
    contentURL: https://artifact-manager/repositories/{project}/builds/{buildName}/DB3A8CE2-00CD-4C89-9C20-ADA417C83155
    # Copy status.repository.repositoryUID / contentURL from the last published Build's same-name RpmRepo;
    # omit both when no historical publication exists
  release: null             # Publication has not started at creation
  conditions: []
```

**Baseline initialization**

- Applies only when creating RpmRepo for non-single. Initial release is nil; with publish=false, RpmRepo Controller writes Skipped after staging-repository processing. See [single BuildInfo builds](controller-manager~buildinfo-controller.md#623-single-builds-single) for single's RPM repository sources.
- Read history once only after deterministic-name GET misses and creation is about to happen, freezing the baseline at creation. An empty Build.status.baseBuildRef.Name (`{}`, no prior published Build) causes no historical read or baseline write. Always reuse an existing RpmRepo, including a deleting one, without rereading or replacing its baseline now or in later rounds.
- Copy the historical Build's same-name RpmRepo status.repository.repositoryUID and contentURL: the staging repository's immutable version identity/address, such as `https://artifact-manager/repositories/{project}/builds/{buildName}/{repositoryUID}`. These are not status.release fields. Inherit only when both are nonempty. Initially this round's current staging version is the inherited version; no new version has yet been produced for this round.
- Degrade only when absence of a usable baseline is certain: historical NotFound, missing status.repository, empty repositoryUID, or empty contentURL. Create without both fields to avoid mismatched UID/URL; log `controller=build key=<ns/name> kind=RpmRepo name=<name> reason=BaseRepositoryUnavailable base_build=<name> error=<error>`. Continue normally without terminating Build or requeueing.
- Never degrade on historical read failure. Network errors, timeouts, and 408/429/5xx prevent RpmRepo creation and Build.status writes this round; return classifyReadError's result for framework backoff, with periodic 10s polling to recheck and successful creation/progression after recovery. Log `controller=build key=<ns/name> kind=RpmRepo name=<name> reason=BaseRepositoryReadFailed base_build=<name> retryable=<bool> error=<error>`. Return PermanentError for 401/403/400/422 or response identity contract errors, logging retryable=false. Canceled Manager context returns ctx.Err(), also without creation/status writes.
- Send repositoryUID/contentURL as a pair. Do not initialize release, transition, sourceJobNames, or conditions; without a usable baseline keep repository nil. Never fill or overwrite initial status on existing objects.
- Include `ebs.io/target-arch: <Build.spec.arch>` at creation so RpmRepo can be queried/grouped by target. Include it once in the create request; never add/change metadata on an existing same-name RpmRepo.

Field sources:

| Field | Source / writer | Notes |
| --- | --- | --- |
| `RpmRepo.metadata.name` / `namespace` | Build Controller | Same name as Build; namespace from Build |
| `RpmRepo.metadata.labels` | Build Controller at creation | ebs.io/target-arch from Build.spec.arch, written only once; no addition/overwrite on existing objects |
| `RpmRepo.status.repository.repositoryUID` | Build Controller at creation | Seed the historical staging repository's immutable version UID as this round's current version; never overwrite an existing object. RpmRepo Controller advances it afterward |
| `RpmRepo.status.repository.contentURL` | Build Controller at creation | Seed the matching historical immutable URL together with UID; no overwrite. RpmRepo Controller advances it afterward |
| `RpmRepo.status.release.phase` | RpmRepo Controller | With publish=false, write Skipped after staging processing; otherwise Build consumes Ready / Failed |

Single creates no RpmRepo. It waits for BuildInfo Completed, aggregates under 5.4, and finishes without entering publication.

### B.4 BuildInfo

At BuildInfo creation, Build Controller resolves/persists spec.image under 5.3, reads the owning Project, deep-copies Project.spec.bootstrapRepos to BuildInfo.spec.bootstrapRepos, and copies Project.spec.buildPayload. It does not write status.specResults; the independent BuildInfo Controller fills results and advances status. Read Project only when BuildInfo is NotFound in Prepared and creation is imminent. Existing BuildInfo causes no Project reread or input overwrite, including existing empty values; later Project changes do not affect it. Leave bootstrapRepos/buildPayload empty when Project omits them. Project NotFound returns PermanentError; classify other read failures under 5.6, without creation or Build.status writes.

Single BuildInfo includes only selected specs' parsed results and preparation failures, not specs from other/dependency repositories. Build.spec.packages may name several target repositories, each containing multiple specs; never assume one specResults entry. BuildInfo Controller guarantees complete results for all target specs on Completed, rather than declaring completion after recording only successful specs. Build Controller then aggregates under 5.4.

**Single execution contract:** Pending prepares sources under B.2 and enters Prepared, which creates BuildInfo. BuildInfo dispatches Jobs using the stable release endpoint and persisted bootstrapRepos; before any publication, it uses only bootstrapRepos. See [single BuildInfo builds](controller-manager~buildinfo-controller.md#623-single-builds-single) for confirmation/error handling. Single queries neither current nor historical RpmRepo and does not depend on staging materialization or formal publication. Runner / Artifact Manager still upload and retain artifacts.

Only non-single uses the historical staging baseline, frozen once by Build Controller when creating RpmRepo under B.3. Single does not depend on it.

Section 3 defines progression; Section 5.1's entry guard handles invalid phase/stage combinations.

```yaml
apiVersion: ebs/v1
kind: BuildInfo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
spec:
  buildPayload: ${project.spec.buildPayload}
  bootstrapRepos:
    - name: everything
      url: https://example.com/repo/everything
status:
  phase: Pending
```

| Field | Source / writer | Notes |
| --- | --- | --- |
| `BuildInfo.metadata.name` / `namespace` | Build Controller | Same name as Build; namespace from Build |
| `BuildInfo.spec.buildPayload` | Build Controller | Copy Project.spec.buildPayload unchanged at creation; no overwrite or tracking later Project changes |
| `BuildInfo.spec.bootstrapRepos` | Build Controller | Deep-copy Project.spec.bootstrapRepos at creation; never overwrite existing objects |
| `BuildInfo.status.phase` / `BuildInfo.status.specResults` / `BuildInfo.status.conditions` | BuildInfo Controller | Pending → Processing → Completed, with per-package result updates |
