# scheduler Functional Specification

[Chinese](../../zh/specifications/scheduler.md) | English

## 1. Overview

### 1.1 Purpose

Scheduler selects an eligible Runner with enough capacity for each unbound Pending Job and persists the binding through API Server. Check `Job.status.runner` for the target and `Job.status.phase` for progress. Assignment alone does not guarantee container startup or build completion.

### 1.2 Scope

This document covers standalone and Kubernetes leader election deployments. Project maintainers, node administrators, developers and testers can use it to diagnose delays, explain placement and recover from conflicts or uncertain writes.

### 1.3 Terms and definitions

| Term | Definition |
| --- | --- |
| Active instance | The Scheduler replica watching Jobs and Runners, selecting nodes and submitting bindings |
| Scheduling cycle | Work from taking a Job through binding, backing off or ending the attempt |
| Scheduling snapshot | Job, candidates, free resources and allocations at cycle start, independent of the source Snapshot |
| Assume | Reserve requested capacity locally before writing to prevent concurrent workers from reusing it |
| Bind | Persist the running phase and node name through Job status |
| BindUnknown | The write may have succeeded but the response cannot confirm it |
| Backoff | Delay scheduling until a timer expires or relevant resources change |

### 1.4 Responsibilities and boundaries

The BuildInfo Controller creates Jobs with execution requirements. Scheduler assigns nodes, API Server validates and stores status, and Runner executes and reports. The Runner Controller detects heartbeat expiry. The Job Controller handles lost nodes for assigned Jobs. Scheduler leaves Running Jobs in place and never manages containers, repositories or storage directly.

## 2. Functional architecture

### 2.1 Functional areas

| Stage | Inputs | Outputs |
| --- | --- | --- |
| Operations | Deployment mode, component identity, watches | Active instance, cache and readiness |
| Job queue | Job and node changes, retry times | Next Job |
| Candidate filtering | Execution constraints, node attributes, requests and usage | Nodes satisfying every hard constraint |
| Node scoring | Residual capacity, Job count and soft taints | One Runner |
| Binding and confirmation | Job and node identities, resource versions, API response | Persisted binding, pending confirmation or rescheduling |

Filtering and scoring share one snapshot. After selection, recheck local capacity and read the latest Job before binding. If no node qualifies, leave the Job Pending and recompute candidates next cycle.

### 2.2 Feature catalog

