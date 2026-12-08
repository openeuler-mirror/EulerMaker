# Git Server Design

[中文](../../zh/design/git-server.md) | English

## 1. Purpose, goals, and non-goals

For responsibilities and source-retention boundaries in builds with multiple sources, see [multiple-source reads and retention boundaries](#12-multiple-source-reads-and-retention-boundaries). This service does not interpret package manifests or packaging rules.

Git Server is EulerMaker's internal source-repository mirror service. It synchronizes remote Git repositories into local bare repositories and provides synchronization status, limited Git content queries, and read-only cloning.

```text
Controller / internal client
          |
          | HTTP API
          v
      Git Server --------> Remote Git repository
          |
          +-------------> Local bare repository
          |
          +-------------> Read-only Smart HTTP (/git/)
```

Initial constraints:

- Deploy a single instance with a local persistent directory.
- Do not provide repository writes or `git push`.
- Do not implement repository sharding, replica synchronization, or distributed locks.
- Callers update business objects based on synchronization results.

## 2. Functional scope

1. Accept repository URLs and enqueue synchronization.
2. Create a bare repository on the first synchronization.
3. Fetch remote refs on subsequent synchronizations.
4. Query the most recent successful synchronization time.
5. Delete local repositories asynchronously.
6. Execute the limited read-only Git queries needed by builds.
7. Provide read-only clone/fetch through Smart HTTP.

Bare repositories and their origins persist in the data directory. The last successful synchronization time, SyncTime, queue intents, errors, and retry state exist only in memory and require a new synchronization after restart. Git LFS, recursive submodule synchronization, Snapshot commit retention, disk quotas, and automatic GC are unsupported.

## Core flow and responsibility boundaries

After a caller submits a synchronization intent, the service coalesces requests by normalized key. Workers serialize clone/fetch and deletion for each repository. The initial clone completes in a temporary directory and is published atomically. Callers query the result, pin commits, and update business state. Read-only queries and Smart HTTP acquire the same repository's read lock to exclude concurrent synchronization or deletion.

| Participant | Responsibility |
|-------------|----------------|
| Git Server | URL normalization, mirror synchronization, limited read-only queries, read-only cloning, in-process retries, and local-directory cleanup |
| Snapshot Controller | Request synchronization, confirm the current synchronization baseline, and resolve and persist commits for primary packages and associated sources |
| BuildInfo Controller | Query build content at pinned commits; parse specs and dependencies |
| Runner / build scripts | Resolve logical clone addresses, fetch sources at pinned commits, and build; use origin_url in external mode according to the Runner contract |
| Operations and deployment | Maintain one active instance, data volumes, remote credentials, network access boundaries, and backup/recovery |

Git Server does not interpret multiple-source manifests, select incremental build sets, or write back Project, Snapshot, BuildInfo, or Job objects. Mirror availability does not confirm the inputs for a particular build. The [data models](data-models.md) and corresponding controllers define resource fields and business state.

## Key design decisions

| Decision | Choice and rationale | Cost or limitation |
|----------|----------------------|--------------------|
| Readable normalized repository keys | URLs with the same host/path share a mirror across protocols; operators can recognize paths | Credentials do not provide tenant isolation; later requests do not replace an existing origin |
| Single instance with serialized writes per repository | Workers share stable state pointers and operationLock; locks order reads and writes | No distributed lock; multiple processes must not write concurrently to a shared directory |
| Latest intent and revision | Coalesce unfinished duplicate sync requests; old results cannot overwrite newer intents | Intents and backoff do not persist; callers must resubmit after restart |
| Temporary clone followed by atomic publication | Prepare within dataDir's filesystem and publish with RENAME_NOREPLACE | Linux filesystem primitives are required; no copy fallback for EXDEV |
| Isolate before cleaning up deleted repositories | Remove the visible path before cleaning the isolated directory, preventing service from a partially deleted repository | Logical deletion does not mean all temporary disk space has been released |
| Callers maintain pinned commits | The mirror service supplies synchronization and Git-query facts | No Snapshot commit pinning, long-term retention, or immutable source archives |
| Separate remote authentication from API trust | Secrets authenticate access to upstream Git; management APIs rely on internal network isolation | No caller identity authorization or remote-host allowlist |

## State and data ownership

| Data | Source of truth and lifecycle | Usage boundary |
|------|-------------------------------|----------------|
| Bare repository objects, refs, origin | Persist in the local data directory; maintained by synchronization | Existence does not satisfy a caller's current synchronization baseline; pinned commits are not retained forever |
| Repository key | Shared URL conversion rules | Used by sync/status/delete/command; request protocols do not create duplicate mirrors |
| SyncTime | UTC completion time of the last successful operation in this process | Empty after restart; a failed fetch preserves the previous successful time; not a checkpoint across restarts |
| DesiredAction, revision, errors, backoff | Current process memory | Protect latest intent and automatic retries; not a persistent task queue |
| operationLock | Stable state object for each key | Coordinates reads/writes within this process; does not replace safe filesystem operations or cross-process locking |
| clone/delete/auth temporary directories | Random single-component names generated by the service | Used only for the current operation or pending cleanup; unknown directories must not be reused |
| Snapshot commit / source plan | Snapshot Controller and API Server | Git Server does not rewrite or reselect build commits |
| Config/services and authentication Secret | Operators maintain endpoints and remote credentials separately | Address configuration contains no secrets; changing an endpoint does not migrate mirror data |

## Consistency and recovery boundaries

- **Acceptance differs from completion**: accepting sync/delete does not confirm background completion. Callers follow the responses in Section 4 and recovery contract in Section 5.
- **Isolate old results**: internal revisions identify the latest intent when switching between sync and delete. Success, failure, and retries for old operations cannot overwrite newer requests.
- **Separate publication from cleanup**: atomic moves establish visibility or logical deletion. Later cleanup failures must still be logged and retried without restoring invalidated synchronization times.
- **Reads protect only the current request**: command and each Smart HTTP request hold read locks. Synchronization or deletion may occur between the multiple HTTP requests of one clone/fetch; clients must still handle retries.
- **Reconfirm after restart**: scanning restores valid bare repositories and origins, but not SyncTime, queued intents, or errors. Callers resubmit sync; status exposes sync_time/clone_path again only after a successful fetch.

## Operations, upgrades, and rollback

Startup parses arguments, opens dataDir safely, loads authentication, and scans repositories before starting workers and HTTP serving. Sections 8 and 9 describe deployment and parameters; see the [Git Server README](../../../backend/git-server/README.md) for entry points and build instructions.

- **Health and diagnostics**: /healthz only confirms that the HTTP handler responds. /readyz reads the Manager ready flag; it does not continuously verify disk writability, individual worker liveness, or upstream reachability. Diagnose failures using stable error codes, queue/worker metrics, and safe logs. HTTP 200 alone does not prove synchronization success.
- **Shutdown**: cancel the root context, revoke readiness, close the queue, and wait for workers. HTTP Shutdown has an independent deadline. `--shutdown-timeout` limits HTTP waiting and does not guarantee completion of all disk cleanup. Callers resubmit unconfirmed intents after restart.
- **Upgrades and rollback**: stop the old instance before starting the new one, preserving exclusive dataDir access. Before rollback, check Git versions, bare-repository format, command constraints, configuration, and Linux syscall support. Do not delete mirrors to restore an older version.
- **Backup and recovery**: there is no online consistent-backup barrier. Stop writes and the process before backing up complete bare-repository data and origins; protect credentials separately as Secrets. After restoration, rescan, submit sync, and verify that pinned build commits remain fetchable. Temporary authentication directories are not reusable credential backups.
- **Capacity**: persistent mirrors and .tmp share a filesystem. Reserve space for concurrent clones, deletion remnants, and Git operations. There are no disk quotas, automatic GC, or Snapshot-lifecycle retention. Measure capacity and recovery time in the target environment.
- **Credential rotation**: authentication TOML is loaded only at startup; restart after replacement. Maintain endpoints in Config/services. Endpoint changes must preserve repository paths and access to pinned commits.

## Current implementation and limitations

URL normalization, safe directory operations, queued sync/delete, restricted queries, Smart HTTP, and safe failure logging are implemented. Protocol examples describe responsibilities and interfaces; the test checklist does not prove that all scenarios have passed.

| Area | Current boundary |
|------|------------------|
| Ready flag | NewManager sets ready after scanning; cancellation of Run clears it. This is neither continuous disk probing nor confirmation of individual worker liveness |
| Metrics | Queue depth, active workers, available repositories, sync/delete results, retries, and duration sums/counts exist; separate clone/fetch/command latency metrics do not |
| Restart and retention | In-memory intents, errors, and SyncTime are not recovered; no persistent task replay or pinned-commit retention guarantee |
| Access boundary | Management APIs have no identity authorization; remote hosts have no allowlist. Remote authentication rules do not authorize API callers |
| Extensions | No push, sharding, replica coordination, Git LFS, recursive submodules, disk quotas, or automatic GC |

## Detailed contracts and acceptance

The following sections retain the original numbering, requests/responses, state, and filesystem protocols. The overview does not replace interface error handling, concurrency rules, or credential boundaries.

## 3. Repository storage paths

Local paths remain readable so operators can identify repositories directly on the data volume:

```text
${dataDir}/{host}/{repositoryPath}
```

These two addresses:

```text
https://gitee.com/src-openeuler/gcc.git
git@gitee.com:src-openeuler/gcc.git
```

map to the same key and directory:

```text
gitee.com/src-openeuler/gcc.git
${dataDir}/gitee.com/src-openeuler/gcc.git
```

The protocol, default HTTP(S)/SSH ports, and SSH username are not part of the repository key.

### 3.1 Supported URL forms

The initial version supports:

```text
https://host[:port]/owner/repo[.git]
http://host[:port]/owner/repo[.git]
ssh://user@host[:port]/owner/repo[.git]
user@host:owner/repo[.git]
git://host[:port]/owner/repo[.git]
```

The final form, `user@host:path`, is parsed as an SCP-style SSH address. Reject `file://`, local absolute paths, relative paths, and all other protocols.

### 3.2 Conversion algorithm

The service must convert URLs in the following order. All sync, status, delete, and command requests share this implementation:

1. Trim leading/trailing whitespace; reject embedded whitespace, NUL, or control characters.
2. Recognize a standard URL or SCP-style SSH address and extract scheme, userinfo, host, port, and path. Reject parsing failures immediately.
3. Validate scheme and userinfo according to the preceding section. Query and fragment must be empty; never silently remove them.
4. Lowercase the host and remove a trailing DNS root dot. The host must not be empty.
5. Remove the protocol's default port: HTTP 80, HTTPS 443, SSH 22, or Git 9418. Preserve nondefault ports as the directory component `{host}~{port}`.
6. Remove leading/trailing `/` from the path and collapse consecutive `/` into one separator. At least a repository name must remain.
7. Percent-decode each path component exactly once. Reject decoding failures, decoded `.`/`..`, or components containing `/`, `\`, NUL, or control characters. Thus `%2F`, `%5C`, and `%2E%2E` cannot bypass validation.
8. Encode each decoded UTF-8 component as a filename: preserve `A-Z`, `a-z`, `0-9`, `.`, `_`, and `-`; encode other bytes as uppercase `%HH`. Encode literal `%` as `%25` to keep conversion unambiguous.
9. Append `.git` to the final component if absent; suffix comparison is case-sensitive.
10. Join separate components into `${dataDir}/{hostPort}/{repositoryPath}`, then use `filepath.Rel` to verify that the result remains beneath `${dataDir}`.

Treat IPv4 addresses as ordinary hosts. Remove URL brackets from IPv6 addresses and apply the same filename encoding; for example, `2001:db8::1` becomes `2001%3Adb8%3A%3A1`.

Examples:

| Input URL | Repository key |
|-----------|----------------|
| `https://gitee.com/src-openeuler/gcc.git` | `gitee.com/src-openeuler/gcc.git` |
| `git@gitee.com:src-openeuler/gcc.git` | `gitee.com/src-openeuler/gcc.git` |
| `ssh://git@gitee.com:22/src-openeuler/gcc` | `gitee.com/src-openeuler/gcc.git` |
| `https://gitee.com:8443/team/repo.git` | `gitee.com~8443/team/repo.git` |
| `https://git.example.com/team/a%20b.git` | `git.example.com/team/a%20b.git` |
| `https://user:password@gitee.com/team/repo.git` | Rejected |
| `file:///srv/repo.git` | Rejected |
| `https://gitee.com/team/%2E%2E/repo.git` | Rejected |

Different protocols mapping to the same key share one bare repository. The first successful clone URL becomes its `origin`. Later requests for the same key do not replace origin and fetch only from the saved origin, so status/delete cannot change the remote. Operators must explicitly modify the remote or recreate the repository to change protocols or credentials.

All creation, opening, moving, and deletion of final repositories must use the safe operations anchored to the `dataDir` directory file descriptor defined in Section 3.3. A single `Lstat` followed by string-path operations is insufficient. Different hosts or nondefault ports identify different repositories; there is no alias mechanism.

The synchronization temporary directory is always `${dataDir}/.tmp`, with no separate setting. `.tmp` is reserved and cannot be the first repository-key component. Clone directories use `clone-{uuid}`, deletion isolation directories use `delete-{uuid}`, and temporary Git authentication directories use `auth-{uuid}`. UUIDs must come from a cryptographically secure random source. Move a successful temporary clone atomically into its final path.

### 3.3 Filesystem safety and atomic publication

The initial version supports Linux only. At startup, clean `dataDir` into an absolute path and open it once with `O_RDONLY|O_DIRECTORY|O_CLOEXEC|O_NOFOLLOW`; use `fstat` to confirm a real directory. Fail startup if `dataDir` is a symlink, cannot be opened, or its filesystem does not support the required syscalls. Hold `dataDirFD` throughout the process lifetime. Subsequent safety decisions use this FD as their root, without string-prefix comparisons.

Normalize repository keys using Section 3.2 and split them into separate components. Starting from `dataDirFD`, create final-repository parents one level at a time:

1. Call `mkdirat(currentFD, segment, 0750)` for a single directory. `EEXIST` requires further checks and is not success by itself.
2. Open that component with `openat2`, using `O_RDONLY|O_DIRECTORY|O_CLOEXEC` and `RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS|RESOLVE_NO_MAGICLINKS`.
3. Return `RepositoryConflict` if opening fails or the path is a symlink or non-directory.
4. Use the new FD as currentFD for the next level until the final parent FD is obtained.

Open all directory FDs, including `dataDirFD`, `tmpDirFD`, final-parent FDs, temporary-repository FDs, and startup-scan FDs, with `O_RDONLY|O_DIRECTORY|O_CLOEXEC` and applicable `openat2 RESOLVE_*` constraints. Do not use `O_PATH`: these FDs must support directory traversal and `fsync` directly, without reopening through string paths.

Do not substitute `MkdirAll`, `EvalSymlinks`, or “`Lstat` then open/rename” for this process. When workers concurrently create shared parents, one may succeed with `mkdirat`; others receiving `EEXIST` must obtain the same safe directory through `openat2`.

Create/open `.tmp` with `mkdirat(dataDirFD, ".tmp", 0700)` and the same `openat2` constraints, holding `tmpDirFD` for the process lifetime. `clone-{uuid}`, `delete-{uuid}`, and `auth-{uuid}` are single-component direct children created with `mkdirat(tmpDirFD, name, 0700)`. Names are entirely service-generated; on collision generate another UUID rather than clearing/reusing the directory. Temporary absolute paths passed to Git may contain only the validated/opened dataDir, `.tmp`, and random name, never components from OriginURL or a repository key.

After the initial clone completes, publish while holding the repository's operationLock write lock:

1. Reopen the temporary repository using `openat2(tmpDirFD, cloneName, ...)`, record device/inode with `fstat`, and confirm a real directory containing a valid bare repository.
2. Obtain the final parent FD again using the rules above; do not reuse an unchecked string path.
3. Atomically move with `renameat2(tmpDirFD, cloneName, finalParentFD, repositoryName, RENAME_NOREPLACE)`, never overwriting an existing object.
4. Open the final repository with `openat2(finalParentFD, repositoryName, ...)`; verify a valid bare repository and the same device/inode as before the move.
5. `fsync` the necessary final-repository data and `finalParentFD`. Only after all steps succeed may SyncTime be updated and ClonePath exposed.

If `RENAME_NOREPLACE` returns `EEXIST`, safely reopen and classify the final object. For a valid bare repository, clean this worker's temporary directory and fetch from the existing repository's saved origin within the same operation; the sync succeeds only if fetch succeeds. Symlinks, regular files, or invalid repositories return `RepositoryConflict`. Never overwrite, follow, or automatically delete conflicting objects. Source and destination should share dataDir's filesystem; treat `EXDEV` as an internal storage-configuration error.

Deletion also holds operationLock's write lock. Safely open the repository through its final parent FD and record device/inode. Generate a nonexistent `delete-{uuid}` name in `.tmp`, then isolate with `renameat2(finalParentFD, repositoryName, tmpDirFD, deleteName, RENAME_NOREPLACE)`. Reopen the isolated directory and compare device/inode; a successful comparison establishes logical deletion. Recursive background cleanup must start from `tmpDirFD` and the single random name, traversing with directory FDs and `O_NOFOLLOW`/`openat2` without following symlinks.

operationLock only coordinates this process's operations for the same repository; it does not replace filesystem primitives. `RENAME_NOREPLACE` prevents overwriting objects created externally or left unexpectedly. Directory FDs and `RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS` prevent path escape and races between validation and use.

Startup recovery must also start from `dataDirFD`. Skip the safely opened `.tmp`, open entries with `openat2`, and never follow symlinks. Warn about symlinks, regular files, or malformed repository candidates without adding them to RepositoryState. No scan, cleanup, or API flow may recursively delete a path derived solely by string concatenation.

## 4. HTTP API

Repository sync, status, and delete use action-style POST requests. Put the repository URL in the JSON body, not in query strings or ordinary access logs.

All three endpoints share this request structure:

```go
type RepositoryRequest struct {
    OriginURL string `json:"origin_url"`
}
```

Require `Content-Type: application/json`. Reject unknown fields, empty `origin_url`, and extra JSON data after the request body.

Except for `/command` results after successfully starting a Git subprocess, all non-2xx responses use:

```go
type ErrorResponse struct {
    Code    string `json:"code"`
    Message string `json:"message"`
}
```

`code` is a stable machine-readable identifier. `message` is a short redacted description whose text is not stable and must not include raw Git stderr, credentials, or temporary authentication paths. Responses must use `Content-Type: application/json`. Common mappings:

| HTTP status | code | Scenario |
|-------------|------|----------|
| `400 Bad Request` | `InvalidRequest` | Invalid JSON, Content-Type, fields, URL, or command request format |
| `403 Forbidden` | `Forbidden` | Git command is not allowlisted; unrelated to caller identity authorization |
| `404 Not Found` | `RepositoryNotFound` | Repository never appeared, was deleted, or has no available local copy |
| `409 Conflict` | `RepositoryConflict` | Unexpected object occupies the final path, or filesystem state conflicts with the request |
| `413 Content Too Large` | `RequestTooLarge` | HTTP request body exceeds its limit |
| `500 Internal Server Error` | `InternalError` | Subprocess cannot start, state is corrupt, or an internal error is unclassified |
| `503 Service Unavailable` | `NotReady` | Service is not ready |
| `503 Service Unavailable` | `QueueClosed` | New asynchronous intents cannot be recorded during shutdown |

Write only one response per request. Before readiness, handlers return `NotReady` without reading or changing RepositoryState.

### 4.1 Request synchronization

```http
POST /api/v1/repo/sync
Content-Type: application/json

{
  "origin_url": "https://gitee.com/src-openeuler/gcc.git"
}
```

Return `202 Accepted` when enqueued or when the task already exists:

```json
{
  "key": "gitee.com/src-openeuler/gcc.git",
  "clone_path": "/git/gitee.com/src-openeuler/gcc.git",
  "sync_time": "2026-09-09T02:30:00Z"
}
```

sync only confirms that the service recorded the intent, not that synchronization completed. Return `clone_path` and `sync_time` when the repository previously synchronized successfully and has not been deleted; before the first success, return only `key`. Callers do not distinguish duplicate sync requests or wait for a particular request: when `sync_time` and `clone_path` exist, they may try cloning; otherwise query status later.

Invalid URLs return `400 Bad Request`; a closed queue returns `503 Service Unavailable`. Coalesce identical sync requests for a key already queued, running, or awaiting automatic retry, returning current state without creating another cycle. A new sync cycle starts only after the previous cycle terminates. Switching between sync and delete still updates the latest intent. The queue prevents parallel synchronization of the same repository.

### 4.2 Query repository status

```http
POST /api/v1/repo/status
Content-Type: application/json

{
  "origin_url": "https://gitee.com/src-openeuler/gcc.git"
}
```

After successful synchronization:

```json
{
  "key": "gitee.com/src-openeuler/gcc.git",
  "clone_path": "/git/gitee.com/src-openeuler/gcc.git",
  "sync_time": "2026-09-09T02:30:00Z"
}
```

Return `200 OK` when the repository exists in the state map. Include `error` and `retry_count` if the latest background operation failed. Failed synchronization of an existing repository preserves its previous `sync_time` and `clone_path`, so old content remains cloneable. Return `404 Not Found` if the repository never appeared, or deletion completed and no sync intent is pending.

`clone_path` is a URL path beginning with `/git/` and containing the escaped repository key. It contains no service address, query, or fragment and is not a local storage path. For example, literal `%2B` in a key becomes `%252B` in the path. Callers must preserve escaping without encoding again. For manual cloning, concatenate a reachable HTTP(S) endpoint with the path and pass it to Git. Subsequent fetch and clone activity may overlap, so clone may observe refs before or after synchronization; `sync_time` only records the last successful synchronization.

Controller Manager's Git Server client prefixes `clone_path` with `git-server://`, producing `git-server:///git/gitee.com/src-openeuler/gcc.git`. An empty authority denotes the current single Git Server. Snapshot `status.packageRepoStatuses[repoName].cloneURL` and Job payload `clone_url` store this logical address without changing field names. The client does not prepend `gitServer.internalURL`; the management endpoint need not be reachable by Runner.

See [Runner design](runner.md) for logical-clone-address mode selection and conversion, and [service configuration](data-models~config.md#42-address-semantics) for endpoints. Git Server does not select Runner's network endpoint.

### 4.3 Delete a repository

```http
POST /api/v1/repo/delete
Content-Type: application/json

{
  "origin_url": "https://gitee.com/src-openeuler/gcc.git"
}
```

Return `202 Accepted` after enqueuing a valid request, with only `key` in the response. Synchronization and deletion are serialized through the same repository queue. Deleting a nonexistent repository returns `204 No Content` immediately.

sync and status share response fields; omit `clone_path` and `sync_time` before any successful synchronization:

```go
type RepositoryResponse struct {
    Key        string           `json:"key"`
    ClonePath  string           `json:"clone_path,omitempty"`
    SyncTime   *time.Time       `json:"sync_time,omitempty"`
    RetryCount int              `json:"retry_count,omitempty"`
    Error      *RepositoryError `json:"error,omitempty"`
}

type RepositoryError struct {
    Code      string `json:"code"`
    Message   string `json:"message"`
    Retryable bool   `json:"retryable"`
}
```

A sync response confirms only that the latest intent was recorded. Callers do not need exact confirmation of an individual duplicate request, so the external API exposes no phase, operation ID, generation, or observed generation.

### 4.4 Git queries

The initial version retains `/command`, allowing only read-only commands used by builds:

```text
git-rev-parse
git-show
git-log
git-ls-tree
```

```http
POST /command
Content-Type: application/json

{
  "repo": "https://gitee.com/src-openeuler/gcc.git",
  "command": ["git-show", "0123456789abcdef:gcc.spec"]
}
```

Success returns `200 OK`:

```json
{
  "stdout": "commit 0123456789abcdef\n",
  "stderr": "",
  "exit_code": 0,
  "stdout_truncated": false,
  "stderr_truncated": false
}
```

The response structure is fixed:

```go
type CommandResponse struct {
    Stdout          string `json:"stdout"`
    Stderr          string `json:"stderr"`
    ExitCode        int    `json:"exit_code"`
    StdoutTruncated bool   `json:"stdout_truncated"`
    StderrTruncated bool   `json:"stderr_truncated"`
}
```

Capture stdout and stderr separately. When Git exits normally, return its actual exit code. `exit_code=0` indicates success; a nonzero exit returns `422 Unprocessable Entity` with `CommandResponse`, retaining stdout, centrally redacted stderr, and the actual exit code for diagnosis.

On the server's command timeout, terminate the entire subprocess group and reap it. Return `504 Gateway Timeout` with `CommandResponse`, `exit_code=-1`, and stdout/stderr captured before termination. Client disconnection or service shutdown cancels the request context and must also terminate/reap subprocesses, though a response may no longer be writable. If the service cannot create/start the subprocess, return `500 Internal Server Error` with the common error response rather than `CommandResponse`.

`--max-command-output-bytes` limits the combined captured stdout and stderr for one request. Read both pipes concurrently and count actual bytes to avoid blocking the subprocess on either pipe. As soon as output exceeds the limit, cancel the command, terminate/reap the entire process group, and return `413 Content Too Large`. Retain captured content within the limit, set the truncated stream's `*_truncated` to `true`, and set `exit_code=-1`. Both flags may be true if both streams can still produce data at the limit.

Capture stdout/stderr as raw bytes, but return valid UTF-8 JSON strings by replacing invalid bytes with Unicode replacement character `U+FFFD`. Count output limits before replacement. Never log complete stdout or stderr.

Implementation requirements:

- `command[0]` must exactly match the allowlist.
- Do not execute through a shell.
- Use only the server-computed repository path as the working directory.
- Set a command timeout.
- Limit argument count, argument length, and output size.
- Reject arguments containing NUL.
- Return `404 Not Found` for missing repositories.
- Return `403 Forbidden` for commands outside the allowlist.
- Return `422 Unprocessable Entity` for execution failure.
- Return `413 Content Too Large` for excessive output.
- Return `504 Gateway Timeout` for timeout.

After successfully starting Git, `/command` uses `CommandResponse` for `200`, `422`, `413`, and `504`: success, `CommandFailed`, `OutputLimitExceeded`, and `CommandTimeout`, respectively. This is the only exception to the common error structure. Request validation failures, unavailable repositories, disallowed commands, and subprocess startup failures still use `ErrorResponse`. Thus `413` uses `ErrorResponse{code=RequestTooLarge}` for an oversized request body and `CommandResponse` for excessive output from a running command; the response structures distinguish them.

Future resolve, tree, and blob endpoints may replace this interface, but are not prerequisites for the initial version.

`/command` is restricted to trusted internal EulerMaker components. It is not exposed through ebs-gateway, to ordinary users, or to networks outside the cluster. The initial version accepts that some allowlisted Git arguments may access additional repository information or attempt local file writes; it does not parse each command's argument grammar. Retain the command-name allowlist, direct execution without a shell, fixed working directory, non-root execution, timeouts, argument count/length limits, output limits, and NetworkPolicy caller restrictions. Only `${dataDir}` and necessary temporary directories may be writable in the container. Before exposing this interface to untrusted callers, add per-command argument validation or replace it with structured read-only resolve/tree/blob APIs.

## 5. Synchronization logic

### 5.1 In-memory state

The service stores one in-memory state per repository key:

```go
type RepositoryAction string

const (
    ActionSync   RepositoryAction = "Sync"
    ActionDelete RepositoryAction = "Delete"
)

type RepositoryState struct {
    Key           string
    OriginURL     string // Latest sync request URL; used only when cloning is needed
    DesiredAction RepositoryAction
    revision      uint64
    SyncTime      *time.Time
    RetryCount    int
    Error         *RepositoryError
    resetBackoff  bool
    operationPending bool
    operationLock sync.RWMutex
}
```

`SyncTime != nil` means the final path contains a bare repository that synchronized successfully at least once and has not completed deletion; the API may then return ClonePath. Update SyncTime on successful synchronization, preserve it on later failures, and clear it on successful deletion. `Error` contains at least a stable `code`, redacted `message`, and `retryable`, describing the most recent background-operation error. `operationPending` indicates that the current revision is queued, executing, or awaiting automatic retry, enabling duplicate sync coalescing. A new explicit intent that is not coalesced clears the previous Error and RetryCount.

State-map values must be `*RepositoryState`. Once created, objects must never be replaced or removed during the process lifetime, ensuring the same operationLock for a repository. Copy only DesiredAction, OriginURL, and the internal revision when reading task parameters; never copy RepositoryState with its mutex.

Queue intents, errors, retry counts, and SyncTime exist only in memory, with no additional state files in bare repositories. On success, workers set SyncTime to the operation's UTC completion time.

At startup, recursively scan `${dataDir}`, skipping `.tmp`. Restore structurally valid bare repositories to the state map and recover OriginURL from `remote.origin.url`; set revision to 0 and SyncTime to nil. Even if a complete local repository survives restart, status temporarily omits `sync_time` and `clone_path`. Callers resubmit sync; the next successful fetch recreates SyncTime and restores clone path. Log malformed repositories and missing/unparseable origins without marking them available or deleting them automatically. Readiness fails until scanning completes.

### 5.2 Queue and latest intent

Use a typed rate-limiting workqueue containing only repository keys, with a configured number of workers. Its dirty/processing semantics prevent two workers from processing the same key concurrently; do not implement another dirty set.

A global mutex protects the RepositoryState map. Hold it only for memory changes, never filesystem operations, Git, blocking queue operations, or network requests. Each repository's `operationLock` protects its bare repository. Never hold the global lock and operationLock simultaneously.

sync and delete follow a latest-intent model, with duplicate sync coalescing within an unfinished cycle:

1. The handler normalizes the URL and acquires the global lock.
2. Create or read RepositoryState.
3. For sync with `DesiredAction=Sync && operationPending=true`, return current state without increasing revision, clearing Error/RetryCount, resetting backoff, or calling Add again. Queued, running, and retry-waiting states all belong to an unfinished cycle.
4. Otherwise create a new explicit intent: increment internal `revision`, update DesiredAction, and set `operationPending=true`. sync also records this request's OriginURL; delete preserves it. OriginURL is input for a future clone, not an instruction to overwrite an existing origin.
5. Clear the previous intent's error and RetryCount, set `resetBackoff=true`, and release the lock.
6. Call `queue.Add(key)`. A processing key becomes dirty; a delayed key becomes immediately available.
7. Return current state without exposing revision.

Workers set `operationPending=false` when the current revision succeeds, fails without retry, or exhausts retries. It stays true after `AddRateLimited`. If revision changed, do not modify it: it already describes the newer intent's unfinished cycle. A new sync after termination increases revision and enqueues again.

The last allocated internal revision defines the final intent for a key. If delete arrives during sync, the current sync may finish but must be followed by deletion. If sync arrives during delete, clone again after deletion. Newer revisions may coalesce intermediate intents; only eventual agreement with the latest intent is guaranteed.

Per-repository invariants:

- At most one sync/delete holds the write lock at a time.
- Any number of `/command` requests may hold read locks concurrently, excluding sync/delete.
- Different repositories have distinct operationLocks and may run on different workers concurrently.
- Workqueue serialization coalesces intents; operationLock protects the filesystem. Both are required.
- Request ordering follows internal revision allocation under the global state lock, not connection establishment or response order.
- An old revision may finish an already-started local operation, but its result cannot terminate a newer revision.

Worker rules:

1. Dequeue a key and copy DesiredAction, OriginURL, and revision under the global lock. If `resetBackoff=true`, clear it and record that this cycle requires a reset.
2. Release the global lock; call `Forget(key)` outside it if a reset is required.
3. Acquire the repository's operationLock write lock and execute the operation.
4. Release operationLock, then acquire the global lock.
5. First update physical facts from the completed filesystem operation: successful sync updates SyncTime; successful deletion clears it. Both must reflect disk state even if revision changed.
6. Compare the current revision with the copied revision. If changed, discard this cycle's Error/RetryCount result; do not overwrite the new intent or call `AddRateLimited` for an old error. An Add during processing causes the workqueue to return the key again.
7. If unchanged, update Error, RetryCount, and retry behavior from the result.
8. Only workers may call `Done`, `Forget`, and `AddRateLimited`.

Automatic retries preserve revision and use deterministic exponential backoff, without a global token bucket or jitter:

```text
delay(n) = min(retryBaseDelay * 2^(n-1), retryMaxDelay)
```

`n` starts at 1 and identifies the next automatic retry to schedule. Defaults are `retryBaseDelay=1s` and `retryMaxDelay=1m`. `max-retries=5` permits five retries after the initial failure, at most six executions for one revision; 0 disables automatic retries. `RetryCount` is the automatic retry index already scheduled or started for the current revision: 0 initially, 1 after the first `AddRateLimited`, and never above `max-retries`. Success or a new non-coalesced explicit intent clears RetryCount and Error. Coalesced sync preserves them. Nonretryable failure and retry exhaustion retain final RetryCount/Error for status queries.

For retryable failures with `RetryCount < max-retries`, increment RetryCount and save Error before calling `AddRateLimited`. Dequeuing the retry does not increment it; increment only when another failure actually schedules the next retry. For nonretryable failures or exhaustion, record Error and call `Forget`. New explicit sync/delete intents increase revision, can reactivate stopped keys, and clear the old rate-limiter count before that revision is processed.

Classify clone/fetch errors by execution stage and structured error type, never by Git error text:

- URL/authentication-configuration validation and local storage/repository-format validation failures remain nonretryable. A Git startup failure returns `GitStartFailed` and is not retried as a remote failure.
- Timeouts return retryable `OperationTimeout`. Other clone/fetch failures after Git starts return `GitOperationFailed` with `retryable=true`; redacted text is diagnostic only.
- Remote authentication rejection, certificate errors, missing repositories, and disk errors reported by Git therefore consume the finite retry budget. Accept that some cannot recover automatically; do not change credentials, bypass certificate checks, or retry forever. The error code alone does not replace checking `retryable`.

If the fault clears within budget, synchronization can complete automatically. After exhaustion, a new explicit sync is required. Controllers treat retryable synchronization errors as transient and apply their existing retry/failure-convergence rules rather than immediately skipping them as invalid repository input. This applies only to clone/fetch, does not change `/command` error classification, and does not reset an existing Snapshot's failed state.

A worker completes each queue item exactly once. On success, nonretryable failure, exhaustion, or a newer revision, call `Forget` then `Done`. Only retryable failure for the current revision calls `AddRateLimited` then `Done`. Handlers and read-only requests must never call these methods.

### 5.3 Synchronization and deletion

Initial synchronization:

1. Validate OriginURL and select credentials.
2. Use `tmpDirFD` to create a unique `clone-{uuid}` directory as in Section 3.3. Generate another UUID on collision; never reuse or clear an existing path.
3. Run `git clone --mirror`.
4. Validate that the result is a bare repository.
5. Publish atomically with `renameat2(RENAME_NOREPLACE)` as in Section 3.3, validate publication, and `fsync` the final path's parent.
6. Return success; the worker updates in-memory SyncTime.

Git saves the first successful clone URL as `remote.origin.url`, the repository's sole origin for subsequent synchronization.

Synchronizing an existing repository:

1. Validate a bare repository.
2. Read its existing `remote.origin.url`.
3. Select credentials for that origin.
4. Run `git fetch --prune '+refs/*:refs/*'`, mirroring all refs advertised to the current credentials, including advertised PR refs. Do not assume wildcard fetch can obtain unadvertised refs; callers must explicitly fail when resolving missing refs.
5. Return success; the worker updates in-memory SyncTime.

Subsequent sync for the same key must read and fetch from the saved `remote.origin.url`, never the request URL, and must not change the existing origin. Later request URLs only determine the key. Even if protocols or usernames differ, the first clone's origin remains authoritative. Complete delete before submitting a new sync to switch origins.

Under the write lock, deletion atomically moves the final repository to `.tmp/delete-{uuid}` and verifies device/inode as in Section 3.3. Success establishes logical deletion and clears in-memory SyncTime. After releasing the lock, the current worker attempts cleanup; failures are logged for the background cleaner or next startup without changing the logical result. A missing target also counts as successful deletion and clears SyncTime. Classify move failures by filesystem error to determine retries; never recursively delete an unchecked request path.

### 5.4 Temporary-directory cleanup

Clean only direct children of `.tmp` through the safely opened startup `tmpDirFD`, with names fully matching `clone-{uuid}`, `delete-{uuid}`, or `auth-{uuid}`. Open and verify targets using Section 3.3's directory-FD operations, rejecting symlinks. Warn about unknown files/directories or unmatched names without deleting them. Cleanup must never accept request URLs, repository keys, or external input as deletion paths.

Maintain an active temporary-directory set protected by its own mutex:

1. A worker generates a random name and registers the absolute path as active before creating the directory through `Mkdir`; unregister on creation failure.
2. Unregister after successful atomic clone publication or temporary-directory cleanup.
3. Also unregister on cleanup failure so the background cleaner can retry.
4. The background cleaner handles only matching names absent from the active set.
5. The active-set mutex protects only the set. Never run Git, traverse files, or recursively delete under it, and never hold it together with the global state lock or operationLock.

Scenario rules:

- **Clone failure or timeout**: after terminating/reaping Git, immediately try to delete the corresponding `clone-{uuid}`. Cleanup failure does not change the sync error category or independently increment retries; log a structured warning and let the background cleaner retry.
- **Clone success**: atomic publication removes the old temporary path, so no recursive deletion follows. Never overwrite an existing final path. Reclassify it as in Section 3.3: clean the worker's temporary clone and fetch a valid bare repository, or return `RepositoryConflict` for other objects.
- **Repository deletion**: moving to `delete-{uuid}` completes logical deletion. Release operationLock and immediately try recursive cleanup. Failure neither restores SyncTime nor turns deletion into failure; the background cleaner continues.
- **Authentication material**: immediately clean `auth-{uuid}` after each Git network operation, startup failure, timeout, or context cancellation. Log structured cleanup warnings and defer retries to the background cleaner without changing the Git result.
- **Process crash**: active `clone-*` and unfinished `delete-*` directories remain on disk. In-memory intents are not recovered; recognized temporary directories become orphans for cleanup after restart.
- **Normal shutdown**: wait for workers in shutdown order; completed/canceled workers attempt immediate cleanup once. Temporary directories may remain beyond the grace period for the next startup, without extending process exit time.

At startup, create or safely open `.tmp` as in Section 3.3, then run synchronous cleanup before restoring final repositories. Through `tmpDirFD`, remove all recognized orphan `clone-*`, `delete-*`, and `auth-*` directories, then scan final repositories. If any recognized directory cannot be cleaned, HTTP liveness may start, but readiness remains false, workers stay stopped, and management requests are rejected. The background cleaner retries at `--temp-cleanup-interval`; once cleanup succeeds, complete scanning and mark ready. Unknown entries do not block readiness.

After readiness, periodically scan `.tmp` to retry runtime cleanup failures. Background cleanup does not modify RepositoryState or completed sync/delete results. Log path, purpose, error type, and retry count, but never origin URLs or credentials.

### 5.5 Read-only concurrency

`/command` obtains a stable RepositoryState pointer under the global lock, releases it, acquires operationLock's read lock, and validates that the final path is a valid bare repository. Execute after validation without requiring SyncTime; return `404 RepositoryNotAvailable` if validation fails. operationLock linearizes commands and writes: a command acquiring the read lock first runs first; otherwise it waits for the write and rechecks the directory.

Smart HTTP resolves a registered available repository by key and holds the same read lock until the response completes. Synchronization and deletion hold the write lock, excluding `/command` and active Smart HTTP requests. Waiting for a read lock must respond to cancellation and timeout. One clone/fetch can span multiple HTTP requests, with synchronization or deletion possible between them; clients must handle repository changes and retries.

### 5.6 Shutdown

On shutdown, cancel the root context, fail readiness, close the workqueue, and start HTTP Shutdown. Smart HTTP requests inherit the root context; cancellation terminates the Git backend and descendants. `--shutdown-timeout` controls the HTTP wait, while the main process waits for synchronization workers before exiting.

## 6. Credentials and security

Store credentials only in a Secret-mounted TOML file, never in the image, startup arguments, or service-wide environment variables. During Git execution, controlled helpers may receive credentials through environment variables scoped to that subprocess as described below. Rules contain protocol, host, and an optional repository-path prefix. Parse URLs and compare fields, never substring-match them.

SSH uses private keys and `known_hosts`; host-key verification must remain enabled. HTTPS uses system CAs or a mounted CA bundle. URLs must not contain passwords or tokens.

Git Server is internal. HTTP APIs, including sync, status, delete, and `/command`, perform no caller identity authentication or role authorization. Expose them only within EulerMaker's trusted internal network, restricted by isolation and NetworkPolicy, never through ordinary ebs-gateway user APIs or the public Internet. The credentials below authenticate Git Server to remote Git repositories, not API callers.

There is no remote-host allowlist: any well-formed reachable remote address can be used. Management APIs must therefore be restricted to trusted internal components; ordinary users must not directly submit arbitrary repository-sync requests.

### 6.1 Credential loading and matching

Strictly parse authentication TOML once at startup. Reject unknown fields, duplicate priorities, invalid PEM, undecryptable private keys, invalid `known_hosts`, and fields inapplicable to the protocol. After loading, credentials remain in process memory; configuration is not reread at runtime.

For every clone/fetch, select credentials for the origin actually being accessed. Initial clone uses the request's OriginURL. Existing-repository fetch first reads `remote.origin.url`, then selects credentials:

1. Treat SCP-style addresses as `ssh`, lowercase host, and remove its DNS root dot. Use the same parsed/decoded scheme, host, and path as repository-key conversion.
2. Remove leading `/` from `path_prefix`. An empty prefix matches all repositories on the host; otherwise match complete path-component prefixes, so `team/` cannot match `team-other/`.
3. Match scheme and host, then choose the longest `path_prefix`. Multiple rules at the same priority are startup configuration errors.
4. Without a rule, HTTP, HTTPS, and Git use anonymous access without trying other credentials. SSH returns `AuthNotConfigured`, preventing implicit use of the runtime user's SSH configuration, keys, or agent.
5. Local authentication-preparation failures are nonretryable. Remote authentication failures reported by Git use bounded synchronization retries as in Section 5.2. Responses and logs must not contain authentication material other than usernames.

Ports do not participate in credential matching; default and nondefault ports on one host share rules. Use different domain names to isolate credentials by port; the initial version adds no port-matching field.

### 6.2 Common Git subprocess environment

Start remote-access Git subprocesses directly through `exec`, without a shell, and construct their environment explicitly. In addition to a minimal system environment, set at least:

```text
GIT_TERMINAL_PROMPT=0
GIT_CONFIG_NOSYSTEM=1
GIT_CONFIG_GLOBAL=/dev/null
GIT_OPTIONAL_LOCKS=0
```

Clear inherited `GIT_ASKPASS`, `SSH_ASKPASS`, `GIT_SSH`, `GIT_SSH_COMMAND`, `GIT_CONFIG_*`, `GIT_DIR`, `GIT_WORK_TREE`, `SSH_AUTH_SOCK`, credential-helper settings, and proxy authentication variables before adding allowed variables for the selected rule. Deployment determines whether ordinary network proxy variables remain, but logs must never contain the complete subprocess environment.

Each operation needing file-based authentication creates its own `${dataDir}/.tmp/auth-{uuid}` with mode `0700`; private keys, `known_hosts`, and CA files use `0600`. Register the directory in the active temporary-directory set before creating/writing it. Never reuse another operation's directory. Section 5.4 defines cleanup.

### 6.3 HTTPS authentication

A controlled askpass helper supplies HTTPS usernames/passwords without embedding them in URLs, Git config, or command arguments. The helper is an internal mode of the Git Server binary and returns only this operation's username or password according to Git's prompt. Unrecognized prompts fail.

The parent sets:

```text
GIT_ASKPASS=<git-server askpass helper>
GIT_TERMINAL_PROMPT=0
```

Credential values reach the helper through subprocess-only environment variables. Names are fixed, but values must never appear in logs, error responses, or metrics. Do not retain the environment in long-lived objects after exit. The initial version accepts that processes in the same Pod and Unix user context with `/proc` read access may observe subprocess environments. Git Server must therefore occupy its own container and must not share a PID namespace with untrusted processes.

For custom CAs, write the contents to this operation's `auth-{uuid}/ca.pem` and set `GIT_SSL_CAINFO`; otherwise use the system trust store. Never set `GIT_SSL_NO_VERIFY`. HTTP may use username/password but has no transport encryption. Credential-bearing HTTP rules are rejected by default and load only with explicit `--allow-insecure-http-auth=true`.

### 6.4 SSH authentication

Write the private key and `known_hosts` into this operation's `auth-{uuid}/identity` and `auth-{uuid}/known_hosts`. Point `GIT_SSH` to the Git Server binary's internal SSH wrapper mode, passing both paths through subprocess-only environment variables. After validating Git's host and remote-command arguments, the wrapper starts OpenSSH directly with an argument array equivalent to:

```text
ssh -i <identity> -o IdentitiesOnly=yes -o UserKnownHostsFile=<known_hosts> \
    -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes \
    -o BatchMode=yes
```

The wrapper does not construct shell commands or accept caller-supplied SSH options. Authentication file paths must be service-generated and contain no external input. Prefer the SSH username in the URL; otherwise use the rule's `username`. If neither exists, configuration is invalid; never rely on the runtime user's name.

Unencrypted keys use `BatchMode=yes`. For keys with a passphrase, use controlled SSH askpass: set `SSH_ASKPASS`, `SSH_ASKPASS_REQUIRE=force`, and an operation-scoped passphrase environment variable; start Git in a new session without a controlling terminal and disable `BatchMode`. The helper responds only to private-key passphrase prompts and rejects others; never delegate host-key confirmation to askpass. Always enable `StrictHostKeyChecking=yes`, with or without a passphrase. Never substitute `InsecureIgnoreHostKey` or `/dev/null` for the rule's `known_hosts`.

### 6.5 Origin and sensitive-information handling

Initial OriginURL validation forbids HTTP userinfo. Authentication is injected only through runtime channels above, so Git's `remote.origin.url` contains no password, token, private key, or passphrase. After clone, reread and parse `remote.origin.url`. HTTP userinfo, unsupported protocols, or a repository key different from the request cause clone failure and temporary-repository cleanup.

Before Git stderr enters RepositoryError, `CommandResponse`, logs, or metric labels, apply a shared redactor that replaces at least configured username/password/passphrase values, complete private keys, Authorization headers, URLs with userinfo, and absolute temporary authentication paths. Except for internal `/command` returning redacted stderr, APIs return only stable error codes and redacted summaries, never raw Git stderr. Remote hosts, repository keys, Git exit codes, and error categories may be logged.

## 7. Read-only cloning

Use Git's official `git-http-backend`, with a Go HTTP handler managing subprocesses and streaming responses. Management APIs and cloning share `--listen-address`; the clone path is fixed at `/git/{key}`.

Example:

```text
http://git-server:8080/git/gitee.com/src-openeuler/gcc.git
```

Only these requests are allowed:

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/git/{key}/info/refs?service=git-upload-pack` | Ref and protocol-capability discovery |
| POST | `/git/{key}/git-upload-pack` | clone/fetch; body type is `application/x-git-upload-pack-request` |

Explicitly set `http.uploadpack=true`, `http.receivepack=false`, and `http.getanyfile=false` for every execution, overriding repository settings. Forward `Git-Protocol` for protocol v2. Do not provide push, Dumb HTTP, LFS, or arbitrary file downloads.

The handler permits only available repositories registered with Manager, rejecting `.tmp` and invalid paths. Apply safe-path validation before passing the final directory to the backend. Fix `GIT_PROJECT_ROOT` to the selected repository directory and use `GIT_HTTP_EXPORT_ALL=1`, without requiring `git-daemon-export-ok`. Repositories confirmed available by startup recovery may be cloned even with empty SyncTime. URL-path-encode percent signs and other key characters again when generating clone paths so URL decoding yields the on-disk key.

`--clone-workers` bounds concurrent requests. At capacity, return `503 CloneBusy` with `Retry-After: 5`. Each request reuses `--operation-timeout`; cancellation/timeout terminates the entire backend process group. Limit negotiation bodies to 10 MiB and stream pack responses without buffering them in full. Errors after output starts terminate the connection; never append JSON to a Git stream.

The HTTP service does not terminate TLS. External access uses an HTTPS reverse proxy exposing only `/git/`; `/api/v1/repo/*` and `/command` remain restricted to trusted internal components. Configure proxy timeouts and streaming for large repositories.

## 8. Configuration

Pass all runtime parameters through command-line arguments:

```text
git-server \
  --listen-address=:8080 \
  --data-dir=/srv/git \
  --workers=20 \
  --operation-timeout=10m \
  --max-retries=5 \
  --retry-base-delay=1s \
  --retry-max-delay=1m \
  --temp-cleanup-interval=10m \
  --max-request-body-bytes=65536 \
  --max-command-output-bytes=16777216 \
  --clone-workers=100 \
  --allow-insecure-http-auth=false \
  --auth-config=/etc/git-server/auth.toml
```

| Parameter | Default | Description |
|-----------|---------|-------------|
| `--listen-address` | `:8080` | HTTP API and Smart HTTP listen address |
| `--data-dir` | `/var/lib/ebs-git` | Bare-repository root; temporary directory is always `{data-dir}/.tmp` |
| `--workers` | `20` | Synchronization/deletion worker count |
| `--operation-timeout` | `10m` | Timeout for one Git operation |
| `--max-retries` | `5` | Maximum automatic retries after the initial execution; 0 is allowed |
| `--retry-base-delay` | `1s` | First automatic retry delay; must be positive |
| `--retry-max-delay` | `1m` | Exponential-backoff ceiling; must not be below `retry-base-delay` |
| `--temp-cleanup-interval` | `10m` | Retry interval for failed temporary-directory cleanup; must be positive |
| `--max-request-body-bytes` | `65536` | Maximum HTTP JSON request-body bytes |
| `--max-command-output-bytes` | `16777216` | Maximum `/command` output bytes |
| `--clone-workers` | `100` | Maximum concurrent Smart HTTP requests, independent of synchronization workers |
| `--allow-insecure-http-auth` | `false` | Allow usernames/passwords over plaintext HTTP; must remain disabled in production |
| `--auth-config` | None | Remote Git authentication TOML; without it, only anonymous remote access is allowed |
| `--shutdown-timeout` | `30s` | HTTP graceful-shutdown wait; must be positive. At expiry, close HTTP connections; the main process still waits for synchronization workers |

Git Server returns only deployment-independent `clone_path`, never inferring clone addresses from the request Host. Validate worker counts, clone-worker counts, timeouts, retries, backoff, and output limits at startup; invalid values fail startup.

Controller Manager obtains the management endpoint from `Config/services` field `gitServer.internalURL`; see [service configuration](data-models~config.md#4-service-configuration-content). The sync/status contract describes logical clone addresses and current Runner boundaries.

Only remote Git authentication resides in TOML:

```toml
[[auth]]
scheme = "ssh"
host = "gitee.com"
path_prefix = "src-openeuler/"
username = "git"
private_key = """-----BEGIN OPENSSH PRIVATE KEY-----
...
-----END OPENSSH PRIVATE KEY-----"""
passphrase = ""
known_hosts = "gitee.com ssh-ed25519 AAAA..."

[[auth]]
scheme = "https"
host = "git.example.com"
path_prefix = "team/"
username = "builder"
password = "example-password"
ca = """-----BEGIN CERTIFICATE-----
...
-----END CERTIFICATE-----"""
```

Match each `auth` rule by `scheme`, `host`, and `path_prefix`, choosing the longest path prefix. Equal matching priority makes configuration invalid and prevents startup. Fields unused by SSH or HTTPS must be empty; reject unknown fields.

Mount the complete authentication TOML as a Secret with read-only mode `0400`. Never pass its contents through ConfigMaps, command-line arguments, or environment variables, and never print them. Load only at startup; restart to apply changes.

## 9. Deployment

`hacks/docker-compose.yml` persists repositories at host path `/srv/git`. Management and cloning share container port `8080`, mapped as `8084:8080`. Clone paths contain no deployment address; manual access uses the host address and mapped port. Kubernetes templates use a single-replica Deployment, an exclusive PVC, and port 8080.

Production requirements:

- One replica with a PVC, without depending on a fixed node's hostPath.
- A non-root user and read-only root filesystem.
- Explicitly writable data and temporary directories.
- Liveness, readiness, and graceful termination.
- Management HTTP paths restricted to trusted components; external proxies forward only `/git/`.

Readiness returns Manager's ready flag, set after repository recovery scanning and cleared at shutdown. It does not continuously check data-directory read/write access or each worker's liveness. One unreachable remote repository does not affect overall readiness.

## 10. Observability

Use structured klog logging, writing to stderr by default, supporting standard flags such as `--v` and `--logtostderr`, and flushing on exit.

- Background sync/delete failures log repository key, operation, revision, duration, current retry count, retry limit, and stable error code. Retryable failures that exhaust the budget emit an additional terminal log; nonretryable failures are not mislabeled as retry exhaustion.
- `/command` startup failures and timeouts log repository key, allowlisted command name, duration, and error code. Successful queries and ordinary nonzero Git exits are not individually logged; responses still report the latter. Cancellation and shutdown are not redundantly logged as execution failures.
- Repository recovery, temporary-directory cleanup, and Smart HTTP backend failures use safe fields without concatenating raw error bodies.

Logs omit raw repository URLs, command arguments, request bodies, Authorization headers, credentials, private keys, subprocess environments, and stdout/stderr. Keys contain only normalized hosts and repository paths. Diagnosis relies on operation, revision, and stable error codes rather than potentially sensitive Git error text.

Current `/metrics` output:

| Metric | Meaning |
|--------|---------|
| `git_server_queue_depth` | Workqueue length, not the total of all queued, running, and delayed-retry intents |
| `git_server_active_workers` | Currently active workers |
| `git_server_repositories` | In-memory repositories with Available=true |
| `git_server_operations_total{operation,result}` | sync/delete success/failure counts |
| `git_server_retries_total` | Automatic retry count |
| `git_server_operation_duration_seconds_sum/count{operation}` | sync/delete cumulative duration and count; no latency quantiles |

sync metrics combine initial clone and subsequent fetch. Smart HTTP clone/fetch and `/command` latency are not collected separately. Counters restart with the process and do not replace persistent auditing or caller confirmation of results.

## 11. Test requirements

These are validation scenarios and acceptance requirements, not evidence of completed target-environment integration or capacity testing. Unit tests reside in corresponding `*_test.go` files under `pkg/repository`, `pkg/storage`, `pkg/gitops`, `pkg/command`, `pkg/server`, and `pkg/options`; run them from the `backend/git-server` module. Filesystem safety and concurrency require Linux filesystem fault injection. Real upstream authentication, reverse proxies, shutdown, and pinned-commit reachability require deployment validation. Documentation-only changes do not imply business tests were run.

Cover at least:

- HTTPS and SSH addresses mapping to the same key and directory.
- URL forms, HTTP userinfo, ports, percent encoding, traversal, and symlink validation.
- Concurrent parent creation, symlink replacement, `RENAME_NOREPLACE` conflicts, and device/inode checks before/after rename.
- Startup scans, publication, deletion, and temporary cleanup never escaping dataDir or following symlinks.
- Initial clone, duplicate synchronization, and fetch.
- Restart restoring bare repositories and origins with empty SyncTime; successful fetch restoring sync_time and clone_path.
- Temporary cleanup after clone failure, timeout, and restart.
- Failed deletion-isolation cleanup not restoring SyncTime and remaining retryable by the cleaner.
- Background cleanup skipping active/unknown entries and never following symlinks.
- Duplicate sync coalescing while queued, running, or awaiting retry, without revision increments or error/backoff resets; new sync after termination creating a revision.
- Serialized sync and delete.
- Latest-revision convergence when delete arrives during sync or sync arrives during delete.
- Old-revision success/failure neither overwriting newer revisions nor triggering old-request backoff.
- Commands excluding writes for the same repository while different repositories run concurrently.
- New explicit intents waking delayed entries immediately and resetting automatic retry counts.
- Git command allowlist, timeouts, and output limits.
- SSH host-key and HTTPS CA verification.
- Longest-path-prefix credential matching, anonymous access without a match, and startup rejection of equal priorities.
- HTTPS askpass, SSH wrapper, encrypted-key askpass, and temporary authentication cleanup.
- Credential-free origins and redaction in Git stderr, responses, and logs.
- New requests reactivating keys after retry exhaustion.
- Bounded clone/fetch retries independent of error text, automatic convergence after fault recovery, and no retries for command startup failures.
- Background failure/exhaustion and command startup/timeout logs; quiet success, no false alarms on normal cancellation, and no sensitive-field leakage.
- Correct worker and Git subprocess termination during shutdown.

## 12. Multiple-source reads and retention boundaries

Git Server synchronizes only caller-supplied URLs and provides status, restricted Git queries, and read-only clone interfaces. It neither understands source manifests nor discovers associated repositories. The shared Git Server client supplies only generic synchronization, ref resolution, command execution, and error classification, without manifest types, filenames, or size limits.

Snapshot Controller orchestrates manifest reads and associated-repository synchronization. See [Snapshot multiple-source resolution](controller-manager~snapshot-controller.md#55-multiple-source-resolution) for file reads, existence classification, and validation. Reuse existing Git Server interfaces without adding manifest-specific server routes.

Pinning a commit does not retain Git objects forever. The initial version adds no mirror pin/GC protocol: if the remote or mirror has removed a pinned object before a build, fail explicitly without resolving the original ref again or selecting another commit. Before release, verify mirror updates, GC, and fetching by SHA. Long-term reproducibility requires a future design for Git-object retention tied to Snapshot lifecycle or immutable source archives. Do not present this unimplemented retention capability as an existing guarantee.

After synchronizing associated repositories, clients reuse pinned-commit verification or complete ref resolution, resolving tags to commits. Snapshot Controller selects inputs and persists results. Verify fetching by SHA after mirror updates and GC; never fall back to dynamic refs when pinned objects are unavailable.
