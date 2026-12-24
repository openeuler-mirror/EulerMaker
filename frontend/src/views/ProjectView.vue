<template>
  <div class="detail-toolbar">
    <RouterLink class="back-link" to="/projects"><ArrowLeft /> {{ t("project.back") }}</RouterLink>
  </div>
  <div v-if="exportErrorKey" class="inline-error action-error" role="alert"><WarningFilled />{{ t(exportErrorKey) }}</div>
  <div v-if="copyErrorKey" class="inline-error action-error" role="alert"><WarningFilled />{{ t(copyErrorKey) }}</div>
  <div v-if="buildActionErrorKey" class="inline-error action-error" role="alert"><WarningFilled />{{ t(buildActionErrorKey) }}</div>
  <div v-if="createdBuildNames.length" class="success-banner" role="status"><CircleCheckFilled />{{ createdBuildNames.length === 1 ? t("project.buildCreated", { name: createdBuildNames[0] }) : t("project.buildsCreated", { count: createdBuildNames.length }) }}</div>
  <div v-if="abortedBuildName" class="success-banner" role="status"><CircleCheckFilled />{{ t("project.buildAborted", { name: abortedBuildName }) }}</div>
  <div v-for="buildName in Object.keys(pendingBuildDeletions)" :key="buildName" class="success-banner" role="status">{{ t("project.buildDeletionAccepted", { name: buildName }) }}</div>
  <div v-for="buildName in completedBuildDeletions" :key="buildName" class="success-banner" role="status"><CircleCheckFilled />{{ t("project.buildDeletionCompleted", { name: buildName }) }}</div>
  <div v-if="buildDeletionRefreshFailed" class="inline-error" role="alert"><WarningFilled />{{ t("project.buildDeletionRefreshFailed") }}<button type="button" @click="refreshBuildDeletions">{{ t("common.reload") }}</button></div>

  <div v-if="loadingProject" class="skeleton-list page-skeleton" :aria-label="t('project.loading')"><span v-for="item in 5" :key="item"></span></div>
  <div v-else-if="projectError" class="inline-error page-error">
    <WarningFilled /><span>{{ projectError }}</span><button type="button" @click="loadProject()">{{ t("common.reload") }}</button>
  </div>
  <template v-else-if="project">
    <section class="project-hero">
      <div class="project-hero-copy">
        <div class="title-with-status"><h1>{{ project.spec?.displayName || project.metadata?.name }}</h1><span class="project-id"><code>{{ project.metadata?.name }}</code><button type="button" :class="{ copied: copiedId }" :aria-label="copiedId ? t('project.copied') : t('project.copyProjectId')" :title="copiedId ? t('project.copied') : t('project.copyProjectId')" @click="copyProjectId"><Check v-if="copiedId" /><DocumentCopy v-else /></button></span></div>
        <p>{{ project.spec?.description || t("project.noDescription") }}</p>
        <dl class="project-hero-meta">
          <div><dt>{{ t("projects.targetOS") }}</dt><dd>{{ project.spec?.distro || t("common.emptyValue") }}</dd></div>
          <div><dt>{{ t("project.defaultRef") }}</dt><dd>{{ gitRefLabel(project.spec?.defaultRef) }}</dd></div>
          <div><dt>{{ t("project.createdAt") }}</dt><dd>{{ formatDate(project.metadata?.creationTimestamp) }}</dd></div>
        </dl>
        <div v-if="canStartBuild" class="project-build-actions">
          <button class="primary-button" type="button" :disabled="buildConfigurationMissing" :title="buildConfigurationMissing ? t('project.buildConfigurationRequired') : ''" @click="openBuildDialog('full')">{{ t("project.fullBuild") }}</button>
          <button class="secondary-button" type="button" :disabled="buildConfigurationMissing" :title="buildConfigurationMissing ? t('project.buildConfigurationRequired') : ''" @click="openBuildDialog('incremental')">{{ t("project.incrementalBuild") }}</button>
          <button class="secondary-button" type="button" :disabled="buildConfigurationMissing" :title="buildConfigurationMissing ? t('project.buildConfigurationRequired') : ''" @click="openBuildDialog('specified')">{{ t("project.specifiedBuild") }}</button>
          <button class="secondary-button" type="button" :disabled="buildConfigurationMissing" :title="buildConfigurationMissing ? t('project.buildConfigurationRequired') : ''" @click="openBuildDialog('single')">{{ t("project.singleBuild") }}</button>
        </div>
      </div>
      <div class="project-hero-actions">
        <button class="secondary-button" type="button" @click="exportYaml"><Download />{{ t("project.exportYaml") }}</button>
        <a v-if="repoDownloadPath" class="project-repo-download-link" :href="repoDownloadPath">{{ t("project.repoDownloadLink") }}</a>
        <span v-else class="inline-error" role="alert">{{ t("project.unsupportedArtifactInstance") }}</span>
      </div>
    </section>

    <nav class="project-tabs" role="tablist" :aria-label="t('project.tabsLabel')">
      <button v-for="tab in tabs" :id="`project-tab-${tab.id}`" :key="tab.id" type="button" role="tab" :aria-selected="activeTab === tab.id" :aria-controls="`project-panel-${tab.id}`" :class="{ active: activeTab === tab.id }" @click="selectTab(tab.id)">{{ tab.label }}</button>
    </nav>

    <section v-if="activeTab === 'overview'" id="project-panel-overview" class="project-tab-panel" role="tabpanel" aria-labelledby="project-tab-overview">
      <div class="project-packages-layout">
      <article class="content-panel project-packages-panel">
        <div class="section-heading">
          <div><h2>{{ t("project.packageRepositories") }}</h2></div>
        </div>
        <div class="package-list-toolbar">
          <button v-if="canEditProject" class="secondary-button compact-button" type="button" @click="openPackageEditor"><Plus />{{ t("project.addPackage") }}</button>
          <button v-if="canEditProject" class="primary-button compact-button" type="button" @click="packageYamlOpen = true"><Edit aria-hidden="true" />{{ t('project.packageYamlTitle') }}</button>
          <label class="search-box"><Search /><input v-model="packageSearch" type="search" :placeholder="t('project.searchPackages')" :aria-label="t('project.searchPackages')" /></label>
        </div>
        <div v-if="packageSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.packageSaved") }}</div>
        <div v-if="deletedPackageName" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.packageDeleted", { name: deletedPackageName }) }}</div>
        <div v-if="packageReposLoading" class="skeleton-list" :aria-label="t('project.loadingPackages')"><span v-for="item in 3" :key="item"></span></div>
        <div v-else-if="packageReposErrorKey" class="inline-error compact-error" role="alert"><WarningFilled /><span>{{ t(packageReposErrorKey) }}</span><button type="button" @click="loadPackageRepos">{{ t("common.reload") }}</button></div>
        <div v-else-if="filteredPackageRepos.length" class="project-table-wrap">
          <table class="project-table config-table package-table" :class="{ 'has-actions': canEditProject || canStartBuild }">
            <thead><tr>
              <th>{{ t("project.repositoryName") }}</th>
              <th>URL</th>
              <th>Git ref</th>
              <th v-if="canEditProject || canStartBuild" class="package-actions-column">{{ t("project.packageActions") }}</th>
            </tr></thead>
            <tbody>
              <tr v-for="(repo, index) in paginatedPackageRepos" :key="`${repo.name}-${index}`" :class="{ 'selected-package-row': selectedPackageName === repo.name }">
                <td><button class="package-name-button" type="button" :aria-pressed="selectedPackageName === repo.name" :disabled="!repo.name" @click="selectPackage(repo.name || '')">{{ repo.name || t("common.emptyValue") }}</button></td>
                <td><code :title="packageDisplayURL(repo) || undefined">{{ packageDisplayURL(repo) || t("common.emptyValue") }}</code></td>
                <td><span class="package-git-ref" :title="packageDisplayRef(repo) || undefined">{{ packageDisplayRef(repo) || t("common.emptyValue") }}</span></td>
                <td v-if="canEditProject || canStartBuild" class="package-actions-column">
                  <button v-if="canStartBuild" class="text-button" type="button"
                    :disabled="!repo.name || buildConfigurationMissing || creatingBuild"
                    :aria-label="t('project.buildPackage', { name: repo.name })"
                    :title="buildConfigurationMissing ? t('project.buildConfigurationRequired') : ''"
                    @click="openBuildDialog('single', repo.name || '')">{{ t("project.buildPackageAction") }}</button>
                  <button v-if="canEditProject" class="text-button" type="button" :disabled="!repo.name" :aria-label="t('project.editPackage', { name: repo.name })" @click="openPackageEdit(repo)">{{ t("common.edit") }}</button>
                  <button v-if="canEditProject" class="text-button danger-link" type="button" :aria-label="t('project.deletePackage', { name: repo.name })" :disabled="!repo.name" @click="openPackageDelete(repo.name || '')">{{ t("project.deletePackageAction") }}</button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-else class="config-empty">{{ t(project.spec?.packageRepos?.length ? "project.noMatchingPackages" : "project.noPackageRepositories") }}</p>
        <div v-if="filteredPackageRepos.length" class="table-footer">
          <div class="page-summary">
            <span>{{ t("common.count", { count: filteredPackageRepos.length }) }}</span>
            <AppSelect :model-value="String(packagePageSize)" :options="packagePageSizes.map(size => ({ value: String(size), label: t('common.itemsPerPage', { count: size }) }))" :label="t('common.perPage')" compact @change="packagePageSize = Number($event); packageCurrentPage = 1" />
            <nav class="pagination-row" :aria-label="t('common.pagination')">
              <button class="page-button arrow-button" type="button" :aria-label="t('common.previous')" :disabled="packageCurrentPage === 1" @click="packageCurrentPage -= 1"><ArrowLeft /></button>
              <template v-for="item in packagePaginationItems" :key="item.key">
                <span v-if="item.page === null" class="page-ellipsis">…</span>
                <button v-else class="page-button" :class="{ active: item.page === packageCurrentPage }" type="button" :aria-current="item.page === packageCurrentPage ? 'page' : undefined" @click="packageCurrentPage = item.page">{{ item.page }}</button>
              </template>
              <button class="page-button arrow-button" type="button" :aria-label="t('common.next')" :disabled="packageCurrentPage === packageTotalPages" @click="packageCurrentPage += 1"><ArrowRight /></button>
            </nav>
          </div>
        </div>
      </article>
      <BuildResultPanel v-show="!selectedPackageName" :key="name" :project="name" :arches="project.spec?.buildArches || []"
        :refresh-key="completedBuildDeletions.length" />
      <article v-if="selectedPackageName" ref="packageDetailPanel" class="content-panel package-detail-panel">
        <div class="section-heading">
          <h2>{{ selectedPackageName }}</h2>
          <button class="package-detail-close" type="button" :aria-label="t('project.closePackageDetails')"
            :title="t('project.closePackageDetails')" @click="closePackageDetails"><Close /></button>
        </div>
        <section class="package-detail-section">
          <div class="section-heading">
            <h3>{{ t("project.packageJobHistory") }}<small v-if="project.spec?.distro">{{ project.spec.distro }}</small></h3>
            <span v-if="!packageHistoryLoading && !packageHistoryErrorKey">{{ t("common.count", { count: packageHistoryTotal }) }}</span>
          </div>
          <div v-if="packageHistoryLoading" class="skeleton-list" :aria-label="t('project.loadingPackageJobs')"><span v-for="item in 3" :key="item"></span></div>
          <div v-else-if="packageHistoryErrorKey" class="inline-error compact-error" role="alert"><WarningFilled /><span>{{ t(packageHistoryErrorKey) }}</span><button type="button" @click="loadPackageHistory(packageHistoryPage)">{{ t("common.reload") }}</button></div>
          <p v-else-if="!packageHistoryJobs.length" class="config-empty">{{ t("project.noPackageJobs") }}</p>
          <div v-else class="project-table-wrap package-job-list">
            <table class="project-table package-job-table" :aria-label="t('project.packageJobHistory')">
              <thead>
                <tr>
                  <th scope="col">{{ t("jobControl.name") }}</th>
                  <th scope="col">Git ref</th>
                  <th scope="col">Commit ID</th>
                  <th scope="col">{{ t("projects.targetArch") }}</th>
                  <th scope="col">{{ t("jobControl.phase") }}</th>
                  <th scope="col">{{ t("jobControl.startedAt") }}</th>
                </tr>
              </thead>
              <tbody>
                <template v-for="job in packageHistoryJobs" :key="job.metadata?.uid || job.metadata?.name">
                  <tr>
                    <td>
                      <button v-if="job.metadata?.name" class="job-name-link job-name-button" type="button"
                        :aria-expanded="expandedPackageJobName === job.metadata.name" @click="togglePackageJobDetails(job.metadata.name)">
                        {{ job.metadata.name }}
                      </button>
                      <span v-else>{{ t("common.emptyValue") }}</span>
                    </td>
                    <td :title="job.metadata?.annotations?.['ebs.io/git-ref']">{{ job.metadata?.annotations?.["ebs.io/git-ref"] || t("common.emptyValue") }}</td>
                    <td>
                      <code v-if="job.metadata?.annotations?.['ebs.io/git-commit']" :title="job.metadata.annotations['ebs.io/git-commit']">{{ job.metadata.annotations["ebs.io/git-commit"].slice(0, 12) }}</code>
                      <span v-else>{{ t("common.emptyValue") }}</span>
                    </td>
                    <td>{{ job.metadata?.labels?.["ebs.io/target-arch"] || t("common.emptyValue") }}</td>
                    <td><StatusBadge :value="job.status?.phase" /></td>
                    <td><time>{{ formatDate(job.status?.startTime || job.metadata?.creationTimestamp) }}</time></td>
                  </tr>
                  <tr v-if="job.metadata?.name && expandedPackageJobName === job.metadata.name" class="spec-jobs-row">
                    <td colspan="6">
                      <div class="package-job-details">
                        <PackageJobArtifacts v-if="job.status?.phase === 'Succeeded' || job.status?.phase === 'Failed'"
                          :job-path="jobArtifactPath(name, job)" :succeeded="job.status.phase === 'Succeeded'" />
                        <button class="text-button package-job-log-toggle" type="button" :aria-expanded="showPackageJobLog" @click="showPackageJobLog = !showPackageJobLog">
                          {{ t(showPackageJobLog ? 'jobLog.collapse' : 'jobLog.expand') }}
                        </button>
                        <JobLogInline v-if="showPackageJobLog" :job-path="jobArtifactPath(name, job)" />
                      </div>
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
          </div>
          <div v-if="packageHistoryJobs.length" class="table-footer">
            <div class="page-summary">
              <AppSelect :model-value="String(packageHistoryPageSize)" :options="packagePageSizes.map(size => ({ value: String(size), label: t('common.itemsPerPage', { count: size }) }))" :label="t('common.perPage')" compact @change="changePackageHistoryPageSize" />
              <nav class="pagination-row" :aria-label="t('project.packageJobHistory')">
                <button class="page-button arrow-button" type="button" :aria-label="t('common.previous')" :disabled="packageHistoryPage === 1" @click="loadPackageHistory(packageHistoryPage - 1)"><ArrowLeft /></button>
                <span class="page-button active" aria-current="page">{{ packageHistoryPage }} / {{ packageHistoryTotalPages }}</span>
                <button class="page-button arrow-button" type="button" :aria-label="t('common.next')" :disabled="!packageHistoryTokens[packageHistoryPage]" @click="loadPackageHistory(packageHistoryPage + 1)"><ArrowRight /></button>
              </nav>
            </div>
          </div>
        </section>
      </article>
      </div>
    </section>

    <section v-else-if="activeTab === 'builds'" id="project-panel-builds" class="project-tab-panel" role="tabpanel" aria-labelledby="project-tab-builds">
      <section class="build-history-metrics" :aria-label="t('project.buildHistory')">
        <article class="metric-card"><div class="metric-icon violet"><Operation /></div><div><span>{{ t("project.builds") }}</span><strong>{{ resourcesLoading || buildTotalCount === null ? t("common.emptyValue") : buildTotalCount }}</strong><small>{{ t("project.buildsHint") }}</small></div></article>
        <article class="metric-card"><div class="metric-icon green"><Tickets /></div><div><span>{{ t("project.jobs") }}</span><strong><button class="metric-value-button" type="button" :disabled="runningJobCount === null" :aria-label="t(showRunningJobs ? 'project.hideRunningJobs' : 'project.showRunningJobs')" :aria-expanded="showRunningJobs" aria-controls="project-running-jobs" @click="toggleRunningJobs">{{ runningJobCount === null ? t("common.emptyValue") : runningJobCount }}</button></strong><small>{{ t("project.jobsHint") }}</small></div></article>
        <div v-if="resourcesError" class="inline-error compact-error"><WarningFilled /><span>{{ resourcesError }}</span></div>
      </section>
      <article v-if="showRunningJobs" id="project-running-jobs" class="content-panel running-jobs-panel">
        <div class="section-heading"><h2>{{ t("project.activeJobs") }}</h2><button class="package-detail-close" type="button" :aria-label="t('project.hideRunningJobs')" @click="showRunningJobs = false"><Close /></button></div>
        <p v-if="abortJobMessageKey" role="status">{{ t(abortJobMessageKey) }}</p>
        <p v-if="pendingJobsLoading" class="config-empty">{{ t("project.loadingPendingJobs") }}</p>
        <p v-if="!nonTerminalJobs.length && !pendingJobsLoading" class="config-empty">{{ t("project.noRunningJobs") }}</p>
        <template v-if="nonTerminalJobs.length">
          <div class="project-table-wrap"><table class="project-table"><thead><tr><th>{{ t("jobControl.name") }}</th><th><ColumnMultiFilter v-model="selectedRunningBuilds" :label="t('project.builds')" :all-label="t('project.allRunningBuilds')" :options="runningBuildOptions" :width="300" /></th><th><ColumnMultiFilter v-model="selectedRunningSpecs" label="Spec" :all-label="t('project.allRunningSpecs')" :options="runningSpecOptions" :width="280" searchable :search-placeholder="t('project.searchRunningSpecs')" :no-results-label="t('project.noMatchingRunningSpecs')" /></th><th><ColumnMultiFilter v-model="selectedRunningPackages" :label="t('project.buildInfoPackageName')" :all-label="t('project.allRunningPackages')" :options="runningPackageOptions" :width="280" searchable :search-placeholder="t('project.searchRunningPackages')" :no-results-label="t('project.noMatchingRunningPackages')" /></th><th><ColumnMultiFilter v-model="selectedRunningPhases" :label="t('jobControl.phase')" :all-label="t('project.allRunningJobPhases')" :options="runningPhaseOptions" /></th><th>Runner</th>
            <th :aria-sort="runningJobsAscending ? 'ascending' : 'descending'">
              <button class="project-sort-button" type="button" @click="runningJobsAscending = !runningJobsAscending">
                {{ t("jobControl.startedAt") }}
                <span class="project-sort-arrows" aria-hidden="true">
                  <CaretTop :class="{ active: runningJobsAscending }" />
                  <CaretBottom :class="{ active: !runningJobsAscending }" />
                </span>
              </button>
            </th>
            <th v-if="canAbortJobs">{{ t('admin.actions') }}</th></tr></thead><tbody>
            <template v-for="job in visibleRunningJobs" :key="job.metadata?.uid || job.metadata?.name">
              <tr><td><button v-if="job.metadata?.name" class="job-name-link job-name-button" type="button" :aria-expanded="expandedRunningJobName === job.metadata.name" :aria-label="t('jobLog.open', { name: job.metadata.name })" @click="toggleRunningJobLog(job.metadata.name)">{{ job.metadata.name }}</button><span v-else>{{ t("common.emptyValue") }}</span></td><td>{{ runningBuildLabel(job) || t("common.emptyValue") }}</td><td>{{ displayEncodedName(job.metadata?.labels?.["ebs.io/spec-name"]) || t("common.emptyValue") }}</td><td>{{ displayEncodedName(job.metadata?.labels?.[PACKAGE_NAME_LABEL]) || t('common.emptyValue') }}</td><td><StatusBadge :value="job.status?.phase" /></td><td>{{ job.status?.runner || t("common.emptyValue") }}</td><td>{{ formatDate(job.status?.startTime || job.metadata?.creationTimestamp) }}</td><td v-if="canAbortJobs"><button v-if="job.metadata?.uid && abortableJob(job)" class="text-button danger-link" type="button" :disabled="abortingJob" @click="openJobAbortDialog(job)">{{ t('jobControl.abort') }}</button></td></tr>
              <tr v-if="expandedRunningJobName === job.metadata?.name && job.metadata?.name" class="spec-jobs-row"><td :colspan="canAbortJobs ? 8 : 7"><JobLogInline :job-path="jobArtifactPath(name, job)" /></td></tr>
            </template>
          </tbody></table></div>
          <p v-if="!filteredRunningJobs.length" class="config-empty">{{ t("project.noMatchingRunningJobs") }}</p>
          <div v-if="runningJobsTotalPages > 1" class="table-footer"><nav class="pagination-row" :aria-label="t('common.pagination')"><button class="page-button arrow-button" type="button" :aria-label="t('common.previous')" :disabled="runningJobsPage === 1" @click="runningJobsPage -= 1"><ArrowLeft /></button><span class="page-button active" aria-current="page">{{ runningJobsPage }} / {{ runningJobsTotalPages }}</span><button class="page-button arrow-button" type="button" :aria-label="t('common.next')" :disabled="runningJobsPage === runningJobsTotalPages" @click="runningJobsPage += 1"><ArrowRight /></button></nav></div>
        </template>
      </article>
      <div v-if="resourcesLoading" class="skeleton-list" :aria-label="t('project.loadingResources')"><span v-for="item in 6" :key="item"></span></div>
      <div v-else-if="buildLoadFailed" class="inline-error compact-error"><WarningFilled /><span>{{ t("errors.loadBuilds") }}</span></div>
      <EmptyState v-else-if="!builds.length && !hideSingleBuilds" :title="t('project.emptyBuilds')" :description="t('project.emptyBuildsHint')" />
      <div v-else class="build-history-layout">
        <article class="content-panel build-history-list-panel">
          <div class="section-heading build-history-heading"><h2>{{ t("project.buildHistory") }}</h2><label class="build-history-filter" :class="{ selected: hideSingleBuilds }"><input v-model="hideSingleBuilds" type="checkbox" @change="changeBuildFilter" /><span class="spec-status-filter-check" aria-hidden="true"><Check /></span>{{ t("project.hideSingleBuilds") }}</label></div>
          <div v-if="buildPageErrorKey" class="inline-error compact-error" role="alert"><WarningFilled /><span>{{ t(buildPageErrorKey) }}</span><button type="button" :disabled="buildPageLoading" @click="loadBuildPage(buildPageTokens[buildCurrentPage - 1] || '', buildCurrentPage)">{{ t('common.reload') }}</button></div>
          <div v-if="buildDeletionCheckFailed" class="inline-error compact-error" role="alert"><WarningFilled /><span>{{ t('project.buildDeletionCheckFailed') }}</span><button type="button" :disabled="buildPageLoading" @click="loadBuildPage(buildPageTokens[buildCurrentPage - 1] || '', buildCurrentPage)">{{ t('common.reload') }}</button></div>
          <p v-if="!builds.length" class="config-empty">{{ t("project.noMatchingBuilds") }}</p>
          <div v-else class="build-history-list">
            <div v-for="build in builds" :key="build.metadata?.name" class="build-history-item" :class="{ active: selectedBuildName === build.metadata?.name }">
              <div class="build-history-item-heading">
                <button class="build-history-select" type="button" :aria-pressed="selectedBuildName === build.metadata?.name" @click="selectedBuildName = build.metadata?.name || ''">
                  <span class="build-history-item-title"><strong class="build-history-item-type">{{ buildTypeLabel(build.spec?.buildType) }}</strong><strong class="build-history-arch">{{ build.spec?.arch || t("common.emptyValue") }}</strong><span class="build-history-item-name">{{ build.metadata?.name }}</span></span>
                  <small v-if="build.spec?.buildType !== 'full' && build.spec?.packages?.length" class="build-history-packages" :title="build.spec.packages.join(', ')">{{ t('project.packages') }}: {{ build.spec.packages.slice(0, 3).join(', ') }}{{ build.spec.packages.length > 3 ? ', …' : '' }}</small>
                  <small v-if="build.metadata?.annotations?.['ebs.io/git-ref']" class="build-history-git-ref" :title="build.metadata.annotations['ebs.io/git-ref']">Git ref: <code>{{ build.metadata.annotations['ebs.io/git-ref'] }}</code></small>
                </button>
                <button class="build-history-copy" type="button" :disabled="!build.metadata?.name" :class="{ copied: copiedBuildName === build.metadata?.name }" :aria-label="copiedBuildName === build.metadata?.name ? t('project.copied') : t('project.copyBuildName')" :title="copiedBuildName === build.metadata?.name ? t('project.copied') : t('project.copyBuildName')" @click="copyBuildName(build.metadata?.name)"><Check v-if="copiedBuildName === build.metadata?.name" /><DocumentCopy v-else /></button>
                <div class="build-history-statuses">
                  <StatusBadge :value="build.metadata?.uid && pendingBuildDeletions[build.metadata?.name || ''] === build.metadata.uid ? 'Deleting' : buildDisplayStatus(build)" />
                  <StatusBadge v-if="build.spec?.buildType !== 'single'" :value="buildPublishStatus(build)" />
                </div>
              </div>
              <div class="build-history-footer">
                <div class="build-history-times">
                  <time :datetime="build.status?.startTime">{{ t('project.startedAt') }}: {{ formatDate(build.status?.startTime) }}</time>
                  <time :datetime="build.status?.endTime">{{ t('project.finishedAt') }}: {{ formatDate(build.status?.endTime) }}</time>
                </div>
                <button v-if="canAbortBuild(build)" class="build-history-action" type="button" :disabled="abortingBuild" @click="openAbortDialog(build)">{{ t("project.abortBuild") }}</button>
                <button v-if="canDeleteBuild(build)" class="build-history-action" type="button" :disabled="deletingBuild" @click="openBuildDelete(build)">{{ t('project.deleteBuild') }}</button>
              </div>
            </div>
          </div>
          <div class="table-footer">
            <div class="page-summary">
              <AppSelect :model-value="String(buildPageSize)" :options="buildPageSizes.map(size => ({ value: String(size), label: t('common.itemsPerPage', { count: size }) }))" :label="t('common.perPage')" compact @change="changeBuildPageSize" />
              <nav class="pagination-row" :aria-label="t('common.pagination')">
                <button class="page-button arrow-button" type="button" :aria-label="t('common.previous')" :disabled="buildCurrentPage === 1 || buildPageLoading" @click="goToBuildPage(buildCurrentPage - 1)"><ArrowLeft /></button>
                <span class="page-button active" aria-current="page">{{ buildCurrentPage }} / {{ buildTotalPages }}</span>
                <button class="page-button arrow-button" type="button" :aria-label="t('common.next')" :disabled="!buildNextToken || buildPageLoading" @click="goToBuildPage(buildCurrentPage + 1)"><ArrowRight /></button>
              </nav>
            </div>
          </div>
        </article>

        <div class="build-history-detail-column">
          <BuildInfoPanel v-if="selectedBuild" :project="name" :build-name="selectedBuildName" :build="selectedBuild" :can-abort-jobs="canAbortJobs" />
          <article v-else class="content-panel build-detail-panel">
            <EmptyState :title="t('project.selectBuild')" :description="t('project.selectBuildHint')" />
          </article>
        </div>
      </div>
    </section>

    <section v-else-if="activeTab === 'graph'" id="project-panel-graph" class="project-tab-panel" role="tabpanel" aria-labelledby="project-tab-graph">
      <BuildGraphPanel :project="name"
        :initial-build-name="selectedBuild && selectedBuild.spec?.buildType !== 'single' ? selectedBuildName : ''" />
    </section>

    <section v-else id="project-panel-config" class="project-tab-panel config-layout" role="tabpanel" aria-labelledby="project-tab-config">
      <div class="config-split config-wide-panel">
        <div class="config-left-column">
          <article class="content-panel">
            <div class="section-heading"><div><h2>{{ t("project.basicConfig") }}</h2></div><div class="section-actions"><button v-if="canEditProject" class="secondary-button compact-button" type="button" @click="openBasicEditor"><Edit />{{ t("common.edit") }}</button></div></div>
            <div v-if="basicSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.basicConfigSaved") }}</div>
            <dl class="detail-list config-detail-list">
              <div><dt>{{ t("project.displayName") }}</dt><dd>{{ project.spec?.displayName || t("common.emptyValue") }}</dd></div>
              <div><dt>{{ t("project.descriptionField") }}</dt><dd>{{ project.spec?.description || t("common.emptyValue") }}</dd></div>
              <div><dt>{{ t("project.defaultRef") }}</dt><dd><code>{{ gitRefLabel(project.spec?.defaultRef) }}</code></dd></div>
            </dl>
          </article>

          <article class="content-panel">
            <div class="section-heading"><div><h2>{{ t("project.buildTargets") }}</h2></div><div class="section-actions"><button v-if="canEditProject" class="secondary-button compact-button" type="button" @click="openTargetEditor"><Edit />{{ t("common.edit") }}</button></div></div>
            <div v-if="targetSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.targetsSaved") }}</div>
            <ul v-if="project.spec?.buildArches?.length" class="project-build-arches">
              <li v-for="arch in project.spec.buildArches" :key="arch">{{ arch }}</li>
            </ul>
            <p v-else class="config-empty">{{ t("project.noBuildTargets") }}</p>
          </article>

          <article class="content-panel">
            <div class="section-heading"><div><h2>{{ t("project.bootstrapRepositories") }}</h2></div><div class="section-actions"><button v-if="canEditProject" class="secondary-button compact-button" type="button" @click="openBootstrapEditor"><Edit />{{ t("common.edit") }}</button></div></div>
            <div v-if="bootstrapSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.bootstrapSaved") }}</div>
            <div v-if="project.spec?.bootstrapRepos?.length" class="project-table-wrap"><table class="project-table config-table"><thead><tr><th>{{ t("project.repositoryName") }}</th><th>{{ t("project.repositoryAddress") }}</th></tr></thead><tbody><tr v-for="(repo, index) in project.spec.bootstrapRepos" :key="`${repo.name}-${index}`"><td><strong>{{ repo.name || t("common.emptyValue") }}</strong></td><td><code>{{ repo.url || t("common.emptyValue") }}</code></td></tr></tbody></table></div>
            <p v-else class="config-empty">{{ t("project.noBootstrapRepositories") }}</p>
          </article>

          <article class="content-panel">
            <div class="section-heading"><div><h2>{{ t("project.userManagement") }}</h2></div><div class="section-actions"><button v-if="canManageMembers" class="secondary-button compact-button" type="button" @click="openMemberEditor"><Edit />{{ t("common.edit") }}</button></div></div>
            <div v-if="memberSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.membersSaved") }}</div>
            <div class="project-user-list">
              <div v-for="member in projectMembers" :key="member.username" class="project-user-row"><strong>{{ member.username }}</strong><span class="user-role" :class="{ 'owner-role': member.role === 'owner' }">{{ t(`project.memberRoles.${member.role}`) }}</span></div>
            </div>
            <p v-if="!projectMembers.length" class="config-empty user-empty">{{ t("project.noMembers") }}</p>
          </article>
          <ProjectAnnotations v-if="projectIsFull" :key="project.metadata?.uid || name" :project="project" @saved="project = $event" />
          <ProjectLabels v-if="projectIsFull" :key="project.metadata?.uid || name" :project="project" @saved="project = $event" />
        </div>

        <article class="content-panel payload-panel">
          <div class="section-heading"><div><h2>{{ t("project.buildPayload") }}</h2></div><div class="section-actions"><button v-if="canEditProject && !payloadEditing" class="secondary-button compact-button" type="button" @click="startPayloadEditing"><Edit />{{ t("common.edit") }}</button><template v-else-if="payloadEditing"><button class="secondary-button compact-button" type="button" :disabled="savingPayload" @click="cancelPayloadEditing">{{ t("common.cancel") }}</button><button class="primary-button compact-button" type="button" :disabled="savingPayload" @click="savePayload">{{ savingPayload ? t("common.saving") : t("common.save") }}</button></template></div></div>
          <div v-if="payloadSaveSuccess" class="success-banner compact-banner" role="status"><CircleCheckFilled />{{ t("project.payloadSaved") }}</div>
          <template v-if="payloadEditing">
            <textarea v-model="payloadDraft" class="payload-content payload-editor" spellcheck="false" :aria-label="t('project.buildPayload')"></textarea>
            <div v-if="payloadErrorKey" class="form-error payload-error" role="alert"><WarningFilled />{{ t(payloadErrorKey) }}</div>
          </template>
          <template v-else><pre v-if="project.spec?.buildPayload" class="payload-content">{{ project.spec.buildPayload }}</pre><p v-else class="config-empty">{{ t("project.noBuildPayload") }}</p></template>
        </article>
      </div>

    </section>

    <ModalDialog v-if="buildDialogOpen" title-id="create-build-title" :title="t(buildDialogTitle)" :close-label="t('common.close')" @close="closeBuildDialog">
      <form class="project-form" @submit.prevent="createBuild">
        <fieldset v-if="fixedBuildPackage" class="target-fieldset">
          <legend>{{ t("project.repositoryName") }}</legend>
          <code class="build-package-name">{{ fixedBuildPackage }}</code>
        </fieldset>
        <fieldset v-else-if="requiresBuildPackages" class="target-fieldset build-package-fieldset">
          <legend>{{ t("project.selectBuildPackages") }}</legend>
          <p class="form-hint build-package-hint">{{ t("project.selectBuildPackagesHint") }}</p>
          <label class="search-box build-package-search"><Search /><input v-model="buildPackageSearch" type="search" :placeholder="t('project.searchBuildPackages')" :aria-label="t('project.searchBuildPackages')" /></label>
          <div class="build-package-options">
            <label v-for="packageName in visibleBuildPackages" :key="packageName" class="build-package-option"><input v-model="selectedBuildPackages" type="checkbox" :value="packageName" :disabled="creatingBuild" /><span>{{ packageName }}</span></label>
            <p v-if="!visibleBuildPackages.length" class="form-hint">{{ t("project.noMatchingBuildPackages") }}</p>
          </div>
          <p class="build-package-count">{{ t("project.selectedBuildPackages", { count: selectedBuildPackages.length }) }}</p>
        </fieldset>
        <label v-if="fixedBuildPackage" class="field">
          <span>{{ t("project.buildGitRef") }}</span>
          <input v-model="buildGitRef" :disabled="creatingBuild" autocomplete="off" spellcheck="false"
            @keydown.tab.exact="completeBuildGitRef"
            placeholder="refs/merge-requests/501/head" pattern="refs/.+" aria-describedby="build-git-ref-hint" />
          <span id="build-git-ref-hint" class="form-hint build-git-ref-hint">{{ t("project.buildGitRefHint") }}</span>
        </label>
        <p v-if="unsupportedBuildSelection" class="form-error">{{ t('buildTargetConfig.unsupported') }} <button type="button" @click="reloadBuildTargetConfig">{{ t('common.reload') }}</button></p>
        <fieldset class="target-fieldset">
          <legend>{{ t("project.buildTarget") }}</legend>
          <div class="build-target-options">
            <div v-for="target in buildTargetDrafts" :key="target.arch" class="build-target-option">
              <label class="build-target-selection"><input v-model="target.selected" type="checkbox" :disabled="creatingBuild" /><span>{{ target.arch }} <small v-if="!supportsBuildTarget(target)">{{ t('buildTargetConfig.unsupported') }}</small></span></label>
              <label v-if="buildType !== 'single'" class="build-target-selection"><span>{{ t("project.publishEnabled") }}</span><input v-model="target.publish" type="checkbox" :disabled="creatingBuild || !target.selected" /></label>
            </div>
          </div>
        </fieldset>
        <div v-if="buildDialogErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(buildDialogErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="creatingBuild" @click="closeBuildDialog">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="creatingBuild || unsupportedBuildSelection || (requiresBuildPackages && !selectedBuildPackages.length)">{{ creatingBuild ? t("project.creatingBuild") : t("project.startBuild") }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="buildDeleteTarget" title-id="delete-build-title" :title="t('project.deleteBuild')" :close-label="t('common.close')" @close="closeBuildDelete">
      <form class="project-form" @submit.prevent="confirmBuildDelete">
        <p class="form-hint">{{ t('project.deleteBuildConfirm', { name: buildDeleteTarget.metadata?.name }) }}</p>
        <p class="form-hint">{{ t('project.deleteBuildWarning') }}</p>
        <template v-if="buildDeleteTarget.status?.phase === 'Success' && buildDeleteTarget.status?.stage === 'publish'">
          <p v-if="!buildDeleteTarget.status.baseBuildRef" class="form-error">{{ t('project.deleteBuildBaselineUnknown') }}</p>
          <p v-else-if="buildDeleteTarget.status.baseBuildRef.name" class="form-hint">{{ t('project.deleteBuildRollback', { name: buildDeleteTarget.status.baseBuildRef.name }) }}</p>
          <p v-else class="form-error">{{ t('project.deleteBuildWithdraw') }}</p>
        </template>
        <div v-if="buildDeleteErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(buildDeleteErrorKey) }}</div>
        <p v-if="buildDeleteErrorDetail" class="form-error">{{ buildDeleteErrorDetail }}</p>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="deletingBuild" @click="closeBuildDelete">{{ t('common.cancel') }}</button><button class="primary-button danger-button" type="submit" :disabled="deletingBuild || !canConfirmBuildDelete">{{ t(deletingBuild ? 'project.buildDeleting' : 'project.deleteBuild') }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="abortTarget" title-id="abort-build-title" :title="t('project.abortBuild')" :close-label="t('common.close')" @close="closeAbortDialog">
      <form class="project-form" @submit.prevent="confirmAbort">
        <p class="form-hint">{{ t("project.abortBuildConfirm", { name: abortTarget.metadata?.name }) }}</p>
        <div class="abort-build-phase"><span>{{ t("project.currentBuildPhase") }}</span><StatusBadge :value="abortTarget.status?.phase" /></div>
        <p class="form-hint">{{ t("project.abortBuildWarning") }}</p>
        <div v-if="abortErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(abortErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="abortingBuild" @click="closeAbortDialog">{{ t("common.cancel") }}</button><button class="primary-button danger-button" type="submit" :disabled="abortingBuild">{{ abortingBuild ? t("project.abortingBuild") : t("project.abortBuild") }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="abortJobTarget" title-id="abort-job-title" :title="t('jobControl.abort')" :close-label="t('common.close')" @close="closeJobAbortDialog">
      <form class="project-form" @submit.prevent="confirmJobAbort">
        <p>{{ name }} / {{ abortJobTarget.metadata?.name }} · {{ abortJobTarget.status?.phase }}</p>
        <label class="field"><span>{{ t('jobControl.reason') }}</span><textarea v-model="abortJobReason" maxlength="1024" :disabled="abortingJob" /></label>
        <p class="form-hint">{{ t('jobControl.hint') }}</p><p v-if="abortJobErrorKey" class="inline-error" role="alert">{{ t(abortJobErrorKey) }}</p>
        <div class="modal-actions"><button type="button" class="secondary-button" :disabled="abortingJob" @click="closeJobAbortDialog">{{ t('common.cancel') }}</button><button class="primary-button danger-button" :disabled="abortingJob">{{ t('jobControl.abort') }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="basicEditorOpen" title-id="edit-basic-title" :title="t('project.editBasicConfig')" :close-label="t('common.close')" @close="closeBasicEditor">
      <form class="project-form" @submit.prevent="saveBasicConfig">
        <p class="form-hint">{{ t("project.editBasicConfigHint") }}</p>
        <label class="field"><span>{{ t("project.displayName") }}</span><input v-model.trim="basicDraft.displayName" :disabled="savingBasic" autocomplete="off" /></label>
        <label class="field"><span>{{ t("project.descriptionField") }}</span><textarea v-model.trim="basicDraft.description" :disabled="savingBasic" rows="3"></textarea></label>
        <div class="form-grid package-ref-fields">
          <div class="field required-field"><span>{{ t("project.refType") }}</span><AppSelect :model-value="basicDraft.defaultRef.type" :options="[{ value: 'Branch', label: t('project.refBranch') }, { value: 'Tag', label: t('project.refTag') }]" :label="t('project.refType')" :disabled="savingBasic" @update:model-value="basicDraft.defaultRef.type = $event as 'Branch' | 'Tag'" /></div>
          <label class="field required-field"><span>{{ t("project.defaultRef") }}</span><input v-model.trim="basicDraft.defaultRef.value" required :disabled="savingBasic" autocomplete="off" /></label>
        </div>
        <label class="field"><span>{{ t("project.packageURLTemplate") }}</span><input v-model.trim="basicDraft.packageURLTemplate" :disabled="savingBasic" autocomplete="off" placeholder="https://atomgit.com/src-openeuler/{name}.git" /></label>
        <p class="form-hint">{{ t("project.packageURLTemplateHint") }}</p>
        <div v-if="basicErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(basicErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="savingBasic" @click="closeBasicEditor">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="savingBasic">{{ savingBasic ? t("common.saving") : t("common.save") }}</button></div>
      </form>
    </ModalDialog>

    <PackageReposYamlEditor v-if="packageYamlOpen && canEditProject" :key="name" :project-name="name" @close="packageYamlOpen = false" @saved="onPackageYamlSaved" />
    <ModalDialog v-if="packageEditorOpen" title-id="add-package-title" :title="t(editingPackageName ? 'project.editPackage' : 'project.addPackage', { name: editingPackageName })" :close-label="t('common.close')" @close="closePackageEditor">
      <form class="project-form" @submit.prevent="savePackage">
        <p class="form-hint">{{ t(editingPackageName ? "project.editPackageHint" : "project.addPackageHint") }}</p>
        <label class="field required-field"><span>{{ t("project.repositoryName") }}</span><input v-model.trim="packageDraft.name" required :disabled="savingPackage || Boolean(editingPackageName)" autocomplete="off" placeholder="gcc" /></label>
        <label class="field" :class="{ 'required-field': !packageEditorProject?.spec?.packageURLTemplate }"><span>{{ t("project.repositoryAddress") }}</span><input v-model.trim="packageDraft.url" :required="!packageEditorProject?.spec?.packageURLTemplate" :disabled="savingPackage" autocomplete="off" placeholder="https://atomgit.com/src-openeuler/gcc.git" /></label>
        <div class="form-grid package-ref-fields">
          <div class="field"><span>{{ t("project.refType") }}</span><AppSelect :model-value="packageDraft.ref.type" :options="[{ value: 'Branch', label: t('project.refBranch') }, { value: 'Tag', label: t('project.refTag') }, { value: 'Commit', label: t('project.refCommit') }]" :label="t('project.refType')" :disabled="savingPackage" @update:model-value="packageDraft.ref.type = $event as PackageRefInput['type']" /></div>
          <label class="field"><span>{{ t(packageDraft.ref.type === 'Commit' ? 'project.refCommit' : 'project.refValue') }}</span><input v-model.trim="packageDraft.ref.value" :disabled="savingPackage" :required="packageDraft.ref.type === 'Commit'" :placeholder="packageDraft.ref.type === 'Commit' ? t('project.commitIDHint') : undefined" autocomplete="off" /></label>
        </div>
        <div v-if="packageErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(packageErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="savingPackage" @click="closePackageEditor">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="savingPackage">{{ savingPackage ? t("common.saving") : t("common.save") }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="packageDeleteName" title-id="delete-package-title" :title="t('project.deletePackage', { name: packageDeleteName })" :close-label="t('common.close')" @close="closePackageDelete">
      <p class="form-hint">{{ t("project.deletePackageConfirm", { name: packageDeleteName }) }}</p>
      <div v-if="packageDeleteErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(packageDeleteErrorKey) }}</div>
      <div class="modal-actions"><button class="secondary-button" type="button" :disabled="deletingPackage" @click="closePackageDelete">{{ t("common.cancel") }}</button><button class="primary-button danger-button" type="button" :disabled="deletingPackage" @click="confirmDeletePackage">{{ deletingPackage ? t("common.saving") : t("project.deletePackageAction") }}</button></div>
    </ModalDialog>

    <ModalDialog v-if="targetEditorOpen" title-id="edit-targets-title" :title="t('project.editBuildTargets')" :close-label="t('common.close')" @close="closeTargetEditor">
      <form class="project-form" @submit.prevent="saveTargets">
        <p class="form-hint">{{ t("project.editTargetsHint") }}</p>
        <div class="editable-target-list">
          <fieldset v-for="(target, index) in editingTargets" :key="index" class="target-fieldset editable-target">
            <legend>{{ t("project.targetNumber", { number: index + 1 }) }}</legend>
            <button class="remove-target-button" type="button" :aria-label="t('project.removeTarget', { number: index + 1 })" :disabled="editingTargets.length === 1 || savingTargets" @click="removeTarget(index)"><Delete /></button>
            <BuildTargetFields :os="project?.spec?.distro" v-model:arch="target.arch" allow-legacy fixed-os />
          </fieldset>
        </div>
        <button class="secondary-button add-target-button" type="button" :disabled="savingTargets" @click="addTarget"><Plus />{{ t("project.addTarget") }}</button>
        <div v-if="targetErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(targetErrorKey, targetErrorParams) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="savingTargets" @click="closeTargetEditor">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="savingTargets">{{ savingTargets ? t("common.saving") : t("common.save") }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="bootstrapEditorOpen" title-id="edit-bootstrap-title" :title="t('project.editBootstrapRepositories')" :close-label="t('common.close')" @close="closeBootstrapEditor">
      <form class="project-form" @submit.prevent="saveBootstrapRepositories">
        <p class="form-hint">{{ t("project.editBootstrapHint") }}</p>
        <button class="secondary-button" type="button" :aria-expanded="showProjectReleasePicker" :disabled="savingBootstrap" @click="showProjectReleasePicker = !showProjectReleasePicker">{{ t('project.addProjectRelease') }}</button>
        <ProjectReleaseRepoPicker v-if="showProjectReleasePicker" :current-project="name" :existing-urls="editingBootstrapRepositories.map(repo => repo.url || '')" :disabled="savingBootstrap" @add="addProjectReleaseRepository" />
        <div v-if="editingBootstrapRepositories.length" class="editable-target-list">
          <fieldset v-for="(repo, index) in editingBootstrapRepositories" :key="index" class="target-fieldset editable-target">
            <legend>{{ t("project.bootstrapNumber", { number: index + 1 }) }}</legend>
            <button class="remove-target-button" type="button" :aria-label="t('project.removeBootstrap', { number: index + 1 })" :disabled="savingBootstrap" @click="removeBootstrapRepository(index)"><Delete /></button>
            <div class="form-grid bootstrap-fields">
              <label class="field required-field repository-name-field"><span>{{ t("project.sourceName") }}</span><input v-model.trim="repo.name" required autocomplete="off" :placeholder="t('project.repositoryNamePlaceholder')" /></label>
              <label class="field required-field"><span>{{ t("project.sourceAddress") }}</span><input v-model.trim="repo.url" type="url" required autocomplete="off" :placeholder="t('project.repositoryAddressPlaceholder')" /></label>
            </div>
          </fieldset>
        </div>
        <p v-else class="config-empty editor-empty">{{ t("project.noBootstrapDraft") }}</p>
        <button class="secondary-button add-target-button" type="button" :disabled="savingBootstrap" @click="addBootstrapRepository"><Plus />{{ t("project.addBootstrap") }}</button>
        <div v-if="bootstrapErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(bootstrapErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="savingBootstrap" @click="closeBootstrapEditor">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="savingBootstrap">{{ savingBootstrap ? t("common.saving") : t("common.save") }}</button></div>
      </form>
    </ModalDialog>

    <ModalDialog v-if="memberEditorOpen" title-id="edit-members-title" :title="t('project.editMembers')" :close-label="t('common.close')" @close="closeMemberEditor">
      <form class="project-form" @submit.prevent="saveMembers">
        <p class="form-hint">{{ t("project.editMembersHint") }}</p>
        <div v-if="editingMembers.length" class="editable-member-list">
          <div v-for="(member, index) in editingMembers" :key="member.username" class="editable-member-row">
            <strong>{{ member.username }}</strong>
            <select v-model="member.role" :disabled="savingMembers || isLastOwner(member)" :aria-label="t('project.memberRole', { username: member.username })">
              <option v-for="role in memberRoles" :key="role" :value="role">{{ t(`project.memberRoles.${role}`) }}</option>
            </select>
            <button
              class="remove-member-button"
              type="button"
              :disabled="savingMembers || isLastOwner(member)"
              :aria-label="t('project.removeMember', { username: member.username })"
              :title="t('project.removeMember', { username: member.username })"
              @click="removeMember(index)"
            >
              <Delete aria-hidden="true" />
            </button>
          </div>
        </div>
        <p v-else class="config-empty editor-empty">{{ t("project.noMembers") }}</p>
        <div class="member-add-row">
          <label class="field">
            <span>{{ t("project.memberUsername") }}</span>
            <input v-model.trim="memberDraft.username" :disabled="savingMembers" autocomplete="off" :placeholder="t('project.memberUsernamePlaceholder')" @keydown.enter.prevent="addMember" />
          </label>
          <label class="field">
            <span>{{ t("project.newMemberRole") }}</span>
            <select v-model="memberDraft.role" :disabled="savingMembers">
              <option v-for="role in memberRoles" :key="role" :value="role">{{ t(`project.memberRoles.${role}`) }}</option>
            </select>
          </label>
          <button class="secondary-button" type="button" :disabled="savingMembers" @click="addMember"><Plus />{{ t("project.addMember") }}</button>
        </div>
        <div v-if="memberErrorKey" class="form-error" role="alert"><WarningFilled />{{ t(memberErrorKey) }}</div>
        <div class="modal-actions"><button class="secondary-button" type="button" :disabled="savingMembers" @click="closeMemberEditor">{{ t("common.cancel") }}</button><button class="primary-button" type="submit" :disabled="savingMembers">{{ savingMembers ? t("common.saving") : t("common.save") }}</button></div>
      </form>
    </ModalDialog>
  </template>
</template>

<script setup lang="ts">
import { ArrowLeft, ArrowRight, CaretBottom, CaretTop, Check, CircleCheckFilled, Close, Delete, DocumentCopy, Download, Edit, Operation, Plus, Search, Tickets, WarningFilled } from "@element-plus/icons-vue";
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { RouterLink, useRoute, useRouter } from "vue-router";
import { useI18n } from "vue-i18n";
import { stringify } from "yaml";

import { ApiError, errorTranslationKey, JOB_LIST_INCLUDE_FIELDS, list, request } from "@/api";
import EmptyState from "@/components/EmptyState.vue";
import AppSelect from "@/components/AppSelect.vue";
import ColumnMultiFilter from "@/components/ColumnMultiFilter.vue";
import ModalDialog from "@/components/ModalDialog.vue";
import PackageReposYamlEditor from "@/components/PackageReposYamlEditor.vue";
import ProjectReleaseRepoPicker from "@/components/ProjectReleaseRepoPicker.vue";
import ProjectLabels from "@/components/ProjectLabels.vue";
import { PROJECT_MEMBER_PREFIX, isProjectMemberRole, type ProjectMemberRole } from "@/utils/projectLabels";
import ProjectAnnotations from "@/components/ProjectAnnotations.vue";
import BuildTargetFields from "@/components/BuildTargetFields.vue";
import { useBuildTargetConfig } from "@/composables/useBuildTargetConfig";
import StatusBadge from "@/components/StatusBadge.vue";
import { useSessionStore } from "@/stores/session";
import BuildResultPanel from "@/components/BuildResultPanel.vue";
import BuildInfoPanel from "@/components/BuildInfoPanel.vue";
import BuildGraphPanel from "@/components/BuildGraphPanel.vue";
import { jobArtifactPath, projectRepoPath } from "@/components/artifactPaths";
import JobLogInline from "@/components/JobLogInline.vue";
import PackageJobArtifacts from "@/components/PackageJobArtifacts.vue";
import { PACKAGE_NAME_LABEL, packageNameLabelValue } from "@/utils/packageLabel";
import { decodeSpecName } from "@/utils/specName";
import { buildDisplayStatus, buildPublishStatus } from "@/utils/buildStatus";
import { isValidBootstrapRepoUrl } from "@/utils/bootstrapRepoUrl";
import { formatGitRef, isFullGitRef, toFullGitRef, toGitRefInput, toPackageRefFields, toPackageRefInput, type PackageRefInput } from "@/utils/gitRef";
import type { BootstrapRepo, Build, ConfiguredBuildTarget, Job, PackageRepo, Project } from "@/types";

type ProjectTab = "overview" | "builds" | "graph" | "config";
type BuildType = "full" | "incremental" | "single" | "specified";
type BuildTargetDraft = ConfiguredBuildTarget & { selected: boolean; publish: boolean };

const route = useRoute();
const router = useRouter();
const session = useSessionStore();
const { t, te } = useI18n();
const name = computed(() => String(route.params.name || ""));
const project = ref<Project | null>(null);
const repoDownloadPath = computed(() => project.value ? projectRepoPath(project.value) : "");
const projectIsFull = ref(false);
const projectSummaryFields = "metadata,spec.displayName,spec.description,spec.defaultRef,spec.packageURLTemplate,spec.distro,spec.buildArches,spec.bootstrapRepos,spec.buildPayload";
let projectLoadSequence = 0;
let packageLoadPromise: Promise<boolean> | null = null;
let packageLoadSequence = -1;
const builds = ref<Build[]>([]);
const hideSingleBuilds = ref(false);
const selectedBuildName = ref("");
const buildPageSizes = [10, 20, 50] as const;
const buildPageSize = ref<number>(20);
const buildCurrentPage = ref(1);
const buildPageTokens = ref<string[]>([""]);
const buildNextToken = ref("");
const buildTotalCount = ref<number | null>(null);
const buildTotalPages = computed(() => Math.max(1, Math.ceil((buildTotalCount.value ?? 0) / buildPageSize.value)));
const buildPageLoading = ref(false);
const buildPageErrorKey = ref("");
let buildLoadSequence = 0;
const deletableBuildUIDs = ref(new Set<string>());
const buildDeletionCheckFailed = ref(false);
const pendingBuildDeletions = ref<Record<string, string>>({});
const completedBuildDeletions = ref<string[]>([]);
const buildDeletionRefreshFailed = ref(false);
let buildDeletionTimer: number | undefined;
let buildDeletionPolling = false;
let buildHistoryDisposed = false;
const runningJobCount = ref<number | null>(null);
const nonTerminalJobs = ref<Job[]>([]);
const showRunningJobs = ref(false);
const expandedRunningJobName = ref("");
const pendingJobsLoading = ref(false);
const abortJobTarget = ref<Job | null>(null);
const abortingJob = ref(false);
const abortJobReason = ref("");
const abortJobErrorKey = ref("");
const abortJobMessageKey = ref("");
const selectedRunningBuilds = ref<string[]>([]);
const selectedRunningSpecs = ref<string[]>([]);
const selectedRunningPackages = ref<string[]>([]);
const selectedRunningPhases = ref<string[]>([]);
const runningBuildOptions = computed(() => [...new Set(nonTerminalJobs.value.map(runningBuildLabel))]
  .sort((left, right) => left.localeCompare(right))
  .map((value) => ({ value, label: value || t("common.emptyValue") })));
const displayEncodedName = (value?: string) => value ? decodeSpecName(value) || value : "";
const runningSpecOptions = computed(() => [...new Set(nonTerminalJobs.value.map((job) => job.metadata?.labels?.["ebs.io/spec-name"] || ""))]
  .sort((left, right) => left.localeCompare(right))
  .map((value) => ({ value, label: displayEncodedName(value) || t("common.emptyValue") })));
const runningPackageOptions = computed(() => [...new Set(nonTerminalJobs.value.map((job) => job.metadata?.labels?.[PACKAGE_NAME_LABEL] || ""))]
  .sort((left, right) => left.localeCompare(right))
  .map((value) => ({ value, label: displayEncodedName(value) || t("common.emptyValue") })));
const runningPhaseOptions = computed(() => [...new Set(nonTerminalJobs.value.map((job) => job.status?.phase || ""))]
  .sort((left, right) => left.localeCompare(right))
  .map((value) => {
    const key = `status.${value.toLowerCase()}`;
    return { value, label: value && te(key) ? t(key) : value || t("common.unknown") };
  }));
const runningJobsAscending = ref(false);
const filteredRunningJobs = computed(() => sortJobsByStartTime(nonTerminalJobs.value.filter((job) =>
  (!selectedRunningBuilds.value.length || selectedRunningBuilds.value.includes(runningBuildLabel(job))) &&
  (!selectedRunningSpecs.value.length || selectedRunningSpecs.value.includes(job.metadata?.labels?.["ebs.io/spec-name"] || "")) &&
  (!selectedRunningPackages.value.length || selectedRunningPackages.value.includes(job.metadata?.labels?.[PACKAGE_NAME_LABEL] || "")) &&
  (!selectedRunningPhases.value.length || selectedRunningPhases.value.includes(job.status?.phase || "")),
), runningJobsAscending.value));
const runningJobsPage = ref(1);
const runningJobsPageSize = 20;
const runningJobsTotalPages = computed(() => Math.max(1, Math.ceil(filteredRunningJobs.value.length / runningJobsPageSize)));
const visibleRunningJobs = computed(() => filteredRunningJobs.value.slice((runningJobsPage.value - 1) * runningJobsPageSize, runningJobsPage.value * runningJobsPageSize));
const loadingProject = ref(true);
const packageReposLoading = ref(false);
const packageReposErrorKey = ref("");
const resourcesLoading = ref(true);
const projectErrorKey = ref("");
const resourceFailureCount = ref(0);
let resourcesLoadSequence = 0;
const buildLoadFailed = ref(false);
const exportErrorKey = ref("");
const copyErrorKey = ref("");
const copiedId = ref(false);
let copyResetTimer: number | undefined;
const copiedBuildName = ref("");
let buildCopyResetTimer: number | undefined;
const buildDialogOpen = ref(false);
const buildType = ref<BuildType>("full");
const fixedBuildPackage = ref("");
const buildGitRef = ref("");
const selectedBuildPackages = ref<string[]>([]);
const buildPackageSearch = ref("");
const requiresBuildPackages = computed(() => buildType.value === "single" || buildType.value === "specified");
const buildDialogTitle = computed(() => ({ full: "project.createFullBuild", incremental: "project.createIncrementalBuild", single: "project.createSingleBuild", specified: "project.createSpecifiedBuild" })[buildType.value]);
const availableBuildPackages = computed(() => [...new Set((project.value?.spec?.packageRepos || []).map((repo) => repo.name).filter((value): value is string => Boolean(value?.trim())))].sort((left, right) => left.localeCompare(right)));
const visibleBuildPackages = computed(() => availableBuildPackages.value.filter((item) => item.toLowerCase().includes(buildPackageSearch.value.trim().toLowerCase())));
const buildTargetDrafts = ref<BuildTargetDraft[]>([]);
const creatingBuild = ref(false);
const { supports: supportsBuildTarget, error: buildTargetConfigError, loading: buildTargetConfigLoading, reload: reloadBuildTargetConfig } = useBuildTargetConfig();
const unsupportedBuildSelection = computed(() => buildTargetConfigLoading.value || Boolean(buildTargetConfigError.value) || buildTargetDrafts.value.some(target => target.selected && !supportsBuildTarget(target)));
const buildDialogErrorKey = ref("");
const buildActionErrorKey = ref("");
const createdBuildNames = ref<string[]>([]);
const abortTarget = ref<Build | null>(null);
const abortingBuild = ref(false);
const abortErrorKey = ref("");
const abortedBuildName = ref("");
const buildDeleteTarget = ref<Build | null>(null);
const deletingBuild = ref(false);
const buildDeleteErrorDetail = ref("");
const canConfirmBuildDelete = computed(() => {
  const build = buildDeleteTarget.value;
  return Boolean(build && canDeleteBuild(build) &&
    (build.status?.phase !== 'Success' || build.status?.stage !== 'publish' || build.status.baseBuildRef));
});
const buildDeleteErrorKey = ref("");
const targetEditorOpen = ref(false);
const editingTargets = ref<ConfiguredBuildTarget[]>([]);
const savingTargets = ref(false);
const targetErrorKey = ref("");
const targetErrorParams = ref<Record<string, string>>({});
const targetSaveSuccess = ref(false);
const bootstrapEditorOpen = ref(false);
const showProjectReleasePicker = ref(false);
const editingBootstrapRepositories = ref<BootstrapRepo[]>([]);
const savingBootstrap = ref(false);
const bootstrapErrorKey = ref("");
const bootstrapSaveSuccess = ref(false);
const payloadEditing = ref(false);
const payloadDraft = ref("");
const savingPayload = ref(false);
const payloadErrorKey = ref("");
const payloadSaveSuccess = ref(false);
const basicEditorOpen = ref(false);
const savingBasic = ref(false);
const basicErrorKey = ref("");
const basicSaveSuccess = ref(false);
const basicDraft = ref({ displayName: "", description: "", packageURLTemplate: "", defaultRef: { type: "Branch" as "Branch" | "Tag", value: "" } });
const memberEditorOpen = ref(false);
type ProjectMember = { username: string; role: ProjectMemberRole };
const memberRoles: ProjectMemberRole[] = ["builder", "owner"];
const editingMembers = ref<ProjectMember[]>([]);
const memberDraft = ref<ProjectMember>({ username: "", role: "builder" });
const savingMembers = ref(false);
const memberErrorKey = ref("");
const memberSaveSuccess = ref(false);
const packageSearch = ref("");
const selectedPackageName = ref("");
const packageDetailPanel = ref<HTMLElement | null>(null);
const packageHistoryJobs = ref<Job[]>([]);
const packageHistoryPageSize = ref(20);
const packageHistoryPage = ref(1);
const packageHistoryTokens = ref([""]);
const packageHistoryTotal = ref(0);
const packageHistoryTotalPages = computed(() => Math.max(1, Math.ceil(packageHistoryTotal.value / packageHistoryPageSize.value)));
const expandedPackageJobName = ref("");
const showPackageJobLog = ref(false);
const packageHistoryLoading = ref(false);
const packageHistoryErrorKey = ref("");
let packageHistoryRequestId = 0;
const packageEditorOpen = ref(false);
const packageYamlOpen = ref(false);
const editingPackageName = ref("");
const packageEditorProject = ref<Project | null>(null);
const savingPackage = ref(false);
const packageErrorKey = ref("");
const packageSaveSuccess = ref(false);
const packageDeleteName = ref("");
const packageDeleteErrorKey = ref("");
const deletingPackage = ref(false);
const deletedPackageName = ref("");
const packagePageSizes = [20, 50, 100] as const;
const packagePageSize = ref<number>(20);
const packageCurrentPage = ref(1);
const packageDraft = ref<{ name: string; url: string; ref: PackageRefInput }>({ name: "", url: "", ref: { type: "Branch", value: "" } });
const filteredPackageRepos = computed(() => {
  const repos = project.value?.spec?.packageRepos || [];
  const query = packageSearch.value.trim().toLowerCase();
  return query ? repos.filter((repo) => repo.name?.toLowerCase().includes(query)) : repos;
});
const packageTotalPages = computed(() => Math.max(1, Math.ceil(filteredPackageRepos.value.length / packagePageSize.value)));
const paginatedPackageRepos = computed(() => {
  const start = (packageCurrentPage.value - 1) * packagePageSize.value;
  return filteredPackageRepos.value.slice(start, start + packagePageSize.value);
});
const packagePaginationItems = computed(() => buildPaginationItems(packageTotalPages.value, packageCurrentPage.value));
const activeTab = ref<ProjectTab>(normalizeTab(route.query.tab));
const projectError = computed(() => (projectErrorKey.value ? t(projectErrorKey.value) : ""));
const resourcesError = computed(() =>
  resourceFailureCount.value ? t("project.partialFailure", { count: resourceFailureCount.value }) : "",
);
const tabs = computed<Array<{ id: ProjectTab; label: string }>>(() => [
  { id: "overview", label: t("project.overviewTab") },
  { id: "builds", label: t("project.buildHistoryTab") },
  { id: "graph", label: t("project.graphTab") },
  { id: "config", label: t("project.configTab") },
]);
const projectRole = computed(() => {
  const identity = session.session?.identity;
  if (!identity?.name || !identity.scopes.some(scope => ["ebs:user", "ebs:ops", "ebs:admin"].includes(scope))) return;
  const labels = project.value?.metadata?.labels || {};
  const role = labels[PROJECT_MEMBER_PREFIX + identity.name];
  return isProjectMemberRole(role) ? role : undefined;
});
const isProjectOwner = computed(() => projectRole.value === "owner");
const canManageMembers = computed(() => projectIsFull.value && isProjectOwner.value);
const canEditProject = canManageMembers;
const canStartBuild = computed(() => Boolean(projectRole.value));
const canAbortJobs = canStartBuild;
const abortableJob = (job: Job) => job.status?.phase === "Pending" || job.status?.phase === "Running";
function openJobAbortDialog(job: Job): void {
  if (!canAbortJobs.value || !job.metadata?.uid || !abortableJob(job)) return;
  abortJobTarget.value = job;
  abortJobReason.value = "";
  abortJobErrorKey.value = "";
  abortJobMessageKey.value = "";
}
function closeJobAbortDialog(): void {
  if (!abortingJob.value) abortJobTarget.value = null;
}
async function confirmJobAbort(): Promise<void> {
  const job = abortJobTarget.value;
  const uid = job?.metadata?.uid;
  const jobName = job?.metadata?.name;
  if (!canAbortJobs.value || !uid || !jobName || !abortableJob(job) || abortingJob.value) return;
  const projectName = name.value;
  const url = `/apis/ebs/v1/projects/${encodeURIComponent(projectName)}/jobs/${encodeURIComponent(jobName)}`;
  abortingJob.value = true;
  abortJobErrorKey.value = "";
  try {
    let result: Job;
    try {
      result = await request<Job>(`${url}/abort`, { method: "POST", body: JSON.stringify({ uid, reason: abortJobReason.value }), signal: AbortSignal.timeout(15000) });
    } catch (error) {
      if (error instanceof ApiError && error.status < 500 && error.status !== 408) throw error;
      result = await request<Job>(url, { signal: AbortSignal.timeout(15000) });
      if (result.metadata?.uid === uid && abortableJob(result)) { abortJobErrorKey.value = "jobControl.unknown"; return; }
    }
    if (result.metadata?.uid !== uid) { abortJobErrorKey.value = "errors.conflict"; return; }
    if (!["Aborted", "Succeeded", "Failed"].includes(result.status?.phase || "")) { abortJobErrorKey.value = "jobControl.unknown"; return; }
    if (name.value !== projectName) return;
    abortJobMessageKey.value = result.status?.phase === "Aborted" ? "jobControl.aborted" : "jobControl.finished";
    nonTerminalJobs.value = nonTerminalJobs.value.filter((item) => item.metadata?.uid !== uid);
    if (job.status?.phase === "Running" && runningJobCount.value !== null) runningJobCount.value = Math.max(0, runningJobCount.value - 1);
    runningJobsPage.value = Math.min(runningJobsPage.value, runningJobsTotalPages.value);
    abortJobTarget.value = null;
  } catch (error) {
    abortJobErrorKey.value = errorTranslationKey(error);
  } finally {
    abortingJob.value = false;
  }
}
const buildConfigurationMissing = computed(() =>
  !project.value?.spec?.buildArches?.length || (projectIsFull.value && !project.value?.spec?.packageRepos?.some((repo) => repo.name)),
);
const projectMembers = computed(() => {
  const members: ProjectMember[] = [];
  for (const [key, role] of Object.entries(project.value?.metadata?.labels || {})) {
    if (!key.startsWith(PROJECT_MEMBER_PREFIX) || !isProjectMemberRole(role)) continue;
    const username = key.slice(PROJECT_MEMBER_PREFIX.length);
    if (username) members.push({ username, role });
  }
  return members.sort((a, b) => a.role === b.role ? a.username.localeCompare(b.username) : a.role === "owner" ? -1 : 1);
});
const selectedBuild = computed(() => builds.value.find((build) => build.metadata?.name === selectedBuildName.value) || null);

function buildTypeLabel(type?: string): string {
  switch (type) {
    case "full": return t("project.fullBuild");
    case "incremental": return t("project.incrementalBuild");
    case "single": return t("project.singleBuild");
    case "specified": return t("project.specifiedBuild");
    default: return type || t("project.unspecifiedType");
  }
}

function canAbortBuild(build: Build): boolean {
  return canStartBuild.value && Boolean(build.metadata?.name) && ["Pending", "Prepared", "Processing"].includes(build.status?.phase || "");
}

function isTerminalBuild(build: Build): boolean {
  return ["Success", "Failed", "Aborted"].includes(build.status?.phase || "");
}

function buildDeletionCandidate(build: Build) {
  const meta = build.metadata;
  if (!meta?.name || !meta.uid || !meta.resourceVersion || meta.deletionTimestamp ||
    pendingBuildDeletions.value[meta.name] === meta.uid || !isTerminalBuild(build)) return;
  return { name: meta.name, uid: meta.uid };
}

function canDeleteBuild(build: Build): boolean {
  const candidate = buildDeletionCandidate(build);
  if (!isProjectOwner.value || !candidate) return false;
  return build.spec?.buildType === "single" || (!buildPageLoading.value && deletableBuildUIDs.value.has(candidate.uid));
}

async function checkBuildDeletions(projectName: string, arch: string, candidates: Map<string, string>, signal: AbortSignal): Promise<void> {
  // The history page can be filtered or pinned to an older snapshot. Check all live builds independently.
  const query = new URLSearchParams({
    limit: "100",
    labelSelector: `ebs.io/target-arch=${arch}`,
    fieldSelector: "metadata.deletionTimestamp=null",
    includeFields: "metadata.name,metadata.uid,status.phase,status.stage,status.baseBuildRef.name",
  });
  const found = new Set<string>();
  let publishedSeen = false;
  const cursors = new Set<string>();
  while (!signal.aborted) {
    const result = await list<Build>(`/apis/ebs/v1/projects/${encodeURIComponent(projectName)}/builds?${query}`, signal);
    if (signal.aborted) return;
    for (const build of result.items) {
      if (!isTerminalBuild(build)) return;
      const { name, uid } = build.metadata || {};
      if (!name || !uid) throw new Error("Missing build identity");
      const base = build.status?.baseBuildRef?.name;
      if (base && base !== name) candidates.delete(base);
      // Build lists are newest first. Only the first published build can be rolled back.
      if (build.status?.phase === "Success" && build.status.stage === "publish") {
        if (publishedSeen) candidates.delete(name);
        publishedSeen = true;
      }
      if (candidates.get(name) === uid) found.add(uid);
    }
    if (!candidates.size) return;
    if (!result.next) break;
    if (cursors.has(result.next)) throw new Error("Repeated build continuation token");
    cursors.add(result.next);
    query.set("continue", result.next);
  }
  for (const uid of candidates.values()) {
    if (found.has(uid)) deletableBuildUIDs.value.add(uid);
  }
}

watch([activeTab, isProjectOwner, buildPageLoading, name], (_, __, onCleanup) => {
  deletableBuildUIDs.value.clear();
  buildDeletionCheckFailed.value = false;
  if (activeTab.value !== "builds" || !isProjectOwner.value || buildPageLoading.value || buildPageErrorKey.value) return;

  const targets = new Map<string, Map<string, string>>();
  for (const build of builds.value) {
    const arch = build.spec?.arch;
    const candidate = buildDeletionCandidate(build);
    if (!arch || build.spec?.buildType === "single" || !candidate) continue;
    const candidates = targets.get(arch) ?? new Map<string, string>();
    candidates.set(candidate.name, candidate.uid);
    targets.set(arch, candidates);
  }
  const controller = new AbortController();
  onCleanup(() => controller.abort());
  for (const [arch, candidates] of targets) {
    void checkBuildDeletions(name.value, arch, candidates, controller.signal).catch(() => {
      if (!controller.signal.aborted) buildDeletionCheckFailed.value = true;
    });
  }
});

function openBuildDelete(build: Build): void {
  if (!canDeleteBuild(build)) return;
  buildDeleteTarget.value = build;
  buildDeleteErrorKey.value = '';
  buildDeleteErrorDetail.value = '';
  buildActionErrorKey.value = '';
}

function closeBuildDelete(): void {
  if (!deletingBuild.value) buildDeleteTarget.value = null;
}

async function confirmBuildDelete(): Promise<void> {
  const build = buildDeleteTarget.value;
  const metadata = build?.metadata;
  if (!build || !metadata?.name || !metadata.uid || !canConfirmBuildDelete.value || deletingBuild.value) return;
  const projectName = name.value;
  deletingBuild.value = true;
  buildDeleteErrorKey.value = '';
  buildDeleteErrorDetail.value = '';
  try {
    await request<unknown>(`/apis/ebs/v1/projects/${encodeURIComponent(projectName)}/builds/${encodeURIComponent(metadata.name)}`, {
      method: 'DELETE',
      body: JSON.stringify({ preconditions: { uid: metadata.uid, resourceVersion: metadata.resourceVersion } }),
    });
    if (buildHistoryDisposed || name.value !== projectName) return;
    buildDeleteTarget.value = null;
    pendingBuildDeletions.value[metadata.name] = metadata.uid;
    await refreshBuildDeletions();
  } catch (error) {
    if (buildHistoryDisposed || name.value !== projectName) return;
    if (error instanceof ApiError && error.status === 409) {
      const reasons: Record<string, string> = {
        BuildNotLatestPublished: 'project.deleteBuildNotLatest',
        BuildDependency: 'project.deleteBuildDependency',
        BuildTargetBusy: 'project.deleteBuildTargetBusy',
      };
      buildDeleteErrorKey.value = error.causes.map(cause => reasons[cause]).find(Boolean) || 'project.deleteBuildConflict';
      buildDeleteErrorDetail.value = error.serverMessage || '';
      // Keep the original UID/resourceVersion: refreshing the list must not silently authorize a retry.
      await loadBuildPage(buildPageTokens.value[buildCurrentPage.value - 1] || '', buildCurrentPage.value);
    } else if (error instanceof ApiError && error.status === 404) {
      buildDeleteTarget.value = null;
      buildActionErrorKey.value = 'project.deleteBuildStale';
      await loadBuildPage('', 1);
    } else {
      buildDeleteErrorKey.value = errorTranslationKey(error, 'project.deleteBuildFailed');
    }
  } finally {
    deletingBuild.value = false;
    scheduleBuildDeletionRefresh();
  }
}

function scheduleBuildDeletionRefresh(): void {
  window.clearTimeout(buildDeletionTimer);
  if (!buildHistoryDisposed && !buildDeletionPolling && Object.keys(pendingBuildDeletions.value).length) {
    buildDeletionTimer = window.setTimeout(() => { void refreshBuildDeletions(); }, 5000);
  }
}

async function refreshBuildDeletions(): Promise<void> {
  if (buildDeletionPolling || buildHistoryDisposed) return;
  window.clearTimeout(buildDeletionTimer);
  buildDeletionPolling = true;
  const projectName = name.value;
  let completed = false;
  let failed = false;
  try {
    await Promise.all(Object.entries(pendingBuildDeletions.value).map(async ([buildName, uid]) => {
      try {
        const current = await request<Build>(`/apis/ebs/v1/projects/${encodeURIComponent(projectName)}/builds/${encodeURIComponent(buildName)}`, {
          signal: AbortSignal.timeout(15000),
        });
        if (buildHistoryDisposed || name.value !== projectName) return;
        if (current.metadata?.uid === uid) {
          builds.value = builds.value.map(item => item.metadata?.uid === uid ? current : item);
          return;
        }
        // A replacement object cannot represent the old deletion still being in progress.
        if (!current.metadata?.uid) throw new Error('Build identity missing');
      } catch (error) {
        if (buildHistoryDisposed || name.value !== projectName) return;
        if (!(error instanceof ApiError && error.status === 404)) { failed = true; return; }
      }
      delete pendingBuildDeletions.value[buildName];
      completedBuildDeletions.value = [...new Set([...completedBuildDeletions.value, buildName])];
      completed = true;
    }));
    if (buildHistoryDisposed || name.value !== projectName) return;
    buildDeletionRefreshFailed.value = failed;
    if (completed) {
      // Continuation tokens may refer to a historical snapshot; completion starts a fresh listing.
      resetBuildPagination();
      await loadBuildPage('', 1);
    }
  } finally {
    buildDeletionPolling = false;
    scheduleBuildDeletionRefresh();
  }
}

function openAbortDialog(build: Build): void {
  if (!canAbortBuild(build)) return;
  abortTarget.value = build;
  abortErrorKey.value = "";
  buildActionErrorKey.value = "";
  createdBuildNames.value = [];
  abortedBuildName.value = "";
}

function closeAbortDialog(): void {
  if (!abortingBuild.value) abortTarget.value = null;
}

async function confirmAbort(): Promise<void> {
  const build = abortTarget.value;
  const buildName = build?.metadata?.name;
  if (!build || !buildName || !canAbortBuild(build) || abortingBuild.value) return;
  abortingBuild.value = true;
  abortErrorKey.value = "";
  try {
    await request<Build>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}/builds/${encodeURIComponent(buildName)}/abort`, { method: "POST" });
    abortTarget.value = null;
    abortedBuildName.value = buildName;
    await loadResources();
  } catch (error) {
    if (error instanceof ApiError && (error.status === 404 || error.status === 409)) {
      abortTarget.value = null;
      buildActionErrorKey.value = "project.abortBuildStale";
      await loadResources();
    } else {
      abortErrorKey.value = errorTranslationKey(error, "project.abortBuildFailed");
    }
  } finally {
    abortingBuild.value = false;
  }
}

onMounted(async () => {
  await loadProject();
  if (project.value) await loadResources();
});

onBeforeUnmount(() => {
  buildHistoryDisposed = true;
  buildLoadSequence += 1;
  window.clearTimeout(buildDeletionTimer);
  window.clearTimeout(copyResetTimer);
  window.clearTimeout(buildCopyResetTimer);
});

watch(name, async () => {
  window.clearTimeout(buildDeletionTimer);
  closePackageDetails();
  resetBuildPagination();
  pendingBuildDeletions.value = {};
  completedBuildDeletions.value = [];
  buildDeletionRefreshFailed.value = false;
  buildDeleteTarget.value = null;
  builds.value = [];
  await loadProject();
  if (project.value) await loadResources();
});

watch(selectedPackageName, () => {
  const panel = packageDetailPanel.value;
  if (!panel) return;
  const top = panel.getBoundingClientRect().top;
  if (top < 64 || top > window.innerHeight - 160) panel.scrollIntoView({ block: "start" });
}, { flush: "post" });

watch(packageSearch, () => {
  packageCurrentPage.value = 1;
});

watch([selectedRunningBuilds, selectedRunningSpecs, selectedRunningPackages, selectedRunningPhases, runningJobsAscending], () => {
  runningJobsPage.value = 1;
});

watch(packageTotalPages, (total) => {
  if (packageCurrentPage.value > total) packageCurrentPage.value = total;
});

async function loadProject(forceFull = false): Promise<boolean> {
  if (forceFull && project.value) return projectIsFull.value || loadPackageRepos();
  const sequence = ++projectLoadSequence;
  loadingProject.value = true;
  projectErrorKey.value = "";
  try {
    const path = `/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`;
    const loaded = await request<Project>(`${path}?includeFields=${encodeURIComponent(projectSummaryFields)}`);
    if (sequence !== projectLoadSequence) return false;
    project.value = loaded;
    projectIsFull.value = false;
    if (forceFull) return await loadPackageRepos();
    if (activeTab.value === "overview" || activeTab.value === "config") void loadPackageRepos();
    return true;
  } catch (reason) {
    if (sequence === projectLoadSequence) projectErrorKey.value = errorTranslationKey(reason, "errors.loadProject");
    return false;
  } finally {
    if (sequence === projectLoadSequence) loadingProject.value = false;
  }
}

function loadPackageRepos(): Promise<boolean> {
  const sequence = projectLoadSequence;
  if (packageLoadPromise && packageLoadSequence === sequence) return packageLoadPromise;
  packageLoadSequence = sequence;
  packageReposLoading.value = true;
  packageReposErrorKey.value = "";
  const path = `/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`;
  const pending = (async (): Promise<boolean> => {
    try {
      const loaded = await request<Project>(`${path}?includeFields=metadata,spec.packageRepos,spec.packageURLTemplate`);
      if (sequence !== projectLoadSequence || !project.value) return false;
      if (loaded.metadata?.resourceVersion !== project.value.metadata?.resourceVersion) {
        const refreshed = await request<Project>(path);
        if (sequence !== projectLoadSequence) return false;
        project.value = refreshed;
      } else {
        project.value = {
          ...project.value,
          metadata: loaded.metadata,
          spec: {
            ...project.value.spec,
            ...loaded.spec,
            packageRepos: loaded.spec?.packageRepos || [],
          },
        };
      }
      if (sequence !== projectLoadSequence) return false;
      projectIsFull.value = true;
      return true;
    } catch (reason) {
      if (sequence === projectLoadSequence) packageReposErrorKey.value = errorTranslationKey(reason, "errors.loadProject");
      return false;
    } finally {
      if (sequence === projectLoadSequence) packageReposLoading.value = false;
    }
  })();
  packageLoadPromise = pending;
  void pending.finally(() => { if (packageLoadPromise === pending) packageLoadPromise = null; });
  return pending;
}

async function loadResources(): Promise<void> {
  const sequence = ++resourcesLoadSequence;
  resourcesLoading.value = true;
  runningJobCount.value = null;
  nonTerminalJobs.value = [];
  pendingJobsLoading.value = true;
  resourceFailureCount.value = 0;
  resetBuildPagination();
  const base = `/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`;
  let runningJobs: Job[] = [];
  let pendingJobs: Job[] = [];
  const updateJobs = () => {
    nonTerminalJobs.value = [...runningJobs, ...pendingJobs];
    runningJobsPage.value = Math.min(runningJobsPage.value, runningJobsTotalPages.value);
  };
  void listJobsByPhase(base, "Running").then((jobs) => {
    if (sequence !== resourcesLoadSequence) return;
    runningJobs = jobs;
    runningJobCount.value = jobs.length;
    updateJobs();
  }).catch(() => {
    if (sequence !== resourcesLoadSequence) return;
    resourceFailureCount.value += 1;
    showRunningJobs.value = false;
  });
  void listJobsByPhase(base, "Pending").then((jobs) => {
    if (sequence !== resourcesLoadSequence) return;
    pendingJobs = jobs;
    updateJobs();
  }).catch(() => {
    if (sequence === resourcesLoadSequence) resourceFailureCount.value += 1;
  }).finally(() => {
    if (sequence === resourcesLoadSequence) pendingJobsLoading.value = false;
  });
  try {
    if (!await loadBuildPage("", 1) && sequence === resourcesLoadSequence) resourceFailureCount.value += 1;
  } catch {
    if (sequence === resourcesLoadSequence) resourceFailureCount.value += 1;
  } finally {
    if (sequence === resourcesLoadSequence) resourcesLoading.value = false;
  }
}

function resetBuildPagination(): void {
  buildLoadSequence += 1;
  buildCurrentPage.value = 1;
  buildPageTokens.value = [""];
  buildNextToken.value = "";
  buildTotalCount.value = null;
  buildPageErrorKey.value = "";
}

async function loadBuildPage(token: string, page: number): Promise<boolean> {
  const projectName = name.value;
  const sequence = ++buildLoadSequence;
  buildPageLoading.value = true;
  buildPageErrorKey.value = "";
  const query = new URLSearchParams({ limit: String(buildPageSize.value) });
  if (hideSingleBuilds.value) query.set("labelSelector", "ebs.io/build-type!=single");
  if (token) query.set("continue", token);
  try {
    const result = await list<Build>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}/builds?${query}`);
    if (sequence !== buildLoadSequence || buildHistoryDisposed || name.value !== projectName) return false;
    builds.value = result.items;
    for (const item of result.items) {
      if (item.metadata?.deletionTimestamp && item.metadata.name && item.metadata.uid) {
        pendingBuildDeletions.value[item.metadata.name] = item.metadata.uid;
      }
    }
    scheduleBuildDeletionRefresh();
    buildCurrentPage.value = page;
    buildPageTokens.value[page - 1] = token;
    buildNextToken.value = result.next;
    if (result.next) buildPageTokens.value[page] = result.next;
    else buildPageTokens.value = buildPageTokens.value.slice(0, page);
    buildTotalCount.value = (page - 1) * buildPageSize.value + result.items.length + (result.remaining ?? 0);
    if (!builds.value.some((build) => build.metadata?.name === selectedBuildName.value)) {
      selectedBuildName.value = builds.value[0]?.metadata?.name || "";
    }
    buildLoadFailed.value = false;
    return true;
  } catch (error) {
    if (sequence !== buildLoadSequence || buildHistoryDisposed || name.value !== projectName) return false;
    if (token && error instanceof ApiError && error.status === 400) {
      resetBuildPagination();
      return loadBuildPage("", 1);
    }
    buildPageErrorKey.value = errorTranslationKey(error, "errors.loadBuilds");
    buildLoadFailed.value = !builds.value.length;
    return false;
  } finally {
    if (sequence === buildLoadSequence) buildPageLoading.value = false;
  }
}

