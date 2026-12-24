# Kubernetes Deployment Design

[中文](../../zh/design/kubernetes-deployment.md) | English

This document defines the deployment boundaries and initial Kubernetes rollout for EulerMaker. Runner continues to execute builds directly. Local development uses `hacks/docker-compose.yml`. The manifests in `deploy/kubernetes/` target CCE. See the adaptation checklist below for self-managed clusters. Single-replica constraints come from the current implementation.

## Deployment boundaries

The deployment consists of the control plane, persistent services, and build nodes.

```text
Browser ── operator-configured entry point ── frontend ── ebs-gateway ── ebs-apiserver
                                                │            │               ├── dedicated etcd (Job, Runner)
                                                │            │               └── Elasticsearch (other resources and IAM)
                                                │            └── /auth/check
                                                └── /artifacts, /repositories ── artifact-manager ── node-local storage

controller-manager ── ebs-apiserver, git-server, artifact-manager
scheduler ── ebs-apiserver
Runner and Job containers (Docker/containerd) ── Gateway, Artifact Manager, and Git endpoints reachable from build nodes
```

- The frontend, Gateway, apiserver, Scheduler, Controller Manager, and Git Server run in the `ebs` namespace. Artifact Manager runs separately in `art-01`. The frontend and Controller Manager reach it at `artifact-manager.art-01`. Build nodes may run outside the cluster. Runner requires no Kubernetes ServiceAccount. Job containers have no direct Kubernetes API access.
- Deploy etcd and Elasticsearch in the target cluster with persistent volumes.
- Build EulerMaker images from each component's Dockerfile and push them to `swr.cn-north-4.myhuaweicloud.com/eulermaker/`. The templates use `:0.1.0` throughout, including Runner and the Mapping check/apply Jobs. etcd and Elasticsearch retain their own versions. Never overwrite released tags. Pin immutable digests in production. Pass application parameters through container `args`. Manage non-sensitive values in templates and mount JWT keys, repository credentials, signing credentials, and private keys read-only from Secrets or an external key store.
- `Config` and `Script` are EulerMaker API objects. After apiserver initializes the defaults, use the EulerMaker API for updates. Kubernetes ConfigMaps cannot replace these objects.

## Workloads and replicas

| Component | Kubernetes resource | Initial replicas | Service and probes | Constraints |
| --- | --- | ---: | --- | --- |
| frontend | Deployment | 3 | ClusterIP `:8080`, `/healthz` | Schedule on `ebs-control-plane` nodes. Route `/art-xx/artifacts/...` and `/art-xx/repositories/...` by instance namespace. Unprefixed paths still use the configured Artifact Manager. |
| ebs-gateway | Deployment | 3 | ClusterIP `:8080`, `/healthz` | Schedule on `ebs-control-plane` nodes. All replicas share a JWT signing key. Rate limits use per-replica counters. |
| ebs-apiserver | Deployment | 3 | Internal ClusterIP `:8443`, HTTPS `/livez` and `/readyz` | All three replicas share ES and etcd. Keep the service internal. |
| scheduler | Deployment, `Recreate` | 1 | Internal `:8080/healthz`, `/readyz`, `/metrics` | No leader election. Stop the old Pod before starting another scheduler. |
| controller-manager | Deployment, `Recreate` | 1 | Internal `:8080/healthz`, `/readyz`, `/metrics` | No leader election. Only one instance may run controllers at a time. |
| git-server | Deployment (`Recreate`) and dedicated PVC | 1 | HTTP `:8080/healthz`, `/readyz`, Smart HTTP `:8080/git/` | One writer per data directory. Restrict HTTP management access to Controller Manager. |
| artifact-manager | Deployment (`Recreate`) in `art-01` with node-local storage | 1 | HTTP `:8081/healthz`, `/readyz` | Pin to the only node labeled `node-role.kubernetes.io/art-01=`. Artifacts, intermediate and published repositories, and temporary directories must share a filesystem. |
| etcd | StatefulSet with one EVS PVC per member | 3 in production, 1 in development | Internal client and peer addresses only | Check peer latency before deploying across availability zones. |
| Elasticsearch | StatefulSet with one EVS PVC per data node | At least 3 in production, 1 in development | Internal HTTPS, API key authentication, and mutual TLS between nodes | Deploy a compatible version. Configure replica shards and node anti-affinity in production. Shared volumes cannot replace replicas. |

For external access, expose only the frontend and the Gateway, Artifact Manager, and Git Smart HTTP endpoints needed by build nodes. The frontend template provides a ClusterIP. Operators configure an Ingress or a NodePort Service, addresses, and TLS. Keep Scheduler and Controller Manager health ports, apiserver, and Git Server's HTTP management interface private. Git Server uses a single replica, a dedicated PVC, and `Recreate` to prevent overlapping writers. A persistent volume alone provides no data-layer high availability.

