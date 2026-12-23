import React, { useCallback, useEffect, useRef, useState } from 'react'
import {
  Zap,
  Globe,
  Wifi,
  ChevronDown,
  ChevronUp,
  RefreshCw,
  Copy,
  Check,
  Activity,
  Layers,
  Cpu,
  AlertTriangle,
} from 'lucide-react'
import { useI18n } from '../../i18n'
import { fetchTelemetryDetail } from '../../api'
import { TelemetryDetail } from '../../types'
import { Card, InsetPanel } from '../common/Card'
import { Button } from '../common/Button'
import { DirectPeers } from './DirectPeers'

export interface TelemetryPanelProps {
  directActive?: boolean
  totalHitRate: number
  ramHitPct: number
  diskHitPct: number
  missHitPct: number
  ramHitsCount: number
  diskHitsCount: number
  downloadsCount: number
  hitsCount: number
  connReusePercent: number
  reusedConnections: number
  newConnections: number
  activeForeground: number
  h2Count: number
  h1Count: number
  latencySamples: number
  p50Latency: number
  p95Latency: number
  activeApiCount: number
  isPrefetch: boolean
  prefetchReusedCount: number
  onToast?: (msg: string, type?: 'success' | 'error' | 'info') => void
  initialDetailOpen?: boolean
  initialDetail?: TelemetryDetail | null
  fetchDetail?: () => Promise<TelemetryDetail>
}

export function formatLatencyMs(ms: number | undefined | null, samples: number): string {
  if (!samples || samples <= 0 || typeof ms !== 'number' || !Number.isFinite(ms)) {
    return '--'
  }
  if (ms < 10) {
    return `${ms.toFixed(2)}ms`
  }
  return `${ms.toFixed(1)}ms`
}

export function computeTotalQueueDrops(queues: TelemetryDetail['queues']): number {
  return (
    (queues.persist_drops || 0) +
    (queues.prefetch_drops || 0) +
    (queues.discovery_drops || 0) +
    (queues.disk_warm_drops || 0) +
    (queues.log_drops || 0)
  )
}

function computeLogBarPercent(ms: number, maxRefMs: number, samples: number): number {
  if (!samples || samples <= 0 || !Number.isFinite(ms) || ms <= 0) {
    return 0
  }
  const denom = Math.log1p(Math.max(maxRefMs, 10))
  if (denom <= 0) return 0
  const pct = (Math.log1p(ms) / denom) * 100
  return Math.max(4, Math.min(100, Math.round(pct)))
}

interface PathRowData {
  key: string
  label: string
  dotClass: string
  barClass: string
  typicalMs: number
  p95Ms: number
  p95IsEstimate: boolean
  maxMs: number
  samples: number
}

