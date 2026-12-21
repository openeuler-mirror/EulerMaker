import { ApiError, request } from "@/api";
import type { Build, BuildResult, BuildResultPhase, ResourceList } from "@/types";

export function isPublishedBuild(build: Build): boolean {
  return Boolean(build.metadata?.name && !build.metadata.deletionTimestamp &&
    build.spec?.buildType !== "single" && build.spec?.publish !== false &&
    build.status?.phase === "Success" && build.status.stage === "publish");
}

export async function loadBuildResult(project: string, arch: string, signal: AbortSignal, buildName?: string) {
  const base = `/apis/ebs/v1/projects/${encodeURIComponent(project)}`;
  async function latestPublishedName() {
    const query = new URLSearchParams({
      limit: "1",
      labelSelector: `ebs.io/target-arch=${arch}`,
      fieldSelector: "status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null",
      includeFields: "metadata.name",
    });
    const builds = await request<ResourceList<Build>>(`${base}/builds?${query}`, { signal });
    return builds.items?.[0]?.metadata?.name;
  }

  async function readResult(name: string) {
    try {
      const path = `${base}/buildresults/${encodeURIComponent(name)}?includeFields=status.specResults`;
      const result = await request<BuildResult>(path, { signal });
      const entries = result.status?.specResults;
      if (!entries || typeof entries !== "object" || Array.isArray(entries)) throw new Error("Invalid BuildResult");
      return entries;
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) return null;
      throw error;
    }
  }

  const name = buildName || await latestPublishedName();
  if (!name) return null;
  const entries = await readResult(name);
  if (!entries && !buildName) {
    // The latest release may have been deleted between the two requests.
    const current = await latestPublishedName();
    if (!current) return null;
    if (current !== name) return { name: current, entries: await readResult(current) };
  }
  return { name, entries };
}

type ResultRow = { key: string; phase: BuildResultPhase };

export function summarizeBuildResult(entries: Record<string, BuildResultPhase>) {
  const specs: ResultRow[] = [];
  let succeeded = 0;
  let unsupported = 0;
  for (const key of Object.keys(entries).sort()) {
    if (key.endsWith("/")) continue;
    const phase = entries[key];
    specs.push({ key, phase });
    if (phase === "Succeeded") succeeded++;
    if (phase === "ArchUnsupported") unsupported++;
  }
  return { specs, succeeded, unsupported, failed: specs.length - succeeded - unsupported };
}
