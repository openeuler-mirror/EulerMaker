<template>
  <section class="page-heading">
    <div><h1>{{ t("projects.title") }}</h1></div>
    <div class="page-actions">
      <button class="secondary-button" type="button" :disabled="createForbidden" :title="createForbidden ? t('projects.noPermission') : ''" @click="openDialog('import')"><Upload />{{ t("projects.importYaml") }}</button>
      <button class="primary-button" type="button" :disabled="createForbidden" :title="createForbidden ? t('projects.noPermission') : ''" @click="openDialog('create')"><Plus />{{ t("projects.create") }}</button>
      <button class="icon-button" type="button" :aria-label="t('common.refresh')" :disabled="loading" @click="reload"><Refresh /></button>
    </div>
  </section>

  <div v-if="successKey" class="success-banner" role="status"><CircleCheckFilled />{{ t(successKey, { name: createdName }) }}</div>
  <div v-if="actionErrorKey" class="inline-error action-error" role="alert"><WarningFilled />{{ t(actionErrorKey) }}</div>

  <section class="content-panel">
    <nav class="project-tabs" :aria-label="t('projects.type')">
      <button v-for="type in projectTypes" :key="type" type="button" :class="{ active: projectType === type }" :aria-current="projectType === type ? 'page' : undefined" @click="changeProjectType(type)">{{ t(`projects.${type}`) }}</button>
    </nav>
    <div class="list-toolbar">
      <label class="related-projects-filter" :class="{ selected: relatedOnly, disabled: !session.authenticated }" :title="!session.authenticated ? t('projects.relatedSignIn') : undefined">
        <input v-model="relatedOnly" type="checkbox" :disabled="!session.authenticated" />
        <span class="spec-status-filter-check" aria-hidden="true"><Check /></span>
        {{ t("projects.relatedOnly") }}
      </label>
      <label class="search-box">
        <Search />
        <input v-model.trim="keyword" type="search" :placeholder="t('projects.search')" />
      </label>
    </div>

    <div v-if="loading" class="skeleton-list" :aria-label="t('projects.loading')"><span v-for="item in 6" :key="item"></span></div>
    <div v-else-if="error" class="inline-error">
      <WarningFilled /><span>{{ error }}</span><button type="button" @click="reload">{{ t("common.reload") }}</button>
    </div>
    <div v-else class="project-table-wrap">
      <table class="project-table">
        <thead><tr>
          <th :aria-sort="sortOrder === 'asc' ? 'ascending' : sortOrder === 'desc' ? 'descending' : 'none'">
            <button class="project-sort-button" type="button" :aria-label="t(sortOrder === 'asc' ? 'projects.nameDescending' : 'projects.nameAscending')" @click="sortOrder = sortOrder === 'asc' ? 'desc' : 'asc'">
              {{ t("projects.project") }}<span class="project-sort-arrows" aria-hidden="true"><CaretTop :class="{ active: sortOrder === 'asc' }" /><CaretBottom :class="{ active: sortOrder === 'desc' }" /></span>
            </button>
          </th>
          <th>{{ t("projects.descriptionColumn") }}</th>
          <th><AppSelect v-model="distroFilter" :options="distroOptions" :label="t('projects.targetOS')" :class="{ 'distro-filter-active': distroFilter }" :title="distroFilter || t('projects.allDistros')" column-header /></th>
          <th>{{ t("project.buildTargets") }}</th>
          <th>{{ t("projects.createdAt") }}</th>
        </tr></thead>
        <tbody>
          <tr v-for="project in filtered" :key="project.metadata?.name">
            <td><RouterLink class="project-name-link" :to="`/projects/${encodeURIComponent(project.metadata?.name || '')}`"><strong>{{ project.spec?.displayName || project.metadata?.name }}</strong><small>{{ project.metadata?.name }}</small></RouterLink></td>
            <td class="project-description" :title="project.spec?.description || ''">{{ project.spec?.description || t("common.emptyValue") }}</td>
            <td>{{ project.spec?.distro || t("common.emptyValue") }}</td>
            <td>{{ (project.spec?.buildArches || []).join(" · ") || t("common.emptyValue") }}</td>
            <td>{{ formatDate(project.metadata?.creationTimestamp) }}</td>
          </tr>
          <tr v-if="!filtered.length"><td colspan="5"><EmptyState :title="t('projects.noMatch')" :description="t('projects.noMatchHint')" /></td></tr>
        </tbody>
      </table>
    </div>

    <div v-if="!loading && !error" class="table-footer">
      <div class="page-summary">
        <span>{{ t("common.count", { count: filtered.length }) }}</span>
        <AppSelect :model-value="String(pageSize)" :options="pageSizes.map(size => ({ value: String(size), label: t('common.itemsPerPage', { count: size }) }))" :label="t('common.perPage')" compact @change="changePageSize" />
        <nav class="pagination-row" :aria-label="t('common.pagination')">
          <button class="page-button arrow-button" type="button" :aria-label="t('common.previous')" :disabled="currentPage === 1 || loading" @click="goToPage(currentPage - 1)"><ArrowLeft /></button>
          <template v-for="item in paginationItems" :key="item.key">
            <span v-if="item.page === null" class="page-ellipsis">…</span>
            <button v-else class="page-button" :class="{ active: item.page === currentPage }" type="button" :aria-current="item.page === currentPage ? 'page' : undefined" :disabled="loading" @click="goToPage(item.page)">{{ item.page }}</button>
          </template>
          <button class="page-button arrow-button" type="button" :aria-label="t('common.next')" :disabled="currentPage >= totalPages || loading" @click="goToPage(currentPage + 1)"><ArrowRight /></button>
        </nav>
      </div>
    </div>
  </section>

  <ModalDialog v-if="dialog === 'create'" title-id="create-project-title" :title="t('projects.createTitle')" :eyebrow="t('projects.createEyebrow')" :close-label="t('common.close')" @close="closeDialog">
    <form class="project-form" @submit.prevent="submitForm">
      <div class="form-grid">
        <label class="field required-field"><span>{{ t("projects.name") }}</span><input v-model.trim="form.name" required maxlength="63" autocomplete="off" :placeholder="t('projects.namePlaceholder')" /></label>
        <label class="field"><span>{{ t("projects.displayName") }}</span><input v-model.trim="form.displayName" autocomplete="off" :placeholder="t('projects.displayNamePlaceholder')" /></label>
      </div>
      <label class="field"><span>{{ t("projects.descriptionField") }}</span><textarea v-model.trim="form.description" rows="3" :placeholder="t('projects.descriptionPlaceholder')"></textarea></label>
      <div v-if="canManageType" class="field"><span>{{ t("projects.type") }}</span><AppSelect :model-value="form.projectType" :options="[{ value: 'personal', label: t('projects.personal') }, { value: 'community', label: t('projects.community') }]" :label="t('projects.type')" @update:model-value="form.projectType = $event as ProjectType" /></div>
      <div class="form-grid">
        <div class="field"><span>{{ t("project.refType") }}</span><AppSelect :model-value="form.defaultRef.type" :options="[{ value: 'Branch', label: t('project.refBranch') }, { value: 'Tag', label: t('project.refTag') }]" :label="t('project.refType')" @update:model-value="form.defaultRef.type = $event as 'Branch' | 'Tag'" /></div>
        <label class="field"><span>{{ t("projects.defaultRef") }}</span><input v-model.trim="form.defaultRef.value" required autocomplete="off" /></label>
      </div>
      <label v-if="requiresOwner" class="field required-field"><span>{{ t("projects.ownerUser") }}</span><input v-model.trim="form.ownerUser" required autocomplete="off" :placeholder="t('projects.ownerUserPlaceholder')" /></label>
      <div class="field required-field">
        <span>{{ t("projects.targetOS") }}</span>
        <AppSelect :model-value="form.distro" :options="operatingSystems.map(value => ({ value, label: value }))"
          :label="t('projects.targetOS')" :placeholder="t('projects.selectDistro')" :disabled="targetConfigLoading || submitting"
          required @update:model-value="changeDistro" />
      </div>
      <fieldset class="target-fieldset" :disabled="targetConfigLoading || submitting">
        <legend>{{ t("project.buildTargets") }}</legend>
        <div v-if="availableArches.length" class="project-architecture-options">
          <label v-for="arch in availableArches" :key="arch" class="spec-status-filter-option" :class="{ selected: form.buildArches.includes(arch) }">
            <input v-model="form.buildArches" type="checkbox" :value="arch" />
            <span class="spec-status-filter-check" aria-hidden="true"><Check /></span>
            <span>{{ arch }}</span>
          </label>
        </div>
        <p v-else class="form-hint">{{ t(form.distro ? 'buildTargetConfig.empty' : 'projects.selectDistro') }}</p>
      </fieldset>
      <p v-if="targetConfigError" class="form-error" role="alert">{{ t(targetConfigError) }} <button type="button" @click="reloadTargetConfig">{{ t('common.reload') }}</button></p>
      <p v-else-if="targetConfigLoading" class="form-hint">{{ t('common.loading') }}</p>
      <div v-if="submitErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(submitErrorKey) }}</div>
      <div class="modal-actions"><button class="secondary-button" type="button" :disabled="submitting" @click="closeDialog">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="submitting">{{ submitting ? t("projects.submitting") : t("projects.submitCreate") }}</button></div>
    </form>
  </ModalDialog>

  <ModalDialog v-if="dialog === 'import'" title-id="import-project-title" :title="t('projects.importTitle')" :eyebrow="t('projects.importEyebrow')" :close-label="t('common.close')" @close="closeDialog">
    <form class="project-form" @submit.prevent="submitYaml">
      <p class="form-hint">{{ t("projects.importHint") }}</p>
      <label class="file-button secondary-button"><Upload />{{ t("projects.chooseFile") }}<input type="file" accept=".yaml,.yml,text/yaml,application/yaml" @change="readYamlFile" /></label>
      <span v-if="selectedFileName" class="selected-file">{{ selectedFileName }}</span>
      <label class="field required-field"><span>{{ t("projects.yamlContent") }}</span><textarea v-model="yamlSource" class="yaml-editor" required spellcheck="false" :placeholder="t('projects.yamlPlaceholder')"></textarea></label>
      <div v-if="submitErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(submitErrorKey) }}</div>
      <div class="modal-actions"><button class="secondary-button" type="button" :disabled="submitting" @click="closeDialog">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="submitting">{{ submitting ? t("projects.submitting") : t("projects.submitImport") }}</button></div>
    </form>
  </ModalDialog>
