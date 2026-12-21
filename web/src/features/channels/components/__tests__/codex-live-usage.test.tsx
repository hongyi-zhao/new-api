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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { toIntlLocale } from '@/i18n/languages'
import { api } from '@/lib/api'
import { formatNumber, formatTimestampToDate } from '@/lib/format'

import { refreshCodexUsage, useCodexUsage } from '../../hooks/use-codex-usage'
import { remainingPercent, usageWindows } from '../../lib/codex-usage'
import { channelSchema } from '../../types'
import { BalanceCell } from '../channels-columns'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { BalanceQueryDialog } from '../dialogs/balance-query-dialog'

let client: QueryClient
const channel = channelSchema.parse({
  id: 31,
  name: 'Codex account',
  type: 57,
  key: '',
  status: 1,
  created_time: 1,
  test_time: 0,
  response_time: 0,
  used_quota: 100,
  balance_updated_time: 0,
})
const url = '/api/channel/31/codex/usage'
const otherUrl = '/api/channel/32/codex/usage'
const response = {
  success: true,
  upstream_status: 200,
  checked_at: 1770010000,
  data: {
    plan_type: 'prolite',
    rate_limit: {
      allowed: true,
      primary_window: {
        used_percent: 0,
        limit_window_seconds: 604800,
        reset_at: 1770100000,
      },
      secondary_window: {
        used_percent: 43.75,
        limit_window_seconds: 10800,
        reset_after_seconds: 1000,
      },
    },
  },
}
function Dialog() {
  const { open, setOpen } = useChannels()
  return (
    <BalanceQueryDialog
      open={open === 'balance-query'}
      onOpenChange={() => setOpen(null)}
    />
  )
}

function Observe() {
  const usage = useCodexUsage(channel.id)
  return (
    <span>
      {usage.notice} {usage.last?.checked_at}
    </span>
  )
}

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    if (path === '/api/task_plugin_options') {
      return { data: { success: true, data: [] } }
    }
    if (path !== url && path !== otherUrl) throw new Error('Unexpected path')
    return { data: response }
  })
})

afterEach(async () => {
  cleanup()
  client.clear()
  vi.useRealTimers()
  vi.restoreAllMocks()
  await i18next.changeLanguage('en')
})

it('shows remaining, period and reset without manually querying or exposing the response', async () => {
  const post = vi.spyOn(api, 'post')
  render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <BalanceCell channel={channel} />
        <Dialog />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  expect(await screen.findByText('56.25%')).toBeInTheDocument()
  expect(screen.getByText('100%')).toBeInTheDocument()
  expect(screen.getByText(/3h Remaining/)).toBeInTheDocument()
  expect(screen.getByText(/Weekly Remaining/)).toBeInTheDocument()
  expect(screen.getByText(/Last updated/)).toHaveTextContent(
    formatTimestampToDate(response.checked_at).slice(-8)
  )
  for (const language of [
    'zhCN',
    'zhTW',
    'ja',
    'vi',
    'ru',
    'fr',
    'invalid',
    'en',
  ]) {
    await act(() => i18next.changeLanguage(language).then(() => {}))
    expect(
      screen.getByText(`${formatNumber(56.25, toIntlLocale(language))}%`)
    ).toBeInTheDocument()
  }
  fireEvent.click(screen.getByRole('button', { name: 'Codex Account & Usage' }))
  const dialog = await screen.findByRole('dialog')
  expect(dialog).toHaveTextContent('56.25%')
  expect(dialog).toHaveTextContent(formatTimestampToDate(1770011000))
  expect(dialog).toHaveTextContent('Automatic usage updates every 15 seconds')
  expect(dialog).not.toHaveTextContent('Raw JSON')
  expect(
    screen.queryByRole('button', { name: 'Refresh' })
  ).not.toBeInTheDocument()
  expect(post).not.toHaveBeenCalled()
  expect(
    vi.mocked(api.get).mock.calls.filter(([path]) => path === url)
  ).toHaveLength(1)
  const later = response.checked_at + 10
  vi.mocked(api.get).mockResolvedValueOnce({
    data: { ...response, checked_at: later },
  })
  const check = within(dialog).getByRole('button', { name: 'Check now' })
  check.focus()
  await userEvent.setup().keyboard('{Enter}')
  await waitFor(() =>
    expect(dialog).toHaveTextContent(formatTimestampToDate(later))
  )
  expect(
    vi.mocked(api.get).mock.calls.filter(([path]) => path === url)
  ).toHaveLength(2)
  expect(post).not.toHaveBeenCalled()
})

