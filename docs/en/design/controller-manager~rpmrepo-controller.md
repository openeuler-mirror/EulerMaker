# RpmRepo Controller Design

[中文](../../zh/design/controller-manager~rpmrepo-controller.md) | English

## 1. Role, goals, and non-goals

RpmRepo Controller materializes build artifacts into RPM repositories and drives formal repository publication within controller-manager. It consumes BuildInfo, Job, and Build information, maintains RpmRepo.status, supports repeat reconciliation and restart recovery, and exposes structured logs and metrics.

Business writes are limited to RpmRepo.status. During deletion, main-resource PUT removes its own finalizer. Build Controller advances Build state from publication results. All materialization/publication operations use ArtifactManagerClient HTTP APIs.

The controller does not manipulate repository files, inspect or validate RPMs during batch selection, or handle single builds. It freezes inputs and calls Artifact Manager, which owns materialization, activation, and directory cleanup.

## 2. Dependencies and component boundaries

Implementation within the existing controller-manager framework:

```text
backend/controller-manager/pkg/controllers/rpmrepo/
  controller.go            # Definition/initializer: injection, handlers, BaseController
  reconciler.go            # Sync: key dispatch, object checks, batches, recovery, publication
  batch.go                 # Candidate filtering, stable ordering, limits, repositoryUID
  transition.go            # Checkpoint creation, recovery, promotion, failure
  cleanup.go               # Drain operations, delete repositories, finalize
  publish.go               # Publication submission, polling, completion
  publishpolicy.go         # PublishPolicy, inputs/decisions, DefaultPublishPolicy
  artifactclient.go        # ArtifactManagerClient interface and HTTP implementation
  artifactclient_fake_test.go   # In-memory ArtifactManagerClient Fake
  client.go                # Typed Client and shared-client adapter
  fake_test.go                  # In-memory Client Fake
  conditions.go            # MergeCondition; common ebs/v1 Type/Reason constants
  metrics.go               # rpmrepo_controller_* registration
```

Controller holds BaseController, Client, ArtifactManagerClient, PublishPolicy, clock.Clock, and configuration. Inject k8s.io/utils/clock: production uses clock.RealClock{}, tests use k8s.io/utils/clock/testing.FakeClock. Business code must not call time.Now()/time.Since() directly.

`const Name = "rpmrepo"`. The initializer constructs clients and DefaultPublishPolicy, registers PollingSource handlers for nonterminal RpmRepo and deleting BuildInfo/RpmRepo, and shares one BaseController queue. There is no Job Watch. All apiserver access goes through Client; all publication access goes through ArtifactManagerClient. Unit tests inject package-local Fakes.

### 2.1 Assembly and configuration

Use only `{project}/{buildName}`, corresponding to RpmRepo.namespace/name. One object's process repository and release advance under that key. The stated deployment constraint permits at most one pending RpmRepo per project/architecture; release candidate selection still filters and revalidates ebs.io/target-arch.

| Flag | Default | Validation |
| --- | --- | --- |
| --rpmrepo-max-jobs-per-batch | 100 | >0 |
| --rpmrepo-materialize-retry-limit | 3 | >0; retries exclude the initial submission, see 6.1 |

