import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { parse } from "@vue/compiler-sfc";
import { compile } from "@vue/compiler-dom";
import { renderToString } from "@vue/server-renderer";
import * as Vue from "vue";
import { computed, ref } from "vue";
import ts from "typescript";

const component = readFileSync(new URL("../src/views/ProjectView.vue", import.meta.url), "utf8");
const { descriptor } = parse(component);
const source = ts.createSourceFile("ProjectView.ts", descriptor.scriptSetup.content, ts.ScriptTarget.Latest, true);
const functions = ["loadProject", "loadPackageRepos", "confirmDeletePackage", "packageDisplayURL", "packageDisplayRef", "openPackageEdit", "savePackage"];
const variables = ["repoDownloadPath", "projectSummaryFields", "projectLoadSequence", "packageLoadPromise", "packageLoadSequence", "filteredPackageRepos"];
const statements = source.statements.filter(statement =>
  ts.isFunctionDeclaration(statement) && functions.includes(statement.name?.text)
  || ts.isVariableStatement(statement) && statement.declarationList.declarations.some(item => variables.includes(item.name.getText(source))));
assert.equal(statements.length, functions.length + variables.length);
const { outputText } = ts.transpileModule(statements.map(statement => statement.getText(source)).join("\n"), {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext },
});
const template = "https://atomgit.com/src-openeuler/{name}.git";
const clone = value => JSON.parse(JSON.stringify(value));
const gitRefSource = readFileSync(new URL("../src/utils/gitRef.ts", import.meta.url), "utf8");
const gitRefJS = ts.transpileModule(gitRefSource, { compilerOptions: { module: ts.ModuleKind.ESNext } }).outputText;
const gitRef = await import("data:text/javascript;base64," + Buffer.from(gitRefJS).toString("base64"));

const artifactSource = readFileSync(new URL("../src/components/artifactPaths.ts", import.meta.url), "utf8");
const artifactJS = ts.transpileModule(artifactSource, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } }).outputText;
const { projectRepoPath, jobArtifactPath } = await import("data:text/javascript;base64," + Buffer.from(artifactJS).toString("base64"));

function setup() {
  const current = {
    metadata: { name: "demo", uid: "project-uid", resourceVersion: "1" },
    spec: {
      distro: "openEuler", buildArches: ["aarch64"], defaultRef: "refs/heads/master",
      packageURLTemplate: template, packageRepos: [{ name: "gcc" }, { name: "rpm" }],
    },
  };
  const calls = [];
  const options = { omitPackageTemplate: false, summaryVersion: "1", failRead: false, failWrite: false };
  const state = {
    computed, projectRepoPath, ...gitRef,
    project: ref(null), projectIsFull: ref(false), name: ref("demo"), activeTab: ref("history"),
    packageEditorProject: ref(null), editingPackageName: ref(""), packageDraft: ref({}),
    savingPackage: ref(false), packageErrorKey: ref(""), packageSaveSuccess: ref(false),
    packageEditorOpen: ref(false), packageSearch: ref(""),
    loadingProject: ref(false), projectErrorKey: ref(""), packageReposLoading: ref(false), packageReposErrorKey: ref(""),
    deletingPackage: ref(false), packageDeleteName: ref("gcc"), packageDeleteErrorKey: ref(""),
    selectedPackageName: ref(""), deletedPackageName: ref(""), packageCurrentPage: ref(2), packageTotalPages: ref(1),
    closePackageDetails: () => {}, errorTranslationKey: (_error, fallback) => fallback,
    request: async (path, init) => {
      calls.push({ path, init });
      if (init?.method === "PUT") {
        if (options.failWrite) throw new Error("conflict");
        return JSON.parse(init.body);
      }
      if (options.failRead) throw new Error("unavailable");
      const fields = new URL(path, "https://example.com").searchParams.get("includeFields")?.split(",");
      if (!fields) return clone(current);
      const result = { metadata: clone(current.metadata), spec: {} };
      for (const field of fields) {
        if (field.startsWith("spec.") && field.slice(5) in current.spec) result.spec[field.slice(5)] = clone(current.spec[field.slice(5)]);
      }
      if (!fields.includes("spec.packageRepos")) result.metadata.resourceVersion = options.summaryVersion;
      else if (options.omitPackageTemplate) delete result.spec.packageURLTemplate;
      return result;
    },
  };
  state.canEditProject = computed(() => state.projectIsFull.value);
  const actions = new Function(...Object.keys(state), outputText + `\nreturn { ${functions.join(", ")}, filteredPackageRepos, repoDownloadPath };`)(...Object.values(state));
  const load = async () => { assert.equal(await actions.loadProject(true), true); };
  return { state, actions, current, calls, options, load };
}

