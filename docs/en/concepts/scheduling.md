# Scheduling and Execution

[中文](../../zh/concepts/scheduling.md) | English

Scheduler decides where a Job runs; Runner performs the execution. Runtime type, architecture, resources, and scheduling constraints must all match before a task can run.

## Runner

Runner is an execution service registered with EulerMaker, with a name, architecture, runtime type, resource capacity, and online status.
Default RPM builds use container-type Runners with Docker or containerd.

Runner exchanges machine credentials for its Token, registers, sends heartbeats, and reads assigned tasks. It does not receive general user permissions over arbitrary projects.
Adding an execution machine requires preparing its runtime, workspace, network connectivity, and machine identity.

## Job resource requirements

Job records the image, script selection, payload, timeout, and resources for execution. CPU, memory, and other requirements come from build-resource configuration.
Scheduler matches these against Runner allocatable resources. Insufficient resources, offline Runners, or architecture mismatches can leave tasks waiting.

Higher priority does not remove resource or label constraints. Scheduler currently offers no preemption and does not guarantee that high-priority tasks immediately displace running work.

## Label selectors, taints, and tolerations

| Mechanism | Purpose |
| --- | --- |
| Runner labels | Describe machine attributes or pool membership |
| Job nodeSelector | Require a Runner to match all specified label values |
| Runner taints | Repel tasks lacking corresponding tolerations |
| Job tolerations | Permit execution on Runners with corresponding taints |

A toleration permits a Runner but does not guarantee its selection. To constrain tasks to a pool, also use matching label selectors.
These rules belong to EulerMaker's scheduler and are maintained separately from Kubernetes Pod scheduling for Runner deployment.

## Gating resource pools

Gating projects identify their purpose with `ebs.io/build-purpose=gating`. The system freezes that purpose into Build and applies gating-pool selectors and tolerations to its Jobs.

Gating Runners use label `ebs.io/pool=gating` and taint `ebs.io/dedicated=gating:NoSchedule`.
Labels direct gating tasks to the pool; taints keep ordinary tasks without tolerations out. Authorized administrators must maintain pool labels.

## Priority

Build priority propagates to Job; higher values take scheduling precedence. Defaults are 5 for community projects and 0 for personal projects.
Priority affects ordering, not project permissions, resource requirements, or individual execution deadlines.

## From binding to completion

Job starts Pending. After binding a Runner successfully, Scheduler changes it to Running; Runner then prepares and executes the task.
Running may therefore mean only that a task is bound, not that compilation has started.

Runner uses stage to distinguish preparation, execution, and PostRun. PostRun handles results, logs, and artifact uploads after execution.
Upload recovery is not recompilation. Judge completion from phase, stage, and results rather than runtime container state alone.

## Execution-environment boundaries

Build scripts and RPM macros execute package-provided code. Docker/containerd supplies an execution environment, but using containers alone does not establish safe isolation for arbitrary untrusted builds.
Operators must configure Runner runtime access, mounts, credentials, and networking according to the deployment model.

## Next steps

- [Artifacts and repositories](artifacts.md)
- [Identity and permissions](access-control.md)
- Operational configuration: [Runner usage](../../../backend/runner/README.md)
- Scheduling rules: [Scheduler design](../design/scheduler.md)
