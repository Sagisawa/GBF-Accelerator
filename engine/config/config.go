package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const AppVersion = "2.7.0"

type Config struct {
	ListenHost                          string  `json:"listen_host"`
	ListenPort                          int     `json:"listen_port"`
	ControlPort                         int     `json:"control_port"`
	AllowLAN                            bool    `json:"allow_lan"`
	UpstreamProxy                       string  `json:"upstream_proxy"`
	AssetUpstreamProxy                  string  `json:"asset_upstream_proxy"`
	BackupUpstreamProxy                 string  `json:"backup_upstream_proxy"`
	EnableUpstreamFailover              bool    `json:"enable_upstream_failover"`
	UpstreamFailoverThresholdMS         int     `json:"upstream_failover_threshold_ms"`
	UpstreamFailoverConsecutiveFailures int     `json:"upstream_failover_consecutive_failures"`
	UpstreamFailoverCooldownSeconds     int     `json:"upstream_failover_cooldown_seconds"`
	UpstreamFailoverAutoRecover         bool    `json:"upstream_failover_auto_recover"`
	UpstreamFailoverNotification        bool    `json:"upstream_failover_notification"`
	DirectMode                          bool    `json:"direct_mode"`
	DirectDNSServer                     string  `json:"direct_dns_server"`
	DirectDNSIPv4Only                   bool    `json:"direct_dns_ipv4_only"`
	CacheDir                            string  `json:"cache_dir"`
	CleanZombies                        bool    `json:"clean_zombies"`
	AutoSystemProxy                     bool    `json:"auto_system_proxy"`
	EnableRAMCache                      bool    `json:"enable_ram_cache"`
	RAMCacheMaxMB                       int     `json:"ram_cache_max_mb"`
	EnableBrowserCache                  bool    `json:"enable_browser_cache"`
	EnableAutoRepair                    bool    `json:"enable_auto_repair"`
	EnablePrefetch                      bool    `json:"enable_prefetch"`
	EnableRAMWarmup                     bool    `json:"enable_ram_warmup"`
	RAMWarmupMaxItems                   int     `json:"ram_warmup_max_items"`
	VerifyUpstreamTLS                   bool    `json:"verify_upstream_tls"`
	ShimakazeMode                       bool    `json:"shimakaze_mode"`
	AutoStart                           bool    `json:"auto_start"`
	AutoCheckUpdate                     bool    `json:"auto_check_update"`
	APIMaxConnections                   int     `json:"api_max_connections"`
	APIMaxKeepalive                     int     `json:"api_max_keepalive"`
	APIKeepaliveExpiry                  float64 `json:"api_keepalive_expiry"`
	AssetMaxConnections                 int     `json:"asset_max_connections"`
	AssetMaxKeepalive                   int     `json:"asset_max_keepalive"`
	AssetKeepaliveExpiry                float64 `json:"asset_keepalive_expiry"`
	EnableAPITelemetry                  bool    `json:"enable_api_telemetry"`
	Language                            string  `json:"language"`
	Theme                               string  `json:"theme"`
	WindowWidth                         int     `json:"window_width"`
	WindowHeight                        int     `json:"window_height"`
	WindowMaximized                     bool    `json:"window_maximized"`
}

type Manager struct {
	commitMu sync.Mutex
	mu       sync.RWMutex
	cfg      Config
	snapshot atomic.Pointer[Config]
	path     string
	onSave   []func(*Config)
}

