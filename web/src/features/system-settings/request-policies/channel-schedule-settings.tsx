import { useFieldArray, useFormContext, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'

import { DateTimePicker } from '@/components/datetime-picker'
import { Button } from '@/components/ui/button'
import {
  FormControl,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'

import { SettingsCard } from '../components/settings-card'
import {
  SettingsFormGrid,
  SettingsSwitchField,
} from '../components/settings-form-layout'
import { emptyChannelHints, type RoutingPolicyFormValues } from './routing-form'

type NumericField =
  | 'ChannelSchedule.preferred_id'
  | `ChannelSchedule.channels.${number}.${'channel_id' | 'cost' | 'remaining'}`

function ScheduleNumber(props: {
  name: NumericField
  label: string
  id?: boolean
  max?: number
}) {
  const { control } = useFormContext<RoutingPolicyFormValues>()
  return (
    <FormField
      control={control}
      name={props.name}
      render={({ field }) => (
        <FormItem>
          <FormLabel>{props.label}</FormLabel>
          <FormControl>
            <Input
              {...field}
              type='number'
              min={props.id ? 1 : 0}
              max={props.max}
              step={props.id ? 1 : 'any'}
              value={props.id && !field.value ? '' : (field.value ?? '')}
              onChange={(event) =>
                field.onChange(
                  event.target.value === '' ? null : event.target.valueAsNumber
                )
              }
            />
          </FormControl>
          <FormMessage />
        </FormItem>
      )}
    />
  )
}

function ScheduleTime(props: {
  name: `ChannelSchedule.channels.${number}.${'reset_at' | 'expires_at'}`
  label: string
}) {
  const { control } = useFormContext<RoutingPolicyFormValues>()
  return (
    <FormField
      control={control}
      name={props.name}
      render={({ field }) => (
        <FormItem role='group' aria-label={props.label}>
          <FormLabel>{props.label}</FormLabel>
          <DateTimePicker
            placeholder={props.label}
            value={field.value ? new Date(field.value * 1000) : undefined}
            onChange={(date) =>
              field.onChange(date ? Math.floor(date.getTime() / 1000) : null)
            }
            className='flex-wrap'
          />
          <FormMessage />
        </FormItem>
      )}
    />
  )
}

export function ChannelScheduleSettings() {
  const { t } = useTranslation()
  const { control } = useFormContext<RoutingPolicyFormValues>()
  const strategy = useWatch({ control, name: 'ChannelSchedule.strategy' })
  const { fields, append, remove, move } = useFieldArray({
    control,
    name: 'ChannelSchedule.channels',
  })
  const labels = {
    default: t('Default'),
    preferred: t('Preferred channel first'),
    drain: t('Drain in order'),
    balance: t('Highest remaining percentage'),
    reset: t('Earliest effective reset'),
    expiry: t('Earliest expiry'),
    free: t('Free plan first'),
    cost: t('Lowest marginal cost'),
  } as const
  const help = {
    default: t('Use existing channel weights.'),
    preferred: t(
      'Try this channel first when eligible. Other channels remain available.'
    ),
    drain: t(
      'Use the listed order, then unlisted channels in ascending ID order.'
    ),
    balance: t(
      'Compare the lowest remaining percentage across active windows for each channel.'
    ),
    reset: t('Use the next future reset of a partially used window.'),
    expiry: t('Use the next subscription expiry, ignoring past dates.'),
    free: t('Prefer verified free plans or channels marked free.'),
    cost: t(
      'Lower values win. Relative costs only affect routing, never billing.'
    ),
  } as const

  return (
    <SettingsCard
      title={t('Upstream scheduling')}
      description={t(
        'Only eligible channels at the same priority compete. Pins, session affinity and failover still apply.'
      )}
      className='shadow-none'
    >
      <div className='flex flex-col gap-4'>
        <SettingsFormGrid>
          <FormField
            control={control}
            name='ChannelSchedule.strategy'
            render={({ field }) => (
              <FormItem>
                <FormLabel>{t('Scheduling preference')}</FormLabel>
                <FormControl>
                  <NativeSelect {...field} className='w-full'>
                    {Object.entries(labels).map(([value, label]) => (
                      <NativeSelectOption value={value} key={value}>
                        {label}
                      </NativeSelectOption>
                    ))}
                  </NativeSelect>
                </FormControl>
                <p className='text-muted-foreground text-sm' aria-live='polite'>
                  {help[strategy]}
                </p>
                <FormMessage />
              </FormItem>
            )}
          />
          {strategy === 'preferred' && (
            <ScheduleNumber
              name='ChannelSchedule.preferred_id'
              label={t('Preferred channel ID')}
              id
            />
          )}
        </SettingsFormGrid>
        {(strategy !== 'default' || fields.length > 0) && (
          <p className='text-muted-foreground text-sm'>
            {t(
              'Live quota and plan data take precedence for five minutes. Ties and missing data use existing weights. Manual percentages expire at reset.'
            )}
          </p>
        )}
        {fields.map((row, index) => (
          <div
            key={row.id}
            className='flex min-w-0 flex-col gap-3 rounded-lg border p-3'
          >
            <SettingsFormGrid>
              <ScheduleNumber
                name={`ChannelSchedule.channels.${index}.channel_id`}
                label={t('Channel ID')}
                id
              />
              <ScheduleNumber
                name={`ChannelSchedule.channels.${index}.cost`}
                label={t('Marginal cost index')}
              />
              <ScheduleNumber
                name={`ChannelSchedule.channels.${index}.remaining`}
                label={t('Remaining percentage')}
                max={100}
              />
              <ScheduleTime
                name={`ChannelSchedule.channels.${index}.reset_at`}
                label={t('Reset at:')}
              />
              <ScheduleTime
                name={`ChannelSchedule.channels.${index}.expires_at`}
                label={t('Subscription expiry')}
              />
              <FormField
                control={control}
                name={`ChannelSchedule.channels.${index}.free`}
                render={({ field }) => (
                  <SettingsSwitchField
                    controlId={field.name}
                    checked={field.value === true}
                    onCheckedChange={field.onChange}
                    label={t('Mark as free')}
                  />
                )}
              />
            </SettingsFormGrid>
            <div className='flex flex-wrap justify-end gap-2'>
              <Button
                type='button'
                size='sm'
                variant='outline'
                disabled={index === 0}
                onClick={() => move(index, index - 1)}
              >
                {t('Move up')}
              </Button>
              <Button
                type='button'
                size='sm'
                variant='outline'
                disabled={index === fields.length - 1}
                onClick={() => move(index, index + 1)}
              >
                {t('Move down')}
              </Button>
              <Button
                type='button'
                size='sm'
                variant='ghost'
                onClick={() => remove(index)}
              >
                {t('Remove')}
              </Button>
            </div>
          </div>
        ))}
        <Button
          type='button'
          variant='outline'
          size='sm'
          className='self-start'
          onClick={() => append({ channel_id: 0, ...emptyChannelHints })}
        >
          {t('Add scheduling entry')}
        </Button>
      </div>
    </SettingsCard>
  )
}
