<template>
  <article class="content-panel build-result-panel">
    <div class="section-heading">
      <h2>{{ t("project.buildResultTitle") }}</h2>
      <div class="result-actions">
        <button v-if="detail && !buildName" type="button" class="text-button" @click="chosenArch = ''">
          {{ t("project.buildResultBack") }}
        </button>
        <strong v-if="detail?.arch">{{ detail.arch }}</strong>
        <button class="secondary-button compact-button" type="button" :disabled="!results.length || refreshing"
          :title="t('common.refresh')" :aria-label="t('common.refresh')" @click="refresh"><Refresh /></button>
      </div>
    </div>
    <p v-if="!results.length" class="config-empty">{{ t("project.buildResultNoArch") }}</p>
    <div v-else-if="!detail" class="project-table-wrap">
      <table class="project-table result-overview" :aria-label="t('project.buildResultTitle')">
        <thead><tr>
          <th scope="col">{{ t("projects.targetArch") }}</th>
          <th scope="col">{{ t("project.status") }}</th>
          <th scope="col">{{ t("project.buildResultCount") }}</th>
          <th scope="col">{{ t("project.packageActions") }}</th>
        </tr></thead>
        <tbody v-for="item in results" :key="item.arch">
          <template v-if="item.summary">
            <tr v-for="(metric, index) in metrics" :key="metric.key">
              <th v-if="!index" scope="rowgroup" :rowspan="metrics.length">{{ item.arch }}</th>
              <td><StatusBadge :value="metric.phase" /></td>
              <td>{{ item.summary[metric.key] }}</td>
              <td v-if="!index" :rowspan="metrics.length">
                <button type="button" class="text-button" :aria-label="t('project.buildResultDetailsFor', { arch: item.arch })"
                  @click="chosenArch = item.arch">{{ t("project.buildResultDetails") }}</button>
              </td>
            </tr>
          </template>
          <tr v-else>
            <th scope="row">{{ item.arch }}</th>
            <td colspan="3" role="status">
              {{ t(item.message) }}
              <button v-if="item.message === 'project.buildResultError'" class="text-button" type="button"
                @click="load(item)">{{ t("common.reload") }}</button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <div v-else-if="detail.loading" class="skeleton-list" role="status" :aria-label="t('project.buildResultLoading')">
      <span v-for="item in 3" :key="item"></span>
    </div>
    <div v-else-if="detail.message === 'project.buildResultError'" class="inline-error compact-error" role="alert">
      <WarningFilled /><span>{{ t(detail.message) }}</span>
      <button type="button" @click="load(detail)">{{ t("common.reload") }}</button>
    </div>
    <template v-else>
      <p v-if="detail.name" class="result-version">{{ t(buildName ? "project.buildResultVersion" : "project.buildResultLatest") }}
        <code>{{ detail.name }}</code>
      </p>
      <p v-if="!detail.summary" class="config-empty">{{ t(detail.message) }}</p>
      <template v-else>
        <div class="result-counts">
          <span>Spec <strong>{{ detail.summary.specs.length }}</strong></span>
          <span>{{ t("project.buildInfoSucceededCount") }} <strong class="success">{{ detail.summary.succeeded }}</strong></span>
          <span>{{ t("project.buildInfoFailedCount") }} <strong class="failed">{{ detail.summary.failed }}</strong></span>
          <span>{{ t("project.buildInfoArchUnsupportedCount") }} <strong>{{ detail.summary.unsupported }}</strong></span>
        </div>
        <div class="result-toolbar">
          <label class="search-box">
            <Search /><input v-model="search" type="search" :aria-label="t('project.buildResultSearch')" :placeholder="t('project.buildResultSearch')" />
          </label>
          <AppSelect v-model="phase" :options="phaseOptions" :label="t('project.buildInfoBuildStatus')" compact />
        </div>
        <table v-if="filtered.length" class="project-table result-specs">
          <thead><tr>
            <th scope="col">{{ t("project.buildResultSpecKey") }}</th>
            <th scope="col">{{ t("project.buildInfoBuildStatus") }}</th>
          </tr></thead>
          <tbody>
            <tr v-for="row in visibleRows" :key="row.key">
              <td><code>{{ row.key }}</code></td>
              <td><StatusBadge :value="row.phase" /></td>
            </tr>
          </tbody>
        </table>
        <p v-else class="config-empty">{{ t("project.buildResultNoMatches") }}</p>
        <div v-if="filtered.length" class="table-footer">
          <div class="page-summary">
            <span>{{ t("common.count", { count: filtered.length }) }}</span>
            <AppSelect :model-value="String(pageSize)" :options="pageSizeOptions" :label="t('common.perPage')" compact
              @change="pageSize = Number($event)" />
            <nav class="pagination-row" :aria-label="t('project.buildResultTitle')">
              <button class="page-button arrow-button" type="button" :aria-label="t('common.previous')"
                :disabled="page === 1" @click="page--"><ArrowLeft /></button>
              <span class="page-button active" aria-current="page">{{ page }} / {{ totalPages }}</span>
              <button class="page-button arrow-button" type="button" :aria-label="t('common.next')"
                :disabled="page >= totalPages" @click="page++"><ArrowRight /></button>
            </nav>
          </div>
        </div>
      </template>
    </template>
  </article>
</template>

<script setup lang="ts">
import { ArrowLeft, ArrowRight, Refresh, Search, WarningFilled } from "@element-plus/icons-vue";
import { computed, ref, shallowReactive, shallowRef, watch } from "vue";
import { useI18n } from "vue-i18n";

