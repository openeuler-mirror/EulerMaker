# Concepts

[中文](../../zh/concepts/README.md) | English

This section introduces EulerMaker's core objects, their relationships, and the rules that affect build behavior.
Start with [component architecture](architecture.md) to understand how the components divide responsibilities and work together.

## Basic model

| Topic | Contents |
| --- | --- |
| [Component architecture](architecture.md) | How the control plane, Runner, source services, and artifact services cooperate |
| [Resources and objects](objects.md) | metadata, spec, status, scope, and asynchronous reconciliation |
| [Projects](projects.md) | Distributions, architectures, package sets, dependency repositories, and project configuration |

## Build workflow

| Topic | Contents |
| --- | --- |
| [Sources and snapshots](sources.md) | Git references, pinned commits, multiple-source manifests, and source_plan |
| [Builds](builds.md) | Build types, BuildInfo, BuildGraph, Job, and interpreting status |
| [Scheduling and execution](scheduling.md) | Runners, resource requirements, priorities, labels, and gating isolation |
| [Artifacts and repositories](artifacts.md) | Logs, upload manifests, process repositories, release repositories, and signing |

## Access boundaries

[Identity and permissions](access-control.md) covers users, personal access tokens, Runner/Service accounts, project membership, and project-count quotas.

Resource names here refer to the EulerMaker API. Identical names in Kubernetes or other systems may have different meanings; their commands and permission rules do not automatically apply.
