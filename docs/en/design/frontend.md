# EulerMaker Frontend Design

[中文](../../zh/design/frontend.md) | English

## 1. Document status

This document covers the initial Web console scope, architecture, pages, permissions, API integration, live logs, security boundaries, deployment, and acceptance criteria. It describes current page and API behavior separately from performance targets, testing goals, and outstanding work. Resource access follows the current `ebs/v1`, `iam.ebs/v1`, Gateway, and Artifact Manager contracts. The authoritative field definitions are in [`api/ebs/v1`](../../../api/ebs/v1) and [`api/iam/v1`](../../../api/iam/v1).

Operators can edit distribution, architecture, and image mappings. Each Project selects one distribution. Build targets select only the architecture. Options come from Gateway's `/apis/ebs/v1/build-targets` projection. The UI preserves obsolete values on existing Projects. See [build configuration](data-models~config.md#26-frontend-and-ebsctl). The UI consistently labels Project `distro` as “Distribution”. Operations also provides global Script management. See [Script design](data-models~script.md) for execution coverage.

After login and permission checks, opening a Project creation, architecture editing, or build form loads the target projection on demand. Reopening refreshes it. Concurrent loads share a request. Browsing Projects and importing YAML skip option loading. Apiserver validates imported targets.

Section 5.10 describes the API documentation page. Gateway defines the publication contract.

