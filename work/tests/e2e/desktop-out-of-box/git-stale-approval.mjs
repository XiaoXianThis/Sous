// Standalone, offline signed acceptance. Run from this directory with
// SOUS_TEST_E2E_BUNDLE, SOUS_TEST_CHROMIUM, and OOB_KV_GO_CACHE set:
//   node git-stale-approval.mjs
// The Go cache must come from a trusted earlier fixture run. No HTTP routes
// are mocked and the isolated workspace database is only read.
import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { constants } from 'node:fs'
import { copyFile, lstat, mkdir, mkdtemp, readFile, realpath, stat, writeFile } from 'node:fs/promises'
import { basename, join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { setTimeout as delay } from 'node:timers/promises'
import { installDesktopBridge } from './desktop-bridge.mjs'
import { assertNoGuestMachines } from './guest-shutdown.mjs'
import { jobs, marker, ownerApproval, sources, toolchain } from './kv-fixture.mjs'
import { startKVModel } from './kv-model.mjs'
import { closedRows, rows } from './sqlite-evidence.mjs'
import { exerciseChildAsk, verifyKVEvidence } from './kv-project.mjs'
import { serialPhaseGuard } from './serial-phase-guard.mjs'
import { plainReviewOutput, runPlainReviewRefresh } from './plain-review-refresh.mjs'

const exact = name => ({ name, exact: true })
const quote = s => `'${s.replaceAll("'", "''")}'`
const pinVersion = /^[0-9a-f]{64}$/u
const ref = 'refs/heads/dev'

export async function exerciseGitApproval(h) {
  h.stage('two independently opened old previews')
  const old = await h.open('a')
  const oldB = await h.open('b')
  assert.match(old.approval_version, pinVersion)
  assert.deepEqual(oldB, old)
  const before = await h.head()
  assert.equal(old.target_oid, before.commit)
  assert.deepEqual(await h.ledger(), [])
  assert.deepEqual(h.writes(), [])

  h.stage('owner advances target without changing the tree')
  await h.advance()
  const moved = await h.head()
  assert.notEqual(moved.commit, before.commit)
  assert.equal(moved.tree, before.tree)
  h.stage('second page submits old pin; queue discovers target_moved')
  const probe = await h.confirm('b', oldB, 202)
  assert(probe.approval_id)
  await h.waitMoved()
  assert.deepEqual(await h.head(), moved)
  const oldLedger = [{ id: probe.approval_id, consumed: false, uses: 0 }]
  assert.deepEqual(await h.ledger(), oldLedger)

  h.stage('first page rejects stale pin and refreshes without resending')
  const denied = await h.confirm('a', old, 409, true)
  assert.equal(denied.error?.code, 'stale_version')
  await h.waitStale('a')
  assert.deepEqual(await h.head(), moved)
  assert.deepEqual(await h.ledger(), oldLedger)
  assert.deepEqual(h.writes(), ['b', 'a'])
  await h.close('a')

  h.stage('real todo requeue; no writeback until another explicit confirmation')
  await h.requeue(old.candidate_rev)
  const fresh = await h.open('a')
  assert.match(fresh.approval_version, pinVersion)
  assert.notEqual(fresh.approval_version, old.approval_version)
  assert.equal(fresh.candidate_rev, old.candidate_rev)
  assert.equal(fresh.candidate_oid, old.candidate_oid)
  assert.equal(fresh.target_oid, moved.commit)
  assert.deepEqual(await h.head(), moved)
  assert.deepEqual(await h.ledger(), oldLedger)
  assert.deepEqual(h.writes(), ['b', 'a'])

  h.stage('new approval consumed once; Git matches the reviewed tree')
  const accepted = await h.confirm('a', fresh, 202)
  assert(accepted.approval_id && accepted.approval_id !== probe.approval_id)
  await h.waitMerged(fresh, moved, accepted.approval_id)
  const final = await h.head()
  assert.notEqual(final.commit, moved.commit)
  assert.equal(final.tree, fresh.candidate_tree_oid)
  assert.deepEqual(await h.ledger(), [...oldLedger, { id: accepted.approval_id, consumed: true, uses: 1 }])
  assert.deepEqual(h.writes(), ['b', 'a', 'a'])
  return { candidate_revision: fresh.candidate_rev, stale_status: 409, approvals: 2, consumed: 1, merge_posts: 3 }
}

async function runSigned(mode) {
  const serial = mode !== undefined, includeChild = mode === '--serial-child'
  assert.notEqual(process.env.OOB_KV_LIVE, '1', 'Signed approval scenarios are offline only')
  const root = fileURLToPath(new URL('../../../../', import.meta.url))
  const input = ['SOUS_TEST_E2E_BUNDLE', 'SOUS_TEST_CHROMIUM', 'OOB_KV_GO_CACHE']
  for (const key of input) assert(process.env[key], `Set ${key} before starting`)
  const [bundle, chromiumPath, cache] = await Promise.all(input.map(key => realpath(resolve(process.env[key]))))
  assert.equal(basename(bundle), 'sous.app')
  const path = execFileSync('getconf', ['PATH'], { encoding: 'utf8' }).trim()
  const command = (name, argv, env = { PATH: path }) => execFileSync(name, argv, { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim()
  command('codesign', ['--verify', '--deep', '--strict', bundle])
  assert.equal(command('plutil', ['-extract', 'CFBundleShortVersionString', 'raw', '-o', '-', join(bundle, 'Contents/Info.plist')]), 'dev')
  const build = JSON.parse(await readFile(join(bundle, 'Contents/Resources/web/build-info.json'), 'utf8'))
  assert.match(build.commit, /^[0-9a-f]{12}$/u)
  assert.equal(build.dirty, false)
  const runs = join(root, 'work/tmp/desktop-out-of-box/runs')
  const checkSpace = folder => {
    const blocks = Number(command('df', ['-kP', folder]).split('\n').at(-1).trim().split(/\s+/u)[3])
    assert(Number.isSafeInteger(blocks) && blocks >= 4 * 1024 * 1024, 'At least 4 GiB available is required before desktop/Guest launch')
    return blocks
  }
  const available = checkSpace(root)
  if (serial) command('git', ['-C', root, 'merge-base', '--is-ancestor', '5aeabda7143e72cc6c6e147d8505d02ba0df8e81', build.commit])
  if (includeChild) command('git', ['-C', root, 'merge-base', '--is-ancestor', 'd006b6001f49d1b6ee5afeeb37da41f743076500', build.commit])
  await mkdir(runs, { recursive: true, mode: 0o700 })
  const run = await mkdtemp(join(runs, 'git-stale-'))
  const state = join(run, 'state'), evidence = join(run, 'evidence'), home = join(state, 'sous'), project = join(state, 'test-project')
  const env = { PATH: path, HOME: join(state, 'user'), TMPDIR: join(state, 'tmp'), SOUS_HOME: home,
    SOUS_LOG_DIR: join(state, 'logs'), SOUS_E2E_PROJECT: project, GIT_CONFIG_NOSYSTEM: '1' }
  const report = { mode: includeChild ? 'git-plain-child' : serial ? 'git-and-plain-approval' : 'git-stale-approval', available_kib: available, web_commit: build.commit, status: 'fail', stage: 'isolated setup', blocked_external_requests: 0 }
  const stage = name => { report.stage = name }
  let model, browser, context, app, exited, origin, plain, failed = false
  const git = (...args) => command('git', ['-C', project, ...args], env)
  const database = join(home, 'workspace/hub.db')
  const sqlite = sql => rows(database, sql, env)
  const guard = includeChild ? serialPhaseGuard(sqlite, sql => {
    assert(!app && !context && !origin, 'Close desktop, browser session, and Hub before reading the checkpoint')
    return closedRows(database, sql, env)
  }) : undefined
  const scope = lead => ({ project_id: lead.project_id, bot_id: lead.bot_id, conversation_id: lead.id })
  const checkpoints = includeChild ? (report.checkpoints = []) : undefined
  const commit = msg => git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', '-c', 'commit.gpgsign=false', 'commit', '--quiet', '--allow-empty', '-m', msg)
  const head = () => ({ commit: git('rev-parse', ref), tree: git('rev-parse', `${ref}^{tree}`) })
  const poll = async (name, test, ms = 120_000) => {
    const end = Date.now() + ms
    do {
      if (app && (app.exitCode !== null || app.signalCode !== null)) throw new Error('Desktop exited early')
      const result = await test()
      if (result) return result
      await delay(200)
    } while (Date.now() < end)
    throw new Error(`${name} timed out`)
  }
  const json = async response => {
    assert.equal(new URL(response.url()).origin, origin)
    return response.json()
  }
  const matches = (r, pathname, method) => {
    const url = new URL(r.url())
    return url.origin === origin && url.pathname === pathname && r.request().method() === method
  }
  const button = (owner, name) => owner.getByRole('button', exact(name))
  async function startDesktop(selected) {
    checkSpace(state)
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, serviceWorkers: 'block' })
    context.setDefaultTimeout(20_000)
    app = spawn(join(bundle, 'Contents/MacOS/sous-desktop'), ['--e2e'], { env: { ...env, SOUS_E2E_PROJECT: selected }, cwd: state, stdio: 'ignore' })
    exited = new Promise(done => { app.once('exit', done); app.once('error', done) })
    await poll('private bridge ready', () => stat(join(home, 'e2e-login.json')).then(s => s.isFile(), e => { if (e.code !== 'ENOENT') throw e }), 32_000)
    const desktop = await installDesktopBridge(context, home)
    origin = new URL(desktop).origin
    await context.route('**/*', route => {
      if (new URL(route.request().url()).origin === origin) return route.continue()
      report.blocked_external_requests++
      return route.abort()
    })
    const a = await context.newPage()
    const [login, entry] = await Promise.all([
      a.waitForResponse(r => matches(r, '/api/v1/auth/desktop', 'POST')), a.goto(desktop),
    ])
    assert.equal(login.status(), 200)
    assert.equal(entry.status(), 200)
    return a
  }
  async function stopDesktop() {
    try { await context?.close() } finally {
      context = undefined
      if (app?.pid && app.exitCode === null && app.signalCode === null) app.kill('SIGTERM')
      if (exited) assert(await Promise.race([exited.then(() => true), delay(50_000, false, { ref: false })]), 'Desktop exit not confirmed')
    }
    if (origin) {
      const end = Date.now() + 10_000
      let stopped = false
      do {
        try { await fetch(`${origin}/api/v1/me`, { signal: AbortSignal.timeout(500), redirect: 'error' }) }
        catch (error) {
          if (error.cause?.code === 'ECONNREFUSED') { stopped = true; break }
        }
        await delay(200)
      } while (Date.now() < end)
      assert(stopped, 'Hub exit not confirmed')
    }
    if (app?.pid) {
      try { assertNoGuestMachines(home, bundle) }
      catch (error) { report.cleanup = error.code === 'isolated_guest_remaining' ? error.code : 'guest_exit_unconfirmed'; throw error }
    }
    app = exited = origin = undefined
  }
  function waitHTTP(page, pathname, method) {
    return page.waitForResponse(r => matches(r, pathname, method))
  }
  async function bind(page, selected) {
    await button(page, '新建项目').click()
    const [created] = await Promise.all([
      waitHTTP(page, '/api/v1/projects', 'POST'), button(page, '选择本机文件夹').click(),
    ])
    assert(created.ok())
    const dir = await realpath(selected)
    return poll('bound project lead', () => sqlite(`SELECT c.id,b.id AS bot_id,b.project_id FROM conversations c
      JOIN bots b ON b.id=c.bot_id JOIN auto_work_grants g ON g.project_id=b.project_id
      WHERE c.kind='main' AND b.kind='lead' AND g.directory=${quote(dir)}`)[0])
  }
  async function sendChat(page, id, text) {
    await button(page, '消息').click()
    await page.locator(`[data-bot-row=${JSON.stringify(id)}]`).getByRole('button').click()
    const composer = page.getByRole('textbox', exact('发消息'))
    await composer.fill(text)
    const [sent] = await Promise.all([waitHTTP(page, `/api/v1/conversations/${id}/messages`, 'POST'), composer.press('Enter')])
    assert.equal(sent.status(), 202)
    const { message_id: message } = await json(sent)
    assert(message)
    return poll('committed owner message', () => sqlite(`SELECT id,message_seq FROM bot_messages
      WHERE id=${quote(message)} AND conversation_id=${quote(id)} AND origin='user'`)[0])
  }
  try {
    for (const dir of [state, evidence, home, project, env.HOME, env.TMPDIR, env.SOUS_LOG_DIR]) await mkdir(dir, { mode: 0o700 })
    git('init', '--quiet', '--initial-branch=dev')
    await mkdir(join(project, '.sous'), { mode: 0o700 })
    await writeFile(join(project, '.sous', 'toolchains'), toolchain, { flag: 'wx' })
    git('add', '--', '.sous/toolchains')
    commit('Seed only the fixture toolchain pin')
    model = await startKVModel({ userMessage: ({ lead, key }) => sqlite(`SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
      WHERE b.origin='user' AND b.conversation_id=${quote(lead.id)} AND instr(m.content,${quote(marker(key))})=1
      ORDER BY b.message_seq DESC LIMIT 1`)[0]?.id,
      scenarioOutput: body => plain ? plainReviewOutput(body, plain, ({ lead, fixture }) => lead && sqlite(`SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
        WHERE b.origin='user' AND b.conversation_id=${quote(lead.id)} AND m.content=${quote(fixture.instruction)} ORDER BY b.message_seq DESC LIMIT 1`)[0]?.id) : undefined,
    })
    const { chromium } = await import('playwright-core')
    browser = await chromium.launch({ executablePath: chromiumPath })
    stage('signed desktop login and offline model configuration')
    const a = await startDesktop(project)
    await a.getByRole('button', { name: /^自定义/u }).click()
    const form = a.getByRole('form', exact('选择模型'))
    await form.getByLabel('接口类型').selectOption('openai-responses')
    await form.getByLabel('地址').fill(model.config.url)
    const field = form.getByLabel('模型', { exact: true })
    if (await field.evaluate(el => el.tagName === 'SELECT')) await field.selectOption(model.config.model)
    else await field.fill(model.config.model)
    const [saved] = await Promise.all([
      a.waitForResponse(r => matches(r, '/api/v1/supervisor/model', 'PUT'), { timeout: 120_000 }), button(form, '开始').click(),
    ])
    assert(saved.ok())
    stage('bind isolated Git fixture and dispatch one owner-gated Codex task')
    const lead = await bind(a, project)
    guard?.begin('git', [scope(lead)])
    // The launcher requires a fresh Home to be empty. Seed only after login.
    const images = join(home, 'toolchains')
    await mkdir(images, { recursive: true, mode: 0o700 })
    for (const name of ['go-1.27.4-3392582988a2.img', 'go-1.27.4-3392582988a2.img.sha256']) {
      const file = join(cache, name)
      assert((await lstat(file)).isFile(), 'Expected trusted cached Go image and digest')
      await copyFile(file, join(images, name), constants.COPYFILE_EXCL | constants.COPYFILE_FICLONE)
    }
    checkSpace(state)
    model.phase('skeleton', { lead, jobs: ['skeleton'] })
    const gitRequest = await sendChat(a, lead.id, `${marker('skeleton')} ${jobs.skeleton[0]}：${jobs.skeleton[1]}\n${ownerApproval}\n验收命令：go test ./...。`)
    guard?.ownerRequest(scope(lead), gitRequest)
    const message = gitRequest.id
    const task = await poll('exact committed delegate effect', () => {
      const effects = sqlite(`SELECT s.effect_ref AS id FROM bot_turn_steps s JOIN bot_turns t USING(conversation_id,turn_no)
        WHERE s.conversation_id=${quote(lead.id)} AND s.tool='delegate' AND s.state='committed'
          AND EXISTS(SELECT 1 FROM json_each(t.inputs) i WHERE json_extract(i.value,'$.id')=${quote(message)})`)
      assert(effects.length <= 1, 'Duplicate dispatch')
      return effects[0]?.id
    })
    const detailPath = `/api/v1/auto-tasks/${task}`, mergePath = `${detailPath}/merge`
    const get = async pathname => {
      const response = await context.request.get(new URL(pathname, origin).href, { maxRedirects: 0, timeout: 5_000 })
      assert(response.ok(), `GET ${pathname} returned ${response.status()}`)
      return json(response)
    }
    assert.equal((await get(detailPath)).helper, 'codex')
    const b = await context.newPage()
    const landing = await b.goto(new URL('/desktop', origin).href) // same cookie jar; do not redeem a second bridge grant
    assert.equal(landing.status(), 200)
    const pages = { a, b }, posts = []
    for (const [key, page] of Object.entries(pages)) page.on('request', r => { if (new URL(r.url()).origin === origin && new URL(r.url()).pathname === mergePath && r.method() === 'POST') posts.push(key) })
    const dialog = page => page.getByRole('dialog').and(page.locator('[data-state=open]'))
    const todo = reason => poll(`${reason} todo`, async () => {
      const entries = (await get('/api/v1/todos?kind=blocked_change')).todos.filter(x => x.source_id === task && x.merge_todo?.reason === reason)
      assert(entries.length <= 1, 'Duplicate todo')
      return reason === 'needs_review' ? entries.find(x => x.merge_todo.approval_pin) : entries[0]
    })
    const row = async (page, item) => {
      const tab = button(page, '待办')
      if (await tab.getAttribute('aria-current') !== 'page') await tab.click()
      return page.locator(`[data-bot-row=${JSON.stringify(item.id)}]`)
    }
    const ledger = () => sqlite(`SELECT a.id,(a.consumed_by<>'') AS consumed,
        (SELECT count(*) FROM events e WHERE e.type='bot.agent.merge.approval.used' AND json_extract(e.payload,'$.ID')=a.id) AS uses
      FROM bot_merge_approvals a WHERE a.task_id=${quote(task)} ORDER BY a.approval_seq`).map(x => ({ ...x, consumed: Boolean(x.consumed) }))
    report.result = await exerciseGitApproval({ stage, head, ledger, writes: () => [...posts],
      advance: () => { assert.equal(git('status', '--porcelain'), ''); commit('Advance owner target without changing the tree') },
      open: async key => {
        const p = pages[key], item = await todo('needs_review'), container = await row(p, item)
        const [read] = await Promise.all([p.waitForResponse(r => matches(r, detailPath, 'GET') && r.ok()), button(container, '合并').click()])
        const pin = (await json(read)).merge?.approval
        assert.deepEqual(pin, item.merge_todo.approval_pin)
        await button(dialog(p), '合并').waitFor()
        return pin
      },
      confirm: async (key, pin, status, refresh = false) => {
        const p = pages[key]
        // Register the read waiter before the click; only a GET requested after
        // the stale POST response is evidence that the dialog refreshed.
        let rejected = false
        const readsAfterStale = new Set()
        const observed = r => { if (matches(r, mergePath, 'POST') && r.status() === 409) rejected = true }
        const requested = request => {
          if (rejected && new URL(request.url()).origin === origin && new URL(request.url()).pathname === detailPath && request.method() === 'GET') readsAfterStale.add(request)
        }
        p.on('response', observed)
        p.on('request', requested)
        try {
          const [response] = await Promise.all([
            p.waitForResponse(r => matches(r, mergePath, 'POST')),
            button(dialog(p), '合并').click(),
            ...(refresh ? [p.waitForResponse(r => readsAfterStale.has(r.request()) && r.ok())] : []),
          ])
          assert.equal(response.status(), status)
          assert.deepEqual(response.request().postDataJSON(), pin)
          return json(response)
        } finally {
          p.off('response', observed)
          p.off('request', requested)
        }
      },
      waitMoved: async () => {
        await todo('ref_moved')
        const { merge } = await get(detailPath)
        assert.equal(merge?.state, 'blocked')
        assert.equal(merge?.blocked_code, 'ref_moved')
        assert.equal(merge.approval, undefined)
        assert.deepEqual(sqlite(`SELECT json_extract(record,'$.BlockedCode') AS code FROM bot_merge_entries
          WHERE task_id=${quote(task)} AND state='blocked'`), [{ code: 'target_moved' }])
      },
      waitStale: async key => {
        const panel = dialog(pages[key])
        await panel.getByText('审批信息已更新，请重新查看并确认。', { exact: true }).waitFor()
        assert.equal(await button(panel, '合并').count(), 0)
      },
      close: async key => {
        const p = pages[key]
        await button(dialog(p), '关闭').click()
        await p.getByRole('dialog').waitFor({ state: 'detached' })
      },
      requeue: async revision => {
        const container = await row(a, await todo('ref_moved'))
        const [result] = await Promise.all([
          a.waitForResponse(r => matches(r, `${detailPath}/delivery-action`, 'POST')), button(container, '重排').click(),
        ])
        assert.equal(result.status(), 202)
        assert.deepEqual(result.request().postDataJSON(), { action: 'requeue', candidate_rev: revision })
        assert((await json(result)).seq > 0)
      },
      waitMerged: async (fresh, moved, id) => {
        await poll('merged task and consumed receipt', async () => (await get(detailPath)).merge?.state === 'merged' && ledger().some(x => x.id === id && x.consumed))
        assert.equal(git('rev-parse', `${ref}^1`), moved.commit)
        assert.equal(git('rev-list', '--first-parent', '--count', `${moved.commit}..${ref}`), '1')
        assert.equal(git('status', '--porcelain'), '')
        for (const [file, bytes] of Object.entries(sources)) {
          const merged = execFileSync('git', ['-C', project, 'show', `${ref}:${file}`], { env })
          assert.deepEqual(merged, Buffer.from(bytes), `Merged bytes differ from canonical fixture: ${file}`)
        }
        assert.equal(fresh.target_oid, moved.commit)
      },
    })
    if (serial) {
      assert.equal(report.blocked_external_requests, 0)
      assert.equal(model.counts().unexpected_requests, 0)
      stage('stop Git desktop before restarting in the same isolated Home')
      await stopDesktop()
      if (guard) { stage('prove Git phase drained'); checkpoints.push(guard.finish()) }
      const outside = await mkdtemp('/private/tmp/sous-plain-review-')
      await writeFile(join(state, 'plain-project-path'), `${outside}\n`, { mode: 0o600, flag: 'wx' })
      report.plain_project_retained = true
      plain = {}
      const p = await startDesktop(outside)
      report.plain = await runPlainReviewRefresh({ project: outside, sqlite, poll,
        page: () => p, setStage: stage, sendChat: async (id, text) => {
          checkSpace(state)
          checkSpace(outside)
          const request = await sendChat(p, id, text)
          guard?.ownerRequest(scope(plain.lead), request)
          return request
        },
        openPlainProject: async fixture => {
          plain.fixture = fixture
          plain.lead = await bind(p, outside)
          guard?.begin('plain', [scope(plain.lead)])
          return plain.lead
        },
        todoRail: async () => {
          const tab = button(p, '待办')
          if (await tab.getAttribute('aria-current') !== 'page') await tab.click()
        },
        rowBy: (key, id) => p.locator(`[data-${key}=${JSON.stringify(id)}]`),
        openDialog: () => dialog(p),
        openApproval: async (task, trigger) => {
          const [read] = await Promise.all([waitHTTP(p, `/api/v1/auto-tasks/${task.task_id}`, 'GET'), trigger.click()])
          assert(read.ok())
          const pin = (await json(read)).merge?.approval
          assert.match(pin?.approval_version ?? '', pinVersion)
          return pin
        },
        checkApproval: (response, pin) => {
          assert.equal(response.status(), 202)
          assert.deepEqual(response.request().postDataJSON(), pin)
        },
      })
    }
    if (guard) {
      assert.equal(report.blocked_external_requests, 0)
      assert.equal(model.counts().unexpected_requests, 0)
      stage('stop ordinary-directory desktop and prove phase drained')
      await stopDesktop()
      checkpoints.push(guard.finish())
      assert.equal(model.counts().unexpected_requests, 0)
      plain = undefined
      const childProject = join(state, 'test-child')
      await mkdir(childProject, { mode: 0o700 })
      const childGit = (...args) => command('git', ['-C', childProject, ...args], env)
      childGit('init', '--quiet', '--initial-branch=dev')
      // Child only asks and must not change files; use the same trusted cached
      // toolchain pin as the standalone Child case, without recopying the image.
      await mkdir(join(childProject, '.sous'), { mode: 0o700 })
      await writeFile(join(childProject, '.sous/toolchains'), toolchain, { flag: 'wx' })
      childGit('add', '--', '.sous/toolchains')
      childGit('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', '-c', 'commit.gpgsign=false', 'commit', '--quiet', '-m', 'Seed only the Child toolchain pin')
      const head = () => childGit('rev-parse', 'dev')
      assert.equal(childGit('ls-tree', '-r', '--name-only', 'dev'), '.sous/toolchains')
      stage('start a fresh signed Child browser session in the same test Home')
      const p = await startDesktop(childProject)
      const childLead = await bind(p, childProject)
      guard.begin('child', [scope(childLead)])
      const step = report.child = {}
      const rowBy = (key, id) => p.locator(`[data-${key}=${JSON.stringify(id)}]`)
      const childEvidence = join(evidence, 'child')
      await mkdir(childEvidence, { mode: 0o700 })
      await exerciseChildAsk({ model, lead: childLead, head, sqlite, q: quote, find: poll, rowBy,
        count: (table, where) => sqlite(`SELECT count(*) AS n FROM ${table} WHERE ${where}`)[0].n,
        dispatch: async (lead, key, kinds) => {
          checkSpace(state)
          model.phase(key, { lead, jobs: kinds })
          const request = await sendChat(p, lead.id, `${marker(key)} ${jobs.question[0]}：${jobs.question[1]}\n${ownerApproval}`)
          guard.ownerRequest(scope(lead), request)
          const child = await poll('one Child task in the isolated project', () => {
            const tasks = sqlite(`SELECT id AS task_id,helper FROM auto_work WHERE project_id=${quote(lead.project_id)}
              AND bot_id=${quote(lead.bot_id)} AND first_seq>=${request.message_seq}`)
            assert(tasks.length <= 1, 'Duplicate Child task')
            return tasks[0]
          })
          assert.equal(child.helper, 'codex')
          return { request, tasks: [child] }
        },
        copyReady: (agent, epoch) => {
          assert(/^[A-Za-z0-9_-]+$/u.test(agent) && Number.isSafeInteger(epoch) && epoch > 0)
          return lstat(join(home, 'agent-runs', `${agent}-${epoch}-launch`, 'copy-ready.json'))
            .then(x => x.isFile(), e => { if (e.code !== 'ENOENT') throw e; return false })
        },
        get: path => context.request.get(new URL(path, origin).href, { maxRedirects: 0, timeout: 5000 }),
        todoRail: async () => {
          const tab = button(p, '待办')
          if (await tab.getAttribute('aria-current') !== 'page') await tab.click()
        },
        record: async (name, locator) => {
          await locator.waitFor()
          await p.screenshot({ path: join(childEvidence, `kv-${name}.png`) })
        },
        untouched: before => { assert.equal(head(), before); assert.equal(childGit('status', '--porcelain'), '') },
      }, label => stage(`Child: ${label}`), step)
      stage('stop terminal Child phase without cancelling its waiting ask')
      await stopDesktop()
      checkpoints.push(guard.finish({ last: true }))
      const scanned = await verifyKVEvidence(childEvidence, [model.config.url])
      assert.equal(scanned, 1)
      report.child_evidence_scan = { files: scanned, passed: true }
    }
    assert.equal(report.blocked_external_requests, 0)
    assert.equal(model.counts().unexpected_requests, 0)
    report.status = 'pass'
  } catch {
    // Do not serialize Playwright errors, SQL, paths to workspace state,
    // request bodies, project paths or authentication material.
    failed = true
  } finally {
    try { await stopDesktop() }
    catch { failed = true; report.cleanup ??= 'desktop_or_hub_exit_unconfirmed' }
    try { await browser?.close() }
    catch { failed = true }
    if (model) {
      report.model = model.counts()
      model.server.closeAllConnections()
      await new Promise(done => model.server.close(done))
    }
    if (failed) report.status = 'fail'
    await writeFile(join(evidence, 'report.json'), `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
    console.log(`${report.status}: ${report.stage}; ${join(evidence, 'report.json')}`)
  }
  if (failed) process.exitCode = 1
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const args = process.argv.slice(2)
  if (args.length > 1 || args.length === 1 && !['--serial', '--serial-child'].includes(args[0])) {
    console.error('Usage: node git-stale-approval.mjs [--serial|--serial-child]')
    process.exitCode = 2
  } else await runSigned(args[0]).catch(error => {
    console.error(error.message.startsWith('At least 4 GiB') ? error.message : 'Signed approval preflight failed; check bundle, Chromium, and trusted Go cache.')
    process.exitCode = 1
  })
}
