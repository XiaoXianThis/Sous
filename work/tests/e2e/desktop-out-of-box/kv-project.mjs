import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { readFile, readdir, realpath } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { activeAgentExecution, activeAgentLaunch } from './sqlite-evidence.mjs'
import { baseUsage, combinedUsage, jobs, longReviewReason, marker, ownerApproval, question, relay, shortReviewReason } from './kv-fixture.mjs'

export const kvRetryEnabled = process.env.OOB_KV_AUTO_RETRY === '1'
const live = process.env.OOB_KV_LIVE === '1'
const p4Only = process.env.OOB_KV_P4_ONLY === '1'
const mobileOnly = process.env.OOB_KV_MOBILE_ONLY === '1'
const childOnly = process.env.OOB_KV_CHILD_ONLY === '1'
const childTimeoutOnly = process.env.OOB_KV_CHILD_TIMEOUT_ONLY === '1'
const stopOnly = process.env.OOB_KV_STOP_ONLY === '1'
const quotaOnly = process.env.OOB_KV_QUOTA_ONLY === '1'
const standalone = [p4Only, mobileOnly, childOnly, childTimeoutOnly, stopOnly, quotaOnly, kvRetryEnabled]
assert(standalone.filter(Boolean).length < 2 && !(live && standalone.some(Boolean)),
  'Diagnostic modes are independent and offline-only')
const hour = 3_600_000
const match = (actual, regex, message) => assert.match(actual, regex, message)
const exact = name => ({ name, exact: true })
export const kvQueries = (sqlite, sql) => ({
  userMessage: ({ lead, key }) => sqlite(`SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
    WHERE b.origin='user' AND b.conversation_id=${sql(lead.id)} AND instr(m.content,${sql(marker(key))})=1
    ORDER BY b.message_seq DESC LIMIT 1`)[0]?.id,
  collaboration: topic => sqlite(`SELECT id,topic,rounds,stop_reason,pause_until,ended_at FROM bot_collaborations WHERE topic=${sql(topic)}`)[0],
  activeCollaboration: id => sqlite(`SELECT id,bot_id FROM bot_collaboration_turns WHERE collaboration_id=${sql(id)} AND finished_at IS NULL`)[0],
  collaborationMessages: id => sqlite(`SELECT id,sender,recipient,intent,body,summary FROM bot_collaboration_messages WHERE collaboration_id=${sql(id)} ORDER BY seq`),
  ordinaryActive: id => sqlite(`SELECT 1 FROM bot_turns WHERE conversation_id=${sql(id)} AND state='started' AND is_auto=0`)[0] != null,
  questionOpen: id => sqlite(`SELECT state FROM bot_collaboration_questions WHERE source_id=${sql(id)}`)[0]?.state === 'open',
})

export async function exerciseChildAsk(h, stage, step) {
  const { model, lead, head, dispatch, sqlite, q, find, todoRail, rowBy, record, count, untouched } = h
  assert(model, 'Child ask diagnostic requires the offline model fixture')
  const before = head()
  stage('owner composer and committed delegation')
  const guestBefore = model.guestRequests()
  model.hold('guest-question')
  try {
    const { request, tasks: [child] } = await dispatch(lead, 'question', ['question'])
    const delegation = await find('owner input claims this exact task', () => sqlite(`SELECT s.turn_no,s.effect_ref AS task_id
      FROM bot_turn_steps s JOIN bot_turns t USING(conversation_id,turn_no)
      JOIN auto_work w ON w.id=s.effect_ref
      WHERE w.project_id=${q(lead.project_id)} AND w.bot_id=${q(lead.bot_id)}
        AND t.bot_id=${q(lead.bot_id)} AND s.conversation_id=${q(lead.id)} AND s.tool='delegate' AND s.state='committed' AND s.effect_ref=${q(child.task_id)}
        AND EXISTS(SELECT 1 FROM json_each(t.inputs) i WHERE json_extract(i.value,'$.id')=${q(request.id)}
          AND json_extract(i.value,'$.seq')=${request.message_seq})`)[0])
    step.dispatch = { message_seq: request.message_seq, ...delegation }
    stage('same task receives execution lease and intended Guest prompt')
    const leased = await find('same task lease and prompt', () => activeAgentLaunch(sqlite, child.task_id), 30_000)
    step.launch = leased
    stage('runner copy-ready; this is not ACP handshake evidence')
    const terminal = () => sqlite(`SELECT state FROM auto_work WHERE id=${q(child.task_id)}`)[0]?.state
    const requireRunning = () => assert(!['blocked','failed','cancelled','dropped','done'].includes(terminal()), 'Child task terminated before the current observation')
    await find('runner copy-ready', async () => { requireRunning(); return h.copyReady(leased.agent_id, leased.runtime_epoch) }, 90_000)
    step.copy_ready = true
    stage('same task active ACP progress and scoped loopback model request')
    const running = await find('Guest processed the actual prompt', () => {
      requireRunning()
      return (!model || model.waiting('guest-question')) && activeAgentExecution(sqlite, child.task_id)
    }, 90_000)
    assert.equal(running.agent_id, leased.agent_id)
    assert.equal(running.runtime_epoch, leased.runtime_epoch)
    assert.equal(running.turn_no, leased.turn_no)
    assert(sqlite(`SELECT 1 FROM bot_agent_turns WHERE agent_id=${q(running.agent_id)} AND turn_no=${running.turn_no} AND intent_key='launch'`)[0])
    assert.equal(model.guestRequests() - guestBefore, 1)
    step.acp = { turn_no: running.turn_no, stage: running.stage, loopback_requests: 1 }
    model?.resume('guest-question')
    stage('actual MCP ask receipt for the same agent and prompt')
    const ask = await find('MCP ask has a linked source', () => {
      const call = sqlite(`SELECT c.request_id,c.turn_no,json_extract(c.record,'$.State') AS state,
          a.message_id AS source_id,a.wait FROM bot_agent_calls c JOIN bot_agent_asks a
          ON a.agent_id=c.agent_id AND a.message_id=json_extract(c.record,'$.ResultRef')
        WHERE c.agent_id=${q(leased.agent_id)} AND c.turn_no=${running.turn_no} AND json_extract(c.record,'$.Tool')='ask'`)[0]
      if (!call) requireRunning()
      return call
    }, 30_000)
    assert.equal(ask.wait, 1)
    assert(['intended','committed'].includes(ask.state), 'Waiting ask may still be intended while holding a durable source')
    step.mcp = ask
    stage('durable lead holder, exact due interval, and no user to-do yet')
    const stored = sqlite(`SELECT x.source_id,x.holder,x.deadline,x.created_at,x.user_message_id,x.state
      FROM bot_collaboration_questions x JOIN bot_agent_sessions s ON s.conversation_id=x.conversation_id
      WHERE x.source_id=${q(ask.source_id)} AND x.owner_bot=${q(lead.bot_id)} AND s.bot_id=x.owner_bot
        AND s.id=${q(leased.agent_id)} AND s.task_id=${q(child.task_id)} AND x.sender=${q(`agent:${leased.agent_id}`)}`)
    assert.equal(stored.length, 1)
    const row = stored[0]
    assert.equal(row.holder, lead.bot_id)
    assert.equal(row.deadline - row.created_at, 600_000)
    assert.equal(row.user_message_id, null)
    assert.equal(row.state, 'open')
    assert.equal(count('bot_todos', `kind='ask' AND (source_id=${q(ask.source_id)} OR message_id=${q(ask.source_id)})`), 0)
    step.store = row
    stage('API and visible to-do projection of the exact same source')
    const response = await h.get('/api/v1/bot/questions?status=open')
    assert.equal(response.status(), 200)
    const list = (await response.json()).items.filter(item => item.id === ask.source_id)
    assert.equal(list.length, 1)
    assert.deepEqual([list[0].holder_layer,list[0].to,list[0].deadline,list[0].user_message_id ?? null], ['lead',lead.bot_id,row.deadline,null])
    step.api = { status: response.status(), source_id: list[0].id }
    await todoRail()
    const projected = rowBy('bot-row', `collaboration-ask:${ask.source_id}`)
    await record('07-question-lead', projected.getByText(/在负责人 · 剩 \d+ 分钟/u))
    assert((await projected.innerText()).includes(question))
    assert.equal(await projected.getByRole('button', exact('回答')).count(), 0)
    if (h.waitForEscalation) await exerciseChildEscalation(h, row, stage, step)
    untouched(before)
  } finally { model?.resume('guest-question') }
}