| Feature ID | Area | Feature | Support |
| --- | --- | --- | --- |
| [SCH-OPS-001](#sch-ops-001) | Operations | Select the active instance | Supported |
| [SCH-OPS-002](#sch-ops-002) | Operations | Synchronize Jobs and nodes | Supported |
| [SCH-OPS-003](#sch-ops-003) | Operations | Report readiness and shut down | Supported |
| [SCH-QUEUE-001](#sch-queue-001) | Job queue | Track eligible Jobs | Supported |
| [SCH-QUEUE-002](#sch-queue-002) | Job queue | Dequeue by priority and coalesce updates | Supported |
| [SCH-QUEUE-003](#sch-queue-003) | Job queue | Back off and wake on events | Supported |
| [SCH-FILTER-001](#sch-filter-001) | Candidate filtering | Check node state and runtime | Supported |
| [SCH-FILTER-002](#sch-filter-002) | Candidate filtering | Match node labels | Supported |
| [SCH-FILTER-003](#sch-filter-003) | Candidate filtering | Apply taints and tolerations | Supported |
| [SCH-FILTER-004](#sch-filter-004) | Candidate filtering | Account for CPU and memory | Supported |
| [SCH-SCORE-001](#sch-score-001) | Node scoring | Score residual capacity and Job count | Supported |
| [SCH-SCORE-002](#sch-score-002) | Node scoring | Apply soft preferences and select a node | Supported |
| [SCH-BIND-001](#sch-bind-001) | Binding and confirmation | Reserve capacity concurrently | Supported |
| [SCH-BIND-002](#sch-bind-002) | Binding and confirmation | Verify and persist bindings | Supported |
| [SCH-BIND-003](#sch-bind-003) | Binding and confirmation | Handle definite failures and conflicts | Supported |
| [SCH-BIND-004](#sch-bind-004) | Binding and confirmation | Resolve uncertain bindings | Supported |

### 2.3 External dependencies

| Dependency | Purpose | Impact if unavailable |
| --- | --- | --- |
| ebs-apiserver | List, watch and reread Jobs, watch nodes and write bindings | Initial sync, binding or confirmation stalls |
| Kubernetes API | Acquire and renew the Lease during leader election | Cannot become leader, or scheduling stops on renewal failure |
| BuildInfo Controller | Create Jobs with build requirements | No new build Jobs enter the queue |
| Runner and node management components | Supply status, labels, capacity and Job updates | Jobs wait without eligible nodes. Delayed updates affect accounting. |

## 3. Functional requirements

### 3.1 Operations

<a id="sch-ops-001"></a>

#### 3.1.1 Select the active instance

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-OPS-001` |
| Actors | Operators |
| Trigger | Start one instance or multiple electing replicas |
| Preconditions | API Server configured, plus in-cluster credentials for election |
| Inputs | `--leader-elect`, Pod namespace and Lease |
| Outputs and postconditions | Only the active replica initializes scheduling |
| Error handling | Namespace or election client setup errors prevent startup. Losing leadership stops scheduling and exits the process. |
| Acceptance criteria | [SCH-AC-001](#sch-ac-001) |

**Business rules**

Election defaults to off. Deploy only one active instance in this mode. With election enabled, replicas compete for the `scheduler` Lease in one namespace. Standbys can report ready after observing another holder. A new leader clears readiness before syncing.

<a id="sch-ops-002"></a>

#### 3.1.2 Synchronize Jobs and nodes

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-OPS-002` |
| Actors | Scheduler and operators |
| Trigger | Activation or watch recovery |
| Preconditions | Job and Runner list and watch access |
| Inputs | Global Job and Runner lists and changes |
| Outputs and postconditions | Populate the queue and account for running workloads |
| Error handling | With leader election, initial sync must finish within 2 minutes or the run stops. Standalone mode waits for sync or cancellation. |
| Acceptance criteria | [SCH-AC-002](#sch-ac-002) |

**Business rules**

Both informers and their handlers must finish initial sync before scheduling or confirming bindings. Account for Running Jobs received during sync. There is no independent cache consistency check.

<a id="sch-ops-003"></a>

#### 3.1.3 Report readiness and shut down

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-OPS-003` |
| Actors | Deployment systems and operators |
| Trigger | Probe, metrics scrape or shutdown signal |
| Preconditions | Management listener active |
| Inputs | Process state, leadership, cache sync and queue depth |
| Outputs and postconditions | Serve probes and metrics, clear readiness and close queues on shutdown |
| Error handling | Report a timeout if workers exceed the shutdown grace period |
| Acceptance criteria | [SCH-AC-003](#sch-ac-003) |

**Business rules**

Use `ebs_scheduler_leader` with `/readyz` to assess the active replica. Probes do not inspect individual workers or continuously verify watch freshness or Lease connectivity.

### 3.2 Job queue

<a id="sch-queue-001"></a>

#### 3.2.1 Track eligible Jobs

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-QUEUE-001` |
| Actors | BuildInfo Controller and Scheduler |
| Trigger | Job creation, update or deletion |
| Preconditions | Job event received |
| Inputs | Project, name, UID, spec, phase and assigned node |
| Outputs and postconditions | Queue eligible Jobs and remove stale entries |
| Error handling | Discard entries for previous Job instances |
| Acceptance criteria | [SCH-AC-004](#sch-ac-004) |

**Business rules**

Accept only `status.phase=Pending` with empty `status.runner`. Key by project and name and distinguish instances by UID. Version-only changes refresh the cache. Changes to UID, spec, phase or binding trigger queue updates.

<a id="sch-queue-002"></a>

#### 3.2.2 Dequeue by priority and coalesce updates

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-QUEUE-002` |
| Actors | Scheduler |
| Trigger | Worker asks for work |
| Preconditions | Active queue has entries |
| Inputs | `spec.priority`, insertion order and updates during processing |
| Outputs and postconditions | Higher priority first, FIFO within a priority |
| Error handling | Keep the latest change to a busy key and reassess after the cycle |
| Acceptance criteria | [SCH-AC-005](#sch-ac-005) |

**Business rules**

Larger values take precedence. Duplicate events update existing entries. Each instance runs at most one cycle per key. Concurrent workers may finish binding in a different order.

<a id="sch-queue-003"></a>

#### 3.2.3 Back off and wake on events

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-QUEUE-003` |
| Actors | Scheduler and operators |
| Trigger | No eligible node, stale capacity or retryable error |
| Preconditions | Job still needs placement |
| Inputs | Retry count, backoff settings, node and running Job events |
| Outputs and postconditions | Compete again on expiry or a qualifying event |
| Error handling | Lack of capacity leaves Job status unchanged without recording build failure |
| Acceptance criteria | [SCH-AC-006](#sch-ac-006) |

**Business rules**

Double delays with roughly ±10% jitter and enforce the cap after jitter. Node additions, scheduling attribute changes and updates or deletions involving Running Jobs can wake delayed entries early. Heartbeats alone do not wake the entire queue.

### 3.3 Candidate filtering

<a id="sch-filter-001"></a>

#### 3.3.1 Check node state and runtime

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-FILTER-001` |
| Actors | Project maintainers and node administrators |
| Trigger | Build a candidate set |
| Preconditions | Current node snapshot available |
| Inputs | Node phase, `spec.unschedulable`, Job runtime and node type |
| Outputs and postconditions | Keep online, schedulable nodes with matching runtimes |
| Error handling | Exclude offline, evicted, disabled or incompatible nodes |
| Acceptance criteria | [SCH-AC-007](#sch-ac-007) |

**Business rules**

Require `Online`. Compare Job `spec.runtime` with Runner `spec.type`, defaulting each empty value to `ct`. Disabling new placements leaves existing bindings intact.

<a id="sch-filter-002"></a>

#### 3.3.2 Match node labels

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-FILTER-002` |
| Actors | Project maintainers |
| Trigger | Job specifies a node selector |
| Preconditions | Runtime checks passed |
| Inputs | `Job.spec.nodeSelector` and Runner labels |
| Outputs and postconditions | Keep nodes matching every requested value |
| Error handling | Any mismatch removes the node |
| Acceptance criteria | [SCH-AC-008](#sch-ac-008) |

**Business rules**

Compare strings by key. An empty selector allows all nodes and extra labels are irrelevant. Missing keys read as empty strings.

<a id="sch-filter-003"></a>

#### 3.3.3 Apply taints and tolerations

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-FILTER-003` |
| Actors | Node administrators and project maintainers |
| Trigger | Node taints or Job tolerations present |
| Preconditions | Label checks passed |
| Inputs | `taints` and `tolerations` keys, values, operators and effects |
| Outputs and postconditions | Reject untolerated hard taints and defer soft taints to scoring |
| Error handling | Invalid operators or effects raise plugin errors |
| Acceptance criteria | [SCH-AC-009](#sch-ac-009) |

**Business rules**

`NoSchedule` and `NoExecute` both block new bindings without toleration. The default `Equal` matches key and value. `Exists` ignores values and an empty key matches any key. Empty effects match all effects. Scheduler never evicts running Jobs.

<a id="sch-filter-004"></a>

#### 3.3.4 Account for CPU and memory

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-FILTER-004` |
| Actors | Scheduler and node administrators |
| Trigger | Evaluate candidate capacity |
| Preconditions | Capacity and requests available |
| Inputs | `status.allocatable`, Running Jobs, outstanding reservations and this request |
| Outputs and postconditions | Score nodes with enough CPU and memory |
| Error handling | Invalid or negative incoming requests end this cycle. Invalid node capacity or running requests exclude the affected node. |
| Acceptance criteria | [SCH-AC-010](#sch-ac-010) |

**Business rules**

Parse `requests` as Kubernetes quantities, treating missing or empty values as zero. Subtract running and assumed requests from each allocatable dimension and floor negative snapshot balances at zero. Ignore `limits`, instantaneous usage and other resources.

### 3.4 Node scoring

<a id="sch-score-001"></a>

#### 3.4.1 Score residual capacity and Job count

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-SCORE-001` |
| Actors | Scheduler |
| Trigger | All filters passed |
| Preconditions | Requests and availability known |
| Inputs | Allocatable and available resources, request, running and assumed counts |
| Outputs and postconditions | Integer `LeastAllocated` and `BalancedJobs` scores |
| Error handling | Skip zero-capacity dimensions and score zero if neither counts |
| Acceptance criteria | [SCH-AC-011](#sch-ac-011) |

**Business rules**

Simulate placement. Average the integer percentages of allocatable CPU and memory left across valid dimensions using integer division. Round the Job score `100 / (1 + running + assumed)` down.

<a id="sch-score-002"></a>

#### 3.4.2 Apply soft preferences and select a node

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-SCORE-002` |
| Actors | Scheduler and node administrators |
| Trigger | Candidate scoring complete |
| Preconditions | At least one node can be scored |
| Inputs | Resource and Job scores, untolerated `PreferNoSchedule` taints and names |
| Outputs and postconditions | Choose the highest weighted score |
| Error handling | Skip nodes with plugin errors and back off if none remain |
| Acceptance criteria | [SCH-AC-012](#sch-ac-012) |

**Business rules**

`TaintPreference` starts at 100 and loses 20 per untolerated soft taint down to zero. Weight resources, Job count and taint preference by 60, 40 and 10. Divide by 110 and round down. Break ties by lexicographically smallest name.

### 3.5 Binding and confirmation

<a id="sch-bind-001"></a>

#### 3.5.1 Reserve capacity concurrently

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-BIND-001` |
| Actors | Scheduler |
| Trigger | Target selected before binding |
| Preconditions | Original Job and node still cached |
| Inputs | Job UID and version, node UID and scheduling revision, request |
| Outputs and postconditions | Record a local reservation and generation visible to later cycles |
| Error handling | Changed objects or insufficient capacity cause conflict backoff |
| Acceptance criteria | [SCH-AC-013](#sch-ac-013) |

**Business rules**

Recheck Job, node and residual capacity in one critical section. Identical reservations reuse their generation. Match Job identity and generation on release so delayed results cannot cancel newer reservations.

<a id="sch-bind-002"></a>

#### 3.5.2 Verify and persist bindings

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-BIND-002` |
| Actors | Scheduler and Runner |
| Trigger | Local reservation succeeds |
| Preconditions | Direct Job read by project and name available |
| Inputs | Current Job, original UID and version, target name |
| Outputs and postconditions | Write `Running` and `status.runner` through Job status |
| Error handling | Release the reservation on a mismatch. Back off and select again if the same unbound Pending Job changed version; otherwise stop the old cycle. |
| Acceptance criteria | [SCH-AC-014](#sch-ac-014) |

**Business rules**

Require the same unbound Pending Job version on reread. Change only phase and node name. Verify original UID, nonempty resource version, Running phase and intended target in the response. Keep the reservation until the cache accounts for the running Job.

<a id="sch-bind-003"></a>

#### 3.5.3 Handle definite failures and conflicts

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-BIND-003` |
| Actors | Scheduler and operators |
| Trigger | Write definitely unsent or rejected |
| Preconditions | Capacity reserved |
| Inputs | Write error and Job identity and state after conflict |
| Outputs and postconditions | Release this reservation and retry or stop according to error |
| Error handling | Unauthorized or forbidden binding requests halt scheduling. Check component credentials. |
| Acceptance criteria | [SCH-AC-015](#sch-ac-015) |

**Business rules**

Reread after version conflict. Back off and select again only for the same unbound Pending UID. Stop the old cycle for bound, terminal or replaced Jobs.

<a id="sch-bind-004"></a>

#### 3.5.4 Resolve uncertain bindings

| Property | Specification |
| --- | --- |
| Feature ID | `SCH-BIND-004` |
| Actors | Scheduler and operators |
| Trigger | Response lost after possible delivery or success cannot be verified |
| Preconditions | Local reservation present |
| Inputs | Deadline, generation and API Server readback |
| Outputs and postconditions | Retain, transfer or release the reservation and requeue as needed |
| Error handling | On read failure including 404, 401 or 403, retain and schedule another check |
| Acceptance criteria | [SCH-AC-016](#sch-ac-016) |

**Business rules**

Do not immediately resend. Check expired entries in batches. If the original Job runs on target, retain until cache takeover. For other valid results release by generation and requeue only the same unbound Pending UID. Ignore stale generations.

## 4. Interface specification

### 4.1 External interfaces

The management listener defaults to `:8080` and accepts overrides via `--health-address`. Clients query EBS for status. Scheduler exposes no user endpoint for explicit placement.

| Method and path | Purpose | Evaluation |
| --- | --- | --- |
| `GET /healthz` | Check management responsiveness | 200 on success |
| `GET /readyz` | Read instance readiness | 200 ready, 503 otherwise |
| `GET /metrics` | Scrape Prometheus text metrics | Inspect leadership, queue depth, attempts, durations and reservation checks |

### 4.2 Internal interfaces

EBS paths below are relative to `/apis/ebs/v1`. Watches use `watch=true`. Named Job requests require the project.

| Method and path | Purpose | Key result |
| --- | --- | --- |
| `GET /jobs` | List and watch Jobs globally | Track pending work and running allocations by node |
| `GET /runners` | List and watch nodes | Refresh availability, constraints and capacity |
| `GET /projects/{project}/jobs/{name}` | Pre-write verification, conflict readback and expiry checks | Verify UID, version, phase and target |
| `PUT /projects/{project}/jobs/{name}/status` | Submit binding | Updated Job or explicit failure |

With election enabled, Scheduler uses a Kubernetes service account to access Kubernetes `coordination.k8s.io/v1` Leases, specifically the `scheduler` object in the Pod namespace.

### 4.3 Interface constraints

- Path project and name must match the object. Bindings require UID and `resourceVersion`. Node UID and scheduling revision support local checks. Persisted `status.runner` stores the node name.
- Base status updates on the latest read and preserve unrelated fields. Runner reports execution results.
- Distinguish unsent, rejected and uncertain writes. Confirm potentially effective bindings before deciding whether to reschedule.

## 5. Capabilities and limits

### 5.1 Supported features

| Scope | Support |
| --- | --- |
| Placement unit | One Runner per Job, priority order and FIFO among peers |
| Resource model | CPU and memory requests only. `500m` CPU means half a core and `1Gi` memory means 1 GiB. |
| Selection policy | Check phase, scheduling flag, runtime, labels, taints and capacity in sequence before applying built-in weights |
| Concurrency | Local reservations cover concurrent workers and normal watch lag within one active instance |
| Deployment | Standalone or leader and standbys sharing a Lease |
| Unsupported | Project quotas, fair queues, gang scheduling, preemption, long-term reservations and dynamic plugin loading |

### 5.2 Capacity and limits

Defaults and fixed deadlines follow. Worker and confirmation batch settings bound work per round, without defining cluster size limits.

| Parameter or deadline | Default | Constraint or purpose |
| --- | --- | --- |
| `--workers` | 4 | Positive worker count |
| `--resync-period` | 60 seconds | Informer resync. Unchanged Jobs do not force retries. |
| `--backoff-initial`, `--backoff-max` | 1 second, 300 seconds | Positive initial delay and cap at least as large |
| `--assume-timeout` | 30 seconds | Expiry permits confirmation without releasing resources |
| `--assume-scan-interval` | 5 seconds | Positive scan interval no longer than the confirmation deadline |
| `--assume-retry-interval` | 5 seconds | Delay before reclaiming the same check. Configure a positive value even though parsing does not enforce it. |
| `--assume-batch-size`, `--assume-workers` | 100, 4 | Positive scan batch size and confirmation concurrency |
| `--client-qps`, `--client-burst` | 20, 40 | Positive API client rate and burst |
| `--request-timeout` | 30 seconds | Positive non-watch timeout |
| Lease timing | 15, 10 and 2 seconds | Lease duration, renewal deadline and retry interval respectively |
| Initial sync and shutdown | 2 minutes, 30 seconds | Sync deadline applies only with election. Shutdown waits for worker exit. |

### 5.3 Compatibility requirements

API Server must support global Job and Runner watches, project Job reads and versioned status updates. Stop existing instances before changing election mode and restart with consistent settings. Non-electing instances ignore Leases. Identically named Leases in different namespaces do not exclude each other.

## 6. Error handling and recovery

### 6.1 Failure scenarios

These are cycle outcomes, separate from Job phases. For prolonged Pending states check leadership and queue health before constraints and capacity.

| Scenario | Outcome or cause | Response |
| --- | --- | --- |
| No node passes | `no-fit-runner` | Keep Pending and await backoff or events |
| No candidates and a node or plugin error | `runner-or-plugin-error` | Back off and inspect capacity formats, existing requests and tolerations |
| Invalid Job request | `invalid-job-resources` | End the attempt and count the invalid Job without capacity retries |
| Stale dequeued Job | `stale-queue-entry` | Discard and use current events |
| Reservation check failed or Job still eligible after a pre-bind version change or write conflict | `conflict` | Take a fresh snapshot after backoff |
| UID changed, no longer Pending or already bound | `job-no-longer-schedulable` | Release the reservation and stop this cycle |
| Disconnect after write or incomplete response | `bind-outcome-unknown` | Retain until watch update or expiry check |
| 401 or 403 during binding | `terminal-client-error` | Stop scheduling, fix access and restart |
| Expiry read fails | `error` | Retain and check again. Persistent failure can understate available capacity. |

### 6.2 Recovery behavior

Informers reconnect watches and relist as needed. Restart and failover reconstruct pending work and Running allocations from API Server. Local reservations, queue order and retry counts are volatile.

A Pending readback can release this generation before a delayed write takes effect. Reservations cannot guarantee capacity across restarts, late writes or multiple active replicas. Verify actual bindings and total node requests.

## 7. Security and permissions

### 7.1 Authentication

Scheduler verifies API Server over HTTPS using `--apiserver-ca`. With component authentication configure `--apiserver-client-cert` and `--apiserver-client-key` together. The client certificate URI SAN is `spiffe://eulermaker/internal/scheduler`. Use `--insecure-skip-verify` only for development.

### 7.2 Permission matrix

| Identity | Resource | Required operations |
| --- | --- | --- |
| Scheduler component | Global Jobs and Runners | List and watch |
| Scheduler component | Project Job and status subresource | Read Job and update status |
| Kubernetes service account | Lease in this namespace | Create Leases and read and update the `scheduler` Lease |
| Operations and monitoring | Health, readiness and metrics | Read through a restricted management network |

These permissions cover normal operation. When election is disabled, Scheduler needs no Lease access. Restrict management endpoints at deployment because they lack user authentication.

### 7.3 Auditing

Check phase, node and resource version by project, Job name and UID. Use leadership, `scheduler_queue_depth`, `scheduler_scheduling_attempts_total`, `scheduler_bind_total` and `scheduler_assumed_jobs` to isolate queueing, placement or confirmation issues.

`scheduler_assume_confirmation_total` distinguishes running, released, stale generations and confirmation errors. `scheduler_bind_unknown_release_total` counts all confirmation releases. Plugin duration, filter rejection and resource overcommit metrics currently report constant zeros and cannot rule out problems.

## 8. Acceptance criteria

### 8.1 Test environment and evaluation

Use an isolated project, controlled Jobs and Runners and an API Server fixture supporting delayed events and simulated writes. Election tests require a Kubernetes namespace and Lease permissions. Inject malformed fields, conflicts and late responses in component tests.

Record UIDs, versions, dequeue order, write counts, bindings and allocations. Recompute scores from fixed snapshots. Delay events during concurrency tests and inspect intermediate accounting for double deductions. Record actual results separately from these expectations.

### 8.2 Acceptance matrix

| Test ID | Features | Action | Expected result |
| --- | --- | --- | --- |
| <a id="sch-ac-001"></a>SCH-AC-001 | [SCH-OPS-001](#sch-ops-001) | Start two electing replicas and stop the leader | Only the Lease holder binds. The successor syncs before scheduling. |
| <a id="sch-ac-002"></a>SCH-AC-002 | [SCH-OPS-002](#sch-ops-002) | Fill a node with Running work, add a Pending request and delay the Runner list | No early binding. Existing allocations keep the Job waiting after sync. |
| <a id="sch-ac-003"></a>SCH-AC-003 | [SCH-OPS-003](#sch-ops-003) | Observe probes and leadership during standby, takeover, sync completion and shutdown | Standby can be ready with leadership 0. Takeover clears readiness until synced. Shutdown stops dequeuing. |
| <a id="sch-ac-004"></a>SCH-AC-004 | [SCH-QUEUE-001](#sch-queue-001) | Submit unbound, bound and terminal Jobs and recreate the unbound name | Only the eligible current instance participates. Old UID deletion cannot remove its replacement. |
| <a id="sch-ac-005"></a>SCH-AC-005 | [SCH-QUEUE-002](#sch-queue-002) | Pause dequeue, enqueue A, B, C with priorities 1, 5, 5 and use one worker. Repeat with updates to B while busy. | Order is B, C, A. Updates coalesce without parallel binding of B. |
| <a id="sch-ac-006"></a>SCH-AC-006 | [SCH-QUEUE-003](#sch-queue-003) | Trigger capacity backoff, refresh only heartbeat, then increase allocatable resources | Only the capacity change can wake retries early |
| <a id="sch-ac-007"></a>SCH-AC-007 | [SCH-FILTER-001](#sch-filter-001) | Use an empty runtime with evicted, disabled, incompatible and online empty-type nodes | Only the schedulable online empty-type node passes. Existing bindings remain. |
| <a id="sch-ac-008"></a>SCH-AC-008 | [SCH-FILTER-002](#sch-filter-002) | Require architecture and pool labels and match one or both | Only the double match proceeds |
| <a id="sch-ac-009"></a>SCH-AC-009 | [SCH-FILTER-003](#sch-filter-003) | Set two hard taints, tolerate one, then add Exists for the other | First rejected, then accepted |
| <a id="sch-ac-010"></a>SCH-AC-010 | [SCH-FILTER-004](#sch-filter-004) | On 4 cores and 8 GiB run 2 cores and 4 GiB and reserve 1 core and 2 GiB. Request 1 core with 2 or 3 GiB. | First fits exactly. Second lacks memory. Raising limits alone changes neither. |
| <a id="sch-ac-011"></a>SCH-AC-011 | [SCH-SCORE-001](#sch-score-001) | Leave 50% CPU and 75% memory after placement with one running and one assumed Job | Resource score 62 and Job score 33 |
| <a id="sch-ac-012"></a>SCH-AC-012 | [SCH-SCORE-002](#sch-score-002) | Give a and b scores 62 and 33 each and only a an untolerated soft taint. Then tolerate it. | b wins 54 to 53. Then a wins the tie. |
| <a id="sch-ac-013"></a>SCH-AC-013 | [SCH-BIND-001](#sch-bind-001) | Two one-core Jobs choose the last core concurrently. Delay the first response. | At most one reserves and writes. The other waits. |
| <a id="sch-ac-014"></a>SCH-AC-014 | [SCH-BIND-002](#sch-bind-002) | Delay a normal binding event and separately replace a Job after reservation | One write and one deduction across the event. The old cycle leaves the replacement untouched. |
| <a id="sch-ac-015"></a>SCH-AC-015 | [SCH-BIND-003](#sch-bind-003) | Return 409 and reread the same unbound Job, a bound Job or a replacement | Only the first retries. Newer bindings survive. |
| <a id="sch-ac-016"></a>SCH-AC-016 | [SCH-BIND-004](#sch-bind-004) | Disconnect after writing and reread Running on target, original unbound Pending or a read error | Wait for cache takeover, release and requeue, or retain for another check respectively |

## 9. References

- [Scheduler design](../design/scheduler.md)
- [Scheduler operations guide](../../../backend/scheduler/README.md)
- [Kubernetes deployment guide](../../../deploy/kubernetes/README.md)
- [Leader election manifest](../../../deploy/kubernetes/scheduler.yaml)
- [API Server functional specification](ebs-apiserver.md)
- [Controller Manager functional specification](controller-manager.md)
- [Runner design](../design/runner.md)
- [Resource model](../design/data-models.md)
