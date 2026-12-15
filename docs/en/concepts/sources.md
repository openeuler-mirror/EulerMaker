# Sources and Snapshots

[中文](../../zh/concepts/sources.md) | English

A source ref describes the version you want to read; Snapshot records the commit actually selected for this build.
Branches continue moving, but commits successfully resolved in a snapshot do not change with them.

## Primary source references

Project package entries may specify a pinned `commitID` or full Git `ref`. A pinned commit takes precedence when both are supplied; without a package-level ref, the project's `defaultRef` applies.
Use full references such as `refs/heads/master` or `refs/tags/v1.0.0`, not branch names without prefixes.

A single build selecting exactly one package may override the primary source ref through `ebs.io/git-ref`, for example to validate a PR.
This override does not propagate to associated repositories, which resolve according to their own manifest declarations.

## What Snapshot stores

Snapshot stores primary-package inputs, pinned commits, and associated-source resolution results. Controllers resolve and persist these in stages.
A package can proceed to build dispatch only after its required primary and associated sources are ready.

Active means the current Snapshot resolution cycle has converged; nonretryable package-level errors may still exist. Inspect a package's source result to determine whether it can build, rather than relying only on the snapshot's overall phase.

Snapshot pins source versions, not complete copies of all external dependencies. Remotes must still provide the required Git objects and LFS contents.
Unavailable pinned commits must fail explicitly instead of being replaced with the latest remote version.

## Multiple-source manifests

Package maintainers may add `.ebs-sources.yaml` at the primary repository root. It declares associated repositories and versions, plus directories or archives to place in RPM SOURCES.
`main` is the reserved name for the primary source and does not need redeclaration in `sources`.

This format example requires URLs, refs, and archive names to be replaced with actual package values:

```yaml
version: 1
sources:
  - name: library
    url: https://example.org/team/library.git
    ref: refs/heads/master
exports:
  - source: library
    archive:
      path: library-1.0.tar.gz
      prefix: library-1.0
  - source: main
    subdir: patches
    directory: source-patches
```

The example archives the associated source under a top-level directory and exports the primary repository's patches into source-patches.
`archive.path` must match the filename expected by the spec; manifests do not expand RPM macros such as `%{version}`.
Exports cannot overwrite existing same-named files in the primary package.

When ref, commitID and refFrom are all omitted, inherit the Snapshot primary package’s effective branch (packageRepos.ref, otherwise frozen Snapshot.defaultRef), requiring a valid refs/heads/... reference. A primary tag, PR ref or missing branch context requires an explicit associated selector. Missing explicit or inherited refs fail without fallback; persisted commits never follow later branch movement.

## Selecting associated source versions from a manifest

`refFrom` excludes `ref` and `commitID`; the manifest remains `version: 1`. To follow a kernel packaging branch:

```yaml
version: 1
sources:
  - name: kernel-package
    url: https://atomgit.com/src-openeuler/kernel.git
  - name: kernel
    url: https://atomgit.com/openeuler/kernel.git
    refFrom:
      source: kernel-package
      manifestSource: kernel
exports:
  - source: kernel
    archive:
      path: kernel.tar.gz
      prefix: kernel
```

`refFrom.source` names `main` or a declared source. `manifestSource` selects a source name in that repository's root `.ebs-sources.yaml`; it follows the source-name rules (1–63 lowercase letters, digits, hyphens or underscores, starting and ending with a letter or digit), and cannot be `main`. Declaration order does not matter. Dependencies within the consuming manifest may form chains, but unknown sources, self references and cycles are rejected. Without exports, kernel-package supplies version information only.

Pin the supplying source commit before reading its manifest (at most 64 KiB). A present manifest must pass full validation and contain the selected source. That source must directly declare ref or commitID; commitID wins when both exist. A selected refFrom is unsupported. The selected and consuming URLs must identify the same repository after Git-client normalization; different hosting sites are not automatically equivalent. Do not import other sources or exports or recursively resolve the selected source.

Only confirmed absence of `.ebs-sources.yaml` enables fallback to the fixed root `SOURCE` file. Invalid manifests, missing selections, URL mismatches and read failures never fall back. SOURCE must be a regular Git blob of at most 4096 bytes, not a symlink or directory. Trim surrounding whitespace and accept a full lowercase 40-character SHA, full `refs/...` reference, or branch/tag short name. A name matching both namespaces is ambiguous. Hexadecimal short names of 4–40 characters, HEAD, revision expressions and variable expansion are unsupported.

Snapshot persists the selected value as immutable `sources[name].refValue` before pinning the target commit. The manifest records source/manifestSource; source status records the supplying commit. Retries and restarts reuse checkpoints, and Runner consumes only the fixed plan. New Snapshots may select new versions; this feature does not watch changes or trigger rebuilds.

Deploy updated API Server, Controller Manager and Gateway API definitions. `refFrom.path` has been removed: migrate existing declarations to manifestSource. The manifest version and Runner execution-plan format are unchanged. Kernel repositories without manifests continue reading SOURCE; once a manifest supplies the selected direct source, SOURCE can be deleted.

## Manifests and execution plans

| Input | Job execution |
| --- | --- |
| No manifest | No `source_plan`; use the existing preparation flow with top-level source address and pinned commit |
| Manifest exporting only main | Include a plan; check out the primary source and execute exports |
| Manifest with associated sources | Include a plan; prepare all sources before exports |
| Empty manifest | Still include a plan; do not implicitly invoke legacy package-name adaptations or extra directory archiving |

The manifest is the maintainer's declaration; `source_plan` is the controller-generated execution input pinned through Snapshot.
Runtime execution does not resolve branches again to replace the plan, and project buildPayload cannot inject a custom plan.
Preparation failures with a manifest never fall back to the no-manifest flow.

## Git LFS and supported scope

No project or package setting is needed. After checking out each pinned commit, the default script detects LFS files per repository and downloads their content before staging sources or processing `exports`.
`.gitattributes` marks LFS files. `.lfsconfig` can specify the LFS endpoint; otherwise Git LFS derives it from that repository’s `origin_url`. Builds using LFS require `git-lfs` in the build image and access to the endpoint.

Manifests currently do not support recursive manifests, automatic Git submodule initialization, or arbitrary source-preparation commands.
They also do not take over every remote download in a spec; pinning additional downloads still depends on the package's packaging rules.

## Next steps

- [Builds](builds.md)
- [Artifacts and repositories](artifacts.md)
- Complete format and constraints: [multiple-source manifests and script consumption](../design/data-models~script.md#8-multiple-source-manifests-and-script-consumption)
