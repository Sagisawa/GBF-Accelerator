import { describe, it, expect, vi } from 'vitest'
import React from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { NetworkCertCard, NetworkCertCardProps } from './NetworkCertCard'
import { CaCertModal } from '../modals/CaCertModal'
import { translate } from '../../i18n'

describe('NetworkCertCard & CaCertModal managed mode', () => {
  const baseProps: NetworkCertCardProps = {
    status: { managed: true, ca_installed: false } as any,
    isManaged: true,
    loadingAction: null,
    caStatusKnown: true,
    isCaInstalled: false,
    caFingerprint: 'AA:BB:CC:DD',
    isAutoPac: false,
    isAutoStart: false,
    isAutoUpdate: true,
    onOpenCaInstall: vi.fn(),
    onOpenCaUninstall: vi.fn(),
    onToggleAutoPac: vi.fn(),
    onToggleAutoStart: vi.fn(),
    onToggleAutoUpdate: vi.fn(),
  }

  it('shows in-app pinned green status instead of red not-installed when managed and disables system toggles', () => {
    const html = renderToStaticMarkup(React.createElement(NetworkCertCard, baseProps))

    expect(html).toContain(translate('zh', 'cards.network.certManagedPinned'))
    expect(html).toContain(translate('zh', 'cards.network.certManagedStatus'))
    expect(html).toContain(translate('zh', 'cards.network.certSystemUntrustedHint'))
    expect(html).not.toContain('text-sys-red')
    expect(html).toContain('text-sys-green')
    expect(html).toContain(translate('zh', 'cards.network.managedDisabledTip'))
  })

  it('keeps red not-installed badge in standalone mode when OS CA is uninstalled', () => {
    const html = renderToStaticMarkup(
      React.createElement(NetworkCertCard, {
        ...baseProps,
        isManaged: false,
        status: { managed: false, ca_installed: false } as any,
      })
    )

    expect(html).toContain(translate('zh', 'cards.network.certNotInstalled'))
    expect(html).toContain('text-sys-red')
    expect(html).not.toContain(translate('zh', 'cards.network.certManagedPinned'))
  })

  it('renders managed notice banner inside CaCertModal when isManaged is true', () => {
    const htmlManaged = renderToStaticMarkup(
      React.createElement(CaCertModal, {
        isOpen: true,
        onClose: vi.fn(),
        isInstalled: false,
        isManaged: true,
        fingerprint: 'AA:BB:CC:DD',
        actionType: 'install',
      })
    )
    expect(htmlManaged).toContain(translate('zh', 'modals.caCert.managedNoticeTitle'))
    expect(htmlManaged).toContain(translate('zh', 'modals.caCert.managedNoticeDesc'))
    expect(htmlManaged).toContain(translate('zh', 'modals.caCert.osStatusLead'))
    expect(htmlManaged).toContain(translate('zh', 'modals.caCert.osStatusOptional'))
    expect(htmlManaged).not.toContain('text-red-600')

    const htmlStandalone = renderToStaticMarkup(
      React.createElement(CaCertModal, {
        isOpen: true,
        onClose: vi.fn(),
        isInstalled: false,
        isManaged: false,
        fingerprint: 'AA:BB:CC:DD',
        actionType: 'install',
      })
    )
    expect(htmlStandalone).not.toContain(translate('zh', 'modals.caCert.managedNoticeTitle'))
    expect(htmlStandalone).toContain(translate('zh', 'modals.caCert.statusLead'))
    expect(htmlStandalone).toContain(translate('zh', 'modals.caCert.statusUntrusted'))
    expect(htmlStandalone).toContain('text-red-600')
  })
})
