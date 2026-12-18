import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import ts from "typescript";

const source = readFileSync(new URL("../src/api.ts", import.meta.url), "utf8");
const js = ts.transpileModule(source, { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext } }).outputText;
const api = await import("data:text/javascript;base64," + Buffer.from(js).toString("base64"));

test("Ownership errors distinguish owner protection and quota from generic permission denials", async t => {
  const fetch = globalThis.fetch;
  const storage = globalThis.sessionStorage;
  t.after(() => { globalThis.fetch = fetch; globalThis.sessionStorage = storage; });
  globalThis.sessionStorage = { getItem: () => "" };
  for (const [reason, key] of [["LastProjectOwner", "errors.lastProjectOwner"], ["ProjectQuotaExceeded", "errors.projectQuotaExceeded"], ["Forbidden", "errors.forbidden"]]) {
    globalThis.fetch = async () => new Response(JSON.stringify({ details: { causes: [{ reason }] } }), { status: 403 });
    await assert.rejects(api.request("/projects/team"), { translationKey: key });
  }
});

test("API errors preserve structured conflict causes and server details without changing generic translations", async t => {
  const fetch = globalThis.fetch;
  const storage = globalThis.sessionStorage;
  t.after(() => { globalThis.fetch = fetch; globalThis.sessionStorage = storage; });
  globalThis.sessionStorage = { getItem: () => "" };
  for (const body of [
    { reason: "Conflict", message: "build dependent references this baseline", details: { causes: [{ reason: "BuildDependency" }] } },
    { reason: "Conflict", message: 123, details: { causes: [null, {}, { reason: 1 }] } },
  ]) {
    globalThis.fetch = async () => new Response(JSON.stringify(body), { status: 409 });
    await assert.rejects(api.request("/builds/build"), error => {
      assert.equal(error.translationKey, "errors.conflict");
      assert.equal(error.serverMessage, typeof body.message === "string" ? body.message : undefined);
      assert.deepEqual(error.causes, typeof body.message === "string" ? ["BuildDependency"] : []);
      return true;
    });
  }
});