</template>

<script setup lang="ts">
import { ArrowLeft, ArrowRight, CaretTop, CaretBottom, Check, CircleCheckFilled, Plus, Refresh, Search, Upload, WarningFilled } from "@element-plus/icons-vue";
import { computed, onMounted, reactive, ref, watch } from "vue";
import { RouterLink, useRouter } from "vue-router";
import { useI18n } from "vue-i18n";

import { createProject, errorTranslationKey, list } from "@/api";
import EmptyState from "@/components/EmptyState.vue";
import AppSelect from "@/components/AppSelect.vue";
import ModalDialog from "@/components/ModalDialog.vue";
import { useBuildTargetConfig } from "@/composables/useBuildTargetConfig";

import { useSessionStore } from "@/stores/session";
import type { Project } from "@/types";
import { filterProjects } from "@/utils/projectList";
import { ProjectManifestError, projectFromForm, projectFromYaml } from "@/utils/projectManifest";
import { projectTypeSelector, PROJECT_TYPE_LABEL, type ProjectType } from "@/utils/projectType";
import { listRelatedProjects, PROJECT_LIST_INCLUDE_FIELDS } from "@/utils/relatedProjects";

const {
  supports: supportsBuildTarget, operatingSystems, arches,
  loading: targetConfigLoading, error: targetConfigError, reload: reloadTargetConfig,
} = useBuildTargetConfig();
const projects = ref<Project[]>([]);
const projectTypes: ProjectType[] = ["community", "personal"];
const projectType = ref<ProjectType>("community");
const relatedOnly = ref(false);
const relatedProjects = ref<Project[] | null>(null);
let loadSequence = 0;
const { t } = useI18n();
const router = useRouter();
const session = useSessionStore();
const loading = ref(true);
const errorKey = ref("");
const error = computed(() => (errorKey.value ? t(errorKey.value) : ""));
const keyword = ref("");
const distroFilter = ref("");
const sortOrder = ref("created");
const currentPage = ref(1);
const pageSizes = [10, 20, 50, 100] as const;
const pageSize = ref<number>(20);
const dialog = ref<"create" | "import" | "">("");
const submitting = ref(false);
const submitErrorKey = ref("");
const actionErrorKey = ref("");
const successKey = ref("");
const createdName = ref("");
const yamlSource = ref("");
const selectedFileName = ref("");
const form = reactive({
  name: "",
  displayName: "",
  description: "",
  defaultRef: { type: "Branch" as "Branch" | "Tag", value: "master" },
  distro: "",
  buildArches: [] as string[],
  ownerUser: "",
  projectType: "personal" as ProjectType,
});
const availableArches = computed(() => arches(form.distro));
const canCreate = computed(() => {
  const identity = session.session?.identity;
	return Boolean(identity?.scopes.some((scope) => ["ebs:user", "ebs:ops", "ebs:admin"].includes(scope)));
});
const createForbidden = computed(() => session.authenticated && !canCreate.value);
const canManageType = computed(() => session.role === "ops" || session.role === "admin");
const requiresOwner = computed(() => session.role === "admin");
const totalPages = computed(() => Math.max(1, Math.ceil(matchedProjects.value.length / pageSize.value)));
const paginationItems = computed(() => buildPaginationItems(totalPages.value, currentPage.value));
const visibleProjects = computed(() => relatedOnly.value ? relatedProjects.value || [] : projects.value);
const distroOptions = computed(() => [
  { value: "", label: t("projects.allDistros") },
  ...[...new Set(visibleProjects.value.map(item => item.spec?.distro).filter((value): value is string => Boolean(value)))].sort().map(value => ({ value, label: value })),
]);
const matchedProjects = computed(() => filterProjects(visibleProjects.value, keyword.value, distroFilter.value, sortOrder.value));
const filtered = computed(() => matchedProjects.value.slice((currentPage.value - 1) * pageSize.value, currentPage.value * pageSize.value));