// Only this standalone case waits for the real Hub scheduler; never mutate
// clocks, change deadlines, or submit an escalation on behalf of a holder.
export async function exerciseChildEscalation(h, initial, stage, step) {
  const { sqlite, q, find, rowBy, record } = h
  const id = initial.source_id
  const source = q(id)
  const question = () => sqlite(`SELECT holder,state,deadline,user_message_id,updated_at FROM bot_collaboration_questions WHERE source_id=${source}`)[0]
  const todos = () => sqlite(`SELECT id,source_id,message_id,closed_at FROM bot_todos
    WHERE kind='ask' AND (source_id=${source} OR message_id=${source})`)
  const transitions = () => sqlite(`SELECT actor,ts,json_extract(payload,'$.at') AS at,json_extract(payload,'$.automatic') AS automatic,
      json_extract(payload,'$.from_layer') AS source,json_extract(payload,'$.to_layer') AS target
    FROM events WHERE type='bot.collaboration.question.escalated' AND json_extract(payload,'$.question_id')=${source} ORDER BY seq`)
  const waitFor = (label, holder, deadline, previousHolder) => find(label, () => {
    const state = question()
    assert.equal(state?.state, 'open', 'The original question must stay open until it is escalated')
    if (state.holder === holder) return state
    assert.equal(state.holder, previousHolder)
    assert.equal(state.deadline, deadline)
    assert.equal(state.user_message_id, null)
    assert.deepEqual(todos(), [])
  }, Math.max(120_000, deadline - Date.now() + 120_000))
  const eventAt = (row, from, to, notBefore) => {
    assert.deepEqual([row.actor,row.automatic,row.source,row.target,row.at], ['system',1,from,to,row.ts])
    assert(row.at >= notBefore, 'Automatic escalation occurred before the real deadline')
    return row.at
  }
  stage('wait for the real lead deadline and automatic supervisor handoff')
  const supervisor = await waitFor('the same question moves to the supervisor', 'sup', initial.deadline, initial.holder)
  assert.equal(supervisor.user_message_id, null)
  assert.deepEqual(todos(), [])
  const first = transitions()
  assert.equal(first.length, 1)
  const at = eventAt(first[0], 'lead', 'supervisor', initial.deadline)
  assert.equal(supervisor.updated_at, at)
  assert.equal(supervisor.deadline - at, 30 * 60_000)
  step.supervisor = { at, deadline: supervisor.deadline }
  await record('07-question-supervisor', rowBy('bot-row', `collaboration-ask:${id}`).getByText(/在主管 · 剩 \d+ 分钟/u))

  stage('wait for the real supervisor deadline and the one actionable user to-do')
  const user = await waitFor('the same question moves to the user', 'user', supervisor.deadline, 'sup')
  assert.equal(user.deadline, null)
  assert.equal(user.user_message_id, id)
  const all = transitions()
  assert.equal(all.length, 2)
  const userAt = eventAt(all[1], 'supervisor', 'user', supervisor.deadline)
  assert.equal(user.updated_at, userAt)
  const [todo, ...extra] = todos()
  assert(todo && !extra.length && todo.source_id === id && todo.message_id === id && todo.closed_at === 0)
  const response = await h.get('/api/v1/todos?kind=ask')
  assert.equal(response.status(), 200)
  const visible = (await response.json()).todos.filter(item => item.source_id === id || item.message_id === id)
  assert.equal(visible.length, 1)
  assert.deepEqual([visible[0].id,visible[0].message_id,visible[0].action?.type], [todo.id,id,'reply'])
  await record('07-question-user', rowBy('bot-row', todo.id))
  assert.equal(await rowBy('bot-row', todo.id).count(), 1)
  await rowBy('bot-row', `collaboration-ask:${id}`).waitFor({ state: 'detached' })
  assert.deepEqual(todos(), [todo])
  assert.deepEqual(transitions(), all)
  step.user = { at: userAt, todo_id: todo.id, source_id: id, automatic_escalations: all.length }
}

