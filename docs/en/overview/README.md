# Overview

[中文](../../zh/overview/README.md) | English

EulerMaker is a package build system for openEuler and its derivative distributions. It organizes source repositories, build targets, dependencies, execution resources, and RPM artifacts into a build workflow whose progress and results can be queried.
Users configure projects and request builds; the system pins source versions, schedules build tasks, collects results, and publishes software repositories when requested.

## Use cases

- **Maintain distribution package sets**: organize source repositories by distribution and architecture, and run full or incremental builds.
- **Validate package changes**: independently build one or more selected packages; when selecting exactly one package, specify a full Git ref such as a PR ref.
- **Set up gating builds**: use dedicated Runner pools to separate gating tasks from ordinary builds.
- **Provide build artifacts**: inspect logs and RPM files, generate process repositories for subsequent builds, or update release repositories for consumers.
- **Integrate automation services**: use Service machine accounts with project scopes and operation permissions to manage package lists and create or abort builds.

## Core capabilities

### Pin source inputs

[Snapshot](../concepts/sources.md) records the Git commits used by a build. For packages that depend on multiple repositories, maintainers can declare associated sources and exports in `.ebs-sources.yaml`. Snapshot resolves these references, and execution prepares sources at the pinned commits.

Pinning Git commits does not guarantee byte-for-byte reproducible results. Build images, dependency repositories, external downloads, and build tools also affect the output.

### Advance builds through dependencies

[Build](../concepts/builds.md) represents a build request. Controllers parse specs and dependencies, execute tasks through Jobs, and make completed artifacts available to subsequent tasks.
Full, incremental, specified incremental, and single builds support different package-selection needs.

### Match execution resources

[Scheduler and Runner](../concepts/scheduling.md) assign and execute tasks according to architecture, runtime type, resource requirements, labels, and taints.
Build priority affects scheduling order; Docker or containerd provides container execution for the default RPM workflow.

### Manage build results

[Artifact Manager](../concepts/artifacts.md) stores logs and artifacts and generates process repositories and release repositories.
RPM signing and build-stage file signing can be configured independently for deployment needs. Build completion, upload completion, and release completion are distinct states.

## How a build progresses

```mermaid
flowchart LR
    P[project configuration] --> B[create Build]
    B --> S[Snapshot pins sources]
    S --> I[BuildInfo resolves dependencies and orchestrates]
    I --> J[Job scheduled to Runner]
    J --> A[logs and artifacts]
    A --> R[process repository]
    R --> I
    R --> F[optional release publication]
```

This is the main flow for non-single builds. single builds validate selected packages using existing release and Bootstrap repositories, without generating a new process repository or release.

Users can inspect Builds, package-level results, and Job logs in the Web console. A successful submission only confirms that the resource was accepted; controllers, Scheduler, and Runners advance the workflow asynchronously.

## Accessing the system

The Web console and ebsctl access resource APIs through Gateway. Users log in with local or OAuth accounts; automation clients can use personal access tokens or Service accounts.
Runners register and receive tasks using separate machine accounts. See [identity and permissions](../concepts/access-control.md) for the scope of each identity.

EulerMaker uses Kubernetes-style resource structures but has its own API, scheduling, and execution system. EulerMaker Job, Runner, and Project are not Kubernetes Job, Node, or Namespace. Deploying on Kubernetes does not automatically convert them into those objects.

## Usage boundaries

EulerMaker primarily organizes RPM package builds. Maintainers must provide compatible specs, build images, dependency repositories, and target architectures.
It does not automatically repair package sources, supply every external dependency, or generate complete operating-system images.

Source builds execute repository scripts and RPM macros. Production deployments require controlled networks, credential management, and dedicated build nodes.
Do not treat the development Compose environment as an isolation environment for untrusted users.

## Next steps

- Read [core concepts](../concepts/README.md) to understand resource relationships.
- Read [component architecture](../concepts/architecture.md) to understand the control plane, execution plane, and data services.
- Prepare an environment using the [Kubernetes deployment guide](../../../deploy/kubernetes/README.md) or [Compose development guide](../../../hacks/README.md).