Community OAuth/OIDC login, first-login registration completion, and callbacks are implemented. Basic registration and login have been verified. Security and failure cases still need acceptance testing. Existing accounts cannot be linked. See [OAuth login](ebs-gateway.md#oauth-login). The login page queries `/auth/providers` to select local password or community login. A failed query leaves the password form closed. Community mode hides local registration and password changes. Business APIs use Bearer tokens with the JWT in sessionStorage.

The proxy must match `/auth/callback` and `/auth/register` exactly and serve the SPA. Forward other `/auth/` requests to Gateway. The callback page reads code/state, immediately removes them from the URL, and submits them to Gateway by same-origin POST. Callback and registration submissions must include the encrypted HttpOnly cookie, so the usual `credentials: omit` setting cannot apply. Store the JWT directly from a successful callback/register response in sessionStorage without another exchange. If registration is incomplete, save registrationID, expiresAt, and profile from the callback. On refresh, restore these and the draft from sessionStorage. Missing or expired information requires a new login because there is no server recovery API. Follow [OAuth frontend interaction](ebs-gateway.md#4347-frontend-interaction) for read-only confirmation of uncertain outcomes. Locking the form only controls user interaction. IAM still enforces uniqueness under concurrency.

---

## 2. Background and goals

The console organizes Kubernetes-style resources such as Project, Snapshot, Build, BuildInfo, RpmRepo, Config, Job, and Runner into a build workflow for community users, maintainers, and operators. It incorporates authentication, Project authorization, downloads, and live logs.

Initial goals include the following.

- Anonymous users can browse Projects and public build resources.
- Registered users can create Projects, manage Projects according to membership, and start builds.
- Ops can manage Projects and start builds according to membership, manage Config and Script, inspect Runner status, and evict or reinstate Runners.
- Admin can manage ordinary Users and MachineAccounts and has system-level resource capabilities.
- The capability model derives available functions from user permissions and Runner identity.
- Users can inspect Builds, Jobs, RPM repositories, and artifacts and follow live Job logs.
- The frontend respects Gateway authentication and authorization and never connects directly to `ebs-apiserver`.
- Centralized API types, queries, and error handling keep request construction out of pages.

The first release excludes the following.

- Arbitrary YAML or JSON resource editing in the browser.
- Generic editors for Job, Runner, or controller-maintained `status`. Runner eviction and reinstatement use controlled actions.
- Pipeline orchestration, approvals, and a notification center.
- Multi-cluster switching.
- Frontend storage of Git, repository, or Runner credentials.
- An AI assistant.

---

## 3. Design principles

### 3.1 Gateway controls resource access

Send all browser EBS and IAM requests to `ebs-gateway`. The frontend, static server, and browser must never hold internal apiserver certificates or use a separate anonymous proxy to bypass Gateway route allowlists, rate limits, auditing, or identity checks.

### 3.2 Backend authorization and frontend capabilities

Use identity and Project labels to explain available actions through navigation, buttons, and hints. Gateway makes the final decision. Decoded JWT payloads support immediate display only and cannot establish authorization.

### 3.3 Resource model

Server resources determine page state. After creating, changing, or aborting a resource, reread affected resources. Leave controller transitions to the server.

### 3.4 Restorable URLs

Store the Project, resource name, tab, search, filters, and page in the route or query so refreshes, shared links, and browser history restore the view.

### 3.5 Load large datasets on demand

Use server pagination and load Project resources per tab. Use field projections, Range, or download endpoints for logs and large objects. Keep full payloads out of Pinia.

### 3.6 Visible failures

Show errors and retries when live requests fail. Never silently substitute mock data. Only development or explicit demo mode may enable samples, with a persistent demo indicator.

---

## 4. Users and permissions

### 4.1 Identities

| Identity | Type | Scope | Console access |
| --- | --- | --- | --- |
| Anonymous | None | None | Browse public Projects, Snapshots, Builds, BuildInfos, RpmRepos, and Jobs |
| Regular user | `user` | `ebs:user` | Create Projects and work on Projects they own or participate in |
| Operator | `user` | `ebs:ops` | Regular Project rights plus Config, Script, and Runner management, including eviction and reinstatement |
| Administrator | `user` | `ebs:admin` | Manage non-admin Users and MachineAccounts and access system-level business resources |

User scopes are mutually exclusive. Interactive login grants exactly one of `ebs:user`, `ebs:ops`, or `ebs:admin`. Gateway policy gives `ebs:ops` regular owner/member rights alongside operational privileges. Runner is a machine identity without user scopes or console login.

### 4.2 Project relationships

The frontend interprets membership from Project labels.

```text
ebs.io/member-user.alice: owner
ebs.io/member-user.bob: builder
ebs.io/member-user.carol: owner
```

List `owner` before `builder` and sort each group by username. Only an `owner` can manage members. Choose a role beside the username. Add, Enter, and direct Save all apply the selection. Reset to `builder` after adding. Disable role changes and removal for the last `owner`. On save, apiserver validates owners and quotas for new owners.

Gateway assigns `owner` to the creator for regular users, Ops, and Admin alike. Membership labels control writes. Projects and related business resources on Gateway's allowlist remain anonymously readable.

### 4.3 Page capabilities

| Capability | Anonymous | User owner | User builder | Ops | Admin |
| --- | --- | --- | --- | --- | --- |
| Browse public resources | Yes | Yes | Yes | Yes | Yes |
| View API documentation | Yes | Yes | Yes | Yes | Yes |
| Create Project | No | Yes | Yes | Yes | Yes |
| Edit Project spec | No | Yes | No | Owner only | Owner only |
| Manage Project members | No | Yes | No | Owned Projects only | Owned Projects only |
| Create or abort Build, abort Job | No | Yes | Yes | Same as regular users | Same as regular users |
| Delete Build | No | Yes | No | Owner only | Owner only |
| Read Config | No | No | No | All, including list | All, including list |
| Modify Config | No | No | No | Yes | Yes |
| View Runner | No | No | No | Yes | Yes |
| Manage Runner | No | No | No | Yes | Yes |
| Manage User/MachineAccount | No | No | No | No | Yes |

Central capability functions such as `canEditProject(identity, project)` control button visibility. Avoid scattered scope comparisons. Honor a server 403 and refresh the resource.

---

## 5. Information architecture

### 5.1 Routes

```text
/                              -> /projects
/login
/register
/projects
/projects/:name                 # tab=overview / builds / config
/operations                    # /runners is an alias
/admin                         -> /admin/users
/admin/users
/admin/machineaccounts
/settings
/api-docs                      # Public read-only API documentation
```

Project tabs organize packages, build history, dependency graphs, and configuration. Selecting a Build shows details on the right. Expand a spec for Jobs and a Job for logs and artifacts. Builds and Jobs have no separate detail routes. Operations manages global Config and Script objects.

### 5.2 Global navigation

- Projects
- API documentation for anonymous and signed-in users
- Operations, including machine management, for Ops and Admin
- Account management for Admin
- Account menu with profile, language, theme, and logout

Collapse navigation into a menu on small screens. Avoid crowding navigation, legal links, and settings into a fixed-width header.

### 5.3 Default entry point

Redirect the root to Projects. There is no separate home page or global monitoring dashboard.

### 5.4 Project list

Each row shows the following.

- `metadata.name`
- `spec.displayName`
- `spec.description`
- `status.phase`
- Owners and the current user's relationship
- Build target summary
- `metadata.creationTimestamp`

Load all Projects of the selected type in pages, then search, filter by distribution, sort, and paginate locally. Relationship filtering queries for the current user's membership label and retains only `owner` or `builder` roles. The distribution header dropdown derives options from `spec.distro`. Initially sort by creation time descending. The Project name header arrows toggle ascending and descending `metadata.name` order. Reset to page one when filters, sort order, or page size changes.

The list provides two creation paths.

- Create Project collects name, display name, description, default Git ref, distribution, and first target architecture. Precheck the name as a DNS label. Gateway assigns the creator as owner for regular users, Ops, and Admin.
- Import YAML accepts a file or pasted single `ebs/v1 Project` manifest. Parse YAML and validate `apiVersion`, `kind`, Project name, distro, and a nonempty `buildArches` string array with unique, nonempty values. Remove `status` and server-managed metadata before submission. This flow only creates Projects.

Both use `POST /apis/ebs/v1/projects`. Anonymous users go to login and return to the list. Keep input in the dialog on 409 conflicts, validation errors, and permission failures. Display errors in the current language.

### 5.5 Project details

Four tabs appear in order. Project details shows package repositories, cumulative spec results, and per-package Job history. Build history shows Builds, running task counts, and details. Dependency graph displays the BuildGraph. Project configuration manages basic settings, build targets, bootstrap repositories, members, and buildPayload. The header shows the default ref and creation time. Store the selection in `tab` for reloads and sharing.

Project summaries and package lists both project `spec.packageURLTemplate`. When merging partial responses at the same resourceVersion, retain previously loaded fields. On version mismatch, reload the full Project. Removing a package deletes only its `packageRepos` entry. Preserve the template and UID/resourceVersion on submission so other packages with omitted URLs still resolve.

Search only package names by case-insensitive substring. Trim surrounding whitespace and show all packages when cleared.

Rows and URL tooltips prefer explicit `url`. Otherwise replace `{name}` in `packageURLTemplate` with the path-segment-encoded package name. Show “—” if neither exists. Keep raw URLs in editors and submissions. Generated addresses are display-only and never apply to bootstrap repositories.

Git ref cells and tooltips show the first full raw value from `commitID`, package `ref`, and Project `defaultRef`, or “—” if absent. Avoid Branch/Tag abbreviations. Edit and save only the raw package value without persisting inherited refs.

The row's Build action requires Project build permission only. Reuse the target picker with `buildType=single` and `packages=[current repository name]` fixed. Create one Build per selected target and switch to history on success. The top-level single-package action still allows multiple repositories.

Only the fixed-repository dialog offers a Git ref field, initially blank on every open. Omit the annotation when blank. Otherwise copy the complete `refs/...` value unchanged into each new Build's `metadata.annotations["ebs.io/git-ref"]`, for example `refs/merge-requests/501/head`. The override applies only to this build. Apiserver validates the ref.

Load `tab=graph` on demand. Filter Builds on the server with `labelSelector=ebs.io/build-type!=single`, requesting only names, build types, and target summaries in pages of 50. Reuse a non-single history selection or default to the first result. Fetch `buildgraphs/{buildName}` in the same Project.

Graph search matches case-insensitive substrings across all direct upstream nodes, the center, and direct downstream nodes, including off-screen nodes. Keep nodes, edges, and center unchanged without another API request. Highlight matches and show the current position and total. Previous/next wrap and scroll into view. Enter/Shift+Enter navigate, Esc clears, and Ctrl+F/Command+F focuses search when focus is inside the graph. Changing the center clears search.

The left node list supports search and pagination. Show every one-hop neighbor of the selected spec in two independently scrolling columns around a fixed center. Vertically center short lists. Draw curves only for visible neighbors and update them during scrolling. Narrow screens allow horizontal scrolling. Arrows point from provider to consumer. Solid lines represent build dependencies and dashed lines installation dependencies. Preserve separate version constraints, mark cycle-breaking nodes, and show self-dependencies separately. Selecting a node resets both scroll positions. Refresh refetches data. Cancel stale requests when changing Builds, Projects, or tabs. Distinguish graphs awaiting creation, empty graphs, and read failures.

Build history uses a paginated list on the left with name, status, type, target, and start time. Users can hide single-package builds. The right pane shows the selected Build and BuildInfo spec states with search, status filtering, and pagination. Expand a spec for Jobs and a Job name for logs and RPM downloads. Authorized users can abort a `Pending`, `Prepared`, or `Processing` Build from its row. Show current status in confirmation and reload history afterward. Stack the list above details on narrow screens.

For each spec, take the repository name from the first segment of its `BuildInfo.status.specResults` key. Read `Snapshot.status.packageRepoStatuses[repoName].commitID` for the same Project and Build name. Show 12 characters with the full value on hover. Load Snapshot and BuildInfo concurrently with `includeFields=status.packageRepoStatuses` to omit Snapshot spec. The icon-only refresh reloads both. Report Snapshot errors separately while keeping build status visible. Clear stale data and cancel requests on Build changes.

Project details defaults to two equal columns with package repositories on the left and cumulative spec results across architectures on the right. Stack them on narrow screens. Clicking a package name opens its history on the right. Closing history restores the previous overview or architecture details, including filters and page.

Package history lists task name, Git ref, Commit ID, architecture, status, and start time, newest first. Use creation time for tasks yet to start. Show the Job's `ebs.io/git-ref` and the first 12 characters of `ebs.io/git-commit` with the full hash on hover. Show “—” for missing annotations and the distribution above the table. Expand a task for RPM downloads and logs. Query Project Jobs using only the `ebs.io/package-name` selector, deriving its value from `PackageRepo.name` per [label conventions](labels.md#7-job-build-ownership-labels). Display the full Project package name. Older Jobs without the label are absent from this history.

Request one server page at a time with `sortBy=-status.startTime` and `limit`. Default to 20 rows with options for 50 or 100. Retain `continue` tokens for visited pages and calculate totals and page counts using `metadata.remainingItemCount`. Collapse tasks and logs on page changes. Restart from page one on package or page-size changes and invalid or expired tokens. Upgrade API Server before the frontend.

Each Project uses one distribution selected through `spec.distro` at creation and shown read-only afterward. Edit the `spec.buildArches` string array using the selected distribution's arches from the target projection. Owners must retain at least one architecture with no empty or duplicate values. PUT the complete Project with its current `resourceVersion`. Preserve dialog input on 409 and prompt for reload and conflict resolution.

For non-single builds, each architecture has a Publish checkbox checked by default on every open. Create one Build per selected target and set its own `Build.spec.publish`. Leave the Project unchanged. Single builds omit the checkbox and `publish` field.

Owners can add, edit, and delete bootstrap repository names and addresses or save an empty list to clear them. Reuse Project PUT, `resourceVersion`, and conflict handling.

The repository download link uses the current Project's `metadata.annotations["ebs.io/artifacts"]`. The default instance uses `/repositories/{project}/`. Numbered instances use prefixed paths such as `/art-02/repositories/{project}/`. Saving annotations updates the link. Historical Jobs retain their own annotations for logs and artifacts. Hide the link and explain unsupported instance names.

Project configuration lists basic settings, architectures, bootstrap repositories, users, annotations, and labels on the left. An independent equal-height panel on the right shows the full `buildPayload`. Package repositories stay under Project details. On narrow screens place the payload below the left panels.

Project configuration and package edits require ownership, including for Ops/Admin. Owners can add, modify, and remove labels. Membership labels are read-only in the label editor and managed through the members panel. Only Ops/Admin owners can change existing Project type and build purpose. Precheck keys, values, and duplicate keys. Gateway enforces permissions. Read the latest Project and verify UID before saving. Merge Patch only changed labels with UID/resourceVersion and null for deletions. Preserve unrelated concurrent changes. Keep drafts and report same-key conflicts. Use the returned Project to update the page.

Owners edit `metadata.annotations` as key/value pairs between user management and labels. Values may be multiline or empty. Only Ops/Admin owners may add, change, or remove `ebs.io/artifacts`. Other owners can still edit other annotations. This key selects the Artifact Manager instance, falling back to default. Existing Jobs retain their instance. Validate key syntax and duplicates, reread the Project, and verify UID and ownership. Merge Patch only changed keys with the latest UID/resourceVersion and null for deletions. Preserve unrelated changes and keep the draft on same-key conflicts or request failure without automatic retry. The server validates the instance.

Project editors can replace the read-only Build payload block with a multiline editor preserving line breaks. Offer Cancel and Save. Reuse Project PUT and conflict handling, keeping drafts on failure.

Export YAML reads the full Project and downloads `<metadata.name>.yaml` with metadata, spec, and status. Import for creation strips status and server-managed metadata.

Project defaults offer Branch or Tag and a name. Package refs also support Commit ID using the same input. Expand Branch and Tag to `refs/heads/<name>` and `refs/tags/<name>` and clear commitID. Commit ID requires a full 40-character lowercase SHA and clears ref. When editing, prefer an existing commitID or split the full ref into type and name. Submit full `refs/...` inputs unchanged. Blank Branch/Tag values inherit the defaultRef fixed in the Snapshot. Maintain name, URL, ref, and commitID in `spec.packageRepos`. Prefer pinned commits in the ref column and query history by label as above.

Build details read BuildInfo `status.specResults`. For this view, group `InstallFailed` under `Succeeded` for counts and filters. It has no separate filter and does not add a failed repository. Keep the backend installation result unchanged and show `message` for package diagnostics. Count PrepareFailed, BuildFailed, and RpmDependsMissing as failures. Display RpmDependsMissing as “Dependencies unmet” and allow filtering. Count and filter ArchUnsupported and Skipped separately. Show Skipped with its triggering seeds. On parse failure display the source key. Only entries with specName can expand Jobs. Derive a deduplicated failed repository list exclusively from PrepareFailed, BuildFailed, and RpmDependsMissing keys. Snapshot, BuildInfo, and RpmRepo are read-only controller resources with no creation actions.

**Cumulative Project results.** Follow configured architecture order. For each architecture independently query the latest undeleted published Build (`ebs.io/target-arch=<arch>`, `status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null`, `limit=1`), then [read BuildResult](ebs-gateway.md#build-result) by name. Open details for that architecture's specs and reuse loaded results on return. Refresh after Build deletion completes. Never replay historical BuildInfo in the browser. Distinguish no publication, no saved result for this version, no specs, and query failure per architecture. Allow independent retries.

Display, filter, and paginate cumulative results by full spec key and status. Count successes, failures, and unsupported architectures separately. Here `InstallFailed` retains its raw status and counts as a failure. Ignore `repository-name/` entries for repository failures before spec discovery. Avoid inferring names from filenames. This Project-only view offers no source Build navigation or Job expansion. History uses the selected Build's BuildInfo for that round's states, diagnostics, and Jobs.

Use structured forms for ordinary Project settings. Where a partial form could lose unknown fields, send Merge Patch with the current `resourceVersion`. On 409 retain the draft, reload the server object, and prompt for comparison before retrying.

Only Project owners can delete terminal Builds. Hide deletion for rows already deleting, under deletion tracking, or missing name, UID, or resourceVersion. Deleting a single Build requires no cross-Build check.

On entering history or changing pages, run an independent check only for architectures with non-single deletion candidates on the current page. Query Builds by Project and architecture with `metadata.deletionTimestamp=null`. Request at most 100 per page and only name, UID, phase, stage, and baseline name. Start from page one with separate pagination tokens. Include single Builds hidden by list filters. Display the list immediately but wait for checks before showing eligible actions.

- Any nonterminal Build blocks all non-single deletions on that architecture.
- A Build referenced by another Build's `status.baseBuildRef.name` cannot be deleted.
- Among published Builds (`Success/publish`), only the latest per architecture is eligible.
- On query failure hide non-single deletion for affected architectures and offer retry. Cancel stale checks on Project, tab, or page changes. API Server makes the final eligibility decision.

Show the rollback Build name from the frozen baseBuildRef. An empty reference warns that publication will be withdrawn and the repository unavailable. A missing reference disables confirmation. Send the original UID/resourceVersion. For 409, map BuildNotLatestPublished, BuildDependency, and BuildTargetBusy in Status.details.causes to stale publication, dependency, and concurrent use respectively. Show the backend explanation as text, including unknown conflicts. Avoid treating every conflict as a version change or automatically retrying with a newer version.

Successful DELETE means acceptance only. Poll by name every five seconds even after leaving the current history page. Report and retry read failures. Confirm deletion only on 404 or a different UID under the same name. Restart pagination from page one to discard stale snapshots and repeat eligibility checks. Stop old tracking updates when leaving the Project or unmounting the page. Resume tracking deleting objects when the list reloads.

### 5.6 Creating Builds

Project details offers full, incremental, single-package, and specified incremental builds. Single-package and specified incremental dialogs provide searchable multi-selection from `Project.spec.packageRepos`. Require at least one package and submit names in `spec.packages`. Full and ordinary incremental builds omit this field. All four dialogs select configured targets, initially all selected. Create one Build per target.

Use the current `BuildSpec` request shape.

```yaml
apiVersion: ebs/v1
kind: Build
metadata:
  name: 0aa1fe2e-7d5d-46d1-9d2d-c31a331c1732
spec:
  buildType: specified
  packages:
    - kernel
  arch: x86_64
```

Submit `arch` without a distribution. History and details display `spec.distro` from the parent Project. Selecting a published repository requires only a Project. Generate `/repositories/{project}/` and let the build workflow append the target arch. No distribution filter applies.

Build Controller copies bootstrap repositories from Project into BuildInfo spec at creation. Show the baseline relationship from the server's `status.baseBuildRef`.

### 5.7 Runner pages

Machine management summarizes total Runners, online Runners (`Online`), active Jobs, CPU, and memory across the full list regardless of search or pagination. Sum reported `status.capacity` including offline and evicted machines. Sum the latest `status.activeJobs` for activity. Offline reports may be stale, so the total can differ from the count of `Job.status.phase=Running`.

One search box accepts combinations such as `name:runner-01 labels:ebs.io/pool=gating`. Unprefixed input searches names. Initially fetch all Runners in batches. Filter and paginate locally with 20, 50, or 100 rows, defaulting to 20. Typing, searching, and paging make no requests. Reset to page one on successful search or page-size change. Refresh and removal preserve the page, clamped to the last available page.

Labels support `key`, `!key`, `=`, `==`, `!=`, `in`, and `notin` with comma-separated conditions. Invalid expressions show an error and preserve the previous filter. Keep completion candidates independent of filtering. Submit an empty search to reset. Refresh or changes reload all Runners, retaining applied filters and updating suggestions.

Names link to `/operations/runners/{name}` (alias `/runners/{name}`), restricted to Ops/Admin. GET one Runner by name. Show basic information, status, capacity and allocatable CPU, memory and other resources, Agent version, labels, annotations, taints, addresses, and Conditions. Allocatable describes scheduling capacity, not current free resources. Show each label pair on one line. Ops/Admin can edit ordinary labels with validation and conflict handling and edit the taints card. Other information is read-only. Support refresh, retry, and empty placeholders. Cancel old requests on navigation and ignore late responses. Back opens `/operations?section=runners` directly.

Runner pages display the following.

- Name, `spec.instanceID`, type, architecture, and unschedulable flag.
- Phase, heartbeat, capacity, and allocatable resources.
- Addresses, operating system, kernel, runtime, and Agent version.
- Labels, taints, and conditions.

Ops and Admin can inspect Runners, edit labels and taints, evict, reinstate, and remove machines. Regular users have neither navigation nor route access. Creation and scheduling toggles are unavailable.

- Show all labels and allow adding, changing, and deleting custom management labels. Keep `ebs.io/runner-type`, `ebs.io/runner-arch`, and `ebs.io/runner-capability.*` read-only. Validate key/value syntax and duplicates. Explain that Runner maintains type and architecture and initializes capabilities through `--labels` only on creation. Re-registration preserves existing values.
- GET the latest Runner and verify UID. Merge Patch only keys changed since editing began, using null for deletion. Preserve unrelated concurrent edits and report conflicting changes to the same key. Include the latest UID/resourceVersion and modify only metadata.labels. On failure show the error and retain the draft without replay.
- Allow adding, editing, and deleting taints. Validate key/value syntax, effects, and unique key/effect pairs. GET the latest Runner and verify UID and deletion status. Report concurrent array changes. PATCH only spec.taints with the latest UID/resourceVersion, using an empty array to clear. Skip unchanged submissions. Keep failed drafts and reload details on success. Hide editing during deletion.
- NoSchedule and NoExecute block new intolerant Jobs. PreferNoSchedule lowers priority. NoExecute currently leaves running Jobs in place.
- Offer eviction unless the Runner is `Evicted`, then offer reinstatement. Confirm both actions.
- GET the latest Runner and verify UID. PATCH `/runners/{name}/status` with the latest resourceVersion. Eviction writes `Evicted`. Reinstatement writes `Offline` until a heartbeat restores `Online`. Leave `spec.unschedulable` unchanged.
- Skip redundant writes if already evicted or reinstated. Report UID mismatches and show 404, 403, and 409 errors in the dialog without replaying writes.
- Only `Evicted` or `Offline` Runners can be removed. Before confirmation, GET again and check state and UID. DELETE with the latest resourceVersion and UID preconditions. Stop if online or changed.
- No generic status editor is available. Gateway authorizes every action independently of button visibility.

### 5.8 Users and MachineAccounts

Admin user management supports the following.

- List and read Users, including administrators.
- Edit `enabled`, a single scope, `displayName`, and `email` for non-admin Users.
- Delete non-admin Users.
- Change the current user's own password.

**Project quotas**

- Project limit maps to `User.spec.quota.projects`. New registrations receive 20. Unset means unlimited. Accept integers from 0 to 2147483647. Zero prevents new Projects. Blank removes `spec.quota.projects` through Merge Patch while preserving other settings. Reset explicitly writes 20.
- All accounts use Edit. For administrator accounts allow only quota edits and submit only `spec.quota` with UID/resourceVersion. Keep profile changes and deletion disabled. Hide quota controls from Ops and regular users. Backend authorization remains independent.
- Read the User when opening and again before saving. Verify identity and version with UID/resourceVersion. Keep input and request refresh on version changes or 404/409. Explain that lowering the quota limits additional ownership and leaves existing Projects intact.
- On 403 inspect `details.causes[].reason`. `ProjectQuotaExceeded` means the new owner lacks quota. `LastProjectOwner` requires another valid owner first. Use a generic message for insufficient permission.
- Show configured limits only. There is no live usage API. Paginated Project counts cannot establish exact usage. See [user Project quotas](ebs-apiserver.md#user-project-count-quota). Test unset, 20, zero, invalid values, the limited admin exception, and conflicts.

Create Users only through `/auth/register`. Gateway's User API rejects POST. Administrators cannot set initial passwords or reset another user's password.

MachineAccount management uses dedicated APIs to create, list, and delete accounts. Generate at least 32 random bytes with the browser Web Crypto API, encode as unpadded Base64URL, and submit the client secret with the configuration. Gateway omits the secret from success responses. Display the in-memory copy once and discard it when leaving the result page. Never log it or store it in Pinia, localStorage, or sessionStorage. Prompt users to distribute it through a protected channel before closing.

For service accounts, accept Project names and independent `projects:update`, `builds:create`, and `builds:abort` selections as `projects` and `permissions`. Separate names with newlines, spaces, or commas. Projects may be created later. Validate syntax, duplicates, and permission enums. Allow either list to be empty with a warning that the account cannot operate on resources. Hide and omit these fields for runner accounts. Preserve failed submissions for retry and reset when reopening. Gateway and apiserver enforce authorization.

Use `*` alone to cover all current and future Projects. Mixing it with names or using partial matches such as `demo-*` is invalid. Creation and editing share validation and guidance. The wildcard expands scope without granting operations.

Both account types offer Edit with read-only name and type. Token lifetime accepts 300–86400 seconds. Service accounts also allow Project scope and permission changes. Send a merge patch to the named MachineAccount with lifetime, applicable grants, and current UID/resourceVersion. Editing neither generates nor displays a new secret. On conflicts, deletion, or request failure, retain the draft and ask the user to refresh and edit again. Never retry against a new version automatically. Lifetime changes affect future exchanges only. Empty grant lists revoke all resource operations. Refresh after saving. Subsequent requests use current grants.

### 5.9 Configuration and Script management

Operations parses and edits package and architecture rules in cluster-wide `Config/build-resource` through `spec.content`. It also supports `Config/build-target` editing and global Script listing, name search, refresh, creation, body editing, and deletion. Ops and Admin can manage Scripts. Hide deletion for the default `rpmbuild`. Other deletions require confirmation and UID/resourceVersion preconditions. Save script text verbatim without executing it in the browser. Keep credentials out of scripts.

Service configuration manages `Config/services`. Separate peer panels for Git Server and Artifact Manager instances edit control-plane, internal Runner, and external Runner addresses. Allow adding and removing Artifact Manager instances. Restrict raw configuration to Ops/Admin. Exclude credentials from addresses. See [service configuration](data-models~config.md#4-service-configuration-content).

Read the latest object and check UID before editing. Save with the resourceVersion read. Keep drafts on conflict and prompt to reopen without automatic replay. Precheck YAML for all three built-in Config objects. Apiserver validates common fields and business content on creation and update. Gateway controls access. Consumers deserialize validated configuration and handle read failures, unexpected responses, and missing required entries without repeating full validation.

BuildInfo Controller records Script references in new Jobs. Runner fetches and executes the referenced scripts. Changes and deletions leave existing Job references intact. Script bodies are not pinned to historical versions.

### 5.10 API documentation

The public `/api-docs` link appears on the right of the footer before Contribute. All identities see the same Gateway APIs with resource groups, search, paths and methods, authentication and permissions, parameters, request examples, responses, and schemas.

The left directory groups operations by resource and shows method, name, and path. Search covers all operations. Limit the independently scrolling list to the browser viewport. The right pane expands only the selection and preserves path parameters and complete component schemas. Synchronize the selection with the URL hash for sharing, refresh, and history. Searching filters only the directory. On mobile, a directory button opens the list and selection closes it.

Same-origin `GET /openapi.json` is the sole source. The [Gateway OpenAPI contract](ebs-gateway.md#53-public-openapi-document) defines scope, generation, and publication. Show left-aligned content without an extra title or description bar. Place JSON download to the right of the directory heading and keep it available when collapsed on mobile. The frontend maintains no separate operation catalog and never contacts apiserver or queries business data for examples.

Bundle Swagger UI locally through `swagger-ui-dist`. A same-origin iframe loads `/api-docs-viewer.html` as a separate Vite entry, isolating styles and lifecycle and loading JS/CSS on demand. Use a borderless frame that adjusts to content height with page-level vertical scrolling. Synchronize operation links with the parent. Destroy the viewer and height observer on exit. Fetch and validate JSON independently, then pass it as `spec`.

```javascript
{
  spec: document, // Response from the fixed same-origin /openapi.json endpoint
  filter: false, // The directory handles search
  deepLinking: false, // The directory manages links and history
  docExpansion: "full", // Expand the single selected operation
  supportedSubmitMethods: [],
  persistAuthorization: false,
  validatorUrl: null,
  queryConfigEnabled: false
}
```

`supportedSubmitMethods: []` disables Try it out. A plugin removes Authorize inputs while preserving permission descriptions. Fetch documentation with `credentials: omit` outside the business Authorization interceptor. Swagger's interceptor blocks additional requests. Load only the fixed same-origin document. Reject external document URLs from query parameters and avoid online validators and CDNs.

Nginx applies CSP `frame-ancestors 'self'` only to `/api-docs-viewer.html` for same-origin embedding. Other pages retain `frame-ancestors 'none'`.

Show a loading placeholder. Network, HTTP, and parsing errors offer retry without redirecting to login or falling back to internal apiserver documentation. Localize navigation, downloads, loading, and errors in Chinese and English. Preserve API parameter and resource field names. Allow horizontal code scrolling on mobile and keyboard access to search and expansion.

#### Initial acceptance

- Anonymous and signed-in users can open the page through navigation or a direct URL and reload it.
- Loading, search, grouping, deep links, and retry work.
- No execution or credential inputs appear. The page sends no business writes, session tokens, or external validation requests.
- Nginx and Vite forward `/openapi.json` to Gateway and retain SPA fallback for unknown pages.
- Swagger UI loads on demand without affecting existing styles or initial page load. Type checking and production builds pass.

---

### 5.11 Personal access credentials

The `/settings` page lets password and OAuth users create personal access tokens (PATs) for ebsctl even when local password login is disabled. This section is separate from admin account lists and creates no MachineAccount. See [Gateway personal credentials](ebs-gateway.md#personal-access-credentials) and [ebsctl login](../../zh/design/ebsctl.md#32-登录与-context).

- Load `GET /auth/credentials` on entering settings. Show only the user's active credential names, creation and expiry times, revoke actions, and count `n/5`. Omit digests, full tokens, invented last-use times, and inactive history.
- Collect name and lifetime, defaulting to 365 days within 1–730 days. The server validates independently. At five active credentials disable creation and suggest revocation. On a concurrent `409 CredentialLimitExceeded` refresh the list and retain the draft.
- Explain that PATs inherit current user privileges without separate Project scope or fine-grained grants. Warn Ops/Admin about their scope. Recommend narrowly scoped Service accounts for automation.
- Show the full PAT once with Copy and `ebsctl login <gateway> --token-stdin` guidance. Keep plaintext only in dialog memory. Clear on close, navigation, or logout. Exclude it from localStorage/sessionStorage, URLs, logs, and error monitoring. Preserve the browser JWT. Offer manual copy if copying fails without repeated clipboard writes.
- Block duplicate submissions. On timeout, disconnect, or uncertain errors, reread the list without retrying creation. Ask the user to revoke credentials whose plaintext was lost before creating another. Names are nonunique and cannot establish success. Require explicit acknowledgment and successful list reload before another creation.
- Confirm the name and impact before `DELETE /auth/credentials/{id}`. Refresh on success. Previously authenticated in-flight requests and established Watches may continue. Subsequent requests and reconnects revalidate credentials.
- Localize labels, hints, quota, expiry, conflict, and failure messages. Use session expiry handling for 401, report 403 explicitly, and show service unavailability with recoverable drafts on 503. Secrets cannot be retrieved or redisplayed.
- Cancel requests and ignore late results on navigation or account changes so cleared secrets stay cleared. Filter expired records every minute and exclude them from local quota counts.

Component and protocol tests cover the 365-day default, five-token limit, concurrent conflicts, OAuth visibility, user-only metadata, one-time display and cleanup, duplicate clicks, uncertain results without retry, revocation confirmation and refresh, service failures, and bilingual messages.

## 6. Technical design

### 6.1 Technology stack

| Technology | Purpose |
| --- | --- |
| Vue 3 | Pages and components using Composition API |
| TypeScript | Strict types for APIs, forms, and view models |
| Vite | Development server and production builds |
| Vue Router | Routing, permission guards, and URL state |
| Pinia | Sessions, preferences, and lightweight shared state |
| Custom Vue components and CSS | Forms, tables, dialogs, pagination, and logs |
| @element-plus/icons-vue | Icons |
| yaml | Project manifest import/export and configuration parsing |
| vue-i18n | `zh-CN` and `en-US` localization |
| swagger-ui-dist | On-demand read-only API viewer |

The implementation lives in `frontend/`. Update and verify contracts in the same pull request as API changes.

### 6.2 Directory layout

```text
frontend/
├── Dockerfile
├── package.json
├── vite.config.ts
└── src/
    ├── main.ts
    ├── App.vue
    ├── api.ts
    ├── types.ts
    ├── router.ts
    ├── styles.css
    ├── assets/
    ├── components/
    ├── composables/
    ├── i18n/
    ├── stores/
    ├── utils/
    └── views/
```

Centralize requests in `api.ts`, resource types in `types.ts`, and routes in `router.ts`. Split business components by page responsibility.

### 6.3 API types

Maintain TypeScript resource types manually. For API changes, update Go types, generated DeepCopy/OpenAPI, frontend types, and consumers together. Run TypeScript checks and a production build. Automatic TypeScript generation from OpenAPI is pending.

### 6.4 State management

Pinia stores only the following.

- Current session identity and token.
- Language, theme, page size, and other preferences.
- Small resource summaries shared across pages.

Prefer page composables for lists, details, drafts, and logs. Key resource caches by full API path, query, and `resourceVersion`. Invalidate affected lists and details after successful writes.

Avoid preloading all Project children into the global store.

### 6.5 Route loading and build output

Use dynamic imports for route pages. The frontend uses neither ECharts nor xterm.js. Render logs in a bounded plain-text window.

Initial performance targets include the following.

- At most 250 KiB of gzipped entry JavaScript.
- Responsive interaction with 100-row lists.
- Rendering a 10 MiB log without permanently creating one DOM node per line.

---

## 7. API integration

### 7.1 Same-origin paths

The browser communicates only with the current site.

| Path | Upstream | Purpose |
| --- | --- | --- |
| `/auth/*` | ebs-gateway | Registration, login, token checks, passwords, and MachineAccount operations |
| `/apis/ebs/v1/*` | ebs-gateway | EBS resources |
| `/apis/iam.ebs/v1/*` | ebs-gateway | IAM resources |
| `/openapi.json` (exact match) | ebs-gateway | Anonymous public API document outside SPA fallback |
| `/artifacts/v1/*` | Default Artifact Manager | Artifacts, manifests, and logs |
| `/art-<number>/artifacts/v1/*` | Selected Artifact Manager | Instance-specific artifacts, manifests, and logs |
| `/repositories/*`, `/art-<number>/repositories/*` | Default or selected Artifact Manager | Browse and download published repositories |
| Other paths | frontend | Static files and SPA history fallback |

Production uses path routing through Ingress or a reverse proxy. In Docker Compose the frontend Nginx container provides equivalent same-origin forwarding without implementing business APIs or connecting to apiserver. Vite proxies development requests to Gateway and artifact endpoints. It preserves instance prefixes on `/artifacts/` and `/repositories/`. For multiple instances point `VITE_EULERMAKER_ARTIFACT_MANAGER` at an endpoint supporting this routing.

### 7.2 Authentication and sessions

Login request

```http
POST /auth/login
Content-Type: application/json

{"username":"alice","password":"..."}
```

Keep the token only in `sessionStorage`. At startup, if a token exists, call `POST /auth/check` for authoritative identity and scopes. Clear the session immediately on failed validation. Keep the following identity in memory.

```ts
interface SessionIdentity {
  name: string;
  scopes: Array<"ebs:user" | "ebs:ops" | "ebs:admin">;
}
```

Read only the name and `scopes`. Base UI permissions and route guards on `scopes` independently of Gateway's `identity.type`.

Never log passwords, MachineAccount secrets, complete JWT payloads, or authentication responses. Logout clears the token, identity, and private caches.

### 7.3 Resource requests

The shared API client handles the following.

- Attach `Authorization: Bearer`.
- Serialize `labelSelector`, `fieldSelector`, `limit`, and `continue`.
- Parse Kubernetes `Status` errors.
- Generate or receive a request ID for troubleshooting.
- Handle timeouts and cancellation.
- Bound GET retries and disable automatic write retries.

Omit empty Authorization headers on public GET requests. Include any available token so Gateway can validate the session. Never silently downgrade an invalid token to anonymous access.

### 7.4 Pagination

For ES-backed resources, follow `metadata.continue` instead of deriving offsets from page numbers. Maintain a stack of visited page tokens.

```text
Page 1 token=""
  -> Response continue=A
Page 2 request continue=A
  -> Response continue=B
```

Clear tokens and return to page one when filters, sorting, or page size change. In general pagination, treat `remainingItemCount` as a hint and avoid relying on an exact page count.

### 7.5 Refresh and Watch

| Data | Initial strategy |
| --- | --- |
| Project, Snapshot, Build, BuildInfo, RpmRepo, Config | Manual refresh with optional ten-second polling for running details |
| Job | Poll every five seconds on Project pages. Project Job watch is future work. |
| Runner | Load on Ops/Admin page entry, manual refresh, and successful eviction or reinstatement. No automatic polling or watch. |
| Job logs | Read the last 1 MiB via Range on expansion. Refresh every five seconds until Completed. |

Reduce regular polling when the page is hidden. Wait for the previous request for the same resource to finish. Cancel requests with `AbortController` on route exit.

### 7.6 Error handling

| Status | Behavior |
| --- | --- |
| 400/422 | Show a form-level error and mark specific fields when reliably identifiable. |
| 401 | Clear expired sessions and redirect to login. For anonymous public reads show service unavailable. |
| 403 | Report insufficient permission and refresh identity and resource without retrying writes. |
| 404 | Explain that the resource is missing and offer a link back to the list. |
| 409 | Keep drafts, reread the resource, and explain version conflicts or state restrictions. |
| 429 | Report rate limiting and respect `Retry-After` before allowing retry. |
| 5xx/network failure | Keep loaded content and show the last update time and retry action. |

Never render unfiltered HTML in errors. Display backend messages as length-limited plain text.

---

## 8. Live logs and artifacts

Package history, Build details, and running tasks select the instance from each Job's `metadata.annotations["ebs.io/artifacts"]`. Historical Jobs keep their original instance when a Project switches. Use the default paths below for missing, empty, or `default` values. For `art-` followed by digits, prefix log previews, full log downloads, RPM lists, and downloads, for example `/art-02/artifacts/v1/projects/{project}/jobs/{job}/logs/content`. Report unsupported names without contacting the default instance.

### 8.1 Reading logs

Display logs inline. On mount request `/artifacts/v1/projects/{project}/jobs/{job}/logs/content?stream=combined` with `Range: bytes=-1048576`.

- Read the last 1 MiB. Use `X-Committed-Bytes` to indicate truncation and `X-Log-State` for status.
- Refresh every five seconds until Completed. Avoid overlapping requests and cancel requests and timers on unmount.
- Offer refresh and full screen. Show empty logs for 404/416 and report other errors.
- The frontend has yet to integrate SSE, earlier chunks, or log search. See [Artifact Manager design](artifact-manager.md) for the server-side SSE contract.

### 8.2 Rendering constraints

Render text through Vue interpolation inside `pre` without parsing HTML. Retain only the trailing window on each refresh.

### 8.3 Artifacts

When a Succeeded Job expands, call `GET /artifacts/v1/projects/{project}/jobs/{job}/artifacts?category=artifact`, retain Completed RPMs, and sort by filename. Show an empty list for other Job states.

Download through `/artifacts/v1/projects/{project}/jobs/{job}/artifacts/{artifactID}/content` without exposing local file paths.

---

## 9. Security and privacy

### 9.1 Trust boundaries

```text
Browser
   |
   | HTTPS, same origin
   v
Ingress / Reverse Proxy
   |-- /auth, /apis ----------> ebs-gateway ----mTLS----> ebs-apiserver
   |-- /artifacts ------------> artifact-manager
   `-- /* --------------------> frontend static files
```

Gateway-to-apiserver client certificate authentication is configurable. Development Compose still disables verification by default. Apiserver lacks per-component API permissions, so deployments must restrict network access.

Keep apiserver unreachable from external networks. Prohibit `insecureSkipVerify` in production and use a trusted CA internally.

### 9.2 Browser security

- Default CSP to same-origin resources and connections, forbid objects, and restrict frame ancestors.
- Set `X-Content-Type-Options: nosniff`, `Referrer-Policy`, and an appropriate `Permissions-Policy`.
- Render backend text with Vue interpolation. Avoid `v-html`.
- Allow only `http:` and `https:` external links. Set `noopener,noreferrer` for new windows.
- Keep tokens out of queries, URL fragments, localStorage, error monitoring, and analytics.
- Never persist passwords, Git credentials, MachineAccount secrets, or internal service addresses on the client.
- Anonymous users may read all `metadata/spec/status` of public EBS objects. Keep secrets out of new fields.

### 9.3 Write protection

- Require users to enter the resource name before deleting a Project, User, or MachineAccount.
- Show the current phase when confirming Build abort.
- Block duplicate form submissions.
- After a write timeout, read the target to establish the outcome without automatic replay.
- Include `resourceVersion` in patches and let users decide whether to resubmit after conflicts.

---

## 10. Internationalization, accessibility, and responsive design

### 10.1 Internationalization

Support `zh-CN` and `en-US`. Preserve resource names, backend messages, label keys, and raw enum values. Localize page titles, actions, status explanations, and time formats.

Split messages by domain.

```text
i18n/messages/zh-CN/{common,auth,project,build,job,runner,admin}.ts
i18n/messages/en-US/{common,auth,project,build,job,runner,admin}.ts
```

Keep language files manageable and check key parity in CI.

### 10.2 Accessibility

- Associate each field with a label, error description, and required state.
- Provide a translatable `aria-label` for icon-only buttons.
- Supplement status colors with text or icons.
- Make navigation, table actions, dialogs, and log tools keyboard accessible.
- Restore focus to the trigger after closing a dialog.
- Provide text summaries or equivalent tables for charts.
- Meet WCAG 2.1 AA contrast requirements for text and controls.

### 10.3 Responsive layout

| Width | Behavior |
| --- | --- |
| `>= 1200px` | Full navigation, two-column details, wide tables |
| `768px - 1199px` | Collapse secondary navigation, stack details, allow horizontal table scrolling |
| `< 768px` | Navigation drawer, cards for key fields, single-column forms |

Test fixed columns and headers at 200% browser zoom. Keep titles, navigation, and actions unobstructed.

---

## 11. Deployment and configuration

### 11.1 Build

Use a multi-stage image. Build static files with Node LTS and serve them from a maintained non-root static server image. Pin base versions or digests and avoid `latest`.

Expose the commit, build time, and version in settings. Exclude internal paths, environment variables, and credentials.

### 11.2 Runtime configuration

Prefer same-origin relative paths in production. Keep backend IPs out of compiled JavaScript. For variable settings, the static server can serve a secret-free `/config.json`.

```json
{
  "apiBase": "",
  "artifactBase": "",
  "defaultLocale": "zh-CN"
}
```

Allow only public paths and UI defaults. Configure private upstream addresses in Ingress or the reverse proxy and keep them outside the browser.

### 11.3 Health checks

The static service provides these endpoints.

```text
GET /healthz
GET /readyz
```

`healthz` indicates process liveness. `readyz` checks for the entry file. Report backend availability separately in the UI. Temporary Gateway outages must leave the static container running.

---

## 12. Testing and quality gates

### 12.1 Unit tests

Prioritize the following cases.

- Mapping scopes and Project labels to UI capabilities.
- Kubernetes List, Status, continuation tokens, and selector serialization.
- Converting API objects to drafts and patches.
- Formatting phase, conditions, time, and resource quantities.
- JWT expiry without trusting decoded payloads for authorization.
- Log Range windows, truncation, refresh, cancellation, and empty logs.

### 12.2 Component tests

Cover login, Project forms, Build creation, conflicts, destructive action confirmation, pagination, empty states, and errors.

### 12.3 End-to-end tests

Use the real Gateway protocol or a protocol-level test service.

1. Browse Projects and builds anonymously.
2. Register, sign in, reload, and sign out on expiry.
3. Create a Project as a User, add members, create a Build, and inspect the controller-generated Snapshot.
4. Verify that a member can modify child resources but cannot delete them.
5. Test Runner viewing, eviction, and reinstatement for Ops/Admin. Cover regular user route denial, confirmation, UID changes, resourceVersion conflicts, and refresh after actions. Check additional Config management rights for Ops.
6. Manage ordinary Users and MachineAccounts as Admin.
7. Exercise Build abort, 409 conflicts, and 429 rate limiting.
8. Load inline Job logs, refresh periodically, enter full screen, and download RPMs.
9. Verify Section 5.10 for anonymous and authenticated documentation access, read-only viewing, and load failures.

### 12.4 Verification and target gates

Use `npm run typecheck` and `npm run build` for current type and production build checks. The unit, component, and end-to-end scenarios define acceptance scope. Full pipeline coverage remains pending, including automated tests, formatting, dependency audits, and API contract checks.

Update lockfiles with dependency upgrades.

---

## 13. Observability

Record the page, action type, HTTP status, and server request ID for errors. Exclude request and response bodies, tokens, passwords, secrets, full resources, and user input.

Show the last successful refresh time and distinguish these failures.

- Gateway unreachable.
- Artifact Manager unreachable.
- Insufficient permission.
- An individual resource request failed.

Monitor initial load time, route transition time, large-list rendering time, log backlog, and unhandled exception counts.

---

## 14. Outstanding work

- Generate TypeScript types from OpenAPI and check contract differences.
- Complete automated tests from Section 12.
- Add SSE, historical log chunks, and virtual rendering for large logs as needed. Section 8 describes current reads.
- Define backend aggregation APIs before building global monitoring and trends. Avoid scanning every Project for statistics.

---

## 15. Acceptance criteria

The initial frontend release must meet all of the following.

- All browser requests follow the public Gateway and Artifact Manager contracts.
- Neither browsers nor frontend containers can reach apiserver directly.
- Pages and operations match the matrix for anonymous, User owner, User builder, Ops, and Admin access.
- All lists support empty, loading, error, pagination, and refresh states.
- Writes handle 401, 403, 409, 429, and unknown outcomes.
- Inline Job logs follow Section 8 and clearly indicate truncation, failure, and empty logs.
- Chinese and English text is complete. Main workflows work on desktop and mobile.
- Type checking and production builds pass. Introduce automated tests and dependency audits as gates per Section 12.
- Production output excludes mock data, private addresses, test accounts, and credentials.
