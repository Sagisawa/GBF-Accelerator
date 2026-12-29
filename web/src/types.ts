export interface RuntimeStatus {
  version: string;
  managed?: boolean;
  language?: string;
  platform?: string;
  arch?: string;
  proxy_running: boolean;
  listen_host: string;
  listen_port: number;
  control_port: number;
  upstream_proxy: string;
  asset_upstream_proxy?: string;
  effective_asset_upstream_proxy?: string;
  direct_mode: boolean;
  direct_dns_server?: string;
  direct_dns_ipv4_only?: boolean;
  allow_lan: boolean;
  lan_ip?: string | null;
  ca_installed?: boolean;
  ca_thumbprint?: string;
  ca_fingerprint?: string;
  system_proxy_enabled?: boolean;
  system_proxy_conflict?: string | null;
  startup_enabled?: boolean;
  startup_supported?: boolean;
  is_auditing_cache?: boolean;
  is_slimming_cache?: boolean;
  is_boosting_cache?: boolean;
  cache_dir?: string;
  active_api_count: number;
  active_foreground_assets: number;
  uptime_seconds: number;
  requests: {
    total_apis: number;
    total_assets: number;
    total_hits: number;
    ram_hits: number;
    disk_hits: number;
    cache_misses: number;
    prefetch_requests: number;
    prefetch_reused: number;
    api_retries: number;
  };
  cache: {
    ram_items: number;
    ram_mb: number;
    cache_dir: string;
    is_standard_dir?: boolean;
    standard_cache_dir?: string;
  };
  telemetry?: TelemetrySummary;
  last_error: string;
}


export interface LatencyPercentiles {
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
  avg_ms: number;
  min_ms: number;
  max_ms: number;
  samples: number;
}

export interface LatencyHistogramSnapshot {
  samples: number;
  avg_ms: number;
  max_ms: number;
  est_p50_ms: number;
  est_p95_ms: number;
  est_p99_ms: number;
  buckets: Record<string, number>;
}

export interface DirectPeer {
  host: string;
  ip: string;
  last_seen: string;
}

export interface TelemetryDetail {
  direct_peers?: { game: DirectPeer[]; assets: DirectPeer[] };
  enabled: boolean;
  paths: {
    api: LatencyPercentiles;
    asset_miss_ttfb: LatencyPercentiles;
    ram_hit: LatencyHistogramSnapshot;
    disk_hit: LatencyHistogramSnapshot;
    not_modified_304: LatencyHistogramSnapshot;
  };
  upstream_stages: {
    dns: LatencyPercentiles;
    connect: LatencyPercentiles;
    tls: LatencyPercentiles;
    ttfb: LatencyPercentiles;
  };
  cache_breakdown: {
    ram_boost_hits: number;
    ram_slru_hits: number;
    disk_hits: number;
    not_modified_hits: number;
    cache_misses: number;
    singleflight_shared: number;
    disk_warm_successes: number;
    prefetch_requests: number;
    prefetch_successes: number;
    prefetch_reused: number;
  };
  queues: {
    persist_drops: number;
    prefetch_drops: number;
    discovery_drops: number;
    disk_warm_drops: number;
    log_drops: number;
    prefetch_queue_len: number;
  };
  runtime: {
    goroutines: number;
    heap_alloc_mb: number;
    heap_inuse_mb: number;
    sys_mb: number;
    num_gc: number;
    gc_pause_last_ms: number;
  };
}

export interface TelemetrySummary {
  enabled: boolean;
  total_requests: number;
  reused_connections: number;
  new_connections: number;
  reuse_rate_percent: number;
  retry_count: number;
  percentiles: LatencyPercentiles;
  protocols: Record<string, number>;
  exceptions: Record<string, number>;
}

