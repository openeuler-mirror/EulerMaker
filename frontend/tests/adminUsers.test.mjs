import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { compile } from "@vue/compiler-dom";
import { parse } from "@vue/compiler-sfc";
import { renderToString } from "@vue/server-renderer";
import * as Vue from "vue";
import ts from "typescript";

const source = readFileSync(new URL("../src/views/AdminUsersView.vue", import.meta.url), "utf8");
const { descriptor } = parse(source);
const transpile = code => ts.transpileModule(code, {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext },
}).outputText;
const script = transpile(descriptor.scriptSetup.content.replace(/^import .*;\n/gm, ""));
const render = new Function("Vue", transpile(compile(descriptor.template.content, {
  mode: "function", prefixIdentifiers: true, expressionPlugins: ["typescript"],
}).code))(Vue);

function setup() {
  const calls = [];
  const transport = { request: async () => ({}) };
  class ApiError extends Error { constructor(status) { super("request failed"); this.status = status; } }
  const deps = {
    computed: Vue.computed, ref: Vue.ref, reactive: Vue.reactive, onMounted: () => {},
    useI18n: () => ({ t: key => key }),
    ApiError, errorTranslationKey: (_, fallback) => fallback,
    list: async () => ({ items: [], next: "" }),
    request: async (path, options) => {
      calls.push({ path, ...options, body: options?.body ? JSON.parse(options.body) : undefined });
      return transport.request(path, options);
    },
  };
  const state = new Function(...Object.keys(deps), script + `
    return { t, users, loading, loadError, success, search, roleFilter, statusFilter, roleOptions, statusOptions,
      filtered, editing, deleting, page, nextToken, reload, loadUsers, changePage, userRole, roleLabel, openEdit, openDelete,
      draft, quotaOnly, quotaLabel, saving, dialogError, saveUser, closeDialog, confirmName, deleteUser };
  `)(...Object.values(deps));
  state.loading.value = false;
  state.users.value = [
    { metadata: { name: "alice" }, spec: { scopes: ["ebs:user"], enabled: true, displayName: "Alice", email: "a@example.org" } },
    { metadata: { name: "bob" }, spec: { scopes: ["ebs:user"], enabled: false } },
    { metadata: { name: "carol" }, spec: { scopes: ["ebs:ops"], enabled: true } },
    { metadata: { name: "dave" }, spec: { scopes: ["ebs:ops"], enabled: false } },
  ];
  return Object.assign(state, { calls, transport, ApiError });
}

function renderPage(state) {
  const app = Vue.createSSRApp({ setup: () => state, render });
  app.component("ColumnMultiFilter", {
    props: ["options", "modelValue", "label", "allLabel"],
    setup: props => () => Vue.h("button", { "aria-label": props.label }, props.allLabel),
  });
  app.component("ModalDialog", {
    props: ["titleId", "title", "closeLabel"], emits: ["close"],
    setup: (_, { slots }) => () => slots.default?.(),
  });
  for (const name of ["AppSelect", "EmptyState", "ArrowLeft", "ArrowRight", "CircleCheckFilled", "Refresh", "Search", "WarningFilled"]) {
    app.component(name, { render: () => null });
  }
  return renderToString(app);
}

test("roles display and filter by admin, ops, user precedence rather than username", () => {
  const state = setup();
  state.users.value = [
    { metadata: { name: "administrator" }, spec: { scopes: ["ebs:user", "ebs:ops", "ebs:admin"] } },
    { metadata: { name: "operator" }, spec: { scopes: ["ebs:user", "ebs:ops"] } },
    { metadata: { name: "admin" }, spec: { scopes: ["ebs:user"] } },
  ];
  assert.deepEqual(state.roleOptions.value.map(option => option.value), ["ebs:admin", "ebs:ops", "ebs:user"]);
  assert.deepEqual(state.users.value.map(state.roleLabel), ["admin.adminUser", "admin.opsUser", "admin.regularUser"]);
  for (const [role, name] of [["ebs:admin", "administrator"], ["ebs:ops", "operator"], ["ebs:user", "admin"]]) {
    state.roleFilter.value = [role];
    assert.deepEqual(state.filtered.value.map(user => user.metadata.name), [name]);
  }
});

