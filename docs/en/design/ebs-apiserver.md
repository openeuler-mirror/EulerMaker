# ebs-apiserver Design

[中文](../../zh/design/ebs-apiserver.md) | English

This edition covers architecture, storage, and operations. Detailed lifecycle and IAM protocol translations are pending; use the linked Chinese sections for those contracts.

## 1. Overview, goals, and non-goals

`ebs-apiserver`, implemented in `backend/ebs-apiserver`, is EulerMaker's resource API service. It uses `k8s.io/apiserver`'s `GenericAPIServer` to provide Kubernetes-style REST APIs, `/status` subresources, and resource-specific persistence in etcd or Elasticsearch.

Job and Runner use etcd for scheduling, heartbeats, and execution-state List/Watch. Other resources use Elasticsearch. `--enable-iam` enables User, MachineAccount, and authentication endpoints. Sections 4 and 5 describe the resource inventory and storage contracts.

### Goals

- Provide a unified resource entry point with defaults, complete business validation, subresource semantics, and persistence, so business components do not access databases directly.
- Protect identity and concurrent updates with UID, resourceVersion, and conditional storage writes; retain confirmation and recovery paths for unknown write outcomes.
- Expose observable scheduling, build, and cleanup state without equating one successful HTTP request with completion of the whole workflow.
- Manage IAM accounts, credentials, and external-identity uniqueness within the API service while separating public objects from private authentication data.

### Non-goals

- Execute builds, select Runners, resolve Git sources, or perform continuous business reconciliation owned by controllers.
- Store log, RPM, or repository content, or directly clean up Artifact Manager data. Resource controllers and data services coordinate deletion.
- Manage login transactions, browser OAuth redirects, Gateway JWT issuance, or end-user project permissions. These belong to Gateway. Linking an external identity to an existing account is not currently supported.
- Emulate Watch for every resource or provide a general transaction across objects or etcd/ES.
- Automatically migrate historical business data or guarantee arbitrary mixed-version operation and downgrades.

