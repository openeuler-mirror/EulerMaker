import type { Project } from "@/types";

export function filterProjects(items: Project[], keyword: string, distro: string, order: string): Project[] {
  const search = keyword.trim().toLowerCase();
  return items.filter(item => (!distro || item.spec?.distro === distro) && (!search ||
    [item.metadata?.name, item.spec?.displayName, item.spec?.description].some(text => text?.toLowerCase().includes(search))
  )).sort((a, b) => {
    const nameOrder = (a.metadata?.name || "").localeCompare(b.metadata?.name || "", "en", { numeric: true });
    if (order === "asc") return nameOrder;
    if (order === "desc") return -nameOrder;
    const createdAt = (item: Project) => Date.parse(item.metadata?.creationTimestamp || "") || 0;
    return createdAt(b) - createdAt(a) || nameOrder;
  });
}
