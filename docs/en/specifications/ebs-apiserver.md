# ebs-apiserver Functional Specification

[Chinese](../../zh/specifications/ebs-apiserver.md) | English

## 1. Overview

### 1.1 Purpose

ebs-apiserver provides resource access, business validation, concurrency control and status queries for the build system. Resource versions identify concurrent changes, UIDs distinguish same-name instances and status and deletion markers track asynchronous progress.

### 1.2 Scope

Internal EBS and optional IAM APIs, including locally implemented `Skipped` and `triggerSeeds`. Verify support in the target deployment.

| Callers | Primary task | Completion criteria |
| --- | --- | --- |
| Gateway | Proxy user and machine requests, invoke IAM and check project ownership | Receive resources, verification results or identifiable failures |
| Controller Manager | Create related resources, update status, abort, archive and clean up | Readback confirms UID, latest state and remaining cleanup |
| Scheduler | Discover Jobs globally, observe Runners and submit assignments | Update succeeds or conflicts allow reconsideration using fresh state |
| Operators | Initialize storage, verify interfaces and maintain settings | Readable defaults and independently testable dependencies via probes and business requests |

### 1.3 Terms and definitions

| Term | Description |
| --- | --- |
| UID / resourceVersion | Identify an object instance and one revision for identity and concurrency checks respectively |
| finalizer | Marker requiring cleanup before final deletion |
| Watch | Subscribe to changes from a resource version |
| Seeds and downstream packages | Packages selected directly this round and packages selected through direct dependencies on seeds |

### 1.4 Responsibilities and boundaries

External users access Gateway, which checks identity, project roles and writable fields. API Server validates business constraints and persists resources. Other components select packages, schedule tasks, compile, publish and clean up. Successful Build creation confirms admission only.

## 2. Functional architecture

### 2.1 Functional areas

Authenticated components query or mutate resources by scope. Writes undergo validation and version checks. Callers confirm status by reads or watches. Archival also requires checking the source Job and historical snapshot.

### 2.2 Feature catalog