- Each round selects the Artifact Manager instance from Project's ebs.io/artifacts annotation, defaulting to default. An existing instance-qualified process-repository contentURL pins its instance; legacy unqualified addresses use default. Resolve artifactManagers[instance].internalURL from that round's Config/services snapshot. See [service configuration](data-models~config.md#45-controller-manager-consumption-and-updates). BuildInfo metadata downloads also resolve logical URLs through this Config. --artifact-manager-timeout defaults to 30s and must be positive. Job URLs remain artifact://{instance}/... and Runner resolves an accessible endpoint. Do not change Project's instance annotation before the first materialization produces contentURL.
- Convert relative content paths to artifact://{instance}/repositories/..., including default. Existing artifact:///repositories/... resolves as default. Preserve an inherited baseline's original address/instance instead of rewriting it from current Project configuration.
- Framework worker/polling settings follow [Controller Manager](controller-manager.md); --controllers enables/disables this controller.
- Materialization backoff uses --controller-slow-retry-initial-delay (30s), --controller-slow-retry-max-delay (15m), and --controller-slow-retry-jitter (0.2); see 6.1. Read these from framework init.Config, pass them to controller.WithSlowRetry(...), and reuse them for materialization calculations without duplicating them in controller-specific Config.
- Validate all static options in options.Parse; invalid options fail startup rather than individual reconciliations. Failure to construct ArtifactManagerClient from an instance address returns a configuration error for that round; never fall back to another instance.

### 2.2 Component dependencies and framework integration

```text
Event sources                 RpmRepo Controller                    Data plane / dependencies
PollingSources --key------->  reconcile through typed Client ---->  GET, main-resource/status PUT
                                      |
                                      +-- materialize/query/publish --> Artifact Manager
  /internal/v1/projects/{project}/builds/{buildName}/repositories
  /internal/v1/projects/{project}/builds/{buildName}/releases
  /artifacts/v1/.../manifest
```

Use PollingSourceFactory.ForResource(gvr, period, options) under 2.3 and shared-client GetWithFields/ListProjectPageWithFields for read-only projections and Get/UpdateStatus/Update for individual RpmRepo objects. Do not modify shared clients/framework for Artifact Manager Retry-After: this controller converts applicable 429/503 to ReconcileResult{RequeueAfter} (section 5). The initializer map in cmd/controller-manager/main.go already registers rpmrepo.

### 2.3 Source assembly semantics

Business/deletion sources share a queue and --poll-period (default 10s). Completed Jobs are discovered at subsequent polls; actual latency also includes queueing, requests, and retries.

- Register RpmReposGVR, built into source, with `FieldSelector: "status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped"`. Add/Update enqueue namespace/name; Delete only logs.
- This source uses only fieldSelector, not labelSelector. Process repositories have no phase. Supported RpmRepo field selectors are metadata.name, metadata.namespace, metadata.deletionTimestamp, and status.release.phase; label filtering is separate (5.3). Missing/null release is unequal to each terminal phase and remains selected. Build Controller writes target-arch at creation, and apiserver requires it.
- In-flight/failed-process objects may enqueue every round, but retries never write status: attempt lives in Artifact Manager. Unchanged waiting state also produces no writes. Ready/Failed/Skipped releases leave the polling set. Events trigger recomputation; reconciliation uses a fresh GET.
- Deletion sources separately poll BuildInfo and RpmRepo under section 7, projecting metadata and enqueueing the same name without business-terminal filtering. Build deletion marks BuildInfo first, or directly marks RpmRepo if BuildInfo is absent. Reconciliation still reads parent Build state.
- No Job Watch or buildType branching. single creates no RpmRepo; BuildInfo selects its stable source directly. Non-single publish=false continues materialization and writes Skipped only after processing finishes.
- Publication advances within the object's reconciliation and resumes through the same polling key, without a separate release source.
- Manager waits for every Source.HasSynced before workers. Initial business/deletion Lists rebuild pending keys after restart. Jobs are queried per object through filtered ListJobs rather than a global startup List.

### 2.4 Upstream contracts

1. Build Controller creates same-name/same-project RpmRepo only for non-single Builds, initializes inherited repositoryUID/contentURL, and writes target-arch from Build.spec.arch.
2. BuildInfo Controller writes Job build-name/spec-name/target-arch labels. Completed means no further Job creation and every Job terminal. Failed means configuration validation stopped dispatch immediately; existing Jobs or late creation results may remain. Only Completed permits first-publication revalidation and no-artifacts decisions. Failed closes publication as failure; Pending/Processing still permits materializing successful Jobs.
3. Runner writes Succeeded only after sealing a required Manifest. Jobs needing no archival may have no Manifest. Successful sealing happens once and freezes contents, including optional RPM signing; no extra signing call/poll is needed here. See [Manifest completion](artifact-manager.md#52-submit-and-complete-a-job-manifest).
4. Artifact Manager provides idempotent submission, automatic activation, checkpoint recovery, and authoritative process-repository attempt counts (6.1).

## 3. State machine

```mermaid
flowchart TD
    A[Read object and parents; handle deletion and abort first] --> B{Checkpoint exists?}
    B -->|yes| C[Query and recover original operation]
    B -->|no| D[Select unconsumed successful Jobs]
    D --> E[CAS frozen batch checkpoint]
    E --> F[Request materialization]
    C --> G[Confirm result]
    F --> G
    G --> H[Atomically promote version and consumption ledger]
    H --> D
    D -->|Build completed and inputs converged| I[Check policy and current-build outputs]
    I --> J[Persist release checkpoint and submit]
    J --> K[Confirm activation and write terminal release state]
```

| State | Meaning |
| --- | --- |
| repository.transition | Frozen batch inputs, baseline, and target version for replay/recovery |
| repository.repositoryUID / contentURL | Confirmed readable process-repository version |
| repository.sourceJobNames | Jobs successfully incorporated by this object |
| repository.skippedJobNames | Identified unusable Job inputs, excluded from reselection |
| release.transition | Frozen release input and exclusions |
| release.phase | Publication progress or Ready/Failed/Skipped terminal outcome |
| CleanupReady | Producers stopped and registered operations drained; Job inputs may be cleaned, but the process repository need not be deleted |

repositoryUID identifies a repository version, not RpmRepo.metadata.uid. Object UID/resourceVersion prevent replacement and concurrent overwrite; repositoryUID stabilizes materialization replay.

### 3.1 Publication state machine (release.phase)

For publish=false, write Skipped after process-repository work finishes. Preserve any current-build process version without publishing. Like Ready/Failed, Skipped is terminal and must not become Failed on a later Build abort. Its usable URL remains repository.contentURL; do not fill release.contentURL or write publication success/failure conditions/counters. Skipped does not itself mean Build completion. single is outside this state machine.

Missing release means publication has not begun. A nonempty release.transition identifies in-flight/recoverable work; phase supplies candidate filtering and the external outcome.

| Phase | Meaning | Next state |
| --- | --- | --- |
| Pending | Checkpoint persisted; submission absent or unconfirmed | Creating / Ready / Failed |
| Creating | SubmitRelease accepted and processing | Ready / Failed |
| Ready | Activated; stable release.contentURL is readable | Terminal; no resubmission |
| Skipped | publish=false after process work completes | Terminal |
| Failed | Permanent release/materialization failure, Build abort, or BuildInfo configuration failure; the latter two use BuildAborted/BuildInfoFailed | Terminal; corrected content requires a new Build |

Success clears release.transition; failure/abort retains it. Business terminal states stop ordinary publication but still drain during parent deletion (section 7). Gates, policy, scans, and ordinary recovery follow 5.3.

### 3.2 Conditions and time

Condition types distinguish process materialization from formal publication, following the [RpmRepoStatus model](data-models.md#rpmrepostatus).

| Type | Meaning | True | False |
| --- | --- | --- | --- |
| CleanupReady | Irreversible confirmation that producers stopped and registered external work ended | Both transitions drained; OperationsDrained | Never write False/Unknown placeholders; absent until confirmed |
| PackageConflict | A promoted batch in this Build skipped an RPM due to a filename or NEVRA conflict | First PackageConflict warning from a current batch Job, with reason PackageConflict | Never written as False. Later batches retain the warning |
| RepositoryReady | Result of the most recent batch, not a statement about inherited baseline availability | Successful version promotion | Failed batch closure, RepositoryCreationFailed; absent before any batch result |
| PublishSucceed | Formal-publication outcome | Ready | Permanent release failure; materialization failure/exhaustion; no publishable output; restored failure after external release clearing; BuildAborted; BuildInfoFailed |

```go
func MergeCondition(conditions []metav1.Condition, condType string, status metav1.ConditionStatus, reason, message string, observedGeneration int64, now time.Time) ([]metav1.Condition, bool)
```

Pass the single clock.Now() value captured for Sync. The helper reads no clock. Initial insertion or status change sets lastTransitionTime to metav1.NewTime(now.UTC()); changing only reason/message/observedGeneration preserves that time. Use RpmRepo.metadata.generation, sort by type, and return changed=false when all fields match, even if now differs. Skip unchanged status writes.

Reuse api/ebs/v1/status.go RpmRepoCondition*/RpmRepoReason* and metav1.ConditionTrue/ConditionFalse constants. Valid combinations follow the model. Success reasons are RepositoryCreated and ReleaseActivated. Failure details stay in logs. The PackageConflict condition summarizes file conflicts. repository.updatedAt/release.updatedAt change only with effective writes to their respective state.

Abort stops controller progression, not already-accepted Artifact Manager work or completed activation. Build keeps Aborted; RpmRepo records Failed/BuildAborted, without a publication-failure counter increment.

## 4. Input selection and batches

**Eligibility.** List project Jobs with both `labelSelector=ebs.io/build-name=<RpmRepo name>` and `fieldSelector=status.phase=Succeeded`. The project path and build-name selector establish ownership. Jobs with a missing or different build-name are not visible to this key.

A candidate must:

1. Still pass the controller's defensive `status.phase=Succeeded` check.
2. Carry spec-name that reversibly decodes to a nonempty original SPEC name, and target-arch equal to Build.spec.arch. Job labels are not server-validated; this defensive check prevents cross-target input. Missing/invalid labels log InputLabelMismatch, exclude the Job without enqueueing it, and do not block publication.
3. Be absent from repository.sourceJobNames and current transition.inputs.
4. Be absent from repository.skippedJobNames. Neither selection nor release revalidation reads Manifests. Artifact Manager validates sealed manifests/artifacts/RPMs during materialization. A failure identifying a Job in this batch can persistently skip it and rebatch; unlocalized failures close the batch. Skipped names are not consumed names.

**Batch formation.** Persisted Job terminal state controls eligibility. Aborted is excluded even with a Completed Manifest; continue other Jobs without producing BuildAborted. If Succeeded won the race, /abort does not reverse it. Immutable terminal status means ordinary abort cannot mutate a frozen successful input, so there is no new rollback path. Publication still requires BuildInfo Completed and policy approval.

After all pages succeed, filter the Jobs and stable-sort only eligible references once by creationTimestamp, name, and UID ascending. Select at most `--rpmrepo-max-jobs-per-batch` distinct spec names. Duplicates remain for later batches without consuming capacity. Do not wait for a time window or BuildInfo Completed. Rechecks after promotion and before publication still read all pages afresh, but stop local filtering at the first eligible Job without sorting.

**Baseline and idempotency.** Use repository.repositoryUID as baseRepositoryUID when nonempty. Initially Build Controller supplies the last published Build's version via GetLastPublishedBuild(project, arch); later it is this object's promoted version. Empty means materialize from scratch. A nonempty base must be Ready and different from the new UID; Artifact Manager validates it. 422 BaseRepositoryNotReady, including project/architecture mismatch, is nonretryable and logs RepositoryCreationFailed.

repositoryUID is the idempotency key and must use Artifact Manager's calculation. repositoryName must equal buildName, otherwise 422 InvalidRepositoryRequest. project/buildName come from namespace/name; targetArch from Build.spec.arch; baseline from the frozen batch. Keep transition.inputs in selection order. Sort manifest references by jobName once for both UID calculation and submission. On replay, rebuild the sorted request from frozen inputs and retain the checkpoint UID. Artifact Manager validates identifiers and duplicate names (422 InvalidManifestReference). Same inputs/base replay the same version; changed base or membership produces another immutable version.

Recovery needs no surviving Job API object: manifests are referenced by jobName at Artifact Manager. If history GC removed a Job, replay the checkpoint. Expired input identified by a current-batch jobName is skipped and rebatched.

## 5. Reconcile flow

**Atomic status writes.** Construct the complete target status and issue one UpdateRpmRepoStatus combining repository, release, and condition changes. Rejected/409 ends the round with RequeueAfter: 1s and nil. Recompute from fresh object/dependencies next round; never continue submission, retry the step in-place, or refresh only resourceVersion on an old target.

**Status write classification** applies only to UpdateRpmRepoStatus. Respect shared-client WriteError.Outcome, not error text or timeout heuristics. Artifact Manager errors use 6.1; its 409 is not apiserver CAS Conflict. The adapter maps invalid successful responses (A.2) to Unknown.

| Outcome | Handling |
| --- | --- |
| NotSent: local input/type/path/metadata validation | Zero Result + controller.NewPermanentError(err) |
| NotSent: transient network/timeout | Zero Result + original error; framework backoff |
| Rejected/409 | End round; RequeueAfter: 1s + nil |
| Rejected/404 | Original object absent; zero + nil; no replacement creation |
| Rejected/408,429,5xx | Zero + original WriteError, preserving Retry-After for framework handling |
| Other Rejected, including 400/401/403/422 | Zero + PermanentError |
| Unknown | Confirm complete intent below; never replay old PUT |

Canceled Manager context returns ctx.Err() and starts no background confirmation. NotSent/Rejected do not confirm as Unknown or write extra business failure. Any unconfirmed write stops the current chain: no external operation before a confirmed checkpoint, no further advancement after an unconfirmed phase update.

For Unknown, GET the current object. Success requires the original UID and every intended changed field, including versions, full checkpoints, phases, conditions, and times. Unmodified fields need not retain old values.

| Write | Required business-field match, in addition to changed time fields |
| --- | --- |
| Batch checkpoint | Complete repository.transition: repositoryUID/baseRepositoryUID/inputs |
| Materialization success | repositoryUID/contentURL/sourceJobNames, nil transition, RepositoryReady and any existing or new PackageConflict condition including its message |
| Materialization failure | Complete retained transition, RepositoryReady, and all release-failure target fields |
| Release checkpoint | Pending and complete sourceRepositoryUID/excludeSpecs transition |
| Release completion | Changed release fields including phase/version/address/cleared transition, plus PublishSucceed |

When matched, continue only with the GET object and rechecked preconditions. Same UID but incomplete intent discards the decision and requeues after 1s, even if resourceVersion did not change. NotFound/replacement UID ends the old round successfully. GET failure follows read classification; a newly terminal/deleting object ends the old round without restoring the old target. These rules also cover phase advancement, clearing release, and abort closure. Replaying Artifact Manager from a persisted checkpoint is distinct from replaying stale status decisions and still requires current identity/state checks.

**Dependency reads.** Build supplies architecture; BuildInfo supplies gates/policy input. Project selects the artifact instance; its read failure ends the round without fallback, while PublishPolicyInput.Project remains just a name.

- Network/timeout/408/429/5xx: zero + original error. If apierrors.SuggestsClientDelay is positive for 429/503, convert to RequeueAfter + nil without status changes or additional backoff. This is defensive; apiserver currently provides no such hint.
- 400/401/403/422 or identity-contract violation: zero + PermanentError. Cancellation returns ctx.Err(). Neither branch writes status/conditions nor calls Artifact Manager. Permanent dependency errors are visible only through framework result=permanent-error logs, without a new reason/counter. Polling retains the object and resumes after permission/configuration repair.
- Build NotFound: if RpmRepo is also absent, the key converges. An existing orphan warns/counts BuildMissing and follows the cleanup handling in 5.2/7. Release candidate Build absence logs ReleaseGroupBuildMissing and skips without another count. Target mismatch logs RpmRepoLabelMismatch.
- BuildInfo NotFound means not ready: no progression/error counter, log BuildInfoNotReady. Candidate scanning distinguishes skipping from blocking under 5.3.
- Project as the policy's string input has no separate object-read/NotFound semantics; instance selection still requires its actual read.

### 5.1 Main flow

Validate the sole project/buildName key; invalid format is PermanentError. Read same-name RpmRepo/Build. Before publication, advance the process repository under 5.2; when release exists or its gates pass, use 5.3.

### 5.2 Process-repository flow (project/buildName)

**Entry ordering:**

1. GET RpmRepo. Non-404 failure follows read classification. If absent, GET only Build: absent/deleting Build ends the key; readable Build means retryable missing prerequisite. Other Build errors retain their classification. Never recreate RpmRepo or write abort state, even if Build is Aborted.
2. Deleting RpmRepo enters section 7 before CleanupReady/business-terminal exits. A nondeleting CleanupReady=True object stops.
3. GET Build. Missing parent logs/counts BuildMissing and drains under section 7; deleting Build drains existing checkpoints before abort/failure/normal work. Other read errors end the round.
4. Read BuildInfo; if deleting, drain under section 7. Apply dependency errors as above. After parent-cleanup checks, terminal releases stop business work.
5. Build Aborted: one CAS writes release.phase=Failed, release.updatedAt, and PublishSucceed=False/BuildAborted while retaining release.transition and all repository fields. Log BuildAborted; no Artifact Manager call, additional enqueue, or publication-failure count. Confirmed write returns zero + nil. This precedes ordinary checkpoint recovery.
6. BuildInfo missing waits/logs BuildInfoNotReady. Failed precedes batching/recovery/policy: one CAS writes Failed, updatedAt, and PublishSucceed=False/BuildInfoFailed, retaining both release checkpoint and all repository state. No Artifact Manager/policy/submission or failure metric. Already-accepted remote work cannot be canceled/rolled back, but late results cannot restart business progression. Pending/Processing permits materialization; only Completed permits new publication/no-output decisions.
7. Nonempty status.release enters 5.3, which rechecks BuildInfo after its fresh RpmRepo GET. Otherwise advance below. Ordinary dependency waiting does not write status or call Artifact Manager.

**Process advancement (no process phase):**

1. If transition exists and RepositoryReady is not False/RepositoryCreationFailed, recover it at step 3. If that failure condition exists but release was externally cleared, restore only the release failure in one CAS: Failed, nil release.transition, updatedAt, PublishSucceed=False/RepositoryCreationFailed. Leave repository unchanged, call no Artifact Manager, do not recount repository failure, log the anomaly, and end. Without a transition, continue.
2. Select a batch under section 4. CAS the full repository.transition and repository.updatedAt before SubmitRepository. Conflict ends the round with 1s delay and no submission. Do not persist retry counts. With no candidate, go to step 5.
3. Route SubmitRepository or GetRepository(project, buildName, frozen repositoryUID), never reselecting inputs/base/version:

| Response | Action |
| --- | --- |
| 202 or 200 Creating | Keep checkpoint, wait pollAfterSeconds via RequeueAfter, no status write. 202 covers first attempt=1, unchanged already-queued/running requests, and atomic retryable-Failed→Creating with incremented attempt |
| 404 | Replay exactly the checkpoint request, then classify the response. This recovers persisted-checkpoint/before-acceptance crashes. A newly recreated record starts attempt=1 |
| 200 Ready | Promote at step 4. Artifact Manager skips conflicting RPMs individually. A successful batch still includes those Jobs in `sourceJobNames`. Record current-batch `PackageConflict` warnings during promotion and leave `skippedJobNames` unchanged |
| 200 Failed, retryable=true | Retry only below limit+1 and after the updatedAt-anchored backoff; otherwise wait or close failure |
| 429/503, network/timeout/unparseable response without a recorded new execution | Preserve checkpoint; wait Retry-After/backoff and recover the same request. No new accepted attempt means no budget consumption or status write |
| Nonretryable input failure with a valid current-batch failure.jobName | For ManifestNotReady, ManifestInvalid, ManifestContainsNoPackages, MaterializationInputExpired, PackageMetadataInvalid, or PackageArchitectureMismatch: CAS sorted/deduplicated skippedJobNames, clear transition, update repository.updatedAt, and Requeue=true. Preserve current version, conditions, and release. Unknown requires every intended field. Rebatch next round |
| Other nonretryable failure, 409 RepositoryIdentityConflict/RepositoryDeleting, or 422 BaseRepositoryNotReady/InvalidRepositoryRequest/RepositoryUIDMismatch/InvalidManifestReference | Close failure; an input error lacking a valid current-batch name also takes this branch |
| 200 Deleting | Close failure immediately rather than waiting for deletion; log RepositoryCreationFailed |

4. **Completion/retry:**
   - Success atomically unions sorted/deduplicated batch names into sourceJobNames, writes the logical artifact://{instance}/ contentURL and checkpoint repositoryUID, clears transition, updates repository.updatedAt, and merges RepositoryReady=True/RepositoryCreated. Requeue if eligible Jobs remain; otherwise proceed to step 5.
   - Retry never writes status. Each actual replay after retryable failure increments rpmrepo_controller_materialize_retries_total. For recorded failure, require attempt < limit+1 and elapsed backoff; unrecorded transport/queue errors do not consume budget. Before the window expires, return remaining RequeueAfter without submission, write, or metric increment.
   - Merge `PackageConflict=True` in the same CAS as promotion. Append one `jobName: message` line per distinct conflict in batch order. Limit the summary to 4 KiB and mark truncation with `…`. Preserve the condition on clean batches and continue materialization and release.

   - Failure atomically preserves the entire repository.transition and old readable version, updates repository.updatedAt, merges RepositoryReady=False/RepositoryCreationFailed, and writes release Failed/nil transition/updatedAt plus PublishSucceed=False with the same reason. Increment repository_failed_total once; never submit a release. Confirmed terminal persistence returns zero + nil.
5. **Publication trigger:** only after BuildInfo Completed, an empty complete candidate scan, and nil repository.transition. publish=false writes Skipped/updatedAt, retaining repository state and omitting publication conditions/counters even when sourceJobNames is empty. Otherwise nonempty sourceJobNames enters 5.3 in the same round. Empty sourceJobNames atomically writes Failed/nil release.transition/updatedAt and PublishSucceed=False/NoPublishableArtifacts, increments release_failed_total once, and leaves repository untouched without any Artifact Manager call. Unmet gates wait without writes.

Pending/Processing at step 5 delays only publication/no-output classification; it does not undo materialization already completed that round. Failed is handled at entry. With no next batch, wait for polling. Normal waiting and confirmed closure return zero + nil, subject to explicit delayed-requeue rules below.

### 5.3 Publication flow (same project/buildName key)

Project-scoped ListRpmRepos combines both selectors with the namespace implied by the path:

- `fieldSelector=status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped`. This field supports Equals/NotEquals, not NotIn. Missing/null release remains selected.
- `labelSelector=ebs.io/target-arch=<arch>`, using same-name Build.spec.arch; Build Controller writes the required label at creation.

The returned set is unordered. Prefer objects with nonempty release.transition regardless of the ordinary candidate predicate, so damaged version pointers/ledgers cannot suppress recovery. Without in-flight work, candidates require nil repository.transition, nonempty repository.sourceJobNames, and nonterminal release phase.

**Selection:** prioritize by creationTimestamp then name ascending. Find the earliest in-flight release in one pass. Only when none exists, sort the eligible candidates. Advance at most one object's publication per round, but inspect/skip multiple not-yet-started candidates. A skip means continue scanning, not return Sync. In-flight objects instead block new same-target publication when dependencies are missing or targets mismatch: retain the checkpoint, warn, and await recovery/intervention.

- Pick the earliest in-flight object first. If deleting, enqueue its actual key for section 7 and start no new publication. Multiple in-flight objects log MultipleReleaseInFlight; others wait for the selected object to finish.
- Otherwise inspect candidates in order, skipping deleting objects. BuildInfo NotFound/Pending/Processing logs BuildInfoNotReady and skips; Failed follows failure closure. Temporary read errors return retryable errors, valid Retry-After delays, permission/input/identity errors return PermanentError, and cancellation returns ctx.Err(). Error branches neither write status nor call Artifact Manager/policy and must not masquerade as ordinary not-readiness. Apply the same classification during final revalidation.
- No candidates/all skipped returns zero + nil without persistent skip markers. Later candidates may overtake temporarily unavailable older candidates. Recovered older candidates remain eligible; there is no stale-candidate eviction policy or strict creation-order guarantee.

**Selected-object preconditions, before either checkpoint branch:**

1. GET the latest selected RpmRepo first. NotFound, replacement UID, deletion, or terminal release ends that object without writes/Artifact Manager calls. Continue scanning for a checkpoint-free candidate; stop the round for in-flight work. Other errors follow read classification. Subsequent writes use this fresh object.
2. Read its same-name Build, which supplies both policy input and target architecture. Missing Build warns/skips; deleting Build drains under section 7 and ends the round. If Build.spec.arch differs from the RpmRepo target label, log RpmRepoLabelMismatch without counting or calling Artifact Manager. Skip a fresh candidate, but stop/block on in-flight work. Other reads follow common classification. Architecture and managed label are immutable after creation; Pending incremental package freezing does not change this validation.
3. Build Aborted closes Failed/BuildAborted in one CAS before checkpoint recovery, retaining release.transition and all repository fields. Update release.updatedAt and PublishSucceed=False; call neither GetRelease, SubmitRelease, nor policy. Log and return zero + nil. This terminal object no longer blocks later same-target candidates. Early aborts without completed BuildInfo/output are handled by the object-key entry branch.
4. Read BuildInfo after identity/deletion/abort checks. Failed closes as in 5.2, retaining the release checkpoint without Artifact Manager calls. Continue scanning after a fresh candidate's closure; stop after closing in-flight work. Incomplete BuildInfo blocks a first release, but existing checkpoints still follow recovery rules.

**Complete first-publication revalidation** applies only without release.transition, before policy/checkpoint creation:

- GET latest RpmRepo; require same UID, not deleting/terminal, nil repository.transition, and nonempty sourceJobNames. Otherwise skip. If a release checkpoint appeared, recover it rather than deciding again.
- Read/validate Build and BuildInfo after that GET, even when reusing round-local reads. Require nonaborted Build and Completed BuildInfo; Failed closes, not waits. Completed's no-more-Jobs contract is defined in 2.4.
- Fully List all Job pages using section 4, excluding current consumed/skipped names, without Manifest reads. Any unconsumed candidate requeues that object's key and defers publication. Read failure cannot be interpreted as an empty scan.
- Only an empty complete scan permits policy and checkpoint writing. CAS uses the resourceVersion from the above GET, never a separately refreshed version. A process checkpoint winning the race makes release CAS conflict; a release checkpoint winning makes stale process CAS conflict, and next round's release branch stops batching.

Existing release checkpoints never rescan to choose versions or recompute policy, but retain identity/deletion/abort checks. When scanning selects another object, dispatch its actual key; section 7 requires starting, recovering, and confirming work under the object's own queue key.

**Advancement without a checkpoint:** call PublishPolicy.Decide once with Project name, current Build/BuildInfo, repository.repositoryUID, and Build.spec.arch. Error is retryable without status/submission. Publish=false logs ReleasePolicySkipped, CASes Skipped/updatedAt and clears any residual transition without conditions, then continues scanning. Publish=true CASes Pending, transition.sourceRepositoryUID, deduplicated/lexically sorted transition.excludeSpecs, and updatedAt before SubmitRelease. Conflict ends the round with 1s delay and no submission. Use the frozen buildName/source/exclusions for submission.

| SubmitRelease response | Action |
| --- | --- |
| 202 Creating | Persist Creating/updatedAt, then RequeueAfter pollAfterSeconds without framework error backoff |
| 200 Ready | Success closure |
| 200 Failed retryable=false, 409 ReleaseIdentityConflict, or 422 | Failure closure |
| 429/503 with Retry-After | Keep Pending/checkpoint; explicit delayed requeue, no new exclusions/request |
| Network/timeout/unparseable or contract-invalid response, or 429/503 without Retry-After | Preserve Pending/checkpoint; return original retryable error for framework backoff; next round queries before replay |

**Advancement with a checkpoint:** freeze sourceRepositoryUID/excludeSpecs; do not reread Project/BuildInfo to change them. They are all mutable request inputs. Artifact Manager owns request digests and detects mismatched replays with 409. GetRelease(project, buildName):

| Query response | Action |
| --- | --- |
| Creating | If needed, CAS Creating/updatedAt; wait pollAfterSeconds |
| Ready | Success closure |
| Failed retryable=true | Replay the identical SubmitRelease and classify its response |
| Failed retryable=false | Failure closure |
| 404 | Replay the identical request; absence is not business failure |
| Deleting | Failure closure immediately; log ReleaseFailed |
| 429/503 with Retry-After | Preserve checkpoint/phase; explicit delayed requeue |
| Network/5xx/unparseable/contract-invalid response or 429/503 without Retry-After | Preserve checkpoint/phase; original retryable error and framework backoff |

Contract errors include missing required updatedAt or inconsistent response identity; invalid attempt applies to repository responses (6.1).

**Closure:** success atomically writes Ready, sourceRepositoryUID from the checkpoint, logical artifact://{instance}/ release.contentURL, updatedAt, nil transition, and PublishSucceed=True/ReleaseActivated. Return Requeue=true to check later same-target candidates. Nonretryable failure atomically writes Failed/updatedAt and PublishSucceed=False/ReleaseFailed while retaining the transition for deletion-time draining. Error details stay in logs. Confirmed failure returns zero + nil, not the original business error or explicit requeue; the terminal object leaves candidate/polling sets and later keys continue through resync.

| Crash point | Recovery |
| --- | --- |
| No checkpoint/nonterminal | Reevaluate current policy and normalize exclusions; without persistence the decision need not match the pre-crash result |
| Checkpoint persisted, submission not accepted | GET 404, replay same request |
| Submission accepted, phase not updated | GET Creating, repair phase, wait |
| Activated, status closure not written | GET Ready, close successfully |
| Failure closure not written | Confirm persistent nonretryable failure and close |
| Unknown closure write | Confirm full intent under section 5; incomplete intent delays recomputation, never phase-only confirmation or stale closure replay |
| Lost immediate requeue | Polling enqueues the same object key again |

Publication changes release fields and publication conditions only, not repository state. Policy controls publication; false converges to Skipped. Digests are not stored or compared locally. External checkpoint mutation yields Artifact Manager 409 and failure closure. Existing checkpoints take priority; no in-flight timeout is introduced. Persistent Creating is observable and requires intervention.

### 5.4 Queue-result mapping

Sync returns (ReconcileResult, error). Sections 5.2/5.3 define business writes; this table defines queue behavior.

| Scenario | Return |
| --- | --- |
| Ordinary waiting/convergence; all fresh candidates skipped; blocked in-flight object; unchanged state | Zero + nil. Fresh-candidate skip continues the scan first |
| BuildInfo Pending/Processing | Materialization remains permitted; only first publication waits/skips. Failed closes under 5.2/5.3 |
| Missing object-key RpmRepo with readable Build | Zero + retryable error |
| Dependency failure | Common read rules; Lists additionally follow A.1 |
| Artifact Manager Creating | RequeueAfter pollAfterSeconds + nil; default 5s when absent/nonpositive |
| Retryable materialization failure below budget or repository-response contract error | RequeueAfter backoff/remaining window + nil, under 6.1 |
| Release transient/response-contract failure | Valid Retry-After becomes RequeueAfter + nil; otherwise zero + original retryable error |
| Materialization promotion with remaining Jobs; release Ready with later candidates | Requeue=true + nil |
| Persistently skipped current-batch bad input | Requeue=true + nil to rebatch |
| Policy declines | After successful state cleanup, continue scan; finally zero + nil |
| Remote checkpoint record absent | Replay checkpoint submission; return according to response, not 404 business failure |
| Materialization/release/no-output failure, restored failed outcome, or Build abort | After confirmed terminal write: zero + nil; no original business error or forced reentry |
| Status Conflict | RequeueAfter 1s + nil; recompute next round |
| Status Unknown | Confirm full intent, never replay an old decision |
| Other status error | Status-write classification; do not overwrite it with the original business error or report success |

Never return a nonzero Result with a non-nil error. Waiting is not an error; explicit RequeueAfter does not add framework error backoff. This controller converts dependency/Artifact Manager Retry-After; status 429/503 retains WriteError for framework handling.

## 6. Concurrency and consistency

1. **Persist before requesting:** no materialization/publication before confirmed checkpoints; recovery uses frozen inputs, not new batches/policy.
2. **Promote atomically:** readable version, consumption ledger, conditions, and checkpoint removal share one CAS.
3. **Confirm unknown outcomes:** apiserver writes require full-intent confirmation; absent Artifact Manager records recover the original request. Phase/version equality alone is insufficient.
4. **Retain retry budget:** use persisted Artifact Manager attempt/updatedAt across restarts; distinguish permissions, invalid inputs, and transport faults.
5. **Preserve failure evidence:** identified bad Jobs may be skipped/rebatched; unlocalized/permanent whole-batch failures retain old readable versions/checkpoints rather than pretending inputs were empty.
6. **Stop producers before input deletion:** parent deletion confirms publication-stop/draining before Job cleanup; deleting RpmRepo cleans both repository types before removing its finalizer. Never delete another Build's repository using an inherited UID.

Abort cannot revoke accepted remote work or guarantee activation rollback. Cleanup needs explicit confirmation; timeouts never authorize forced finalizer removal.

### 6.1 Artifact Manager contract

Paths/types are in A.3. See [RPM materialization](artifact-manager.md#8-rpm-repository-materialization) for the server protocol. Normal responses/retries follow this section; deletion follows section 7. The controller never handles repository files directly.

| Submission response | Meaning/action |
| --- | --- |
| 202 | First acceptance; unchanged duplicate queued/running request; or retryable Failed atomically incremented/requeued as Creating with old failure cleared. Keep checkpoint and poll |
| 200 Ready | Same request already complete; promote |
| 200 Failed retryable=false | Nonretryable closure, subject to identified-input handling |
| 409 RepositoryIdentityConflict | Same UID, different digest; permanent closure and RepositoryCreationFailed warning |
| 409 RepositoryDeleting | Record deleting; permanent closure, not retry-until-deleted |
| 200 Failed/StorageError | A retryable Manifest, Artifact metadata or RPM read error uses the original checkpoint and retry budget. Never add the Job to skippedJobNames, even when failure.jobName is present |
| 410 MaterializationInputExpired | Expired input or confirmed RPM size/digest mismatch after a complete read. A persisted failure identifying a current-batch Job permits skipping/rebatching; otherwise close failure |
| 422 | InvalidRepositoryRequest, RepositoryUIDMismatch, InvalidManifestReference, ManifestNotReady, BaseRepositoryNotReady, ManifestInvalid, ManifestContainsNoPackages, PackageMetadataInvalid, PackageArchitectureMismatch. Only persisted manifest/RPM input failures identifying a current-batch Job may skip it; others close failure |
| 429 RepositoryQueueFull | Keep checkpoint and wait Retry-After; no accepted new execution, no budget consumed |
| 503 RepositoryStorageUnavailable | Keep checkpoint; Retry-After or exponential backoff, without budget consumption |

- repositoryUID is the idempotency key; no extra Idempotency-Key header. Releases are idempotent by buildName plus request digest; different digests conflict. Artifact Manager generates release directories and switches the stable entry automatically, retrying/recovering activation in its backend. Controller only submits, queries, and closes status.
- Recorded retryable execution failures use `d = min(initial × 2^(attempt-1), max)` with configured jitter. Return RequeueAfter, not compounded framework backoff. Permanent errors close immediately. Creating has no timeout.
- attempt counts accepted executions: first=1; replay of retryable Failed increments; GET and Ready replay do not. Budget exhausts at attempt >= --rpmrepo-materialize-retry-limit + 1. Controller persists no counter. Queue/storage/transport errors with no accepted new execution do not consume budget. Record absence followed by replay creates a record at attempt=1 and restarts its budget.
- Backoff anchors to RepositoryResponse.updatedAt. Repeated polling/reentry before expiry only returns remaining wait, with no replay, status write, or budget change. For errors without a new record, honor Retry-After; otherwise use the last successful GetRepository updatedAt, or initial delay (30s) if unavailable. Never fabricate an anchor from local time. Cross-process clock skew within jitter may shift replay timing but not budget/terminal decisions.
- RepositoryResponse.attempt <1 or missing updatedAt is a retryable response-contract error, not grounds to advance budget or close status. Repository calls retain transition and return explicit delay (initial/remaining), not error-path backoff. Release response-contract errors retain checkpoint/phase and return zero + original retryable error for framework backoff.
- Classify stable code and retryable, never message text. SubmitRepository never returns 200 Failed retryable=true: replay accepts it as 202 and increments attempt. Only GET observes retryable Failed without mutation.
- Unknown outcomes query first and never replay a different request. Ready requires contentURL. pollAfterSeconds defaults to 5s when missing/nonpositive in both workflows; that alone is not a contract error. Ignore and never persist an optional rpms field. Content/publication digests remain server-side, with no local comparison.
- GetRepository 404 RepositoryNotFound means absent remote record: replay the full persisted request as unconfirmed submission, not permanent failure.

<a id="删除收敛与父资源协作"></a>

## 7. Deletion convergence and parent coordination

**Detaching a release.** Abort stops business reconciliation, not an accepted activation. Artifact Manager may switch `current` before an abort wins the result or terminal write race. Do not infer the need for rollback from `Success/publish`, release.phase or the presence of BuildResult.

1. When deleting a publication-enabled parent Build, including Failed or Aborted, first request [Artifact Manager rollback](artifact-manager.md#published-build-deletion-and-rollback) for this Build. Use frozen `status.baseBuildRef.name`; resolved `{}` withdraws a first publication. If RpmRepo exists but the reference is nil, keep checkpoints and alert; never infer withdrawal. The operation fences and drains work first, then changes `current` only if it still points to this Build. Leave a missing pointer or another release untouched.
2. Wait and retry on 202. On an unavailable target, failure or unknown outcome retain admission and finalizers and retry the same target. Only after rollback 204 send Build UID and resourceVersion to `POST builds/{name}/release-admission`. Confirm release of admission before deleting the release repository. Lost responses permit safe retries without replacing a newer publication or releasing its claim.
3. With `publish=false`, skip rollback and release admission after release DELETE completes. Both paths require release deletion and admission release before `CleanupReady=True`; rollback 204 alone is insufficient. If only BuildInfo is deleting or the parent Build is absent, infer neither a rollback target nor the right to release admission.

Apiserver creates RpmRepo with ebs.io/rpmrepo-cleanup. DELETE marks deletionTimestamp; this controller drains operations, asks Artifact Manager to clean this Build's process/release repositories, and removes only its own finalizer after confirmation. Direct RpmRepo deletion works regardless of parent existence/deletion.

For a nondeleting object without CleanupReady, parent Build NotFound or deleting Build/BuildInfo triggers draining before terminal, BuildInfo-failure, or ordinary-recovery branches. Do not create a replacement RpmRepo.

Under the object's own queue key, stop new operations and DELETE `/internal/v1/projects/{project}/builds/{buildName}/releases`. Artifact Manager persists a stop marker, rejects late submissions of both repository types and automatic activation, waits for accepted work, then deletes release versions. 202 retains checkpoints and requeues after 5s. DELETE 204 and the applicable admission release above authorize one CAS clearing both transitions and setting CleanupReady=True. Process repositories remain for Job use; BuildInfo may now clean Job/OldJob without waiting for RpmRepo deletion. Even with no checkpoint/release record, issue DELETE to block late submissions. 404/conflict/network/storage failures never confirm draining. See [Build-scoped repository cleanup](artifact-manager.md#104-delete-process-repositories-and-releases-by-build).

CleanupReady is irreversible and prevents new operations. Apiserver guarantees both transitions are empty when it is True; consumers check the Condition rather than repeating structural validation. BuildInfo waits for this confirmation before removing Job inputs. BuildGraph is not a materialization input and may be cleaned independently once local production stops. Parent cleanup removes release versions but retains process repositories; RpmRepo deletion later removes the latter.

Business failure/abort retains undrained checkpoints even in Failed. Additional metadata.deletionTimestamp!=null BuildInfo/RpmRepo PollingSources share the queue, so terminal/CleanupReady deleting objects still progress. Deletion precedes CleanupReady and terminal early exits; after a new drain/status write, reread the latest object next round.

Once deleting and CleanupReady=True, resolve the same Artifact Manager instance and call DeleteBuildReleases(namespace, name), then only after 204 call DeleteBuildRepositories. Never use current repositoryUID to delete inherited baselines. Both calls must return 204 before main-resource PUT removes the finalizer using latest UID/resourceVersion. 202 waits 5s; 404/409/network/storage errors retain the finalizer. Every round starts with release deletion; repeated completed deletions return 204, so no extra progress field is needed. Artifact Manager release deletion owns current protection.

Finalizer Conflict/unconfirmed writes reread next round rather than replaying stale targets. Unknown GET confirms removed finalizer or absent object. Idempotent deletion requires no files-deleted flag. Apiserver checks deleting/CleanupReady/empty-checkpoint preconditions; Controller confirms remote cleanup. Unresolved work can block indefinitely; no timeout forces removal. See [Build deletion](controller-manager~build-controller.md#57-build-deletion-and-derived-api-resource-cleanup).

A release scan selecting another RpmRepo enqueues its actual key. Start, recovery, and deletion confirmation occur only under that object's own key, without borrowing another key or requiring cross-controller locks.

## 8. Permissions and observability

### 8.1 Permissions and identity

```text
rpmrepos:        get, list, update
rpmrepos/status: update
jobs:            get, list
builds:          get
buildinfos:      get, list
projects:        get
configs:         get
```

Do not create/update/delete Jobs or write Build/BuildInfo/Job status. Do not create/delete RpmRepo; main-resource update only removes the owned finalizer. Build Controller creates it (Appendix B). Artifact Manager internal APIs currently do not validate Token and must remain on trusted networks; do not expose the internal address to other components/users. Reuse Controller Manager's mTLS identity. Component-level authorization remains unimplemented; see [API Server authentication](ebs-apiserver.md#internal-mtls-authentication-and-authorization).

### 8.2 Observability

Framework logs include controller/key/result/duration/error, sometimes requeue/requeue-after/panic. Add reason, repositoryUID, response attempt, backoff, Project, Build name, batch Job names, remote state, and stable error code. Never log internal Artifact Manager paths or credentials.

| Reason | Trigger |
| --- | --- |
| BuildInfoNotReady | Missing BuildInfo or Pending/Processing at release gates; not a reason to block materialization |
| BuildMissing | Orphan RpmRepo at its object key |
| ReleaseGroupBuildMissing | Selected release candidate's Build absent |
| InputLabelMismatch | Missing/invalid spec-name or missing/mismatched target-arch; build-name is already server-filtered |
| InputSkipped | Persistently skipped bad input identified by materialization failure |
| InputObjectMissing | Candidate Job disappears during validation |
| MultipleReleaseInFlight | Multiple checkpoints in one project/architecture group |
| ReleasePolicySkipped | Policy declines a candidate |
| BuildAborted | Parent abort closes nonterminal release as Failed/BuildAborted |
| BuildInfoFailed | Configuration failure closes nonterminal release; details remain in BuildInfo condition |
| RpmRepoLabelMismatch | Target label differs from same-name Build.spec.arch |

Failure closure reasons are RepositoryCreationFailed, ReleaseFailed, NoPublishableArtifacts, and BuildAborted; retries log attempt and delay. Logging adds no business decisions/writes.

Register label-free counters through pkg/metrics.NewCounter. Object dimensions belong in logs only:

```text
rpmrepo_controller_repository_ready_total
rpmrepo_controller_repository_failed_total
rpmrepo_controller_materialize_retries_total
rpmrepo_controller_build_missing_total
rpmrepo_controller_release_ready_total
rpmrepo_controller_release_failed_total
rpmrepo_controller_status_update_conflicts_total
rpmrepo_controller_status_update_unknown_total
```

- repository_ready_total increments once on successful promotion. repository_failed_total increments once per failed batch closure, including Deleting, not each poll and not restoration of an externally cleared failed release.
- materialize_retries_total increments per actual replay after retryable failure. Recorded Failed replay increments server attempt too; transport/queue/storage-error replay may count without changing attempt. Waiting inside the backoff window counts neither.
- build_missing_total counts orphan observations on the object's key; release-side missing Build/label mismatch only warns. Other Build read errors do not count. Invalid labels and skipped inputs only log their reasons; input skipping does not count as repository failure. Parent-missing drain writes, if needed, follow section 7 rather than ordinary business progression.
- release_ready_total increments on Ready closure. release_failed_total counts release failures (including Deleting) and NoPublishableArtifacts. It excludes the release Failed written alongside materialization failure, BuildAborted, and BuildInfoFailed.
- status_update_conflicts_total counts rejected /status 409 rounds; status_update_unknown_total counts unknown-write rounds requiring section 5 confirmation.

BuildInfo waiting has no extra counter. Dependency read failures are exposed only by framework logs; inspect permissions/apiserver configuration if persistent. Long-lived checkpoints use logs and Artifact Manager metrics, not extra convergence status. Optional wait-duration histograms require extending pkg/metrics, which currently provides only Counter.

## 9. Operational boundaries, upgrades, and rollback

Only one active instance is supported. CAS and remote idempotency do not replace cross-instance coordination. Polling/RequeueAfter drives waits; unresolved checkpoints/deletion faults may block indefinitely without forced checkpoint clearing or finalizer removal.

Restart restores frozen repository/release transitions and queries remote outcomes before submitting/promoting. Persisted attempt/updatedAt preserves retry budget and windows; do not derive them from process startup time. See sections 5 and 6.1.

Upgrade checks must cover API Server checkpoint/CleanupReady validation and Artifact Manager submit/query/delete contracts. Do not directly roll back to a version that cannot interpret new checkpoints or stop markers. Abort revokes neither accepted work nor current activation. See [Controller Manager upgrades and rollback](controller-manager.md#upgrades-and-rollback).

## 10. Test plan

### 10.1 Unit tests

Test inputs and invariants below refer to complete state/error/queue rules in sections 3, 5, and 6 rather than redefining assignments.

**Terminal inputs and skipped publication**

- Select only persisted Succeeded Jobs. Aborted with a Completed Manifest performs no artifact lookup, consumes no input, does not block other successes, and does not produce BuildAborted.
- Both polling/release selectors exclude Skipped. Stale keys and stale candidate snapshots must not resume business work after observing Skipped; preserve version pointers, conditions, and counters. Cover inherited/no baseline, later Build abort, restart, and duplicate enqueue. Deletion/parent-draining remains governed by entry ordering in section 7.
- Non-single publish=false finishes every process batch, waits for Completed and an empty scan, then writes Skipped exactly once. Cover output/no-output, preserved process versions, no PublishSucceed, and no extra requeue.

**Pure functions and Fakes**

- Same inputs produce stable repositoryUID; changed baseline/membership changes it. Request fields and manifest jobName ordering follow A.3/5.2; replay is field-for-field identical.
- Verify that Ready warnings and version promotion commit together, affected Jobs enter `sourceJobNames`, and duplicate warnings, restarts and subsequent clean batches preserve a single conflict summary.
- Sync reads Clock once. Backoff doubles from attempt, respects maximum/jitter, and waits relative to response updatedAt. MergeCondition uses supplied now for insertion/status change, preserves transition time on reason/message/generation-only updates, ignores now-only differences, sorts types, uses metadata.generation, and suppresses unchanged writes.
- Both Fakes support injected outcomes, call counts, last requests, and reset. Artifact Manager Fake supplies attempt/updatedAt/pollAfterSeconds/404 and confirms GET never increments attempt.

**Batch selection/submission**

- ListJobs combines the RpmRepo name as the build-name label selector with `status.phase=Succeeded`. Projections and selectors remain unchanged across pages.
- Cover invalid/missing spec-name, missing/mismatched architecture, consumed/skipped names, stable ordering, same-spec deduplication, and batch capacity. Even if a fake returns Pending/Running/Failed Jobs, exclude them locally. Invalid labels log InputLabelMismatch without blocking release. No Manifest reads during selection.
- Persist complete checkpoint before SubmitRepository. No candidates means no unnecessary intermediate write. More than the limit selects the first N distinct specs; duplicates do not consume capacity.
- Each supported manifest/RPM input code with a current-batch jobName skips only that Job, clears checkpoint, and requeues without failure conditions/release closure. Missing/out-of-batch names conservatively close failure.

**In-flight materialization, budgets, and closure**

- A checkpoint first calls GetRepository; no reselection or UID recomputation. Ready promotes; Creating waits with returned/default 5s and no write; retryable Failed replays identically subject to budget/window; nonretryable failure uses identified-input handling or closes. Deleting/identity conflict/deleting conflict/bad baseline close; 404 replays; unknown queries before deciding.
- SubmitRepository never returns 200 retryable Failed: replay yields 202 and increments attempt; only GET observes it without mutation.
- Retries perform zero status writes. Each actual replay counts once; no framework-backoff stacking. attempt < limit+1 permits retry after the window; attempt >= limit+1 closes. Unaccepted queue/storage/transport errors consume no budget. Repeated resync inside a window performs no Submit/status/count and returns remaining delay. No anchor means initial 30s delay. Restart retains attempt/window unless absent records are recreated.
- Invalid repository attempt or missing required updatedAt is retryable, with no fabricated anchor/budget/closure. Repository paths use explicit delay; release paths return errors while retaining checkpoint/phase.
- Field-level 422 InvalidRepositoryRequest/RepositoryUIDMismatch/InvalidManifestReference closes repository and release failure with retained checkpoint/version, rather than returning PermanentError indefinitely.
- Externally cleared release on an abandoned batch restores only failed release state, with no Artifact Manager call or duplicate repository failure count; the object leaves ordinary polling afterward.
- Success/failure atomically writes the complete target. Failure preserves old readable version/checkpoint and stops release; count once. repository.updatedAt changes only on checkpoint creation, promotion, or failed closure, never retries.

**Entry and dependency reads**

- Missing BuildInfo waits at the object key and skips only a fresh release candidate; no status/remote request/terminal outcome/additional enqueue/count, with BuildInfoNotReady. Missing candidate Job skips with InputObjectMissing, without blocking release/counting.
- Build/BuildInfo/Job transient reads return original error or valid hinted RequeueAfter, without advancement. Permission/input/identity errors are PermanentError. Artifact Manager 404 remains checkpoint replay, not these dependency semantics.
- Apiserver Rejected/409 ends the round with 1s delay and no extra GET/PUT/submission; next round recomputes. Rejected/422 is PermanentError without another status write. Status 429/503 preserves WriteError Retry-After for framework handling, unlike controller-converted dependency/Artifact Manager delays.

**Publication**

- Entry requires an existing nondeleting/nonterminal RpmRepo, nonaborted Build, and nonfailed BuildInfo. Nonempty release routes to publication without process writes. First release requires Completed, no process checkpoint, complete empty Job scan, and nonempty sourceJobNames. Inherited UID/URL alone is insufficient.
- No current-build output, with or without inherited baseline, produces one NoPublishableArtifacts closure and release failure count, without repository writes or any Artifact Manager call/requeue. The terminal object leaves polling/candidates.
- ListRpmRepos sends exactly the three terminal exclusions plus target-arch filtering. Project/architecture groups remain isolated. At most one release advances per round despite inspecting several candidates. Missing Build/label mismatch warns without duplicate counting or remote calls. Other reads retain their classification; unlabeled legacy objects are excluded.
- A stub policy returning false writes Skipped once without conditions/submission, logs ReleasePolicySkipped, and continues later candidates. DefaultPublishPolicy depends only on spec.publish, not buildType; exclusions are deduplicated/sorted. Policy errors retry without submission.
- Filter process-in-flight, no-output, terminal, and deleting fresh candidates. For checkpoint-free submission, cover 202/200/409/422/429/503 and persist-before-submit. For existing checkpoints, cover Creating/Ready/retryable Failed/permanent Failed/Deleting/404 without recalling policy or changing source/exclusions.
- Retry-After preserves phase/checkpoint and delays explicitly; absent hints return retryable errors. Success writes all Ready fields/condition and requeues; failure retains transition, writes all Failed fields, and returns zero/nil without business-error backoff. Write errors supersede the original remote failure.
- Processing BuildInfo still permits batches/recovery/promotion; no Jobs waits without no-output failure. Materialization failure does not wait for Completed.
- Fresh candidates with unavailable/incomplete BuildInfo or deletion are skipped, allowing later candidates; Failed closes. An abnormal/deleting in-flight object blocks new release. Test read-error classification both during initial candidate checks and final revalidation; do not log ordinary not-readiness for actual read errors.
- BaseRepositoryNotReady closes without controller-side baseline validation. Build abort closes both object-key and selected/in-flight release cases before querying remote state or policy, retaining repository/checkpoints and omitting release failure counts; early abort does not depend on candidate eligibility.
- Frozen release replay creates no second version. Externally mutated checkpoint input conflicts remotely and closes Failed.

**Conditions, time, and write outcomes**

- Validate condition reasons/generation/timestamps under 3.2, unchanged-write suppression, and retry timestamp stability. All counters in 8.2 are registered and increment only at their stated transitions.
- NotSent local/transient errors, Rejected 404/408/429/5xx/400/401/403/422 follow section 5 without Unknown confirmation or extra terminal writes. Unconfirmed checkpoint/phase writes prohibit submission; cancellation starts no subsequent request.

### 10.2 Integration tests

- Materialize multiple Completed Manifests without a baseline, then publish. Each promotion/closure writes complete atomic state. Remaining Jobs requeue and use the previous version as the next baseline.
- Unknown-write confirmation covers same UID/all fields, phase-only or UID-only partial matches, changed/unchanged resourceVersion with unmet intent, NotFound, replacement UID, deleting/terminal objects, and GET failure. Only complete intent confirms success. Use returned state; never issue a second stale PUT or overwrite concurrent abort/version advancement.
- Full pagination covers both Lists: multiple pages, empty/short pages with Continue, empty first page, default/custom Limit, cleared caller Continue without mutation, and unchanged scope/selectors. Later-page failure/410/decode/cancellation returns nil results, next call starts at page one, and repeated cursor fails. Later-page candidates/in-flight releases must be seen; partial Lists trigger no status/materialization/publication writes.
- First-release revalidation rejects any remaining unconsumed/unskipped successful Job, including later pages, and requeues its key. Read failure is not empty input. Concurrent process-version changes force release CAS conflict without version-only refresh. Existing release checkpoints recover frozen input without rescanning/policy.
- Finalizers cover default injection without duplication, removal rejection before confirmation, pending operations, restart, other-finalizer preservation, main-resource Conflict/Unknown confirmation, and latest-object recomputation.
- Abort races: test an accepted but inactive release, activation before BuildResult creation and persistence before terminal success. Cover rollback 202, unavailable target and lost 204. Never replace a newer release or set CleanupReady prematurely.
- For parent deletion, confirm release cleanup and applicable admission release under Section 7 before CleanupReady, preserving process repositories for Job cleanup. RpmRepo deletion later cleans them. 202/404/409/failure/unknown retains checkpoints/finalizer; both endpoints need 204. Never delete another Build through inherited UID. Repeat requests recover safely.
- Stop confirmation covers unaccepted submissions, retryable Failed checkpoints, lost responses, restart, and no-checkpoint objects that still need a stop marker. 202 delays; 404/transport/storage failures retain state.
- Candidate skipping covers missing Build, target mismatch, incomplete BuildInfo, and remaining Jobs before a later ready candidate. Continue within the round; all skipped returns zero/nil. Read errors stop scanning. Abnormal in-flight work blocks later releases.
- Concurrent identical submissions produce one version; same UID/different digest conflicts. Failed batches preserve readable old content/checkpoints. sourceJobNames is sorted/deduplicated and monotonic.

**Materialization crash windows:**

1. Before checkpoint persistence, deterministic selection yields the same batch if inputs/base are unchanged; without persistence, use current inputs.
2. Unknown checkpoint write followed by restart: reread; recover a persisted checkpoint or select anew. Do not assume the process still owns the old write intent.
3. Checkpoint persisted before acceptance: GET 404 replays the same request without losing the batch.
4. Accepted/Creating: wait without duplicate submission.
5. Ready before promotion: promote the same repositoryUID.
6. Unknown promotion then restart: consumed Jobs are not reselected; an existing transition queries remote state and computes a fresh target, never version-only stale replay.
7. Promoted before publication: later object reconciliation continues publication.
8. Restart during retry preserves attempt/updatedAt and remaining delay, except explicitly recreated missing records.
9. Unknown failed closure then restart: terminal objects stop after cleanup guards; others recompute from current checkpoint/remote state. A running process retaining intent uses full confirmation. Across windows, do not fork versions, lose batches, or double-consume retry budget.

**End-to-end failure and scope cases:**

- Retryable failures wait/replay with zero retry status writes until attempt >= limit+1, then one retained-checkpoint failure closure drives Build Failed/publish. Restart preserves budget unless the record is absent/recreated.
- Identity/deleting/baseline failures or unlocalized bad input close without replay/attempt change, retaining old version. Localized bad inputs persist skipping, generate a new batch from remaining inputs, and stay excluded after restart.
- A failed first batch closes release failure in the same CAS without creating a release record. With no eligible successes or all successes skipped, Completed closes NoPublishableArtifacts identically for absent/inherited baseline.
- First successful current-build batch replaces inherited repositoryUID and populates sourceJobNames; release uses the new UID, never the inherited one. Baseline alone never passes release eligibility.
- Different architectures cannot block or publish one another. A manually changed target label removes the object from the old group and triggers RpmRepoLabelMismatch against its Build in the new group.
- A declined older candidate does not block later ones. Remote repository/release Deleting closes corresponding failure immediately with stable warnings.
- Externally clearing release on an abandoned batch restores failed closure. RepositoryUIDMismatch converges to Build Failed/publish rather than spinning.
- Revoked read permissions leave objects/status unchanged and log result=permanent-error without extra counts. Restored permission resumes at the next poll.

**Release crash windows:** before a checkpoint, reevaluate policy from current inputs (the same unchanged deterministic policy inputs yield the same exclusions); persisted checkpoint/GET 404 replays identically; accepted Creating repairs phase; activated Ready closes success; permanent failure closes again; unknown closure after restart rereads current state, handles deletion first, and recomputes without stale targets. Lost Requeue=true recovers through polling. No window creates a second release version.

Include [Artifact Manager materialization acceptance](artifact-manager.md#1242-process-repository-materialization) in service integration, checking confirmed versions, failure retention, and repeat submission end to end.

## Appendix A: Typed clients and Fakes

The framework does not add a complete typed CRUD layer; implement these boundaries within the rpmrepo package.

### A.1 Client interface

```go
package rpmrepo

type Client interface {
    // Project-scoped resource reads.
    GetProject(ctx context.Context, project string) (*v1.Project, error)
    GetBuild(ctx context.Context, project, name string) (*v1.Build, error)
    GetBuildInfo(ctx context.Context, project, name string) (*v1.BuildInfo, error)
    ReleaseBuildAdmission(ctx context.Context, build *v1.Build) error
    GetRpmRepo(ctx context.Context, project, name string) (*v1.RpmRepo, error)
    // Read all Job pages; return the complete set or nil, error.
    // Filter build-name and succeeded phase server-side; recheck phase/spec-name/target-arch locally.
    ListJobs(ctx context.Context, project string, options metav1.ListOptions) ([]v1.Job, error)
    // Read all RpmRepo pages; return the complete set or nil, error.
    // Filter target-arch and exclude terminal release phases server-side.
    ListRpmRepos(ctx context.Context, project string, options metav1.ListOptions) ([]v1.RpmRepo, error)

    // /status writes business status; apiserver preserves protected metadata.
    UpdateRpmRepoStatus(ctx context.Context, obj *v1.RpmRepo) (*v1.RpmRepo, error)
    // Main-resource PUT removes only the controller's cleanup finalizer.
    UpdateRpmRepo(ctx context.Context, obj *v1.RpmRepo) (*v1.RpmRepo, error)
}
```

Read-only projections: Project needs metadata for artifact instance selection. Build needs metadata, spec.buildType, spec.arch, spec.publish, status.phase and status.baseBuildRef, including the rollback baseline for deletion. BuildInfo and Job need only metadata and status.phase, avoiding spec results and Job payloads. Revisit projections when extending publication policy.

The release group list needs only RpmRepo metadata, conditions, both transitions, sourceJobNames and skippedJobNames. Never write back a list projection. Reload the complete RpmRepo and recheck UID and status before advancing it. GET 404 preserves read status and is not a WriteError.

**Complete-pagination contract, owned by the typed client:**

- Each call starts at page one, copies ListOptions, and clears Continue without mutating the caller or reusing previous cursors. Positive Limit is page size, zero defaults to 500, negative is local input error. It is neither a total-result nor batch-size limit.
- Pass each returned Continue unchanged to ListProjectPageWithFields. Keep resource/project/selectors/includeFields/Limit/all query options fixed; never parse or construct cursors.
- Stop only on empty response Continue. Empty/short pages with Continue still require another request. Candidate counts or discovered in-flight objects never permit early return.
- Return the complete set only after every page succeeds, or empty set/nil when none exist. Reconcile sorts/selects/truncates later. No status, materialization, or release writes may depend on partial pages.
- Any request/decode/conversion failure discards all accumulated data and returns nil/error, preserving read status/reason/retry hints without WriteError wrapping. Cursor expiry 410 is retryable but ends this call; the next round starts fresh, without splicing scans or endlessly restarting within one call.
- All pages share caller context. Cancellation/timeout discards partial results. Repeated previously-used nonempty cursor is a response-contract PermanentError, never an infinite scan or partial success.
- Only complete Lists establish no remaining Jobs/no in-flight release. Pagination is not a cross-resource transaction; first publication still needs Completed, current-object revalidation, and CAS.

### A.2 Paths

- GET `/apis/ebs/v1/projects/{project}/{resource}/{name}`, with resource builds/buildinfos/rpmrepos.
- GET `/apis/ebs/v1/projects/{project}/jobs?labelSelector=ebs.io/build-name=<buildName>&fieldSelector=status.phase=Succeeded&includeFields=metadata,status.phase`.
- GET `/apis/ebs/v1/projects/{project}/rpmrepos?fieldSelector=status.release.phase!=Ready,status.release.phase!=Failed,status.release.phase!=Skipped&labelSelector=ebs.io/target-arch=<arch>`. Both selectors and project scope combine with AND.
- PUT `/apis/ebs/v1/projects/{project}/rpmrepos/{name}` for finalizer removal.
- PUT `/apis/ebs/v1/projects/{project}/rpmrepos/{name}/status` for business status.

Writes carry object UID and metadata.resourceVersion. Validate non-nil success object, matching UID/name/namespace, and nonempty resourceVersion; otherwise WriteUnknown. Artifact Manager paths follow A.3.

### A.3 ArtifactManagerClient interface

```go
type ArtifactManagerClient interface {
    // Same repositoryUID and request digest retries without duplicate materialization.
    SubmitRepository(ctx context.Context, req CreateRepositoryRequest) (RepositoryResponse, error)
    GetRepository(ctx context.Context, project, buildName, repositoryUID string) (RepositoryResponse, error)
    // Same buildName and request digest retries without duplicate publication.
    SubmitRelease(ctx context.Context, req CreateReleaseRequest) (ReleaseResponse, error)
    GetRelease(ctx context.Context, project, buildName string) (ReleaseResponse, error)
    // Only 204 returns true; 202 returns false; other failures return error.
    DeleteBuildRepositories(ctx context.Context, project, buildName string) (bool, error)
    DeleteBuildReleases(ctx context.Context, project, buildName string) (bool, error)
}
```

| Method | HTTP path |
| --- | --- |
| SubmitRepository | POST /internal/v1/projects/{project}/builds/{buildName}/repositories |
| GetRepository | GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID} |
| SubmitRelease | POST /internal/v1/projects/{project}/builds/{buildName}/releases |
| GetRelease | GET /internal/v1/projects/{project}/builds/{buildName}/releases |
| DeleteBuildRepositories | DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories |
| DeleteBuildReleases | DELETE /internal/v1/projects/{project}/builds/{buildName}/releases |

DELETE has no body; only 204 returns true, 202 false, other unexpected results error. Creation request Project/BuildName appear only in URL paths, not JSON bodies. Repository GET includes Project/BuildName/checkpoint UID; release GET includes Project/BuildName, with server ownership validation.

Preserve stable codes/retryable and classify HTTP status/Retry-After/code (6.1). Positive Retry-After means minimum server-requested delay, converted by Controller to RequeueAfter; never classify message text. Release 202 covers first acceptance, Creating, and retryable replay; 200 means same request already Ready. 409 ReleaseIdentityConflict means same buildName/different server-calculated digest; it and 422 invalid collections/unready source are nonretryable. 429 retries with Retry-After.

| Type | Fields/meaning |
| --- | --- |
| RepositoryState | Creating / Ready / Failed / Deleting |
| CreateRepositoryRequest / ManifestReference | repositoryUID, repositoryName, project, buildName, targetArch, optional baseRepositoryUID, manifests sorted by jobName |
| RepositoryResponse | repositoryUID, state, authoritative attempt, optional pollAfterSeconds, contentURL, warnings, failure, createdAt/updatedAt/completedAt; updatedAt anchors backoff (6.1). RPM metadata/content digests stay server-side |
| FailureInfo | Stable code, diagnostic message, retryable, occurrence time; identified-input handling additionally consumes the reported jobName |
| ReleaseState | Creating / Ready / Failed / Deleting |
| CreateReleaseRequest | buildName, project, targetArch, sourceRepositoryUID, excludeSpecs |
| ReleaseResponse | buildName, state, optional pollAfterSeconds, contentURL, failure, createdAt/updatedAt/completedAt; request/release digests stay server-side |
| Timestamp | Common timestamp type |

Policy decides both whether to publish and which specs to exclude; controller orchestration does not embed that business decision:

```go
type PublishPolicyInput struct {
    Project             string
    Build               *v1.Build
    BuildInfo           *v1.BuildInfo
    SourceRepositoryUID string
    TargetArch          string
}

type PublishDecision struct {
    Publish      bool
    ExcludeSpecs []string
}

type PublishPolicy interface {
    Decide(ctx context.Context, input PublishPolicyInput) (PublishDecision, error)
}

// Initial default implementation: no exclusions, publication under the default rule.
type DefaultPublishPolicy struct{}
```

PublishPolicyInput carries all current evidence; future policy changes replace the implementation. Decide returns Publish and ExcludeSpecs together to avoid inconsistent observations between calls. DefaultPublishPolicy returns Publish=false iff spec.publish=false, true otherwise, and always empty ExcludeSpecs; buildType does not participate. Deduplicate/sort exclusions before requesting, matching [Artifact Manager publication normalization](artifact-manager.md#9-formal-releases). Policy error is retryable, with logs/metrics but no submission or PublishSucceed write. Inject policy in the initializer; the initial version uses DefaultPublishPolicy.

### A.4 Fake

Package-local Fakes implement these boundaries with identity/version conflicts, invalid success responses, persisted writes with lost responses, failed confirmation reads, and complete pagination. They are test-only, not another production interface layer. Resource-specific assertions/faults follow the test plan.

## Appendix B: Object examples and field sources

RpmRepo is one-to-one with Build, sharing name/namespace, containing metadata/status only. Build Controller ensures it during Pending.

Initial object:

```yaml
apiVersion: ebs/v1
kind: RpmRepo
metadata:
  name: ${build.metadata.name}
  namespace: ${build.metadata.namespace}
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{baseBuildName}/<base-repositoryUID>/  # Inherit the last successfully published Build's RpmRepo URL
    repositoryUID: <base-repositoryUID>  # Same inherited baseline
    sourceJobNames: []       # No current-build output yet; baseline alone cannot publish
    transition: null
  release: null             # Publication has not started
  conditions: []
```

During materialization and after publication:

```yaml
# Materializing: checkpoint exists, no new readable version yet
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<previous-repositoryUID>/
    repositoryUID: <previous-repositoryUID>
    sourceJobNames: ["job-0"]
    transition:
      inputs:
        - jobName: job-gcc
          specName: gcc
      baseRepositoryUID: <previous-repositoryUID>
      repositoryUID: <next-repositoryUID>

# Exhausted retries or permanent failure: retain checkpoint and close release atomically
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<previous-repositoryUID>/
    repositoryUID: <previous-repositoryUID>
    sourceJobNames: ["job-0"]
    transition:
      inputs:
        - jobName: job-gcc
          specName: gcc
      baseRepositoryUID: <previous-repositoryUID>
      repositoryUID: <next-repositoryUID>
    updatedAt: "2026-09-14T09:30:00Z"
  release:
    phase: Failed
    transition: null
    updatedAt: "2026-09-14T09:30:00Z"
  conditions:
    - type: RepositoryReady
      status: "False"
      reason: RepositoryCreationFailed
    - type: PublishSucceed
      status: "False"
      reason: RepositoryCreationFailed

# Published
status:
  repository:
    contentURL: artifact://{instance}/repositories/{project}/builds/{buildName}/<repositoryUID>/
    repositoryUID: <repositoryUID>
    sourceJobNames: ["job-1"]
    transition: null
    updatedAt: "2026-09-14T10:00:00Z"
  release:
    phase: Ready            # Skipped instead when publish=false
    sourceRepositoryUID: <repositoryUID>
    contentURL: artifact://{instance}/repositories/<project>/<arch>/
    transition: null
    updatedAt: "2026-09-14T10:00:00Z"
  conditions:
    - type: PublishSucceed
      status: "True"
      reason: ReleaseActivated
```

| Field | Writer/source | Meaning |
| --- | --- | --- |
| metadata.name / namespace | Build Controller | Same as Build |
| metadata.labels | Build Controller at creation | ebs.io/target-arch from Build.spec.arch; this controller only reads it for server-side target filtering |
| repository.contentURL | Build Controller initially; RpmRepo Controller on promotion | Inherited last-published baseline initially, then this object's readable version. Preserve on failure. Convert relative response paths to artifact://{instance}/repositories/{project}/builds/{buildName}/{repositoryUID}/ |
| repository.repositoryUID | Same writers | Initial baseline for SubmitRepository, then promoted immutable physical version; availability alone is not current-build output |
| repository.sourceJobNames | RpmRepo Controller | Successfully incorporated Job names, deduplicated/sorted; no failures. Nonempty is the sole current-build-output criterion, never inferred from UID/URL/RepositoryReady |
| repository.transition | RpmRepo Controller | Frozen inputs/baseRepositoryUID/repositoryUID for in-flight or abandoned batch. No retry counter; attempt is remote (6.1). Clear on successful promotion, retain on failure |
| repository.updatedAt | RpmRepo Controller | Last effective process-status write: checkpoint, failed closure, promotion. Never a backoff anchor; remote updatedAt is authoritative |
| release | RpmRepo Controller | phase, sourceRepositoryUID, stable artifact://{instance}/repositories/{project}/{arch}/ contentURL, transition, updatedAt. Persist transition(sourceRepositoryUID + normalized excludeSpecs) before submission; replay it after restart. Digests remain server-side |
| conditions | RpmRepo Controller | Process/publication results and CleanupReady confirmation (3.2) |
