import { list } from "@/api";
import type { Project } from "@/types";
import { isProjectMemberRole, PROJECT_MEMBER_PREFIX } from "./projectLabels";

export const PROJECT_LIST_INCLUDE_FIELDS = "metadata,spec.displayName,spec.description,spec.distro,spec.buildArches";

export async function listRelatedProjects(username: string, typeSelector: string, isCurrent: () => boolean): Promise<Project[]> {
  if (!username) return [];
  const key = PROJECT_MEMBER_PREFIX + username;
  const items: Project[] = [];
  const seen = new Set<string>();
  let token = "";
  do {
    if (!isCurrent()) return [];
    const query = new URLSearchParams({ limit: "100", labelSelector: `${typeSelector},${key}`, includeFields: PROJECT_LIST_INCLUDE_FIELDS });
    if (token) query.set("continue", token);
    const page = await list<Project>(`/apis/ebs/v1/projects?${query}`);
    items.push(...page.items.filter(project => project.metadata?.name && isProjectMemberRole(project.metadata.labels?.[key])));
    token = page.next;
    if (token && seen.has(token)) throw new Error("Repeated project continuation token");
    seen.add(token);
  } while (token);
  const createdAt = (project: Project): number => Date.parse(project.metadata?.creationTimestamp || "") || 0;
  return items.sort((a, b) =>
    createdAt(b) - createdAt(a) || (a.metadata?.name || "").localeCompare(b.metadata?.name || ""),
  );
}