test("administrators can edit only quota and cannot be removed", async () => {
  const state = setup();
  const admin = { metadata: { name: "root" }, spec: { scopes: ["ebs:admin"] } };
  state.users.value.push(admin);
  const html = await renderPage(state);
  const rows = [...html.matchAll(/<tr>.*?<td class="admin-row-actions">(.*?)<\/td><\/tr>/gs)].map(match => match[1]);
  assert.equal(rows.length, 5);
  assert.equal((rows[0].match(/ disabled/g) || []).length, 1);
  for (const row of rows) assert.match(row, /common.edit/);
  for (const row of rows.slice(1)) assert.doesNotMatch(row, / disabled/);
  state.transport.request = async () => admin;
  await state.openEdit(admin);
  state.openDelete(admin);
  assert.equal(state.quotaOnly.value, true);
  const form = (await renderPage(state)).match(/<form class="project-form">([\s\S]*?)<\/form>/)[1];
  assert.match(form, /admin.projectQuota/);
  assert.match(form, /<label class="field quota-field">/);
  assert.match(form, /placeholder="admin.quotaUnlimited"/);
  assert.doesNotMatch(form, /type="checkbox"| required| disabled/);
  assert.doesNotMatch(form, /admin.displayName|admin.email|admin.role|admin.enabled/);
  assert.equal(state.deleting.value, null);
  state.openDelete(state.users.value[0]);
  assert.equal(state.deleting.value.metadata.name, "alice");
});

test("current-page rows sort admin before ops before users without mutating API order", () => {
  const state = setup();
  state.users.value.push({ metadata: { name: "root" }, spec: { scopes: ["ebs:user", "ebs:admin"] } });
  assert.deepEqual(state.filtered.value.map(user => user.metadata.name), ["root", "carol", "dave", "alice", "bob"]);
  assert.deepEqual(state.users.value.map(user => user.metadata.name), ["alice", "bob", "carol", "dave", "root"]);
});

test("user role and status filters combine with current-page search", () => {
  const state = setup();
  const names = () => state.filtered.value.map(user => user.metadata.name);
  assert.deepEqual(names(), ["carol", "dave", "alice", "bob"]);
  for (const [role, status, expected] of [
    ["ebs:user", "", ["alice", "bob"]], ["ebs:ops", "", ["carol", "dave"]],
    ["", "true", ["carol", "alice"]], ["", "false", ["dave", "bob"]],
    ["ebs:ops", "false", ["dave"]], ["ebs:user", "true", ["alice"]],
  ]) {
    state.roleFilter.value = role ? [role] : [];
    state.statusFilter.value = status ? [status] : [];
    assert.deepEqual(names(), expected);
  }
  state.search.value = "EXAMPLE.ORG";
  assert.deepEqual(names(), ["alice"]);
  state.statusFilter.value = ["false"];
  assert.deepEqual(names(), []);
  state.search.value = "";
  state.roleFilter.value = [];
  state.statusFilter.value = [];
  assert.equal(names().length, 4);
  state.roleFilter.value = ["ebs:user", "ebs:ops"];
  state.statusFilter.value = ["true", "false"];
  assert.equal(names().length, 4);
});

test("status filtering uses the same enabled default as the table", () => {
  const state = setup();
  state.users.value = [{ metadata: { name: "legacy" }, spec: { scopes: ["ebs:user"] } }];
  state.statusFilter.value = ["true"];
  assert.equal(state.filtered.value.length, 1);
  state.statusFilter.value = ["false"];
  assert.equal(state.filtered.value.length, 0);
});

test("user list keeps filters in table headers even when no rows match", async () => {
  const state = setup();
  const html = await renderPage(state);
  assert.match(html, /aria-label="admin.role"/);
  assert.match(html, /aria-label="admin.enabled"/);
  assert.match(html, /admin.allRoles/);
  assert.match(html, /admin.allStatuses/);
  const toolbar = html.match(/<div class="list-toolbar">([\s\S]*?)<\/div>/)[1];
  assert.doesNotMatch(toolbar, /admin.role|admin.enabled/);
  assert.match(html, /<th><button aria-label="admin.role"/);
  assert.match(html, /<th><button aria-label="admin.enabled"/);
  state.search.value = "no-matching-user";
  const empty = await renderPage(state);
  assert.match(empty, /<th><button aria-label="admin.role"/);
  assert.match(empty, /<td colspan="7">/);
  for (const locale of ["zh-CN", "en-US"]) {
    const messages = readFileSync(new URL(`../src/i18n/messages/${locale}.ts`, import.meta.url), "utf8");
    for (const key of ["allRoles", "allStatuses", "adminUser", "editUserQuota", "projectQuota", "quotaUnlimited", "quotaDisabled", "projectQuotaHint", "invalidProjectQuota", "userConflict"]) {
      assert.match(messages, new RegExp(`${key}: "[^"]+"`));
    }
  }
});

