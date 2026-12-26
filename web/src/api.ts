import {
  RuntimeStatus,
  TelemetrySummary,
  TelemetryDetail,
  CacheStats,
  PrefetchStatus,
  LogItem,
  UpdateInfo,
  UpdateDownloadStatus,
  AndroidEnvStatus,
  AndroidComponentDownloadProgress,
  AndroidPackageInspection,
  AndroidPatchProgress,
  AdbDevicesResponse,
  AdbProbeAppResponse,
  AdbInstallResponse,
  AdbListBrowsersResponse,
  HealthResponse,
  RepairResponse,
  BreakdownResponse,
} from './types'

const BASE = ''

export class ApiError extends Error {
  code?: string
  validationCode?: string
  status?: number

  constructor(message: string, opts?: { code?: string; validationCode?: string; status?: number }) {
    super(message)
    this.name = 'ApiError'
    this.code = opts?.code
    this.validationCode = opts?.validationCode
    this.status = opts?.status
  }
}

const CACHE_DIR_VALIDATION_KEY_MAP: Record<string, string> = {
  ERR_DIRECTORY_NOT_WRITABLE: 'toasts.cacheDirErrNotWritable',
  CACHE_DIR_NOT_WRITABLE: 'toasts.cacheDirErrNotWritable',
  ERR_SYSTEM_DIRECTORY: 'toasts.cacheDirErrSystemDir',
  ERR_ROOT_DIRECTORY: 'toasts.cacheDirErrRootDir',
  ERR_DRIVE_ROOT: 'toasts.cacheDirErrRootDir',
  ERR_UNC_ROOT: 'toasts.cacheDirErrRootDir',
  ERR_USER_PROTECTED_DIRECTORY: 'toasts.cacheDirErrUserProtected',
  ERR_ANCESTOR_PROTECTED_DIRECTORY: 'toasts.cacheDirErrUserProtected',
  CACHE_DIR_OPEN_FAILED: 'toasts.cacheDirErrOpenFailed',
}

export function resolveCacheDirErrorKey(err?: {
  code?: string
  validationCode?: string
  validation_code?: string
  message?: string
} | null): string | null {
  if (!err) return null
  const candidates = [err.validationCode, err.validation_code, err.code]
  for (const code of candidates) {
    if (code && CACHE_DIR_VALIDATION_KEY_MAP[code]) {
      return CACHE_DIR_VALIDATION_KEY_MAP[code]
    }
  }
  const msg = err.message || ''
  for (const [code, key] of Object.entries(CACHE_DIR_VALIDATION_KEY_MAP)) {
    if (msg.includes(`(${code})`) || msg.includes(code)) {
      return key
    }
  }
  return null
}

