import { ChevronDown, Network } from 'lucide-react'
import { useI18n } from '../../i18n'
import type { DirectPeer, TelemetryDetail } from '../../types'
import { InsetPanel } from '../common/Card'
import { InfoTip } from '../common/InfoTip'

function PeerRow({ peers, game }: { peers: DirectPeer[]; game: boolean }) {
  const { t, language } = useI18n()
  const locale = language === 'zh' ? 'zh-CN' : language === 'ja' ? 'ja-JP' : 'en-US'
  const label = t(game ? 'telemetry.peerGame' : 'telemetry.peerAssets')
  if (!peers.length) {
    return (
      <div className="flex flex-wrap items-center justify-between gap-2 py-1.5">
        <span>{label}</span>
        <span className="text-label-tertiary">{t(game ? 'telemetry.peerWaiting' : 'telemetry.peerCached')}</span>
      </div>
    )
  }
  return (
    <details className="group">
      <summary className="flex items-center gap-2 py-1.5 cursor-pointer list-none [&::-webkit-details-marker]:hidden">
        <span className="shrink-0">{label}</span>
        <code className="min-w-0 flex-1 font-mono tnum text-label-primary select-text break-all">{peers[0].ip}</code>
        <ChevronDown aria-hidden className="w-3.5 h-3.5 shrink-0 text-label-tertiary group-open:rotate-180" />
      </summary>
      <ul className="pb-1.5 space-y-2">
        {peers.map((peer, index) => (
          <li key={peer.ip} className={index ? 'hairline-t pt-2' : ''}>
            {index > 0 && <code className="block font-mono tnum text-label-primary select-text break-all">{peer.ip}</code>}
            <div className="font-mono text-[11px] break-all select-text">{peer.host}</div>
            <div className="flex flex-wrap justify-between gap-x-2 text-[11px] text-label-tertiary">
              <span>{t('telemetry.peerLastSeen')}</span>
              <time className="tnum break-words" dateTime={peer.last_seen}>
                {new Date(peer.last_seen).toLocaleString(locale, { hour12: false })}
              </time>
            </div>
          </li>
        ))}
      </ul>
    </details>
  )
}

export function DirectPeers({ peers }: { peers: NonNullable<TelemetryDetail['direct_peers']> }) {
  const { t } = useI18n()
  return (
    <InsetPanel className="text-xs text-label-secondary !py-2">
      <div className="flex items-center gap-1.5 mb-1 font-medium">
        <Network aria-hidden className="w-3.5 h-3.5 text-sys-blue" />
        {t('telemetry.directPeers')}
        <InfoTip text={t('telemetry.directPeersTip')} ariaLabel={t('telemetry.directPeers')} />
      </div>
      <PeerRow peers={peers.game} game />
      <div className="hairline-t">
        <PeerRow peers={peers.assets} game={false} />
      </div>
    </InsetPanel>
  )
}
