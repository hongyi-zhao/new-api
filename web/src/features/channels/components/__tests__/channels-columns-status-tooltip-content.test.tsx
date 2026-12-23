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
  flexRender,
  getCoreRowModel,
  useReactTable,
} from '@tanstack/react-table'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test } from 'vitest'

import { channelSchema, type Channel } from '../../types'
import { useChannelsColumns } from '../channels-columns'
import { ChannelsProvider } from '../channels-provider'

function ExampleChannelCell(props: { channel: Channel; column: string }) {
  const table = useReactTable({
    data: [props.channel],
    columns: useChannelsColumns({ enableSelection: false }),
    getCoreRowModel: getCoreRowModel(),
  })
  const cell = table
    .getRowModel()
    .rows[0]?.getAllCells()
    .find((item) => item.column.id === props.column)

  return cell ? flexRender(cell.column.columnDef.cell, cell.getContext()) : null
}

test('keeps the long string inside the status tooltip is wrapped when show', async () => {
  const reason = '114514'.repeat(40)
  const channelItem = channelSchema.parse({
    id: 1,
    type: 1,
    key: 'test-key',
    name: 'Test-Channel-Item',
    status: 3,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    other_info: JSON.stringify({ status_reason: reason }),
  })
  const queryClient = new QueryClient()
  const user = userEvent.setup()

  render(
    <QueryClientProvider client={queryClient}>
      <ChannelsProvider>
        <ExampleChannelCell channel={channelItem} column='status' />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.hover(screen.getByText('Auto Disabled'))

  expect(await screen.findByText(reason, { exact: false })).toHaveClass(
    'wrap-anywhere'
  )
})

test.each([
  [
    '{"error":{"message":"temporarily overloaded"},"headers":{"private":"detail"}}',
    'Upstream temporarily unavailable',
  ],
  ['HTTP 401 Unauthorized, headers: private', 'Check Codex credentials'],
  ['HTTP 403 Forbidden, headers: private', 'Codex access denied'],
  ['HTTP 429 Too many requests, headers: private', 'Rate limits'],
])(
  'shows a readable Codex reason and keeps raw diagnostics off-screen: %s',
  async (reason, summary) => {
    const channel = channelSchema.parse({
      id: 1,
      type: 57,
      key: '',
      name: 'Codex',
      status: 3,
      created_time: 1,
      test_time: 0,
      response_time: 0,
      balance_updated_time: 0,
      other_info: JSON.stringify({ status_reason: reason }),
    })
    const client = new QueryClient()
    const user = userEvent.setup()
    render(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <ExampleChannelCell channel={channel} column='status' />
        </ChannelsProvider>
      </QueryClientProvider>
    )
    await user.hover(screen.getByText('Auto Disabled'))
    expect(await screen.findByText(summary, { exact: false })).toBeVisible()
    expect(document.body).not.toHaveTextContent('private')
    expect(channel.other_info).toContain('private')
    client.clear()
  }
)

test('the name cell warns about overrides even when their values are hidden', () => {
  const channel = channelSchema.parse({
    id: 2,
    type: 1,
    key: '',
    name: 'Restricted',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    setting: 'null',
    param_override: null,
    has_param_override: true,
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <ExampleChannelCell channel={channel} column='name' />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  expect(
    screen.getByLabelText('Override request parameters')
  ).toBeInTheDocument()
})
