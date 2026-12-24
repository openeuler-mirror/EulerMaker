# Script Data Model and Usage Contract

[中文](../../zh/design/data-models~script.md) | English

## 1. Responsibilities and update model

Script manages executable scripts; `Config/build-target` manages images and `Config/build-resource` manages resource requirements. `rpmbuild_script` in `Project.spec.buildPayload` and `BuildInfo.spec.buildPayload` selects a global script. Job records Script metadata observed at creation in `spec.scriptRefs`. For CT builds, Runner writes the JSON Job payload to `/workspace/payload.json` for the script to read.

Script spec contains only `content`, supports in-place updates, and uses `resourceVersion` to prevent concurrent overwrites. There are no separate revision objects or historical content storage. Job records the observed name, UID, and resourceVersion, but does not pin a content version. Sections 3 and 4 describe references and execution.

BuildInfo Controller assembles Job payload from an empty object, supplying only recognized configuration and derived fields. Other custom fields in `buildPayload` are not automatically available to Script.

### Source inputs and retrieval

All build types receive `origin_url`, `origin_ref`, `clone_url`, and `commit_id` from Snapshot's frozen inputs and resolution results, not directly from user buildPayload. `origin_ref` uses the package's `spec.packageRepos[].ref`, falling back to `spec.defaultRef` when empty, and preserves the full `refs/...` value. It is empty when only a commit is configured without a reference. It supplies reference context, does not prove that the pinned commit belongs to that branch, and must not turn a tag or PR ref into a branch name. Runner generates local payload.json using its [address resolution rules](runner.md). Scripts fetch through `clone_url` and check out the pinned `commit_id`. Missing, invalid, or unavailable commits fail explicitly, without falling back to a remote default branch or dynamic reference.

