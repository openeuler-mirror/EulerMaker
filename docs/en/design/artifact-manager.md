# Artifact Manager Design

[中文](../../zh/design/artifact-manager.md) | English

## 1. Responsibilities, goals, and non-goals

Artifact Manager is EulerMaker's build-result data service. It receives artifacts and logs from Runner, provides queries, downloads, retention and cleanup, and materializes RPM process repositories and formal releases. RpmRepo Controller in Controller Manager drives materialization and release publication.

The service owns file content and its metadata in local persistent storage. Optional RPM signing belongs to Manifest sealing: the service signs after upload and commits the final manifest only after success. Runner does not invoke a separate RPM signing endpoint.

Build-time EFI, kernel-module and IMA signing is a separate flow in [Section 7](../../zh/design/artifact-manager.md#十九构建阶段文件签名). Its API, Runner proxy and temporary default-script adaptation are implemented; validation against the target signing environment remains pending. Signing takes place before RPM packaging and does not replace RPM signing during sealing.

### Goals

| Goal | Description |
|---|---|
| Large files | Support build repositories, RPMs, ISOs and other large outputs |
| Streaming | Stream a complete file to disk in one request without buffering the entire content |
| Idempotency | Retry whole-file uploads without creating duplicate Artifacts |
| Integrity | Validate size and SHA-256 |
| Persistence | Store content and metadata in local persistent directories |
| Extensibility | Support live logs and leave room for future content scanning |

### Non-goals

- Schedule or execute Jobs, decide build dependencies, repository batches or release gates, or write API Server business state.
- Act as an identity provider: Gateway validates Runner Tokens; deployment isolates internal management endpoints.
- Provide cross-instance consistency, cross-file transactions, resumable ordinary uploads or consistent online backups.
- Replace upstream writer shutdown, input-consumer draining or finalizer convergence, or infer stopped business activity from file deletion.

The main explanation covers responsibilities, flows, state, consistency/recovery and operating boundaries. Detailed protocols and acceptance follow. Protocol numbers remain stable for reference.

## 2. Architecture and core request flows

```mermaid
graph LR
    R[Runner] -->|Bearer Token, artifacts/logs/build-file signing| AM[artifact-manager]
    AM -->|Token validation / live file-signing authorization| G[ebs-gateway]
    AM --> FS[(Local Persistent Storage)]
    UI[Web UI] -->|public queries/downloads| AM
    C[RpmRepo Controller] -->|materialization/publication| AM
    J[Job Controller] -->|OldJob data cleanup| AM
    AM -->|RPM sign/verify / build-file signing| S[local GPG / Signatrust]
```

Runner uploads directly to Artifact Manager so artifact and log traffic bypasses Gateway. Gateway validates Tokens and Runner identity under Section 11. Artifact queries and downloads are public.

Artifact metadata, including upload idempotency information, LogStream records and JobUploadManifest records are read on demand from local files; there is no separate database. These files are the source of truth.

Ordinary artifacts, live logs and build-time signing use different protocols: whole-file retry, chunk/sequence recovery and synchronous result return, respectively. Their retry guarantees are not interchangeable.

### 2.1 Implementation layers

| Module | Responsibility and dependencies |
|---|---|
| `cmd/app` | Parse arguments, validate startup configuration and manage process lifecycle |
| `pkg/server` | Assemble modules, register routes and translate HTTP requests/responses |
| `pkg/upload` | Artifacts, Manifests, logs and local storage; sealing uses a minimal signing interface injected by server, without repository/release dependencies |
| `pkg/repository` | Materialization using a minimal artifact-read interface implemented by the injected `upload.Store` |
| `pkg/release` | Formal publication and retention; reads source repositories without directly managing upload records |
| `pkg/auth` | Gateway Token checks, expiring authentication cache, and live Job/Project authorization for file signing |
| `pkg/signing` | RPM signing backends, verification and fingerprints; Signatrust client adaptation for build files |
| `pkg/filesigning` | Per-request signing concurrency, private temporary directories and cancellation/cleanup |
| `pkg/fileutil` | File persistence, digests, paths and other low-level file operations |

Business types and configuration belong to their modules. Lower layers do not depend on server. Release depends on repository, which reads upload data; these dependencies provide neither cross-module file transactions nor active-reference protection.

### 2.2 Core request flows

| Flow | Normal path | Success/recovery boundary |
|---|---|---|
| Upload and seal | Upload originals → finalize logs → submit Manifest → optional RPM signing and verification | File Completed does not mean Job sealed; consumers use signed content only after the final Manifest is persisted |
| Live logs | Append content → sync index → update summary → acknowledge | Index defines committed bytes; retry an unknown outcome with the same sequence; SSE is not an acknowledgement |
| Build-file signing | Runner proxy → live authorization → Signatrust → output checks → return file | No persisted result; retry the original input; no exactly-once remote execution |
| Materialization/publication | Controller fixes input and POSTs → background execution → GET Ready | Deterministic repository UID; release identity is Build name; recover content commit and current switching separately |
| Cleanup | Stop writers and input consumers → DELETE → confirm completion | Only Job 204 confirms completion; Build deletion first persists a stop marker, and 202 requires waiting |

Normal flows do not replace the crash-recovery protocols in Sections 5–10. Controllers own business status updates and finalizer coordination; Artifact Manager supplies data-plane facts.

### 2.3 Relationship to business state

Job Status records execution results, not artifact paths, artifactState, artifactCount, repositoryState or repositoryUID. Runner writes Succeeded after required artifacts and Manifest sealing. JobUploadManifest describes the complete file set and its sealing status.

RpmRepo Controller selects Jobs by phase and labels without pre-querying Manifest. Artifact Manager validates final inputs during materialization. Consumed Jobs are recorded in `RpmRepo.status.repository.sourceJobNames`, identifiable invalid Jobs in `skippedJobNames`; neither is written back to Job Status. Manifest `digest` verifies final content; `uploadDigest` confirms Runner's original sealing intent. Neither becomes public Job or RpmRepo state.

## 3. Key design choices

| Choice | Purpose | Cost and boundary |
|---|---|---|
| Local filesystem, one writer | Use local content/metadata with rename, fsync and hard links | No concurrent writers sharing dataDir; repository and input must share a filesystem |
| Immutable content, hard links | Avoid copying/retransmitting complete RPMs | Deletion unlinks names; upstream protects active inputs; cross-filesystem links do not fall back to copies |
| On-demand metadata, active-record cache | Avoid retaining all history in memory | Startup still scans directories; queries and quotas require disk I/O; capacity needs measurement |
| Explicit, separate commits | Recover acknowledged results across multiple files | No cross-file transaction; upload, seal, log and release commit orders must be preserved |
| Independent signing flows | Reuse frozen RPM-sealing results; return temporary build-file results synchronously | Build signing trusts client success without independent verification; concurrency, digests and retries differ |
| Control/data-plane separation | Controllers make business decisions; this service owns files and local tasks | No determination of Build deletion eligibility, cross-build references or business release order |

The single-writer rule covers the whole service. The file-signing temporary-root lock does not coordinate other data directories across processes. Section 11 defines path, authentication and public-content boundaries.

## State and data

Local files and records are authoritative for the data plane. API Server stores business objects and Controllers advance them. There is no transaction across these stores: after data-plane success, Controllers must still update status; a failed status update must not create different input or output.

| Object | State meaning and persistence | Ownership/reference |
|---|---|---|
| Artifact | Pending upload; Completed downloadable file; Failed retryable with identical metadata. Final content and `.artifacts/` metadata support recovery | Upload layer, Project/JobName; 4.1–4.2 |
| JobUploadManifest | Only Completed is published. `.seal.json` freezes inputs and progress; `.manifest.json` confirms final files | Not Job Status; 4.3 |
| LogStream | Open appends; Finalizing seals; Completed finalized log; Failed failure. Content, index and summary persist separately | Index defines committed extent; summary is recoverable; 4.4 |
| Process repository | Creating, Ready, Failed, Deleting; lightweight records separate from immutable repository indexes | Same request identified by repositoryUID; 8.4–8.5 |
| Formal release | Creating content, Prepared activation, Ready confirmed publication, Failed/Deleting. Records, indexes and current participate in recovery | Historical Ready does not mean current; 9.2 |
| Build-file signing | Per-request work without persisted result or idempotency record | Temporary files serve one request; 7.4 |
| Build stop marker | Reject late submissions and activation after persistence; survives restart and cleanup | Does not stop upstream business writes; 10.4 |

Whole-file retries, log sequence replay and re-submission of original signing input are distinct. File Completed, Manifest Completed, repository Ready and an activated release each have different confirmation conditions.

## Consistency and failure recovery

### Commit points and retry confirmation

The table locates the detailed rules; those sections define validation, error classes and recovery ordering.

| Flow | Persistence/confirmation boundary | Unknown outcome or restart |
|---|---|---|
| Upload | Sync temporary content, rename final content, then complete metadata and directory sync | Retry same key; validate Pending final content before repairing metadata; never delete committed content; 5.1.2 |
| Manifest | Freeze inputs, commit verified copies; atomic final Manifest write is the sole publication point | GET uploadDigest; if absent retry original request without replacing inputs/fingerprint; 5.2.1 |
| Logs | Acknowledge after content and complete index sync; finalize Artifact from Finalizing state | Confirm original sequence; truncate uncommitted tails; short content is corruption; 6.2 |
| Build-file signing | Return checked output without persistent result lookup | Timeout/disconnect does not prove remote non-execution; retry original input; 7.6 |
| Materialization | Persist Creating first; persist Ready after final-directory/index validation | Query/retry same UID; repair Ready or requeue; failed result persistence cannot confirm draining; 8.9 |
| Release | Separate content, Prepared, current and Ready commits | Confirm same Build; activate only eligible records; do not infer latest from directory timestamps or let old Ready overwrite current; 9.5–9.6 |
| Deletion | Job 204 confirms completion; Build stop marker precedes cleanup; 202 means wait | Retry and retain upstream finalizers until confirmed; 10.3–10.4 |

### Concurrency and lifecycle invariants

Only one process may write a data directory. Job/Manager locks and deduplication sets protect in-process concurrency, not shared-storage replicas. Ordinary upload and RPM sealing do not hold a lock for their full duration: upstream must stop writers and drain input users before deletion. File signing has its own cancellation/drain path. See 10.1 for lock order and scope.

Hard links preserve already-linked content, not unopened inputs or metadata availability. Controllers determine deletion eligibility, cross-build dependencies and finalizers. Directory existence or deletion success is not business state; see 10.2.

Startup recovery is not a complete integrity audit. Completed content and historical Ready repositories are not all rehashed at startup. Distinguish storage errors from missing records; never hide corruption by deleting metadata and recreating records. Storage incident handling is described below.

## Security and operating boundaries

### Trust and access boundaries

Ordinary upload, log writes and sealing trust Gateway-validated Runner identity without querying current Job assignment. Build signing separately performs live Job/Project authorization. Public queries, downloads, SSE and active-log reads have no user authentication; internal management APIs currently have no Token check. Deployment must isolate trusted component networks. See 11.1 and Appendix A.

The service must exclusively control data-directory writes. Lexical path normalization and final-component checks cannot stop another process replacing parent directories; full directory-FD protection is unimplemented. Keep signing temporary data outside public downloads and credentials/content outside diagnostics. Section 11.2 distinguishes existing quotas from missing limits.

<a id="121-容量与性能模型"></a>

### Capacity and performance model

Limits are not capacity guarantees. Measure target concurrency and actual RPM distributions before deployment; these estimates are not benchmark results.

For 5,000 packages, one Job each, five RPMs including SRPMs per Job, expect about 25,000 RPMs. At 10 MiB each, original RPM content is approximately 244 GiB, excluding logs, indexes and workspaces. Retries, multiple specs and retained builds increase the total.

| Resource | Estimation and constraint |
|---|---|
| Long-lived content | Count unique bytes; materialization/releases hard-link final RPMs, so directory `du` totals cannot simply be added |
| Repository versions | Each version retains directory entries, RPM indexes and repodata; 50 near-complete versions may have 1.25 million RPM entries, without that many independent RPM inodes |
| Metadata/inodes | Artifact, Manifest/log metadata, indexes and repodata need separate files; blocks/inodes are reclaimed only after the last hard link and open reference disappear |
| Signing overhead | Keep original and final signed content, plus parallel temporary copies and failure residue; upload quotas do not describe total disk use |
| Peak disk | Retained data + uploads + active logs + materialization/release work + trash/quarantine; work cannot cross filesystems |
| Memory | Active tasks, repository/release path indexes, queues, auth cache and SSE; history loads on demand. Peaks include full concurrent RPM indexes, per-Job lists, log replay and command output |
| Concurrency | Default eight service-wide sealing workers; materialization creates no signing workers; release workers and createrepo_c consume additional resources |
| Startup | Scan historical metadata; recover incomplete logs from indexes; skip Completed log rehashing; temporary-upload cleanup and initial release-retention scan run in background |

At 2 KiB of JSON index per RPM, 25,000 entries require about 49 MiB before Go decoding, maps and temporary copies. Do not use that estimate as a 49 MiB process limit.

Benchmark idle operation, concurrent uploads/logs, overlapping materialization/publication, long log replay and restart with extensive history. Record throughput, P95/P99 latency, peak RSS, disk/inodes, fsync latency, queue time and startup-to-HTTP time. No verified QPS, startup deadline or SLA is claimed. Deployment selects alert thresholds and headroom from measurements.

<a id="122-可观测性与健康检查"></a>

### Observability and health checks

Use `klog/v2` structured key/value logs to stderr. Failed HTTP requests record method, route template, status, error code, duration and available Project, Job, Build and repositoryUID identifiers. Use InfoS for 4xx and ErrorS for 5xx/panics. Do not log high-frequency successful upload/finalization requests. Background materialization, release, activation, persistence, deletion and signing failures use ErrorS with resource identity; correlate with APIs and durable records.

Never log Tokens, headers, query strings, request bodies, raw command output or panic values. Extract safe filesystem operations, system errors, timeouts and exit codes; unknown errors log their type rather than potentially sensitive text. `/metrics` exposes file-signing metrics; upload, log, queue and capacity metrics remain pending.

Support `--v`, `--vmodule` and `--logtostderr`. Startup/normal shutdown use InfoS, failures ErrorS; flush klog before exit. klog does not redact automatically: do not pass unfiltered raw errors.

File-signing audit includes requestID, Project, Job UID, Runner, type, keyName, input/output digests, duration and stable error codes. At `--v=2`, emit `File signing request started` on handler entry, before authorization/body receipt/completion. Detailed completion audit follows successful authorization, metadata validation and admission. Default verbosity omits frequent successes. Unified request logging emits one `File signing request failed` for every failed request, including pre-admission failures, timeout, cancellation and response transmission failures. On disconnect, recorded HTTP status may remain 200; inspect the error code.

Metrics are `ebs_file_signing_active`, `ebs_file_signing_busy_total`, `ebs_file_signing_failures_total`, `ebs_file_signing_cleanup_failures_total`, and `ebs_file_signing_duration_seconds` grouped by type. Do not label metrics with high-cardinality Job/file names. Disabled signing does not affect readyz; invalid enabled configuration prevents startup. Temporary remote outages surface through task errors and metrics without disabling RPM, log or download APIs.

```text
GET /healthz   # always 200 after HTTP starts listening
GET /readyz    # always 200 after HTTP starts listening
```

Required upload/log/repository recovery and signing initialization happen before HTTP listens, so probes cannot connect during that work. Completed log content is not revalidated. Expired-upload cleanup and initial historical-release retention run asynchronously; readiness does not wait for them. After listening, neither probe continuously checks storage, current pointers or worker health, and neither switches state for shutdown. A readyz 200 does not establish healthy business dependencies.

<a id="123-备份恢复与磁盘故障"></a>

### Backup, restore and disk failures

Back up the entire dataDir at one consistent point: Job `.artifacts/`, `.manifest.json`, `.seal.json`; repository `history/{buildName}/.records/`, `releases/.records/`; Project `.stopped/`; content, active-log indexes, repository/release indexes, current links and unfinished-task directories. Metadata-only or repositories-only backups cannot restore complete state. Back up configuration, verification public keys and signing credentials separately under deployment security policy, outside public downloads.

There is no online backup barrier or worker-drain guarantee. Stop incoming requests, stop the service and confirm process exit before taking a filesystem snapshot or a backup preserving hard links, symlinks and permissions. Copying live directories sequentially is not a consistent backup. Restore to a single writer with the same layout/permissions and matching signing configuration. After recovery, sample downloads, Manifests, process repositories and stable endpoints before restoring traffic. Measure RPO from backup frequency and RTO from recovery scans.

On full/read-only disks, even Failed metadata may not persist; the last durable record remains authoritative. Pause new writes, reclaim confirmed-safe space or repair storage, then query or idempotently retry original work. Do not delete unknown work directories, current releases or sole inputs. Section 10 defines cleanup; TTL does not promise automatic disk-full recovery.

Corrupt metadata may prevent startup. Preserve evidence and restore a consistent backup or repair explicitly scoped objects. Do not delete metadata and infer the latest version by scanning directories. Skipping full historical Ready validation is not proof of corruption detection; integrity audits are separate operational work.

### Upgrade, shutdown and rollback

Never run old and new processes as concurrent writers to the same dataDir. Shutdown first stops file signing, then performs bounded HTTP shutdown and closes modules. This does not guarantee service-wide worker draining, all results persisted, or shutdown readiness transitions. Deployment must stop new requests/upstream submissions, confirm old-process exit and retain a consistent cold backup. Recover unfinished tasks from durable records.

| Area | Upgrade/rollback prerequisite |
|---|---|
| APIs and callers | Verify Runner, Controller and Gateway requests, responses and errors for upload, sealing, logs, signing and management; startup success alone does not establish compatibility |
| Durable formats | Records write schemaVersion=1 but reads do not reject by version. This does not guarantee an old binary understands new fields, states or layouts. Unsupported-version rejection/isolation remains pending; validate existing data and incomplete-task recovery |
| RPM keys/configuration | Preserve configuration matching frozen fingerprints. Changes may cause SigningConfigurationChanged; do not replace inputs or skip signing to proceed |
| File-signing client/scripts | Success recognition depends on a fixed client version. Revalidate output format and EFI/KO/IMA results, Runner proxy and default Script adaptation when upgrading; RPM validation is not a substitute |
| Downgrade | Old-version compatibility with new writes has not been fully validated. Do not promise direct downgrade. If compatibility is unproven, stop writes and restore matching binaries, configuration, credentials and the pre-upgrade backup; deployment must assess loss of post-backup writes |

Service rollback differs from release-version activation. There is no independent publication rollback API; replaying historical Ready requests must not switch current, and choosing the newest directory manually does not replace recovery.

Acceptance must cover existing-data reads, incomplete upload/seal/log/repository/release recovery and restoration with matching versions. These are pending validation requirements, not completed compatibility tests. Deployment commands belong in the [Kubernetes deployment guide](../../../deploy/kubernetes/README.md).

## Detailed reference and acceptance

This English edition covers the overview, data models, upload/sealing, live logs, API matrix and configuration. The remaining numbered protocol references use the Chinese sections below until their English translation is published; protocol semantics are unchanged.

| Reference in this edition | Published detailed contract |
|---|---|
| 7.x: build-file signing | [Chinese 19.x](../../zh/design/artifact-manager.md#十九构建阶段文件签名) |
| 8.x–9.x: materialization and publication | [Chinese 8.x](../../zh/design/artifact-manager.md#八rpm-仓库物化), [9.x](../../zh/design/artifact-manager.md#九正式发布) |
| 10.1: locking | [Chinese 3.3](../../zh/design/artifact-manager.md#33-并发与锁模型) |
| 10.2–10.4: lifecycle and deletion | [Chinese 13](../../zh/design/artifact-manager.md#十三清理与保留), [13.1](../../zh/design/artifact-manager.md#131-job-数据同步删除), [13.2](../../zh/design/artifact-manager.md#132-按-build-删除过程仓和发布仓) |
| 11: authentication and quotas | [Chinese 11](../../zh/design/artifact-manager.md#十一上传-token-校验), [12](../../zh/design/artifact-manager.md#十二配额与安全) |
| 12.4: acceptance | [Chinese acceptance matrix](../../zh/design/artifact-manager.md#验收矩阵) |
| 13: capability status | [Chinese limitations and follow-up](../../zh/design/artifact-manager.md#十八当前限制与后续工作) |
| B: request/response types and errors | [Chinese Appendix B](../../zh/design/artifact-manager.md#附录-b公共请求响应与错误参考) |

The following sections retain protocol numbers. Complete structures, request examples, error cases and configuration are collected here; the overview does not replace these contracts.

### 4. Data models and storage layout

This section defines artifact/log records. Repository and release models are in 8.5 and 9.2; shared request/response types are in Appendix B.

#### 4.1 File ownership and storage layout

The upload layer associates content with a Job execution. Project and jobName come from the URL and determine content directories, Manifest and log stream. Runner Token authenticates writes; Artifact records contain file information, not Project, JobName or RunnerName.

The service generates storage keys:

```text
artifacts/{project}/jobs/{jobName}/{safeRelativePath}
```

Lexically normalize relativePath into safeRelativePath under 4.6. A Job has unique safeRelativePaths; an existing path may return its Artifact only for an idempotent retry with matching metadata.

Under `--data-dir`, receive content in `artifacts/{project}/jobs/{jobName}/.uploads/{artifactID}.tmp`, then atomically rename on the same filesystem. Ordinary path operations and some final-component checks are used; full directory-FD traversal is not implemented. Parent symlinks and check/use races require hardening. Untrusted processes must not modify the directory tree.

Artifact, log and Manifest metadata are grouped per Job, including Artifacts generated by log finalization:

```text
${dataDir}/artifacts/{project}/jobs/{jobName}/
├── .uploads/
│   └── {artifactID}.tmp            # temporary upload content
├── packages/                       # original RPM content, including src.rpm
├── logs/
│   ├── combined.log                # live content, renamed to container.log on finalization
│   ├── container.log               # finalized log
│   ├── .combined.index.jsonl        # chunk index for recovery/replay
│   └── .combined.json               # log-stream state
├── .signed/
│   └── {artifactID}.rpm            # verified signed copy
├── .signing/                       # temporary signing work files
├── .quarantine/
│   └── {artifactID}.corrupted       # quarantined corrupt content
├── .manifest.json                  # Job upload manifest
├── .seal.json                      # frozen inputs/recovery progress; removed after sealing
└── .artifacts/
    └── {artifactID}.json            # artifact metadata
```

Reserve these internal paths, descendants and corresponding atomic-write temporary names from ordinary uploads:

| Path | Purpose and access |
|---|---|
| `.artifacts/`, `.uploads/` | Metadata and temporary uploads by Project, JobName, artifactID |
| `.manifest.json`, `.seal.json` | Final manifest and recovery progress; query Manifest through API; remove checkpoint after success |
| `.signing/`, `.signed/` | Private copies with independent inodes and verified final RPMs; only sealed Manifests expose them |
| `.quarantine/` | Corrupt Pending content found during recovery; no download |
| `logs/combined.log`, `logs/container.log`, `logs/.combined.json`, `logs/.combined.index.jsonl` | Log content, index and state; `logs` cannot itself be a file; other log files can be ordinary uploads |

Hidden metadata is neither listed nor downloadable as an Artifact. Downloads resolve records, not arbitrary Job directory files. Signing preserves originals; the final Manifest selects originals or `.signed/{artifactID}.rpm` for download/materialization (5.2.1). Repository layout is in 8.4; signing temporary storage in 7.4.

Metadata is addressed directly by Project/JobName/artifactID, without global Artifact, ownership or idempotency indexes. Queries, quotas, path conflicts and retry checks read only the current Job's `.artifacts/`; sealing and materialization read IDs referenced by Manifests. Records live only for the call, with Job locking around reads/writes and check-then-write operations.

Startup scans `.artifacts/` and `logs/`, reads Artifact and `.combined.json` metadata, performs recovery and releases records. It skips other content/nested directories and does not retain history. Manifests load on demand rather than at startup.

Check Manifest/seal records under the Job lock before receiving and committing content. Frozen inputs reject new or completing uploads; identical already-Completed uploads retain their original receipt. Only missing files mean absent records; corrupt JSON, ownership mismatch and I/O errors block writes. Manifest GET returns 404 before successful sealing and a storage error on read failure, never an empty manifest.

Persist metadata through temporary-file fsync, atomic rename and parent-directory fsync, under the single-writer assumption. RPM paths use `packages/{fileName}` (for example `packages/kernel-6.6.rpm`); logs use `logs/`.

Structures describe persisted fields and JSON contracts, not required wrapper types. Implementations may add nonserialized locks, file handles and indexes without changing durable semantics. Request JSON rejects unknown fields; durable-read validation is defined in 4.6.

```go
type Timestamp = time.Time // JSON uses RFC3339Nano UTC, for example 2026-08-12T02:30:00.123Z

type ArtifactCategory string

const (
	ArtifactCategoryArtifact ArtifactCategory = "artifact"
	ArtifactCategoryLog      ArtifactCategory = "log"
)

type ArtifactState string

const (
	ArtifactPending   ArtifactState = "Pending"
	ArtifactCompleted ArtifactState = "Completed"
	ArtifactFailed    ArtifactState = "Failed"
)
```

#### 4.2 Artifact

```go
type Artifact struct {
	SchemaVersion  int              `json:"schemaVersion"`
	ID             string           `json:"id"`
	Category       ArtifactCategory `json:"category"`
	FileName       string           `json:"fileName"`
	RelativePath   string           `json:"relativePath"`
	ContentType    string           `json:"contentType,omitempty"`
	Size           int64            `json:"size"`
	SHA256         string           `json:"sha256"`
	StorageKey     string           `json:"storageKey"`
	IdempotencyKey string           `json:"idempotencyKey,omitempty"`
	State          ArtifactState    `json:"state"`
	Failure        *FailureInfo     `json:"failure,omitempty"`
	CreatedAt      Timestamp        `json:"createdAt"`
	UpdatedAt      Timestamp        `json:"updatedAt"`
	CompletedAt    *Timestamp       `json:"completedAt,omitempty"`
}
```

| category | Meaning |
|---|---|
| `artifact` | RPMs, repositories, ISOs and other build outputs |
| `log` | Complete log files |

Only these categories are accepted; others return `422 UnsupportedArtifactCategory`.

```text
New request -> Pending -> Completed
             |
             +----> Failed
Failed -> Pending (retry with identical upload metadata)
```

Pending remains the state while receiving content. If final content is committed before metadata completion, retry/startup recovery repairs Completed (5.1.2). Only Completed Artifacts are publicly downloadable.

ID, path, size, digest, StorageKey, IdempotencyKey and upload-layer Job ownership are immutable. The service sets IdempotencyKey only for ordinary uploads, not log-finalization Artifacts. Size is nonnegative; SHA256 is 64 lowercase hexadecimal digits without `sha256:`. FileName is display-only and is not currently checked against the last RelativePath component. Only the service generates StorageKey; callers cannot assign it, and normal lists do not use it to construct local paths.

#### 4.3 JobUploadManifest

A local manifest describes the complete file set for one Job, without adding an API Server resource. Artifact Completed confirms original upload integrity; JobUploadManifest Completed confirms all files are available and deployment-required RPM signing/verification has succeeded.

```go
type ManifestState string

const ManifestCompleted ManifestState = "Completed"

type ManifestFile struct {
	ArtifactID   string           `json:"artifactID"`
	RelativePath string           `json:"relativePath"`
	Category     ArtifactCategory `json:"category"`
	Size         int64            `json:"size"`
	SHA256       string           `json:"sha256"`
	Required     bool             `json:"required"`
}

type JobUploadManifest struct {
	SchemaVersion      int            `json:"schemaVersion"`
	Project            string         `json:"project"`
	JobName            string         `json:"jobName"`
	RunnerName         string         `json:"runnerName"`
	Files              []ManifestFile `json:"files"`
	Digest             string         `json:"digest,omitempty"`
	UploadDigest       string         `json:"uploadDigest"`
	SigningFingerprint string         `json:"signingFingerprint,omitempty"`
	State              ManifestState  `json:"state"`
	Failure            *FailureInfo   `json:"failure,omitempty"`
	CreatedAt          Timestamp      `json:"createdAt"`
	UpdatedAt          Timestamp      `json:"updatedAt"`
	CompletedAt        *Timestamp     `json:"completedAt,omitempty"`
	ExpiresAt          *Timestamp     `json:"expiresAt,omitempty"`
}
```

```text
No manifest -> validate/freeze uploads -> optional signing/verification -> atomically commit Completed
Completed -> Completed (idempotent request with identical original uploads)
```

At most one Manifest per `(project, jobName)` reaches Completed. Files cannot be added, removed or replaced afterward. See 5.2 for validation and replay.

`uploadDigest` covers the original upload set for Runner replay/unknown-outcome confirmation; `digest` covers final files. Both use the same canonicalization below and are equal without signing. `signingFingerprint` is the full deployment public-key fingerprint frozen with inputs, empty when disabled, and never caller-selected. RPM sizes/digests describe signed content; other entries retain upload values. IDs, paths, categories and required flags remain unchanged. Original Artifact metadata/receipts remain the upload-idempotency basis.

Files is nonempty, persisted sorted by relativePath, with unique artifactID and relativePath. Invalid inputs do not freeze the set; callers may upload missing files and retry. Signing failure after freezing retains recovery records but publishes no Manifest. Only Completed Manifests exist; absence does not prove an earlier completion request was cancelled.

Encode each digest input as UTF-8, numbers as decimal without leading zeros and booleans as `true/false`:

```text
artifact-manifest-v1\n
relativePath\0artifactID\0category\0size\0sha256\0required\n
...
```

Digest and UploadDigest use `sha256:<64 lowercase hexadecimal digits>`.

#### 4.4 LogStream

```go
type LogStreamState string

const (
	LogOpen       LogStreamState = "Open"
	LogFinalizing LogStreamState = "Finalizing"
	LogCompleted  LogStreamState = "Completed"
	LogFailed     LogStreamState = "Failed"
)

type LogChunkRecord struct {
	Sequence    int64  `json:"sequence"`
	StartOffset int64  `json:"startOffset"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type LogStream struct {
	SchemaVersion  int            `json:"schemaVersion"`
	Project        string         `json:"project"`
	JobName        string         `json:"jobName"`
	RunnerName     string         `json:"runnerName"`
	Stream         string         `json:"stream"`
	State          LogStreamState `json:"state"`
	NextSequence   int64          `json:"nextSequence"`
	CommittedBytes int64          `json:"committedBytes"`
	ArtifactID     string         `json:"artifactID,omitempty"`
	FinalSize      *int64         `json:"finalSize,omitempty"`
	FinalSHA256    string         `json:"finalSHA256,omitempty"`
	Failure        *FailureInfo   `json:"failure,omitempty"`
	CreatedAt      Timestamp      `json:"createdAt"`
	UpdatedAt      Timestamp      `json:"updatedAt"`
	CompletedAt    *Timestamp     `json:"completedAt,omitempty"`
}
```

Only `combined` is supported initially; NextSequence and CommittedBytes start at zero. LogChunkRecord persists in an append-only JSON Lines index rather than being rewritten inside LogStream JSON. Sequences and offsets are contiguous; StartOffset+Size cannot exceed CommittedBytes.

Each index line is one compact JSON object ending in a single newline, without blank lines, comments or multiline objects:

```jsonl
{"sequence":0,"startOffset":0,"size":1024,"sha256":"a1b2..."}
{"sequence":1,"startOffset":1024,"size":2048,"sha256":"c3d4..."}
```

Field order is not contractual. Parse named fields and reject unknown ones. sha256 is the decompressed chunk's 64-digit lowercase digest. Append only; never update an existing record in place.

#### 4.5 Upload idempotency

The idempotency key is stored in Artifact metadata, not a separate record. Under the Job lock, scan that Job's metadata for idempotencyKey. One scope/key identifies at most one Artifact, including after restart.

Retries must match category, fileName, normalized relativePath, contentType, size and sha256. Multipart boundaries, header order and content bytes are not compared at this stage.

Hold the `(project,jobName)` Job lock when creating Pending and persist metadata before reading content. Only one concurrent request for a scope/key may start receipt. Failed preserves its key and permits whole-file retry with identical metadata using the same Artifact ID.

#### 4.6 Common formats and validation

| Field | Constraint |
|---|---|
| schemaVersion | Always writes 1; durable reads currently reject neither unsupported versions nor unknown fields |
| id | Server-generated; Artifact is `art_` plus lowercase hex encoding of 16 random bytes |
| project, jobName | 1–128 bytes; letters, digits, `-`, `_`, `.` only; not `.` or `..` |
| runnerName | From authenticated Gateway identity, never the request body |
| relativePath | Reject absolute paths, backslash, NUL, CR, LF; after Clean cannot be `.`, `..` or start `../`; at most 1024 bytes; normalize empty components and resolvable `..` |
| fileName | Nonempty, at most 255 bytes |
| contentType | Display-only, not trusted type information; no separate length check currently |
| size, offset | Nonnegative int64, subject to deployment quotas |
| File SHA-256 | 64 lowercase hex digits; Manifest digest adds `sha256:` |
| idempotencyKey | Nonempty, at most 128 bytes, unique in scope; no additional character/whitespace checks |

Updates must preserve immutable fields and validate state transitions. Failure records must not contain Tokens, file content, absolute local paths or sensitive signing material.

<a id="六上传-api"></a>

### 5. Upload, sealing and download

The Artifact API has a separate prefix:

```text
/artifacts/v1
```

#### 5.1 Upload an Artifact

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts
Authorization: Bearer <runner-token>
Idempotency-Key: <uuid>
Content-Type: multipart/form-data; boundary=...
```

Send exactly two ordered form-data parts: `metadata` first, with application/json and UploadArtifactMetadata; then `file`, with application/octet-stream.

```json
{
  "category": "artifact",
  "fileName": "kernel-6.6.rpm",
  "relativePath": "packages/kernel-6.6.rpm",
  "contentType": "application/x-rpm",
  "size": 183746291,
  "sha256": "d6f4..."
}
```

Success returns UploadArtifactResponse:

```json
{
  "artifact": {
    "id": "art_01...",
    "state": "Completed",
    "relativePath": "packages/kernel-6.6.rpm",
    "size": 183746291,
    "sha256": "d6f4..."
  }
}
```

Authenticate Runner, validate metadata/quotas, then register Pending, stream and commit under 5.1.2. Ordinary upload has no progress, resume or abort API. Runner retains its file and retries the entire content with the same Idempotency-Key. Failures must follow the commit boundary, not indiscriminately delete final content.

Project/JobName from the containing directory, idempotencyKey and upload metadata define the scope. Matching metadata with a Completed record returns the original result; an active upload returns `409 UploadInProgress`; previous failure/interruption allows cleanup of old temporary content and whole-file retry. Different metadata with the same key returns `409 IdempotencyConflict`.

Returning Completed does not require consuming all duplicate request bytes. Runner may accept early closure of its send pipe after validating the successful receipt. Back off using the original key/metadata for UploadInProgress; other 409s are not uniformly retryable. See [Runner 8.3.4 and 8.5](../../zh/design/runner.md).

##### 5.1.1 Multipart parsing limits

- Exactly one metadata part followed by one file part; no extra, duplicate or nested multipart parts. Authorization, metadata, quotas and idempotency are checked before reading file content.
- Metadata must be application/json, reject unknown fields/trailing JSON, and fit `--max-metadata-size`.
- File must be application/octet-stream. Multipart filename is for protocol compatibility and cannot override metadata.fileName.
- Header counts, line lengths and total header bytes use Appendix C's internal limits. Reject duplicate Content-Disposition and NUL/CR/LF in headers.
- MaxBytesReader caps the request at `max-file-size + max-metadata-size + 1 MiB`. Read at most declared size plus one byte, then verify size/digest. Error classes are in B.4.
- Total Content-Length is optional; actual streamed bytes determine validity. Zero-byte file content is allowed, but final size must exactly match metadata.size.
- Create temporary files exclusively with a server-generated Artifact ID. Never overwrite an existing temporary file or construct a disk path from a client filename.
- Header-read timeout is 10 seconds. `--upload-timeout` sets a handling-context deadline, but there is no independent body-read deadline to guarantee interruption of blocked io.Copy. Minimum-rate enforcement is unimplemented.

Invalid part order, format or headers return `400 InvalidMultipartRequest`. Invalid metadata decoding/fields return `422 InvalidArtifactMetadata`. File-read errors, size/digest mismatch or parts after file return `422 ArtifactChecksumMismatch`, not a blanket 413.

##### 5.1.2 Recoverable commit order

This is not a multi-file atomic transaction. The final-content rename is the content commit point:

1. Under the Job lock, check `(project,jobName,idempotencyKey)` and atomically persist Pending with metadata/final StorageKey to block duplicates; release the lock (10.1).
2. Exclusively create `.uploads/{artifactID}.tmp`; stream while calculating size and SHA-256.
3. Validate and fdatasync temporary content.
4. Reacquire the Job lock, check Manifest, rename to final StorageKey if allowed, then fsync its parent directory.
5. Atomically persist Completed and CompletedAt, then fsync the metadata parent directory.
6. Release the lock and return success.

After step 4, never delete final content on failure. Return a retryable error; same-key retry/startup recovery completes metadata. Before step 4, close/delete temporary content and mark Failed, allowing identical-metadata whole-file retry.

Startup reads each record but checks content only for Pending Artifacts with an idempotency key; Completed/Failed records are released without rehashing.

| Recovery state | Action |
|---|---|
| Pending + temporary content | Remove temporary content, mark Failed, allow identical-metadata retry |
| Pending + final content | Stream-verify size/digest; repair Completed if valid, otherwise quarantine content and persist Failed/Corrupted |
| Temporary content only | Delete after temporary-upload-ttl |

Completed replay must still validate final content rather than trust the state alone. Full historical auditing does not block startup; quarantined content is handled by background audit or administrators.

<a id="62-提交并完成-job-上传清单"></a>

#### 5.2 Submit and complete a Job manifest

After uploading all individual files, Runner submits:

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete
Authorization: Bearer <runner-token>
Content-Type: application/json
```

```json
{
  "files": [
    {
      "artifactID": "art-01...",
      "relativePath": "packages/kernel-6.6.rpm",
      "category": "artifact",
      "size": 183746291,
      "sha256": "d6f4...",
      "required": true
    }
  ]
}
```

Sizes/digests always come from original upload receipts; Runner does not predict signed digests. Under the Job lock, validate:

1. Runner Token remains valid; URL Project/Job select the directory, and any existing Manifest belongs to it.
2. Paths are unique and each Artifact ID resolves in this Job's `.artifacts/`; Artifact itself has no project/jobName fields.
3. Every listed Artifact is Completed; no upload is still committing.
4. Paths, sizes and SHA-256 match records.
5. No different Manifest has completed this Job.

Compute uploadDigest under 4.3, freeze input and signing fingerprint, then sign/commit under 5.2.1. The request waits synchronously and returns 200 only after Completed is persisted. There is no early sealing success, independent signing endpoint or Runner signing switch. Without RPMs or enabled signing, perform ordinary sealing directly.

Completed same-input requests return the existing result without signing again; changed input returns `409 ManifestConflict`. An active same-input request returns `409 ManifestInProgress`, retryable=true and Retry-After: 5. Full signing queue returns `503 SigningBusy` with the same retry advice. Project/Job name is the idempotency scope; no extra key is introduced. Caller retries remain bounded by its overall post-processing deadline.

```json
{
  "state": "Completed",
  "artifactCount": 1,
  "digest": "sha256:final-content-digest",
  "uploadDigest": "sha256:original-upload-digest",
  "signingFingerprint": "<configured-full-public-key-fingerprint>"
}
```

After completion, forbid creating or completing new uploads. This is the only Job-set sealing boundary; scanning currently uploaded Artifacts cannot prove upload completion.

##### 5.2.1 Signing, commit and recovery

1. Atomically persist `.seal.json` with canonical original inputs, uploadDigest, fingerprint and completed files' final sizes/digests. It is an internal recovery record, not an alternative Manifest. One frozen input set per Job; retries cannot replace inputs or keys.
2. Release the Job lock. Sign binary RPMs/SRPMs with category=artifact under packages/ and case-insensitive `.rpm` extension. Other files/logs are not signed; malformed RPMs fail explicitly. Log-only manifests do not invoke signing.
3. Stream-validate originals, make private copies with independent inodes, sign, verify and confirm the full fingerprint. Verify unchanged NEVRA, architecture, source spec, Provides and Requires. Calculate final size/digest. Signed copies remain subject to file/Job quotas and are not buffered whole.
4. Fsync successful copies and commit without overwrite into `.signed`, then atomically record progress. Reuse existing copies only after signature, identity and digest verification. Missing/corrupt recorded copies fail rather than being re-signed/replaced. Existence alone is not success; never sign a committed copy in place.
5. Reacquire the Job lock, verify frozen inputs/fingerprint/final files and atomically write `.manifest.json`: the sole publication point. Before it, signed copies are neither public nor materializable; afterward they are immutable. Preserve original Artifacts for upload retry checks. Completion and GET expose the same uploadDigest/final digest.
6. Timeout, disconnect, cancellation or crash leaves outcome unknown. Runner GETs the unique Manifest; only Completed with matching uploadDigest confirms success. On 404, retry the original request; do not compare signed digests to original local files. Duplicate requests do not create another signing task set.
7. Restart does not retain historical Manifests in memory. Same-input completion reads seal progress on demand; committed Manifest takes precedence. Verify and record copies committed before progress persistence; rebuild uncommitted temporaries. A changed frozen/current fingerprint returns `503 SigningConfigurationChanged`, retryable=true, until matching configuration is restored; do not change signing policy.

Commands do not hold Store's global lock. A service-wide pool defaults to eight workers and a bounded queue of 100 file tasks; dispatch according to capacity, not a full pool per Job. Queue time counts toward the completion-request deadline but not a per-RPM signing timeout. upload-timeout bounds one sealing request; Runner's overall post-processing deadline bounds repeated requests. Shutdown cancels active signing and preserves recovery records without depending on a final exit-time write.

| Failure | Handling |
|---|---|
| Original manifest mismatch | 422 ArtifactMismatch; do not freeze; upload missing files and retry |
| Invalid RPM/signature/identity | 422 PackageMetadataInvalid, SignedPackageVerificationFailed or SignedPackageMetadataMismatch; no automatic retry or Manifest commit |
| Backend/command timeout/transient I/O/disk shortage | 503 SigningBackendUnavailable, StorageError or InsufficientStorage; retryable=true; preserve inputs/verified copies |
| Signed content exceeds quota | 413 ArtifactLimitExceeded; no Manifest and no unsigned fallback |

Signing does not rewrite the business execution result, but Runner marks the Job failed under existing rules if sealing cannot be confirmed before its post-processing deadline. Success removes seal progress/temporaries, not signed files referenced by the final Manifest. Failure retains originals, verified copies and progress. Unrecorded successful temporaries are cleaned on request exit; crash leftovers on the next recovery for that Job. No new Artifact/Manifest TTL is added. Deletion follows 10.3; existing repository hard links survive source deletion.

##### 5.2.2 Signing backends

Deployment alone selects disabled (default), local-gpg or signatrust. Job, Project, Runner and completion requests cannot select backend, program or key. This does not sign repomd.xml, updateinfo or arbitrary code files.

Local mode uses fixed `rpmsign --resign`. Private keys/passphrases remain accessible to the service, not a separate isolation boundary. Mount keys with restricted permissions; obtain passphrases through protected files/agents, never command arguments, ordinary environment variables or logs. Signatrust uses `--file-type rpm --key-type pgp` with deployment-fixed endpoint, TLS credentials and key-name; remote infrastructure owns private keys, but RPM transmission still incurs network traffic. Both modes use argument arrays, restricted environments and timeouts, never shell-command interpolation.

`--release-public-key` supplies verification material. Reject invalid startup configuration; verify outputs and full fingerprints. Freeze fingerprints at sealing, not backend names; implementations can switch with the same fingerprint. Rotate keys after in-flight Builds finish. Cross-key inheritance requires a full build from an empty base repository. See 8.7.1.

<a id="63-查询-job-上传清单"></a>

#### 5.3 Query a Job manifest

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/manifest
```

Return the unique Manifest's state, final files, uploadDigest, digest and fingerprint. Materialization consumes only Completed; RpmRepo Controller does not pre-query this API or store digests. Runner confirms original intent via uploadDigest; other consumers use final file metadata. Never read private metadata files directly.

#### 5.4 Query Job artifacts

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts
```

List all Completed Artifacts, optionally filtered by category; ordering and structure are in B.1. For sealed Jobs, project the Manifest: signed RPMs retain IDs/logical paths but use final size/SHA-256; other files remain unchanged. Before sealing, original Completed uploads remain readable but are not yet sealed inputs. Upload replay always returns the original receipt, unlike the final download projection.

#### 5.5 Download files

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content
```

Support Range, ETag, If-None-Match and Content-Disposition. Stream content without whole-file buffering. After sealing, the same signed-RPM URL reads the final `.signed` file; length, ranges and ETag derive from it. Fix one content/metadata snapshot per request; do not mix original and signed sizes/digests. Missing/corrupt final files fail without unsigned fallback. Repository input reads use the same final-content selection.

Public query/download is an explicit policy. Deployment decides public-network exposure and enforces request-rate and download-bandwidth limits.

### 6. Live logs and recovery

#### 6.1 Final log files

Live container logs and final Job logs share one active body. After Runner finalizes, atomically move content, then commit Artifact and stream metadata separately to create a Completed log Artifact at `logs/container.log`. Runner need not upload the whole log again. This is not a cross-file transaction; see 6.2.6.

#### 6.2 Live logs

Use an append protocol independent of Artifact uploads. Initially one combined stream per Job merges stdout/stderr in Runner capture order, identified by `(project,jobName,stream)`.

```text
Open -> Finalizing -> Completed
```

Pre-finalization sequence/size/digest validation errors do not mark Failed. Recovery completes Finalizing with valid final content, or restores Open when active content remains. Corrupt incomplete indexes/content become Failed/Corrupted. Completed history is not rechecked or rewritten at startup (6.2.6).

Use the Job layout in 4.1. `.combined.index.jsonl` persists sequence, byte range and digest; `.combined.json` stores only a compact state/summary. Append to one active file, not permanent per-chunk files.

Read metadata on demand for queries, appends, replay and finalization, with validation/writes under the Job lock. Persist Open before the first append. In-memory recovery flags only mark interrupted writes; next access repairs from the index and removes the flag. Normal operations do not repeatedly scan the full index; Finalizing follows sealing recovery.

For reads, capture metadata and open content under the Job lock to avoid a rename-induced transient 404. Outside the lock, transmit only snapshot committedBytes. Replay similarly opens content/index under lock and reads at most snapshot nextSequence records, excluding later/uncommitted chunks. Open handles can finish reads through append, rename or deletion without holding the lock for network I/O. Remove empty SSE subscription entries when the last connection leaves.

Append commit order:

1. Append decompressed bytes to combined.log and fsync.
2. Append one complete newline-terminated JSON index record and fsync.
3. Write updated nextSequence, committedBytes and updatedAt to temporary summary, fsync, rename and fsync parent.
4. Acknowledge only after all steps succeed.

The index is authoritative for committed chunks; the summary is reconstructible state/progress. Truncate only content whose complete index record was not persisted. A durable index survives summary failure or lost acknowledgement: rebuild summary and confirm same-sequence retries by size/digest. See 6.2.6 for malformed index/short content.

##### 6.2.1 Append a log chunk

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks
Authorization: Bearer <runner-token>
Content-Type: application/octet-stream
Content-Encoding: identity | gzip
X-Log-Stream: combined
X-Log-Sequence: 100
X-Content-SHA256: <sha256-of-decompressed-content>
```

A request contains raw bytes for one sequence, optionally gzip-compressed. Sequences start at zero and increment by one per chunk, not line. X-Content-SHA256 covers decompressed bytes. Independently limit compressed request and decompressed body sizes; stop at the limit without a separate expansion-ratio check (11.2).

```json
{
  "stream": "combined",
  "acceptedSequence": 100,
  "nextSequence": 101,
  "committedBytes": 18743291
}
```

| Condition | Result |
|---|---|
| sequence == nextSequence | Verify, append, persist, return 200 |
| Earlier sequence, matching recorded digest | Idempotent 200, no duplicate append |
| Earlier sequence, different digest | 409 SequenceConflict |
| Later sequence | 409 SequenceGap with expected nextSequence |
| Already Completed | 409 LogAlreadyFinalized |
| URL/request/stored Job identity differs | 409 JobIdentityConflict |

Do not buffer out-of-order chunks. On SequenceGap, Runner retransmits from returned nextSequence. Keep sequence, size and SHA-256 for the last 1024 chunks for duplicate checks; older duplicates return 409, requiring status query and continuation from nextSequence.

Submit serially per stream and retain unacknowledged bytes. Unknown outcomes retry identical sequence/body. Handle 429/503 with Retry-After and exponential backoff. Runner defines flushing, buffering and spill-to-disk policy in its [design](../../zh/design/runner.md).

##### 6.2.2 Query log-stream status

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/status?stream=combined
Authorization: Bearer <runner-token>
```

```json
{
  "stream": "combined",
  "state": "Open",
  "nextSequence": 101,
  "committedBytes": 18743291,
  "updatedAt": "2026-08-12T10:30:00Z"
}
```

Runner queries on startup, reconnect or unknown outcomes and resumes from nextSequence. Retain unacknowledged logs locally. If requested sequence is no longer buffered/on disk, mark the Job's logs incomplete rather than inventing bytes and sealing.

##### 6.2.3 Read logs with SSE

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/stream?stream=combined&afterSequence=100
Accept: text/event-stream
Last-Event-ID: 100
```

```text
id: 101
event: log
data: {"encoding":"base64","content":"Li4u"}

event: complete
data: {"artifactID":"art-log-01","size":18743291,"sha256":"..."}
```

Event ID is chunk sequence. Resume precedence is Last-Event-ID header, afterSequence query, then the current latest sequence. Native EventSource cannot set the header initially, so use afterSequence to connect historical reads to live streaming. Automatic reconnect supplies the last received ID, which must override a stale query parameter. Always start with the next sequence.

Without a position, send only newly appended logs. Replay scans disk indexes and reads content by offset, not an in-memory ring. Positions outside the 1024-record window return 409 ReplayWindowExceeded; fetch active content and reconnect. Start with `retry: 2000`.

SSE is display-only, not persistence confirmation. Use bounded queues and disconnect slow consumers on overflow so they can resume without blocking Runner writes. Send comment heartbeats, recommended every 15 seconds. Disable proxy buffering/caches with headers such as Cache-Control: no-cache, no-transform and X-Accel-Buffering: no.

Active-content API:

```http
GET /artifacts/v1/projects/{project}/jobs/{job}/logs/content?stream=combined
Range: bytes=<start>-<end>
```

Read only committedBytes; support Range, ETag and If-None-Match. Capture snapshotCommittedBytes and snapshotNextSequence together; never obtain a newer sequence after reading the body.

```http
X-Log-State: Open | Completed | Failed
X-Log-Next-Sequence: 101
X-Committed-Bytes: 18743291
X-Artifact-ID: art-log-01
```

Return X-Artifact-ID only after finalization. The endpoint continues serving the same body/headers after completion, without redirects requiring a different UI flow. Final Artifact download remains separate.

##### 6.2.4 Log client integration

The current Web UI polls a trailing Range; see [frontend log design](../../zh/design/frontend.md#八实时日志与产物). Clients may use SSE as follows:

1. Read a Range snapshot and save X-Committed-Bytes and X-Log-Next-Sequence minus one; do not open SSE for Completed.
2. Use that sequence as afterSequence, advance by event IDs, Base64-decode bytes, track offsets and stream-decode UTF-8 across chunks.
3. If replay expires, close SSE, fill the gap via Range from the saved byte offset, then reconnect with the new snapshot sequence. Do not rely on native EventSource exposing a 409 response body.
4. On complete, flush the decoder and close; download complete logs through the Project/Job/Artifact content URL.

##### 6.2.5 Finalize logs

After execution ends and all chunks are acknowledged:

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete
Authorization: Bearer <runner-token>
Idempotency-Key: <jobName>-log-complete
Content-Type: application/json
```

```json
{
  "stream": "combined",
  "lastSequence": 100,
  "size": 18743291,
  "sha256": "..."
}
```

Under the Job lock (10.1):

1. Revalidate Runner Token signature, expiry and type=runner.
2. Require nextSequence == lastSequence+1 without gaps.
3. Match committed bytes to size and stream-recompute full SHA-256.
4. Persist a Pending log Artifact at logs/container.log and Finalizing stream referring to it, then atomically move active content to final StorageKey.
5. Persist Completed Artifact, then Completed stream. These writes are not cross-file atomic; recover under 6.2.6.

```json
{
  "state": "Completed",
  "artifactID": "art-log-01...",
  "relativePath": "logs/container.log",
  "size": 18743291,
  "sha256": "..."
}
```

Repeated completion returns the same Artifact. A different lastSequence/size/digest for the same idempotent completion or completed stream returns 409. The final log may enter JobUploadManifest; required status depends on Job type. Failure preserves active content/recoverable state instead of requiring a fresh full upload.

##### 6.2.6 Crash recovery and cleanup

Read/release metadata per stream at startup; do not retain historical LogStreams. Completed validates metadata identity only, without opening content/index, rehashing or rewriting terminal state for missing/corrupt content. Content requests report read errors on demand. Initial finalization and Finalizing recovery still verify integrity; operations owns historical audits.

For incomplete streams:

- Parse the index line by line. Remove an incomplete last JSON line or missing final newline and fdatasync; invalid JSON in the middle means Failed/Corrupted.
- Require contiguous sequences from zero, first startOffset=0 and each next offset equal to previous offset+size; otherwise Failed/Corrupted.
- Derive committedBytes from the last valid offset+size and nextSequence from last sequence+1; both zero for an empty index.
- Truncate excess body bytes and fdatasync. Shorter-than-index content is Failed/Corrupted; forbid append/finalization.
- For Open, rebuild inconsistent summary progress atomically from the index; terminal state/failure remains authoritative in `.combined.json`.
- Complete or revert Finalizing idempotently according to final Artifact metadata/content availability.

No automatic active-log expiry parameter exists. Explicit Job/OldJob deletion follows 10.3; TTL is not safe evidence for deleting running Jobs.

### Appendix A: API communication matrix

Paths below are received by Artifact Manager or Gateway. Frontend may use Nginx; proxy prefixes are not Artifact Manager API paths. Project/Job identify one Job.

| Caller → receiver | Method/path | Purpose | Current access |
|---|---|---|---|
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts` | Upload | Runner Bearer checked through Gateway |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/signatures` | Synchronous EFI/KO/IMA signing | Runner, current Job ownership, community eligibility |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}/jobs/{job}` | Live signing ownership/state | Runner Bearer, minimal fields |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}` | Live community eligibility | Anonymous, minimal fields |
| Monitoring → Artifact Manager | `GET /metrics` | Low-cardinality file-signing counters/durations | No Token; monitoring network only |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/manifest/complete` | Validate, sign under deployment policy, seal | Runner Bearer checked through Gateway |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/logs/chunks` | Append | Runner Bearer checked through Gateway |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/logs/complete` | Finalize | Runner Bearer checked through Gateway |
| Runner → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/status` | Query/resume | Runner Bearer checked through Gateway |
| Artifact Manager → Gateway | `POST /auth/check` | Runner identity/expiry | Forward Runner Bearer; no separate service credential |
| RpmRepo Controller → Artifact Manager | `POST /internal/v1/projects/{project}/builds/{buildName}/repositories` | Materialize | No Token; trusted component network |
| RpmRepo Controller → Artifact Manager | `GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}` | Query | No Token; trusted component network |
| RpmRepo Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories` | Delete Build process versions (10.4) | No Token; trusted component network |
| Job Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/jobs/{job}` | Synchronous Job data cleanup (10.3) | Trusted business cleanup caller; same internal-auth boundary |
| RpmRepo Controller → Artifact Manager | `POST /internal/v1/projects/{project}/builds/{buildName}/releases` | Publish | No Token; trusted component network |
| BuildInfo Controller → Artifact Manager | `GET /repositories/{project}/{arch}/repodata/repomd.xml` | Confirm stable entry before single dispatch (9.3) | Public read, no Gateway auth |
| RpmRepo Controller → Artifact Manager | `GET /internal/v1/projects/{project}/builds/{buildName}/releases` | Query release | No Token; trusted component network |
| RpmRepo Controller → Artifact Manager | `DELETE /internal/v1/projects/{project}/builds/{buildName}/releases` | Delete release | No Token; trusted component network |
| Runner/UI/readers → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/manifest` | Manifest | Public read, no Gateway auth |
| Runner/UI/readers → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts` | Artifact list | Public read, no Gateway auth |
| Runner/UI/readers → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content` | Artifact content | Public read, no Gateway auth |
| Runner/UI/readers → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/content` | Active log content | Public read, no Gateway auth |
| Runner/UI/readers → Artifact Manager | `GET /artifacts/v1/projects/{project}/jobs/{job}/logs/stream` | SSE | Public read, no Gateway auth |
| Runner/build tools/readers → Artifact Manager | `GET /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}` | Process content | Public read, no Gateway auth |
| Runner/build tools/readers → Artifact Manager | `HEAD /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}` | Process metadata | Public read, no Gateway auth |
| Runner/build tools/readers → Artifact Manager | `GET /repositories/{project}/{arch}/{path...}` | Current release content | Public read, no Gateway auth |
| Runner/build tools/readers → Artifact Manager | `HEAD /repositories/{project}/{arch}/{path...}` | Current file metadata | Public read, no Gateway auth |
| Probe → Artifact Manager | `GET /healthz` | Liveness | No authentication |
| Probe → Artifact Manager | `GET /readyz` | Readiness | No authentication |

Sections 5–11 and Appendix B define payloads/errors. Component authentication for management is unimplemented: deployment restricts sources and controls public-read exposure. Signing remains synchronous and authenticated, unlike public artifact downloads.

### Appendix C: Configuration

This appendix defines service parameters; flow sections define behavior. Unlisted internal constants are not CLI options.

#### C.1 Service, authentication and uploads

Internal protocol constants: at most 16 headers per multipart part, 8 KiB per line, 32 KiB total headers; log deduplication and SSE replay windows 1024; SSE heartbeat 15 seconds.

| Flag | Recommended default | Meaning |
|---|---|---|
| `--listen` | `:8081` | HTTP bind address |
| `--gateway-url` | `https://ebs-gateway:8443` | Gateway public Token-check endpoint base |
| `--gateway-ca` | Empty | Optional CA; otherwise system roots |
| `--insecure-skip-verify` | `false` | Skip Gateway certificate checks only in controlled development |
| `--auth-cache-ttl` | `1h` | Maximum authentication cache lifetime |
| `--data-dir` | `/var/lib/ebs-artifacts` | Local persistent directory |
| `--upload-timeout` | `2h` | Upload/single sealing request context deadline including signing queue/execution; blocked-body enforcement remains incomplete |
| `--temporary-upload-ttl` | `24h` | Expiry threshold for post-startup background temporary cleanup |
| `--max-metadata-size` | `64KiB` | Maximum multipart metadata body |
| `--max-file-size` | `25GiB` | Per-file limit |
| `--max-job-size` | `100GiB` | Per-Job aggregate limit |
| `--log-chunk-size` | `256KiB` | Recommended/maximum decompressed chunk size |
| `--max-log-size` | `1GiB` | Per-Job live-log limit |
| `--shutdown-timeout` | `30s` | Active HTTP shutdown wait, not background-worker exit deadline |

Minimum upload rate, log rate and active-log expiry are not configurable implemented capabilities. Runner configures log flushing; RpmRepo Controller configures Jobs per materialization batch.

#### C.2 Process repositories and signing

signatrust-config is shared by RPM and build-file signing. Concurrency/timeouts are independent.

| Flag | Default | Meaning |
|---|---|---|
| `--createrepo-command` | `/usr/bin/createrepo_c` | Fixed executable |
| `--rpm-query-command` | `/usr/bin/rpm` | Fixed header-reading executable |
| `--createrepo-workers` | `min(8, CPU)` | Workers per generation |
| `--repository-workers` | `2` | Concurrent materializations |
| `--repository-queue-capacity` | `100` | Pending queue cap; overflow 429 |
| `--repository-timeout` | `30m` | One materialization deadline |
| `--repository-work-ttl` | `24h` | Inactive work-directory retention |
| `--rpm-signing-mode` | `disabled` | disabled/local-gpg/signatrust; enabled requires release-public-key for verification |
| `--rpm-signing-gpg-home` | Empty | Restricted local-gpg key directory |
| `--signatrust-config` | Empty | Shared client config with remote address/TLS credential paths |
| `--rpm-signing-signatrust-key-name` | `openeuler-default-key` | Fixed deployment key; no request override |
| `--rpm-signing-timeout` | `2m` | Per-RPM sign/verify timeout within overall sealing request |
| `--rpm-signing-workers` | `8` | Service-wide RPM sign/verify limit, not shared with file signing |

#### C.3 Formal releases

| Flag | Default | Meaning |
|---|---|---|
| `--release-workers` | `1` | Concurrent content preparations |
| `--release-queue-capacity` | `20` | Pending release queue cap |
| `--release-timeout` | `30m` | Content-generation deadline |
| `--release-work-ttl` | `24h` | Orphan workspace retention |
| `--release-history-count` | `2` | Newest Ready versions per target, with current additionally protected |
| `--release-history-ttl` | `168h` | Minimum noncurrent age measured from UpdatedAt |
| `--release-public-key` | Empty | Read-only key; omitted from releases when empty and signing disabled |

#### C.4 Build-file signing

| Flag | Default | Meaning |
|---|---|---|
| `--file-signing-enabled` | `false` | Independent enablement, no RPM-switch change |
| `--file-signing-timeout` | `2m` | Sign/output-check timeout within request deadline |
| `--file-signing-workers` | `8` | Service-wide active request limit; slot lifetime in 7.5 |

Reuse signatrust-config without requiring RPM enablement or an RPM verification key. Startup/key authorization is defined in 7.2.