func DefaultConfig() Config {
	return Config{
		ListenHost:                          "127.0.0.1",
		ListenPort:                          8124,
		ControlPort:                         8125,
		AllowLAN:                            false,
		UpstreamProxy:                       "auto",
		AssetUpstreamProxy:                  "",
		BackupUpstreamProxy:                 "",
		EnableUpstreamFailover:              false,
		UpstreamFailoverThresholdMS:         2000,
		UpstreamFailoverConsecutiveFailures: 3,
		UpstreamFailoverCooldownSeconds:     60,
		UpstreamFailoverAutoRecover:         true,
		UpstreamFailoverNotification:        true,
		DirectMode:                          false,
		CacheDir:                            filepath.Join("cache", "gbf", "https"),
		CleanZombies:                        true,
		AutoSystemProxy:                     false,
		EnableRAMCache:                      true,
		RAMCacheMaxMB:                       256,
		EnableBrowserCache:                  true,
		EnableAutoRepair:                    true,
		EnablePrefetch:                      true,
		EnableRAMWarmup:                     false,
		RAMWarmupMaxItems:                   1500,
		VerifyUpstreamTLS:                   true,
		ShimakazeMode:                       false,
		AutoStart:                           false,
		AutoCheckUpdate:                     true,
		APIMaxConnections:                   16,
		APIMaxKeepalive:                     6,
		APIKeepaliveExpiry:                  45.0,
		AssetMaxConnections:                 32,
		AssetMaxKeepalive:                   16,
		AssetKeepaliveExpiry:                60.0,
		EnableAPITelemetry:                  true,
		Language:                            "zh",
		Theme:                               "light",
		WindowWidth:                         880,
		WindowHeight:                        640,
		WindowMaximized:                     false,
	}
}

func NewManager(cfgPath string) *Manager {
	m := &Manager{
		cfg:  DefaultConfig(),
		path: cfgPath,
	}
	if cfgPath != "" {
		_ = m.Load(cfgPath)
	}
	m.publishSnapshot()
	return m
}

func (m *Manager) publishSnapshot() {
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	m.snapshot.Store(&cfg)
}

func normalizeRAMCacheMaxMB(v int) int {
	const minMB = 16
	const maxMB = 65536
	if v < minMB {
		return minMB
	}
	if v > maxMB {
		return maxMB
	}
	return v
}

func normalizeAssetMaxConnections(v int) int {
	const maxConnections = 32
	if v <= 0 {
		return DefaultConfig().AssetMaxConnections
	}
	if v > maxConnections {
		return maxConnections
	}
	return v
}

func normalizeAssetMaxKeepalive(v int) int {
	const maxKeepalive = 16
	if v < 0 {
		return 0
	}
	if v > maxKeepalive {
		return maxKeepalive
	}
	return v
}

func normalizeUpstreamFailoverThresholdMS(v int) int {
	const maxMS = 60000
	if v < 0 {
		return 0
	}
	if v > maxMS {
		return maxMS
	}
	return v
}

func normalizeUpstreamFailoverConsecutiveFailures(v int) int {
	if v < 1 {
		return 3
	}
	if v > 10 {
		return 10
	}
	return v
}

func normalizeUpstreamFailoverCooldownSeconds(v int) int {
	if v < 1 {
		return 60
	}
	if v > 3600 {
		return 3600
	}
	return v
}

func NormalizeLanguage(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "en":
		return "en"
	case "ja":
		return "ja"
	default:
		return "zh"
	}
}

func NormalizeTheme(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "dark":
		return "dark"
	default:
		return "light"
	}
}