it('checks only the selected account, joins pending reads and starts a new 15s interval at the click', async () => {
  vi.useFakeTimers()
  const get = vi.mocked(api.get)
  const post = vi.spyOn(api, 'post')
  const count = (target = url) =>
    get.mock.calls.filter(([path]) => path === target).length
  const advance = async (ms: number) =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(ms)
    })
  render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <BalanceCell channel={channel} />
        <BalanceCell channel={{ ...channel, id: 32 }} />
        <Observe />
        <Dialog />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await advance(3000)
  const [check, other] = screen.getAllByRole('button', { name: 'Check now' })
  expect(count()).toBe(1)
  expect(count(otherUrl)).toBe(1)
  let finish: () => void = () => {}
  get.mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        finish = () => resolve({ data: response })
      })
  )
  fireEvent.click(check)
  fireEvent.click(check)
  await advance(2000)
  expect(check).toBeDisabled()
  expect(check).toHaveAttribute('aria-busy', 'true')
  expect(other).toBeEnabled()
  expect(count(otherUrl)).toBe(1)
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  expect(count()).toBe(2)
  finish()
  await advance(12999)
  expect(check).toBeEnabled()
  expect(count(otherUrl)).toBe(2)
  expect(count()).toBe(2)
  await advance(1)
  expect(count()).toBe(3)
  expect(post).not.toHaveBeenCalled()
})

it('allows an immediate retry after a transient failure but respects Retry-After and offline state', async () => {
  const get = vi.mocked(api.get)
  const online = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true)
  render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <BalanceCell channel={channel} />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await screen.findByText('56.25%')
  const check = screen.getByRole('button', { name: 'Check now' })
  online.mockReturnValue(false)
  fireEvent(window, new Event('offline'))
  expect(check).toBeDisabled()
  online.mockReturnValue(true)
  fireEvent(window, new Event('online'))
  await waitFor(() => expect(check).toBeEnabled())
  get.mockResolvedValueOnce({ data: { success: false, upstream_status: 503 } })
  fireEvent.click(check)
  await screen.findByText('Usage unavailable, retrying')
  expect(check).toBeEnabled()
  get.mockResolvedValueOnce({
    data: { success: false, upstream_status: 429, retry_after: 70 },
  })
  fireEvent.click(check)
  await screen.findByText('Rate limited, retrying later')
  expect(check).toBeDisabled()
  expect(screen.getByText(/Next check/)).toBeInTheDocument()
  expect(screen.getByText('56.25%')).toBeInTheDocument()
  fireEvent.click(check)
  expect(get.mock.calls.filter(([path]) => path === url)).toHaveLength(4)
})