watch(relatedOnly, reload);
watch(() => session.username, () => {
  if (!session.authenticated && relatedOnly.value) relatedOnly.value = false;
  else reload();
});
watch([keyword, distroFilter, sortOrder], resetPagination);

onMounted(() => loadProjects());

async function loadProjects(): Promise<void> {
  const sequence = ++loadSequence;
  loading.value = true;
  errorKey.value = "";
  try {
    if (relatedOnly.value) {
      const items = await listRelatedProjects(session.username, projectTypeSelector(projectType.value), () => sequence === loadSequence);
      if (sequence !== loadSequence) return;
      relatedProjects.value = items;
    } else {
      const items: Project[] = [];
      const seen = new Set<string>();
      const query = new URLSearchParams({ limit: "100", labelSelector: projectTypeSelector(projectType.value), includeFields: PROJECT_LIST_INCLUDE_FIELDS });
      let token = "";
      do {
        if (token) query.set("continue", token);
        const result = await list<Project>(`/apis/ebs/v1/projects?${query}`);
        if (sequence !== loadSequence) return;
        items.push(...result.items);
        token = result.next;
        if (token && seen.has(token)) throw new Error("Repeated project continuation token");
        seen.add(token);
      } while (token);
      projects.value = items;
    }
  } catch (reason) {
    if (sequence !== loadSequence) return;
    errorKey.value = errorTranslationKey(reason, "errors.loadProjects");
  } finally {
    if (sequence === loadSequence) loading.value = false;
  }
}