func (m *Manager) Load(cfgPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path = cfgPath

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}

	var loaded Config
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(data, &present); err != nil {
		return err
	}

	// Merge into defaults; only overwrite fields whose keys are actually present.
	// This preserves defaults for older or hand-edited partial configuration files.
	if loaded.ListenHost != "" {
		m.cfg.ListenHost = loaded.ListenHost
	}
	if loaded.ListenPort > 0 {
		m.cfg.ListenPort = loaded.ListenPort
	}
	if loaded.ControlPort > 0 {
		m.cfg.ControlPort = loaded.ControlPort
	}
	if _, ok := present["allow_lan"]; ok {
		m.cfg.AllowLAN = loaded.AllowLAN
	}
	if _, ok := present["upstream_proxy"]; ok {
		m.cfg.UpstreamProxy = loaded.UpstreamProxy
	}
	if _, ok := present["asset_upstream_proxy"]; ok {
		m.cfg.AssetUpstreamProxy = strings.TrimSpace(loaded.AssetUpstreamProxy)
	}
	if _, ok := present["backup_upstream_proxy"]; ok {
		m.cfg.BackupUpstreamProxy = strings.TrimSpace(loaded.BackupUpstreamProxy)
	}
	if _, ok := present["enable_upstream_failover"]; ok {
		m.cfg.EnableUpstreamFailover = loaded.EnableUpstreamFailover
	}
	if _, ok := present["upstream_failover_threshold_ms"]; ok {
		m.cfg.UpstreamFailoverThresholdMS = normalizeUpstreamFailoverThresholdMS(loaded.UpstreamFailoverThresholdMS)
	}
	if _, ok := present["upstream_failover_consecutive_failures"]; ok {
		m.cfg.UpstreamFailoverConsecutiveFailures = normalizeUpstreamFailoverConsecutiveFailures(loaded.UpstreamFailoverConsecutiveFailures)
	}
	if _, ok := present["upstream_failover_cooldown_seconds"]; ok {
		m.cfg.UpstreamFailoverCooldownSeconds = normalizeUpstreamFailoverCooldownSeconds(loaded.UpstreamFailoverCooldownSeconds)
	}
	if _, ok := present["upstream_failover_auto_recover"]; ok {
		m.cfg.UpstreamFailoverAutoRecover = loaded.UpstreamFailoverAutoRecover
	}
	if _, ok := present["upstream_failover_notification"]; ok {
		m.cfg.UpstreamFailoverNotification = loaded.UpstreamFailoverNotification
	}
	if _, ok := present["direct_mode"]; ok {
		m.cfg.DirectMode = loaded.DirectMode
	}
	if _, ok := present["direct_dns_server"]; ok {
		m.cfg.DirectDNSServer, m.cfg.DirectDNSIPv4Only = "", false
		if server, valid := ParseDNSServer(loaded.DirectDNSServer); valid {
			m.cfg.DirectDNSServer = server
			m.cfg.DirectDNSIPv4Only = server != "" && loaded.DirectDNSIPv4Only
		}
	}
	if loaded.CacheDir != "" {
		m.cfg.CacheDir = NormalizeCacheDir(loaded.CacheDir)
	}
	if _, ok := present["clean_zombies"]; ok {
		m.cfg.CleanZombies = loaded.CleanZombies
	}
	if _, ok := present["auto_system_proxy"]; ok {
		m.cfg.AutoSystemProxy = loaded.AutoSystemProxy
	}
	if _, ok := present["enable_ram_cache"]; ok {
		m.cfg.EnableRAMCache = loaded.EnableRAMCache
	}
	if _, ok := present["ram_cache_max_mb"]; ok {
		m.cfg.RAMCacheMaxMB = normalizeRAMCacheMaxMB(loaded.RAMCacheMaxMB)
	}
	if _, ok := present["enable_browser_cache"]; ok {
		m.cfg.EnableBrowserCache = loaded.EnableBrowserCache
	}
	if _, ok := present["enable_auto_repair"]; ok {
		m.cfg.EnableAutoRepair = loaded.EnableAutoRepair
	}
	if _, ok := present["enable_prefetch"]; ok {
		m.cfg.EnablePrefetch = loaded.EnablePrefetch
	}
	if _, ok := present["enable_ram_warmup"]; ok {
		m.cfg.EnableRAMWarmup = loaded.EnableRAMWarmup
	}
	if loaded.RAMWarmupMaxItems > 0 {
		m.cfg.RAMWarmupMaxItems = loaded.RAMWarmupMaxItems
	}
	if _, ok := present["verify_upstream_tls"]; ok {
		m.cfg.VerifyUpstreamTLS = loaded.VerifyUpstreamTLS
	}
	if loaded.APIMaxConnections > 0 {
		m.cfg.APIMaxConnections = loaded.APIMaxConnections
	}
	if loaded.APIMaxKeepalive > 0 {
		m.cfg.APIMaxKeepalive = loaded.APIMaxKeepalive
	}
	if loaded.AssetMaxConnections > 0 {
		m.cfg.AssetMaxConnections = normalizeAssetMaxConnections(loaded.AssetMaxConnections)
	}
	if loaded.AssetMaxKeepalive > 0 {
		m.cfg.AssetMaxKeepalive = normalizeAssetMaxKeepalive(loaded.AssetMaxKeepalive)
	}
	if _, ok := present["shimakaze_mode"]; ok {
		m.cfg.ShimakazeMode = loaded.ShimakazeMode
	}
	if _, ok := present["auto_start"]; ok {
		m.cfg.AutoStart = loaded.AutoStart
	}
	if _, ok := present["auto_check_update"]; ok {
		m.cfg.AutoCheckUpdate = loaded.AutoCheckUpdate
	}
	if _, ok := present["enable_api_telemetry"]; ok {
		m.cfg.EnableAPITelemetry = loaded.EnableAPITelemetry
	}
	if _, ok := present["language"]; ok {
		m.cfg.Language = NormalizeLanguage(loaded.Language)
	}
	if _, ok := present["theme"]; ok {
		m.cfg.Theme = NormalizeTheme(loaded.Theme)
	}
	if _, ok := present["window_width"]; ok && loaded.WindowWidth >= 400 {
		m.cfg.WindowWidth = loaded.WindowWidth
	}
	if _, ok := present["window_height"]; ok && loaded.WindowHeight >= 400 {
		m.cfg.WindowHeight = loaded.WindowHeight
	}
	if _, ok := present["window_maximized"]; ok {
		m.cfg.WindowMaximized = loaded.WindowMaximized
	}
	if loaded.APIKeepaliveExpiry > 0 {
		m.cfg.APIKeepaliveExpiry = loaded.APIKeepaliveExpiry
	}
	if loaded.AssetKeepaliveExpiry > 0 {
		m.cfg.AssetKeepaliveExpiry = loaded.AssetKeepaliveExpiry
	}
	cfg := m.cfg
	m.snapshot.Store(&cfg)
	return nil
}

