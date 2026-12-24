# git-server Functional Specification

[Chinese](../../zh/specifications/git-server.md) | English

## 1. Overview

### 1.1 Purpose

Git Server maintains local bare mirrors of upstream repositories on the build network. Controllers request synchronization, check the last success, resolve refs and read files. Build containers clone or fetch from published mirrors.

A readable mirror may coexist with a pending or failed refresh. When freshness matters, verify the current cycle before resolving refs and recording the commit.

### 1.2 Scope

This specification covers integration, operation and acceptance of one instance, including repository identity, synchronization, reads, lifecycle and authentication. Multi-source builds use the same API per repository.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| `origin_url` | Upstream URL supplied by the caller |
| `key` | Normalized identifier for directory lookup, request coalescing and status queries |
| Bare mirror | Local Git objects and refs without a working tree |
| Sync cycle | Processing from acceptance until success, permanent failure or retry exhaustion. A delete can supersede it. |
| `sync_time` | UTC time of the latest successful sync confirmed by this process |
| `clone_path` | Escaped path beginning with `/git/`. Prepend a reachable service address. |
| Pinned commit | Commit ID saved after resolving a branch or tag for reproducible reads |

### 1.4 Responsibilities and boundaries

The Snapshot Controller orchestrates sync, parses multi-source manifests and pins commits. BuildInfo reads spec files as needed. Runner prepares URLs according to access mode. Build scripts fetch and export sources. Git Server handles only requested repositories. It neither discovers related repositories nor decides when to rebuild or delete mirrors.

## 2. Functional architecture

### 2.1 Functional areas

| Area | Inputs | Observable outcome |
| --- | --- | --- |
| Repository identity | Upstream URL and local origin | Canonical key or address or origin error |
| Mirror synchronization | Sync request, upstream refs and retry policy | Usable mirror, timestamp and path or error and retry details |
| Source access | Restricted command or Git client request | Refs, files, history or Git objects |
| Mirror lifecycle | Deletes, persisted data and temporary directories | Withdrawal, restored access or reclaimed space |
| Authentication and operations | Upstream credentials, probes and shutdown signals | Credential selection, readiness, metrics and error logs |