it('offers no read action on manually disabled or multi-key channels', () => {
  render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <BalanceCell channel={{ ...channel, status: 2 }} />
        <BalanceCell
          channel={channelSchema.parse({
            ...channel,
            channel_info: { is_multi_key: true },
          })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  expect(
    screen.queryByRole('button', { name: 'Check now' })
  ).not.toBeInTheDocument()
  expect(
    screen.getByText(/One account per channel required/)
  ).toBeInTheDocument()
  expect(vi.mocked(api.get).mock.calls.some(([path]) => path === url)).toBe(
    false
  )
})

it('reuses a successful row read in newly opened details until the original deadline', async () => {
  vi.useFakeTimers()
  const get = vi.mocked(api.get)
  const visibility = vi
    .spyOn(document, 'visibilityState', 'get')
    .mockReturnValue('visible')
  const tree = (open: boolean) => (
    <QueryClientProvider client={client}>
      <Observe />
      {open && <Observe />}
    </QueryClientProvider>
  )
  const advance = async (ms: number) =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(ms)
    })
  const view = render(tree(false))
  await advance(3000)
  view.rerender(tree(true))
  await advance(11999)
  expect(get).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(get).toHaveBeenCalledTimes(2)
  visibility.mockReturnValue('hidden')
  fireEvent(document, new Event('visibilitychange'))
  await advance(500)
  visibility.mockReturnValue('visible')
  fireEvent(document, new Event('visibilitychange'))
  await advance(1)
  expect(get).toHaveBeenCalledTimes(3)
})

it('starts each poll from dispatch, coalesces observers, pauses hidden/offline and resumes once', async () => {
  vi.useFakeTimers()
  const get = vi.mocked(api.get)
  let finish: () => void = () => {}
  get.mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        finish = () => resolve({ data: response })
      })
  )
  const visibility = vi
    .spyOn(document, 'visibilityState', 'get')
    .mockReturnValue('visible')
  const online = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true)
  render(
    <QueryClientProvider client={client}>
      <Observe />
      <Observe />
    </QueryClientProvider>
  )
  const advance = async (ms: number) =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(ms)
    })
  expect(get).toHaveBeenCalledTimes(1)
  await advance(4000)
  void refreshCodexUsage(client)
  expect(get).toHaveBeenCalledTimes(1)
  finish()
  await advance(10999)
  expect(get).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(get).toHaveBeenCalledTimes(2)
  visibility.mockReturnValue('hidden')
  fireEvent(document, new Event('visibilitychange'))
  await advance(35000)
  expect(get).toHaveBeenCalledTimes(2)
  visibility.mockReturnValue('visible')
  fireEvent(document, new Event('visibilitychange'))
  await advance(1)
  expect(get).toHaveBeenCalledTimes(3)
  online.mockReturnValue(false)
  fireEvent(window, new Event('offline'))
  await advance(35000)
  expect(get).toHaveBeenCalledTimes(3)
  online.mockReturnValue(true)
  fireEvent(window, new Event('online'))
  await advance(1)
  expect(get).toHaveBeenCalledTimes(4)
})

it.each([
  [401, 'Check Codex credentials'],
  [403, 'Codex access denied'],
  [429, 'Rate limited, retrying later'],
  [503, 'Usage unavailable, retrying'],
] as const)(
  'uses only safe status text and preserves the successful timestamp across %i',
  async (status, text) => {
    const get = vi.mocked(api.get)
    render(
      <QueryClientProvider client={client}>
        <Observe />
      </QueryClientProvider>
    )
    await screen.findByText(String(response.checked_at))
    get.mockResolvedValueOnce({
      data: {
        success: false,
        upstream_status: status,
        retry_after: 70,
        message: 'private',
        data: { headers: 'private' },
      },
    })
    await act(() => refreshCodexUsage(client))
    await waitFor(() => expect(document.body).toHaveTextContent(text))
    expect(document.body).not.toHaveTextContent('private')
    if (status === 429 || status === 503) {
      expect(document.body).toHaveTextContent(String(response.checked_at))
    }
    await act(() => refreshCodexUsage(client))
    expect(get).toHaveBeenCalledTimes(2)
  }
)

it('does not invent quota, period or a reset when an account only has a weekly window', () => {
  expect(remainingPercent({})).toBeNull()
  expect(remainingPercent({ used_percent: 120 })).toBeNull()
  expect(remainingPercent({ used_percent: 100 })).toBe(0)
  const weekly = { limit_window_seconds: 604800, used_percent: 17 }
  expect(
    usageWindows({ plan_type: 'free', rate_limit: { primary_window: weekly } })
  ).toEqual([{ ...weekly, slot: 'primary_window' }])
})