### Runner execution environment and service access

Kubernetes manages the control plane. Runner runs as a container or host service on dedicated build nodes. Give each node its own Runner name, MachineAccount credentials, and persistent `instanceID` file. Reuse that identity across restarts. Set `--container-runtime` to `docker` for the Docker Go client or `containerd` for the native containerd Go client. Configure the containerd socket, namespace, and snapshotter as appropriate. See [Runner design](runner.md) for runtime configuration and recovery.

Runner creates Job containers through the host runtime with host networking. These containers run outside Kubernetes Pods. Git Server returns an address-independent `clone_path` that the control plane stores as a `git-server:///...` logical address. Runner obtains endpoints from Gateway's `service-endpoints`. Internal mode resolves clone addresses through `gitServer.runnerInternalURL`. External mode uses the payload's `origin_url` and preserves `commit_id`. Before enabling builds, test Git connectivity from an actual Job container. Pod DNS and Service access may be unavailable there.

Controller Manager reads management endpoints from `Config/services`. Set `gitServer.internalURL` for Git Server (`http://git-server:8080` in the same namespace) and `artifactManagers` for the Artifact Manager instance table. The `--git-server-addr` flag is no longer used. See [service configuration](data-models~config.md#4-service-configuration-content) for initialization and updates. RpmRepo Controller selects an instance using the Project's `ebs.io/artifacts` annotation. Jobs receive logical `artifact://{instance}/...` URLs for intermediate repositories. Runner resolves these using a reachable Artifact Manager address. Test it from Runner and an actual Job container before enabling builds. Keep the raw management port private.

## Storage and recovery

| Data | Mount or service | Requirements |
| --- | --- | --- |
| Job and Runner | EulerMaker etcd, separate 100Gi high-performance EVS PVC per member | Take regular logical snapshots, back them up to OBS, and rehearse recovery. |
| Other API objects and IAM | Self-managed Elasticsearch, separate 1Ti SSD EVS PVC per data node | Back up regular Elasticsearch snapshots to OBS. Check current index aliases and mappings before upgrading. |
| Bare Git repositories | Git Server PVC mounted at `/var/lib/ebs-git` | Single writer. Size capacity and IOPS for the mirrored repositories. |
| Artifacts, RPM repositories, and publication directories | Dedicated node's `/srv/artifacts` mounted at `/var/lib/ebs-artifacts` via `hostPath` | Require hard links and atomic rename on one filesystem. Keep uploads and both repository types on the same volume. Restore local data after node failure. |
| Runner work/results/cleanup/instance ID | `/var/lib/ebs-runner` on each build node | Persist locally. Monitor disk space, inodes, and cleanup thresholds separately. |

See the [deployment guide](../../../deploy/kubernetes/README.md) for the initial CCE manifests, deployment order, and limitations. New ES indices created by apiserver have one replica. Check and update existing replica counts separately during migration. Code upgrades leave them unchanged. The manifests configure mutual TLS for apiserver-to-etcd connections, etcd peers, and ES transport, plus ES HTTPS and API key authentication. Backup jobs and automatic certificate rotation remain outstanding. Verify the [etcd transport and client certificate boundaries](ebs-apiserver.md#etcd-transport-and-client-certificates) before production.

For live etcd and Elasticsearch data, use CCE `csi-disk` or zone-aware `csi-disk-topology`. StatefulSet `volumeClaimTemplates` must allocate an independent `ReadWriteOnce` PVC per member. Prefer SSD volumes sized for latency, IOPS, and capacity. Schedule Pods in compatible zones and use node anti-affinity and topology spread to separate members. Retain underlying volumes in production when a StatefulSet or PVC is deleted. Test expansion, node migration, and recovery regularly. Keep live data off SFS and OBS. Use OBS only for backups. See [CCE StatefulSet mounts and RWO constraints](https://support.huaweicloud.com/usermanual-cce/cce_10_0616.html) and [etcd disk recommendations](https://etcd.io/docs/v3.5/op-guide/hardware/).

Use logical etcd backups such as `etcdctl snapshot save` and an Elasticsearch snapshot repository. Copying a live PVC cannot guarantee application consistency. Verify the OBS repository plugin or compatible interface and credentials against the chosen ES version. Artifact Manager materializes RPMs through hard links from Artifacts and base intermediate repositories, then atomically renames the working directory under the same data root. The local filesystem must support both operations. Run on one designated data node. Independent directories on multiple nodes provide no failover. Record how etcd, Elasticsearch, and Artifact Manager backups relate to a common recovery point. Without distributed transactions, independently taken snapshots may disagree.

To migrate from Compose, stop writes, back up `/srv/etcd`, `/srv/es`, `/srv/git`, and `/srv/artifact`, then import into the respective StatefulSet PVCs, Git Server PVC, and Artifact Manager node directory. Verify objects, repositories, and downloads. Never copy live directories.

## Networking and identity

| Traffic | Address or entry point | Controls |
| --- | --- | --- |
| Browser to frontend | ClusterIP by default, optional Ingress or NodePort | Expose only the frontend to browsers. Existing Nginx routes `/auth`, `/apis`, `/artifacts`, and `/repositories`. |
| Gateway, Scheduler, Controller Manager to apiserver | `https://ebs-apiserver:8443` ClusterIP | Verify the server CA and use individual client certificates. Keep apiserver internal. |
| apiserver to etcd | Three endpoints at `https://etcd-{0,1,2}.etcd:2379` | Verify the server CA and each member's DNS SAN. etcd verifies the apiserver client certificate. |
| etcd peers | Port `:2380` on each headless Service member FQDN | HTTPS with a separate peer CA. All three members currently share a peer certificate and private key. |
| apiserver to Elasticsearch | `https://elasticsearch:9200` | Same-namespace Service. Verify the HTTP server certificate and read an API key scoped to `ebs-*` indices from a Secret file. |
| Elasticsearch peers | Each member's `:9300` | Mutual TLS on transport. Members currently share a certificate and verify a dedicated CA. |
| Controller Manager to Git Server HTTP and internal Artifact Manager APIs | In-cluster Services | Allow only Controller Manager. Exclude internal APIs from public frontend routes. |
| Runner to Gateway and Artifact Manager | Private HTTPS endpoints reachable from build nodes | Runner token. Artifact Manager validates it via Gateway `/auth/check`. |
| Job containers to Git Smart HTTP and artifact repositories | Private domains reachable from build nodes | Read-only Git Smart HTTP. Configure firewall and access rules by build subnet. |

For internal mTLS, server certificate SANs must include the names clients use. A certificate covering only `ebs-apiserver` is insufficient for `ebs-apiserver.ebs.svc`. Replace long-lived development certificates for production. Enable apiserver client certificate verification and remove Compose's `--insecure-skip-verify` and unauthenticated modes. If any certified component can still access all business APIs, restrict access with network ACLs, security groups, or host firewalls. Least privilege requires per-resource authorization.

Use separate Secrets for the Gateway JWT key, ES API key, TLS private keys, Runner MachineAccount credentials, optional Git Server `auth.toml`, and GPG/Signatrust credentials. Keep them out of ConfigMaps and images. The current Git Server template accesses public repositories anonymously and needs no authentication Secret. ES probes check TCP only. Verify cluster health separately over authenticated HTTPS as described in [Elasticsearch deployment](../../../deploy/kubernetes/README.md#3-部署-elasticsearch). Use independent etcd server, client, and peer trust chains. Never mount issuing CA private keys into workloads. Update trust chains before rolling client and server restarts for rotation. Schedule JWT key rotation separately because it invalidates existing tokens.

## Adapting to self-managed Kubernetes clusters

The CCE templates in `deploy/kubernetes/` cover data services and application components. Before production, configure private endpoints, credentials, certificates, backups, and remaining data-service TLS settings. Preserve the `ebs` namespace, Service names, stable StatefulSet member names, and application paths. Adapt provider-specific storage settings first.

| Area | CCE assumption | Changes and checks for self-managed clusters |
| --- | --- | --- |
| Storage classes and PVCs | `storageclass.yaml` uses Everest CSI and EVS SSD. etcd and ES `volumeClaimTemplates` and the Git Server PVC reference `ebs-disk-ssd-retain`. Artifact Manager uses local `/srv/artifacts`. | Select an installed CSI driver and block storage class or pre-provision PVs. Update `storageClassName` in both StatefulSets' `volumeClaimTemplates` and the Git Server PVC. Verify separate `ReadWriteOnce` volumes, `Retain` policy, expansion, and binding mode. Prepare writable `/srv/artifacts` and backups on the sole artifact node. Data will not migrate automatically after failure. |
| Nodes and scheduling | Empty-value labels include `node-role.kubernetes.io/etcd=` for etcd, `node-role.kubernetes.io/elasticsearch=` for ES, `node-role.kubernetes.io/ebs-control-plane=` for apiserver, Gateway, frontend, Scheduler, Controller Manager and Git Server, and `node-role.kubernetes.io/art-01=` for Artifact Manager. | Provide at least three dedicated nodes each for etcd and ES. Label only the node holding `/srv/artifacts` with `art-01`. Label control-plane nodes and verify capacity. Check ROLES in `kubectl get nodes`. When reducing development `replicas`, also adjust initial members, bootstrap lists, and PDB `minAvailable`. |
| Kernel and images | ES needs `vm.max_map_count >= 262144` on the host. Images come from `quay.io` and `docker.elastic.co`. | Persist the setting on ES nodes. Verify architecture support and image pulls or switch to a private registry. Reassess resource requests and PVC sizes. |
| Entry points and build network | The control plane uses cluster DNS. Runner and Job containers need Gateway, Artifact Manager, and Git Smart HTTP endpoints reachable outside the cluster. | Provide reachable endpoints, private DNS, certificates, and firewall rules. Reserve `*.svc.cluster.local` for in-cluster clients. Restrict access to Artifact Manager management APIs. |
| Runner runtime | Docker Go client and native containerd Go client | Set `--container-runtime` and socket permissions per node. Match the containerd namespace and snapshotter. Test pulls, mounts, host networking, and restart recovery. See [Runner design](runner.md). |
| Backups and credentials | OBS stores etcd and ES backups. Manifests configure TLS and authentication for both services. Backup jobs and automatic rotation are pending. | Select available object storage or backup services. Test logical etcd and ES snapshot repository restores. Manage and rotate production Secrets. Live PVC copies cannot guarantee consistency. |
| Applications | Templates cover frontend, Gateway, apiserver, Scheduler, Controller Manager, Git Server, and Artifact Manager. Runner runs outside Kubernetes. | Supply images, Secrets, private endpoints, and build-node routes. Isolate internal endpoints and perform end-to-end acceptance checks. |

Before deployment, inspect `kubectl get storageclass` and `kubectl get nodes -L kubernetes.io/hostname,topology.kubernetes.io/zone`. Verify CSI can provision the PVCs. For the three-member CCE topology, bootstrap ES exactly once in the order described in the [deployment guide](../../../deploy/kubernetes/README.md). Never reapply bootstrap configuration during recovery. Verify all three etcd members, ES cluster and shard health, PVC recovery after node failure, and connectivity from real Runner and Job containers to internal endpoints.

## Deployment order and acceptance

1. Prepare the registry, CSI/StorageClass, build-node routes, and Secrets. Configure DNS and TLS for external frontend access if needed. Test hard links, rename, capacity, and backup on the Artifact Manager node. Verify Controller Manager's in-cluster addresses and Runner's build-network addresses separately.
2. Deploy etcd and Elasticsearch and verify persistence and recovery. Configure certificates first. Once ES is healthy, create the API key Secret. Start apiserver with `--etcd-servers=https://etcd-0.etcd:2379,https://etcd-1.etcd:2379,https://etcd-2.etcd:2379`, `--etcd-cafile`, `--etcd-certfile`, and `--etcd-keyfile`. Wait for `/readyz` and check default Config/Script objects, ES indices, and IAM initialization. A fixed `sleep` cannot establish readiness.
3. Start Scheduler and Git Server. Start Gateway and wait for readiness before starting Artifact Manager, which depends on `/auth/check`. Start one Controller Manager last. Use Git Server's `/readyz`. Artifact Manager's `/readyz` currently indicates HTTP responsiveness only. Reporting completed recovery requires additional readiness tracking.
4. Configure frontend Ingress or NodePort if needed. Connect one dedicated Runner. From a real Job container, check Gateway, Artifact Manager, Git clone, and base RPM repositories. Complete a single-package build, log upload, intermediate repository materialization, and download.
5. Before adding Runner nodes, test `instanceID` continuity across restarts, Job recovery, aborts, and workspace cleanup. Keep one active Scheduler and one active Controller Manager. Prevent old and new instances from overlapping during updates.

Use liveness probes to detect processes that require a restart. Remove unready Pods from Service endpoints without repeatedly restarting them. Configure startup probes for longer Git Server and Artifact Manager recovery windows. Match paths to actual implementations and test each probe through fault injection. See [Kubernetes probes](https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/) for startup, liveness, and readiness semantics.

Initial acceptance covers rejection of direct apiserver access without a certificate, component identity recognition, controller and scheduler restart recovery, recovery after volume reattachment, Git repository availability after restart, intermediate and published repository downloads after Artifact Manager restart, Runner node disconnection and recovery, full-storage alerts and cleanup, and API object consistency with RPM files after restore. Future work includes Scheduler and Controller Manager leader election, multiple Artifact/Git writers, and a Kubernetes-native Job executor.
