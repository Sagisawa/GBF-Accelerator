import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import { I18nProvider } from '../../i18n'
import type { DirectPeer } from '../../types'
import { DirectPeers } from './DirectPeers'

const last_seen = '2026-01-02T12:00:00Z'
const game: DirectPeer = { host: 'game.granbluefantasy.jp', ip: '192.0.2.1', last_seen }
const asset: DirectPeer = { host: 'prd-game-a-granbluefantasy.akamaized.net', ip: '2001:db8::1', last_seen }

describe('DirectPeers', () => {
  it.each([['zh', 'zh-CN'], ['ja', 'ja-JP'], ['en', 'en-US']] as const)(
    'formats the new connection time using %s regional settings', (language, locale) => {
      const html = renderToStaticMarkup(
        <I18nProvider initialLanguage={language}><DirectPeers peers={{ game: [game], assets: [] }} /></I18nProvider>,
      )
      expect(html).toContain(new Date(last_seen).toLocaleString(locale, { hour12: false }))
    },
  )

  it('shows the newest peer in each summary and keeps history in the matching row', () => {
    const html = renderToStaticMarkup(
      <DirectPeers peers={{ game: [game, { ...game, ip: '192.0.2.2' }], assets: [asset] }} />,
    )
    const rows = html.split('<details')
    expect(rows).toHaveLength(3)
    expect(rows[1].split('</summary>')[0]).toContain(game.ip)
    expect(rows[1].split('</summary>')[0]).not.toContain('192.0.2.2')
    expect(rows[1]).toContain(game.host)
    expect(rows[1]).toContain('192.0.2.2')
    expect(rows[1]).not.toContain(asset.ip)
    expect(rows[2].split('</summary>')[0]).toContain(asset.ip)
    expect(rows[2]).toContain(asset.host)
    expect(rows[2]).toContain(last_seen)
    expect(rows[2]).not.toContain(game.ip)
  })

  it('distinguishes empty lists from recorded connections', () => {
    const html = renderToStaticMarkup(<DirectPeers peers={{ game: [], assets: [] }} />)
    expect(html).toContain('等待请求')
    expect(html).toContain('等待下载')
    expect(html).not.toContain('<time')
    expect(html).not.toContain('<details')
  })

  it.each([['en', 'Last used', 'Waiting for download'], ['ja', '最終使用', 'ダウンロード待ち']] as const)(
    'localizes timestamps and empty states for %s', (language, lastUsed, waiting) => {
      const html = renderToStaticMarkup(
        <I18nProvider initialLanguage={language}><DirectPeers peers={{ game: [game], assets: [] }} /></I18nProvider>,
      )
      expect(html).toContain(lastUsed)
      expect(html).toContain(waiting)
    },
  )
})