func (m *Manager) Get() Config {
	if cfg := m.snapshot.Load(); cfg != nil {
		return *cfg
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

func (m *Manager) Candidate() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

func (m *Manager) Commit(candidate Config) error {
	candidate.RAMCacheMaxMB = normalizeRAMCacheMaxMB(candidate.RAMCacheMaxMB)
	candidate.AssetMaxConnections = normalizeAssetMaxConnections(candidate.AssetMaxConnections)
	candidate.AssetMaxKeepalive = normalizeAssetMaxKeepalive(candidate.AssetMaxKeepalive)
	candidate.UpstreamFailoverThresholdMS = normalizeUpstreamFailoverThresholdMS(candidate.UpstreamFailoverThresholdMS)
	candidate.UpstreamFailoverConsecutiveFailures = normalizeUpstreamFailoverConsecutiveFailures(candidate.UpstreamFailoverConsecutiveFailures)
	candidate.UpstreamFailoverCooldownSeconds = normalizeUpstreamFailoverCooldownSeconds(candidate.UpstreamFailoverCooldownSeconds)
	candidate.Language = NormalizeLanguage(candidate.Language)
	candidate.Theme = NormalizeTheme(candidate.Theme)
	m.commitMu.Lock()

	m.mu.Lock()
	oldCfg := m.cfg
	m.cfg = candidate
	snapshot := m.cfg
	m.snapshot.Store(&snapshot)
	m.mu.Unlock()

	if err := m.Save(); err != nil {
		m.mu.Lock()
		m.cfg = oldCfg
		rollbackSnapshot := m.cfg
		m.snapshot.Store(&rollbackSnapshot)
		m.mu.Unlock()
		m.commitMu.Unlock()
		return fmt.Errorf("failed to save config: %w", err)
	}

	m.mu.RLock()
	updated := m.cfg
	callbacks := make([]func(*Config), len(m.onSave))
	copy(callbacks, m.onSave)
	m.mu.RUnlock()

	// Release commitMu before invoking callbacks to avoid re-entrant deadlock
	// if a callback initiates a nested config commit or query.
	m.commitMu.Unlock()

	for _, cb := range callbacks {
		cb(&updated)
	}
	return nil
}

func (m *Manager) Update(fn func(c *Config)) Config {
	updated, _ := m.UpdateWithError(fn)
	return updated
}

func (m *Manager) UpdateWithError(fn func(c *Config)) (Config, error) {
	m.commitMu.Lock()

	m.mu.Lock()
	oldCfg := m.cfg
	fn(&m.cfg)
	m.cfg.RAMCacheMaxMB = normalizeRAMCacheMaxMB(m.cfg.RAMCacheMaxMB)
	m.cfg.AssetMaxConnections = normalizeAssetMaxConnections(m.cfg.AssetMaxConnections)
	m.cfg.AssetMaxKeepalive = normalizeAssetMaxKeepalive(m.cfg.AssetMaxKeepalive)
	m.cfg.UpstreamFailoverThresholdMS = normalizeUpstreamFailoverThresholdMS(m.cfg.UpstreamFailoverThresholdMS)
	m.cfg.UpstreamFailoverConsecutiveFailures = normalizeUpstreamFailoverConsecutiveFailures(m.cfg.UpstreamFailoverConsecutiveFailures)
	m.cfg.UpstreamFailoverCooldownSeconds = normalizeUpstreamFailoverCooldownSeconds(m.cfg.UpstreamFailoverCooldownSeconds)
	m.cfg.Language = NormalizeLanguage(m.cfg.Language)
	updated := m.cfg
	m.snapshot.Store(&updated)
	callbacks := make([]func(*Config), len(m.onSave))
	copy(callbacks, m.onSave)
	m.mu.Unlock()

	if err := m.Save(); err != nil {
		m.mu.Lock()
		m.cfg = oldCfg
		rollbackSnapshot := m.cfg
		m.snapshot.Store(&rollbackSnapshot)
		m.mu.Unlock()
		m.commitMu.Unlock()
		return oldCfg, fmt.Errorf("failed to save config: %w", err)
	}
	m.commitMu.Unlock()

	for _, cb := range callbacks {
		cb(&updated)
	}
	return updated, nil
}

func (m *Manager) OnUpdate(cb func(*Config)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onSave = append(m.onSave, cb)
}

func (m *Manager) Save() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", m.path, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	var renameErr error
	for i := 0; i < 3; i++ {
		renameErr = os.Rename(tmpPath, m.path)
		if renameErr == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = os.Remove(tmpPath)
	return renameErr
}

func (c Config) GetEffectiveListenHost() string {
	if c.AllowLAN {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

func (c Config) GetEffectiveUpstreamProxy() string {
	if c.DirectMode {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(c.UpstreamProxy), "auto") {
		return AutoDetectUpstreamProxy()
	}
	return c.UpstreamProxy
}

func (c Config) GetEffectiveAssetUpstreamProxy() string {
	if c.DirectMode {
		return ""
	}
	asset := strings.TrimSpace(c.AssetUpstreamProxy)
	if asset == "" {
		return c.GetEffectiveUpstreamProxy()
	}
	if strings.EqualFold(asset, "direct") {
		return ""
	}
	return asset
}

func (m *Manager) GetEffectiveListenHost() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.GetEffectiveListenHost()
}

func (m *Manager) GetEffectiveUpstreamProxy() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.GetEffectiveUpstreamProxy()
}

func isPrivateRFC1918(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip4[0] == 10 {
		return true
	}
	if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
		return true
	}
	if ip4[0] == 192 && ip4[1] == 168 {
		return true
	}
	return false
}

const lanIPCacheTTL = 10 * time.Second

type cachedNetworkAddrs struct {
	lanIP     string
	localIPs  []net.IP
	expiresAt time.Time
}

var (
	netAddrCache   atomic.Pointer[cachedNetworkAddrs]
	netAddrCacheMu sync.Mutex
)

// ResetLANIPCache clears the cached LAN and local interface IP snapshot so the
// next lookup re-enumerates OS network interfaces immediately.
func ResetLANIPCache() {
	netAddrCache.Store(nil)
}

func loadNetworkAddrs() *cachedNetworkAddrs {
	now := time.Now()
	if cur := netAddrCache.Load(); cur != nil && now.Before(cur.expiresAt) {
		return cur
	}

	netAddrCacheMu.Lock()
	defer netAddrCacheMu.Unlock()

	now = time.Now()
	if cur := netAddrCache.Load(); cur != nil && now.Before(cur.expiresAt) {
		return cur
	}

	lanIP, localIPs := detectNetworkAddrs()
	next := &cachedNetworkAddrs{
		lanIP:     lanIP,
		localIPs:  localIPs,
		expiresAt: time.Now().Add(lanIPCacheTTL),
	}
	netAddrCache.Store(next)
	return next
}

func detectNetworkAddrs() (string, []net.IP) {
	var lanIP string
	var fallbackIP string
	var localIPs []net.IP

	// 1. Prefer enumerating active, non-virtual physical interfaces
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}

			eligibleForLAN := iface.Flags&net.FlagUp != 0 && iface.Flags&net.FlagLoopback == 0
			if eligibleForLAN {
				nameLower := strings.ToLower(iface.Name)
				// Skip known TUN/TAP/virtual interfaces (e.g. Clash, Mihomo, WinTun, Tailscale, ZeroTier, Docker)
				if strings.Contains(nameLower, "tun") || strings.Contains(nameLower, "tap") ||
					strings.Contains(nameLower, "wintun") || strings.Contains(nameLower, "mihomo") ||
					strings.Contains(nameLower, "clash") || strings.Contains(nameLower, "tailscale") ||
					strings.Contains(nameLower, "zerotier") || strings.Contains(nameLower, "docker") ||
					strings.Contains(nameLower, "vethernet") {
					eligibleForLAN = false
				}
			}

			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip == nil {
					continue
				}
				localIPs = append(localIPs, ip)

				if !eligibleForLAN || lanIP != "" || ip.IsLoopback() || ip.To4() == nil {
					continue
				}
				ip4 := ip.To4()
				if isPrivateRFC1918(ip4) {
					lanIP = ip4.String()
					continue
				}
				if fallbackIP == "" && !ip4.IsLinkLocalUnicast() && !strings.HasPrefix(ip4.String(), "198.18.") && !strings.HasPrefix(ip4.String(), "198.19.") {
					fallbackIP = ip4.String()
				}
			}
		}
		if lanIP == "" && fallbackIP != "" {
			lanIP = fallbackIP
		}
	}

	if lanIP != "" {
		return lanIP, localIPs
	}

	// 2. Fallback to UDP routing socket
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "", localIPs
	}
	defer conn.Close()
	localAddr := conn.LocalAddr().(*net.UDPAddr)
	ipStr := localAddr.IP.String()
	// Disallow virtual benchmark / fake-IP subnet (RFC 2544, 198.18.0.0/15)
	if strings.HasPrefix(ipStr, "198.18.") || strings.HasPrefix(ipStr, "198.19.") {
		return "", localIPs
	}
	return ipStr, localIPs
}

