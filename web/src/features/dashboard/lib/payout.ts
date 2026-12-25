
import type { QuotaDataItem } from '../types'

export interface PayoutShare {
  username: string
  quota: number
  ratio: number
  amount: number
}

/**
 * Splits a payout over the top `limit` users of the consumption ranking (the
 * same ranking processUserChartData draws), in proportion to their usage.
 * Shares round down so the sum never exceeds the total, and a deselected
 * user's share stays unpaid rather than going to the others.
 */
export function allocatePayout(
  totalQuota: number,
  data: QuotaDataItem[],
  limit: number
): PayoutShare[] {
  const totals = new Map<string, number>()
  for (const item of data) {
    const username = item.username || 'unknown'
    totals.set(
      username,
      (totals.get(username) || 0) + (Number(item.quota) || 0)
    )
  }
  const ranking = [...totals.entries()]
    .sort((a, b) => b[1] - a[1])
    .slice(0, limit)
  const consumed = ranking.reduce((sum, [, quota]) => sum + quota, 0)
  const total = BigInt(Math.max(0, Math.trunc(totalQuota)))
  return ranking.map(([username, quota]) => ({
    username,
    quota,
    ratio: consumed > 0 ? quota / consumed : 0,
    // BigInt keeps total * quota exact past Number.MAX_SAFE_INTEGER
    amount:
      consumed > 0
        ? Number(
            (total * BigInt(Math.trunc(quota))) / BigInt(Math.trunc(consumed))
          )
        : 0,
  }))
}
