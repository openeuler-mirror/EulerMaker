# frontend Functional Specification

[Chinese](../../zh/specifications/frontend.md) | English

## 1. Overview

### 1.1 Purpose

The EulerMaker web console lets visitors locate a build, follow a package or spec to its Jobs, inspect logs and download RPMs. Project members start and abort builds. Owners also maintain the project and membership. Operators manage nodes, settings and scripts. Administrators manage users and machine accounts.

### 1.2 Scope

Console users, developers and testers can verify navigation, preconditions, outcomes and recovery here. The catalog covers Runner summaries and the build deletion checks described in [Section 5.1](#delete-preview).

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| System role | User, Ops or Admin identity determining access to operations and administration |
| Project role | Owner or builder relationship determining available actions in a particular Project |
| Build | One project build for one architecture |
| Snapshot | Snapshot pinning package sources and configuration for a build |
| Spec result | Outcome for a package spec in one build, including cases without a Job |
| Job | An execution task with Runner, status, logs and artifacts |
| PAT | Personal access token created for clients such as the CLI |

### 1.4 Responsibilities and boundaries

The console collects input, prompts for actions, sends requests and displays server records. Gateway authenticates and authorizes. API Server validates and stores resources. Controllers, Scheduler and Runner advance builds and Jobs. Artifact Manager serves logs, files and repositories. Closing the browser leaves submitted builds running.

## 2. Functional architecture

### 2.1 Functional areas

| Area | Main inputs | Observable outcome |
| --- | --- | --- |
| Access and identity | Paths, login methods, identity and preferences | Accessible pages, sessions and personal credentials |
| Project management | Manifests, package repositories and members | Project settings and membership |
| Build management | Mode, architectures, packages and publication options | Creation results, state and cleanup progress per architecture |
| Results and diagnostics | Build, architecture and spec | Individual results, cumulative results and dependencies |
| Jobs and artifacts | Job identity and artifact service | Task status, logs and downloads |
| Operations management | Nodes, settings and scripts | Scheduling conditions and cluster build settings |
| System administration | Users, quotas, machine identities and grants | Account state and permission scope |
| API documentation | OpenAPI definition and operation identifiers | Browsable and downloadable documentation |

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [FE-ACCESS-001](#fe-access-001) | Access and identity | Navigate public and restricted pages | Supported |
| [FE-ACCESS-002](#fe-access-002) | Access and identity | Choose login method and manage session | Supported |
| [FE-ACCESS-003](#fe-access-003) | Access and identity | Complete community login and registration | Supported |
| [FE-ACCESS-004](#fe-access-004) | Access and identity | Change password and manage personal access tokens | Supported |
| [FE-ACCESS-005](#fe-access-005) | Access and identity | Switch language | Supported |
| [FE-PROJECT-001](#fe-project-001) | Project management | Browse and filter projects | Supported |
| [FE-PROJECT-002](#fe-project-002) | Project management | Create projects and import or export YAML | Supported |
| [FE-PROJECT-003](#fe-project-003) | Project management | View project and repository details | Supported |
| [FE-PROJECT-004](#fe-project-004) | Project management | Maintain package repositories | Supported |
| [FE-PROJECT-005](#fe-project-005) | Project management | Edit project settings and bootstrap repositories | Supported |
| [FE-PROJECT-006](#fe-project-006) | Project management | Manage multiple owners and builders | Supported |
| [FE-BUILD-001](#fe-build-001) | Build management | Start builds by architecture | Supported |
| [FE-BUILD-002](#fe-build-002) | Build management | Override a package ref for one build | Supported |
| [FE-BUILD-003](#fe-build-003) | Build management | Inspect history and diagnose build issues | Supported |
| [FE-BUILD-004](#fe-build-004) | Build management | Abort an active build | Supported |
| [FE-BUILD-005](#fe-build-005) | Build management | Delete a build and monitor cleanup | Supported |
| [FE-RESULT-001](#fe-result-001) | Results and diagnostics | Summarize and filter individual build results | Supported |
| [FE-RESULT-002](#fe-result-002) | Results and diagnostics | View cumulative results by architecture | Supported |
| [FE-RESULT-003](#fe-result-003) | Results and diagnostics | Explore dependencies and locate specs | Supported |
| [FE-JOB-001](#fe-job-001) | Jobs and artifacts | Inspect active Jobs and package history | Supported |
| [FE-JOB-002](#fe-job-002) | Jobs and artifacts | Abort an active Job | Supported |
| [FE-JOB-003](#fe-job-003) | Jobs and artifacts | Read and refresh logs | Supported |
| [FE-JOB-004](#fe-job-004) | Jobs and artifacts | Download RPMs and access released repositories | Supported |
| [FE-OPS-001](#fe-ops-001) | Operations management | View Runner summaries and details | Supported |
| [FE-OPS-002](#fe-ops-002) | Operations management | Edit Runner labels and taints | Supported |
| [FE-OPS-003](#fe-ops-003) | Operations management | Evict, restore or remove Runners | Supported |
| [FE-OPS-004](#fe-ops-004) | Operations management | Edit cluster build settings | Supported |
| [FE-OPS-005](#fe-ops-005) | Operations management | Manage global build scripts | Supported |
| [FE-ADMIN-001](#fe-admin-001) | System administration | Maintain users and project quotas | Supported |
| [FE-ADMIN-002](#fe-admin-002) | System administration | Manage machine accounts and Service grants | Supported |
| [FE-DOCS-001](#fe-docs-001) | API documentation | Browse and download OpenAPI definitions | Supported |

### 2.3 External dependencies

| Dependency | Capability | Impact if unavailable |
| --- | --- | --- |
| Static site and reverse proxy | Assets, deep-link fallback and same-origin forwarding | Initial load, refresh or individual routes unavailable |
| Gateway | Sessions, resources and OpenAPI definitions | Login, resource operations or documentation fail |
| Community identity provider | Community authorization | No new sessions with this method |
| Artifact Manager | Logs, RPMs and published repositories | Instance content unavailable. Project metadata remains independently queryable. |
| Browser storage and Web Crypto | Sessions, language preference and secure randomness | Session restoration, preferences or machine secret generation affected |

## 3. Functional requirements

### 3.1 Access and identity

<a id="fe-access-001"></a>

#### 3.1.1 Navigate public and restricted pages

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ACCESS-001` |
| Actors | All visitors |
| Trigger | Open home page or deep link or refresh |
| Preconditions | Browser can reach console |
| Inputs | Path, query and session |
| Outputs and postconditions | Open target or redirect to login or projects |
| Error handling | Preserve destination for unauthenticated access. Redirect signed-in users with insufficient roles to projects. |
| Acceptance criteria | [FE-AC-001](#fe-ac-001) |

**Business rules**

Home and unknown routes redirect to projects. Projects and API documentation allow anonymous access. Settings require login. Operations and administration check system roles on both primary paths and aliases.

<a id="fe-access-002"></a>

#### 3.1.2 Choose login method and manage session

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ACCESS-002` |
| Actors | Visitors and signed-in users |
| Trigger | Open login, register, reload or sign out |
| Preconditions | Gateway provides login methods |
| Inputs | Method, credentials or session token |
| Outputs and postconditions | Verify identity after login, restore session on refresh and clear on logout |
| Error handling | Show provider discovery errors without exposing a fallback password form. Clear invalid tokens on failed restoration. |
| Acceptance criteria | [FE-AC-002](#fe-ac-002) |

**Business rules**

Local mode offers password login and registration. Community mode lists configured providers. Store tokens in `sessionStorage`. Determine roles from identity and scope.

<a id="fe-access-003"></a>

#### 3.1.3 Complete community login and registration

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ACCESS-003` |
| Actors | Community account visitors |
| Trigger | Provider redirect or registration prompt |
| Preconditions | Same-origin login cookies allowed |
| Inputs | Callback parameters, registration ID, expiry and profile |
| Outputs and postconditions | Existing accounts establish sessions directly. New accounts complete registration first. |
| Error handling | Prompt for login on callback failure or missing or expired context. Allow confirmation of uncertain registration. |
| Acceptance criteria | [FE-AC-003](#fe-ac-003) |

**Business rules**

Clear callback parameters from the URL after reading and submit to Gateway for same-origin verification. Keep registration context and draft in the current tab. Allow only safe internal return URLs.

<a id="fe-access-004"></a>

#### 3.1.4 Change password and manage personal access tokens

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ACCESS-004` |
| Actors | Signed-in users |
| Trigger | Open personal settings |
| Preconditions | Valid session |
| Inputs | Old and new password or credential name, lifetime and ID |
| Outputs and postconditions | Change own password in local mode. List, create, copy and revoke PATs. |
| Error handling | Disable creation at capacity. Refresh list and retain input on concurrent quota conflict. |
| Acceptance criteria | [FE-AC-004](#fe-ac-004) |

**Business rules**

Hide password controls in community mode. PATs inherit current permissions. Show the full token once after creation. Lists cannot recover it. On uncertain creation due to network or server errors refresh and pause creation pending user review. Confirm revocation target first.

<a id="fe-access-005"></a>

#### 3.1.5 Switch language

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ACCESS-005` |
| Actors | All visitors |
| Trigger | First visit or language selection |
| Preconditions | Browser supports local storage |
| Inputs | Saved preference, browser language and selection |
| Outputs and postconditions | Simplified Chinese or English navigation, actions, status and prompts |
| Error handling | Apply configured fallback to missing translations |
| Acceptance criteria | [FE-AC-005](#fe-ac-005) |

**Business rules**

Prefer saved `zh-CN` or `en-US`. Otherwise choose Simplified Chinese for Chinese browsers and English for others. Preserve identifiers, refs and original logs.

### 3.2 Project management

<a id="fe-project-001"></a>

#### 3.2.1 Browse and filter projects

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-001` |
| Actors | All visitors |
| Trigger | Enter list or change project type, relationship or filters |
| Preconditions | Project list readable |
| Inputs | Type, membership, keywords, distribution, order and page |
| Outputs and postconditions | Matching projects, status, relationships and target summaries |
| Error handling | Retry failed loads and show empty state for no matches |
| Acceptance criteria | [FE-AC-006](#fe-ac-006) |

**Business rules**

Fetch projects in batches by type and filter relationships using member labels. Text and distribution filters, sorting and pagination run locally. Default to newest first with optional project name ordering. Reset to page one on filter, sorting or page size changes.

<a id="fe-project-002"></a>

#### 3.2.2 Create projects and import or export YAML

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-002` |
| Actors | Signed-in users and public project readers |
| Trigger | Open creation form, import manifest or export |
| Preconditions | Creation requires login and export requires full project read |
| Inputs | Name, distribution, default ref, architectures or one Project manifest |
| Outputs and postconditions | Creator becomes owner. Export downloads YAML named after the project. |
| Error handling | Explain conflicts, format errors or denials and preserve creation input |
| Acceptance criteria | [FE-AC-007](#fe-ac-007) |

**Business rules**

Load targets on demand. Validate `ebs/v1`, `Project`, name, distribution and nonempty unique architectures on import. Strip status and server metadata. Export the full object with metadata, spec and status.

<a id="fe-project-003"></a>

#### 3.2.3 View project and repository details

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-003` |
| Actors | All visitors |
| Trigger | Open project or switch tabs |
| Preconditions | Project readable |
| Inputs | Project name, `tab` and package keywords |
| Outputs and postconditions | Overview, packages, history, graph or configuration with tab restoration on refresh |
| Error handling | Refetch complete object if partial versions disagree. Preserve loaded areas on related data failures. |
| Acceptance criteria | [FE-AC-008](#fe-ac-008) |

**Business rules**

Search package names case-insensitively. Prefer explicit URLs, otherwise expand the project template with the encoded name. Display commitID, package ref or project defaultRef in that order. Never persist display defaults automatically.

<a id="fe-project-004"></a>

#### 3.2.4 Maintain package repositories

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-004` |
| Actors | Project owners |
| Trigger | Add, edit, confirm deletion or edit YAML in bulk |
| Preconditions | Complete current project and version loaded |
| Inputs | Package name, URL, branch, tag, commit ID or YAML list |
| Outputs and postconditions | Update `spec.packageRepos` while preserving template and other settings |
| Error handling | Stop on invalid refs, malformed manifests or version conflicts and prompt for action |
| Acceptance criteria | [FE-AC-009](#fe-ac-009) |

**Business rules**

Expand branches and tags to full refs without duplicating prefixes. Use 40 lowercase hexadecimal characters for pinned commits. ref and commitID are mutually exclusive. Limit list YAML edits to the repository array.

<a id="fe-project-005"></a>

#### 3.2.5 Edit project settings and bootstrap repositories

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-005` |
| Actors | Project owners |
| Trigger | Open relevant editor |
| Preconditions | Full project loaded and target options available for architecture edits |
| Inputs | Basic details, architectures, bootstrap repositories, build payload and editable metadata |
| Outputs and postconditions | Save selected settings and refresh project |
| Error handling | Block missing or duplicate architectures. Preserve drafts on conflicts without automatic overwrite. |
| Acceptance criteria | [FE-AC-010](#fe-ac-010) |

**Business rules**

Distribution is read-only after creation. Load architectures by distribution and preserve obsolete selections for review. Enter bootstrap repositories directly, select a published project source or clear them. Submit editable labels and annotations only. Manage membership separately.

<a id="fe-project-006"></a>

#### 3.2.6 Manage multiple owners and builders

| Property | Specification |
| --- | --- |
| Feature ID | `FE-PROJECT-006` |
| Actors | Project owners |
| Trigger | Add, change or remove member |
| Preconditions | Current user owns target project |
| Inputs | Username and `owner` or `builder` role |
| Outputs and postconditions | Save membership labels and display by role and username |
| Error handling | Protect last owner from removal or demotion. Distinguish quota failures from missing valid owners. |
| Acceptance criteria | [FE-AC-011](#fe-ac-011) |

**Business rules**

Allow multiple owners. Reset role selection to builder after adding a member. Ops and Admin alone do not enable membership editing.

### 3.3 Build management

<a id="fe-build-001"></a>

#### 3.3.1 Start builds by architecture

| Property | Specification |
| --- | --- |
| Feature ID | `FE-BUILD-001` |
| Actors | Project owners and builders |
| Trigger | Open project build form |
| Preconditions | Targets configured |
| Inputs | Mode, architectures, package names and publication choices |
| Outputs and postconditions | Create independent Builds per architecture, open history and select first success |
| Error handling | Report failed architectures and reasons. Preserve form if all fail. Distinguish active builds from missing full baseline. |
| Acceptance criteria | [FE-AC-012](#fe-ac-012) |

**Business rules**

Select all targets initially. Full, incremental and specified modes default to publication per architecture. Single mode never publishes. Single and specified require one or more packages and submit names only. Other modes omit package lists. Use distinct request names and omit distribution.

<a id="fe-build-002"></a>

#### 3.3.2 Override a package ref for one build

| Property | Specification |
| --- | --- |
| Feature ID | `FE-BUILD-002` |
| Actors | Project owners and builders |
| Trigger | Start build from package row |
| Preconditions | Package still present |
| Inputs | Package name, architecture and optional full Git ref |
| Outputs and postconditions | Create single build with optional one-time override |
| Error handling | Prompt on invalid refs without changing project |
| Acceptance criteria | [FE-AC-013](#fe-ac-013) |

**Business rules**

Lock the current package and single mode. Pass nonempty refs via `ebs.io/git-ref` annotation and omit when blank. Reset temporary value on reopening.

<a id="fe-build-003"></a>

#### 3.3.3 Inspect history and diagnose build issues

| Property | Specification |
| --- | --- |
| Feature ID | `FE-BUILD-003` |
| Actors | All visitors |
| Trigger | Open build tab, change page or select record |
| Preconditions | Project access |
| Inputs | Cursor, hide-single preference and selected Build |
| Outputs and postconditions | Target, phase, baseline, conditions, details and snapshot diagnostics |
| Error handling | Preserve Build status if related objects are unavailable or still pending |
| Acceptance criteria | [FE-AC-014](#fe-ac-014) |

**Business rules**

Use server cursors. Hiding single builds affects browsing only. Inspect that Build's associated Snapshot. Ignore delayed results after changing selection.

<a id="fe-build-004"></a>

#### 3.3.4 Abort an active build

| Property | Specification |
| --- | --- |
| Feature ID | `FE-BUILD-004` |
| Actors | Project owners and builders |
| Trigger | Confirm Build abort |
| Preconditions | Phase `Pending`, `Prepared` or `Processing` |
| Inputs | Project and build names |
| Outputs and postconditions | Request abort and reload state |
| Error handling | Report errors without locally forcing terminal state |
| Acceptance criteria | [FE-AC-015](#fe-ac-015) |

**Business rules**

Cancel sends nothing. Follow returned server status. Hide abort on terminal records.

<a id="fe-build-005"></a>

#### 3.3.5 Delete a build and monitor cleanup

| Property | Specification |
| --- | --- |
| Feature ID | `FE-BUILD-005` |
| Actors | Project owners |
| Trigger | Select deletion and confirm impact |
| Preconditions | Full project loaded. Build in `Success`, `Failed` or `Aborted` with name, UID and version, outside deletion or tracking. |
| Inputs | Identity, version and release baseline |
| Outputs and postconditions | Submit UID and version preconditions and track until disappearance |
| Error handling | Disable confirmation for unknown release baseline. Recheck after conflicts. |
| Acceptance criteria | [FE-AC-016](#fe-ac-016) |

**Business rules**

Project owners can delete eligible terminal builds. Non-single builds must also pass the [deletion precheck](#delete-preview). For a published build, the dialog identifies the rollback target or explains that the current release will be removed. After acceptance, poll every 5 seconds without resubmitting.

### 3.4 Results and diagnostics

<a id="fe-result-001"></a>

#### 3.4.1 Summarize and filter individual build results

| Property | Specification |
| --- | --- |
| Feature ID | `FE-RESULT-001` |
| Actors | All visitors |
| Trigger | Expand build details and filter by state |
| Preconditions | BuildInfo contains spec results |
| Inputs | Spec name, phase, message and repository ID |
| Outputs and postconditions | Current statistics, failed repositories and individual diagnostics |
| Error handling | Disable Job expansion without spec name. Missing information never implies success. |
| Acceptance criteria | [FE-AC-017](#fe-ac-017) |

**Business rules**

Count `InstallFailed` as successful and keep its message. Count `PrepareFailed`, `BuildFailed` and `RpmDependsMissing` as failures and deduplicate failed repositories. Count `ArchUnsupported` and `Skipped` separately. Filter skips to inspect upstream failure messages.

<a id="fe-result-002"></a>

#### 3.4.2 View cumulative results by architecture

| Property | Specification |
| --- | --- |
| Feature ID | `FE-RESULT-002` |
| Actors | All visitors |
| Trigger | View releases per architecture |
| Preconditions | Architectures configured |
| Inputs | Project, architecture and latest successfully published Build name |
| Outputs and postconditions | Cumulative BuildResult per architecture |
| Error handling | Never substitute another build or architecture when release or result is unavailable |
| Acceptance criteria | [FE-AC-018](#fe-ac-018) |

**Business rules**

For each architecture find the latest non-deleting `Success` Build at `publish` stage and fetch the same-name BuildResult. On 404 recheck the latest release and fetch again only if the name changed. Ignore repository-level keys ending in `/`. Display, filter and paginate by full spec key. Preserve `InstallFailed` as a failure here even though individual BuildInfo statistics count it as success.

<a id="fe-result-003"></a>

#### 3.4.3 Explore dependencies and locate specs

| Property | Specification |
| --- | --- |
| Feature ID | `FE-RESULT-003` |
| Actors | All visitors |
| Trigger | Open graph and select build and central spec |
| Preconditions | Readable dependency graph outside single mode |
| Inputs | Build, center, list query and graph search |
| Outputs and postconditions | One-hop upstream and downstream neighbors with build and installation dependencies |
| Error handling | Distinguish empty graphs, errors and no matches. Ignore stale responses after switching. |
| Acceptance criteria | [FE-AC-019](#fe-ac-019) |

**Business rules**

Edges run from provider to consumer. Solid lines indicate build dependencies and dashed lines installation dependencies. Show constraints, self-dependencies and cycle breaks. List 50 centers per page. Ctrl/Cmd+F searches only the displayed graph. Enter and Shift+Enter cycle through matches without filtering or requesting new data.

### 3.5 Jobs and artifacts

<a id="fe-job-001"></a>

#### 3.5.1 Inspect active Jobs and package history

| Property | Specification |
| --- | --- |
| Feature ID | `FE-JOB-001` |
| Actors | All visitors |
| Trigger | Select task count in history or expand a package |
| Preconditions | Project Jobs readable |
| Inputs | Phase, sort, package and page |
| Outputs and postconditions | Distinguish pending and running work from past package Jobs |
| Error handling | Reload first page on cursor expiry. Do not represent an unavailable count as zero. |
| Acceptance criteria | [FE-AC-020](#fe-ac-020) |

**Business rules**

The summary card counts Running Jobs only. The expanded list includes Pending and Running. Page package history on the server by descending start time. Collapse logs on navigation and reset pagination on package or page size changes.

<a id="fe-job-002"></a>

#### 3.5.2 Abort an active Job

| Property | Specification |
| --- | --- |
| Feature ID | `FE-JOB-002` |
| Actors | Project owners and builders |
| Trigger | Expand Jobs from package or spec and select abort |
| Preconditions | Job in `Pending` or `Running` |
| Inputs | Filters, ordering, target UID and reason |
| Outputs and postconditions | Show phase, Runner and timing and request abort after confirmation |
| Error handling | Reread on timeout, network failure, 408 or 5xx. Report changed UID as conflict and ongoing execution as uncertain. |
| Acceptance criteria | [FE-AC-021](#fe-ac-021) |

**Business rules**

Abort times out after 15 seconds. Distinguish `Aborted` from natural success or failure on reread. Only a confirmed abort counts as such.

<a id="fe-job-003"></a>

#### 3.5.3 Read and refresh logs

| Property | Specification |
| --- | --- |
| Feature ID | `FE-JOB-003` |
| Actors | All visitors |
| Trigger | Expand, refresh or toggle fullscreen |
| Preconditions | Artifact endpoint identifiable |
| Inputs | Project, Job and trailing byte range |
| Outputs and postconditions | Latest log as plain text with available committed byte count and completion state |
| Error handling | Treat 404 and 416 as empty. Show other errors. |
| Acceptance criteria | [FE-AC-022](#fe-ac-022) |

**Business rules**

Request `Range: bytes=-1048576` and display progress using `X-Committed-Bytes` and `X-Log-State`. Refresh unfinished logs every 5 seconds without overlapping reads. Stop on completion and cancel on unmount.

<a id="fe-job-004"></a>

#### 3.5.4 Download RPMs and access released repositories

| Property | Specification |
| --- | --- |
| Feature ID | `FE-JOB-004` |
| Actors | All visitors |
| Trigger | Expand successful Job artifacts or open project repository |
| Preconditions | Readable Job or project |
| Inputs | Service annotation, project, Job and filename |
| Outputs and postconditions | Completed RPM downloads and project release link |
| Error handling | Show unsupported instance errors without automatic fallback |
| Acceptance criteria | [FE-AC-023](#fe-ac-023) |

**Business rules**

Route Jobs by their own `ebs.io/artifacts`. Query `category=artifact` and sort completed RPMs only. Use the current project annotation for repository links. Historical Jobs retain original service after migration.

### 3.6 Operations management

<a id="fe-ops-001"></a>

#### 3.6.1 View Runner summaries and details

| Property | Specification |
| --- | --- |
| Feature ID | `FE-OPS-001` |
| Actors | Ops, Admin |
| Trigger | Open operations, filter list or inspect node |
| Preconditions | Runner list readable |
| Inputs | Name, label selector, page and Runner identifier |
| Outputs and postconditions | Global summary, matching nodes, capacity, allocatable resources and active Jobs |
| Error handling | Keep last valid results on malformed expressions. Exclude unparseable values from corresponding totals. |
| Acceptance criteria | [FE-AC-024](#fe-ac-024) |

**Business rules**

Filter locally after batched loading. Summarize total and online nodes, active Jobs and total CPU and memory before filtering. Read capacity from `status.capacity`. Neither capacity nor allocatable resources measure current free capacity.

<a id="fe-ops-002"></a>

#### 3.6.2 Edit Runner labels and taints

| Property | Specification |
| --- | --- |
| Feature ID | `FE-OPS-002` |
| Actors | Ops, Admin |
| Trigger | Edit and save from details |
| Preconditions | Current Runner loaded |
| Inputs | Label pairs and taints |
| Outputs and postconditions | Submit changed label keys and replace complete taint array |
| Error handling | Protect maintained labels, reject duplicate key/effect pairs and stop on conflict |
| Acceptance criteria | [FE-AC-025](#fe-ac-025) |

**Business rules**

Reread node and check the editing baseline. Use null to delete labels and an empty array to clear taints. Type, architecture and capability labels are read-only.

<a id="fe-ops-003"></a>

#### 3.6.3 Evict, restore or remove Runners

| Property | Specification |
| --- | --- |
| Feature ID | `FE-OPS-003` |
| Actors | Ops, Admin |
| Trigger | Confirm node action |
| Preconditions | Node still exists with same identity |
| Inputs | Name, UID, action and latest version |
| Outputs and postconditions | Set `Evicted` on eviction, `Offline` on cancellation and refresh after removal |
| Error handling | Stop and request review after replacement or ineligible state change |
| Acceptance criteria | [FE-AC-026](#fe-ac-026) |

**Business rules**

Reread before acting. Wait for heartbeat to restore online status after cancelling eviction. Only offline or evicted nodes can be deleted with UID and version. Eviction does not directly abort Jobs.

<a id="fe-ops-004"></a>

#### 3.6.4 Edit cluster build settings

| Property | Specification |
| --- | --- |
| Feature ID | `FE-OPS-004` |
| Actors | Ops, Admin |
| Trigger | Open operational settings and save |
| Preconditions | Relevant Config readable |
| Inputs | Resource rules, distribution and architecture image mappings or services |
| Outputs and postconditions | Update `spec.content` of selected Config |
| Error handling | Show parsing or save errors without claiming success |
| Acceptance criteria | [FE-AC-027](#fe-ac-027) |

**Business rules**

Maintain `build-resource`, `build-target` and `services` separately. Project forms consume the build-target projection. Only authorized users maintain raw configuration.

<a id="fe-ops-005"></a>

#### 3.6.5 Manage global build scripts

| Property | Specification |
| --- | --- |
| Feature ID | `FE-OPS-005` |
| Actors | Ops, Admin |
| Trigger | Search, create, edit or confirm deletion |
| Preconditions | Script management API available |
| Inputs | Name, content and resource version |
| Outputs and postconditions | Save verbatim or remove named script and refresh |
| Error handling | Default `rpmbuild` has no delete action. Never overwrite newer versions after conflicts. |
| Acceptance criteria | [FE-AC-028](#fe-ac-028) |

**Business rules**

The browser never executes scripts. Delete with UID and version. Editing content leaves existing Job references intact without guaranteeing immutable historical script bodies.

### 3.7 System administration

<a id="fe-admin-001"></a>

#### 3.7.1 Maintain users and project quotas

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ADMIN-001` |
| Actors | Admin |
| Trigger | Edit account or confirm deletion in user list |
| Preconditions | User and version loaded |
| Inputs | Enabled state, display name, email, role and project quota |
| Outputs and postconditions | Edit non-admin profiles or quotas and delete non-admin accounts |
| Error handling | Reject invalid quotas and preserve input on conflicts. Server protects the last valid owner. |
| Acceptance criteria | [FE-AC-029](#fe-ac-029) |

**Business rules**

Administrator edits allow only quota and identity/version preconditions. Blank means unlimited. Zero prevents new ownership. The console excludes creating users on their behalf and resetting other users' passwords.

<a id="fe-admin-002"></a>

#### 3.7.2 Manage machine accounts and Service grants

| Property | Specification |
| --- | --- |
| Feature ID | `FE-ADMIN-002` |
| Actors | Admin |
| Trigger | Create, edit or remove machine account |
| Preconditions | Secure browser randomness available for creation |
| Inputs | Name, type, token lifetime, projects and permissions |
| Outputs and postconditions | Show secret once on creation and refresh grants after editing |
| Error handling | Do not mix wildcard and named projects. Preserve draft on conflict without automatic retry. |
| Acceptance criteria | [FE-AC-030](#fe-ac-030) |

**Business rules**

Types are Runner and Service. Only Service takes project scope and `projects:update`, `builds:create` and `builds:abort`. Empty grants revoke operations. Editing preserves name, type and secret. TTL affects future issuance only.

### 3.8 API documentation

<a id="fe-docs-001"></a>

#### 3.8.1 Browse and download OpenAPI definitions

| Property | Specification |
| --- | --- |
| Feature ID | `FE-DOCS-001` |
| Actors | All visitors |
| Trigger | Open documentation, search catalog, select operation or download |
| Preconditions | Same-origin OpenAPI definition accessible |
| Inputs | Keywords and endpoint anchor |
| Outputs and postconditions | Show definitions, locate selection and allow download |
| Error handling | Report loading failures without fabricating entries |
| Acceptance criteria | [FE-AC-031](#fe-ac-031) |

**Business rules**

Use local Swagger UI for the same-origin definition. Synchronize catalog and URL fragment for deep links. No interactive API execution.

## 4. Interface specification

### 4.1 External interfaces

| Browser path | Access | Page behavior |
| --- | --- | --- |
| `/`, `/projects` | Public | Default project list |
| `/projects/:name` | Public | `tab` accepts `overview`, `builds`, `graph` and `config` for overview, history, graph and settings respectively |
| `/login`, `/register` | By login mode | Login and local registration |
| `/auth/callback`, `/auth/register` | Community login | Handle callback and complete registration |
| `/settings` | Signed in | Password and PATs |
| `/operations`, `/operations/runners/:name` | Ops, Admin | Operations and node details with aliases `/runners` and `/runners/:name` |
| `/admin/users`, `/admin/machineaccounts` | Admin | Users and machines. `/admin` opens users by default. |
| `/api-docs` | Public | Browse and download definitions |
| `/healthz` | Deployment probe | Static site check only, independent of build health |

### 4.2 Internal interfaces

Use same-origin URLs. The following interfaces support the console. Refer to each service contract for fields and error codes.

| Interface or prefix | Usage |
| --- | --- |
| `/auth/providers`, `/auth/login`, `/auth/check`, `/auth/register` | Discover login methods, log in, verify and register |
| `/auth/oauth/{provider}/callback`, `/auth/oauth/register` | Verify community callback and submit registration |
| `/auth/credentials`, `/auth/users/{name}/password` | Manage own credentials and password |
| `/apis/ebs/v1/projects`, `/apis/ebs/v1/build-targets` | Read and write projects and retrieve distributions and architectures |
| `/apis/ebs/v1/projects/{project}/` | Read builds, snapshots, details, graphs, cumulative results and Jobs. Submit to `builds` and abort through `builds/{name}/abort` or `jobs/{name}/abort`. |
| `/apis/ebs/v1/runners`, `/apis/ebs/v1/configs`, `/apis/ebs/v1/scripts` | Query and change operations resources |
| `/apis/iam.ebs/v1/users`, `/apis/iam.ebs/v1/machineaccounts`, `/auth/machineaccounts` | Manage users and machines and register machines through authentication endpoint |
| `/artifacts/v1/projects/{project}/jobs/{job}/` | Read logs from `logs/content?stream=combined` and list and download artifacts |
| `/repositories/{project}/` | Open current project release repository |
| `/openapi.json`, `/api-docs-viewer.html` | Load definition and embedded viewer |

### 4.3 Interface constraints

- Encode resource names per path segment. The site handles GET and HEAD on `/auth/register` and forwards registration POST to Gateway. SPA fallback must preserve API errors without returning successful HTML.
- Request only the fields needed to display each list. Read the full current object and version before changes. Reuse cursors only with identical query conditions.
- Use default paths for missing, empty or `default` annotations. Prefix paths with instance name for `art-` followed by digits, for example `/art-02/repositories/demo/`. Forward range requests and log progress headers through the proxy.

## 5. Capabilities and limits

### 5.1 Supported features

The bilingual console provides role-based operations, trailing log previews and downloads. Global trends, log SSE, earlier log segments, in-log search and interactive OpenAPI calls are unavailable. Mainline includes Runner summary cards. Earlier deployments may show only the list.

<a id="delete-preview"></a>

**Build deletion precheck**

For [FE-BUILD-005](#fe-build-005), the console checks each project and architecture separately before showing the delete action for non-single builds. Single builds need only meet their own deletion conditions. The server makes the final decision.

1. For each architecture with candidates on the current page, use an independent cursor to query builds matching `metadata.deletionTimestamp=null` in pages of up to 100. Include builds outside the current page and single builds hidden by filters.
2. If any build on that architecture is nonterminal, hide the delete action for all non-single builds on that architecture. Exclude candidates referenced by another build's `status.baseBuildRef.name`. Among successful releases, keep only the latest. Each candidate must match the returned name and UID.
3. While a check is pending or if it fails, keep delete actions hidden for non-single builds on the affected architecture. On failure, offer to reload the current page. Cancel stale checks when the project, tab or history page changes.

Test an active single build and a build referencing a candidate in separate cases outside the current page. Use another architecture as a control. A hidden active single build must still block deletion of non-single builds on its architecture. A baseline reference protects only the referenced build. Simulate failed queries, page changes and retries. Verify that other architectures complete their checks independently and stale responses cannot restore invalid actions.

### 5.2 Capacity and limits

| Item | Limit and meaning |
| --- | --- |
| Build creation | One request per selected architecture without cross-architecture atomicity |
| Package history and Runner lists | 20 per page by default, optionally 50 or 100. Server cursors for history and local paging for Runners. |
| Graph centers | 50 per page. Graph search covers displayed content only. |
| Log window | Last 1 MiB with refresh attempts every 5 seconds until complete |
| PAT | 5 active credentials per user, names up to 64 characters, lifetime 1–730 days with default 365 |
| Project quota | 0 to 2147483647, unlimited when unset and 20 by default for new users |
| Machine tokens | 300 to 86400 seconds |

### 5.3 Compatibility requirements

Require JavaScript, browser history, session storage and request cancellation. Machine secrets require Web Crypto. Support SPA deep links and same-origin proxying. Package history requires server sorting, continuation and remaining counts. Store language preference in `eulermaker.locale`.

## 6. Error handling and recovery

### 6.1 Failure scenarios

| Scenario | Console feedback | Recovery |
| --- | --- | --- |
| Unauthenticated or unauthorized | Prompt login or return to projects and explain denials | Verify identity and membership |
| `ProjectQuotaExceeded`, `LastProjectOwner` | Distinguish new owner quota exhaustion from missing valid owner | Adjust ownership or quota and submit again |
| Version conflict or same-name replacement | Warn that editing baseline is stale | Load new object and ask user to reconfirm |
| Build conflict or `FullBuildRequired` | Identify failed architecture and constraint | Check active builds or run full build first |
| Job abort response lost | Distinguish terminal state from uncertainty by readback | Verify UID before further action |
| Unreadable log or invalid instance | Empty content, read error or unsupported instance | Check Job annotation and service health without switching instances |

### 6.2 Recovery behavior

Reload resources using current URL and valid session after refresh. Polls and temporary selections are local to the page. For partial multi-architecture success inspect history and retry missing architectures only. Confirm deletion by disappearance on the server. Discard stale responses to avoid mixing logs and diagnostics across selections.

## 7. Security and permissions

### 7.1 Authentication

Store user tokens in the tab's `sessionStorage` and send Bearer credentials to Gateway. Community login also needs same-origin cookies. Clear callback parameters and restrict redirects. Machine accounts cannot log in interactively. Generate unpadded Base64URL machine secrets from at least 32 secure random bytes.

### 7.2 Permission matrix

| Identity or relationship | Console actions | Limits |
| --- | --- | --- |
| Anonymous visitor | Browse public projects, builds, logs, artifacts and API definitions | No resource write controls |
| Signed-in users | Create projects and manage settings | Subject to quota and login mode |
| Project builder | Start builds and abort builds and Jobs | No project maintenance or build deletion |
| Project owners | Builder operations plus project maintenance, membership and eligible deletions | Subject to ownership, version and deletion checks |
| Ops | Manage Runners, configurations and scripts | No account management |
| Admin | Operations, users and machine accounts | Administrator account forms allow only quota changes |

Evaluate system roles and project relationships independently. Use `ebs.io/member-user.<username>` labels for project controls. The matrix describes page actions. Gateway authorizes each request independently. Changing routes or buttons cannot grant server permissions.

### 7.3 Auditing

Correlate requests and responses by project, architecture, resource name, UID, version and server status. Full tracing relies on server records because the console has no independent durable audit log. Remove passwords, tokens, cookies, machine secrets and sensitive logs from diagnostics. Plaintext credentials appear only at creation.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Prepare isolated anonymous, ordinary, builder, owner, Ops and Admin sessions, a dual-architecture project, releases with baselines, Jobs in multiple phases, multiple artifact instances and online and offline Runners. Exercise local and community login separately. Simulate timeouts, conflicts and reordered responses with controlled endpoints.

Check visible controls, methods, fields, page state and refreshed resources. Verify forbidden actions never send corresponding writes. Record actual results separately from these expectations.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="fe-ac-001"></a>FE-AC-001 | [FE-ACCESS-001](#fe-access-001) | Open public project and operations links anonymously then visit administration as ordinary user | Project readable, operations require login and direct admin navigation fails |
| <a id="fe-ac-002"></a>FE-AC-002 | [FE-ACCESS-002](#fe-access-002) | Test local login, refresh, logout and provider discovery failure | Identity restored after refresh, controls disappear on logout and discovery failure exposes no fallback password form |
| <a id="fe-ac-003"></a>FE-AC-003 | [FE-ACCESS-003](#fe-access-003) | Test existing account, new registration refresh, expired context and external redirect | Existing login works, draft restored while valid, expiry requires login and external return blocked |
| <a id="fe-ac-004"></a>FE-AC-004 | [FE-ACCESS-004](#fe-access-004) | Check password in both modes, create and dismiss PAT then revoke | Password local only, full token unavailable after dismissal and active list refreshed |
| <a id="fe-ac-005"></a>FE-AC-005 | [FE-ACCESS-005](#fe-access-005) | Visit in Chinese browser, switch to English and refresh project | Navigation and actions remain English. Names, commits and logs unchanged. |
| <a id="fe-ac-006"></a>FE-AC-006 | [FE-PROJECT-001](#fe-project-001) | Filter multiple pages by distribution, sort by name and select own projects | Reset to first page with correct order and membership excluding unrelated projects |
| <a id="fe-ac-007"></a>FE-AC-007 | [FE-PROJECT-002](#fe-project-002) | Export, rename and import. Test duplicate architectures and name collision. | Server assigns fresh identity. Old status omitted and invalid input and conflicts explained. |
| <a id="fe-ac-008"></a>FE-AC-008 | [FE-PROJECT-003](#fe-project-003) | Inspect display, editor and saved data for inherited URL and ref. Reload graph. | Resolved display values stay absent from stored package. Graph tab restored. |
| <a id="fe-ac-009"></a>FE-AC-009 | [FE-PROJECT-004](#fe-project-004) | Replace branch with commit, delete another package and update via YAML | Old ref cleared. Remaining packages can inherit template and other settings persist. |
| <a id="fe-ac-010"></a>FE-AC-010 | [FE-PROJECT-005](#fe-project-005) | Change architectures, choose release, clear bootstrap repositories and edit concurrently | Distribution unchanged, clear succeeds and conflict preserves input for review |
| <a id="fe-ac-011"></a>FE-AC-011 | [FE-PROJECT-006](#fe-project-006) | Add second owner and demote original. Test last owner demotion and exceeded quota. | Valid ownership change succeeds. Last owner protected and quota cause displayed. |
| <a id="fe-ac-012"></a>FE-AC-012 | [FE-BUILD-001](#fe-build-001) | Submit specified build for two architectures with one conflict. Inspect single request. | Successful architecture retained without rollback. Failure identified and single never publishes. |
| <a id="fe-ac-013"></a>FE-AC-013 | [FE-BUILD-002](#fe-build-002) | Override A with `refs/heads/test` then open B and submit blank | Only A carries override. Neither modifies project. |
| <a id="fe-ac-014"></a>FE-AC-014 | [FE-BUILD-003](#fe-build-003) | Filter history and switch rapidly. Delay first response and fail second snapshot. | Current failure remains visible despite delayed response |
| <a id="fe-ac-015"></a>FE-AC-015 | [FE-BUILD-004](#fe-build-004) | Cancel then confirm abort during processing and refresh terminal record | Only confirmation sends request. State matches reread and terminal action disappears. |
| <a id="fe-ac-016"></a>FE-AC-016 | [FE-BUILD-005](#fe-build-005) | Run the cross-page checks in Section 5.1. Inspect older releases and the latest release with and without a predecessor. Confirm deletion and delay cleanup. | Protected builds and older releases have no delete action. The dialog distinguishes rollback from withdrawal. Cleanup sends no duplicate delete request. |
| <a id="fe-ac-017"></a>FE-AC-017 | [FE-RESULT-001](#fe-result-001) | Include duplicate failed repositories, installation failure and seed-induced skip. Filter skips. | Failure list deduplicated. Installation failure counts as success and separate skip exposes seed. |
| <a id="fe-ac-018"></a>FE-AC-018 | [FE-RESULT-002](#fe-result-002) | After publishing with InstallFailed, succeed without publishing. Compare cumulative and original details. | Cumulative still references release and counts installation failure as failure. Individual details count success. |
| <a id="fe-ac-019"></a>FE-AC-019 | [FE-RESULT-003](#fe-result-003) | Choose center with both edge types, search multiple matches and navigate both directions | Correct edge styles and directions. No change to center, node set or request count. |
| <a id="fe-ac-020"></a>FE-AC-020 | [FE-JOB-001](#fe-job-001) | Expand active Jobs with queued, running and finished work then page package history | Count excludes queued. Expanded list includes queued without terminal Jobs. History shows completed Jobs and closes old logs on navigation. |
| <a id="fe-ac-021"></a>FE-AC-021 | [FE-JOB-002](#fe-job-002) | Time out abort and return same-UID Aborted, Running or another UID | Show success, uncertainty or conflict respectively. Never resend to replacement. |
| <a id="fe-ac-022"></a>FE-AC-022 | [FE-JOB-003](#fe-job-003) | Delay logs over 1 MiB containing HTML then report Completed | Only trailing text displayed without executing markup. Reads never overlap and polling stops. |
| <a id="fe-ac-023"></a>FE-AC-023 | [FE-JOB-004](#fe-job-004) | Use art-02 for historical Job and default for project. Include incomplete and non-RPM files. | Prefixed downloads, default repository and no links for incomplete or non-RPM files |
| <a id="fe-ac-024"></a>FE-AC-024 | [FE-OPS-001](#fe-ops-001) | Filter nodes including offline entries by label then supply invalid expression | Summary stays global and invalid input preserves previous results |
| <a id="fe-ac-025"></a>FE-AC-025 | [FE-OPS-002](#fe-ops-002) | Delete custom label, clear taints and edit same field concurrently | Other labels preserved, taints cleared and conflict prevents overwrite |
| <a id="fe-ac-026"></a>FE-AC-026 | [FE-OPS-003](#fe-ops-003) | Evict busy node, cancel eviction, await heartbeat and try online removal | No abort request. Heartbeat restores online state and removal remains unavailable. |
| <a id="fe-ac-027"></a>FE-AC-027 | [FE-OPS-004](#fe-ops-004) | Update test distribution mapping and reload form. Test invalid YAML. | Valid mapping changes options. Invalid content reported without overwriting other settings. |
| <a id="fe-ac-028"></a>FE-AC-028 | [FE-OPS-005](#fe-ops-005) | Save script with special characters, reopen and delete. Inspect default. | Verbatim content, confirmed custom deletion and protected default |
| <a id="fe-ac-029"></a>FE-AC-029 | [FE-ADMIN-001](#fe-admin-001) | Set administrator quota to zero. Check request, delete controls and ordinary user editor. | Admin profile and role omitted and deletion blocked. Ordinary profile editable. |
| <a id="fe-ac-030"></a>FE-AC-030 | [FE-ADMIN-002](#fe-admin-002) | Create Service, dismiss secret, change TTL, clear grants and inspect Runner form | Secret unavailable afterwards, issued expiry unchanged, grants revoked and Runner has no project grants |
| <a id="fe-ac-031"></a>FE-AC-031 | [FE-DOCS-001](#fe-docs-001) | Filter anonymously, copy link, refresh, download and inspect controls | Same operation selected, definition readable and no interactive execution control |

## 9. References

- [Frontend design (Chinese)](../../zh/design/frontend.md)
- [Frontend operations guide](../../../frontend/README.md)
- [Gateway functional specification](ebs-gateway.md)
- [API Server functional specification](ebs-apiserver.md)
- [Controller Manager functional specification](controller-manager.md)
- [Runner functional specification](runner.md)
- [Configuration model](../design/data-models~config.md)
- [Access control](../concepts/access-control.md)
