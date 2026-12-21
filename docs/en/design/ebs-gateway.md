# ebs-gateway Design

[中文](../../zh/design/ebs-gateway.md) | English

## Responsibilities, goals, and non-goals

`ebs-gateway` is EulerMaker's external request entry point between clients and `ebs-apiserver`. It handles public reads, token authentication, user-state checks, Project authorization, auditing, rate limiting, and forwarding.

```text
users / external systems / runner
                |
                v
           ebs-gateway
                |
                v
          ebs-apiserver
                |
                v
       etcd / Elasticsearch
```

Gateway stores no business resources. IAM in apiserver owns User and MachineAccount. OAuth carries short-lived login context in encrypted HttpOnly Cookies without Gateway connections to ES/etcd. Replicas share a key ring and do not require instance sessions or sticky routing; see [Cookie context](#cookie-context).

Anonymous callers can read complete public business objects, but cannot watch, write, or access Runner/IAM. Authenticated users receive the write permissions appropriate to their identity. Gateway reads current User state and Project ownership, and exchanges MachineAccount credentials for Runner or Service tokens. Service requests use their own rules in 4.3.1, not the general public-read, User, or Runner permissions.

`/auth/machine-token` supports both machine identities. Service identity is verified by account name on every request. Registration forwards MachineAccount `projects` and `permissions`; Service requests use the account's current project and operation grants. Either list being empty means no resource-operation permission.

### Goals

| Goal | Scope |
| --- | --- |
| Unified entry | Users, external systems, and Runners access `ebs/v1` through Gateway |
| Public reads | Anonymous and eligible authenticated callers get/list complete Project, Snapshot, Build, BuildInfo, BuildGraph, RpmRepo, and Job objects; no anonymous Watch |
| Authentication | Registration/login delegates credentials to IAM; Gateway issues and verifies JWTs |
| User checks | Verify current existence and enabled state through User API |
| Machine authentication | Authenticate MachineAccount and issue short-lived Runner/Service tokens; Service uses explicit project/operation grants |
| Forwarding | Proxy authorized requests to apiserver |
| Watch | Stream authorized Project- and Runner-scoped Job lists |
| Audit | Record path, method, status, latency, and caller identity |
| Rate protection | Apply caller limits to protect upstream services |
| Write isolation | Use authenticated identity and Project labels, including member sharing |
| No business storage | Business data stays upstream; OAuth context stays in encrypted Cookies |

### Non-goals

- Execute builds, schedule work, resolve sources, or reconcile resource deletion; those belong to controllers, Scheduler, Runner, and data services.
- Access etcd/ES directly, hold User password hashes, or enforce external-identity uniqueness; IAM owns accounts, credentials, and registration consistency.
- Replace apiserver's full validation, storage version checks, or lifecycle guards. Passing authorization is not successful persistence.
- Provide cluster-wide quotas, cross-instance Watch deduplication, or generic idempotent replay of writes.

Detailed contracts follow the design overview. Public types and generated OpenAPI describe field structure; this document explains authorization, writable boundaries, and recovery. Component documents without an English edition link to Chinese references.

## Core request flows and design tradeoffs

### Ordinary resource requests

```text
Request
  -> Audit
  -> Recovery
  -> PrepareQuery (Watch validation and ordinary-list pagination)
  -> Authenticate (route-specific authentication mode)
  -> LimitIdentity (identity/IP or anonymous IP)
  -> Authorize (route identity admission, Service grants, object ownership)
  -> Request preparation and field-permission checks
  -> ReverseProxy
  -> Response
```

Global PrepareQuery validates Watch before authentication. Allowed Watch requests retain their original query parameters and still require authentication/authorization. Non-Watch GET lists with explicit `ListLimit` normalize missing, invalid, repeated, or excessive `limit` to the route maximum; valid limits and other parameters remain intact. This currently covers Project, Build, Job, OldJob, Snapshot, BuildInfo, BuildGraph, and RpmRepo, not unconfigured Runner/IAM/Config/Script lists.

Authentication only permits authorization to proceed. Route identity, ownership, and writable-field rules still apply, followed by apiserver's full validation and persistence. Invalid credentials cannot fall back to anonymous reads. Ops/Admin do not bypass resource-specific ownership or field restrictions.

### Login and credential exchange

Password or OAuth login confirms identity through IAM before Gateway issues a JWT. Gateway owns OAuth redirects, Cookie context, and delivery; IAM owns external-identity uniqueness and User creation. Unknown registration outcomes require confirmation, not an assumption that no account exists. MachineAccount exchange derives identity type and permissions from IAM, not caller claims. IAM authenticates PATs per request; a PAT cannot derive new credentials. See [Auth](#43-auth), [OAuth](#oauth-login), and [registration/password login](#44-registrationandpasswordlogin).

### Watch and completion

Only authorized Project Job lists and named Runner Job lists support Watch. Connection establishment checks identity, ownership, and applicable concurrency limits; data then streams. Client disconnect cancels upstream work; completion releases local counts. Reconnection reauthenticates and reauthorizes. Gateway persists no event cursor and guarantees no replay across connections. Clients recover using upstream versions and errors such as 410; see [Watch forwarding](#52-watch-forwarding).

### Key choices and costs

| Choice | Purpose | Cost/boundary |
| --- | --- | --- |
| Gateway owns caller permissions; apiserver owns business validation | Centralize identity, ownership, and field permissions | Direct apiserver access still needs component identity and network isolation, not caller-supplied headers |
| No business storage; read necessary identity/grant data live | Changes affect subsequent requests | Upstream reads add cost and dependency; failures must deny affected requests |
| Encrypted Cookie OAuth context | Avoid sticky sessions/shared session storage | Replicas need matching configuration, key rings, and clocks; size, expiry, and replay limits remain |
| Instance-local limits and Watch counts | Avoid distributed coordination | Scaling, restarts, and eviction affect limits; these are not cluster-wide quotas |
| Build a complete PATCH candidate before field checks | Prevent parent replacement and move/copy bypasses | Requires prereads and size limits; apiserver resolves version conflicts, with no automatic replay |

## Identity, state, and data ownership

| State | Owner/use | Restart and replica boundary |
| --- | --- | --- |
| User, MachineAccount, PAT, OAuth identity claims | Persisted by apiserver/IAM | Gateway restart does not revoke accounts or undo registration; IAM protocols confirm outcomes |
| Project owner/member and Service grants | Persisted resources define objects/operations | Subsequent checks use current applicable state; accepted in-flight operations are not rolled back |
| JWT | Client-held; verified with configured HMAC key | Unchanged key survives restart, subject to expiry/identity checks; rotation invalidates old JWTs |
| OAuth login/register Cookies | Browser-held encrypted context, not API credentials | Matching replicas can continue; no expiry extension; config/key removal can end in-flight login |
| Rate buckets and Runner Watch counts | In-memory per Gateway | No persistence or replica sharing; restart resets counts; not business locks/global quotas |
| Provider Discovery/verifier state | Initialized on demand and reused in-process | Configuration reloads on restart; retries/JWKS refresh follow OAuth rules, not durable transactions |
| Proxy requests and Watch streams | Client/Gateway/upstream connections | Shutdown has a deadline; clients confirm outcomes or reconnect |

Separate public objects, private credentials, and temporary context. Publicly readable resources cannot contain secrets. Audit identity does not authorize recording tokens, Cookies, passwords, or bodies. See the [IAM boundary](ebs-apiserver.md#iam-api).

## Consistency and failure recovery

### Request success, state, and side effects

Authorization only allows forwarding; it proves neither upstream commit nor build termination/cleanup. Preserve upstream business errors. Timeout, cancellation, or disconnect may occur after commit: clients confirm object identity/version instead of blindly replaying unknown writes.

PUT/PATCH preread and forwarding are not atomic. Complete-candidate validation protects field scope, not resourceVersion/CAS. Conflicts require rereading and reassessment rather than overwriting newer state using stale decisions.

### Identity changes and dependency failures

Failed identity/grant reads deny affected requests, without anonymous fallback or stale grants. Disabling accounts, revoking PATs, or changing Service grants affects later checks; accepted operations and established Watch streams are not continuously reauthenticated. Reconnection must recheck.

OAuth code exchange, registration, and confirmation have different replay boundaries. Lost code-exchange responses require a new login; unknown registration results use existing-context confirmation, not new identity/profile writes. Clearing Cookies neither cancels issued registration nor proves server-side single consumption. See [OAuth recovery](#oauth-recovery).

### Restart and scaling

Gateway has no local business database to replay. Recovery needs deployment configuration, keys, and upstream persisted resources. Old connections and bucket balances are not restored. Replicas do not strengthen per-Runner/per-key limits, and clients cannot rely on one instance for login recovery. Validate config consistency, identity checks, Watch reconnection, and traffic distribution during scaling/failover.

## Security, operation, and upgrades

### Startup and health

Validate flags with parameter names and constraints; numeric errors may include values, never key material. Use klog's standard flags: InfoS for startup, ordinary shutdown, and audit; ErrorS for failures; Flush on normal/error exits. Verbosity controls explicit V(n) logging, not a minimum-severity filter. Default audit remains enabled without tokens, bodies, or keys. Gin runs in release mode.

`GET /healthz` returns fixed `200` and `ok\n`; it checks no apiserver, IAM, Provider, or business operation. It proves HTTP handler responsiveness, not end-to-end readiness. There is no separate upstream-dependency readiness probe. Provider initialization is demand-driven; Provider failure does not block ordinary proxying or enable password fallback. Other dependency failures affect their actual request paths and cannot be replaced by probe results.

### Shutdown and draining

Log successful startup only after binding the listener. SIGINT/SIGTERM stops new connections and allows at most 15 seconds for in-flight requests, including Watch; main waits for completion. Timeout forcibly closes connections and returns an error. Release signal subscriptions and upstream idle connections.

Deployment termination grace must accommodate draining/exit; test load-balancer removal and client reconnection. Fifteen seconds is a configured wait, not a guarantee that every write completes. Interrupted writes may have unknown outcomes; clients recreate Watch connections.

### Internal identity and networks

Client certificate/key flags configure a separate mTLS identity to apiserver. Its internal-client-ca-file verifies Gateway URI SAN, not forwarded end-user headers. Normally IAM PAT/OAuth internal endpoints require Gateway; only explicit insecure-allow-unauthenticated-clients development mode skips that check. Other APIs do not yet have complete per-component authorization, so restrict apiserver network access.

Gateway is the end-user authorization trust boundary. Certificates cannot compensate for a compromised Gateway. Client IP currently comes from the direct connection, not untrusted forwarding headers; shared proxies/NAT affect rate aggregation.

### Keys, upgrades, and rollback

JWT currently uses one HMAC key with no concurrent old/new verification. Updating the Secret and restarting all replicas invalidates old tokens and requires login again. Mixed-key replicas cannot verify each other's tokens: coordinate a maintenance window, temporarily run one replica, or explicitly accept transitional 401s. Missing configuration must not generate a random replacement key. Never log key files, decoded keys, or complete tokens.

OAuth Cookies use an independent key ring: load old/new keys, switch activeKeyID, wait for old context expiry, then remove the old key, restarting for each configuration change. This does not imply JWT rotation support. See [OAuth configuration](#oauth-configuration).

Before upgrading, check frontend auth entries, Gateway routes and JWT/Cookie formats, IAM APIs, and Secrets together. Enabling OAuth disables local password login/registration. Inconsistent replicas can reject routes or in-flight context; arbitrary mixed versions are not guaranteed safe.

Binary rollback does not undo IAM account/credential/claim writes or restore invalid tokens/Cookies. Verify old versions can read current configuration, use retained keys, and call current IAM; otherwise plan maintenance and reauthentication. Gateway has no business-data backup, but configuration/Secrets need controlled preservation and restoration. IAM owns its data backups.

### Audit, observability, and capacity

Follow [Audit](#42-audit) and auth redaction rules. Acceptance should observe status/latency, upstream failures, 429s, Watch connections/disconnects, OAuth/IAM failures, and drain behavior. These are requirements, not claims that a unified metrics endpoint or alerts already exist. Never use users, tokens, or registrationID as sensitive/high-cardinality metric labels.

Capacity results must state replica count, proxy topology, identity-key distribution, and long-connection count. Assess body limits, bucket capacity, and upstream-read pressure separately. Defaults are not throughput, recovery, or availability SLAs.

<a id="detailed-protocol-reference"></a>

## Detailed protocols and operational reference

The following sections retain their reference numbers. Their full input, error, and concurrency contracts govern behavior; the overview does not replace field or recovery rules.

## Resource ownership contracts

BuildGraph fields/lifecycle are in the [data model](data-models.md#buildgraph). Cluster Config is Ops/Admin-only regardless of Project membership; see [Config](data-models~config.md#11-public-resource-and-access).

Cluster Script uses `/apis/ebs/v1/scripts`: authenticated Users (including Ops/Admin) and Runners can get/list; Service receives 403, anonymous/invalid tokens 401. Reads/writes use authenticated limits; only Ops/Admin can create, PUT/PATCH, or delete. No Watch, status, or Project-scoped routes. Apiserver validates supplied delete UID/resourceVersion preconditions, contents, and update conflicts; Gateway has no name-based delete restriction and does not validate script bodies. See [Script](data-models~script.md).

Gateway exposes no Build or Build `/status` PUT/PATCH for any identity. Build Controller directly fixes incremental packages through apiserver. Existing create/abort permissions remain. Project classification labels and PATCH protection follow [label conventions](../../zh/design/labels.md#33-工程分类) and do not alter access permissions.

### 3.1 User model

Cluster User `metadata.name` is the globally unique stable identity and equals user JWT `sub`. IAM uses its own group:

```text
/apis/iam.ebs/v1/users
/apis/iam.ebs/v1/users/{name}
```

Gateway injects permission labels and enforces owner/member authorization. Apiserver does not interpret end-user owner/member access, but checks active ownership and applies owner-based [project quotas](ebs-apiserver.md#user-project-count-quota).

```yaml
apiVersion: iam.ebs/v1
kind: User
metadata:
  name: alice
spec:
  enabled: true
  scopes:
    - ebs:user
  displayName: Alice
  email: alice@example.com
```

- Enabled controls business API access. Scopes must contain exactly one of ebs:user, ebs:ops, ebs:admin.
- Password registration of username admin gets ebs:admin from apiserver; other names get ebs:user. OAuth registration always creates an ordinary user, regardless of name.
- Trusted internal processes may set admin status through User API; Gateway exposes no promotion endpoint.
- IAM authenticates passwords/client secrets and stores identity state/token TTL; Gateway issues JWTs.
- Ordinary users self-register their User and initial password. Every UserResolve reads current User without caching.

#### User project quota

`User.spec.quota.projects` limits owned projects: new registrations explicitly set 20; absence is unlimited. This does not include build/storage quota. Gateway injects owner but does not preread/count, cache a quota decision, or place quota in JWT/PAT. Apiserver counts and applies a soft quota allowing concurrent overage.

Only Admin login JWT may change quota through User PUT/PATCH. Ops, ordinary users, Runners, Services, and PATs cannot. Admin User protection has a narrow quota-only exception: all other fields stay unchanged; deleting an admin or changing its role/enabled state remains forbidden. Quota joins the allowed fields for non-admin Users.

Compare complete candidates for PUT, Merge Patch, and JSON Patch, including parent replacement and move/copy/mixed writes. PATCH becomes a complete PUT retaining original resourceVersion. Deleting quota removes the limit; unrelated PATCH retains it. Gateway does not revalidate numeric quota; apiserver 409/422 pass through. Frontend user management edits quota. Password/OAuth registration accepts no custom quota. Quota rejection/validation/conflict responses pass through. Deleting projects count until actual deletion becomes visible to ES queries.

### 3.2 Business resource ownership

| Resource | Ownership |
| --- | --- |
| User | Cluster-scoped IAM identity keyed by metadata.name |
| Project | Cluster-scoped, name is identity, labels define access |
| Snapshot, Build, BuildInfo, RpmRepo, Job | Project-scoped through metadata.namespace; inherit Project access |
| BuildGraph | Project dependency graph, publicly read-only; internal BuildInfo Controller creates/updates |
| BuildResult | Cumulative release result owned by the same-name Build in the Project |
| Runner | Cluster-scoped, no Project ownership |

```text
/apis/ebs/v1/projects/{project}/snapshots
/apis/ebs/v1/projects/{project}/builds
/apis/ebs/v1/projects/{project}/buildinfos
/apis/ebs/v1/projects/{project}/buildresults/{name}
/apis/ebs/v1/projects/{project}/buildgraphs
/apis/ebs/v1/projects/{project}/rpmrepos
/apis/ebs/v1/projects/{project}/jobs
```

Apiserver maps `{project}` to metadata.namespace. Gateway injects no user fields into these children. [Labels](../../zh/design/labels.md) centrally define names, values, and write permissions:

```yaml
metadata:
  labels:
    ebs.io/member-user.alice: owner
    ebs.io/member-user.bob: builder
    ebs.io/member-user.carol: owner
```

The creator becomes an owner. All owners may manage members and edit the Project. Both owners and builders may create/abort Builds, abort Jobs and watch Project Jobs. Service may update under 4.3.1 grants but cannot change members. Gateway exposes no Project deletion; internal operations use apiserver. See [membership migration](../../zh/design/labels.md#32-成员).

Creating build-purpose requires Ops/Admin; updating it requires both ownership and Ops/Admin. Ordinary owners can only preserve it, including parent replacement or PATCH deletion cases. Ops/Admin owners may edit configuration, annotations, labels, and members; non-owner Ops/Admin cannot change the purpose label. See [gating purpose](../../zh/design/labels.md#34-门禁构建用途). Public reads follow 4.1; authenticated Project-child writes follow ownership/member permissions. Runner uses its own token identity. User access requires an existing enabled User.

## Authentication, authorization, and proxy contracts

See [ordinary requests](#ordinary-resource-requests) for the complete chain.

### 4.1 Public reads

Only GET without Authorization may directly enter anonymous reads. Supplied tokens must validate token/current identity first; invalid, expired, disabled, or inconsistent identities return 401/403, never anonymous fallback. Service has no public-read fallback. Other eligible authenticated callers use the same full objects, pagination, and headers as anonymous callers, without owner/member filtering for public reads. Snapshot/BuildInfo/BuildGraph/RpmRepo collections, objects, and object status register GET only.

| Resource | Public read routes |
| --- | --- |
| Project | `/apis/ebs/v1/projects[/{name}]`; status via ordinary GET with includeFields=status |
| Snapshot | `/apis/ebs/v1/projects/{project}/snapshots[/{name}]`, named object `/status` |
| Build | `/apis/ebs/v1/projects/{project}/builds[/{name}]`, named object `/status` |
| BuildInfo | `/apis/ebs/v1/projects/{project}/buildinfos[/{name}]`, named object `/status` |
| BuildResult | `/apis/ebs/v1/projects/{project}/buildresults/{name}` for a [published Build](#build-result), named GET only |
| BuildGraph | `/apis/ebs/v1/projects/{project}/buildgraphs[/{name}]`, named object `/status` |
| RpmRepo | `/apis/ebs/v1/projects/{project}/rpmrepos[/{name}]`, named object `/status` |
| Job | `/apis/ebs/v1/projects/{project}/jobs[/{name}]`, named object `/status` |
| OldJob | `/apis/ebs/v1/projects/{project}/oldjobs[/{name}]`; GET only, no status |

`GET /apis/ebs/v1/build-targets` is authenticated-User-only and uses global auth/limits, as does service-endpoints. Without a triggered limit, missing/invalid tokens on non-Watch requests return 401. PrepareQuery rejects Watch before auth with 403. Runner/Service identities are denied. Return only name-sorted `items[].distro` and `items[].arches`, not images, Config metadata, or raw configuration. Unavailable configuration returns 503. Config must contain no credentials. Runner service projection in 4.11 does not broaden Config access.

Anonymous access excludes Runner/subresources, User, MachineAccount, and non-allowlisted resources/status. Public status is named-object GET returning the complete object, never collection status or writes. Any watch value other than false marks Watch, including empty, 1, or repeated parameters. Matched unsupported routes return 403; supported list Watch requires auth and returns 401 for anonymous callers. ES resources do not gain Watch through simulated polling.

Forward complete objects/Lists without decoding, filtering, or rewriting fields. Public metadata/spec/status, including future fields, are readable by anonymous/eligible authenticated callers; passwords, tokens, keys, and confidential data belong in private resources/controlled storage.

Management APIs register no HEAD. Public/authenticated responses use the same proxy without special public-response markers/header allowlists. Preserve Retry-After, Warning, Audit-ID, and compression headers; standard proxy handles hop-by-hop headers. Strip caller credentials/untrusted proxy headers and never inject end-user identity upstream.

Anonymous requests share configured limits but use anonymous/clientIP buckets. Supported collections enforce list caps, not unbounded reads. Gateway uses its own internal identity upstream and forwards original objects. Anonymous audit uses fixed identity anonymous and records resource, verb, client address, response count, and requestID.

#### Named BuildResult reads <a id="build-result"></a>

Anonymous callers and users may read [cumulative results](data-models.md#build-result) by Build name. Supplied credentials must validate. Runner and Service identities are denied. Gateway exposes no collection, Watch, `/status` or write operations.

Gateway first reads `metadata`, `status.phase` and `status.stage` of the same-name Build in the Project. It requires `Success/publish` and no deletion timestamp. It reads BuildResult metadata separately to check the Project, name and controller owner reference, including the Build UID. Caller-supplied `includeFields` and `excludeFields` apply only to the proxied response. Results are immutable and Build names cannot be reused.

After receiving a successful upstream response, Gateway checks the Build UID, publication status and deletion timestamp again before forwarding headers or data. Unpublished or deleting Builds, missing results and a missing or replaced Build at recheck return 404. An ownership mismatch logs an error and returns 502. Upstream failures remain errors. A valid empty result map `{}` returns 200.

### 4.2 Audit

Structured audit should include method, path, query, status, latency_ms, client_ip, authenticated user, token_type (user/runner/service), jti, and user_agent. User permissions are expressed separately by scope; never log complete tokens.

### 4.3 Auth

```text
Authorization: Bearer <token>
```

Bearer supports JWT and [PAT](#personal-access-credentials); PAT is not parsed as JWT, changes neither password/OAuth selection nor identity categories. Machine exchange is independent of that selection.

Password login sends credentials to IAM, then reads User to confirm existence/enabled state. Runner exchange authenticates MachineAccount and separately validates the requested Runner name. Gateway signs short-lived tokens with one HMAC key. IAM never issues, parses, or refreshes JWTs. Subsequent JWT requests choose identity resolution by token type.

```json
{
  "sub": "alice",
  "type": "user",
  "scopes": ["ebs:user"],
  "iss": "ebs-gateway",
  "aud": "ebs-api",
  "iat": 1790000000,
  "nbf": 1790000000,
  "exp": 1790003600,
  "jti": "01JEXAMPLETOKENID"
}
```

A Runner JWT instead uses sub=runner object name, type=runner, scopes=[]; Service uses sub=MachineAccount name, type=service, scopes=[]. Both retain issuer, audience, timestamps, and unique jti.

| Claim | Contract |
| --- | --- |
| sub | Nonempty stable User, Runner, or MachineAccount name |
| type | user, runner, or service |
| scopes | Array: exactly one legal user role for user, empty for runner/service |
| iss | Fixed ebs-gateway, not externally configurable |
| aud | Fixed string ebs-api, not a multi-audience array or configurable value |
| iat, nbf, exp | Integer NumericDate values; issue, not-before, expiry times |
| jti | Nonempty unique token ID for audit/future revocation extension, never permissions |

Header must be `{"alg":"HS256","typ":"JWT"}`. Only HS256 is accepted, with constant-time signature comparison. Invalid headers, algorithms, or signatures return 401. jwt-secret-file contains one base64 HMAC key of at least 32 decoded bytes; missing/invalid/short keys fail startup.

All claims are mandatory and type-checked. User lifetime and maximum accepted token lifetime are fixed at 24 hours; clock skew is fixed at 30 seconds. iat/nbf cannot exceed now+skew. Exp must exceed now-skew, iat, and nbf; exp-iat cannot exceed the maximum. Failures return 401.

| Identity | Type/scopes | Issuance | Resolution |
| --- | --- | --- | --- |
| User | user / ebs:user only | Password/OAuth | Current User |
| Ops | user / ebs:ops only | Password/OAuth for matching User role | Current User |
| Admin | user / ebs:admin only | Password/OAuth for matching User role | Current User |
| Runner | runner / [] | MachineAccount exchange only | No UserResolve |
| Service | service / [] | Service account exchange | Live MachineAccount |

Callers cannot choose type, scope, subject, or lifetime; the Runner request supplies only its validated Runner name. Unknown/duplicate/combined scopes or type mismatches return 401. Every issuance uses the same key/fixed issuer and unpredictable, non-repeated jti. User/Ops/Admin last 24 hours; machine tokens follow tokenTTLSeconds, at most 24 hours.

Tokens lacking type or using old machine scopes are incompatible: users must log in and Runners exchange again. User tokens carry no extra ownership data. Principal.Subject holds JWT sub or IAM-verified PAT username; Runner ownership, name, and concurrency checks use Subject without a separate Runner-name field.

Missing token, invalid header/signature/algorithm, issuer/audience/time errors, invalid scopes, or missing/empty/wrong-type sub all return 401.

<a id="machine-token"></a>

#### 4.3.1 MachineAccount exchange and fixed operation authorization

The unified exchange is `/auth/machine-token`; no old-path alias remains. Runner uses HTTP Basic client ID/secret and JSON Runner name:

```http
POST /auth/machine-token
Authorization: Basic base64(<client-id>:<client-secret>)
Content-Type: application/json
```

```json
{"runner":"runner-001"}
```

Limit body size and reject unknown fields. Call `/internal/iam/v1/machineaccounts/authenticate` with name=client-id and clientSecret. Only authenticated spec.type determines identity:

| Account | Body | Token |
| --- | --- | --- |
| runner | `{"runner":"runner-001"}` | type=runner, sub=requested Runner name |
| service | `{}` | type=service, sub=MachineAccount name |

Both use empty scopes. Runner name must satisfy DNS1123 unchanged; Service forbids runner. Requests cannot supply type, subject, TTL, or grants. Missing/unknown authenticated type returns 503. Service does not map to a same-name User. Runner can access only itself and assigned Jobs. Runner MachineAccount name is audit actor; Service actor and sub are both its account name.

```json
{"accessToken":"<jwt>","tokenType":"Bearer","expiresIn":3600}
```

Return Cache-Control: no-store. Missing account, wrong credentials, and locked account uniformly return 401 without revealing state. Bad input/name returns 400; dedicated machine-exchange limiting returns 429 with Retry-After (exact keying is in 4.6); unavailable IAM returns 503. Never log client secrets, Basic headers, full JWTs, or credential-validation details. Audit client ID, target Runner, result, client address, and successful token jti.

No refresh tokens: exchange credentials again before expiry. Deletion prevents new issuance; existing Runner JWTs expire naturally within 24 hours. Service rechecks account each request, so deletion blocks subsequent authentication, without rolling back accepted operations.

Admin atomically registers accounts/initial credentials through `POST /auth/machineaccounts`:

```json
{"name":"runner-site-a","clientSecret":"base64url-encoded-random-secret","type":"runner","tokenTTLSeconds":3600}
```

Name is required, unchanged DNS1123, at most 63 characters. Secret is unpadded Base64URL, at least 32 decoded bytes and at most 256 encoded bytes. TTL defaults to 3600 and permits 300–86400. Do not trim/case-fold/normalize name or secret. Registration also accepts projects/permissions; only Service allows nonempty grants. Gateway validates request format, apiserver fully validates grants before hashing/persistence. Unknown/invalid fields return 400.

After admin admission, call `POST /internal/iam/v1/machineaccounts/register`. Return 201 `{"name":"runner-site-a"}` without secret, 409 for duplicate name, 400 for invalid input. Management distributes a protected Runner credential file using name as clientID and original secret as clientSecret.

##### Service project scope and operation permissions

MachineAccount spec projects/permissions follow the [account contract](ebs-apiserver.md#machine-accounts). Projects are exact names or sole `["*"]`, covering current/future projects. No partial matching or mixing wildcard/names. Each permission applies to every granted project; wildcard never skips operation/field checks. Absent/empty lists permit no resource operations but still exchange and auth/check. Grants come from the account, not caller claims, JWT scopes, or same-name User.

| Permission | Method/path | Capability |
| --- | --- | --- |
| projects:update | PUT/PATCH `/apis/ebs/v1/projects/{project}` | Update existing main resource, not only packageRepos |
| builds:create | POST `/apis/ebs/v1/projects/{project}/builds` | Create Build |
| builds:abort | POST `/apis/ebs/v1/projects/{project}/builds/{name}/abort` | Abort named Build |

Grants are independent. No separate build-type/publication/priority restrictions are added: accepted inputs still pass apiserver defaults/validation. Abort may target any Build in scope, regardless of creator; isolate projects/accounts for narrower grants.

Service needs no owner/member relation and inherits no User/Runner/anonymous reads. Project writes use complete candidates and Merge/JSON Patch; membership, UID, version, and metadata protection remain. Service cannot change gating purpose; changed member labels still validate users. Build creation forwards unchanged after authorization, without prereading/rewriting its body; apiserver checks namespace/input/defaults/concurrency. Keep limits and upstream errors.

Build abort uses existing abort semantics, never main/status PUT/PATCH or direct Job abort. Apiserver handles absence, conflicts, and terminal state. Response is not proof that derived Jobs stopped or cleanup finished.

Request sequence:

1. Validate JWT; before public-read fallback GET MachineAccount by sub once, require matching name and service type, without UID comparison or caching.
2. Validate grant structure and retain projects/permissions in server context for authorization without a second GET. Missing lists are empty; wrong types/names/unknown permissions are invalid upstream responses, not partial grants.
3. Derive project from the matched route (Project object name or Build project parameter), never body/query.
4. Require project match and operation permission, then candidate-field checks or abort forwarding; only afterward write upstream.

Missing account/name/type mismatch returns 401; upstream failure/malformed response 503; unauthorized scope, permission, or registered-but-disallowed operation 403. Unregistered methods/paths return 404 after authentication. Tokens snapshot identity, not grants. To read public resources, omit Authorization; Service resource reads, including Script, are denied rather than anonymous fallback.

Other resource operations default-deny: Project create/delete, Build delete/ordinary update, all status writes, Runner/Job/Config/Script/IAM management. projects:update grants no other resource update.

Admin creates grants at registration; frontend supports Service grant editing. Admin PUT/PATCH MachineAccount can change tokenTTLSeconds for Runner/Service and projects/permissions for Service, not type, metadata, or credentials. Other identities cannot. Forward original method/body/Content-Type/query without preread or PATCH-to-PUT conversion. Apiserver checks immutability, TTL, grants, and version conflicts; pass errors without automatic overwrite. PUT/Merge Patch should carry current UID/resourceVersion; JSON Patch uses test guards. TTL changes affect future tokens only; grants affect subsequent requests without reissuing tokens. Accepted operations are not revoked.

Identity remains name-based: an unexpired old token may work after same-name recreation under the new account's grants. Secret changes do not revoke issued tokens; use a new account name to isolate them. Roll out apiserver mappings/fields, explicitly granted accounts, then Gateway scope checks. Old accounts without grants no longer get all-project access.

Audit account, project, required permission, allow/deny, final HTTP status, path/method/requestID; never credentials or bodies. Validate independent/combined grants, cross-project denial, empty grants, field protection, no Job/status abort bypass, anonymous-vs-Service reads, deletion/recreation, IAM faults, and consistent replica grant reads.

#### 4.3.2 Public token check

```http
POST /auth/check
Authorization: Bearer <token>
```

No client mTLS or separate service credential is required. Validate JWT signature, issuer, audience, time, scopes; return identity, scopes, and expiry. Callers enforce their own required type/permissions. Invalid token returns 401, nonempty body 400, identity/IP limit 429. This authenticates/admit identities and limits requests, not resource authorization; valid User/Runner/Service may call even with empty Service grants.

- User: live User must match name, enabled state, and role; absent/disabled/role mismatch returns 403.
- Runner: query no User, Runner, or Job.
- Service: live account verification; absent/name/type mismatch returns 401.

Unavailable User/MachineAccount reads return 503. identity.type is user/runner/service; Service name is its MachineAccount. User role is identity.scopes; machine scopes are empty, with no grants or credentials returned. PAT uses the same shape with current User identity/role and PAT expiry, without JWT signature/snapshot checks.

<a id="personal-access-credentials"></a>

#### 4.3.3 Personal access credentials

PATs serve personal clients such as ebsctl directly, without JWT exchange or refresh token. [Apiserver](ebs-apiserver.md#personal-access-credentials) defines format, five-active limit, default 365-day and optional 1–730-day lifetimes, private storage, and concurrency. Gateway, frontend account settings, and ebsctl are integrated.

**Authentication and authorization**

1. Authenticate recognizes ebs_pat_; unknown versions/malformed PATs reject without JWT/anonymous fallback. Other Bearer values keep JWT logic and formats.
2. Internal mTLS calls users/authenticate with method=credential and the complete PAT, not caller-supplied user/role. Success must match username/credential ID, nonempty User UID, one legal role, and future expiry; missing/inconsistent data returns 503.
3. Construct user Principal with verified username/current role/expiry plus AuthenticationMethod=credential and CredentialID. JWT uses AuthenticationMethod=jwt. PAT already verified User in the same IAM call; no extra GET.
4. Continue route admission, Project ownership, field permissions, and limits using current role. Role/membership changes affect subsequent requests. Admin PAT inherits Admin privileges; creation UI must explain that risk.
5. Cache neither success nor failure. Revocation/expiry denies new authentication, not rollback of in-flight operations or forced termination of established Watch. Reconnection reauthenticates; immediate Watch termination is outside this scope.

UserJWTOnly routes reject incompatible non-User admission at registration and enforce method restrictions before object lookup/business handling. Credential creation, password changes, and User PUT/PATCH require it. PAT needs no password and works with OAuth-only users; it is not Runner/Service and uses no machine grants. PAT cannot create credentials, change passwords, or use any User PUT/PATCH, with no field-level exception; return 403. Other business permissions remain. PAT cannot exchange for browser JWT; browser sessions use login JWT.

Invalid/expired/revoked PAT or unavailable owning User returns 401 InvalidCredential; unauthorized operation 403; IAM failure/malformed response 503 CredentialServiceUnavailable, never anonymous fallback. Existing identity keys are reused, not per-credential buckets; five PATs cannot multiply a user's allowance. Failed authentication retains the existing chain behavior, without a new failure bucket.

**Self-service management**

| Method/path | Admission | Success |
| --- | --- | --- |
| POST /auth/credentials | Local/OAuth User login JWT only | 201 id/name/createdAt/expiresAt/token |
| GET /auth/credentials | User JWT/PAT, own list only | 200 items, no token/hash |
| DELETE /auth/credentials/{id} | User JWT/PAT, own credential only | 204, idempotent including self-revocation |

Create body: `{"name":"development-machine","expiresInDays":365}`; omission uses default. Reject usernames, roles, permissions, secrets, timestamps. Subject alone selects target; Ops/Admin cannot manage others here. List/delete forbid bodies; all reject Watch; no PUT/PATCH. Create uses authentication handlers' 64 KiB body cap/strict fields; apiserver owns final validation/quota. GET/DELETE still verify current User; another user's ID cannot affect that user.

Business errors use code/error per apiserver PAT mapping. Global authentication/admission errors retain middleware formats without revealing internal component failures. All responses use no-store. Do not automatically retry lost/timed-out creation: list again, revoke records whose plaintext was lost, then explicitly create. DELETE can retry the same ID.

**Security and acceptance**

PATs travel only via HTTPS Authorization and protected internal authentication bodies, never URL, Cookie, or Basic PAT. Gateway has no ES connection; resource forwarding strips PAT/Authorization. Audit verified username, credential ID, requestID, and outcome, not PAT/hash/authentication or response bodies. Unauthenticated locator data is not verified identity. OpenAPI Bearer documents JWT/PAT, restrictions, TTL/quota, one-time plaintext, and errors without extending Runner/Service paths.

Validate JWT/PAT dispatch, current roles, OAuth-only users, cross-user isolation, self-revocation, inability to derive credentials/change passwords, fail-closed storage, redaction, limits, and revoke/reconnect behavior versus existing Watch.

<a id="oauth-login"></a>

#### 4.3.4 Community OAuth/OIDC login

##### 4.3.4.1 Scope

Support one provider with Authorization Code + PKCE S256 and registration completion on first login. Existing JWT, password, and business authorization rules apply; identity consistency follows the [API Server OAuth contract](ebs-apiserver.md#oauth-iam-extension).

Account linking, automatic merging, external role synchronization, unlinking, unified logout, long-term third-party Token custody, and CLI Device Flow are outside this version. Basic community registration and login have been verified; security and failure scenarios still require the acceptance checks in 4.3.4.9.

##### 4.3.4.2 Responsibilities and flow

```text
Frontend -> Gateway login: start login
Gateway -> browser: encrypted login Cookie and 302 authorization redirect
Provider -> frontend /auth/callback: browser returns with code/state
Frontend -> Gateway callback: same-origin POST code/state with Cookie
Gateway -> provider: verify context, exchange code, validate identity
Gateway -> API Server IAM: users/authenticate (method=oauth)
  Linked: check current User and return JWT
  Unlinked: encrypted registration Cookie and registrationRequired
Frontend -> /auth/register: complete local username and profile
Frontend -> Gateway register: submit profile with registration Cookie
Gateway -> API Server IAM: users/register, then authenticate and check User
Gateway -> frontend: return JWT directly
```

The registered redirectURI is the frontend page, not Gateway's POST callback API. Gateway performs code exchange and authentication; browser-supplied issuer/subject is never an identity source.

##### 4.3.4.3 Public APIs

These routes are registered independently of anonymous business reads and Runner permissions.

| Method and path | Input and behavior |
| --- | --- |
| `GET /auth/providers` | Local authentication availability, provider ID, and loginURL; no secrets |
| `GET /auth/oauth/{provider}/login` | Optional local returnTo, default `/`; set login Cookie and redirect with 302 |
| `POST /auth/oauth/{provider}/callback` | JSON code/state or error/state; validate Cookie and Origin; return JWT or registration-required result |
| `POST /auth/oauth/register` | JSON registrationID, action, username; optional displayName/email for create; return JWT after account confirmation |

Example providers response:

```json
{
  "passwordLoginEnabled": false,
  "registrationEnabled": false,
  "providers": [
    {"id": "community", "loginURL": "/auth/oauth/community/login"}
  ]
}
```

With OAuth disabled, providers is empty, OAuth routes return 404, and local password login and registration are available. Enabling OAuth makes both local `/auth/login` and `/auth/register` return 403. Both availability fields become false; these are response information, not independent settings. Unlinked first-time OAuth identities enter registration completion.

###### 4.3.4.3.1 Request and response details

- Callback requires one nonempty state and exactly one of code or error. Preserve and submit provider-returned iss when present; Gateway validates it exactly against the provider contract, never using it to select endpoints. Reject duplicate parameters, duplicate/unknown JSON fields, and wrong types. Clients cannot supply redirectURI, identity, or Token.
- An unlinked identity receives `{"registrationRequired":true,"registrationID":"<random-ID>","expiresAt":"<RFC3339>","profile":{"username":"","displayName":"","email":""}}` plus a registration Cookie, without JWT. The frontend saves registrationID, expiresAt, and profile in sessionStorage for navigation and refresh recovery. registrationID matches the Cookie; it is not an independent credential.
- Register requires explicit action `create` or `confirm`. create submits user-selected profile data. confirm only authenticates/queries, never calls IAM register, and rejects displayName/email. See 4.3.4.6.3 for unknown outcomes.
- JSON requests require `application/json`, with a 16 KiB body limit. Errors use `{"code":"<stable-code>","error":"<safe-message>"}`; failure responses contain neither token nor registrationRequired.
- Common errors: 400 InvalidRequest, 401 OAuthAuthenticationFailed, 403 BrowserBindingInvalid, 404 ProviderUnavailable, 409 OAuthConfigChanged, 410 ContextExpired, 429 RateLimited, and 503 OAuthUnavailable. Cancellation validates context before returning 400 OAuthCancelled, without reflecting raw provider errors. IAM errors are described in 4.3.4.6.2.

###### 4.3.4.3.2 Token delivery

Successful callback and register responses have the same shape:

```json
{
  "token": "<EulerMaker JWT>",
  "tokenType": "Bearer",
  "expiresIn": 86400,
  "returnTo": "/operations"
}
```

Before signing, obtain username/UID through IAM authenticate, read the User with that same UID, and check enabled and exactly one valid scope. If register returned a UID, it must match authentication. Do not read private externalIdentity through public User APIs.

returnTo comes only from encrypted context. The frontend writes the Token to sessionStorage only after success and reuses auth/check, profile loading, and route restoration. Failure leaves the previous login Token intact. JWT appears only in successful same-origin POST JSON, never in URLs or a retrieval cache. Losing the response does not roll back a created User; see 4.3.4.6.3.

Authentication responses use `Cache-Control: no-store`. The callback page uses `Referrer-Policy: no-referrer` and loads no third-party scripts. code/state appear briefly in the provider callback URL; read them into memory and immediately remove them with replaceState. Do not persist them or send them to error monitoring.

##### 4.3.4.4 Identity verification and security boundaries

<a id="cookie-context"></a>

###### 4.3.4.4.1 Cookie context across replicas

Each login independently generates state, PKCE verifier, and OIDC nonce with at least 32 bytes of secure randomness each. state has format `<providerID>.<random>`; provider ID only helps the frontend select a fixed callback route. Gateway selects trusted configuration. The login Cookie stores the state digest, provider, configFingerprint, verifier, nonce digest, returnTo, issuedAt, and expiresAt.

Cookies `__Host-ebs-oauth-login` and `__Host-ebs-oauth-register` have Secure, HttpOnly, SameSite=Lax, and Path=/, without Domain. Their respective purposes are login and register; they are neither interchangeable nor business credentials.

Only one flow is retained per browser. A new login overwrites the login Cookie and clears the registration Cookie; concurrent tabs can invalidate older flows. Both Cookies expire at the fixed deadline 10 minutes after login starts. Registration, callbacks, form filling, confirmation, and retries never extend it.

Callback/register are same-origin JSON POST requests requiring an Origin exactly matching publicBaseURL's origin. The frontend explicitly uses `credentials: same-origin`, unlike business API `credentials: omit`. No cross-origin Cookie API is exposed. Missing/undecryptable Cookie, wrong purpose/provider/configFingerprint/deadline, or mismatching state/registrationID is rejected before upstream calls. Compare state/registrationID digests in constant time.

Once binding validation passes, callback clears the login Cookie on success or failure. Successful registration/login clears the registration Cookie. Requests that fail binding must not clear another flow. Cookie deletion is browser cleanup, not revocation of copied credentials or in-flight requests.

Short-lived context exists only in encrypted Cookies. AES-256-GCM envelopes contain keyID, random nonce, and ciphertext, with a fresh nonce per encryption. AAD binds protocol version, Cookie name, purpose, and publicBaseURL. Keys are separate from JWT and client secrets. Replicas share the keyring and provider configuration; there is no instance session map, sticky session requirement, or shared context store.

Each complete Set-Cookie field must fit within 3800 bytes, checked after actual serialization, encryption, and Base64 encoding. Omit optional profile first; never truncate issuer/subject. If required fields still exceed the limit, return 400 OAuthContextTooLarge without fallback storage. IAM field maxima do not guarantee every combination fits in a Cookie. Provider integration must check real identity lengths, and proxies must accommodate both Cookies plus existing headers.

Replicas synchronize UTC clocks. Check expiresAt at each entry point, after slow calls, and before JWT signing. A Cookie retained by the browser cannot extend validity; no server cleanup task is needed.

###### 4.3.4.4.2 Authorization codes and OIDC

Authorization requests fix response_type=code, PKCE S256, the exactly registered redirect_uri, and minimal scopes (including openid for OIDC). This version supports only query callbacks through top-level GET navigation, not form_post. After validating Cookie/state, Gateway exchanges code using the original verifier and configured client authentication method, without automatic retry.

OIDC checks signature, algorithm allowlist, exact issuer, audience, azp where required, time bounds, and nonce. The 60-second clock tolerance applies only to identity Tokens, not Cookies. JWKS comes from trusted configuration or validated discovery. Unknown-kid refreshes must be coalesced and rate limited; never fetch a Token-provided URL. UserInfo sub must match the ID Token. See [OIDC Core](https://openid.net/specs/openid-connect-core-1_0.html).

Plain OAuth uses the `userinfo-sub` adapter: call a fixed user endpoint with Bearer access token, requiring immutable, non-reused JSON sub. Optional fields are name, email, and boolean email_verified; only verified email may prefill registration. Operations must verify this provider contract; a community service returning only username is not automatically compatible. Do not enable a provider lacking stable identity, code/client binding, or PKCE, and never fall back to username/email matching. The authorization server must reject repeated code exchanges; Gateway stores no shared consumption record. OIDC discovery must declare S256 support; fixed-endpoint PKCE capability requires provider integration verification.

Unknown exchange results, identity validation failures, and process exit require a new login, not callback replay. Third-party Tokens exist only during the request, never in Cookies, logs, IAM, or persistent storage.

Callbacks require an exact HTTPS path. returnTo accepts only known relative local business routes, rejecting scheme, host, double slash, backslash, control characters, and encoded bypasses. Never construct addresses from untrusted Host/X-Forwarded-* headers. These bindings prevent callback injection and login CSRF. See [OAuth security best practices](https://www.rfc-editor.org/rfc/rfc9700.html).

##### 4.3.4.5 External identities and local accounts

Identity is the exact issuer/subject pair. OIDC uses sub; plain OAuth uses the fixed provider namespace and stable user ID. Provider ID does not replace issuer, and username/email never automatically matches an account. See [external identity constraints](ebs-apiserver.md#external-identity-validation-and-key).

[API Server IAM](ebs-apiserver.md#oauth-iam-extension) owns private User identity storage, uniqueness across replicas, and reservation recovery. Gateway submits verified identities without accessing ES or releasing reservations. Cookie expiry, cancellation, or an unconfirmed query cannot cancel an account-creation request already issued.

###### 4.3.4.5.1 First-login registration completion

Only explicit IAM registrationRequired creates registration credentials and displays the form. The encrypted registration Cookie contains purpose, provider, configFingerprint, random registrationID, verified issuer/subject, original returnTo, fixed deadline, and limited profile data. It contains no code, verifier, third-party Token, or business scopes.

The user supplies required username and optional displayName/email under IAM rules. Prefill username from the community response's top-level `username`; absent/empty values leave it blank. Users may edit it; do not fold case or truncate. Invalid or occupied names must be corrected, not linked to existing accounts. Prefill a usable display name and verified email. Edited email is unverified contact information, not identity. The form neither requires a password nor offers role selection.

Before submission, create neither account nor reservation. Gateway checks Cookie, registrationID, Origin, and deadline, then constructs method=oauth using only the Cookie identity. After IAM success, authenticate again, read User, and issue JWT.

Cancellation/expiry does not undo issued creation. A created account survives response loss and is reused on later login; retries/later logins do not overwrite profile data. Do not invent email. Passwordless accounts cannot log in with an empty password; password addition/recovery is outside this version.

###### 4.3.4.5.2 Roles and administrator boundaries

User determines enabled and the single scope; external roles do not grant administration. OAuth registration always creates an ordinary user, even for username admin, without entering password-registration administrator bootstrap. Existing password administrators are not automatically linked.

JWT has local username as sub, type=user, current scope, and the existing 24-hour validity. OAuth neither reads nor clears password failure/lockout counters, but disabled accounts or invalid roles still fail. Project ownership and machine authentication are unchanged.

<a id="oauth-recovery"></a>

##### 4.3.4.6 IAM calls and failure recovery

###### 4.3.4.6.1 Replay and failure boundaries

The design does not provide global single-use consumption, exclusive registration, or immediate revocation of individual credentials:

- The authorization server enforces one code exchange, and PKCE binds it to login. Concurrent callbacks may both call the token endpoint; a duplicate-exchange error is not success.
- Registration Cookies can be reused until expiry; clearing does not revoke copies. They grant only registration-related operations, still requiring Origin, registrationID, and IAM checks.
- Concurrent create calls can reach IAM repeatedly, even with different usernames; IAM uniqueness/reservations decide the result. Disabled buttons and draft locking are not consistency controls.
- Repeated confirm may issue JWT again once IAM confirms the same account. Re-read UID, enabled, and scopes each time; issuance is not exactly once.
- After unknown results, the normal frontend only confirms by reading. Gateway stores no history of whether registration was issued. Lost drafts cannot recover that fact and must not trigger automatic creation replay.

Cross-replica exclusivity, strictly single-use registration credentials, or immediate per-login revocation would require shared consumption records; encrypted Cookies alone do not supply these guarantees.

###### 4.3.4.6.2 Internal IAM endpoints

| Method and path | Purpose |
| --- | --- |
| `POST /internal/iam/v1/users/authenticate` | method=oauth with verified externalIdentity; read-only account verification |
| `POST /internal/iam/v1/users/register` | method=oauth with profile and Cookie identity; create an ordinary passwordless User |

OAuth branches accept only the mTLS-verified Gateway identity. Generic proxying does not expose internal IAM; password endpoints do not forward browser method/externalIdentity. IAM receives no Cookie, code, registrationID, or Gateway key. Public account state uses the existing User API.

| IAM result | Gateway behavior |
| --- | --- |
| authenticated=true, username/UID | Read same-UID User, validate, then allow login |
| registrationRequired=true | Callback may create registration context; confirm remains unconfirmed without writing |
| InvalidRequest / UsernameAlreadyExists | Definite input error/name conflict; allow correction without claiming an existing account |
| RegistrationInProgress | Keep original input; read-only confirmation or restart login |
| IdentityAlreadyLinked | Inform that an account exists; restart login without moving identity |
| IAMUnavailable | Controlled temporary failure; no automatic registration replay |
| IdentityStateInvalid | Controlled error and alert; never treat as unregistered |
| AuthenticationFailed / AccountUnavailable | Reject JWT; do not create a replacement account |

Recognize only known IAM Handler code/error contracts. Transport failures, non-JSON, unknown formats, and middleware Status responses do not mean unregistered or permit renaming. Known business errors retain contract status codes; unrecognized errors become 503 OAuthUnavailable without internal URLs, certificates, or raw ES details.

###### 4.3.4.6.3 Unknown registration results and frontend recovery

Before the first create request, save registrationID, fixed username, profile, and a submitted marker in sessionStorage, then disable duplicate submission. Do not send if saving fails. Never mix drafts for different registrationIDs.

create fully validates Cookie/input before IAM register. After 200/201, authenticate, compare username/UID, read User, and return JWT. Definite InvalidRequest/UsernameAlreadyExists may unlock correction; other unknown write outcomes keep the original input.

confirm calls authenticate only, never register. username must equal the fixed submitted value. Read User by the authenticated UID and verify before signing. A different returned username requires new login. registrationRequired or RegistrationInProgress yields 409 RegistrationInProgress; it does not prove the old write stopped, unlock input, or trigger create.

Each confirm calls authenticate at most once. The frontend automatically confirms every 3 seconds, at most 3 times, then offers manual confirmation or new login without extending expiry. Lost sessionStorage drafts require new OAuth login, not guessing old requests or releasing pending reservations.

The registration page restores callback data/draft from sessionStorage. There is no server form-recovery endpoint or shared editable/confirming state. Frontend storage serves interaction only; Gateway verifies identity/deadline from encrypted Cookie. Malicious callers can still replay create; IAM guarantees uniqueness.

A lost registration JWT response can be recovered with confirm only when a valid Cookie and matching submitted draft remain; otherwise log in again. Lost code-processing responses always require new login, not code replay. Recovery neither rolls back nor overwrites the created User.

##### 4.3.4.7 Frontend interaction

- Load providers on the login page. Local mode shows password forms; community mode shows community login, navigates to Gateway login, and hides local registration/password change. Failed provider lookup does not fall back to local authentication.
- Process callback as in 4.3.4.3: clear URL parameters, POST to the fixed same-origin API, validate and save successful JWT, and save/restore/confirm registration data under 4.3.4.6.3.
- Clear local registration context on success, cancellation, or expiry. OAuth failure preserves the existing Token. OAuth calls carry Cookies; business calls use Bearer.
- Starting community login while logged in switches accounts, not links them. Logout clears local Token only; it does not guarantee community SSO logout. Provider logout does not immediately revoke local JWT; UserResolve handles disabling.

<a id="oauth-configuration"></a>

##### 4.3.4.8 Configuration and deployment

Load configuration with `--oauth-config-file`; entry-point switching follows 4.3.4.3. Startup rejects unknown fields, empty files, missing required values, invalid keys, and unsupported adapters. Changes require restart. Providers initialize on demand during login/callback, without background warmup or periodic retry. First login may wait for discovery. After initialization failure, a subsequent request retries after a 30-second interval. Successful initialization reuses endpoints/verifiers without periodic discovery refresh; JWT verification still retrieves and rate-limits JWKS refresh as needed. Provider outages neither break business proxying nor enable password fallback.

Illustrative configuration, not usable community endpoints:

```yaml
publicBaseURL: https://ebs.example.com
contextKeys:
  activeKeyID: key-1
  keys:
    key-1: <Base64 of an independently generated random 32-byte key>
provider:
  id: community
  protocol: oidc
  issuer: https://id.example.com
  clientID: eulermaker
  clientSecret: <provider application secret>
  tokenEndpointAuthMethod: client_secret_basic
  scopes: [openid, profile, email]
  allowedEndpointOrigins: [https://id.example.com]
  signingAlgorithms: [RS256]
```

| Setting | Constraint |
| --- | --- |
| provider.id | One provider; DNS1123 label |
| publicBaseURL | HTTPS origin without path/query/fragment; redirectURI is `${publicBaseURL}/auth/callback` |
| protocol / issuer | Explicit oidc or oauth2; no downgrade; exact issuer |
| discovery / fixed endpoints | OIDC issuer discovery or complete authorizationURL/tokenURL/jwksURL plus optional userInfoURL; do not mix |
| oauth2 adapter | Fixed authorization/Token/user endpoints with userinfo-sub; no arbitrary JSON expression as authentication |
| tokenEndpointAuthMethod | client_secret_basic or client_secret_post, matching provider registration |
| provider.clientSecret | Secret embedded directly in configuration stored in a Secret, without another file reference |
| contextKeys | Shared embedded Cookie keyring; separate from JWT; no ES credentials |
| Context lifetime | Internal 10-minute constant from login; no renewal |

Endpoints are absolute HTTPS URLs without userinfo/fragment and with origins in allowedEndpointOrigins. Backend clients do not follow redirects. Each upstream call has a 10-second timeout and 1 MiB response limit. Callback/register have a 30-second total bound, also bounded by context expiry. Code exchange and IAM register disable transparent retries. Invalid returnTo returns 400 under 4.3.4.4.2.

contextKeys contains activeKeyID and a keys map, each value an independent Base64-encoded 32-byte key (generate with `openssl rand -base64 32`). First load old/new keys on all replicas, then switch activeKeyID, then remove the old key after all old Cookies expire. Restart replicas after each configuration change. Unknown keyID/decryption failure requires new login; emergency removal invalidates affected in-flight flows.

Store the whole sensitive OAuth YAML in a Secret. All replicas share OAuth configuration and Cookie keyring plus a separate JWT key. Gateway mounts files read-only without Kubernetes API access. Restart to reload; parsing errors/logs must not expose keys. See [Kubernetes OAuth deployment](../../../deploy/kubernetes/README.md#71-启用社区-oauth-登录).

Gateway deterministically serializes publicBaseURL and the complete provider configuration, hashes with SHA-256, and stores configFingerprint in encrypted Cookies. Exclude the Cookie keyring to permit independent rotation. Replicas use identical authentication configuration. Fingerprint mismatch returns OAuthConfigChanged; no old configuration pool is retained, so some login failures during rollout are accepted. Never return/log fingerprints. The frontend uses one community-login label, without configurable provider display names.

Before enabling, confirm administrator access and recovery procedures; existing password administrators do not automatically link. Require HTTPS, exact callback registration, Gateway-to-API Server mTLS, and [IAM mappings](ebs-apiserver.md#oauth-mappings-and-initialization). Frontend proxies distinguish callback/registration pages from authentication APIs and must neither cache authentication responses nor log sensitive request data.

##### 4.3.4.9 Errors, audit, and acceptance

Errors/recovery follow 4.3.4.3 and 4.3.4.6. Bounded in-process limits allow login 10 requests/IP/minute, callback/register 30 requests/IP/minute, and verified registration context 10 requests/registrationID/minute. 429 includes Retry-After. These limits are per replica; outer proxies provide broader abuse protection.

Log requestID, provider, result, and necessary username/UID only, never raw code/state, Cookies, verifier, provider Tokens, or secrets. Observe errors, provider/IAM latency, pending registration, configuration and signature failures without high-cardinality user/registrationID labels.

Acceptance must cover:

1. OIDC PKCE/nonce, issuer/audience/azp/signature/time bounds, JWKS rotation, UserInfo sub, and a real OAuth adapter test application.
2. Frontend query removal before POST, fixed redirectURI, Origin, missing/tampered/misused Cookies, state mismatch, open redirects, and error callbacks.
3. Login on replica A, callback on B, registration on C; key rotation, configuration fingerprint changes, expiry, Cookie size, and tab overwrite.
4. No Gateway ES connection/context index; disabling OAuth preserves password authentication, business proxying, and Runner operation.
5. No account before submission; admin name grants no privilege; same name/email does not merge; retries preserve profile.
6. Concurrent/replayed IAM calls still link identity to one account; verify current UID/enabled/scopes before signing.
7. Unknown code exchange is not replayed; unknown registration uses read-only confirm; an unconfirmed result never triggers create or silently accepts another username.
8. Lost success/Cookie-clear responses, process exit, disabling, and same-name recreation do not take over the old identity.
9. Registration refresh, submitted-draft locking, missing drafts, expiry, and new login; frontend locking is not security.
10. IAM OAuth Gateway-only authorization; password endpoints do not forward method/identity; retain IAM concurrency/unknown-write checks.
11. Cookie/Bearer separation, JWT only in success JSON, proxy log redaction, and mutually exclusive OpenAPI success branches.

### 4.4 RegistrationAndPasswordLogin

Local password login/registration are available only while OAuth is disabled. With OAuth enabled, `POST /auth/login` and `POST /auth/register` return 403 without IAM calls; provider outages do not restore them.

`internal/auth` has a fixed 64 KiB JSON body limit for local registration, password login, machine Token exchange, password change, and machine registration. Read at most limit+1 bytes, independent of Content-Length; overflow returns 400 without IAM access. This package constant is independent of business-resource `--max-request-body-bytes`; OAuth has a separate limit.

The public registration endpoint requires no JWT:

```text
POST /auth/register
```

```json
{
  "username": "alice",
  "password": "user supplied password",
  "displayName": "Alice",
  "email": "alice@example.com"
}
```

Accept only `application/json` and reject unknown fields. Apply the authentication body limit described above. Field rules:

- Required username must already be a DNS1123 label of at most 63 characters. No trimming, case folding, or other normalization that maps multiple inputs to one account.
- Required password is 12–128 characters, used exactly as submitted without trimming or Unicode normalization.
- displayName/email are optional; nonempty email must be valid.
- Clients cannot supply metadata, labels, scopes, enabled, or other User fields. New Users have `spec.enabled=true`; API Server assigns `["ebs:admin"]` to password registration of admin and `["ebs:user"]` otherwise. Operations must register admin before opening anonymous registration to avoid name capture.

After format/basic validation, Gateway calls the atomic registration endpoint:

```text
POST /internal/iam/v1/users/register
```

API Server is authoritative for uniqueness and all field validation, atomically creating User and initial password hash in one ES document. Success returns 201 without JWT:

```json
{"username":"alice"}
```

The user then logs in. Invalid input returns 400, existing username 409, global anonymous rate limit 429, and unavailable IAM 503. Never echo passwords. Registration has no dedicated bucket: it uses global anonymous limiting with Retry-After, independently per replica. Cluster-wide quotas require an outer shared limiter.

Login request:

```text
POST /auth/login
```

```json
{"username":"alice","password":"user supplied password"}
```

Gateway uses internal credentials to call:

```text
POST /internal/iam/v1/users/authenticate
```

On success, read User and require enabled plus exactly one allowed User scope, then issue the complete JWT under 4.3 with that scope. Requests cannot choose scope, lifetime, or other privilege claims. Login failure returns 401 without distinguishing unknown user, wrong password, invalid role, or lockout. Never log the body/password or include them in errors.

```json
{
  "token": "<jwt>",
  "tokenType": "Bearer",
  "expiresIn": 86400
}
```

Set `Cache-Control: no-store`; expiresIn is seconds since issuance.

`PUT /auth/users/{name}/password` changes the caller's own password. Path name must exactly match JWT sub. Accept currentPassword/newPassword, authenticate currentPassword first, then call internal password-setting with newPassword mapped to password. Gateway stores no password. Success is 204 without body.

| Condition | HTTP status |
| --- | --- |
| Invalid body, unknown fields, or invalid newPassword | 400 |
| Missing/invalid Token | 401 |
| Incorrect currentPassword | 401 |
| Path name differs from JWT sub | 403 |
| Missing/disabled User | 403 |
| Rate limit exceeded | 429 |
| IAM unavailable | 503 |

Password changes do not revoke existing JWTs, which remain valid until exp.

### 4.5 UserResolve

After complete JWT validation, type=user executes UserResolve. IAM PAT authentication already verifies the current User, so PAT requests do not repeat this query or JWT role comparison. Runner/Service identities are not Users; Service checks MachineAccount live under 4.3.1.

```text
GET /apis/iam.ebs/v1/users/{jwt.sub}
```

Missing or disabled User returns 403; unavailable User API returns 503. Require metadata.name exactly equal to sub, enabled=true, and exactly one scope equal to the JWT's single scope. Role changes reject old-scope Tokens at the next UserResolve.

Use internal User-read credentials, never the user Token being verified, to avoid recursive authentication and privilege escalation. Do not expose those credentials to clients.

### 4.6 RateLimit

Generic limiting runs once after authentication in the global chain, without duplicate route/Guard deductions:

- `LimitIdentity` shares limits/configuration across authenticated and anonymous requests. Keys are `{type}/{sub}/{clientIP}` or `anonymous/{clientIP}` with independent counters. It covers public resources, OpenAPI, providers, login, and registration. Authenticated public reads use identity keys. Failed authentication never reaches or consumes this quota.
- `GET /healthz` has a separate chain, without authentication or limiting; the limiter has no health special case. Other methods/similar paths use the business chain. Unsupported Watch returns 403 before limiting. Allowed Watch consumes quota at connection establishment, not per event; Runner concurrency limits remain separate.

| Setting | Default | Meaning |
| --- | --- | --- |
| `--rate-limit-per-sec` | `100` | Tokens replenished per key/second |
| `--rate-limit-burst` | `200` | Bucket capacity per key |

```text
HTTP 429 Too Many Requests
Retry-After: 1
```

Each `internal/limit.Buckets` limiter retains at most 4096 keys per instance. At capacity, immediately reclaim fully replenished buckets without a 10-minute idle requirement. If still full, evict the least recently accessed bucket (LRU) and create a full bucket for the new key. Existing keys retain their own quota checks; both allowed and limited requests refresh access time. Equal timestamps may be evicted arbitrarily.

Request-triggered routine scans run at most once/minute and remove only fully replenished buckets; capacity-driven reclamation bypasses this interval. LRU can discard outstanding usage, so a returning identity receives full quota. Rotating many keys weakens limiting. This prioritizes admitting new accounts over strict quota retention across eviction.

Limits are per Gateway replica, not cluster-wide. Client IP comes from the direct connection; forwarding headers are not trusted. Nginx/NAT/shared proxies can aggregate anonymous and OAuth IP limits. Do not simply trust external X-Forwarded-For.

Handlers own dedicated login, machine-exchange, and OAuth limits. Password login replenishes 5 requests/minute per username with capacity 5; machine exchange replenishes 10/minute per clientID with capacity 10. These keys exclude IP, so one account shares quota across addresses. Check after body validation and before IAM. Local registration uses only global anonymous limiting. Global/OAuth limits remain applicable, and global anonymous IP quotas may be shared behind proxies. Dedicated limits retain their own Retry-After; passing the generic limit does not imply passing a dedicated one.

### 4.7 Upstream headers

Gateway verifies user/Runner permissions before forwarding. API Server recognizes component identity through mTLS, not identity headers. Strip external Authorization, Proxy-Authorization, and proxy-source headers to avoid forwarding client credentials.

Runner-scoped Job list/watch also checks Token Runner name against the path; API Server forces status.runner filtering from that path without relying on identity headers.

### 4.8 ProjectAuthorize

Gateway authorizes Project operations before proxying. Only valid Runner Tokens can self-register a Runner; ordinary users, Ops/Admin, and Service cannot create one. Global route policy admits the identity, then `prepareRunnerCreate → upstream.Forward` parses the complete JSON object and enforces:

- JWT sub exactly equals metadata.name; no generateName.
- Only metadata.name, labels `ebs.io/runner-type`, `ebs.io/runner-arch`, and `ebs.io/runner-capability.*`, plus spec.instanceID/type/arch and initial spec.taints. Taints can be declared at creation; Ops/Admin manage existing taints, which Runner updates must preserve.
- Empty status; no resourceVersion, UID, timestamps, generation, managedFields, annotations, finalizers, ownerReferences, spec.unschedulable, or other management fields.

API Server owns required UUID v4 instanceID, type values, required arch, label/spec consistency, and taint key/value/effect/uniqueness validation on creation/update. Gateway retains identity/field authorization only. API Server has no arch enum. Existing objects return 409, not automatic update: Runner must GET and compare instanceID, update under 4.9.1 only if equal, and stop registration otherwise.

The following matrix applies to users/Runner. Service follows only 4.3.1. Registered public GET under 4.1 takes precedence after identity validation; unlisted/forbidden combinations are denied. Read means get/list/watch; write means create/update/patch/delete. API Server still rejects unsupported verbs.

| Resource | Owner | Member | Ops | Runner | Admin |
| --- | --- | --- | --- | --- | --- |
| Project | get/list/create/update/patch; purpose labels additionally require Ops/Admin; no delete | get/list | Ordinary owner/member rules; owner can manage type/purpose labels | Denied | get/list/create; same role rules; only owners manage metadata and members; no delete |
| Project Snapshot, BuildInfo, BuildGraph, RpmRepo | GET only | GET only | GET only | Denied | GET only |
| Project BuildResult | Named GET | Named GET | Named GET | Denied | Named GET |
| Project historical Job (oldjobs) | GET only | GET only | GET only | Denied | GET only |
| Project Build | Read/create/delete/abort; no PUT/PATCH | Read/create/abort; no delete/PUT/PATCH | Owner/member rules | Denied | Read; create/abort only as owner/member, delete only as owner; no PUT/PATCH |
| Cluster Config | Denied | Denied | get/list/create/update/patch/delete; no built-in deletion | Denied | Same as Ops |
| Project Job excluding /abort | Main-resource get/list; no create/delete/status writes | Same as owner | Same as owner | Assigned Job get and /status patch only | Same as owner |
| Job /abort | Project POST | Project POST | Only owner/member Projects | Denied | Only owner/member Projects |
| Runner-scoped Job list/watch | Denied | Denied | Denied | Own-path get/list/watch; forced status.runner filtering | Denied |
| Runner | Denied | Denied | get/list/update/patch/delete, including /status access; no create/watch | Own create/get/update/patch; object field allowlist, API Server status validation; no list/watch/delete | Same as Ops |
| User and password | Own password only; no User API | Same | Same | Denied | get/list all; update/patch/delete non-admin Users; admin User quota only; User updates require login JWT; own password only |
| MachineAccount | Denied | Denied | Denied | Denied | Dedicated create; resource get/list/delete; update both account types' Token lifetime and Service projects/permissions |

Ops carries only ebs:ops, never combined with ebs:user. It adds Config writes and Runner management to ordinary Project owner/member abilities, without cross-Project writes, other Admin privileges, or Runner identity.

All identities are forbidden to delete Config/build-target, Config/build-resource, and Config/services. Other Configs follow the matrix.

Build DELETE requires the caller’s member role to be `owner`, including Ops/Admin, and forwards deletion preconditions. With ebs.io/build-cleanup finalizer, success means deletion accepted, not cleanup completed. Observe deletionTimestamp/finalizers through GET; 404 means absent. Gateway does not enumerate/delete derived resources and exposes neither Build PUT/PATCH nor OldJob DELETE. See [Build cleanup](../../zh/design/controller-manager~build-controller.md#77-build-删除与派生-api-资源清理). Cleanup covers Job/OldJob logs, artifacts, upload metadata, and the Build's process/release repositories; child-resource Controllers own file cleanup via finalizers.

[API Server](ebs-apiserver.md#build-deletion-finalizers) validates deletion state eligibility; Gateway preserves 409 Conflict. Permission does not guarantee eligibility. Full-object/field constraints in 4.9 still apply. Users are created through dedicated registration. Admin may read admin Users but change only spec.quota, never delete them, change other fields, or reset another user's password. Runner Job status updates cannot change status.runner.

Ops/Admin can evict through existing `PATCH /apis/ebs/v1/runners/{name}/status`, without a dedicated endpoint. Ordinary users get 403; anonymous requests get 401. Preserve API Server responses including 404/version-conflict 409. GET the latest resourceVersion first; after conflict re-read instead of replaying the old version:

```bash
curl -X PATCH "${GATEWAY_URL}/apis/ebs/v1/runners/${RUNNER_NAME}/status" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H 'Content-Type: application/merge-patch+json' \
  --data '{"metadata":{"resourceVersion":"<latest-version>"},"status":{"phase":"Evicted"}}'
```

For Ops/Admin the frontend offers cancellation of eviction. After confirmation, GET again, verify the same UID, and PATCH phase=Offline with the latest resourceVersion, waiting for heartbeat to restore Online; do not change spec.unschedulable. If already restored, skip writing; do not automatically replay 409. Scheduler stops assigning new Jobs to Evicted Runners, but existing Jobs continue. Runner agents preserve eviction; Ops/Admin can explicitly set Offline or Online to cancel it.

Runner-scoped list/watch requires path name equal to Token sub; API Server forces status.runner from the trusted path. Reject every client fieldSelector, rather than relying on client-side hiding. Single Job get/status writes must read and verify status.runner=sub or return 403. Job objects must contain no plaintext passwords, Tokens, private keys, or other secrets; execution credentials require a separate controlled delivery mechanism.

Project authorization reads only `includeFields=metadata.name,metadata.labels`, not package configuration. IAM User authentication reads metadata.name,metadata.uid,spec.enabled,spec.scopes; machine reads metadata.name,spec.type,spec.projects,spec.permissions. User deletion protection reads spec.scopes only. Projections reduce data without weakening checks; update merging still reads complete objects.

A confirmed missing Project/Runner Job returns 404. Connection failure, upstream limiting, or other unsuccessful responses return 503; decoding failure or Project identity mismatch returns 502. Only confirmed owner/member or Runner-assignment mismatch returns 403. Query failures never allow access or masquerade as permission denial.

Ordinary public GET does not query membership. Build create/abort and Project Job Watch check owner/member for every user role, including Ops/Admin. Service Build operations check explicit projects/permissions. Owner-only writes retain the matrix distinction.

Runner-scoped Job GET list/watch is for the Runner's own path only, never users/Ops/Admin/Service. Reject fieldSelector; pass supported resourceVersion, timeoutSeconds, allowWatchBookmarks, and related parameters. API Server derives filtering from the trusted path.

### 4.8.1 Explicit Job abort authorization

Gateway exposes no Job create/delete. Users create Builds; BuildInfo Controller creates Jobs directly through API Server. Deleting the parent Build triggers Controller-managed cleanup. ebsctl rejects Job creation/deletion locally without Gateway requests.

`POST /apis/ebs/v1/projects/{project}/jobs/{name}/abort` proxies the same API Server path; see [Job abort](ebs-apiserver.md#explicit-job-abort). There is no global Job list or generic status-write substitute.

| Caller | Permission |
| --- | --- |
| User | Project owner/member only |
| Nonmember user | 403 |
| Runner Token, MachineAccount credentials, anonymous | Denied; unauthenticated 401, authenticated non-user 403 |

- Register POST /abort only, with dedicated authorization.
- Read the server-side Project indicated by the path; trust its ownership labels, never body/client labels/Job payload. Failed ownership lookup denies access.
- Users/Ops/Admin do not gain Job /status writes. Gateway registers no Job create/delete/main PUT/PATCH or /status PUT. Runner retains assigned-Job PATCH /status; internal component APIs are unchanged.
- Forward successful objects and Status errors intact; do not convert abort to delete or replace request UID. Audit actor, Project, Job, request UID, response code, and returned phase. Treat reason as bounded untrusted structured text; never log Token/payload.
- Verify all user roles as owner/member/nonmember, Runner/machine/anonymous denial, wrong methods, lookup failures, and 404/409/422 forwarding.

### 4.8.2 Frontend Job abort entry

- Project details show a paginated Project Job list with Pending/Running filtering. Only owner/member sees abort, including Admin/Ops; Gateway remains authoritative.
- Operations pages allow Admin/Ops read-only Project Job queries. Abort is initiated from authorized Project details, without a global Job-detail API.
- A keyboard-accessible confirmation dialog shows Project, Job, state, and optional reason. Submit the selected UID and prevent duplicate clicks. Hide abort for terminal Jobs.
- After 200 use the returned phase: Aborted means execution stops when the agent receives notification; Succeeded/Failed means the Job had finished and its result is unchanged. HTTP 200 alone is not proof of abort.
- After timeout/disconnect, GET to confirm; if unresolved, report unknown outcome and offer refresh. Changed UID must not automatically abort the replacement. Explain 403/404, refresh on 409, show validation errors on 422, and avoid unlimited retries.
- Verify English/Chinese text, accessible confirmation, permissions, concurrent completion, and unknown outcomes.

### 4.9 AccessLabels

#### 4.9.1 Full-object comparison for PUT/PATCH

Routes explicitly attach prepareProjectCreate, prepareProjectUpdate, and prepareJobStatusUpdate for Project create/update and Job status PATCH, retaining identity, old-object reads, and field checks. Authorized Build create/abort/delete, Job abort, and Runner delete go directly to upstream.Forward without generic body processing. Preserve method/body/Content-Type/query and upstream errors. API Server owns Build create/delete limits, validation, and concurrency; Job abort has a separate 16 KiB body limit, Build abort currently does not read a body, and Runner deletion's DeleteOptions, 5 MiB limit, and eligibility are handled upstream.

Config requests proxy directly after authentication, Ops/Admin authorization, limits, and Watch checks; DELETE additionally protects built-ins. Gateway neither pre-reads Config, turns PATCH into PUT, nor checks body size. API Server handles decoding, patching, metadata/content validation, version conflicts, DeleteOptions, and body limits, with unchanged responses.

Script similarly proxies directly for upstream body limits, decoding, patching, version conflicts, and validation. Authenticated Users (including Ops/Admin) and Runners may get/list; Service gets 403. Writes require Ops/Admin. Gateway applies authenticated limiting, rejects Watch, and preserves list query parameters.

Admin MachineAccount list/get/delete/PUT/PATCH also proxies without pre-read or body rewrite. API Server owns decoding, patching, field validation, and concurrency under 4.3.1.

The following complete-object comparison and Gateway request format/size limits apply only to Project, ordinary Runner, and User PUT/PATCH plus Job /status PATCH, not those direct proxies or Runner /status. Checking only fields explicitly present in the request is insufficient: construct the complete candidate object and authorize every difference before writing.

1. Determine normalized resource/name/subresource. Collection paths reject PUT/PATCH. First enforce scope, verb, Project, and path checks independent of object content; definitely unauthorized calls return 403 without probing objects using internal credentials.
2. Read oldObject from the same path with internal credentials. Preserve 404; failed reads prohibit writes. Runner Job authorization then checks assignment.
3. PUT accepts one complete JSON object with application/json as candidateObject. Runner resourceVersion passes unchanged for API Server conflict checking.
4. PATCH accepts application/merge-patch+json or application/json-patch+json, applies to canonical oldObject JSON, and produces candidateObject. Invalid syntax, failed operations, or nonobject results return 400.
5. PATCH naturally preserves unchanged resourceVersion. Project/User/Job status updates cannot change it. Ordinary Runner updates retain the request version for upstream optimistic concurrency.
6. Compare complete old/candidate identity, subresource, role, and protected fields. Any authorization failure returns 403 without a write.
7. Forward the authorized candidate as PUT application/json to the original object/status path, not the original PATCH. API Server atomically checks its resourceVersion; changes since the read return 409. Gateway never automatically replays the write.

Unsupported strategic merge/apply YAML, YAML, missing Content-Type, and other PATCH formats return 415. Bound both incoming update body and resulting candidate by `--max-request-body-bytes`; overflow returns 413.

JSON Patch requirements:

- Execute RFC 6902 add/remove/replace/move/copy/test sequentially.
- Decode JSON Pointer ~0/~1 before checking paths, never raw string prefixes.
- Check both from and path for move/copy, with final authorization based on full candidate comparison.
- Failed test returns 409; other inapplicable operations return 400.
- Duplicate object keys, invalid UTF-8, nonfinite numbers, and trailing content return 400.

Compare parsed values, not raw bytes/order/whitespace. Missing differs from null; arrays are ordered, numbers compare numerically, and maps compare complete key/value sets. For protected labels, missing, null, empty string, and deletion all count as changes. Never drop unknown fields to pass validation; unrecognized or non-losslessly-preservable fields return 400.

No role can modify these identity/server fields through object/status updates:

```text
apiVersion
kind
metadata.name
metadata.namespace
metadata.uid
metadata.creationTimestamp
metadata.deletionTimestamp
metadata.deletionGracePeriodSeconds
metadata.generation
metadata.managedFields
metadata.finalizers
metadata.ownerReferences
```

Except Runner, resourceVersion must remain oldObject's value; Runner versions pass through for API Server checking. Path namespace/name must match candidate metadata. API Server strictly decodes Runner apiVersion/kind/structure/types; Gateway checks its identity name only. Missing/conflicting identity or cross-Project movement returns 400.

Ordinary paths permit only authorized metadata/spec changes. Gateway does not compare old/candidate status and allows omission: API Server preserves existing status on ordinary PUT/PATCH, ignoring submitted differences. Job /status permits only authorized status changes with metadata/spec identical. Runner /status bypasses candidate comparison; API Server protects spec/metadata.

| Caller/path | Allowed changes | Additional constraints |
| --- | --- | --- |
| Project owner | metadata.labels, metadata.annotations, spec | Authorize using the stored role; see 4.9.2 for membership changes |
| Runner's ordinary object | runner-type/runner-arch/runner-capability.* labels; spec.type/arch | Own path; preserve unschedulable, taints, other labels, annotations, status, and server metadata under the normal-object status handling above |
| Runner's /status | Forward PUT/PATCH for upstream status validation | Own path; API Server preserves spec/protected metadata and checks supplied version |
| Assigned Job /status by Runner | status.phase/stage/result/startTime/endTime/message | Old/new status.runner equal sub and unchanged; API Server validates script results/missingDeps scope |
| Non-admin User by Admin | metadata.labels/annotations; spec.enabled/scopes/displayName/email/quota | Neither old nor candidate scopes may be ["ebs:admin"]; API Server validates the single User scope |
| Admin User quota by Admin | spec.quota only | Everything else unchanged; no deletion |

These fields are upper bounds; API Server still validates states, immutable spec, resource rules, Runner instanceID immutability, type/arch label consistency, and version conflicts. Gateway does not duplicate those checks. Unlisted differences return 403. Audit method, original patch type, old/new version, rejected JSON Pointer, and reason, never passwords/full objects/full patches.

#### 4.9.2 Project access labels

- On creation set `metadata.labels["ebs.io/member-user." + jwt.sub] = "owner"`, overriding any role supplied for the creator. Validate other members as additions.
- Authorize updates against the stored object and check the complete PUT or merged PATCH candidate. Only owners can manage membership, including leaving or demoting themselves. Ops/Admin have no cross-project privilege. Added or reassigned users must be enabled, not deleting and have ebs:user or ebs:ops scope. Self-demotion requires no extra User lookup.
- Gateway rejects removal of the last owner label. API Server checks active ownership and each new owner's quota, and blocks disabling or deleting any project's last active owner.
- Project children inherit their parent’s permissions.

### 4.10 ReverseProxy

Proxy to ebs-apiserver, preserving method except 4.9.1 normalization, query parameters, and body except owner injection/candidate generation. Stream Watch without buffering complete responses. Only Project Job lists and named Runner Job lists support Watch; reject others rather than simulating polling. Preserve upstream status/body. Configure upstream with `--apiserver-addr`.

### 4.11 Runner service endpoint projection

`GET /apis/ebs/v1/service-endpoints` accepts valid type=runner Tokens only. All Runners receive the same table, without Runner/Job/Project parameters. Each request reads Config/services and returns sibling artifactManagers/gitServer fields containing Runner internal/external addresses only. It neither queries Jobs/Projects nor selects upload instances. Runner gets no raw Config read permission.

PrepareQuery rejects Watch before authentication with 403. After Runner authentication/limiting, any other query parameters (including watch=false) produce 400.

```json
{
  "artifactManagers": {
    "default": {"runnerInternalURL": "http://127.0.0.1:8081", "runnerExternalURL": ""},
    "art-01": {"runnerInternalURL": "http://artifact-manager.art-01:8081", "runnerExternalURL": "https://artifacts.example.com"}
  },
  "gitServer": {"runnerInternalURL": "http://git-server:8080", "runnerExternalURL": "https://git.example.com"}
}
```

Project only runnerInternalURL/runnerExternalURL, never internalURL, raw spec.content, or other Config fields; use Cache-Control: no-store. API Server validates full Config on writes. Gateway handles read/response-contract/deserialization failures as service unavailable without stale cached addresses, rather than repeating instance-name/URL validation. Addresses are not credentials but still require Runner identity. Raw Config remains operations-only.

Runner loads endpoints at startup and refreshes about every 600 seconds, selects Artifact Manager from Job annotation, and uses addresses appropriate to its network mode. For source, internal mode uses gitServer.runnerInternalURL; external mode uses Job payload origin_url directly, without depending on Git Server's external address.

## Routes and OpenAPI reference

`internal/auth` owns password registration/login, machine exchange, Token check, password changes, machine registration, and their dedicated limiters; `internal/oauth` owns provider login. Startup constructs both Handlers and passes them to Router. Business Handlers in internal/gateway do not own authentication IAM clients, issuers, or dedicated limiters. Bearer authentication remains in internal/middleware. Password availability depends on whether the OAuth configuration path is empty, not on OAuth Handler state.

The business chain is path routing → audit → Recovery → Watch route checks → authentication → identity/anonymous limits → Authorize (identity admission, Service permissions, declared ownership) → resource checks → final Handler. Routes explicitly match complete resource/object/subresource paths and bind policies. Authenticate resolves Token/current identity once; Guards/routes do not repeat authentication or generic limits. Keeping audit outside Recovery records the final status after a recovered panic. Unregistered resources/subresources never pass through; new API Server resources require explicit public Gateway routes/policies.

Health Handler is registered before business router.Use, without gin.Recovery(), audit, Watch checks, authentication, or limits. Gin fixes middleware at registration, so no health exemption is needed in authentication/limiting.

Authenticate classifies exact HTTP method and Gin c.FullPath(), not URL prefixes; unlisted routes require authentication. For non-Watch requests, PrepareQuery normalizes pagination only on GET lists explicitly declaring ListLimit. Project, Build, Job, OldJob, Snapshot, BuildInfo, BuildGraph, and RpmRepo limits are 100. Missing/invalid/duplicate/oversized limit becomes the maximum; valid values and other parameters survive. Runner/IAM/Config/Script lists and object reads are unaffected. Watch preserves original parameters without normal-list limits.

Identities are anonymous, ordinary user, Ops, Admin, Runner, and Service; User roles apply only to User identities. Authenticate, Authorize, and PrepareQuery share registration-generated RoutePolicies. Rules are copied at construction, so later source-map mutation does not affect Router. Health is outside that table.

| Authentication mode | Routes | Behavior |
| --- | --- | --- |
| No Bearer authentication | GET /openapi.json, /auth/providers, /auth/oauth/:provider/login; POST /auth/register, /auth/login, /auth/machine-token, /auth/oauth/:provider/callback, /auth/oauth/register | Do not parse Bearer; Handlers still check credentials/context |
| Optional | Project collection/object GET; Project-scoped Build/Job/Snapshot/BuildInfo/BuildGraph/RpmRepo collection/object/status GET; OldJob collection/object GET and named BuildResult GET | Absent Authorization is anonymous; supplied Token must validate without anonymous fallback; allowed Watch requires authentication |
| Required | Other routes, including Config, Script, Runner, IAM, projections, writes, /auth/check, and password changes | Resolve verified identity before limiting/authorization |

Unmatched paths also require authentication: absent limiting, anonymous receives 401 and authenticated NoRoute returns 404. Registered routes without admission rules, or callers outside their allowlist, return 403; Service denial is audited. Neither GET nor Admin bypasses policy. No-Bearer routes admit anonymous without being blocked by expired Bearer; machine exchange Basic remains Handler-owned.

Global Authorize passes identity, Project, Runner, path, and Watch information to policy.Authorizer.Authorize; it handles HTTP errors, Service audit, and request-local old objects. Policy is Gin-independent: first admit identity, then authorize Service from the latest projects/ServicePermission already loaded by authentication, or check other identities' ObjectAccess/WatchAccess. Ops/Admin gain no cross-Project ownership privilege.

`internal/gateway/router.go` groups authentication, OAuth, proxy, and other routes. Each definition directly declares Authentication, Authorization policy.Rule, query options, extra middleware, and Handler; registration builds RouteAccess/RoutePolicy without another path table. Explicit AuthenticationNone with a wholly empty authorization rule adds anonymous admission; all others declare allowed identities. Reject duplicate routes, empty Handler/middleware, conflicting rules, and missing ownership path parameters. Service-enabled business routes require a valid ServicePermission and Project parameter.

After global checks, proxy routes use upstream.Forward, attaching resource middleware only where necessary:

| Request | Route processing | Boundary |
| --- | --- | --- |
| Project create | prepareProjectCreate | Inject owner; check creation fields |
| Project PUT/PATCH | prepareProjectUpdate | Reuse full object read by ProjectOwnerUpdate; Service reads after authorization |
| Runner create | prepareRunnerCreate | Runner self-registration and field checks |
| Runner ordinary PUT/PATCH | prepareRunnerUpdate | RunnerSelf checks path; middleware checks writable fields |
| Runner Job list/Watch | prepareRunnerJobs | Global path ownership; parameter checks and Watch slot held through forwarding |
| Job /status PATCH | prepareJobStatusUpdate | Reuse full Job read by AssignedJob, merge/check, forward PUT |
| User PUT/PATCH | prepareUserUpdate | Admin-only old-object checks; protect admin Users except quota-only updates, forbid promotion |
| User DELETE | protectAdminUser | Read only spec.scopes to protect admin; get/list directly includes admin Users |
| Config DELETE | rejectBuiltInConfigDeletion | Protect built-ins after Ops/Admin admission; remaining validation upstream |

Build create/abort/delete, Job abort, Runner delete, and normal Config/Script/MachineAccount operations proxy directly after applicable checks without pre-read/body rewrite. Runner /status PUT/PATCH also proxies directly for upstream spec/metadata protection, state and version checking. See 4.9.1 for complete-object, size, and error boundaries.

Ordinary public GET proxies whole objects without Project membership lookup; Project Job Watch requires owner/member. Named Job GET directly proxies for anonymous/users. Runner AssignedJob first projects name/namespace/status.runner to check assignment, then proxies the original GET with requested field projection/query parameters. Project/OldJob expose no /status; actual paths are in 5.1.

/auth/check is registered before global business authorization, sharing audit/recovery/query/authentication/limits followed by AdmitIdentity(AllowAuthenticated). Service can check its Token without a business permission, without gaining resource access. build-targets is User-only and service-endpoints Runner-only; dedicated Handlers return projections.

iamclient returns shared iamv1.User with projected fields; missing/false enabled means disabled. OAuth authentication/registration returns OAuthResult retaining RegistrationRequired; machine authentication returns MachineAuthResult with only name/type/lifetime. OAuth Handler uses this client directly; HTTP-transport tests check IAM contracts.

### 5.1 Route and permission overview

Service resource permissions follow only 4.3.1, never public/user permissions in this table. Read means GET, including list where supported. `[/{name}]` is optional object path; /status applies only to named objects. Writes remain subject to 4.8/4.9. `{resource}` denotes only listed resources, not a wildcard route.

| Route | Read | Write or dedicated operation |
| --- | --- | --- |
| `/healthz` | Anonymous health | None |
| `/openapi.json` | Same static document for everyone, 5.3 | None |
| `/auth/register`, `/auth/login` | None | Anonymous local registration/password login when enabled |
| `/auth/machine-token`, `/auth/check` | None | Machine Basic exchange for Runner/Service; Bearer identity check respectively |
| `/auth/users/{name}/password`, `/auth/machineaccounts` | None | Own password with login JWT; Admin-only machine creation |
| `/apis/ebs/v1/projects[/{name}]` | Anonymous/authenticated users | Users create; owner modifies; Service scoped projects:update; no delete/status |
| `/apis/ebs/v1/projects/{project}/{resource}[/{name}][/status]`, resource=snapshots/buildinfos/buildgraphs/rpmrepos | Anonymous/authenticated users | None; GET only |
| `/apis/ebs/v1/projects/{project}/buildresults/{name}` | Anonymous and authenticated users | Verify publication and ownership before returning the result |
| `/apis/ebs/v1/projects/{project}/builds[/{name}][/status]`, `/apis/ebs/v1/projects/{project}/builds/{name}/abort` | Anonymous/authenticated users; no Watch | Create/abort per matrix, delete owner-only; no Build/status PUT/PATCH for any identity |
| `/apis/ebs/v1/projects/{project}/jobs[/{name}][/status]` | Anonymous/authenticated users; Runner assigned named Job only; Watch needs authorization | No create/delete/main update; Runner assigned-Job /status PATCH only |
| `/apis/ebs/v1/projects/{project}/jobs/{name}/abort` | None | Project owner/member POST only |
| `/apis/ebs/v1/projects/{project}/oldjobs[/{name}]` | Anonymous/authenticated users; no Runner | None; GET only |
| `/apis/ebs/v1/runners[/{name}][/status]` | Ops/Admin; Runner own ordinary object | Runner self-create; Ops/Admin manage existing but cannot create; restricted Runner self/status updates, no Runner delete |
| `/apis/ebs/v1/runners/{name}/jobs` | Runner own tasks/list/Watch only; no Ops/Admin | None |
| `/apis/ebs/v1/build-targets` | Authenticated Users: distributions/architectures; no machines | None |
| `/apis/ebs/v1/configs[/{name}]` | Ops/Admin | Ops/Admin; no deletion of build-target/build-resource/services |
| `/apis/ebs/v1/service-endpoints` | Runner endpoint projection only | None |
| `/apis/ebs/v1/scripts[/{name}]` | Authenticated User/Ops/Admin and Runner get/list; no Service | Ops/Admin create/update/delete |
| `/apis/iam.ebs/v1/users[/{name}]`, `/machineaccounts[/{name}]` | Admin, including admin Users | Admin updates/deletes non-admin Users, deletes MachineAccount, updates machine lifetime and Service grants; admin User quota only; User updates require login JWT; dedicated creation endpoints |

Unlisted resources/subresources, /api/* aliases, and native global paths for Project resources are not public. Anonymous cannot Watch/write. Role, Runner-field, and Job-abort distinctions remain defined by 4.8.

Project Job lists forward `sortBy=-status.startTime` and `continue` to the API Server for descending start-time order before pagination. The 100-item page limit still applies. Watch does not support sorting.

[oldjobs](ebs-apiserver.md#job-archival-and-deletion-ebs-oldjobs) joins the public-read allowlist with ordinary Job Token validation, limiting, pagination, and field-selection forwarding. No /status, Watch, or writes. Global oldjobs and Job /archive are internal-only. Existing jobs routes do not fall back to archived data.

<a id="additional-operational-reference"></a>

### 5.2 Watch forwarding

Supported streams:

```text
GET /apis/ebs/v1/runners/{runner}/jobs?watch=true
GET /apis/ebs/v1/projects/{project}/jobs?watch=true
```

PrepareQuery matches these exact GET templates by c.FullPath(), never raw prefixes. Other matched routes reject Watch with 403 before authentication/limiting, regardless of Token. Unmatched routes retain NoRoute behavior (anonymous 401, authenticated 404). Allowlisting means Watch support, not permission: both routes still authenticate, authorize, validate queries, and enforce applicable concurrency. Anonymous gets 401. Runner uses its own scoped path; users, including Ops/Admin, need Project owner/member.

Per Gateway instance, each Runner may hold at most one Runner-scoped Job Watch. Excess returns 429 with Retry-After. Release slots on normal completion, upstream failure, or client disconnect. Recommended timeoutSeconds is at most 300 for periodic Token/permission revalidation.

Streaming requirements:

- Do not buffer the complete upstream response.
- Upstream Transport has a 30-second response-header timeout starting after the request body is sent. Delayed headers, including Watch, produce 502 with only `upstream unavailable`, without connection details.
- Header timeout does not bound later body reads. Established Watch has no total proxy duration limit and follows client cancellation.
- Internal Do queries/operations have a separate 30-second total timeout including body reads, honoring earlier caller deadlines/cancellation; this is not applied to reverse proxy streams.
- Close upstream promptly on client disconnect; audit establishment and final close status.

### 5.3 Public OpenAPI document

Gateway publishes OpenAPI 3.0 JSON; see [frontend API documentation](../../zh/design/frontend.md#510-api-文档). Publication changes neither permissions nor exposed APIs. This version is documentation-only, without online execution.

#### Scope and sources

- Use actual Gateway paths/methods/policies for authentication, IAM, EBS resources, supported subresources, and Runner endpoint projection, grouped by business tags. Gin Any does not imply every method is public; inspect Handlers/policies.
- Reuse public api/ebs/v1 and api/iam/v1 Schema generation. Gateway adds operations, requests/responses, permissions, and examples. Transformed responses use their actual schemas, not internal types.
- Do not forward complete API Server /openapi/v3: exclude /internal/*, internal global lists, and unexposed methods. Artifact Manager upload/log/repository-content APIs are not Gateway routes and are out of scope.
- Each operation has a stable unique operationId, path parameters, applicable pagination/filter/projection, body, response types, and errors. Only supported operations advertise watch/includeFields/excludeFields; document streaming format.
- Distinguish required/read-only/update constraints for input/output, UID/resourceVersion preconditions, conflicts, and unknown write outcomes. Preserve the distinction between Gateway JSON errors and API Server Kubernetes Status.

#### Authentication and permissions

securitySchemes defines HTTP Bearer JWT/PAT and MachineAccount Basic; [PAT rules](#personal-access-credentials) identify management operations requiring login JWT. Operations individually declare empty security for anonymous access, anonymous-or-Bearer alternatives where supported, and Basic for machine exchange. Describe Runner/Service exchange inputs, registration projects/permissions, and the scoped permissions for Project PUT/PATCH, Build POST, and Build POST /abort, without presenting them as OAuth scopes.

Bearer describes credential format, not owner/member, Ops/Admin, or Runner assignment. Operation descriptions specify allowed identities/relationships under 5.1 and the authentication/authorization protocol. Everyone sees the same operation set; visibility does not authorize calls. Never dynamically filter documentation by current User/Project data.

#### Generation and publication

1. Generate one offline openapi.json from shared schemas and Gateway operations. All $ref targets are local components; servers uses same-origin `/`, without internal/deployment addresses or real credentials.
2. Commit the generated artifact and embed via internal/openapi using go:embed. Build/runtime needs no running API Server; document requests never read business objects or generate schemas upstream.
3. Explicit GET /openapi.json returns 200 application/json through global audit/panic recovery, without User resolution, business authorization, or proxying. It requires no Token; other methods are not exposed.
4. Cache-Control: no-cache permits storage but requires revalidation. Publish JSON only, without another Swagger YAML or Gateway-hosted Swagger UI.
5. Frontend Nginx/Vite proxy this exact path; /api-docs remains SPA. History fallback must not turn JSON into HTML; see frontend design 7.1.

From repository root:

```bash
# Update shared resource schemas when public types change.
bash backend/ebs-apiserver/hacks/update-openapi.sh
bash backend/ebs-gateway/hacks/update-openapi.sh

# Check generated output against current inputs without writing files.
bash backend/ebs-gateway/hacks/update-openapi.sh --check
```

Generation lives in backend/ebs-gateway/hacks/openapi/, using API Server module type definitions only during generation. Runtime needs no API Server Schema service. Route/method/permission/special-response changes update definitions, artifacts, and route-contract tests together.

#### Consistency acceptance

Check version, schema references, unique operationIds, parameters/responses, and reproducible generation. Compare operations with actual routes, method restrictions, and authorization checks, including read-only resources, Build update denial, Watch, and dedicated authentication. Verify anonymous JSON retrieval without upstream and absence of internal routes, secrets, or cluster addresses. UI read-only behavior is not server security. Online debugging, automatic session Token injection, and write confirmation require separate design.

## Configuration reference

| Flag | Default | Required | Meaning |
| --- | --- | --- | --- |
| `--port` | `8080` | No | Gateway listener |
| `--apiserver-addr` | `https://ebs-apiserver:8443` | Yes | Upstream API Server |
| `--jwt-secret-file` | Empty | Yes | File containing one Base64 HMAC key, at least 32 decoded bytes |
| `--oauth-config-file` | Empty | No | OAuth configuration; specifying disables local password login/registration; 4.3.4.8 |
| `--max-request-body-bytes` | `1048576` | No | Body/candidate limit for Gateway-prepared resource writes under 4.9.1; authentication has separate fixed limits |
| `--insecure-skip-verify` | `false` | No | Skip upstream TLS verification, testing only |
| `--apiserver-ca` | Empty | No | API Server CA file |
| `--apiserver-client-cert` / `--apiserver-client-key` | Empty | No | Paired client certificate/key for internal certificate authentication |
| `--rate-limit-per-sec` | `100` | No | Finite positive tokens/second per identity/IP or anonymous/IP key |
| `--rate-limit-burst` | `200` | No | Per-key capacity |
| `--v` | `0` | No | klog verbosity |
| `--vmodule` | Empty | No | klog verbosity by Go filename pattern |
| `--logtostderr` | `true` | No | klog to stderr |

Mount the key file read-only from a Secret with restricted 0600 permissions, containing one Base64 string. Illustrative value only:

```text
MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=
```

## Usage examples

### 7.1 Health check

Only GET /healthz directly returns 200 with text/plain body `ok\n`, without middleware, Token, or query checks. Even invalid Token or watch=true returns ordinary health without a stream. POST /healthz and /healthz/ use business authentication/limits/NoRoute, not probes.

```bash
curl http://localhost:8080/healthz
```

### 7.2 Register a User

Public self-registration in local authentication mode:

```bash
curl -X POST http://localhost:8080/auth/register \
  -H "Content-Type: application/json" \
  -d '{
    "username": "alice",
    "password": "example password",
    "displayName": "Alice",
    "email": "alice@example.com"
  }'
```

Success is 201 Created with `{"username":"alice"}`, without automatic login.

### 7.3 Login

```bash
curl -X POST http://localhost:8080/auth/login \
  -H "Content-Type: application/json" \
  -d '{"username":"alice","password":"example password"}'
```

Successful JWT sub equals User metadata.name and directly identifies the user for Project authorization.

### 7.4 Create a Project

```bash
TOKEN=<token>

curl -X POST http://localhost:8080/apis/ebs/v1/projects \
  -H "Authorization: Bearer ${TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "ebs/v1",
    "kind": "Project",
    "metadata": {
      "name": "openeuler-22-03-lts"
    },
    "spec": {
      "displayName": "openEuler 22.03 LTS",
      "description": "openEuler 22.03 LTS",
      "defaultRef": "refs/heads/master",
      "distro": "openEuler-22.03-LTS",
      "buildArches": ["aarch64"]
    }
  }'
```

### 7.5 Watch Jobs as a Runner

Exchange long-term MachineAccount credentials for a short-lived type=runner, scopes=[] Token, then discover assigned Jobs through the Runner's own list/watch:

```bash
TOKEN_RESPONSE=$(curl --fail-with-body 'http://localhost:8080/auth/machine-token' \
  --user "runner-site-a:${RUNNER_CLIENT_SECRET}" \
  -H 'Content-Type: application/json' \
  --data '{"runner":"runner-001"}')
RUNNER_TOKEN=$(printf '%s' "${TOKEN_RESPONSE}" | jq -r .accessToken)
```

```bash
curl -N 'http://localhost:8080/apis/ebs/v1/runners/runner-001/jobs?watch=true&allowWatchBookmarks=true&timeoutSeconds=300' \
  -H "Authorization: Bearer ${RUNNER_TOKEN}"
```

## Security risks and safeguards

| Risk | Safeguard |
| --- | --- |
| Unauthenticated business access | Only registered reads in 4.1 are anonymous; unsupported Watch returns 403; supported Watch, Runner, IAM, writes, and unknown resources require authentication (401 if absent) |
| Secrets in public objects | Public responses are complete; schema/write validation must prohibit passwords/Tokens/private keys, using nonpublic resources or controlled storage instead |
| Anonymous scraping | Independent anonymous/IP limits, bounded collection pagination, no unbounded lists/Watch |
| Registration abuse/name capture | Global anonymous IP limit, body/field limits, outer cross-account/replica protection |
| User credential disclosure | No credential fields in User REST output; no password/hash in logs/audit/errors |
| Password login disclosure | No body logging/input echo; TLS between Gateway/API Server |
| Password guessing | Generic identity/IP and username-specific limits under 4.6; IAM failure counts/temporary lockout |
| Machine secret disclosure | Delete account and recreate with a new secret; independent random credentials per Runner/site, restricted files and no logging |
| Machine privilege escalation | Token type derives from authenticated account; client cannot choose grants/subject/TTL; Service checks live account/projects/permissions |
| Deleted/disabled User access | UserResolve 403 before business authorization |
| Unavailable User API | 503; fail closed |
| Administrator User mutation/deletion | Admin reads allowed; deletion protected; complete candidate comparison permits only quota, rejecting mixed edits |
| Forged Project owner | Creation assigns the caller the owner role, including Ops/Admin |
| Unauthorized member edits | Owner only; added members must exist and be enabled |
| Unauthorized Project writes | Trusted owner/member lookup, mismatch 403; ordinary public GET remains unrestricted by write ownership |
| Runner Job-filter bypass | Bind path identity, force upstream status.runner filter, reject client fieldSelector |
| Token disclosure | Short lifetime, fixed issuer/audience, minimal scopes; single-key rotation invalidates old Tokens; audit jti for possible future revocation |
| Token-check probing/storms | No Token/signature-detail echo, body limits, identity/IP limiting |
| Request storms | Caller-based limiting |
| Upstream TLS risk | Production certificate verification or configured CA |
| Watch resource pressure | Applicable concurrency limits and reasonable timeout/reconnect settings |

## Testing and acceptance

These are verification scenarios organized by module, not a claim that every item is automated or passed deployment acceptance. Check existing tests, integration records, and outstanding scenarios separately; a checklist is not evidence.

| Module | Scenarios |
| --- | --- |
| Auth | Missing Token, signature/algorithm/header/issuer/audience/time/jti/scope errors; valid user/Ops/Runner/Service/Admin; startup rejects missing/invalid/short key |
| PublicRead | Same full-object/pagination rules for anonymous/authenticated Project-scoped reads/status; read-only derived resources; Token/User checks before public reads; no invalid-Token downgrade; Runner exclusions; Config not public; watch=true/1/duplicates cannot bypass |
| ConfigRead | Operations-only Config get/list; build-target projection excludes images/raw configuration |
| Registration | Atomic User/hash, no JWT, fixed enabled, unknown/privileged fields, username/email/password validation, duplicates/body size/limits/IAM outage, credential redaction |
| MachineAccountRegistration | Atomic object/credential, duplicate 409, name/secret/TTL/type validation, unknown fields, no secret echo, Admin-only; projects/three permissions, duplicates, nonempty Runner grants, empty Service grants |
| PasswordLogin | Single User/Ops/Admin scope, no requested-scope elevation, invalid/multiple scopes, bad password/missing/disabled/locked User, IAM outage and limiting |
| MachineTokenExchange | One path, IAM-derived type, Service rejects runner field, account-name subject, privileged fields denied, bad credentials 401, protocol failure 503, TTL/limits/no-store/redaction |
| TokenCheck | Identity/scopes, live Service account, invalid Token 401, IAM outage 503, nonempty body 400, limits |
| UserResolve | Missing/name mismatch/disabled/changed scope, per-request lookup/outage; Runner skips User |
| Header | No client Bearer or injected end-user identity upstream |
| ProjectAuthz | User/Ops ownership, unfiltered public reads, Runner self-create/get/restricted update and assigned Job list/watch/get/status |
| ServiceAuthz | Independent scoped projects:update/builds:create/builds:abort, empty/cross-Project denial, no inherited anonymous reads, owner/metadata/gate-label protection, JSON Patch conflict, abort protocol, deletion/same-name recreation with current grants, fail-closed IAM, no same-name User query |
| Admin | Machine management denied to user/Ops/Runner/Service; raw method/body/type/query and errors, no pre-read; upstream TTL/field/version/credential invariants |
| AdminUser | Read all; update/delete non-admin; admin quota only; no generic create/promotion/other admin mutation/admin deletion/other-user password reset |
| Ops | Ordinary owner/member abilities plus Config and existing Runner management/status; no Runner create/scoped Job list/watch/object Watch |
| ObjectCompare | Merge/JSON Patch complete candidates, unsupported formats, bad pointers/duplicate keys/oversized candidates/cross-subresource edits; Runner version checked upstream, 409 without replay |
| AccessLabels | Owner injection for every user role; null/parent deletion/move/copy cannot bypass ownership/member protection |
| RunnerObject | Runner-only create with no forwarding on denied identities, matching identity, empty status/allowed fields; protected management fields and no other-Runner/list/watch/delete |
| RunnerStatus | Own Runner status forwarded for upstream protection; assigned Job status allowlist protects runner/spec/metadata |
| RateLimit | Failed auth consumes no generic quota, separate keys, no duplicate public-read deductions, 429/Retry-After, dedicated login/OAuth/Watch limits |
| RouteIdentityAdmission | All routes have rules, exact method/templates, default deny, role/machine separation, Service audit, ownership/fields after admission |
| MiddlewareChains | Health skips audit/limits/IAM, other paths protected; recovered business panic yields one final-status audit |
| Proxy | Applicable /apis/ebs/v1 routes preserve upstream requests/responses |
| Watch | Authorized Project and Runner streams, forced filtering, selector injection, BOOKMARK, 410 reconstruction, timeoutSeconds, one Runner connection; deny other Watch routes |
| Audit | Final method/path/status/latency/user |

## Current limitations and outstanding work

### Current limitations

| Boundary | Effect |
| --- | --- |
| Instance-local limits/Watch counts | No cluster quota; scaling/restart changes effective limits and eviction can restore quota |
| Single JWT verification key | Rotation invalidates old JWT; rolling replicas can disagree |
| Cookie size/fixed expiry | Tabs can overwrite flows; oversized required context fails without shared-storage fallback |
| Per-request identity/authorization dependencies | Upstream failures affect requests; already checked in-flight operations have no automatic rollback |
| Health ignores dependencies | /healthz does not establish IAM/provider/business API availability |
| Incomplete component authorization granularity | Gateway checks/network isolation remain necessary; component mTLS is not proof of least privilege |

### Capabilities not implemented

No cluster-wide limiter, concurrent old/new JWT verification keys, or independent dependency-readiness endpoint is provided. Any addition needs separate design; outer-proxy features are not Gateway features. OAuth account linking, automatic merging, unlinking, unified logout, and CLI Device Flow remain outside [scope](#4341-scope).

### Scenarios awaiting verification

Gateway/frontend community OAuth/OIDC login and first registration are implemented, and basic community registration/login have been verified. Security and failure scenarios still require acceptance under [OAuth login](#oauth-login). Enabling OAuth disables local password login/registration; Runner Token and authorization rules are unchanged. Existing-account linking is unavailable.

Beyond the recorded basic login/registration verification, check automated evidence against the acceptance chapter and validate in the target environment: multi-replica configuration/key switching, provider/IAM outages and unknown results, proxy/NAT limiting, concurrent Watch reconnects, rolling upgrades/shutdown interruption, rollback readability, and capacity pressure. Record version, environment, steps, and results per scenario. Unexecuted cases remain pending; do not claim production SLA compliance.
