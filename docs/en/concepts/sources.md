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

Associated sources must explicitly supply commitID or a full ref, with at least one present. commitID takes precedence when both exist; sources do not inherit the primary branch. When maintenance branches change, check every associated source declaration.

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

Build configuration can enable `use_git_lfs` per package. With a plan, this applies to main and all associated sources: check out and verify pinned commits, download LFS contents, then export.
Build images require Git LFS and connectivity to each source's LFS service. A manifest does not enable LFS automatically.

Manifests currently do not support recursive manifests, automatic Git submodule initialization, or arbitrary source-preparation commands.
They also do not take over every remote download in a spec; pinning additional downloads still depends on the package's packaging rules.

## Next steps

- [Builds](builds.md)
- [Artifacts and repositories](artifacts.md)
- Complete format and constraints: [multiple-source manifests and script consumption](../design/data-models~script.md#8-multiple-source-manifests-and-script-consumption)