export async function fetchHealth(): Promise<HealthResponse> {
  const res = await fetch(`${BASE}/api/health`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function repairHealth(params?: { code?: string; all?: boolean }): Promise<RepairResponse> {
  const body: Record<string, any> = {}
  if (params?.code) {
    body.code = params.code
  }
  if (params?.all) {
    body.all = true
  }
  const res = await fetch(`${BASE}/api/health/repair`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const data = await res.json().catch(() => null)
    if (data && data.message) {
      throw new Error(data.message)
    }
    throw new Error(`HTTP ${res.status}`)
  }
  return res.json()
}

export async function fetchStatus(): Promise<RuntimeStatus> {
  const res = await fetch(`${BASE}/api/status`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function fetchConfig(): Promise<Record<string, any>> {
  const res = await fetch(`${BASE}/api/config`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  return data.config || {}
}

export interface ApplyConfigResponse {
  ok: boolean
  message?: string
  config?: Record<string, any>
  control_url?: string
  warnings?: string[]
}

export async function applyConfig(patch: Record<string, any>): Promise<ApplyConfigResponse> {
  const res = await fetch(`${BASE}/api/config/apply`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(patch),
  })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  const data: ApplyConfigResponse = await res.json()
  if (data.control_url && data.config?.control_port) {
    const targetPort = String(data.config.control_port)
    const currentPort = window.location.port || (window.location.protocol === 'https:' ? '443' : '80')
    if (targetPort !== currentPort && (window.location.hostname === '127.0.0.1' || window.location.hostname === 'localhost')) {
      window.dispatchEvent(new CustomEvent('gbf-control-port-migrating', { detail: { control_url: data.control_url } }))
      const base = data.control_url.replace(/\/+$/, '')
      const suffix = `${window.location.pathname || '/'}${window.location.search || ''}${window.location.hash || ''}`
      setTimeout(() => {
        window.location.href = `${base}${suffix}`
      }, 500)
    }
  }
  return data
}

export function applyConfigKeepAlive(patch: Record<string, any>): void {
  if (typeof fetch === 'undefined') return
  try {
    fetch(`${BASE}/api/config/apply`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(patch),
      keepalive: true,
    }).catch(() => {})
  } catch {
    // Ignore unload transmission errors
  }
}

export async function toggleProxy(start: boolean): Promise<RuntimeStatus> {
  const endpoint = start ? '/api/proxy/start' : '/api/proxy/stop'
  const res = await fetch(`${BASE}${endpoint}`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    throw new Error(data.message || data.error || `HTTP ${res.status}`)
  }
  const data = await res.json()
  if (data.status) return data.status
  return fetchStatus()
}

export async function fetchCacheStats(): Promise<CacheStats> {
  const res = await fetch(`${BASE}/api/cache/stats`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export function formatBytesBinary(bytes: number | undefined | null): string {
  const b = typeof bytes === 'number' && Number.isFinite(bytes) && bytes > 0 ? bytes : 0
  if (b < 1024) return `${b} B`
  const kib = b / 1024
  if (kib < 1024) return `${kib.toFixed(1)} KiB`
  const mib = kib / 1024
  if (mib < 1024) return `${mib.toFixed(2)} MiB`
  const gib = mib / 1024
  return `${gib.toFixed(2)} GiB`
}

export async function clearCache(ramOnly = false): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/clear?ram_only=${ramOnly}`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function auditCache(): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/audit`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function slimCache(keep = 8, snapshotId?: string): Promise<any> {
  const init: RequestInit = { method: 'POST' }
  if (snapshotId) {
    init.headers = { 'Content-Type': 'application/json' }
    init.body = JSON.stringify({ keep, snapshot_id: snapshotId })
  }
  const res = await fetch(`${BASE}/api/cache/slim?keep=${keep}`, init)
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function fetchCacheBreakdown(): Promise<BreakdownResponse> {
  const res = await fetch(`${BASE}/api/cache/breakdown`, { cache: 'no-store' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function startCacheBreakdownScan(): Promise<{
  ok: boolean
  task_id: string
  task: string
  status: string
  message?: string
}> {
  const res = await fetch(`${BASE}/api/cache/breakdown/scan`, { method: 'POST' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function clearCacheCategories(
  snapshotId: string,
  categories: string[],
  namespaces?: string[],
  slimVersioned?: boolean
): Promise<{
  ok: boolean
  task_id: string
  task: string
  status: string
  categories: string[]
  message?: string
}> {
  const body: Record<string, any> = {
    snapshot_id: snapshotId,
    categories,
  }
  if (namespaces && namespaces.length > 0) {
    body.namespaces = namespaces
  }
  if (slimVersioned) {
    body.slim_versioned = true
  }
  const res = await fetch(`${BASE}/api/cache/clear-category`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function startBoost(): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/boost`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function disableBoost(): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/boost/disable`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function fetchPrefetchStatus(): Promise<PrefetchStatus> {
  const res = await fetch(`${BASE}/api/prefetch/status`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function fetchTelemetry(): Promise<TelemetrySummary> {
  const res = await fetch(`${BASE}/api/telemetry`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  return data.telemetry
}

export async function fetchTelemetryDetail(): Promise<TelemetryDetail> {
  const res = await fetch(`${BASE}/api/telemetry/detail`, { cache: 'no-store' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  if (!data || !data.detail) {
    throw new Error('Invalid telemetry detail response')
  }
  return data.detail
}

export async function fetchLogs(): Promise<LogItem[]> {
  const res = await fetch(`${BASE}/api/logs`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  return data.logs || []
}

export async function openCacheFolder(): Promise<void> {
  const res = await fetch(`${BASE}/api/cache/open-folder`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
}

export async function browseDirectory(): Promise<string> {
  const res = await fetch(`${BASE}/api/utils/browse-dir`, { method: 'POST' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  return data.path || ''
}

export async function testLatency(proxy?: string, fast: boolean = false): Promise<any> {
  const params = new URLSearchParams()
  if (proxy) params.set('proxy', proxy)
  if (fast) params.set('fast', '1')
  const qs = params.toString()
  const url = qs ? `${BASE}/api/latency-test?${qs}` : `${BASE}/api/latency-test`
  const res = await fetch(url, { cache: 'no-store' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function detectUpstream(): Promise<any> {
  const res = await fetch(`${BASE}/api/upstream/detect`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function fetchUpstreamStatus(): Promise<any> {
  const res = await fetch(`${BASE}/api/upstream/status`, { cache: 'no-store' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  const data = await res.json()
  return data?.status ?? data
}

export async function detectACGPower(): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/detect-acgpower`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export interface FirewallStatus {
  ok: boolean
  supported: boolean
  allowed: boolean
  port: number
  network_categories: string[]
  has_private: boolean
  has_public: boolean
  has_domain: boolean
  rule_name: string
}

export class APIError extends Error {
  code?: string

  constructor(message: string, code?: string) {
    super(message)
    this.name = 'APIError'
    this.code = code
  }
}

export async function fetchFirewallStatus(): Promise<FirewallStatus> {
  const res = await fetch(`${BASE}/api/firewall/status`, { cache: 'no-store' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new APIError(data.message || data.error || `HTTP ${res.status}`, data.code)
  }
  return data
}

export async function applyFirewallRule(): Promise<any> {
  const res = await fetch(`${BASE}/api/firewall/apply`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new APIError(data.message || data.error || `HTTP ${res.status}`, data.code)
  }
  return data
}

export async function fetchCertStatus(): Promise<any> {
  const res = await fetch(`${BASE}/api/cert/status`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function installCert(): Promise<any> {
  const res = await fetch(`${BASE}/api/cert/install`, { method: 'POST' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function uninstallCert(): Promise<any> {
  const res = await fetch(`${BASE}/api/cert/uninstall`, { method: 'POST' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function cleanLegacyCert(): Promise<any> {
  const res = await fetch(`${BASE}/api/cert/clean-legacy`, { method: 'POST' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function fetchStartupStatus(): Promise<any> {
  const res = await fetch(`${BASE}/api/startup/status`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function setStartup(enabled: boolean): Promise<any> {
  const res = await fetch(`${BASE}/api/startup/set`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ enabled }),
  })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function toggleSysProxy(enable: boolean): Promise<any> {
  const endpoint = enable ? '/api/sysproxy/enable' : '/api/sysproxy/disable'
  const res = await fetch(`${BASE}${endpoint}`, { method: 'POST' })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function fetchCacheTaskStatus(): Promise<any> {
  const res = await fetch(`${BASE}/api/cache/task-status`)
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.json()
}

export async function cancelCacheTask(taskId?: string): Promise<any> {
  const init: RequestInit = { method: 'POST' }
  if (taskId) {
    init.headers = { 'Content-Type': 'application/json' }
    init.body = JSON.stringify({ task_id: taskId })
  }
  const res = await fetch(`${BASE}/api/cache/cancel-task`, init)
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    const msg = data.error || data.message || `HTTP ${res.status}`
    throw new ApiError(msg, {
      code: data.code,
      validationCode: data.validation_code,
      status: res.status,
    })
  }
  return res.json()
}

export async function checkForUpdate(): Promise<UpdateInfo> {
  const res = await fetch(`${BASE}/api/update/check`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function downloadUpdate(url?: string, dest?: string, sha256?: string, version?: string): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/update/download`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      url: url || '',
      dest: dest || '',
      sha256: sha256 || '',
      version: version || '',
    }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function applyDownloadedUpdate(): Promise<{ ok: boolean; message?: string; version?: string }> {
  const res = await fetch(`${BASE}/api/update/apply`, { method: 'POST' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function fetchDownloadStatus(): Promise<UpdateDownloadStatus> {
  const res = await fetch(`${BASE}/api/update/download-status`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function cancelDownload(): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/update/download-cancel`, { method: 'POST' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function openUpdateFolder(): Promise<{ ok: boolean; path?: string }> {
  const res = await fetch(`${BASE}/api/update/open-folder`, { method: 'POST' })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}


export async function quitApp(): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/app/quit`, { method: 'POST' })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    throw new Error(data.message || data.error || `HTTP ${res.status}`)
  }
  return res.json()
}

export async function fetchAndroidEnv(): Promise<AndroidEnvStatus> {
  const res = await fetch(`${BASE}/api/android/env`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function inspectAndroidPackage(filePath: string): Promise<AndroidPackageInspection> {
  const res = await fetch(`${BASE}/api/android/inspect`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ file_path: filePath }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function uploadAndroidPackage(
  file: File,
  onProgress?: (percent: number) => void
): Promise<AndroidPackageInspection> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open('POST', `${BASE}/api/android/upload`)

    if (xhr.upload && onProgress) {
      xhr.upload.onprogress = (event) => {
        if (event.lengthComputable) {
          const percent = Math.round((event.loaded / event.total) * 100)
          onProgress(percent)
        }
      }
    }

    xhr.onload = () => {
      try {
        const data = JSON.parse(xhr.responseText || '{}')
        if (xhr.status >= 200 && xhr.status < 300) {
          resolve(data)
        } else {
          reject(new Error(data.error || data.message || `HTTP ${xhr.status}`))
        }
      } catch (err: any) {
        reject(new Error(`Failed to parse response: ${err.message}`))
      }
    }

    xhr.onerror = () => {
      reject(new Error('Network error during file upload'))
    }

    const formData = new FormData()
    formData.append('file', file)
    xhr.send(formData)
  })
}

export async function startAndroidPatch(
  filePath: string,
  outputDir?: string,
  autoBackup?: boolean
): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/android/patch`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      file_path: filePath,
      output_dir: outputDir || '',
      auto_backup: autoBackup !== undefined ? autoBackup : true,
    }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function fetchAndroidPatchStatus(): Promise<AndroidPatchProgress> {
  const res = await fetch(`${BASE}/api/android/patch/status`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function cancelAndroidPatch(): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/android/patch/cancel`, {
    method: 'POST',
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function openPatchOutputFolder(path?: string): Promise<{ ok: boolean; path?: string }> {
  const res = await fetch(`${BASE}/api/android/patch/open-output`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path: path || '' }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function openPatchBackupFolder(): Promise<{ ok: boolean; path?: string }> {
  const res = await fetch(`${BASE}/api/android/patch/open-backup`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function installAllAndroidEnv(customUrls?: Record<string, string>): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/android/env/install-all`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ custom_urls: customUrls }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function uninstallAllAndroidEnv(): Promise<{ ok: boolean; message?: string; freed_files?: number; freed_bytes?: number }> {
  const res = await fetch(`${BASE}/api/android/env/uninstall-all`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function downloadAndroidComponents(force?: boolean, customUrls?: Record<string, string>): Promise<{ ok: boolean; message?: string; already_installed?: boolean }> {
  const res = await fetch(`${BASE}/api/android/components/download`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ force: !!force, custom_urls: customUrls }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function fetchAndroidComponentDownloadStatus(): Promise<{ ok: boolean; active: boolean; progress: AndroidComponentDownloadProgress }> {
  const res = await fetch(`${BASE}/api/android/components/download-status`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function cancelAndroidComponentDownload(): Promise<{ ok: boolean; message?: string }> {
  const res = await fetch(`${BASE}/api/android/components/download-cancel`, {
    method: 'POST',
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function fetchAdbDevices(): Promise<AdbDevicesResponse> {
  const res = await fetch(`${BASE}/api/android/adb/devices`)
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function fetchDeviceBrowsers(serial: string): Promise<AdbListBrowsersResponse> {
  const res = await fetch(`${BASE}/api/android/adb/list-browsers`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function probeDeviceApp(serial: string, packageName = 'com.dena.skyleap'): Promise<AdbProbeAppResponse> {
  const res = await fetch(`${BASE}/api/android/adb/probe-app`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial, package_name: packageName }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function extractDeviceApp(serial: string, packageName = 'com.dena.skyleap'): Promise<AndroidPackageInspection> {
  const res = await fetch(`${BASE}/api/android/adb/extract`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial, package_name: packageName }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function installToDevice(
  serial: string,
  packageName = 'com.dena.skyleap',
  forceUninstall = false
): Promise<AdbInstallResponse> {
  const res = await fetch(`${BASE}/api/android/adb/install`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial, package_name: packageName, force_uninstall: forceUninstall }),
  })
  const data = await res.json().catch(() => ({}))
  if (res.status === 409 && data.signature_mismatch) {
    return data
  }
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function downloadAdbPlatformTools(): Promise<{ ok: boolean; message?: string; adb_path?: string }> {
  const res = await fetch(`${BASE}/api/android/adb/download-tools`, {
    method: 'POST',
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export async function installHostAppToDevice(
  serial: string
): Promise<{ ok: boolean; message?: string; output?: string; error?: string }> {
  const res = await fetch(`${BASE}/api/android/adb/install-host-app`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export interface AccPatchInstallResponse {
  ok: boolean
  message?: string
  tag?: string
  asset_name?: string
  sha256?: string
  output?: string
  signature_mismatch?: boolean
  error?: string
  details?: string
}

export async function installAccPatchToDevice(
  serial: string,
  forceUninstall: boolean = false
): Promise<AccPatchInstallResponse> {
  const res = await fetch(`${BASE}/api/android/adb/install-acc-patch`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ serial, force_uninstall: forceUninstall }),
  })
  const data = await res.json().catch(() => ({}))
  if (res.status === 409 && data.signature_mismatch) {
    return data
  }
  if (!res.ok) {
    throw new Error(data.error || data.message || `HTTP ${res.status}`)
  }
  return data
}

export type CacheMigrationMode = 'migrate' | 'switch_only' | 'overwrite'

export interface MigrateStandardOptions {
  mode?: CacheMigrationMode
}

export interface MigrateStandardResponse {
  ok: boolean
  mode?: string
  new_dir?: string
  message?: string
  code?: string
  target_dir?: string
  backup_dir?: string
  warning?: string
  error?: string
}

export class CacheMigrationError extends Error {
  code?: string
  targetDir?: string
  backupDir?: string

  constructor(message: string, code?: string, targetDir?: string, backupDir?: string) {
    super(message)
    this.name = 'CacheMigrationError'
    this.code = code
    this.targetDir = targetDir
    this.backupDir = backupDir
  }
}

export async function migrateToStandardCache(options?: MigrateStandardOptions): Promise<MigrateStandardResponse> {
  const mode = options?.mode || 'migrate'
  const res = await fetch(`${BASE}/api/cache/migrate-standard`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ mode }),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok || data.ok === false) {
    const errMsg = data.error || data.message || `HTTP ${res.status}`
    throw new CacheMigrationError(errMsg, data.code, data.target_dir, data.backup_dir)
  }
  return data
}






