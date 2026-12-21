export interface ObjectMeta {
  uid?: string;
  name?: string;
  namespace?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  creationTimestamp?: string;
  deletionTimestamp?: string;
  resourceVersion?: string;
}

export interface ListMeta {
  continue?: string;
  remainingItemCount?: number;
}

export interface ResourceList<T> {
  items?: T[];
  metadata?: ListMeta;
}

export interface ConfiguredBuildTarget {
  os?: string;
  arch?: string;
}

export interface BuildTargetContent {
  targets: Record<string, { arches: Record<string, { image: string }> }>;
}

export interface Config {
  apiVersion?: "ebs/v1";
  kind?: "Config";
  metadata?: ObjectMeta;
  spec: { content: string };
}

export interface Script {
  apiVersion?: string;
  kind?: string;
  metadata?: ObjectMeta;
  spec: { content: string };
}

export interface PackageRepo {
  commitID?: string;
  name?: string;
  url?: string;
  ref?: string;
}

export interface BootstrapRepo {
  name?: string;
  url?: string;
}

export interface Project {
  apiVersion?: "ebs/v1";
  kind?: "Project";
  metadata?: ObjectMeta;
  spec?: {
    displayName?: string;
    description?: string;
    defaultRef?: string;
    packageURLTemplate?: string;
    buildPayload?: string;
    distro?: string;
    buildArches?: string[];
    packageRepos?: PackageRepo[];
    bootstrapRepos?: BootstrapRepo[];
  };
  status?: { phase?: string };
}

export interface Snapshot {
  metadata?: ObjectMeta;
  status?: {
    phase?: string;
    packageRepoStatuses?: Record<string, { commitID?: string; cloneURL?: string }>;
  };
}

export interface Build {
  metadata?: ObjectMeta;
  spec?: { buildType?: string; packages?: string[]; arch?: string; publish?: boolean };
  status?: {
    phase?: string;
    stage?: string;
    startTime?: string;
    endTime?: string;
    baseBuildRef?: { name?: string };
    conditions?: Array<{ type?: string; status?: string; reason?: string; message?: string }>;
  };
}

export type BuildResultPhase = "PrepareFailed" | "BuildFailed" | "RpmDependsMissing" | "InstallFailed" | "Succeeded" | "ArchUnsupported";

export interface BuildResult {
  metadata?: ObjectMeta;
  status: { specResults: Record<string, BuildResultPhase> };
}

export interface BuildInfo {
  metadata?: ObjectMeta;
  spec?: {
    image: string;
    buildPayload?: string;
    bootstrapRepos?: BootstrapRepo[];
  };
  status?: {
    phase?: string;
    specResults?: Record<string, {
      specName?: string;
      status: "Pending" | "Prepared" | "Running" | "Skipped" | BuildResultPhase;
      message?: string;
      missingDeps?: Record<string, unknown>;
      dispatchCount?: number;
    }>;
    conditions?: Array<{ type?: string; status?: string; reason?: string; message?: string }>;
  };
}

export type VersionConstraint = Partial<Record<"gt" | "ge" | "eq" | "le" | "lt", string>>;

export interface BuildGraphNode {
  version?: string;
  inDep?: Record<string, VersionConstraint>;
  installInDep?: Record<string, VersionConstraint>;
  outDep?: string[];
  bootstrapBreak?: boolean;
}

export interface BuildGraph {
  metadata?: ObjectMeta;
  status: { nodes: Record<string, BuildGraphNode> };
}

export interface Job {
  metadata?: ObjectMeta;
  status?: { phase?: string; stage?: string; runner?: string; startTime?: string; endTime?: string };
}

export interface SessionIdentity {
  name: string;
  scopes: string[];
}

export interface Session {
  token: string;
  identity: SessionIdentity;
  expiresAt?: number;
}

export interface ManagedUser {
  apiVersion?: "iam.ebs/v1";
  kind?: "User";
  metadata?: ObjectMeta & { uid?: string };
  spec?: { enabled?: boolean; scopes?: string[]; displayName?: string; email?: string; quota?: { projects?: number } };
}

export type MachineAccountType = "runner" | "service";
export type MachineAccountPermission = "projects:update" | "builds:create" | "builds:abort";

export interface MachineAccount {
  metadata?: ObjectMeta;
  spec?: {
    type?: MachineAccountType;
    tokenTTLSeconds?: number;
    projects?: string[];
    permissions?: MachineAccountPermission[];
  };
}

export interface Runner {
  metadata?: ObjectMeta;
  spec?: {
    instanceID?: string; type?: string; arch?: string; unschedulable?: boolean;
    taints?: Array<{ key: string; value?: string; effect: string }>;
  };
  status?: {
    phase?: string; heartbeat?: string; activeJobs?: number;
    capacity?: Record<string, string>; allocatable?: Record<string, string>;
    addresses?: Array<{ type?: string; address?: string }>;
    conditions?: Array<{ type: string; status: string; reason?: string; message?: string; lastTransitionTime?: string }>;
    info?: { os?: string; arch?: string; kernelVersion?: string; runtimeVersion?: string; agentVersion?: string };
  };
}

export interface BuildResourceContent {
  default?: { requests?: Record<string, string>; limits?: Record<string, string> };
  packages?: Record<string, unknown>;
}
