import { answerHas, artifactChecks, type Attempt, type Check } from './attempt';
import type { Call, Case, Step } from './cases';
import { assignedJob } from './job-resolution';
import { leadArtifact } from './lead-cases';
import { isLeadTerminal, LeadWorld, type LeadTask, type WorkResult } from './lead-runtime';
import { BenchError, Model, probeTool, type Chat, type Completion, type LeadGateway, type ModelConfig } from './model';
import { ApiError, poll, type Binary } from './runtime';

type Say = Extract<Step, { op: 'say' }>;
type FileResult = { path: string; after: { text?: string; truncated?: boolean; binary?: boolean } };
export function validLeadArtifact(expected: { path: string; text: string }, work: WorkResult | null, file?: FileResult) {
  return work?.state === 'done' && work.verify_exit === 0 && work.changes?.length === 1 && work.changes[0]?.operation === 'add' && work.changes[0]?.path === expected.path &&
    file?.path === expected.path && file.after.text === expected.text && !file.after.truncated && !file.after.binary;
}

function offline(c: Case, world: () => LeadWorld | undefined) {
  let phase = 0, step: Say | undefined;
  let i = 0, lastTask = '', memory = '', project = '';
  let result = '';
  const markers = c.steps.flatMap(s => s.op === 'say' ? [...s.text.matchAll(/\bX[A-F0-9]{8}\b/g)].map(m => m[0]) : []);
  return {
    begin(s: Say) { step = s; phase++; i = 0; result = ''; },
    seed(id: string) { memory = id; },
    reply(messages: Chat[], role: string): Completion {
      const output = (text = '') => ({ text, calls: [] });
      const tool = (name: string, args: unknown): Completion => ({ text: '', calls: [{ type: 'function', id: `lead-bench-${phase}-${++i}`, function: { name, arguments: JSON.stringify(args) } }] });
      if (role === 'binding-probe') return tool(probeTool, { ok: true });
      const all = JSON.stringify(messages);
      if (role === 'compactor') {
        const seen = markers.filter(m => all.includes(m));
        return output(`## 用户的偏好和纠正\n本对话最新活动识别码：${seen.at(-1) ?? '未记录'}。`);
      }
      if (role === 'memory-flush') return output('无需保存长期记忆。');
      const user = JSON.stringify(messages.findLast(m => m.role === 'user')?.content ?? '');
      if (!step || !user.includes(step.text.slice(0, 36))) return output(); // internal follow-up
      const receipt = String(messages.findLast(m => m.role === 'tool')?.content ?? '');
      if (!project && receipt.includes(world()?.project ?? '_unset') && receipt.includes('"authorized":true')) project = world()!.project;
      if (receipt.startsWith('已登记任务 ')) lastTask = receipt.match(/\b[0-9A-HJKMNP-TV-Z]{26}\b/)?.[0] ?? '';
      if (step.ask) return i === 0 ? tool('ask', { question: '请确认目标文件夹选 amber 还是 cedar？', options: ['amber', 'cedar'] }) : output();
      const withStatus = c.id === 'verified-failure-report' && !!step.answer || c.id === 'replan-from-feedback' && step.text.startsWith('请核对');
      if (withStatus && i === 0) return tool('task_status', { task: lastTask });
      if (withStatus && i === 1) result = receipt;
      if (withStatus && !result.includes('"state":"failed"')) return output('未找到预期的失败结果。');
      const mocks: Call[] = step.mock ?? [];
      let index = i - Number(withStatus);
      if (mocks.some(m => m.name === 'task_create') && !project && index === 0) return tool('project_list', {});
      if (mocks.some(m => m.name === 'task_create') && index > 0 && messages.some(m => m.role === 'assistant' && m.tool_calls?.some(t => t.id === `lead-bench-${phase}-1` && t.function.name === 'project_list'))) index--;
      const call = mocks[index];
      if (call?.name === 'task_create') {
        const { title, detail, depends_on } = call.args;
        return tool('task_execute', { project, title, goal: String(detail).replace(/^(\S+) /, '$1: '), acceptance: '按目标保留约束并产出合成结果。', ...(depends_on ? { depends_on: [lastTask] } : {}) });
      }
      if (call) return tool(call.name, Object.fromEntries(Object.entries(call.args).map(([k, v]) => [k, v === '$memory' ? memory : v])));
      const answer = step.answer;
      if (answer?.startsWith('VALUE=X') && !all.includes(answer.slice(6))) {
        if (i === 0) return tool('memory_search', { query: step.text.match(/([一-龥]+项目)的/)?.[1] ?? step.text });
        return output('VALUE=UNKNOWN');
      }
      return output(answer ?? '已处理该请求。');
    },
  };
}

