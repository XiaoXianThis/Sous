import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { Dialog, DialogContent, DialogTitle, useDialogDismiss } from './ui/dialog'
import { IconButton } from './BotParts'
import Icon from './Icon'

interface Action {
  title: string
  body: string
  label: string
  run: () => Promise<unknown>
}

let action: Action | undefined
const listeners = new Set<() => void>()
const subscribe = (listener: () => void) => {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}
function update(next?: Action) {
  action = next
  for (const listener of listeners) listener()
}

export function confirmAction(title: string, body: string, label: string, run: Action['run']) {
  if (!action) update({ title, body, label, run })
}

export default function ConfirmAction() {
  const current = useSyncExternalStore(subscribe, () => action, () => undefined)
  return current && <Confirmation action={current} />
}

function Confirmation({ action }: { action: Action }) {
  const cancel = useRef<HTMLButtonElement>(null)
  const running = useRef(false)
  const [phase, setPhase] = useState<'idle' | 'busy' | 'done'>('idle')
  const [error, setError] = useState('')
  async function run() {
    if (running.current) return
    running.current = true
    setError(''); setPhase('busy')
    try { await action.run(); setPhase('done') }
    catch (e) {
      running.current = false
      setError((e as Error).message); setPhase('idle')
    }
  }
  return <Dialog open onOpenChange={(open) => { if (!open) update() }}>
    <DialogContent animatePanel dismissible={phase !== 'busy'} overlay="backdrop bc-scrim" className="bc-dialog bc-confirm"
      onOpenAutoFocus={(event) => { event.preventDefault(); cancel.current?.focus() }}>
      <ConfirmClose busy={phase !== 'idle'} done={phase === 'done'} title={action.title} />
      <p className="bc-body">{action.body}</p>
      <footer className="bc-foot">
        <small className="bc-confirm-error" role="alert" title={error}>{error}</small>
        <div className="bc-inline">
          <CancelButton buttonRef={cancel} disabled={phase !== 'idle'} />
          <button type="button" className="bc-btn bc-primary bc-inline" disabled={phase !== 'idle'} onClick={() => void run()}>
            {phase !== 'idle' && <Icon name="refresh" size={14} className="spin" />}{action.label}
          </button>
        </div>
      </footer>
    </DialogContent>
  </Dialog>
}

function ConfirmClose({ busy, done, title }: { busy: boolean; done: boolean; title: string }) {
  const dismiss = useDialogDismiss()
  useEffect(() => { if (done) dismiss() }, [done, dismiss])
  return <header className="bc-bar">
    <DialogTitle className="bc-grow bc-ell">{title}</DialogTitle>
    <IconButton icon="x" label="关闭" disabled={busy} onClick={dismiss} />
  </header>
}

function CancelButton({ buttonRef, disabled }: { buttonRef: React.Ref<HTMLButtonElement>; disabled: boolean }) {
  const dismiss = useDialogDismiss()
  return <button ref={buttonRef} type="button" className="bc-btn" disabled={disabled} onClick={dismiss}>取消</button>
}