Feature IDs combine component, area and sequence, for example `API-RESOURCE-001`. They are independent of section order. Support reflects current implementation. Section 8 covers deployment acceptance.

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [API-RESOURCE-001](#api-resource-001) | Resource access | Authenticate components and discover APIs | Supported |
| [API-RESOURCE-002](#api-resource-002) | Resource access | Address resources and isolate projects | Supported |
| [API-RESOURCE-003](#api-resource-003) | Resource access | Write, coordinate and delete resources | Supported |
| [API-QUERY-001](#api-query-001) | Queries and watches | Filter and project fields | Supported |
| [API-QUERY-002](#api-query-002) | Queries and watches | Sort and paginate | Supported |
| [API-QUERY-003](#api-query-003) | Queries and watches | Watch Jobs and Runners | Job and Runner only |
| [API-PROJECT-001](#api-project-001) | Projects and builds | Protect configuration and membership | Supported |
| [API-PROJECT-002](#api-project-002) | Projects and builds | Pin source snapshots | Supported |
| [API-BUILD-001](#api-build-001) | Projects and builds | Create Builds and enforce target admission | Supported |
| [API-BUILD-002](#api-build-002) | Projects and builds | Store build results, dependencies and publication status | Supported, check the deployed version |
| [API-BUILD-003](#api-build-003) | Projects and builds | Abort, delete and release build targets | Supported |
| [API-JOB-001](#api-job-001) | Jobs and nodes | Create Jobs and protect status | Supported |
| [API-JOB-002](#api-job-002) | Jobs and nodes | Abort a Job | Supported |
| [API-JOB-003](#api-job-003) | Jobs and nodes | Archive and clean up Jobs | Supported |
| [API-RUNNER-001](#api-runner-001) | Jobs and nodes | Manage Runner lifecycle | Supported |
| [API-CONFIG-001](#api-config-001) | Configuration and identity | Manage configuration and scripts | Supported |
| [API-IAM-001](#api-iam-001) | Configuration and identity | Manage IAM resources | Requires IAM |
| [API-IAM-002](#api-iam-002) | Configuration and identity | Register, authenticate and manage personal credentials | Requires IAM |
| [API-OPS-001](#api-ops-001) | Operational reliability | Start up and check availability | Supported |
| [API-OPS-002](#api-ops-002) | Operational reliability | Handle errors and recover | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| etcd | Jobs, Runners and watches | Job and Runner reads, writes and watches affected |
| Elasticsearch (ES) | Projects, build admission, archives, configuration and IAM | Dependent operations fail even if probes still pass |
| Component client CA | Verify internal component certificates | Deny business access if identity is uncertain |

## 3. Functional requirements

EBS paths are relative to `/apis/ebs/v1`. Here `P` denotes `/projects/{project}`. Append subresources to named objects, for example `P/builds/{name}/abort`. ES means Elasticsearch.

### 3.1 Resource access

<a id="api-resource-001"></a>

#### 3.1.1 Authenticate components and discover APIs

| Property | Specification |
| --- | --- |
| Feature ID | `API-RESOURCE-001` |
| Actors | Internal components |
| Trigger | Connect and request API discovery |
| Preconditions | Trusted TLS connection and valid component identity for business APIs |
| Inputs | Client certificate and discovery path |
| Outputs and postconditions | Installed API groups and resource capabilities |
| Error handling | Reject invalid certificates or unauthorized identities |
| Acceptance criteria | [API-AC-001](#api-ac-001), [API-AC-002](#api-ac-002) |

**Business rules**

Default HTTPS port is 8443. Configure `--internal-client-ca-file` in normal deployments. Client certificates require a trusted issuer, exclusive `clientAuth` usage and a URI SAN for one of these components.

| Component | URI SAN |
| --- | --- |
| Gateway | `spiffe://eulermaker/internal/ebs-gateway` |
| Controller Manager | `spiffe://eulermaker/internal/controller-manager` |
| Scheduler | `spiffe://eulermaker/internal/scheduler` |

- Use `GET /apis` and `GET /apis/ebs/v1` to discover installed resources and operations. With IAM enabled query `GET /apis/iam.ebs/v1`. Internal authentication routes are registered separately outside discovery.
- Normal authentication permits anonymous GET only on the three exact probe paths in Section 4.2. User JWTs, PATs and custom headers cannot replace component certificates.
- Ordinary resource access currently lacks per-component restrictions. Listed responsibilities describe usage without enforcing least privilege. Internal PAT and OAuth operations additionally require Gateway identity.
- `--insecure-allow-unauthenticated-clients=true` disables these identity checks including Gateway restrictions for PAT and OAuth. Use only in isolated development.

<a id="api-resource-002"></a>

#### 3.1.2 Address resources and isolate projects

| Property | Specification |
| --- | --- |
| Feature ID | `API-RESOURCE-002` |
| Actors | Internal components |
| Trigger | Read by project or global path |
| Preconditions | Component authenticated |
| Inputs | Resource type, project, name and subresource |
| Outputs and postconditions | Object or collection in requested scope |
| Error handling | Conflicting filters never expose other projects |
| Acceptance criteria | [API-AC-003](#api-ac-003) |

**Business rules**

| Resource | Collection path | Storage | Watch | Named subresources |
| --- | --- | --- | --- | --- |
| Project | `/projects` | ES | No | `status` |
| Snapshot | `P/snapshots` | ES | No | `status` |
| Build | `P/builds` | ES | No | `status`, `abort`, `release-admission` |
| BuildInfo | `P/buildinfos` | ES | No | `status` |
| BuildGraph | `P/buildgraphs` | ES | No | `status` |
| RpmRepo | `P/rpmrepos` | ES | No | `status` |
| Job | `P/jobs` | etcd | Yes | `status`, `abort`, `archive`, `finalizers` |
| Historical Job | `P/oldjobs` | ES | No | `finalizers` |
| Runner | `/runners` | etcd | Yes | `status` and `jobs` queries |
| Config | `/configs` | ES | No | None |
| Script | `/scripts` | ES | No | None |

All seven project collections support cross-project lists by removing `P`, for example `GET /jobs`. Named objects require a project. Path scope limits filters. Historical Jobs reuse Job and JobList for reads, deletion and dedicated cleanup only. Ordinary POST, PUT and PATCH cannot write historical snapshots.

<a id="api-resource-003"></a>

#### 3.1.3 Write, coordinate and delete resources

| Property | Specification |
| --- | --- |
| Feature ID | `API-RESOURCE-003` |
| Actors | Resource writers |
| Trigger | Create, update or delete object |
| Preconditions | Operation supported on target |
| Inputs | Object, patch, version or deletion preconditions |
| Outputs and postconditions | Write result or recorded deletion intent |
| Error handling | Reject stale versions and protect existing status from ordinary updates |
| Acceptance criteria | [API-AC-005](#api-ac-005) |

**Business rules**

| Scenario | Request convention | Result and limits |
| --- | --- | --- |
| Create | POST to a creatable collection | Check name, scope, required fields and references and apply defaults. Preserve existing objects with the same name. |
| Ordinary update | PUT or PATCH named object | Preserve status where a status subresource exists. Enforce immutable fields. |
| Status update | Update supported `/{name}/status` | Preserve configuration and validate phases, terminal state and resource constraints. For BuildGraph nodes see [API-BUILD-002](#api-build-002). |
| Concurrent writes | Read current object and use returned `metadata.resourceVersion` | 409 on conflict. Recompute from a fresh read without applying stale candidates to new versions. |
| Delete | DELETE with UID and version preconditions for sensitive operations | With finalizers set `deletionTimestamp` first. Successful deletion requests may leave the object readable pending cleanup. |

General resource bodies are limited to 5 MiB. Dedicated operations can impose smaller limits. Treat storage-generated versions as opaque without comparing across resources or stores. After timeout or disconnection verify project, name and UID before retry.

### 3.2 Queries and watches

<a id="api-query-001"></a>

#### 3.2.1 Filter and project fields

| Property | Specification |
| --- | --- |
| Feature ID | `API-QUERY-001` |
| Actors | Resource readers |
| Trigger | Select objects and response fields |
| Preconditions | Supported query conditions |
| Inputs | Labels, field selectors and projection paths |
| Outputs and postconditions | Matching objects with selected fields |
| Error handling | 400 on unsupported projection |
| Acceptance criteria | [API-AC-003](#api-ac-003), [API-AC-004](#api-ac-004) |

**Business rules**

- `labelSelector` filters by label values, sets or key existence. Conditions apply together within project scope. Unknown ES fields or operators return 400.
- `fieldSelector` filters supported fields, including Build `status.phase` and `status.stage`, RpmRepo `status.release.phase` and Job `status.runner`. BuildGraph lacks a phase field.
- For JSON GET and List select fields with `includeFields` then exclude with `excludeFields`. Paths are relative to individual objects. Preserve top-level pagination metadata and the set of matching objects.
- Watches and non-JSON table responses exclude projections. Read complete objects before updates to avoid interpreting missing fields as empty.

This request lists processing builds in demo with identification and progress fields only.

```http
GET /apis/ebs/v1/projects/demo/builds?fieldSelector=status.phase%3DProcessing&includeFields=metadata.name,status.phase,status.stage&limit=20
```

<a id="api-query-002"></a>

#### 3.2.2 Sort and paginate

| Property | Specification |
| --- | --- |
| Feature ID | `API-QUERY-002` |
| Actors | Paginated clients |
| Trigger | Request initial or subsequent page |
| Preconditions | Collection supports requested order |
| Inputs | Size, sort field and continuation |
| Outputs and postconditions | Ordered page with next token when available |
| Error handling | Reject tokens inconsistent with original query |
| Acceptance criteria | [API-AC-004](#api-ac-004), [API-AC-013](#api-ac-013) |

**Business rules**

| Scenario | Behavior |
| --- | --- |
| ES resource lists | Creation time descending then document ID descending. PIT and `search_after` preserve the query view. Continue via `metadata.continue`. |
| Sorted project Jobs | `GET P/jobs?sortBy=-status.startTime&limit=20`. Sorting requires limit 1–100. Fall back to creation time for missing start times and break ties by ascending Job name. |
| Continuing sorted Jobs | Retain conditions and use returned continue. Do not separately specify a resource version, change sorting or request Watch. |
| Historical Job | Project and global pagination supported. Reject nonempty `resourceVersion`, `resourceVersionMatch` and enabled Watch. |

Never construct tokens manually. Relist after query changes or token expiry. ES versions provide single-object concurrency control without change streams.

<a id="api-query-003"></a>

#### 3.2.3 Watch Jobs and Runners

| Property | Specification |
| --- | --- |
| Feature ID | `API-QUERY-003` |
| Actors | Scheduler, Controller Manager, Gateway |
| Trigger | Watch Jobs or nodes after listing |
| Preconditions | Current list version obtained |
| Inputs | Watch path, initial version and timeout |
| Outputs and postconditions | Resource change events scoped to the specified node on the dedicated route |
| Error handling | Relist expired versions. Invalid dedicated queries return 400. |
| Acceptance criteria | [API-AC-012](#api-ac-012), [API-AC-013](#api-ac-013) |

**Business rules**

List current objects, save list version and watch from that version. Resume from the processed version after disconnect or relist on expiry. Scheduler may use global Job and Runner collections. Individual Runners use the following endpoint.

```http
GET /apis/ebs/v1/runners/runner-a/jobs?watch=true&timeoutSeconds=120&allowWatchBookmarks=true
```

API Server validates Runner name and enforces `status.runner=runner-a` filtering. Only `watch`, `resourceVersion`, `timeoutSeconds`, `allowWatchBookmarks`, `includeFields` and `excludeFields` are accepted. The last two apply to ordinary reads only.

**Cross-component constraint** Gateway also accepts `limit`, `continue`, `resourceVersionMatch` and `labelSelector` but the dedicated API Server endpoint returns 400 for them. Custom `fieldSelector` is prohibited. Ordinary project Job lists are unaffected.

### 3.3 Projects and builds

<a id="api-project-001"></a>

#### 3.3.1 Protect configuration and membership

| Property | Specification |
| --- | --- |
| Feature ID | `API-PROJECT-001` |
| Actors | Gateway, Controller Manager |
| Trigger | Submit project settings or membership changes |
| Preconditions | Targets configured. Account checks require IAM. |
| Inputs | Distribution, architectures, members, purpose and artifact instance |
| Outputs and postconditions | Save valid project and account for each owner separately |
| Error handling | Reject invalid roles, additions beyond quota or loss of the last valid owner |
| Acceptance criteria | [API-AC-006](#api-ac-006), [API-AC-007](#api-ac-007) |

**Business rules**

| Object | Rule | Protection |
| --- | --- | --- |
| Project targets | Distribution and architectures must satisfy `Config/build-target` and artifact instance must match service configuration | Reject unsupported targets. `spec.distro` is immutable after creation. |
| Members | `ebs.io/member-user.<username>` accepts `owner` or `builder` with multiple owners | Require an owner and valid membership format. IAM also verifies new owners and quotas. |
| Project quota | One slot per owner and none per builder. Zero prevents new ownership. Unset means unlimited. | 403 with reason `ProjectQuotaExceeded` on overflow. Lower quotas preserve existing projects. |
| Last valid owner | With IAM check member removal, demotion, user disablement and deletion across affected projects | Preserve at least one valid owner. Protection can return `LastProjectOwner`. |
| Build purpose | Project label `ebs.io/build-purpose` may be absent or `gating` | Capture purpose from project at creation. Clear spoofed values for ordinary projects. Later changes leave existing Builds intact. |

<a id="api-project-002"></a>

#### 3.3.2 Pin source snapshots

| Property | Specification |
| --- | --- |
| Feature ID | `API-PROJECT-002` |
| Actors | Snapshot Controller |
| Trigger | Create snapshot and record resolution progress |
| Preconditions | Project and source declarations exist |
| Inputs | Repositories, commits, clone URLs and multi-source manifests |
| Outputs and postconditions | Persist resolved versions and status |
| Error handling | Protect confirmed source information |
| Acceptance criteria | [API-AC-019](#api-ac-019) |

**Business rules**

| Object | Rule | Protection |
| --- | --- | --- |
| Source snapshot | Immutable Snapshot spec after creation. Status records pins, URLs, manifests and multi-source resolution by repository. | Protect confirmed primary commits, clone URLs and recorded manifests. Validate source references against manifests. |

<a id="api-build-001"></a>

#### 3.3.3 Create Builds and enforce target admission

| Property | Specification |
| --- | --- |
| Feature ID | `API-BUILD-001` |
| Actors | Gateway and build submitters |
| Trigger | Create Build for project and architecture |
| Preconditions | Valid project and target with baseline check by type |
| Inputs | Mode, architecture, package selection and publication |
| Outputs and postconditions | Create Pending Build on admission |
| Error handling | 409 for busy target and 412 for missing full baseline |
| Acceptance criteria | [API-AC-008](#api-ac-008), [API-AC-009](#api-ac-009) |

**Business rules**

Architecture must exist in both project and distribution target settings. Require canonical lowercase UUID names. Initial phase is `Pending`. Target and type labels must agree with spec.

| Type | Package scope at creation | Baseline, concurrency and publication |
| --- | --- | --- |
| `full` | Clear submitted packages | Exclusive target without prior full baseline requirement |
| `incremental` | Clear packages at creation. Build Controller records incremental seeds while Pending. | Exclusive target with usable full baseline required |
| `specified` | At least one repository or `repository/root-file.spec` | Exclusive target with usable full baseline required |
| `single` | At least one selection. Git override requires exactly one entry and a complete `refs/...`. | Does not occupy a shared non-single target. Omit `spec.publish`. |

Outside single mode `spec.publish` defaults to true. Allow one nonterminal non-single build per project and architecture concurrently. Other targets can run independently. Incremental and specified require a non-deleting full Build for the target with `phase=Success` and `stage=publish` or return 412 with `FullBuildRequired`. Busy targets return 409. Full baseline admission precedes independent controller selection of the direct baseline.

<a id="api-build-002"></a>

#### 3.3.4 Store build results, dependencies and publication status

| Property | Specification |
| --- | --- |
| Feature ID | `API-BUILD-002` |
| Actors | BuildInfo, RpmRepo and related controllers |
| Trigger | Persist package results, dependencies or publication |
| Preconditions | Build exists and graph has valid BuildInfo ownership |
| Inputs | Results, nodes, trigger seeds or repository status |
| Outputs and postconditions | Independently query execution, graph and repository inclusion |
| Error handling | Reject invalid results, graphs and immutable field changes |
| Acceptance criteria | [API-AC-011](#api-ac-011), [API-AC-023](#api-ac-023) |

**Business rules**

| Related object | Write and query constraints |
| --- | --- |
| BuildInfo | Build image required and immutable. Store spec results by source key, using `repository/file.spec` for resolved entries. Check result status, unique spec names and nonnegative dispatch counts. Preserve terminal phases. |
| BuildGraph | Require same-project same-name BuildInfo as controlling owner and verify UID at creation. Empty node map allowed. Incoming edges must reference existing nodes. Outgoing counts must match incoming build and installation edges. Cycles and self-loops allowed. |
| Graph updates | Use graph resource version. Protect node set, versions, initial build edges, existing breakpoints and installation edges. Allow additional installation edges, corresponding outgoing edges and new cycle breakers. |
| Incremental expansion | Optional immutable `triggerSeeds` holds sorted unique original seed names referencing only other nodes without trigger seeds. `Skipped` requires `dispatchCount=0`. BuildInfo Controller decides whether to skip. |
| RpmRepo | Provide baseline `repositoryUID` and `contentURL` together. Query intermediate repository and source Jobs through `status.repository` and publication through `status.release`. Job completion alone cannot confirm inclusion. |

<a id="api-build-003"></a>

#### 3.3.5 Abort, delete and release build targets

| Property | Specification |
| --- | --- |
| Feature ID | `API-BUILD-003` |
| Actors | Gateway, Build Controller |
| Trigger | Abort or delete a Build or release its target during cleanup |
| Preconditions | Identified Build in an eligible phase |
| Inputs | Build name plus UID and version for admission release |
| Outputs and postconditions | Abort result, deletion marker or release acknowledgement |
| Error handling | Reject protected dependencies and mismatched identity |
| Acceptance criteria | [API-AC-010](#api-ac-010), [API-AC-020](#api-ac-020) |

**Business rules**

| Action | Preconditions | Observable outcome |
| --- | --- | --- |
| `POST P/builds/{name}/abort` | Pending, Prepared or Processing Build | Set Aborted and end time. Repeating returns the aborted object. Other terminal phases return 409. |
| `DELETE P/builds/{name}` | Terminal Build | Start finalizer-controlled deletion. Outside single mode also check target and baseline protection. |
| `POST P/builds/{name}/release-admission` | Internal cleanup only with top-level `uid` and `resourceVersion` on a terminal Build marked for deletion | Release admission after baseline queries see deletion. Identity, version or visibility failures cause conflict. Related cleanup may continue. |

Outside single mode active builds on target, referenced baselines or deletion of a non-latest release can return 409. Distinguish `BuildTargetBusy`, `BuildDependency` and `BuildNotLatestPublished`. Single mode skips target and cross-build baseline checks but still requires terminal state.

### 3.4 Jobs and nodes

<a id="api-job-001"></a>

#### 3.4.1 Create Jobs and protect status

| Property | Specification |
| --- | --- |
| Feature ID | `API-JOB-001` |
| Actors | BuildInfo Controller, Scheduler, Gateway |
| Trigger | Create Job, assign or report execution |
| Preconditions | Valid build inputs, resources and script references |
| Inputs | Job or status update |
| Outputs and postconditions | Create pending task and persist results |
| Error handling | Reject pinned input changes and terminal overrides |
| Acceptance criteria | [API-AC-021](#api-ac-021) |

**Business rules**

Initialize Job phase and stage to Pending. Validate build inputs, resources, scripts and source plans. Record observed script versions, artifact instance and sources at creation.

- Script references require name, UID and resource version. Ordinary updates cannot replace observed script details, artifact instance or source plan.
- Project retention uses annotation `ebs.io/job-retention-period`. Job captures policy at creation in an immutable same-name label and rejects that annotation. Accept positive integer hours or days such as `24h` and `7d`. Reject `0d` and `1d2h`.
- Job `/status` preserves spec and protected metadata. Late results cannot overwrite Succeeded, Failed or Aborted.

<a id="api-job-002"></a>

#### 3.4.2 Abort a Job

| Property | Specification |
| --- | --- |
| Feature ID | `API-JOB-002` |
| Actors | Gateway, Controller Manager |
| Trigger | Submit abort for named Job |
| Preconditions | Current target UID known |
| Inputs | Project, name, UID and optional reason |
| Outputs and postconditions | Record abort or return existing terminal result |
| Error handling | 409 for mismatched UID |
| Acceptance criteria | [API-AC-014](#api-ac-014) |

**Business rules**

`POST P/jobs/{name}/abort` requires current Job UID. Optional reason is limited to 1024 Unicode characters. Accept one JSON object up to 16 KiB.

```json
{
  "uid": "c1be76c1-e216-4ce9-b452-84878077d436",
  "reason": "Cancel superseded build"
}
```

| Target state | Response and effects |
| --- | --- |
| Pending or Running with matching UID | 200, set Aborted, end time and abort message |
| Terminal with matching UID | 200, preserve result, message and time |
| Recreated under same name | 409, preserve replacement |
| Missing UID or excessive reason | 422 without changes |
| Missing object | 404 |

On abort conflicts reread and verify UID, attempting up to five times. Runner and controllers complete process termination and cleanup after the API reports Aborted.

<a id="api-job-003"></a>

#### 3.4.3 Archive and clean up Jobs

| Property | Specification |
| --- | --- |
| Feature ID | `API-JOB-003` |
| Actors | Controller Manager |
| Trigger | Archive terminal Job, verify migration or finish cleanup |
| Preconditions | Terminal Job with end time |
| Inputs | Identity, version and retention or deletion action |
| Outputs and postconditions | Queryable migration result and historical snapshot |
| Error handling | Retention requires confirmed archival before source cleanup |
| Acceptance criteria | [API-AC-015](#api-ac-015) |

**Business rules**

Deletion and history retention are separate intents. Reject direct deletion of active Jobs. Initial archival requires a terminal Job with end time and an existing parent Build outside deletion.

| Method and path | Function | Verification |
| --- | --- | --- |
| `POST P/jobs/{name}/archive` | Record retention intent, freeze source Job and write historical snapshot | Verify source UID and snapshot. Never overwrite another instance on conflict. |
| `GET P/jobs/{name}/archive` | Check migration | Durable records confirm migration after source disappears |
| `PUT P/jobs/{name}/finalizers` | Complete source cleanup | Confirm retained snapshot before releasing source protection |
| `GET/DELETE P/oldjobs/{name}` | Read archive or request history deletion | Reads return Job. Deletion first records intent. |
| `PUT P/oldjobs/{name}/finalizers` | Complete historical cleanup | Reject premature cleanup while migration remains incomplete |

Archive POST and both finalizers PUT requests use nested preconditions. Build `release-admission` uses top-level parameters. Substitute actual values from the current target.

```json
{
  "preconditions": {
    "uid": "c1be76c1-e216-4ce9-b452-84878077d436",
    "resourceVersion": "12345"
  }
}
```

Archival spans etcd and ES. On lost responses query migration and compare source UID before continuing or completing cleanup. A source Job 404 alone cannot confirm archival.

<a id="api-runner-001"></a>

#### 3.4.4 Manage Runner lifecycle

| Property | Specification |
| --- | --- |
| Feature ID | `API-RUNNER-001` |
| Actors | Gateway, Controller Manager |
| Trigger | Register node or update status |
| Preconditions | Node and instance identity known |
| Inputs | Name, instance ID, type, architecture and status |
| Outputs and postconditions | Create offline node with status updates and restricted deletion |
| Error handling | Reject instance ID changes and online deletion |
| Acceptance criteria | [API-AC-016](#api-ac-016) |

**Business rules**

| Action | Rule |
| --- | --- |
| Registration | Require name, execution type, architecture and canonical lowercase UUID v4 instance ID. Type and architecture labels must match spec. Start Offline. |
| Update | Instance ID immutable. Check taints and label consistency. Preserve status on ordinary updates. |
| Reporting | Maintain Online, Offline and Evicted via `/status`. Gateway separately authorizes the reporting Runner. |
| Delete | Delete only Offline or Evicted nodes. Protect online nodes. |

### 3.5 Configuration and identity

<a id="api-config-001"></a>

#### 3.5.1 Manage configuration and scripts

| Property | Specification |
| --- | --- |
| Feature ID | `API-CONFIG-001` |
| Actors | Initialization and configuration maintainers |
| Trigger | Initialize defaults or submit changes |
| Preconditions | Configuration storage available |
| Inputs | Name and content of configuration or script |
| Outputs and postconditions | Supply missing defaults and save valid changes |
| Error handling | Invalid input preserves existing object |
| Acceptance criteria | [API-AC-017](#api-ac-017) |

**Business rules**

Create missing `Config/build-target`, `Config/build-resource`, `Config/services` and `Script/rpmbuild` on startup. Bundled content never replaces stored objects. Read actual versions after upgrades.

| Object | Validation and usage |
| --- | --- |
| Config | Cluster-scoped with DNS subdomain names and nonempty UTF-8 text without NUL. Three built-in types also require strict YAML parsing and business validation. |
| build-target | Defines distributions and architectures. Check selected targets on Project writes and Build creation. |
| build-resource | Validate each resource configuration level and merged requirements |
| services | Validate service instances and addresses. Verify project artifact references against configuration. |
| Script | Cluster-scoped nonempty UTF-8 without NUL. First line specifies an absolute interpreter via `#!` without carriage returns. |

See the [Config model](../design/data-models~config.md) and [Script model](../design/data-models~script.md). Gateway separately protects built-in Config deletion and script access.

<a id="api-iam-001"></a>

#### 3.5.2 Manage IAM resources

| Property | Specification |
| --- | --- |
| Feature ID | `API-IAM-001` |
| Actors | Gateway |
| Trigger | Read or update users and machine accounts |
| Preconditions | IAM enabled |
| Inputs | Profile, roles, quota or machine grants |
| Outputs and postconditions | Maintain public details and current grants |
| Error handling | Public resource operations never return private credentials |
| Acceptance criteria | [API-AC-006](#api-ac-006), [API-AC-007](#api-ac-007), [API-AC-022](#api-ac-022) |

**Business rules**

Startup flag `--enable-iam` defaults to off. Enabling installs `/apis/iam.ebs/v1` and `/internal/iam/v1`, initializes IAM indexes in ES and links project owner safeguards to user state.

| Resource path | Capability | Constraints |
| --- | --- | --- |
| `/apis/iam.ebs/v1/users` | Manage public profiles, enabled state, system roles and project quotas | Exclude private credentials from ordinary responses. Check owned projects before disabling or deleting users. |
| `/apis/iam.ebs/v1/machineaccounts` | Manage Runner and Service accounts, token lifetimes and grant scopes | Register internally. Preserve private credentials on ordinary updates. Validate Service projects and permissions independently. |

Service `projects` accepts project names or `["*"]` alone. Permissions include `projects:update`, `builds:create` and `builds:abort`. Gateway checks current grants per request. Authentication alone grants no unrestricted access.

<a id="api-iam-002"></a>

#### 3.5.3 Register, authenticate and manage personal credentials

| Property | Specification |
| --- | --- |
| Feature ID | `API-IAM-002` |
| Actors | Gateway |
| Trigger | Register, verify identity or manage credentials |
| Preconditions | IAM enabled and Gateway identity for PAT and OAuth |
| Inputs | Method and corresponding credentials or registration profile |
| Outputs and postconditions | Verification, registration or credential summary |
| Error handling | Reject mixed authentication method inputs |
| Acceptance criteria | [API-AC-002](#api-ac-002), [API-AC-022](#api-ac-022) |

**Business rules**

Paths below are relative to `/internal/iam/v1` for internal components. See [Gateway design](../design/ebs-gateway.md) for user login and machine token issuance.

| Method and path | Function | Results and boundaries |
| --- | --- | --- |
| `POST /users/register` | Password or first OAuth registration | Validate identity and profile and handle username and external identity conflicts. Reject credential method registration. |
| `POST /users/authenticate` | Verify password, OAuth identity or PAT | Select input by method. OAuth may require registration. PAT verification uses current account state and role. |
| `PUT /users/{name}/password` | Set user password | Gateway verifies caller and current password. Internal API validates and stores new credentials. |
| `POST /users/{name}/credentials` | Create PAT | Return plaintext only on successful creation. Reject supplied secrets, roles or project permissions. |
| `GET /users/{name}/credentials` | List credential summaries | Exclude reusable plaintext |
| `DELETE /users/{name}/credentials/{id}` | Revoke PAT | 204 on success. Safe to repeat after removal. |
| `POST /machineaccounts/register` | Register machine account | Persist public resource and private authentication data |
| `POST /machineaccounts/authenticate` | Verify machine credentials | Return verification and account information for Gateway token issuance |

Disabling a user suspends PATs. Same-name replacements never inherit deleted credentials. Gateway handles provider exchanges, browser context and callbacks. API Server maintains unique external identity mappings.

### 3.6 Operational reliability

<a id="api-ops-001"></a>

#### 3.6.1 Start up and check availability

| Property | Specification |
| --- | --- |
| Feature ID | `API-OPS-001` |
| Actors | Operators and deployment systems |
| Trigger | Start service, probe or check dependencies |
| Preconditions | Service started with credentials as required |
| Inputs | Probes, resource reads or metrics |
| Outputs and postconditions | Separate process, dependency and business availability signals |
| Error handling | One successful probe cannot verify all stores |
| Acceptance criteria | [API-AC-001](#api-ac-001), [API-AC-018](#api-ac-018), [API-AC-024](#api-ac-024) |

**Business rules**

| Check | What it verifies | Additional checks |
| --- | --- | --- |
| `GET /healthz`, `GET /livez` | Framework health including etcd | ES, IAM and build service availability |
| `GET /readyz` | Registered readiness checks and startup hooks | Completion of background admission recovery |
| Read Config and projects and list Jobs | Exercise ES and etcd reads respectively | Write permissions, archival and external services |
| `GET /metrics` | Service metrics including admission conflicts | Requires component authentication outside anonymous probes |

etcd failures affect Jobs, Runners and watches. ES failures affect projects, admission, configuration, history and enabled IAM. Archival requires both. Runtime ES outages may leave readiness green.

Admission recovery runs in the background. Investigate uncertain reservations using target, Build UID, deletion markers and recovery logs. A single timeout cannot establish a failed write or justify removing a reservation.

<a id="api-ops-002"></a>

#### 3.6.2 Handle errors and recover

| Property | Specification |
| --- | --- |
| Feature ID | `API-OPS-002` |
| Actors | Internal callers |
| Trigger | Read or write failure, timeout or watch interruption |
| Preconditions | Rejected operation, dependency failure or interrupted response |
| Inputs | State, preconditions and failure cause |
| Outputs and postconditions | Identifiable error or readback verification |
| Error handling | Unknown writes may have succeeded |
| Acceptance criteria | [API-AC-005](#api-ac-005), [API-AC-008](#api-ac-008), [API-AC-018](#api-ac-018) |

**Business rules**

Use Section 6 to distinguish bad parameters, authorization failures, conflicts and dependency errors. A missing response after disconnect cannot establish lack of effect.

## 4. Interface specification

### 4.1 External interfaces

[Gateway](../design/ebs-gateway.md) exposes user-facing HTTP routes. API Server interfaces serve internal callers. Internal discovery confers no external permissions.

### 4.2 Internal interfaces

| Path prefix | Purpose | Constraints |
| --- | --- | --- |
| `/apis/ebs/v1` | Projects, Builds, Jobs, nodes and configuration | See [API-RESOURCE-002](#api-resource-002) for resource discovery |
| `/apis/iam.ebs/v1` | User and machine accounts | Discoverable with IAM enabled |
| `/internal/iam/v1` | Registration, authentication and credential management | Separate routes requiring Gateway for PAT and OAuth |
| `/healthz`, `/livez`, `/readyz`, `/metrics` | Probes and observability | Anonymous GET only for the first three exact paths |

### 4.3 Interface constraints

| Action | Identity and concurrency fields |
| --- | --- |
| Ordinary and status updates | Use version from target read and respect resource-specific rules |
| Job abort | Top-level `uid` and optional `reason` |
| Build admission release | Top-level `uid` and `resourceVersion` |
| Job archival and both finalizers updates | `preconditions.uid` and `preconditions.resourceVersion` |

## 5. Capabilities and limits

### 5.1 Supported features

| Capability | Support | Boundary |
| --- | --- | --- |
| Project reads and global lists | Supported | Named objects still require project paths |
| Resource watches | Partial | Jobs and Runners only. ES resources excluded. |
| Field projection | Partial | JSON GET and List excluding watches and tables |
| Built-in IAM | Supported, disabled by default | Enable explicitly for integrated owner validity and quota checks |
| Per-component resource authorization and continuous ES readiness | Unsupported | Use network isolation and independent service checks |

### 5.2 Capacity and limits

| Item | Current value | Scope |
| --- | --- | --- |
| General resource body | 5 MiB | Dedicated operations have separate limits |
| Build admission release body | 4 KiB | One JSON object |
| Job abort, archive and finalizers request bodies | 16 KiB | Per request |
| Job abort reason | 1024 Unicode characters maximum | reason field |
| Sorted project Job pages | 1–100 items | Descending start time requires limit |
| Non-single target occupancy | One per project and architecture | Shared by full, incremental and specified |

### 5.3 Compatibility requirements

Verify operations through deployed resource discovery. Deploy API Server support for `triggerSeeds` and `Skipped` before upgrading dependent controllers. Preserve existing scheduling for graphs without trigger seeds. Clients must recognize skips separately from build failures.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| HTTP status | Typical cause | Caller response |
| --- | --- | --- |
| 400 | Malformed query, projection, JSON or dedicated preconditions | Correct request and check endpoint-specific parameters |
| 401, 403 | Identity failure, unauthorized component, quota or last owner protection | Check identity and `details.causes`. TLS failures may yield no HTTP response. |
| 404 | Missing target or uninstalled API | Verify version, project, name and IAM flag |
| 409 | Duplicate name, version or UID conflict, busy target or invalid state | Reread and wait or recompute according to cause |
| 410 | Expired watch version or pagination context | Restart listing and establish fresh watch or pagination |
| 412 | `FullBuildRequired` | Retry after publishing a full build for the same project and architecture |
| 413, 422 | Oversized request or invalid content | Shrink request or correct reported fields |
| 5xx or disconnection | Storage outage, dependency timeout or uncertain result | Back off reads and verify actual state before retrying writes |

### 6.2 Recovery behavior

- On conflict reread and stop the original operation if UID changes. Never replay stale updates directly.
- After Build creation or deletion timeout check admission, Build status and deletion marker. For uncertain archival check migration and source UID.
- Resume watches from confirmed versions and relist on expiry. Verify Job, project and enabled IAM endpoints separately after recovery.

## 7. Security and permissions

### 7.1 Authentication

Normal deployments identify components by client certificate. Gateway verifies user tokens. Headers cannot assert Gateway identity. Probe exemptions exclude subpaths and metrics.

### 7.2 Permission matrix

| Identity | Ordinary business APIs | Internal PAT and OAuth | Probe GET |
| --- | --- | --- | --- |
| Authenticated Gateway | Allowed | Allowed when IAM enabled | Allowed |
| Authenticated Controller Manager or Scheduler | Allowed | Denied | Allowed |
| No component certificate | Denied | Denied | Exact paths only |

This matrix assumes component authentication. Gateway checks user project permissions. Ordinary APIs still validate objects and state.

### 7.3 Auditing

Identify callers through Gateway records. Correlate resources, event times and migration by project, resource name and UID. Watch target conflicts for anomalies. Current state and aggregate metrics cannot reconstruct full user history.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Use isolated p and q projects, two available architectures, two Runners and IAM enabled. Separate resources except in concurrency and retry tests. Read back every write and verify responses and side effects including preservation after denial.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="api-ac-001"></a>API-AC-001 | [API-RESOURCE-001](#api-resource-001), [API-OPS-001](#api-ops-001) | Without client certificate query health, projects and metrics under normal authentication | Only probe accessible anonymously |
| <a id="api-ac-002"></a>API-AC-002 | [API-RESOURCE-001](#api-resource-001), [API-IAM-002](#api-iam-002) | Query test PAT list as Gateway and Scheduler | Only Gateway succeeds without plaintext credentials |
| <a id="api-ac-003"></a>API-AC-003 | [API-RESOURCE-002](#api-resource-002), [API-QUERY-001](#api-query-001) | Create same-name objects in p and q and select namespace q within p | No q objects returned. Global list distinguishes both. |
| <a id="api-ac-004"></a>API-AC-004 | [API-QUERY-001](#api-query-001), [API-QUERY-002](#api-query-002) | Page Builds selecting name and phase then excluding phase | Names retained, phases excluded and pagination preserved |
| <a id="api-ac-005"></a>API-AC-005 | [API-RESOURCE-003](#api-resource-003), [API-OPS-002](#api-ops-002) | Update Config from same version in two clients | First succeeds, second returns 409 without lost update |
| <a id="api-ac-006"></a>API-AC-006 | [API-PROJECT-001](#api-project-001), [API-IAM-001](#api-iam-001) | Add owner at quota then add as builder | Ownership denied. Otherwise valid builder consumes no quota. |
| <a id="api-ac-007"></a>API-AC-007 | [API-PROJECT-001](#api-project-001), [API-IAM-001](#api-iam-001) | Disable sole valid owner then add another valid owner and retry | First protected. Project no longer blocks second. |
| <a id="api-ac-008"></a>API-AC-008 | [API-BUILD-001](#api-build-001), [API-OPS-002](#api-ops-002) | Create incremental and specified without published full baseline | Both return 412. Publishing full for same target satisfies check. |
| <a id="api-ac-009"></a>API-AC-009 | [API-BUILD-001](#api-build-001) | Race two full builds for one target then submit valid single | Only one full admitted. Single unaffected. |
| <a id="api-ac-010"></a>API-AC-010 | [API-BUILD-003](#api-build-003) | Abort Processing Build twice and try restoring Processing | Original end time preserved and reversal rejected |
| <a id="api-ac-011"></a>API-AC-011 | [API-BUILD-002](#api-build-002) | Duplicate triggerSeeds, modify recorded seeds and submit Skipped with dispatch count 1 | All rejected. Valid zero-dispatch Skipped persists. |
| <a id="api-ac-012"></a>API-AC-012 | [API-QUERY-003](#api-query-003) | Watch two nodes via dedicated routes then supply fieldSelector and limit separately | Events scoped per node. Both extra parameters return 400. |
| <a id="api-ac-013"></a>API-AC-013 | [API-QUERY-002](#api-query-002), [API-QUERY-003](#api-query-003) | Sort project Jobs by start time, paginate and apply sort to Watch | Stable page order and 400 on sorted Watch |
| <a id="api-ac-014"></a>API-AC-014 | [API-JOB-002](#api-job-002) | Abort recreated Job with old UID then repeat with current UID | Old UID returns 409. Replacement transitions only once. |
| <a id="api-ac-015"></a>API-AC-015 | [API-JOB-003](#api-job-003) | Archive terminal Job with end time, verify snapshot, clean source and check migration | Migration and history remain verifiable after source disappears |
| <a id="api-ac-016"></a>API-AC-016 | [API-RUNNER-001](#api-runner-001) | Change Runner instance ID, delete online then delete offline | Only offline deletion succeeds |
| <a id="api-ac-017"></a>API-AC-017 | [API-CONFIG-001](#api-config-001) | Edit built-in script and restart. Submit script without valid interpreter. | Existing script preserved and invalid script rejected |
| <a id="api-ac-018"></a>API-AC-018 | [API-OPS-001](#api-ops-001), [API-OPS-002](#api-ops-002) | Simulate ES and etcd outages separately and compare probes and resource calls | Calls expose dependency failures. readyz alone cannot establish ES health. |
| <a id="api-ac-019"></a>API-AC-019 | [API-PROJECT-002](#api-project-002) | Change confirmed primary commit and pinned manifest separately | Both rejected with original commit and manifest intact |
| <a id="api-ac-020"></a>API-AC-020 | [API-BUILD-003](#api-build-003) | Release deleting terminal Build using wrong UID then latest UID and version | 409 first. Release succeeds after deletion visible to baseline queries without freeing unrelated targets. |
| <a id="api-ac-021"></a>API-AC-021 | [API-JOB-001](#api-job-001) | Create valid Job, inspect status, finish and attempt Running | Both phase and stage start Pending. Terminal rollback rejected. |
| <a id="api-ac-022"></a>API-AC-022 | [API-IAM-001](#api-iam-001), [API-IAM-002](#api-iam-002) | Enable IAM. As Gateway, create, list and revoke a PAT, then try to authenticate with it | Only creation returns plaintext. Revoked token fails and public account excludes secrets. |
| <a id="api-ac-023"></a>API-AC-023 | [API-BUILD-002](#api-build-002) | Submit repositoryUID alone then add valid contentURL | Incomplete pair rejected. Valid baseline readable and release checked separately. |
| <a id="api-ac-024"></a>API-AC-024 | [API-OPS-001](#api-ops-001) | Seed custom settings and scripts and reread after restart | Existing contents preserved and missing defaults created |

## 9. References

- [Gateway design](../design/ebs-gateway.md)
- [API Server design](../design/ebs-apiserver.md)
- [Resource model](../design/data-models.md)
- [Access control](../concepts/access-control.md)

Regression test locations

- [Routing and projections](../../../backend/ebs-apiserver/pkg/server/)
- [Object validation](../../../backend/ebs-apiserver/pkg/apis/ebs/validation/)
- [Resource lifecycle](../../../backend/ebs-apiserver/pkg/registry/ebs/)
- [IAM](../../../backend/ebs-apiserver/pkg/iam/)
- [Elasticsearch storage](../../../backend/ebs-apiserver/pkg/storage/esstore/)
