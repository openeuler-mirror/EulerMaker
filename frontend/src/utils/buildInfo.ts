import type { BuildInfo, Snapshot } from "../types";

export function buildInfoSpecRows(buildInfo: BuildInfo | null, snapshot: Snapshot | null) {
  return Object.entries(buildInfo?.status?.specResults || {})
    .map(([key, value]) => {
      const packageName = key.split("/", 1)[0];
      const name = value.specName || key;
      const buildStatus = value.status === "InstallFailed" ? "Succeeded" : value.status;
      return {
        key,
        name,
        specName: value.specName,
        message: value.message,
        packageName,
        commitID: packageName ? snapshot?.status?.packageRepoStatuses?.[packageName]?.commitID : undefined,
        buildStatus,
        displayStatus: buildStatus,
      };
    })
    .sort((left, right) => left.name.localeCompare(right.name));
}
