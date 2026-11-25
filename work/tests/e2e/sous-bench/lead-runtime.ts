import { copyFile, mkdir, mkdtemp, realpath, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { Readable } from 'node:stream';
import { leadProjectName } from './lead-cases';
import { BenchError, type LeadGateway, type Model } from './model';
import { Api, cleanEnv, poll, type Action, type Binary, type Memory } from './runtime';
import type { Case } from './cases';

export type LeadTask = { id: string; title: string; state: string; project_id: string; thread_id: string; depends_on?: string[]; created_at: number; updated_at: number };
export type LeadMessage = { role: string; content: string; seq: number; reply_to?: number; kind?: string; error?: boolean; task_id?: string; topic_id?: string };
export type WorkResult = { state: string; summary?: string; verify_exit?: number; baseline_exit?: number; changes?: { path: string; operation: string }[] };
type Binding = { generation: number; state: string; module: string };
const finalStates = new Set(['done', 'failed', 'blocked', 'cancelled', 'interrupted', 'merged', 'discarded']);
export const isLeadTerminal = (t: LeadTask) => finalStates.has(t.state);
const launcherArg = (s: string) => `'${s.replaceAll("'", "'\"'\"'")}'`;

export class LeadWorld {
  api!: Api;
  project = '';
  main = '';
  bootMs = 0;
  private pipeID = 0;
  private p?: Bun.Subprocess<'pipe', 'pipe', 'pipe'>;
  private reader?: ReturnType<typeof createInterface>;
  private lines?: AsyncIterator<string>;
  private detach?: () => void;
  private log = '';
  private constructor(readonly dir: string) {}

  static async make(root: string, build: Binary, model: Model, gateway: LeadGateway, c: Case, cancel: AbortSignal) {
    const world = new LeadWorld(await realpath(await mkdtemp(join(root, 'case-'))));
    try { await world.start(build, model, gateway, c, cancel); return world; }
    catch (e) { await world.close(); throw e; }
  }
  private async receive(signal: AbortSignal): Promise<any> {
    signal.throwIfAborted();
    let abort!: () => void;
    const stop = new Promise<never>((_, reject) => { abort = () => reject(signal.reason); signal.addEventListener('abort', abort, { once: true }); });
    try {
      const line = await Promise.race([this.lines!.next(), stop]);
      if (line.done) throw new BenchError(this.log.includes('address already in use') ? 'lead-hub-port-busy' : 'lead-pipe-closed');
      return JSON.parse(line.value);
    } finally { signal.removeEventListener('abort', abort); }
  }
  private async command(action: string, extra: object, signal: AbortSignal) {
    const id = ++this.pipeID;
    this.p!.stdin.write(JSON.stringify({ id, action, ...extra }) + '\n');
    const r = await this.receive(signal);
    if (r.id !== id || r.error || !('data' in r)) throw new BenchError(`lead-pipe-${action}-failed`);
    return r.data;
  }
  private async start(build: Binary, model: Model, gateway: LeadGateway, c: Case, cancel: AbortSignal) {
    const start = performance.now();
    const scope = AbortSignal.any([cancel, AbortSignal.timeout(80000)]);
    const sousHome = join(this.dir, 'home'), directory = join(this.dir, 'project');
    const bin = join(this.dir, 'bin'), resources = join(this.dir, 'Resources'), runtime = join(resources, 'auto-runtime');
    for (const d of [sousHome, directory, bin, runtime]) await mkdir(d, { recursive: true, mode: 0o700 });
    await copyFile(build.hub, join(bin, 'sous'));
    // The pinned desktop assembly checks for its adjacent packaged runtime.
    // These files are only sentinels; the fixture never opens or boots them.
    for (const f of ['msb', 'libkrunfw.dylib', 'image.tar']) await writeFile(join(runtime, f), 'benchmark fixture\n', { mode: 0o600 });
    await writeFile(join(resources, 'sous-execution-agent-linux-arm64'), 'benchmark fixture\n', { mode: 0o600 });
    await writeFile(join(sousHome, 'sandbox-fixture.json'), JSON.stringify({ jobs: c.jobs ?? [], directory, output: join(sousHome, 'auto-results'), ledger: join(this.dir, 'worker.ndjson') }), { mode: 0o600 });
    await writeFile(join(bin, 'sous-sandbox'), `#!/bin/sh\nexec ${launcherArg(process.execPath)} --no-env-file ${launcherArg(join(import.meta.dir, 'sandbox-fixture.ts'))} "$@"\n`, { mode: 0o700 });
    const endpoint = gateway.attach(model);
    this.detach = endpoint.release;
    const socket = Bun.listen({ hostname: '127.0.0.1', port: 0, socket: { data() {} } });
    const { port } = socket;
    socket.stop();
    const listen = `127.0.0.1:${port}`;
    const origin = `http://localhost:${port}`;
    this.p = Bun.spawn([join(bin, 'sous'), 'hub', '--agent', 'lead', '--app-managed', '--desktop-native-auth', '--desktop-agent-switch', '--desktop-auto-work', '--home', sousHome, '--listen', listen], {
      cwd: this.dir, env: { ...cleanEnv, HOME: sousHome, SOUS_HOME: sousHome, XDG_CONFIG_HOME: sousHome, TMPDIR: this.dir }, stdin: 'pipe', stdout: 'pipe', stderr: 'pipe',
    });
    void (async () => {
      for await (const b of this.p!.stderr) this.log = (this.log + new TextDecoder().decode(b)).slice(-4096);
    })().catch(() => {});
    this.reader = createInterface({ input: Readable.fromWeb(this.p.stdout as any) });
    this.lines = this.reader[Symbol.asyncIterator]();
    const ready = await this.receive(scope);
    if (ready.origin !== origin || ready.desktop_auth !== 1 || ready.auto_work !== 1) throw new BenchError('lead-invalid-readiness');
    this.api = new Api(origin, scope, origin);
    const health = await this.api.call<{ version: string; status: string }>('/healthz');
    if (health.version !== build.label || health.status !== 'ok') throw new BenchError('invalid-hub-build-label');
    const grant = await this.command('desktop-login', { outcome: 'native' }, scope);
    await this.api.post('/auth/desktop', { grant });
    const binding = (await this.api.get<{ supervisor: Binding }>('/capabilities')).supervisor;
    await this.api.call('/api/v1/supervisor/model', 'PUT', { generation: binding.generation, kind: 'openai-chat', model: model.cfg.model, base_url: endpoint.url, api_key: 'benchmark-loopback-not-a-secret' });
    const caps = await this.api.get<{ local_auto_work: boolean; supervisor: Binding }>('/capabilities');
    if (caps.supervisor.module !== 'lead' || caps.supervisor.state !== 'configured' || !caps.local_auto_work) throw new BenchError('lead-capability-mismatch');
    await this.api.call('/api/v1/helpers', 'PUT', { default: 'codex', network: 'limited', auto_merge: false });
    this.project = (await this.api.post<{ id: string }>('/projects', { name: leadProjectName })).id;
    await this.command('auto-bind', { project: this.project, directory }, scope);
    const bound = await this.api.get<{ ready: boolean; enabled: boolean }>(`/projects/${this.project}/auto-work`);
    if (!bound.ready || !bound.enabled) throw new BenchError('lead-project-not-ready');
    const { threads } = await this.api.get<{ threads: { id: string; kind: string }[] }>('/threads');
    this.main = threads.find(t => t.kind === 'main')?.id ?? '';
    if (!this.main) throw new BenchError('lead-main-thread-missing');
    this.bootMs = Math.round(performance.now() - start);
    this.api.signal = undefined;
  }
  async close() {
    try {
      if (this.p) {
        this.p.stdin.end();
        await Promise.race([this.p.exited, Bun.sleep(1500)]);
        if (this.p.exitCode === null) { this.p.kill('SIGKILL'); await this.p.exited; }
      }
    } finally {
      this.reader?.close();
      this.detach?.();
      await rm(this.dir, { recursive: true, force: true });
    }
  }
  threadsNew() { return this.api.post<{ id: string }>('/threads', { title: 'Benchmark follow-up' }); }
  async tasks() { return (await this.api.get<{ tasks: LeadTask[] }>('/auto-tasks')).tasks; }
  async memories() { return (await this.api.get<{ memories: Memory[] }>('/memories')).memories ?? []; }
  async messages(thread: string) { return (await this.api.get<{ messages: LeadMessage[] }>(`/threads/${thread}/messages?limit=200`)).messages ?? []; }
  async actions(): Promise<Action[]> {
    const raw = await Bun.file(join(this.dir, 'worker.ndjson')).text().catch(e => { if (e.code === 'ENOENT') return ''; throw e; });
    return raw.trim().split('\n').filter(Boolean).map(s => JSON.parse(s));
  }
  async result(task: LeadTask) { return (await this.api.get<{ work: WorkResult | null }>(`/tasks/${task.id}/auto-work`)).work; }
  async say(thread: string, content: string, topic: string | undefined, signal: AbortSignal) {
    const at = Date.now(), start = performance.now();
    const sent = await this.api.post<{ seq: number; topic_id?: string }>(`/threads/${thread}/messages`, { content, ...(topic ? { topic_id: topic } : {}) });
    if (!sent.seq) throw new BenchError('invalid-chat-contract');
    const fact = await poll(signal, async () => {
      const messages = await this.messages(thread);
      const answersTurn = (m: LeadMessage) => m.role === 'assistant' && (m.reply_to === sent.seq || m.topic_id === sent.topic_id && (m.reply_to ?? 0) > sent.seq);
      const answer = messages.find(m => answersTurn(m) && (!m.kind || m.kind === 'silent'));
      if (answer) return { answer, ask: messages.filter(m => answersTurn(m) && m.kind === 'ask' && m.seq < answer.seq) };
    }, 100);
    return { ...fact, sent, at, ms: Math.round(performance.now() - start) };
  }
  async settle(thread: string, tasks: LeadTask[], signal: AbortSignal) {
    const ids = tasks.filter(t => t.thread_id === thread && t.state !== 'blocked' && t.state !== 'interrupted').map(t => t.id);
    return poll(signal, async () => {
      const messages = await this.messages(thread);
      const triggers = messages.filter(m => m.kind === 'trigger');
      if (!ids.every(id => triggers.some(m => m.task_id === id))) return;
      if (!triggers.every(t => messages.some(m => m.role === 'assistant' && (!m.kind || m.kind === 'silent') && m.topic_id === t.topic_id && (m.reply_to ?? 0) >= t.seq))) return;
      return messages;
    }, 100);
  }
}
