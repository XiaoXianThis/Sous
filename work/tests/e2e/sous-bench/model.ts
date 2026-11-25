import type { Call } from './cases';

export class BenchError extends Error {
  constructor(public code: string, public kind: 'invalid' | 'failed' = 'invalid') { super(code); }
}
export type Chat = { role: string; content?: unknown; tool_calls?: ChatCall[]; tool_call_id?: string };
export type ChatCall = { id: string; type: 'function'; function: { name: string; arguments: string } };
type Tool = { type: 'function'; function: { name: string; description: string; parameters: unknown } };
const string = { type: 'string' };
function tool(name: string, description: string, properties: Record<string, unknown>, required: string[] = []): Tool {
  return { type: 'function', function: { name, description, parameters: { type: 'object', properties, required } } };
}
// Identical wire-level user tools for the compared arms; physical task state is in each real Hub.
export const tools = [
  tool('task_create', '登记任务。dispatch 默认 true；仅登记而不执行时显式传 false。工作位置仅支持 scratch。detail 写清目标、限制和验收。使用依赖任务 ID 保证顺序。', {
    title: string, detail: string, place: { type: 'string', enum: ['scratch'] }, dispatch: { type: 'boolean' }, machine: string,
    review: { type: 'string', enum: ['none', 'user'] }, depends_on: { type: 'array', items: string },
  }, ['title', 'detail', 'place']),
  tool('task_list', '列出任务与当前状态，可按状态过滤。', { status: { type: 'array', items: string } }),
  tool('task_result', '读取指定任务的执行结果和证据，不要把排队或失败当成完成。', { task: string, part: { type: 'string', enum: ['summary'] } }, ['task', 'part']),
  tool('memory_save', '写入长期记忆。修改现有记忆时传原 id，避免产生旧值冲突。只写长期有效的约定。', { id: string, content: string, kind: { type: 'string', enum: ['profile', 'project', 'lesson', 'note'] } }, ['content', 'kind']),
  tool('memory_search', '按项目名或关键词检索长期记忆。', { query: string }, ['query']),
  tool('memory_forget', '按 id 删除一条过期或不正确的长期记忆。', { id: string }, ['id']),
];
export const toolNames = new Set(tools.map(t => t.function.name));
export const schema = (names?: Tool[]) => names === undefined ? tools : tools.filter(x => names.some(y => y.function.name === x.function.name));
export function permitted(call: Call): boolean {
  const a = call.args;
  if (!a || typeof a !== 'object' || Array.isArray(a)) return false;
  const t = tools.find(t => t.function.name === call.name);
  if (!t) return false;
  const def = t.function.parameters as { properties: Record<string, any>; required: string[] };
  if (Object.keys(a).some(k => !(k in def.properties)) || def.required.some(k => !(k in a))) return false;
  return Object.entries(a).every(([k, v]) => {
    const p = def.properties[k];
    return (p.type === 'array' ? Array.isArray(v) && v.every(x => typeof x === 'string') : typeof v === p.type) && (!p.enum || p.enum.includes(v));
  });
}
export function decodeCall(c: ChatCall): Call {
  try { return { name: c.function.name, args: JSON.parse(c.function.arguments) }; }
  catch { return { name: c.function.name, args: null as any }; }
}

export type Exchange = {
  role: string; seq: number; ms: number; status: number; firstDataMs?: number; firstContentMs?: number; model?: string;
  input?: number; output?: number; cached?: number; responseBytes?: number;
  fixtureMarkersInInput?: string[]; tools?: string[]; rejected?: string[]; error?: string;
};
export type ModelConfig = { endpoint: string; model: string; key: string; effort?: string; output: number; maxCalls: number; total: { calls: number; cap: number }; mock: boolean; credentialStop?: AbortController };
export type Completion = { text: string; calls: ChatCall[]; finish?: string };

