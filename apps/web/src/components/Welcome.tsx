// First run (design §1.2): the only required step is choosing a model.
import ModelSetup from './ModelSetup'

export default function Welcome({ onDone, onSkip }: { onDone: () => void; onSkip: () => void }) {
  return (
    <main className="h-full overflow-y-auto bg-page" aria-label="欢迎">
      <div className="mx-auto max-w-[880px] px-6 pt-[calc(48px+var(--safe-t))] pb-[calc(48px+var(--safe-b))] grid gap-6">
        <header className="grid gap-2">
          <img src="/icon.svg" alt="" width={48} height={48} className="rounded-[14px]" />
          <h1 className="m-0 text-2xl font-semibold">欢迎使用 Sous</h1>
          <p className="m-0 text-[14px] text-muted max-w-[560px] leading-relaxed">
            先选一个模型服务。Sous 用它听懂你的话、安排助手干活。之后随时可以在「设置 → 模型」里换。
          </p>
        </header>
        <ModelSetup welcome onSaved={onDone} />
        <button type="button" className="link justify-self-start text-[13px] text-muted" onClick={onSkip}>稍后再选，先看看</button>
      </div>
    </main>
  )
}
