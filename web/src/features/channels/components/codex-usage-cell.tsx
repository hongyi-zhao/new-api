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

import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatTimestampToDate } from '@/lib/format'

import { CHANNEL_STATUS } from '../constants'
import { useCodexUsage } from '../hooks/use-codex-usage'
import { isMultiKeyChannel } from '../lib'
import {
  remainingPercent,
  usageWindows,
  windowPeriod,
} from '../lib/codex-usage'
import type { Channel } from '../types'
import { useChannels } from './channels-provider'
import { CodexUsageCheck } from './codex-usage-check'

export function CodexUsageCell(props: {
  channel: Channel
  used: string
  usedFull: string
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const { sensitiveVisible, setCurrentRow, setOpen } = useChannels()
  const multi = isMultiKeyChannel(props.channel)
  const disabled = props.channel.status === CHANNEL_STATUS.MANUAL_DISABLED
  const live = useCodexUsage(
    sensitiveVisible && !multi && !disabled ? props.channel.id : undefined
  )

  if (!sensitiveVisible) return <span>••••</span>
  if (multi || disabled) {
    return (
      <div className='text-muted-foreground text-xs'>
        {props.used} ·{' '}
        {multi ? t('One account per channel required') : t('Disabled')}
      </div>
    )
  }
  const windows = usageWindows(live.last?.data, live.last?.checked_at)
  const checked = formatTimestampToDate(live.last?.checked_at)
  const limit = live.last?.data?.rate_limit as
    | { allowed?: boolean; limit_reached?: boolean }
    | undefined
  const constrained = limit?.allowed === false || limit?.limit_reached === true

  return (
    <div className='flex min-w-0 flex-col items-start'>
      <Tooltip>
        <TooltipTrigger
          render={
            <Button
              variant='ghost'
              size='sm'
              className='-ml-1 flex h-auto max-w-full flex-col items-start gap-0.5 px-1 py-1 text-left text-xs whitespace-normal tabular-nums'
              aria-label={t('Codex Account & Usage')}
              aria-haspopup='dialog'
              onClick={() => {
                setCurrentRow(props.channel)
                setOpen('balance-query')
              }}
            />
          }
        >
          <span className='flex flex-wrap items-center gap-1'>
            {t('Used:')} {props.used}
            {constrained && (
              <StatusBadge
                label={t('Limited')}
                variant='danger'
                size='sm'
                copyable={false}
              />
            )}
          </span>
          {windows.map((w) => {
            const percent = remainingPercent(w)
            const period = windowPeriod(w, t, locale)
            const value =
              percent === null ? '–' : `${formatNumber(percent, locale)}%`
            return (
              <span
                key={w.slot}
                className='flex flex-wrap items-center gap-x-1.5'
              >
                <span>
                  {period} {t('Remaining')} <strong>{value}</strong>
                </span>
                {w.reset_at && (
                  <span className='text-muted-foreground text-[11px]'>
                    {t('Reset at:')}{' '}
                    {formatTimestampToDate(w.reset_at).slice(5, 16)}
                  </span>
                )}
              </span>
            )
          })}
          {live.notice && <span className='text-warning'>{live.notice}</span>}
          {!live.last && !live.notice && <span>{t('Loading...')}</span>}
        </TooltipTrigger>
        <TooltipContent className='flex-col items-start'>
          <p>
            {t('Used:')} {props.usedFull}
          </p>
          {windows.map((w) => (
            <p key={w.slot}>
              {windowPeriod(w, t, locale)} {t('Reset at:')}{' '}
              {formatTimestampToDate(w.reset_at)}
            </p>
          ))}
          <p>
            {t('Last updated:')} {checked}
          </p>
          <p>{live.notice || t('Automatic usage updates every 15 seconds')}</p>
          {live.nextAt && !live.loading && (
            <p>
              {t('Next check')}{' '}
              {formatTimestampToDate(live.nextAt, 'milliseconds').slice(-8)}
            </p>
          )}
          <p>{t('Click to view Codex usage')}</p>
        </TooltipContent>
      </Tooltip>
      <CodexUsageCheck live={live} />
    </div>
  )
}