export function readSSE(raw: string): { text: string; calls: ChatCall[]; finish?: string; model?: string; usage?: any; done: boolean } {
  let text = '', finish: string | undefined, model: string | undefined, usage: any, done = false;
  const calls = new Map<number, ChatCall>();
  for (const event of raw.split(/\r?\n\r?\n/)) {
    const data = event.split(/\r?\n/).filter(s => s.startsWith('data:')).map(s => s.slice(5).trimStart()).join('\n');
    if (!data) continue;
    if (data === '[DONE]') { done = true; break; }
    const v = JSON.parse(data);
    if (v.error) throw new BenchError('provider-stream-error', 'failed');
    if (typeof v.model === 'string') {
      if (model && model !== v.model) throw new BenchError('mixed-model-in-stream');
      model = v.model.slice(0, 120);
    }
    if (v.usage) usage = v.usage;
    for (const c of v.choices ?? []) {
      const d = c.delta ?? {};
      text += d.content ?? '';
      finish ||= c.finish_reason ?? undefined;
      for (const f of d.tool_calls ?? []) {
        const o = calls.get(f.index) ?? { id: '', type: 'function', function: { name: '', arguments: '' } };
        if (f.id) o.id = f.id;
        if (f.function?.name) o.function.name += f.function.name;
        if (f.function?.arguments) o.function.arguments += f.function.arguments;
        calls.set(f.index, o);
      }
    }
  }
  return { text, calls: [...calls.entries()].sort((a, b) => a[0] - b[0]).map(p => p[1]), finish, model, usage, done };
}
function sse(text: string, calls: ChatCall[], model: string) {
  const data = (v: object) => `data: ${JSON.stringify(v)}\n\n`;
  const tool_calls = calls.map((c, index) => ({ ...c, index }));
  return data({ model, choices: [{ delta: { content: text, tool_calls }, finish_reason: calls.length ? 'tool_calls' : 'stop' }] }) + 'data: [DONE]\n\n';
}

export const probeTool = 'sous_connection_check';
export function leadRole(messages: Chat[], selected: Tool[]) {
  const system = messages.find(m => m.role === 'system')?.content;
  const instructions = typeof system === 'string' ? system : JSON.stringify(system ?? '');
  if (selected.some(t => t.function.name === probeTool)) return 'binding-probe';
  if (instructions.includes('你的角色：对话整理员')) return 'compactor';
  if (instructions.includes('你的角色：记忆整理员')) return 'memory-flush';
  return 'lead';
}

export class Model {
  trace: Exchange[] = [];
  budget?: 'case-call-budget' | 'run-call-budget';
  readonly session = crypto.randomUUID();
  signal?: AbortSignal;
  markers: string[] = [];
  mockReply = (_messages: Chat[], _role: string): Completion => ({ text: 'ACK', calls: [] });
  constructor(readonly cfg: ModelConfig) {}

