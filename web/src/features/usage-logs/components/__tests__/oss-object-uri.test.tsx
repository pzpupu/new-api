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
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, test } from 'vitest'

import type { UsageLog } from '../../data/schema'
import type { LogOtherData } from '../../types'
import { DetailsDialog } from '../dialogs/details-dialog'

const SAMPLE_OSS_URI =
  'oss://my-bucket/newapi_logs/alice/20261202/default/20261202170000abcd1234.json'

const queryClients: QueryClient[] = []

function makeLog(other: LogOtherData): UsageLog {
  return {
    id: 1,
    user_id: 1,
    created_at: 1,
    type: 2,
    content: '',
    username: 'alice',
    token_name: 'token',
    model_name: 'gpt-test',
    quota: 1000,
    prompt_tokens: 10,
    completion_tokens: 20,
    use_time: 1,
    is_stream: false,
    channel: 1,
    channel_name: 'channel',
    token_id: 1,
    group: 'default',
    ip: '',
    other: JSON.stringify(other),
    request_id: 'req-1',
    upstream_request_id: 'up-req-1',
  }
}

function renderDetails(isAdmin: boolean, other: LogOtherData): void {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const freshAt = Date.now() + 60_000
  queryClient.setQueryData(['status'], {}, { updatedAt: freshAt })
  queryClients.push(queryClient)

  render(
    <QueryClientProvider client={queryClient}>
      <DetailsDialog
        log={makeLog(other)}
        isAdmin={isAdmin}
        isRoot={false}
        open
        onOpenChange={() => undefined}
      />
    </QueryClientProvider>
  )
}

afterEach(() => {
  cleanup()
  for (const queryClient of queryClients) {
    queryClient.clear()
  }
  queryClients.length = 0
})

describe('usage log request record oss_object_uri', () => {
  test('shows the OSS object URI and copy button to admins when present', () => {
    renderDetails(true, {
      admin_info: {
        oss_object_uri: SAMPLE_OSS_URI,
      },
    })

    expect(screen.getByText('Request Record')).toBeVisible()
    expect(screen.getByText(SAMPLE_OSS_URI)).toBeVisible()
    expect(
      screen.getByRole('button', { name: 'Copy Request Record' })
    ).toBeVisible()
  })

  test('hides the OSS object URI and copy button from non-admin users', () => {
    renderDetails(false, {
      admin_info: {
        oss_object_uri: SAMPLE_OSS_URI,
      },
    })

    expect(screen.queryByText('Request Record')).not.toBeInTheDocument()
    expect(screen.queryByText(SAMPLE_OSS_URI)).not.toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: 'Copy Request Record' })
    ).not.toBeInTheDocument()
  })

  test.each([undefined, ''])(
    'hides the request record row for admins when oss_object_uri is %j',
    (ossObjectUri) => {
      renderDetails(true, {
        admin_info:
          ossObjectUri === undefined ? {} : { oss_object_uri: ossObjectUri },
      })

      expect(screen.queryByText('Request Record')).not.toBeInTheDocument()
      expect(
        screen.queryByRole('button', { name: 'Copy Request Record' })
      ).not.toBeInTheDocument()
    }
  )
})