function changeBuildPageSize(value: string): void {
  buildPageSize.value = Number(value);
  resetBuildPagination();
  void loadBuildPage("", 1);
}

function changeBuildFilter(): void {
  resetBuildPagination();
  void loadBuildPage("", 1);
}

function goToBuildPage(page: number): void {
  if (buildPageLoading.value || page < 1 || page === buildCurrentPage.value) return;
  const token = buildPageTokens.value[page - 1];
  if (token === undefined || (page > buildCurrentPage.value && !buildNextToken.value)) return;
  void loadBuildPage(token, page);
}

async function listJobsByPhase(base: string, phase: "Pending" | "Running"): Promise<Job[]> {
  const jobs: Job[] = [];
  let cursor = "";
  do {
    const query = new URLSearchParams({ limit: "100", fieldSelector: `status.phase=${phase}`, includeFields: JOB_LIST_INCLUDE_FIELDS });
    if (cursor) query.set("continue", cursor);
    const page = await list<Job>(`${base}/jobs?${query}`);
    jobs.push(...page.items);
    cursor = page.next;
  } while (cursor);
  return jobs;
}

function runningBuildLabel(job: Job): string {
  const labels = job.metadata?.labels;
  const arch = labels?.["ebs.io/target-arch"];
  const build = labels?.["ebs.io/build-name"] || "";
  return arch && build ? `${arch}/${build}` : build;
}

