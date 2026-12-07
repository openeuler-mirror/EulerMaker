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

Gateway stores no business resources. IAM in apiserver owns User and MachineAccount. OAuth carries short-lived login context in encrypted HttpOnly Cookies without Gateway connections to ES/etcd. Replicas share a key ring and do not require instance sessions or sticky routing; see [Cookie context](../../zh/design/ebs-gateway.md#1041-cookie-上下文与跨副本).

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

Detailed contracts are available in the Chinese reference linked below. Public types and generated OpenAPI describe field structure; this document explains authorization, writable boundaries, and recovery. Component documents without an English edition link to Chinese references.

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

Password or OAuth login confirms identity through IAM before Gateway issues a JWT. Gateway owns OAuth redirects, Cookie context, and delivery; IAM owns external-identity uniqueness and User creation. Unknown registration outcomes require confirmation, not an assumption that no account exists. MachineAccount exchange derives identity type and permissions from IAM, not caller claims. IAM authenticates PATs per request; a PAT cannot derive new credentials. See [Auth](../../zh/design/ebs-gateway.md#43-auth), [OAuth](../../zh/design/ebs-gateway.md#oauth-login), and [registration/password login](../../zh/design/ebs-gateway.md#44-registrationandpasswordlogin).

### Watch and completion

Only authorized Project Job lists and named Runner Job lists support Watch. Connection establishment checks identity, ownership, and applicable concurrency limits; data then streams. Client disconnect cancels upstream work; completion releases local counts. Reconnection reauthenticates and reauthorizes. Gateway persists no event cursor and guarantees no replay across connections. Clients recover using upstream versions and errors such as 410; see [Watch forwarding](../../zh/design/ebs-gateway.md#52-watch-透传).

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

OAuth code exchange, registration, and confirmation have different replay boundaries. Lost code-exchange responses require a new login; unknown registration results use existing-context confirmation, not new identity/profile writes. Clearing Cookies neither cancels issued registration nor proves server-side single consumption. See [OAuth recovery](../../zh/design/ebs-gateway.md#106-iam-调用与失败恢复).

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

OAuth Cookies use an independent key ring: load old/new keys, switch activeKeyID, wait for old context expiry, then remove the old key, restarting for each configuration change. This does not imply JWT rotation support. See [OAuth configuration](../../zh/design/ebs-gateway.md#108-配置与部署).

Before upgrading, check frontend auth entries, Gateway routes and JWT/Cookie formats, IAM APIs, and Secrets together. Enabling OAuth disables local password login/registration. Inconsistent replicas can reject routes or in-flight context; arbitrary mixed versions are not guaranteed safe.

Binary rollback does not undo IAM account/credential/claim writes or restore invalid tokens/Cookies. Verify old versions can read current configuration, use retained keys, and call current IAM; otherwise plan maintenance and reauthentication. Gateway has no business-data backup, but configuration/Secrets need controlled preservation and restoration. IAM owns its data backups.

### Audit, observability, and capacity

Follow [Audit](../../zh/design/ebs-gateway.md#42-audit) and auth redaction rules. Acceptance should observe status/latency, upstream failures, 429s, Watch connections/disconnects, OAuth/IAM failures, and drain behavior. These are requirements, not claims that a unified metrics endpoint or alerts already exist. Never use users, tokens, or registrationID as sensitive/high-cardinality metric labels.

Capacity results must state replica count, proxy topology, identity-key distribution, and long-connection count. Assess body limits, bucket capacity, and upstream-read pressure separately. Defaults are not throughput, recovery, or availability SLAs.

## Detailed protocol reference

The detailed protocol reference is currently available in Chinese. Section numbers in this overview refer to that document.

| Topic | Reference |
| --- | --- |
| Ownership and quotas | [Resource ownership](../../zh/design/ebs-gateway.md#三资源归属边界) |
| JWT, machine exchange, and PAT | [Authentication](../../zh/design/ebs-gateway.md#43-auth) |
| OAuth and registration recovery | [Community login](../../zh/design/ebs-gateway.md#oauth-login) |
| Resource and field permissions | [Authorization](../../zh/design/ebs-gateway.md#48-projectauthorize) |
| Routes, Watch, and OpenAPI | [Route reference](../../zh/design/ebs-gateway.md#五路由设计) |
| Configuration and examples | [Configuration](../../zh/design/ebs-gateway.md#六配置), [examples](../../zh/design/ebs-gateway.md#七调用示例) |
| Security and verification | [Security](../../zh/design/ebs-gateway.md#八安全边界), [acceptance](../../zh/design/ebs-gateway.md#九测试设计) |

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

No cluster-wide limiter, concurrent old/new JWT verification keys, or independent dependency-readiness endpoint is provided. Any addition needs separate design; outer-proxy features are not Gateway features. OAuth account linking, automatic merging, unlinking, unified logout, and CLI Device Flow remain outside [scope](../../zh/design/ebs-gateway.md#101-范围).

### Scenarios awaiting verification

Gateway/frontend community OAuth/OIDC login and first registration are implemented, and basic community registration/login have been verified. Security and failure scenarios still require acceptance under [OAuth login](../../zh/design/ebs-gateway.md#oauth-login). Enabling OAuth disables local password login/registration; Runner Token and authorization rules are unchanged. Existing-account linking is unavailable.

Beyond the recorded basic login/registration verification, check automated evidence against the acceptance chapter and validate in the target environment: multi-replica configuration/key switching, provider/IAM outages and unknown results, proxy/NAT limiting, concurrent Watch reconnects, rolling upgrades/shutdown interruption, rollback readability, and capacity pressure. Record version, environment, steps, and results per scenario. Unexecuted cases remain pending; do not claim production SLA compliance.
