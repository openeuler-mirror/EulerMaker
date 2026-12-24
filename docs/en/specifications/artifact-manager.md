# artifact-manager Functional Specification

[Chinese](../../zh/specifications/artifact-manager.md) | English

## 1. Overview

### 1.1 Purpose

Artifact Manager receives artifacts and live logs from Runner, confirms each Job's final file set, builds immutable intermediate RPM repositories from controller-selected batches and serves releases at stable URLs. It also signs files for authorized builds.

### 1.2 Scope

Developers, testers, operators and repository consumers can use this specification to verify uploads, log recovery, both signing workflows, repository generation, publication and cleanup. Check receipts, manifest state, repository records and stable endpoints independently.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| Artifact | A regular file or finalized log with an ID, relative path, size and digest |
| Upload receipt | Server acknowledgement of the original file used for retries and manifest submission |
| Log chunk | Sequentially numbered bytes that may span line boundaries |
| Finalization | Validate input and persist a complete log or file inventory for consumption |
| Manifest | Unique upload inventory per project and Job name recording final files and digests |
| Intermediate repository materialization | Create an independently readable RPM version from a base and a batch of finalized Jobs |
| Publication | Generate a release from a specific intermediate repository and switch the stable project and architecture endpoint |
| `current` | Link to the active release directory determining what the stable URL serves |

### 1.4 Responsibilities and boundaries

Runner collects output, submits originals and manifests and reports Job results. The RpmRepo Controller selects batches and publication policy and updates status. The Job Controller schedules deletion. Artifact Manager processes files, generates repositories and performs cleanup without directly modifying Job, Build or RpmRepo resources.

## 2. Functional architecture

### 2.1 Functional areas

| Stage | Main inputs | Completion evidence |
| --- | --- | --- |
| Artifact management | File and metadata | Original receipt |
| Log management | Sequential chunks, total size and digest | Committed progress and final log Artifact |
| Manifests and signing | Receipts, signing policy or independent signing request | Completed Manifest or synchronous signing response |
| Intermediate repositories | Base repository and Job batch | Ready record and version-specific URL |
| Publication | Ready intermediate repository, exclusions and target architecture | Release status and stable URL |
| Data cleanup | Exact Job or build scope and history retention policy | Deletion confirmed or still pending |
| Operations | Service configuration, Runner identity and disk state | Authentication outcome, recovery progress and metrics |