function sortJobsByStartTime(jobs: Job[], ascending: boolean): Job[] {
  const startedAt = (job: Job) => Date.parse(job.status?.startTime || job.metadata?.creationTimestamp || "") || 0;
  const direction = ascending ? 1 : -1;
  return jobs.sort((left, right) => direction * (startedAt(left) - startedAt(right)));
}

function toggleRunningJobs(): void {
  showRunningJobs.value = !showRunningJobs.value;
  if (showRunningJobs.value) runningJobsPage.value = 1;
}

function toggleRunningJobLog(jobName: string): void {
  expandedRunningJobName.value = expandedRunningJobName.value === jobName ? "" : jobName;
}

function selectTab(tab: ProjectTab): void {
  activeTab.value = tab;
  if ((tab === "overview" || tab === "config") && !projectIsFull.value) void loadPackageRepos();
  const query = { ...route.query };
  if (tab === "overview") delete query.tab;
  else query.tab = tab;
  void router.replace({ query });
}

function completeBuildGitRef(event: KeyboardEvent): void {
  if (buildGitRef.value || creatingBuild.value) return;
  const input = event.currentTarget as HTMLInputElement;
  event.preventDefault();
  buildGitRef.value = input.placeholder;
}

async function openBuildDialog(type: BuildType, packageName = ""): Promise<void> {
  if (!project.value || !canStartBuild.value || creatingBuild.value) return;
  if (!projectIsFull.value && !(await loadProject(true))) return;
  if (buildConfigurationMissing.value || !canStartBuild.value) return;
  if (packageName && !availableBuildPackages.value.includes(packageName)) {
    buildActionErrorKey.value = "errors.notFound";
    return;
  }
  void reloadBuildTargetConfig();
  buildType.value = type;
  fixedBuildPackage.value = type === "single" ? packageName : "";
  buildGitRef.value = "";
  selectedBuildPackages.value = fixedBuildPackage.value ? [fixedBuildPackage.value] : [];
  buildPackageSearch.value = "";
  buildTargetDrafts.value = (project.value.spec?.buildArches || []).map((arch) => ({
    os: project.value!.spec?.distro,
    arch,
    selected: true,
    publish: true,
  }));
  buildDialogErrorKey.value = "";
  buildActionErrorKey.value = "";
  createdBuildNames.value = [];
  abortedBuildName.value = "";
  buildDialogOpen.value = true;
}

