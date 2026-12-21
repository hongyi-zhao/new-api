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
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { formatTimestampToDate } from '@/lib/format'

import type { CodexUsage } from '../hooks/use-codex-usage'

export function CodexUsageCheck({
  live,
  fullDate = false,
  disabled = false,
}: {
  live: CodexUsage
  fullDate?: boolean
  disabled?: boolean
}) {
  const { t } = useTranslation()
  const checked = formatTimestampToDate(live.last?.checked_at)
  return (
    <div className='text-muted-foreground flex flex-wrap items-center gap-x-1 text-xs tabular-nums'>
      {live.last && (
        <span>
          {fullDate ? t('Last updated:') : t('Last updated')}{' '}
          {fullDate ? checked : checked.slice(-8)}
        </span>
      )}
      <Button
        type='button'
        size='xs'
        variant='outline'
        aria-label={t('Check now')}
        aria-busy={live.loading}
        disabled={disabled || !live.canRefresh}
        onClick={(event) => {
          event.stopPropagation()
          void live.refresh()
        }}
      >
        {live.loading ? t('Querying...') : t('Check now')}
      </Button>
      {live.retryAt && !live.loading && (
        <span>
          {t('Next check')}{' '}
          {formatTimestampToDate(live.retryAt, 'milliseconds').slice(-8)}
        </span>
      )}
    </div>
  )
}