func GetLANIP() string {
	return loadNetworkAddrs().lanIP
}

// IsLocalInterfaceIP reports whether ip matches any cached local OS interface address.
func IsLocalInterfaceIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, ifIP := range loadNetworkAddrs().localIPs {
		if ifIP != nil && ifIP.Equal(ip) {
			return true
		}
	}
	return false
}

var (
	baseDirOverrideMu sync.RWMutex
	baseDirOverride   string
)

// SetBaseDir configures an explicit base directory override (e.g. from -base-dir)
// so all writable user data paths (config, certs, Android patcher tools, JRE,
// backups, patch outputs, and helper files) resolve consistently instead of next
// to the executable. Passing an empty string clears the override.
func SetBaseDir(dir string) {
	trimmed := strings.TrimSpace(dir)
	if trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			trimmed = abs
		} else {
			trimmed = filepath.Clean(trimmed)
		}
	}
	baseDirOverrideMu.Lock()
	baseDirOverride = trimmed
	baseDirOverrideMu.Unlock()
}

// GetBaseDir returns the base directory for writable user data (config.json, certs, cache).
// On macOS, if the executable is inside a .app bundle (e.g. .../GBF_Accelerator.app/Contents/MacOS/...),
// writable user data must live in ~/Library/Application Support/GBF-Accelerator to satisfy Gatekeeper.
func GetBaseDir() string {
	baseDirOverrideMu.RLock()
	override := baseDirOverride
	baseDirOverrideMu.RUnlock()
	if override != "" {
		return override
	}
	// Released portable builds keep writable data beside the executable.
	// macOS .app bundles are the exception: bundle contents may be read-only,
	// so writable data is stored in the user's Application Support directory.
	// Android is also an exception: the executable lives in read-only nativeLibraryDir (/data/app/.../lib/arm64),
	// so writable data must live in the app data directory ($HOME or $GBF_DATA_DIR).
	if runtime.GOOS == "android" {
		if dataDir := os.Getenv("GBF_DATA_DIR"); dataDir != "" {
			_ = os.MkdirAll(dataDir, 0755)
			return dataDir
		}
		if home := os.Getenv("HOME"); home != "" {
			_ = os.MkdirAll(home, 0755)
			return home
		}
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if runtime.GOOS == "darwin" {
			exeLower := strings.ToLower(filepath.ToSlash(exe))
			if strings.Contains(exeLower, ".app/contents/macos") {
				if home, err := os.UserHomeDir(); err == nil {
					appSupport := filepath.Join(home, "Library", "Application Support", "GBF-Accelerator")
					_ = os.MkdirAll(appSupport, 0755)
					return appSupport
				}
			}
		}
		if abs, err := filepath.Abs(exeDir); err == nil {
			return abs
		}
		return exeDir
	}
	return "."
}