function closeBuildDialog(): void {
  if (creatingBuild.value) return;
  buildDialogOpen.value = false;
  buildDialogErrorKey.value = "";
}

async function createBuild(): Promise<void> {
  if (unsupportedBuildSelection.value) return;
  if (!project.value || !canStartBuild.value || creatingBuild.value) return;
  const targets = buildTargetDrafts.value
    .filter((target) => target.selected && target.os && target.arch)
    .map(({ selected: _, ...target }) => target);
  const hasPackages = (project.value.spec?.packageRepos || []).some((repo) => Boolean(repo.name?.trim()));
  if (!targets.length) {
    buildDialogErrorKey.value = "project.selectBuildTarget";
    return;
  }
  if (!hasPackages) {
    buildDialogErrorKey.value = "project.buildConfigurationRequired";
    return;
  }
  if (requiresBuildPackages.value && !selectedBuildPackages.value.length) {
    buildDialogErrorKey.value = "project.selectBuildPackagesError";
    return;
  }
  const selectedType = buildType.value;
  const packages = fixedBuildPackage.value ? [fixedBuildPackage.value]
    : requiresBuildPackages.value ? [...selectedBuildPackages.value] : undefined;
  const gitRef = selectedType === "single" && fixedBuildPackage.value ? buildGitRef.value : "";
  creatingBuild.value = true;
  buildDialogErrorKey.value = "";
  const annotations = gitRef ? { "ebs.io/git-ref": gitRef } : undefined;
  const buildNames = targets.map(() => createBuildName());
  const results = await Promise.allSettled(targets.map((target, index) =>
    request<Build>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}/builds`, {
      method: "POST",
      body: JSON.stringify({
        apiVersion: "ebs/v1", kind: "Build",
        metadata: { name: buildNames[index], ...(annotations ? { annotations } : {}) },
        spec: {
          buildType: selectedType, arch: target.arch,
          ...(selectedType !== "single" ? { publish: target.publish } : {}),
          ...(packages ? { packages } : {}),
        },
      }),
    }),
  ));
  const successfulNames = results.flatMap((result, index) => result.status === "fulfilled" ? [result.value.metadata?.name || buildNames[index]] : []);
  const failures = results.flatMap((result) => result.status === "rejected" ? [result.reason] : []);
  try {
    if (!successfulNames.length) {
      const reason = failures.find((failure) => !(failure instanceof ApiError && failure.status === 409)) ?? failures[0];
      buildDialogErrorKey.value = reason instanceof ApiError && reason.status === 409 ? "project.activeBuildConflict" : errorTranslationKey(reason, "errors.createBuild");
      return;
    }
    buildDialogOpen.value = false;
    createdBuildNames.value = successfulNames;
    selectedBuildName.value = successfulNames[0];
    if (successfulNames.length < targets.length) {
      const conflictsOnly = failures.every((failure) => failure instanceof ApiError && failure.status === 409);
      const missingBaselineOnly = failures.every((failure) => failure instanceof ApiError && failure.translationKey === "project.fullBuildRequired");
      buildActionErrorKey.value = conflictsOnly ? "project.partialActiveBuildConflict" : missingBaselineOnly ? "project.partialFullBuildRequired" : "project.partialBuildFailure";
    }
    await loadResources();
    selectTab("builds");
  } finally {
    creatingBuild.value = false;
  }
}

function createBuildName(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function openTargetEditor(): void {
  if (!project.value || !canEditProject.value) return;
  void reloadBuildTargetConfig();
  targetSaveSuccess.value = false;
  targetErrorKey.value = "";
  editingTargets.value = (project.value.spec?.buildArches || []).map((arch) => ({
    os: project.value!.spec?.distro || "",
    arch,
  }));
  if (!editingTargets.value.length) addTarget();
  targetEditorOpen.value = true;
}

function onPackageYamlSaved(updated: Project): void {
  project.value = updated;
  projectIsFull.value = true;
  packageYamlOpen.value = false;
  packageSaveSuccess.value = true;
  deletedPackageName.value = "";
  packageSearch.value = "";
  packageCurrentPage.value = 1;
  closePackageDetails();
}

function openPackageEditor(): void {
  if (!project.value || !canEditProject.value) return;
  editingPackageName.value = "";
  packageEditorProject.value = JSON.parse(JSON.stringify(project.value)) as Project;
  packageDraft.value = { name: "", url: "", ref: toGitRefInput(project.value.spec?.defaultRef || "refs/heads/master") };
  packageErrorKey.value = "";
  packageSaveSuccess.value = false;
  deletedPackageName.value = "";
  packageEditorOpen.value = true;
}

function packageDisplayURL(repo: PackageRepo): string {
  if (repo.url) return repo.url;
  const template = project.value?.spec?.packageURLTemplate;
  const repoName = repo.name;
  return template && repoName ? template.replace("{name}", () => encodeURIComponent(repoName)) : "";
}

function packageDisplayRef(repo: PackageRepo): string {
  return repo.commitID || repo.ref || project.value?.spec?.defaultRef || "";
}

function openPackageEdit(repo: PackageRepo): void {
  if (!project.value || !canEditProject.value || !repo.name || savingPackage.value) return;
  packageEditorProject.value = JSON.parse(JSON.stringify(project.value)) as Project;
  editingPackageName.value = repo.name;
  packageDraft.value = { name: repo.name, url: repo.url || "", ref: toPackageRefInput(repo) };
  packageErrorKey.value = "";
  packageSaveSuccess.value = false;
  deletedPackageName.value = "";
  packageEditorOpen.value = true;
}

function closePackageEditor(): void {
  if (savingPackage.value) return;
  packageEditorOpen.value = false;
  packageErrorKey.value = "";
}

async function savePackage(): Promise<void> {
  if (!project.value || !canEditProject.value || savingPackage.value) return;
  const draft = packageDraft.value;
  const repo: PackageRepo = {
    name: editingPackageName.value || draft.name.trim(),
    url: draft.url.trim(),
    ...toPackageRefFields(draft.ref),
  };
  if (!repo.name || (!repo.url && !packageEditorProject.value?.spec?.packageURLTemplate)) {
    packageErrorKey.value = "project.packageRequired";
    return;
  }
  if (!editingPackageName.value && packageEditorProject.value?.spec?.packageRepos?.some((item) => item.name === repo.name)) {
    packageErrorKey.value = "project.packageAlreadyAdded";
    return;
  }
  if (repo.ref && !isFullGitRef(repo.ref)) {
    packageErrorKey.value = "project.invalidDefaultRef";
    return;
  }
  if (draft.ref.type === "Commit" && !/^[0-9a-f]{40}$/.test(repo.commitID || "")) {
    packageErrorKey.value = "project.invalidCommitID";
    return;
  }
  savingPackage.value = true;
  packageErrorKey.value = "";
  try {
    if (!packageEditorProject.value) throw new Error("missing project input");
    const updated = JSON.parse(JSON.stringify(packageEditorProject.value)) as Project;
    const repos = updated.spec?.packageRepos || [];
    if (editingPackageName.value && !repos.some((item) => item.name === editingPackageName.value)) {
      packageErrorKey.value = "errors.conflict";
      return;
    }
    updated.spec = { ...updated.spec, packageRepos: editingPackageName.value
      ? repos.map((item) => item.name === editingPackageName.value ? { ...item, url: repo.url, ref: repo.ref, commitID: repo.commitID } : item)
      : [...repos, repo] };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    packageEditorOpen.value = false;
    packageSaveSuccess.value = true;
    packageSearch.value = "";
    packageCurrentPage.value = 1;
  } catch (reason) {
    packageErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingPackage.value = false;
  }
}

function openPackageDelete(packageName: string): void {
  if (!project.value || !canEditProject.value || !packageName) return;
  packageDeleteName.value = packageName;
  packageDeleteErrorKey.value = "";
  packageSaveSuccess.value = false;
  deletedPackageName.value = "";
}

function selectPackage(packageName: string): void {
  if (!packageName) return;
  selectedPackageName.value = packageName;
  void loadPackageHistory(1);
}

function togglePackageJobDetails(jobName: string): void {
  expandedPackageJobName.value = expandedPackageJobName.value === jobName ? "" : jobName;
  showPackageJobLog.value = false;
}

function closePackageDetails(): void {
  packageHistoryRequestId += 1;
  expandedPackageJobName.value = "";
  showPackageJobLog.value = false;
  selectedPackageName.value = "";
  packageHistoryJobs.value = [];
  packageHistoryTokens.value = [""];
  packageHistoryPage.value = 1;
  packageHistoryTotal.value = 0;
  packageHistoryErrorKey.value = "";
  packageHistoryLoading.value = false;
}

function changePackageHistoryPageSize(value: string): void {
  packageHistoryPageSize.value = Number(value);
  void loadPackageHistory(1);
}

async function loadPackageHistory(page: number): Promise<void> {
  const packageName = selectedPackageName.value;
  const token = packageHistoryTokens.value[page - 1];
  if (!packageName || token === undefined) return;
  const requestId = ++packageHistoryRequestId;
  packageHistoryPage.value = page;
  packageHistoryTokens.value = packageHistoryTokens.value.slice(0, page);
  expandedPackageJobName.value = "";
  showPackageJobLog.value = false;
  packageHistoryLoading.value = true;
  packageHistoryErrorKey.value = "";
  packageHistoryJobs.value = [];
  try {
    const query = new URLSearchParams({
      limit: String(packageHistoryPageSize.value),
      sortBy: "-status.startTime",
      labelSelector: `${PACKAGE_NAME_LABEL}=${packageNameLabelValue(packageName)}`,
      includeFields: JOB_LIST_INCLUDE_FIELDS,
    });
    if (token) query.set("continue", token);
    const result = await list<Job>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}/jobs?${query}`);
    if (requestId !== packageHistoryRequestId) return;
    packageHistoryJobs.value = result.items;
    if (result.next) packageHistoryTokens.value.push(result.next);
    packageHistoryTotal.value = (page - 1) * packageHistoryPageSize.value + result.items.length + (result.remaining ?? 0);
  } catch (reason) {
    if (requestId !== packageHistoryRequestId) return;
    if (token && reason instanceof ApiError && (reason.status === 400 || reason.status === 410)) {
      return loadPackageHistory(1);
    }
    packageHistoryErrorKey.value = errorTranslationKey(reason, "project.loadPackageJobsFailed");
  } finally {
    if (requestId === packageHistoryRequestId) packageHistoryLoading.value = false;
  }
}

