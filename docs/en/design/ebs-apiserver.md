# ebs-apiserver Design

[中文](../../zh/design/ebs-apiserver.md) | English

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

This document covers request, data, and recovery boundaries before detailed protocols. See the [data model](data-models.md) for public fields and the appendix for implementation locations, flags, and examples. API paths here are internal apiserver contracts, not a promise that Gateway exposes the same methods.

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

Gateway, Scheduler, and Controller Manager connect over controlled internal connections. GenericAPIServer supplies HTTP handling, component authentication and authorization, and resource dispatch. Project alias routes put the project name into request scope before invoking REST storage. Production callers must satisfy the [internal authentication boundary](#internal-mtls-authentication-and-authorization); caller-supplied identity headers are not trusted.

GET/List validates scope and query parameters, reads the owning store, applies selectors, pagination, and projections, and returns public API objects rather than private ES documents. Watch is available only for Job/Runner. Runner-scoped Job queries enforce assignment filtering on the server, not in the client.

The project Job list at `GET /apis/ebs/v1/projects/{project}/jobs` accepts `sortBy=-status.startTime` for descending start time. Unstarted Jobs use their creation time. Job names break ties in ascending order. This mode uses `limit` (1 to 100) and `continue` and excludes Watch, explicit `resourceVersion` and `resourceVersionMatch`. Omitting the sort parameter preserves native list behavior.

Each request scans matching Jobs in etcd key order in batches at a single revision, retains the best candidates for one page and counts the remaining matches before field projection. The `metadata.continue` token records the revision and last sort position and is checked against the project and remaining query parameters. Restart at page one after an invalid token (400) or a compacted revision (410). The response includes `metadata.remainingItemCount`.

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

Sections 6 and 7 define commit points, unknown outcomes, and restart recovery. These flow summaries do not replace the detailed protocols.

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

Config contents and service addresses are defined in [Config design](data-models~config.md).

| Resource | Primary store | Project API | Global API | Watch | Subresources |
| --- | --- | --- | --- | --- | --- |
| Project | ES | `/apis/ebs/v1/projects` | — | No | `/status` |
| Snapshot | ES | `/apis/ebs/v1/projects/{project}/snapshots` | `/apis/ebs/v1/snapshots` | No | `/status` |
| Build | ES | `/apis/ebs/v1/projects/{project}/builds` | `/apis/ebs/v1/builds` | No | `/status`, `/abort` |
| BuildInfo | ES | `/apis/ebs/v1/projects/{project}/buildinfos` | `/apis/ebs/v1/buildinfos` | No | `/status` |
| BuildGraph | ES | `/apis/ebs/v1/projects/{project}/buildgraphs` | `/apis/ebs/v1/buildgraphs` | No | `/status` |
| BuildResult | ES | `/apis/ebs/v1/projects/{project}/buildresults` | — | No | — |
| RpmRepo | ES | `/apis/ebs/v1/projects/{project}/rpmrepos` | `/apis/ebs/v1/rpmrepos` | No | `/status` |
| Job | etcd | `/apis/ebs/v1/projects/{project}/jobs` | `/apis/ebs/v1/jobs` | Yes | `/status`, `/abort`, `/archive`, `/finalizers` |
| Historical Job (`oldjobs`) | ES | `/apis/ebs/v1/projects/{project}/oldjobs` | `/apis/ebs/v1/oldjobs` (List only) | No | `/finalizers` |
| Runner | etcd | — | `/apis/ebs/v1/runners` | Yes | `/status` |
| Config | ES | — | `/apis/ebs/v1/configs` | No | — |
| Script | ES | — | `/apis/ebs/v1/scripts` | No | — |

[BuildResult](data-models.md#build-result) supports only collection POST, GET by Build name and conditional DELETE. GET accepts `includeFields=metadata`. A missing result returns 404 with the resource and name. An unavailable ES index returns 503 and leaves baseline existence undetermined. The Build Controller confirms the result before recording publication success. The [Gateway](ebs-gateway.md#build-result) exposes named reads only for published Builds that are not being deleted.

OldJob supports read/delete internally; Gateway exposes reads only. Job `/archive` and the finalizers subresources are internal lifecycle endpoints. See [Job archival and deletion](#job-archival-and-deletion-ebs-oldjobs). The primary Job remains in etcd.

Snapshot, Build, BuildInfo, BuildGraph, BuildResult, RpmRepo, and Job are project children; `{project}` identifies ownership. Global Job List/Watch supports cross-project scheduling; global Snapshot, Build, BuildInfo, BuildGraph, and RpmRepo APIs support cross-project listing and queries. Project, Runner, Config, and Script are cluster-scoped.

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

Resource routing is static. etcd resources use the generic store; ES business resources use ESStore. Dedicated User/MachineAccount stores keep public objects and private authentication data in the same ES document; their endpoints are described under [IAM API](#iam-api).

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
ebs-buildresults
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

User GET/List returns only `data`; PUT/PATCH preserves private fields. Password, failure-counter, and lockout updates preserve externalIdentity and use seq_no/primary_term CAS. DELETE removes the User document but retains the external-identity claim; see [private storage and consistency](#private-storage-and-consistency).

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
- BuildResult uses the base mapping. The `ebs-buildresults` alias initially points to `ebs-buildresults-v1`. Each document uses `{project}/{buildName}` as its ID. ES stores the complete map in `_source.data.status.specResults` without dynamically indexing spec filenames.
- `_source` filtering changes only the read response, not mappings or stored documents. Fields retained under `dynamic:false` remain selectable without reindexing.
- Explicitly map every business field needed for queries; do not dynamically index all of spec/status.

Build query fields come from the full persisted API object, not another projection. Create, Update, Patch, `/status`, and `/abort` update `data` and its indexed fields in one ES write. Empty `status.stage` is omitted.

#### Label and field selectors

See [label conventions](labels.md) for reserved labels. ESStore translates parsed `internalversion.ListOptions` selectors into bool queries:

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
- Ordinary updates compare only the typed `spec` after applying the update strategy, without converting whole objects. Only a spec change increments `metadata.generation`. Empty and omitted collections are equivalent, but explicit `false` and `0` differ from absent optional values. Status updates and resources without a spec skip comparison and retain the previous generation.
- ES versions protect individual objects, not an etcd-style Watch revision. ES resources do not accept resourceVersion-based Watch. OldJob snapshot identity uses UID and digest, not the source etcd version.

#### Field projection

GET/List applies `includeFields` first, then `excludeFields`, relative to each API object. With neither parameter it returns complete objects. Missing paths are ignored; fields within arrays of objects can be selected. Type information and List-level metadata, including pagination, remain. Watch and non-JSON table responses do not support projection. Projection is not `fieldSelector` filtering.

Safe projections are pushed into ES `_source` filtering; response processing still performs final trimming:

1. Parse a read-only plan before storage. Unprojected reads and reads of the object being written or deleted remain complete. etcd Job/Runner and IAM reads are not currently pushed down.
2. Map API paths to `data.*`: GET uses `_source_includes/excludes`, PIT Search uses `_source.includes/excludes`. ES versions, sort values, totals, and tokens are unchanged.
3. Read required type/identity fields for decoding, deriving resourceVersion from ES versions. Remove decoding-only fields from the response without reintroducing excluded fields as zero values. Never modify the ES document.
4. Push down exclusions of `spec` and `status.specResults`. Selections may cover all of `spec` or `status`, or known safe fields such as Build type, architecture and baseline, Snapshot repository statuses, RpmRepo checkpoints, and OldJob payload and result.
5. Read metadata and any selected `spec.packageRepos` array in full before trimming so missing fields never shift array positions. Unsupported selections and dynamic map keys fall back to full reads. The response projector still applies exclusions not pushed down.

Any extension must match the response from full-read-then-trim, including nulls, arrays, combined projections, Config, pagination, and selectors, without affecting writes. Source filtering reduces response transfer/decoding; it does not guarantee less ES work loading/parsing the full `_source`.

## 6. Defaults, validation, and lifecycle protocols

This section defines admission, protected state, and commit points. Controllers reconcile afterward. Request success, terminal state, a deletion marker, and external cleanup completion are separate facts.

### Defaults and validation

Config creation/updates fully validate `build-target`, `build-resource`, and `services`. Project creation/main updates default a missing `ebs.io/project-type` to `personal`; explicit values are limited to `community` or `personal`. Status updates retain labels. Historical missing-label semantics are defined in [label conventions](labels.md#33-project-classification).

Resource strategies preserve old status on ordinary updates and old spec on `/status` updates:

| Resource | Creation behavior |
| --- | --- |
| Project | Default phase `Active` |
| Snapshot, Build, BuildInfo, Job | Default phase `Pending` |
| Runner | Default phase `Offline`; the agent reports `Online` after local initialization and readiness to accept work |
| BuildGraph | Preserve complete status.nodes; do not default phase/stage |
| BuildResult | Preserve the complete `status.specResults` map without defaulting phase or stage |
| RpmRepo | Retain only the paired repositoryUID/contentURL baseline and explicit release.phase=Skipped; clear other repository/release fields and conditions. An omitted repository remains nil |

Optional `triggerSeeds` must be strictly sorted by spec name and reference other nodes with no triggers. The list is immutable. BuildInfo results with status `Skipped` require `dispatchCount=0`.

BuildGraph has no spec; nodes must be an object, including `{}`. Creation requires a controller ownerReference to the same-project, same-name BuildInfo, verifies its UID, and makes ownership immutable. Edges must reference graph nodes with outDep matching build/install incoming edges; cycles and self-loops are allowed. Status updates use the graph's own resourceVersion and retain metadata, node set, Version, initial InDep, and existing BootstrapBreak. Recorded install edges cannot be removed; runtime additions, corresponding outDep changes, and new break points are allowed. Main updates cannot modify status. Generic request-size limits still apply to full graph creation/updates. See the [BuildGraph data model](data-models.md#buildgraph).

<a id="build-result"></a>BuildResult is immutable. A duplicate POST returns 409 and preserves the existing result.

- Verify that the controller ownerReference UID matches the same-name Build in the same Project. The Build must be in `Processing/publish` with publishing enabled and a build type other than `single`. Its same-name RpmRepo must have `status.release.phase=Ready`. Neither resource may be pending deletion.
- Validate spec keys and terminal states in `status.specResults`. Allow an empty map (`{}`). The planned Build Controller integration will merge baseline results. The API Server does not read historical objects per spec.
- Reject finalizers on creation. DELETE requires the result’s own UID and resourceVersion in `DeleteOptions.preconditions`. A missing precondition returns 400 and a mismatch returns 409. Deleting the result leaves the parent Build intact.

RpmRepo creation rejects an unpaired repositoryUID/contentURL with 422. It also requires nonempty `ebs.io/target-arch`, set by Build Controller from the corresponding Build spec.arch. This label-presence check applies at creation, not ordinary/status updates. Repository state has no phase; RpmRepo Controller maintains subsequent status.

Runner `/status` retains spec and protected metadata through `ResetObjectMetaForStatus`, including labels, annotations, finalizers, ownerReferences, generation, and deletionTimestamp. Generic validation protects identity and other immutable metadata. Preserve the caller's resourceVersion for native conflicts; do not substitute the stored version. Validate phase and nonnegative activeJobs. `Evicted` blocks new scheduling without aborting existing Jobs; explicit status updates clear eviction, while agent heartbeats/offline reports preserve it.

Additional defaults and field rules:

- Project displayName defaults to its requested name. Empty Project defaultRef becomes `refs/heads/master`. Project/Snapshot defaultRef and PackageRepo ref require complete `refs/...` strings, not bare branches, commit IDs, or legacy objects. Snapshot defaultRef is not defaulted; empty repository ref remains empty. Optional PackageRepo.commitID must be a full 40-character lowercase hexadecimal SHA. Both commitID and ref may be set and are validated on Project/Snapshot creation and updates; resolution follows the [data model](data-models.md).
- Build buildType is mandatory with no default. Missing values return 422. Only non-single Builds may set publish; omission defaults to true and explicit false is retained. A single Build carrying publish returns 422. Publish follows spec immutability; Project does not store publication policy.
- Omitted Build priority is persisted from the same Project read used during admission: community defaults to 5, personal to 0. Explicit values, including zero, are retained. Dry-run returns the same default without persisting it. Priority is immutable and not recalculated after project-type changes.
- Job runtime defaults to `ct`, timeoutSeconds to `7200`; Runner type defaults to `ct`.
- New Runner instanceID must be a canonical lowercase UUID v4 and cannot be changed or cleared. Duplicate-name POST remains create-only and returns 409, never an update.
- User enabled defaults to true and scopes to `["ebs:user"]`, normalized lexicographically.

Business validation is organized under `pkg/apis/ebs/validation`:

- Strict decoding rejects invalid apiVersion, kind, object structure, types, and unknown fields rather than discarding them.
- Job creation and main PUT/PATCH validate runtimeSpec through `ValidateJob`. A decoded `privileged=true` is rejected for every caller/runtime with `422 Invalid`, field `spec.runtimeSpec.privileged`, cause `FieldValueForbidden`. Omitted/null configuration and omitted/false/null privileged are allowed. Invalid JSON, non-object configuration, or wrong privileged types return 422 on runtimeSpec without echoing the body. Decode with the same Go struct semantics as Runner, including casing, escaped keys, and duplicates; an exact map-key check is insufficient. Other runtime fields remain executor-defined, not a complete allowlist. `/status` cannot change spec. This does not revoke existing container privileges or imply runtime/network/seccomp isolation; deployments must inspect existing privileged Jobs. Regression tests cover normal input, explicit false, casing/duplicates/types, and actual storage strategies.
- Project names are DNS1123 labels other than `default`. Distro is required, follows distribution identifier syntax, and cannot change or disappear after creation; violations return 422 on spec.distro. BuildArches is a nonempty array of nonempty unique strings. Creation or a buildArches change validates distro and every arch against `Config/build-target`; a missing mapping returns 422, a configuration read/parse failure returns 503. Other updates do not repeat this lookup. See [Project and Build configuration](data-models~config.md#251-project-and-build).
- Build creation fills missing `ebs.io/target-arch` and `ebs.io/build-type` from defaulted spec; inconsistent explicit labels return 422. Spec is immutable except for Build Controller's Pending incremental package selection. Protected labels cannot change through main updates; status updates retain metadata.
- A new Job carrying `ebs.io/build-name` must also have valid `ebs.io/spec-name` and `ebs.io/package-name`; absent/invalid labels return 422. BuildInfo Controller derives the package label from this round's `specDepends[specName].repoName` under the [label contract](labels.md#7-job-build-ownership-labels). Existing ownership labels are immutable and status retains metadata. Generic Jobs without build-name are exempt. Existing build Jobs missing package-name remain updatable without implicit backfill.
- Snapshot Controller fills status.packageRepoStatuses from spec.packageRepos: successful resolution records commitID and the `git-server:///git/...` cloneURL generated from confirmed Git Server clone_path; failures record package errors. Origin URLs remain in spec.packageRepos[].url. Creation cannot supply this status; overall errors use conditions.
- Build admission reads Project labels, `spec.distro`, and `spec.buildArches` once. Only single and specified builds also request `spec.packageRepos.name` for set membership, independent of array positions. Verify arch membership and `Project.spec.distro + Build.spec.arch` in the image configuration. Build has no distro field. Perform these checks before target claims; Project lookup errors do not create a Build or claim.
- Build requires buildType and nonempty arch. Names must be canonical lowercase hyphenated UUIDs (`8-4-4-4-12`, not restricted to v4) on create/main update; malformed or missing names return 422 on metadata.name. Format validation does not guarantee historical non-reuse.
- `ebs.io/git-ref` is allowed only for single Builds with exactly one packages array element, counting duplicates rather than unique names. Without the annotation, single Builds may select multiple repositories. Its value is nonempty, begins with `refs/`, and follows complete-ref syntax: no refspec, wildcard, revision expression, surrounding whitespace, or normalization. Violations return 422 on the annotation. Package membership reuses Project validation; admission does not query Git. Adding, deleting, or changing this annotation after creation is rejected, including PATCH; status preserves old metadata.
- Single and specified creation (including dry-run) requires nonempty `spec.packages`. Mix repository names and `repository/file.spec` selectors for root files only. Repository names cannot contain path separators. Reuse the Project read to validate repository membership. Invalid formats and unknown repositories return 422 on `spec.packages[i]`. BuildInfo Controller checks file existence at the pinned Snapshot commit; admission does not access Git.
- Full/incremental creation clears packages, including dry-run. Only Build Controller can update incremental packages during Pending, using the same selector syntax and repositories from the current Snapshot. Empty seed sets are allowed. Packages freeze at Prepared; ordinary users cannot modify them.
- Full/incremental/specified creation follows target-claim exclusion; single bypasses it. The latest historical Build query is a gate, not the mutual-exclusion mechanism. Incremental/specified also requires a same-project/arch full Build with phase=Success and stage=publish; otherwise return `412 FullBuildRequired` with `No complete full build exists yet for this project and target`. A current claim is not evidence of a published full build.
- Runner type must be ct/vm/hw, arch is required, and type/arch labels must match spec. Native etcd storage checks resourceVersion. On creation/main update, taint keys use Kubernetes qualified names (optional DNS prefix; nonempty name up to 63 characters), values use label-value syntax (empty allowed, up to 63 characters), and effects are NoSchedule/PreferNoSchedule/NoExecute. Reject duplicate key/effect pairs even when values differ; different effects for one key are allowed. Return 422 at the invalid field or later duplicate item. Empty taints are allowed. Gateway separately enforces ownership and writable fields; Ops/Admin writes still pass API validation.
- User names follow DNS1123 label rules; email must be valid when provided. Scopes contains exactly one of ebs:user, ebs:ops, ebs:admin, without combinations/duplicates. Ops alone denotes an operator. Runner is a token type, not a User scope. User metadata.name is the stable global identity used as JWT sub; User labels do not grant permissions. There is no spec.admin field or automatic migration of historical objects.
- Runner deletion requires Offline or Evicted. Online, empty, and unknown phases return 409. Validate the actual object at deletion, including caller validation and UID/resourceVersion conditions. Single DELETE, per-item DeleteCollection, and dry-run obey this rule; collection deletion is non-atomic. This does not inspect Jobs, stop processes, or remove local files.
- MachineAccount names follow DNS1123 label rules; tokenTTLSeconds is 300–86400.

#### Multi-source state and Job validation

See the [shared fields](data-models.md#multi-source-snapshots-and-execution-plans) and [manifest/script contract](data-models~script.md#8-multiple-source-manifests-and-script-consumption). Apiserver validates persisted plans and immutability; Runner's local address rewriting never updates Job.

Validate manifest/state fields, source membership, and export boundaries. `SourcesReady()` derives readiness from the main source, non-nil manifest, complete associated-source commits/cloneURLs, and errors; no independent marker is stored. Confirmed main commits, normalized manifests, and source commits cannot change; completed plans are immutable. Controllers read repository files and resolve sources; apiserver does not query Git.

Associated sources may declare refFrom, commitID/a complete ref (or both direct fields), or omit all selectors for controller-side inheritance of the Snapshot primary branch. refFrom excludes both direct fields. CommitID takes precedence, but both must be valid. Explicit commitID must equal the resolved status value; ref-only entries may record the resolved full commit. Pinned results cannot change. Validate refFrom source existence, acyclic dependencies and manifestSource names. refValue belongs only to refFrom entries, requires a pinned dependency and becomes immutable once saved. A full-SHA refValue must match the resulting commit. Snapshot creation clears caller status, main updates cannot change spec, and status validates ownership, completeness, and staged immutability. Associated-source failure may retain a pinned main commit with error; Active package results must be fully ready or non-retryable failures.

Job payload remains a string. Its `source_plan` uses the shared `SourcePlan` type:

- Plans are optional for custom Jobs. Payload beginning with `{` must be a valid JSON object. When a plan is present, reject duplicate JSON fields, unknown plan fields, wrong types, noncanonical source_plan casing, and explicit null.
- Version is 1; manifest_present is an explicitly provided boolean. Sources contains one unique main and at most 16 uniquely named associated sources. Each requires a safe origin_url, logical `git-server:///git/...` clone_url, and full lowercase 40-character commit_id, not a runtime ref. With manifest_present=false, only main is allowed and exports must be absent.
- Exports follow manifest directory/archive exclusivity, source references, path safety, collision, and count limits. Archive.path suffix determines compression. Top-level payload origin_url/clone_url/commit_id must match main.
- Adding, removing, or changing source_plan after creation is forbidden. JSON whitespace/key order and fields outside the plan do not affect comparison; source/export array order does. Status cannot rewrite spec.

On Project and BuildInfo creation and ordinary updates, the API Server checks these top-level fields in `spec.buildPayload`:

- Reject `source_plan`, including null and case variants.
- If present, `timeout_seconds` must be a positive integer in seconds. Invalid values return `422 Invalid` at `spec.buildPayload.timeout_seconds`.
- `skip_check` is optional. Supply `[]`, a list of non-empty spec name strings, or `["*"]` with the wildcard alone. Names must not contain whitespace, path separators or `*`. Invalid values, including booleans, return `422 Invalid` at `spec.buildPayload.skip_check` or `spec.buildPayload.skip_check[i]`.

The BuildInfo Controller still handles malformed YAML and non-map roots.

Return Invalid/Forbidden field errors without payloads, URLs, or credentials. Admission checks structure and self-consistency, not existence in Git or Snapshot. Controllers pin sources; rpmbuild verifies checkout. No searchable payload mapping fields are added. Tests cover input combinations/formats, explicit commit consistency, immutability, source membership, path conflicts, readiness/error completeness, generated DeepCopy/OpenAPI, and minimal-field queries.

#### Gating-purpose admission

- Project creates and ordinary updates require DNS1123 usernames in `ebs.io/member-user.<username>`, roles of `owner` or `builder`, and at least one owner (422 otherwise). See [project quotas](#user-project-count-quota).
- Optional Project label `ebs.io/build-purpose` may only equal `gating`. Gateway checks caller permissions.
- Build creation, including dry-run, reuses its Project lookup to persist purpose. For ordinary projects, remove caller-supplied purpose rather than trusting it.
- Main Build updates cannot add/remove/change purpose; status retains metadata. Project changes affect only future Builds, for every build type.

### ES target claims for non-single Builds

ES claims provide cross-instance exclusion without process locks or etcd. Build Controller updates Build state and Pending incremental packages, but never accesses claim indexes. `pkg/registry/ebs/build/claims.go` orchestrates claims/recovery over ES create-only, real-time GET, CAS, and PIT scans.

The latest non-single admission query retains descending creation order and Limit=1, projecting only data.metadata.name and data.status.phase. Published-full existence uses internal `ESStore.Exists`, reusing List's scope/selectors with one `_search`, size=1, `_source=false`, track_total_hits=false, no PIT/sort/object decoding. Empty hits mean absent; timeout, shard failure, or incomplete results are errors, not absence. Public API/mapping/admission rules do not change.

#### Scope and storage

- The target is `(project name, spec.arch)`. Different targets run concurrently; at most one nonterminal full/incremental/specified Build per target is admitted through this protocol. Single creation/completion does not affect claims.
- Alias `ebs-build-target-claims` initially points to `ebs-build-target-claims-v1` with one write index. All instances use the same index/routing. Do not switch indexes during online creation without coordination: the same ID could exist in two physical indexes.
- Document ID is lowercase SHA-256 of the compact UTF-8 JSON array encoding the target pair, not ambiguous concatenation. Recheck the raw pair after reading; mismatches fail and alert.
- Strict mapping uses keywords for identity/state and dates for times, without Project credentials or complete Build spec.

| Field | Meaning |
| --- | --- |
| project / arch | Original target pair |
| claimID | Random UUID distinguishing successive claims |
| buildName | Non-reused UUID-form Build name |
| state | Reserved, Creating, Bound, Releasing |
| createdAt / updatedAt | UTC observation times, never an ownership lease |
| releaseReason | CreateNotSent, CreateRejected, Terminal, or Deleted when Releasing |

Claims have no TTL. Heartbeats, age, and request timeouts do not release them. Updates/deletes always use current seq_no/primary_term and verify claimID and Build identity. After conflict, reread instead of attaching an old decision to a new version.

#### Creation protocol

1. Complete authentication/authorization, defaulting, field/Project-package validation, and admission; fix the Build name. An existing name returns 409 AlreadyExists, not idempotent success or update. Subsequent persistence cannot regenerate UID or alter the target.
2. `_create` a Reserved claim at the fixed ID. Existing ownership returns 409 Conflict with the owning Build name. Read failures cannot be bypassed.
3. After acquisition, query the latest same-target non-single Build (`ebs.io/build-type!=single`, limit=1, no phase filter). Continue only if absent or Success/Failed/Aborted. Otherwise release this Reserved claim and reject. Empty/unknown phases are nonterminal; query failure also blocks creation. Checking only the newest does not rule out older historical nonterminal objects.
4. Incremental/specified additionally requires a same-target full Build with Success/publish. Absence returns 412 FullBuildRequired and releases Reserved; query errors remain errors. Full bypasses this historical-success gate.
5. CAS Reserved → Creating. Only the request that confirmed this transition may send one Build create-only write. Other instances/recovery must never resend it, and ES transport must not automatically retry it.
6. After confirming Build creation, CAS to Bound and return the normal create result. If Bound persistence fails after confirmed creation, still return the created Build, log the error, and let recovery repair the claim. Creating continues blocking competitors.

Reserved is the pre-send boundary. Recovery may CAS Reserved → Releasing and delete it; the original request's subsequent Creating CAS then fails and must not send Build creation. Cancelling a still-live Reserved request is a retryable race, not an exclusion violation.

Dry-run checks current claims/history without writing or reserving capacity. Success does not guarantee a later real POST will acquire the claim.

#### Write outcomes and responses

| Outcome | Required handling |
| --- | --- |
| Unknown claim `_create` | Real-time GET fixed ID; continue only for the same claimID. Another owner conflicts; absent/read failure returns a temporary error without creating Build. A late Reserved claim can be scanned safely |
| Unknown Reserved → Creating CAS | Do not send Build creation, even if GET shows Creating. Retain the claim for confirmation/manual resolution; do not create a second sender |
| Build write definitely not sent | CAS Releasing/CreateNotSent, delete, and preserve the original error |
| Build write definitively rejected without persistence | CAS Releasing/CreateRejected and delete, preserving the error. Use only with proof; timeout/5xx is not proof of no write |
| Unknown Build write | GET fixed Build ID; matching name/project/target confirms persistence and permits Bound. Absent/read failure retains Creating, returns a temporary error, and neither replays POST nor releases |
| Unknown Bound CAS or claim deletion | GET to confirm target state/absence. Stop old cleanup upon another claimID; if still owned, resume the appropriate recovery using the latest version |

A crash after Creating but before sending is indistinguishable from a sent yet invisible write through one GET. **Creating + Build NotFound is never automatically released.** Continue confirmation and alert. Manual release requires isolating the original sender and ruling out late ES creation; process exit or a fixed delay alone is insufficient. Safety takes precedence over automatic availability in this window.

#### Release on terminal state and deletion

Apiserver releases claims after `/status`, `/abort`, DELETE, or per-item DeleteCollection persistence:

- After a terminal write, real-time GET verifies matching name/project/target and Success/Failed/Aborted, then CAS Releasing/Terminal and delete. A matching existing Build can first confirm a Creating claim as Bound. Never release before Build persistence succeeds.
- DELETE first validates permissions, preconditions, and eligibility. After physical deletion, verify ownership using the deleted object's identity, then CAS Releasing/Deleted and delete. A deletion marker with outstanding finalizers is not physical deletion.
- Bound + real-time Build NotFound can release as Deleted because Bound proves the sole create completed and replay is forbidden. Creating + NotFound cannot. Identity mismatch retains the claim and alerts; never mutate a replacement object.
- Release failure after a successful business write does not change that operation's success response. Log and compensate by scanning. A retained claim blocks new work rather than allowing two Builds.
- Any instance can conditionally delete Releasing; old cleanup stops immediately if claimID changes.

Terminal Build phase cannot change to another terminal or nonterminal value through `/status`; allowed supplementary status fields may still be completed. ResourceVersion alone cannot prevent deliberate rollback after rereading. Build names must never be reused after deletion. Callers guarantee non-reuse; apiserver keeps no historical-name ledger.

Exclusion covers the Build object's lifecycle, not physical execution. Aborted/deleted Builds may still have running Jobs; controllers must stop old work and prevent late publication.

#### Multi-instance recovery and rollout

- Recovery starts after ES initialization, scans immediately and every 30 seconds in pages of 100, and uses service-lifetime cancellation and existing ES timeouts.
- Every replica may scan without leader election. Search supplies candidates only; real-time GET supplies current identity/version before action. CAS conflicts end that attempt; refresh lag delays cleanup but never authorizes creation.
- Reserved becomes Releasing/CreateNotSent and is deleted. Creating confirms the matching Build and becomes Bound, or remains with alerts on NotFound. Bound remains while nonterminal, releases when terminal/absent. Releasing is conditionally deleted. Read errors never release; one item failure does not stop the page.
- Requests encountering a claim return Conflict, not unbounded waits. Logs include target, claimID, Build name, state, operation, and outcome, not spec. Metrics track acquisition conflicts, recovery failures, unconfirmed Creating count/age without target or Build-name labels.
- When introducing this protocol, pause creation, stop all old instances, reconcile historical nonterminal Builds by target, create Bound claims for those continuing, then start the new version. The history gate cannot resolve multiple historical nonterminal Builds. Do not mix protocols or write Builds directly to ES.
- Restore Build and claim data together and verify consistency before reopening creation. Clearing the claim index is not recovery.

#### Implementation and verification

ES owns private mappings, aliases, create-only, real-time reads, CAS, and scans. `claims.go` owns claim records/raw versions. Build storage separates input validation from final persistence without duplicating admission. A local lock is not part of the safety argument. Release callbacks run after successful persistence, not in a must-succeed-before-delete hook. Server owns scanner lifetime; Build Controller needs no ES privileges or release API.

Test same-target concurrent creation, parallel targets, single bypass, missing buildType, dry-run, history gates, crashes/unknown outcomes at every boundary, late writes, Reserved/Creating races, terminal immutability, delete preconditions, claim replacement, multi-instance scanning, and restart recovery.

### Explicit Job abort

#### Endpoint and transitions

```http
POST /apis/ebs/v1/projects/{project}/jobs/{name}/abort
Content-Type: application/json

{"uid":"<Job metadata.uid>","reason":"Stop this job"}
```

- Only nonempty uid (required) and reason (optional, at most 1024 Unicode characters) are accepted. Malformed input returns 400; field errors return Kubernetes Status 422. Gateway checks user permission; apiserver checks UID/state and records no actor identity.
- Return 200 with the complete current Job. Pending/Running atomically becomes Aborted, endTime is server time, and message is reason or `job aborted by user`. Preserve spec, metadata, runner, startTime, stage, and artifact fields. There is no Aborting phase.
- Existing Aborted/Succeeded/Failed returns unchanged, including message/endTime. Unknown/empty phase returns 409; absence returns 404; UID mismatch returns 409 to protect same-name replacement.
- Use etcd atomic updates/CAS. On bounded conflicts, reread UID/phase and reevaluate; exhaustion returns 409. The first persisted terminal result wins. If assignment wins first, abort preserves runner; if abort wins, assignment cannot overwrite it.
- A timeout is unknown: GET the same name and verify UID. Show an actual terminal result; if still nonterminal, retry abort with the same UID. Do not infer success or failure from timeout.

#### Terminal protection and writer contract

Once Job phase is Succeeded/Failed/Aborted, no status change is allowed; semantically equivalent retries are accepted, other writes return 422. This covers status PUT/PATCH; main updates retain old status. It does not define a complete nonterminal transition matrix.

Scheduler, Runner, and Job Controller must supply resourceVersion for status writes. On conflict they reread and decide again, stopping at terminal state rather than replaying old status with a new version. Abort itself requires UID, not a frontend-fetched resourceVersion. Ordinary updates cannot replace abort authorization.

Aborted/endTime denotes logical cancellation, not process termination. Runner reacts asynchronously through Watch and may continue while offline. No physical-stop deadline or cascading abort of parent Build/BuildInfo/other Jobs is promised; see [Runner abort](runner.md#87-active-job-abort).

#### Abort verification

Cover Pending/Running and repeated abort, all terminal states, 404/UID mismatch/input boundaries, concurrent assignment/completion/controller failure, terminal protection through PUT/PATCH, response-loss confirmation, and runner preservation so assigned-job Watch observes Aborted.

### Build deletion finalizers

Apiserver permits deletion only of terminal Builds, rejecting Pending/Prepared/Processing. Success/publish may be deleted only for the latest published Build of the same Project and architecture. Success/build (single or publishing disabled), Failed, and Aborted may be deleted. Nonterminal Builds must first be aborted and confirmed terminal; terminal Build does not prove its Jobs stopped.

Single DELETE, per-item DeleteCollection, and dry-run share eligibility checks. Rejection returns 409 without deletionTimestamp or child cleanup. Collection deletion stops on rejection without rolling back previously accepted items. Validation and deletion marking use the same read object/version with ES CAS; races return Conflict. Gateway handles permission separately and does not duplicate the state gate.

Creation (including single builds) and non-single deletion share a durable Project/Arch admission claim, coordinated with ES create-only/CAS across apiservers. Creation releases it after confirmed persistence; non-single deletion may release it once publication is safely detached, while physical cleanup continues. Recovery scans claims after restart; dry-run only reads. Non-single deletion rejects other live active Builds and live baseBuildRef dependencies. Deleting Builds are excluded from latest-publication and dependency checks; their pending pointer changes remain protected by admission. Terminal stage and baseBuildRef are immutable. Published deletion rolls back to the frozen baseBuildRef; an empty reference withdraws publication, allowing the last release to be deleted.

Single builds are not publication baselines. Deleting a terminal single Build neither reads nor creates target admission claims, and other builds being created, running or deleting on that target do not block it. Single cleanup does not block new build creation. It does not query other builds or check baseline references. Terminal-state checks, UID/resourceVersion preconditions, dry-run, finalizers and child draining remain unchanged. Single creation still uses admission and may proceed after publication detachment. Retries of already accepted deletion do not reacquire admission or touch a newer owner.

The internal `POST /apis/ebs/v1/projects/{project}/builds/{name}/release-admission` accepts `uid` and `resourceVersion`. Trusted controllers call it only after Artifact Manager fences the old publisher and durably confirms current no longer references it. Gateway exposes no such route. API Server verifies identity, version, terminal deletion state and search visibility of deletion, then releases only the matching Deleting claim using ES version/claim ownership checks. Search errors or stale visibility retain admission. Missing claims and claims belonging to another Build are idempotent success without modifying the new owner. Existing Releasing recovery handles lost CAS responses; no rollback-completion marker is added.

Baseline selection, successful full-baseline existence and latest non-single admission queries filter `metadata.deletionTimestamp=null` before applying limits, so a deleting latest Build does not hide an earlier valid baseline.

Deletion refusals retain HTTP 409/Conflict and expose stable causes in Status.details.causes[].reason: BuildNotLatestPublished, BuildDependency, and BuildTargetBusy. Messages identify the relevant builds; UID/resourceVersion mismatches remain generic Conflict responses.

Upgrade Artifact Manager first, then all API Server instances, then Controller Manager. The new controller requires `release-admission`. Older Artifact Managers reject rollback retries after a newer publication.

If deletion started before the upgrade and the RpmRepo already has `CleanupReady=True` or is absent, the controller skips early release. Physical Build deletion releases any remaining admission claim owned by that Build. The API Server recovery scan handles failed release callbacks.

Creation adds `ebs.io/build-cleanup`, preserving other valid finalizers. DELETE marks deletion rather than removing a protected object; repeat deletion preserves the build result. Accepted deletion does not mean cleanup finished.

Controller Manager removes its finalizer through a resourceVersion-protected main update, retaining spec/status and other metadata. During deletion, spec changes, deletionTimestamp clearing, and finalizer additions are forbidden. Removing the last finalizer triggers physical deletion and claim-release callbacks. Marking deletion alone cannot release a nonterminal claim; terminal runtime claims remain released, while non-single deletion releases its separate admission claim after confirmed publication detachment; physical deletion remains a fallback for releasing its own claim. Gateway exposes no Build PUT/PATCH bypass.

[Build Controller cleanup](controller-manager~build-controller.md#57-build-deletion-and-derived-api-resource-cleanup) owns child orchestration. DELETE does not traverse children synchronously or call Artifact Manager. There is no generic ownerReferences garbage collector or cascading guarantee from propagationPolicy.

BuildInfo similarly receives `ebs.io/buildinfo-cleanup`. Its controller cleans owned Job, OldJob, and BuildGraph resources, then removes its entry through main Update. DELETE does not alter terminal results, delete the parent Build, or transfer cleanup ownership. Its controller stops dispatch and graph production during deletion.

- Controllers observe parent deletion before creating children/starting repository operations; generic child admission does not reread Build/BuildInfo.
- BuildGraph retains BuildInfo owner UID and deletion checks.
- RpmRepo confirms drained production through irreversible `CleanupReady=True`; see below.
- Controllers stop production, wait for existing operations, and rescan. New retain archival checks the parent Build; existing migration and delete archival are not blocked by parent deletion.

Build/BuildInfo/RpmRepo mappings include data.metadata.deletionTimestamp for `metadata.deletionTimestamp!=null` polling. BuildGraph cleanup need not wait for Jobs. Job/OldJob cleanup waits for RpmRepo CleanupReady=True, not merely a momentarily empty checkpoint.

Verify phase/stage eligibility, single/collection/dry-run parity, status/delete CAS races, last-finalizer physical deletion and claim release, and [end-to-end deletion failures](controller-manager~build-controller.md#103-deletion-protocol-acceptance). Extreme late-creation failures may leave child resources; cross-store atomic deletion is not promised.

### RpmRepo deletion finalizer

Creation adds `ebs.io/rpmrepo-cleanup`; DELETE only marks deletion. Main updates may remove this entry only when the old object is deleting, CleanupReady=True, and both repository/release transitions are empty. Status retains finalizers.

CleanupReady accepts only True with reason=OperationsDrained, requiring both transitions empty at write time. Once confirmed, it cannot be removed or made non-True, and no new transition may be recorded. Duplicate condition types are rejected. DeletionTimestamp has a date mapping for polling.

Apiserver never contacts Artifact Manager directly. RpmRepo Controller drains operations, confirms repository-file cleanup, and removes the finalizer; see its [deletion protocol](controller-manager~rpmrepo-controller.md#7-deletion-convergence-and-parent-coordination).

### Job archival and deletion (ebs-oldjobs)

Apiserver owns API lifecycle/archival storage; Job Controller owns data cleanup and finalizer progress. Upper-level business logic guarantees uploads, input consumers, and archive writers are drained. There is no Runner stop-acknowledgement protocol; terminal Job state does not prove uploads stopped.

Every source Job deletion first archives to OldJob, then removes the source. Only API data migrates, not logs, RPMs, or manifests. Retain keeps OldJob; delete continues through OldJob artifact cleanup and archival deletion. ES failure retains the source; it cannot fall back to deleting files directly.

| Finalizer | Owner | Removal prerequisite |
| --- | --- | --- |
| `ebs.io/job-archive` | Source Job | Complete archive confirmed; delete intent handed to OldJob when applicable |
| `ebs.io/job-cleanup` | OldJob | Source gone, migration transferred, data cleanup successful |

Creation adds the appropriate entry without removing others. Default finalizers do not start migration. Ordinary/status updates cannot bypass lifecycle constraints. Historical scanning records intent only; `--job-history-action=delete|archive` defaults to delete. Disabling GC/changing policy neither revokes recorded intent nor automatically removes retained OldJobs.

#### Endpoints and boundaries

| Method and path | Purpose | Result |
| --- | --- | --- |
| `POST /apis/ebs/v1/projects/{project}/jobs/{name}/archive` | Record retain intent or resume migration/deletion; mark source and persist frozen snapshot idempotently | 200 Job confirms the frozen snapshot, not source removal |
| `GET /apis/ebs/v1/projects/{project}/jobs/{name}/archive` | Read durable migration outcome without requiring a live source | 200 identity/phase, or 404 |
| `GET /apis/ebs/v1/projects/{project}/oldjobs/{name}` | Real-time archival read | 200 Job or 404 Status |
| `GET /apis/ebs/v1/projects/{project}/oldjobs` | Project pagination | 200 JobList |
| `GET /apis/ebs/v1/oldjobs` | Internal cross-project pagination | 200 JobList |
| `DELETE /apis/ebs/v1/projects/{project}/oldjobs/{name}` | Request deletion | 200 marked Job, 404 if absent, 409 on precondition conflict |
| `PUT /apis/ebs/v1/projects/{project}/oldjobs/{name}/finalizers` | Complete internal cleanup | Latest Job; last entry removal physically deletes via ES CAS |

OldJob reuses Job/JobList without a new Go type or GVK. Discovery exposes get/list/delete and finalizers, not ordinary create/update, Watch, DeleteCollection, status, or abort. Gateway exposes project GET/List only. Archival, finalizers, and global List are internal; jobs queries do not merge oldjobs.

`registry/ebs/job` freezes/migrates sources; `registry/ebs/oldjob` owns snapshot confirmation, deletion intent, finalizers, and restricted REST wrappers. ESStore supplies generic reads/pagination, identity-preserving create-only snapshots, and CAS lifecycle persistence. Lifecycle and ordinary updates share finalizer-completion deletion mechanics without exposing all generic write methods on OldJob.

#### Delete intent and finalizer updates

1. Job DELETE accepts DeleteOptions, checks supplied UID/resourceVersion, and validates Succeeded/Failed/Aborted in the same etcd CAS. Nonterminal, empty, or unknown phases return 409 unchanged. Terminal deletion records action=delete and deletionTimestamp while retaining spec/status/archive finalizer. DeleteCollection and dry-run apply the same gate. Repeated deletion is idempotent; acceptance does not confirm removal.
2. Callers abort nonterminal Jobs first and confirm terminal state. Job Controller requires terminal phase and nonzero endTime before archival; it does not call abort during deletion. An anomalous deleting nonterminal object is retained and reported.
3. For delete intent, confirm the persisted OldJob has a deletion marker before removing the source archive finalizer. Data cleanup waits until the source disappears so restarts cannot lose intent.
4. OldJob DELETE retains cleanup finalizer. Job Controller follows [data cleanup](controller-manager~job-controller.md#54-oldjob-data-cleanup), then removes its entry; final physical deletion uses CAS.
5. Failure/unknown outcomes retain objects and recovery state. Timeouts never force finalizer removal. Dry-run writes no intent, archive, or data-plane effects.

Internal project-scoped PUT jobs/{name}/finalizers and oldjobs/{name}/finalizers use the archive precondition body. They remove only the component's entry on a deleting object, retaining business fields, markers, and other entries. Before source finalization, the server checks archive UID/digest against the frozen source; delete intent additionally requires the same-UID OldJob to be deleting. An old retain decision cannot finish newer delete intent. OldJob finalization requires Transferred. Retain completion does not send another Job DELETE, which would upgrade intent.

Gateway exposes neither endpoint. Component-level fine-grained authorization remains unfinished; mTLS identity alone does not imply these calls are already narrowly restricted.

#### Project retention validation

Validate [`ebs.io/job-retention-period`](data-models.md#project-job-retention) consistently. Values must match `^[1-9][0-9]*[hd]Validate [`ebs.io/job-retention-period`](data-models.md#project-job-retention) consistently. Values must match  and fit in a `time.Duration` (`1d` equals `24h`). Reject explicit empty values, `0d`, `-1d`, `1.5d`, `1d2h`, or overflow with `422 Invalid` identifying the metadata key. Do not default an absent key.

- Apply existing Project write permissions. Validate the **annotation** on creation and ordinary updates, allow removal, and never read policy from a Project label.
- Job creation accepts only the **label** for this key and rejects a matching annotation. Ordinary updates cannot add, remove, or change the label. Status updates preserve metadata. Do not reread Project during validation; its configuration may already have changed.
- OldJob inherits the frozen label in its snapshot digest and existing ES label index. No new fields, mapping changes, or ES TTL. The [Job Controller](controller-manager~job-controller.md#job-retention) evaluates expiry; DELETE admission stays unchanged.

#### Intent and frozen snapshots

Archive requests accept only two required preconditions, not a caller-supplied Job body:

```json
{
  "preconditions": {
    "uid": "3ba54647-c46c-4361-93c3-d5874a4c4faa",
    "resourceVersion": "123456789"
  }
}
```

State lives in the existing source and archive, not a separate coordinator:

- Server-owned source annotation `ebs.io/job-archive-action` stores retain/delete. Ordinary creation strips it; main updates cannot change it and status retains metadata.
- Intent and deletionTimestamp change in one etcd CAS. A terminal deleting source is the immutable business snapshot, allowing only controlled lifecycle changes and other owners' finalizer removal. Archival verifies terminal state/nonzero endTime within CAS.
- OldJob uses common `Document`, with full Job in data and no extra archive record. UID comes from metadata and digest is computed from normalized business contents. After source disappearance, OldJob deletionTimestamp determines delete versus retain. Public resourceVersion is ES-based; source version is only a CAS precondition, not snapshot identity.

| Action | Initial entry | OldJob outcome |
| --- | --- | --- |
| retain | Historical archive policy calls POST archive | Retain until OldJob DELETE, including Project expiry cleanup |
| delete | Ordinary Job DELETE, historical delete, or Build deletion | Continue deleting OldJob after migration |

First retain requires a terminal, non-deleting source with endTime and an existing, non-deleting parent identified by build-name. Existing delete intent does not require the parent to exist. Recovery of recorded intent is not blocked by parent deletion.

DELETE may upgrade retain → delete only. It competes with source finalization on the same version: if DELETE wins, stale retain finalization conflicts; if the source disappears first, DELETE returns 404 and the caller may delete OldJob explicitly.

Frozen contents retain identity, creationTimestamp, generation, labels, business annotations, ownerReferences, spec/status. OldJob clears source resourceVersion, deletion time, managedFields, migration annotation, and every source finalizer, then initializes cleanup. Other finalizer owners finish on the source. Mutable lifecycle metadata is excluded from the digest, so intent upgrades/other finalizer removal do not change snapshot identity.

#### Archive commit and concurrent deletion

Each archive attempt builds one normalized source snapshot, computes its digest, then adds the cleanup finalizer to that snapshot for a create-only ES write. After either a successful create or a conflict, a real-time GET must confirm the OldJob UID and digest. Never overwrite an existing archive's deletion marker or finalizers.

For delete intent, conditionally DELETE OldJob before finalizing the source. Each source finalization request reads OldJob once to obtain its UID, digest, and deletion marker together. The source CAS checks the UID and digest and requires the marker if the current source intent is delete. Physical removal rechecks UID/resourceVersion. Other finalizers keep the source alive.

Removing the source finalizer and physically deleting the source are separate writes. If only the first succeeds, an empty-finalizer source remains. Job Controller rereads current identity/version and calls the same finalizers endpoint; the server again checks archive and intent, then completes removal. Migration remains Stored until then; OldJob data cannot be cleaned early.

Removing the final OldJob finalizer physically deletes its entire ES document by current seq_no/primary_term, without a tombstone. Upper-level logic must first drain **all** archive writes/retries, including already-sent requests, and never archive again afterward. Source NotFound alone does not prove requests are drained. Apiserver adds no cross-instance drain or late-recreation fence. etcd retains no full archival copy after source removal.

GET archive returns `{uid, action, digest, phase}` without contents:

| Phase | Meaning |
| --- | --- |
| Pending | Intent recorded; ES archive not confirmed; digest omitted |
| Stored | Matching UID/digest archive confirmed; source still exists |
| Transferred | Archive confirmed and real-time source read returns NotFound |

While the source exists, use its action and compare normalized source/archive digests. Afterward, derive action from OldJob deletionTimestamp. GET is read-only; read failures do not confirm completion, mismatches conflict. After both objects are deleted, GET archive returns 404 with no remaining migration receipt.

| Scenario | Recovery |
| --- | --- |
| ES failure, unknown write, or restart | Keep frozen source; inspect durable phase and retry create-only for the same snapshot when appropriate |
| Archive stored, source deletion failed | Confirm the existing archive, retry finalization, never write a different snapshot |
| Early OldJob DELETE | Mark it, but wait for Transferred before data cleanup/finalization |
| Retain upgraded to delete | Hand intent to OldJob before releasing source finalizer |
| OldJob already deleting | Confirm the same archive without overwriting lifecycle state |
| OldJob finally deleted | Both OldJob/archive reads return 404; upper layer prevents new archive writes |
| Permission/input/contract error | Report and retain recovery entry points until repaired |

After unknown outcomes, reread source/migration state, not just a new version for an old decision. POST archive 200 confirms immutable persisted contents, not source deletion.

#### Documents, mappings, and queries

Alias ebs-oldjobs initially targets ebs-oldjobs-v1 with one shard/replica and dedicated oldJobIndexMapping. Document ID is `{project}/{jobName}`; names are not reused within a project, and UID is still checked.

| ES field | Mapping |
| --- | --- |
| apiVersion, kind, documentID, metadata.name/namespace | keyword |
| metadata.creationTimestamp, data.metadata.deletionTimestamp | date |
| metadata.labels | nested keyword key/value |
| data | object, dynamic:false; complete archived Job |
| data.status.phase/stage/runner | keyword |
| data.status.startTime/endTime | date |

Root dynamic is strict; payload/messages are not dynamically indexed. Lifecycle writes update metadata projection and data together with CAS and refresh=wait_for. Public versions use ES encoding, not the archived etcd version.

GET uses real-time ES reads. GET/List supports includeFields/excludeFields and common labels. Field selectors cover metadata.name/namespace, status.phase/stage/runner, and `metadata.deletionTimestamp!=null` (present/non-null). etcd Job List offers the same deletion selector. Both intents mark deletion, so lifecycle polling scans deleting objects rather than all historical objects carrying default finalizers.

List uses creationTimestamp desc, documentID desc, PIT, and limit/continue; tokens bind resource, project, filters, and projection. Reject Watch, resourceVersion, and resourceVersionMatch; object versions are not Watch cursors. Physically deleted documents disappear from queries. OldJob has no TTL. DELETE checks lifecycle/concurrency, not parent Build or retention age; internal callers use current UID/version.

#### Archive and deletion verification

Common checks are in [testing and acceptance](#10-testing-and-acceptance). Verify:

| Scenario | Assertion |
| --- | --- |
| Intent/freeze transaction failure | No partial intent, no ES write, source finalizer retained |
| Retain/delete, parent deletion, source finalization races | Monotonic upgrade, delete archival survives missing parent, no lost intent or waiting cycle |
| ES success/failure/lost response/replica takeover | Create-only plus UID/digest confirmation; no confirmation by name or phase alone |
| Lifecycle version/metadata changes | ES public version, stable business digest, no overwriting deletion markers |
| Other finalizers or early archive deletion | Preserve other entries, wait for Transferred |
| Nonterminal delete or prolonged ES failure | 409 without intent; no archival bypass |
| Restarts around intent, archive, source finalizer, and physical deletion | Resume durable phase, finish empty-finalizer source, preserve OldJob delete intent |
| Transfer and final cleanup | No full etcd copy after transfer; upper layer drains writes/retries before ES CAS deletion |
| Pagination, projection, deletion filters | No missing pages; deleting Job/OldJob discoverable without Watch or permanent full-history cache |

## 7. IAM and internal security boundaries

This section defines public account resources, internal authentication, and component access. Section 1 defines the division of responsibilities.

### IAM API

Enabling IAM registers cluster-scoped User and MachineAccount resources:

```text
GET    /apis/iam.ebs/v1/users
POST   /apis/iam.ebs/v1/users
GET    /apis/iam.ebs/v1/users/{name}
PUT    /apis/iam.ebs/v1/users/{name}
PATCH  /apis/iam.ebs/v1/users/{name}
DELETE /apis/iam.ebs/v1/users/{name}

GET    /apis/iam.ebs/v1/machineaccounts
GET    /apis/iam.ebs/v1/machineaccounts/{name}
PUT    /apis/iam.ebs/v1/machineaccounts/{name}
PATCH  /apis/iam.ebs/v1/machineaccounts/{name}
DELETE /apis/iam.ebs/v1/machineaccounts/{name}
```

MachineAccount has no public POST: internal registration atomically creates account and initial credential. PUT/PATCH may change tokenTTLSeconds and, for service accounts, projects/permissions. Type is immutable.

```yaml
apiVersion: iam.ebs/v1
kind: User
metadata:
  name: alice
spec:
  enabled: true
  scopes:
    - ebs:ops
  displayName: Alice
  email: alice@example.com
  quota:
    projects: 20
```

#### User project-count quota

Only owned Project count is limited through `User.spec.quota`; no public quota resource is introduced. Build/Job counts, CPU, memory, duration, artifact capacity, and scheduling are unaffected.

| Field | Type | Initial registration value | Meaning |
| --- | --- | --- | --- |
| spec.quota.projects | Optional int32 | 20 | Maximum concurrently owned projects; absent means unlimited, zero forbids creation, negative/noninteger values are invalid |

- Password/OAuth registration explicitly writes 20 and does not accept caller-selected quota. Ordinary User create/read/update does not backfill missing quota. Missing quota/projects means unlimited without historical migration.
- User PUT/PATCH manages quota; removing it lifts the limit, restoring 20 requires an explicit value, and unrelated updates retain it. Gateway permits only Admin login JWTs to manage quota; apiserver validates values/versions. Authentication, password/credential changes, and profile updates must not reset quota.
- Lowering below current use succeeds without deleting projects. Taking ownership of additional projects is blocked until use falls below the limit. Existing project updates/builds/deletion continue. Admin, Ops, and ordinary users use the same counting rules; Admin is not implicitly unlimited.
- Count all project types by `ebs.io/member-user.<username>=owner`. Each owner uses one slot; builders use none. Gateway assigns the creator as an owner. API Server does not authorize end users.
- Removing or demoting an owner frees their slot once visible to ES. Deleting projects count until physically removed. Clean up memberships before reusing a username, since the new account inherits any remaining labels.

Creation and membership changes:

1. On creation, addition or promotion, fetch only the new owners' names, UIDs, enabled states, deletion markers and quotas. Missing, disabled or deleting owners cause 422. Do not recheck existing owners' quotas.
2. For each new owner with a quota, use ES `_count` with key/value on the same nested label. Reject the entire write if any owner is at capacity. Dry-run validates without reserving slots.
3. Removing or demoting an owner must leave an active owner. Before disabling or deleting an active User, list all their owned projects by label, projecting only names and labels. Each must have another enabled, non-deleting owner, otherwise return 403 (`LastProjectOwner`). Fail closed on unavailable or incomplete queries.
4. An in-process read/write lock coordinates Project and User writes from validation through persistence. There is no cross-document transaction across replicas. Avoid concurrent removal, disablement or deletion of co-owners through different replicas.

This is a soft quota: concurrent requests, search-visibility lag, or concurrent quota changes may exceed it. Two requests observing 19/20 may both succeed, leaving 21 projects. No automatic deletion follows; subsequent checks block creation until use falls or the limit rises. Deletion needs no slot-release or recovery protocol.

Initial User mapping defines data.spec.quota.projects as an integer. Operators update deployed mappings, quotas, and missing owner labels; no usage claims need initialization. Direct ES editing is not a supported routine management path.

Reuse User PUT/PATCH with version conflicts; there is no new quota endpoint. Project over-quota errors are Kubernetes Status, HTTP 403 Forbidden/reason Forbidden, with stable `ProjectQuotaExceeded` message prefix and owner/limit/used, not HTTP 429. The structured `details.causes[].reason` distinguishes `ProjectQuotaExceeded` from `LastProjectOwner`. Invalid values return 422, JSON/type errors 400, version conflicts 409, and unavailable User/count queries 503 without committing changes.

Verify owner/builder differences, deleting projects, same-name users, accepted concurrent overage, fail-closed reads/counts, minimal projections, and no User writes, alongside the [common checks](#10-testing-and-acceptance).

#### Machine accounts

MachineAccount stores purpose, token lifetime, and service authorization; Gateway handles [token exchange](ebs-gateway.md#machine-token).

```yaml
apiVersion: iam.ebs/v1
kind: MachineAccount
metadata:
  name: runner-site-a
spec:
  type: runner
  tokenTTLSeconds: 3600
```

Metadata.name is the globally unique DNS1123-label client ID. TokenTTLSeconds ranges from 300 to 86400 seconds, defaults to 3600 on creation, and is subsequently Admin-editable. Exchange callers cannot override it. Changes affect only newly issued tokens, not existing expiry times.

```yaml
apiVersion: iam.ebs/v1
kind: MachineAccount
metadata:
  name: release-management
spec:
  type: service
  tokenTTLSeconds: 3600
  projects:
    - openeuler-24-03-lts-next
  permissions:
    - projects:update
```

Type `runner` obtains Runner tokens; `service` covers automation such as package synchronization and gating without per-business account types.

- Omitted type defaults to runner; explicit empty/unknown types fail. Existing typeless accounts read/authenticate as runner without GET writeback. Type is immutable.
- Internal registration accepts type, tokenTTLSeconds, projects, permissions; account and credential remain one atomic document creation.
- Projects is a duplicate-free list of exact project names or `*`. The wildcard covers existing/future projects but not operation permissions; it must appear alone. Reject mixtures, duplicates, and partial patterns such as demo-*. Names follow Project syntax; projects need not exist yet. Scope binds names, so same-name replacement remains authorized, but writes still check current UID/version.
- Permissions supports only `projects:update`, `builds:create`, `builds:abort`, independently without inheritance. Each applies to every listed project; use different accounts for different permission combinations. No separate RBAC object or per-project permission map is added.
- Projects:update covers the entire Project main resource, not just package lists, subject to field/version validation. Builds:create creates Builds; builds:abort invokes Build `/abort`. Public reads use anonymous requests, without added read permissions or implicit dependencies on write permissions.
- Either empty authorization list gives a service account no resource permissions, though token exchange is allowed. Runner accounts cannot have nonempty service lists. Unknown permissions, duplicates, and invalid types fail before reserving the name or writing credentials.
- Gateway Admin manages registration/updates. Updates retain immutable type, metadata, and private credentials. PUT carries current resourceVersion; PATCH can carry it or JSON Patch test. Conflicts return 409 without overwrite. Gateway checks the current account by name: permission changes affect later requests without new tokens, not already admitted work. An unexpired token becomes usable again if a same-name service account is recreated, using current grants.
- Internal credential authentication accepts only name/clientSecret and returns name, effective type, and lifetime, never caller-declared account attributes. Strict mapping indexes data.spec.type/projects/permissions as keywords; absent grant fields mean empty lists. Use [mapping upgrades](#mapping-upgrades) for deployed indexes.

Registration and updates share validation. Tests preserve type separation, wildcard exclusivity, and credential retention during lifetime/grant edits; Gateway's design defines request authorization.

#### Internal registration and authentication

```text
POST   /internal/iam/v1/users/register
PUT    /internal/iam/v1/users/{name}/password
POST   /internal/iam/v1/users/authenticate
POST   /internal/iam/v1/users/{name}/credentials
GET    /internal/iam/v1/users/{name}/credentials
DELETE /internal/iam/v1/users/{name}/credentials/{id}
POST   /internal/iam/v1/machineaccounts/register
POST   /internal/iam/v1/machineaccounts/authenticate
```

Password registration request:

```json
{
  "username": "alice",
  "password": "user supplied password",
  "displayName": "Alice",
  "email": "alice@example.com"
}
```

Success returns 201 `{"username":"alice"}` after atomically creating User and the initial credential. Username is a DNS1123 label up to 63 characters; password length is 12–128 characters; nonempty email must be valid. Enabled is fixed true. Password registration of username admin assigns ebs:admin; other names receive ebs:user. Callers cannot supply metadata, labels, scopes, enabled, or other privilege fields. Duplicate name returns 409, invalid request 400. Operators should register admin before opening anonymous password registration to prevent name capture.

The User and Argon2id hash are saved in one create-only ES write. No registering state or compensating partial-user workflow is needed.

Machine registration request:

```json
{
  "name": "runner-site-a",
  "clientSecret": "base64url-encoded-random-secret",
  "type": "runner",
  "tokenTTLSeconds": 3600
}
```

Return 201 `{"name":"runner-site-a"}` without echoing the secret. Management generates the secret with a cryptographically secure source: at least 32 bytes of entropy, Base64URL without `:`, encoded length at most 256 characters. Validate name/lifetime before atomically writing account and Argon2id hash. Duplicate name returns 409, invalid input 400. Service registration adds projects/permissions with type=service. Public reads expose authorization data, not hashes; authentication does not copy authorization lists.

Machine authentication:

```json
{"name":"runner-site-a","clientSecret":"base64url-encoded-random-secret"}
```

```json
{"authenticated":true,"name":"runner-site-a","type":"runner","tokenTTLSeconds":3600}
```

This endpoint issues no JWT. Missing account/credential, wrong secret, and lockout produce the same 401. Gateway uses returned lifetime; Runner name comes from the exchange request and is separately validated. Service subject comes from the authenticated account name without UID comparison.

Password setup accepts `{"password":"user supplied password"}`. Password authentication accepts `{"username":"alice","password":"user supplied password"}` and returns `{"authenticated":true,"username":"alice"}` on success.

These internal routes are not in discovery. OAuth checks authenticated Gateway component identity; fine-grained component authorization for password/MachineAccount internal routes is still pending. Block external direct access to apiserver. Never log/audit request bodies, passwords, client secrets, or hashes, or echo them in errors.

Password and client-secret hashes use Argon2id with random salt, algorithm version, and parameters encoded in the hash: memory=19456 KiB, iterations=2, parallelism=1. Each credential class tracks failures separately: five consecutive failures lock the subject for 15 minutes; successful authentication resets the counter. Failure responses do not distinguish absence, wrong credential, no credential, or lockout.

### Personal access credentials

Apiserver manages/authenticates User personal access tokens (PATs) for clients such as ebsctl accessing Gateway. No public resource type, MachineAccount, ES index, or User.spec credential field is added. Gateway authorizes the verified User directly rather than exchanging PAT for JWT; frontend/CLI interactions belong in their designs.

#### Private storage and lifecycle

The existing private credential object gains personalCredentials:

```json
{
  "personalCredentials": [{
    "id": "<random-id>",
    "name": "development workstation",
    "secretHash": "<sha256-hex>",
    "createdAt": "2026-11-28T00:00:00Z",
    "expiresAt": "2027-02-26T00:00:00Z"
  }]
}
```

- At most **five active credentials** per User: a record is active when present and now < expiresAt. Default lifetime is **365 days**, each 24 hours. Optional expiresInDays is an integer from 1 to 730. No permanent tokens or extensions. Defaults/limits affect new tokens, not existing expiry. These are internal constants, not deployment flags. Only omission defaults; null, zero, and nonintegers fail.
- Server generates ID/timestamps. Trimmed names contain 1–64 Unicode characters without controls. Names may repeat; revocation identifies the ID.
- List returns only active id/name/createdAt/expiresAt sorted by creation time and ID. Authentication is read-only; no lastUsedAt. Creation prunes expired records, checks the limit, and appends in one conditional write; no cleanup task is added.
- Revocation removes the record, without revoked status/tombstone. Expiry invalidates immediately regardless of cleanup. Rotation creates a new token then revokes the old; overlapping tokens both count, so revoke one first if already at five.
- Deleting User removes tokens; a same-name replacement inherits none. Disabling User blocks all PATs, re-enabling restores unexpired/unrevoked ones. Password changes do not revoke or overwrite PATs; PAT operations preserve password/counters/external identity.
- Credential is already an object with enabled:false, so no new mapping is needed. Public reads/projections/resource OpenAPI never expose PATs; ordinary PUT/PATCH cannot write them and must preserve private data. A passwordless OAuth User may have only personalCredentials; password authentication explicitly requires a password hash.

#### Format and verification

```text
ebs_pat_v1.<base64url(username)>.<credentialID>.<secret>
```

Username uses unpadded Base64URL; ID is the hex encoding of 16 secure random bytes, secret the unpadded Base64URL encoding of 32 secure random bytes. Verify version, segment count, canonical encoding, lengths, and a 512-byte overall maximum. Locator fields alone are not authenticated identity.

Store SHA-256 of the complete canonical PAT and compare in constant time, never store recoverable secret/plaintext. This hash is for high-entropy server-generated credentials only; passwords remain Argon2id. PATs use no JWT signing key and are not subject to JWT's 24-hour validation ceiling. Return plaintext once, only after confirmed persistence; it cannot be retrieved again.

Authentication real-time GETs User by name, not Search. Check record ID/hash/expiry and the same document's existing, non-deleting, enabled User with exactly one valid role. Return current scopes, not permissions embedded in the token. PAT failure neither reads nor updates password counters/lockout; password lockout does not block PAT, but disabling the account blocks every method.

#### Internal endpoints

PAT management and credential authentication use the same Gateway component check as [OAuth](#oauth-responsibilities-and-endpoints). Gateway verifies end-user ownership; apiserver validates User and credential contents without trusting caller identity headers.

| Method/path | Input | Success |
| --- | --- | --- |
| `POST /internal/iam/v1/users/{name}/credentials` | Credential name; optional expiresInDays | 201 metadata and one-time token |
| `GET /internal/iam/v1/users/{name}/credentials` | No body | 200 `{"items":[...]}` active metadata only |
| `DELETE /internal/iam/v1/users/{name}/credentials/{id}` | No body | 204, also when that credential is already absent |
| `POST /internal/iam/v1/users/authenticate` | `{"method":"credential","token":"<PAT>"}` | 200 authenticated/username/uid/scopes/credentialID/expiresAt |

Scopes is the current single legal User role; other authentication responses are unchanged. Creation cannot choose ID/secret/timestamps/roles/project grants. Credential authentication rejects password, externalIdentity, or separately supplied username. Reject malformed/oversized/mixed/unknown input before storage. Registration does not accept method=credential. Use internal IAM body limits and `Cache-Control: no-store` on management/authentication responses.

| Case | HTTP/code |
| --- | --- |
| Invalid structure/name/lifetime | 400 InvalidRequest |
| Invalid PAT/secret, expired/revoked, absent/deleting/disabled/invalid-role User | 401 InvalidCredential without distinguishing cause |
| Missing internal identity / authenticated non-Gateway | 401 Unauthorized / 403 Forbidden |
| Management target absent / unavailable | 404 UserNotFound / 403 UserUnavailable |
| Five active credentials already | 409 CredentialLimitExceeded |
| Exhausted CAS conflicts or same-name User replacement | 409 CredentialConflict |
| ES unavailable, invalid response, or unconfirmed write | 503 CredentialServiceUnavailable |

Business errors use OAuth IAM's `{"code":"...","error":"..."}` format without inputs, keys, or raw storage errors.

#### Concurrency and unknown results

Create/revoke uses seq_no/primary_term CAS on one User document, with at most three conditional write attempts. After conflicts, reread and recheck UID, availability, active count, and target record. Stop if UID differs from the first read. Keep the generated credential ID stable across operation retries. Never count then write unconditionally or lose another concurrent credential.

Network timeout is not a definite version conflict for automatic retry. On unknown creation, the client lists records; the user revokes an unusable record whose plaintext was lost, then explicitly creates another. The server never reissues the secret or returns an unconfirmed PAT. Revocation may retry the same ID, but returns 204 only after confirmed success/absence. Password and other credential updates must preserve PATs and use conditional writes.

#### Key verification

Verify the five-token limit across replicas, exact expiry, quota release, concurrent password/profile/credential writes, delete/recreate races, passwordless Users, lost responses/timeouts/conflict exhaustion, safe revoke retry, current roles/status, privacy, and digest validation.

### OAuth IAM extension

#### OAuth responsibilities and endpoints

Accept only Gateway-verified external identities, not authorization codes, third-party tokens, or browser-asserted issuer/subject. IAM does not connect to providers. See [Gateway's login/registration context](ebs-gateway.md#cookie-context). Gateway does not guarantee one-time registration-ticket consumption; IAM uniqueness/retry rules must prevent duplicate accounts.

| Method/path | Responsibility |
| --- | --- |
| `POST /internal/iam/v1/users/authenticate` | Password authentication or lookup/verification by validated external identity |
| `POST /internal/iam/v1/users/register` | Password registration or atomic creation of a passwordless User with external identity |

Registration selects method=password/oauth; authentication additionally supports credential. Omission defaults to password. Reject unknown/mixed fields; each method validates independently over shared account storage. MachineAccount endpoints are unchanged.

OAuth branches require authenticated `spiffe://eulermaker/internal/ebs-gateway` from server authentication context, not headers. Only explicit isolated-development `--insecure-allow-unauthenticated-clients=true` bypasses this check. PAT internal routes use the same boundary. Gateway must not let clients bypass external authentication/context validation by supplying method or externalIdentity.

#### External identity validation and key

Both OAuth branches require a non-null externalIdentity object containing only issuer and subject. Both are nonempty valid UTF-8, limited to 2048 and 1024 decoded UTF-8 bytes respectively, without Go unicode.IsControl characters. Do not trim, case-fold, URL-decode, or Unicode-normalize. Compare exact values. Issuer is the authentication-source identifier validated by Gateway; IAM neither fetches it nor infers trust from URL syntax.

The claim ID is the full 64-character lowercase SHA-256 of:

```text
uint64BE(len(UTF8(issuer))) || UTF8(issuer) || uint64BE(len(UTF8(subject))) || UTF8(subject)
```

Lengths are eight-byte unsigned big-endian integers, with no separators. Authentication, registration, and recovery share this unambiguous encoding and still verify the original identity after reading a claim.

#### OAuth authentication

```json
{
  "method": "oauth",
  "externalIdentity": {"issuer": "https://provider.example.com", "subject": "123456"}
}
```

Authentication is read-only. It does not fill identity fields or match existing accounts by provider username/email. Look up exact issuer/subject and verify User UID, complete identity, enabled status, and legal role. Success returns 200 `{"authenticated":true,"username":"alice","uid":"user-uid"}`.

Only confirmed absence of the claim in an available index yields 200 `{"authenticated":false,"registrationRequired":true}`. Do not auto-register. A present claim with missing/mismatched User follows the errors below, not first registration. Missing index or failed reads are not absent identities. Unavailable accounts return controlled 401.

Password failure/lockout counters are untouched and do not block OAuth. Disabled/invalid-role Users cannot log in through either method; absence of a password is valid for OAuth.

#### OAuth registration

```json
{
  "method": "oauth",
  "username": "alice",
  "displayName": "Alice",
  "email": "alice@example.com",
  "externalIdentity": {"issuer": "https://provider.example.com", "subject": "123456"}
}
```

Gateway validates registration context before calling IAM; apiserver does not receive registrationID. Use normal profile validation; reject password, scopes, enabled, and caller UID. New Users are enabled with ebs:user, **even for username admin**, without the password-registration admin bootstrap branch.

1. Fully decode/validate structure, types, method, unknown/forbidden fields, username/displayName/email, and externalIdentity **before** any claim read/write or User creation. Use the same rules as final User creation; invalid input returns 400 InvalidRequest without storage effects. For valid input, compute the key and real-time GET the claim; existing claims follow retry rules. Empty Search results never prove absence.
2. Only when the index is available and the claim is definitively absent, generate User UID and operationID and issue ES op_type=create for that key. The initial read is advisory; create-only provides cross-replica uniqueness.
3. Only the request that definitely receives claim-creation success may send one User create-only using the fixed claim username/UID. Save User and private externalIdentity together, without password credential. Generic creation must not regenerate UID. An occupied username cannot be overwritten or patched with identity.
4. On claim 409, read the winning claim and apply retry rules, without new UID or another username write. A temporary 404 after conflict yields a retryable error, not permission to acquire again.
5. Unknown writes/interruption follow confirmation rules below.

Confirmed new creation returns 201 `{"username":"alice","uid":"user-uid"}`; a successful retry returns the same structure with 200. This is not completed login; Gateway finishes its context protocol.

#### Registration retries and errors

Clients supply no operationID. Retries identify the original target by exact external identity and username. Server operationID confirms claim writes/safe release; it is not a login credential. Validate raw claim identity, target User identity, and UID **before** comparing the requested username; same name alone is insufficient.

Error precedence matters. Only the original executor with a definite User create-only name-conflict response and a confirming read of another UID may safely release and return UsernameAlreadyExists. Authentication/concurrent retries lack that proof: a UID/identity mismatch is IdentityStateInvalid, not permission to release. Read failure takes precedence as IAMUnavailable, never a guessed conflict.

| Observation | Result |
| --- | --- |
| Request identity/name, claim, and available User identity/name/UID all match | 200 original username/uid; ignore new displayName/email and do not rewrite profile/credentials |
| Consistent claim/User belongs to a different requested username | 409 IdentityAlreadyLinked; require login, not another registration |
| Claim exists but target User is absent and original write completion is unknown | 409 RegistrationInProgress; confirm only, no create replay/rename/automatic release |
| Raw claim identity or existing User UID/identity mismatches | 500 IdentityStateInvalid; refuse, alert, do not replace claim or attach identity |
| Original User create-only definitely rejected because another User owns the name | Return 409 UsernameAlreadyExists only after confirmed safe claim release; then Gateway may permit rename |
| Unknown claim delete, transient absent claim after conflict, or unresolved ES read/write | 503 IAMUnavailable; not unregistered, released, or safe to rename |

Successful retries still validate account availability; unavailable returns 403 AccountUnavailable. A missing target that could be in progress, failed, or deleted remains RegistrationInProgress.

OAuth IAM Handler errors use `{"code":"<stable-code>","error":"<safe-message>"}` without provider credentials, raw ES responses, or other users' profiles. Invalid requests return 400 InvalidRequest. Authentication shares pending/inconsistent/storage categories and uses 401 AuthenticationFailed for unavailable accounts. Errors never contain registrationRequired; only confirmed absent-claim authentication may return it.

Failures before the IAM Handler use the rejecting layer's native response format: authentication, authorization, body limits, or other middleware need not return code/error. Missing valid internal identity returns HTTP 401; authenticated non-Gateway returns 403; failed TLS produces no IAM HTTP response. Gateway checks transport/HTTP status before parsing known business codes. Kubernetes Status, non-JSON, missing/unknown code become controlled upstream failures, not evidence of absent identity or released claims. See [Gateway IAM integration](ebs-gateway.md#43462-internal-iam-endpoints) for form/login/error handling.

#### Private storage and consistency

- ExternalIdentity stores issuer/subject/linkedAt beside credential, outside public spec, GET/List, field projections, and resource OpenAPI. Ordinary updates/password changes preserve it and cannot write it through generic APIs.
- User create-only guarantees username uniqueness; private index ebs-oauth-identity-claims-v1 guarantees identity uniqueness. Claims store raw identity, target username/UID, and server operationID without depending on Search visibility or local locks.
- Real-time GET reads claim and User, treating User's complete identity as authoritative. Claims are not login transactions and never expire automatically. Deleting User retains the claim to prevent a same-name replacement taking over identity.
- Claim and User are separate documents, not atomic. Only the original operation holder, after a definite rejected User write, with no pending writes and confirmation no target identity was created, may verify operationID/original claim version and CAS-delete. Conflict/unknown delete returns IAMUnavailable. Do not replay the old deletion with a new version or treat one GET 404 as successful release. Later requests confirm the original target rather than replaying cleanup. Only a definite successful delete response permits UsernameAlreadyExists. Successful registrations retain their claims; competitors cannot revoke them.
- Unknown writes trigger only real-time confirmation of original claim/User, never new User creation, name, or UID. Even a matching operationID read after unknown claim creation does not authorize sending User creation. ES must not automatically retry claim/User creates or claim deletion. A fully matching User confirms successful retry.
- A crash, including after claim success but before sending User creation, can leave a claim without automatic recovery. Retain/alert until maintenance proves old execution and pending writes ended. Neither elapsed time nor one 404 allows release. Temporary registration unavailability is accepted. ES versions/CAS and claim CRUD remain private to apiserver.

#### OAuth mappings and initialization

User's strict mapping explicitly defines the private sibling field:

```json
"externalIdentity": {"type": "object", "enabled": false}
```

LinkedAt is server UTC RFC3339. Identity is read after claim lookup, not indexed for searching. All profile/password/counter updates preserve it. MachineAccount has a separate strict mapping without externalIdentity. Changing only a Go struct is insufficient.

Identity claims are private documents, not public-resource wrappers:

```json
{
  "settings": {"number_of_shards": 1, "number_of_replicas": 1},
  "mappings": {
    "dynamic": "strict",
    "properties": {
      "issuer": {"type": "keyword"},
      "subject": {"type": "keyword"},
      "userName": {"type": "keyword"},
      "userUID": {"type": "keyword"},
      "operationID": {"type": "keyword"}
    }
  }
}
```

Server-generated UUIDs for User UID/operationID are fixed in the claim before User creation; operationID is not exposed. There is no TTL, automatic cleanup, ordinary resource access, or discovery entry for claims.

IAM startup initializes User/claim indexes and validates required mappings before Ready. New indexes use built-in definitions; missing/incompatible required fields in existing indexes fail startup explicitly, without silent omission or request-time index creation. Operators apply additive [mapping upgrades](#mapping-upgrades). ES API keys need initialization, mapping-read, and business read/write permissions. Runtime index_not_found_exception is IAMUnavailable, not document absence.

#### OAuth verification

Test complete validation before any claim access, exact key encoding, concurrent absent reads with one create winner, both UID-conflict cases and precedence, stable UIDs, unknown writes/lost responses without profile overwrite, password-lockout independence, disabled accounts, non-privileged OAuth admin registration, read-only authentication/no automatic linking, and new/existing index initialization. Common private-field/identity/error checks are in section 10.

### Internal mTLS authentication and authorization

This covers Gateway, Scheduler, and Controller Manager connections to apiserver, not Git Server, Artifact Manager, or database transport. Users/Runners still enter through Gateway. Component identity does not replace end-user/project authorization.

#### Certificates and connections

- Issue separate client certificates/private keys for the three components from a dedicated client CA. Apiserver's server certificate may use another CA; clients verify its CA and endpoint DNS SAN. Mount certificates/keys/bundles read-only, never in Config, images, or literal flag values.
- Client certificates require clientAuth EKU and exactly one component URI SAN: `spiffe://eulermaker/internal/ebs-gateway`, `spiffe://eulermaker/internal/scheduler`, or `spiffe://eulermaker/internal/controller-manager`. Verify chain, validity, purpose, trust domain, and full URI. Do not infer identity from CN, User-Agent, IP, or headers, or grant unrelated identities merely because their CA is trusted.
- Resource APIs and `/internal/iam/*` execute after authentication/authorization. Missing valid certificates cannot access them; authenticated-but-denied calls return 403. Health exceptions must not expose resources, IAM, or discovery.
- Use one HTTPS apiserver address, not a public production endpoint. Preserve loopback, hooks, and health checks without granting external anonymous resource access.

Clients use `--apiserver-client-cert` and `--apiserver-client-key` together and retain `--apiserver-ca` for server validation. Validate readable, parsable, matching keys/certificates at startup. Insecure-skip-verify is isolated-development-only and never substitutes for a client certificate. Apiserver requires internal-client-ca-file by default; isolated development may explicitly use insecure-allow-unauthenticated-clients=true, mutually exclusive with the CA flag. Use verified URI SAN in request context, not Kubernetes' default CN username mapping.

#### Authorization rules

**Current behavior:** the certificate authenticator identifies components; a temporary authorizer admits the three known components and loopback without resource/operation separation, rejecting impersonation. **The following fine-grained rules are targets, not fully implemented least privilege.** They must cover API group/resource/verb/subresource and normalized non-resource path/method, default-deny unknown operations, and include lists, Watch, aliases, and manually registered IAM routes rather than only generic REST storage.

| Identity | Target permissions |
| --- | --- |
| Gateway | Only registered, policy-checked resource/IAM routes and individually allowed internal registration/authentication/password operations |
| Scheduler | Job List/Watch/Get/status update; Runner List/Watch; no IAM, Job creation, or Runner writes |
| Controller Manager | Explicit business-resource operations below; no IAM or Config/Script writes |

| Resource | Controller Manager target verbs/subresources |
| --- | --- |
| Project | get |
| Build | get, list, update, update/status |
| Snapshot, BuildGraph | get, list, create, update/status, delete |
| BuildResult | get, create, delete |
| BuildInfo, RpmRepo | get, list, create, update, update/status, delete |
| Job | get, list, watch, create, update/status, create/abort, get/archive, create/archive, update/finalizers, delete |
| oldjobs | get, list, delete, update/finalizers |
| Runner | get, list, watch, update/status |
| Config, Script | get |

Main update and status update are distinct. Main updates include Build/BuildInfo/RpmRepo cleanup-finalizer removal; deletes clean owned children. Watch is only Job/Runner. Validate planned rules against actual clients rather than allowing all `/apis/ebs/v1/*`. Gateway's future routes must not implicitly expand apiserver's independent static allowlist; enumerate internal IAM method/path pairs.

Gateway injects no end-user/Runner identity headers. It checks those identities and project permissions before forwarding; apiserver trusts mTLS component context, not HTTP claims. Even userless password authentication requires the Gateway certificate. A compromised Gateway may bypass its own user authorization; this is an explicit trust boundary.

#### Rotation, rollout, and verification

- Rotate server/client certificates before expiry. Rolling restart loading is sufficient. Trust old/new CAs, replace leaf certificates, then remove old trust; long-lived Watch reconnects. Never fall back to anonymous APIs or skipped server validation.
- `hacks/generate-internal-certs.sh` creates 3650-day development certificates for components, etcd, and ES. `hacks/docker-compose.tls.yml` enables component/apiserver and apiserver/etcd mTLS plus ES HTTPS/API key; see [Compose TLS](../../../hacks/README.md). Never mount signing CA keys into containers; mount each runtime key separately. Production uses a controlled CA, not long-lived shared test CAs.
- Deploy server trust first, then client certificates, then enforced internal-client-ca-file. Keep network isolation throughout. Remove production insecure-skip-verify and public port mappings; broad certificate admission is not least privilege.
- Integration acceptance covers actual component calls, certificate rotation, Watch reconnects, invalid/missing/wrong-CA/wrong-URI/expired certificates, and component-denied operations under the target policy. Headers never establish identity. Audit records component/resource/verb/outcome, not keys, JWTs, passwords, or client secrets.

## 8. Startup, operation, and observability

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

## 9. Upgrades, rollback, and recovery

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

#### Build coordination scope upgrade

Creation/deletion admission records use data.scope. Both the root and data retain dynamic=strict, with scope explicitly mapped as keyword. Existing indices require this additive field; restarting does not update their mappings. No reindexing or document migration is required.

The following commands use the repository Kubernetes deployment’s existing ES API key and SSL_CERT_FILE. Deploy an ebs-apiserver image containing this mapping fix and complete the rollout for all replicas first; an old binary cannot detect the missing scope.

```bash
# Check only
kubectl -n ebs exec deploy/ebs-apiserver -c ebs-apiserver -- \
  /app/ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es/api-key \
  --resources=buildclaim

# Apply the additive mapping change
kubectl -n ebs exec deploy/ebs-apiserver -c ebs-apiserver -- \
  /app/ebs-apiserver mapping \
  --es-servers=https://elasticsearch:9200 \
  --es-api-key-file=/etc/ebs/es/api-key \
  --resources=buildclaim --apply
```

The check exits with code 2 when additions are available; this is expected. After applying, rerun the check: no Add entries and exit code 0, then retry build creation/deletion. Only fields in the index resolved from the buildclaim alias are updated; strict mode is preserved.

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

## 10. Testing and acceptance

Field, error, and state tables are the test contract. Protocol sections add their unique concurrency/recovery cases; common acceptance is organized below.

### Layered acceptance

| Layer | Verification |
| --- | --- |
| Unit | Creation/update/internal-registration boundaries, unknown/mixed fields, omitted/null/zero/empty distinctions, no read-time default backfill, immutable fields, state transitions, selectors, mapping differences |
| Component: interfaces/storage | Discovery/OpenAPI/routes/subresources, CRUD/pagination/projection, rejected unexposed writes/Watch; real etcd/ES UID/resourceVersion, CAS, create-only and visibility; absent document versus missing index/read failure/rejected versus unknown write, including Handler and middleware errors |
| Component: fields/identity | Spec/status separation, private-field retention, dry-run without persistence/data effects, component identity/development exceptions, account state/role/hash checks, no sensitive or raw storage details in output/logs; Gateway tests end-user/Service Token authorization |
| Fault/concurrency | Crashes around commits, lost responses, replicas, late writes, recovery scans, idempotent deletion, inert default finalizers, removal of only owned entries, terminal-result preservation, physical deletion under each protocol, no fail-open or unknown-record release |
| Deployment/upgrade | TLS/rotation, dependency failures/probes, shutdown/Watch reconnects, mapping changes, backups/restores, rollback, capacity limits |

BuildResult interface and storage tests also cover owner mismatches, premature creation, invalid entries and valid empty maps. Verify that a valid 5 MiB request succeeds and an oversized request returns 413 without a partial write.

These are acceptance requirements, not claims of full automation or production verification. Fakes cannot prove real storage concurrency/late-write behavior. Record target environment and results for performance, recovery time, and mixed-version operation.

## 11. Current limits and remaining work

| Limit/gap | Impact and detailed contract |
| --- | --- |
| No ES Watch; soft project quota | Pagination/polling and accepted concurrent overage; see storage routing and user project-count quota |
| Non-atomic cross-object/store work | Waiting, residual resources, and late-write boundaries are defined by target claims, Build deletion, and Job archival |
| Component resource-level least privilege unfinished | Certificates do not replace fine-grained grants; never expose apiserver to untrusted callers; see internal mTLS |
| No continuous ES readiness check | Ready does not prove ES runtime availability; see probes |
| No automated index rebuilding/business migration | Changes beyond additive mapping updates require a separate plan; see historical data/rollback |

Section 10 collects remaining fault-recovery, upgrade, and capacity validation requirements.

## Appendix: implementation and operational reference

These locations/commands aid implementation lookup and verification without defining additional business protocols. Deployment procedures are in the [Kubernetes guide](../../../deploy/kubernetes/README.md) and [Compose guide](../../../hacks/README.md).

### Project layout

Public API paths are repository-relative; other paths are relative to backend/ebs-apiserver.

| Location | Responsibility |
| --- | --- |
| api/ebs/v1, api/iam/v1 | Public types, DeepCopy, version registration |
| cmd/app, cmd/mapping | Startup assembly and mapping command; cmd/main.go owns entry/signals |
| pkg/apis | Internal versions and input-only business validation |
| pkg/registry | REST storage, strategies, hooks; hooks read Config/Project before validation. Shared assembly: ebs/scopedresource; quota: ebs/project/quota.go |
| pkg/iam | Internal authentication/registration/credentials; public IAM storage: pkg/registry/iam |
| pkg/server | API installation, scoped routing, OpenAPI; defaults/ contains Config/Script templates |
| pkg/storage/es, pkg/storage/esstore | ES client, mappings, generic REST storage |
| hacks/ | Code generation |

### Startup flags

Entry point: backend/ebs-apiserver/cmd/main.go. Mapping command flags/exit codes are documented separately above.

| Flag | Default | Meaning |
| --- | --- | --- |
| --etcd-servers | http://etcd:2379 | etcd endpoints |
| --secure-port | 8443 | HTTPS listener |
| --es-servers | http://elasticsearch:9200 | ES endpoints |
| --enable-iam | false | User/MachineAccount APIs and credential authentication |
| --internal-client-ca-file | Empty | Internal component client CA bundle; required outside isolated development |
| --insecure-allow-unauthenticated-clients | false | Isolated development only; mutually exclusive with client CA |

IAM adds only enable-iam. Index names, Argon2id parameters, failure thresholds, and lockout policies are internal constants; ES connections share the existing configuration.

For isolated local development with etcd/ES already running, listen only on localhost:

```bash
cd backend/ebs-apiserver
go run ./cmd \
  --etcd-servers=http://localhost:2379 \
  --es-servers=http://localhost:9200 \
  --enable-iam \
  --bind-address=127.0.0.1 \
  --insecure-allow-unauthenticated-clients=true \
  --secure-port=8443
```

Production uses internal-client-ca-file and server TLS certificates without the development bypass. Database authentication configuration is covered in deployment guides.

### Image build

The Dockerfile compiles in Go and runs on openEuler. Use the repository root as build context to include the shared api module:

```bash
docker build -f backend/ebs-apiserver/Dockerfile -t ebs-apiserver:dev .
```

### API examples

These are direct internal apiserver calls, not Gateway's external method/Watch allowlist. Curl -k is **only** for the isolated local setup above. With mTLS use `--cacert <server-ca> --cert <component-cert> --key <component-key>` and a hostname covered by the server certificate.

Before creating the example Project, enable IAM, create owner alice with available quota, and ensure Config/build-target contains this distro/arch. Replace placeholder repository URLs with actual sources:

```bash
curl -k -X POST https://localhost:8443/apis/ebs/v1/projects \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "ebs/v1",
    "kind": "Project",
    "metadata": {
      "name": "openeuler-22-03-lts",
      "labels": {"ebs.io/member-user.alice": "owner"}
    },
    "spec": {
      "displayName": "openEuler 22.03 LTS",
      "description": "openEuler 22.03 LTS",
      "defaultRef": "refs/heads/master",
      "buildPayload": "debug_package: false",
      "distro": "openEuler-22.03-LTS",
      "buildArches": ["aarch64"],
      "packageRepos": [{
        "name": "gcc",
        "url": "https://example.com/src-openeuler/gcc.git",
        "ref": "refs/heads/master"
      }],
      "bootstrapRepos": [{
        "name": "base",
        "url": "https://repo.example.com/openEuler/22.03-LTS/OS/aarch64/"
      }]
    }
  }'
```

Create a Build; controllers create Snapshot and other owned children:

```bash
curl -k -X POST https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "ebs/v1",
    "kind": "Build",
    "metadata": {"name": "123e4567-e89b-42d3-a456-426614174000"},
    "spec": {"buildType": "full", "publish": true, "arch": "aarch64"}
  }'
```

Read derived resources:

```bash
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/buildinfos'
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/buildgraphs'
curl -k 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/rpmrepos'
```

Before status updates, GET Job and check UID, assignment, phase, and abort intent. This patch only illustrates an already assigned, nonterminal Job entering Running; it must not change assignment or overwrite abort:

```bash
curl -k -X PATCH https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/jobs/job-001/status \
  -H "Content-Type: application/merge-patch+json" \
  -d '{
    "metadata": {"resourceVersion": "<resourceVersion from GET>"},
    "status": {"phase": "Running"}
  }'
```

For PUT, modify status on the complete GET result, retaining UID/resourceVersion and other state. Reread/reassess after conflict rather than blindly replaying. See [Job abort](#explicit-job-abort).

Watch project Jobs, global Jobs, or Runners:

```bash
curl -k -N 'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/jobs?watch=true'
curl -k -N 'https://localhost:8443/apis/ebs/v1/jobs?watch=true'
curl -k -N 'https://localhost:8443/apis/ebs/v1/runners?watch=true'
```

Query ES resources by labels and paginate:

```bash
curl -k --get \
  --data-urlencode 'labelSelector=arch=x86_64,channel in (stable,testing)' \
  'https://localhost:8443/apis/ebs/v1/builds'

curl -k --get --data-urlencode 'limit=100' \
  'https://localhost:8443/apis/ebs/v1/builds'

# Pass the preceding response's metadata.continue unchanged
curl -k --get \
  --data-urlencode 'limit=100' \
  --data-urlencode 'continue=<metadata.continue>' \
  'https://localhost:8443/apis/ebs/v1/builds'
```

Filter Builds by target label, phase, and stage:

```bash
curl -k --get \
  --data-urlencode 'labelSelector=ebs.io/target-arch=x86_64' \
  --data-urlencode 'fieldSelector=status.phase=Processing,status.stage=build' \
  --data-urlencode 'limit=100' \
  'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds'
```

Select fields relative to each object, applying include before exclude:

```bash
curl -k --get \
  --data-urlencode 'includeFields=metadata.name,status.phase,status.stage' \
  --data-urlencode 'excludeFields=status.stage' \
  'https://localhost:8443/apis/ebs/v1/projects/openeuler-22-03-lts/builds'
```

Each Build contains name, phase, and type information; List metadata remains complete. See [field projection](#field-projection) for pushdown/fallback behavior.

ES resources sort newest first. Within a project, fully specifying target architecture plus limit=1 returns that target's latest Build. Project status does not cache the latest Build/result; inspect the returned Build status. Without a complete target filter, limit=1 means newest in the whole result, not one per target.
