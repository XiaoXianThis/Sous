import { afterEach, expect, it, vi } from 'vitest'

const originalTheme = document.documentElement.dataset.theme
afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.removeItem('sous.theme')
  if (originalTheme) document.documentElement.dataset.theme = originalTheme
  else delete document.documentElement.dataset.theme
})

it('uses the root for theme changes and responds to system changes without reloading', async () => {
  vi.resetModules()
  const system = Object.assign(new EventTarget(), { matches: false })
  vi.stubGlobal('matchMedia', () => system)
  const { setTheme } = await import('./theme')
  const theme = () => document.documentElement.dataset.theme
  setTheme('system')
  expect(theme()).toBe('light')
  system.matches = true
  system.dispatchEvent(new Event('change'))
  expect(theme()).toBe('dark')
  setTheme('light')
  system.dispatchEvent(new Event('change'))
  expect(theme()).toBe('light')
})