export interface CacheStats {
  ok: boolean;
  cache_base: string;
  ram_items: number;
  ram_bytes: number;
  ram_mb: number;
  resident_items?: number;
  resident_bytes?: number;
  resident_mb?: number;
  total_ram_bytes?: number;
  total_ram_mb?: number;
  ram_max_mb: number;
  boost_state?: 'disabled' | 'loading' | 'completed' | 'partial' | 'cancelled' | 'memory_guard_stopped';
  system_total_bytes?: number;
  system_avail_bytes?: number;
  system_total_mb?: number;
  system_avail_mb?: number;
  hits_total: number;
  hits_ram: number;
  hits_disk: number;
  misses: number;
  hit_ratio_percent: number;
}

export interface BoostProgress {
  state: 'disabled' | 'loading' | 'completed' | 'partial' | 'cancelled' | 'memory_guard_stopped';
  loaded_files: number;
  total_files: number;
  skipped_files?: number;
  loaded_bytes: number;
  total_bytes: number;
  speed_bytes_sec: number;
  resident_bytes: number;
  pending_bytes: number;
  is_paused_by_fg: boolean;
  done: boolean;
  message?: string;
}

export interface PrefetchStatus {
  ok: boolean;
  enabled: boolean;
  queue_size: number;
  is_yielding: boolean;
  active_api_count: number;
  prefetch_requests: number;
  prefetch_successes: number;
  prefetch_reused: number;
}

export interface LogItem {
  time: string;
  level: string;
  msg: string;
}

export interface UpdateInfo {
  has_update: boolean;
  latest_version: string;
  current_version: string;
  release_title?: string;
  release_notes?: string;
  html_url?: string;
  release_url?: string;
  download_url?: string;
  asset_download_url?: string;
  published_at?: string;
  sha256?: string;
  error?: string;
}

export interface UpdateDownloadStatus {
  ok: boolean;
  active: boolean;
  done: boolean;
  downloaded: number;
  total: number;
  percent: number;
  dest: string;
  version: string;
  sha256: string;
  managed: boolean;
  applying: boolean;
  error: string;
}

export interface ProxyCandidate {
  url: string;
  name: string;
}

export interface UpstreamRuntimeStatus {
  enabled: boolean;
  backup_configured: boolean;
  active: 'primary' | 'backup';
  failure_count: number;
  last_switch_at?: string;
  reason?: string;
  auto_recover: boolean;
  threshold_ms: number;
  consecutive_failures: number;
  cooldown_seconds: number;
}

export interface AndroidComponentItem {
  id: string;
  file_name: string;
  path?: string;
  installed: boolean;
  verified: boolean;
  size: number;
  expected_sha256: string;
  actual_sha256?: string;
  error?: string;
}

export interface AndroidComponentDownloadProgress {
  active: boolean;
  current_file?: string;
  file_index?: number;
  total_files?: number;
  downloaded_bytes?: number;
  total_bytes?: number;
  percent: number;
  speed_bytes_sec?: number;
  stage: string;
  error?: string;
  error_details?: string;
  is_permission_error?: boolean;
  done?: boolean;
}

export interface AndroidEnvStatus {
  ok: boolean;
  ready: boolean;
  full_env_ready?: boolean;
  tools_disk_bytes?: number;
  backup_dir?: string;
  components_installed: boolean;
  components_verified: boolean;
  components_strictly_verified?: boolean;
  can_auto_update_module?: boolean;
  module_outdated?: boolean;
  components_corrupted: boolean;
  components_error?: string;
  tools_dir: string;
  components?: AndroidComponentItem[];
  download?: AndroidComponentDownloadProgress;
  java: {
    found: boolean;
    path: string;
    version: string;
    error: string;
  };
  lspatch: {
    found: boolean;
    path: string;
    version: string;
    sha256: string;
    expected_sha256: string;
    verified: boolean;
    error: string;
  };
  module: {
    found: boolean;
    path: string;
    verified: boolean;
    error: string;
  };
  adb?: {
    found: boolean;
    path: string;
    version: string;
    error: string;
  };
}

export interface AndroidPackageInspection {
  ok: boolean;
  file_path: string;
  base_input_name: string;
  package_name: string;
  version_name: string;
  is_split: boolean;
  total_apks: number;
  is_official_skyleap: boolean;
  is_system_webview?: boolean;
  engine_desc?: string;
  unsupported_reason?: string;
  suggested_clone_package?: string;
  is_already_patched?: boolean;
  patch_type?: string;
  original_version_name?: string;
  error?: string;
}