function editableUser(scope = "ebs:user", quota = { projects: 20 }) {
  return {
    metadata: { name: "alice", uid: "user-uid", resourceVersion: "v1:1:1" },
    spec: { scopes: [scope], enabled: true, displayName: "Alice", email: "a@example.org", quota },
  };
}

test("quota displays missing as unlimited, zero as disabled, and resets on each edit", async () => {
  const state = setup();
  for (const quota of [undefined, {}, { projects: 0 }, { projects: 20 }]) {
    const user = { ...editableUser(), spec: { quota } };
    state.transport.request = async () => user;
    await state.openEdit(user);
    assert.equal(state.draft.projects, quota?.projects ?? "");
    assert.equal(state.quotaLabel(user), quota?.projects == null ? "admin.quotaUnlimited" : quota.projects === 0 ? "admin.quotaDisabled" : "20");
  }
});

test("saves quota with version protection; administrator patches contain no profile fields", async () => {
  for (const scope of ["ebs:admin", "ebs:ops", "ebs:user"]) {
    for (const projects of [0, 20, 2147483647, null]) {
      const state = setup();
      const user = editableUser(scope);
      state.transport.request = async () => user;
      await state.openEdit(user);
      state.draft.projects = projects ?? "";
      state.draft.displayName = "Updated";
      await state.saveUser();
      assert.deepEqual(state.calls.map(call => call.method || "GET"), ["GET", "GET", "PATCH"]);
      const patch = state.calls[2];
      assert.equal(patch.headers["Content-Type"], "application/merge-patch+json");
      assert.deepEqual(patch.body.metadata, { uid: "user-uid", resourceVersion: "v1:1:1" });
      assert.deepEqual(patch.body.spec.quota, { projects });
      if (scope === "ebs:admin") assert.deepEqual(Object.keys(patch.body.spec), ["quota"]);
      else assert.deepEqual(patch.body.spec, {
        displayName: "Updated", email: "a@example.org", scopes: [scope], enabled: true, quota: { projects },
      });
      assert.equal(state.editing.value, null);
      assert.equal(state.dialogError.value, "");
    }
  }
});

test("invalid quota is rejected before sending requests and preserves the dialog", async () => {
  for (const projects of [-1, 0.5, 2147483648, "NaN", Infinity]) {
    const state = setup();
    state.editing.value = editableUser();
    state.draft.projects = projects;
    await state.saveUser();
    assert.equal(state.dialogError.value, "admin.invalidProjectQuota");
    assert.equal(state.calls.length, 0);
    assert.ok(state.editing.value);
  }
});

test("a replaced or changed user stops saving without overwriting and retains input", async () => {
  for (const metadata of [{ uid: "replacement" }, { resourceVersion: "v1:2:1" }]) {
    const state = setup();
    const user = editableUser();
    state.editing.value = user;
    state.draft.projects = 30;
    state.transport.request = async () => ({ ...user, metadata: { ...user.metadata, ...metadata } });
    await state.saveUser();
    assert.equal(state.calls.length, 1);
    assert.equal(state.dialogError.value, "admin.userConflict");
    assert.equal(state.draft.projects, 30);
    assert.ok(state.editing.value);
    assert.equal(state.saving.value, false);
  }
});

test("GET or PATCH failures preserve quota input and display conflict or save errors", async () => {
  for (const [method, status] of [["GET", 404], ["PATCH", 409], ["PATCH", 422], ["PATCH", 403]]) {
    const state = setup();
    const user = editableUser();
    state.editing.value = user;
    state.draft.projects = 30;
    state.transport.request = async (_, options) => {
      if ((options?.method || "GET") === method) throw new state.ApiError(status);
      return user;
    };
    await state.saveUser();
    assert.equal(state.dialogError.value, status === 404 || status === 409 ? "admin.userConflict" : "admin.saveUserFailed");
    assert.ok(state.editing.value);
    assert.equal(state.draft.projects, 30);
    assert.equal(state.saving.value, false);
  }
});