test("package history lists each Job and expands artifacts and logs only under the selected row", async () => {
  const table = descriptor.template.content.match(/<table class="project-table package-job-table"[\s\S]*?<\/table>/)[0];
  const render = new Function("Vue", compile(table, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  const app = Vue.createSSRApp({
    setup: () => ({
      name: "demo", expandedPackageJobName: "built", showPackageJobLog: true,
      packageHistoryJobs: [
        { metadata: { name: "waiting", creationTimestamp: "created", labels: { "ebs.io/target-arch": "x86_64" } }, status: { phase: "Pending" } },
        {
          metadata: {
            name: "built", labels: { "ebs.io/target-arch": "aarch64" },
            annotations: {
              "ebs.io/artifacts": "art-02", "ebs.io/git-ref": "refs/merge-requests/501/head",
              "ebs.io/git-commit": "0123456789abcdef0123456789abcdef01234567",
            },
          },
          status: { phase: "Succeeded", startTime: "started" },
        },
      ],
      jobArtifactPath, formatDate: value => value, t: key => key === "common.emptyValue" ? "—" : key,
    }),
    render,
  });
  app.component("StatusBadge", ({ value }) => value);
  app.component("PackageJobArtifacts", { props: ["jobPath"], render() { return "RPMs " + this.jobPath; } });
  app.component("JobLogInline", { props: ["jobPath"], render() { return "Logs " + this.jobPath; } });
  const html = await renderToString(app);
  const rows = html.match(/<tr[^>]*>[\s\S]*?<\/tr>/g);
  assert.equal(rows.length, 4);
  assert.match(rows[0], /<th scope="col">Git ref<\/th>\s*<th scope="col">Commit ID<\/th>/);
  assert.match(rows[1], /aria-expanded="false".*waiting.*<td>—<\/td>.*<span>—<\/span>.*x86_64.*Pending.*created/);
  assert.match(rows[2], /aria-expanded="true".*built.*>refs\/merge-requests\/501\/head<.*>0123456789ab<.*aarch64.*Succeeded.*started/);
  assert.ok(rows[2].includes('<code title="0123456789abcdef0123456789abcdef01234567">0123456789ab</code>'));
  assert.ok(rows[3].includes('colspan="6"'));
  for (const kind of ["RPMs", "Logs"]) assert.ok(rows[3].includes(kind + " /art-02/artifacts/v1/projects/demo/jobs/built"));
});

test("Repo download follows the current project instance independently of historical Jobs", async () => {
  const view = setup();
  const link = descriptor.template.content.match(/<a v-if="repoDownloadPath"[\s\S]*?<\/span>/)[0];
  const render = new Function("Vue", compile(link, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  const renderLink = () => renderToString(Vue.createSSRApp({
    render, setup: () => ({ repoDownloadPath: view.actions.repoDownloadPath, t: key => key }),
  }));

  await view.actions.loadProject();
  assert.match(await renderLink(), /href="\/repositories\/demo\/"/);
  const job = { metadata: { name: "previous", annotations: { "ebs.io/artifacts": "art-01" } } };
  for (const [instance, prefix] of [["art-02", "/art-02"], ["default", ""], ["", ""]]) {
    view.state.project.value = { metadata: { name: "demo #1", annotations: { "ebs.io/artifacts": instance } } };
    assert.ok((await renderLink()).includes(`href="${prefix}/repositories/demo%20%231/"`));
    assert.equal(jobArtifactPath("demo #1", job), "/art-01/artifacts/v1/projects/demo%20%231/jobs/previous");
  }
  view.state.project.value.metadata.annotations["ebs.io/artifacts"] = "art-02/../other";
  const invalid = await renderLink();
  assert.doesNotMatch(invalid, /href=/);
  assert.match(invalid, /project.unsupportedArtifactInstance/);
});

test("Project detail reads the URL template in both projections and preserves it on package deletion", async () => {
  const view = setup();
  await view.load();
  assert.equal(view.calls.length, 2);
  for (const call of view.calls) {
    assert.ok(new URL(call.path, "https://example.com").searchParams.get("includeFields").split(",").includes("spec.packageURLTemplate"));
  }
  assert.equal(view.state.project.value.spec.packageURLTemplate, template);
  await view.actions.confirmDeletePackage();
  const write = view.calls.at(-1);
  assert.equal(write.init.method, "PUT");
  const expected = clone(view.current);
  expected.spec.packageRepos = [{ name: "rpm" }];
  assert.deepEqual(JSON.parse(write.init.body), expected);
  assert.equal(view.state.deletedPackageName.value, "gcc");
  assert.equal(view.state.packageCurrentPage.value, 1);
});

test("same-version package projection does not erase a template already read from the summary", async () => {
  const view = setup();
  view.options.omitPackageTemplate = true;
  await view.load();
  await view.actions.confirmDeletePackage();
  assert.equal(JSON.parse(view.calls.at(-1).init.body).spec.packageURLTemplate, template);
});

test("a changed Project version reloads the full object before deleting a package", async () => {
  for (const nextTemplate of ["https://example.com/{name}.git", undefined]) {
    const view = setup();
    await view.actions.loadProject();
    view.current.metadata.resourceVersion = "2";
    view.current.spec.packageRepos.push({ name: "concurrent" });
    if (nextTemplate) view.current.spec.packageURLTemplate = nextTemplate;
    else {
      delete view.current.spec.packageURLTemplate;
      view.current.spec.packageRepos.forEach(repo => { repo.url = `https://example.com/${repo.name}.git`; });
    }
    assert.equal(await view.actions.loadPackageRepos(), true);
    assert.equal(view.calls.at(-1).path, "/apis/ebs/v1/projects/demo");
    await view.actions.confirmDeletePackage();
    const submitted = JSON.parse(view.calls.at(-1).init.body);
    assert.equal(submitted.metadata.resourceVersion, "2");
    assert.equal(submitted.spec.packageURLTemplate, nextTemplate);
    assert.deepEqual(submitted.spec.packageRepos, view.current.spec.packageRepos.filter(repo => repo.name !== "gcc"));
  }
});

test("Projects with explicit repository URLs remain deletable without a template", async () => {
  const view = setup();
  delete view.current.spec.packageURLTemplate;
  view.current.spec.packageRepos.forEach(repo => { repo.url = `https://example.com/${repo.name}.git`; });
  await view.load();
  await view.actions.confirmDeletePackage();
  const submitted = JSON.parse(view.calls.at(-1).init.body);
  assert.equal("packageURLTemplate" in submitted.spec, false);
  assert.deepEqual(submitted.spec.packageRepos, [{ name: "rpm", url: "https://example.com/rpm.git" }]);
});

test("failed package loading blocks deletion; failed writes retain the template and package list", async () => {
  const view = setup();
  await view.actions.loadProject();
  view.options.failRead = true;
  assert.equal(await view.actions.loadPackageRepos(), false);
  await view.actions.confirmDeletePackage();
  assert.equal(view.calls.some(call => call.init?.method === "PUT"), false);
  view.options.failRead = false;
  await view.load();
  view.options.failWrite = true;
  await view.actions.confirmDeletePackage();
  assert.equal(view.state.packageDeleteErrorKey.value, "project.packageDeleteFailed");
  assert.deepEqual(clone(view.state.project.value.spec), view.current.spec);
  assert.equal(view.state.packageDeleteName.value, "gcc");
  assert.equal(view.state.deletingPackage.value, false);
});

test("package repository search matches only package names", async () => {
  const view = setup();
  view.current.spec.packageRepos = [
    { name: "GCC-tools" },
    { name: "rpm", url: "https://other.example/gcc.git", ref: "refs/heads/stable" },
    { name: "bash", commitID: "a".repeat(40) },
  ];
  await view.load();
  const search = query => {
    view.state.packageSearch.value = query;
    return view.actions.filteredPackageRepos.value.map(repo => repo.name);
  };
  assert.deepEqual(search("  gCc  "), ["GCC-tools"]);
  for (const query of ["atomgit.com", "other.example", "stable", "master", "aaaaaaaa"]) {
    assert.deepEqual(search(query), [], query);
  }
  assert.deepEqual(search("  "), ["GCC-tools", "rpm", "bash"]);
});

test("package URL display and tooltip resolve the template without changing stored values", async () => {
  const view = setup();
  await view.load();
  const before = clone(view.state.project.value);
  const cell = component.match(/<code :title="packageDisplayURL\(repo\)[\s\S]*?<\/code>/)?.[0];
  assert.ok(cell);
  const render = new Function("Vue", compile(cell, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  const repo = view.state.project.value.spec.packageRepos[0];
  const html = await renderToString(Vue.createSSRApp({ render, setup: () => ({
    repo, packageDisplayURL: view.actions.packageDisplayURL, t: () => "—",
  }) }));
  assert.equal(html, '<code title="https://atomgit.com/src-openeuler/gcc.git">https://atomgit.com/src-openeuler/gcc.git</code>');
  assert.deepEqual(clone(view.state.project.value), before);
  assert.equal(view.actions.packageDisplayURL({ name: "gcc", url: "https://other.example/gcc.git" }), "https://other.example/gcc.git");
  assert.equal(view.actions.packageDisplayURL({ name: "包 #?%" }), "https://atomgit.com/src-openeuler/%E5%8C%85%20%23%3F%25.git");
  view.state.project.value.spec.packageURLTemplate = "https://new.example/{name}.git";
  assert.equal(view.actions.packageDisplayURL(repo), "https://new.example/gcc.git");
  delete view.state.project.value.spec.packageURLTemplate;
  assert.equal(view.actions.packageDisplayURL(repo), "");
  const emptyHTML = await renderToString(Vue.createSSRApp({ render, setup: () => ({
    repo, packageDisplayURL: view.actions.packageDisplayURL, t: () => "—",
  }) }));
  assert.equal(emptyHTML, "<code>—</code>");
});

test("editing and saving a package keeps its raw URL rather than its displayed URL", async () => {
  for (const url of [undefined, "", "https://other.example/gcc.git"]) {
    const view = setup();
    if (url !== undefined) view.current.spec.packageRepos[0].url = url;
    await view.load();
    const repo = view.state.project.value.spec.packageRepos[0];
    assert.equal(view.actions.packageDisplayURL(repo), url || "https://atomgit.com/src-openeuler/gcc.git");
    view.actions.openPackageEdit(repo);
    assert.equal(view.state.packageDraft.value.url, url || "");
    assert.deepEqual(clone(view.state.packageEditorProject.value), clone(view.state.project.value));
    await view.actions.savePackage();
    const submitted = JSON.parse(view.calls.at(-1).init.body);
    assert.equal(submitted.spec.packageRepos[0].url, url || "");
    assert.deepEqual(submitted.spec.packageRepos[1], { name: "rpm" });
    assert.equal(submitted.spec.packageURLTemplate, template);
    assert.equal(view.state.packageSaveSuccess.value, true);
  }
});

test("package Git ref shows raw values with commit, repository and project precedence", async () => {
  const view = setup();
  await view.load();
  const before = clone(view.state.project.value);
  const cell = component.match(/<span class="package-git-ref"[\s\S]*?<\/span>/)?.[0];
  assert.ok(cell);
  const render = new Function("Vue", compile(cell, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  const commitID = "a".repeat(40);
  for (const [repo, expected] of [
    [{ name: "gcc" }, "refs/heads/master"],
    [{ name: "gcc", ref: "" }, "refs/heads/master"],
    [{ name: "gcc", ref: "refs/heads/stable" }, "refs/heads/stable"],
    [{ name: "gcc", ref: "refs/tags/v1" }, "refs/tags/v1"],
    [{ name: "gcc", ref: "refs/merge-requests/1/head" }, "refs/merge-requests/1/head"],
    [{ name: "gcc", ref: "refs/heads/stable", commitID }, commitID],
  ]) {
    assert.equal(view.actions.packageDisplayRef(repo), expected);
    const html = await renderToString(Vue.createSSRApp({ render, setup: () => ({
      repo, packageDisplayRef: view.actions.packageDisplayRef, t: () => "—",
    }) }));
    assert.equal(html, `<span class="package-git-ref" title="${expected}">${expected}</span>`);
  }
  assert.deepEqual(clone(view.state.project.value), before);
  view.state.project.value.spec.defaultRef = "refs/tags/v2";
  assert.equal(view.actions.packageDisplayRef({ name: "gcc" }), "refs/tags/v2");
  delete view.state.project.value.spec.defaultRef;
  assert.equal(view.actions.packageDisplayRef({ name: "gcc" }), "");
});

test("editing and saving Git refs never writes the inherited project default", async () => {
  for (const fields of [{}, { ref: "" }, { ref: "refs/heads/stable" }, { ref: "refs/tags/v1" }, { commitID: "a".repeat(40) }]) {
    const view = setup();
    Object.assign(view.current.spec.packageRepos[0], fields);
    await view.load();
    const repo = view.state.project.value.spec.packageRepos[0];
    view.actions.packageDisplayRef(repo);
    view.actions.openPackageEdit(repo);
    assert.deepEqual(view.state.packageDraft.value.ref, gitRef.toPackageRefInput(fields));
    await view.actions.savePackage();
    const submitted = JSON.parse(view.calls.at(-1).init.body);
    assert.equal(submitted.spec.packageRepos[0].ref, fields.ref || undefined);
    assert.equal(submitted.spec.packageRepos[0].commitID, fields.commitID);
    assert.deepEqual(submitted.spec.packageRepos[1], { name: "rpm" });
    assert.equal(submitted.spec.defaultRef, "refs/heads/master");
  }
});

const apiJS = ts.transpileModule(readFileSync(new URL("../src/api.ts", import.meta.url), "utf8"), {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext },
}).outputText;
const { ApiError, JOB_LIST_INCLUDE_FIELDS } = await import("data:text/javascript;base64," + Buffer.from(apiJS).toString("base64"));

function packageHistorySetup(list) {
  const names = ["loadPackageHistory", "changePackageHistoryPageSize", "selectPackage", "closePackageDetails"];
  const fields = ["selectedPackageName", "expandedPackageJobName", "showPackageJobLog"];
  const selected = source.statements.filter(node =>
    ts.isFunctionDeclaration(node) && names.includes(node.name?.text)
    || ts.isVariableStatement(node) && node.declarationList.declarations.some(item => {
      const name = item.name.getText(source);
      return name.startsWith("packageHistory") || fields.includes(name);
    }));
  const js = ts.transpileModule(selected.map(node => node.getText(source)).join("\n"), {
    compilerOptions: { target: ts.ScriptTarget.ES2022 },
  }).outputText;
  const state = {
    computed, ref, ApiError, JOB_LIST_INCLUDE_FIELDS, name: ref("demo"), list,
    PACKAGE_NAME_LABEL: "ebs.io/package-name", packageNameLabelValue: value => value.replace("_", "_5F"),
    errorTranslationKey: (_error, fallback) => fallback,
  };
  return new Function(...Object.keys(state), js + `
    return { ${names.join(",")}, ${fields.join(",")}, packageHistoryPage, packageHistoryJobs,
      packageHistoryTotal, packageHistoryTotalPages, packageHistoryLoading, packageHistoryErrorKey };
  `)(...Object.values(state));
}

test("build history shows the selected BuildInfo and keeps cumulative results in the overview", () => {
  const history = descriptor.template.content.match(/<section [^>]*id="project-panel-builds"[\s\S]*?(?=<section [^>]*id="project-panel-graph")/)[0];
  assert.match(history, /<BuildInfoPanel [^>]*:build-name="selectedBuildName"/);
  assert.doesNotMatch(history, /BuildResultPanel|build-result-switch/);
});

test("package selection hides the mounted cumulative result until history is closed", async () => {
  const fragment = descriptor.template.content.match(/<BuildResultPanel v-show[\s\S]*?<\/article>/)[0];
  const render = new Function("Vue", compile(`<div>${fragment}</div>`, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  const view = packageHistorySetup(async () => ({ items: [] }));
  const renderPanel = () => {
    const app = Vue.createSSRApp({
      setup: () => ({
        ...view, t: key => key, name: "demo", project: { spec: { buildArches: ["aarch64"] } }, completedBuildDeletions: [],
      }),
      render,
    });
    app.component("BuildResultPanel", { props: ["project", "arches"], render() { return Vue.h("article", this.arches[0]); } });
    for (const name of ["Close", "WarningFilled", "AppSelect", "ArrowLeft", "ArrowRight", "StatusBadge",
      "PackageJobArtifacts", "JobLogInline"]) app.component(name, () => null);
    return renderToString(app);
  };
  const overview = await renderPanel();
  assert.match(overview, /aarch64/);
  assert.doesNotMatch(overview, /display:none|package-detail-panel/);
  view.selectPackage("gcc");
  const history = await renderPanel();
  assert.match(history, /display:none;.*aarch64/);
  assert.match(history, /package-detail-panel[\s\S]*<h2>gcc<\/h2>/);
  view.closePackageDetails();
  assert.equal(await renderPanel(), overview);
});

test("package history requests one sorted page and resets the cursor when the size or package changes", async () => {
  const calls = [];
  const view = packageHistorySetup(async path => {
    const { pathname, searchParams } = new URL(path, "https://example.com");
    assert.equal(pathname, "/apis/ebs/v1/projects/demo/jobs");
    calls.push(Object.fromEntries(searchParams));
    return searchParams.has("continue")
      ? { items: [{ metadata: { name: "last" } }], next: "", remaining: 0 }
      : { items: Array(20).fill({}), next: "next+/=", remaining: 1 };
  });
  view.selectedPackageName.value = "RPM_core";
  await view.loadPackageHistory(1);
  assert.deepEqual(calls, [{
    limit: "20", sortBy: "-status.startTime", labelSelector: "ebs.io/package-name=RPM_5Fcore", includeFields: JOB_LIST_INCLUDE_FIELDS,
  }]);
  assert.equal(view.packageHistoryTotal.value, 21);
  assert.equal(view.packageHistoryTotalPages.value, 2);
  view.expandedPackageJobName.value = "open";
  view.showPackageJobLog.value = true;
  await view.loadPackageHistory(2);
  assert.equal(calls[1].continue, "next+/=");
  assert.equal(view.packageHistoryJobs.value[0].metadata.name, "last");
  assert.equal(view.packageHistoryTotal.value, 21);
  assert.equal(view.expandedPackageJobName.value, "");
  assert.equal(view.showPackageJobLog.value, false);
  await view.loadPackageHistory(3);
  assert.equal(calls.length, 2);
  await view.loadPackageHistory(1);
  assert.deepEqual(calls[2], calls[0]);
  for (const size of ["50", "100"]) {
    view.changePackageHistoryPageSize(size);
    assert.deepEqual(calls.at(-1), { ...calls[0], limit: size });
  }
  view.selectPackage("GCC");
  assert.deepEqual(calls.at(-1), { ...calls[0], limit: "100", labelSelector: "ebs.io/package-name=GCC" });
});

test("expired package history restarts at page one and stale responses cannot replace a new selection", async () => {
  const calls = [];
  let resolveStale;
  const stale = new Promise(resolve => { resolveStale = resolve; });
  const view = packageHistorySetup(async path => {
    calls.push(path);
    if (calls.length === 2) throw new ApiError(410, "expired");
    if (calls.length === 4) return stale;
    return { items: [{ metadata: { name: "current" } }], next: "cursor", remaining: 1 };
  });
  view.selectedPackageName.value = "rpm";
  await view.loadPackageHistory(1);
  await view.loadPackageHistory(2);
  assert.equal(calls.length, 3);
  assert.equal(calls[0], calls[2]);
  assert.equal(view.packageHistoryPage.value, 1);
  assert.equal(view.packageHistoryErrorKey.value, "");
  const pending = view.loadPackageHistory(2);
  view.selectPackage("gcc");
  resolveStale({ items: [], next: "" });
  await pending;
  assert.equal(view.packageHistoryJobs.value[0].metadata.name, "current");
  assert.equal(view.packageHistoryLoading.value, false);
});

function buildHistorySetup() {
  const names = ["loadBuildPage", "resetBuildPagination", "isTerminalBuild", "buildDeletionCandidate",
    "checkBuildDeletions", "canDeleteBuild",
    "openBuildDelete", "confirmBuildDelete", "refreshBuildDeletions", "scheduleBuildDeletionRefresh"];
  const selected = source.statements.filter(node =>
    ts.isFunctionDeclaration(node) && names.includes(node.name?.text)
    || ts.isExpressionStatement(node) && node.getText(source).startsWith("watch([activeTab, isProjectOwner")
    || ts.isVariableStatement(node) && node.declarationList.declarations.some(item => item.name.getText(source) === "canConfirmBuildDelete"));
  const js = ts.transpileModule(selected.map(node => node.getText(source)).join("\n"), {
    compilerOptions: { target: ts.ScriptTarget.ES2022 },
  }).outputText;
  const calls = [];
  const timers = new Map();
  const handlers = {
    list: async () => ({ items: [], next: "" }),
    request: async () => { throw new ApiError(404, "errors.notFound"); },
  };
  const state = {
    computed, watch: Vue.watch, ApiError, name: ref("demo"), activeTab: ref("builds"),
    isProjectOwner: ref(true), builds: ref([]), selectedBuildName: ref(""),
    hideSingleBuilds: ref(false), buildPageSize: ref(20), buildCurrentPage: ref(1),
    buildPageTokens: ref([""]), buildNextToken: ref(""), buildTotalCount: ref(null),
    buildPageLoading: ref(false), buildPageErrorKey: ref(""), buildLoadFailed: ref(false),
    deletableBuildUIDs: ref(new Set()), buildDeletionCheckFailed: ref(false),
    pendingBuildDeletions: ref({}), completedBuildDeletions: ref([]), buildDeletionRefreshFailed: ref(false),
    buildDeleteTarget: ref(null), deletingBuild: ref(false), buildDeleteErrorKey: ref(""),
    buildDeleteErrorDetail: ref(""), buildActionErrorKey: ref(""),
    errorTranslationKey: (error, fallback) => error instanceof ApiError ? error.translationKey : fallback,
    list: async (path, signal) => { calls.push(path); return handlers.list(path, signal); },
    request: async (path, init) => handlers.request(path, init),
    window: { clearTimeout: id => timers.delete(id), setTimeout: callback => { const id = Symbol(); timers.set(id, callback); return id; } },
  };
  const actions = new Function(...Object.keys(state),
    "let buildLoadSequence = 0, buildDeletionTimer, buildDeletionPolling = false, buildHistoryDisposed = false;\n" +
    js + "\nreturn {" + names.join(",") + ",canConfirmBuildDelete, dispose: () => { buildHistoryDisposed = true; buildLoadSequence++; window.clearTimeout(buildDeletionTimer); }};"
  )(...Object.values(state));
  return { state, actions, calls, handlers, timers };
}
function publishedBuild(name, previous = {}) {
  return { metadata: { name, uid: name, resourceVersion: "1" }, spec: { arch: "aarch64", buildType: "full" },
    status: { phase: "Success", stage: "publish", baseBuildRef: previous } };
}

const settleDeletionChecks = () => new Promise(resolve => setImmediate(resolve));

test("deletion checks include hidden single and specified builds beyond the visible history page", async () => {
  for (const [type, phase] of [["specified", "Processing"], ["single", "Pending"], ["single", "Prepared"], ["full", "Unknown"]]) {
    const view = buildHistorySetup();
    const base = publishedBuild("baseline");
    const failed = { ...publishedBuild("failed"), status: { phase: "Failed" } };
    const other = publishedBuild("other");
    other.spec.arch = "x86_64";
    const active = { ...publishedBuild("active"), spec: { arch: "aarch64", buildType: type }, status: { phase } };
    view.state.hideSingleBuilds.value = true;
    view.handlers.list = async path => {
      const query = new URL(path, "https://example.com").searchParams;
      if (!query.has("fieldSelector")) return { items: [base, failed, other] };
      if (query.get("labelSelector") === "ebs.io/target-arch=x86_64") return { items: [other] };
      return query.has("continue") ? { items: [active] } : { items: [base, failed], next: "more" };
    };
    await view.actions.loadBuildPage("old-page", 2);
    await settleDeletionChecks();
    const [history, first, second] = view.calls.map(path => new URL(path, "https://example.com").searchParams)
      .filter(q => q.get("labelSelector") !== "ebs.io/target-arch=x86_64");
    assert.equal(history.get("labelSelector"), "ebs.io/build-type!=single");
    assert.equal(history.get("continue"), "old-page");
    assert.equal(first.get("continue"), null);
    assert.equal(first.get("labelSelector"), "ebs.io/target-arch=aarch64");
    assert.equal(first.get("fieldSelector"), "metadata.deletionTimestamp=null");
    assert.equal(second.get("continue"), "more");
    assert.equal(view.state.buildDeletionCheckFailed.value, false);
    assert.equal(view.actions.canDeleteBuild(base), false);
    assert.equal(view.actions.canDeleteBuild(failed), false);
    assert.equal(view.actions.canDeleteBuild(other), true);
    view.actions.openBuildDelete(base);
    assert.equal(view.state.buildDeleteTarget.value, null);
  }
});

test("only the latest live release and unreferenced terminal builds are eligible, with single builds independent", async () => {
  const view = buildHistorySetup();
  const latest = publishedBuild("latest"), old = publishedBuild("old");
  const referenced = publishedBuild("referenced");
  referenced.status.stage = "build";
  const failed = { ...publishedBuild("failed"), status: { phase: "Failed" } };
  const single = { ...publishedBuild("single"), spec: { arch: "aarch64", buildType: "single" },
    status: { phase: "Aborted", baseBuildRef: { name: "referenced" } } };
  const missing = publishedBuild("missing");
  const stale = publishedBuild("stale");
  stale.status.stage = "build";
  view.handlers.list = async path => {
    const query = new URL(path, "https://example.com").searchParams;
    if (!query.has("fieldSelector")) return { items: [latest, old, referenced, failed, single, missing, stale] };
    return query.has("continue")
      ? { items: [old, single, { ...stale, metadata: { name: "stale", uid: "replacement" } }] }
      : { items: [latest, referenced, failed], next: "next" };
  };
  await view.actions.loadBuildPage("", 1);
  await settleDeletionChecks();
  assert.deepEqual(view.state.builds.value.filter(view.actions.canDeleteBuild).map(b => b.metadata.name), ["latest", "failed", "single"]);
  view.state.pendingBuildDeletions.value = { latest: "latest" };
  assert.equal(view.actions.canDeleteBuild(latest), false);
  failed.metadata.deletionTimestamp = "2026-12-12T00:00:00Z";
  assert.equal(view.actions.canDeleteBuild(failed), false);
  view.state.isProjectOwner.value = false;
  assert.equal(view.actions.canDeleteBuild(single), false);
});

test("failed or stale deletion checks cannot grant access and only owners with non-single candidates need checks", async () => {
  const view = buildHistorySetup();
  const latest = publishedBuild("latest");
  const single = { ...publishedBuild("single"), spec: { buildType: "single", arch: "aarch64" }, status: { phase: "Success", stage: "build" } };
  let finish, oldSignal;
  view.handlers.list = (path, signal) => {
    if (!signal) return { items: [latest, single] };
    oldSignal = signal;
    return new Promise(resolve => { finish = resolve; });
  };
  view.state.isProjectOwner.value = false;
  await view.actions.loadBuildPage("", 1);
  await settleDeletionChecks();
  assert.equal(view.calls.length, 1);
  view.state.isProjectOwner.value = true;
  await settleDeletionChecks();
  assert.equal(view.actions.canDeleteBuild(latest), false);
  view.handlers.list = async (path, signal) => {
    if (!signal) return { items: [latest, single] };
    if (path.includes("continue=")) throw new Error("unavailable");
    return { items: [latest], next: "more" };
  };
  await view.actions.loadBuildPage("", 1);
  await settleDeletionChecks();
  assert.equal(oldSignal.aborted, true);
  finish({ items: [latest] });
  await settleDeletionChecks();
  assert.equal(view.state.buildDeletionCheckFailed.value, true);
  assert.equal(view.actions.canDeleteBuild(latest), false);
  assert.equal(view.actions.canDeleteBuild(single), true);
  view.calls.length = 0;
  view.handlers.list = async () => ({ items: [single] });
  await view.actions.loadBuildPage("", 1);
  await settleDeletionChecks();
  assert.equal(view.calls.length, 1);
  assert.equal(view.state.buildDeletionCheckFailed.value, false);
  view.state.deletableBuildUIDs.value.add(latest.metadata.uid);
  view.handlers.list = async () => { throw new Error("history unavailable"); };
  assert.equal(await view.actions.loadBuildPage("", 1), false);
  assert.equal(view.actions.canDeleteBuild(latest), false);
});

test("a late page response cannot overwrite a newer page or an unmounted view", async () => {
  const view = buildHistorySetup();
  let finish;
  view.handlers.list = () => new Promise(resolve => { finish = resolve; });
  const oldRequest = view.actions.loadBuildPage("", 1);
  view.handlers.list = async () => ({ items: [], next: "" });
  await view.actions.loadBuildPage("", 2);
  finish({ items: [publishedBuild("stale")], next: "" });
  assert.equal(await oldRequest, false);
  assert.deepEqual(view.state.builds.value, []);
  view.handlers.list = () => new Promise(resolve => { finish = resolve; });
  const unmounted = view.actions.loadBuildPage("", 1);
  view.actions.dispose();
  finish({ items: [publishedBuild("stale")], next: "" });
  assert.equal(await unmounted, false);
  assert.equal(view.timers.size, 0);
});

test("deletion stays pending off-page and across refresh errors, then resets pagination only after confirmed removal", async () => {
  const view = buildHistorySetup();
  const build = publishedBuild("deleting");
  build.metadata.deletionTimestamp = "2026-12-12T00:00:00Z";
  view.state.pendingBuildDeletions.value = { deleting: "deleting" };
  view.state.buildCurrentPage.value = 3;
  view.state.buildPageTokens.value = ["", "page2", "old-snapshot"];
  view.handlers.request = async () => build;
  await view.actions.refreshBuildDeletions();
  assert.deepEqual(view.state.completedBuildDeletions.value, []);
  assert.equal(view.state.buildCurrentPage.value, 3);
  assert.equal(view.timers.size, 1);
  view.handlers.request = async () => { throw new ApiError(503, "errors.unavailable"); };
  await view.actions.refreshBuildDeletions();
  assert.equal(view.state.buildDeletionRefreshFailed.value, true);
  assert.equal(view.state.pendingBuildDeletions.value.deleting, "deleting");
  view.handlers.request = async () => { throw new ApiError(404, "errors.notFound"); };
  await view.actions.refreshBuildDeletions();
  assert.deepEqual(view.state.completedBuildDeletions.value, ["deleting"]);
  assert.deepEqual(view.state.pendingBuildDeletions.value, {});
  assert.equal(view.state.buildCurrentPage.value, 1);
  assert.equal(view.state.buildDeletionRefreshFailed.value, false);
  assert.equal(view.timers.size, 0);
  assert.ok(view.calls.every(path => !new URL(path, "https://example.com").searchParams.has("continue")));
});

test("delete confirmation blocks unknown baseline and preserves precise refusal reasons and original preconditions", async () => {
  for (const [cause, key] of Object.entries({
    BuildDependency: "project.deleteBuildDependency", BuildNotLatestPublished: "project.deleteBuildNotLatest",
    BuildTargetBusy: "project.deleteBuildTargetBusy", Unknown: "project.deleteBuildConflict",
  })) {
    const view = buildHistorySetup();
    const build = publishedBuild("new", { name: "previous" });
    view.state.deletableBuildUIDs.value.add(build.metadata.uid);
    view.actions.openBuildDelete(build);
    assert.equal(view.actions.canConfirmBuildDelete.value, true);
    delete view.state.buildDeleteTarget.value.status.baseBuildRef;
    assert.equal(view.actions.canConfirmBuildDelete.value, false);
    view.state.buildDeleteTarget.value.status.baseBuildRef = {};
    assert.equal(view.actions.canConfirmBuildDelete.value, true);
    view.handlers.request = async (_path, init) => {
      assert.deepEqual(JSON.parse(init.body).preconditions, { uid: "new", resourceVersion: "1" });
      throw new ApiError(409, "errors.conflict", undefined, "specific backend reason", [cause]);
    };
    await view.actions.confirmBuildDelete();
    assert.equal(view.state.buildDeleteErrorKey.value, key);
    assert.equal(view.state.buildDeleteErrorDetail.value, "specific backend reason");
    assert.equal(view.state.buildDeleteTarget.value.metadata.resourceVersion, "1");
    assert.deepEqual(view.state.completedBuildDeletions.value, []);
  }
});

test("successful DELETE is only acceptance while the same build still exists", async () => {
  const view = buildHistorySetup();
  const build = publishedBuild("latest");
  view.state.deletableBuildUIDs.value.add(build.metadata.uid);
  view.state.builds.value = [build];
  view.actions.openBuildDelete(build);
  view.handlers.request = async (_path, init) => {
    if (init?.method === "DELETE") return {};
    return { ...build, metadata: { ...build.metadata, deletionTimestamp: "2026-12-12T00:00:00Z" } };
  };
  await view.actions.confirmBuildDelete();
  assert.equal(view.state.buildDeleteTarget.value, null);
  assert.equal(view.state.pendingBuildDeletions.value.latest, "latest");
  assert.deepEqual(view.state.completedBuildDeletions.value, []);
  assert.equal(view.actions.canDeleteBuild(build), false);
  assert.equal(view.state.builds.value[0].metadata.deletionTimestamp, "2026-12-12T00:00:00Z");
  assert.equal(view.timers.size, 1);
  view.actions.dispose();
  assert.equal(view.timers.size, 0);
});

test("published deletion confirmation names the rollback target or explicitly withdraws the last release", async () => {
  const template = descriptor.template.content.match(/<template v-if="buildDeleteTarget.status[\s\S]*?<\/template>/)?.[0];
  assert.ok(template);
  const render = new Function("Vue", compile(template, { mode: "function", prefixIdentifiers: true }).code)(Vue);
  for (const [previous, expected] of [
    [{ name: "previous-release" }, "project.deleteBuildRollback:previous-release"],
    [{}, "project.deleteBuildWithdraw:"],
    [undefined, "project.deleteBuildBaselineUnknown:"],
  ]) {
    const target = publishedBuild("latest");
    target.status.baseBuildRef = previous;
    const html = await renderToString(Vue.createSSRApp({
      setup: () => ({ buildDeleteTarget: target, t: (key, params) => key + ":" + (params?.name || "") }), render,
    }));
    assert.ok(html.includes(expected), html);
  }
});