function closePackageDelete(): void {
  if (deletingPackage.value) return;
  packageDeleteName.value = "";
  packageDeleteErrorKey.value = "";
}

async function confirmDeletePackage(): Promise<void> {
  if (!project.value || !canEditProject.value || deletingPackage.value || !packageDeleteName.value) return;
  const packageName = packageDeleteName.value;
  if (!project.value.spec?.packageRepos?.some((repo) => repo.name === packageName)) {
    packageDeleteErrorKey.value = "project.packageDeleteMissing";
    return;
  }
  deletingPackage.value = true;
  packageDeleteErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    updated.spec = { ...updated.spec, packageRepos: (updated.spec?.packageRepos || []).filter((repo) => repo.name !== packageName) };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    if (selectedPackageName.value === packageName) closePackageDetails();
    packageDeleteName.value = "";
    deletedPackageName.value = packageName;
    packageCurrentPage.value = Math.min(packageCurrentPage.value, packageTotalPages.value);
  } catch (reason) {
    packageDeleteErrorKey.value = errorTranslationKey(reason, "project.packageDeleteFailed");
  } finally {
    deletingPackage.value = false;
  }
}

function closeTargetEditor(): void {
  if (savingTargets.value) return;
  targetEditorOpen.value = false;
  targetErrorKey.value = "";
}

