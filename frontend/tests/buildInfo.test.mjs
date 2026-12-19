import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import ts from "typescript";
import { computed, ref } from "vue";

const source = readFileSync(new URL("../src/utils/buildInfo.ts", import.meta.url), "utf8");
const { outputText } = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext } });
const { buildInfoSpecRows } = await import("data:text/javascript;base64," + Buffer.from(outputText).toString("base64"));

test("spec commit IDs come from their package repository in the build Snapshot", () => {
  const buildInfo = {
    status: {
      specResults: {
        "gcc/cpp.spec": { specName: "gcc-c++", status: "Running" },
        "gcc/gcc.spec": { specName: "gcc", status: "Succeeded" },
        "rpm/rpm.spec": { specName: "rpm", status: "RpmDependsMissing", message: "build requires unavailable: libc" },
      },
    },
  };
  const snapshot = { status: { packageRepoStatuses: {
    gcc: { commitID: "1234567890abcdef1234567890abcdef12345678" },
    rpm: { commitID: "abcdef1234567890abcdef1234567890abcdef12" },
  } } };
  const rows = buildInfoSpecRows(buildInfo, snapshot);
  assert.deepEqual(rows.map(row => row.name), ["gcc", "gcc-c++", "rpm"]);
  assert.equal(rows[0].commitID, snapshot.status.packageRepoStatuses.gcc.commitID);
  assert.equal(rows[1].commitID, rows[0].commitID);
  assert.equal(rows[2].commitID, snapshot.status.packageRepoStatuses.rpm.commitID);
  assert.equal(rows[2].displayStatus, "RpmDependsMissing");
  assert.equal(rows[2].buildStatus, "RpmDependsMissing");
  assert.equal(rows[2].message, "build requires unavailable: libc");
});

test("build statuses remain visible while Snapshot data is unavailable or still resolving", () => {
  const info = { status: { specResults: { "gcc/gcc.spec": { specName: "gcc", status: "Prepared" } } } };
  for (const snapshot of [null, { status: { packageRepoStatuses: { gcc: {} } } }]) {
    const [row] = buildInfoSpecRows(info, snapshot);
    assert.equal(row.name, "gcc");
    assert.equal(row.commitID, undefined);
    assert.equal(row.displayStatus, "Prepared");
  }
  assert.deepEqual(buildInfoSpecRows(null, null), []);
});

test("preparation failures keep source identity without a spec name", () => {
  const rows = buildInfoSpecRows({status: {specResults: {
    "foo/broken.spec": {status: "PrepareFailed", message: "rpmspec failed"},
    "unreadable/": {status: "PrepareFailed"},
  }}}, null);
  assert.equal(rows[0].key, "foo/broken.spec");
  assert.equal(rows[0].packageName, "foo");
  assert.equal(rows[0].specName, undefined);
  assert.equal(rows[0].message, "rpmspec failed");
  assert.equal(rows[1].packageName, "unreadable");
});

test("build failure messages are exposed directly for diagnostics", () => {
  const message = "Job creation rejected with HTTP 422";
  const [row] = buildInfoSpecRows({ status: { specResults: {
    "foo/foo.spec": { specName: "foo", status: "BuildFailed", message },
  } } }, null);
  assert.equal(row.displayStatus, "BuildFailed");
  assert.equal(row.message, message);
});

test("installation failures display as build success without changing API data or diagnostics", () => {
  for (const status of ["Pending", "Prepared", "PrepareFailed", "Running", "BuildFailed", "RpmDependsMissing", "InstallFailed", "Succeeded", "Skipped", "ArchUnsupported"]) {
    const result = { specName: "foo", status, message: "diagnostic" };
    const [row] = buildInfoSpecRows({ status: { specResults: { "foo/foo.spec": result } } }, null);
    const expected = status === "InstallFailed" ? "Succeeded" : status;
    assert.equal(row.displayStatus, expected);
    assert.equal(row.buildStatus, expected);
    assert.equal(row.message, "diagnostic");
    assert.equal(result.status, status);
  }
});

test("Spec summaries group installation failures with success and keep unsupported architectures separate", () => {
  const statuses = ["Succeeded", "InstallFailed", "PrepareFailed", "BuildFailed", "RpmDependsMissing", "ArchUnsupported", "Skipped", "Running"];
  const rows = buildInfoSpecRows({ status: { specResults: Object.fromEntries(statuses.map(status => [
    `${status}/test.spec`, { specName: status, status },
  ])) } }, null);
  const panel = readFileSync(new URL("../src/components/BuildInfoPanel.vue", import.meta.url), "utf8");
  const computations = panel.slice(panel.indexOf("const failedPackages ="), panel.indexOf("const specTotalPages ="));
  const { outputText } = ts.transpileModule(computations, { compilerOptions: { target: ts.ScriptTarget.ES2022 } });
  const selected = ref([]);
  const specRows = ref(rows);
  const state = new Function("computed", "ref", "specRows", "props", "t", "te", "specSearch", "selectedSpecStatuses", outputText +
    "return { failedPackages, specBuildCounts, specStatusOptions, filteredSpecRows };")(
    computed, ref, specRows, {}, key => key, () => true, ref(""), selected,
  );
  assert.deepEqual(state.specBuildCounts.value, { succeeded: 2, failed: 3, skipped: 1, archUnsupported: 1 });
  assert.deepEqual(state.failedPackages.value, ["BuildFailed", "PrepareFailed", "RpmDependsMissing"]);
  assert.ok(!state.specStatusOptions.value.some(option => option.value === "InstallFailed"));
  assert.equal(state.specStatusOptions.value.filter(option => option.value === "Succeeded").length, 1);
  selected.value = ["Succeeded"];
  assert.deepEqual(state.filteredSpecRows.value.map(row => row.packageName), ["InstallFailed", "Succeeded"]);
  selected.value = ["BuildFailed"];
  assert.deepEqual(state.filteredSpecRows.value.map(row => row.packageName), ["BuildFailed"]);
  selected.value = ["Skipped"];
  assert.deepEqual(state.filteredSpecRows.value.map(row => row.packageName), ["Skipped"]);
  selected.value = ["ArchUnsupported"];
  assert.deepEqual(state.filteredSpecRows.value.map(row => row.packageName), ["ArchUnsupported"]);

  specRows.value = buildInfoSpecRows({ status: { specResults: {
    "foo/unsupported.spec": { specName: "foo", status: "ArchUnsupported" },
  } } }, null);
  assert.deepEqual(state.failedPackages.value, []);
  assert.deepEqual(state.specBuildCounts.value, { succeeded: 0, failed: 0, skipped: 0, archUnsupported: 1 });
  specRows.value.push(...buildInfoSpecRows({ status: { specResults: {
    "foo/broken.spec": { status: "PrepareFailed" },
    "foo/failed.spec": { specName: "foo-failed", status: "BuildFailed" },
  } } }, null));
  assert.deepEqual(state.failedPackages.value, ["foo"]);
});
