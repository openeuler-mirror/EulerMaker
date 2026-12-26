# Artifact Manager Design

[中文](../../zh/design/artifact-manager.md) | English

## 1. Responsibilities, goals, and non-goals

Artifact Manager is EulerMaker's build-result data service. It receives artifacts and logs from Runner, provides queries, downloads, retention and cleanup, and materializes RPM process repositories and formal releases. RpmRepo Controller in Controller Manager drives materialization and release publication.

The service owns file content and its metadata in local persistent storage. Optional RPM signing belongs to Manifest sealing: the service signs after upload and commits the final manifest only after success. Runner does not invoke a separate RPM signing endpoint.

Build-time EFI, kernel-module and IMA signing is a separate flow in [Section 7](#7-build-time-file-signing). Its API, Runner proxy and temporary default-script adaptation are implemented; validation against the target signing environment remains pending. Signing takes place before RPM packaging and does not replace RPM signing during sealing.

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
| `pkg/release` | Publication, rollback and Build-scoped cleanup; reads source repositories without directly managing upload records |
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
| On-demand metadata, active-record cache | Avoid retaining all history in memory | First Job access pays recovery I/O; repositories/releases still require startup scans; queries and quotas require disk I/O |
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
| Memory | Active tasks, recovery-complete markers for accessed Jobs, repository/release path indexes, queues, auth cache and SSE; history loads on demand. Peaks include full concurrent RPM indexes, per-Job lists, log replay and command output |
| Concurrency | Default eight service-wide sealing workers; materialization creates no signing workers; release workers and createrepo_c consume additional resources |
| Startup | No Job artifact/log metadata scan; recover each Job on first access. Repository/release scans remain; temporary-upload cleanup runs in background |

At 2 KiB of JSON index per RPM, 25,000 entries require about 49 MiB before Go decoding, maps and temporary copies. Do not use that estimate as a 49 MiB process limit.

Benchmark idle operation, concurrent uploads/logs, overlapping materialization/publication, long log replay and restart with extensive history. Record throughput, P95/P99 latency, peak RSS, disk/inodes, fsync latency, queue time and startup-to-HTTP time. No verified QPS, startup deadline or SLA is claimed. Deployment selects alert thresholds and headroom from measurements.

<a id="122-可观测性与健康检查"></a>

### Observability and health checks

Use `klog/v2` structured key/value logs to stderr. Failed HTTP requests record method, route template, status, error code, duration and available Project, Job, Build and repositoryUID identifiers. Use InfoS for 4xx and ErrorS for 5xx/panics. Do not log high-frequency successful upload/finalization requests. Background materialization, release, activation, persistence, deletion and signing failures use ErrorS with resource identity; correlate with APIs and durable records.

Never log Tokens, headers, query strings, request bodies, raw command output or panic values. Extract safe filesystem operations, system errors, timeouts and exit codes. Omit `cause` when there is no safe additional detail. Never substitute a Go type name or raw error text.

Support `--v`, `--vmodule` and `--logtostderr`. Startup/normal shutdown use InfoS, failures ErrorS; flush klog before exit. klog does not redact automatically: do not pass unfiltered raw errors.

Startup failure `cause` preserves the initialization stage and explicitly safe, code-controlled diagnostics for option validation, Gateway authentication, upload storage, RPM signing, Manifest sealing, repository/release recovery and file signing. Safe messages contain only fixed text or program-defined flag names/constraints, never actual configuration values, paths or external error text. Preserve underlying errors for classification, but log only system causes, JSON error categories or command exit codes. Example: `initialize file signing client: file signing requires --signatrust-config`. For unrecognized underlying errors, preserve only the safe outer description. Higher verbosity does not expose raw error text.

File-signing audit includes requestID, Project, Job UID, Runner, type, keyName, input/output digests, duration and stable error codes. At `--v=2`, emit `File signing request started` on handler entry, before authorization/body receipt/completion. Detailed completion audit follows successful authorization, metadata validation and admission. Default verbosity omits frequent successes. Unified request logging emits one `File signing request failed` for every failed request, including pre-admission failures, timeout, cancellation and response transmission failures. On disconnect, recorded HTTP status may remain 200; inspect the error code.

For `403 SigningDenied`, the log's `cause` identifies a Runner mismatch, a deleting Project, a missing type label, a noncommunity Project, or a Gateway denial when reading the Job or Project. The response omits the reason.

`GET /metrics` exposes `ebs_file_signing_active`, `ebs_file_signing_busy_total`, `ebs_file_signing_failures_total`, `ebs_file_signing_cleanup_failures_total`, and `ebs_file_signing_duration_seconds` grouped by type. Do not label metrics with high-cardinality Job/file names. Disabled signing does not affect readyz; invalid enabled configuration prevents startup. Temporary remote outages surface through task errors and metrics without disabling RPM, log or download APIs.

Each scrape calls `statfs` once on `--data-dir` without walking directories or caching results. The following unlabeled gauges describe the entire filesystem, not the space used exclusively by artifacts. Use Prometheus target labels to distinguish instances and avoid double-counting shared filesystems.

| Metric | Meaning |
| --- | --- |
| `ebs_artifact_storage_capacity_bytes` | Total capacity in bytes, `Blocks × Bsize` |
| `ebs_artifact_storage_available_bytes` | Bytes available to unprivileged users, `Bavail × Bsize`, excluding reserved blocks |
| `ebs_artifact_storage_inodes` | Total inodes, `Files` |
| `ebs_artifact_storage_inodes_free` | Free inodes, `Ffree` |
| `ebs_artifact_storage_collect_success` | 1 on successful storage collection, 0 on failure |

If `statfs` fails, the endpoint still returns HTTP 200 and file-signing metrics. It reports collection failure and omits the four storage measurements instead of reporting zeros. The next scrape retries. Collection does not affect health checks or upload admission. Calculate remaining fractions only for positive totals.

```text
GET /healthz   # always 200 after HTTP starts listening
GET /readyz    # always 200 after HTTP starts listening
```

Required repository/release recovery and signing initialization happen before HTTP listens, so probes cannot connect during that work. Job artifacts/logs recover on first related access, not before listening. Expired temporary uploads are cleaned up in the background without blocking readiness. After listening, neither probe continuously checks storage, current pointers or worker health, and neither switches state for shutdown. A readyz 200 does not establish healthy business dependencies.

<a id="123-备份恢复与磁盘故障"></a>

### Backup, restore and disk failures

Back up the entire dataDir at one consistent point: Job `.artifacts/`, `.manifest.json`, `.seal.json`; repository `history/{buildName}/.records/`, `releases/.records/`; Project `.stopped/`; content, active-log indexes, repository/release indexes, current links and unfinished-task directories. Metadata-only or repositories-only backups cannot restore complete state. Back up configuration, verification public keys and signing credentials separately under deployment security policy, outside public downloads.

There is no online backup barrier or worker-drain guarantee. Stop incoming requests, stop the service and confirm process exit before taking a filesystem snapshot or a backup preserving hard links, symlinks and permissions. Copying live directories sequentially is not a consistent backup. Restore to a single writer with the same layout/permissions and matching signing configuration. After recovery, sample downloads, Manifests, process repositories and stable endpoints before restoring traffic. Measure RPO from backup frequency and RTO from recovery scans.

On full/read-only disks, even Failed metadata may not persist; the last durable record remains authoritative. Pause new writes, reclaim confirmed-safe space or repair storage, then query or idempotently retry original work. Do not delete unknown work directories, current releases or sole inputs. Section 10 defines cleanup; TTL does not promise automatic disk-full recovery.

Corrupt Job metadata blocks related access to that Job, not readiness or other Jobs. Corrupt repository/release metadata may still prevent startup. Preserve evidence and restore a consistent backup or repair explicitly scoped objects. Do not delete metadata and infer the latest version by scanning directories. Skipping full historical Ready validation is not proof of corruption detection; integrity audits are separate operational work.

### Upgrade, shutdown and rollback

Never run old and new processes as concurrent writers to the same dataDir. Shutdown first stops file signing, then performs bounded HTTP shutdown and closes modules. This does not guarantee service-wide worker draining, all results persisted, or shutdown readiness transitions. Deployment must stop new requests/upstream submissions, confirm old-process exit and retain a consistent cold backup. Recover unfinished tasks from durable records.

| Area | Upgrade/rollback prerequisite |
|---|---|
| APIs and callers | Verify Runner, Controller and Gateway requests, responses and errors for upload, sealing, logs, signing and management; startup success alone does not establish compatibility |
| Durable formats | Records write schemaVersion=1 but reads do not reject by version. This does not guarantee an old binary understands new fields, states or layouts. Unsupported-version rejection/isolation remains pending; validate existing data and incomplete-task recovery |
| RPM keys/configuration | Preserve configuration matching frozen fingerprints. Changes may cause SigningConfigurationChanged; do not replace inputs or skip signing to proceed |
| File-signing client/scripts | Success recognition depends on a fixed client version. Revalidate output format and EFI/KO/IMA results, Runner proxy and default Script adaptation when upgrading; RPM validation is not a substitute |
| Downgrade | Old-version compatibility with new writes has not been fully validated. Do not promise direct downgrade. If compatibility is unproven, stop writes and restore matching binaries, configuration, credentials and the pre-upgrade backup; deployment must assess loss of post-backup writes |

Service rollback differs from release-version activation. Published Build deletion uses an internal rollback API with an explicit previous version or withdrawal; replaying historical Ready requests must not switch current, and choosing the newest directory manually does not replace recovery.

Acceptance must cover existing-data reads, incomplete upload/seal/log/repository/release recovery and restoration with matching versions. These are pending validation requirements, not completed compatibility tests. Deployment commands belong in the [Kubernetes deployment guide](../../../deploy/kubernetes/README.md).

## Detailed reference and acceptance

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

Startup does not scan Job artifact/log metadata. On a Job's first upload, query, download, log read/append/finalization or Manifest read/sealing, recover its `.artifacts/` records and then its `logs/.combined.json` stream under the Job lock. Repository materialization goes through the same Manifest read boundary. Inspect only that Job's direct metadata, without recursive content traversal. Do not rehash Completed artifacts/logs during recovery; Manifests still load on demand.

Keep only a process-local completion marker after successful recovery, not complete historical records. Later requests skip recovery scans so a currently streaming Pending upload cannot be mistaken for a crash remnant. Do not retain markers for missing Jobs without newly created data. Markers grow with accessed Jobs, are removed on deletion and rebuilt lazily after restart; arbitrary runtime eviction could reset active uploads. Separate markers track uncertain upload metadata writes (5.1.2) and interrupted log writes without resetting the entire Job.

On recovery I/O or metadata-read failure, do not mark completion or proceed with business reads/writes. HTTP returns `503 StorageError`, `retryable=true` and `Retry-After: 5`, never an empty log or a false not-found result. Retry recovery on the next request. Same-Job requests serialize; no global lock blocks other Jobs. First access pays metadata, incomplete-content verification and log-index recovery costs. Deletion bypasses recovery under Section 10.3, so corrupt metadata cannot prevent cleanup.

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

Pending remains the state while receiving content. If final content is committed before metadata completion, retry or first-access recovery repairs Completed (5.1.2). Only Completed Artifacts are publicly downloadable.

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

Returning Completed does not require consuming all duplicate request bytes. Runner may accept early closure of its send pipe after validating the successful receipt. Back off using the original key/metadata for UploadInProgress; other 409s are not uniformly retryable. See [Runner 8.3.4 and 8.5](runner.md).

##### 5.1.1 Multipart parsing limits

- Exactly one metadata part followed by one file part; no extra, duplicate or nested multipart parts. Authorization, metadata, quotas and idempotency are checked before reading file content.
- Metadata must be application/json, reject unknown fields/trailing JSON, and fit `--max-metadata-size`.
- File must be application/octet-stream. Multipart filename is for protocol compatibility and cannot override metadata.fileName.
- Header counts, line lengths and total header bytes use Appendix C's internal limits. Reject duplicate Content-Disposition and NUL/CR/LF in headers.
- MaxBytesReader caps the request at `max-file-size + max-metadata-size + 1 MiB`. Read at most declared size plus one byte, then verify size/digest. Error classes are in B.4.
- Total Content-Length is optional; actual streamed bytes determine validity. Zero-byte file content is allowed, but final size must exactly match metadata.size.
- Create temporary files exclusively with a server-generated Artifact ID. Never overwrite an existing temporary file or construct a disk path from a client filename.
- The request header timeout is 10 seconds. Ordinary uploads share one absolute `--upload-timeout` deadline across the request context and HTTP body reads, including metadata, file content and the closing multipart boundary. Progress does not extend it. No minimum upload rate is enforced.

Invalid part order, format or headers return `400 InvalidMultipartRequest`. Invalid metadata decoding/fields return `422 InvalidArtifactMetadata`. Non-timeout file-read errors, size/digest mismatch or parts after file return `422 ArtifactChecksumMismatch`, not a blanket 413.

##### 5.1.2 Recoverable commit order

This is not a multi-file atomic transaction. The final-content rename is the content commit point:

1. Under the Job lock, check `(project,jobName,idempotencyKey)` and atomically persist Pending with metadata/final StorageKey to block duplicates; release the lock (10.1).
2. Exclusively create `.uploads/{artifactID}.tmp`; stream while calculating size and SHA-256.
3. Validate and fdatasync temporary content.
4. Reacquire the Job lock, check Manifest, rename to final StorageKey if allowed, then fsync its parent directory.
5. Atomically persist Completed and CompletedAt, then fsync the metadata parent directory.
6. Release the lock and return success.

After step 4, never delete final content on failure. Return a retryable error; same-key retry or first Job access after restart completes metadata. Before step 4, close/delete temporary content and mark Failed, allowing identical-metadata whole-file retry.

An atomic metadata write can fail before or after replacement. If persisting Failed fails, return retryable `503 StorageError` in preference to the original error. For an already recovered Job, remember only the affected Artifact IDs. On the next access, reread those records under the Job lock and repair remaining Pending entries as below, leaving concurrent uploads untouched. Retain markers on recovery errors (4.1); clear them on success or Job deletion. After restart, first-access recovery handles these records.

During first-access Job recovery (4.1), read that Job's artifact records and check content only for Pending Artifacts with an idempotency key; release Completed/Failed records without rehashing.

| Recovery state | Action |
|---|---|
| Pending + temporary content | Remove temporary content, mark Failed, allow identical-metadata retry |
| Pending + final content | After a complete read, verify size and SHA-256. Repair Completed if valid; quarantine and persist Failed/Corrupted only on a confirmed mismatch |
| Final content unreadable or quarantine operation failed | Preserve Pending and temporary content, return retryable 503 StorageError and retry recovery on the next access |
| Temporary content only | Delete after temporary-upload-ttl |

Completed replay must still validate final content. An open or read error such as permission denial or interrupted I/O does not prove absence or a digest mismatch. Track an uncertain commit by Artifact ID for recovery. During replay, preserve the existing state and content on read errors. Full historical auditing does not block startup; quarantined content is handled by background audit or administrators.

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
2. Index receipts by Artifact ID as they are read from `.artifacts/`. Reuse the first-access recovery result so each sealing attempt scans the directory at most once and never rebuilds the index.
3. Return `409 ManifestInProgress` if any artifact in the Job is still `Pending`, even if omitted from the manifest.
4. Check adjacent paths after sorting and match each Artifact ID at most once. Verify path, category, size and SHA-256 against each `Completed` original receipt. Preserve this order for signing and final content verification.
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

List all Completed Artifacts, optionally filtered by category; see B.1 for ordering and structure. Listing, individual reads and repository materialization each read the Manifest once per Job under the Job lock, verify its Completed state and digest, and never cache results across requests. Lists reuse the receipt index from the scan; individual reads match only the requested ID. After checking category and logical path, use the signed copy and its final size and SHA-256 for signed RPMs without changing their IDs or logical paths.

Completed uploads before sealing or outside the Manifest remain listed and downloadable as originals, but are not materialization inputs. Upload replay always returns the original receipt.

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

Pre-finalization sequence/size/digest validation errors do not mark Failed. First-access or runtime recovery completes Finalizing with valid final content, or restores Open when active content remains. Corrupt incomplete indexes/content become Failed/Corrupted. Completed history is not rechecked or rewritten during recovery (6.2.6).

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

HTTP handles authentication, headers, decompression, chunk size and digest checks without pre-reading log status. Under one Job lock, the Store loads and recovers the stream as needed, checks Runner ownership, stream state, sequence and replay eligibility, then checks total capacity only for new chunks and commits the append. A rejected first append does not create a stream.

| Condition | Result |
|---|---|
| sequence == nextSequence and the resulting size is within `--max-log-size` | Append, persist, return 200 |
| A new chunk, including the first, would exceed the decompressed byte limit | 413 LogQuotaExceeded, no progress change |
| Matching sequence, size and SHA-256 within the last 1024 committed chunks | 200 with current progress even at capacity; no duplicate write or SSE event |
| Older than the window or size/digest mismatch | 409 SequenceConflict with nextSequence |
| Later sequence | 409 SequenceGap with expected nextSequence |
| Already Completed | 409 LogAlreadyFinalized |
| Request Runner differs from the stored Runner | 409 JobIdentityConflict |

Do not buffer out-of-order chunks. The deduplication window limits replay eligibility, not the persistent index. On a sequence conflict or gap, clients should query status and resume from nextSequence and committedBytes.

Submit serially per stream and retain unacknowledged bytes. Unknown outcomes retry identical sequence/body. Handle 429/503 with Retry-After and exponential backoff. Runner defines flushing, buffering and spill-to-disk policy in its [design](runner.md).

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

The current Web UI polls a trailing Range; see [frontend log design](frontend.md#8-live-logs-and-artifacts). Clients may use SSE as follows:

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

Read log metadata during first-access Job recovery (4.1); do not retain historical LogStreams. Completed validates metadata identity only, without opening content/index, rehashing or rewriting terminal state for missing/corrupt content. Content requests report read errors on demand. Initial finalization and Finalizing recovery still verify integrity; operations owns historical audits.

For incomplete streams:

- Parse the index line by line. Remove an incomplete last JSON line or missing final newline and fdatasync; invalid JSON in the middle means Failed/Corrupted.
- Require contiguous sequences from zero, first startOffset=0 and each next offset equal to previous offset+size; otherwise Failed/Corrupted.
- Derive committedBytes from the last valid offset+size and nextSequence from last sequence+1; both zero for an empty index.
- Truncate excess body bytes and fdatasync. Shorter-than-index content is Failed/Corrupted; forbid append/finalization.
- For Open, rebuild inconsistent summary progress atomically from the index; terminal state/failure remains authoritative in `.combined.json`.
- Complete Finalizing when the final Artifact verifies. If metadata or content is missing or the content mismatches, reopen an existing active body or persist Failed/Corrupted if none remains. Storage errors reading metadata, verifying content or checking the active body preserve Finalizing and the original Artifact ID. Return retryable 503 StorageError and resume recovery on the next access.

No automatic active-log expiry parameter exists. Explicit Job/OldJob deletion follows 10.3; TTL is not safe evidence for deleting running Jobs.

<a id="十九构建阶段文件签名"></a>

### 7. Build-time file signing

<a id="191-目标与边界"></a>

#### 7.1 Goals and boundaries

Artifact Manager receives a file from Runner and returns its signed result synchronously within the same service/request. See 7.7 for integration. No persistent tasks/results, idempotent-result cache, checkpoint or restart-resume exists. The same input can be signed repeatedly, yielding different bytes; neither exactly-once execution nor identical retry output is guaranteed (7.6).

| Capability | Timing | Input/output | Invocation |
|---|---|---|---|
| Build-file signing | Before RPM packaging, usually %install | EFI/KO/IMA → signed file | Runner synchronous request/response |
| RPM signing | Before Manifest completion | Complete RPM → signed RPM | Automatic server-side flow in 5.2 |

Only Signatrust is supported for efi, kernel-module and ima-digestlist. EFI uses Authenticode; modules/IMA use their corresponding CMS packaging. Return complete consumable files. Scripts supply key names but cannot choose detached mode, algorithms or arbitrary command arguments. Formats are in 7.5.1; extensions alone do not prove success. Local GPG remains RPM-only; disabling file signing does not disable sealing.

Flow: build input → client POST through Runner proxy → Signatrust/output validation → proxy response → build-side digest verification/file delivery → RPM packaging → upload/seal. Signing creates no Artifact/Manifest entry or repository input; final RPMs follow normal archival. Failures must fail the build step rather than silently package unsigned content.

<a id="192-授权与策略配置"></a>

#### 7.2 Authorization and policy configuration

Deployment maintains command-line settings, effective after restart, without a separate policy file or Project/Job/RepositoryRecord policy fields. Enablement, concurrency and timeouts are in C.4.

Reuse C.2's signatrust-config. RPM/file signing have independent positive concurrency/timeout parameters. rpm-signing-mode affects only RPMs; disabled/local-gpg still permits independent Signatrust file signing. Do not skip client/config initialization when RPM signing is off or require an RPM GPG public key for file signing. rpm-signing-signatrust-key-name is not a default EFI/KO/IMA key.

Build-side brp-ebs-sign supplies metadata.keyName:

| Script option | Request type | Script keyName |
|---|---|---|
| --efi, --kernel | efi | default-x509ee |
| --module | kernel-module | openeuler-kernel-module-ee |
| --ima-digestlist | ima-digestlist | openeuler-ima-ee |

This is script behavior, not a server allowlist. Runner forwards keys unchanged; the service validates syntax only and supplies no default/type-to-key mapping. Signatrust enforces existence, type and authorization. Community callers can choose other syntactically valid keys; deployment must restrict service credentials on Signatrust. Eligible community Projects share that key scope; there is no per-Project key isolation.

Eligibility requires current Project label `metadata.labels["ebs.io/project-type"] == "community"`, using ProjectTypeLabel/ProjectTypeCommunity. Reject personal, missing or unknown types. Do not infer type from names/owners/caller labels or add a deployment Project allowlist. Community status does not replace Runner/Job ownership checks. Current configuration/remote keys apply per request; rotation can change retries. Scripts requiring pinned keys must choose distinct key names. Size/request deadlines are internal constants (7.5).

Every POST, including retry:

1. Validate Runner identity through Section 11.
2. With the Runner Token, GET Job through Gateway, requesting only metadata.name/namespace/uid/deletionTimestamp and status.runner/phase/stage. Retain Gateway assignment checks; verify response identity and pin the initial Job UID in request memory.
3. Require matching Runner, phase=Running, stage=Running and no deletion. Existing cancellation uses phase.
4. Through the configured trusted Gateway, GET Project with only metadata.name/deletionTimestamp/labels; verify name, nondeletion and community type. This public route allows anonymous reads but rejects Runner identity, so omit the Token for this Project lookup only. Never fall back to anonymous after failed Job authentication; do not trust a Job/body copy of Project type.
5. Validate supported type and keyName syntax.

Job state, assignment and Project type bypass the hour-long Token cache and are read each request. Read failure, wrong response type or missing identity fails closed (7.3). Do not add direct API Server/ES/etcd access.

Recheck Job/Project before signing and before successful response headers, including stable UID. Conversion to personal disallows new signing/returning current results; signatures already returned cannot be revoked. Keep Token only in request memory. Authorization and remote state updates are not atomic: cancellation after a check may follow a remote signing operation, but never permits skipping the final check. This does not revoke already-created signatures.

<a id="193-api-契约"></a>

#### 7.3 API contract

One synchronous Runner-authenticated endpoint. Disabled returns `503 FileSigningDisabled`, retryable=false; it does not authorize unsigned packaging.

| Endpoint | Purpose |
|---|---|
| POST /artifacts/v1/projects/{project}/jobs/{job}/signatures | Receive input, invoke Signatrust, check output, return complete content/digest, clean temporary files |

Exactly metadata then file multipart parts. Reuse 5.1.1 parsing/path rules with this section's size limits. Accept only the shown metadata, never server paths, remote URLs or arbitrary tool arguments.

```http
POST /artifacts/v1/projects/{project}/jobs/{job}/signatures
Authorization: Bearer <runner-token>
Content-Type: multipart/form-data; boundary=...
```

```json
{
  "type": "kernel-module",
  "keyName": "openeuler-kernel-module-ee",
  "fileName": "example.ko",
  "size": 1048576,
  "sha256": "<full-SHA-256-of-original-file>"
}
```

fileName is a safe path-free display/download name; randomized server directories do not derive from it. keyName is required: 1–128 ASCII characters, first alphanumeric, remaining alphanumeric/dot/underscore/hyphen. Do not trim/rewrite it. Missing/invalid returns `422 InvalidSigningInput`; policy is in 7.2, arguments in 7.5.1.

Before body receipt, validate authorization, declared type and concurrency admission. Stream into temporary storage, verify actual size/digest and reject empty content. Request cap is `512 MiB + max-metadata-size + 1 MiB`; body deadlines are in 7.5.2.

Only after full receipt, successful signing, output checks and digest calculation send success headers:

```http
HTTP/1.1 200 OK
Content-Type: application/octet-stream
Content-Length: 1050624
Content-Disposition: attachment; filename="example.ko.sig"
X-Content-SHA256: <full-SHA-256-of-signed-file>
Cache-Control: private, no-store
```

Return streamed complete content as 200 application/octet-stream, not Base64/JSON. Validate response-header values and prevent filename injection. Ignore Range/conditional-read headers. There is no asynchronous acceptance, Idempotency-Key handling, result query, signatureID or persistent contentURL. Each POST is independent; requestID is audit correlation only.

Pre-header failures use Appendix B APIError with code/message/retryable and no Tokens, backend configuration, key paths or raw output. Transmission failures close the connection without appended JSON or original-file fallback. Build-side delivery checks are in 7.6; Runner does not replace files.

| HTTP/code | Meaning and retry |
|---|---|
| 400 InvalidMultipartRequest | Invalid structure; no retry |
| 401 Unauthorized | Invalid Token; retryable=false; restore credentials before explicit original-input resubmission |
| 403 SigningDenied | Runner mismatch, deleting Project, missing or noncommunity Project type, or Gateway denial when reading the Job or Project. Do not retry |
| 404 JobNotFound / ProjectNotFound | Missing identity; do not create a replacement task |
| 409 JobNotSignable | Wrong phase, deletion or UID mismatch; no retry |
| 413 SigningFileTooLarge | Over file limit; no retry |
| 422 InvalidSigningInput / SigningChecksumMismatch | Unsupported type, invalid key, size/digest mismatch; no retry |
| 429 SigningBusy | Admission full or slot wait over 30 seconds; Retry-After: 5, retryable |
| 503 SigningDependencyUnavailable / SigningStorageUnavailable | Identifiable dependency/local storage failure; retryable; do not infer backend causes from logs |
| 504 SigningTimeout | Service signing/request deadline; resubmit original input |
| 502 InvalidSigningOutput | Reported success but missing/empty/nonregular/oversized output; no automatic retry |
| 502 SigningFailed | Nonzero exit, reported file failure or unconfirmed success; no automatic retry |

Classify observable facts in order: service cancellation/timeout, known local error, client result, output checks. A command terminated solely for this service's timeout/cancellation must not become nonretryable SigningFailed. Gateway outages and local file I/O use the defined 503s; explicit authorization/input failures keep their codes.

The client has no stable structured per-file error protocol. Key rejection, connection and internal errors may collapse into PartialSuccessError/file failure counts. Nonzero exits and unconfirmed exit-zero results become SigningFailed, retryable=false. Never derive HTTP/retry policy from stderr fragments such as Unavailable, PermissionDenied or NotFound. No independent SigningKeyRejected guarantee exists; a client's remote timeout is not necessarily a service-confirmed timeout. After diagnosing/fixing nonretryable failures, explicit resubmission is allowed.

Capture combined stdout/stderr only in bounded process memory, at most 256 KiB. Continue draining excess but fail success confirmation. Never persist raw output or expose it in responses/default logs. Log controlled codes, sanitized causes and context; raw client exit-code reporting is not guaranteed.

<a id="194-请求生命周期与临时目录"></a>

#### 7.4 Request lifecycle and temporary directories

Order: authorize/validate → acquire slot → create directory → receive/verify → reauthorize → invoke Signatrust once → check/digest output → reauthorize → stream response → cleanup/release slot. See 7.6 for all exit paths.

Use os.TempDir()/ebs-file-signing, outside dataDir:

```text
/tmp/ebs-file-signing/                 # exclusive to this Artifact Manager instance
├── .lock                           # exclusive lock held by instance and signing children
└── request-{random}/
    ├── payload.efi or payload.ko     # received original content, replaced in place by client
    ├── client.toml                   # private temporary configuration, cleaned with request
    └── {uuid}                       # client temporary assembly output
```

Directories are 0700; server-created files/response bodies 0600. Client-created files remain isolated by the private directory, with client-selected permissions. Do not follow symlinks or reuse caller-selected directories. Hold an exclusive root lock inherited by child processes; refuse startup cleanup while an old process holds it. Create one fresh request directory and pass only one payload, never the directory as signing input. Add nothing to Job directories and retain no second server body copy.

Temporary content is outside Artifact listings, public downloads and dataDir backups; existing signing/log/repository storage is unaffected. Handler keeps Job UID/Runner in memory. Manager tracks active/waiting requests, cancellation, directories and cleanup, not durable tasks or restart queues.

<a id="195-执行输出检查与并发边界"></a>

#### 7.5 Execution, output checks and concurrency

Module responsibilities are in 2.1. This section defines client adaptation, result confirmation and resource use.

<a id="1951-客户端调用与文件格式"></a>

##### 7.5.1 Client invocation and file formats

The compatibility baseline is the AtomGit Signatrust v1.0.0-rc.4 release client with the legacy signing arguments. Do not infer compatibility from the CLI help version string. Images download the architecture-specific glibc release, verify SHA-256 and install xz-libs. The gzip-compressed tar contains the `client` executable.

```text
client --config <request-config> add --key-name <metadata.keyName> --key-type x509 \
  --file-type efi-image --sign-type authenticode <work>/payload.efi

client --config <request-config> add --key-name <metadata.keyName> --key-type x509 \
  --file-type kernel-module --sign-type cms <work>/payload.ko
```

These are argument sequences for exec.CommandContext, not shell commands. keyName is one separate argument and cannot override other parameters. Do not use --detached or accept extra caller arguments. Client x509 maps internally to x509ee. The second command serves both KO and IMA:

| type | Temporary file | Input and returned content |
|---|---|---|
| efi | payload.efi | Parsable PE/EFI image → complete image with embedded Authenticode signature |
| kernel-module | payload.ko | Uncompressed module → content plus appended CMS signature, module-signature structure and trailer, not standalone .p7s |
| ima-digestlist | payload.ko | Byte-for-byte original digest list, without conversion/ELF wrapping → content plus appended signature via the legacy KO path, not IMA/EVM xattr signing |

fileName does not select the disk extension. KO/IMA always use .ko for client candidate selection. IMA need not have an ELF header; extensions do not establish validity. The client parses EFI and handles module signing, assembles output in working_dir and overwrites the passed payload. The service checks/returns that file without another content copy. Payloads must not hard-link other files. Download names are original fileName plus `.sig`. Independently enforce output limits; near-512-MiB inputs can exceed the limit after signing and must not be truncated to fit.

Generate private TOML per invocation from shared signatrust-config, overriding only working_dir to the request directory, without a work subdirectory. Preserve other connection, TLS, credential and client settings. Resolve relative file references against the startup working directory before changing the child directory. Do not modify the original configuration or add deployment flags. Temporary credentials follow 7.4 isolation, 7.5.3 size limits and 7.6 cleanup.

In this client version, handle() may return Ok(false) for individual failures while entrypoint checks only Err, so exit zero is insufficient. Set RUST_LOG=info, disable colors, require exit zero without cancellation/timeout and exactly one complete final summary `Successfully signed 1 files failed 0 files` from the `client::client::cmd::add` target. Missing/duplicate/wrong-count summaries or capture overflow mean SigningFailed with no body. This is fixed-version success recognition, not generic error-text parsing or cryptographic verification; upgrading requires revalidation/replacement. The HTTP service streams, but the client reads entire files: budget child-process file/assembly buffers.

Fixed-version implementation references: [command](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/cmd/add.rs), [entrypoint](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client_entrypoint.rs), [KO handler](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/file_handler/kernel_module.rs), [EFI handler](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/file_handler/efi.rs) and [assembler](https://atomgit.com/openeuler/signatrust/blob/v1.0.0-rc.4/src/client/worker/assembler.rs). Source inspection does not replace release-binary and target-environment EFI/KO/IMA validation.

<a id="1952-并发超时与输出检查"></a>

##### 7.5.2 Concurrency, deadlines and output validation

Independent file-signing slots default to eight and remain occupied from receipt through response completion. Wait before reading content, bounded to 30 seconds and workers+32 total active/waiting requests. Full admission or expired wait returns 429 SigningBusy. Waiting consumes the overall request deadline, but creates no content directory or Signatrust process. Each request is independent, without coalescing. Job cleanup/shutdown cancels waiters and waits for exit. After acquiring a slot, refuse execution if temporary cleanup is failing.

Default module-signing scripts batch eight files. Runner only injects identity and streams; it adds no concurrency/admission limits. Artifact Manager absorbs short contention with bounded waits; retries do not replace capacity planning. RPM sealing has its own rpm-signing-workers pool/queue. Neither flow borrows slots. If both use Signatrust, maximum backend concurrency is their sum, default 16. Slot separation does not isolate disk/network/remote capacity. Global locks protect active sets only, not network, copying, hashing or commands; directories are private per request.

file-signing-timeout defaults to two minutes for signing/output checks; rpm-signing-timeout independently covers RPM signing/verification. An internal ten-minute request deadline covers authorization, waiting, upload, execution and response, with enforceable read/write deadlines rather than context-only cancellation. Proxy header/read/write timeouts must exceed ten minutes with margin, and body limits must cover the full request cap. Cleanup/release follows 7.6.

Trust Signatrust's successful result under the legacy boundary: Artifact Manager does not independently verify Authenticode/CMS, signer identity, certificate chain or payload equivalence. Success requires:

- Client success under 7.5.1.
- Nonempty regular nonsymlink output inside the service working directory, below limits, with no caller-selected path.
- Streaming final size/SHA-256 calculation and return of that same unmodified file; build-side verification uses the digest.

SHA-256 detects storage/transmission damage, not signature validity. This layer cannot reliably detect unsigned output or wrong-key signing falsely reported as success. Independent verification and certificate fingerprints are unimplemented; existing RPM verification is unaffected. Startup checks client/configuration without extra file-verification certificates/tools; keep Signatrust TLS verification enabled. Deployment must align keys/certificates with distribution kernel/Secure Boot trust and validate EFI/KO/IMA usability.

<a id="1953-临时空间限制"></a>

##### 7.5.3 Temporary-space limits

No Job quota ledger, historical request counter or persistent reservation is maintained. Enforce input length and monitor payload/assembly files: each body at most 512 MiB, combined bodies at most 1 GiB, temporary configuration at most 64 KiB. Output/workspace overflow returns InvalidSigningOutput and cancels/cleans under 7.6. Polling external-process growth is not instantaneous hard isolation; deployment needs a dedicated volume/filesystem quota for that.

Eight concurrent requests require roughly 8 GiB of temporary-content budget plus configuration, filesystem and abnormal-output headroom. Do not assume default container temporary capacity is sufficient. The writable root is exclusive to one instance, outside public serving and data backups. Disk exhaustion, readonly storage and cleanup failure become SigningStorageUnavailable.

<a id="196-重试中止和清理"></a>

#### 7.6 Retry, cancellation and cleanup

Signing belongs to the build step, not PostRun upload. Invoke Signatrust once per request; never retry a potentially mutated payload server-side. The build client resends original content, checks response length/digest and delivers the signed file. Runner only streams in memory, without host-file reads, body persistence or automatic replay. [Runner 8.8.4](runner.md#884-build-client-and-retries) defines retry, Token refresh and .sig delivery. Explicit retryable=false in a valid APIError overrides generic 5xx retry rules. Subsequent RPM digests cover packaged RPMs; Manifest still separates original/final RPM digests.

Stop I/O and close files, confirm child exit, remove the directory, then release the slot. Never clean while execution continues. Remove temporary configuration immediately after normal execution, retaining content through response completion. Delete failed payloads even if mutated; never reuse them. Timeout/disconnect/shutdown first cancels request/child, then cleans; disconnected requests receive no further writes. New unstarted requests during shutdown return 503 SigningDependencyUnavailable, not a false Job-aborted result. Runner abort closes signing requests; authorization rechecks remain required. Refreshed credentials allow explicit original-input resubmission.

After service crash, the build client resubmits through Runner from scratch. Startup cleans only its exclusive temporary root after confirming old instance/children have exited, without scanning Job history or recovering results. Unsafe cleanup prevents enabling file signing. Runtime cleanup failure logs a sanitized error and pauses new file-signing admission; retry leftovers on subsequent requests/restart and resume only after success. RPM/log/download service remains available. Cleanup failure after response cannot rewrite it.

Job DELETE (10.3) blocks new signing requests for the Job, cancels active signing/transmission, confirms I/O stopped and cleans temporary directories before success. Drain waits at most five seconds; incomplete drain/cleanup returns retryable 503, not early 204. Keep the in-memory block on failure until successful retry; the timeout does not interrupt disk deletion already underway. Do not hold global locks while waiting/cleaning or add a durable deletion tombstone. Upstream must still stop ordinary uploads/logs/RPM sealing.

#### 7.7 Runner integration boundary

Runner implements the [build-file signing proxy](runner.md#88-build-stage-file-signing-proxy): build-side code handles files; a per-Job Unix socket accepts multipart and forwards only to that Job's signing endpoint with Token injection. It accepts no host path/arbitrary URL and exposes no Runner Token, Signatrust credentials or server keys to containers.

Select instances using Job ebs.io/artifacts, service endpoints and internal/external modes; fix one instance for the execution attempt and retries. Artifact Manager adds no instance-ID validation. For `brp-ebs-sign` requirements, see the [Script contract](data-models~script.md#build-stage-file-signing); types/keys follow 7.2. Runner owns local protocol, refresh, concurrency and cancellation, not this document. File-signing acceptance is in 12.4.1; observability is centralized above.

### 8. RPM repository materialization

#### 8.1 Role

RpmRepo Controller observes build results, selects a base and input Jobs, and updates only RpmRepo.status. Artifact Manager validates fixed Job manifests, arranges RPMs, generates repodata, atomically publishes content and persists local materialization state.

```text
RpmRepo Controller
    │ select base repository and Completed manifests
    ▼
Artifact Manager
    │ validate manifests/RPMs, inherit base, replace batch specs
    │ run createrepo_c, atomically publish immutable local repository
    ▼
Repository content URL
    │
    └── RpmRepo Controller updates RpmRepo.status
```

The control plane fixes/drives inputs; the data plane executes explicit requests (8.3).

#### 8.2 Goals

1. Generate a full repository from one explicit base and sealed Job manifests.
2. Safely retry without duplicate repositories/replacements.
3. Hide incomplete repositories and make successful versions immutable.
4. Replace every old RPM for a spec with that spec's new outputs.
5. Reuse local content without Controller download/reupload.
6. Distinguish Ready, cleanup/recovery work and failure after a crash.
7. Avoid writing business API objects and introducing control/data-plane dual writes.

No repomd.xml signing, cross-instance replication, mirrors, delta RPMs or external repository import is provided. Optional RPM signing happens during sealing (5.2); materialization consumes final files under 8.7.1 fingerprint rules.

#### 8.3 Responsibilities

##### 8.3.1 RpmRepo Controller

Select base/Jobs, persist advancement intent and update business status. See [RpmRepo Controller](controller-manager~rpmrepo-controller.md) for business rules.

##### 8.3.2 Artifact Manager

Validate fixed inputs, execute 8.7, persist local state and serve content; recover under 8.9. Return stable failure when retention has removed inputs/base.

Do not watch Jobs, access API Server/ES/etcd, update RpmRepo/Build/Job or provide implicit latest-repository lookup. Process repositories have no mutable last/current selection. Callers use immutable returned URLs. Formal-release current belongs only to Section 9's stable entry.

##### 8.3.3 Control-plane call contract

Only non-single Build Controllers create RpmRepo. RpmRepo Controller selects/persists inputs and checkpoints before internal calls, then updates RpmRepo.status. Nonpublishing builds, batching, release gates and control-plane recovery are defined in its design.

Validate each input's Completed Manifest. Return identifiable input errors in failure.jobName so callers can skip invalid inputs and construct another batch. State/errors are in 8.5, 8.6.5 and 8.9.

#### 8.4 Identity and storage layout

RpmRepo is a logical advancing repository; its metadata.uid is not a physical version ID. Hash Project, unique nonreused Build name, baseRepositoryUID and all lexicographically sorted Job names using length-prefixed fields. The hexadecimal SHA-256 is repositoryUID. Same batch retries keep the identity; changed base/membership creates a new immutable version. Never concatenate ambiguous strings.

Project-level stop markers live outside architecture directories at `repositories/{project}/.stopped/{buildName}/` and survive repository cleanup:

```text
${dataDir}/repositories/{project}/{arch}/
├── current -> releases/{buildName}
├── Packages -> current/Packages
├── repodata -> current/repodata
├── RPM-GPG-KEY-openEuler -> current/RPM-GPG-KEY-openEuler
├── releases/
│   ├── .records/
│   │   └── {buildName}.json
│   ├── .trash/
│   │   └── {buildName}-deleting/
│   ├── .work/
│   │   └── {buildName}-{random}/
│   └── {buildName}/
│       ├── Packages/
│       ├── repodata/
│       └── .release.json
└── history/
    └── {buildName}/
        ├── .records/
        │   └── {repositoryUID}.json
        ├── .trash/
        │   └── {repositoryUID}-deleting/
        ├── .work/
        │   └── {repositoryUID}-{random}/
        └── steps/{repositoryUID}/
            ├── Packages/
            ├── repodata/
            └── .repository.json
```

Validate Project, arch and Build name before using path partitions. repositoryName is metadata only, not a path component. Filesystem protections are in Section 4.

Startup scans only history/{buildName}/.records/ and releases/.records/, skipping content, work, trash and nested directories. Build lightweight repositoryUID→metadata-path and buildName→metadata-path indexes; queries do not scan directories. Update indexes after successful persistence; remove after metadata deletion. Reject duplicate IDs across scopes or records whose Project/Arch/BuildName disagree with paths. Records directories are never public.

Internal .repository.json/.release.json indexes are excluded from their directory digests and public browsing/GET/HEAD. Immutable process versions live at history/{buildName}/steps/{repositoryUID}; only RpmRepo.status.repository.repositoryUID identifies the latest version, never directory scanning, mtime or UID order.

Formal versions live at releases/{buildName}. Architecture-root Packages/repodata links are maintained only by formal release activation. Materialization must not alter releases, root links or RPM-GPG-KEY-openEuler. Reuse already-signed final RPMs without signing again; publication installs matching public keys but does not sign repomd.xml.

Ready directories are immutable. New versions require new repositoryUID and explicit baseRepositoryUID. Resolve base paths from its metadata; callers cannot supply local paths.

#### 8.5 Data model

Control-plane types are in [data models](data-models.md), advancement/recovery in [RpmRepo Controller](controller-manager~rpmrepo-controller.md). These local/request/response states are not control-plane RpmRepo states.

```go
type RepositoryState string

const (
	RepositoryCreating RepositoryState = "Creating"
	RepositoryReady    RepositoryState = "Ready"
	RepositoryFailed   RepositoryState = "Failed"
	RepositoryDeleting RepositoryState = "Deleting"
)

type ManifestReference struct {
	JobName string `json:"jobName"`
}

type RepositoryRecord struct {
	SchemaVersion      int                          `json:"schemaVersion"`
	RepositoryUID      string                       `json:"repositoryUID"`
	RepositoryName     string                       `json:"repositoryName"`
	Project            string                       `json:"project"`
	BuildName          string                       `json:"buildName"`
	TargetArch         string                       `json:"targetArch"`
	BaseRepositoryUID  string                       `json:"baseRepositoryUID,omitempty"`
	Manifests          []ManifestReference          `json:"manifests"`
	RequestDigest      string                       `json:"requestDigest"`
	SigningFingerprint string                       `json:"signingFingerprint,omitempty"`
	State              RepositoryState              `json:"state"`
	Attempt            int                          `json:"attempt"`
	RepositoryDigest   string                       `json:"repositoryDigest,omitempty"`
	ContentURL         string                       `json:"contentURL,omitempty"`
	RPMs               map[string]RepositoryRPMMeta `json:"rpms,omitempty"`
	Warnings           []RepositoryWarning          `json:"warnings,omitempty"`
	Failure            *FailureInfo                 `json:"failure,omitempty"`
	CreatedAt          Timestamp                    `json:"createdAt"`
	UpdatedAt          Timestamp                    `json:"updatedAt"`
	CompletedAt        *Timestamp                   `json:"completedAt,omitempty"`
}
```

Appendix B.3 defines requests/responses. Project/BuildName are injected from the route; HTTP body contains only repositoryUID, repositoryName, targetArch, baseRepositoryUID and manifests. Canonical request digest includes all business fields and scope. Sort Manifests by JobName; duplicates, empty input or invalid Job names return 422. Recompute repositoryUID. Same UID/digest is retry; different digest returns 409 RepositoryIdentityConflict.

RepositoryRPMMeta stores filename, SHA-256, size, RPM name, epoch/version/release, arch, source RPM, specName, provides and requires, keyed by unique filename. Detailed RPM metadata lives in immutable .repository.json; lightweight .records do not duplicate it.

#### 8.6 Internal API

Controllers request materialization, not private-dataDir access or local download/rebuild of RPMs. Success uses RepositoryResponse; business failures use Appendix B APIError. code is machine-readable, message diagnostic, retryable policy. requestID comes from X-Request-ID without automatic generation/uniform response-header injection. Common method checks may return text 405, other routes 404; not all failures are JSON. Queue-full Retry-After is integer seconds, currently 5; prefer it, otherwise use exponential backoff.

attempt starts at one and increments only for a newly accepted execution attempt, not GET, concurrent same-request submission or Ready replay. Creating alone includes pollAfterSeconds=5, a minimum polling interval, not a completion deadline.

##### 8.6.1 Submit materialization

```http
POST /internal/v1/projects/{project}/builds/{buildName}/repositories
Content-Type: application/json
```

repositoryUID is the idempotency key; no extra Idempotency-Key header is required.

| Condition | HTTP | Behavior |
|---|---|---|
| First acceptance | 202 | Atomically persist Creating, attempt=1, enqueue, return response and Location ending in repositories/{repositoryUID} |
| Same queued/running input | 202 | Existing Creating; no duplicate enqueue/attempt increment |
| Same Ready input | 200 | Existing result |
| Same retryable Failed input | 202 | Increment attempt, clear Failure, persist Creating, requeue |
| Same nonretryable Failed input | 200 | Existing failure, no execution |
| Same UID/different digest | 409 | RepositoryIdentityConflict |
| Invalid fields/UID/duplicate Manifest refs | 422 | Stable error, no record |
| Known expired Manifest/Artifact/base before acceptance | 410 | MaterializationInputExpired; no record/attempt advancement |
| Full pending queue | 429 | RepositoryQueueFull, retryable=true, Retry-After: 5; do not first create Creating |
| Closing service/transient metadata storage failure | 503 | Stable retryable error and Retry-After |

Persist Creating before successful acceptance/enqueue. These are not one transaction. After startup loads active records, every five seconds Manager requeues in-memory Creating/Deleting entries that are neither queued nor running. Both share bounded workers, never execute concurrently for one ID, and do not require a full disk rescan. Response does not wait for createrepo_c.

##### 8.6.2 Query status

```http
GET /internal/v1/projects/{project}/builds/{buildName}/repositories/{repositoryUID}
```

Existing records return 200 RepositoryResponse. Creating includes attempt/pollAfterSeconds; Ready requires immutable contentURL/completedAt, without RPM metadata. Failed includes attempt/Failure with explicit retryability for identical POST; Deleting exposes only identity/state/times, not usable content URL.

A Ready response includes `warnings` only when this batch skipped conflicting files. Each entry has `code=PackageConflict`, the affected `jobName` and a `message` identifying the filename or NEVRA conflict and the retained source. Warning text has a 64 KiB budget per batch. Logs retain every conflict. Store this batch’s warnings in both `.repository.json` and the Ready record. Recovery restores them from the index so repeated POST and GET requests return the same warnings. Base repository warnings do not carry over.

Controller confirms expected repositoryUID+Ready; release confirms Build name+Ready. Content digests remain internal for integrity/recovery, absent from responses and RpmRepo status. Missing records or wrong Project/Build scope return 404 RepositoryNotFound. GET never changes state/attempt or implicitly selects latest/last-Ready.

##### 8.6.3 Delete repositories

```http
DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories
```

No body. Persistently stop both repository producers for the Build, drain tasks, then clean all its process versions without removing releases or another Build's inherited base. Confirm release deletion first; 10.4 defines scope and 202/204/retries.

##### 8.6.4 Repository content

```http
GET /repositories/{project}/builds/{buildName}/{repositoryUID}/{path...}
```

Serve read-only Ready content. Unknown UID/wrong Project/Build returns 404; Creating returns 409 RepositoryNotReady; Failed/Deleting returns 410 RepositoryUnavailable. Normalize/confine paths. Support GET, HEAD, single-range Range, strong file-SHA256 ETag and conditional requests, not multirange or directory listing. Deployment controls public exposure.

Internal management has no Token verification; expose only to trusted components and restrict to Controller Manager through network policy. Future component authentication must preserve business semantics.

##### 8.6.5 Error classes and shutdown

Same-UID automatic retry is disallowed for request/identity conflicts, invalid Manifest/RPM/spec, architecture incompatibility, expired inputs or incompatible hard-link layout. Attribute per-Job input errors to failure.jobName, otherwise leave empty. Command timeouts, temporary createrepo_c/I/O failure and disk shortage are retryable with backoff, not unbounded rapid retries. Never expose absolute local paths, Tokens or command environment.

Shutdown waits for active HTTP requests up to shutdown-timeout, closes service and cancels Manager contexts. It neither waits for every background worker nor guarantees an interrupted terminal record before exit. Restart recovers durable work; see health boundaries.

A crash may leave Creating. Startup validates the final directory as described in 8.9. Scans/initialization precede HTTP listening, but do not wait for requeued work to finish.

#### 8.7 Materialization algorithm

1. Under Repository Manager lock, validate/create/persist Creating. Queue/running markers allow at most one task per UID; generate content outside the lock (10.1).
2. Require a Ready base with matching Project/architecture.
3. Verify each Job's Completed Manifest and signing fingerprint (5.4, 8.7.1). Select RPMs under `packages/` in Manifest order. Reuse receipts scanned during first-access recovery; on subsequent calls read only the selected RPM receipts. Require each to be Completed. Release the Job lock before verifying file contents.
4. Each Job must contain at least one binary or source RPM under `packages/`; otherwise return 422 ManifestContainsNoPackages. On each materialization attempt, stream each input RPM once to verify its size and SHA-256 against the final Manifest, not the original pre-signing upload. Attribute missing, corrupt or expired inputs to the Job.
5. Reuse the verified size and SHA-256 when querying RPM headers and dependencies; do not reread the body for hashing. Use the filename from the Artifact's `relativePath`, not the signed copy's storage name, to identify source RPMs. Derive binary specName from SOURCERPM's trailing version/release separators without requiring subpackage versions to match. A source RPM uses its own name and the src architecture regardless of the build architecture in its header. Fail with Job attribution if the spec cannot be identified.
6. Require the target architecture, `noarch` or `src` for every RPM. Other architectures return `PackageArchitectureMismatch`. Source and same-name/version binary RPMs have distinct NEVRA identities.
7. Create history/{buildName}/.work/{repositoryUID}-{random} on the same filesystem as final steps/{repositoryUID}.
8. Read the base's immutable RPM index; hard-link only RPMs outside this batch's specs and copy repodata for --update reuse. Validate directory entries against metadata without re-parsing/rehashing old RPMs. Never fall back from failed hard links to full copies.
9. Check fingerprints under 8.7.1. Give files retained in step 8 priority, then process RPMs in ascending Job name and Manifest path order. Deduplicate identical files. If a filename has a different digest or a NEVRA already has another filename, keep the first file, log `PackageConflict` and continue with the remaining files from that Job. The `cause` field distinguishes filename and NEVRA conflicts, identifies the RPM filenames and both specs, and states which file was kept. Only hard-link and index accepted files. Do not sign or mutate originals, final files or base hard links.
10. Run createrepo_c --update using argument arrays, fixed locale, restricted environment and timeout. Return stable errors, not raw output.
11. Require regular repodata/repomd.xml.
12. Compute repositoryDigest from sorted relative paths, sizes and SHA-256. Reuse verified base/Manifest RPM digests; hash other files. Retries use the same sealed version, never regenerate signature bytes.
13. Write/fsync .repository.json, then atomically rename work to final without overwrite.
14. Atomically persist Ready and notify waiters.

Failure must not expose work content or change the base/inputs.

##### 8.7.1 Signed-content consistency

Sealing signs/verifies. On first materialization acceptance, freeze the current full public-key fingerprint into RepositoryRecord.SigningFingerprint and .repository.json, empty when disabled. It is not caller-supplied and does not alter UID calculation.

Every Manifest and the base must match that fingerprint, including empty values. Do not mix unsigned/other-key content or sign during materialization. No-base requests may use policy-matching final manifests directly. Validate this batch against final digests, then reuse read-only like the base.

Resume incomplete same-UID work only with matching deployment/frozen fingerprints, otherwise SigningConfigurationChanged with retryable=true awaits configuration restoration. Ready replay returns its result. Formal release checks source fingerprint against configured key without re-signing. Materialization failure cleans its workspace, never sealed inputs.

#### 8.8 Concurrency and consistency

- At most one materialization per UID; Manager locks protect state, deletion follows 8.10. Queries/Ready reads can run alongside content generation.
- Different repositories may materialize concurrently from the same immutable Ready base.
- Cleanup/materialization have no reference or lock coordination; lifecycle is in Section 10.
- Bases must already be Ready, never Creating, Failed or self, keeping dependencies acyclic.
- One base may produce branches. Control-plane serialized advancement/recovery (8.3.3) selects a Build's unique successor.

#### 8.9 Failure, retry and recovery

| Situation | Handling |
|---|---|
| Missing/noncompleted Manifest | Failed/ManifestNotReady, nonretryable, Job name, no publication |
| Corrupt/misowned Manifest | Failed/ManifestInvalid, nonretryable, Job name |
| I/O error reading the Manifest, Artifact metadata or RPM content | Failed/StorageError, retryable, Job name; retry the same batch without skipping the Job |
| Missing/not-Ready base | 422 BaseRepositoryNotReady |
| UID/request conflict | 409 RepositoryIdentityConflict |
| Invalid RPM/unknown spec | Failed/PackageMetadataInvalid, nonretryable, Job name |
| Cross-filesystem hard link | Failed/RepositoryFilesystemMismatch, nonretryable |
| createrepo_c timeout/cancellation | Failed/RepositoryCommandTimeout, retryable, no publication |
| createrepo_c execution failure | Failed/RepositoryCommandFailed, retryable; no raw stdout/stderr persistence or publication |
| Manifest/base fingerprint mismatch | ManifestSigningMismatch/BaseRepositorySigningMismatch, nonretryable; attribute Manifest errors, no publication |
| Changed fingerprint for incomplete task | Failed/SigningConfigurationChanged, retryable; retain fingerprint, no publication |
| Disk shortage | Failed/InsufficientStorage, retryable, no publication |
| Input/base removed or RPM size or SHA-256 mismatch after a complete read | Failed/MaterializationInputExpired, nonretryable, no publication |
| Shutdown/crash | No guaranteed uniform interrupted state; recover durable Creating |
| Lost submission response | Query same UID, never blindly choose another |
| Temporary GET failure | Controller backs off without submitting changed input |
| API status update fails | Repository remains Ready; Controller retries status update |

Startup scans history records and retains full Creating/Deleting entries for recovery; Ready/Failed retain only path indexes and load on demand. Reading Ready requires .repository.json; missing returns RepositoryContentMissing and disallows content/base use.

Build Ready/Failed from a record copy and persist before removing active Creating. On persistence failure retain Creating plus a small in-memory result; the five-second compensation loop retries only result writes, not materialization. Release pending result after durable completion or Deleting; DELETE cannot confirm drain early. After restart loses pending memory, recover from durable records/final directories.

For Creating records, startup recovery distinguishes three outcomes:

- If the final `.repository.json`, repository identity, request digest, signing fingerprint and directory digest all match, persist Ready without repeating materialization.
- If content is missing, the format or file type is invalid, or identity or digests do not match, retain Creating and requeue the task.
- If an I/O or permission error prevents reading the index, walking the directory, inspecting a file or computing the digest, abort startup without rewriting the affected record or requeuing the task. Restart after storage access is restored to validate the final directory again.

Continue Deleting. Remove expired .work directories after grace. Do not rehash every historical Ready directory at startup; load its RPM index when needed by publication. Recovery scan precedes listening; probe behavior is defined above.

#### 8.10 Cleanup and retention

The following protocol recovers persisted per-record `Deleting` operations. New release cleanup uses only Build-scoped DELETE (10.4), without creating per-release deletion tasks. See 10.2 for hard-link semantics.

1. Recover Deleting records and reject new content/base use.
2. Atomically move final content to history/{buildName}/.trash/ or releases/.trash/ on the same target filesystem.
3. Remove trash content, then metadata/memory records.

Use fixed `.trash/{repositoryUID}-deleting` or `.trash/{buildName}-deleting` paths without persisting random locations. Any staging/move/recursive-delete/metadata-delete failure retains Deleting and its index. Remove metadata only after final/trash cleanup succeeds. Every five seconds requeue nonqueued/nonrunning Deleting tasks. Restart reuses the same path. Deletion shares bounded creation workers and waits for same-ID materialization/publication exit before cleaning results.

### 9. Formal releases

#### 9.1 Responsibilities

RpmRepo Controller decides gates, source and excluded specs, persists the fixed request, submits and confirms. See its [design](controller-manager~rpmrepo-controller.md). Artifact Manager validates, generates content, switches atomically, serves/query results and recovers/retains them under 9.2–9.6.

Do not infer exclusions from Build type. Full/incremental Builds submit their final process repository UID; callers derive excludeSpecs completely from Project, BuildInfo and policy. Artifact Manager does not supplement it. Control plane serializes each Project/arch; the service does not infer order across requests. Process Ready is not release Ready.

#### 9.2 Identity and data model

One stable endpoint per Project/architecture can retain many immutable versions. Unique nonreused Build name identifies its sole formal release directly; no separate release ID. Requests/responses are in B.3.

Build name identifies the version; requestDigest is SHA-256 of canonical fields:

```text
buildName
project
targetArch
sourceRepositoryUID
lexicographically sorted excludeSpecs
```

Use length-prefixed strings. Same Build/digest is replay; a different digest gives 409 ReleaseIdentityConflict. Changing source/exclusions after success requires a new Build. Project/arch determine stable target and storage paths.

```go
type ReleaseState string

const (
	ReleaseCreating ReleaseState = "Creating"
	ReleasePrepared ReleaseState = "Prepared"
	ReleaseReady    ReleaseState = "Ready"
	ReleaseFailed   ReleaseState = "Failed"
	ReleaseDeleting ReleaseState = "Deleting"
)

type ReleaseRecord struct {
	SchemaVersion       int          `json:"schemaVersion"`
	BuildName           string       `json:"buildName"`
	Project             string       `json:"project"`
	TargetArch          string       `json:"targetArch"`
	SourceRepositoryUID string       `json:"sourceRepositoryUID"`
	ExcludeSpecs        []string     `json:"excludeSpecs,omitempty"`
	RequestDigest       string       `json:"requestDigest"`
	State               ReleaseState `json:"state"`
	ReleaseDigest       string       `json:"releaseDigest,omitempty"`
	Failure             *FailureInfo `json:"failure,omitempty"`
	CreatedAt           Timestamp    `json:"createdAt"`
	UpdatedAt           Timestamp    `json:"updatedAt"`
	CompletedAt         *Timestamp   `json:"completedAt,omitempty"`
}
```

excludeSpecs may be empty, otherwise deduplicate/sort. Source Project, architecture and Build name must match; another Build's repository is not valid release content. Use RPM-header specName, not filenames, to exclude all matching RPMs and retain others. Absent excluded specs are idempotent no-ops. Caller determines the complete set; the service does not query Project/BuildInfo.

Requests contain no public-key path/content/digest. If configured, copy the read-only key to RPM-GPG-KEY-openEuler and record actual SHA-256 in .release.json; otherwise omit it. Server key configuration is outside request identity/digest.

```text
Creating -> Prepared -> Ready
    |
    +----> Failed
Failed -> Creating (same request and failure.retryable=true)
Ready -> Failed (recovery finds missing/inconsistent release record or index)
Prepared -> Failed (recovery finds invalid content or digest)
Creating/Prepared/Ready/Failed -> Deleting
```

Prepared means immutable content persisted but stable activation unconfirmed. Expose it as Creating and do not serve content. Workers activate after checkpointing; failures retain Prepared/log errors and retry every five seconds, only switching/persisting Ready, not regenerating content. Stop markers and cleanup reservations take precedence.

Ready means activated at least once, even after replacement. Recovery may mark Failed for missing/inconsistent indexes/identity/digests. Content-generation failure preserves prior current. Persisted Deleting tasks resume on recovery; current versions cannot be removed.

#### 9.3 Internal API

Project/BuildName come from the route; HTTP body only targetArch, sourceRepositoryUID, excludeSpecs:

```http
POST /internal/v1/projects/{project}/builds/{buildName}/releases
Content-Type: application/json
```

Create/query return ReleaseResponse, not internal records/digests. Public states: Creating, Ready, Failed, Deleting; Prepared projects to Creating. Compute contentURL `/repositories/{project}/{arch}/` only for Ready, without persisting it. Creating has pollAfterSeconds=5. Releases have no attempt count. Retryable content failures accept identical resubmission; activation retries are automatic and do not consume repository attempts. Use B.1 APIError and 8.6 HTTP error boundaries.

First acceptance, Creating, Prepared and retryable failure replay return 202. Ready/nonretryable Failed same-input replay returns 200 without execution. Changed digest gives 409 ReleaseIdentityConflict; Deleting 409 ReleaseDeleting; invalid exclusions/source 422; full queue 429 with Retry-After: 5. Submission still validates source availability, so missing source can prevent replay: prefer GET for known results.

```http
Location: /internal/v1/projects/{project}/builds/{buildName}/releases
```

```http
GET    /internal/v1/projects/{project}/builds/{buildName}/releases
DELETE /internal/v1/projects/{project}/builds/{buildName}/releases
```

GET returns persisted state with 200 and no execution; absent/wrong-Project records give 404 ReleaseNotFound. DELETE has no body and removes only that Build's release/records/temporaries, not process repositories; current returns 409 ReleaseInUse. See 10.4.

POST authorizes generation, automatic activation and Ready persistence. Controller only polls GET, which does not advance work. Prepared retries/recovery are in 9.5–9.6; Controller's per-target queue orders releases.

```http
GET /repositories/{project}/{arch}/{path...}
```

Typical DNF base URL:

```text
https://artifact.example/repositories/{project}/{arch}/
```

Stable URLs hide Build name, so activation requires no DNF reconfiguration. Resolve current to releases/{buildName}; allow GET/HEAD with 8.6.4 content/range/ETag/path rules. Check the link value before path reads, but full directory-FD protection remains absent (Section 4).

Anonymous stable directory browsing lists architectures with a current Ready release under /repositories/{project}/. Target listings expose Packages/, repodata/ and optional key; directories list only regular files from current Ready. Read-only `?page=N` pagination caps pages at 200 entries. Never list history, releases, internal records or unpublished targets. Process repositories have no directory browsing.

The prefix is shared with immutable process URLs. Paths matching builds/{buildName}/{repositoryUID} with a 64-digit lowercase hex UID use the process route; others use the Project/arch stable route. URL routing does not change disk layout or internal queries.

Do not redirect stable URLs to cached Build URLs. Capture current's target at request start and keep all reads in that request in one release. Root Packages, repodata and optional key links point through current, so only one link is replaced. Atomicity is per request, not across HTTP requests: DNF may read old repomd then get 404 for old metadata after activation. Stable paths do not merge historical files; callers may need metadata refresh/retry.

##### Confirming availability at the stable endpoint

Single builds create no RpmRepo. Before dispatch, BuildInfo Controller GETs:

```http
GET /repositories/{project}/{arch}/repodata/repomd.xml
```

This does not trigger publication/materialization/state advancement, scan release history or verify all RPMs. It reads only current target state and repomd.xml.

| Situation | Response | Caller action |
|---|---|---|
| Matching Ready current and readable repomd | 200 XML with existing ETag/Range behavior | Validate XML, use stable base URL |
| Valid target has no current | 404 ReleaseNotPublished, retryable=false | Use bootstrapRepos only |
| Current exists but record missing/mismatched/not Ready or repomd missing/unreadable | 503 ReleaseContentUnavailable, retryable=true | Pause new dispatch and retry; not unpublished |
| Filesystem failure/incomplete recovery | 503 ReleaseStorageUnavailable, retryable=true | Retry |
| Invalid parameters | 400 InvalidRequest | Fix request; not unpublished |

Errors use APIError JSON. Only proven current absence means ReleaseNotPublished. Permissions, I/O, broken links or missing targets do not. Other content paths keep ordinary missing-file semantics: generic 404/ReleaseNotFound is not sufficient. Unresolved startup availability returns 503.

Single Jobs receive `artifact://{instance}/repositories/{project}/{arch}/`, not a Build/version URL. It follows current; successful probing does not provide a cross-request version snapshot. Acceptance is in 12.4.

#### 9.4 Publication and atomic activation

1. Canonicalize/validate Build name and requestDigest, persist Creating, enqueue.
2. Require local Ready source with matching Project, Build and architecture.
3. Create releases/.work/{buildName}-{random}; final releases/{buildName} is created by whole-directory rename, never populated in place.
4. Read source index/RPM metadata; exclude every matching specName.
5. Hard-link selected Packages, preserving source; cross-filesystem failure is explicit, not unbounded copying.
6. Empty excludeSpecs copies source repodata without createrepo_c; nonempty executes a full createrepo_c generation so excluded RPMs cannot remain in old metadata.
7. Parse repomd.xml and validate referenced paths/SHA-256. Current implementation does not parse primary to verify RPM set, architecture/count.
8. Copy configured public key and digest it. Do not sign RPMs, repomd or updateinfo here; verify source fingerprint against key.
9. Calculate releaseDigest using verified source RPM digests and validate filenames/sizes/count; hash repodata/key from disk. Write .release.json with request digest, source UID and exclusions, fsync files/directories. Recovery fully validates incomplete content only; Ready validates record/index digests without rereading all RPMs.
10. Atomically rename without overwrite to final and persist Prepared.
11. Worker acquires Release Manager global mutex and checks activation state without revalidating the entire directory/digest.
12. If current already targets this Build, treat activation idempotently; otherwise switch.
13. Create a temporary symlink to releases/{buildName}, rename over current and fsync architecture directory. Directory-open/sync/Ready persistence failures leave Prepared; retries confirm current and repair persistence. Stable component links resolve through current.
14. Persist Ready and return stable contentURL. Controller status-update failure confirms the same Build rather than regenerating.

Step 13 is the sole activation point. Earlier failure serves the old version; later crash repairs Ready from current/records. Never switch by deleting/recreating Packages and repodata separately, which could expose mixed versions.

#### 9.5 Concurrency and failure recovery

- Global Release Manager mutex protects deduplication/activation, serializing activation even across targets. Same Build uses requestDigest; content generation can run with worker concurrency.
- Controller serializes each target and retains its checkpoint until GET Ready before advancing. POST authorizes full automatic activation; the service does not infer business order.
- During content generation, createrepo_c, disk or key-read failures cannot switch current; persist retryability with Failed.
- If persisting Prepared or Failed fails, retain Creating and the pending result in memory. Retry only the write every five seconds. Do not repeat materialization, switch `current` or acknowledge drain. Activation requires a durable Prepared record and still respects stop markers. After restart, recover from the durable record and final directory as described in 9.6.
- Submission timeout means unknown outcome: GET same Build before retry, never blindly pick another.
- Ready replay/recovery confirms existing results without switching current back. Rollback requires an explicit request from the accepted Build deletion flow.
- Current protection/retention follows 9.6.

#### 9.6 Recovery and retention

Before HTTP listens:

1. Scan release records, build path indexes and keep full Creating/Prepared/Deleting entries only.
2. For Ready releases, check the record's identity and digests against `.release.json`. Leave valid records unchanged, preserving `completedAt` and `updatedAt` even when `current` still points to that version.
3. Recompute the full directory digest only for Creating or Prepared releases pending recovery. If the content is valid and `current` points to that version, persist Ready.
4. Requeue valid unactivated Prepared for activation only; committed Creating becomes Prepared first. Invalid Prepared becomes Failed/ReleaseContentInvalid without switching. Stopped Prepared stays for cleanup, not activation.
5. Invalid current does not select a latest historical version; reads can fail while readyz still succeeds, requiring administrator repair.
6. Clean expired release work directories not owned by active workers.
7. Continue Deleting using 8.10's fixed trash paths/retries.

Distinguish invalid content from storage errors. A confirmed missing directory or index, invalid file type, malformed index, or identity or digest mismatch fails Ready and Prepared releases and leaves Creating releases pending for retry. If an I/O or permission error prevents reading the index, walking the directory, inspecting a file or computing the digest, abort startup with a recovery error. Leave the affected record and `current` unchanged. Restart after storage access is restored to resume recovery from the original record.

Read Ready/Failed on demand for query/replay/delete. Update caches after persistence: retain active states, remove terminal states. Storage errors are retryable, not absence authorizing a new record.

Switching `current` preserves previous releases and their records until RpmRepo Controller explicitly requests cleanup for the deleted Build (10.4). No count or age limit prunes the release chain, so successive rollbacks can still use earlier versions. Budget storage for historical metadata, indexes and RPMs still referenced by hard links.

### 10. Concurrency, deletion and lifecycle

#### 10.1 Concurrency and locking

These are single-writer boundaries. Upload storage has a Job lock per `(project,jobName)`; repository/release use their Managers.

| Protected work | Synchronization | Scope |
|---|---|---|
| Ordinary upload | Register Pending under Job lock; active same-key requests conflict | Quota/path checks and final commit locked; network receipt unlocked |
| Artifact/Manifest | Share Job lock with logs; deduplicate sealing | Freeze/commit under lock; sign, verify and hash outside, then recheck frozen inputs |
| Sealing signatures | Service-wide bounded worker pool, default eight | Bounded queue; retryable overload; do not queue holding Job lock |
| Log stream | Job lock | Append/recover/finalize locked, never global Store disk I/O; replay captures handles/extent then reads unlocked |
| File signing | Independent slots, active sets and directories | Bounded pre-body wait; no global lock around I/O/commands; Job cleanup cancels/drains under 7.6 |
| Job deletion | Job lock after file-signing drain; global lock only for in-memory cleanup | Serial with same-Job logs/metadata; upstream still stops uploads/sealing/input users |
| Process task | Repository Manager RW lock and queued/running sets | Submit, dedup, persistence/queue markers locked; commands/materialization outside, recheck on completion |
| Release/current | Release Manager RW lock/task sets | Generate outside; state/activation inside; activation serial across targets |
| Build deletion | Check tasks/reserve Build under Manager lock | Recursive delete outside; remove indexes inside after success; other Builds progress (10.4) |
| Build stop | Release Manager then Repository Manager write locks | Persist marker serial with submit/activation; do not hold locks waiting for workers; active work returns 202 |
| Auth/SSE | Cache internal locks; Store global lock for subscriptions | Serialize publish/close/remove, nonblocking sends only; network outside; disconnect slow clients |

Take source snapshots before entering destination critical sections. Stop markers use Release Manager→Repository Manager; other cross-module calls do not nest both locks. Never execute signing commands holding Store/Repository Manager locks; Store does not call back into higher Managers. No cross-process Job/repository coordination exists; the signing-root lock protects only its own lifecycle.

Store's global lock covers the Job-lock table, Job recovery-complete markers, interrupted-log-write/sealing flags and SSE, never file operations, hashing or sync. Register a reference then release global lock before waiting for Job lock; unlock Job before decrementing. References include holders/waiters; remove zero-reference lock entries. Manifest retains its reference while temporarily releasing Job lock. Never wait for Job lock while holding global lock.

Log finalization hashes all bytes under that Job lock to exclude concurrent mutation, without blocking other Jobs. Cross-Job concurrency still shares disk capacity; do not omit fsync. Ordinary upload/RPM sealing rely on upstream shutdown/drain, not a full-duration lock; see 10.2–10.3.

#### 10.2 Cleanup entry points and lifecycle

Temporary cleanup does not trigger Job recovery. Pending uploads in unaccessed Jobs remain protected until first-access recovery or explicit deletion; TTL alone cannot discard an unconfirmed upload.

- After initialization, run CleanupTemporary once in background over Job .uploads/ only. Remove expired regular .tmp files by mtime under temporary-upload-ttl, without following symlinks or scanning other content/metadata. Recheck under Job lock and skip Pending. Concurrent disappearance counts as handled. Log sanitized scan failure, do not block readiness, retry next startup; cancel/wait at shutdown. No periodic scan means TTL is not a strict maximum lifetime.
- Before workers start, scan only history/{buildName}/.work/ and releases/.work/ per target for expired task directories under WorkTTL. Skip steps, release content, metadata, trash and symlinks. Work/trash are never public.
- RpmRepo Controller explicitly deletes process repositories and releases by Build (10.4). Work directory TTLs do not expire published versions.

Artifacts, Manifests and active logs have no automatic TTL or complete orphan scan. Job Controller integrates synchronous Job deletion through OldJob finalizers (10.3); business-history collection is not log-age cleanup by this service.

Hard links give repositories independent names for final content. Source deletion does not remove already-materialized RPMs, but unopened/unlinked inputs can disappear during materialization and future retries may be unable to read them. Cleanup only unlinks: never truncate/overwrite shared bodies. Reclaim blocks after all hard links/open references disappear.

<a id="131-job-数据同步删除"></a>

#### 10.3 Synchronous Job-data deletion

Job/OldJob share data identified by artifact instance, Project and Job name, regardless of etcd/ES object storage. Read the object's ebs.io/artifacts annotation and resolve Config/services internalURL, following default-instance rules. Missing explicit instance or configuration-read failure stops cleanup, never redirects it to another instance.

```http
DELETE /internal/v1/projects/{project}/jobs/{job}
```

- No business body. Invalid identifiers, a body or unknown body length return 400 InvalidRequest. First/repeated/already-absent deletion returns bodyless 204 only after all target data is gone; 202 never means completion.
- Remove the entire artifacts/{project}/jobs/{job}/, including originals, live/final logs, .artifacts, Manifest/seal, signed/signing/uploads/quarantine, and release subscriptions/recovery markers.
- Scope is exactly one Job, not repositories/releases/current/other Jobs/Project. Use os.Root to open parents layer by layer, reject symlink parents and compare directory identity before/after open. Unlink symlinks in the Job tree rather than following them. Sync parent afterward. Filesystem checks are not duplicate business validation.
- Upstream determines deletion eligibility, writer/sealing completion and absence of materialization/retry input users. The service does not query Job/OldJob/Build, check terminal/archive status or count repository references. Upstream also prevents late uploads recreating data.
- Filesystem errors return 503 JobDataCleanupFailed, retryable=true, Retry-After: 5. Retry the fixed directory after partial cleanup/restart, even if metadata is gone; do not depend on metadata to enumerate temporaries. Unopenable data root is storage failure, not absent Job.
- Unknown responses permit identical DELETE replay. Absence is expressed by 204; 404 may mean an unsupported route/wrong address and is not success.

Delete under Job lock, not Store global lock, without requiring metadata recovery. After success briefly lock globally to close SSE and clear Job recovery-complete markers and interrupted-log-write/sealing flags. pkg/filesigning blocks/cancels/drains this Job and cleans temporary files before Job-body removal (7.6). There is no durable deletion tombstone or post-completion reupload prevention.

Only Job Controller invokes this for deleting OldJob after original Job disappearance, confirmed archival, writer shutdown and input drain; not from the live-Job branch or dry-run. Only 204 permits removal of ebs.io/job-cleanup. On error/unknown outcome retain object/finalizer. API objects may remain after file deletion; do not recreate data to roll back. Archive intent, migration confirmation and stopped archive writes follow the [API Server archival contract](ebs-apiserver.md#job-archival-and-deletion-ebs-oldjobs), not a DELETE/Watch event alone.

API Server never directly calls Artifact Manager. BuildInfo Controller coordinates Job/OldJob deletion and Build Controller waits for BuildInfo cleanup; neither calls this endpoint directly. Acceptance is in 12.4.

<a id="132-按-build-删除过程仓和发布仓"></a>

#### 10.4 Delete process repositories and releases by Build

Both DELETEs include stop-admission → drain → delete, without a separate stop call. Controller confirms release deletion before process cleanup:

```http
DELETE /internal/v1/projects/{project}/builds/{buildName}/releases
DELETE /internal/v1/projects/{project}/builds/{buildName}/repositories
```

Each bodyless DELETE first persists an empty stop-marker directory at repositories/{project}/.stopped/{buildName}/, validates directory components and syncs parents, even if no repository ever existed. Markers are not resident, downloadable, expiring or removed with repositories; Build names are never reused.

Lock Release Manager then Repository Manager to serialize marker creation with both Submit paths and activation. A marker rejects new submissions, idempotent replay, retryable Failed resubmission and automatic activation with 409 BuildStopped. Accepted tasks may finish, but Prepared cannot activate; existing current is not rolled back.

After marker persistence, drain both Managers, reserve this Build's cleanup and synchronously remove files; do not create a background cleanup task or durable completion credential.

| Condition | Response/action |
|---|---|
| Either Manager has Creating, Deleting, actual running tasks, or Build is reserved | 202, Retry-After: 5; repeat later |
| Requested category completely cleaned | Bodyless 204; even absence/replay requires confirmed marker and drain |
| Any architecture's current references this release | 409 ReleaseInUse; preserve release, do not proceed to process cleanup |
| Invalid identifiers/body | 400 |
| Storage failure | Retryable 503, not completion |

Replay identical scope after response loss, partial cleanup or restart, without relying on in-memory completion. DELETE 404 is not success; task GET 404 does not prove late submissions are blocked.

Scan architecture directories under Project for this Build, skipping Project .stopped, without requiring metadata or querying API Server. Do not derive deletion scope from current RpmRepo repositoryUID, which may reference another Build's inherited base. Upstream protects cross-build source usage and stops Job consumers.

- Process DELETE removes history/{buildName}/ across architectures, including all steps, records, work and trash.
- Release DELETE removes releases/{buildName}, its record/atomic-write temporary files, and matching work/trash directories. Match the full name before the final random or `-deleting` suffix, not a simple prefix.
- Remove corresponding indexes/nonactive records after deletion. Never remove Job data, other Builds/Projects or inherited bases. Unlink without mutating shared bodies.
- Check every architecture's current before release deletion; preserve it and the release on conflict, without historical fallback. Upstream determines Build deletion eligibility.
- Each Manager rechecks tasks/reserves cleanup under its lock to avoid a drain/delete race. Recursive deletion runs outside global locks, allowing other Builds to query/submit/persist.
- During reservation, same-Build submit/activation/individual process repository deletion returns RepositoryDeleting/ReleaseDeleting. Remove indexes under lock on success. Release reservations on success/failure, retain indexes on failure for retry. Reservations are not durable; stop markers and active recovery protect restart.
- Validate parents, reject symlink parents, use os.Root, unlink child symlinks and sync parent. Unopenable data root is storage failure, not absence.

Order is release DELETE 204 → upstream Job/OldJob cleanup → process DELETE. Direct RpmRepo deletion also removes releases first. Only 204 advances deletion; other/unknown results retain progress for retry. Checkpoints, CleanupReady and finalizers follow [RpmRepo deletion coordination](controller-manager~rpmrepo-controller.md#7-deletion-convergence-and-parent-coordination); parent/child order follows [Build Controller 5.7](controller-manager~build-controller.md#57-build-deletion-and-derived-api-resource-cleanup). See 12.4 for acceptance.

#
### Published Build deletion and rollback

RpmRepo Controller calls `POST /internal/v1/projects/{project}/builds/{build}/releases/rollback`
with `{"targetArch":"aarch64","previousBuild":"previous-build"}`; an empty previousBuild withdraws publication.
This uses the trusted internal component network boundary and is not exposed through Gateway.
The manager durably fences the deleted build and waits for accepted work, then checks current under its release lock.
The manager only changes `current` when it still points to the deleted build. If `current` points elsewhere
or is absent, the manager syncs the directory and returns success. When a rollback needs to restore a previous
release, that release must belong to the same Project/Arch, be Ready and active, and have
a usable repomd.xml. Otherwise, 409 RollbackReleaseUnavailable preserves the pointer and build data.
Missing rollback targets are never automatically rebuilt or skipped.
Switching uses an atomic symlink rename; withdrawal removes current and the stable endpoint reports unpublished.
The manager returns 202 while draining and 204 after directory fsync. After 204, the controller can release
admission before artifact cleanup. Rollback retries preserve newer publications even after a restart.
Ordinary release DELETE retains ReleaseInUse protection; cleanup follows confirmed rollback/withdrawal.

## 11. Authentication, quotas and security

#### 11.1 Runner authentication and access

Runner sends its short-lived type=runner Token directly. Artifact Manager issues no Tokens and trusts no injected identity headers; it forwards Token to Gateway's public check:

```http
POST /auth/check
Authorization: Bearer <runner-token>
```

Gateway validates Runner JWT signature, issuer, audience, expiry and scopes structure without querying Job/Runner in API Server. Other identity types follow Gateway's own rules.

```json
{
  "authenticated": true,
  "identity": {
    "type": "runner",
    "name": "runner-ct-aarch64-01",
    "scopes": []
  },
  "expiresAt": "2026-08-11T12:00:00Z"
}
```

Require identity.type=runner and empty identity.scopes; use identity.name as Runner name. Never trust body/query/external identity headers. Reject other valid Token types.

Ordinary uploads/logs/Manifest sealing authenticate Runner identity without current-assignment lookup. Live signing authorization must not be presumed to cover all write endpoints. File signing adds Section 7 Job/Project checks. URL Project/Job locate metadata and validate stored Manifest/log scope: local integrity, not extra Artifact ownership fields.

| Operation | Checks |
|---|---|
| Upload | Validate before content receipt and confirm unexpired Token before commit |
| Manifest completion | Validate; freeze under lock, sign outside, commit under lock; caller cannot choose policy |
| Log append/status | Validate; short-lived cache allowed |
| Log completion | Revalidate Token, hash/seal target under Job lock |

SSE/active-content reads are public, without Runner Token. Deployment controls network exposure, connections, rates and bandwidth. If logs become private, both must gain user/service authentication; unguessable URLs are insufficient.

Cache by Token digest with lifetime at most min(authCacheTTL, remaining Token validity), default authCacheTTL one hour. Reject expired entries immediately; background sweep every min(authCacheTTL, one minute), independent of subsequent access. Stop/free cache on exit or later initialization failure. Never use expired cache for any completion, and do not cache authentication failures.

/auth/check requires no independent service credential, mTLS client certificate or request body; the forwarded Bearer is its only credential. Expose through TLS and rate-limit by identity/client address. Never log raw/full cached Tokens. Callers cannot request a scope check; Runner rules are above. Upload/download content bypasses Gateway.

#### 11.2 Quotas and security

| Implemented limit | Boundary |
|---|---|
| Per-file size | Bound exceptional content storage |
| Per-Job aggregate size | Bound one build's output |
| Request size and upload timeout | Bounded reads; the request deadline interrupts stalled ordinary uploads (5.1.1) |
| Multipart metadata/headers | Bound parser memory |
| Log chunk size | Cap compressed/decompressed bytes, not a separate expansion ratio |
| Per-Job log size | Bound active logs, not log rate |
| SSE queue | 64 entries/subscriber, disconnect slow consumers; no total-connection cap |

Project quotas, files/Job, ordinary Runner upload concurrency, rate and total SSE connection limits are unimplemented.

Validate identifiers/relative paths under 4.6 and filesystem boundaries under Section 4. Generate storage keys from validated scope/path. Content-Type is display-only, not proof of file type. Verify SHA-256 before completion. Structured logs/errors contain no Token or file content; content endpoints return bytes under their contracts. Content scanning is unimplemented; never automatically unpack uploaded archives.

<a id="十二容量运维与验收"></a>

### 12. Acceptance matrix

#### 12.4 Acceptance matrix

These are required checks, not evidence that every scenario has automated coverage. Tests refer to existing protocols rather than defining another state/error system.

| Scenario | Required invariant |
|---|---|
| Lazy Job recovery | 4.1: startup never reads Job metadata; recover before first read/write/seal/materialization; concurrent access recovers once without resetting active uploads; retry failures independently; deletion bypasses corruption and clears markers |
| Upload/retry/duplicates | 5.1: one body per scope; identical replay returns original, changed input conflicts |
| Upload crash | 5.1.2: inject failures around temporary sync, rename and metadata; no duplication/discard of committed content |
| Sealing versus active uploads | 5.2: freeze, original/final digest separation, identical retry/conflict, no seal on signing failure, log-only manifests |
| Signing recovery | 5.2.1: crash around signed-copy persistence, lost response, restart/fingerprint change, global limits/full queue, final downloads and cleanup races |
| Log acknowledgement loss | 6.2: enforce quota from the first chunk, replay within the window even at capacity, recover from durable index before summary update |
| Job lock lifetime | 10.1: same-Job serialization, cross-Project same-name independence, waiter references, idle-lock removal and race checks |
| Concurrent log reads/SSE | Snapshot-limited replay/open handles through append/seal/delete; single chunk event under retries; remove empty subscriptions |
| Log corruption/finalization crash | 6.2.5–6.2.6: incomplete index, short body, empty log and post-move interruption recover or mark corrupt |
| Auth/expiry | Valid Runner uploads; cache cannot extend Token expiry; Gateway outage cannot fabricate success |
| Queue/restart/delete races | 8.6/8.9/8.10: result-write failure retains Creating, no early drain; retry Deleting, deduplicate queues, wait same-ID task, fixed trash recovery |
| Process repository recovery | Unreadable index or content aborts startup without changing the record. Restored access allows Ready repair; confirmed missing or invalid content still triggers requeue. |
| Stable-entry confirmation | 9.3: dedicated unpublished code; corruption, permissions/recovery errors are not unpublished; no writes/full scan |
| Job deletion | Exact scope, retries, complete directories, preserved hard links, symlink checks, restart remnants/SSE release; archive does not delete data; remove finalizer only after OldJob cleanup |
| Build deletion | Architectures/versions, Prepared and inherited bases, current protection, exact temporary-name matching, partial/restart recovery; slow deletion outside global lock, same-Build exclusion, others progress, release reservation on failure |
| Durable stop | Persist without tasks; reject late cross-architecture submit, retryable Failed replay/activation; survive cleanup/restart; failed marker persistence cannot confirm stop |
| Capacity/backup | Measure peaks/recovery duration; restore complete directory with content/metadata consistency |

<a id="197-runner-接入与验收"></a>

##### 12.4.1 File signing

| Area | Required coverage |
|---|---|
| Authorization/scope | Non-Runner, wrong Job/Runner, deletion/non-Running, changing UID, personal/missing/unknown type, expired Token, Gateway outage; before signing and return |
| Community eligibility | Community allowed, minimal anonymous Project lookup and authenticated Job lookup; absent/invalid response rejects; community→personal prevents result return |
| Inputs/limits | Unsupported type, missing/invalid/custom key, no server defaults/mapping, remote key denial, false extensions, empty/path traversal/symlink input, size/digest mismatch, malformed multipart, slow transfer, disk/slot exhaustion |
| Results | EFI/KO/IMA parameters, nonzero exit, missing/empty/symlink/oversized reported output, distinct digests, private results; no independent-signature-verification claim |
| Client adapter | KO/IMA .ko/cms, unchanged IMA bytes, only own payload overwritten, isolated working_dir/config permissions/cleanup, stable relative TLS resolution, fixed-release summary format |
| Failure classes | Exit zero with failures, missing/duplicate summary, capture overflow and unknown nonzero exit cannot return success; no inferred codes from remote text; explicit retryable=false wins over 5xx; no raw-output leak |
| Retry/temporaries | Lost/truncated response, proxy timeout, restart resubmit original; independent duplicate directories, no result reuse, one client invocation, no failed-payload reuse/durable result index |
| Configuration/concurrency | Independent enablement with RPM disabled/local-gpg; separate limits/timeouts, no slot borrowing, invalid nonpositive config rejected; wait/resume/overflow, timeout/disconnect release, deletion/shutdown cancel waiters |
| Cleanup/exit | Every receipt/execution/transmission outcome; confirm child exit; failed cleanup pauses/retries; crash cleans only exclusive root, preserves active/Job data; other Jobs not globally blocked |
| Integration | Signed kernel/modules packaged correctly; target EFI/KO/IMA usability, RPM re-sign verification, proxy exit on Runner abort, no container Token exposure |

<a id="811-验收场景"></a>

##### 12.4.2 Process repository materialization

| Scenario | Required coverage |
|---|---|
| Initial/iterative build | No-base and multi-Job DNF-usable output; replace all RPMs of input specs, retain others; explicitly inherit confirmed versions |
| Identity/input | Same UID/input executes once; changed input conflicts; Filename and NEVRA conflicts within or across batches skip only conflicting files. Directory, index and digest agree. Manifest, RPM parsing, architecture, fingerprint and filesystem errors never publish partial content |
| Commit/recovery | Interrupt after Creating before enqueue, during commands, after directory commit and during result persistence; recover same UID; status-write failure does not regenerate |
| Input lifecycle | Source deletion preserves existing links; unopened deleted input fails MaterializationInputExpired without partial publication |
| Content access | No reads before Ready; validate paths/final file types, no listing; validate parent-race limitation as documented |

##### 12.4.3 Formal releases

| Scenario | Required coverage |
|---|---|
| Content/exclusions | DNF-usable Ready source, excluded specs absent, optional key/index digest matches, no-key release remains usable |
| Idempotency/activation | Same request once, changed input conflicts, failure preserves old version, per-request consistency and cross-request retry |
| Crash/activation retry | Retry only the result write on Prepared/Failed persistence errors; never activate a stopped release. Fail around content/current rename, directory sync and Ready; recognize current on restart, no historical auto-selection or old-Ready rollback. |
| Recovery read failures | Temporarily deny index or content reads. Startup must fail without rewriting the record and recover on restart after access is restored. Confirmed missing or invalid content still follows the state-specific rules. |
| Retention/cleanup | Preserve older releases across restart, roll back and delete successive Builds, withdraw the last version, protect current and recover persisted Deleting records |

Also validate [Job Controller deletion/archival acceptance](controller-manager~job-controller.md#103-deletion-and-archival-protocol-acceptance). Artifact Manager 204 confirms data cleanup, not simultaneous API-object/finalizer commit.

<a id="十八待完善事项"></a>

### 13. Current limitations and follow-up work

#### Current limitations

- Exclusive data-directory writes and local filesystem semantics; incomplete directory-FD traversal cannot prevent hostile parent replacement races.
- Ordinary Artifact uploads are not resumable; file-signing results are not persisted. Their retry guarantees differ (5 and 7).
- readyz 200 does not prove dependency health; no online backup barrier or complete drain/shutdown protocol exists. See operating guidance.
- Materialization/publication collect createrepo_c CombinedOutput without a memory cap or persisted truncated error output; external errors expose stable codes only.

#### Not yet implemented

- Race-resistant file access, bounded external command output, minimum upload rates.
- Complete service stop-admission/worker-drain/persistence shutdown and dependency/shutdown-aware readiness.
- Further primary-versus-RPM consistency validation, preactivation content revalidation and audit as needed.
- Project capacity, files/Job, ordinary-upload concurrency, log-rate and total SSE limits. Existing file-signing concurrency/space limits are already implemented.
- Artifact/Manifest/log retention, periodic upload-temporary cleanup, orphan scans and Project-deletion coordination. Startup temporary cleanup, Build-scoped repository cleanup and Job deletion already exist (10).
- Upload, log and repository queue metrics, plus rate limiting and aggregation of repeated failure logs.
- Reject/isolate unsupported durable schemaVersion values.
- Content scanning, Project-specific retention, cross-instance replication and external mirror publication.

#### Not yet validated

Artifact Manager, Runner signing proxy and temporary default-Script integration are implemented. Target Signatrust EFI/KO/IMA usability, real container isolation and failure recovery still require 12.4.1 integration acceptance. Automated tests do not replace target-environment evidence.

Measure capacity, startup, backup recovery and disk-failure behavior under the operating requirements. Estimates/scenarios are not achieved performance or SLA claims.

### Appendix A: API communication matrix

Paths below are received by Artifact Manager or Gateway. Frontend may use Nginx; proxy prefixes are not Artifact Manager API paths. Project/Job identify one Job.

| Caller → receiver | Method/path | Purpose | Current access |
|---|---|---|---|
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/artifacts` | Upload | Runner Bearer checked through Gateway |
| Runner → Artifact Manager | `POST /artifacts/v1/projects/{project}/jobs/{job}/signatures` | Synchronous EFI/KO/IMA signing | Runner, current Job ownership, community eligibility |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}/jobs/{job}` | Live signing ownership/state | Runner Bearer, minimal fields |
| Artifact Manager → Gateway | `GET /apis/ebs/v1/projects/{project}` | Live community eligibility | Anonymous, minimal fields |
| Monitoring → Artifact Manager | `GET /metrics` | File signing, storage capacity, inodes and collection status | No Token; monitoring network only |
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

### Appendix B: Common requests, responses and errors

#### B.1 Failure records, errors and lists

upload, repository and release own separate FailureInfo types. Upload/release use the following fields; repository adds optional `JobName string` with `json:"jobName,omitempty"` to locate invalid input. A model's FailureInfo means its own package's type.

```go
type FailureInfo struct {
	Code      string    `json:"code"`
	Message   string    `json:"message"`
	Retryable bool      `json:"retryable"`
	Time      Timestamp `json:"time"`
}

type APIError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	RequestID string         `json:"requestID"`
	Details   map[string]any `json:"details,omitempty"`
}

type ArtifactList struct {
	Items []Artifact `json:"items"`
}
```

APIError uses application/json. Depend on stable code/structured details, never parse message. Lists return every Completed Artifact for the Job ordered ascending by `(completedAt,id)`, with category filtering, no pagination cursor or filename filter.

#### B.2 HTTP request and response types

```go
type UploadArtifactMetadata struct {
	Category     ArtifactCategory `json:"category"`
	FileName     string           `json:"fileName"`
	RelativePath string           `json:"relativePath"`
	ContentType  string           `json:"contentType,omitempty"`
	Size         int64            `json:"size"`
	SHA256       string           `json:"sha256"`
}

type UploadArtifactResponse struct {
	Artifact Artifact `json:"artifact"`
}

type CompleteManifestRequest struct {
	Files []ManifestFile `json:"files"`
}

type CompleteManifestResponse struct {
	State              ManifestState `json:"state"`
	ArtifactCount      int           `json:"artifactCount"`
	Digest             string        `json:"digest"`
	UploadDigest       string        `json:"uploadDigest"`
	SigningFingerprint string        `json:"signingFingerprint"`
}

type LogStatusResponse struct {
	Stream         string         `json:"stream"`
	State          LogStreamState `json:"state"`
	NextSequence   int64          `json:"nextSequence"`
	CommittedBytes int64          `json:"committedBytes"`
	ArtifactID     string         `json:"artifactID,omitempty"`
	UpdatedAt      Timestamp      `json:"updatedAt"`
}

type CompleteLogRequest struct {
	Stream       string `json:"stream"`
	LastSequence int64  `json:"lastSequence"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

type CompleteLogResponse struct {
	State        LogStreamState `json:"state"`
	ArtifactID   string         `json:"artifactID"`
	RelativePath string         `json:"relativePath"`
	Size         int64          `json:"size"`
	SHA256       string         `json:"sha256"`
}

type SSELogData struct {
	Encoding string `json:"encoding"` // always base64
	Content  string `json:"content"`
}

type SSECompleteData struct {
	ArtifactID string `json:"artifactID"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}
```

Project/Job ownership comes from paths, not duplicate/overriding metadata. The service fills Artifact ID, state, StorageKey and timestamps; authenticated identity supplies Manifest/LogStream RunnerName. Upload empty files with zero content. Empty-log completion uses lastSequence=-1, size=0 and SHA-256 of empty input. Manifest files cannot be empty; Jobs with no files to archive create no Manifest. Job Status gains no artifactCount/artifactState.

#### B.3 Repository and release requests/responses

These are business-layer structures. Inject Project/BuildName from HTTP routes, never duplicate them in bodies. Field validation and state responses are in 8.5–8.6 and 9.2–9.3.

```go
type CreateRepositoryRequest struct {
	RepositoryUID     string              `json:"repositoryUID"`
	RepositoryName    string              `json:"repositoryName"`
	Project           string              `json:"project"`
	BuildName         string              `json:"buildName"`
	TargetArch        string              `json:"targetArch"`
	BaseRepositoryUID string              `json:"baseRepositoryUID,omitempty"`
	Manifests         []ManifestReference `json:"manifests"`
}

type RepositoryWarning struct {
	Code    string `json:"code"`
	JobName string `json:"jobName"`
	Message string `json:"message"`
}

type RepositoryResponse struct {
	RepositoryUID    string              `json:"repositoryUID"`
	State            RepositoryState     `json:"state"`
	Attempt          int                 `json:"attempt"`
	PollAfterSeconds int                 `json:"pollAfterSeconds,omitempty"`
	ContentURL       string              `json:"contentURL,omitempty"`
	Failure          *FailureInfo        `json:"failure,omitempty"`
	Warnings         []RepositoryWarning `json:"warnings,omitempty"`
	CreatedAt        Timestamp           `json:"createdAt"`
	UpdatedAt        Timestamp           `json:"updatedAt"`
	CompletedAt      *Timestamp          `json:"completedAt,omitempty"`
}

type CreateReleaseRequest struct {
	BuildName           string   `json:"buildName"`
	Project             string   `json:"project"`
	TargetArch          string   `json:"targetArch"`
	SourceRepositoryUID string   `json:"sourceRepositoryUID"`
	ExcludeSpecs        []string `json:"excludeSpecs,omitempty"`
}

type ReleaseResponse struct {
	BuildName        string       `json:"buildName"`
	State            ReleaseState `json:"state"`
	PollAfterSeconds int          `json:"pollAfterSeconds,omitempty"`
	ContentURL       string       `json:"contentURL,omitempty"`
	Failure          *FailureInfo `json:"failure,omitempty"`
	CreatedAt        Timestamp    `json:"createdAt"`
	UpdatedAt        Timestamp    `json:"updatedAt"`
	CompletedAt      *Timestamp   `json:"completedAt,omitempty"`
}
```

#### B.4 Common errors and caller handling

| Situation | Handling |
|---|---|
| Same key/metadata upload | Return existing Completed Artifact or allow whole-file retry after failure |
| Same key/different metadata | 409 IdempotencyConflict |
| Same key still uploading | 409 UploadInProgress |
| Size/SHA-256 mismatch | 422; delete temporary content; Runner retries whole file |
| Ordinary upload read timeout | Retryable 408 UploadTimeout; remove temporary content and mark admitted uploads Failed for same-key retry |
| Failure state could not be persisted | Retryable 503 StorageError; recover on next access (5.1.2) |
| Other upload body read errors | Clean temporary content, 422 ArtifactChecksumMismatch |
| Invalid metadata/file part order/type/headers | 400 InvalidMultipartRequest |
| Metadata decode/size/field failure | 422 InvalidArtifactMetadata |
| Extra part after file or streamed-body validation failure | 422 ArtifactChecksumMismatch |
| Job total upload quota | 413 JobQuotaExceeded |
| Repository/release queue full | 429, Retry-After: 5; not general rate limiting |
| Temporary creation/upload commit failure | 503 StorageError |
| Upload disk full | Body-validation or storage error according to phase, not uniformly 507 |
| Unknown upload outcome | Same-key retry returns original Artifact or receives the whole file again |
| New/completing upload after Manifest Completed | 409 ManifestAlreadyCompleted; only identical Completed replay returns original |
| New/completing upload while frozen, not Completed | 409 ManifestSealing; identical already-Completed uploads retain original receipts |
| Manifest references incomplete/mismatched Artifact | 422, no manifest mutation; caller corrects/retries |
| Different Manifest after freeze/completion | 409 ManifestConflict; preserve original input/manifest |
| Unknown sealing outcome | GET unique Manifest; confirm Completed/uploadDigest; 5.2 governs signing/retry |
| Log sequence gap | 409 with nextSequence; retransmit there |
| Duplicate log sequence | Acknowledge identical chunks within the window per 6.2.1; otherwise 409, no mutation |
| New log bytes exceed total capacity | 413, no mutation |
| Final log size/digest mismatch | 422, retain active content for query/retry |
| SSE replay window exceeded | 409; fill via active-log Range |
| SSE network interruption | Browser Last-Event-ID reconnect, next sequence |
| UI cannot establish SSE resume point | Close SSE, Range from saved byte offset, reconnect |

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
| `--upload-timeout` | `2h` | Must be positive. Ordinary upload request and body read deadline; single Manifest sealing deadline including signing queue and execution |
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
| `--release-public-key` | Empty | Read-only key; omitted from releases when empty and signing disabled |

#### C.4 Build-file signing

| Flag | Default | Meaning |
|---|---|---|
| `--file-signing-enabled` | `false` | Independent enablement, no RPM-switch change |
| `--file-signing-timeout` | `2m` | Sign/output-check timeout within request deadline |
| `--file-signing-workers` | `8` | Service-wide active request limit; slot lifetime in 7.5 |

Reuse signatrust-config without requiring RPM enablement or an RPM verification key. Startup/key authorization is defined in 7.2.