With `source_plan`, the default script fetches pinned commits for each source using the [multiple-source flow](#8-multiple-source-manifests-and-script-consumption). Without a plan, the existing primary-package path runs `git clone --no-checkout`; if the commit is absent locally, it runs `git fetch --no-tags origin <commit_id>` up to three times, waiting two seconds between failed attempts, then performs a detached checkout. Success still depends on the remote permitting SHA-based retrieval and retaining the object; this flow does not retain remote commits.

Single- and multiple-source builds require no project switch. The script checks out with `GIT_LFS_SKIP_SMUDGE=1`, verifies `HEAD`, and runs `git lfs ls-files --include= --exclude= HEAD` per repository. Only commits with LFS files need downloads. `.gitattributes` marks LFS paths, not endpoints. Git Server mirrors only Git objects. For LFS, the script sets `origin` to that source’s `origin_url` and honors the pinned `.lfsconfig` endpoint, falling back to the upstream repository. Never change commits or infer repository addresses from package names.

The script configures repository-local filters with `git lfs install --local --skip-repo`, then runs `git lfs pull --include= --exclude= origin` with path filters cleared. Each repository gets at most 10 attempts, two seconds apart. Plain Git sources require no LFS installation. LFS sources require `git-lfs` and endpoint connectivity in the build image. Detection errors, failed downloads, or remaining pointers stop preparation with sanitized diagnostics before staging, exports, or the build.

After copying sources into `rpmbuild/SOURCES` and `SPECS`, installing build dependencies, and applying the package adaptations below, the script clears `/workspace/source` as container root, including hidden files such as `.git`, leaving the directory empty. Exit cleanup runs again after clone, adaptation, or later build failures and handleable INT/TERM signals. Cleanup failures are logged without replacing the original result. Never follow symlinks at or within the source directory, or delete build directories/artifacts. SIGKILL and container/host failures cannot guarantee exit cleanup; Runner's workspace reclamation remains the fallback.

PR refs resolve during Snapshot processing; the full ref is preserved as payload `origin_ref`, without an additional `build_type`. The default script's `load_payload` reads it into the same-named shell variable: absent/empty remains empty, non-string values fail, and values are never executed as shell code. It does not substitute `origin_ref` for `commit_id` during checkout. Custom Scripts must follow the same pinned-commit contract and may log the actual checked-out commit.

For Source/Patch downloads, the default script first runs `rpmspec -P`. If an expanded HTTP(S) URL still contains an unexpanded `%{...}` macro, warn and skip that item while continuing other downloads; URL encoding such as `%20` is unaffected. `rpmspec` failure or download failure for a normal URL still fails the script, without parsing the original spec as a fallback. Skipping a download does not guarantee success: later build steps report missing required files unless another source, such as the repository, supplies them.

### Package source adaptations

These temporary package-name adaptations apply only to Jobs without source_plan. Planned Jobs skip them and do not infer refs from SOURCE. Packages needing associated sources or extra exports should adopt [multiple-source manifests](#8-multiple-source-manifests-and-script-consumption), coordinating manifest migration with component upgrades.

The default script includes the following `package_name` rules without adding Project or Job API fields. Adaptations run after dependency installation and before Source/Patch downloads; archives go into `rpmbuild/SOURCES`. Ordinary packages are unaffected.

| Package repository | Source preparation |
|--------------------|--------------------|
| `kernel` | Read the kernel ref from `SOURCE` at the current pinned commit, fetch `https://gitcode.com/openeuler/kernel.git`, and create `kernel.tar.gz` with a top-level `kernel/` directory. Create `patches.tar.bz2` when `patches/` exists. Skip when `origin_url` contains `kunpengcompute`. |

Exclude `.git*` from source archives. Kernel `SOURCE` accepts branches, tags, full refs, and commits. Resolve short SHAs after a full clone; use shallow fetch for other references. Never execute SOURCE contents.

The kernel package reuses its Snapshot-pinned checkout. Dynamic references in kernel SOURCE are not Snapshot-pinned and may drift across retries. Build containers must reach the kernel upstream; patch archiving also requires `bzip2`.

Adaptations use separate temporary directories removed on success or failure, never leaving associated repositories in SOURCES. Runner workspace reclamation handles uncatchable failures such as SIGKILL.

### Build environment parameters

When present, `BuildInfo.spec.buildPayload.macros` is copied unchanged to Job payload `macros`. The default script requires a string array. Missing, null, or empty arrays leave user macro files unchanged; other types fail explicitly. Write each entry verbatim as RPM macro-file content followed by a newline: do not add `%define`/`%global`, sort, deduplicate, or execute via shell `eval`/`source`. Empty strings and multiline macros retain their meaning.

Before installing dependencies or parsing specs, append macros to `/root/.rpmmacros`, preserving image-provided macros and inserting a newline between existing and new contents. For non-root builds, append the same macros to `/home/eulermaker/.rpmmacros` after user creation and before `rpmbuild`, adjusting ownership. Thus root's `dnf builddep` and `rpmspec -P`, and the build user's `rpmbuild`, load project macros. Duplicate names follow RPM loading order; spec definitions can still override them. Macros may contain RPM shell/Lua expansion and are not inert data; see BI-02 in Section 21.1 of the BuildInfo Controller design for management-plane parsing risks.

Before installing `gcc_secure`, preinstall packages, or spec build dependencies, the default script runs `dnf distro-sync -y --allowerasing` with the same Job repository configuration and priorities. This synchronizes installed RPMs, including image-provided build tools such as `debugedit`, to available repository versions; it may upgrade, downgrade, or remove conflicting packages. Synchronization failure stops the build. When no Job repositories are configured, the existing image repositories are used.

The default `rpmbuild` script reads the `preinstall` string array from Job payload, derived from frozen `BuildInfo.spec.buildPayload`. It uses the Job's RPM repositories for `dnf install` before `dnf builddep`. Missing, null, or empty arrays supply no project packages; other non-array values or empty package names fail the build. This handles only the project-level preinstall list, not legacy `exclude_*` conditions.

The controller writes the selected RPM names to `payload.prefer` as a space-separated string. The default script adds them to the preinstallation list without duplicating entries and installs them before `dnf builddep`, even when `preinstall` is empty. Update `Script/rpmbuild` on existing clusters. Startup preserves existing scripts.

The BuildInfo Controller matches the `skip_check` list per spec and passes only the result to the script. With `skip_check: true` in the Job payload, the default script adds `--nocheck` only to the final `rpmbuild -ba` command for both root and non-root users. This does not affect `rpmspec`, `dnf builddep`, post-build installation checks or tests in other stages such as `%build`. Update `Script/rpmbuild` on existing clusters; startup does not overwrite it.

`BuildInfo.spec.buildPayload.use_root` lists package repository names. Matching Jobs receive `use_root: true`, and the default script runs `rpmbuild -ba` as root. Otherwise, after dependency installation and source preparation, it assigns `/workspace/rpmbuild` to `eulermaker` and runs `rpmbuild -ba` as that user. Before building, it writes Maven `settings.xml` for the actual build user: `/root/.m2` for root, `/home/eulermaker/.m2` otherwise. By default, all Maven repository requests go through the Huawei Cloud mirror, with local storage in that user's `.m2/repository` and directories owned by the build user. Other preparation, artifact copying, and installation checks still run as root. Images must provide `useradd` and `runuser`.

`BuildInfo.spec.buildPayload.use_xz` lists package repository names. Matching Jobs receive `use_xz: true`. Before `rpmbuild`, the default script additionally archives every non-hidden SOURCES directory as a same-named `.tar.xz`; otherwise it uses `.tar.gz`. Original directories remain. Images require `tar`, and `xz` when use_xz is enabled.

`BuildInfo.spec.buildPayload.unuse_gcc_secure` also lists package repository names. Matches receive `unuse_gcc_secure: true`. Normally, before preinstallation and `dnf builddep`, the default script installs `gcc_secure` from Job repositories; it skips this when the flag is true or `package_name` is `gcc-10`. BuildInfo Controller always derives package_name from the package repository name; only the script applies the gcc-10 exception.

After payload validation but before source preparation or dependency installation, write `spec_file_name` to container file `/.build.command` with mode `0644`, readable by root and non-root build users. `gcc_secure` matches it against `%gcc_secure_exclude`, preserving the legacy spec-filename exclusion rule. Its content is neither the package repository name nor a shell command to execute.

On a cache miss, a Job that has not fetched its script may receive updated content; cache hits reuse previously fetched content. Started execution attempts use local copies without hot updates. Different Jobs in one Build, and different attempts of one Job, may use different contents; historical script replay is not guaranteed.

<a id="build-uid"></a>

### Non-root build UID

[Runner allocates and releases the build UID](runner.md#build-uid). The default script uses it only inside the current container and never selects or releases a UID itself.

1. `use_root: true` still runs as root. Non-root builds use Runner's `EBS_BUILD_UID` without repeating format or range checks. If it is unset or empty, keep the existing account's UID or let the system assign one when creating the account. Concurrent Jobs may then share a UID.
2. After installing dependencies and preparing sources, create `eulermaker` with `useradd`. For an existing account, run `usermod -u` only if an assigned UID differs from the current one. Reject an existing account with UID 0. Let the system commands detect UID conflicts and fail the build on any command error without falling back to root.
3. Ensure the account can read and write `/home/eulermaker`, Maven settings, RPM macros, and `/workspace/rpmbuild`, then execute `rpmbuild` via `runuser -u eulermaker`. Do not follow symlinks outside these directories or recursively change ownership of all of `/workspace` or shared mounts. Dependency installation, artifact copying, and installation checks still run as root.

Tests cover disabled allocation, root builds, new and existing accounts, UID changes, account conflicts, missing variables, and symlink protection.

### Build directories, environment, and artifact results

The default build directory is `/workspace/rpmbuild`. `dnf builddep`, `rpmspec -P`, and `rpmbuild` explicitly receive `--define "_topdir $topdir"`, keeping dependency parsing, Source/Patch expansion, and building in the same directory instead of relying on `$HOME/rpmbuild`. Set `TERM=xterm-256color` before building.

After successful `rpmbuild`, collect RPMs from RPMS and SRPMS. Binary RPMs are not required, nor is at least one RPM required. Without binary RPMs, skip DNF installation checks and write `{"status":"Succeeded"}`; this does not mean installation was validated. With binary RPMs, run installation checks and translate only `nothing provides ... needed by ...` into `InstallFailed` and `missingDeps`. Log other DNF check errors and write Succeeded. Failure of the build command itself still fails the build.

Script success does not guarantee subsequent process-repository materialization. See [Artifact Manager](artifact-manager.md) for RPM count, format, and integrity requirements, and [Runner](runner.md) for result-file and final Job-state contracts.

### Build-stage file signing

File signing runs in spec build steps or `brp-ebs-sign` before RPM packaging; it is distinct from PostRun RPM sealing. Follow the [Runner file-signing proxy](runner.md#88-build-stage-file-signing-proxy) contract: the build client reads/writes files, retries, and validates results; Runner only adds identity and streams through the current Job's Unix socket.

Runner mounts a read-only directory containing only `/run/ebs-signing/sign.sock`. After `dnf builddep`, the default `rpmbuild` checks `/usr/lib/rpm/brp-ebs-sign` when the Runner signing directory exists. It installs a temporary copy bundled with the Script inside the current build container if the helper is missing or uses the legacy Publisher or standalone Python client. It preserves helpers that support the socket and unrecognized custom scripts. Remove this fallback once all target distributions ship the embedded client in `openEuler-rpm-config`.

Before upgrading Runner, migrate custom scripts that use the standalone client to `brp-ebs-sign`. The client uses Python 3's standard library; root and non-root builds launched with runuser use the same fixed path without sensitive environment variables. Custom Scripts/images must follow this contract too.

Only `brp-ebs-sign` maintains types and key names; see [Artifact Manager authorization](artifact-manager.md#72-authorization-and-policy-configuration). Runner does not duplicate them. The client delivers `<original-file>.sig` only after fully validating the response. Scripts consume it and replace the original as specified only after the current call succeeds. Any failure exits nonzero and fails the build step; denied permission, disabled service, or exhausted retries are not success. Preserve actual file permissions; do not probe authorization with empty files, fabricate legacy `/lkp/scheduled/job.yaml`, or inject Runner Tokens/Signatrust configuration into build containers.

`brp-ebs-sign` preserves `--efi`, `--kernel`, `--module`, `--ima-digestlist`, and `.sig` output. Original specs/source scripts still own EFI decompression/recompression, module filtering, and replacement; module inputs must be uncompressed `.ko` files.

The default script preserves the kernel spec's `openEuler_check_EBS_perm` probe. Only a `403 SigningDenied` response for `--module test_openEuler_sign.ko` containing a single newline returns 2. The spec then skips remote signing and retains native module signing. A successful probe preserves the spec's remote signing conditions and each file still requires authorization. Runner ownership failures can also produce `SigningDenied`, so the response alone cannot identify the project type. Legacy automatic `brp-digest-list` triggering has not migrated; the helper handles only explicitly triggered `--ima-digestlist` calls.

In Runner builds, `brp-ebs-sign` removes stale `.sig` files before invoking the client. Except for the probe denial above, signing failures remove the output and return 1. Callers must propagate signing and replacement failures to `rpmbuild`. The default script skips artifact collection if `rpmbuild` fails.

For a recognized `SOURCES/sign-modules-openeuler` in this build's copy, remove signing-output redirection to `/dev/null` to retain client errors. Limit each batch to eight modules, matching Artifact Manager's default concurrency; Runner adds no signing-concurrency limit. Log the total initially and cumulative completed/total after each wholly successful batch. Wait for each subprocess and aggregate exit codes. On any signing or replacement failure, wait for the rest of that batch, exit, and dispatch no further batches. Correct batch boundaries so the last module is signed. Unrecognized content fails instead of receiving silent or partial replacements. Preserve module filtering and signature checks, and never modify upstream repositories.

Existing deployments must update `Script/rpmbuild`; apiserver initialization creates missing defaults only and never overwrites existing scripts on upgrade/restart. Default script tests cover compatibility with older packages, permission probes, module batching and failure propagation. Real EFI/KO/IMA files and Signatrust integration still require acceptance testing.

## 2. Resource and API

Add cluster-scoped `ebs/v1 Script` and `ScriptList`, plural `scripts`, persisted in Elasticsearch. All Projects share the same scripts, without namespaces, Project overrides, or a reserved default scope.

```yaml
apiVersion: ebs/v1
kind: Script
metadata:
  name: rpmbuild
spec:
  content: |
    #!/bin/bash
    set -euo pipefail
    # Example entrypoint; the image supplies the build tools.
    exec /usr/local/bin/build-rpm --config /workspace/payload.json
```

API paths:

```text
GET/POST     /apis/ebs/v1/scripts
GET/PUT/PATCH/DELETE /apis/ebs/v1/scripts/{name}
```

Delete requests may include `DeleteOptions.preconditions.uid` and `preconditions.resourceVersion`. Changed objects return 409, preventing deletion of an updated or same-name recreated script. Deletion without preconditions is also allowed. Apiserver does not restrict deletion by name; the frontend provides no delete action for default rpmbuild. Deletion does not check historical Job references; Jobs that have not successfully fetched the referenced content may fail.

Provide a cluster-level list, without `/status`. Scripts are not automatically reclaimed. Frontend deletion requires explicit operator confirmation and does not prevent later read failures in referencing Jobs.

Apiserver validation:

- `content` is nonempty UTF-8 without NUL, with no separate content-size limit. Do not normalize newlines or trailing whitespace. The common request-body limit applies (currently 3 MiB by default), as does Gateway's limit when accessed through it.
- The first content line starts with `#!` and a nonempty absolute interpreter path, such as `#!/bin/bash`; images supply the interpreter and dependencies.
- PUT/PATCH may update content and allowed metadata under existing resourceVersion conflict checks.
- Names are required, cluster-unique DNS subdomains. Reject `metadata.namespace` and `generateName`.

Do not store passwords, Tokens, private keys, or other credentials in scripts. Use the independent task-credential mechanism instead of distributing secrets through script content.

## 3. Selection and Job payload

Project may set `rpmbuild_script: custom-script` in `spec.buildPayload`. It names a global script, not a Project-private script. Build Controller copies buildPayload unchanged when creating BuildInfo; later Project changes do not affect existing BuildInfo objects.

BuildInfo Controller validates frozen `BuildInfo.spec.buildPayload`. Empty payload or absent/empty-string rpmbuild_script selects global rpmbuild. Invalid YAML, non-map top levels, non-string script names, or invalid DNS subdomains stop dispatch. Project configuration fixes affect only newly created BuildInfo objects. [BuildInfo Controller](controller-manager~buildinfo-controller.md) defines abort and cross-resource convergence after failure.

Before creating the first Job in a reconcile cycle, GET the selected Script and reuse its name, UID, and resourceVersion in the single-element `spec.scriptRefs` of subsequent new Jobs in that cycle. Reread next cycle. Transient GET failures are retryable; confirmed existing Jobs do not require Script reads, and Project changes do not rename scripts in existing Jobs.

```yaml
spec:
  runtime: ct
  scriptRefs:
    - name: rpmbuild
      uid: 61304b92-72cf-4a41-8bf7-8e0a9d14f6a5
      resourceVersion: "v1:12:3"
```

`scriptRefs` records observations at creation, not pinned content. An empty array uses the image entrypoint. Otherwise, retrieve all scripts in order: the first is the main script/container entrypoint, and the rest are available for it to call. Names must be unique. On cache miss, Runner GETs Script without requiring returned UID/resourceVersion to match observed values. A same-name replacement after deletion may also be used by a Job that has not fetched its script yet.

## 4. Runner retrieval and execution

Script currently supports the CT executor; Scheduler does not read scripts. Runner retrieves and validates all scripts before starting the business container and never executes their contents on the host. Other executors explicitly reject script-execution requests.

See [Runner CT runtime](runner.md#81-ct-container-runtime) for caching, validation, file persistence, and entrypoint override, and [failure handling](runner.md#9-failure-handling) for retrieval failures/retries. Scripts read `/workspace/payload.json` and write artifacts/result files. Execution adds no Job phase/stage and follows existing timeout/abort rules.

## 5. Permissions

Gateway validates identity and operation permissions. Script access is not filtered by Project membership; apiserver validates Script objects.

| Identity | Permissions |
|----------|-------------|
| Ops, Admin | Create, read, list, update global script content and allowed metadata, and delete scripts |
| Ordinary authenticated user | Read/list global scripts, no writes; changing Project script selection still requires Project update permission |
| Anonymous caller | No access |
| BuildInfo Controller internal service identity | Read global scripts by name and write their metadata into Job |
| Runner machine identity | Read/list global scripts, no writes |
| Service machine identity | No reads or writes |
| Scheduler | No new permissions |

Global scripts are readable by authenticated Users, including Ops/Admin, and Runners. Do not store Project-private data or credentials. Service Tokens receive 403; anonymous requests and invalid Tokens receive 401. Reads and writes use authenticated rate limits. Script reads do not authorize arbitrary Job execution, which still requires existing binding checks.

## 6. Initialization and implementation scope

Apiserver embeds an rpmbuild Script template and initializes the same-named global object before readiness, without command-line configuration. Create only when missing; never overwrite operator changes. Upgrade content through PUT/PATCH of the existing object. Real entrypoints must match image tools and payload contracts; Section 2's example is not a usable default script by itself.

Implemented: public Script types, deepcopy/OpenAPI, apiserver APIs, ES storage, content validation, update conflict checks, default rpmbuild initialization, Gateway permissions, and frontend operator script management. BuildInfo Controller records observed metadata in new Job scriptRefs. Runner caches/retrieves referenced scripts, validates content, and executes them as CT entrypoints.

Remaining integration:

1. Add Script resource mapping to ebsctl.
2. Complete Gateway HTTP integration and exceptional-abort tests.

## 7. Composition when creating Jobs

With Script support, BuildInfo Controller creates new Jobs as follows:

1. Use frozen `BuildInfo.spec.image` directly; see [Config build workflow](data-models~config.md#25-build-workflow).
2. Read `Config/build-resource` and resolve each field through table defaults, package name, and architecture; see [build-resource content](data-models~config.md#3-build-resource-content).
3. Parse buildPayload.rpmbuild_script, default to rpmbuild, read Script, and construct a single-element scriptRefs as in Section 3.
4. After successful parsing, submit image, resource requirements, observed Script metadata, and payload in one Job-create request. Parsing/read errors prevent dispatch of that new Job.
5. Reuse existing Jobs without rewriting them for configuration changes. For unknown create results, confirm the original write intent first.

Images freeze at BuildInfo creation, giving all Jobs of one Build the same image reference. Resource requirements and Script observations are recorded at Job creation without a cross-object atomic snapshot. Runner retrieves content before execution; Section 1 describes when updates take effect. Each resource's documentation defines its permissions, initialization, and error rules.

## 8. Multiple-source manifests and script consumption

Public types, manifest validation, Snapshot resolution, Job source_plan admission, Build/BuildInfo consumption, Runner address conversion, and default rpmbuild source preparation are implemented. Enabling them still requires updating deployed Runner/Script, package-maintainer manifests, and validation of real RPM builds.

### 8.1 Goals and boundaries

An RPM package may combine a primary package repository with several associated Git repositories. Maintainers declare relationships in the repository; Snapshot pins every commit; Runner only resolves access addresses; the default rpmbuild script retrieves planned sources, processes exports, and builds RPMs. This flow does not maintain kernel/Kata/kuasar package-name branches in generic rpmbuild or require associated repositories to follow the primary package's PR ref.

Initial scope:

- Project PackageRepo still selects the primary repository. Spec discovery stays there; associated sources do not introduce specs or build nodes.
- Associated sources declare commitID, full ref or a refFrom manifest selector; Snapshot pins the result. No recursive refFrom resolution, arbitrary commands or template expressions.
- Add no separate API resource. Extend package-level Snapshot status and Job JSON payload; do not copy manifests into Project.
- Source preparation runs serially before RPM building in the same business container, without a preparation container. Builds are not guaranteed offline: DNF dependencies and HTTP Source/Patch downloads outside the manifest retain their existing flow.
- This pins source inputs, not mutable Script content, image digests, dependencies, or toolchains, and does not claim byte-for-byte reproducible artifacts.

Responsibilities: package repositories maintain declarations; [Snapshot Controller](controller-manager~snapshot-controller.md#55-multiple-source-resolution) pins inputs; [Build Controller](controller-manager~build-controller.md#incremental-seeds-for-multiple-sources) compares complete inputs; [BuildInfo Controller](controller-manager~buildinfo-controller.md#multi-source-dispatch) delivers plans; [Runner](runner.md#71-multiple-source-address-resolution) converts addresses; rpmbuild fetches, checks out pinned commits, processes exports, and builds. See [shared data models](data-models.md#multi-source-snapshots-and-execution-plans). Git Server does not interpret packaging rules.

### 8.2 Package repository source manifest

The manifest is fixed at repository-root `.ebs-sources.yaml`, with no Project path override. Absence means no associated sources or extra exports. Invalid existing content fails rather than being treated as absent. Accept only ordinary Git blobs; never follow symlinks to read manifests.

This Kata example uses both pinned commits and a branch ref. Maintainers supply URLs, references, and archive names. The example SHA is a placeholder and must be replaced with a real full commit:

```yaml
version: 1
sources:
  - name: kernel
    url: https://gitcode.com/openeuler/kernel.git
    commitID: "0123456789abcdef0123456789abcdef01234567"
  - name: kata_integration
    url: https://atomgit.com/src-openeuler/kata_integration.git
    ref: refs/heads/openEuler-24.03-LTS-Next
exports:
  - source: kernel
    archive:
      path: kernel.tar.gz
      prefix: kernel
  - source: kata_integration
    archive:
      path: kata-integration-1.2.tar.gz
  - source: main
    archive:
      path: kata-containers-1.2.tar.gz
```

#### Sources and references

- Initial `version` accepts only integer `1`. Reject unknown fields, duplicate YAML keys, multiple documents, and alias expansion. Parsing errors are package-level failures.
- Reserved `main` denotes Snapshot's pinned primary repository and cannot be redeclared in sources. Associated names are unique, with 1–63 lowercase letters, digits, hyphens or underscores, starting and ending with a letter or digit (for example, `kata_integration`).
- Each source requires url; refFrom, commitID and ref may all be omitted to inherit the primary branch; refFrom excludes both direct fields. As with PackageRepo, both may be supplied; commitID takes precedence and ref is context only. Never fall back to ref if the commit is unavailable. Both supplied fields must pass format validation.
- commitID is a full 40-character lowercase hexadecimal SHA-1, not a short SHA. ref is a valid full `refs/...` branch/tag/PR reference. Reject short names, refspecs, wildcards, revision expressions, and surrounding whitespace. When ref, commitID and refFrom are all omitted, inherit the Snapshot primary package’s effective branch (packageRepos.ref, otherwise frozen Snapshot.defaultRef), requiring a valid refs/heads/... reference. A primary tag, PR ref or missing branch context requires an explicit associated selector. Missing explicit or inherited refs fail without fallback; persisted commits never follow later branch movement.
- `refFrom: {source: kernel-package, manifestSource: kernel}` selects a version from the manifest at a pinned source commit, falling back to fixed SOURCE only when the manifest is absent, including main. Dependency chains are supported; cycles are rejected. Version remains 1; see [manifest selection](../concepts/sources.md#selecting-associated-source-versions-from-a-manifest) for format, 4096-byte limit and deployment requirements.
- URLs use Git Server's supported controlled protocols and credential mechanisms. Reject embedded passwords/Tokens, arbitrary Git remote helpers, and local paths. Never store private keys in manifests, Snapshot, or Job.
- Different sources using the same URL may pin different commits. Identity is package name plus source name; do not merge by URL or apply the primary repository's cross-package commit conflict rule. Scripts isolate checkouts per source in private Job workspaces; no cross-Job source cache is added.

Build PR annotations affect only main. To test an associated PR, maintainers explicitly specify its full ref or commitID; never copy the primary PR number automatically. Once resolved and persisted by Snapshot, a ref's commit no longer follows PR updates. A new Snapshot may resolve it again.

#### Exports and layout

Each exports entry specifies source, optional subdir (default repository root), and exactly one of directory or archive:

- `directory`: copy selected directory contents into the given relative SOURCES directory.
- `archive.path`: relative file path under SOURCES; infer format from `.tar`, `.tar.gz`, `.tar.xz`, or `.tar.bz2`, rejecting other suffixes without a separate format setting.
- `archive.prefix`: top-level relative directory for archive members; omit to archive contents directly. `subdir: patches` with `prefix: patches` can produce kernel patch archives.
- Optional exclude lists file/directory paths relative to the selected subdir, matching each path and descendants by components, without glob, regex, or shell syntax. Kuasar may explicitly exclude spec files. Always exclude Git metadata `.git`; do not follow gitlinks or initialize submodules.

Manifests do not expand spec macros such as `%{version}`. Output names are explicit literals maintained alongside Source0/Source1, allowing Snapshot to freeze plans without executing RPM macros.

All paths must be normalized relative POSIX paths. Reject absolute paths, backslashes, empty components, `.`, `..`, and NUL. Omitted subdir selects the repository root; `..` is forbidden. Reject duplicate outputs, ancestor/descendant conflicts between files and directories, and overwrites of `.git` or preparation-internal files.

Primary spec/ordinary files still copy into SPECS/SOURCES under existing rules. Export collisions with them also fail, never silently overwrite. Repositories should remove duplicate archives that manifests will generate. Symlinks must not let reads/writes escape selected source trees; archives may retain relative links within the tree without following links to external files.

Recursive manifests, Git submodules, arbitrary download URLs, and custom preparation commands are unsupported. Manifest-declaring packages requiring them must explicitly fail with an unsupported-capability explanation, not produce incomplete archives. Git LFS uses the pinned-commit flow below without new manifest fields.

#### Fixed limits

Initial limits are internal constants, not CLI settings: manifest size 64 KiB, at most 16 associated sources and 32 exports per package, and path length 512 bytes. Exceeding them is a package-input error. Never parse truncated Git output. Source volume and preparation duration also remain subject to Job disk resources, execution timeouts, and cancellation, not merely manifest-size limits.

### 8.3 Script consumption and package migration

The default rpmbuild script reads source_plan directly from `/workspace/payload.json`. It does not request service configuration, hold Runner machine credentials, or reread repository manifests to replace the plan:

1. Read version, manifest_present, sources, and exports. API Server performs full business validation; the script does not duplicate source naming conventions/length limits, source/export counts, or relationships between manifest and export declarations. Retain protocol-version checks, execution-address and Git-argument safety, pinned-checkout confirmation, and actual filesystem checks for path boundaries, symlinks, and directory/output collisions. Source names and spec filenames must be safe single path components. Unknown versions, missing pinned commits, and unconverted logical clone_url values fail explicitly; never ignore the plan and fall back to package-name adaptations or execute manifest values through eval or concatenated shell commands.
2. Fetch each pinned commit_id through its clone_url, perform detached checkout, and verify HEAD exactly matches the plan. Place main at `/workspace/source` and associated sources/intermediate outputs under this Job's `/workspace/.ebs-sources`, isolated by source name. Never reselect versions through origin_ref, remote default branches, or SOURCE. Unavailable commits fail without substitution.
3. Validate symlinks and file types; reject submodules when a manifest is declared. Apply the [source retrieval rules](#source-inputs-and-retrieval) independently to main and each associated source. Wait for all sources before staging or exporting. Recheck subdirectories, symlinks, and output conflicts before export.
4. Stage primary spec/ordinary files into this Job's SPECS/SOURCES staging directories, generate exports, check collisions, and publish preparation results. Archives filter Git metadata, sort relative paths, set uid/gid/mtime to 0 and uname/gname to empty, and omit original filename/current time from gzip headers. Preserve source modes and relative in-tree symlinks. Compression-tool versions remain build-environment constraints. Only after every source/export completes proceed to dependency installation, Source/Patch downloads, and rpmbuild.

Ordinary packages without manifests receive no source_plan and use top-level clone_url/commit_id through the existing primary-source path, retaining temporary package adaptations, and directory archiving while still checking out pinned commits. Declared manifests always produce plans, including empty manifests and main-only exports. These Jobs have no implicit extra archives or legacy adaptation fallback. Existing plans with manifest_present=false still execute as supplied. Custom-command Jobs do not automatically run this flow; custom Scripts claiming protocol support must implement the same constraints.

Preparation shares the business container's Git, CAs, archive tools, and Job timeout. It requires no host Git, separate Runner preparation program, or read-only `/workspace/prepared-sources` mount. The initial version does not cache/recover partial preparation, add ready files, or create digest checkpoints. Reexecution first clears temporary content owned by this script and prepares the entire pinned plan again; directory/archive existence never proves completion. Runner recovery of an already-running container must not rerun the script; PostRun upload retries do not rerun preparation.

Preparation logs include source/export counts. Per source, log pinned commit, fetch duration, checkout verification, and LFS download start/completion when applicable. Each export logs index, source name, escaped relative output path, start/completion, and duration; archives also log output bytes. Log primary-file staging, publication, and total duration separately to distinguish retrieval, LFS, and archiving. Never log repository/LFS URLs, credentials, file bodies, or per-file progress, and do not interpret stage logs as download percentages. Failed stages emit no matching success-completion log.

Any fetch, checkout, verification, or export failure logs source name, stage, and redacted diagnostics, reports build failure through the existing result-file contract, exits nonzero, and skips rpmbuild. Do not expose Tokens, credentials, complete manifests, or source bodies. Preparation and RPM building share the container log stream without a new Job phase. Handleable INT/TERM first terminate/reap subprocesses, then clean temporary files; SIGKILL/node failure relies on Runner workspace reclamation.

Later `archive_source_directories` must not overwrite generated archives. Manifest-declaring packages create extra archives only through exports instead of automatically archiving every SOURCES subdirectory; packages without manifests retain existing rules. Only after all exports finish may the script clean `/workspace/source` and associated temporary directories, never deleting main content still needed by exports. Preserve SPECS/SOURCES files used by later build steps. Repeat temporary cleanup on exit without replacing original results on cleanup failure. All directories remain covered by Runner Job-workspace cleanup, which waits until execution and uploads stop.

| Package | Manifest expression |
|---------|---------------------|
| kernel | Directly declare the kernel source repository's commitID or full ref and export kernel.tar.gz; export main's patches subdirectory as patches.tar.bz2. Repositories needing no adaptation omit those exports instead of relying on URL substring detection |
| kata-containers / kata-containers-go | Use this section's example, directly declaring kernel/integration commitID or ref; export main as Source1 or declare kernel-package and select its manifest source through refFrom (SOURCE only when the manifest is absent) |
| kuasar | Directly declare kernel source commitID/ref or refFrom selecting kernel in the kernel-package manifest; export main as kuasar-openeuler.tar.gz with prefix kuasar-openeuler, explicitly excluding unneeded spec files |

With commitID, associated-version updates require manifest changes reviewed with the primary package commit. With ref only, a new Snapshot may resolve a newer commit without a manifest change. Maintain archive version names alongside the spec; do not move spec macro execution into the management plane. With refFrom, new Snapshots read the manifest selection at the supplying source’s pinned commit (SOURCE only if the manifest is absent) and persist refValue before resolving the target commit. This does not automatically trigger rebuilds.

### 8.4 Implementation sequence and deployment constraints

1. Public API/Snapshot validation and Snapshot Controller manifest reads, parsing, staged persistence, and complete-success determination through the generic Git Server client are implemented, with DeepCopy, OpenAPI, and tests updated. Snapshot ES status uses dynamic=false and needs no new searchable mapping.
2. Job source_plan structure, pinned commits, main-field consistency, and immutability validation are implemented. Project/BuildInfo buildPayload cannot supply this field. Build incremental source comparison and BuildInfo failure/readiness assessment and plan delivery are implemented; projections include complete source inputs.
3. Runner only converts each source's address. Default rpmbuild handles plan reading, Git fetch, pinned checkout, LFS, exports, and failure cleanup without a preparation container or Runner source checkpoint. Images need Git, CAs, and archive tools, plus Git LFS for sources containing LFS files.
4. Package repositories must commit manifests and validate kernel/Kata/kuasar. Existing environments must update Script/rpmbuild rather than expecting apiserver restart to overwrite it.

Before enabling this protocol, coordinate Controller, Runner, and Script upgrades. Old Runners must not omit associated-source address conversion, and old Scripts must not ignore source_plan and perform incomplete builds. Pause dispatch, finish/cancel old tasks, upgrade components together, and use new Snapshots as build baselines. Confirm treatment of existing objects before implementation; do not automatically add old-object compatibility or bulk rewrites.

Jobs without plans retain [existing package-name adaptations](#package-source-adaptations); planned Jobs skip them entirely. Controllers omit source_plan for packages without manifests, so unmigrated kernel packages continue using temporary adaptations. The kuasar, kata-containers and kata-containers-go package-name adaptations have been removed: declare their associated sources and archive exports in the manifest. Without a manifest, these archives are not prepared automatically.

### 8.5 Validation requirements and references

- Manifests: absence, invalid YAML, duplicate fields, unknown versions, size limits, duplicate sources, invalid URLs/commits/refs, branch inheritance and rejection of non-branch contexts, commitID precedence without ref fallback, refFrom chains/cycles, file limits, ambiguous references and checkpoint recovery, output collisions, path escape, and symlinks.
- Scripts: pinned commit matches HEAD; isolate different commits at the same URL; missing sources or checkout/export failure prevent rpmbuild; reject escaping links and gitlinks. Test a mixed plan in which only an associated source requires LFS, verify downloads precede exports, and skip downloads for plain repositories. Validate directory exports, all archive suffixes, prefix, exclude, and primary-file conflicts. Manifest input must not execute arbitrary commands.
- Recovery/cleanup: partial directories or archives never prove preparation success; reexecution prepares from the pinned plan. Cancellation/timeouts terminate subprocesses; ordinary failures preserve original results. Runner restart does not rerun active scripts, and upload retries do not refetch sources.
- RPM: local Git fixtures verify preparation for all four package variants without reading SOURCE. Real-image end-to-end checks verify pinned retrieval, archive names, spec consumption, SRPM contents, ordinary packages, and Git LFS with/without manifests. Passing unit tests does not prove successful real RPM builds.

The design adopts OBS's separation between package-declared source services, source retrieval, and build-tool consumption, without its XML service executor or arbitrary source-service code:

- [OBS Source Services](https://openbuildservice.org/help/manuals/obs-user-guide/cha-obs-source-services)
- [obs_scm and tar services](https://github.com/openSUSE/obs-service-tar_scm)