function changeProjectType(type: ProjectType): void {
  if (projectType.value === type) return;
  projectType.value = type;
  projects.value = [];
  reload();
}

function reload(): void {
  relatedProjects.value = null;
  resetPagination();
  void loadProjects();
}

function changePageSize(value: string): void {
  pageSize.value = Number(value);
  resetPagination();
}

function openDialog(kind: "create" | "import"): void {
  actionErrorKey.value = "";
  successKey.value = "";
  if (!session.authenticated) {
    void router.push({ name: "login", query: { redirect: "/projects" } });
    return;
  }
  if (!canCreate.value) {
    actionErrorKey.value = "projects.noPermission";
    return;
  }
  submitErrorKey.value = "";
  if (kind === "create") void reloadTargetConfig();
  dialog.value = kind;
}

function closeDialog(): void {
  if (submitting.value) return;
  dialog.value = "";
  submitErrorKey.value = "";
}

function changeDistro(distro: string): void {
  form.distro = distro;
  form.buildArches = form.buildArches.filter(arch => arches(distro).includes(arch));
  submitErrorKey.value = "";
}

async function submitForm(): Promise<void> {
  try {
    const project = projectFromForm(form);
    if (!form.buildArches.every(arch => supportsBuildTarget({ os: form.distro, arch }))) {
      submitErrorKey.value = "buildTargetConfig.unsupported";
      return;
    }
    project.metadata!.labels = { ...project.metadata?.labels, [PROJECT_TYPE_LABEL]: canManageType.value ? form.projectType : "personal" };
    await submitProject(project, "projects.createSuccess");
  } catch (reason) {
    setSubmitError(reason);
  }
}