export async function runKVProject(h) {
  const { sqlite, git, env, project, peerProject, poll, rowBy, todoRail, openDialog,
    openConversation, sendChat, configureModel, openProject, literal: q, findHandoff, findLeadReply,
    latestDelivery, deliveryTodo, verifySignature, start, stop, shot, setAppearance, setStage, model, report, chatEvidence } = h
  const long = 240_000
  const steps = report.steps.kv = {}
  const failedChecks = []
  const checkAndContinue = async (label, fn, step) => {
    try { await fn() }
    catch {
      failedChecks.push(label)
      ;(step.failed_checks ??= []).push(label)
    }
  }
  const page = () => h.page()
  const head = () => git('rev-parse', 'dev').trim()
  const untouched = expected => {
    assert.equal(head(), expected, 'Unexpected change to dev')
    assert.equal(git('status', '--porcelain').trim(), '', 'Project checkout became dirty')
  }
  const run = async (name, fn) => {
    const step = steps[name] = { status: 'running' }
    const stage = label => { step.last_check = label; setStage(`KV ${name}: ${label}`) }
    try { const value = await fn(stage, step); step.status = step.failed_checks ? 'fail' : step.deferred_checks ? 'partial' : 'pass'; delete step.last_check; return value }
    catch (error) { step.status = 'fail'; throw error }
  }
  const find = (label, fn, timeout = long) => poll(label, fn, timeout, undefined, timeout > long ? 2000 : 200)
  const waits = async (target, ms = long) => {
    await target.waitFor({ timeout: ms })
    await target.scrollIntoViewIfNeeded({ timeout: ms })
  }
  const record = async (name, target) => { if (target) await waits(target); await shot(`kv-${name}`) }
  const action = async (task, todo, label, endpoint, confirm = false) => {
    await todoRail()
    const target = rowBy('bot-row', todo.id).getByRole('button', exact(label))
    const selection = endpoint === 'merge' ? await h.openApproval(task, target) : undefined
    if (confirm) await target.click()
    const [response] = await Promise.all([
      page().waitForResponse(r => new URL(r.url()).pathname === `/api/v1/auto-tasks/${task.task_id}/${endpoint}` && r.request().method() === 'POST' && r.status() !== 401),
      (confirm || selection ? openDialog().getByRole('button', exact(label)) : target).click(),
    ])
    assert.equal(response.status(), 202)
    assert.equal(response.request().postDataJSON().candidate_rev, todo.candidate_rev)
    if (selection) {
      h.checkApproval(response, selection)
      await page().keyboard.press('Escape')
      await page().getByRole('dialog').waitFor({ state: 'detached' })
    }
    return response.json()
  }
  const todo = (task, reason) => find(`${reason} todo`, () => deliveryTodo(task, reason))
  const candidate = task => JSON.parse(latestDelivery(task).record)
  const approved = task => find('pinned independent approval', () => {
    const t = deliveryTodo(task, 'needs_review')
    return t?.approved === 1 && t
  })
  const review = task => sqlite(`SELECT seq,actor,json_extract(payload,'$.pass') AS pass,
    json_extract(payload,'$.candidate') AS pin,json_extract(payload,'$.policy_version') AS policy,
    json_extract(payload,'$.independent_ok') AS ok,
    json_extract(payload,'$.verified') AS verified,json_extract(payload,'$.reason') AS reason
    FROM events WHERE task_id=${q(task.task_id)} AND type='task.reviewed' ORDER BY seq DESC LIMIT 1`)[0]
  const merge = async (task, approval) => {
    const before = head()
    const data = await action(task, approval, '合并', 'merge')
    assert(data.approval_id)
    const result = await find('consumed approval', () => sqlite(`SELECT m.state,p.id,p.approval_seq,e.actor,
      (SELECT MIN(u.seq) FROM events u WHERE u.task_id=m.task_id AND u.type='bot.agent.merge.approval.used'
       AND json_extract(u.payload,'$.ID')=p.id) AS used_seq,
      json_extract(m.record,'$.ReviewSeq') AS apply_review_seq,
      json_extract(m.record,'$.Version') AS merge_seq
      FROM bot_merge_entries m
      JOIN bot_merge_approvals p ON m.task_id=p.task_id AND m.candidate_rev=p.candidate_rev
      JOIN events e ON e.seq=p.approval_seq
      WHERE m.task_id=${q(task.task_id)} AND m.candidate_rev=${approval.candidate_rev} AND m.state='merged'
      AND p.id=${q(data.approval_id)} AND p.consumed_by<>''`)[0])
    assert.notEqual(head(), before)
    assert.equal(git('status', '--porcelain').trim(), '')
    return result
  }
  const card = task => rowBy('task-card', task.task_id)
  // The stable status can be followed by a real Guest result summary.
  const status = (task, text) => card(task).getByText(new RegExp(`^${text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}(?: · |$)`, 'u')).first()
  const count = (table, where = '1') => sqlite(`SELECT count(*) AS n FROM ${table} WHERE ${where}`)[0].n
  const taskMessages = (lead, task) => sqlite(`SELECT b.id,b.message_seq AS seq,b.kind,
    json_extract(b.flags,'$.report_kind') AS report_kind,json_extract(b.flags,'$.report_state') AS report_state
    FROM bot_messages b WHERE b.conversation_id=${q(lead.id)} AND EXISTS (
      SELECT 1 FROM json_each(b.about) a WHERE json_extract(a.value,'$.type')='task'
      AND json_extract(a.value,'$.id')=${q(task.task_id)}) ORDER BY b.message_seq`)
  const statusDivider = id => rowBy('locate', id).locator('.bc-event button .bc-work-status')
  const blueDot = '.size-2.rounded-full'
  const checkTerminalRows = async (lead, task) => {
    const messages = taskMessages(lead, task)
    assert(messages.some(m => m.kind === 'report'), 'Terminal check requires a real stored report')
    assert.equal(await card(task).locator(`.bc-work-status ${blueDot}`).count(), 0)
    for (const message of messages) {
      const divider = statusDivider(message.id)
      assert.equal(await divider.locator(blueDot).count(), 0)
      assert.doesNotMatch((await divider.allTextContents()).join(' '), /等你处理|审查已通过/u)
    }
  }
  const projectTasks = (lead, request) => sqlite(`SELECT a.id AS task_id,a.title,a.state,a.helper,s.id AS agent_id,s.copy_id
     FROM auto_work a LEFT JOIN bot_agent_sessions s ON s.task_id=a.id
     WHERE a.project_id=${q(lead.project_id)} AND a.bot_id=${q(lead.bot_id)} AND a.first_seq>=${request.message_seq}
     ORDER BY a.first_seq,a.id`)
  const dispatch = async (lead, key, kinds, extra = {}) => {
    await openConversation(lead.id)
    model?.phase(key, { lead, jobs: kinds, ...extra })
    const text = `${marker(key)} ${kinds.map(kind => `${jobs[kind][0]}：${jobs[kind][1]}`).join('\n')} ${extra.combined ?? ''}\n${ownerApproval}${extra.prompt ?? ''}`
    const request = await sendChat(lead.id, text)
    await rowBy('locate', request.id).waitFor()
    const found = await find('persisted task(s) for this message', () => {
      const rows = projectTasks(lead, request)
      assert(rows.length <= kinds.length, 'Duplicate dispatch')
      return rows.length === kinds.length && rows
    })
    assert(found.every(t => t.helper === 'codex'))
    return { request, tasks: found }
  }
  const go = (...args) => execFileSync('go', args, { cwd: project, env: { ...env, PATH: process.env.PATH, GOENV: 'off',
    GOTOOLCHAIN: 'local', GOPROXY: 'off', GOSUMDB: 'off', KV_FILE: join(env.TMPDIR, 'kv-acceptance.json') }, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] })

  await run('setup', async (stage, step) => {
    stage('signature, isolated empty dev branch, real desktop login')
    verifySignature()
    assert.equal(git('ls-tree', '--name-only', 'dev').trim(), '')
    step.empty_dev = head()
    // The Guest is deliberately forbidden to add or alter a toolchain pin.
    // Declare only that infrastructure pin as the owner; no Go source exists.
    await h.prepareToolchain()
    assert.equal(git('ls-tree', '-r', '--name-only', 'dev').trim(), '.sous/toolchains')
    await configureModel()
    step.initial_dev = head()
  })
  const lead = await openProject(project, 'test-project')
  steps.setup.lead = lead
  const supervisor = sqlite("SELECT id FROM conversations WHERE bot_id='sup' AND kind='main'")[0]
  assert(supervisor)

  steps['06-retry'] = { status: 'disabled' }
  if (kvRetryEnabled) return run('06-retry', async (stage, step) => {
    stage('two transient failures then one reply at the original message')
    assert(model, 'Do not inject failures in live mode')
    const before = head(), tasks = count('auto_work')
    await openConversation(lead.id)
    const request = async (name, options) => {
      model.phase('retry', { case: name, ...options })
      const req = await sendChat(lead.id, `${marker(name)} 请只回答这条消息，不修改文件或派发任务。`)
      return { req, row: rowBy('locate', req.id) }
    }
    model.hold('retry-third')
    const { req, row } = await request('retry-recover', { failures: 2 })
    try {
      await record('06-auto-retrying', row.getByText('模型暂时没响应，正在重试（2/3）', { exact: true }))
      assert.equal(await row.getByRole('button', exact('重试')).count(), 0)
      await page().getByText('正在思考', { exact: true }).waitFor({ state: 'hidden', timeout: 1000 })
    } finally { model.resume('retry-third') }
    const answer = '重试后已处理同一条 KV 消息。'
    const reply = await find('single linked reply', () => sqlite(`SELECT m.id FROM messages m JOIN bot_messages b ON b.id=m.id
       WHERE b.conversation_id=${q(lead.id)} AND b.sender=${q(`bot:${lead.bot_id}`)} AND m.bot_reply_id=${q(req.id)} AND m.content=${q(answer)}`)[0])
    await rowBy('locate', reply.id).getByText(answer, { exact: true }).waitFor()
    assert.equal(count('bot_messages', `id=${q(req.id)}`), 1)
    assert.equal(count('messages', `bot_reply_id=${q(req.id)} AND content=${q(answer)}`), 1)
    assert.equal(await rowBy('locate', reply.id).count(), 1)
    assert.equal(model.retryRequests(), 3)
    await row.locator('.bc-model-failure').waitFor({ state: 'detached' })
    const sameTurn = chatEvidence(sqlite, req.id).filter(row => row.turn_no !== null)
    assert.equal(sameTurn.length, 1)
    assert.equal(sameTurn[0].turn_state, 'done')
    assert.equal(sameTurn[0].model_attempts, 3)
    assert.equal(sameTurn[0].tool_steps, 0)
    step.recovered = req.id

    stage('only after exhaustion does the original receipt have a manual retry')
    const exhausted = await request('retry-exhaustion', { failures: Infinity })
    await exhausted.row.getByText('未回复 · 模型调用失败', { exact: true }).waitFor()
    const retry = exhausted.row.getByRole('button', exact('重试'))
    await record('06-retry-exhausted', retry)
    assert.equal(await retry.count(), 1)
    assert.equal(model.retryRequests(), 4, 'Initial call plus three automatic attempts')
    const [failure] = chatEvidence(sqlite, exhausted.req.id).filter(row => row.turn_no !== null)
    assert.equal(failure.turn_state, 'blocked')
    const retryPath = id => `/api/v1/conversations/${lead.id}/messages/${id}/retry`
    const path = retryPath(exhausted.req.id)
    model.phase('retry', { case: 'retry-exhaustion' })
    const [accepted] = await Promise.all([
      page().waitForResponse(r => new URL(r.url()).pathname === path && r.request().method() === 'POST'),
      retry.click(),
    ])
    assert.deepEqual(accepted.request().postDataJSON(), { turn_no: failure.turn_no })
    assert.equal(accepted.status(), 202)
    assert.equal(await h.post(path, { turn_no: failure.turn_no }), 202)
    await find('exactly one successor consumes manual retry', () => {
      const turns = chatEvidence(sqlite, exhausted.req.id).filter(row => row.turn_no !== null)
      assert(turns.length <= 2, 'Duplicate retry started a second successor')
      return turns.length === 2 && turns[1].turn_state === 'done'
    })
    assert.equal(model.retryRequests(), 1)
    step.exhausted = exhausted.req.id

    stage('credentials and exhausted provider quota reject without retry')
    for (const [cause, expectedHttp] of [['auth', 401], ['quota', 429]]) {
      const denied = await request(`retry-${cause}`, { failures: Infinity, rejection: cause })
      await denied.row.getByText('未回复 · 模型拒绝了请求', { exact: true }).waitFor()
      await record(`06-retry-${cause}`, denied.row.getByRole('button', exact('打开模型设置')))
      assert.equal(await denied.row.getByRole('button', exact('重试')).count(), 0)
      const [failure] = chatEvidence(sqlite, denied.req.id).filter(row => row.turn_no !== null)
      assert.equal(failure.http_status, expectedHttp)
      assert.equal(await h.post(retryPath(denied.req.id), { turn_no: failure.turn_no }), 409)
      assert.equal(model.retryRequests(), 1)
    }

    stage('after a real send effect, model failure cannot replay automatically')
    const effect = 'KV 已提交一次可见告知。'
    const afterEffect = await request('retry-after-effect', { effect, failures: Infinity })
    const visibleEffect = await find('single durable send effect', () => sqlite(`SELECT m.id FROM messages m JOIN bot_messages b ON b.id=m.id
      WHERE b.conversation_id=${q(lead.id)} AND b.sender=${q(`bot:${lead.bot_id}`)} AND m.content=${q(effect)}`)[0])
    await rowBy('locate', visibleEffect.id).getByText(effect, { exact: true }).waitFor()
    await record('06-retry-after-effect', afterEffect.row.getByText(/未回复/u).first())
    assert.equal(model.retryRequests(), 2, 'Committed effect is followed by one failed call, not an automatic retry')
    assert.equal(count('messages', `content=${q(effect)}`), 1)
    assert.equal(await afterEffect.row.getByRole('button', exact('重试')).count(), 0)
    assert.equal(count('auto_work'), tasks)
    untouched(before)
    step.effect = afterEffect.req.id
  })

  const runChildAsk = () => run(childTimeoutOnly ? '07-child-timeout' : '07-child-ask', (stage, step) => exerciseChildAsk({
    ...h, waitForEscalation: childTimeoutOnly, model, lead, head, dispatch, sqlite, q, find, todoRail, rowBy, record, count, untouched,
  }, stage, step))

  if (childOnly || childTimeoutOnly) return runChildAsk()
  if (stopOnly || quotaOnly) return runP4()

  if (p4Only) {
    await runP4()
    assert(!failedChecks.length && report.coverage_complete !== false, 'Desktop P4 coverage is incomplete')
    return
  }

  let relayProof
  await run('01-relay', async (stage, step) => {
    const before = head()
    const taskCount = count('auto_work')
    stage('exact quote and pending linked receipt')
    model?.phase('relay', { lead: { ...lead, id: supervisor.id }, recipient: lead })
    model?.hold('relay-answer')
    await openConversation(supervisor.id)
    const original = `${marker('relay')} ${relay}`
    const request = await sendChat(supervisor.id, original)
    const copy = await find('exact handoff', () => findHandoff(sqlite, lead.id, request.id))
    const stored = sqlite(`SELECT root.id,root.content,child.content AS local_copy FROM messages child
      JOIN messages root ON root.id=child.original_message_id WHERE child.id=${q(copy.id)}`)[0]
    assert.equal(stored?.id, request.id)
    assert.equal(stored.content, original)
    if (stored.local_copy) assert.equal(stored.local_copy, original)
    const origin = rowBy('locate', request.id)
    const relayed = origin.locator('[data-receipt-state="relayed"]').getByText(/已转给/)
    try {
      // Open the persisted copy first; this also proves the handoff is linked
      // in the recipient's real conversation, without requiring a duplicate body.
      await openConversation(lead.id)
      await rowBy('locate', copy.id).locator('.bc-handoff').waitFor()
      await openConversation(supervisor.id)
      await checkAndContinue('pending_relay_receipt', async () => {
        await waits(relayed, 12_000)
        await shot('kv-01-relayed')
        assert.equal(findLeadReply(sqlite, lead, copy), undefined, 'Pending receipt must predate the lead reply')
      }, step)
    } finally { model?.resume('relay-answer') }
    stage('substantive answer and UI jumps to the actual message')
    const answer = await find('linked reply', () => findLeadReply(sqlite, lead, copy))
    const body = sqlite(`SELECT content FROM messages WHERE id=${q(answer.reply_id)}`)[0].content
    match(body, /(?:^|\D)323(?:\D|$)/u, 'Lead did not answer the calculation')
    assert(!original.includes('323'))
    const jump = origin.locator('[data-receipt-state="replied"]').getByRole('button', { name: /已回复/u })
    await checkAndContinue('replied_relay_receipt_and_jump', async () => {
      await waits(jump, 12_000)
      await shot('kv-01-replied')
      await jump.click()
      await rowBy('locate', answer.reply_id).and(page().locator('.bc-located')).waitFor()
    }, step)
    assert.equal(count('auto_work'), taskCount)
    assert.equal(count('bot_messages', `conversation_id=${q(supervisor.id)} AND sender='bot:sup' AND kind='chat' AND message_seq>${request.message_seq}`), 0)
    untouched(before)
    relayProof = { original: request.id, copy: copy.id, reply: answer.reply_id }
    Object.assign(step, relayProof)
    if (step.failed_checks) await shot('kv-01-relay-ui-mismatch')
  })

  if (mobileOnly) {
    await run('08-mobile-relay', async (stage, step) => {
      const before = head(), tasks = count('auto_work')
      for (const theme of ['light', 'dark']) {
        stage(`390×844 ${theme} relay and lead navigation`)
        await page().setViewportSize({ width: 1440, height: 900 })
        await setAppearance(theme)
        await page().setViewportSize({ width: 390, height: 844 })
        await openConversation(supervisor.id)
        const receipt = rowBy('locate', relayProof.original).locator('[data-receipt-state="replied"]')
        const button = receipt.getByRole('button', { name: /已回复/u })
        await record(`08-mobile-relay-${theme}`, button)
        await button.click()
        await rowBy('locate', relayProof.reply).waitFor()
        assert(await page().evaluate(() => innerWidth === 390 && innerHeight === 844 && document.documentElement.scrollWidth <= innerWidth))
        await todoRail()
        await page().getByRole('complementary', { name: '待办' }).waitFor()
      }
      untouched(before)
      assert.equal(count('auto_work'), tasks)
      step.coverage = 'relay-only'
    })
    assert(!failedChecks.length, 'Required relay checks failed')
    return
  }

  await run('02-skeleton', async (stage, step) => {
    stage('dispatch from empty dev and wait for first candidate')
    const before = head()
    const { tasks: [task] } = await dispatch(lead, 'skeleton', ['skeleton'], { prompt: '\n验收命令字段使用 go test ./...。' })
    stage('first independent review, owner approval, merge to dev')
    untouched(before)
    const approval = await find('pinned first approval', () => {
      const delivery = latestDelivery(task)
      const state = sqlite(`SELECT state FROM auto_work WHERE id=${q(task.task_id)}`)[0]?.state
      assert(!(['failed','cancelled','dropped'].includes(state) || state === 'blocked' && !delivery), 'Skeleton Guest task ended without a candidate')
      assert(delivery?.state !== 'conflict', 'Initial candidate from empty dev unexpectedly conflicts')
      const t = deliveryTodo(task, 'needs_review')
      return t?.approved === 1 && t
    })
    assert.equal(review(task).ok, 1)
    assert.equal(candidate(task).TargetRef, 'refs/heads/dev')
    assert.deepEqual(sqlite(`SELECT verify, json_extract(result,'$.verify_exit') AS code FROM auto_work WHERE id=${q(task.task_id)}`),
      [{ verify: 'go test ./...', code: 0 }])
    await record('02-approved', status(task, '等你处理 · 审查已通过，等你确认合并'))
    const adjacent = await find('stored adjacent approval report', () => taskMessages(lead, task)
      .find(m => m.kind === 'report' && m.report_kind === 'approval'))
    const anchor = taskMessages(lead, task).find(m => m.kind === 'delegate')
    assert(anchor && anchor.seq < adjacent.seq)
    assert.deepEqual(sqlite(`SELECT id FROM bot_messages WHERE conversation_id=${q(lead.id)}
      AND message_seq>${anchor.seq} AND message_seq<=${adjacent.seq} ORDER BY message_seq`).map(m => m.id),
    taskMessages(lead, task).filter(m => m.seq > anchor.seq && m.seq <= adjacent.seq).map(m => m.id),
    'An unrelated timeline message would invalidate the adjacent case')
    await rowBy('locate', anchor.id).and(card(task)).waitFor()
    assert.equal(await rowBy('locate', adjacent.id).count(), 0)
    step.adjacent_report = adjacent.id
    step.merge = await merge(task, approval)
    await openConversation(lead.id)
    await record('02-merged', status(task, '完成 · 已合并'))
    go('test', '-count=1', './...')
    assert.equal(go('run', '.'), `${baseUsage}\n`)
    step.dev = head()
  })

  await run('03-conflict', async (stage, step) => {
    stage('two concurrent Guest leases and overlapping same-line changes')
    const base = head()
    for (const kind of ['separators', 'case']) model?.hold(`guest-${kind}`)
    const { tasks } = await dispatch(lead, 'conflict', ['separators', 'case'], { combined: `若发生冲突，最终写法必须是 ${combinedUsage}。` })
    const ids = tasks.map(t => q(t.task_id)).join(',')
    const concurrent = await find('overlapping execution leases', () => {
      const rows = sqlite(`SELECT DISTINCT l.task_id,s.copy_id FROM bot_work_leases l JOIN bot_agent_sessions s ON s.task_id=l.task_id
        WHERE l.task_id IN (${ids}) AND l.kind='execution' AND l.state='active' AND s.copy_id<>''`)
      return rows.length === 2 && rows
    })
    assert.notEqual(concurrent[0].copy_id, concurrent[1].copy_id)
    step.overlap = concurrent
    await record('03-overlap', page().locator('.bc-work-warning').filter({ hasText: 'main.go' }).first())
    for (const kind of ['separators', 'case']) model?.resume(`guest-${kind}`)
    await Promise.all(tasks.map(approved))
    const withUsage = (text) => tasks.find(t => git('show', `${candidate(t).CandidateOID}:main.go`).includes(`return "${text}"`))
    const first = withUsage('usage: kv set|get|list|delete'), second = withUsage('Usage: kv set/get/list/delete')
    assert(first && second && first.task_id !== second.task_id)
    assert.equal(candidate(first).SourceBaseOID, base)
    assert.equal(candidate(second).SourceBaseOID, base)
    untouched(base)
    assert.equal(count('bot_merge_entries', `task_id IN (${ids}) AND state='merged'`), 0)
    stage('owner creates real conflict and resolves from the UI')
    const pending = await approved(second)
    // The second delegate is a genuine intervening message for the first one.
    const named = tasks[0]
    const namedReport = await find('stored nonadjacent approval report', () => taskMessages(lead, named)
      .find(m => m.report_kind === 'approval'))
    const namedDivider = statusDivider(namedReport.id)
    await waits(namedDivider)
    assert.equal(await namedDivider.locator('.bc-ell').innerText(), `${named.title} · 等你处理 · 审查已通过，等你确认合并`)
    assert.equal(await namedDivider.locator(blueDot).count(), 1)
    await shot('kv-03-named-approval-divider')
    step.named_approval_divider = { report_id: namedReport.id, title: named.title }
    await merge(first, await approved(first))
    const afterFirst = head()
    await action(second, pending, '合并', 'merge')
    const next = await find('conflict or requeue', () => deliveryTodo(second, 'conflict') || deliveryTodo(second, 'ref_moved'))
    if (!deliveryTodo(second, 'conflict')) await action(second, next, '重排', 'delivery-action')
    const blocked = await todo(second, 'conflict')
    untouched(afterFirst)
    await todoRail()
    await record('03-conflict', rowBy('bot-row', blocked.id).getByRole('button', exact('交给负责人解决')))
    const original = candidate(second)
    const response = await action(second, blocked, '交给负责人解决', 'delivery-action')
    assert(response.task_id && response.task_id !== second.task_id)
    assert.equal(sqlite(`SELECT actor FROM events WHERE seq=${response.seq} AND type='bot.agent.merge.owner_action'
      AND json_extract(payload,'$.action')='resolve_conflict' AND json_extract(payload,'$.followup_task_id')=${q(response.task_id)}`)[0]?.actor, 'user')
    const repair = { task_id: response.task_id }
    stage('combined candidate passes independent review; user alone merges')
    const ready = await approved(repair)
    assert.equal(review(repair).ok, 1)
    assert(git('show', `${candidate(repair).CandidateOID}:main.go`).includes(`return "${combinedUsage}"`))
    untouched(afterFirst)
    step.merge = await merge(repair, ready)
    assert.equal(latestDelivery(second).state, 'superseded')
    assert.equal(git('rev-parse', original.BranchRef).trim(), original.CandidateOID)
    await openConversation(lead.id)
    await record('03-combined', status(second, '完成 · 已合并'))
    assert.equal(go('run', '.'), `${combinedUsage}\n`)
  })

  let rejectedTask, cancelled, corrected
  await run('04-review', async (stage, step) => {
    const initialHead = head()
    stage('initial review is distinguishable and rejects the defect')
    model?.hold('rejected-review')
    const { tasks: [first] } = await dispatch(lead, 'rejected', ['rejected'])
    rejectedTask = first
    try {
      await checkAndContinue('initial_review_wording', async () => {
        await waits(status(first, '进行中 · 等待审查'), 30_000)
        await shot('kv-04-first-review')
      }, step)
    } finally { model?.resume('rejected-review') }
    const rejection = await find('negative review persisted', () => {
      const r = review(first)
      return r?.verified === 1 && r.pass === 0 && r.ok === 0 && r
    })
    const failed = await todo(first, 'review_failed')
    assert.notEqual(failed.approved, 1)
    assert.equal(count('bot_merge_approvals', `task_id=${q(first.task_id)}`), 0)
    step.rejected_review_seq = rejection.seq
    await record('04-negative-review', status(first, '等你处理 · 审查未通过'))
    assert.doesNotMatch(await card(first).innerText(), /审查已通过/u)
    untouched(initialHead)
    await todoRail()
    const rejectedRow = rowBy('bot-row', failed.id)
    assert.equal(await rejectedRow.getByRole('button', exact('合并')).count(), 0)
    assert(rejection.reason.endsWith(shortReviewReason))
    const shortReason = rejectedRow.getByText(rejection.reason, { exact: true })
    await shortReason.waitFor()
    assert.equal(await shortReason.count(), 1)
    assert.equal(await rejectedRow.locator('.bc-todo-reason').count(), 1)
    assert.equal(await rejectedRow.locator('details.bc-todo-reason').count(), 0)
    await shot('kv-04-short-reason')
    await rejectedRow.getByRole('button', exact('丢弃')).click()
    const dialog = openDialog()
    await record('04-cancel-dialog', dialog.getByRole('button', exact('取消')))
    await dialog.getByRole('button', exact('取消')).click()
    await dialog.waitFor({ state: 'detached' })
    cancelled = deliveryTodo(first, 'review_failed')
    assert.deepEqual(cancelled, failed)

    stage('open an unsent correction draft, then explicitly request a new dev task')
    const oldTaskCount = count('auto_work')
    const oldInputCount = count('bot_messages', `conversation_id=${q(lead.id)} AND origin='user'`)
    await rejectedRow.getByRole('button', exact('修正')).click()
    const draft = page().getByRole('textbox', { name: '发消息', exact: true })
    await find('correction draft in lead composer', async () => (await draft.inputValue()).includes(first.task_id))
    assert.equal(count('auto_work'), oldTaskCount)
    assert.equal(count('bot_messages', `conversation_id=${q(lead.id)} AND origin='user'`), oldInputCount)
    model?.hold('corrected-review')
    const { tasks: [fixed] } = await dispatch(lead, 'corrected', ['corrected'], { rejected: first.task_id,
      prompt: `\n先前任务 ${first.task_id} 的候选未通过。新建修正任务，不修改旧候选。` })
    corrected = fixed
    assert.notEqual(fixed.task_id, first.task_id)
    try {
      await checkAndContinue('correction_review_wording', async () => {
        await waits(status(fixed, '进行中 · 等待审查'), 30_000)
        await shot('kv-04-correction-review')
      }, step)
    } finally { model?.resume('corrected-review') }
    const approval = await approved(fixed)
    const verdict = review(fixed), c = candidate(fixed), pin = JSON.parse(verdict.pin)
    assert(verdict.seq > rejection.seq && verdict.seq === c.ReviewSeq && verdict.actor === 'supervisor')
    assert(verdict.verified === 1 && verdict.pass === 1 && verdict.ok === 1 && verdict.policy === c.PolicyVersion && verdict.policy > 0)
    assert.deepEqual(pin, { ProjectID: lead.project_id, TaskID: fixed.task_id, Revision: approval.candidate_rev,
      TargetRef: c.TargetRef, TargetOID: c.ExpectedTargetOID, CandidateOID: c.CandidateOID,
      CandidateTreeOID: c.CandidateTreeOID, ManifestDigest: c.ManifestDigest })
    const tree = git('show', `${c.CandidateOID}:main.go`)
    assert(tree.includes('KV values are persisted as JSON.') && !tree.includes('TODO_UNSAFE'))
    assert.equal(count('bot_merge_approvals', `task_id=${q(fixed.task_id)}`), 0)
    untouched(initialHead)
    const result = await merge(fixed, approval)
    assert.equal(result.actor, 'user')
    assert(verdict.seq < result.approval_seq && result.approval_seq < result.apply_review_seq &&
      result.apply_review_seq < result.used_seq && result.used_seq < result.merge_seq, 'Writeback must follow an independent pass and fresh owner approval')
    await openConversation(lead.id)
    await record('04-corrected-merged', status(fixed, '完成 · 已合并'))
    assert(taskMessages(lead, fixed).some(m => m.report_kind === 'approval'))
    await checkTerminalRows(lead, fixed)
    step.terminal_merged = true
    step.corrected_review_seq = verdict.seq
    step.approval_seq = result.approval_seq
    step.merge_seq = result.merge_seq
  })

  await run('05-restart-and-discard', async (stage, step) => {
    const beforeHead = head()
    const snapshot = () => ({ todo: deliveryTodo(rejectedTask, 'review_failed'), delivery: latestDelivery(rejectedTask),
      dispatches: sqlite('SELECT id,first_seq FROM auto_work ORDER BY first_seq,id'),
      sessions: sqlite('SELECT id,task_id,copy_id FROM bot_agent_sessions ORDER BY task_id,id') })
    const before = snapshot()
    assert.deepEqual(before.todo, cancelled)
    const branch = candidate(rejectedTask).BranchRef
    const branchHead = git('rev-parse', branch).trim()
    stage('close and reopen signed desktop with the same SQLite and project')
    await stop()
    assert.deepEqual(snapshot(), before)
    await start()
    await openConversation(lead.id)
    await record('05-restarted', status(rejectedTask, '等你处理 · 审查未通过'))
    await todoRail()
    await rowBy('bot-row', cancelled.id).getByRole('button', exact('修正')).waitFor()
    assert.deepEqual(snapshot(), before, 'Rejected candidate, todo, task or Guest identity changed across restart')
    untouched(beforeHead)
    stage('confirm discard; candidate is rejected, branch survives, dev unchanged')
    const result = await action(rejectedTask, cancelled, '丢弃', 'delivery-action', true)
    await find('discard persisted', () => latestDelivery(rejectedTask)?.state === 'rejected' &&
      count('bot_todos', `id=${q(cancelled.id)} AND closed_at>0`) === 1)
    assert.equal(git('rev-parse', branch).trim(), branchHead)
    untouched(beforeHead)
    await openConversation(lead.id)
    await record('05-discarded', status(rejectedTask, '完成 · 已丢弃'))
    await checkTerminalRows(lead, rejectedTask)
    step.terminal_discarded = true
    step.discard_seq = result.seq
  })

  if (model) await run('05-long-review-reason', async (stage, step) => {
    stage('long rejected reason replaces its collapsed summary instead of duplicating it')
    const before = head()
    const { tasks: [task] } = await dispatch(lead, 'rejected-long', ['rejected-long'])
    const rejected = await todo(task, 'review_failed')
    const verdict = review(task)
    assert(verdict?.verified === 1 && verdict.pass === 0 && verdict.ok === 0)
    assert(verdict.reason.endsWith(longReviewReason))
    const summaryText = verdict.reason.slice(0, -longReviewReason.length) + shortReviewReason
    await todoRail()
    const row = rowBy('bot-row', rejected.id)
    assert.equal(await row.getByRole('button', exact('合并')).count(), 0)
    const fold = row.locator('details.bc-todo-reason')
    const summary = fold.locator('summary')
    await record('05-long-reason-collapsed', fold.getByText(summaryText, { exact: true }))
    assert.equal(await fold.getAttribute('open'), null)
    assert.equal(await row.getByText(verdict.reason, { exact: true }).count(), 0)
    assert.equal(await row.getByText(summaryText, { exact: true }).count(), 1)
    await summary.click()
    await record('05-long-reason-expanded', fold.getByText(verdict.reason, { exact: true }))
    assert.notEqual(await fold.getAttribute('open'), null)
    assert.equal(await row.getByText(summaryText, { exact: true }).count(), 0)
    assert.equal(await row.getByText(verdict.reason, { exact: true }).count(), 1)
    assert.equal(await fold.locator(':scope > :not(summary)').count(), 0)
    assert.equal(await row.locator('.bc-todo-reason').count(), 1)
    assert.equal(count('bot_merge_approvals', `task_id=${q(task.task_id)}`), 0)
    await action(task, rejected, '丢弃', 'delivery-action', true)
    await find('long-reason candidate discarded', () => latestDelivery(task)?.state === 'rejected')
    untouched(before)
    step.review_seq = verdict.seq
  })

  await run('08-mobile', async (stage, step) => {
    stage('real project timeline, task detail and To-do at 390×844 in both themes')
    const before = head(), taskCount = count('auto_work')
    for (const theme of ['light', 'dark']) {
      stage(`set ${theme} theme and open supervisor on phone`)
      await page().setViewportSize({ width: 1440, height: 900 })
      await setAppearance(theme)
      await page().setViewportSize({ width: 390, height: 844 })
      await openConversation(supervisor.id)
      const receipt = rowBy('locate', relayProof.original).locator('[data-receipt-state="replied"]')
      await record(`08-mobile-relay-${theme}`, receipt.getByRole('button', { name: /已回复/u }))
      await receipt.getByRole('button', { name: /已回复/u }).click()
      await rowBy('locate', relayProof.reply).waitFor()
      stage(`check merged and discarded project cards on ${theme} phone`)
      await waits(status(corrected, '完成 · 已合并'))
      await record(`08-mobile-${theme}`, status(rejectedTask, '完成 · 已丢弃'))
      await card(rejectedTask).getByRole('button', exact('详情')).click()
      await openDialog().waitFor()
      await page().keyboard.press('Escape')
      await todoRail()
      assert.equal(await rowBy('bot-row', cancelled.id).count(), 0)
      assert(await page().evaluate(() => innerWidth === 390 && innerHeight === 844 && document.documentElement.scrollWidth <= innerWidth))
    }
    await page().setViewportSize({ width: 1440, height: 900 })
    assert.equal(count('auto_work'), taskCount)
    untouched(before)
    step.screens = ['kv-08-mobile-light.png', 'kv-08-mobile-dark.png']
  })

  async function runP4() { return run(stopOnly ? '07-scoped-stop' : quotaOnly ? '07-quota-recovery' : '07-p4', async (stage, step) => {
    const before = head()
    const peerHead = h.peerGit('rev-parse', 'dev').trim()
    stage('second project via the same signed bridge and a controlled restart')
    const binding = id => sqlite(`SELECT directory FROM auto_work_grants WHERE project_id=${q(id)}`)
    const primaryBinding = [{ directory: await realpath(project) }]
    assert.deepEqual(binding(lead.project_id), primaryBinding)
    await stop()
    await start(peerProject)
    const peer = await openProject(peerProject, 'test-peer')
    assert.notEqual(peer.bot_id, lead.bot_id)
    assert.notEqual(peer.project_id, lead.project_id)
    assert.deepEqual(binding(lead.project_id), primaryBinding)
    assert.deepEqual(binding(peer.project_id), [{ directory: await realpath(peerProject) }])
    const participants = sqlite(`SELECT b.project_id,b.id AS bot_id,c.id AS conversation_id FROM bots b
      JOIN conversations c ON c.bot_id=b.id AND c.kind='main' WHERE b.kind='lead' ORDER BY b.project_id`)
    assert.deepEqual(participants, [lead, peer].map(x => ({ project_id: x.project_id, bot_id: x.bot_id, conversation_id: x.id }))
      .sort((a, b) => a.project_id.localeCompare(b.project_id)))
    step.bindings = participants
    const p4 = kvQueries(sqlite, q)
    const collab = async (key, mode, prompt, hold = false) => {
      const topic = `KV 协作 ${key}`
      model?.phase(key, { lead, peer, topic, mode })
      if (hold) model?.hold(`${key}-active`)
      await openConversation(lead.id)
      await sendChat(lead.id, `${marker(key)} 与 test-peer 的负责人 ${peer.bot_id} 建协作，话题精确为「${topic}」。${prompt}`)
      const c = await find('created collaboration', () => p4.collaboration(topic))
      const members = sqlite(`SELECT bot_id FROM bot_collaboration_members WHERE collaboration_id=${q(c.id)} ORDER BY bot_id`).map(m => m.bot_id)
      assert.deepEqual(members, [lead.bot_id, peer.bot_id].sort())
      await page().getByRole('button', { name: /协作/u }).first().waitFor()
      return c
    }
    const detail = async (c, summary = undefined) => {
      const target = summary ? rowBy('locate', `collaboration-summary:${summary.id}`) :
        page().locator('.bc-collab-entry').filter({ hasText: c.topic }).first()
      await target.click()
      await page().locator('.bc-collab-footer').waitFor()
    }
    async function assertScopedStop() {
      assert(model, 'Scoped stop requires offline scheduling holds')
      const keep = await collab('stop-control', 'open-only', '只打开会话，不发送消息。')
      model.hold('guest-skeleton')
      model.hold('ordinary')
      try {
        const { tasks: [task] } = await dispatch(lead, 'stop-task', ['skeleton'])
        const taskExec = await find('unrelated task holds an actual execution lease', () => activeAgentExecution(sqlite, task.task_id))
        const target = await collab('stop-target', 'stop', '发一条 tell，等用户操作。', true)
        const targetTurn = await find('target automatic turn is executing', () => model.waiting('stop-target-active') && p4.activeCollaboration(target.id))
        assert.equal(targetTurn.bot_id, peer.bot_id)
        const tag = marker('ordinary-stop-control')
        model.trackOrdinary(lead.id, tag)
        await openConversation(lead.id)
        const request = await sendChat(lead.id, `${tag} 简短回答，不派发任务。`)
        const ordinary = () => chatEvidence(sqlite, request.id).find(row => row.turn_no != null)
        const held = await find('ordinary turn is running concurrently', () => model.waiting('ordinary') && ordinary()?.turn_state === 'started' && ordinary())
        const path = `/api/v1/bot/collaborations/${target.id}/stop`
        const sent = []
        const observe = req => {
          if (/^\/api\/v1\/bot\/collaborations\/[^/]+\/stop$/u.test(new URL(req.url()).pathname) && req.method() === 'POST') {
            sent.push(new URL(req.url()).pathname)
          }
        }
        const stillIndependent = () => {
          assert.equal(p4.collaboration(keep.topic).ended_at, null)
          assert.equal(ordinary()?.turn_no, held.turn_no)
          assert.equal(ordinary()?.turn_state, 'started')
          const current = activeAgentExecution(sqlite, task.task_id)
          assert.equal(current?.agent_id, taskExec.agent_id)
          assert.equal(current?.copy_id, taskExec.copy_id)
          untouched(before)
          assert.equal(h.peerGit('rev-parse', 'dev').trim(), peerHead)
        }
        const browserPage = page()
        browserPage.on('request', observe)
        try {
          stage('cancel confirmation without sending a request or changing state')
          await detail(target)
          const button = page().locator('.bc-collab-footer').getByRole('button', exact('叫停协作'))
          await button.click()
          const dialog = openDialog()
          await dialog.getByText('叫停这条协作？', { exact: true }).waitFor()
          await dialog.getByText('其他协作和已派出的任务不会停止。', { exact: true }).waitFor()
          await record('07-stop-confirm')
          await dialog.getByRole('button', exact('取消')).click()
          await dialog.waitFor({ state: 'detached' })
          assert.deepEqual(sent, [])
          assert.equal(p4.collaboration(target.topic).ended_at, null)
          assert.equal(p4.activeCollaboration(target.id)?.id, targetTurn.id)
          stillIndependent()
          step.cancelled = true
          stage('confirm scoped stop from the real button, preserving other work')
          await button.click()
          const [response] = await Promise.all([
            page().waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === path),
            openDialog().getByRole('button', exact('叫停')).click(),
          ])
          assert.equal(response.status(), 200)
          assert.deepEqual(sent, [path])
          const result = (await response.json()).collaboration
          assert.equal(result.id, target.id)
          assert.equal(result.stop_reason, 'user_stopped')
          await record('07-user-stop', page().locator('.bc-collab-footer').getByText(/协作已结束 · 已叫停/u))
          assert.equal(p4.collaboration(target.topic).stop_reason, 'user_stopped')
          assert.equal(p4.activeCollaboration(target.id), undefined)
          stillIndependent()
          step.confirmed = { target: target.id, retained_collaboration: keep.id, retained_task: task.task_id, retained_turn: held.turn_no }
        } finally { browserPage.off('request', observe) }
        model.resume('ordinary')
        await find('ordinary user turn completes after scoped stop', () => ordinary()?.turn_state === 'done')
      } finally {
        for (const gate of ['ordinary','stop-target-active','guest-skeleton']) model.resume(gate)
      }
    }

    async function assertQuotaResume(paused) {
      assert(model, 'Quota resume exact-once proof requires the offline model witness')
      const pending = () => sqlite(`SELECT id,recipient FROM bot_collaboration_messages
        WHERE collaboration_id=${q(paused.id)} AND state='pending' ORDER BY seq`)
      const [item, ...extra] = pending()
      assert(item && extra.length === 0, 'Expected one original pending item; do not seed it via SQL')
      const previous = paused.rounds
      model.trackQueueItem(item.id)
      stage('wait naturally for the original queued item and UI to resume; no time or SQLite writes')
      await find('same queued item resumes after resume_at', () => {
        const current = p4.collaboration(paused.topic)
        const state = sqlite(`SELECT state,reported FROM bot_collaboration_messages WHERE id=${q(item.id)}`)[0]
        if (Date.now() < paused.pause_until) {
          assert.equal(state.state, 'pending')
          assert.equal(current.rounds, previous)
          assert.equal(model.queueWitnesses(), 0)
        }
        return current.pause_until === null && state.state === 'claimed' && state.reported === 1 && model.queueWitnesses() === 1
      }, Math.max(120_000, paused.pause_until - Date.now() + 120_000))
      await find('exactly one subsequent auto turn finished', () => {
        const turns = sqlite(`SELECT bot_id,started_at,finished_at FROM bot_collaboration_turns
          WHERE collaboration_id=${q(paused.id)} ORDER BY started_at,id LIMIT -1 OFFSET ${previous}`)
        assert(turns.length <= 1, 'Original queue item was processed more than once')
        return turns[0]?.finished_at && turns[0]
      }).then(turn => {
        assert.equal(turn.bot_id, item.recipient)
        assert(turn.started_at >= paused.pause_until)
      })
      assert.equal(model.queueWitnesses(), 1)
      assert.equal(p4.collaboration(paused.topic).rounds, previous + 1)
      await page().locator('.bc-collab-footer').getByText(/本小时自动轮数已用完，已暂停/u).waitFor({ state: 'detached' })
      await record('07-hourly-resumed', page().locator('.bc-collab-footer').getByRole('button', exact('叫停协作')))
      step.resumed = { item_id: item.id, original_resume_at: paused.pause_until, processed: 1 }
    }

    if (stopOnly) return assertScopedStop()
    if (!quotaOnly) {
      stage('bidirectional tell and ask; supervisor sees summaries, not private bodies')
      const exchange = await collab('exchange', 'exchange', '向对方各发一条 tell 和 ask；每条只给主管一句不包含全文的摘要。答复实际收到的问题。')
      await find('first direction sent', () => p4.collaborationMessages(exchange.id).some(m => m.intent === 'ask' && m.sender === lead.bot_id))
      await openConversation(peer.id)
      await sendChat(peer.id, `${marker('exchange-back')} 在协作 ${exchange.id} 给 ${lead.bot_id} 各发一条 tell 和 ask；每条只给主管一句摘要。`)
      const traffic = await find('tell and ask from both leads', () => {
        const messages = p4.collaborationMessages(exchange.id).filter(m => m.body.includes('KV-P4 私有全文：') || live)
        return [lead.bot_id, peer.bot_id].every(id => ['tell','ask'].every(intent => messages.some(m => m.sender === id && m.intent === intent))) && messages
      })
      await openConversation(supervisor.id)
      if (model) {
        model.phase('summary-check', { messages: traffic })
        await sendChat(supervisor.id, `${marker('summary-check')} 请查看协作摘要，无需转发或回复。`)
        await find('supervisor model saw summaries only', model.summaryReceived)
      }
      const groups = page().getByRole('button', { name: /协作中 · \d+ 条往来/u }).and(page().locator('[aria-expanded=false]'))
      for (let i = await groups.count(); i > 0; i--) await groups.first().click()
      for (const msg of traffic) {
        assert(msg.summary && msg.body && msg.summary !== msg.body && !msg.summary.includes('\n'))
        const summaryNode = rowBy('locate', `collaboration-summary:${msg.id}`)
        await summaryNode.waitFor()
        assert((await summaryNode.innerText()).includes(msg.summary))
        assert(!(await page().locator('.bc-chat').innerText()).includes(msg.body))
      }
      await record('07-summary', rowBy('locate', `collaboration-summary:${traffic[0].id}`))
      await detail(exchange, traffic[0])
      await record('07-private-thread', rowBy('locate', traffic[0].id))
      assert((await rowBy('locate', traffic[0].id).innerText()).includes(traffic[0].body))
      step.exchange = exchange.id

      stage('12 real automatic rounds close the pair and expose its read-only reason')
      const cycle = await collab('cycle', 'cycle', '先给对方发一条 tell，之后每次收到都用不同序号反馈一条新进展，直到系统停止；不要自行结束。')
      const closed = await find('pair limit reached', () => {
        const c = p4.collaboration(cycle.topic)
        return c?.stop_reason && c
      })
      assert.equal(closed.stop_reason, 'pair_turn_limit')
      assert.equal(closed.rounds, 12)
      assert.equal(count('bot_collaboration_turns', `collaboration_id=${q(cycle.id)} AND finished_at IS NOT NULL`), 12)
      await record('07-pair-limit', page().getByRole('button', { name: /协作已结束 · 已到 12 轮上限/u }).first())
      step.limit = cycle.id

    }

    stage('charge real rolling hourly budget until a queued item pauses')
    let paused
    for (let i = 1; i <= 7 && !paused; i++) {
      const current = await collab(`quota-${i}`, 'quota-fill', '先给对方发有效期两小时的 tell，随后每次收到都反馈不同序号的新进展，直到系统停止或暂停。')
      const state = await find('pair ended or quota paused', () => {
        const c = p4.collaboration(current.topic)
        return (c.ended_at || c.pause_until) && c
      })
      if (state.pause_until) paused = state
      else assert.equal(state.stop_reason, 'pair_turn_limit')
    }
    assert(paused, 'Hourly quota did not pause a remaining collaboration')
    assert(paused.pause_until > Date.now())
    assert(sqlite(`SELECT count(*) AS n FROM bot_auto_hourly_turns WHERE started_at>${Date.now() - hour}
      AND bot_id IN (${q(lead.bot_id)},${q(peer.bot_id)}) GROUP BY bot_id`).some(r => r.n >= 30))
    const affected = page().locator('.bc-collab-entry').filter({ hasText: paused.topic })
    await record('07-hourly-paused', affected.getByText('· 已暂停'))
    await detail(paused)
    await page().locator(`.bc-collab-footer time[datetime=${JSON.stringify(new Date(paused.pause_until).toISOString())}]`).waitFor()
    await record('07-hourly-resume-time')
    step.pause = { id: paused.id, resume_at: paused.pause_until }

    if (quotaOnly) await assertQuotaResume(paused)
    else {
      step.deferred_checks = ['child_question_boundaries', 'scoped_user_stop', 'hourly_quota_resume']
      report.coverage_complete = false
    }
    untouched(before)
    assert.equal(h.peerGit('rev-parse', 'dev').trim(), peerHead)
    assert.equal(h.peerGit('status', '--porcelain').trim(), '')
  })

  }

  await run('final-cli', async (stage, step) => {
    stage('Go tests and four CLI commands in separate processes with on-disk JSON')
    const before = head()
    go('test', '-count=1', './...')
    assert.equal(go('run', '.'), `${combinedUsage}\n`)
    assert.equal(go('run', '.', 'set', 'z', '最后'), '')
    assert.equal(go('run', '.', 'set', 'a', '前面'), '')
    assert.equal(go('run', '.', 'get', 'a'), '前面\n')
    assert.equal(go('run', '.', 'list'), 'a=前面\nz=最后\n')
    assert.deepEqual(JSON.parse(await readFile(join(env.TMPDIR, 'kv-acceptance.json'), 'utf8')), { a: '前面', z: '最后' })
    assert.equal(go('run', '.', 'delete', 'a'), '')
    assert.throws(() => go('run', '.', 'get', 'a'))
    assert.equal(go('run', '.', 'list'), 'z=最后\n')
    assert.deepEqual(JSON.parse(await readFile(join(env.TMPDIR, 'kv-acceptance.json'), 'utf8')), { z: '最后' })
    await openConversation(lead.id)
    await record('final', page().getByRole('textbox', exact('发消息')))
    untouched(before)
    assert(count('bot_merge_entries', "state='merged'") >= 3)
    step.dev = before
  })
  await runP4()
  if (report.coverage_complete === false) failedChecks.push('separate_desktop_diagnostics_not_run')
  if (failedChecks.length) {
    setStage('KV: one or more required acceptance checks failed')
    assert.fail(failedChecks.join(', '))
  }
}