export const TelemetryPanel: React.FC<TelemetryPanelProps> = ({
  totalHitRate,
  ramHitPct,
  diskHitPct,
  missHitPct,
  ramHitsCount,
  diskHitsCount,
  downloadsCount,
  hitsCount,
  connReusePercent,
  reusedConnections,
  newConnections,
  activeForeground,
  h2Count,
  h1Count,
  latencySamples,
  p50Latency,
  p95Latency,
  activeApiCount,
  isPrefetch,
  prefetchReusedCount,
  onToast,
  directActive = false,
  initialDetailOpen = false,
  initialDetail = null,
  fetchDetail = fetchTelemetryDetail,
}) => {
  const { t } = useI18n()
  const [isDetailOpen, setIsDetailOpen] = useState(initialDetailOpen)
  const [detail, setDetail] = useState<TelemetryDetail | null>(initialDetail)
  const [loadingDetail, setLoadingDetail] = useState(false)
  const [detailError, setDetailError] = useState<string | null>(null)
  const [copied, setCopied] = useState(false)

  const mountedRef = useRef(true)
  const requestSeqRef = useRef(0)
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      if (copyTimerRef.current) {
        clearTimeout(copyTimerRef.current)
      }
    }
  }, [])

  const loadDetail = useCallback(async () => {
    const seq = ++requestSeqRef.current
    setLoadingDetail(true)
    setDetailError(null)
    try {
      const data = await fetchDetail()
      if (!mountedRef.current || seq !== requestSeqRef.current) return
      setDetail(data)
    } catch (err: any) {
      if (!mountedRef.current || seq !== requestSeqRef.current) return
      setDetailError(err?.message || 'Request failed')
    } finally {
      if (mountedRef.current && seq === requestSeqRef.current) {
        setLoadingDetail(false)
      }
    }
  }, [fetchDetail])

  // A pending snapshot must not bring back addresses from a previous direct session.
  useEffect(() => {
    if (directActive) return
    requestSeqRef.current++
    setLoadingDetail(false)
    setDetail(prev => prev?.direct_peers ? { ...prev, direct_peers: undefined } : prev)
  }, [directActive])

  const handleToggleDetail = () => {
    const nextOpen = !isDetailOpen
    setIsDetailOpen(nextOpen)
    if (nextOpen) {
      void loadDetail()
    }
  }

  const handleCopyJson = async () => {
    if (!detail) return
    // Keep the diagnostic clipboard export free of peer addresses.
    const serialized = JSON.stringify({ ...detail, direct_peers: undefined }, null, 2)
    let ok = false
    try {
      if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(serialized)
        ok = true
      }
    } catch {
      ok = false
    }
    if (!ok && typeof document !== 'undefined') {
      try {
        const ta = document.createElement('textarea')
        ta.value = serialized
        ta.style.position = 'fixed'
        ta.style.opacity = '0'
        document.body.appendChild(ta)
        ta.focus()
        ta.select()
        ok = document.execCommand('copy')
        document.body.removeChild(ta)
      } catch {
        ok = false
      }
    }
    if (ok) {
      setCopied(true)
      onToast?.(t('telemetry.detailCopySuccess'), 'success')
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current)
      copyTimerRef.current = setTimeout(() => {
        if (mountedRef.current) setCopied(false)
      }, 2000)
    } else {
      onToast?.(t('telemetry.detailCopyFailed'), 'error')
    }
  }

  const pathRows: PathRowData[] = detail
    ? [
        {
          key: 'ram_hit',
          label: t('telemetry.detailPathRam'),
          dotClass: 'bg-emerald-500',
          barClass: 'bg-emerald-500/80',
          typicalMs: detail.paths.ram_hit.avg_ms,
          p95Ms: detail.paths.ram_hit.est_p95_ms,
          p95IsEstimate: true,
          maxMs: detail.paths.ram_hit.max_ms,
          samples: detail.paths.ram_hit.samples,
        },
        {
          key: 'not_modified_304',
          label: t('telemetry.detailPath304'),
          dotClass: 'bg-teal-500',
          barClass: 'bg-teal-500/80',
          typicalMs: detail.paths.not_modified_304.avg_ms,
          p95Ms: detail.paths.not_modified_304.est_p95_ms,
          p95IsEstimate: true,
          maxMs: detail.paths.not_modified_304.max_ms,
          samples: detail.paths.not_modified_304.samples,
        },
        {
          key: 'disk_hit',
          label: t('telemetry.detailPathDisk'),
          dotClass: 'bg-sky-500',
          barClass: 'bg-sky-500/80',
          typicalMs: detail.paths.disk_hit.avg_ms,
          p95Ms: detail.paths.disk_hit.est_p95_ms,
          p95IsEstimate: true,
          maxMs: detail.paths.disk_hit.max_ms,
          samples: detail.paths.disk_hit.samples,
        },
        {
          key: 'asset_miss_ttfb',
          label: t('telemetry.detailPathMiss'),
          dotClass: 'bg-amber-500',
          barClass: 'bg-amber-500/85',
          typicalMs: detail.paths.asset_miss_ttfb.p50_ms,
          p95Ms: detail.paths.asset_miss_ttfb.p95_ms,
          p95IsEstimate: false,
          maxMs: detail.paths.asset_miss_ttfb.max_ms,
          samples: detail.paths.asset_miss_ttfb.samples,
        },
        {
          key: 'api',
          label: t('telemetry.detailPathApi'),
          dotClass: 'bg-indigo-500',
          barClass: 'bg-indigo-500/85',
          typicalMs: detail.paths.api.p50_ms,
          p95Ms: detail.paths.api.p95_ms,
          p95IsEstimate: false,
          maxMs: detail.paths.api.max_ms,
          samples: detail.paths.api.samples,
        },
      ]
    : []

  const maxTypicalRefMs = pathRows.reduce(
    (acc, row) => (row.samples > 0 ? Math.max(acc, row.typicalMs, row.p95Ms) : acc),
    10
  )

  const totalDrops = detail ? computeTotalQueueDrops(detail.queues) : 0

  return (
    <Card>
      <div className="flex items-center justify-between gap-2 pb-2.5 hairline-b">
        <div className="flex items-center gap-2.5 min-w-0">
          <span className="w-2 h-2 rounded-full bg-sky-500 shrink-0" />
          <h3 className="text-sm sm:text-[15px] font-bold text-label-primary tracking-tight truncate">
            {t('telemetry.title')}
          </h3>
          <span className="text-[11px] text-label-tertiary font-mono tracking-wide hidden sm:inline shrink-0">
            ENGINE TELEMETRY
          </span>
        </div>

        <Button
          type="button"
          variant="desktop"
          size="xs"
          onClick={handleToggleDetail}
          aria-expanded={isDetailOpen}
          icon={
            isDetailOpen ? (
              <ChevronUp className="w-3.5 h-3.5 text-label-secondary" />
            ) : (
              <ChevronDown className="w-3.5 h-3.5 text-label-secondary" />
            )
          }
          className="shrink-0"
        >
          {isDetailOpen ? t('telemetry.detailCollapse') : t('telemetry.detailToggle')}
        </Button>
      </div>

      <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
        {/* Col 1: Asset Routing & Cache Ratio */}
        <InsetPanel className="p-3.5 sm:p-4 flex flex-col justify-between gap-3">
          <div className="flex items-center justify-between">
            <span className="text-[13px] font-semibold text-label-secondary flex items-center gap-1.5">
              <Zap className="w-4 h-4 text-emerald-500 shrink-0" />
              <span>{t('telemetry.ratioTitle')}</span>
            </span>
            <span className="text-sm sm:text-base font-bold font-mono tnum text-sys-green">
              {totalHitRate > 0 ? `${totalHitRate}%` : '--'}
            </span>
          </div>

          <div className="space-y-1.5">
            <div className="w-full h-2.5 bg-slate-500/15 rounded-full overflow-hidden flex shadow-inner">
              <div
                className="h-full bg-emerald-500 transition-all duration-300"
                style={{ width: `${ramHitPct}%` }}
                title={t('telemetry.ramHitsTip', { count: ramHitsCount, pct: ramHitPct })}
              />
              <div
                className="h-full bg-sky-500 transition-all duration-300"
                style={{ width: `${diskHitPct}%` }}
                title={t('telemetry.diskHitsTip', { count: diskHitsCount, pct: diskHitPct })}
              />
              <div
                className="h-full bg-amber-400/90 transition-all duration-300"
                style={{ width: `${missHitPct}%` }}
                title={t('telemetry.downloadsTip', { count: downloadsCount, pct: missHitPct })}
              />
            </div>
            <div className="flex items-center justify-between text-xs text-label-tertiary font-mono tnum">
              <span className="flex items-center gap-1">
                <span className="w-2 h-2 rounded-full bg-emerald-500 shrink-0" />
                RAM: {ramHitsCount}
              </span>
              <span className="flex items-center gap-1">
                <span className="w-2 h-2 rounded-full bg-sky-500 shrink-0" />
                {t('telemetry.diskCount', { count: diskHitsCount })}
              </span>
              <span className="flex items-center gap-1">
                <span className="w-2 h-2 rounded-full bg-amber-400 shrink-0" />
                {t('telemetry.downloadsCount', { count: downloadsCount })}
              </span>
            </div>
          </div>

          <div className="text-xs text-label-tertiary flex items-center justify-between pt-2 hairline-t">
            <span>{t('telemetry.savedRequests')}</span>
            <span className="font-mono tnum font-semibold text-label-primary">
              {t('telemetry.savedTimes', { count: hitsCount })}
            </span>
          </div>
        </InsetPanel>

        {/* Col 2: HTTP/2 Multiplexing & Handshake Savings */}
        <InsetPanel className="p-3.5 sm:p-4 flex flex-col justify-between gap-3">
          <div className="flex items-center justify-between gap-2">
            <span className="text-[13px] font-semibold text-label-secondary flex items-center gap-1.5 min-w-0">
              <Globe className="w-4 h-4 text-sky-500 shrink-0" />
              <span className="truncate">{t('telemetry.h2Title')}</span>
            </span>
            <span className="text-sm sm:text-base font-bold font-mono tnum text-sys-blue shrink-0">
              {connReusePercent > 0 ? `${connReusePercent}%` : '--'}
            </span>
          </div>

          <div className="space-y-2 text-xs text-label-secondary">
            <div className="flex items-center justify-between gap-2">
              <span className="text-label-tertiary">{t('telemetry.avoidHandshakes')}</span>
              <span className="font-mono tnum font-semibold text-sys-green whitespace-nowrap shrink-0">
                {t('telemetry.timesPlus', { count: reusedConnections })}
              </span>
            </div>
            <div className="flex items-center justify-between gap-2">
              <span className="text-label-tertiary">{t('telemetry.newVsActive')}</span>
              <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                {newConnections} / {activeForeground}
              </span>
            </div>
          </div>

          <div className="text-xs text-label-tertiary flex items-center justify-between gap-2 pt-2 hairline-t">
            <span>{t('telemetry.protocolMultiplex')}</span>
            <span className="font-mono tnum font-medium text-sys-blue whitespace-nowrap shrink-0">
              H2: {h2Count} | H1: {h1Count}
            </span>
          </div>
        </InsetPanel>

        {/* Col 3: Upstream Latency & Yielding Guardrail */}
        <InsetPanel className="p-3.5 sm:p-4 flex flex-col justify-between gap-3">
          <div className="flex items-center justify-between gap-2">
            <span className="text-[13px] font-semibold text-label-secondary flex items-center gap-1.5 min-w-0">
              <Wifi className="w-4 h-4 text-indigo-500 shrink-0" />
              <span className="truncate">{t('telemetry.upstreamLatencyTitle')}</span>
            </span>
            <span className="text-xs font-mono tnum text-label-tertiary whitespace-nowrap shrink-0">
              {t('telemetry.sampleCount', { count: latencySamples })}
            </span>
          </div>

          <div className="space-y-2 text-xs text-label-secondary">
            <div className="flex items-center justify-between gap-2">
              <span className="text-label-tertiary">{t('telemetry.latencyMetrics')}</span>
              <span className="font-mono tnum font-semibold text-label-primary whitespace-nowrap shrink-0">
                {p50Latency > 0 ? `${p50Latency}ms` : '--'} / {p95Latency > 0 ? `${p95Latency}ms` : '--'}
              </span>
            </div>
            <div className="flex items-center justify-between gap-2">
              <span className="text-label-tertiary">{t('telemetry.apiAvoidance')}</span>
              <span className={`font-medium whitespace-nowrap shrink-0 ${activeApiCount > 0 ? 'text-sys-amber font-semibold' : 'text-sys-green'}`}>
                {activeApiCount > 0
                  ? t('telemetry.avoidingActive', { count: activeApiCount })
                  : t('telemetry.avoidingReady')}
              </span>
            </div>
          </div>

          <div className="text-xs text-label-tertiary flex items-center justify-between gap-2 pt-2 hairline-t">
            <span>{t('telemetry.prefetchHitsTitle')}</span>
            {!isPrefetch ? (
              <span className="text-label-tertiary font-medium whitespace-nowrap shrink-0">{t('cards.upstream.failoverNotEnabled')}</span>
            ) : prefetchReusedCount > 0 ? (
              <span className="font-mono tnum font-semibold text-indigo-500 dark:text-indigo-400 whitespace-nowrap shrink-0">
                {t('telemetry.prefetchHitItems', { count: prefetchReusedCount })}
              </span>
            ) : diskHitsCount + ramHitsCount > 0 ? (
              <span className="font-medium text-sys-green whitespace-nowrap shrink-0">{t('telemetry.prefetchReady')}</span>
            ) : (
              <span className="font-medium text-label-tertiary whitespace-nowrap shrink-0">{t('telemetry.prefetchPending')}</span>
            )}
          </div>
        </InsetPanel>
      </div>

      {/* Collapsible On-Demand Granular Diagnostics */}
      {isDetailOpen && (
        <div className="pt-3 hairline-t space-y-3" data-testid="telemetry-detail-section">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-xs text-label-tertiary">
              {t('telemetry.detailSubtitle')}
            </span>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button
                type="button"
                variant="desktop"
                size="xs"
                onClick={() => void loadDetail()}
                loading={loadingDetail}
                icon={<RefreshCw className="w-3 h-3" />}
              >
                {t('telemetry.detailRefresh')}
              </Button>
              <Button
                type="button"
                variant="desktop"
                size="xs"
                onClick={() => void handleCopyJson()}
                disabled={!detail}
                icon={copied ? <Check className="w-3 h-3 text-sys-green" /> : <Copy className="w-3 h-3" />}
              >
                {copied ? t('telemetry.detailCopied') : t('telemetry.detailCopyJson')}
              </Button>
            </div>
          </div>

          {detailError && !detail && (
            <InsetPanel className="p-3 flex items-center justify-between gap-3">
              <div className="flex items-center gap-2 text-xs text-sys-red min-w-0">
                <AlertTriangle className="w-4 h-4 shrink-0" />
                <span className="truncate">{t('telemetry.detailError', { error: detailError })}</span>
              </div>
              <Button type="button" variant="desktop" size="xs" onClick={() => void loadDetail()}>
                {t('telemetry.detailRetry')}
              </Button>
            </InsetPanel>
          )}

          {loadingDetail && !detail && (
            <InsetPanel className="p-4 text-xs text-label-tertiary text-center">
              {t('telemetry.detailLoading')}
            </InsetPanel>
          )}

          {detail && (
            <>
              {!detail.enabled && (
                <div className="px-3 py-2 rounded-xl bg-amber-500/10 border border-amber-500/20 text-xs text-sys-amber flex items-center gap-2">
                  <AlertTriangle className="w-3.5 h-3.5 shrink-0" />
                  <span>{t('telemetry.detailDisabledNote')}</span>
                </div>
              )}

              {detailError && (
                <div className="px-3 py-2 rounded-xl bg-rose-500/10 border border-rose-500/20 text-xs text-sys-red flex items-center justify-between gap-2">
                  <span className="truncate">{t('telemetry.detailError', { error: detailError })}</span>
                  <Button type="button" variant="ghost" size="xs" onClick={() => void loadDetail()}>
                    {t('telemetry.detailRetry')}
                  </Button>
                </div>
              )}

              {directActive && detail.direct_peers && <DirectPeers peers={detail.direct_peers} />}

              {/* Row 1: Path-level latency breakdown (local vs upstream) */}
              <InsetPanel className="p-3.5 sm:p-4 space-y-2.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-[13px] font-semibold text-label-secondary flex items-center gap-1.5">
                    <Activity className="w-4 h-4 text-sky-500 shrink-0" />
                    <span>{t('telemetry.detailPathsTitle')}</span>
                  </span>
                </div>

                <div className="overflow-x-auto">
                  <div className="min-w-[460px] space-y-1.5">
                    <div className="grid grid-cols-[minmax(140px,1.5fr)_minmax(72px,1fr)_84px_84px_76px_58px] items-center gap-2 pb-1 text-[11px] text-label-tertiary hairline-b">
                      <span>{t('telemetry.detailColPath')}</span>
                      <span />
                      <span className="text-right">{t('telemetry.detailColTypical')}</span>
                      <span className="text-right">{t('telemetry.detailColP95')}</span>
                      <span className="text-right">{t('telemetry.detailColMax')}</span>
                      <span className="text-right">{t('telemetry.detailColSamples')}</span>
                    </div>

                    {pathRows.map((row) => {
                      const barPct = computeLogBarPercent(row.typicalMs, maxTypicalRefMs, row.samples)
                      const p95Text =
                        row.samples > 0
                          ? `${row.p95IsEstimate ? '<=' : ''}${formatLatencyMs(row.p95Ms, row.samples)}`
                          : '--'
                      return (
                        <div
                          key={row.key}
                          className="grid grid-cols-[minmax(140px,1.5fr)_minmax(72px,1fr)_84px_84px_76px_58px] items-center gap-2 py-1 text-xs"
                        >
                          <span className="flex items-center gap-1.5 text-label-secondary min-w-0">
                            <span className={`w-1.5 h-1.5 rounded-full shrink-0 ${row.dotClass}`} />
                            <span className="truncate">{row.label}</span>
                          </span>
                          <div className="h-1.5 w-full rounded-full bg-slate-500/15 overflow-hidden">
                            {barPct > 0 && (
                              <div
                                className={`h-full rounded-full transition-all duration-300 ${row.barClass}`}
                                style={{ width: `${barPct}%` }}
                              />
                            )}
                          </div>
                          <span className="text-right font-mono tnum font-semibold text-label-primary">
                            {formatLatencyMs(row.typicalMs, row.samples)}
                          </span>
                          <span className="text-right font-mono tnum text-label-secondary">
                            {p95Text}
                          </span>
                          <span className="text-right font-mono tnum text-label-tertiary">
                            {formatLatencyMs(row.maxMs, row.samples)}
                          </span>
                          <span className="text-right font-mono tnum text-label-tertiary">
                            {row.samples.toLocaleString()}
                          </span>
                        </div>
                      )
                    })}
                  </div>
                </div>
              </InsetPanel>

              {/* Row 2: 3-column diagnostics grid */}
              <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
                {/* Upstream stages */}
                <InsetPanel className="p-3.5 space-y-2.5">
                  <div className="flex items-center gap-1.5 text-[13px] font-semibold text-label-secondary">
                    <Wifi className="w-4 h-4 text-indigo-500 shrink-0" />
                    <span className="truncate">{t('telemetry.detailStagesTitle')}</span>
                  </div>
                  <div className="space-y-1.5 text-xs">
                    {[
                      { label: t('telemetry.detailStageDns'), stat: detail.upstream_stages.dns },
                      { label: t('telemetry.detailStageConnect'), stat: detail.upstream_stages.connect },
                      { label: t('telemetry.detailStageTls'), stat: detail.upstream_stages.tls },
                      { label: t('telemetry.detailStageTtfb'), stat: detail.upstream_stages.ttfb },
                    ].map((stage) => (
                      <div key={stage.label} className="flex items-center justify-between gap-2">
                        <span className="text-label-tertiary truncate">{stage.label}</span>
                        <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                          {stage.stat.samples > 0
                            ? `${formatLatencyMs(stage.stat.p50_ms, stage.stat.samples)} / ${formatLatencyMs(stage.stat.p95_ms, stage.stat.samples)}`
                            : '--'}
                        </span>
                      </div>
                    ))}
                  </div>
                </InsetPanel>

                {/* Cache breakdown */}
                <InsetPanel className="p-3.5 space-y-2.5">
                  <div className="flex items-center gap-1.5 text-[13px] font-semibold text-label-secondary">
                    <Layers className="w-4 h-4 text-emerald-500 shrink-0" />
                    <span className="truncate">{t('telemetry.detailBreakdownTitle')}</span>
                  </div>
                  <div className="space-y-1.5 text-xs">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailBoostVsSlru')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.cache_breakdown.ram_boost_hits.toLocaleString()} / {detail.cache_breakdown.ram_slru_hits.toLocaleString()}
                      </span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailNotModifiedHits')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.cache_breakdown.not_modified_hits.toLocaleString()}
                      </span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailSingleFlight')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.cache_breakdown.singleflight_shared.toLocaleString()}
                      </span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailDiskWarm')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.cache_breakdown.disk_warm_successes.toLocaleString()}
                      </span>
                    </div>
                  </div>
                </InsetPanel>

                {/* Queue health & runtime */}
                <InsetPanel className="p-3.5 space-y-2.5">
                  <div className="flex items-center gap-1.5 text-[13px] font-semibold text-label-secondary">
                    <Cpu className="w-4 h-4 text-sky-500 shrink-0" />
                    <span className="truncate">{t('telemetry.detailHealthTitle')}</span>
                  </div>
                  <div className="space-y-1.5 text-xs">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailQueueDrops')}</span>
                      <span
                        className={`font-mono tnum font-semibold whitespace-nowrap shrink-0 ${
                          totalDrops > 0 ? 'text-sys-amber' : 'text-sys-green'
                        }`}
                      >
                        {totalDrops > 0 ? totalDrops.toLocaleString() : t('telemetry.detailQueueHealthy')}
                      </span>
                    </div>
                    {totalDrops > 0 && (
                      <div className="text-[11px] font-mono tnum text-sys-amber leading-snug">
                        {t('telemetry.detailQueueDropItems', {
                          persist: detail.queues.persist_drops,
                          prefetch: detail.queues.prefetch_drops,
                          discovery: detail.queues.discovery_drops,
                          warm: detail.queues.disk_warm_drops,
                          log: detail.queues.log_drops,
                        })}
                      </div>
                    )}
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailHeapMem')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.runtime.heap_alloc_mb} / {detail.runtime.sys_mb} MB
                      </span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailGoroutines')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {detail.runtime.goroutines}
                      </span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-label-tertiary truncate">{t('telemetry.detailGcStats')}</span>
                      <span className="font-mono tnum text-label-primary whitespace-nowrap shrink-0">
                        {t('telemetry.detailGcSummary', {
                          count: detail.runtime.num_gc,
                          ms: detail.runtime.gc_pause_last_ms,
                        })}
                      </span>
                    </div>
                  </div>
                </InsetPanel>
              </div>
            </>
          )}
        </div>
      )}
    </Card>
  )
}