func isDirPath(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func isRegularFilePath(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func isActiveCacheRoot(dir string) bool {
	for _, sub := range []string{"assets", "assets_en", "assets_jp", "hosts"} {
		if isDirPath(filepath.Join(dir, sub)) {
			return true
		}
	}
	return isRegularFilePath(filepath.Join(dir, ".gbf_cache"))
}

func isACGPowerDirName(name string) bool {
	return strings.Contains(strings.ToLower(name), "acgpower")
}

func hasACGPowerExecutable(dir string) bool {
	for _, exeName := range []string{"acgpower.exe", "ACGPower.exe"} {
		if isRegularFilePath(filepath.Join(dir, exeName)) {
			return true
		}
	}
	return isDirPath(filepath.Join(dir, "ACGPower.app"))
}

func NormalizeCacheDir(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return filepath.Join("cache", "gbf", "https")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}
	base := filepath.Base(abs)
	parent := filepath.Dir(abs)
	parentBase := filepath.Base(parent)

	// 0. If user selected 'assets' folder directly, its parent is the actual cache root
	if strings.EqualFold(base, "assets") && isDirPath(abs) {
		return parent
	}

	// 1. If directory already looks like an initialized cache root, return it as-is
	if isActiveCacheRoot(abs) {
		return abs
	}

	// 2. Check .../https/assets or .../cache/gbf
	if isDirPath(filepath.Join(abs, "https", "assets")) {
		return filepath.Join(abs, "https")
	}
	if strings.EqualFold(base, "gbf") {
		if isDirPath(filepath.Join(abs, "https")) || strings.EqualFold(parentBase, "cache") {
			return filepath.Join(abs, "https")
		}
	}

	// 3. Check .../gbf/https/assets, .../gbf/https, Mac .../gbf/assets, or ACGPower .../cache
	if isDirPath(filepath.Join(abs, "gbf", "https", "assets")) {
		return filepath.Join(abs, "gbf", "https")
	}
	if strings.EqualFold(base, "cache") {
		if isDirPath(filepath.Join(abs, "gbf", "https")) {
			return filepath.Join(abs, "gbf", "https")
		}
		if isDirPath(filepath.Join(abs, "gbf", "assets")) {
			return filepath.Join(abs, "gbf")
		}
		if isDirPath(filepath.Join(abs, "gbf")) || isACGPowerDirName(parentBase) || hasACGPowerExecutable(parent) {
			return filepath.Join(abs, "gbf", "https")
		}
	}

	// 4. Check ACGPower root: .../cache/gbf/https/assets (or .../cache/gbf/https)
	if isDirPath(filepath.Join(abs, "cache", "gbf", "https", "assets")) || isDirPath(filepath.Join(abs, "cache", "gbf", "https")) {
		return filepath.Join(abs, "cache", "gbf", "https")
	}

	// 5. Check Mac ACGPower: .../cache/gbf/assets
	if isDirPath(filepath.Join(abs, "cache", "gbf", "assets")) {
		return filepath.Join(abs, "cache", "gbf")
	}

	// 6. Foolproof ACGPower root fallback (even before cache/gbf/https has been created)
	if isDirPath(filepath.Join(abs, "cache", "gbf")) || isACGPowerDirName(base) || hasACGPowerExecutable(abs) {
		return filepath.Join(abs, "cache", "gbf", "https")
	}

	return abs
}