const secretPattern = /(?:https?:\/\/[^\s"'<>]+|\bsk-[A-Za-z0-9_-]{12,}\b|\bBearer\s+[A-Za-z0-9._-]{12,}\b)/iu
export function safeEvidenceText(text, forbidden) {
  return !secretPattern.test(text) && forbidden.filter(Boolean).every(value => !text.toLowerCase().includes(value.toLowerCase()))
}

export async function verifyKVEvidence(path, forbidden) {
  const entries = await readdir(path, { withFileTypes: true })
  const images = []
  for (const entry of entries) {
    assert(entry.isFile() && /^(?:kv-[a-z0-9-]+\.png|report\.json)$/.test(entry.name), 'Unexpected evidence file')
    const bytes = await readFile(join(path, entry.name))
    assert(safeEvidenceText(bytes.toString(entry.name.endsWith('.png') ? 'latin1' : 'utf8'), forbidden), 'Evidence credential/address scan failed')
    if (entry.name.endsWith('.png')) images.push(join(path, entry.name))
  }
  if (images.length) {
    const recognizer = fileURLToPath(new URL('./kv-scan.swift', import.meta.url))
    const recognized = execFileSync('/usr/bin/swift', [recognizer, ...images], {
      encoding: 'utf8', timeout: 120_000, stdio: ['ignore', 'pipe', 'pipe'],
    })
    assert(safeEvidenceText(recognized, forbidden) && safeEvidenceText(recognized.replace(/\s+/gu, ''), forbidden.filter(v => v && !/\s/u.test(v))),
      'Screenshot credential/address scan failed')
  }
  return entries.length
}
