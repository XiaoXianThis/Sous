// Builds a fixed released Core and the current candidate, then runs the
// actual-daemon pairing/upgrade gate. Trusted Git sources, no production data.
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdir, mkdtemp, realpath, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

assert(process.platform==='darwin'||process.platform==='linux','The release-daemon gate currently needs POSIX process signals')
const root=resolve(dirname(fileURLToPath(import.meta.url)),'../../../..')
const core=join(root,'apps/core')
const tag='v0.3.0-alpha3'
const module='github.com/XiaoXianThis/Sous/apps/core'
const dir=await realpath(await mkdtemp(join(tmpdir(),'sous-upgrade-')))
function run(cwd:string,args:string[],env:NodeJS.ProcessEnv=process.env,stdout:'inherit'|'pipe'='inherit') {
  const process=spawnSync(args[0],args.slice(1),{cwd,env,encoding:'utf8',stdio:['ignore',stdout,'inherit']})
  if(process.error) throw process.error
  assert.equal(process.status,0,`${args.join(' ')} exited ${process.status}`)
  return process.stdout?.trim() ?? ''
}
try {
  const commit=run(root,['git','rev-parse',`${tag}^{commit}`],process.env,'pipe')
  assert.match(commit,/^[a-f0-9]{40,64}$/)
  const source=join(dir,'baseline'), bundle=join(dir,'baseline.tar')
  await mkdir(source)
  run(root,['git','archive','--format=tar','--output',bundle,commit,'apps/core'])
  run(source,['tar','-xf',bundle])
  const baseline=join(dir,'sous-release'), candidate=join(dir,'sous-candidate')
  run(join(source,'apps/core'),['go','build','-trimpath','-ldflags',`-X ${module}/internal/version.Version=${tag}`,'-o',baseline,'./cmd/sous'])
  run(core,['go','build','-trimpath','-o',candidate,'./cmd/sous'])
  assert.equal(run(source,[baseline,'version'],process.env,'pipe'),tag)
  console.log(`Release fixture: ${tag} (${commit.slice(0,12)}) → current candidate`)
  run(core,['go','test','-count=1','-v','-timeout','3m','-run','^TestPairedReleaseUpgrade$','./internal/brain'],{
    ...process.env,SOUS_UPGRADE_BASELINE_BIN:baseline,SOUS_UPGRADE_CANDIDATE_BIN:candidate,SOUS_UPGRADE_BASELINE_TAG:tag,
  })
} finally {await rm(dir,{recursive:true,force:true})}
