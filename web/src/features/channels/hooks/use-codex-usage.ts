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
import { useQuery, type QueryClient } from '@tanstack/react-query'
import { isAxiosError } from 'axios'
import { useEffect, useRef, useSyncExternalStore } from 'react'
import { useTranslation } from 'react-i18next'

import { getCodexUsage, type CodexUsageResponse } from '../api'
import { remainingPercent, usageWindows } from '../lib/codex-usage'

const interval = 15_000
const key = ['channel-codex-usage'] as const

type UsageState = {
  last?: CodexUsageResponse
  status?: number
  reason?: string
  cooldown?: boolean
  failures: number
  nextAt: number
}

function foreground() {
  return document.visibilityState !== 'hidden' && navigator.onLine !== false
}

function subscribe(notify: () => void) {
  document.addEventListener('visibilitychange', notify)
  window.addEventListener('online', notify)
  window.addEventListener('offline', notify)
  return () => {
    document.removeEventListener('visibilitychange', notify)
    window.removeEventListener('online', notify)
    window.removeEventListener('offline', notify)
  }
}

async function read(
  id: number,
  previous?: UsageState,
  manual = false
): Promise<UsageState> {
  const start = Date.now()
  // An explicit check may skip a transient failure's local backoff. Never
  // bypass an upstream deadline or the account's authentication cooldown.
  if (
    previous?.failures &&
    previous.nextAt > start &&
    (!manual || previous.cooldown)
  ) {
    return previous
  }
  let response: CodexUsageResponse
  try {
    response = await getCodexUsage(id)
  } catch (error) {
    response = {
      success: false,
      upstream_status: isAxiosError(error) ? error.response?.status : undefined,
    }
  }
  const windows = usageWindows(response.data)
  if (
    response.success &&
    response.checked_at &&
    windows.some((w) => remainingPercent(w) !== null)
  ) {
    return { last: response, failures: 0, nextAt: start + interval }
  }

  const status = response.upstream_status
  const failures = (previous?.failures ?? 0) + 1
  const credentials =
    status === 401 || status === 403 || response.reason === 'credentials'
  const base =
    credentials || response.reason === 'configuration' ? 60_000 : interval
  const delay = Math.min(300_000, base * 2 ** Math.min(5, failures - 1))
  const retry = Math.max(0, response.retry_after ?? 0) * 1000
  // A rate-limited or failed read cannot advance the successful timestamp.
  return {
    last: credentials ? undefined : previous?.last,
    status,
    reason: response.reason,
    cooldown:
      credentials ||
      status === 429 ||
      retry > 0 ||
      response.reason === 'multi_key',
    failures,
    nextAt: Math.max(start + delay, Date.now() + retry),
  }
}

// Both the channel row and its detail dialog observe this query. The timer
// starts at request dispatch, so a slow response does not add another 15 s.
export function useCodexUsage(id?: number) {
  const foregroundActive = useSyncExternalStore(subscribe, foreground)
  const manual = useRef<number | undefined>(undefined)
  const { t } = useTranslation()
  const query = useQuery({
    queryKey: [...key, id],
    enabled: Boolean(id) && foregroundActive,
    queryFn: ({ client, queryKey }) =>
      read(
        id ?? 0,
        client.getQueryData<UsageState>(queryKey),
        manual.current === id
      ),
    retry: false,
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    staleTime: (query) =>
      query.state.data
        ? Math.max(0, query.state.data.nextAt - query.state.dataUpdatedAt)
        : 0,
    refetchInterval: (query) => {
      const result = query.state.data
      if (!result || query.state.fetchStatus !== 'idle' || !foreground()) {
        return false
      }
      return Math.min(2_147_483_647, Math.max(250, result.nextAt - Date.now()))
    },
    gcTime: 0,
  })
  // Mounting a dialog only subscribes to the row's snapshot. Resuming a
  // suspended page is different: revalidate it even after a short absence.
  const wasActive = useRef(foregroundActive)
  const { refetch } = query
  useEffect(() => {
    const resumed = foregroundActive && !wasActive.current
    wasActive.current = foregroundActive
    if (resumed && id) void refetch({ cancelRefetch: false })
  }, [foregroundActive, id, refetch])
  const data = query.data
  let notice = ''
  if (!foregroundActive) notice = t('Usage updates paused')
  else if (data?.failures) {
    if (data.status === 401 || data.reason === 'credentials') {
      notice = t('Check Codex credentials')
    } else if (data.status === 403) notice = t('Codex access denied')
    else if (data.status === 429) notice = t('Rate limited, retrying later')
    else if (data.reason === 'configuration') {
      notice = t('Check channel settings')
    } else if (data.reason === 'multi_key') {
      notice = t('One account per channel required')
    } else notice = t('Usage unavailable, retrying')
  }
  return {
    last: data?.last,
    notice,
    nextAt: data?.nextAt,
    retryAt: foregroundActive && data?.cooldown ? data.nextAt : undefined,
    loading: query.isFetching,
    canRefresh:
      Boolean(id) && foregroundActive && !query.isFetching && !data?.cooldown,
    refresh: async () => {
      if (!id || !foreground() || data?.cooldown) return
      manual.current = id
      try {
        await refetch({ cancelRefetch: false })
      } finally {
        manual.current = undefined
      }
    },
  }
}

export type CodexUsage = ReturnType<typeof useCodexUsage>

export function refreshCodexUsage(client: QueryClient) {
  return client.refetchQueries(
    { queryKey: key, type: 'active' },
    { cancelRefetch: false }
  )
}
