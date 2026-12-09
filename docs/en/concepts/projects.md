# Projects

[中文](../../zh/concepts/projects.md) | English

Project defines the business scope for package builds: the distribution, supported architectures, package Git repositories, and initial dependency repositories.
One project can contain multiple packages and produce multiple builds for different architectures.

## Project build inputs

| Configuration | Purpose |
| --- | --- |
| `distro` | Select the distribution; immutable after creation |
| `buildArches` | Allowed target architectures; each Build selects one |
| `packageRepos` | Package names, Git URLs, and optional refs or pinned commits |
| `defaultRef` | Default Git ref when the primary package has no ref of its own |
| `bootstrapRepos` | RPM repositories supplying initial build dependencies |
| `buildPayload` | Project configuration for build scripts, such as RPM macros and per-package options |

Distributions and architectures must exist in administrator-managed build-target configuration, which also determines available build images. Selecting an architecture does not automatically provide cross-architecture emulation.

## Package repositories and RPM packages

One `packageRepos` entry represents a primary source repository. A repository may contain multiple specs, and one spec may produce multiple binary RPMs.
Repository, spec, Job, and final RPM counts therefore usually differ.

Project package names select the build scope. Dependency resolution and result aggregation also need spec and artifact information; repository names alone cannot determine whether two RPMs are the same.

A primary repository can associate other repositories through a [multiple-source manifest](sources.md). The project package list determines which packages to build; the package manifest determines which sources one package needs.

## Bootstrap repositories

Bootstrap repositories supply base packages before the build has produced its own dependencies. As a non-single build progresses, its process repository supplies newly built RPMs to subsequent tasks.

Without an available release repository or configured Bootstrap repositories, missing dependency inputs may prevent dispatch.
Source availability does not establish build-dependency availability; maintain the two repository types separately.

## When project configuration takes effect

Controllers progressively freeze inputs when creating Snapshot, BuildInfo, and Job objects. Existing snapshots and tasks do not continuously follow project changes.
Validate changes to package lists, refs, or macros through new builds; changing project configuration is not a way to modify running tasks.

## Classification, purpose, and membership

`ebs.io/project-type` distinguishes community and personal projects. `ebs.io/build-purpose=gating` identifies gating use, a separate dimension that affects task resource-pool constraints. Changes to purpose labels have their own identity and owner restrictions.

Project owners and membership determine permissions. Classification, naming, or public readability does not permit everyone to modify a project; see [identity and permissions](access-control.md).

## Automatic package-list maintenance

The optional Release Management component can periodically update `packageRepos` from community YAML manifests. It replaces the entire candidate list, removing packages deleted upstream and potentially overwriting manual package edits.
Before enabling it, inspect differences with `plan` and establish one authoritative maintenance source for the project.

## Next steps

- [Sources and snapshots](sources.md)
- [Build types](builds.md)
- [Release Management usage](../../../backend/release-management/README.md)
