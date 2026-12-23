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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { handleServerError } from '@/lib/handle-server-error'

function presets() {
  const options: Record<string, string> = { inherit: '', direct: 'direct' }
  if (typeof document === 'undefined') return options
  for (const id of ['http', 'socks5', 'auto']) {
    const url = document
      .querySelector(`meta[name="upstream-proxy-${id}"]`)
      ?.getAttribute('content')
    if (!url || !/^(?:https?|socks5h?):\/\/[\w.-]+:[1-9]\d{0,4}$/.test(url)) {
      continue
    }
    try {
      if (new URL(url).hostname) options[id] = url
    } catch {
      continue
    }
  }
  return options
}

type Props = {
  value: string
  onChange: (s: string) => void
  perKey?: boolean
  disabled?: boolean
}

export function ProxyPreset({ value, onChange, perKey, disabled }: Props) {
  const { t } = useTranslation()
  const routes = presets()
  const [custom, setCustom] = useState<string | null>(null)
  const labels: Record<string, string> = {
    inherit: perKey ? t('Inherit channel') : t('Inherit default'),
    auto: t('Automatic routing'),
    direct: t('Direct connection'),
    http: 'HTTP',
    socks5: 'SOCKS5',
    custom: t('Custom'),
  }
  const items = ['inherit', 'auto', 'direct', 'http', 'socks5', 'custom']
    .filter((id) => id === 'custom' || Object.hasOwn(routes, id))
    .map((id) => ({ label: labels[id], value: id }))
  const selected =
    Object.keys(routes).find((id) => routes[id] === value) ?? 'custom'
  const current = custom === value ? 'custom' : selected
  return (
    <div className='grid gap-1.5'>
      <Select
        items={items}
        value={current}
        disabled={disabled}
        onValueChange={(id) => {
          if (id === null) return
          setCustom(id === 'custom' ? value : null)
          if (Object.hasOwn(routes, id)) onChange(routes[id])
        }}
      >
        <SelectTrigger aria-label={t('Proxy route')} className='w-full'>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectGroup>
            {items.map((item) => (
              <SelectItem key={item.value} value={item.value}>
                {item.label}
              </SelectItem>
            ))}
          </SelectGroup>
        </SelectContent>
      </Select>
      {perKey && current === 'custom' && (
        <Input
          aria-label={t('Proxy Address')}
          placeholder={t('Proxy endpoint without credentials')}
          disabled={disabled}
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      )}
    </div>
  )
}

export function KeyProxy({
  value,
  save,
}: {
  value: string
  save: (s: string) => Promise<void>
}) {
  const { t } = useTranslation()
  const [draft, setDraft] = useState(value)
  const [busy, setBusy] = useState(false)
  const submit = async () => {
    if (busy) return
    setBusy(true)
    try {
      await save(draft.trim())
    } catch (error) {
      handleServerError(error, t('Operation failed'))
    } finally {
      setBusy(false)
    }
  }
  return (
    <div className='grid min-w-40 gap-1.5'>
      <ProxyPreset perKey value={draft} onChange={setDraft} disabled={busy} />
      {draft.trim() !== value && (
        <Button type='button' size='sm' disabled={busy} onClick={submit}>
          {t('Save')}
        </Button>
      )}
    </div>
  )
}