Files become queryable individually after upload. Repository generation also requires a finalized manifest containing valid RPMs. Ready intermediate repositories support subsequent builds. Submit and activate releases separately.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [AM-ART-001](#am-art-001) | Artifact management | Upload and validate regular files | Supported |
| [AM-ART-002](#am-art-002) | Artifact management | Recognize retries and recover incomplete files | Supported |
| [AM-ART-003](#am-art-003) | Artifact management | List and download artifacts | Supported |
| [AM-LOG-001](#am-log-001) | Log management | Append chunks and check progress | Supported |
| [AM-LOG-002](#am-log-002) | Log management | Read history and subscribe to live output | Supported |
| [AM-LOG-003](#am-log-003) | Log management | Finalize container logs | Supported |
| [AM-SEAL-001](#am-seal-001) | Manifests and signing | Submit and verify Job manifests | Supported |
| [AM-SEAL-002](#am-seal-002) | Manifests and signing | Sign and verify manifest RPMs | Supported |
| [AM-SEAL-003](#am-seal-003) | Manifests and signing | Sign files during builds | Supported |
| [AM-REPO-001](#am-repo-001) | Intermediate repositories | Submit and query materialization batches | Supported |
| [AM-REPO-002](#am-repo-002) | Intermediate repositories | Verify manifests and RPM ownership | Supported |
| [AM-REPO-003](#am-repo-003) | Intermediate repositories | Create immutable intermediate repositories | Supported |
| [AM-REL-001](#am-rel-001) | Publication | Prepare releases from intermediate repositories | Supported |
| [AM-REL-002](#am-rel-002) | Publication | Activate releases at stable endpoints | Supported |
| [AM-REL-003](#am-rel-003) | Publication | Browse and consume releases | Supported |
| [AM-REL-004](#am-rel-004) | Publication | Roll back or withdraw the current release | Supported |
| [AM-GC-001](#am-gc-001) | Data cleanup | Delete one Job's artifacts and logs | Supported |
| [AM-GC-002](#am-gc-002) | Data cleanup | Stop and clean build repositories | Supported |
| [AM-GC-003](#am-gc-003) | Data cleanup | Reclaim historical releases | Supported |
| [AM-OPS-001](#am-ops-001) | Operations | Authenticate Runner | Supported |
| [AM-OPS-002](#am-ops-002) | Operations | Recover persistent state and monitor storage | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| ebs-gateway | Verify tokens and provide Job and project data for signing | Deny operations when identity or live authorization cannot be confirmed |
| Persistent filesystem | Store contents, indexes, receipts, directories and release pointers | Blocked writes or recovery delay commit confirmation |
| `rpm` and `createrepo_c` | Read package headers and generate repository metadata | Affected generation fails |
| GPG or Signatrust | Sign and verify RPMs as configured | With signing enabled, never publish unverified manifests |
| Signatrust | Sign files on demand during execution | Independent signing fails without local GPG fallback |

## 3. Functional requirements

### 3.1 Artifact management

<a id="am-art-001"></a>

#### 3.1.1 Upload and validate regular files

| Property | Specification |
| --- | --- |
| Feature ID | `AM-ART-001` |
| Actors | Runner |
| Trigger | Artifacts ready |
| Preconditions | Authenticated Runner and Job accepting files |
| Inputs | Project, Job name, idempotency key, metadata and body |
| Outputs and postconditions | Store file and return original receipt with Artifact ID, size and SHA-256 |
| Error handling | Reject completion on invalid paths, exceeded limits or size or digest mismatch |
| Acceptance criteria | [AM-AC-001](#am-ac-001) |

**Business rules**

Receive multipart `metadata` followed by `file`. Register Pending, stream to temporary storage, verify size and digest and commit file and metadata. A single completed file alone cannot serve as finalized repository input.

<a id="am-art-002"></a>

#### 3.1.2 Recognize retries and recover incomplete files

| Property | Specification |
| --- | --- |
| Feature ID | `AM-ART-002` |
| Actors | Runner |
| Trigger | Lost response or interruption during commit |
| Preconditions | Original project and Job name |
| Inputs | `Idempotency-Key`, metadata and existing upload |
| Outputs and postconditions | Confirm previous result or retransmit entire file with original Artifact ID |
| Error handling | Conflicting metadata for the same key preserves the original and returns conflict |
| Acceptance criteria | [AM-AC-002](#am-ac-002) |

**Business rules**

Within a Job compare category, filename, relative path, content type, size and digest by key. Completed requests return original receipts. Verify existing final bytes before repairing Pending records. Failed uploads accept matching full retries without byte-level resume.

<a id="am-art-003"></a>

#### 3.1.3 List and download artifacts

| Property | Specification |
| --- | --- |
| Feature ID | `AM-ART-003` |
| Actors | Users and build tools |
| Trigger | Request list or file |
| Preconditions | Valid project, Job and file identifiers |
| Inputs | Category filter, Artifact ID, Range or conditional headers |
| Outputs and postconditions | Completed files, full or partial bytes or cache validation |
| Error handling | Never fall back to unsigned originals for missing or corrupt signed files |
| Acceptance criteria | [AM-AC-003](#am-ac-003) |

**Business rules**

Originals are readable before manifest completion. Afterwards serve final manifest content. Signed RPMs retain ID and logical path. Size, digest, ETag and ranges reflect final bytes.

### 3.2 Log management

<a id="am-log-001"></a>

#### 3.2.1 Append chunks and check progress

| Property | Specification |
| --- | --- |
| Feature ID | `AM-LOG-001` |
| Actors | Runner |
| Trigger | Container output or uncertain chunk acknowledgement |
| Preconditions | Valid Runner token and combined stream |
| Inputs | Sequence, original digest and raw or gzipped chunk |
| Outputs and postconditions | Persist contiguous bytes and return next sequence and committed size |
| Error handling | Gaps return SequenceGap and mismatched duplicates return SequenceConflict |
| Acceptance criteria | [AM-AC-004](#am-ac-004) |

**Business rules**

Check decompressed size and digest. Acknowledge after syncing content and complete index record. Replaying identical confirmed chunks adds no bytes. Query progress to select the next chunk.

<a id="am-log-002"></a>

#### 3.2.2 Read history and subscribe to live output

| Property | Specification |
| --- | --- |
| Feature ID | `AM-LOG-002` |
| Actors | Users and frontend |
| Trigger | View logs or reconnect |
| Preconditions | Log exists |
| Inputs | Content request, `afterSequence` or `Last-Event-ID` |
| Outputs and postconditions | Read committed bytes and receive later output and completion via SSE |
| Error handling | 409 ReplayWindowExceeded requires historical catch-up |
| Acceptance criteria | [AM-AC-005](#am-ac-005) |

**Business rules**

Prefer Last-Event-ID over afterSequence and start at the following chunk. Without position start at the tail. Events carry Base64 data. Slow subscribers can reconnect without blocking writers.

<a id="am-log-003"></a>

#### 3.2.3 Finalize container logs

| Property | Specification |
| --- | --- |
| Feature ID | `AM-LOG-003` |
| Actors | Runner |
| Trigger | Workload exits and output drains |
| Preconditions | All chunks acknowledged |
| Inputs | Stream, final position, size and digest |
| Outputs and postconditions | Produce mandatory `logs/container.log` artifact for manifest |
| Error handling | Reject position or digest mismatches and prohibit new appends after finalization |
| Acceptance criteria | [AM-AC-006](#am-ac-006) |

**Business rules**

Persist Finalizing for restart. Complete index records establish the durable boundary. Truncate uncommitted trailing bytes as needed. Missing committed bytes indicate corruption.

### 3.3 Manifests and signing

<a id="am-seal-001"></a>

#### 3.3.1 Submit and verify Job manifests

| Property | Specification |
| --- | --- |
| Feature ID | `AM-SEAL-001` |
| Actors | Runner and materialization service |
| Trigger | Required files and logs uploaded |
| Preconditions | Valid upload records for this Job |
| Inputs | Original receipts, relative paths, sizes and digests |
| Outputs and postconditions | Unique Completed Manifest queryable by project and Job |
| Error handling | Reject missing logs, mismatched receipts or changed frozen inputs |
| Acceptance criteria | [AM-AC-007](#am-ac-007) |

**Business rules**

Freeze inputs before optional signing. Expose the final manifest after atomic commit. `uploadDigest` identifies the original request and `digest` verifies final content. Query and compare upload digest after response loss. Logs alone suffice without regular artifacts.

<a id="am-seal-002"></a>

#### 3.3.2 Sign and verify manifest RPMs

| Property | Specification |
| --- | --- |
| Feature ID | `AM-SEAL-002` |
| Actors | Release administrators and Runner |
| Trigger | RPM signing enabled during finalization |
| Preconditions | Valid signer and verification public key |
| Inputs | Frozen inputs, original RPMs and signing settings |
| Outputs and postconditions | Keep original receipts and record verified copies in final manifest |
| Error handling | Signing, verification or recovery fingerprint failure prohibits unsigned completion |
| Acceptance criteria | [AM-AC-008](#am-ac-008) |

**Business rules**

Disabled by default. Select `local-gpg` or `signatrust`. Sign private copies only. Verified results take effect with the manifest. Materialization and publication reuse final bytes without signing again.

<a id="am-seal-003"></a>

#### 3.3.3 Sign files during builds

| Property | Specification |
| --- | --- |
| Feature ID | `AM-SEAL-003` |
| Actors | Runner signing proxy |
| Trigger | Container submits through proxy |
| Preconditions | File signing and Signatrust enabled for a community project Job |
| Inputs | Runner token, signing type, metadata and original file |
| Outputs and postconditions | Return verified output synchronously and remove temporary files |
| Error handling | Reject mismatched ownership, aborted Jobs or inactive execution. Overload may return 429 with retry guidance. |
| Acceptance criteria | [AM-AC-009](#am-ac-009) |

**Business rules**

Read live Job and project. Require node matching token identity, no deletion marker and Running/Running. Independent of manifest finalization, this operation keeps no queryable persistent result. Repeating a lost request may call the backend again.

### 3.4 Intermediate repositories

<a id="am-repo-001"></a>

#### 3.4.1 Submit and query materialization batches

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REPO-001` |
| Actors | RpmRepo Controller |
| Trigger | Submit completed Jobs |
| Preconditions | Verifiable request identity and batch |
| Inputs | Project, build, architecture, `repositoryUID`, optional base and Job manifest references |
| Outputs and postconditions | Persist Creating before queueing. Query by UID for progress, failure or Ready. |
| Error handling | Reject conflicting digests for one UID, expired inputs and duplicate references |
| Acceptance criteria | [AM-AC-010](#am-ac-010) |

**Business rules**

Deterministic UID provides idempotency. Duplicate active submissions do not requeue. Return previous Ready or permanent failure. Resubmitting an identical retryable failure increments attempts.

<a id="am-repo-002"></a>

#### 3.4.2 Verify manifests and RPM ownership

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REPO-002` |
| Actors | RpmRepo Controller |
| Trigger | Background materialization begins |
| Preconditions | Readable manifests, files and RPM headers |
| Inputs | Each Job's `packages/` files, final digests, target architecture and base identity |
| Outputs and postconditions | Validated RPMs grouped by source package |
| Error handling | Fail incomplete manifests, missing RPMs, corruption or wrong architecture. Identify the offending Job when possible. |
| Acceptance criteria | [AM-AC-011](#am-ac-011) |

**Business rules**

Each Job needs at least one RPM under `packages/`. Group binaries by SOURCERPM and sources by their own name. Accept target architecture, noarch and src. A source RPM alone can qualify.

<a id="am-repo-003"></a>

#### 3.4.3 Create immutable intermediate repositories

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REPO-003` |
| Actors | RpmRepo Controller and downstream builds |
| Trigger | Batch validated |
| Preconditions | Optional base must be Ready for the same project and architecture |
| Inputs | Base content, source package set, verified RPMs and metadata tools |
| Outputs and postconditions | New Ready repository and read-only address with original unchanged |
| Error handling | Hard link, metadata or directory commit failures leave workspace inaccessible |
| Acceptance criteria | [AM-AC-012](#am-ac-012) |

**Business rules**

Replace base packages by source, including removal of obsolete subpackages. Reuse unaffected RPMs, regenerate metadata and commit the version directory. Confirm only after directory validation and durable Ready.

### 3.5 Publication

<a id="am-rel-001"></a>

#### 3.5.1 Prepare releases from intermediate repositories

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REL-001` |
| Actors | RpmRepo Controller |
| Trigger | Submit publication |
| Preconditions | Ready source matching project, build and architecture |
| Inputs | Build name, `sourceRepositoryUID`, architecture and optional `excludeSpecs` |
| Outputs and postconditions | Separate release directory recorded Prepared for activation |
| Error handling | Input conflicts, invalid sources or metadata errors prevent switching |
| Acceptance criteria | [AM-AC-013](#am-ac-013) |

**Business rules**

Exclude all RPMs of specified source packages. Reuse metadata without exclusions and regenerate otherwise. Check repomd.xml and referenced files. Include the release public key if configured. Keep source unchanged.

<a id="am-rel-002"></a>

#### 3.5.2 Activate releases at stable endpoints

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REL-002` |
| Actors | Repository consumers and BuildInfo Controller |
| Trigger | Release prepared or activation resumes after restart |
| Preconditions | Complete target directory |
| Inputs | Project, architecture, release record and `current` pointer |
| Outputs and postconditions | Atomically switch the stable endpoint and confirm Ready |
| Error handling | Retry transient activation errors. Never automatically substitute history for a broken pointer. |
| Acceptance criteria | [AM-AC-014](#am-ac-014) |

**Business rules**

Persist content and activation separately. Serve the previous version until switching. During recovery verify pointer and directory identity and complete status for valid switched content. Reading the stable endpoint never initiates publication.

<a id="am-rel-003"></a>

#### 3.5.3 Browse and consume releases

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REL-003` |
| Actors | Repository users and build tools |
| Trigger | Open project, architecture or file |
| Preconditions | Release available |
| Inputs | Directory, page, file path and conditions |
| Outputs and postconditions | List architectures and public directories including Packages and repodata. Serve RPMs and metadata at stable URLs. |
| Error handling | Reject invalid pages and paths. Unreadable existing releases return service unavailable. |
| Acceptance criteria | [AM-AC-015](#am-ac-015) |

**Business rules**

Browse only current content. Read `repodata/repomd.xml` to check publication. Distinguish absent pointers from damaged releases to avoid treating storage failure as first use.

<a id="am-rel-004"></a>

#### 3.5.4 Roll back or withdraw the current release

| Property | Specification |
| --- | --- |
| Feature ID | `AM-REL-004` |
| Actors | RpmRepo Controller |
| Trigger | Request rollback before deleting a published build |
| Preconditions | Build and architecture identified |
| Inputs | `targetArch` and `previousBuild` |
| Outputs and postconditions | Switch to valid predecessor or remove stable endpoint when none exists |
| Error handling | 202 while draining. Required unavailable rollback returns 409 RollbackReleaseUnavailable and preserves current release. |
| Acceptance criteria | [AM-AC-016](#am-ac-016) |

**Business rules**

Persist a stop for the deleting build first. Switch or withdraw only if current still references it. Require a non-stopped Ready predecessor with usable index for the same project and architecture. Return 204 after directory sync. The control plane subsequently releases admission.

### 3.6 Data cleanup

<a id="am-gc-001"></a>

#### 3.6.1 Delete one Job's artifacts and logs

| Property | Specification |
| --- | --- |
| Feature ID | `AM-GC-001` |
| Actors | Job Controller |
| Trigger | Delete named Job data |
| Preconditions | Writers stopped and input dependencies released |
| Inputs | Artifact instance, project and Job name |
| Outputs and postconditions | Synchronously remove directory and memory state and return 204 |
| Error handling | Filesystem errors are retryable. An inaccessible root cannot establish absence. |
| Acceptance criteria | [AM-AC-017](#am-ac-017) |

**Business rules**

Job and OldJob share artifacts. Remove files, logs, manifests, signed copies and temporary uploads. Repeat deletion of absent data returns 204. Other Jobs and repositories remain unaffected.

<a id="am-gc-002"></a>

#### 3.6.2 Stop and clean build repositories

| Property | Specification |
| --- | --- |
| Feature ID | `AM-GC-002` |
| Actors | RpmRepo Controller |
| Trigger | Delete release or intermediate repositories for a build |
| Preconditions | Caller coordinated disuse and current release handling |
| Inputs | Project, build and repository category |
| Outputs and postconditions | Persist stop and remove selected category after producers drain |
| Error handling | 202 during active work. ReleaseInUse protects current release from direct deletion. |
| Acceptance criteria | [AM-AC-018](#am-ac-018) |

**Business rules**

Both endpoints stop further production for the build. Delete release and intermediate directories independently. Controllers clean releases first and wait for descendant cleanup before removing intermediate repositories. Only 204 confirms the requested category is clean.

<a id="am-gc-003"></a>

#### 3.6.3 Reclaim historical releases

| Property | Specification |
| --- | --- |
| Feature ID | `AM-GC-003` |
| Actors | Operators |
| Trigger | Initial scan after startup and periodic scans |
| Preconditions | Release records readable by project and architecture |
| Inputs | Ready records, update times, count, retention age and current pointer |
| Outputs and postconditions | Reclaim only noncurrent versions beyond both count and age limits |
| Error handling | Log scan failures and wait for later scans without changing release selection |
| Acceptance criteria | [AM-AC-019](#am-ac-019) |

**Business rules**

Group by project and architecture. Keep the configured newest records by UpdatedAt and additionally protect current. Measure age from UpdatedAt. Preserve source repositories and original artifacts.

### 3.7 Operations

<a id="am-ops-001"></a>

#### 3.7.1 Authenticate Runner

| Property | Specification |
| --- | --- |
| Feature ID | `AM-OPS-001` |
| Actors | Runner, Gateway |
| Trigger | Runner credentials required |
| Preconditions | Gateway check endpoint and trust configured |
| Inputs | Bearer token, verified identity and expiry |
| Outputs and postconditions | Authenticated Runner name for this operation |
| Error handling | Reject invalid tokens, wrong type, empty name or nonempty scopes. Never cache failures. |
| Acceptance criteria | [AM-AC-020](#am-ac-020) |

**Business rules**

Verify through Gateway `/auth/check`. Limit successful caching to remaining token lifetime. Ordinary writes skip live assignment checks. Signing separately verifies Job and project.

<a id="am-ops-002"></a>

#### 3.7.2 Recover persistent state and monitor storage

| Property | Specification |
| --- | --- |
| Feature ID | `AM-OPS-002` |
| Actors | Operators |
| Trigger | Startup, restart or monitoring |
| Preconditions | Accessible storage with exclusive writer |
| Inputs | Durable records, workspaces, committed versions and filesystem statistics |
| Outputs and postconditions | Resume recoverable tasks and serve probes and metrics |
| Error handling | Collection success reports 0 on storage statistics failure. Check individual release endpoints separately. |
| Acceptance criteria | [AM-AC-021](#am-ac-021) |

**Business rules**

Infer committed steps from persistent records and final directories. Stop markers prevent regeneration during cleanup. Probe responses alone cannot establish availability of every file, signer and repository.

## 4. Interface specification

### 4.1 External interfaces

Job endpoints share `/artifacts/v1/projects/{project}/jobs/{job}`. Section 7 distinguishes public reads and authenticated operations.

| Method and relative path | Purpose | Key constraints |
| --- | --- | --- |
| `POST /artifacts` | Upload one file | Supply `Idempotency-Key` with JSON metadata before binary content |
| `GET /artifacts` | List completed artifacts | Filter by `category` |
| `GET /artifacts/{id}/content` | Download artifact | Supports Range, ETag and If-None-Match |
| `POST /manifest/complete`, `GET /manifest` | Submit or read Job manifest | Build from original receipts and verify final state and upload digest |
| `POST /logs/chunks` | Append chunk | `X-Log-Stream` must be `combined`, `X-Log-Sequence` increases from 0 and `X-Content-SHA256` covers decompressed bytes |
| `GET /logs/status` | Check progress | Read `nextSequence` and `committedBytes` |
| `GET /logs/content`, `GET /logs/stream` | Read committed bytes or subscribe via SSE | Read byte ranges and resume events by sequence |
| `POST /logs/complete` | Finalize log | Supply `stream`, `lastSequence`, `size` and `sha256` |
| `POST /signatures` | Build-time file signing | Separate JSON metadata and original file parts with direct signing response |

The following reads are relative to the service root.

| Path | Purpose |
| --- | --- |
| `/repositories/{project}/builds/{buildName}/{repositoryUID}/{path}` | Read files from a specific Ready intermediate version |
| `/repositories/{project}/`, `/repositories/{project}/{arch}/` | Browse current release. The latter also serves as stable DNF URL. |
| `/repositories/{project}/{arch}/repodata/repomd.xml` | Read current repository index |
| `/healthz`, `/readyz`, `/metrics` | Check HTTP responses and metrics |

### 4.2 Internal interfaces

Controller management routes use `/internal/v1`. Here `B` represents `/projects/{project}/builds/{buildName}` under that prefix.

| Method and relative path | Action | Confirmation |
| --- | --- | --- |
| `POST B/repositories` | Submit materialization | Query by request repositoryUID |
| `GET B/repositories/{repositoryUID}` | Inspect batch | Check Ready, content URL or failure details |
| `DELETE B/repositories` | Clean all intermediate versions for this build | 202 pending, 204 complete |
| `POST B/releases`, `GET B/releases` | Submit or inspect release | Query by build name |
| `POST B/releases/rollback` | Roll back to named build or withdraw | 202 pending, 204 confirms endpoint handling |
| `DELETE B/releases` | Clean releases for this build | Release current protection first. 204 confirms completion. |
| `DELETE /projects/{project}/jobs/{job}` | Delete one Job's data | No request body. Only 204 confirms completion. |

Artifact Manager checks Bearer tokens through Gateway `POST /auth/check`. Build signing also queries current Job and Project. Artifact bytes bypass Gateway.

### 4.3 Interface constraints

- Locate Job data by instance, project and Job name. Retry and clean on the original instance. Path project and build names scope repository operations.
- Confirm uploads, appends, manifests and repositories using idempotency keys, sequences, manifest digests and repository request identities respectively. Preserve original requests across uncertain outcomes.
- 202 indicates acceptance or draining only. Check business status even after 200, including permanent Failed.
- Use error code, `retryable` and applicable `Retry-After` to decide retries. Verify original input on conflicts and validation errors.

## 5. Capabilities and limits

### 5.1 Supported features

| Capability | Scope and limits |
| --- | --- |
| File storage | Exclusive local persistent directory with file sync, atomic rename and same-filesystem hard links |
| Upload recovery | Whole regular files, chunked log resume and display-only SSE |
| Signing | Deployment policy for RPMs at finalization and synchronous on-demand signing for independent files. Enable separately. |
| Intermediate repositories and publication | Reuse same-project and architecture bases, replace or exclude by source package, switch stable pointers and roll back explicitly |
| Lifecycle | Controllers delete Job and build data. Release history also supports retention. |
| Deployment limits | No shared active writers or copy fallback for cross-filesystem link failures |

### 5.2 Capacity and limits

Service defaults and fixed protocol limits follow. Check Runner, proxy and filesystem limits as well.

| Item | Default or limit |
| --- | --- |
| Listener and storage | Listen on `:8081` with data root `/var/lib/ebs-artifacts` and 30-second shutdown grace |
| Identity cache | Up to 1 hour bounded by token expiry |
| Regular uploads | 25 GiB per file, 100 GiB per Job, 64 KiB metadata, 2-hour timeout and 24-hour temporary retention |
| Logs | 256 KiB per chunk, 1 GiB per Job and SSE replay of 1024 chunks |
| RPM signing | Off by default, 8 parallel RPMs and 2 minutes per signature |
| Build file signing | Off by default, concurrency 8, 30-second queue wait, 2-minute signing and output check timeout, 10-minute total deadline and 512 MiB per input or output |
| Intermediate repository | 2 workers, queue 100, 30-minute timeout and 24-hour workspace retention |
| Metadata generation | `createrepo_c` concurrency defaults to the smaller of visible CPU count and 8 |
| Publication | 1 worker, queue 20, 30-minute timeout and 24-hour workspace retention |
| Release history | Keep newest 2. Older noncurrent releases expire after 7 days. Scan after initialization and hourly. |

Runner spool and service ingestion limits are independent. Defaults allow 4 GiB locally and 1 GiB remotely. Check both and free disk space before increasing log size.

### 5.3 Compatibility requirements

Back up content, metadata, manifests, indexes, release records and current pointers consistently before upgrading. Check pending finalizations and original signer fingerprints before changing signing settings.

For release rollback and deletion admission, upgrade Artifact Manager first, all API Server instances second and Controller Manager last. Verify access to original instances and retention of required predecessors.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Observable outcome | Recovery |
| --- | --- | --- |
| Missing receipt | Original file and key retained | Retry with original metadata and key and verify existing result |
| Conflicting or missing chunk | 409 without progress | Check status and resume from confirmed position |
| SSE disconnected too long | 409 ReplayWindowExceeded | Read historical bytes then reconnect at corresponding sequence |
| Manifest signing incomplete | Final manifest unavailable | Query and continue with original input and retry guidance |
| Lost build signing response | No durable result to query | Resubmit original under client policy allowing repeated backend work |
| Expired materialization input | 410 MaterializationInputExpired possible before admission | Recheck inputs or base without assuming an empty baseline |
| Stable repository unpublished | 404 ReleaseNotPublished | Treat as no published version |
| Published content or storage inaccessible | 503 ReleaseContentUnavailable or ReleaseStorageUnavailable | Preserve selection and verify records and storage before retry |
| Rollback target unavailable | 409 RollbackReleaseUnavailable | Retain current and check specified predecessor without skipping versions |
| Job cleanup incomplete | 503 JobDataCleanupFailed | Repair storage and retry same Job until 204 |

### 6.2 Recovery behavior

On restart verify final files against records and reconstruct log progress from complete index entries. Reuse frozen manifest inputs and keep unfinished signed copies private.

For committed intermediate directories missing Ready, verify directory and index before recording status. Recover committed inactive releases to Prepared and continue activation. Complete records when current identifies valid content. Investigate invalid pointers without guessing from directory timestamps.

Retry deletion using original target and stop marker. Restart cannot reactivate deleting builds. Ordinary Job deletion cannot permanently prevent late uploads. Callers must first stop writes and release consumers.

## 7. Security and permissions

### 7.1 Authentication

Runner sends Bearer tokens directly. Require Gateway-confirmed `type=runner` with nonempty name and empty scopes. Cache successful authentication only until expiry. Use HTTPS with trusted Gateway CA in production.

### 7.2 Permission matrix

| Callers | Action | Access boundary |
| --- | --- | --- |
| Public readers | Lists, downloads, manifests, log bytes, SSE and repositories | No user token required. Restrict reachability, concurrency and bandwidth at deployment. |
| Runner | Regular uploads, log appends, progress and finalization of logs and manifests | Verify Runner identity without live assignment checks per request |
| Runner signing proxy | Build file signing | Also check live community project, Job identity, assignment, deletion and execution phase |
| Controllers | Create, inspect and delete repositories and releases, roll back and delete Job data | `/internal/v1` lacks component token checks. Restrict to trusted management networks. |
| Monitoring | Probes and metrics | Restrict via deployment network |

Signatrust controls signing key access. Validate client key names. Script defaults confer no permissions. No project-level key isolation exists. Restrict storage and signing workspaces. Never serve the full root statically.

### 7.3 Auditing

Correlate failures, background work and records by project, Job, Build and repositoryUID. Failure logs include route, status, error code and duration. Confirm successful uploads via files, manifests or repository status because normal uploads lack individual logs. Omit tokens, file content and private keys from diagnostics.

Check `ebs_artifact_storage_collect_success` before available bytes and remaining inodes. Verify target indexes and manifests even with healthy probes.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare isolated storage, Gateway test identities, community and other projects, assigned Jobs and RPM samples with sources, binaries and subpackages. Use functional RPM tools and same-filesystem directories. Use isolated keys and a controlled signing backend.

Record requester, HTTP and business status, original and final digests, sequences and actual repository contents. Compare committed bytes and pointers before and after interruptions. Delete isolated data and verify unrelated resources remain readable. Record actual results separately.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="am-ac-001"></a>AM-AC-001 | [AM-ART-001](#am-art-001) | Upload valid RPM then bad digest, escaping relative path and oversized file | Only valid file readable with receipt matching original bytes |
| <a id="am-ac-002"></a>AM-AC-002 | [AM-ART-002](#am-art-002) | Interrupt after committing bytes. Restart and retry same key then change digest. | Original ID recovered without duplication. Changed digest rejected. |
| <a id="am-ac-003"></a>AM-AC-003 | [AM-ART-003](#am-art-003) | List and download before and after signing. Test final ETag and range. | Stable ID and matching metadata, 304 on match and correct final byte range |
| <a id="am-ac-004"></a>AM-AC-004 | [AM-LOG-001](#am-log-001) | Lose append response, replay, then change content at same sequence and skip a sequence | One copy only. Neither error advances progress. |
| <a id="am-ac-005"></a>AM-AC-005 | [AM-LOG-002](#am-log-002) | Read history, give conflicting resume header and parameter, append and finalize | Resume after header position and receive new data and completion without repeats |
| <a id="am-ac-006"></a>AM-AC-006 | [AM-LOG-003](#am-log-003) | Restart during finalization and repeat. Test missing indexed bytes. | One final artifact after recovery. Corruption prevents completion. |
| <a id="am-ac-007"></a>AM-AC-007 | [AM-SEAL-001](#am-seal-001) | Submit log-only, missing-log and log-plus-RPM manifests. Lose last response, query and repeat. | First succeeds, second rejected, third confirms same manifest without duplication |
| <a id="am-ac-008"></a>AM-AC-008 | [AM-SEAL-002](#am-seal-002) | Enable signing, finalize and compare repeated receipt, download and repository. Fail verification separately. | Original receipt digest retained. Signed bytes match repository. Verification failure prevents success. |
| <a id="am-ac-009"></a>AM-AC-009 | [AM-SEAL-003](#am-seal-003) | Sign with correct and wrong Runner then retry in PostRun | Only eligible identity during execution succeeds. Existing manifest unchanged. |
| <a id="am-ac-010"></a>AM-AC-010 | [AM-REPO-001](#am-repo-001) | Submit batch twice while running, again after completion and after retryable failure | 202 without increment during work, original Ready after completion and increased attempts only on failure retry |
| <a id="am-ac-011"></a>AM-AC-011 | [AM-REPO-002](#am-repo-002) | Supply source-only RPM, logs alone, wrong architecture and digest mismatch | Only source RPM qualifies. Others identify failed Jobs without publishing new repositories. |
| <a id="am-ac-012"></a>AM-AC-012 | [AM-REPO-003](#am-repo-003) | Base has two A subpackages and B. Rebuild A with one subpackage. Read both versions during and after generation. | New version contains remaining updated A and original B. Base unchanged and workspace inaccessible. |
| <a id="am-ac-013"></a>AM-AC-013 | [AM-REL-001](#am-rel-001) | Publish independent complete and source-excluded builds | Complete matches source. Filtered packages and metadata omit exclusion. Source remains readable. |
| <a id="am-ac-014"></a>AM-AC-014 | [AM-REL-002](#am-rel-002) | Read unpublished target, publish twice and restart after second switch before confirmation | ReleaseNotPublished initially. Recovery serves second release without duplicates. |
| <a id="am-ac-015"></a>AM-AC-015 | [AM-REL-003](#am-rel-003) | Browse and read published index. Test missing current and missing index under current. | Readable XML, 404 and 503 respectively |
| <a id="am-ac-016"></a>AM-AC-016 | [AM-REL-004](#am-rel-004) | Roll B back to A, publish C and retry B rollback. Test last withdrawal and expired predecessor. | C preserved. Last withdrawal clears current. Unavailable predecessor preserves endpoint. |
| <a id="am-ac-017"></a>AM-AC-017 | [AM-GC-001](#am-gc-001) | Delete one of two Jobs twice alongside an existing repository | Both return 204. Only target data disappears. |
| <a id="am-ac-018"></a>AM-AC-018 | [AM-GC-002](#am-gc-002) | Clean during materialization, drain, delete categories separately and attempt direct current deletion | No regeneration or cross-category deletion. Current must switch or withdraw first. |
| <a id="am-ac-019"></a>AM-AC-019 | [AM-GC-003](#am-gc-003) | Set retention to 2 and provide two recent releases, an older active release and both expired and unexpired history | Only excess expired noncurrent releases removed. Source repositories survive. |
| <a id="am-ac-020"></a>AM-AC-020 | [AM-OPS-001](#am-ops-001) | Check log progress with valid, expired and user tokens then revoke signing eligibility during cache lifetime | Only valid Runner sees progress. Cached identity cannot override live denial. |
| <a id="am-ac-021"></a>AM-AC-021 | [AM-OPS-002](#am-ops-002) | Restart during generation and inspect tasks, probes, storage metrics and broken release | Eligible work resumes. Stopped work stays stopped. Broken content fails even with healthy probes. |

## 9. References

- [Artifact Manager design](../design/artifact-manager.md)
- [Artifact Manager operations guide](../../../backend/artifact-manager/README.md)
- [Runner design](../design/runner.md)
- [RpmRepo Controller design](../design/controller-manager~rpmrepo-controller.md)
- [Job Controller design](../design/controller-manager~job-controller.md)
- [Controller Manager functional specification](controller-manager.md)
- [Gateway functional specification](ebs-gateway.md)
- [API Server functional specification](ebs-apiserver.md)