A typical build requests sync, polls status and pins a commit via `/command`. Controllers represent mirrors with logical `git-server:///git/…` addresses. For internal mirrors Runner converts these to HTTP(S) URLs reachable from containers.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [GS-REPO-001](#gs-repo-001) | Repository identity | Validate and normalize remote URLs | Supported |
| [GS-REPO-002](#gs-repo-002) | Repository identity | Find mirrors and verify origins | Supported |
| [GS-SYNC-001](#gs-sync-001) | Mirror synchronization | Accept and coalesce sync requests | Supported |
| [GS-SYNC-002](#gs-sync-002) | Mirror synchronization | Create and publish a mirror | Supported |
| [GS-SYNC-003](#gs-sync-003) | Mirror synchronization | Update and prune refs | Supported |
| [GS-SYNC-004](#gs-sync-004) | Mirror synchronization | Check sync status | Supported |
| [GS-SYNC-005](#gs-sync-005) | Mirror synchronization | Handle failures and bounded retries | Supported |
| [GS-READ-001](#gs-read-001) | Source access | Resolve refs and read content | Supported |
| [GS-READ-002](#gs-read-002) | Source access | Limit query duration and output | Supported |
| [GS-READ-003](#gs-read-003) | Source access | Clone and fetch over Smart HTTP | Supported |
| [GS-READ-004](#gs-read-004) | Source access | Control concurrent reads and waits | Supported |
| [GS-LIFE-001](#gs-life-001) | Mirror lifecycle | Delete local mirrors | Supported |
| [GS-LIFE-002](#gs-life-002) | Mirror lifecycle | Order sync and deletion | Supported |
| [GS-LIFE-003](#gs-life-003) | Mirror lifecycle | Scan and restore access on restart | Supported |
| [GS-LIFE-004](#gs-life-004) | Mirror lifecycle | Reclaim abandoned temporary directories | Supported |
| [GS-OPS-001](#gs-ops-001) | Authentication and operations | Select upstream credentials | Supported |
| [GS-OPS-002](#gs-ops-002) | Authentication and operations | Monitor health and background work | Supported |
| [GS-OPS-003](#gs-ops-003) | Authentication and operations | Shut down and hand over storage | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| Upstream Git service | Initial mirror clone and ref updates | New versions remain unconfirmed. Valid mirrors remain readable. |
| Git and `git-http-backend` | Validate and update mirrors, run queries and serve Smart HTTP | Missing Git or a non-executable HTTP backend prevents initialization |
| Persistent filesystem | Store mirrors, origins and temporary directories with atomic moves on one filesystem | Initialization, publication, deletion or cleanup can stall |
| Authentication configuration and SSH client | Read protected upstreams | Missing rules or tools prevent affected syncs |

## 3. Functional requirements

### 3.1 Repository identity

<a id="gs-repo-001"></a>

#### 3.1.1 Validate and normalize remote URLs

| Property | Specification |
| --- | --- |
| Feature ID | `GS-REPO-001` |
| Actors | Controllers and internal clients |
| Trigger | Sync, status, deletion or query request |
| Preconditions | Remote URL supplied |
| Inputs | Protocol, host, port and path |
| Outputs and postconditions | Canonical repository `key` |
| Error handling | Management requests return 400 for unsupported schemes, invalid paths or HTTP(S) user information |
| Acceptance criteria | [GS-AC-001](#gs-ac-001) |

**Business rules**

Accept HTTP, HTTPS, SSH, Git and `user@host:path`. Lowercase hosts, strip trailing dots and default ports, and retain other ports as `~port`. Preserve path case, collapse redundant separators and append `.git` if absent. Reject decoded dot segments, embedded separators and control characters.

<a id="gs-repo-002"></a>

#### 3.1.2 Find mirrors and verify origins

| Property | Specification |
| --- | --- |
| Feature ID | `GS-REPO-002` |
| Actors | Controllers and operators |
| Trigger | Sync the same repository under another URL |
| Preconditions | Local directory exists |
| Inputs | Canonical key, bare repository and `remote.origin.url` |
| Outputs and postconditions | Reuse the saved origin after verifying type and source |
| Error handling | Reject non-bare repositories or missing origins. Report OriginMismatch for inconsistent paths. |
| Acceptance criteria | [GS-AC-002](#gs-ac-002) |

**Business rules**

Protocol and SSH username do not affect identity. Equivalent URLs share a mirror. Fetch uses the stored origin. New requests cannot silently change protocol, account or credential rules.

### 3.2 Mirror synchronization

<a id="gs-sync-001"></a>

#### 3.2.1 Accept and coalesce sync requests

| Property | Specification |
| --- | --- |
| Feature ID | `GS-SYNC-001` |
| Actors | Snapshot Controller |
| Trigger | Call sync |
| Preconditions | Management service ready and URL valid |
| Inputs | `origin_url` and processing state |
| Outputs and postconditions | 202 with key and asynchronous processing per repository |
| Error handling | 503 if unready or queue closed. Acceptance does not mean completion. |
| Acceptance criteria | [GS-AC-003](#gs-ac-003) |

**Business rules**

Equivalent requests while queued, executing or backing off share the cycle without resetting delays. A subsequent request starts a fresh cycle after completion. Different repositories can progress concurrently.

<a id="gs-sync-002"></a>

#### 3.2.2 Create and publish a mirror

| Property | Specification |
| --- | --- |
| Feature ID | `GS-SYNC-002` |
| Actors | Snapshot Controller and build clients |
| Trigger | Process a repository without a mirror |
| Preconditions | Reachable upstream, credentials and disk space |
| Inputs | Key, remote and temporary directory |
| Outputs and postconditions | Publish a verified mirror and record success time |
| Error handling | Clone, validation or publication failure never exposes partial content |
| Acceptance criteria | [GS-AC-004](#gs-ac-004) |

**Business rules**

Under `.tmp` in the data directory run `git clone --mirror`. Verify bare status and origin before atomically moving without replacement. If the destination exists, verify it before updating.

<a id="gs-sync-003"></a>

#### 3.2.3 Update and prune refs

| Property | Specification |
| --- | --- |
| Feature ID | `GS-SYNC-003` |
| Actors | Snapshot Controller |
| Trigger | Resync a mirror |
| Preconditions | Local repository and origin verified |
| Inputs | All local and upstream refs |
| Outputs and postconditions | Fetch from the original remote and refresh `sync_time` on success |
| Error handling | Record update failure without changing the last success time. Callers assess freshness. |
| Acceptance criteria | [GS-AC-005](#gs-ac-005) |

**Business rules**

Use `git fetch --prune origin +refs/*:refs/*` to refresh branches, tags and other refs and prune deleted refs. Exclude readers during updates. Commits whose refs disappear have no permanent retention guarantee.

<a id="gs-sync-004"></a>

#### 3.2.4 Check sync status

| Property | Specification |
| --- | --- |
| Feature ID | `GS-SYNC-004` |
| Actors | Snapshot Controller and operators |
| Trigger | Poll status |
| Preconditions | Repository identifiable |
| Inputs | `origin_url` |
| Outputs and postconditions | 200 with current record and applicable timestamp, clone path, error and retries |
| Error handling | 404 RepositoryNotFound for unknown mirrors or unavailable mirrors targeted for deletion |
| Acceptance criteria | [GS-AC-006](#gs-ac-006) |

**Business rules**

Only the key may exist before first success. `clone_path` and `sync_time` appear together. During refresh the previous success can remain visible. Compare the prior timestamp, current error and target ref before relying on a 200.

<a id="gs-sync-005"></a>

#### 3.2.5 Handle failures and bounded retries

| Property | Specification |
| --- | --- |
| Feature ID | `GS-SYNC-005` |
| Actors | Controllers and operators |
| Trigger | Background sync fails |
| Preconditions | Operation still current |
| Inputs | Error type, retry count and backoff |
| Outputs and postconditions | Delay retryable failures and clear errors and counters on success |
| Error handling | Local authentication setup or validation failure ends the cycle. Exhaustion preserves the error. |
| Acceptance criteria | [GS-AC-007](#gs-ac-007) |

**Business rules**

Git timeouts and ordinary remote failures allow exponential backoff. `retryable` classifies the error and can remain true after exhaustion. Request a new cycle after repair.

### 3.3 Source access

<a id="gs-read-001"></a>

#### 3.3.1 Resolve refs and read content

| Property | Specification |
| --- | --- |
| Feature ID | `GS-READ-001` |
| Actors | Snapshot and BuildInfo controllers |
| Trigger | Internal Git query |
| Preconditions | Valid local bare mirror |
| Inputs | Remote `repo` and command array `command` |
| Outputs and postconditions | stdout, stderr, exit code and truncation flags |
| Error handling | 400 for disallowed commands or malformed arguments, 404 for unavailable repositories and 422 for nonzero Git exit |
| Acceptance criteria | [GS-AC-008](#gs-ac-008) |

**Business rules**

Supported commands are `git-rev-parse`, `git-show`, `git-log` and `git-ls-tree`. Resolve refs, list trees, read pinned text or inspect history locally. Queries never trigger sync. A failure cannot establish that a file is empty.

<a id="gs-read-002"></a>

#### 3.3.2 Limit query duration and output

| Property | Specification |
| --- | --- |
| Feature ID | `GS-READ-002` |
| Actors | Internal clients and operators |
| Trigger | Run a restricted query |
| Preconditions | Command validated |
| Inputs | Timeout and combined output cap |
| Outputs and postconditions | Return complete text or terminate and report truncation |
| Error handling | 413 for excess output and 504 for timeout, both with `exit_code` set to -1 |
| Acceptance criteria | [GS-AC-009](#gs-ac-009) |

**Business rules**

stdout and stderr share a byte budget with separate truncation flags. Invalid UTF-8 becomes replacement characters. Retrieve binary objects via Git.

<a id="gs-read-003"></a>

#### 3.3.3 Clone and fetch over Smart HTTP

| Property | Specification |
| --- | --- |
| Feature ID | `GS-READ-003` |
| Actors | Build scripts and Git clients |
| Trigger | Discover refs or request objects |
| Preconditions | Service ready and published or restored mirror available |
| Inputs | Endpoint, `clone_path` and Git request |
| Outputs and postconditions | Serve clone and fetch through `git-upload-pack` |
| Error handling | 404 for unavailable mirrors, 403 for push, direct browsing or unsupported services |
| Acceptance criteria | [GS-AC-010](#gs-ac-010) |

**Business rules**

Append the escaped path to the service URL. The HTTP backend receives read access to this repository without the upstream authentication environment. Updates or deletion may occur between HTTP requests.

<a id="gs-read-004"></a>

#### 3.3.4 Control concurrent reads and waits

| Property | Specification |
| --- | --- |
| Feature ID | `GS-READ-004` |
| Actors | Build clients and operators |
| Trigger | Concurrent reads or overlapping sync and deletion |
| Preconditions | Service ready |
| Inputs | Repository, slots, request context and deadline |
| Outputs and postconditions | Readers can share one mirror while excluding updates and deletes per read |
| Error handling | At capacity Smart HTTP returns 503 CloneBusy with `Retry-After: 5` for delayed retry |
| Acceptance criteria | [GS-AC-011](#gs-ac-011) |

**Business rules**

Each lock covers one command or HTTP request. Smart HTTP concurrency is independent of repository worker count. Cancelling a clone waiting for a read lock frees its slot.

### 3.4 Mirror lifecycle

<a id="gs-life-001"></a>

#### 3.4.1 Delete local mirrors

| Property | Specification |
| --- | --- |
| Feature ID | `GS-LIFE-001` |
| Actors | Internal management components and operators |
| Trigger | Request deletion |
| Preconditions | Builds confirmed independent of this mirror |
| Inputs | `origin_url` and status record |
| Outputs and postconditions | 202 for known repositories. Background removal hides the directory and clears success time. |
| Error handling | 409 protects an unrecognized object occupying a path without a status record |
| Acceptance criteria | [GS-AC-012](#gs-ac-012) |

**Business rules**

Return 204 if record and directory are absent. Existing records allow requeueing. Moving into quarantine ends read access. Keep diagnostics on cleanup failure. Upstream remains untouched.

<a id="gs-life-002"></a>

#### 3.4.2 Order sync and deletion

| Property | Specification |
| --- | --- |
| Feature ID | `GS-LIFE-002` |
| Actors | Internal management components |
| Trigger | Opposite request during an operation |
| Preconditions | Both requests share a key |
| Inputs | Current action, new intent and revision |
| Outputs and postconditions | Serialize work per repository and converge on latest intent |
| Error handling | Stale errors and retries cannot override newer requests. Handle latest failures independently. |
| Acceptance criteria | [GS-AC-013](#gs-ac-013) |

**Business rules**

Changing intent increments revision and resets retries. In-flight work may finish and reflect actual directory changes before the new action runs. Acceptance does not imply cancellation.

<a id="gs-life-003"></a>

#### 3.4.3 Scan and restore access on restart

| Property | Specification |
| --- | --- |
| Feature ID | `GS-LIFE-003` |
| Actors | Operators and build clients |
| Trigger | Startup directory scan |
| Preconditions | Accessible persistent data and Git tools |
| Inputs | Bare directories, saved origins and keys |
| Outputs and postconditions | Verified mirrors remain readable at existing paths |
| Error handling | Scan failure blocks startup. Skip individual invalid or mismatched repositories. |
| Acceptance criteria | [GS-AC-014](#gs-ac-014) |

**Business rules**

Restore valid mirrors and origins only. Queue, errors, retry counts and success times are volatile. A key-only record after restart may still allow cloning by known path. Sync again for a fresh timestamp and path.

<a id="gs-life-004"></a>

#### 3.4.4 Reclaim abandoned temporary directories

| Property | Specification |
| --- | --- |
| Feature ID | `GS-LIFE-004` |
| Actors | Operators |
| Trigger | Operation ends or periodic sweep runs |
| Preconditions | Temporary directories under `.tmp` in the data directory |
| Inputs | Names and active operation registry |
| Outputs and postconditions | Remove unused clone, deletion and authentication directories |
| Error handling | Log cleanup failures for later scans |
| Acceptance criteria | [GS-AC-015](#gs-ac-015) |

**Business rules**

Only recognized inactive temporary names qualify. Verify logical deletion and disk reclamation separately. Periodic cleanup never expires mirrors by age.

### 3.5 Authentication and operations

<a id="gs-ops-001"></a>

#### 3.5.1 Select upstream credentials

| Property | Specification |
| --- | --- |
| Feature ID | `GS-OPS-001` |
| Actors | Operators |
| Trigger | Load rules at startup and select during clone or update |
| Preconditions | Readable valid rules or anonymous access |
| Inputs | Protocol, host, normalized path and TOML rules |
| Outputs and postconditions | Supply credentials from the longest prefix matching whole path segments |
| Error handling | Conflicting or incomplete rules prevent startup. Unmatched SSH fails sync. |
| Acceptance criteria | [GS-AC-016](#gs-ac-016) |

**Business rules**

Ignore ports. Unmatched HTTP(S) uses anonymous access. Plain HTTP credentials are disabled by default. SSH requires a private key and known_hosts. URL usernames precede rule usernames. Restart to reload credentials.

<a id="gs-ops-002"></a>

#### 3.5.2 Monitor health and background work

| Property | Specification |
| --- | --- |
| Feature ID | `GS-OPS-002` |
| Actors | Operators and monitoring |
| Trigger | Probe, scrape or background failure |
| Preconditions | Management HTTP reachable |
| Inputs | Manager readiness, queue, workers and counters |
| Outputs and postconditions | Health, readiness, metrics and diagnostics by operation and error class |
| Error handling | 503 NotReady while unready. Diagnose individual outages via status and logs. |
| Acceptance criteria | [GS-AC-017](#gs-ac-017) |

**Business rules**

Health reflects HTTP responsiveness only. The repository manager controls readiness. Track sync and delete successes, failures, durations and retries separately. Successful requests have no individual access logs.

<a id="gs-ops-003"></a>

#### 3.5.3 Shut down and hand over storage

| Property | Specification |
| --- | --- |
| Feature ID | `GS-OPS-003` |
| Actors | Operators |
| Trigger | SIGINT or SIGTERM |
| Preconditions | Service running |
| Inputs | Signal, requests and queue state |
| Outputs and postconditions | Cancel context, clear readiness, close queue and wait for workers |
| Error handling | Force connections closed if graceful shutdown fails. Recheck unconfirmed work after restart. |
| Acceptance criteria | [GS-AC-018](#gs-ac-018) |

**Business rules**

The HTTP deadline covers stopping admission and draining connections only. Pending requests do not persist. Wait for process exit before reusing its data directory.

## 4. Interface specification

### 4.1 External interfaces

Build clients use standard Git Smart HTTP. Here `P` represents the complete `clone_path` returned by status, for example `/git/example.org/team/pkg.git`.

| Method and path | Purpose | Constraints |
| --- | --- | --- |
| `GET P/info/refs?service=git-upload-pack` | Discover refs and protocol capabilities | Discovery for `git-upload-pack` only |
| `POST P/git-upload-pack` | Negotiate and transfer objects | Require `application/x-git-upload-pack-request` without query parameters |

Pass the combined URL to Git directly. The service excludes `git-receive-pack`, static bare repository files and Git LFS.

### 4.2 Internal interfaces

Management and clone endpoints share a listener. Management requests use `Content-Type: application/json` and accept one JSON object without unknown fields.

| Method and path | Request | Success response |
| --- | --- | --- |
| `POST /api/v1/repo/sync` | `origin_url` | 202 with current record |
| `POST /api/v1/repo/status` | `origin_url` | 200 with available status |
| `POST /api/v1/repo/delete` | `origin_url` | 202 with key or 204 if record and directory absent |
| `POST /command` | `repo` and string array `command` | 200 with output, exit code and truncation flags |
| `GET /healthz` | None | 200 if HTTP handler responds |
| `GET /readyz` | None | 200 if manager ready, otherwise 503 |
| `GET /metrics` | None | 200 with Prometheus text metrics |

### 4.3 Interface constraints

Sync, status and deletion share this address format.

```json
{"origin_url":"https://example.org/team/pkg.git"}
```

Example status after successful sync.

```json
{
  "key": "example.org/team/pkg.git",
  "clone_path": "/git/example.org/team/pkg.git",
  "sync_time": "2026-09-09T02:30:00Z"
}
```

| Field | Client behavior |
| --- | --- |
| `key` | Correlate mirrors without using the key as a URL |
| `clone_path` | Use the supplied escaped path without reconstructing or escaping again |
| `sync_time` | Compare to previous observation for freshness. This is not an operation ID. |
| `retry_count` | Scheduled automatic retries, omitted at zero |
| `error` | Latest background error with `code`, `message` and `retryable`. May coexist with a previous success. |

Queries use the remote URL as `repo` and an argument array. This example resolves the main branch to a commit.

```json
{"repo":"https://example.org/team/pkg.git","command":["git-rev-parse","refs/heads/main^{commit}"]}
```

Command results contain `stdout`, `stderr`, `exit_code`, `stdout_truncated` and `stderr_truncated`. Validation, routing and startup errors use `code` and `message`. Select the response schema by HTTP status before interpreting output.

## 5. Capabilities and limits

### 5.1 Supported features

| Scope | Capabilities and limits |
| --- | --- |
| Upstreams | `http://`, `https://`, `ssh://`, `git://` and SSH shorthand. No local paths. |
| Sync policy | On demand with bounded retries. No scheduled full refresh or persistent queue. |
| Build reads | Four restricted Git commands and Smart HTTP clone/fetch. No push, LFS or recursive submodule sync. |
| Multiple sources | Submit and confirm each repository separately. No manifest endpoint or cross-repository atomic snapshot. |
| Storage | Exclusive single-instance directory. No replica coordination, sharding, disk quotas or Snapshot-based commit retention. |

### 5.2 Capacity and limits

| Parameter or limit | Default | Scope |
| --- | --- | --- |
| `--listen-address`, `--data-dir` | `:8080`, `/var/lib/ebs-git` | Shared management and read listener, writable data directory required |
| `--workers` | 20 | Sync and delete workers. Writes serialize per repository. |
| `--clone-workers` | 100 | Concurrent Smart HTTP requests |
| `--operation-timeout` | 10 minutes | Deadline per Git operation, command or Smart HTTP request |
| `--max-retries` | 5 | Retry cap after initial attempt. Zero disables retries. |
| `--retry-base-delay`, `--retry-max-delay` | 1 second, 1 minute | Initial and maximum backoff |
| `--temp-cleanup-interval` | 10 minutes | Orphan scan interval |
| `--max-request-body-bytes` | 65536 bytes | Management JSON body cap |
| `--max-command-output-bytes` | 16 MiB | Combined stdout and stderr per query |
| Command array | 128 entries maximum, 8192 bytes each | Includes command name. No NUL bytes. |
| Smart HTTP request body | 10 MiB | Applies per incoming request, independent of repository or returned pack size |
| `--shutdown-timeout` | 30 seconds | Graceful HTTP shutdown |

### 5.3 Compatibility requirements

Place the data directory and `.tmp` on one filesystem supporting Linux atomic rename without replacement. Check Git versions, bare formats, credentials and volume mounts before upgrade or rollback. Avoid concurrent writers.

Preserve `/git/` paths and escaping across endpoint changes. Verify pinned commits from the build network after migration. Report unavailable commits without falling back to branch tips.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Observable outcome | Response |
| --- | --- | --- |
| Invalid method, JSON or fields | 405 or 400 on management endpoints | Correct method, content type and fields |
| Oversized body | 413 RequestTooLarge | Reduce request size according to the JSON or Git protocol limit |
| Repository absent or unavailable | 404 RepositoryNotFound | Check URL, initial sync and deletion |
| Delete encounters an unregistered directory | 409 RepositoryConflict | Verify ownership, bare format and origin before any replacement |
| Local authentication setup fails | AuthNotConfigured background error | Check protocol, host, prefix and credentials. Restart after updates. |
| Git failure or timeout | GitOperationFailed or OperationTimeout | Check retries and connectivity and request another cycle as needed |
| Repository or storage validation fails | InvalidRepository, OriginMismatch or LocalStorageError | Check directory, mounts, permissions and free space |
| Command fails, exceeds output or times out | 422, 413 or 504 | Inspect exit, output and truncation. Discard incomplete results. |
| Clone busy or backend failure | 503 CloneBusy, 502 CloneFailed or 504 CloneTimeout | Follow retry guidance and repeat interrupted Git operations |
| Manager shutting down | 503 NotReady or QueueClosed | Recheck and resubmit outstanding work after recovery |

### 6.2 Recovery behavior

Startup scans published directories and verifies bare repositories and origins. Valid mirrors remain readable. Controllers resubmit unconfirmed syncs or deletes. In-memory success times cannot be inferred from modification times.

After sync failure verify the last success and current refs separately. A 404 after deletion confirms invisibility only. Check `.tmp`, cleanup logs and disk usage for reclamation.

There is no consistent online backup. Stop writes and the service before backing up complete mirrors and origins. Manage credentials separately. After restoration sync again and verify pinned commits, ref resolution and clone paths.

## 7. Security and permissions

### 7.1 Authentication

`--auth-config` selects a TOML file at startup. No credentials load by default. Rules match protocol, host and path prefix. Nondefault ports distinguish mirrors but share credential selection. Use distinct hostnames for isolation.

HTTPS requires username and password with optional trusted CA. Default is `--allow-insecure-http-auth=false`. SSH requires a private key and known_hosts without account defaults or interactive prompts. Credentials only connect to upstream and stay out of origin.

### 7.2 Permission matrix

Management and clone routes lack built-in caller authorization. Enforce the following access model through network controls or a reverse proxy.

| Callers | Intended operations | Deployment requirement |
| --- | --- | --- |
| Internal controllers | Sync, inspect status and run restricted queries | Restrict management to trusted control plane |
| Mirror administrators | Delete local mirrors | Restrict deletion separately and check dependencies first |
| Build network Git clients | Read mirrors and fetch objects | Restrict `/git/` by repository visibility and use HTTPS across networks |
| Operations and monitoring | Read probes, metrics and logs | Limit diagnostic access |
| Git Server process | Contact upstreams and write managed repositories and temporary files | Mount credentials read-only and restrict outbound destinations and storage permissions |

Upstream credentials do not govern local reads. No upstream host allowlist exists. Command checks cover names, argument counts, lengths and NUL bytes. Keep management and queries on trusted networks and never expose the entire listener externally.

### 7.3 Auditing

klog writes errors to stderr by default. Correlate failures by key, operation, revision, retries and error code. Command startup failures and timeouts include name and duration. Successful requests are not individually logged. Exclude credential files, tokens and full output from diagnostics.

Inspect queue and available mirror counts via `git_server_queue_depth`, `git_server_active_workers` and `git_server_repositories`. Monitor sync and deletion with `git_server_operations_total`, `git_server_retries_total`, `git_server_operation_duration_seconds_sum` and `git_server_operation_duration_seconds_count`. Separate clone, fetch and command latency metrics are unavailable.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare isolated storage, a controlled upstream with branches, tags, known commits and a spec file, Git clients, logs and metrics. Use isolated credentials and disposable mirrors for destructive and fault tests.

Record status codes, keys, timestamps, errors and retries. Compare actual commits and contents. Check disk and memory separately after restart. Record execution results separately.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="gs-ac-001"></a>GS-AC-001 | [GS-REPO-001](#gs-repo-001) | Submit `https://EXAMPLE.org:443/team/pkg`, `git@example.org:team/pkg.git` and `https://example.org:8443/team/pkg` | First two yield `example.org/team/pkg.git` and third yields `example.org~8443/team/pkg.git` |
| <a id="gs-ac-002"></a>GS-AC-002 | [GS-REPO-002](#gs-repo-002) | Sync over HTTPS then equivalent SSH and check origin and mirror count | One mirror still fetching over HTTPS |
| <a id="gs-ac-003"></a>GS-AC-003 | [GS-SYNC-001](#gs-sync-001) | Delay upstream, repeat one sync, submit another repository and repeat the first after completion | One sync per cycle, independent progress with spare workers and a fresh cycle after completion |
| <a id="gs-ac-004"></a>GS-AC-004 | [GS-SYNC-002](#gs-sync-002) | Disconnect during initial clone, check visibility, then restore and sync | No partial download. Success supplies time and usable path. |
| <a id="gs-ac-005"></a>GS-AC-005 | [GS-SYNC-003](#gs-sync-003) | Advance a branch, add a tag, delete a branch, sync and simulate outage | New refs resolve, deleted branch disappears and later failure leaves success time unchanged |
| <a id="gs-ac-006"></a>GS-AC-006 | [GS-SYNC-004](#gs-sync-004) | Query unknown, initializing, successful and failed-refresh mirrors | 404, record without timestamp, timestamp with path, then old success with current error |
| <a id="gs-ac-007"></a>GS-AC-007 | [GS-SYNC-005](#gs-sync-005) | Limit retries to two during outage, restore and resubmit. Test missing SSH rule separately. | At most two extra attempts. Fresh success clears errors. Missing SSH rule prevents automatic retry. |
| <a id="gs-ac-008"></a>GS-AC-008 | [GS-READ-001](#gs-read-001) | Resolve branch, list tree and read spec by commit. Try missing path and unsupported command. | Same commit throughout, nonzero exit for missing path and rejection before execution for unsupported command |
| <a id="gs-ac-009"></a>GS-AC-009 | [GS-READ-002](#gs-read-002) | Lower output cap and read a large file, then force timeout | Truncated limited output and 504 respectively. Neither counts as complete. |
| <a id="gs-ac-010"></a>GS-AC-010 | [GS-READ-003](#gs-read-003) | Clone via returned path, sync and fetch new commits, attempt push and direct config access | Expected commits retrieved. Both prohibited requests denied. |
| <a id="gs-ac-011"></a>GS-AC-011 | [GS-READ-004](#gs-read-004) | Set concurrency to one. Block a clone behind fetch, submit another and cancel the first. | Second throttled. Cancellation frees the slot and subsequent reads succeed after update. |
| <a id="gs-ac-012"></a>GS-AC-012 | [GS-LIFE-001](#gs-life-001) | Delete a synced mirror and clone after 404. Delete an unknown absent repository. | Clone fails, upstream unaffected and absent repository returns 204 |
| <a id="gs-ac-013"></a>GS-AC-013 | [GS-LIFE-002](#gs-life-002) | Delete during initial sync and sync during deletion under otherwise valid conditions | First ends unreadable, second readable. Stale failures never retry superseded actions. |
| <a id="gs-ac-014"></a>GS-AC-014 | [GS-LIFE-003](#gs-life-003) | Save path, restart offline, check status and clone by old path. Restore upstream and sync. | Old time gone, valid mirror readable. Resync returns new time and path. |
| <a id="gs-ac-015"></a>GS-AC-015 | [GS-LIFE-004](#gs-life-004) | Scan recognized orphan, unknown and active temporary directories | Only managed orphans removed. Active work and mirrors remain. |
| <a id="gs-ac-016"></a>GS-AC-016 | [GS-OPS-001](#gs-ops-001) | Configure host default and team rule. Access team, team2 and unmatched SSH. | Only team matches the special rule. SSH reports AuthNotConfigured. |
| <a id="gs-ac-017"></a>GS-AC-017 | [GS-OPS-002](#gs-ops-002) | Trigger remote failure and retries. Inspect probes, metrics and logs. | Readiness can persist. Failures and retries increase. Key and error code identify failure without secrets. |
| <a id="gs-ac-018"></a>GS-AC-018 | [GS-OPS-003](#gs-ops-003) | Stop with one active and one queued sync. Restart after exit and inspect status. | Resubmitting unconfirmed operations restores progress without assuming queue replay |

## 9. References

- [Git Server design](../design/git-server.md)
- [Git Server operations guide](../../../backend/git-server/README.md)
- [Snapshot Controller design](../design/controller-manager~snapshot-controller.md)
- [BuildInfo Controller design](../design/controller-manager~buildinfo-controller.md)
- [Controller Manager functional specification](controller-manager.md)
- [Runner functional specification](runner.md)