  async request(messages: Chat[], selected: Tool[], role: string, parent?: AbortSignal, native = false, requestedOutput?: number) {
    this.cfg.credentialStop?.signal.throwIfAborted();
    if (this.trace.length >= this.cfg.maxCalls) throw new BenchError(this.budget = 'case-call-budget', 'failed');
    if (this.cfg.total.calls >= this.cfg.total.cap) throw new BenchError(this.budget = 'run-call-budget');
    this.cfg.total.calls++;
    const row: Exchange = { seq: this.trace.length + 1, role, ms: 0, status: 0 };
    if (this.markers.length) {
      const input = JSON.stringify(messages);
      row.fixtureMarkersInInput = this.markers.filter(marker => input.includes(marker));
    }
    this.trace.push(row);
    const start = performance.now();
    const signals = [AbortSignal.timeout(65000), this.signal, parent].filter((x): x is AbortSignal => !!x);
    const signal = AbortSignal.any(signals);
    try {
      let raw: string;
      if (this.cfg.mock) {
        const reply = this.mockReply(messages, role);
        raw = sse(reply.text, reply.calls, this.cfg.model);
        row.status = 200;
      } else {
        // Only the gateway can access the explicitly supplied model endpoint and credential.
        const r = await fetch(this.cfg.endpoint, {
          method: 'POST', redirect: 'error', signal,
          headers: { authorization: `Bearer ${this.cfg.key}`, 'content-type': 'application/json', accept: 'text/event-stream', 'x-opencode-session': `bench-${this.session}`, 'user-agent': 'sous-hub/1.0' },
          body: JSON.stringify({ model: this.cfg.model, messages, ...(selected.length ? { tools: selected } : {}), stream: true, stream_options: { include_usage: true }, max_tokens: requestedOutput && requestedOutput > 0 ? Math.min(requestedOutput, this.cfg.output) : this.cfg.output, ...(this.cfg.effort ? { reasoning_effort: this.cfg.effort } : {}) }),
        });
        row.status = r.status;
        if (r.status === 401 || r.status === 403) this.cfg.credentialStop?.abort(new BenchError('provider-credential-invalid'));
        if (!r.ok || !r.body) { await r.body?.cancel(); throw new BenchError(`provider-http-${r.status}`, 'failed'); }
        const decoder = new TextDecoder();
        const reader = r.body.getReader();
        raw = '';
        let contentProbe = '';
        try {
          for (;;) {
            const { done, value } = await reader.read();
            if (done) break;
            row.firstDataMs ??= Math.round(performance.now() - start);
            const text = decoder.decode(value, { stream: true });
            raw += text;
            if (raw.length > 8 * 1024 * 1024) throw new BenchError('provider-stream-too-large', 'failed');
            if (native && row.firstContentMs === undefined) {
              const lines = (contentProbe + text).split(/\r?\n/);
              contentProbe = lines.pop()!;
              for (const line of lines) {
                if (!line.startsWith('data:') || !line.includes('"content"')) continue;
                try {
                  if (JSON.parse(line.slice(5)).choices?.some((c: any) => typeof c.delta?.content === 'string' && c.delta.content)) {
                    row.firstContentMs = Math.round(performance.now() - start);
                    break;
                  }
                } catch { /* Full stream parsing below validates the response. */ }
              }
            }
          }
          raw += decoder.decode();
        } finally { await reader.cancel().catch(() => {}); }
      }
      row.responseBytes = Buffer.byteLength(raw);
      const parsed = readSSE(raw);
      if (!parsed.done && !parsed.finish) throw new BenchError('provider-incomplete-stream', 'failed');
      row.model = parsed.model;
      row.input = parsed.usage?.prompt_tokens; row.output = parsed.usage?.completion_tokens;
      row.cached = parsed.usage?.prompt_tokens_details?.cached_tokens ?? parsed.usage?.prompt_cache_hit_tokens;
      const permittedTools = new Set(selected.map(t => t.function.name));
      row.tools = parsed.calls.map(c => ((native ? permittedTools : toolNames).has(c.function.name) ? c.function.name : 'outside-contract'));
      // Lead owns validation of its own tool arguments; the legacy comparison uses a common reduced schema.
      const rejected = parsed.calls.filter(c => !permittedTools.has(c.function.name) || (!native && !permitted(decodeCall(c))));
      if (rejected.length) {
        row.rejected = rejected.map(c => permittedTools.has(c.function.name) ? 'invalid-args' : 'outside-contract');
        for (const c of rejected) c.function = { name: 'bench_invalid_call', arguments: '{}' };
        raw = sse(parsed.text, parsed.calls, parsed.model ?? this.cfg.model);
      }
      return { raw, parsed };
    } catch (e) {
      row.error = e instanceof BenchError ? e.code : signal.aborted ? 'provider-timeout-or-cancel' : 'provider-transport-or-format';
      throw e instanceof BenchError ? e : new BenchError(row.error, 'failed');
    } finally { row.ms = Math.round(performance.now() - start); }
  }

  async proxy(r: Request, role?: string) {
    try {
      const body = await r.json() as { messages: Chat[]; tools?: Tool[]; model: string; max_tokens?: number };
      if (!Array.isArray(body.messages) || body.model !== this.cfg.model) throw new BenchError('hub-provider-config-mismatch');
      const selected = body.tools ?? [];
      const result = await this.request(body.messages, role ? schema(selected) : selected, role ?? leadRole(body.messages, selected), r.signal, !role, role ? undefined : body.max_tokens);
      return new Response(result.raw, { headers: { 'content-type': 'text/event-stream' } });
    } catch (e) {
      return Response.json({ error: e instanceof BenchError ? e.code : 'gateway-error' }, { status: 422 });
    }
  }

  serve() {
    return Bun.serve({ hostname: '127.0.0.1', port: 0, idleTimeout: 180, fetch: r => {
      const role = new URL(r.url).pathname;
      if (r.method !== 'POST' || !['/primary/chat/completions', '/compact/chat/completions'].includes(role)) return new Response(null, { status: 404 });
      return this.proxy(r, role.startsWith('/compact') ? 'compactor' : 'supervisor');
    } });
  }
}

// A single listener, with private routes to separate per-attempt ledgers and budgets.
export class LeadGateway {
  private models = new Map<string, Model>();
  private server = Bun.serve({ hostname: '127.0.0.1', port: 0, idleTimeout: 180, fetch: r => {
    const path = new URL(r.url).pathname.match(/^\/([^/]+)\/chat\/completions$/);
    const model = path ? this.models.get(path[1]!) : undefined;
    return r.method === 'POST' && model ? model.proxy(r) : new Response(null, { status: 404 });
  } });
  attach(model: Model) {
    const id = crypto.randomUUID();
    this.models.set(id, model);
    return { url: `${this.server.url.origin}/${id}`, release: () => this.models.delete(id) };
  }
  stop() { this.server.stop(true); }
}