function addTarget(): void {
  editingTargets.value.push({ os: project.value?.spec?.distro || "", arch: "" });
}

function removeTarget(index: number): void {
  if (editingTargets.value.length > 1) editingTargets.value.splice(index, 1);
}

async function saveTargets(): Promise<void> {
  if (!project.value) return;
  targetErrorParams.value = {};
  const targets = editingTargets.value.map((target) => ({
    os: target.os?.trim(),
    arch: target.arch?.trim(),
  }));
  if (!targets.length || targets.some((target) => !target.os || !target.arch)) {
    targetErrorKey.value = "projects.targetRequired";
    return;
  }
  const seenTargets = new Set<string>();
  for (const target of targets) {
    const key = target.arch!;
    if (seenTargets.has(key)) {
      targetErrorKey.value = "projects.targetDuplicate";
      targetErrorParams.value = { os: target.os!, arch: target.arch! };
      return;
    }
    seenTargets.add(key);
  }
  savingTargets.value = true;
  targetErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    updated.spec = { ...updated.spec, buildArches: targets.map(target => target.arch!) };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    targetEditorOpen.value = false;
    targetSaveSuccess.value = true;
  } catch (reason) {
    targetErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingTargets.value = false;
  }
}

function openBootstrapEditor(): void {
  if (!project.value || !canEditProject.value) return;
  showProjectReleasePicker.value = false;
  bootstrapSaveSuccess.value = false;
  bootstrapErrorKey.value = "";
  editingBootstrapRepositories.value = (project.value.spec?.bootstrapRepos || []).map((repo) => ({
    name: repo.name || "",
    url: repo.url || "",
  }));
  if (!editingBootstrapRepositories.value.length) addBootstrapRepository();
  bootstrapEditorOpen.value = true;
}

