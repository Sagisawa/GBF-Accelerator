import { describe, it, expect, vi } from 'vitest'
import React from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import {
  TelemetryPanel,
  TelemetryPanelProps,
  formatLatencyMs,
  computeTotalQueueDrops,
} from './TelemetryPanel'
import { TelemetryDetail } from '../../types'

const baseProps: TelemetryPanelProps = {
  totalHitRate: 83.2,
  ramHitPct: 12,
  diskHitPct: 71.2,
  missHitPct: 16.8,
  ramHitsCount: 42,
  diskHitsCount: 789,
  downloadsCount: 183,
  hitsCount: 831,
  connReusePercent: 97.8,
  reusedConnections: 1156,
  newConnections: 26,
  activeForeground: 0,
  h2Count: 542,
  h1Count: 627,
  latencySamples: 512,
  p50Latency: 24,
  p95Latency: 226,
  activeApiCount: 0,
  isPrefetch: true,
  prefetchReusedCount: 0,
}

const sampleDetail: TelemetryDetail = {
  enabled: true,
  paths: {
    api: { p50_ms: 129.75, p95_ms: 369.56, p99_ms: 558.97, avg_ms: 161.98, min_ms: 80.96, max_ms: 588.74, samples: 256 },
    asset_miss_ttfb: { p50_ms: 24.58, p95_ms: 36.51, p99_ms: 54.96, avg_ms: 27.59, min_ms: 21.2, max_ms: 206.24, samples: 171 },
    ram_hit: { samples: 30, avg_ms: 0.41, max_ms: 1.51, est_p50_ms: 1, est_p95_ms: 2, est_p99_ms: 2, buckets: { '<=0.1ms': 13 } },
    disk_hit: { samples: 416, avg_ms: 5.98, max_ms: 15.75, est_p50_ms: 10, est_p95_ms: 50, est_p99_ms: 50, buckets: { '<=10ms': 119 } },
    not_modified_304: { samples: 385, avg_ms: 2.89, max_ms: 10.24, est_p50_ms: 5, est_p95_ms: 10, est_p99_ms: 50, buckets: { '<=5ms': 150 } },
  },
  upstream_stages: {
    dns: { p50_ms: 0, p95_ms: 0, p99_ms: 0, avg_ms: 0, min_ms: 0, max_ms: 0, samples: 0 },
    connect: { p50_ms: 0.5, p95_ms: 0.76, p99_ms: 1.03, avg_ms: 0.39, min_ms: 0, max_ms: 1.03, samples: 43 },
    tls: { p50_ms: 54.41, p95_ms: 251.25, p99_ms: 461.66, avg_ms: 100.64, min_ms: 38.36, max_ms: 461.66, samples: 43 },
    ttfb: { p50_ms: 107.23, p95_ms: 327.2, p99_ms: 525.02, avg_ms: 126.15, min_ms: 21.25, max_ms: 588.74, samples: 256 },
  },
  cache_breakdown: {
    ram_boost_hits: 0,
    ram_slru_hits: 42,
    disk_hits: 789,
    not_modified_hits: 385,
    cache_misses: 183,
    singleflight_shared: 12,
    disk_warm_successes: 470,
    prefetch_requests: 12,
    prefetch_successes: 12,
    prefetch_reused: 0,
  },
  queues: {
    persist_drops: 0,
    prefetch_drops: 0,
    discovery_drops: 0,
    disk_warm_drops: 0,
    log_drops: 0,
    prefetch_queue_len: 0,
  },
  runtime: {
    goroutines: 60,
    heap_alloc_mb: 85.88,
    heap_inuse_mb: 98.4,
    sys_mb: 152.39,
    num_gc: 6,
    gc_pause_last_ms: 0,
  },
}

describe('TelemetryPanel Component', () => {
  it('shows the direct address only in an expanded, active direct snapshot', () => {
    const initialDetail = {
      ...sampleDetail,
      direct_peers: {
        game: [{ ip: '192.0.2.8', host: 'game.granbluefantasy.jp', last_seen: '2026-01-02T12:00:00Z' }],
        assets: [],
      },
    }
    const render = (directActive: boolean, initialDetailOpen: boolean) =>
      renderToStaticMarkup(<TelemetryPanel {...baseProps} {...{ directActive, initialDetailOpen, initialDetail }} />)
    expect(render(true, true)).toContain('192.0.2.8')
    expect(render(false, true)).not.toContain('192.0.2.8')
    expect(render(true, false)).not.toContain('192.0.2.8')
  })

  it('stays collapsed by default without rendering detail section or calling fetchDetail', () => {
    const fetchSpy = vi.fn()
    const html = renderToStaticMarkup(
      React.createElement(TelemetryPanel, {
        ...baseProps,
        fetchDetail: fetchSpy,
      })
    )

    expect(html).toContain('aria-expanded="false"')
    expect(html).not.toContain('telemetry-detail-section')
    expect(fetchSpy).not.toHaveBeenCalled()
  })

  it('renders granular path breakdown, upstream stages, cache stats, and healthy runtime when expanded', () => {
    const html = renderToStaticMarkup(
      React.createElement(TelemetryPanel, {
        ...baseProps,
        initialDetailOpen: true,
        initialDetail: sampleDetail,
      })
    )

    expect(html).toContain('aria-expanded="true"')
    expect(html).toContain('telemetry-detail-section')
    expect(html).toContain('0.41ms')
    expect(html).toContain('2.89ms')
    expect(html).toContain('5.98ms')
    expect(html).toContain('24.6ms')
    expect(html).toContain('129.8ms')
    expect(html).toContain('54.4ms / 251.3ms')
    expect(html).toContain('85.88 / 152.39 MB')
    expect(html).toContain('470')
    expect(html).toContain('text-sys-green')
    expect(html).not.toContain('detailDisabledNote')
  })

  it('highlights queue drops in amber and shows disabled telemetry notice when enabled is false', () => {
    const congestedDetail: TelemetryDetail = {
      ...sampleDetail,
      enabled: false,
      queues: {
        persist_drops: 2,
        prefetch_drops: 1,
        discovery_drops: 0,
        disk_warm_drops: 5,
        log_drops: 0,
        prefetch_queue_len: 3,
      },
    }

    const html = renderToStaticMarkup(
      React.createElement(TelemetryPanel, {
        ...baseProps,
        initialDetailOpen: true,
        initialDetail: congestedDetail,
      })
    )

    expect(html).toContain('text-sys-amber')
    expect(html).toContain('bg-amber-500/10')
    expect(computeTotalQueueDrops(congestedDetail.queues)).toBe(8)
  })

  it('formats latencies accurately across sub-10ms, >=10ms, and zero-sample inputs', () => {
    expect(formatLatencyMs(0.41, 10)).toBe('0.41ms')
    expect(formatLatencyMs(9.99, 10)).toBe('9.99ms')
    expect(formatLatencyMs(129.75, 256)).toBe('129.8ms')
    expect(formatLatencyMs(42, 0)).toBe('--')
    expect(formatLatencyMs(Number.NaN, 5)).toBe('--')
  })
})
