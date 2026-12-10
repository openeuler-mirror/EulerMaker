# Release Management Package Synchronization Plugin Design

[中文](../../zh/design/release-management.md) | English

## 1. Role, Goals, and Non-goals

`release-management` is an independent plugin that extracts package lists from a distribution management repository and updates `Project.spec.packageRepos` through Gateway, keeping distribution manifest formats out of EulerMaker core components. Periodic synchronization and MachineAccount Service Token authentication are implemented in `backend/release-management`. Project GET is deliberately anonymous; PATCH uses a short-lived Token exchanged with machine credentials. Webhook remains disabled.

The plugin has a built-in openEuler parser for the [release-management repository](https://atomgit.com/openeuler/release-management). All bindings use the same rules; no parser selection is required. In this document, the component name refers to the EulerMaker plugin and “upstream manifest repository” refers to its data source. They are deployed and maintained independently.

For example, `openEuler-24.03-LTS-Next:everything` can explicitly combine:

- `openEuler-22.03-LTS-Next/baseos`
- `openEuler-24.03-LTS-Next/everything-exclude-baseos`

Configuration defines this combination. The plugin does not infer directories from version names or require all directories to belong to one version.

Current scope and non-goals:

- A single-instance service with startup synchronization, periodic checks, and local preview/trigger commands.
- Webhook is disabled by default; integration awaits a verified delivery contract and is not required for synchronization or recovery.
- Each binding manages the complete package list of one existing Project. It does not create Projects.
- Synchronization changes project configuration only. It creates no Builds and changes no existing Snapshot, BuildInfo, Job, or build result.
- No new API resource types or direct ES/etcd access. Gateway does not fetch Git, parse manifests, or run the synchronization queue.
- No multi-replica leader election, three-way merge of manual and automated lists, generic workflow engine, or source mirror service.

## 2. Component Boundaries and Call Flow

```text
Startup / periodic check / manual trigger (future Webhook integration)
                         |
release-management: resolve source ref -> pin commit -> read/merge manifests -> diff
                         | HTTP(S): anonymous GET; Service Token for PATCH
Gateway: machine identity, service authorization, PATCH fields and candidate validation
                         | existing internal connection
API Server: Project validation, resourceVersion concurrency control, persistence
                         |
Later Build-to-Snapshot creation reads the updated Project
```

| Component | Responsibility |
| --- | --- |
| release-management | Source bindings, Git sync, parsing, normalization, empty-list protection, queues/retries, synchronization records |
| Gateway | Machine Token exchange and service authorization through existing resource routes; no openEuler-specific logic |
| API Server | Existing Project create/update validation and storage; no validation bypass for the plugin |
| Build/Snapshot Controller | Continue consuming Project/Snapshot without knowledge of the plugin or Webhook |

Future callbacks have two steps: the Git platform notifies the plugin of a possible change, then the plugin writes through the existing Project API. Gateway adds no dedicated callback route. Callback bodies cannot directly select a Project, repository/download URL, or package list.

### 2.1 Key Design Decisions

| Decision | Choice and rationale | Cost or limitation |
| --- | --- | --- |
| Independent plugin | Keep Git and openEuler manifest semantics outside Gateway while reusing Project APIs | Separate deployment, configuration, and monitoring |
| Complete-list ownership | Replace normalized packageRepos, including upstream removals | No manual per-package overrides; plan before enabling |
| Pinned source commit | Read all directories from one commit per cycle | Pins manifest input only; never use the manifest commit as a package commitID |
| Periodic convergence | Startup/periodic scans discover changes; commands reuse the queue | Detection includes polling, queue, and backoff latency; no real-time guarantee |
| One active writer | Serialize each binding, lock source repositories, and lock the state directory | Multiple instances cannot manage the same Project; version checks are not leader election |
| Write confirmation | UID/version preconditions and GET confirmation for unknown outcomes | Local records and Project are not one transaction; recovery must recheck |

### 2.2 State and Data Ownership

| Data | Authority | Plugin boundary |
| --- | --- | --- |
| Source URL/ref, directories, generation rules | Deployment configuration | Loaded on restart; external triggers cannot override |
| Manifest files | This cycle's resolved source commit | Fixed reads within a cycle; file contents are not executable instructions |
| Current Project identity/configuration | Existing Project returned by Gateway GET | UID/resourceVersion constrain this cycle only; preserve other fields |
| Desired packageRepos | Complete normalized manifest/binding result | Only business field the plugin writes; reject empty results |
| Latest synchronization record | Binding record in dataDir | Audit/recovery hint, not a substitute for server state |
| MachineAccount authorization | Current Gateway/API Server account state | Local bindings cannot expand permissions; Tokens are memory-only |

### 2.3 Code Organization

```text
backend/release-management/
  cmd/main.go               # Command entry point
  cmd/app/command.go        # serve, plan, sync, status wiring
  pkg/syncer/config.go      # Configuration model and validation
  pkg/syncer/adapter.go     # Manifest parsing, list generation, and differences
  pkg/syncer/git.go         # Restricted Git access and pinned-commit reads
  pkg/syncer/client.go      # Project GET/PATCH and response classification
  pkg/syncer/token.go       # Credential reads, Token exchange, and cache
  pkg/syncer/engine.go      # Scheduling, synchronization, confirmation, records
  pkg/syncer/server.go      # Process lock, local control channel, probes, metrics
```

## 3. Configuration and Bindings

Mount configuration separately from credentials. Configuration changes require restart. Validate the entire configuration before startup; do not start with only the valid subset.

```yaml
gatewayURL: http://ebs-gateway:8080
machineCredentialFile: /etc/release-management/secrets/machine-credential.json
dataDir: /var/lib/release-management
listen: :8080
pollInterval: 10m
workers: 2
webhook:
  enabled: false

sources:
  - name: openeuler-release
    repository: https://atomgit.com/openeuler/release-management.git
    ref: refs/heads/master
    allowPrivateNetwork: false

bindings:
  - name: oe2403-next-everything
    project: openeuler-24-03-lts-next
    source: openeuler-release
    paths:
      - directory: openEuler-22.03-LTS-Next/baseos
      - directory: openEuler-24.03-LTS-Next/everything-exclude-baseos
    packageURLTemplate: https://atomgit.com/src-openeuler/{name}.git
```

- Source and binding names are unique, and a Project name has only one binding. Configure the Project name, not a fixed UID. A recreated same-name Project may be synchronized in the next cycle, subject to Gateway authorization for the current caller.
- A binding references one source. Different refs of the same repository require different sources; cross-repository versions are not merged.
- Source ref must be a full `refs/...` reference, resolved to a commit every cycle before reading. Never read a floating worktree directly.
- `paths` is a nonempty directory list. Require canonical repository-relative paths; reject absolute paths, `..`, symlinks, and submodules.
- Read only immediate regular `.yaml`/`.yml` children, sorted by path, without implicit recursion. Missing directories or directories without manifest files are errors.
- `packageURLTemplate` is an operator-configured HTTP(S) repository URL template permitting only `{name}`. Encode each package name as one path segment.
- A path may set `packageRef: refs/heads/...` to explicitly override build refs for its packages. Otherwise leave PackageRepo.ref empty to use Project.defaultRef. If both are absent, stop rather than guess a default branch.
- workers must be positive. Different bindings may run concurrently; each binding remains serial.
- `webhook.enabled` defaults to false. Notification integration is unimplemented; true fails startup validation rather than being silently ignored. Keys, listener, and authentication settings are deferred until integration and are not prerequisites for periodic synchronization.
- `listen` defaults to `:8080` for internal probes and metrics. Source `allowPrivateNetwork` defaults to false; trusted internal manifest sources require explicit opt-in. This does not affect internal Gateway access. Operators configure source addresses, CAs, and machine credential files.

Manifest repository ref, manifest directory, and package build ref are independent. The source commit is for manifest provenance only and must never populate a package `commitID`. YAML `source_dir` and `destination_dir` do not automatically map to PackageRepo.ref. A baseos manifest's source branch may differ from the project's build branch; Project.defaultRef or packageRef must decide explicitly.

## 4. Manifest Parsing and List Ownership

### 4.1 Built-in openEuler Manifest Parser

Input is a single YAML document with an object root and a `packages` array. Each entry is an object with a nonempty string `name`. Fields such as `source_dir`, `destination_dir`, `obs_from`, `obs_to`, and `date` are allowed but are not execution instructions and do not affect generation. Reject duplicate YAML keys, multiple documents, and malformed entries; never silently skip bad files or entries.

Transformation order:

1. Read and fully parse every configured manifest from the same pinned commit.
2. Generate PackageRepo from name, the URL template, and path.packageRef.
3. Merge by case-sensitive name. Deduplicate identical complete entries; report conflicts for differing URL/ref/commitID. Directory order never determines precedence; all input conflicts are errors.
4. Sort by name, normalize optional fields, validate the complete candidate list, and calculate a SHA-256 content digest.

The candidate list comes entirely from configured manifest directories. There is no per-package exclusion, addition, or override entry point. URLs come from the template; refs come from path.packageRef or remain empty; no commitID is generated. Change package scope through upstream manifests or selected directories.

Synchronization omits package-level URLs and atomically writes the binding's `packageURLTemplate` with the package list. Build Controller expands URLs when creating Snapshot. Plan reports the previous and desired templates; digests and success confirmation include the template, and template-only changes trigger a write.

The digest covers the desired packageURLTemplate and normalized PackageRepo contents, excluding time, synchronization count, or Webhook delivery ID. If the source commit changes but neither template nor list changes, update only the plugin record without writing Project.

### 4.2 Authoritative Synchronization Scope

Once enabled, the plugin owns `spec.packageRepos` and `spec.packageURLTemplate` and replaces the entire array, including removal of packages deleted upstream. It neither merges manually added Project packages nor preserves manual URL/ref/commitID edits.

Before first enablement, preview differences and confirm acceptance of manual configuration replacement. Projects requiring per-package customization should not enable a binding. This is a deployment prerequisite: run plan, obtain human confirmation, then start the service. The implementation stores no preview approval and has no runtime approval gate.

A plan is not an applicable transaction. If the source ref or Project changes afterward, startup synchronization rereads inputs, recalculates differences, and reapplies safeguards; the actual write need not equal the preview. Repeat preview before restarting with new bindings or changed sources, directories, or URL/ref generation rules.

The plugin does not change Project distro, buildArches, defaultRef, buildPayload, bootstrapRepos, labels, annotations, or status. Added/removed items are determined from old/new name sets; URL/ref/commitID changes appear separately as modifications.

Safeguards:

- Always reject automatic application of an empty candidate list. To clear a list, disable the binding and let the owner act manually.
- No removal count or percentage limit. A nonempty candidate passing other checks may fully replace the old list.
- All updates still satisfy input-size, complete-object capacity, and API validation requirements regardless of removal volume.

## 5. Synchronization Flow and Plugin Interfaces

### 5.1 Triggers

Enqueue all valid bindings at startup. Periodic checks default to every 10 minutes plus random jitter of at most 10% of the interval. No Webhook route is registered; requests to it return 404. Periodic checks independently recover from source changes, restart, and configuration drift.

| Endpoint | Behavior |
| --- | --- |
| `GET /healthz` | Process liveness |
| `GET /readyz` | Valid configuration, usable state directory, and started background workers |
| `GET /metrics` | Binding sync counts, latest success, cumulative queue/execution duration |

Webhook remains unimplemented; see [Appendix A](#appendix-a-future-webhook-contract-not-implemented).

Local commands:

- `release-management plan --binding <name>`: produce differences and safeguard decisions without writing Project or advancing the success checkpoint.
- `release-management sync --binding <name>`: enqueue the same synchronization flow in the running service through its restricted local channel.
- `release-management status --binding <name>`: read current binding state and latest result without triggering work.

Manual triggers must not start a second independent writer. Use a Unix socket accessible only to the deployment user, not a public management API. Its path is `dataDir/control.sock`, mode 0600. With the service running, all three commands use this channel. Plan and background sync share binding serialization and source locks. Plan may update Git cache, but writes neither Project nor success records.

Without a running service, standalone plan must first obtain the state-directory process lock and still must not synchronize automatically. Socket connection failure alone does not allow bypassing the lock. Offline sync/status fail rather than starting a service or presenting stale records as current state.

The channel uses HTTP over Unix socket: `POST /plan`, `POST /sync`, and `GET /status`, with binding in JSON or query parameters. Clients cannot supply repository URLs, credentials, or candidate lists. JSON plan responses include source commit, Project UID, resourceVersion, differences, and safeguard decisions; sync returns enqueue acknowledgment; status returns current state and latest result.

Exit codes: 0 for completed operation or successful enqueue; 1 for execution failure; 2 for invalid configuration/arguments or a safeguard-blocked plan. Successful sync submission does not mean Project is updated; confirm through status. Plan output is for local review, not ordinary service logs.

### 5.2 Synchronization States

Idle, Queued, Syncing, Retrying, and Blocked are internal runtime states, not new EBS API objects. A periodic/manual trigger during execution retains a dirty signal for another check of the latest source after this cycle. Triggers do not accumulate separate tasks. Future Webhooks reuse this mechanism.

Inspect state and latest results through local status, structured logs, and metrics, without exposing credentials or complete package bodies.

| State | Meaning | Next action |
| --- | --- | --- |
| Queued | Initial verification pending or waiting for binding lock/execution slot | Enter Syncing after acquisition |
| Syncing | Reading source, calculating differences, confirming results | Success → Idle; classified failure → Retrying/Blocked |
| Idle | Cycle completed successfully, including unchanged lists | Wait for another trigger; not a permanent terminal state |
| Retrying | Transient failure or local record write failure | Back off, reread, and recalculate; do not replay old requests |
| Blocked | Input, permission, target, or capacity prevents synchronization | Preserve old list and recheck on periodic/manual triggers |

These phases are plugin records, not Project.status. Enqueue coalesces wake signals and does not immediately set Queued; that state is set when a real cycle starts waiting for execution rights. Advance success records only after Project confirmation and successful local persistence.

### 5.3 Processing Order per Cycle

1. Acquire the binding's exclusive execution right; fetch the configured source ref, resolve commit C, and record the cycle's configuration digest.
2. GET Project by configured name. Validate matching name, nonempty UID/resourceVersion, and no deletion. Pin UID U and version V for this cycle and read defaultRef. NotFound never creates a Project.
3. Read C, generate complete list L, and compare normalized current packageRepos. Any failure prevents writing.
4. Stop for an empty candidate. If both template and list match, record verified C and digest; otherwise compute differences and build the PATCH.
5. PATCH with U, V, the desired template, and L. Record success only if the response matches U and its template matches the binding and its list is semantically equal to L.
6. For unknown outcomes such as timeout/disconnection, confirm with GET. Name and UID must match this cycle, the object must not be deleting, and both template and list must match the desired values. Changed UID cannot confirm the old write even if lists match; reread/recalculate next cycle.
7. After a version conflict, GET, regenerate/compare, and repeat safeguards. Never substitute a new resourceVersion into an old request. Re-resolve the source ref next cycle; retain no indefinitely replayable PATCH.

Except for one authentication recovery after an explicit 401, attempt at most one write per cycle; later retries requeue. Restart also rereads source and Project before deciding whether to update. One binding has one writer and cannot submit two desired lists concurrently. Source changes during a cycle converge in the next one.

UID constrains only this cycle's write/confirmation, not configuration or earlier checkpoints. Recreated same-name Projects undergo fresh differences and empty-list protection. If another system owns packageRepos too, convergence is not guaranteed; disable one writer.

Existing Snapshots remain unchanged. A Build whose Snapshot has not yet been created may read the updated Project. The plugin does not pin the manifest version at Build creation; that requires a separate build-input protocol extension.

## 6. Project Update Contract

### 6.1 Authentication and Permissions

Use a `type=service` MachineAccount, without storing user passwords, automatically logging in through OAuth, or impersonating the owner. Follow the [Gateway machine-account contract](ebs-gateway.md#machine-token). Admin creates the account; apiserver validates credentials.

Gateway authorizes against current project scope and operations. Account `projects` must cover every binding; minimum permission is `projects:update`, without `builds:create`, `builds:abort`, or read permission. A standalone `*` scope is supported, but named projects narrow access.

```yaml
spec:
  type: service
  projects:
    - openeuler-24-03-lts-next
  permissions:
    - projects:update
```

The plugin writes only bound packageRepos and packageURLTemplate and calls no Build API. However, `projects:update` permits updates to the Project main resource, not only the package list. Local bindings and the plugin's restricted payload are not a server-side field security boundary. Give credentials only to trusted internal services. Gateway retains owner, server-metadata, version, and gate-label protections; no packageRepos-specific permission is introduced.

Global `machineCredentialFile` points to a read-only Secret. All bindings share one account, with no binding-level override. Different identities require separate instances managing different Projects. Credential contents:

```json
{"clientID":"release-management","clientSecret":"base64url-encoded-random-secret"}
```

Send `{}` to `POST /auth/machine-token` with these HTTP Basic credentials to receive accessToken, tokenType=Bearer, and expiresIn. GET Project omits Authorization. PATCH carries only the Bearer Token, never the long-lived secret. Anonymous GET is deliberate, not fallback after authentication failure.

Both exchange and resource requests use configured Gateway HTTP(S), with redirects prohibited. Trusted internal networks may use HTTP, transmitting credentials/Tokens in plaintext; public or untrusted networks require HTTPS. HTTPS verifies system CAs by default; gatewayCAFile supplies a private CA. There is no certificate-verification bypass.

Exchange responses require a nonempty Token, Bearer type, and integer TTL of 300–86400 seconds. Malformed responses are upstream failures requiring backoff. Do not parse unverified JWTs to expand permissions/lifetime or cache an error response as a Token.

Tokens remain in memory. Conservatively derive monotonic expiry from request start and expiresIn. Once within `min(5m, TTL/5)` of expiry, refresh before the next write without a separate refresh thread. All bindings share one concurrency-safe cache and one exchange at a time; waiters can cancel.

Reread credentials before each write and 401 recovery, using a digest to detect changes. Operators can atomically replace the Secret; recreated accounts require a new secret. Refresh failure stops this write and blocks or backs off by classification, rather than sending the old Token. Invalidate a rejected Token only if it is still current, so concurrent failures cannot clear a newly refreshed Token.

An explicit PATCH 401 means Gateway has not forwarded the write. Force at most one refresh and retry the same body with unchanged UID/version preconditions. A second 401 invalidates the currently rejected Token and enters Blocked. A 403 never refreshes; follow section 6.2 for concurrency verification.

GET does not exchange Tokens; 401/403 are access failures. Network errors/5xx do not directly replay PATCH: confirm outcomes and recalculate next cycle. Respect Retry-After for 429 and jittered backoff for network/retryable 5xx; periodic triggers cannot bypass backoff.

Unreadable/malformed credentials block writes until periodic/manual rechecks; never downgrade PATCH to anonymous. Anonymous plan/GET does not read credentials, and sync with unchanged template and list needs no Token. Reject ownerTokenFile. Credential files are strict JSON containing only clientID/clientSecret: reject duplicate/unknown fields, oversized content, invalid account names, or invalid secrets without echoing file contents. Token renewal does not grant update rights; Gateway always checks current authorization.

### 6.2 Resource Calls

Other than `POST /auth/machine-token`, call only these resource routes, never Project create/delete/status or any Build write API:

| Method and path | Purpose |
| --- | --- |
| `GET /apis/ebs/v1/projects/{project}` | Anonymous full-object read for identity and differences |
| `PATCH /apis/ebs/v1/projects/{project}` | Atomically update packageURLTemplate and packageRepos through JSON Merge Patch |

Example:

```http
PATCH /apis/ebs/v1/projects/openeuler-24-03-lts-next
Authorization: Bearer <service-token>
Content-Type: application/merge-patch+json

{
  "metadata": {
    "uid": "<Project UID from this cycle GET>",
    "resourceVersion": "<version read in this cycle>"
  },
  "spec": {
    "packageURLTemplate": "https://atomgit.com/src-openeuler/{name}.git",
    "packageRepos": [
      {"name": "gcc_secure"}
    ]
  }
}
```

Gateway reads the object, merges the candidate, checks permissions/fields, and submits a versioned update to apiserver. It must not silently replace the client's version with a newer one. On version mismatch, reject/conflict and let the plugin reread/recalculate; stale versions need not always produce the same HTTP status.

Apiserver version conflicts return 409. Gateway candidate-version validation may return 403. After PATCH 403, perform at most one anonymous confirmation GET:

- Same UID, non-deleting object, changed resourceVersion: concurrent change; recalculate next cycle without replaying PATCH.
- Unchanged version, or GET 401/403: permission rejection; Blocked until periodic/manual recheck.
- GET 404 or deleting object: unavailable target; Blocked.
- UID differs from the initial GET: end the cycle, delay requeue, and reread/recalculate without replay.
- GET timeout, 429, or retryable 5xx: delay requeue; confirmation failure alone does not establish missing permission.

A changed version allows another check, not proof of authorization. Gateway authorizes every write. 409 also rereads/recalculates; 401 follows 6.1 rather than conflict confirmation. Conflict retries must respect backoff.

The plugin imposes no local byte limit on Projects or PATCH bodies. Gateway and apiserver deployment limits still apply. Remove `maxProjectBytes` from existing plugin configuration when upgrading; unknown fields prevent startup.

An oversized existing Project may remain unacceptable even if the new list is smaller; deployment limits must be adjusted first. Server 413 or Gateway 502 explicitly reporting `current object exceeds body limit` is capacity blocking, not a transient network retry. Other 502 responses are transient. Final validation is performed by the server.

## 7. Errors and Recovery

| Scenario | Handling |
| --- | --- |
| Git network failure, Gateway timeout, 429/retryable 5xx | Preserve old list; exponential backoff starting at 5 seconds, capped at 5 minutes, with jitter; honor valid Retry-After |
| Project version mismatch | Reread/recalculate, delay briefly, requeue; not an input-data error |
| PATCH 403 | One GET to classify per 6.2; neither always permission failure nor unlimited conflict retry |
| Invalid Token, credentials, or service authorization | Apply one-refresh rule in 6.1; if still failing, Blocked with alert and periodic/manual rechecks |
| Missing/deleting Project | Blocked; never create it; recheck later |
| UID changes during write/confirmation | End cycle and delay; next cycle may use the same-name new UID after recalculation |
| Missing source ref/directory, invalid YAML, conflicting entries | Blocked; preserve old list and recheck after source/configuration changes |
| Empty result | Blocked with difference summary; no empty-list write |
| 413, explicit oversized-old-object 502 | Blocked; check full Project size and deployment limits; recheck periodically/manually |
| Apiserver field validation error | Blocked; record field path and sanitized error; never truncate the list and resubmit |
| Abnormal success or unknown outcome | Read to confirm; never assume success or blindly repeat writes |
| Local record write failure | Do not mark success; recover from actual Project contents without undoing an effective update |

Coalesce new events while waiting, but never bypass limits/backoff and cause a request storm. One failed binding does not block the others.

## 8. Persistence, Concurrency, and Recovery

### 8.1 Persistent Records

```text
/var/lib/release-management/
├── repositories/{source}/       # Bare manifest cache; no external clone service
├── bindings/{binding}.json      # Latest confirmed/blocked record; no Tokens
└── control.sock                 # Runtime local channel, not a persistent record
```

Binding records contain configuration digest, latest confirmed Project UID, source commit, list digest, synchronization time, change counts, and sanitized errors. UID traces success rather than imposing cross-cycle identity. Confirmed success on a recreated Project updates it; unconfirmed outcomes never advance success records.

Persist through temporary files, synchronized disk writes, and atomic replacement. Records are audit/recovery checkpoints, not server truth. Store no complete Project for automatic rollback. Correct manifests/configuration and synchronize again through differences, empty-list protection, and all other checks.

### 8.2 Single-writer and Concurrency Boundaries

Use a single-replica Deployment, persistent volume, Recreate strategy, and a state-directory process lock preventing two processes from sharing it. Instances on separate volumes must not manage the same Project. API version checks prevent individual stale overwrites but do not replace single-writer ownership.

Different bindings may run concurrently. Coordinate Git fetch and object reads for shared sources so fetch/prune cannot disrupt a cycle's pinned-commit reads.

## 9. Security and Observability

### 9.1 Security and Capacity Boundaries

- Access only operator-configured source URLs. Webhooks cannot change addresses, credentials, or target Projects. Git and Gateway HTTP(S) redirects are rejected.
- Invoke Git through argument arrays, never shell construction. Execute no repository scripts/hooks/submodules or LFS downloads. Parse YAML safely.
- Restrict source hosts/ports, validate resolved DNS addresses, and pin the address for Git within the cycle. Disable environment proxies and global Git configuration. Reject private, loopback, link-local, shared-address, and non-global-unicast ranges by default; explicitly allow trusted internal sources through allowPrivateNetwork.
- Limit each YAML to 8 MiB, total cycle manifests to 32 MiB, files to 1000, raw package entries to 100000, document nodes to 200000, and nesting to 64. YAML aliases are rejected.
- Apply complete-object and server-limit handling from 6.2; never split array writes to evade limits.
- Git network timeout defaults to 2 minutes and a cycle to 5 minutes. Bound subprocess output, cancel unstarted work, and terminate subprocesses on shutdown.
- Mount Secrets read-only and replace credentials atomically. Logs must not contain Authorization, Webhook secrets, request bodies, or credential-bearing URLs.
- No Git-platform inbound access is currently required. Cluster probes use healthz/readyz; commands use Unix socket. One source failure does not fail process readiness; expose binding failures through status and alerts.

### 9.2 Logs and Metrics

Structured logs include binding, Project, source commit, outcome, duration, and added/removed/modified counts. Metrics cover attempts/failures, latest success, queue wait, and execution duration. Never label metrics by commit, package name, or error body. Rate-limit repeated failures; successful unchanged periodic checks use debug logs.

Only configured `binding` values are used as labels:

| Metric | Meaning |
| --- | --- |
| release_management_attempts_total | Cumulative executed synchronization cycles |
| release_management_failures_total | Cumulative failures, including local record write failures |
| release_management_last_success_timestamp_seconds | Latest confirmed success Unix timestamp, or 0 before success |
| release_management_duration_seconds_total | Cumulative execution duration |
| release_management_queue_seconds_total | Cumulative wait before obtaining binding lock and execution slot |

Metrics come from binding state. Local records matching binding and configuration digest can restore them at startup. They describe progress, not current Project contents, and are not global audit counts across configuration changes.

## 10. Operations, Upgrades, and Rollback

### 10.1 Deployment and Configuration Changes

Periodic sync, plan/sync/status, machine Token exchange, and refresh are implemented. Before deployment, configure project scope and projects:update as in 6.1, review plan, and accept complete packageRepos replacement. Do not treat plan output as a replayable write request.

Configuration changes require restart; credentials follow file rotation semantics. Retain the persistent directory and one active instance, preventing old/new versions from managing the same Project simultaneously. Recovery rereads source and Project; checkpoints record only confirmed outcomes and never supersede server state. Readiness means workers can accept work; confirm binding success through status/logs/metrics.

See the [component README](../../../backend/release-management/README.md) for commands, image builds, and deployment. Authentication reuses MachineAccount/Gateway without changing Project models or Build/Snapshot Controllers or adding ES/etcd connections. Gateway owns no parsing or synchronization business logic.

### 10.2 Health, Shutdown, and Recovery

/healthz means process liveness. /readyz means startup is complete and work can be accepted, not that every binding synchronized successfully. Source, authorization, and capacity problems are binding-level failures, not process-wide readiness failures.

On shutdown, withdraw readiness, cancel service context and in-flight work, and stop subsequent synchronization. HTTP servers have a 10-second shutdown window, followed by waiting for binding workers to exit. Network cancellation does not prove PATCH was ineffective. Restart must reread source and Project rather than replaying pre-shutdown requests.

Distinguish plugin-version rollback from package-list rollback. The former requires checking configuration, MachineAccount/Gateway contracts, and record formats. The latter changes manifest ref, directories, or generation rules and synchronizes again. Both retain one active instance and repeat differences, identity, empty-list, and capacity safeguards; neither restores old Project bodies from checkpoints.

### 10.3 Current Limitations and Outstanding Work

- **Current limitations:** one active instance; complete package-list replacement without manual per-package overrides; no Project or Build creation. Missing project scope or operation authorization retains 403 blocking/recheck behavior, never downgraded writes.
- **Not implemented:** verified Webhook delivery/authentication/integration. Disabled by default; enabling fails configuration validation. Periodic synchronization is independent.
- **Deployment verification required:** actual source paths/refs, first replacement differences, credential rotation, unknown writes after network interruption, and alerts. Section 11.1 is an acceptance checklist, not evidence of completed integration in every environment.

## 11. Testing and Acceptance

### 11.1 Protocol and Failure Scenarios

1. Merge two directories from one commit; allow unrelated valid YAML fields; deduplicate identical entries and reject conflicts.
2. Validate defaultRef/packageRef selection, complete upstream output, URL templates, deterministic ordering/digests.
3. Missing directories/YAML, malformed files, duplicate keys, traversal, symlinks, or oversized input never update Project.
4. Unchanged templates and lists cause no writes; empty results are blocked; nonempty candidates may remove many packages without count/percentage limits. First plan shows manual deletions and URL/ref/commitID replacement, writes no Project/checkpoint, and is never replayed directly at startup.
5. Configuration needs only Project name; PATCH carries this cycle's UID/resourceVersion and preserves other fields. Cover recreation, restart with old checkpoints, UID changes during confirmation, and safeguards on recreated Projects.
6. Token exchange, early refresh, shared concurrent refresh, one 401 recovery, no 403 refresh, Secret rotation, and account recreation. No downgraded writes with missing credentials/permissions; anonymous reads remain independent. Webhook defaults off with 404 route and explicit-enable validation failure.
7. Repeated periodic/manual triggers, triggers during work, and newer source versions replacing old retry tasks. Never order Git SHAs lexicographically.
8. Write conflicts; PATCH 403 with changed/unchanged versions or failed confirmation; timeouts after effective/ineffective writes; abnormal responses; local checkpoint failure; restart recovery.
9. One failed binding does not block others. Periodic detection works without Webhooks. Same binding is serial and triggers cannot bypass limits/backoff.
10. Updates create no Builds and preserve existing Snapshots. Credentials, bodies, and package lists do not leak into ordinary logs.
11. Project GET and PATCH larger than 1 MiB, 413, explicit capacity 502, and other 502 classification.
12. Live plan/sync/status use one local channel; standalone plan takes the process lock and does not race fetch. Inaccessible socket plus held lock cannot permit independent cache access; offline sync/status fail explicitly.
13. GET omits Authorization and does not read credentials. PATCH uses Service Token and preserves UID/version protections through confirmation/retry. The plugin submits only packageRepos and packageURLTemplate; Gateway retains owner, server metadata, and gate-label protections.

Webhook integration must separately test authentication failures, repository/ref filtering, event types, duplicate/out-of-order delivery, body/rate limits, and compensation for missed notifications.

### 11.2 Validation Layers and Evidence Limits

| Layer | Current location | Main checks |
| --- | --- | --- |
| Configuration/manifests | pkg/syncer/config_test.go, adapter_test.go | Invalid config, YAML limits, normalization/conflicts |
| Git reads | pkg/syncer/git_test.go | Pinned commits, file types, network restrictions |
| Project/authentication clients | pkg/syncer/client_test.go, token_test.go | UID/version, response categories, refresh/rotation |
| Sync/recovery | pkg/syncer/engine_test.go | Serialization, backoff, unknown writes, checkpoints/recreation |
| Service/commands | pkg/syncer/server_test.go, cmd/app/command_test.go | Probes, local channel, process lock, command semantics |

These paths identify repository validation entry points. They do not claim tests were run for this documentation change or replace deployment acceptance for real networks, permissions, Secret mounts, and recovery.

## Appendix A: Future Webhook Contract (Not Implemented)

No route is currently registered. The following constraints describe future integration, not an available interface. Periodic synchronization does not depend on it.

When `POST /webhooks/atomgit/{source}` is added, Webhook will only accelerate discovery; periodic checks still compensate for missed notifications. Before integration, establish authentication headers, signing algorithm/body scope or Token validation, repository identity/ref fields, supported event types, body/rate limits, and real delivery examples with tests.

Use the deployed AtomGit version's actual signature/Token mechanism; do not assume GitHub headers or algorithms. Require HTTPS, body/rate limits, and configured repository/ref matching. Invalid credentials return 401/403, malformed input 400, unknown source 404, and verified irrelevant events 204. If platform authentication cannot be integrated, leave Webhook disabled and retain periodic sync; never accept anonymous notifications.

Do not wait for Git or Project updates inside the HTTP request. Coalesce duplicates into the same source/binding dirty signal. A 202 acknowledges receipt only, not an updated Project. Startup scans compensate for notifications lost at restart.

Payload commits are audit hints, not write-version selectors. Each cycle fetches and resolves the current configured ref. Out-of-order notifications therefore do not directly replay old commits, and Git SHAs are never compared as sortable version numbers.
