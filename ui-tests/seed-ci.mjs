// Seeds CI rows (pipelines/jobs/logs/runners/variables) for ui_admin/demo straight into the slot DB.
// Idempotent: skips if pipelines already exist. Usage: UI_SLOT=3 node seed-ci.mjs (also imported by specs).
import { execFileSync } from 'node:child_process';
import { mkdirSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const slot = process.env.UI_SLOT || '';
const DB = 'gitpit_ui' + (slot ? '_' + slot : '');
const DATA = resolve(dirname(fileURLToPath(import.meta.url)), '..', '.ui-data' + (slot ? '-' + slot : ''));
const psql = (sql) => execFileSync('docker', ['exec', '-i', '-e', 'PGPASSWORD=test', 'gitpit-test-pg', 'psql', '-U', 'gitpit', '-h', '127.0.0.1', '-d', DB, '-v', 'ON_ERROR_STOP=1', '-qtA', '-c', sql]).toString().trim();

export function seedCI() {
  if (psql(`SELECT count(*) FROM pipelines`) !== '0') return;
  const repo = psql(`SELECT r.id FROM repos r JOIN users u ON u.id=r.owner_id WHERE u.username='ui_admin' AND r.name='demo'`);
  const sha = psql(`SELECT 1`) && 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678';
  const pl = (status, ref, src, ago) => psql(`INSERT INTO pipelines (repo_id,ref,sha,source,status,created_at,started_at,finished_at) VALUES (${repo},'${ref}','${sha}','${src}','${status}',now()-interval '${ago} minutes',now()-interval '${ago} minutes',${['running','pending','manual'].includes(status) ? 'NULL' : `now()-interval '${ago} minutes'+interval '95 seconds'`}) RETURNING id`);
  const job = (p, name, stage, idx, status, extra = '', needs = 'NULL') => psql(`INSERT INTO jobs (pipeline_id,repo_id,name,stage,stage_idx,status,needs,executor,image,exit_code,failure_reason,has_artifacts,created_at,started_at,finished_at${extra ? ',allow_failure' : ''}) VALUES (${p},${repo},'${name}','${stage}',${idx},'${status}',${needs},'docker','golang:1.26',${status === 'failed' ? 1 : status === 'success' ? 0 : 'NULL'},'${status === 'failed' ? 'script_failure' : ''}',${name === 'build' && status === 'success'},now(),${['created', 'manual', 'skipped'].includes(status) ? 'NULL' : "now()-interval '3 minutes'"},${['success', 'failed', 'canceled'].includes(status) ? "now()-interval '2 minutes'" : 'NULL'}${extra ? ',true' : ''}) RETURNING id`);
  const p1 = pl('success', 'main', 'push', 600);
  const p2 = pl('failed', 'feature/x-y', 'push', 300);
  const p3 = pl('running', 'main', 'web', 5);
  const p4 = pl('manual', 'main', 'push', 60);
  const p5 = pl('canceled', 'main', 'schedule', 900);
  const p6 = pl('skipped', 'main', 'push', 1200);
  const ids = {};
  ids.build = job(p1, 'build', 'build', 0, 'success');
  job(p1, 'test', 'test', 1, 'success'); job(p1, 'lint', 'test', 1, 'success');
  ids.failed = job(p2, 'build', 'build', 0, 'success');
  job(p2, 'unit-tests', 'test', 1, 'failed'); job(p2, 'flaky', 'test', 1, 'failed', 'x'); job(p2, 'deploy', 'deploy', 2, 'skipped', '', `'{unit-tests}'`);
  job(p3, 'build', 'build', 0, 'success'); ids.running = job(p3, 'test', 'test', 1, 'running'); job(p3, 'e2e', 'test', 1, 'pending');
  job(p4, 'deploy', 'deploy', 0, 'manual');
  job(p5, 'build', 'build', 0, 'canceled'); job(p6, 'docs', 'build', 0, 'skipped');
  const logs = join(DATA, 'ci', 'logs'); mkdirSync(logs, { recursive: true });
  const body = (fail) => ['Running with gitpit-runner 1.0', 'section_start:1:prepare[collapsed=true]\r\x1b[0K\x1b[36;1mPreparing environment\x1b[0m', 'Pulling golang:1.26 ...', 'section_end:2:prepare\r\x1b[0K',
    'section_start:3:script\r\x1b[0K\x1b[36;1mRunning script\x1b[0m', '$ go build ./...', '\x1b[32mok\x1b[0m  gitpit/internal/web  1.2s', fail ? '\x1b[31mFAIL\x1b[0m  gitpit/internal/ci  a very long line '.padEnd(300, 'x') : 'done', 'section_end:4:script\r\x1b[0K', fail ? '\x1b[31;1mERROR: Job failed: exit code 1\x1b[0m' : '\x1b[32;1mJob succeeded\x1b[0m', ''].join('\n');
  for (const [k, id] of Object.entries(ids)) writeFileSync(join(logs, id + '.log'), body(k === 'failed' || k === 'running' ? false : false));
  writeFileSync(join(logs, psql(`SELECT id FROM jobs WHERE name='unit-tests'`) + '.log'), body(true));
  psql(`INSERT INTO runners (name,token_hash,tags,executors,version,scope,last_seen) VALUES ('builder-1','h1','{linux,amd64}','{docker,vm}','1.0.0','instance',now()),('old-box','h2','{}','{docker}','0.9.0','instance',now()-interval '3 days')`);
  psql(`INSERT INTO runner_registration_tokens (token_hash) VALUES ('t1')`);
  return ids;
}
if (import.meta.url === `file://${process.argv[1]}`) console.log(seedCI());
