# Component Architecture

[中文](../../zh/concepts/architecture.md) | English

EulerMaker deploys resource management, task execution, and file services separately. User requests become persistent resources that controllers continuously advance. Dedicated data services provide sources, logs, and RPM files.

## Control plane

| Component | Responsibility |
| --- | --- |
| Gateway | Resource entry point for Web, CLI, and external clients; authentication, authorization, and request rate limiting |
| API Server | Validate and persist resources; provide queries and status updates |
| Controller Manager | Advance snapshot resolution, build orchestration, result aggregation, repository publication, and resource cleanup |
| Scheduler | Select eligible Runners for unbound Jobs |

Controllers coordinate through resource state rather than a single long-lived request covering the entire build. After restart, components resume unfinished work from persistent state.
This does not mean every execution step resumes at an arbitrary point; rerunning after source-preparation failure generally requires preparing sources again.

## Execution plane and data services

| Component | Responsibility |
| --- | --- |
| Runner | Receive assigned Jobs, execute tasks, report status, and upload logs and artifacts |
| Git Server | Synchronize Git objects, resolve refs, and provide source-query and clone endpoints |
| Artifact Manager | Receive logs and artifacts, maintain upload manifests, materialize RPM repositories, and publish releases |

Runner sends resource requests through Gateway and transfers file contents directly to Artifact Manager.
Execution-time source addresses depend on service access mode: internal mode uses configured Git Server endpoints, while external mode uses origin repositories. Both preserve pinned commits.
Packages without manifests using the legacy LFS path still fetch from the fixed src-openeuler package URL; see the [Script contract](../design/data-models~script.md).

## User interfaces and extensions

The Web console manages projects, builds, logs, and operations; ebsctl provides command-line access.
The optional Release Management component synchronizes project package lists from distribution manifests, updating resources through Gateway as a Service identity. It does not schedule Jobs or compile sources.

## Where data is stored

| Data | Storage | Access characteristics |
| --- | --- | --- |
| Job, Runner | etcd | List/Watch support |
| Other business resources such as projects, builds, and snapshots, plus IAM objects | Elasticsearch | List/Get queries |
| Git repositories | Git Server persistent directory | Stores Git objects; not an LFS object cache |
| Logs, artifacts, repository files | Artifact Manager persistent directory | Access through file and repository services |

Database backups do not replace backups of Git and artifact directories. Plan persistence for resource data, file data, and component configuration together.

## Relationship with Kubernetes

EulerMaker can deploy components on Kubernetes and also provides a Compose development environment. Its resource API, controllers, and Scheduler belong to EulerMaker itself.
Runner manages build containers through Docker/containerd clients. Kubernetes Pod state alone cannot establish whether an EulerMaker Job has completed.

## Next steps

- [Resources and objects](objects.md)
- [Scheduling and execution](scheduling.md)
- [Deployment guide](../../../deploy/kubernetes/README.md)
- Implementation details: [architecture design](../design/architecture.md)
