# ebs-gateway Functional Specification

[Chinese](../../zh/specifications/ebs-gateway.md) | English

## 1. Overview

### 1.1 Purpose

Gateway exposes login, credential management, resource access and Job watches to external clients. For each request it identifies the caller, checks project access, ownership and writable fields, then handles the operation locally or forwards it to API Server.

### 1.2 Scope

This specification covers login, credentials and public resource interfaces under `ebs/v1` and `iam.ebs/v1`. Consult the deployed OpenAPI definition for exact paths.

| Caller | Task | Success criteria |
| --- | --- | --- |
| Visitor | Browse projects, build progress, Jobs and history | Public reads without credentials, no watches or resource writes |
| Project member | Manage projects, start builds, monitor and abort Jobs | Access according to owner or builder role in the target project |
| Ops, Admin | Manage configuration, scripts and nodes. Admin also manages accounts. | System roles govern administration. Project actions still require membership. |
| Runner | Register, retrieve assignments and report results | Only own Runner routes and status writes to assigned Jobs |
| Service | Update projects and start or abort builds under grants | Both project scope and permission must match |

### 1.3 Terms and definitions

| Term | Description |
| --- | --- |
| JWT / PAT | Login token or personal access token. JWT-only actions are marked explicitly. |
| owner / builder | Project owner and builder roles evaluated separately from system roles |
| Runner / Service | Machine identities for execution nodes and automation services |
| Watch | Continuous resource change events over one HTTP connection |

### 1.4 Responsibilities and boundaries

API Server owns comprehensive validation, version conflicts, quotas and persistence. Controllers dispatch Jobs, advance builds and clean resources. Dedicated services handle artifacts and Git content. Clients verify final state after Gateway accepts creation or abort.

## 2. Functional architecture

### 2.1 Functional areas

Gateway identifies and authorizes users or machines before handling requests locally or forwarding to API Server. Queries return objects or streams. Writes return operation results.

### 2.2 Feature catalog

