import { renderToStaticMarkup } from 'react-dom/server'
import { it, expect } from 'vitest'
import { I18nProvider } from '../../i18n'
import { DirectDNSSettings } from './DirectDNSSettings'

it.each(['zh', 'en', 'ja'] as const)('shows system default, presets, query policy and custom resolver in %s', language => {
  const render = (server: string, ipv4Only = false) => renderToStaticMarkup(
    <I18nProvider initialLanguage={language}>
      <DirectDNSSettings server={server} ipv4Only={ipv4Only} disabled={false} onSave={() => { throw Error('unexpected save') }} />
    </I18nProvider>)
  const system = render('')
  expect(system).toContain('aria-checked="false"')
  expect(system).not.toContain('<select')
  expect(system).toContain('TUN')
  const google = render('8.8.8.8', true)
  for (const ip of ['8.8.8.8', '1.1.1.1', '223.5.5.5', '119.29.29.29']) expect(google).toContain(ip)
  expect(google).toContain('value="v4" selected')
  expect(google).not.toContain('cards.upstream.')
  const custom = render('2001:4860:4860::8888')
  expect(custom).toContain('value="2001:4860:4860::8888"')
  expect(custom).toContain('value="auto" selected')
  expect(custom).toContain('type="text"')
  expect(custom.match(/\bui-input\b/g)).toHaveLength(3)
  expect(custom).not.toContain('cards.upstream.')
})
