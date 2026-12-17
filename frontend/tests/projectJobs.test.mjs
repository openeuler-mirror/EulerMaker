import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';
import { compile } from '@vue/compiler-dom';
import * as Vue from 'vue';
import { renderToString } from '@vue/server-renderer';

const paths = readFileSync(new URL('../src/components/artifactPaths.ts', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(paths, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } });
const { jobArtifactPath } = await import('data:text/javascript;base64,' + Buffer.from(outputText).toString('base64'));

const source = readFileSync(new URL('../src/components/ProjectJobs.vue', import.meta.url), 'utf8');
const template = source.match(/<a\s[^>]*:download=[^>]*>[\s\S]*?<\/a>/)?.[0];
assert.ok(template);
const render = new Function('Vue', compile(template, { mode: 'function', prefixIdentifiers: true }).code)(Vue);
const messages = Object.fromEntries(['zh-CN', 'en-US'].map(locale => {
  const text = readFileSync(new URL(`../src/i18n/messages/${locale}.ts`, import.meta.url), 'utf8');
  const jobLog = text.match(/jobLog: (\{[\s\S]*?\n  \}),/)[1];
  return [locale, { jobLog: new Function(`return (${jobLog});`)() }];
}));

test('job actions offer a full log download in both languages for running and finished jobs', async () => {
  for (const locale of ['zh-CN', 'en-US']) {
    for (const phase of ['Pending', 'Running', 'Succeeded', 'Failed', 'Aborted']) {
      const html = await renderToString(Vue.createSSRApp({
        setup: () => ({
          jobArtifactPath, project: 'project #1', job: { metadata: { name: 'job+1' }, status: { phase } },
          canAbort: false,
          t: key => key.split('.').reduce((value, part) => value[part], messages[locale]),
        }),
        render,
      }));
      assert.ok(html.includes('href="/artifacts/v1/projects/project%20%231/jobs/job%2B1/logs/content"'));
      assert.ok(html.includes('download="job+1.log"'));
      assert.ok(html.includes(messages[locale].jobLog.download));
      assert.ok(html.includes(messages[locale].jobLog.downloadHint));
    }
  }
});

test('log downloads use the recorded instance and reject unsupported paths', async () => {
  for (const [instance, prefix] of [['default', ''], ['', ''], ['art-01', '/art-01'], [' art-02 ', '/art-02'],
    ['art-02/../art-01', null], ['//other.example', null], ['art-02?x', null]]) {
    const job = { metadata: { name: 'task', annotations: { 'ebs.io/artifacts': instance } } };
    const html = await renderToString(Vue.createSSRApp({
      setup: () => ({ jobArtifactPath, project: 'demo', job, t: key => key }), render,
    }));
    if (prefix === null) assert.equal(html.includes('<a '), false, instance);
    else assert.ok(html.includes(`href="${prefix}/artifacts/v1/projects/demo/jobs/task/logs/content"`), instance);
  }
  assert.equal(jobArtifactPath('demo', {}), '');
});
