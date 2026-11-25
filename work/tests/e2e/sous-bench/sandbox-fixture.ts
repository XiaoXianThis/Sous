// Deterministic helper at the sous-sandbox process boundary. It never executes
// the model's verification command or reads/writes the granted project.
import assert from 'node:assert/strict';
import { appendFileSync, mkdirSync, realpathSync, statSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import type { Job } from './cases';
import { leadAssignment, leadArtifact } from './lead-cases';

const config: { jobs: Job[]; directory: string; output: string; ledger: string } = await Bun.file('sandbox-fixture.json').json();
const [cmd, action] = process.argv.slice(2);
const arg = (name: string) => process.argv[process.argv.indexOf(name, 3) + 1];
const send = (value: unknown) => console.log(JSON.stringify(value));
const identity = () => {
  const { dev, ino } = statSync(config.directory, { bigint: true });
  return `${dev}:${ino}:0:0`;
};
if (cmd === 'identify') {
  assert.equal(realpathSync(action!), config.directory);
  send(identity());
} else if (cmd === 'ws') {
  assert.ok(action === 'status' || action === 'stop');
  send({ installed: ['codex'] });
} else if (cmd === 'auto-agent') {
  const at = Date.now();
  assert.equal(arg('--source'), config.directory);
  assert.equal(arg('--source-identity'), identity());
  assert.equal(arg('--output'), config.output);
  const reader = createInterface({ input: process.stdin });
  const lines = reader[Symbol.asyncIterator]();
  const start = JSON.parse((await lines.next()).value as string);
  const { job } = leadAssignment(config.jobs, start.goal);
  const missing = job?.needs.filter(value => !start.goal.toLowerCase().includes(value.toLowerCase())) ?? [];
  const failure = !job ? 'unrecognized-assignment' : missing.length ? 'missing-constraint' : start.helper !== 'codex' || start.source !== 'sous' || start.key ? 'wrong-helper' : job.fail;
  const artifact = failure ? null : { key: job!.key, values: job!.needs, node: 'local' };
  const data = artifact ? leadArtifact(job!) : null;
  appendFileSync(config.ledger, JSON.stringify({ key: job?.key ?? null, node: 'local', missing, failure: failure ?? null, artifact, at }) + '\n');
  send({ kind: 'phase', phase: 'execute' });
  // AutoWork requires a relay turn before it accepts a result. This model
  // catalogue request is served locally by AutoWork, with no inference.
  send({ kind: 'http', request: { kind: 'http', path: '/v1/models' } });
  const reply = JSON.parse((await lines.next()).value as string);
  assert.equal(reply.http?.status, 200);
  assert.equal(JSON.parse(reply.http.body).data[0].id, start.model);
  reader.close();
  process.stdin.pause();

  send({ kind: 'phase', phase: 'verify' });
  const name = 'sous-result-' + crypto.getRandomValues(new Uint8Array(12)).reduce((s, n) => s + 'abcdefghijklmnopqrstuvwxyz23456789'[n % 34], '');
  const result = join(config.output, name);
  mkdirSync(result, { mode: 0o700 });
  const file = 'change-0001-after';
  if (data) writeFileSync(join(result, file), data.text, { flag: 'wx', mode: 0o600 });
  const changes = data ? [{ path: data.path, operation: 'add', after_sha256: new Bun.CryptoHasher('sha256').update(data.text).digest('hex'), after_artifact: file }] : [];
  const exit = failure ? 1 : 0;
  writeFileSync(join(result, 'manifest.json'), JSON.stringify({ version: 1, run_id: name, exit_code: exit, imported_files: 0, excluded_entries: 0, changes }), { flag: 'wx', mode: 0o600 });
  send({ kind: 'result', result: { directory: name, summary: failure ?? `已写入 ${data!.path}（${job!.key}）。`, baseline_exit: 1, verify_exit: exit, changes: changes.length } });
} else throw new Error('unsupported sandbox fixture command');
