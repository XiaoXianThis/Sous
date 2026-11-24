import { describe, expect, it } from 'vitest'
import { quotaText } from './CloudAccount'

describe('quotaText', () => {
  it('shows what is left and when it resets', () => {
    expect(quotaText({ limit: 2_000_000, used: 500_000, resets_at: '2026-11-30T00:00:00+08:00' })).toMatch(/^本周还剩 150 万 \/ 200 万 tokens，11 月 (29|30) 日重置$/)
  })
  it('says plainly when the quota is used up', () => {
    expect(quotaText({ limit: 400, used: 555, resets_at: 'bad' })).toBe('本周额度已用完')
  })
  it('handles an unlimited account', () => {
    expect(quotaText({ limit: -1, used: 12, resets_at: '' })).toBe('本周已用 12 tokens（不限量）')
  })
})