export interface AndroidPatchResult {
  is_split?: boolean;
  single_apk?: string;
  split_dir?: string;
  apks_archive?: string;
  output_dir?: string;
  total_apks?: number;
  total_bytes?: number;
  package_files?: string[];
  backup_path?: string;
  backup_dir?: string;
  IsSplit?: boolean;
  SingleApk?: string;
  SplitDir?: string;
  ApksArchive?: string;
  OutputDir?: string;
  TotalApks?: number;
  TotalBytes?: number;
  PackageFiles?: string[];
  BackupPath?: string;
  BackupDir?: string;
}

export interface AndroidPatchProgress {
  ok: boolean;
  running: boolean;
  stage: number;
  stage_text: string;
  progress: number;
  logs: string[];
  error: string;
  done: boolean;
  backup_dir?: string;
  result?: AndroidPatchResult | null;
}

export interface AdbDevice {
  serial: string;
  state: string;
  model: string;
  product: string;
}

export interface AdbDevicesResponse {
  ok: boolean;
  adb_found: boolean;
  adb_path?: string;
  devices: AdbDevice[];
  error?: string;
}

export interface AdbProbeAppResponse {
  ok: boolean;
  installed: boolean;
  package_name: string;
  version_name?: string;
  is_split?: boolean;
  total_apks?: number;
  remote_paths?: string[];
  error?: string;
}

export interface AdbInstallResponse {
  ok: boolean;
  message?: string;
  signature_mismatch?: boolean;
  details?: string;
  error?: string;
}

export interface DeviceBrowserItem {
  package_name: string;
  label: string;
  is_installed: boolean;
  is_skyleap: boolean;
  is_system_webview?: boolean;
  engine_desc?: string;
}

export interface AdbListBrowsersResponse {
  ok: boolean;
  browsers: DeviceBrowserItem[];
  error?: string;
}

export type HealthStatusLevel = 'ok' | 'warning' | 'error';

export interface HealthItem {
  name: string;
  status: HealthStatusLevel;
  code: string;
  message: string;
  details?: Record<string, any>;
  repairable: boolean;
  requires_confirmation?: boolean;
  requires_elevation?: boolean;
  action?: string;
}

export interface HealthSummary {
  total_checks: number;
  passed: number;
  warnings: number;
  errors: number;
}

export interface CoreHealthMap {
  core: HealthItem;
  control_plane: HealthItem;
  data_plane: HealthItem;
  pac: HealthItem;
  root_ca: HealthItem;
  cache: HealthItem;
  config: HealthItem;
  lan_firewall: HealthItem;
}

export interface RecentErrorLog {
  time: string;
  level: string;
  msg: string;
}

export interface HealthRuntimeStatus {
  upstream_route: Record<string, any>;
  api_retries: number;
  recent_errors: RecentErrorLog[];
  traffic_metrics: Record<string, any>;
}

export interface HealthResponse {
  status: HealthStatusLevel;
  timestamp: string;
  summary: HealthSummary;
  core_health: CoreHealthMap;
  runtime_status: HealthRuntimeStatus;
}

export interface RepairStepResult {
  code: string;
  action: string;
  success: boolean;
  skipped?: boolean;
  status?: 'fixed' | 'failed' | 'skipped';
  message: string;
  error?: string;
}

export interface RepairResponse {
  success: boolean;
  message: string;
  results: RepairStepResult[];
  health: HealthResponse;
}

export interface CategoryStat {
  category: 'versioned' | 'battle_cjs' | 'story' | 'core_ui' | 'event_gacha' | 'audio' | 'other' | string;
  label: string;
  description: string;
  selectable: boolean;
  asset_files: number;
  asset_bytes: number;
  metadata_files: number;
  metadata_bytes: number;
  estimated_delete_bytes: number;
  percentage: number;
}