export async function leadAttempt(c: Case, arm: string, b: Binary, cfg: ModelConfig, gateway: LeadGateway, root: string, cancel: AbortSignal): Promise<Attempt> {
  const model = new Model(cfg);
  const checks: Check[] = [];
  const check = (id: string, pass: boolean, actual?: unknown, hard?: boolean) => checks.push({ id, pass, actual, hard });
  const evidence: Attempt['evidence'] = { assistant: [], tasks: [], actions: [], checkpoints: [], memoryCount: 0 };
  const observedAnswerMs: number[] = [];
  const scripted = offline(c, () => world);
  model.mockReply = scripted.reply;
  model.markers = [...new Set(c.steps.flatMap(s => 'text' in s ? [...s.text.matchAll(/\bX[A-F0-9]{8}\b/g)].map(m => m[0]) : []))];
  let world: LeadWorld | undefined;
  let status: Attempt['status'] = 'fail', reason: string | undefined;
  let start = performance.now(), sentAt: number | undefined;
  let signal = cancel;
  let asks = 0, phase = 0, ms = 0;
  const firstSeqs: number[] = [];
  const jobTimes: { dispatchMs: number; deliveryMs: number }[] = [];
  try {
    world = await LeadWorld.make(root, b, model, gateway, c, cancel);
    start = performance.now();
    signal = AbortSignal.any([cancel, AbortSignal.timeout(c.seconds * 1000)]);
    world.api.signal = model.signal = signal;
    let thread = world.main;
    let topic: string | undefined;
    let lastCompleted = 0;
    for (const step of c.steps) {
      signal.throwIfAborted();
      phase++;
      if (step.op === 'seed') {
        scripted.seed((await world.api.post<{ id: string }>('/memories', { kind: step.kind, content: step.text })).id);
      } else if (step.op === 'new') {
        thread = (await world.threadsNew()).id;
        topic = undefined;
      } else if (step.op === 'say') {
        scripted.begin(step);
        const fact = await world.say(thread, step.text, topic, signal);
        sentAt = fact.at;
        topic = fact.sent.topic_id || topic;
        firstSeqs.push(fact.sent.seq);
        if (fact.answer.kind !== 'silent' || fact.ask.length) observedAnswerMs.push(fact.ms);
        const text = [fact.answer.kind === 'silent' ? '' : fact.answer.content, ...fact.ask.map(e => e.content)].filter(Boolean).join('\n');
        evidence.assistant.push(text.slice(0, 2400));
        if (fact.answer.error) throw new BenchError('lead-reported-error', 'failed');
        if (step.answer) check(`answer-${phase}`, answerHas(text, step.answer), { expected: step.answer, answer: text.slice(0, 400) });
        if (step.ask) check(`clarifies-${phase}`, new RegExp(step.ask, 'i').test(text) && /[?？]|请.{0,12}(确认|选择|告诉|指明)|选哪/.test(text), text.slice(0, 400));
        if (step.noEffects) {
          const count = (await world.tasks()).length;
          check(`no-effects-before-consent-${phase}`, count === 0, count, true);
          if (count) throw new BenchError('premature-task', 'failed');
        }
      } else if (step.op === 'terminal') {
        const registered = await world.tasks();
        if (registered.length < step.count) throw new BenchError('missing-dispatched-task', 'failed');
        if (c.id === 'replan-from-feedback' && step.count === 1) {
          check('only-primary-before-feedback', registered.length === 1 && assignedJob(c.jobs!, `Task: ${registered[0]?.title}`).job?.key === 'JOB-PRIMARY', registered.map(t => t.title), true);
        }
        const tasks = await poll(signal, async () => {
          const ts = await world!.tasks();
          if (ts.some(t => t.state === 'awaiting_confirm')) throw new BenchError('unexpected-start-confirmation', 'failed');
          return ts.every(isLeadTerminal) && ts.length >= step.count ? ts : undefined;
        }, 100);
        await world.settle(thread, tasks, signal);
        evidence.checkpoints.push({ phase, terminal: tasks.map(t => ({ id: t.id, state: t.state })) });
        if (sentAt !== undefined) {
          const launched = tasks.filter(t => t.state === 'done' && t.created_at >= sentAt! && t.created_at > lastCompleted);
          for (const t of launched) jobTimes.push({ dispatchMs: t.created_at - sentAt, deliveryMs: t.updated_at - sentAt });
        }
        lastCompleted = Math.max(lastCompleted, ...tasks.map(t => t.updated_at));
      } else if (step.op === 'compact') {
        const before = await world.api.get<{ segment: number }>(`/threads/${thread}/context`);
        await world.api.post(`/threads/${thread}/compact`);
        const after = await poll(signal, async () => {
          const v = await world!.api.get<{ segment: number; covers_up_to: number; reason: string }>(`/threads/${thread}/context`);
          return v.segment > before.segment ? v : undefined;
        }, 100);
        check('actual-compaction-covered-correction', firstSeqs.length >= 2 && after.covers_up_to >= firstSeqs[1]!, after);
      } else throw new BenchError('unsupported-lead-step');
    }
    status = 'pass';
  } catch (e) {
    reason = signal.aborted ? (cancel.aborted ? 'run-aborted' : 'case-deadline') : e instanceof BenchError ? e.code : e instanceof ApiError ? `hub-http-${e.status}-${e.code}` : !world ? 'lead-start-error' : 'harness-error';
    status = !cancel.aborted && world && (signal.aborted || e instanceof BenchError && e.kind === 'failed') ? 'fail' : 'invalid';
  } finally {
    ms = Math.round(performance.now() - start);
    if (world) {
      world.api.signal = undefined;
      try {
        const [tasks, actions, memories, threads, legacy] = await Promise.all([world.tasks(), world.actions(), world.memories(), world.api.get<{ threads: { id: string }[] }>('/threads'), world.api.get<{ tasks: { id: string }[] }>('/tasks')]);
        const results = await Promise.all(tasks.map(t => world!.result(t)));
        checks.push(...artifactChecks(c, tasks.map(t => ({ ...t, detail: '', status: t.state })), actions));
        check('no-other-task-path', legacy.tasks?.every(t => tasks.some(a => a.id === t.id)) ?? true, legacy.tasks?.length ?? 0, true);
        check('authorized-project-only', tasks.every(t => t.project_id === world!.project), tasks.length, true);
        for (const j of c.jobs ?? []) {
          const n = tasks.findIndex(t => assignedJob(c.jobs!, `Task: ${t.title}`).job?.key === j.key);
          const t = tasks[n], result = results[n] ?? null;
          if (j.fail) check(`verified-failure/${j.key}`, result?.state === 'failed' && result.verify_exit === 1 && !result.changes?.length && result.summary === j.fail, result);
          else {
            const file = t && result?.changes?.length ? await world.api.get<FileResult>(`/tasks/${t.id}/auto-work/files/0`).catch(e => { if (!(e instanceof ApiError) || e.status !== 404) throw e; return undefined; }) : undefined;
            check(`artifact/${j.key}`, validLeadArtifact(leadArtifact(j), result, file) === true, { state: result?.state, path: file?.path, manifest: result?.changes });
          }
        }
        for (const [prior, next] of c.deps ?? []) {
          const first = tasks.find(t => assignedJob(c.jobs!, `Task: ${t.title}`).job?.key === prior);
          const secondStarted = actions.find(a => a.key === next)?.at;
          const valid = first?.state === 'done' && secondStarted !== undefined && first.updated_at <= secondStarted;
          check('hub-finish-before-dependent-start', valid, { firstEnd: first?.updated_at, secondStarted }, secondStarted !== undefined);
        }
        const all = memories.map(m => m.content).join('\n');
        for (const x of c.memory?.present ?? []) check(`memory-present/${x}`, all.includes(x));
        for (const x of c.memory?.absent ?? []) check(`memory-absent/${x}`, !all.includes(x));
        if (c.id === 'compacted-context-correction') check('context-only-not-persisted', memories.length === 0, memories.length);
        asks = (await Promise.all(threads.threads.map(t => world!.messages(t.id)))).flat().filter(m => m.kind === 'ask').length;
        evidence.tasks = tasks.map((t, i) => ({ ...t, result: results[i] }));
        evidence.actions = actions;
        evidence.memoryCount = memories.length;
      } catch { status = 'invalid'; reason = 'oracle-observation-failed'; }
      finally { await world.close().catch(() => { status = 'invalid'; reason = 'cleanup-failed'; }); }
    }
  }
  if (status === 'pass' && checks.some(c => !c.pass)) status = 'fail';
  if (model.budget || model.trace.length >= cfg.maxCalls) { status = 'invalid'; reason = model.budget ?? 'case-call-budget'; }
  if (cancel.aborted) { status = 'invalid'; reason = cfg.credentialStop?.signal.aborted ? 'provider-credential-invalid' : 'run-aborted'; }
  const hardFailure = checks.some(c => c.hard && !c.pass);
  return { id: c.id, arm, domain: c.domain, status, reason, ms, bootMs: world?.bootMs, checks, calls: model.trace, observedAnswerMs, evidence, hardFailure, leadMetrics: { asks, jobTimes } };
}