async function submitYaml(): Promise<void> {
  try {
    await submitProject(projectFromYaml(yamlSource.value), "projects.importSuccess");
  } catch (reason) {
    setSubmitError(reason);
  }
}

async function submitProject(project: Project, messageKey: string): Promise<void> {
  submitting.value = true;
  submitErrorKey.value = "";
  try {
    const created = await createProject(project);
    const name = created.metadata?.name || project.metadata?.name || "";
    dialog.value = "";
    createdName.value = name;
    successKey.value = messageKey;
    relatedProjects.value = null;
    resetPagination();
    await loadProjects();
    if (name) await router.push({ name: "project", params: { name } });
  } finally {
    submitting.value = false;
  }
}

function setSubmitError(reason: unknown): void {
  submitErrorKey.value = reason instanceof ProjectManifestError ? reason.translationKey : errorTranslationKey(reason, "errors.requestFailed");
}

async function readYamlFile(event: Event): Promise<void> {
  const input = event.target as HTMLInputElement;
  const file = input.files?.[0];
  if (!file) return;
  submitErrorKey.value = "";
  selectedFileName.value = file.name;
  try {
    yamlSource.value = await file.text();
  } catch {
    submitErrorKey.value = "projects.fileReadFailed";
  }
}

function goToPage(page: number): void {
  if (page < 1 || page > totalPages.value || loading.value) return;
  currentPage.value = page;
}

function resetPagination(): void {
  currentPage.value = 1;
}

function buildPaginationItems(total: number, current: number): Array<{ key: string; page: number | null }> {
  const pages = new Set<number>();
  if (total <= 7) {
    for (let page = 1; page <= total; page += 1) pages.add(page);
  } else if (current <= 4) {
    for (let page = 1; page <= 5; page += 1) pages.add(page);
    pages.add(total);
  } else if (current >= total - 3) {
    pages.add(1);
    for (let page = total - 4; page <= total; page += 1) pages.add(page);
  } else {
    pages.add(1);
    pages.add(current - 1);
    pages.add(current);
    pages.add(current + 1);
    pages.add(total);
  }
  const sorted = [...pages].sort((left, right) => left - right);
  const result: Array<{ key: string; page: number | null }> = [];
  sorted.forEach((page, index) => {
    if (index > 0 && page - sorted[index - 1] > 1) result.push({ key: `ellipsis-${page}`, page: null });
    result.push({ key: `page-${page}`, page });
  });
  return result;
}

function formatDate(value?: string): string {
  if (!value) return t("common.emptyValue");
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return t("common.emptyValue");
  const pad = (part: number) => String(part).padStart(2, "0");
  return `${date.getFullYear()}/${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}
</script>

<style scoped>
.list-toolbar { flex-wrap: wrap; }
.project-sort-button { display: inline-flex; align-items: center; gap: 6px; padding: 0; border: 0; color: inherit; background: transparent; font: inherit; cursor: pointer; }
.project-sort-button:focus-visible { outline: 2px solid #68aaf4; outline-offset: 4px; }
.project-sort-arrows { display: inline-flex; flex-direction: column; color: #9aa6b6; }
.project-sort-arrows svg { width: 12px; height: 10px; }
.project-sort-arrows .active, .distro-filter-active { color: var(--blue); }
.related-projects-filter { position: relative; display: inline-flex; align-items: center; gap: 8px; margin-right: auto; color: #536176; font-size: 13px; white-space: nowrap; cursor: pointer; }
.related-projects-filter:hover:not(.disabled), .related-projects-filter.selected { color: var(--blue); }
.related-projects-filter.disabled { opacity: .5; cursor: not-allowed; }
.related-projects-filter input { position: absolute; width: 1px; height: 1px; opacity: 0; }
.related-projects-filter.selected .spec-status-filter-check { border-color: var(--blue); color: #fff; background: var(--blue); }
.related-projects-filter.selected .spec-status-filter-check svg { display: block; }
.related-projects-filter input:focus-visible + .spec-status-filter-check { outline: 2px solid #9bc5f5; outline-offset: 2px; }
</style>
