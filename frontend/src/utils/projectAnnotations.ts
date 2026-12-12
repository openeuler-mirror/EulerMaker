const labelPart = /^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$/;
const dnsPart = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/;

function validKey(key: string): boolean {
  const parts = key.split("/");
  const name = parts.at(-1)!;
  return parts.length <= 2 && name.length <= 63 && labelPart.test(name) &&
    (parts.length === 1 || (parts[0].length <= 253 &&
      parts[0].split(".").every(part => part.length <= 63 && dnsPart.test(part))));
}

export type ProjectAnnotationRow = { key: string; value: string };

// Preserve unrelated changes and reject concurrent edits to the same annotation.
export function projectAnnotationPatch(original: Record<string, string>, rows: ProjectAnnotationRow[], current: Record<string, string>, role: string): { annotations: Record<string, string | null>; error?: string } {
  const next = new Map<string, string>();
  for (const { key, value } of rows) {
    if (!validKey(key) || next.has(key)) return { annotations: {}, error: "project.invalidAnnotations" };
    next.set(key, value);
  }
  const annotations: Record<string, string | null> = Object.create(null);
  for (const key of new Set([...Object.keys(original), ...next.keys()])) {
    const oldValue = Object.hasOwn(original, key) ? original[key] : undefined;
    const value = next.get(key);
    if (oldValue === value) continue;
    if (key === "ebs.io/artifacts" && role !== "ops" && role !== "admin") {
      return { annotations: {}, error: "project.artifactsReadOnly" };
    }
    const currentValue = Object.hasOwn(current, key) ? current[key] : undefined;
    if (currentValue !== oldValue && currentValue !== value) return { annotations: {}, error: "errors.conflict" };
    annotations[key] = value ?? null;
  }
  return { annotations };
}
