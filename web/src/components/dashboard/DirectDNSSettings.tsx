import { useState } from 'react'
import { useI18n } from '../../i18n'
import { Button } from '../common/Button'
import { InsetPanel } from '../common/Card'
import { SettingToggleRow } from '../common/ToggleSwitch'

const presets = [
  ['Google', '8.8.8.8'], ['Cloudflare', '1.1.1.1'],
  ['AliDNS', '223.5.5.5'], ['DNSPod', '119.29.29.29'],
]
const key = 'cards.upstream.'

export type DNSSettings = { direct_dns_server: string; direct_dns_ipv4_only: boolean }
export type SaveDNSSettings = (patch: DNSSettings, onSaved?: (server: string) => void) => void
type Props = {
  server: string
  ipv4Only: boolean
  disabled: boolean
  onSave: SaveDNSSettings
}

// The parent keys this editor by the persisted values. Polling must not
// replace unsaved input, and opening the editor never sends a DNS query.
export function DirectDNSSettings({ server, ipv4Only, disabled, onSave }: Props) {
  const { t } = useI18n()
  const [editing, setEditing] = useState(Boolean(server))
  const [preset, setPreset] = useState(!server ? '8.8.8.8' : presets.some(([, ip]) => ip === server) ? server : '')
  const [custom, setCustom] = useState(server)
  const [v4, setV4] = useState(ipv4Only)
  const address = preset || custom.trim()
  const changed = address !== server || v4 !== ipv4Only
  const field = 'ui-input direct-dns-input block w-full min-w-0 mt-1 px-2 py-1.5 rounded-lg text-xs'
  const toggle = () => {
    if (server) onSave({ direct_dns_server: '', direct_dns_ipv4_only: false })
    else setEditing(!editing)
  }

  return <SettingToggleRow label={t(key + 'dnsSpecify')} checked={editing} onChange={toggle} disabled={disabled}
    description={<span className="break-words">{server
      ? t(key + 'dnsActive', { server, mode: v4Label(ipv4Only) })
      : t(key + 'dnsDefault')}
      <span className="block mt-1 text-label-secondary">{t(key + 'dnsCompatibility')}</span>
    </span>}>
    {editing && <InsetPanel className="space-y-2 text-xs text-label-secondary">
      <label className="block">{t(key + 'dnsServer')}
        <select className={field} value={preset} disabled={disabled} onChange={e => setPreset(e.target.value)}>
          {presets.map(([name, ip]) => <option key={ip} value={ip}>{name} · {ip}</option>)}
          <option value="">{t(key + 'dnsCustom')}</option>
        </select>
      </label>
      {!preset && <label className="block">{t(key + 'dnsAddress')}
        <input type="text" className={field + ' font-mono'} value={custom} placeholder="9.9.9.9" maxLength={45}
          disabled={disabled} autoComplete="off" spellCheck={false} onChange={e => setCustom(e.target.value)} />
      </label>}
      <label className="block">{t(key + 'dnsFamily')}
        <select className={field} value={v4 ? 'v4' : 'auto'} disabled={disabled} onChange={e => setV4(e.target.value === 'v4')}>
          <option value="auto">{v4Label(false)}</option>
          <option value="v4">{v4Label(true)}</option>
        </select>
      </label>
      <p className="leading-relaxed">{t(key + 'dnsDisclosure')}</p>
      <div className="flex flex-wrap justify-end items-center gap-2">
        {changed && <span className="mr-auto text-sys-amber">{t(key + 'dnsPending')}</span>}
        <Button type="button" size="xs" variant="primary" disabled={disabled || !changed || !address}
          onClick={() => onSave({ direct_dns_server: address, direct_dns_ipv4_only: v4 }, setCustom)}>
          {t('common.save')}
        </Button>
      </div>
    </InsetPanel>}
  </SettingToggleRow>

  function v4Label(only: boolean) {
    return t(key + (only ? 'dnsV4Only' : 'dnsAuto'))
  }
}
