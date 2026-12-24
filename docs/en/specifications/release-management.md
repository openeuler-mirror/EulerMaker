# release-management Functional Specification

[Chinese](../../zh/specifications/release-management.md) | English

## 1. Overview

### 1.1 Purpose

Release Management synchronizes package manifests for EulerMaker. It reads openEuler YAML manifests from a release repository, combines packages across directories and updates `spec.packageRepos` and `spec.packageURLTemplate` of an existing project through Gateway.

**Enabling a binding gives the plugin control of both fields.** Synchronization removes unlisted packages and replaces manual overrides. Before enabling or changing a binding run `plan` and review the template, additions, removals and modifications. Starting the service triggers synchronization without further approval.

### 1.2 Scope

This document covers startup, periodic checks, manual previews and triggers, parsing, updates, status and recovery for a single instance. It serves manifest maintainers, project administrators, operators and testers. The upstream manifest repository is maintained independently.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| Source | Named upstream manifest repository and full Git ref |
| Binding | Configuration mapping directories and a URL template from one source to an existing project |
| Source commit (sourceCommit) | Git commit ID pinned for all manifests in one run |
| Package ref (packageRef) | Package repository ref generated for a directory independently of the manifest repository ref |
| Candidate list | Complete validated, deduplicated and sorted package list from all selected directories |
| Content digest (contentDigest) | SHA-256 of the target template and normalized package list |
| Checkpoint | Local record of the last confirmed result, binding state and statistics for recovery and tracing |

### 1.4 Responsibilities and boundaries

The plugin manages only package lists and templates. It never creates projects, triggers Builds, publishes RPM repositories or changes distributions, architectures, default refs, payloads, bootstrap repositories, labels, annotations or project status.

Gateway authenticates and authorizes machines. API Server validates and saves changes. The Build Controller expands the template during Snapshot creation. Existing snapshots and dependent resources remain unchanged. Builds awaiting snapshots may see the updated configuration.

## 2. Functional architecture

### 2.1 Functional areas

| Area | Inputs | Outputs |
| --- | --- | --- |
| Configuration and bindings | Global settings, sources, projects, directories and templates | Validated synchronization scope |
| Sync triggers | Startup, timer or local command | Requests coalesced by binding |
| Sources and manifests | Pinned YAML files and project default ref | Normalized candidates |
| Comparison and preview | Current project and desired content | Old and new templates, package changes and safety checks |
| Project updates | Template, complete list, project UID and version | Confirmed update or no change |
| Machine authentication | Machine credentials and cached token | Short-lived service token for writes |
| Status and recovery | Run outcome and persisted state | Binding status, retries, checkpoints and metrics |

