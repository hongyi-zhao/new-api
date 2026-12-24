import type { TFunction } from 'i18next'
import { z } from 'zod'

import { parseHttpStatusCodeRules } from '@/lib/http-status-code-rules'

// A missing field in a moved RHF array row inherits the previous occupant's
// default value. Keep explicit nulls while editing, then omit them on save.
export const emptyChannelHints = {
  remaining: null,
  reset_at: null,
  expires_at: null,
  free: null,
  cost: null,
}

export function createRoutingPolicySchema(t: TFunction) {
  const id = z.number().int().positive(t('Enter a positive integer'))
  const timestamp = z.number().int().positive().max(253402300799).nullish()
  return z.object({
    ChannelSchedule: z
      .object({
        strategy: z.enum([
          'default',
          'preferred',
          'drain',
          'balance',
          'reset',
          'expiry',
          'free',
          'cost',
        ]),
        preferred_id: id.nullish(),
        channels: z.array(
          z.object({
            channel_id: id,
            remaining: z.number().min(0).max(100).nullish(),
            reset_at: timestamp,
            expires_at: timestamp,
            free: z.boolean().nullish(),
            cost: z.number().min(0).nullish(),
          })
        ),
      })
      .superRefine((schedule, context) => {
        if (schedule.strategy === 'preferred' && !schedule.preferred_id) {
          context.addIssue({
            code: 'custom',
            path: ['preferred_id'],
            message: t('Channel ID is required'),
          })
        }
        const seen = new Set<number>()
        schedule.channels.forEach((row, index) => {
          if (seen.has(row.channel_id)) {
            context.addIssue({
              code: 'custom',
              path: ['channels', index, 'channel_id'],
              message: t('Duplicate channel ID'),
            })
          }
          seen.add(row.channel_id)
          if (row.remaining != null && !row.reset_at) {
            context.addIssue({
              code: 'custom',
              path: ['channels', index, 'reset_at'],
              message: t('Set a reset time for this percentage'),
            })
          }
        })
      }),
    RetryTimes: z.number().int().min(0).max(99),
    AutomaticRetryStatusCodes: z
      .string()
      .refine(
        (value) => parseHttpStatusCodeRules(value).ok,
        t('Invalid status code rules')
      ),
    channel_affinity_setting: z.object({
      enabled: z.boolean(),
      session_mode: z.enum(['', 'off', 'prefer', 'strict']),
      switch_on_success: z.boolean(),
      keep_on_channel_disabled: z.boolean(),
      max_entries: z.number().int().min(0),
      default_ttl_seconds: z.number().int().min(0),
      rules: z.string().superRefine((value, context) => {
        try {
          const rules: unknown = JSON.parse(value)
          if (!Array.isArray(rules)) {
            context.addIssue({
              code: 'custom',
              message: t('Rules JSON must be an array'),
            })
          }
        } catch {
          context.addIssue({
            code: 'custom',
            message: t('Invalid rules JSON format'),
          })
        }
      }),
    }),
  })
}

export type RoutingPolicyFormValues = z.infer<
  ReturnType<typeof createRoutingPolicySchema>
>

export function routingPolicyFormValues(
  options: Record<string, string>
): RoutingPolicyFormValues {
  const schedule: RoutingPolicyFormValues['ChannelSchedule'] =
    options.ChannelSchedule
      ? (JSON.parse(
          options.ChannelSchedule
        ) as RoutingPolicyFormValues['ChannelSchedule'])
      : { strategy: 'default' as const, channels: [] }
  return {
    ChannelSchedule: {
      strategy: schedule.strategy,
      preferred_id: schedule.preferred_id ?? null,
      channels: (schedule.channels ?? []).map(({ channel_id, ...hints }) => ({
        channel_id,
        ...emptyChannelHints,
        ...hints,
      })),
    },
    RetryTimes: Number(options.RetryTimes),
    AutomaticRetryStatusCodes: options.AutomaticRetryStatusCodes,
    channel_affinity_setting: {
      enabled: options['channel_affinity_setting.enabled'] === 'true',
      session_mode: (options['channel_affinity_setting.session_mode'] ||
        '') as RoutingPolicyFormValues['channel_affinity_setting']['session_mode'],
      switch_on_success:
        options['channel_affinity_setting.switch_on_success'] === 'true',
      keep_on_channel_disabled:
        options['channel_affinity_setting.keep_on_channel_disabled'] === 'true',
      max_entries: Number(options['channel_affinity_setting.max_entries']),
      default_ttl_seconds: Number(
        options['channel_affinity_setting.default_ttl_seconds']
      ),
      rules: options['channel_affinity_setting.rules'] || '[]',
    },
  }
}

export function routingPolicyOptions(
  values: RoutingPolicyFormValues
): Record<string, string> {
  return {
    ChannelSchedule: JSON.stringify(
      values.ChannelSchedule,
      (_key, value: unknown) => value ?? undefined
    ),
    RetryTimes: String(values.RetryTimes),
    AutomaticRetryStatusCodes: values.AutomaticRetryStatusCodes,
    ...Object.fromEntries(
      Object.entries(values.channel_affinity_setting).map(([key, value]) => [
        `channel_affinity_setting.${key}`,
        String(value),
      ])
    ),
  }
}