Feature IDs combine component, area and sequence, for example `GW-AUTH-001`. They remain independent of section order. Support reflects current implementation. See Section 8 for deployment acceptance.

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [GW-AUTH-001](#gw-auth-001) | Identity management | Local registration and login | Supported |
| [GW-AUTH-002](#gw-auth-002) | Identity management | OAuth login and registration | Supported |
| [GW-AUTH-003](#gw-auth-003) | Identity management | Personal credentials and passwords | Supported |
| [GW-AUTH-004](#gw-auth-004) | Identity management | Machine accounts and token exchange | Supported |
| [GW-PROJECT-001](#gw-project-001) | Projects and builds | Query public resources | Supported |
| [GW-PROJECT-002](#gw-project-002) | Projects and builds | Manage projects and operate builds | Supported |
| [GW-PROJECT-003](#gw-project-003) | Projects and builds | Service automation | Supported |
| [GW-RUNNER-001](#gw-runner-001) | Execution nodes | Register and maintain Runners | Supported |
| [GW-RUNNER-002](#gw-runner-002) | Execution nodes | Receive assignments and report results | Supported |
| [GW-ADMIN-001](#gw-admin-001) | System administration | Configuration, scripts and service endpoints | Supported |
| [GW-ADMIN-002](#gw-admin-002) | System administration | Manage users and machine accounts | Supported |
| [GW-REQUEST-001](#gw-request-001) | Request processing | Pagination and Job watches | Partial, see Section 5 |
| [GW-REQUEST-002](#gw-request-002) | Request processing | Protect writable fields | Supported |
| [GW-REQUEST-003](#gw-request-003) | Request processing | Report errors and retry | Supported |
| [GW-OPS-001](#gw-ops-001) | Operations and reliability | Probes and API discovery | Supported |
| [GW-OPS-002](#gw-ops-002) | Operations and reliability | Rate limiting and auditing | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| API Server | Resource access, ownership and account checks | Reject dependent requests without relying on stale grants |
| Built-in IAM | User and machine authentication and credentials | Login and related credential operations unavailable |
| OAuth provider | External login | Affected login flow fails |

## 3. Functional requirements

EBS resource paths below are relative to `/apis/ebs/v1`. In tables `P` represents `/projects/{project}`. Replace path parameters in braces. Tables include only operations exposed through Gateway.

### 3.1 Identity management

<a id="gw-auth-001"></a>

#### 3.1.1 Local registration and login

| Property | Specification |
| --- | --- |
| Feature ID | `GW-AUTH-001` |
| Actors | Users |
| Trigger | Select local authentication and register or log in |
| Preconditions | Local authentication enabled for registration or login. Provider discovery is public. |
| Inputs | Username, password and optional registration profile |
| Outputs and postconditions | Create ordinary user or issue login JWT |
| Error handling | Reject both operations without creating accounts when disabled |
| Acceptance criteria | [GW-AC-016](#gw-ac-016) |

**Business rules**

| Action | Inputs and prerequisites | Observable outcome |
| --- | --- | --- |
| `GET /auth/providers` | No login required | Available login methods in this deployment |
| `POST /auth/register` | Local authentication enabled, username, password and permitted profile | 201 with username. DNS label username up to 63 bytes and password of 12–128 bytes. |
| `POST /auth/login` | Local username and password | Success returns `token`, `tokenType=Bearer` and `expiresIn=86400`. Bad credentials return 401. Disabled local authentication returns 403 for registration and login. |

<a id="gw-auth-002"></a>

#### 3.1.2 OAuth login and registration

| Property | Specification |
| --- | --- |
| Feature ID | `GW-AUTH-002` |
| Actors | Browser users |
| Trigger | Choose external login and return authorization result |
| Preconditions | Configured provider selected |
| Inputs | Provider ID, authorization outcome and browser context |
| Outputs and postconditions | Login result or profile and identifiers for first registration |
| Error handling | Stop on context mismatch without issuing token |
| Acceptance criteria | [GW-AC-002](#gw-ac-002), [GW-AC-017](#gw-ac-017) |

**Business rules**

| Action | Inputs and prerequisites | Observable outcome |
| --- | --- | --- |
| `GET /auth/oauth/{provider}/login` | Configured provider | Create browser-bound context and redirect to provider with 302 |
| `POST /auth/oauth/{provider}/callback` | Frontend submits authorization result and state with login Cookie | Existing account signs in. Initial registration returns `registrationRequired=true`, `registrationID`, `expiresAt` and `profile`. |
| `POST /auth/oauth/register` | Same browser submits registration identifier and profile | Validate context, create account and sign in. Reject mismatched identifiers. |

OAuth callbacks require state and exactly one of code or error. Cancellation returns 400 and `OAuthCancelled`. Stop before exchanging identity if browser binding fails.

<a id="gw-auth-003"></a>

#### 3.1.3 Personal credentials and passwords

| Property | Specification |
| --- | --- |
| Feature ID | `GW-AUTH-003` |
| Actors | Users and CLI clients |
| Trigger | Check identity, manage credentials or change own password |
| Preconditions | Authenticated. Password changes and PAT creation require the user's login JWT. |
| Inputs | Credential ID, lifetime or current and new passwords |
| Outputs and postconditions | Credential summaries, one-time plaintext or confirmation |
| Error handling | Reject expired credentials and unauthorized actions |
| Acceptance criteria | [GW-AC-003](#gw-ac-003) |

**Business rules**

Submit login JWTs and personal access tokens (PATs) via `Authorization: Bearer <credential>`. PATs use current account permissions and cannot perform login-JWT-only operations.

| Action | Admission conditions | Result |
| --- | --- | --- |
| `POST /auth/check` | Valid user JWT, PAT, Runner or Service token with empty body | Current identity. Successful verification alone grants no project access. |
| `PUT /auth/users/{name}/password` | Own login JWT, current password `currentPassword` and new password `newPassword` | 204 on success. No changes for other users. |
| `POST /auth/credentials` | Own login JWT | Create a personal credential. Save plaintext from the 201 response. |
| `GET /auth/credentials` | Own login JWT or PAT | List own credential summaries without previously issued secrets |
| `DELETE /auth/credentials/{id}` | Own login JWT or PAT | Revoke own credential with 204. Subsequent authentication with it fails. |

Each JWT use checks account existence, enabled state and unchanged system role since issuance. IAM verifies PATs. Existing watches do not continuously reauthenticate. Reconnection checks permissions again.

<a id="gw-auth-004"></a>

#### 3.1.4 Machine accounts and token exchange

| Property | Specification |
| --- | --- |
| Feature ID | `GW-AUTH-004` |
| Actors | Admin, Runner, Service |
| Trigger | Register machine account or exchange credentials |
| Preconditions | Admin registers accounts. Exchange requires existing credentials. |
| Inputs | Account type, Basic credentials and Runner node name if applicable |
| Outputs and postconditions | Time-limited token for the machine type |
| Error handling | Deny issuance on type mismatch |
| Acceptance criteria | [GW-AC-007](#gw-ac-007), [GW-AC-018](#gw-ac-018) |

**Business rules**

Admin creates accounts via `POST /auth/machineaccounts`. Machines present HTTP Basic to `POST /auth/machine-token`. Runner submits a `runner` name and Service an empty object. Success includes `accessToken`, `tokenType` and `expiresIn` in seconds. Machine token lifetime ranges from 300 to 86400 seconds.

- Runner tokens bind to the requested name. Gateway checks signature and expiry without rereading the account on every request. Issued tokens may survive account deletion until expiry.
- Service token requests read current account and grants every time. Deleted accounts, changed types or revoked permissions prevent further use of affected operations.
- Machines never inherit same-name user privileges. Public requests bearing machine tokens remain subject to machine rules.

### 3.2 Projects and builds

<a id="gw-project-001"></a>

#### 3.2.1 Query public resources

| Property | Specification |
| --- | --- |
| Feature ID | `GW-PROJECT-001` |
| Actors | Visitors and authenticated users |
| Trigger | Browse projects and related resources |
| Preconditions | Resource exists and ordinary GET permits anonymous access |
| Inputs | Project, resource name and filters |
| Outputs and postconditions | Public object, list or status |
| Error handling | Invalid credentials cannot fall back to anonymous access |
| Acceptance criteria | [GW-AC-001](#gw-ac-001) |

**Business rules**

| Resource | GET routes for visitors and users | Response |
| --- | --- | --- |
| Projects | `/projects`, `P` | List, configuration and metadata |
| Builds | `P/builds`, `P/builds/{name}`, `P/builds/{name}/status` | Requests, phases and outcomes |
| Jobs | `P/jobs`, `P/jobs/{name}`, `P/jobs/{name}/status` | Current execution tasks and status |
| Historical Jobs | `P/oldjobs`, `P/oldjobs/{name}` | Archived tasks without separate status route |
| Snapshots, build details, graphs and intermediate repositories | For `snapshots`, `buildinfos`, `buildgraphs` and `rpmrepos` expose `P/{resource}`, `P/{resource}/{name}` and `P/{resource}/{name}/status` | Pinned sources, package results, graph nodes, repositories and release state |

Public GET may omit credentials. Invalid Bearer tokens return 401. Project resources require named project paths. Gateway excludes native global lists such as cross-project Jobs or Builds.

<a id="gw-project-002"></a>

#### 3.2.2 Manage projects and operate builds

| Property | Specification |
| --- | --- |
| Feature ID | `GW-PROJECT-002` |
| Actors | Users and project members |
| Trigger | Create or update projects and operate Builds and Jobs |
| Preconditions | Signed in with current membership checks for existing projects |
| Inputs | Project object, target project and Build or Job action |
| Outputs and postconditions | Project change or accepted build or task operation |
| Error handling | 403 on denial without changing stored roles |
| Acceptance criteria | [GW-AC-004](#gw-ac-004), [GW-AC-005](#gw-ac-005), [GW-AC-006](#gw-ac-006), [GW-AC-008](#gw-ac-008), [GW-AC-013](#gw-ac-013) |

**Business rules**

Apply the [permission matrix](#gw-roles) to project operations.

1. Gateway records the creator as owner. Ordinary users can create only personal projects. Multiple owners are allowed. Each uses one project quota slot. Builders use none.
2. Use stored membership before applying changes. Callers cannot grant themselves ownership in the same request to authorize an update. Verify target users and roles and retain a valid owner.
3. Setting build purpose labels or the artifact instance requires Ops or Admin plus ownership for updates. Replacing entire label or annotation maps cannot bypass protection.
4. Project deletion and status, Build body and status updates and Job creation and deletion are unavailable. Users cannot directly write Job status.

<a id="gw-project-003"></a>

#### 3.2.3 Service automation

| Property | Specification |
| --- | --- |
| Feature ID | `GW-PROJECT-003` |
| Actors | Service |
| Trigger | Automation submits writes to authorized projects |
| Preconditions | Active Service account with current project and action grants |
| Inputs | Service token, project name, write content or build name |
| Outputs and postconditions | Forward authorized actions only |
| Error handling | 403 when either grant dimension fails |
| Acceptance criteria | [GW-AC-007](#gw-ac-007) |

**Business rules**

`projects` accepts exact project names or `["*"]` alone covering existing and future projects. Each operation also requires its corresponding permission.

| Permissions | Permitted operation | Boundary |
| --- | --- | --- |
| `projects:update` | `PUT/PATCH P` | Update existing projects without altering protected membership, build purpose or artifact instance |
| `builds:create` | `POST P/builds` | Create builds only without implicit abort permission |
| `builds:abort` | `POST P/builds/{name}/abort` | Abort builds in authorized projects regardless of creator |

Either grant list empty allows token exchange and identity checks only. These permissions never authorize project reads, build deletion, individual Job aborts or watches.

### 3.3 Execution nodes

<a id="gw-runner-001"></a>

#### 3.3.1 Register and maintain Runners

| Property | Specification |
| --- | --- |
| Feature ID | `GW-RUNNER-001` |
| Actors | Runner, Ops, Admin |
| Trigger | Node startup or operator maintenance |
| Preconditions | Runner for registration, Ops or Admin for maintenance |
| Inputs | Name, instance ID, type, architecture and status |
| Outputs and postconditions | Register or update node and return object or deletion outcome |
| Error handling | 409 for duplicate names without overwriting another instance |
| Acceptance criteria | [GW-AC-019](#gw-ac-019) |

**Business rules**

| Action | Runner | Ops, Admin |
| --- | --- | --- |
| `GET /runners` | Listing prohibited | Allowed |
| `POST /runners` | Self-registration only | No delegated registration |
| `GET/PUT/PATCH /runners/{runner}` | Own node with field restrictions | Manage existing nodes |
| `DELETE /runners/{runner}` | Prohibited | Allowed |
| `GET /runners/{runner}/status` | No separate read. Own primary object readable. | Allowed |
| `PUT/PATCH /runners/{runner}/status` | Own node only | Allowed |

At registration `metadata.name` must match the token subject. Permit instance ID, type, architecture, capability labels and initial taints. Reject preset status, scheduling disablement and server metadata. On 409 read the existing node and compare instance ID before acting.

Self-updates cover type, architecture and corresponding type, architecture and capability labels only. Runner cannot change its instance ID, taints, scheduling switch or annotations. Ops and Admin manage scheduling and taints.

<a id="gw-runner-002"></a>

#### 3.3.2 Receive assignments and report results

| Property | Specification |
| --- | --- |
| Feature ID | `GW-RUNNER-002` |
| Actors | Runner |
| Trigger | Retrieve assignments or report progress |
| Preconditions | Valid Runner token and named Job assigned here |
| Inputs | Node name, Job name and status patch |
| Outputs and postconditions | Own Jobs or updated Job status |
| Error handling | Reject reports from previous node after reassignment |
| Acceptance criteria | [GW-AC-009](#gw-ac-009), [GW-AC-020](#gw-ac-020) |

**Business rules**

1. Runner lists or watches its Jobs via `GET /runners/{runner}/jobs`. Other Runners and users cannot access this path.
2. Read assigned Jobs via `GET P/jobs/{name}`. Gateway verifies stored `status.runner` independently of assignment claims in the body.
3. Report results via `PATCH P/jobs/{name}/status`. Only `phase`, `stage`, `result`, `resourceUsage`, `startTime`, `endTime` and `message` may change. Reject changes to assignment, metadata or spec.
4. Runner cannot read project Job lists, history or separate named status endpoints. Reject subsequent reports from previous owners after reassignment.

### 3.4 System administration

<a id="gw-admin-001"></a>

#### 3.4.1 Configuration, scripts and service endpoints

| Property | Specification |
| --- | --- |
| Feature ID | `GW-ADMIN-001` |
| Actors | Users, operators and Runner |
| Trigger | Read targets or endpoints or manage configuration and scripts |
| Preconditions | Access to target configuration or its public projection |
| Inputs | Configuration name, script content or endpoint query |
| Outputs and postconditions | Resource, write outcome or field-limited view |
| Error handling | Reject incomplete projections when configuration unavailable |
| Acceptance criteria | [GW-AC-012](#gw-ac-012), [GW-AC-022](#gw-ac-022) |

**Business rules**

| Path | Read | Create, change or delete |
| --- | --- | --- |
| `/configs`, `/configs/{name}` | Ops, Admin | Ops and Admin. Built-in `build-target`, `build-resource` and `services` cannot be deleted. |
| `/scripts`, `/scripts/{name}` | Authenticated users and Runner | Ops and Admin only |
| `/build-targets` | Authenticated users. Return `items[].distro` and `items[].arches` sorted by distribution and architecture name. | Unavailable |
| `/service-endpoints` | Runner only. Return the addresses of `artifactManagers` instances and `gitServer` through `runnerInternalURL` and `runnerExternalURL`. | Unavailable |

Config and Script support GET and POST on collections and GET, PUT, PATCH and DELETE on named objects. The last two projections support GET only without exposing complete configuration. `service-endpoints` accepts no query parameters and prohibits caching. Return 503 for unreadable or unparseable dependencies.

<a id="gw-admin-002"></a>

#### 3.4.2 Manage users and machine accounts

| Property | Specification |
| --- | --- |
| Feature ID | `GW-ADMIN-002` |
| Actors | Admin |
| Trigger | Read, change or remove accounts |
| Preconditions | Admin, with login JWT for user changes |
| Inputs | Account, profile, quota or machine grants |
| Outputs and postconditions | Public account fields or operation result |
| Error handling | Protect administrator accounts from deletion and all updates except quotas |
| Acceptance criteria | [GW-AC-014](#gw-ac-014) |

**Business rules**

Only Admin may use IAM paths under `/apis/iam.ebs/v1`. Create users and machines through Section 3.1 registration routes.

| Resource | Action | Limits |
| --- | --- | --- |
| `/users`, `/users/{name}` | GET collection or user. PUT, PATCH and DELETE named users. | Updates require Admin login JWT. Editable non-admin spec fields are `enabled`, `scopes`, `displayName`, `email` and `quota`. Administrators allow only `spec.quota` and cannot be deleted. |
| `/machineaccounts`, `/machineaccounts/{name}` | GET collection or account. PUT, PATCH and DELETE named accounts. | Manage token lifetime and Service scope and permissions. API Server validates complete objects. |

### 3.5 Request processing

<a id="gw-request-001"></a>

#### 3.5.1 Pagination and Job watches

| Property | Specification |
| --- | --- |
| Feature ID | `GW-REQUEST-001` |
| Actors | List and watch clients |
| Trigger | Retrieve pages or ongoing Job events |
| Preconditions | Exposed collection and appropriate watch permissions |
| Inputs | Query parameters, continuation or resource version |
| Outputs and postconditions | Resource page or Job event stream |
| Error handling | 403 for unsupported watches. Relist expired versions. |
| Acceptance criteria | [GW-AC-008](#gw-ac-008), [GW-AC-010](#gw-ac-010), [GW-AC-011](#gw-ac-011), [GW-AC-020](#gw-ac-020) |

**Business rules**

| Scenario | Rule | Client behavior |
| --- | --- | --- |
| Ordinary project and project-scoped lists | `limit` accepts 1–100. Missing, repeated, invalid or out-of-range values become 100. | Continue with returned `continue` preserving filters and ordering |
| Project Job list | Supports `sortBy=-status.startTime` sorted by API Server before pagination | Display descending start times. This ordering excludes watches. |
| Project Job watch | Owner and builder only. Authenticate visitors first. Nonmembers receive 403. | Track resource version and reauthenticate and resume after disconnect |
| Runner assignment list and watch | Name must match caller. One active watch per Runner per Gateway replica. | Duplicate returns 429 and `Retry-After: 5`. Disconnect frees the slot. |
| Other registered business routes | Watch unsupported | 403 when watch enabled |

Runner assignment queries reject duplicate parameters. Gateway permits `watch`, `allowWatchBookmarks` (lowercase true or false), `timeoutSeconds` (1–300), `limit` (1–500), `resourceVersionMatch` (Exact or NotOlderThan), `resourceVersion`, `continue`, `labelSelector`, `includeFields` and `excludeFields`. Extra or out-of-range parameters return 403. Caller-supplied `fieldSelector` is prohibited.

**End-to-end constraint** The dedicated API Server route rejects `limit`, `continue`, `resourceVersionMatch` and `labelSelector` with 400. Field projection applies only to ordinary reads.

Gateway streams watch events and cancels upstream requests on disconnect. On 410 relist and start watching from the new version. Each new connection rechecks credentials and permissions.

<a id="gw-request-002"></a>

#### 3.5.2 Protect writable fields

| Property | Specification |
| --- | --- |
| Feature ID | `GW-REQUEST-002` |
| Actors | Authorized writers |
| Trigger | PUT or PATCH a protected resource |
| Preconditions | Readable target and update permission |
| Inputs | Path, media type and object or patch |
| Outputs and postconditions | Submit validated candidate |
| Error handling | Parsing or authorization failure prevents submission |
| Acceptance criteria | [GW-AC-009](#gw-ac-009), [GW-AC-013](#gw-ac-013), [GW-AC-023](#gw-ac-023) |

**Business rules**

Apply these checks when Gateway compares before and after states for project updates, user updates, Runner primary fields and Job status reports.

1. Read current object and parse PUT or apply PATCH to produce a complete candidate. PUT uses `application/json`. PATCH supports `application/merge-patch+json` and `application/json-patch+json`.
2. Compare identity, server metadata and writable fields. Parent deletion, map replacement and JSON Patch move and copy obey the same rules.
3. Send validated candidate to API Server via PUT. On version conflict reread and review changes. Upstream handles formatting and business validation on pass-through routes.
4. Locally parsed resource writes and generated candidates default to 1 MiB maximum, configurable via `--max-request-body-bytes`. Streaming proxy requests have separate limits.

<a id="gw-request-003"></a>

#### 3.5.3 Report errors and retry

| Property | Specification |
| --- | --- |
| Feature ID | `GW-REQUEST-003` |
| Actors | All business clients |
| Trigger | Handle failed response or interruption |
| Preconditions | Rejection, proxy failure or uncertain result |
| Inputs | Request context and upstream outcome |
| Outputs and postconditions | Corresponding status and available error details |
| Error handling | Check resource before retrying uncertain writes |
| Acceptance criteria | [GW-AC-015](#gw-ac-015), [GW-AC-020](#gw-ac-020), [GW-AC-023](#gw-ac-023) |

**Business rules**

Use Section 6 for invalid input, denial, conflict and dependency errors. A disconnect without response does not establish that a write failed.

### 3.6 Operations and reliability

<a id="gw-ops-001"></a>

#### 3.6.1 Probes and API discovery

| Property | Specification |
| --- | --- |
| Feature ID | `GW-OPS-001` |
| Actors | Operators and API consumers |
| Trigger | Probe local service or discover public API |
| Preconditions | Gateway accepting requests |
| Inputs | Health or public documentation path |
| Outputs and postconditions | Health response or static interface definition |
| Error handling | Local probes can succeed during upstream outages |
| Acceptance criteria | [GW-AC-015](#gw-ac-015) |

**Business rules**

- `GET /healthz` returns 200 and `ok` while serving, bypassing business authentication, throttling and auditing. It checks neither IAM nor OAuth providers nor API Server.
- `GET /openapi.json` returns the bundled public definition with `Cache-Control: no-cache`. Every identity sees the same document. Invalid tokens do not trigger business authentication here.
- Proxy response headers have a 30-second deadline without limiting established streams. Shutdown drains requests for up to 15 seconds. Long-lived clients must reconnect.

<a id="gw-ops-002"></a>

#### 3.6.2 Rate limiting and auditing

| Property | Specification |
| --- | --- |
| Feature ID | `GW-OPS-002` |
| Actors | Operators and business clients |
| Trigger | Business request arrives and completes |
| Preconditions | Request enters business processing |
| Inputs | Source IP, principal, operation and result |
| Outputs and postconditions | Admit or reject by quota and audit outcome |
| Error handling | 429 with retry interval on exhaustion |
| Acceptance criteria | [GW-AC-010](#gw-ac-010), [GW-AC-015](#gw-ac-015), [GW-AC-021](#gw-ac-021) |

**Business rules**

- Default rate is 100 requests per second with burst 200. Key anonymous traffic by IP and authenticated traffic by identity type, subject and IP. JWT and PAT for one user and IP share quota. Authentication failures do not consume it.
- General throttling returns 429 and `Retry-After: 1`. Login, OAuth and Runner watches have dedicated limits. Counts apply per replica. Proxies or NAT may cause callers to share an IP.
- Audit completed business requests using Section 7 fields.
- Strip external Authorization, Proxy-Authorization and client-supplied forwarding origin headers. Prevent clients from bypassing Gateway to reach internal API Server. Deny requests if user or Service authorization dependencies fail.

## 4. Interface specification

### 4.1 External interfaces

| Endpoint | Callers | Contract |
| --- | --- | --- |
| `/auth` | Users, machines and browsers | Registration, login, token exchange and verification as specified under identity management |
| `/apis/ebs/v1` | Users, Runner and Service | Only Section 3 resources and operations, authorized by project and ownership |
| `/apis/iam.ebs/v1` | Admin | Manage existing accounts. Create through registration. |
| `/healthz`, `/openapi.json` | Probes and API users | Public GET. Documentation covers 50 path templates and 77 operations in addition to these two local routes. |

### 4.2 Internal interfaces

Gateway sends resources to API Server and verifies credentials and registers users and machine accounts via `/internal/iam/v1`. Deployment selects OAuth providers. Gateway redirects browsers and frontend submits callback data. Clients never call internal IAM directly.

### 4.3 Interface constraints

Use Bearer credentials except for HTTP Basic machine exchanges. Read `token` for user login and `accessToken` for machine exchange. Verify accepted builds and aborts through named resources or status.

## 5. Capabilities and limits

### 5.1 Supported features

| Capability | Support | Boundary |
| --- | --- | --- |
| Public queries and authorized writes | Supported | Explicit routes only |
| Job watches | Partial | Project Jobs and Runner's own assignments only |
| Runner task pagination | Unsupported | Gateway accepts some parameters rejected by the dedicated upstream route |
| Cluster-wide throttling and dependency readiness | Unsupported | Replica-local limits and local health only |

### 5.2 Capacity and limits

| Item | Current value | Scope |
| --- | --- | --- |
| Local password | 12–128 bytes | Registration and password changes |
| Login JWT | 86400 seconds | Local login |
| Machine token | 300–86400 seconds | Account setting |
| Ordinary project and scoped lists | 1–100 per page | Default 100 on missing or invalid input |
| Active Runner watches | 1 per node per replica | Explicit timeoutSeconds from 1 to 300 seconds |
| Local resource writes | 1 MiB default | Configurable for body and candidate |
| General rate limit | 100 per second with burst 200 by default | Per replica, identity and IP, anonymous by IP |

### 5.3 Compatibility requirements

Use deployed OpenAPI paths and fields. Use only mutually supported parameters on the Runner route. See [API Server watches](ebs-apiserver.md#api-query-003). JWT signing key rotation may require reauthentication.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| HTTP status | Typical cause | Client action |
| --- | --- | --- |
| 400 | Invalid parameters, JSON or patch | Correct request or return to login after OAuth cancellation |
| 401 | Credentials missing, invalid or expired | Reauthenticate without repeating rejected credentials |
| 403 | Disabled account, wrong identity or role, forbidden change or unsupported watch | Check project, identity, target and field permissions |
| 404 | Missing target or authenticated access to unregistered route | Check name and public path. Authentication may run before route rejection. |
| 409 | Existing self-registration or version conflict | Read current identity and version before deciding whether to update |
| 410 | Expired watch version | Relist and watch again |
| 413, 415 | Oversized local write or unsupported media type | Reduce object or use supported Content-Type |
| 422 | API Server rejects content | Correct reported field errors |
| 429 | Request throttled or duplicate Runner watch | Wait according to `Retry-After` and avoid concurrent retries |
| 502, 503 | Proxy, identity or configuration dependency failure | Back off reads. Verify writes before repeating creation or abort. |

Upstream resource errors may also propagate. Evaluate status, response body and current resource together. Error schemas vary by interface.

### 6.2 Recovery behavior

- Log in or exchange again after authentication expires. Recreate revoked PATs.
- Reread target and verify access and version after conflicts. Check target after creation timeout to avoid duplicate builds.
- Reauthenticate after disconnect and resume from processed version. Relist expired versions. Honor delays on 429.

## 7. Security and permissions

### 7.1 Authentication

Public queries, public authentication routes and protected writes have distinct policies. Verify supplied credentials even on public reads. Protect external credential transport and configure internal certificates and network isolation.

<a id="gw-roles"></a>

### 7.2 Permission matrix

Here `P` represents `/projects/{project}` for users only. Except during creation determine roles within the target project. Ops and Admin without membership use the nonmember column.

| Action | Nonmember | builder | owner |
| --- | --- | --- | --- |
| `POST /projects` Create project | Allowed | Allowed | Allowed |
| `PUT/PATCH P` Update configuration, membership and metadata | Denied | Denied | Allowed subject to field restrictions |
| `POST P/builds` Create build | Denied | Allowed | Allowed |
| `POST P/builds/{name}/abort` Abort build | Denied | Allowed | Allowed |
| `DELETE P/builds/{name}` Delete build | Denied | Denied | Allowed subject to resource state |
| `POST P/jobs/{name}/abort` Abort Job | Denied | Allowed | Allowed |
| `GET P/jobs?watch=true` Watch Jobs | Denied | Allowed | Allowed |

Service has only the three explicitly granted writes. Runner operates only within its identity and assignments. System administration rights confer no automatic project membership.

### 7.3 Auditing

On completion record method, path, status, bytes, duration, source IP, subject, request ID, authentication method and applicable credential ID and Service authorization result. Exclude bodies, passwords, tokens, cookies and complete headers.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare isolated p and q. A owns p, B builds in p and administrator D has no membership. Grant S only `builds:create` on p. R1 and R2 have separate identities and p's Job j belongs to R1. Isolate tests changing permissions, credentials or state. Check responses and side effects. Reread after denials to verify protected data.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="gw-ac-001"></a>GW-AC-001 | [GW-PROJECT-001](#gw-project-001) | Read p anonymously then with expired JWT | First returns project, second 401 without business data |
| <a id="gw-ac-002"></a>GW-AC-002 | [GW-AUTH-002](#gw-auth-002) | Submit OAuth state mismatched with login Cookie | 403 without user token |
| <a id="gw-ac-003"></a>GW-AC-003 | [GW-AUTH-003](#gw-auth-003) | A creates PAT with JWT, lists credentials via PAT, tries creating another, revokes then reuses PAT | List succeeds, creation returns 403 and revoked PAT fails authentication |
| <a id="gw-ac-004"></a>GW-AC-004 | [GW-PROJECT-002](#gw-project-002) | A adds another owner and tries removing the last valid owner | Multiple owners allowed. Last remains and membership survives rejection. |
| <a id="gw-ac-005"></a>GW-AC-005 | [GW-PROJECT-002](#gw-project-002) | B creates valid Build then tries deleting it or editing project | Creation succeeds, others return 403. A can delete when eligible. |
| <a id="gw-ac-006"></a>GW-AC-006 | [GW-PROJECT-002](#gw-project-002) | D patches self into p as owner | 403 with membership unchanged |
| <a id="gw-ac-007"></a>GW-AC-007 | [GW-AUTH-004](#gw-auth-004), [GW-PROJECT-003](#gw-project-003) | S creates in p then attempts abort, access to q and read of p | Only creation allowed. Revocation prevents further creation with same token. |
| <a id="gw-ac-008"></a>GW-AC-008 | [GW-PROJECT-002](#gw-project-002), [GW-REQUEST-001](#gw-request-001) | Visitor, D and B watch p Jobs | 401, 403 and events respectively |
| <a id="gw-ac-009"></a>GW-AC-009 | [GW-RUNNER-002](#gw-runner-002), [GW-REQUEST-002](#gw-request-002) | R1 and R2 report valid j status then R1 tries changing `status.runner` | Only R1's valid report passes. Others receive 403. Assignment unchanged. |
| <a id="gw-ac-010"></a>GW-AC-010 | [GW-REQUEST-001](#gw-request-001), [GW-OPS-002](#gw-ops-002) | Open two R1 watches on one replica, close first and reconnect | Second receives 429 with 5-second delay. Slot reusable after disconnect. |
| <a id="gw-ac-011"></a>GW-AC-011 | [GW-REQUEST-001](#gw-request-001) | Use `limit=500` on project Job list and `limit=501` on Runner list | First forwarded as 100, second returns 403 |
| <a id="gw-ac-012"></a>GW-AC-012 | [GW-ADMIN-001](#gw-admin-001) | User reads targets and Config, Runner reads addresses, Ops deletes built-in Config | User sees targets only, Runner gets limited addresses and deletion fails |
| <a id="gw-ac-013"></a>GW-AC-013 | [GW-PROJECT-002](#gw-project-002), [GW-REQUEST-002](#gw-request-002) | A without Ops or Admin removes existing build purpose label via Merge Patch then JSON Patch | Both denied and label preserved |
| <a id="gw-ac-014"></a>GW-AC-014 | [GW-ADMIN-002](#gw-admin-002) | Admin changes admin quota via PAT then login JWT and attempts administrator deletion | Only JWT permits valid quota update. Deletion denied. |
| <a id="gw-ac-015"></a>GW-AC-015 | [GW-REQUEST-003](#gw-request-003), [GW-OPS-001](#gw-ops-001), [GW-OPS-002](#gw-ops-002) | Isolate API Server and request probe, documentation and user-dependent resource | First two available. Verification returns 503 without raw credentials in audit. |
| <a id="gw-ac-016"></a>GW-AC-016 | [GW-AUTH-001](#gw-auth-001) | Enable local authentication, register and try correct and incorrect passwords | 201 on registration, Bearer token for correct password and 401 otherwise |
| <a id="gw-ac-017"></a>GW-AC-017 | [GW-AUTH-002](#gw-auth-002) | Complete first OAuth registration in original browser with valid identifier and profile | Registration prompt then login. Same identity never creates duplicate users. |
| <a id="gw-ac-018"></a>GW-AC-018 | [GW-AUTH-004](#gw-auth-004) | Request R1 token with Runner credentials then use same runner parameter with Service credentials | Bound R1 token then 400 |
| <a id="gw-ac-019"></a>GW-AC-019 | [GW-RUNNER-001](#gw-runner-001) | R1 registers self then tries registering R2 or changing own scheduling switch | Only registration succeeds. Scheduling unchanged. |
| <a id="gw-ac-020"></a>GW-AC-020 | [GW-RUNNER-002](#gw-runner-002), [GW-REQUEST-001](#gw-request-001), [GW-REQUEST-003](#gw-request-003) | R1 lists assignments with limit=20 then without limit | Gateway accepts first but API Server returns 400. Second lists assignments. |
| <a id="gw-ac-021"></a>GW-AC-021 | [GW-OPS-002](#gw-ops-002) | Exhaust one replica's quota from one user and IP then switch immediately to that user's PAT | 429 with Retry-After. Audit identifies subject without plaintext secret. |
| <a id="gw-ac-022"></a>GW-AC-022 | [GW-ADMIN-001](#gw-admin-001) | Runner reads then edits script | Read succeeds. Edit returns 403 with version unchanged. |
| <a id="gw-ac-023"></a>GW-AC-023 | [GW-REQUEST-002](#gw-request-002), [GW-REQUEST-003](#gw-request-003) | Send unsupported PATCH media type to writable project | 415 without project changes |

## 9. References

- [API Server functional specification](ebs-apiserver.md)
- [Gateway public OpenAPI definition](../../../backend/ebs-gateway/internal/openapi/openapi.json)
- [Access control](../concepts/access-control.md)
- [Gateway design](../design/ebs-gateway.md)
- [Resource model](../design/data-models.md)
- [API Server design](../design/ebs-apiserver.md)

Regression test locations

- [Gateway routing tests](../../../backend/ebs-gateway/internal/gateway/router_test.go)
- [Authorization policy tests](../../../backend/ebs-gateway/internal/policy/)
- [Authentication tests](../../../backend/ebs-gateway/internal/auth/)
- [OAuth tests](../../../backend/ebs-gateway/internal/oauth/)
- [Middleware tests](../../../backend/ebs-gateway/internal/middleware/)
