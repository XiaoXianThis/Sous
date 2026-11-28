import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { realpathSync } from 'node:fs'
import { basename, join, normalize } from 'node:path'

export function hubRuntimeHome(home, uid = process.getuid()) {
  const runtime = join(home, 'vm')
  if (Buffer.byteLength(runtime) <= 48) return runtime
  return `/private/tmp/sous-vm-${uid}-${createHash('sha256').update(home).digest('hex').slice(0, 10)}`
}

export function runtimeProcesses(output, root, executables) {
  const pids = []
  let pid, fd, exe, inside
  const flush = () => { if (pid > 1 && exe && inside) pids.push([pid, exe]) }
  for (const raw of output.split('\0')) {
    const field = raw.replace(/^\n/, ''), value = field.slice(1)
    if (field.startsWith('p')) { flush(); pid = Number(value); fd = exe = inside = undefined }
    if (field.startsWith('f')) fd = value
    if (field.startsWith('n') && fd === 'txt' && executables.has(value)) exe = value
    if (field.startsWith('n') && /^\d+$/.test(fd) && normalize(value) === value &&
      ['run', 'sandboxes', 'db'].some(dir => value.startsWith(`${root}/${dir}/`))) inside = true
  }
  flush()
  return pids
}

// Read-only and intentionally independent of the Hub's cleanup and SQLite.
export function assertNoGuestMachines(home, bundle) {
  let root
  try { root = hubRuntimeHome(realpathSync(home)) }
  catch (error) { if (error.code === 'ENOENT') return; throw error }
  const executables = new Set([
    join(bundle, 'Contents/Resources/auto-runtime/msb'),
    join(bundle, 'Contents/Resources/auto-runtime-base/msb'),
    join(home, 'auto-runtime/msb'),
  ])
  for (const p of [...executables]) {
    try { executables.add(realpathSync(p)) }
    catch (error) { if (error.code !== 'ENOENT') throw error }
  }
  const opts = { env: { PATH: '/usr/bin:/usr/sbin:/bin', LC_ALL: 'C' }, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], timeout: 4000 }
  let output
  try { output = execFileSync('/usr/sbin/lsof', ['-nP', '-w', '-a', '-u', String(process.getuid()), '-c', 'msb', '-F0pfn'], opts) }
  catch (error) {
    if (error.status !== 1 || error.stderr) throw new Error('isolated Guest process scan failed')
    output = error.stdout ?? ''
  }
  for (const [pid, exe] of runtimeProcesses(output, root, executables)) {
    let argv
    try { argv = execFileSync('/bin/ps', ['-ww', '-p', String(pid), '-o', 'args='], opts).trim() }
    catch (error) { if (error.status === 1 && !error.stderr) continue; throw new Error('isolated Guest process check failed') }
    const machine = [exe, basename(exe)].some(prefix => argv === `${prefix} machine` || argv.startsWith(`${prefix} machine `))
    if (machine) throw Object.assign(new Error('isolated Guest machine remained alive after Hub exit'), { code: 'isolated_guest_remaining' })
  }
}