function closeBootstrapEditor(): void {
  if (savingBootstrap.value) return;
  bootstrapEditorOpen.value = false;
  bootstrapErrorKey.value = "";
}

function addBootstrapRepository(): void {
  editingBootstrapRepositories.value.push({ name: "", url: "" });
}

function addProjectReleaseRepository(repo: BootstrapRepo): void {
  const empty = editingBootstrapRepositories.value.findIndex(item => !item.name?.trim() && !item.url?.trim());
  if (empty >= 0) editingBootstrapRepositories.value.splice(empty, 1, repo);
  else editingBootstrapRepositories.value.push(repo);
}

function removeBootstrapRepository(index: number): void {
  editingBootstrapRepositories.value.splice(index, 1);
}

async function saveBootstrapRepositories(): Promise<void> {
  if (!project.value) return;
  const repositories = editingBootstrapRepositories.value.map((repo) => ({ name: repo.name?.trim(), url: repo.url?.trim() }));
  if (repositories.some((repo) => !repo.name || !repo.url)) {
    bootstrapErrorKey.value = "project.bootstrapRequiredFields";
    return;
  }
  if (repositories.some((repo) => !isValidBootstrapRepoUrl(repo.url || ""))) {
    bootstrapErrorKey.value = "project.bootstrapInvalidUrl";
    return;
  }
  savingBootstrap.value = true;
  bootstrapErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    updated.spec = { ...updated.spec, bootstrapRepos: repositories };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    bootstrapEditorOpen.value = false;
    bootstrapSaveSuccess.value = true;
  } catch (reason) {
    bootstrapErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingBootstrap.value = false;
  }
}

