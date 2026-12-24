# Design Documents

[中文](../../zh/design/README.md) | English

These documents explain how EulerMaker components work together and which guarantees developers and maintainers must preserve for state, consistency and recovery. Start with the [overview](../overview/README.md) for the system's purpose and [concepts](../concepts/README.md) for user-visible behavior.

## Follow a workflow

| Stage | Design documents |
| --- | --- |
| System boundaries and object relationships | [Architecture](architecture.md), [Data models](data-models.md), [Labels](labels.md) |
| Request handling and authorization | [Gateway](ebs-gateway.md), [API Server](ebs-apiserver.md) |
| Pinning source inputs | [Snapshot Controller](controller-manager~snapshot-controller.md), [Git Server](git-server.md) |
| Build orchestration and dependencies | [Build Controller](controller-manager~build-controller.md), [BuildInfo Controller](controller-manager~buildinfo-controller.md), [BuildResult](data-models.md#build-result) |
| Task placement and execution | [Scheduler](scheduler.md), [Runner core design](runner.md), [Build scripts](data-models~script.md) |
| Artifact collection and publication | [RpmRepo Controller core design](controller-manager~rpmrepo-controller.md), [Artifact Manager](artifact-manager.md) |
| Lifecycle management | [Job Controller](controller-manager~job-controller.md), [Runner Controller](controller-manager~runner-controller.md) |
| Project synchronization and management | [Release Management](release-management.md), [Frontend](frontend.md), [ebsctl](ebsctl.md) |

The Runner and RpmRepo Controller documents each start with the core design and conclude with detailed contracts and acceptance criteria. Read the normal flow and key invariants first. Consult interfaces, failure cases and acceptance matrices as needed. For other components, start with responsibilities, state machines and the main workflow in each document.

## Where to maintain shared rules

| Rule | Primary reference | What component documents should cover |
| --- | --- | --- |
| Resource fields, scope and result semantics | [Data models](data-models.md), `api/ebs/v1`, `api/iam/v1` | Fields consumed and ownership of writes |
| Object labels and encoding | [Labels](labels.md) | Selectors and identity checks |
| Queues, polling, shared clients and write confirmation | [Controller Manager](controller-manager.md) | Component-specific recovery decisions |
| Script selection and build inputs and outputs | [Script](data-models~script.md) | Runner execution and controller dispatch timing |
| Artifact service protocols and persistence | [Artifact Manager](artifact-manager.md) | Client checkpoints, request timing and error handling |
| Service discovery and build configuration objects | [Config](data-models~config.md) | How settings affect component behavior |

Keep component-specific concurrency, permission, idempotency and deletion constraints in each design. Summarize shared boundaries and link to the primary reference instead of duplicating field tables and error matrices.

## Organizing the core design

Use the following order. Short documents may combine adjacent sections and omit empty ones.

1. **Responsibilities and boundaries** — Who calls the component? Which state does it own? Which work belongs to other components?
2. **Core workflow** — How does a normal operation complete? Connect key actions in a flowchart.
3. **State and data** — What does each state mean? Which data must survive a restart?
4. **Consistency and recovery** — Which invariants must hold across duplicate requests, concurrency, restarts and deletion?
5. **Security and operations** — Which inputs are trusted? When is the component ready? What do upgrades, shutdown, backup and recovery require?
6. **Reference and acceptance** — Where are the interfaces, settings, error paths and verification scenarios? Which capabilities remain unimplemented or unverified?

After the responsibilities or workflow, briefly explain key decisions and trade-offs, such as choosing reconciliation over sequential calls or running one active instance. Focus on choices that affect implementation. Omit proposal history.

Keep full examples, error tables, configuration and test matrices in the reference section of the same document. Integrate implemented features such as OAuth, signing and multiple sources into the relevant authentication, upload or execution flow. Document failure scenarios and invariants without restating code line by line. Claim successful verification only when backed by test or deployment records.

Use public Go types and generated OpenAPI for field structure. Explain semantics, write ownership and protocol constraints in the design. When rules change, update the implementation, generated artifacts, primary reference and caller links together. Resolve any discrepancies with the implementation.

### Capability status and evolution

- **Current limitations** describe operational boundaries and their impact, including single active instances, soft quotas and non-atomic operations across stores.
- **Planned work** identifies missing capabilities and prerequisites. Remove completed steps or replace them with current contracts.
- **Pending verification** identifies existing implementations that still need evidence from deployments, security checks, capacity tests or recovery exercises. Specify verification conditions separately from missing features.
- **Upgrade and rollback** describe changes to APIs, persistent formats, credentials and scripts. State whether older versions can read new data. Avoid promising direct downgrades without rollback tests.

Distinguish performance and recovery targets from configured defaults and measurements. Document how to verify targets before treating them as achieved service levels. Preserve referenced anchors when reorganizing sections.

## Deployment and operations

For procedures and commands, see the [Kubernetes deployment guide](../../../deploy/kubernetes/README.md), [Compose development environment](../../../hacks/README.md) and [ebsctl guide](../../../tools/ebsctl/README.md). See the [Kubernetes deployment design](kubernetes-deployment.md) for architectural constraints. Keep installation procedures in those guides.