import AppSelect from "@/components/AppSelect.vue";
import StatusBadge from "@/components/StatusBadge.vue";
import { loadBuildResult, summarizeBuildResult } from "@/utils/buildResult";

const props = defineProps<{ project: string; arches: string[]; buildName?: string; refreshKey?: number }>();
const { t } = useI18n();
const metrics = [
  { key: "succeeded", phase: "Succeeded" },
  { key: "failed", phase: "Failed" },
  { key: "unsupported", phase: "ArchUnsupported" },
] as const;

interface ArchitectureResult {
  arch: string;
  signal: AbortSignal;
  name?: string;
  summary?: ReturnType<typeof summarizeBuildResult>;
  message: string;
  loading: boolean;
}

const chosenArch = ref("");
const results = shallowRef<ArchitectureResult[]>([]);
const detail = computed(() => props.buildName ? results.value[0] : results.value.find(item => item.arch === chosenArch.value));
const refreshing = computed(() => detail.value?.loading ?? results.value.some(item => item.loading));
const specs = computed(() => detail.value?.summary?.specs || []);
const search = ref("");
const phase = ref("");
const phaseOptions = computed(() => {
  const phases = [...new Set(specs.value.map(row => row.phase))].sort();
  return [
    { value: "", label: t("project.buildResultAllStatuses") },
    ...phases.map(value => ({ value, label: t(`status.${value.toLowerCase()}`) })),
  ];
});
const filtered = computed(() => {
  const term = search.value.trim().toLowerCase();
  return specs.value.filter(row => (!phase.value || row.phase === phase.value) && row.key.toLowerCase().includes(term));
});
const page = ref(1);
const pageSize = ref(20);
const pageSizeOptions = computed(() => [20, 50, 100].map(count => ({
  value: String(count), label: t("common.itemsPerPage", { count }),
})));
const totalPages = computed(() => Math.max(1, Math.ceil(filtered.value.length / pageSize.value)));
const visibleRows = computed(() => filtered.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value));

watch([search, phase, pageSize], () => { page.value = 1; });

watch(() => detail.value?.summary, () => {
  search.value = "";
  phase.value = "";
  page.value = 1;
});

async function load(item: ArchitectureResult) {
  if (item.loading) return;
  item.loading = true;
  item.message = "project.buildResultLoading";
  item.summary = undefined;
  item.name = undefined;
  try {
    const data = await loadBuildResult(props.project, item.arch, item.signal, props.buildName);
    if (item.signal.aborted) return;
    item.name = data?.name;
    if (!data) item.message = "project.buildResultUnpublished";
    else if (!data.entries) item.message = "project.buildResultMissing";
    else {
      const summary = summarizeBuildResult(data.entries);
      if (summary.specs.length) {
        item.summary = summary;
        item.message = "";
      } else item.message = "project.buildResultEmpty";
    }
  } catch {
    if (!item.signal.aborted) item.message = "project.buildResultError";
  } finally {
    item.loading = false;
  }
}

function refresh() {
  if (detail.value) void load(detail.value);
  else results.value.forEach(load);
}

watch([() => props.project, () => props.arches.join(","), () => props.buildName, () => props.refreshKey],
  (_, __, onCleanup) => {
    const controller = new AbortController();
    onCleanup(() => controller.abort());
    const arches = props.buildName ? [props.arches[0] || ""] : props.arches;
    if (!arches.includes(chosenArch.value)) chosenArch.value = "";
    results.value = arches.map(arch => shallowReactive({
      arch, signal: controller.signal, message: "", loading: false,
    }));
    results.value.forEach(load);
  }, { immediate: true });
</script>

<style scoped>
.build-result-panel { min-width: 0; container-type: inline-size; }
.section-heading, .result-actions, .result-toolbar, .result-counts {
  display: flex; align-items: center; flex-wrap: wrap; gap: 10px;
}
.section-heading { margin-bottom: 14px; }
.result-actions, .result-version, .result-counts { color: var(--muted); font-size: 13px; }
.result-version { margin: 0 0 14px; overflow-wrap: anywhere; }
.result-version code { margin-left: 4px; color: var(--ink); }
.result-counts { padding: 12px; background: #f6f8fb; border-radius: 8px; gap: 10px 22px; }
.result-counts strong { margin-left: 4px; font-size: 16px; }
.result-counts .success { color: #098351; }
.result-counts .failed { color: #bf3c36; }
.result-toolbar { margin: 14px 0 12px; }
.search-box { flex: 1 1 160px; min-width: 0; height: 34px; }
.search-box input { min-width: 0; }
.project-table td:first-child { min-width: 0; overflow-wrap: anywhere; font-size: 13px; }
.result-specs th:last-child, .result-specs td:last-child { width: 1%; white-space: nowrap; }
.project-table td, .project-table th { padding: 8px 6px; }
.result-overview { font-size: 13px; font-variant-numeric: tabular-nums; }
.result-overview tbody + tbody { border-top: 1px solid var(--line); }
.result-overview tbody th { background: transparent; color: var(--ink); font-size: 13px; border: 0; }
.result-overview .text-button { padding: 0; font-size: 13px; }
.result-overview td[rowspan] { border: 0; }
@container (max-width: 400px) {
  .result-specs { table-layout: fixed; }
  .result-specs th:last-child { width: 45%; white-space: normal; }
  .project-table th { white-space: normal; }
  .project-table .status-badge { max-width: 100%; white-space: normal; overflow-wrap: anywhere; }
  .project-table :deep(.status-dot) { flex: none; }
}
</style>