function startPayloadEditing(): void {
  if (!project.value || !canEditProject.value) return;
  payloadDraft.value = project.value.spec?.buildPayload || "";
  payloadErrorKey.value = "";
  payloadSaveSuccess.value = false;
  payloadEditing.value = true;
}

function cancelPayloadEditing(): void {
  if (savingPayload.value) return;
  payloadEditing.value = false;
  payloadErrorKey.value = "";
}

async function savePayload(): Promise<void> {
  if (!project.value) return;
  savingPayload.value = true;
  payloadErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    updated.spec = { ...updated.spec, buildPayload: payloadDraft.value };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    payloadEditing.value = false;
    payloadSaveSuccess.value = true;
  } catch (reason) {
    payloadErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingPayload.value = false;
  }
}

function openBasicEditor(): void {
  if (!project.value || !canEditProject.value) return;
  basicDraft.value = {
    displayName: project.value.spec?.displayName || "",
    description: project.value.spec?.description || "",
    packageURLTemplate: project.value.spec?.packageURLTemplate || "",
    defaultRef: toGitRefInput(project.value.spec?.defaultRef || "refs/heads/master"),
  };
  basicErrorKey.value = "";
  basicSaveSuccess.value = false;
  basicEditorOpen.value = true;
}

function closeBasicEditor(): void {
  if (savingBasic.value) return;
  basicEditorOpen.value = false;
  basicErrorKey.value = "";
}

async function saveBasicConfig(): Promise<void> {
  if (!project.value || !canEditProject.value || savingBasic.value) return;
  const refValue = toFullGitRef(basicDraft.value.defaultRef);
  if (!refValue) {
    basicErrorKey.value = "project.defaultRefRequired";
    return;
  }
  if (!isFullGitRef(refValue)) {
    basicErrorKey.value = "project.invalidDefaultRef";
    return;
  }
  savingBasic.value = true;
  basicErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    updated.spec = {
      ...updated.spec,
      displayName: basicDraft.value.displayName.trim(),
      description: basicDraft.value.description.trim(),
      packageURLTemplate: basicDraft.value.packageURLTemplate.trim(),
      defaultRef: refValue,
    };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    basicEditorOpen.value = false;
    basicSaveSuccess.value = true;
  } catch (reason) {
    basicErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingBasic.value = false;
  }
}

function openMemberEditor(): void {
  if (!canManageMembers.value) return;
  editingMembers.value = projectMembers.value.map(member => ({ ...member }));
  memberDraft.value = { username: "", role: "builder" };
  memberErrorKey.value = "";
  memberSaveSuccess.value = false;
  memberEditorOpen.value = true;
}

function closeMemberEditor(): void {
  if (savingMembers.value) return;
  memberEditorOpen.value = false;
  memberErrorKey.value = "";
}

function addMember(): void {
  const username = memberDraft.value.username.trim();
  memberErrorKey.value = "";
  if (!/^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$/.test(username)) {
    memberErrorKey.value = "project.invalidMemberUsername";
    return;
  }
  if (editingMembers.value.some(member => member.username === username)) {
    memberErrorKey.value = "project.memberAlreadyAdded";
    return;
  }
  editingMembers.value.push({ username, role: memberDraft.value.role });
  memberDraft.value = { username: "", role: "builder" };
}

const ownerCount = computed(() => editingMembers.value.filter(member => member.role === "owner").length);

function isLastOwner(member: ProjectMember): boolean {
  return member.role === "owner" && ownerCount.value === 1;
}

function removeMember(index: number): void {
  if (isLastOwner(editingMembers.value[index])) return;
  editingMembers.value.splice(index, 1);
  memberErrorKey.value = "";
}

async function saveMembers(): Promise<void> {
  if (!project.value || !canManageMembers.value || savingMembers.value) return;
  if (memberDraft.value.username.trim()) {
    addMember();
    if (memberErrorKey.value) return;
  }
  if (!ownerCount.value) {
    memberErrorKey.value = "project.ownerRequired";
    return;
  }
  savingMembers.value = true;
  memberErrorKey.value = "";
  try {
    const updated = JSON.parse(JSON.stringify(project.value)) as Project;
    const labels = { ...(updated.metadata?.labels || {}) };
    for (const { username } of projectMembers.value) delete labels[PROJECT_MEMBER_PREFIX + username];
    for (const { username, role } of editingMembers.value) labels[PROJECT_MEMBER_PREFIX + username] = role;
    updated.metadata = { ...updated.metadata, labels };
    project.value = await request<Project>(`/apis/ebs/v1/projects/${encodeURIComponent(name.value)}`, {
      method: "PUT",
      body: JSON.stringify(updated),
    });
    memberEditorOpen.value = false;
    memberSaveSuccess.value = true;
  } catch (reason) {
    memberErrorKey.value = errorTranslationKey(reason, "errors.updateProject");
  } finally {
    savingMembers.value = false;
  }
}

function normalizeTab(value: unknown): ProjectTab {
  return value === "builds" || value === "graph" || value === "config" ? value : "overview";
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
    if (index > 0 && page - sorted[index - 1] > 1) result.push({ key: `package-ellipsis-${page}`, page: null });
    result.push({ key: `package-page-${page}`, page });
  });
  return result;
}

async function exportYaml(): Promise<void> {
  if (!project.value) return;
  exportErrorKey.value = "";
  try {
    if (!projectIsFull.value && !(await loadProject(true))) return;
    const yaml = stringify(project.value, { indent: 2, lineWidth: 0 });
    const blob = new Blob([yaml], { type: "application/yaml;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const link = document.createElement("a");
    link.href = url;
    link.download = `${project.value.metadata?.name || "project"}.yaml`;
    document.body.appendChild(link);
    link.click();
    link.remove();
    URL.revokeObjectURL(url);
  } catch {
    exportErrorKey.value = "project.exportFailed";
  }
}

async function copyProjectId(): Promise<void> {
  const value = project.value?.metadata?.name;
  if (!value) return;
  copyErrorKey.value = "";
  try {
    if (navigator.clipboard?.writeText) await navigator.clipboard.writeText(value);
    else fallbackCopy(value);
    copiedId.value = true;
    window.clearTimeout(copyResetTimer);
    copyResetTimer = window.setTimeout(() => {
      copiedId.value = false;
    }, 1800);
  } catch {
    copyErrorKey.value = "project.copyFailed";
  }
}

async function copyBuildName(value?: string): Promise<void> {
  if (!value) return;
  copyErrorKey.value = "";
  try {
    if (navigator.clipboard?.writeText) await navigator.clipboard.writeText(value);
    else fallbackCopy(value);
    copiedBuildName.value = value;
    window.clearTimeout(buildCopyResetTimer);
    buildCopyResetTimer = window.setTimeout(() => { copiedBuildName.value = ""; }, 1800);
  } catch {
    copyErrorKey.value = "project.copyBuildFailed";
  }
}

function fallbackCopy(value: string): void {
  const input = document.createElement("textarea");
  input.value = value;
  input.style.position = "fixed";
  input.style.opacity = "0";
  document.body.appendChild(input);
  input.select();
  const copied = document.execCommand("copy");
  input.remove();
  if (!copied) throw new Error("copy failed");
}

function gitRefLabel(ref?: string): string {
  return formatGitRef(ref) || t("common.emptyValue");
}

function formatDate(value?: string): string {
  if (!value) return t("common.emptyValue");
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return t("common.emptyValue");
  const pad = (part: number) => String(part).padStart(2, "0");
  return `${date.getFullYear()}/${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}
</script>