This document covers request, data, and recovery boundaries before detailed protocols. See the [data model](../../zh/design/data-models.md) for public fields and the [Chinese implementation appendix](../../zh/design/ebs-apiserver.md#附录实现与操作参考) for implementation locations, flags, and examples. Links to component documents without an English version point to their Chinese editions. API paths here are internal apiserver contracts, not a promise that Gateway exposes the same methods.

## 2. Architecture and core request flows

```text
ebs-gateway / controller-manager / scheduler
        |
        v
backend/ebs-apiserver
        |
        +-- k8s.io/apiserver GenericAPIServer
        |   +-- REST storage
        |   +-- status subresources
        |   +-- validation/defaulting
        |   +-- list/get/create/update/delete
        +-- IAM module (--enable-iam)
        |   +-- User and MachineAccount REST storage
        |   +-- password, OAuth, personal and machine credentials
        +-- etcd
        |   +-- Job and Runner: objects, resourceVersion, Watch
        +-- Elasticsearch
            +-- other resources: objects, indexes, filtering, search
```

### Request entry and reads

Gateway, Scheduler, and Controller Manager connect over controlled internal connections. GenericAPIServer supplies HTTP handling, component authentication and authorization, and resource dispatch. Project alias routes put the project name into request scope before invoking REST storage. Production callers must satisfy the [internal authentication boundary](../../zh/design/ebs-apiserver.md#内部-mtls-认证与授权); caller-supplied identity headers are not trusted.

GET/List validates scope and query parameters, reads the owning store, applies selectors, pagination, and projections, and returns public API objects rather than private ES documents. Watch is available only for Job/Runner. Runner-scoped Job queries enforce assignment filtering on the server, not in the client.

### Normal creation and updates

1. Decode the request and resolve its resource and project scope. Resource strategies prepare defaults, system fields, and writable fields.
2. For updates, read the current object and validate immutable fields and state transitions against it. Hooks read referenced Project, Config, or IAM data and handle interface failures; business validation does not make network calls itself.
3. Persist validated input. etcd uses native version checks; ES uses seq_no/primary_term conditions. Non-single Build creation, OAuth registration, and Job archival follow their dedicated coordination protocols.
4. Return the object or operation result. On conflict, reread before deciding. A timeout or disconnect can occur after persistence: confirm using the endpoint's protocol instead of treating the operation as unexecuted and replaying it.

Main-resource and `/status` updates have different field scopes. PATCH applies to the current object and still passes validation; it cannot bypass immutability, terminal-state protection, or concurrency checks. Dry-run performs applicable validation without claims, archival writes, or other persistent effects.

### Abort, deletion, and authentication branches

- **Abort** atomically changes logical state through `/abort`. It does not prove the Runner process has stopped; execution and reconciliation respond asynchronously.
- **Deletion** validates eligibility and preconditions. A finalizer retains the deleting resource until its controller confirms external cleanup and removes its own entry. Job migration has cross-store confirmation points and cannot skip archival to delete the source directly.
- **IAM** uses internal registration/authentication endpoints, not ordinary resource CRUD. Successful authentication returns a verified account result. OAuth uniqueness and personal-credential updates have separate concurrency protocols.

The [Chinese lifecycle protocols](../../zh/design/ebs-apiserver.md#默认值校验及生命周期协议) and [IAM contracts](../../zh/design/ebs-apiserver.md#iam-与内部安全边界) define commit points, unknown outcomes, and restart recovery. These flow summaries do not replace the detailed protocols.

## 3. Key design tradeoffs

| Choice | Purpose | Cost and boundary |
| --- | --- | --- |
| GenericAPIServer | Reuse version registration, REST storage, subresources, and API infrastructure | Kubernetes-style APIs do not implement all Kubernetes capabilities; ES queries, identity, and business validation still need explicit contracts |
| etcd for Job/Runner, ES for other resources | Native Watch for active execution and queries/pagination elsewhere | Stores differ in visibility and version semantics; Job archival must handle partial success across stores |
| ES CAS and create-only claims | Protect concurrent updates and strict uniqueness | Real-time GET, search results, and process locks are not cross-document transactions; unknown writes may require retained records and manual resolution |
| Finalizers and hierarchical cleanup | Preserve cleanup entry points until work completes | Dependency failures can delay deletion indefinitely; a timeout is not permission to remove a finalizer |
| Query-based project-count quota | Avoid quota reservation and reclamation protocols | Concurrent creation may exceed the limit temporarily; this is not a strict global resource quota |
| Separate public IAM objects and private authentication fields | Keep credentials out of ordinary resource access | Updates must preserve private data; external-identity uniqueness still needs its own claim and recovery protocol |

## 4. API and resource contracts

```text
Group: ebs
Version: v1
apiVersion: ebs/v1
```

Config contents and service addresses are defined in [Config design](../../zh/design/data-models~config.md).

| Resource | Primary store | Project API | Global API | Watch | Subresources |
| --- | --- | --- | --- | --- | --- |
| Project | ES | `/apis/ebs/v1/projects` | — | No | `/status` |
| Snapshot | ES | `/apis/ebs/v1/projects/{project}/snapshots` | `/apis/ebs/v1/snapshots` | No | `/status` |
| Build | ES | `/apis/ebs/v1/projects/{project}/builds` | `/apis/ebs/v1/builds` | No | `/status`, `/abort` |
| BuildInfo | ES | `/apis/ebs/v1/projects/{project}/buildinfos` | `/apis/ebs/v1/buildinfos` | No | `/status` |
| BuildGraph | ES | `/apis/ebs/v1/projects/{project}/buildgraphs` | `/apis/ebs/v1/buildgraphs` | No | `/status` |
| RpmRepo | ES | `/apis/ebs/v1/projects/{project}/rpmrepos` | `/apis/ebs/v1/rpmrepos` | No | `/status` |
| Job | etcd | `/apis/ebs/v1/projects/{project}/jobs` | `/apis/ebs/v1/jobs` | Yes | `/status`, `/abort`, `/archive`, `/finalizers` |
| Historical Job (`oldjobs`) | ES | `/apis/ebs/v1/projects/{project}/oldjobs` | `/apis/ebs/v1/oldjobs` (List only) | No | `/finalizers` |
| Runner | etcd | — | `/apis/ebs/v1/runners` | Yes | `/status` |
| Config | ES | — | `/apis/ebs/v1/configs` | No | — |
| Script | ES | — | `/apis/ebs/v1/scripts` | No | — |

OldJob supports read/delete internally; Gateway exposes reads only. Job `/archive` and the finalizers subresources are internal lifecycle endpoints. See [Job archival and deletion](../../zh/design/ebs-apiserver.md#历史-job-归档ebs-oldjobs). The primary Job remains in etcd.

Snapshot, Build, BuildInfo, BuildGraph, RpmRepo, and Job are project children; `{project}` identifies ownership. Global Job List/Watch supports cross-project scheduling; global Snapshot, Build, BuildInfo, BuildGraph, and RpmRepo APIs support cross-project listing and queries. Project, Runner, Config, and Script are cluster-scoped.

Config and Script share the `ebs/v1` API group and generic routing/storage conventions. Generic routes do not register HEAD. DELETE can use UID/resourceVersion preconditions; Gateway separately protects built-in Config deletion.

Runner-scoped Job List/Watch uses:

```text
GET /apis/ebs/v1/runners/{runner}/jobs
GET /apis/ebs/v1/runners/{runner}/jobs?watch=true
```

The server fixes `status.runner={runner}` and rejects caller-provided `fieldSelector`. It supports `resourceVersion`, `timeoutSeconds`, and `allowWatchBookmarks`; List returns a resourceVersion for subsequent Watch. Gateway verifies the Runner token against the path name. Apiserver does not infer Runner identity from user headers, and clients cannot replace server-side filtering.

Project aliases are rewritten into scoped storage requests. Project names must be DNS1123 labels: lowercase letters, digits, and `-`, without `.`. `default` is reserved for global defaults and cannot be created as a Project. Display names use `Project.spec.displayName`.

## 5. Storage and consistency

### Storage routing

Resource routing is static. etcd resources use the generic store; ES business resources use ESStore. Dedicated User/MachineAccount stores keep public objects and private authentication data in the same ES document; their endpoints are described under [IAM API](../../zh/design/ebs-apiserver.md#iam-api).

Job/Runner `/status` must use their etcd store. ES resource `/status` and Build `/abort` must use ESStore. Subresources cannot fall back to another backend.

Resources use `scopedresource.Config` for defaults, field protection, validation, and consistent `Resource`/`Status` storage results. Job/Runner use `CompleteWithOptions` to assemble the native etcd store, preserving key prefixes, List/Watch, and version checks. Main and status stores share underlying storage, destroyed only by the main store. Job's shared `AttrFunc` supplies identical fields to predicates and caches without mutating shared StoreOptions. Job `/abort` and `/archive` remain resource-specific. Runner deletion validation uses `ValidateDelete`; Job terminal-deletion checks execute in the lifecycle wrapper's etcd CAS.

Job predicates expose at least `metadata.name`, `metadata.namespace`, `status.runner`, and `status.phase`. A Job entering a Runner's assignment produces ADDED; leaving produces DELETED; changes while still matching produce MODIFIED. List and Watch apply identical filtering in apiserver/watch cache, never by sending global events to Gateway or Runner for filtering.

ESStore does not implement `rest.Watcher`. Discovery does not advertise Watch for ES-only resources, and `watch=true` is rejected rather than emulated with polling.

### etcd storage

`k8s.io/apiserver/pkg/registry/generic/registry.Store` persists under the default prefix `/registry/ebs`:

```text
/registry/ebs/jobs/{project}/{name}
/registry/ebs/runners/{name}
```

Global Job List/Watch watches `/registry/ebs/jobs`; project-scoped operations watch `/registry/ebs/jobs/{project}`. Cluster-scoped Runner operations watch `/registry/ebs/runners`. Native Kubernetes label/field selectors, resourceVersion, conflict detection, and Watch semantics apply.

### etcd transport and client certificates

Base Compose uses plaintext HTTP etcd; the TLS overlay enables mTLS. Kubernetes manifests enable mTLS both for apiserver-to-etcd clients and member-to-member peers. These trust domains and private keys are independent of component-to-apiserver mTLS.

| Connection | Server identity and trust | Client identity and trust |
| --- | --- | --- |
| apiserver → etcd `:2379` | Three members share a server-CA-issued `serverAuth` certificate; apiserver verifies that CA and the endpoint DNS SAN | apiserver uses a `clientAuth` certificate from a dedicated client CA, enforced by etcd |
| etcd member ↔ member `:2380` | Members share a dual-purpose `serverAuth`/`clientAuth` peer certificate from a separate peer CA | Mutual peer validation; the peer CA does not issue apiserver client certificates |

- Apiserver connects to `https://etcd-0.etcd:2379`, `https://etcd-1.etcd:2379`, and `https://etcd-2.etcd:2379`. Shared server/peer certificates contain `etcd-N.etcd`, `etcd-N.etcd.ebs.svc`, and `etcd-N.etcd.ebs.svc.cluster.local` for N=0,1,2. Short names require the same namespace. Other namespaces, cluster domains, or direct IPs require matching SANs; never disable hostname verification. CA private keys stay outside Pods.
- The [certificate script](../../../deploy/kubernetes/generate-etcd-apiserver-certs.sh) covers the three CAs and certificates. [Kubernetes Secret setup](../../../deploy/kubernetes/README.md#22-创建-secret) mounts them. The script assumes namespace `ebs` and domain `cluster.local`; adapt SANs for other deployments.
- Client endpoints use `--cert-file`, `--key-file`, `--trusted-ca-file`, and `--client-cert-auth=true`; peers use their corresponding `--peer-*` flags and `--peer-client-cert-auth=true`. Both URLs use HTTPS. Shared private keys require rotating all affected members after a compromise. A shared peer certificate authenticates the cluster, not individual members; per-member keys require separate Secret distribution.
- `RecommendedOptions.Etcd.AddFlags` already exposes `--etcd-servers`, `--etcd-cafile`, `--etcd-certfile`, and `--etcd-keyfile`. Kubernetes supplies HTTPS addresses and certificates without bypassing server validation. The incoming `--insecure-allow-unauthenticated-clients` flag does not change outgoing etcd security.
- Trusted client certificates do **not** provide per-key authorization: trusted clients can effectively read/write etcd data. Issue them only to apiserver and controlled backup/recovery tasks, keep backup credentials separate, and restrict port 2379 accordingly. Health/metrics ports remain internal and are not business-data entry points.

Mount CA bundles and leaf certificates/keys read-only. Apiserver receives only the etcd server CA and its own client certificate/key. Rotate by trusting old/new CAs first, replacing certificates, validating new connections and Watch reconnection, then removing the old CA. Rolling restarts are acceptable; hot reload is not required. Restart etcd members one at a time, preserve quorum, and let apiserver reconnect through other endpoints.

For new clusters, provision TLS-enabled etcd before apiserver. Before migrating a plaintext cluster, stop writes and take a verified snapshot. Prefer restoring to a separate TLS cluster, checking Job/Runner and List/Watch under `/registry/ebs`, switching apiserver, then closing the old endpoint. Do not batch-replace live peer URLs, certificates, or PVCs, or overwrite data with an empty cluster.

Validate CRUD/Watch, rejection of missing/wrong/expired/wrong-purpose certificates, server CA/SAN checks, rejection of invalid peers, quorum during rotation, and TLS backup/recovery. Certificate failures should be observable without logging keys, certificate bodies, or Job/Runner data. Parameter references: [etcd transport security](https://etcd.io/docs/v3.5/op-guide/security/) and [Kubernetes etcd security](https://kubernetes.io/docs/tasks/administer-cluster/configure-upgrade-etcd/).

### Elasticsearch storage

ESStore implements REST storage directly: Get/Create/Update/Delete access ES; List translates `ListOptions` and reconstructs a Kubernetes List. Resource policies implement `/status` and `/abort`, protecting old status on main updates and old spec on status updates. Watch is not implemented.

Project-scoped document IDs are `{project}/{name}`, with `/` URL-escaped in HTTP requests. Public-resource aliases are:

```text
# Global-scoped resources
ebs-projects
ebs-configs
ebs-scripts
ebs-users
ebs-machineaccounts

# Project-scoped resources
ebs-builds
ebs-snapshots
ebs-buildinfos
ebs-buildgraphs
ebs-rpmrepos
ebs-oldjobs
```

Private `ebs-build-target-claims` and `ebs-oauth-identity-claims` indexes enforce build-target exclusion and external-identity uniqueness; neither is an API resource. Initial physical indexes have the `-v1` suffix. Stable, unversioned aliases have `is_write_index: true`; all business reads, writes, and PIT operations use aliases. Production does not rely on dynamic mappings or first-write auto-creation.

User documents are keyed by username. `data` contains the public User; sibling `credential` and `externalIdentity` fields are private. Password registration creates credentials; OAuth registration creates externalIdentity; subsequent password setup can make both coexist. PATs reside in `credential.personalCredentials`.

```json
{
  "apiVersion": "iam.ebs/v1",
  "kind": "User",
  "documentID": "alice",
  "metadata": {"name": "alice"},
  "data": {
    "apiVersion": "iam.ebs/v1",
    "kind": "User",
    "metadata": {"name": "alice", "uid": "<user-uuid>"},
    "spec": {
      "enabled": true,
      "scopes": ["ebs:ops"],
      "displayName": "Alice",
      "email": "alice@example.com"
    }
  },
  "credential": {
    "passwordHash": "$argon2id$...",
    "passwordUpdatedAt": "2026-08-08T00:00:00Z",
    "failedAttempts": 0,
    "lockedUntil": null
  },
  "externalIdentity": {
    "issuer": "https://provider.example.com",
    "subject": "123",
    "linkedAt": "2026-11-07T00:00:00Z"
  }
}
```

User GET/List returns only `data`; PUT/PATCH preserves private fields. Password, failure-counter, and lockout updates preserve externalIdentity and use seq_no/primary_term CAS. DELETE removes the User document but retains the external-identity claim; see [private storage and consistency](../../zh/design/ebs-apiserver.md#私有存储与一致性).

MachineAccount documents are likewise keyed by account name:

```json
{
  "apiVersion": "iam.ebs/v1",
  "kind": "MachineAccount",
  "documentID": "runner-site-a",
  "metadata": {"name": "runner-site-a"},
  "data": {
    "apiVersion": "iam.ebs/v1",
    "kind": "MachineAccount",
    "metadata": {"name": "runner-site-a", "uid": "<machine-account-uuid>"},
    "spec": {"type": "runner", "tokenTTLSeconds": 3600}
  },
  "credential": {
    "secretHash": "$argon2id$...",
    "secretCreatedAt": "2026-08-08T00:00:00Z",
    "failedAttempts": 0,
    "lockedUntil": null
  }
}
```

MachineAccount storage reuses ESStore but restricts public creation. Internal registration atomically creates the complete document; authentication reads `credential`. Public reads return only `data`, updates preserve private credentials, and credential counters/lockouts use CAS. Deleting the document prevents further credential authentication.

Startup checks/creates ES resource indexes. RpmRepo has a dedicated mapping; ordinary business resources use the base mapping, and target claims use a coordination mapping. User and MachineAccount have separate IAM mappings with non-indexed credential fields; business-resource mappings do not include authentication data.

#### ES documents and mappings

Documents store the complete API object in `data` and explicitly index query fields:

```json
{
  "apiVersion": "ebs/v1",
  "kind": "Build",
  "documentID": "openeuler-22-03-lts/123e4567-e89b-42d3-a456-426614174000",
  "metadata": {
    "name": "123e4567-e89b-42d3-a456-426614174000",
    "namespace": "openeuler-22-03-lts",
    "labels": [{"key": "arch", "value": "x86_64"}],
    "creationTimestamp": "2026-01-01T00:00:00Z"
  },
  "data": {
    "apiVersion": "ebs/v1",
    "kind": "Build",
    "metadata": {"...": "complete object metadata"},
    "spec": {"arch": "x86_64"},
    "status": {"phase": "Processing", "stage": "build"}
  }
}
```

- `documentID`, metadata name/namespace, kind, and apiVersion are keywords; metadata.creationTimestamp is a date.
- `metadata.labels` is a nested array of keyword `key/value` pairs. This avoids mapping expansion and supports Kubernetes label keys containing `.` and `/`.
- `data` is `object` with `dynamic:false`, preserving the full object in `_source`. Generic mappings index `data.status.phase/stage` as keywords; RpmRepo instead indexes `data.status.release.phase`. Build targets use labels for architecture queries; `Project.spec.distro` is not part of target exclusion or repository partitioning.
- `_source` filtering changes only the read response, not mappings or stored documents. Fields retained under `dynamic:false` remain selectable without reindexing.
- Explicitly map every business field needed for queries; do not dynamically index all of spec/status.

Build query fields come from the full persisted API object, not another projection. Create, Update, Patch, `/status`, and `/abort` update `data` and its indexed fields in one ES write. Empty `status.stage` is omitted.

#### Label and field selectors

See [label conventions](../../zh/design/labels.md) for reserved labels. ESStore translates parsed `internalversion.ListOptions` selectors into bool queries:

| Selector | ES query |
| --- | --- |
| `key=value`, `key==value` | Match key and value in the same nested element |
| `key!=value` | Exclude that nested pair, preserving Kubernetes missing-label semantics |
| `key in (a,b)` | Match key and `terms(value)` in the same nested element |
| `key notin (a,b)` | Exclude the nested match, preserving missing-label semantics |
| `key` | Nested key existence |
| `!key` | `must_not` nested key existence |

| API field | ES field | Operators |
| --- | --- | --- |
| `status.phase` | `data.status.phase` | `=`, `==`, `!=` |
| `status.release.phase` (RpmRepo only) | `data.status.release.phase` | `=`, `==`, `!=` |
| `status.stage` | `data.status.stage` | `=`, `==`, `!=` |

Project, Snapshot, Build, and BuildInfo use generic state fields. Config has no status, and RpmRepo has separate repository/release state. IAM and BuildGraph do not support phase/stage selectors. Requirements, label filters, and path-implied namespace conditions combine with AND. A conflicting client namespace yields an empty list, not another project's resources. Unsupported fields, operators, or syntax return BadRequest, never silent omission.

BuildGraph uses the base mapping and alias `ebs-buildgraphs` → `ebs-buildgraphs-v1`. Nodes remain in `_source.data.status.nodes`; spec names and graph edges do not create dynamic indexes. Metadata/label queries and `includeFields=metadata` are supported, not node/edge filtering.

Stage requirements match only present, nonempty fields. Both `status.stage=publish` and `status.stage!=publish` exclude missing, null, and empty stages. Both require `exists(data.status.stage)`; inequality cannot be only `must_not term`.

#### Pagination, versions, and consistency

- `limit` maps to ES size. Continue tokens carry sort values and `search_after`; deep `from + size` pagination is not used.
- ES resources sort by creationTimestamp descending, then documentID descending. Missing timestamps sort last. Tokens carry both values, a format version, integrity checks, and a sort-strategy version in the fingerprint.
- Lists return metadata.continue and remainingItemCount where reliable. PIT identifiers are embedded in tokens with bounded lifetimes for a consistent multi-page view.
- Create/Update uses `refresh=wait_for`, making confirmed writes visible to immediately following List/Search.
- ResourceVersion encodes ES `_seq_no` and `_primary_term`, including for OldJob. Update/Patch/Delete uses both as CAS conditions; mismatch returns 409 Conflict.
- ES versions protect individual objects, not an etcd-style Watch revision. ES resources do not accept resourceVersion-based Watch. OldJob snapshot identity uses UID and digest, not the source etcd version.

#### Field projection

GET/List applies `includeFields` first, then `excludeFields`, relative to each API object. With neither parameter it returns complete objects. Missing paths are ignored; fields within arrays of objects can be selected. Type information and List-level metadata, including pagination, remain. Watch and non-JSON table responses do not support projection. Projection is not `fieldSelector` filtering.

Safe projections are pushed into ES `_source` filtering; response processing still performs final trimming:

1. Parse a read-only plan before storage. Unprojected reads and reads for writes/deletion/validation remain complete. etcd Job/Runner and IAM reads are not currently pushed down.
2. Map API paths to `data.*`: GET uses `_source_includes/excludes`, PIT Search uses `_source.includes/excludes`. ES versions, sort values, totals, and tokens are unchanged.
3. Read required type/identity fields for decoding, deriving resourceVersion from ES versions. Remove decoding-only fields from the response without reintroducing excluded fields as zero values. Never modify the ES document.
4. Push down top-level spec exclusion and selection of apiVersion, kind, metadata, top-level spec/status, and status.phase/stage. Read metadata fully before trimming. Arrays, dotted map keys, other nested paths, and unsafe combinations fall back to full reads.

Any extension must match the response from full-read-then-trim, including nulls, arrays, combined projections, Config, pagination, and selectors, without affecting writes. Source filtering reduces response transfer/decoding; it does not guarantee less ES work loading/parsing the full `_source`.

## 6. Startup, operation, and observability

### Startup and initialization

Startup validates connection/internal-authentication configuration, creates GenericAPIServer configuration, connects to ES and initializes business indexes, installs EBS resources, and initializes default Config/Script. With IAM enabled, it also checks IAM indexes/mappings and installs resource/internal routes before PrepareRun/Run.

Before Ready, create-only initialization ensures Config/build-target, Config/build-resource, Config/services, and Script/rpmbuild. Existing objects are only read/confirmed, never overwritten by templates or image upgrades. Normal startup creates a v1 physical index only when its alias is absent and does not modify existing mappings; use [mapping upgrades](#mapping-upgrades). ES connection, index, or default-resource failures prevent startup rather than falling back to empty objects or anonymous access.

The build-target-claim-recovery post-start hook starts background scanning and returns without waiting for a first scan or all claims to resolve. It scans immediately and every 30 seconds using the service context. Ready does not prove there are no unconfirmed claims.

### Probes and dependency failures

GenericAPIServer health checks include etcd and etcd-readiness registered by etcd options. There is currently no continuous ES health check.

| Signal | Meaning | Does not prove |
| --- | --- | --- |
| GET /healthz, /livez | Framework health, currently including etcd | Mere process liveness, ES health, or all dependencies |
| GET /readyz | Registered readiness checks and hooks passed; framework changes readiness on shutdown | ES runtime availability, all claims recovered, or completed reconciliation |
| ES/IAM API requests | Outcome of the specific index/connection/operation | Subsequent availability or etcd health |
| Claim recovery logs/metrics | Scan errors and unresolved Creating records | Permission to delete unknown records merely because a scan ran |

In normal internal-authentication mode, only GET on the three exact health paths bypasses component certificates. Child probe paths and /metrics are not thereby anonymous. Verify server TLS and restrict probe network access.

etcd outages affect Job/Runner, Watch, and archival; ES outages affect ES resources, IAM, referenced reads, claims, and archival. One operation can depend on both stores, so primary-store placement alone does not determine availability. ES runtime failure may leave readyz healthy; correlate API errors and storage monitoring. Never bypass claims, uniqueness, or archival to continue writing during either outage.

### Shutdown and in-flight operations

SetupSignalContext drives GenericAPIServer's admission stop, readiness change, and ordinary in-flight request drain. Claim scanning cancels when the hook StopCh closes; there is no separate shutdown barrier waiting for all business claims to be repaired.

No dedicated Watch drain grace period is configured. Clients must handle stream closure and re-List/Watch. Process termination, context cancellation, or a missing response does not prove no storage write occurred; use each protocol's real-time confirmation and conditional updates. Deployment grace periods should allow request completion but cannot guarantee known outcomes under forced termination or network failure.

### Logs, metrics, and capacity

The service uses Kubernetes logging. GenericAPIServer exposes /metrics, with additional claim metrics:

- ebs_build_claim_conflicts_total: target-claim conflicts.
- ebs_build_claim_recovery_errors_total: recovery/cleanup errors.
- ebs_build_claim_unconfirmed: unresolved Creating records in the latest complete scan.
- ebs_build_claim_oldest_unconfirmed_seconds: age of the oldest such record in that scan.

Metric collection uses controlled internal identity without opening writes. Audit policy/backends are deployment configuration; GenericAPIServer alone does not imply complete auditing. Correlate startup errors, API status, storage/index health, and claim identity. Logs/metrics must exclude credentials, full object bodies, and high-cardinality business details.

Generic resource request bodies are currently limited to 5 MiB; dedicated IAM/archive endpoints have their own limits. This does not guarantee every backend accepts a 5 MiB object: etcd request limits and ES processing overhead still apply. ES HTTP timeout is 10 seconds per request, not a total deadline for multi-step API operations.

Capacity tests cover large Project/BuildGraph/BuildInfo objects, concurrent conditional writes, pagination/PIT, Watch count/reconnection, password hashing, and recovery scans. Record latency/error rates, RSS, storage use, and recovery time. Projection reduces reads but does not replace object-size limits. No QPS, startup deadline, or SLA is promised without target-environment measurements.

## 7. Upgrades, rollback, and recovery

### Service-level upgrade boundaries

| Change | Before rollout | Rollback boundary |
| --- | --- | --- |
| Fields/defaults/validation | Align public API, generated schemas, callers, and historical objects | Creation defaults do not migrate old objects; old binaries must understand new data, not merely start from an older image |
| ES mapping | Check, then apply as needed | See mapping/data constraints below |
| Claims, archival, finalizers | Inspect durable intermediate states and protocol compatibility; stop writes for incompatible transitions | Old versions must understand intermediate states; do not clear claims or force finalizers away to downgrade |
| IAM/certificates | Keep credential formats, identity uniqueness, and trust configuration aligned | Never downgrade to anonymous access or skipped TLS validation; follow certificate rotation |
| Default Config/Script | Compare deployed objects under startup rules and update explicitly when needed | Restoring object contents is separate from rolling back images |

No unconditional cross-version compatibility is claimed. For incompatible changes, confirm old instances stopped, writes controlled, and in-flight work handled before enabling the new version. CAS/multi-replica recovery does not make arbitrary versions safe to mix. Operational commands belong in deployment guides.

### Data recovery boundaries

etcd and ES are primary stores, not rebuildable caches of each other. Back up resources, private IAM credentials/identity claims, Build claims, mappings/aliases, and deployment keys. Artifact Manager files follow its own backup protocol.

Define a stop-write/consistency boundary before restore. Check Build-to-claim, Job-to-OldJob, User-to-identity, UID, and finalizer relationships afterward. One database snapshot is not atomic cross-store recovery. Do not delete apparently stale claims or source Jobs to hide inconsistency. Validate RPO/RTO and safe resumed writes through target-environment drills; there is no universal automatic rollback tool.

### Mapping upgrades

The `mapping` subcommand compares and adds fields using the same built-in index definitions as normal startup, without a separate upgrade template.

#### Scope and command

Only additive fields are supported, not document migration, field deletion/rename, changes to existing parameters, index rebuilding, alias switching, or automatic rollback. The command connects only to ES: no API service, etcd, default resources, or index creation.

```bash
# Read-only comparison
ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es-api-key \
  --resources=user,oldjob

# Recalculate and apply additive changes
ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es-api-key \
  --resources=user,oldjob \
  --apply
```

| Flag | Default | Contract |
| --- | --- | --- |
| --es-servers | http://elasticsearch:9200 | Shared ES connection configuration |
| --es-api-key-file | Empty | Shared API-key loading/authentication; HTTPS verifies trusted server CAs |
| --resources | Omitted | Comma-separated internal keys, e.g. user,oldjob,oauthidentityclaim; explicit empty/unknown keys fail, duplicates are deduplicated |
| --apply | false | Compare only unless explicitly enabled |

Keys come from the resource map, including business, IAM, and auxiliary indexes. Arbitrary index names/wildcards are not accepted. Omission checks all known resources: absent aliases report Missing and are skipped, supporting IAM-disabled deployments. Explicitly selected missing resources are errors. Neither mode creates indexes or repairs aliases; authentication/connection failures do not mean undeployed resources.

Resolve stable aliases to exactly one physical index with is_write_index=true. Reject multiple targets, read-only aliases, or malformed alias state. Physical versions need not be v1. Do not construct fixed version names or change alias filters/routing.

#### Difference classification

Compare mappings only, not settings/aliases. Recursively compare properties and root/field parameters independently of JSON key order. An object with properties and no explicit type is object. Normalize supported defaults/inheritance for enabled, dynamic, index, doc_values, and similar parameters; do not assume every omitted parameter is equivalent or ignore unknown differences.

| Difference | Classification | Apply behavior |
| --- | --- | --- |
| Missing field under compatible parent | Add | Add complete definition, including children of a new object |
| Missing child under existing object/nested | Add | Add children while preserving parent type/parameters |
| Equivalent normalized definition | Unchanged | No write |
| Type/object-nested conflict or changed existing parameter | Conflict | Reject, even if ES itself supports changing that parameter |
| Different root parameter or uncertain equivalence | Conflict | Reject without changing parsing rules |
| Deployed field no longer in built-in definitions | Legacy | Report/preserve, no delete |
| New multi-field on an existing field or another non-properties change | Conflict | Requires a separate migration plan |

Legacy does not itself block additions, but retained fields may constrain future writes and do not prove version compatibility. For example, a legacy OldJob archive field is reported; neither its mapping nor existing document contents are removed.

Output is stable by resource key/field path, showing alias, physical index, classification, and before/after definitions. Parameter errors are explicit. Never print API keys, authentication headers, or document bodies. Report per-resource outcomes and totals, including an explicit no-update result.

#### Apply and failure handling

1. Validate all parameters and create an ES client without initialization side effects.
2. Read all selected aliases/mappings and compute a complete plan. Read-only preview stops here without writes.
3. Apply begins only after all-resource preflight. Any Conflict, explicitly selected missing resource, or read failure prevents **all** writes for that run. Report Legacy/default-scan Missing separately.
4. Process additive indexes in stable order. Immediately reread alias/mapping; stop on target change. Recompare concurrent changes, skip identical fields added elsewhere, and stop on new conflicts.
5. PUT the minimal additive patch to the physical index's /_mapping, retaining necessary parent properties, without settings/aliases/Legacy fields. Skip PUT when no additions remain.
6. Reread alias/mapping and report Updated only after confirming the same target and all additions. On timeout/disconnect, attempt readback; confirmed state is success, unresolved state is Unconfirmed with nonzero exit, not blind PUT replay.

There is no usable mapping-version CAS; alias pre/post checks are not atomic exclusion. Operators must prevent parallel index rebuilding, alias switching, or incompatible mapping changes during execution. Rechecks detect changes but do not lock other processes. HTTP requests use command cancellation and finite timeouts.

Cross-index updates are not transactional. A later failure stops further updates, retaining completed changes and reporting Updated, Unconfirmed, Failed, and NotAttempted. Do not claim complete failure or automatic rollback. Reexecution recalculates against ES, not local history; identical state causes no writes.

| Exit code | Meaning |
| --- | --- |
| 0 | Preview has no Add/Conflict, or all applied additions confirmed; reported Legacy/default-scan Missing may remain |
| 2 | Preview found Add without error/Conflict; nothing written |
| 1 | Invalid input, Conflict, explicit missing resource, connection/permission failure, partial apply failure, or unresolved result |

Preview requires alias/mapping reads; apply also needs mapping-update privilege. Permission failure never broadens the business API key. The command can repair deployed mappings before apiserver is Ready.

#### Historical data and rollback boundaries

Adding a mapping does not index historical values previously stored only in _source. Those documents may remain absent from new-field queries until controlled rewriting/reindexing, which this command never performs.

Incompatible changes require a new versioned physical index, data migration/verification, and one `_aliases` switch with is_write_index=true on the new target. Keeping the old index does not make rollback safe: post-switch writes require a defined stop-write or incremental synchronization strategy.

Additions are not reversibly deletable. Old-version compatibility depends on document formats and validation, not just mapping acceptance. This is not an application/data rollback tool. See ES [mapping updates](https://www.elastic.co/docs/manage-data/data-store/mapping/update-mappings-examples) and [explicit mappings](https://www.elastic.co/docs/manage-data/data-store/mapping/explicit-mapping).

#### Implementation and verification

`cmd/mapping` accepts only ES connection/comparison options. `pkg/storage/es` owns alias/mapping reads, diff computation, and patch application. Connection creation is separate from initialization: the command calls neither ensureIndices nor EnsureIAMIndices, preserving read-only preview and independence from startup mapping validation.

- Unit tests cover root/nested additions, object/nested distinctions, normalized defaults, Legacy/Conflict, selection, preview, exit codes, and zero writes on any preflight conflict.
- Fault tests cover alias changes, concurrent identical additions, lost successful PUT responses, unresolved/partial failures, repeat execution, and exclusion of settings/document content from patches.
- Test against the deployed ES version: IAM externalIdentity addition, queries added under dynamic:false, historical documents, and operation while apiserver cannot become Ready due to mapping checks.

## 8. Testing and acceptance

Field, error, and state tables are the test contract. Protocol sections add their unique concurrency/recovery cases; common acceptance is organized below.

### Layered acceptance

| Layer | Verification |
| --- | --- |
| Unit | Creation/update/internal-registration boundaries, unknown/mixed fields, omitted/null/zero/empty distinctions, no read-time default backfill, immutable fields, state transitions, selectors, mapping differences |
| Component: interfaces/storage | Discovery/OpenAPI/routes/subresources, CRUD/pagination/projection, rejected unexposed writes/Watch; real etcd/ES UID/resourceVersion, CAS, create-only and visibility; absent document versus missing index/read failure/rejected versus unknown write, including Handler and middleware errors |
| Component: fields/identity | Spec/status separation, private-field retention, dry-run without persistence/data effects, component identity/development exceptions, account state/role/hash checks, no sensitive or raw storage details in output/logs; Gateway tests end-user/Service Token authorization |
| Fault/concurrency | Crashes around commits, lost responses, replicas, late writes, recovery scans, idempotent deletion, inert default finalizers, removal of only owned entries, terminal-result preservation, physical deletion under each protocol, no fail-open or unknown-record release |
| Deployment/upgrade | TLS/rotation, dependency failures/probes, shutdown/Watch reconnects, mapping changes, backups/restores, rollback, capacity limits |

These are acceptance requirements, not claims of full automation or production verification. Fakes cannot prove real storage concurrency/late-write behavior. Record target environment and results for performance, recovery time, and mixed-version operation.

## 9. Current limits and remaining work

| Limit/gap | Impact and detailed contract |
| --- | --- |
| No ES Watch; soft project quota | Pagination/polling and accepted concurrent overage; see storage routing and user project-count quota |
| Non-atomic cross-object/store work | Waiting, residual resources, and late-write boundaries are defined by target claims, Build deletion, and Job archival |
| Component resource-level least privilege unfinished | Certificates do not replace fine-grained grants; never expose apiserver to untrusted callers; see internal mTLS |
| No continuous ES readiness check | Ready does not prove ES runtime availability; see probes |
| No automated index rebuilding/business migration | Changes beyond additive mapping updates require a separate plan; see historical data/rollback |

Section 8 collects remaining fault-recovery, upgrade, and capacity validation requirements.