export interface NamespaceStat {
  namespace: string;
  asset_files: number;
  asset_bytes: number;
  metadata_files: number;
  metadata_bytes: number;
  estimated_delete_bytes: number;
  categories?: Record<string, CategoryStat>;
}

export interface VersionDirStat {
  version: string;
  version_num: number;
  relative_dir: string;
  asset_files: number;
  asset_bytes: number;
  metadata_files: number;
  metadata_bytes: number;
  estimated_delete_bytes: number;
}

export interface VersionGroupStat {
  namespace: string;
  resource_prefix: string;
  group_key: string;
  total_dirs: number;
  asset_files: number;
  asset_bytes: number;
  metadata_files: number;
  metadata_bytes: number;
  estimated_delete_bytes: number;
  versions: VersionDirStat[];
}

export interface VersionGroupRetentionPreview {
  namespace: string;
  resource_prefix: string;
  group_key: string;
  total_dirs: number;
  kept_versions: string[];
  prune_versions: string[];
  prune_dirs: number;
  prune_asset_files: number;
  prune_asset_bytes: number;
  prune_metadata_files: number;
  prune_metadata_bytes: number;
  estimated_delete_bytes: number;
}

export interface VersionRetentionPreview {
  keep: number;
  total_groups: number;
  total_version_dirs: number;
  prune_dirs: number;
  prune_asset_files: number;
  prune_asset_bytes: number;
  prune_metadata_files: number;
  prune_metadata_bytes: number;
  estimated_delete_bytes: number;
  groups: VersionGroupRetentionPreview[];
}

export interface BreakdownSnapshot {
  snapshot_id: string;
  generation: number;
  cache_base: string;
  status: 'running' | 'completed' | 'cancelled' | 'failed' | string;
  valid: boolean;
  stale: boolean;
  stale_reason?: string;
  started_at_ms: number;
  completed_at_ms: number;
  duration_ms: number;
  asset_files: number;
  asset_bytes: number;
  metadata_files: number;
  metadata_bytes: number;
  orphan_metadata_files: number;
  orphan_metadata_bytes: number;
  excluded_files: number;
  excluded_bytes: number;
  skipped_count: number;
  read_errors: number;
  categories: CategoryStat[];
  namespaces: NamespaceStat[];
  version_groups: VersionGroupStat[];
  retention_previews?: Record<string, VersionRetentionPreview>;
  error?: string;
}

export interface ScanProgress {
  snapshot_id: string;
  phase: string;
  scanned_files: number;
  scanned_bytes: number;
  skipped_count: number;
  read_errors: number;
  done: boolean;
  status: string;
  message?: string;
}

export interface BreakdownResponse {
  ok: boolean;
  cache_base: string;
  has_snapshot: boolean;
  snapshot: BreakdownSnapshot | null;
  is_scanning: boolean;
  scan_progress: ScanProgress;
  active_scan?: ScanProgress | null;
  active_task_id?: string;
  active_task_type?: string;
}

export interface DeleteFailure {
  ns: string;
  key: string;
  reason: string;
}

export interface DeleteResult {
  task_type: string;
  snapshot_id?: string;
  candidate_files: number;
  deleted_asset_files: number;
  deleted_asset_bytes: number;
  deleted_meta_files: number;
  deleted_meta_bytes: number;
  deleted_files: number;
  freed_bytes: number;
  freed_mb: number;
  deleted_dirs: number;
  remaining_dirs: number;
  already_missing_count: number;
  skipped_changed_count: number;
  failed_count: number;
  failures?: DeleteFailure[];
  cancelled: boolean;
  done: boolean;
  status: string;
  message?: string;
}

export interface CleanupProgress {
  task_type: string;
  snapshot_id?: string;
  processed_files: number;
  total_files: number;
  deleted_asset_files: number;
  deleted_asset_bytes: number;
  deleted_meta_files: number;
  deleted_meta_bytes: number;
  deleted_files: number;
  freed_bytes: number;
  already_missing_count: number;
  skipped_changed_count: number;
  failed_count: number;
  cancelled: boolean;
  done: boolean;
}


