# Config Data Model and Usage Conventions

[中文](../../zh/design/data-models~config.md) | English

## 1. Responsibilities

Cluster-scoped Config stores YAML text in spec.content, parsed by consumers according to object name. BuildInfo Controller selects configuration when creating Jobs; Scheduler and Runner consume the values frozen into Job. Build scripts are covered by the [Script contract](data-models~script.md).

| Object | Content | Scope | Result carried by Job |
|--------|---------|-------|-----------------------|
| Config/build-target | Distribution (distro), architecture, and image mappings | Cluster; Ops/Admin | BuildInfo.spec.image → Job.spec.runtimeSpec.image |
| Config/build-resource | CPU/memory rules by package name and architecture | Cluster; Ops/Admin | spec.resources |
| Config/services | Artifact Manager instance endpoints and Git Server management endpoint | Cluster; Ops/Admin | Artifact instance identity and logical Git clone URL, not the complete configuration |

Config validates common metadata/content format. API Server additionally parses and validates business content when creating/updating build-target, build-resource, and services. Consumers must handle read/parse failures. Sections 2–4 define validation ownership and structures; see [data models](data-models.md) for public fields.

- [Build targets](#2-build-target-content)
- [Build resources](#3-build-resource-content)
- [Service configuration](#4-service-configuration-content)

### 1.1 Public resource and access

Config is an ebs/v1 cluster resource with plural configs. Names are cluster-unique; no namespace, status, or Project overrides. Built-ins are build-target, build-resource, and services. Each spec.content is nonempty UTF-8 YAML, including YAML-compatible JSON syntax. Gateway permits only Ops/Admin to read/write raw Config.

```yaml
apiVersion: ebs/v1
kind: Config
metadata:
  name: build-target
spec:
  content: |
    targets: {}
```

Config persists original text, concurrency versions, and access boundaries. It has no business-type field and does not expand YAML into separate API fields. Object name selects the parser. Gateway projects public build targets separately without returning raw configuration.

```text
GET /apis/ebs/v1/configs
POST     /apis/ebs/v1/configs
GET /apis/ebs/v1/configs/{name}
PUT      /apis/ebs/v1/configs/{name}
PATCH    /apis/ebs/v1/configs/{name}
```

Gateway forbids deletion of all three built-ins. No Watch or /status is provided. PUT/PATCH must check resourceVersion conflicts; content changes increment generation. Controllers reading the internal API still verify object identity and content format rather than relying on Gateway filtering.

API Server validates name, nonempty content, UTF-8, absence of NUL, and request-size limits. Built-in content follows 2.2.1, 3.2, and 4. Defaults initialize create-only before Ready without overwriting existing objects. Business-invalid content for other Config names may still be saved: consumers must parse/validate by name and never silently continue with an empty table or stale cache. UI preflight checks do not replace consumption-time validation.

## 2. Build-target content

### 2.1 Goals and scope

Config/build-target supplies OS, architecture, and image mappings shared by frontend target choices and controller image selection.

- Frontend derives Project distro choices and then buildArches from the selected distribution.
- Project distro is immutable after creation; Build does not duplicate it.
- Build Controller selects by Project.spec.distro and Build.spec.arch and freezes the image into BuildInfo; BuildInfo Controller reuses it for Jobs.
- Ops/Admin updates through Gateway take effect without restarting services.

### 2.2 Object

The name is fixed to build-target. Business structure is decoded from content, not Config.spec.targets:

```yaml
apiVersion: ebs/v1
kind: Config
metadata:
  name: build-target
spec:
  content: |
    targets:
      openEuler-24.03-LTS-SP4:
        arches:
          x86_64:
            image: registry.example.com/build/openeuler:24.03-lts-sp4-amd64
          aarch64:
            image: registry.example.com/build/openeuler:24.03-lts-sp4-arm64
      openEuler-mainline:
        arches:
          x86_64:
            image: registry.example.com/build/openeuler:mainline-amd64
```

Image addresses are examples, not built-in available images. See [decoded structures](data-models.md#built-in-content-formats). Do not maintain additional supportedOS, supportedArch, image-digest, or configuration-version fields; reuse metadata.resourceVersion/generation.

#### 2.2.1 Validation and interpretation

| Field | Rule |
|-------|------|
| content.targets | OS-to-target map; empty is allowed and means no new build targets are accepted |
| Distribution key | Nonempty, no surrounding whitespace; distribution syntax follows Kubernetes label-value character/length constraints without generating an OS label; exact match with Project.spec.distro |
| arches | At least one architecture per OS; options come only from selected OS, not a union across distributions |
| Architecture key | Existing Build target-architecture validation; not hardcoded to x86_64/aarch64; exact Build.spec.arch match |
| image | Required valid container reference with tag or digest; reject URL schemes, embedded credentials, and whitespace. Validate with an image-reference parser without network existence checks |

Do not normalize case, colons, or hyphens in OS names, or derive images from names. Operators maintain explicit mappings; missing entries have no default-image fallback.

### 2.3 API and permissions

Use /apis/ebs/v1/configs/build-target under 1.1; only operations roles read/write raw configuration. Project forms use GET /apis/ebs/v1/build-targets, returning `{"items":[{"distro":"openEuler-24.03-LTS","arches":["aarch64","x86_64"]}]}` without images or original content. API Server strictly parses/validates content.targets on creation/update, rejecting unknown fields, duplicate keys, and invalid target definitions with 422. On PUT/PATCH conflict, reread and prompt for a merge; never just replace resourceVersion and replay stale content.

### 2.4 Storage and initialization

Elasticsearch uses alias ebs-configs, initial index ebs-configs-v1, document ID build-target, and existing alias initialization. Reuse generic mapping: content remains raw in data, without OS/Arch/image index fields. Clients GET by name; no ES queries over nested configuration. The resource exposes no status.phase/status.stage filtering.

API Server embeds defaults/config/build-target.yaml. Before Ready:

1. Ensure index/alias and read the default object.
2. Keep an existing object; never overwrite production data with release YAML.
3. If absent, validate initialization YAML and create-only.
4. On concurrent create conflict, read the winner and continue without overwrite. Other storage errors fail initialization; unknown outcomes never justify overwriting.

Startup templates are not continuous synchronization sources. New releases do not change operator data; Ops imports production mappings through API/UI. An empty table permits API Server readiness but rejects new Projects, Project architecture changes, and new Builds when their target is unconfigured.

### 2.5 Build workflow

#### 2.5.1 Project and Build

Project.spec.distro stores the immutable distribution identifier; buildArches contains only nonempty, unique architectures. On Project creation or an ordinary update changing buildArches, API Server reads build-target once and verifies distro and every resulting architecture. PUT and merged PATCH candidates use the same validation.

- Missing distro: 422 Invalid at spec.distro. Missing architecture: 422 Invalid at spec.buildArches[i]. Do not write Project.
- Missing Config, read failure, wrong response type, or deserialization failure: 503 ServiceUnavailable; no Project write.
- Ordinary updates leaving buildArches unchanged and /status updates skip the lookup, allowing unrelated package/description edits despite target removal or temporary configuration failure. Distro immutability and field-format validation still apply.

Config writes validate full integrity; this lookup checks only mapping existence. It neither locks Config nor rewrites existing Projects after Config changes.

For every Build type, API Server first reads Project, verifies architecture membership, and gets distro from that same object. Before claiming a non-single target or writing Build, read/decode build-target and check the requested distro/architecture mapping without revalidating the whole table:

- Missing distro/architecture: 422 Invalid at Build.spec.arch, with Project distro and requested architecture in the message, not a nonexistent Build field. Create neither Build nor occupancy claim.
- Missing Config, read/type/deserialization failure: 503 ServiceUnavailable, not an input error or hardcoded fallback.
- Success: continue existing target, packages, concurrency-occupancy, and other validation.

This does not pin configuration. Build Controller resolves the then-current image when creating BuildInfo.

#### 2.5.2 Build Controller creates BuildInfo

Only when BuildInfo is absent, read Project/build-target, decode, select Project.spec.distro + Build.spec.arch, and write BuildInfo.spec.image. The same creation freezes bootstrapRepos/buildPayload. Existing BuildInfo is reused without rereading image configuration or overwriting image.

Missing configuration or transient reads return retryable errors. Permission, response-contract, deserialization, and missing-image mapping errors return PermanentError. Neither creates BuildInfo nor writes a terminal Build state; later polling reconciles after repair. AlreadyExists, Conflict, and Unknown follow the controller child-creation contract and reuse any server-created BuildInfo.

BuildInfo Controller copies BuildInfo.spec.image directly into Job.spec.runtimeSpec.image without querying build-target; Job templates cannot override it. Each round still reads Project once with includeFields=metadata,status.phase for termination guards and Artifact instance selection. Resource/Script read timing is unchanged.

#### 2.5.3 Effective boundaries

- Project distro is immutable; Build/BuildInfo do not duplicate it.
- BuildInfo image is required and immutable; all Jobs of a Build use that reference.
- Mapping updates/removal affect new Build admission and Builds without BuildInfo; existing BuildInfo continues with its frozen reference.
- Runner executes Job.runtimeSpec without reading Config.
- A pinned tag freezes only its string, not image bytes; use digest references for reproducible content.

### 2.6 Frontend and ebsctl

Operations management provides build-configuration editing for Ops and above: OS/architecture rows and images, plus full-spec YAML/JSON editing. Both modes share one draft without dropping fields; save carries original resourceVersion. Warn about in-progress Builds before removing a target.

Project creation/target editing:

- Fetch distro/architecture choices from /apis/ebs/v1/build-targets, display distribution and its architectures, sorted by name; no separate hardcoded frontend list.
- Select distro only at Project creation, then display read-only. Architectures remain editable without duplicates. Preserve existing values that configuration no longer supports and show a warning rather than silently rewriting them.
- Empty configuration shows no available targets. Failed requests display an error/retry instead of hardcoded choices.
- Preserve unsupported old targets with a no-longer-supported indication. Unchanged old targets do not block unrelated Project edits.
- Disable Build submission for unsupported targets and explain why; API Server remains authoritative.

ebsctl registers cluster-scoped Config get/list/create/replace/patch; -p/-n do not alter the path. Built-in delete and Watch are unsupported. Do not import image-registry credentials.

### 2.7 Implementation and acceptance

| Module | Scope |
|--------|-------|
| Public API | Config/List, scheme/DeepCopy registration; business content represented by consumer parsing types |
| API Server | Storage, common/built-in validation, initialization, ES alias, OpenAPI, and Build target-mapping admission |
| Gateway | Ops/Admin-only raw Config and public distro/architecture projection |
| Controller Manager | Parse content; freeze image into BuildInfo and reuse in Job |
| Frontend | Operations editing, Project distro/architecture choices, unavailable-target guidance |
| ebsctl | Cluster resource and permitted operations |

Use repository generation scripts rather than separately hand-maintained OpenAPI files.

Acceptance covers valid/invalid images and targets, empty configuration, Project distro and deduplicated architectures, Build admission using Project distro, BuildInfo image freezing, immutable/nonremovable distro, different images for two architectures, unauthorized writes, update conflicts, concurrent initialization without overwrite, rejected Builds leaving no occupancy, read failures, shared image across Job rounds, unknown Job-create confirmation, configuration changes preserving existing BuildInfo/Job, removed-target creation stop/recovery, and frontend preservation/error handling.

## 3. Build-resource content

### 3.1 Object and format

Config/build-resource is shared by all Projects. On Job creation, BuildInfo Controller reads it, resolves by package name (depend.RepoName) and architecture, and freezes Job.spec.resources. Scheduler/Runner do not read Config. Package name means the source repository name and matches Project packageRepos[].name, e.g. openjdk-1.8.0. Each spec in the same package receives the same resource rules independently. Rules are independent of target OS.

```yaml
apiVersion: ebs/v1
kind: Config
metadata:
  name: build-resource
spec:
  content: |
    default:
      requests:
        cpu: "4"
        memory: 8Gi
    packages:
      bash:
        default:
          requests:
            memory: 12Gi
      gcc:
        default:
          requests:
            cpu: "8"
            memory: 16Gi
          limits:
            cpu: "16"
            memory: 32Gi
        arches:
          aarch64:
            requests:
              cpu: "12"
```

default, packages, and arches are YAML fields inside content, not separate Config API fields. Empty packages means table defaults for all packages. Packages/architectures use maps; parsers must reject duplicate YAML keys rather than silently accept last-value overwrite. A package may configure only default or one or more arches.

### 3.2 Matching and validation

Merge `content.default` → `content.packages[packageName].default` → `content.packages[packageName].arches[arch]` per field. CPU and memory requests and limits are independent. A request override retains an inherited explicit limit. After merging, a missing request defaults to the corresponding limit. A request alone sets no hard cap. Omitting both gives a zero scheduling request and no hard cap for that resource.

The built-in configuration sets only requests. In the example above, bash requests 4 CPUs and 12Gi of memory without hard limits. On aarch64, gcc requests 12 CPUs and 16Gi and inherits limits of 16 CPUs and 32Gi.

API Server fully validates build-resource writes:

- CPU and memory requests and limits are optional.
- Only cpu/memory keys; unknown fields or misspellings such as memroy fail rather than disappear.
- Package names match `^[A-Za-z0-9][A-Za-z0-9+._-]*$`; spec-specific keys such as kernel:kernel-rt are not supported.
- Architecture keys match `^[a-z0-9][a-z0-9._-]{0,62}$` and exactly match Build Target/Runner names without alias conversion.
- Use nonnegative Kubernetes quantities. A merged request must not exceed its corresponding explicit limit.

These rules apply to named build-resource only. Strict YAML/JSON parsing rejects unknown fields, duplicate keys, and invalid rules with 422. Other Config names may store different content formats. UI/ebsctl may preflight. BuildInfo Controller trusts API Server-validated rules: read, deserialize, and merge, without repeating package/architecture/quantity/final-resource validation. New rules affect only subsequently created Jobs.

Before upgrading, migrate existing Config keys from spec names to package names and consolidate rules for the same package. The default template does not overwrite existing Config objects; existing Jobs retain their resources.

### 3.3 Reads and failures

A reconcile needing new Jobs GETs /apis/ebs/v1/configs/build-resource and parses once; new Jobs in that round share the result. On 404, E-27 writes ResourceConfigUnavailable=True/reason=ResourceConfigMissing, pauses new dispatch, and requeues after 5 seconds while preserving spec states and not ending BuildInfo. Read, response-type/identity, or deserialization failures never use empty rules/stale cache or create new Jobs that round; record the error and use controller error backoff. Successful pre-dispatch read clears the Condition and resumes. Repeated waits for the same missing configuration do not rewrite status. Observing existing Jobs and collecting results remain unaffected.

Do not add a configuration-source annotation to Job; scheduling uses frozen spec.resources only.

### 3.4 Initialization, updates, and capacity

Before Ready, API Server create-only initializes build-resource from defaults/config/build-resource.yaml, containing table defaults of 4 CPU/8Gi and package overrides. Keep existing objects; read the winner after concurrent create conflict. Initialization uses Config API defaulting/common/business validation, not direct ES writes. Templates are not synchronization sources and deployments do not overwrite operator updates.

Whole-table updates carry metadata.resourceVersion. On 409, reread and merge user edits by package, never replace the version and replay the old object. Batch generation sorts package names stably. At thousands/tens of thousands of packages, load-test serialized size, request limits, and parse time. Parsed results may be cached by UID/resourceVersion, but every round reads the current object; invalidation or parse failure stops new dispatch. No per-package REST API or storage sharding initially.

Gateway permits only Ops/Admin reads/writes; BuildInfo Controller uses internal identity directly against API Server. Gateway forbids built-in deletion, Watch, and /status.

## 4. Service-configuration content

### 4.1 Object and shared types

Config/services stores service endpoints in artifactManagers and gitServer. The former supports multiple instances; the latter is one endpoint set, without Git Server instance selection or Project annotation.

Public ebs/v1 content types are shared by API Server, Controller Manager, and Gateway. They parse spec.content and are not separately registered API resources:

```go
const ServiceConfigName = "services"

type ServiceConfigContent struct {
    ArtifactManagers map[string]ServiceEndpoints `json:"artifactManagers" yaml:"artifactManagers"`
    GitServer        ServiceEndpoints            `json:"gitServer" yaml:"gitServer"`
}

type ServiceEndpoints struct {
    InternalURL       string `json:"internalURL" yaml:"internalURL"`
    RunnerInternalURL string `json:"runnerInternalURL,omitempty" yaml:"runnerInternalURL,omitempty"`
    RunnerExternalURL string `json:"runnerExternalURL,omitempty" yaml:"runnerExternalURL,omitempty"`
}
```

ServiceEndpoints separates control-plane and Runner addresses. artifactManagers is a map; gitServer one object. JSON/YAML fields remain unchanged. Runner projection preserves the two top-level fields and only Runner addresses, excluding internalURL.

### 4.2 Address semantics

| Field | Consumer and purpose |
|-------|----------------------|
| artifactManagers.{instance}.internalURL | Controller Manager materialization/publication APIs and repository metadata |
| artifactManagers.{instance}.runnerInternalURL | Internal Runner logs/artifacts uploads and build-repository access |
| artifactManagers.{instance}.runnerExternalURL | External Runner logs/artifacts uploads and build-repository access |
| gitServer.internalURL | Snapshot sync/status/commit resolution; BuildInfo read-only /command |
| gitServer.runnerInternalURL | Internal Runner source-clone entry |
| gitServer.runnerExternalURL | External Git Server entry; current external-mode cloning uses origin_url instead |

Git Runner addresses are HTTP(S) service bases without /git or repository paths, e.g. http://git.internal:8084. Combine with clone_path /git/atomgit.com/src-openeuler/gcc.git for the actual URL. Preserve reverse-proxy path prefixes. Both Runner addresses may be empty/omitted, with no fallback to management internalURL.

The ebs.io/artifacts annotation and artifact://{instance}/... keep their semantics. Gateway restricts adding, changing or removing this annotation to Ops/Admin project owners. Ordinary users cannot explicitly set it at creation; omission selects default. Unrelated updates preserving its existing value remain allowed. On Project creation/annotation change, API Server verifies the artifactManagers key, default when absent. Other Project updates skip this check; Project stores no physical address.

Git Server returns deployment-independent clone_path (/git/...). Controller Manager prefixes git-server:// to produce git-server:///git/... in Snapshot.cloneURL and then Job payload.clone_url, never rewriting it with gitServer.internalURL. Empty authority identifies the sole Git Server. See [Runner](runner.md) for mode selection/local payload rewriting.

This object stores addresses only: no credentials, CA, private keys, or request timeouts. Listener settings and caller TLS/timeout/retry settings remain deployment configuration.

### 4.3 Admission and permissions

API Server ValidateConfig checks creation/updates completely:

- artifactManagers is nonempty; instance names are DNS1123 labels, each with required internalURL. default is not mandatory, but Projects selecting it still require existence.
- gitServer and its internalURL are required.
- Every nonempty address is absolute HTTP(S) with hostname; explicit ports range 1–65535. Reject credentials, query, fragment, and whitespace. Preserve allowed path prefixes when appending APIs. Runner addresses may be empty/omitted; internal/external both allow HTTP/HTTPS.
- Strict YAML/JSON rejects unknown fields, duplicate keys, or any invalid service with 422 Invalid; never partially save.

Gateway permits only Ops/Admin to read/create/update raw Config, never delete. Ordinary users, anonymous callers, and Runners have no direct read access. Built-in-name recognition uses services. Full business validation belongs to API Server; consumers handle identity/type/deserialization/missing-used-entry errors without revalidating the entire table.

Content updates carry resourceVersion. Conflicts require reread/merge, not version replacement that overwrites other service settings.

### 4.4 Default object

```yaml
apiVersion: ebs/v1
kind: Config
metadata:
  name: services
spec:
  content: |
    artifactManagers:
      default:
        internalURL: http://artifact-manager:8081
        runnerInternalURL: http://127.0.0.1:8081
        runnerExternalURL: ""
      art-01:
        internalURL: http://artifact-manager.art-01:8081
        runnerInternalURL: ""
        runnerExternalURL: ""
    gitServer:
      internalURL: http://git-server:8080
      runnerInternalURL: http://127.0.0.1:8084
      runnerExternalURL: ""
```

Before Ready, API Server initializes create-only from embedded defaults/config/services.yaml using the same validation. Keep existing objects; read concurrent-create winners. Initialization does not probe connectivity, so absent Git Server/Artifact Manager deployments do not block readiness.

Default gitServer.internalURL fits Docker Compose and Kubernetes controllers in Git Server's namespace; cross-namespace deployments need namespace-qualified service names. Default 127.0.0.1 Runner addresses fit only colocated, host-network Runners: Artifact Manager host port 8081 and mapped Git Server port 8084. Other deployments need reachable addresses. Change through Ops API/UI, not initialization-template overwrite.

### 4.5 Controller Manager consumption and updates

Shared pkg/serviceconfig reads/deserializes services. pkg/artifacturl handles logical Artifact URLs only, without independently reading a dedicated Config.

- Reconciles needing either service read latest Config once and share one immutable snapshot. State collection/terminal checks that do not need them skip the read.
- Snapshot/BuildInfo construct the round's Git client from gitServer.internalURL; RpmRepo/BuildInfo select Artifact management endpoints by instance. A BuildInfo round using both does not GET twice.
- Next-round reads pick up updates without restart; no Config Watch. Remove --git-server-addr but retain timeout/retry/sync-cache-TTL flags. No address flag/hardcoded fallback.
- Share provider/factory, never mutate a client's address across concurrent reconciles. All Git calls in one round use one client. Sync caches are address-isolated; changed endpoints cannot reuse old CheckSynced results. Retain only current clients and old clients still held by in-flight calls, not permanent caches for every historical endpoint.
- UID/resourceVersion may key parsed-result reuse, but read current version every round. Read failure cannot use stale cache; release round references and avoid unlimited version retention.
- Missing Config, network, timeout, and 5xx are retryable. Permission, identity/type, or deserialization-contract errors are PermanentError, awaiting framework polling. Neither counts as package-sync failure nor directly writes terminal Build/Snapshot/BuildInfo failure. Remote business-request errors follow each controller's contract.

Address updates change access, not migrate data. New Git endpoints must preserve paths and pinned commits. Changing an Artifact instance endpoint must retain its repositories, Manifests, and uploads. Never rewrite frozen logical clone URLs, commits, or instance identifiers. Independent Artifact storage requires a new instance key, not redirecting an old key to empty storage.

### 4.6 Runner endpoint projection

Gateway GET /apis/ebs/v1/service-endpoints reads the same Config each request and returns artifactManagers/gitServer with runnerInternalURL/runnerExternalURL only, never management addresses. Read failures return service unavailable without stale-cache fallback. Only Runner Tokens are accepted; no Job, Project, or Runner-name parameters.

Runner reads this projection from Gateway. Refresh intervals, per-Job snapshots, missing-address handling, and clone rewriting follow the [Runner design](runner.md). No additional fallback rules are defined here.

### 4.7 Implementation scope and acceptance

| Module | Scope |
|--------|-------|
| Public API | ServiceConfigContent, ServiceEndpoints, ServiceConfigName, generated code |
| API Server | Built-in validation/defaults; Project annotation checks artifactManagers |
| Gateway | Built-in-name recognition; projection of both services' Runner endpoints |
| Runner | Periodic refresh; mode-based artifact:// resolution; internal git-server:/// conversion, external origin_url; local payload.json |
| Controller Manager | Shared provider; per-round clients for two Git consumers; Artifact URL resolver using new structure; remove Git-address flag |
| Deployment/operations docs | Initialize services, configure addresses, remove Controller Manager Git-address flag |

Acceptance covers default/concurrent initialization, no overwrite on updates, both services' validation, Config permissions, Project instance checks, projection excluding management addresses, one read per multi-service reconcile, update effectiveness, fixed in-flight addresses, isolated Git caches, and configuration failures not triggering business failure. Deployment templates are not dynamic-configuration overwrite sources.
