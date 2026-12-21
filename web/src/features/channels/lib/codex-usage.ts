/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import type { TFunction } from 'i18next'

import { formatNumber } from '@/lib/format'

export type CodexRateLimitWindow = {
  used_percent?: number
  reset_at?: number
  reset_after_seconds?: number
  limit_window_seconds?: number
}

export type CodexRateLimit = {
  plan_type?: string
  allowed?: boolean
  limit_reached?: boolean
  primary_window?: CodexRateLimitWindow
  secondary_window?: CodexRateLimitWindow
}

export type RateLimitSource = {
  plan_type?: string
  rate_limit?: CodexRateLimit
}

export function remainingPercent(window?: CodexRateLimitWindow | null) {
  const used = window?.used_percent
  if (
    typeof used !== 'number' ||
    !Number.isFinite(used) ||
    used < 0 ||
    used > 100
  ) {
    return null
  }
  return 100 - used
}

export function windowPeriod(
  window: CodexRateLimitWindow,
  t: TFunction,
  locale?: string
) {
  const seconds = window.limit_window_seconds
  if (!seconds || !Number.isFinite(seconds) || seconds < 0) return t('Window')
  if (seconds === 604800) return t('Weekly')
  if (seconds % 3600 === 0) return formatNumber(seconds / 3600, locale) + t('h')
  return formatNumber(seconds / 60, locale) + t('m')
}

// Window order and duration vary by plan. Never infer a weekly or 5h period
// from the subscription name, position or an absent duration.
export function usageWindows(
  data?: RateLimitSource | null,
  checkedAt?: number
) {
  const limit = data?.rate_limit
  const result: Array<CodexRateLimitWindow & { slot: string }> = []
  for (const slot of ['primary_window', 'secondary_window'] as const) {
    const window = limit?.[slot]
    if (!window || typeof window !== 'object') continue
    const resetAt = window.reset_at
    const after = window.reset_after_seconds
    let reset =
      typeof resetAt === 'number' && Number.isFinite(resetAt) && resetAt > 0
        ? resetAt
        : undefined
    if (
      !reset &&
      checkedAt &&
      typeof after === 'number' &&
      Number.isFinite(after) &&
      after >= 0
    ) {
      reset = checkedAt + after
    }
    result.push({ ...window, slot, reset_at: reset })
  }
  return result.sort(
    (a, b) => (a.limit_window_seconds ?? 0) - (b.limit_window_seconds ?? 0)
  )
}

// Preserve diagnostics in the channel record. Only emit a safe explanation
// when the upstream embeds an error envelope, trace or headers in its reason.
export function codexStatusReason(reason: unknown, t: TFunction): string {
  if (!reason) return ''
  if (typeof reason !== 'string') return t('Check channel settings')
  if (
    /\b401\b|unauthori[zs]ed|invalid[_ -]?(?:token|credential)|token[_ -]?expired/i.test(
      reason
    )
  ) {
    return t('Check Codex credentials')
  }
  if (
    /\b403\b|forbidden|access[_ -]?denied|permission[_ -]?denied/i.test(reason)
  ) {
    return t('Codex access denied')
  }
  if (/\b429\b|rate[_ -]?limit|too many requests/i.test(reason)) {
    return t('Rate limits')
  }
  if (
    /\b50[0234]\b|overload|temporarily unavailable|high demand|capacity|过载/i.test(
      reason
    )
  ) {
    return t('Upstream temporarily unavailable')
  }
  if (
    /[{}<>\r\n]|headers?\b|authorization|bearer |cookie|request[_-]?id|^\s*\[/i.test(
      reason
    )
  ) {
    return t('Check channel settings')
  }
  return reason
}