Each run pins the source and reads files before retrieving the project, generating candidates and comparing content. Preview ends here. Synchronization sends a versioned patch when needed and checkpoints the confirmed result.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [RM-CONFIG-001](#rm-config-001) | Configuration and bindings | Load and validate configuration | Supported |
| [RM-CONFIG-002](#rm-config-002) | Configuration and bindings | Map sources to target projects | Supported |
| [RM-TRIGGER-001](#rm-trigger-001) | Sync triggers | Check on startup and periodically | Supported |
| [RM-TRIGGER-002](#rm-trigger-002) | Sync triggers | Request sync and coalesce triggers | Supported |
| [RM-SOURCE-001](#rm-source-001) | Sources and manifests | Pin a source commit | Supported |
| [RM-SOURCE-002](#rm-source-002) | Sources and manifests | Select and validate YAML files | Supported |
| [RM-SOURCE-003](#rm-source-003) | Sources and manifests | Generate and merge package entries | Supported |
| [RM-PLAN-001](#rm-plan-001) | Comparison and preview | Compare templates and packages | Supported |
| [RM-PLAN-002](#rm-plan-002) | Comparison and preview | Preview replacement risks locally | Supported |
| [RM-PROJECT-001](#rm-project-001) | Project updates | Verify project and write preconditions | Supported |
| [RM-PROJECT-002](#rm-project-002) | Project updates | Replace both fields conditionally | Supported |
| [RM-PROJECT-003](#rm-project-003) | Project updates | Skip unchanged writes | Supported |
| [RM-PROJECT-004](#rm-project-004) | Project updates | Distinguish conflicts from denied access | Supported |
| [RM-PROJECT-005](#rm-project-005) | Project updates | Verify uncertain writes | Supported |
| [RM-AUTH-001](#rm-auth-001) | Machine authentication | Exchange and rotate service tokens | Supported |
| [RM-OPS-001](#rm-ops-001) | Status and recovery | Inspect binding status | Supported |
| [RM-OPS-002](#rm-ops-002) | Status and recovery | Checkpoint and resume | Supported |
| [RM-OPS-003](#rm-ops-003) | Status and recovery | Classify retries and isolate failures | Supported |
| [RM-OPS-004](#rm-ops-004) | Status and recovery | Monitor and shut down safely | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Failure impact |
| --- | --- | --- |
| Upstream repository and local Git | Resolve full refs and read pinned files | Stop the update if source cannot be confirmed |
| ebs-gateway | Read projects anonymously, exchange credentials and submit conditional updates | Comparison, submission or confirmation unavailable |
| Service MachineAccount | Authorize target project updates | Invalid identity or insufficient privileges block writes |
| Local persistent directory | Git cache, directory lock, control socket and checkpoints | Lock excludes a second instance. Checkpoint failure requires revalidation. |

## 3. Functional requirements

### 3.1 Configuration and bindings

<a id="rm-config-001"></a>

#### 3.1.1 Load and validate configuration

| Property | Specification |
| --- | --- |
| Feature ID | `RM-CONFIG-001` |
| Actors | Deployment operators |
| Trigger | Service startup or local command |
| Preconditions | Readable configuration |
| Inputs | Gateway address, credential path, data directory, listener, interval and concurrency |
| Outputs and postconditions | Validated settings with optional defaults |
| Error handling | Reject unknown fields, wrong types, invalid addresses and nonpositive intervals or concurrency |
| Acceptance criteria | [RM-AC-001](#rm-ac-001) |

**Business rules**

Use one YAML document. The Gateway URL contains only HTTP(S) scheme, host and optional port. Credential and data paths must be absolute. Require `webhook.enabled=false`. Explicit enablement prevents startup.

<a id="rm-config-002"></a>

#### 3.1.2 Map sources to target projects

| Property | Specification |
| --- | --- |
| Feature ID | `RM-CONFIG-002` |
| Actors | Project administrators |
| Trigger | Add binding or change source scope |
| Preconditions | At least one source and binding |
| Inputs | `sources`, `bindings`, target project name, directories and URL template |
| Outputs and postconditions | Each binding identifies a source, existing project and directories |
| Error handling | Reject undefined sources, duplicate binding names or targets, empty directory lists and invalid templates |
| Acceptance criteria | [RM-AC-002](#rm-ac-002) |

**Business rules**

Bindings may share a source. Explicit directories may span releases. Source ref and optional `packageRef` must be full refs. The template path requires exactly one `{name}` placeholder.

### 3.2 Sync triggers

<a id="rm-trigger-001"></a>

#### 3.2.1 Check on startup and periodically

| Property | Specification |
| --- | --- |
| Feature ID | `RM-TRIGGER-001` |
| Actors | Operators and project administrators |
| Trigger | Run `serve` or reach the next check |
| Preconditions | Directory locked and workers started |
| Inputs | Bindings, poll interval, current sources and projects |
| Outputs and postconditions | Check each binding at startup and detect source changes and project drift thereafter |
| Error handling | Handle each failure independently so other bindings can proceed |
| Acceptance criteria | [RM-AC-003](#rm-ac-003) |

**Business rules**

Startup runs a real sync and rereads even previously successful bindings. Schedule the next check with jitter after each run. Read projects even when the source commit is unchanged to detect manual edits.

<a id="rm-trigger-002"></a>

#### 3.2.2 Request sync and coalesce triggers

| Property | Specification |
| --- | --- |
| Feature ID | `RM-TRIGGER-002` |
| Actors | Deployment user |
| Trigger | Run `sync --binding <name>` |
| Preconditions | Running service and local control channel |
| Inputs | Configured binding name |
| Outputs and postconditions | Queue acknowledgement followed by asynchronous sync |
| Error handling | Unknown bindings or connection errors never launch another writer |
| Acceptance criteria | [RM-AC-004](#rm-ac-004) |

**Business rules**

Serialize each binding and retain one follow-up check across repeated triggers. Global concurrency limits separate bindings. Git operations sharing a source serialize. Manual triggers respect active backoff.

### 3.3 Sources and manifests

<a id="rm-source-001"></a>

#### 3.3.1 Pin a source commit

| Property | Specification |
| --- | --- |
| Feature ID | `RM-SOURCE-001` |
| Actors | Sync service and preview users |
| Trigger | Begin preview or sync |
| Preconditions | Valid source, Git and upstream available |
| Inputs | HTTP(S) URL, full ref and local bare cache |
| Outputs and postconditions | Resolve an exact ref to one commit ID for all directories |
| Error handling | Missing or unresolved refs block execution. Treat network failures as transient. |
| Acceptance criteria | [RM-AC-005](#rm-ac-005) |

**Business rules**

Verify the remote ref before fetching into local `refs/sync/source`. Use the commit resolved after fetching. Hold the source lock through file reads. Never substitute stale cache after fetch failure.

<a id="rm-source-002"></a>

#### 3.3.2 Select and validate YAML files

| Property | Specification |
| --- | --- |
| Feature ID | `RM-SOURCE-002` |
| Actors | Manifest maintainers |
| Trigger | Commit pinned |
| Preconditions | Every configured directory locatable |
| Inputs | Git tree entries and file contents |
| Outputs and postconditions | Read direct regular `.yaml` and `.yml` files in each directory |
| Error handling | Missing directories, no matches, immediate symlinks or submodules and size violations block the binding |
| Acceptance criteria | [RM-AC-006](#rm-ac-006) |

**Business rules**

Skip nested directories and never run upstream scripts. Each file must contain one YAML document without duplicate keys or aliases. Reject the entire input if any file fails.

<a id="rm-source-003"></a>

#### 3.3.3 Generate and merge package entries

| Property | Specification |
| --- | --- |
| Feature ID | `RM-SOURCE-003` |
| Actors | Manifest maintainers and project administrators |
| Trigger | All manifests and current project read |
| Preconditions | Project default ref available for inspection |
| Inputs | `packages[].name`, directory `packageRef`, URL template and `defaultRef` |
| Outputs and postconditions | Complete candidates sorted by name |
| Error handling | Block malformed entries, invalid names, conflicting duplicates or missing required default refs |
| Acceptance criteria | [RM-AC-007](#rm-ac-007) |

**Business rules**

Names are case sensitive. Collapse identical definitions. Directory order cannot override conflicting refs. Without packageRef omit the package ref and require a valid project defaultRef. Ignore dates and migration directory fields.

### 3.4 Comparison and preview

<a id="rm-plan-001"></a>

#### 3.4.1 Compare templates and packages

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PLAN-001` |
| Actors | Project administrators |
| Trigger | Candidates generated |
| Preconditions | Valid project identity and normalizable packages |
| Inputs | Current and target templates and lists |
| Outputs and postconditions | Counts, before and after values by name and target digest |
| Error handling | Stop on invalid existing fields or conflicting duplicates |
| Acceptance criteria | [RM-AC-008](#rm-ac-008) |

**Business rules**

Compare names for additions and removals and URL, ref and commitID for changes. Candidates omit explicit URL and commitID. Compare templates separately. Hash the target template and normalized list without commit or timestamp.

<a id="rm-plan-002"></a>

#### 3.4.2 Preview replacement risks locally

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PLAN-002` |
| Actors | Deployment users and project administrators |
| Trigger | Execute `plan --binding <name>` |
| Preconditions | Service accepts commands or standalone preview obtains directory lock |
| Inputs | Binding, current source commit and project |
| Outputs and postconditions | Available differences, source commit, UID, version and safety decision |
| Error handling | Empty candidates always block application. Independent cache access requires the lock. |
| Acceptance criteria | [RM-AC-009](#rm-ac-009) |

**Business rules**

Preview can refresh Git cache without changing Project or advancing success. After connecting to the service, never retry independently on failure. Nonempty lists have no removal count or percentage guard. Review all removals before activation or changes.

### 3.5 Project updates

<a id="rm-project-001"></a>

#### 3.5.1 Verify project and write preconditions

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PROJECT-001` |
| Actors | Sync service |
| Trigger | Read target Project |
| Preconditions | Anonymous Gateway read available |
| Inputs | Name, UID, resource version, deletion flag and spec |
| Outputs and postconditions | Pin project identity and version for this run |
| Error handling | Block missing, deleting, misnamed or unversioned projects and missing UID |
| Acceptance criteria | [RM-AC-010](#rm-ac-010) |

**Business rules**

Read the full named object each run. Never create missing targets. UID protects this run. A same-name replacement in a later run requires a new comparison without reusing previews or patches.

<a id="rm-project-002"></a>

#### 3.5.2 Replace both fields conditionally

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PROJECT-002` |
| Actors | Sync service and project administrators |
| Trigger | Sync detects a template or list change |
| Preconditions | Nonempty candidates and authorized machine account |
| Inputs | Current UID, resourceVersion, `packageURLTemplate` and complete `packageRepos` |
| Outputs and postconditions | Update both fields in one JSON Merge Patch and verify returned content |
| Error handling | Recompute on conflict. Never split arrays to bypass validation or size limits. |
| Acceptance criteria | [RM-AC-011](#rm-ac-011) |

**Business rules**

Remove deleted upstream packages and manual additions. Replace manual URLs, refs and commitIDs. Preserve unrelated fields. The Build Controller expands URLs on Snapshot creation. The plugin neither creates Builds nor alters snapshots.

<a id="rm-project-003"></a>

#### 3.5.3 Skip unchanged writes

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PROJECT-003` |
| Actors | Sync service |
| Trigger | Template and normalized list match |
| Preconditions | Input, identity and nonempty checks passed |
| Inputs | Source commit, desired digest and actual content |
| Outputs and postconditions | Skip PATCH and enter Idle after recording verification |
| Error handling | Local persistence failure enters Retrying without advancing success time |
| Acceptance criteria | [RM-AC-012](#rm-ac-012) |

**Business rules**

Changes to commit alone, list order or unrelated fields require no write. Compare actual project content every run even if prior commit or digest matches.

<a id="rm-project-004"></a>

#### 3.5.4 Distinguish conflicts from denied access

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PROJECT-004` |
| Actors | Sync service and project administrators |
| Trigger | PATCH returns 409 or 403 |
| Preconditions | UID and version pinned |
| Inputs | Response status and reread identity and version |
| Outputs and postconditions | Retrying for concurrency and Blocked for confirmed denial |
| Error handling | Delay on timeout or rate limiting during verification without inferring revocation |
| Acceptance criteria | [RM-AC-013](#rm-ac-013) |

**Business rules**

Requeue after 409. On 403 issue at most one anonymous GET without token refresh. Recompute if the same instance changed version. Treat unchanged version as denial. Stop on replacement. Never put a newer version in an old patch.

<a id="rm-project-005"></a>

#### 3.5.5 Verify uncertain writes

| Property | Specification |
| --- | --- |
| Feature ID | `RM-PROJECT-005` |
| Actors | Sync service |
| Trigger | PATCH disconnects, returns malformed data or unexpected content |
| Preconditions | Expected identity and target content known |
| Inputs | One anonymous Project read, original UID, template and complete list |
| Outputs and postconditions | Confirm only matching identity and content. Otherwise end the attempt and classify recovery. |
| Error handling | An identical list on a replacement never confirms the old write |
| Acceptance criteria | [RM-AC-014](#rm-ac-014) |

**Business rules**

Verify name, UID, deletion marker, template and normalized list. Readback can confirm applied writes after response loss. If uncertain, reread source and project next run to preserve subsequent edits.

### 3.6 Machine authentication

<a id="rm-auth-001"></a>

#### 3.6.1 Exchange and rotate service tokens

| Property | Specification |
| --- | --- |
| Feature ID | `RM-AUTH-001` |
| Actors | Operators and sync service |
| Trigger | Prepare Project write |
| Preconditions | Global service machine credential file configured |
| Inputs | Credential contents, cached token and expiry |
| Outputs and postconditions | Short-lived Bearer token shared across bindings |
| Error handling | Unreadable or invalid credentials block writes. Never reuse a rejected token after exchange failure. |
| Acceptance criteria | [RM-AC-015](#rm-ac-015) |

**Business rules**

Read credentials and compare digests before each write. Exchange on change or early refresh. Concurrent callers share an in-flight exchange. An explicit PATCH 401 permits one refresh and retry with identical body and preconditions.

### 3.7 Status and recovery

<a id="rm-ops-001"></a>

#### 3.7.1 Inspect binding status

| Property | Specification |
| --- | --- |
| Feature ID | `RM-OPS-001` |
| Actors | Deployment user |
| Trigger | Invoke `status --binding <name>` |
| Preconditions | Service running and binding configured |
| Inputs | Binding name |
| Outputs and postconditions | Phase, last success, source commit, digest, counts and errors |
| Error handling | Report connection failure without presenting old files as live status |
| Acceptance criteria | [RM-AC-016](#rm-ac-016) |

**Business rules**

The plugin owns runtime state. Success fields describe the last confirmed sync. Change counts may describe a failed attempt. Status queries neither enqueue work nor modify Project.status.

<a id="rm-ops-002"></a>

#### 3.7.2 Checkpoint and resume

| Property | Specification |
| --- | --- |
| Feature ID | `RM-OPS-002` |
| Actors | Operators |
| Trigger | Sync completion, checkpoint failure or restart |
| Preconditions | Exclusive data directory |
| Inputs | Binding record, configuration digest and outcome |
| Outputs and postconditions | Atomically replace each binding record and recheck source and project on restart |
| Error handling | Enter Retrying and preserve prior confirmation on persistence failure without reverting applied changes |
| Acceptance criteria | [RM-AC-017](#rm-ac-017) |

**Business rules**

On startup reuse records matching both binding name and configuration digest and reset phase to Queued. Checkpoints contain neither full projects nor replayable patches. If content already matches, record success only.

<a id="rm-ops-003"></a>

#### 3.7.3 Classify retries and isolate failures

| Property | Specification |
| --- | --- |
| Feature ID | `RM-OPS-003` |
| Actors | Operators and sync service |
| Trigger | Recoverable failure or safety check blocks writing |
| Preconditions | Service active |
| Inputs | Failure type, accumulated retries, Retry-After and period |
| Outputs and postconditions | Back off transient failures and revisit blocked items periodically or manually |
| Error handling | Honor longer valid server delays even with new triggers |
| Acceptance criteria | [RM-AC-018](#rm-ac-018) |

**Business rules**

Apply independent backoff for network failures, throttling and retryable service errors. Configuration, authorization, manifest and capacity issues block the affected binding. Recompute from fresh inputs after repair.

<a id="rm-ops-004"></a>

#### 3.7.4 Monitor and shut down safely

| Property | Specification |
| --- | --- |
| Feature ID | `RM-OPS-004` |
| Actors | Operators and monitoring |
| Trigger | Probes, metrics or shutdown signal |
| Preconditions | Service started |
| Inputs | Lifecycle, binding counters and last success |
| Outputs and postconditions | Liveness, readiness and binding metrics. Cancel work and drain workers on shutdown. |
| Error handling | 503 while unready. A blocked binding does not clear service readiness. |
| Acceptance criteria | [RM-AC-019](#rm-ac-019) |

**Business rules**

Track last success, failures and wait time per binding. Clear readiness and cancel requests on shutdown. Interrupted PATCH operations may have succeeded. Verify on restart.

## 4. Interface specification

### 4.1 External interfaces

Invoke `release-management`. Omitting the subcommand selects `serve`. All commands accept `--config` for configuration, defaulting to `/etc/release-management/config.yaml`.

| Command | Requirements | Result and side effects |
| --- | --- | --- |
| `serve` | Rejects `--binding` and requires exclusive storage | Start all bindings and synchronize, potentially updating projects |
| `plan --binding <name>` | Running service or exclusive directory access | JSON diff and safety decision. May refresh cache without writing projects. |
| `sync --binding <name>` | Service running | `queued=true` confirms admission. Check status separately for completion. |
| `status --binding <name>` | Service running | Current state and latest outcome without triggering synchronization |

Local exit codes are 0 for success or queueing, 1 for execution or connection failure and 2 for invalid arguments, configuration or safety rejection. Review preview exit code, `plan.blocked`, both templates and `difference.changes` together.

| HTTP endpoint | Purpose | Evaluation |
| --- | --- | --- |
| `GET /healthz` | Process liveness | 200 if handler responds |
| `GET /readyz` | Readiness | 200 when accepting work, otherwise 503 |
| `GET /metrics` | Binding metrics | Attempts, failures, last success and cumulative duration |

The listener exposes no remote project mutation endpoint or Webhook route.

### 4.2 Internal interfaces

The running service provides local HTTP control via `dataDir/control.sock`. Commands select configured bindings only. Requests cannot override sources, credentials or candidates.

| Destination | Method and path | Contract |
| --- | --- | --- |
| Local control channel | `POST /plan` | JSON field `binding`, returns preview or error |
| Local control channel | `POST /sync` | JSON field `binding`, 202 when queued |
| Local control channel | `GET /status?binding={name}` | Current binding information |
| Gateway | `GET /apis/ebs/v1/projects/{project}` | Read full project anonymously for comparison and verification |
| Gateway | `POST /auth/machine-token` | HTTP Basic machine credentials with body `{}` |
| Gateway | `PATCH /apis/ebs/v1/projects/{project}` | Bearer token and `application/merge-patch+json` to update managed fields |

### 4.3 Interface constraints

This example connects package entries, template and write preconditions. The directory containing `demo-a` specifies `packageRef` while `demo-b` inherits the project default ref. Use the UID and version from this run.

```json
{
  "metadata": {
    "uid": "11111111-2222-4333-8444-555555555555",
    "resourceVersion": "42"
  },
  "spec": {
    "packageURLTemplate": "https://atomgit.com/src-openeuler/{name}.git",
    "packageRepos": [
      {"name": "demo-a", "ref": "refs/heads/main"},
      {"name": "demo-b"}
    ]
  }
}
```

- Replace the entire `packageRepos` array. This example removes all existing packages absent from the request.
- Preview returns `sourceCommit`, `projectUID`, `resourceVersion`, `contentDigest`, old and new templates and differences. Sync rereads both sides before acting.
- Issue at most one logical write per run. Only an explicit 401 permits one identical retry after authentication. Verify conflicts or uncertain results and recalculate next run.

## 5. Capabilities and limits

### 5.1 Supported features

| Scope | Support |
| --- | --- |
| Manifest format | Built-in openEuler parser. Top-level object contains a `packages` array of objects with valid `name` strings. |
| Package names | Case sensitive. Start with ASCII alphanumeric and continue with ASCII alphanumerics, underscores, periods, plus signs or hyphens. |
| Sources and directories | Combine explicit relative directories from one source without inferring relationships from release names |
| Refs | Resolve a full source ref to a 40-character lowercase hexadecimal SHA-1 commit ID. Configure package refs separately without generating commitID. |
| Replacement safeguards | Always block empty candidates. No removal threshold or three-way merge of manual edits. |
| Operating mode | One active instance, periodic checks and local commands. No election, Webhooks, package exclusions or separate per-binding accounts. |

### 5.2 Capacity and limits

| Parameter or limit | Default or maximum |
| --- | --- |
| `dataDir`, `listen` | `/var/lib/release-management`, `:8080` |
| `pollInterval`, `workers` | 10 minutes plus up to 10% jitter. Default concurrency 2 shared by preview and sync. |
| Source, binding and target names | 63 characters each. Source and binding names unique within their respective namespaces. |
| Configuration and individual manifests | 8 MiB each |
| Manifest input per run | 1000 files, 32 MiB total and 100000 entries before deduplication |
| YAML document | Depth 64, 200000 nodes. No aliases, duplicate keys or multiple documents. |
| Sync and preview | 5 minutes including slot wait. Git network operations share 2 minutes. |
| Gateway requests | 30 seconds per HTTP request without redirects |
| Transient backoff | Double from 5 seconds up to 5 minutes after jitter. Honor longer valid server delays. |
| Local control | 1 second connection timeout, 6 minute HTTP timeout and 4096 bytes per POST body |
| Machine credentials and tokens | 64 KiB credential file and token lifetime of 300 to 86400 seconds |
| Shutdown | 10 seconds for HTTP shutdown, then wait for binding workers |

The plugin imposes no separate byte cap on full Projects or patches. Gateway and API Server can still reject content that meets parsing limits.

### 5.3 Compatibility requirements

Restart after configuration changes. Legacy `maxProjectBytes` fails validation. Check sample settings, machine permissions and project field support before upgrade. Retain storage and avoid overlapping writers.

Disabling a binding stops maintenance without restoring earlier content. To roll back, correct the ref, directories or rules, preview and sync. Disable the binding before an authorized maintainer clears the package list.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Outcome | Recovery condition |
| --- | --- | --- |
| Transient DNS or Git failure | Retrying without using stale cache | Fetch again after backoff |
| Missing ref or directory or conflicting manifests | Blocked without partial application | Repair source or settings and recheck |
| Missing or deleting project or empty candidates | Blocked without creating or clearing projects | Target and input pass safeguards |
| PATCH 401 | Refresh once then block on repeated denial | Verify machine account and credentials |
| PATCH 403 | One anonymous GET distinguishes version change, replacement and denial | Recalculate after changes or repair permissions |
| PATCH 409 | Retrying, discard previous version and patch | Read latest source and project next run |
| 429 or retryable 503 | Back off and honor valid `Retry-After` | Throttling ends or service recovers |
| 413 or 502 explicitly reporting oversized object | Blocked without truncation | Check full size and server limits |
| 422 field validation error | Blocked with field diagnostics | Correct inputs and recheck |
| Lost or unexpected write response | Reread without recording unconfirmed success | Verify template and list on the same instance |
| Project updated but checkpoint failed | Retrying with previous success preserved | Restore storage and compare actual project |

### 6.2 Recovery behavior

| Local phase | Meaning | Next action |
| --- | --- | --- |
| `Queued` | Initial or current execution wait | Acquire binding lock and slot |
| `Syncing` | Reading, calculating, updating or confirming | Transition according to outcome |
| `Idle` | Confirmed and recorded success including unchanged runs | Wait for next check |
| `Retrying` | Transient failure awaiting retry | Recalculate after backoff |
| `Blocked` | Unsuitable inputs, permissions, capacity or target | Recheck periodically or manually |

Acceptance of `sync` does not imply `status` immediately becomes Queued. Check `updatedAt`, `attempts`, `lastSuccess` and source commit to distinguish previous Idle from current completion.

Local `repositories/{source}/` stores source cache and `bindings/{binding}.json` holds binding records. Always use current inputs after restart regardless of record availability. Never replay pre-shutdown requests after source movement, project replacement or record expiry.

## 7. Security and permissions

### 7.1 Authentication

Global `machineCredentialFile` provides `clientID` and `clientSecret` to obtain short-lived tokens for the `type=service` machine account. Long-lived credentials only authorize exchanges. Anonymous reads omit Authorization. All bindings share an in-memory cache. Refresh before the next write within `min(5 minutes, lifetime / 5)` of expiry.

Mount credentials as read-only Secrets and rotate atomically. Use HTTPS across untrusted networks and configure private CAs through `gatewayCAFile`. Certificate verification cannot be disabled.

### 7.2 Permission matrix

| Principal | Allowed operations | Scope restrictions |
| --- | --- | --- |
| Deployment user | Configure bindings, run, preview, trigger and inspect | Local filesystem permissions with mode 0600 on `control.sock` |
| Anonymous plugin requests | Read full projects | Configured targets only. No machine token fallback on failure. |
| Service machine account | Update managed projects | `projects` must cover targets. Only `projects:update` is required without build creation or abort permissions. |
| Git subprocess | Read configured sources | HTTP(S) only. Disable redirects, environment proxies and recursive submodule fetching. |

`dataDir/.lock` excludes a second writer in one directory. Separate directories can still target the same project. Assign disjoint targets and use separate configurations and directories for different identities.

Reject embedded credentials, queries and fragments in source URLs. Restricted network resolution is denied by default. Enable `allowPrivateNetwork` per trusted private source. Use validated DNS results for that run.

### 7.3 Auditing

Correlate by binding, project, source commit, digest and time. Log outcome, duration and change counts without persistent credentials, Authorization, complete patches or lists. Inspect detailed changes through local preview.

Metrics use `binding` labels and the `release_management_` prefix. `attempts_total` and `failures_total` track execution counts, `last_success_timestamp_seconds` tracks last confirmation and `queue_seconds_total` and `duration_seconds_total` accumulate queue and processing durations respectively. Alert per binding on prolonged staleness or repeated failures.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare a controlled upstream, two test projects, restricted service account and isolated storage. Record standalone previews before allowing replacement and starting the service. Use controlled fixtures for permissions, throttling, lost responses and persistence faults.

Record source commit, target UID and version, anonymous GET and authenticated PATCH counts, template, package list, state and checkpoint. Verify unmanaged fields and existing builds remain unchanged. Record actual outcomes separately.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="rm-ac-001"></a>RM-AC-001 | [RM-CONFIG-001](#rm-config-001) | Start with minimal settings, unknown fields and Webhooks enabled separately | Defaults apply first. Invalid configurations never sync. |
| <a id="rm-ac-002"></a>RM-AC-002 | [RM-CONFIG-002](#rm-config-002) | Share one source across projects, duplicate a target and place a placeholder in the hostname | Only sharing succeeds |
| <a id="rm-ac-003"></a>RM-AC-003 | [RM-TRIGGER-001](#rm-trigger-001) | Start with prior success and manually add an unlisted package without changing upstream | Startup rechecks. Next cycle removes drift. |
| <a id="rm-ac-004"></a>RM-AC-004 | [RM-TRIGGER-002](#rm-trigger-002) | Pause a write, trigger three times and advance the source before resuming | No parallel writes. One follow-up uses latest source. Command success can precede update. |
| <a id="rm-ac-005"></a>RM-AC-005 | [RM-SOURCE-001](#rm-source-001) | Move the upstream branch between reads of two directories | Both use the pinned commit. Next run resolves the new commit. |
| <a id="rm-ac-006"></a>RM-AC-006 | [RM-SOURCE-002](#rm-source-002) | Include direct, unrelated and nested files then add duplicate keys or symlinks elsewhere | Read direct matches only. Invalid input blocks the entire write. |
| <a id="rm-ac-007"></a>RM-AC-007 | [RM-SOURCE-003](#rm-source-003) | Duplicate a package across directories with equal then different refs. Test missing default. | Deduplicate equal entries and reject conflicts or missing defaults |
| <a id="rm-ac-008"></a>RM-AC-008 | [RM-PLAN-001](#rm-plan-001) | Change A,B to B,C and change B's ref. Then change only the template. | One addition, removal and edit. Template alone changes digest and requires writing. |
| <a id="rm-ac-009"></a>RM-AC-009 | [RM-PLAN-002](#rm-plan-002) | Preview mass deletion offline then preview an empty array. Inspect project and success record. | Nonempty changes visible, empty blocked. Neither advances success or writes. |
| <a id="rm-ac-010"></a>RM-AC-010 | [RM-PROJECT-001](#rm-project-001) | Read missing, deleting and recreated projects | No creation or write for the first two. Recompute with replacement UID and version. |
| <a id="rm-ac-011"></a>RM-AC-011 | [RM-PROJECT-002](#rm-project-002) | Update a project with custom URLs, manual packages and unrelated fields. Inspect existing Snapshot. | Both fields change together. Other fields and snapshots persist. No Build created. |
| <a id="rm-ac-012"></a>RM-AC-012 | [RM-PROJECT-003](#rm-project-003) | Change manifest dates and order only | New sourceCommit confirmed with same contentDigest and no project write |
| <a id="rm-ac-013"></a>RM-AC-013 | [RM-PROJECT-004](#rm-project-004) | Count patches on 409 and 403 with changed or unchanged version | First two recompute next run. Unchanged 403 blocks. No immediate resend. |
| <a id="rm-ac-014"></a>RM-AC-014 | [RM-PROJECT-005](#rm-project-005) | Lose an applied response and return matching content, different template or replacement | Only matching original instance confirms success |
| <a id="rm-ac-015"></a>RM-AC-015 | [RM-AUTH-001](#rm-auth-001) | Write concurrently to two projects, rotate credentials atomically and write again. Test two consecutive 401s. | Shared exchange, new credentials after rotation and blocked writes after repeated denial |
| <a id="rm-ac-016"></a>RM-AC-016 | [RM-OPS-001](#rm-ops-001) | Invalidate manifests after success and query twice | Blocked with current error and previous success. Queries trigger no runs. |
| <a id="rm-ac-017"></a>RM-AC-017 | [RM-OPS-002](#rm-ops-002) | Fail checkpoint after update, restore storage and restart with unchanged source | Success time stays unchanged until verification repairs the record without another PATCH |
| <a id="rm-ac-018"></a>RM-AC-018 | [RM-OPS-003](#rm-ops-003) | Throttle one binding with 429 and delay, repeatedly trigger it and let another run | No early retry. Other binding completes. Throttled binding resumes after recovery. |
| <a id="rm-ac-019"></a>RM-AC-019 | [RM-OPS-004](#rm-ops-004) | Block one binding, inspect monitoring and restart while another writes | Status and metrics expose blockage without losing readiness. Restart checks actual project before writing. |

## 9. References

- [Release Management design](../design/release-management.md)
- [Plugin operations guide](../../../backend/release-management/README.md)
- [Example binding configuration](../../../backend/release-management/config.example.yaml)
- [Gateway functional specification](ebs-gateway.md)
- [API Server functional specification](ebs-apiserver.md)
- [Build Controller design](../design/controller-manager~build-controller.md)
- [Project data model](../design/data-models.md)
