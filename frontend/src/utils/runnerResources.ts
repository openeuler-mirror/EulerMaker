import type { Runner } from "@/types";

function memoryBytes(value?: string): number | undefined {
  const match = value?.trim().match(/^(\d+(?:\.\d+)?)([KMGTPE]i?|k)?$/);
  if (!match) return undefined;
  const suffix = match[2] || "";
  const power = suffix ? "KMGTPE".indexOf(suffix[0].toUpperCase()) + 1 : 0;
  const bytes = Number(match[1]) * (suffix.endsWith("i") ? 1024 : 1000) ** power;
  return Number.isFinite(bytes) ? bytes : undefined;
}

function formatMemory(bytes: number, useTiB = false): string {
  const unit = useTiB && bytes >= 1024 ** 4 ? "TiB" : bytes >= 1024 ** 3 ? "GiB" : "MiB";
  const amount = bytes / 1024 ** (unit === "TiB" ? 4 : unit === "GiB" ? 3 : 2);
  return `${Number(amount.toFixed(2))} ${unit}`;
}

export function formatRunnerMemory(value?: string): string | undefined {
  const bytes = memoryBytes(value);
  return bytes === undefined ? undefined : formatMemory(bytes);
}

export function summarizeRunners(runners: Runner[]) {
  let online = 0;
  let activeJobs = 0;
  let cpu = 0;
  let memory = 0;
  let hasCPU = false;
  let hasMemory = false;
  for (const { status } of runners) {
    if (status?.phase === "Online") online++;
    activeJobs += status?.activeJobs ?? 0;
    const cores = status?.capacity?.cpu?.trim();
    if (cores && /^\d+$/.test(cores) && Number.isSafeInteger(Number(cores))) {
      cpu += Number(cores);
      hasCPU = true;
    }
    const bytes = memoryBytes(status?.capacity?.memory);
    if (bytes !== undefined) {
      memory += bytes;
      hasMemory = true;
    }
  }
  return {
    total: runners.length,
    online,
    activeJobs,
    cpu: hasCPU || !runners.length ? `${cpu} U` : undefined,
    memory: hasMemory || !runners.length ? formatMemory(memory, true) : undefined,
  };
}
