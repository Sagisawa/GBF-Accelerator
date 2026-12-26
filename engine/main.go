package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"gbf-proxy/cache"
	"gbf-proxy/cert"
	"gbf-proxy/config"
	"gbf-proxy/control"
	"gbf-proxy/desktop"
	"gbf-proxy/process"
	"gbf-proxy/proxy"
	"gbf-proxy/res"
	"gbf-proxy/startup"
	"gbf-proxy/sysproxy"
	"gbf-proxy/telemetry"
	"gbf-proxy/ui"
	"gbf-proxy/updater"
)

type appController struct {
	cfgMgr   *config.Manager
	proxySrv *proxy.ProxyServer
	quitChan chan struct{}
	quitOnce sync.Once
}

func (a *appController) IsRunning() bool {
	return a.proxySrv.IsRunning()
}

func (a *appController) StartProxy() error {
	return a.proxySrv.Start()
}

func (a *appController) StopProxy() {
	a.proxySrv.Stop()
}

func (a *appController) GetListenPort() int {
	return a.cfgMgr.Get().ListenPort
}

func (a *appController) GetControlPort() int {
	return a.cfgMgr.Get().ControlPort
}

func (a *appController) GetCacheDir() string {
	return a.cfgMgr.Get().CacheDir
}

func (a *appController) GetLanguage() string {
	return a.cfgMgr.Get().Language
}

func (a *appController) OpenBrowser(url string) error {
	return desktop.OpenBrowser(url)
}

func (a *appController) OpenAppWindow(url string) error {
	cfg := a.cfgMgr.Get()
	return desktop.OpenAppWindowWithGeometry(url, cfg.WindowWidth, cfg.WindowHeight, cfg.WindowMaximized)
}

func (a *appController) OpenFolder(path string) error {
	return desktop.OpenFolder(path)
}

func (a *appController) Quit() {
	a.quitOnce.Do(func() {
		close(a.quitChan)
	})
}

type failoverNotifier struct {
	mu             sync.Mutex
	tray           desktop.Tray
	pendingTitle   string
	pendingMessage string
}

func (n *failoverNotifier) SetTray(tray desktop.Tray) {
	n.mu.Lock()
	n.tray = tray
	title := n.pendingTitle
	msg := n.pendingMessage
	n.pendingTitle = ""
	n.pendingMessage = ""
	n.mu.Unlock()

	if tray != nil && title != "" {
		tray.ShowNotification(title, msg)
	}
}

func (n *failoverNotifier) Notify(title, message string) {
	n.mu.Lock()
	tray := n.tray
	if tray == nil {
		n.pendingTitle = title
		n.pendingMessage = message
		n.mu.Unlock()
		return
	}
	n.mu.Unlock()

	tray.ShowNotification(title, message)
}

func main() {
	runtime.LockOSThread()
	if handled, err := updater.HandleApplyArgs(os.Args); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "[UPDATE] %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	updater.CleanupStaleHelpers()

	desktop.AttachConsole()

	showVersion := flag.Bool("v", false, "Print application version and exit")
	showVersionLong := flag.Bool("version", false, "Print application version and exit")
	proxyPort := flag.Int("proxy-port", 8124, "Target proxy listen port")
	controlPort := flag.Int("control-port", 8125, "Target control plane port")
	upstreamProxy := flag.String("upstream-proxy", "", "Upstream proxy URL (e.g. http://127.0.0.1:8080)")
	configPath := flag.String("config", "config.json", "Path to config.json")
	cacheDir := flag.String("cache-dir", "", "Path to ACGPower cache root directory")
	baseDirFlag := flag.String("base-dir", "", "Base directory for writable data (config, certs, logs)")
	allowLAN := flag.Bool("allow-lan", false, "Allow connections from LAN devices")
	directMode := flag.Bool("direct-mode", false, "Force direct connection mode")
	verifyUpstreamTLS := flag.Bool("verify-upstream-tls", false, "Verify upstream TLS certificates")
	noGUI := flag.Bool("nogui", false, "Run in headless CLI mode without system tray")
	headless := flag.Bool("headless", false, "Alias for -nogui")
	managed := flag.Bool("managed", false, "Run as a managed sidecar hosted by an embedding browser")
	watchStdin := flag.Bool("watch-stdin", false, "Exit gracefully when stdin pipe is closed by parent process")
	openBrowser := flag.Bool("open-browser", false, "Automatically open Web console in browser on startup")
	minimized := flag.Bool("minimized", false, "Start minimized in system tray without opening window")
	enableRAMCache := flag.Bool("enable-ram-cache", false, "Enable in-memory RAM LRU cache")
	enablePrefetch := flag.Bool("enable-prefetch", false, "Enable background static asset prefetching")
	shimakazeMode := flag.Bool("shimakaze-mode", false, "Enable compatibility mode for ShimakazeGo / ACGPower self-signed certificates")

	flag.Parse()

	flagWasSet := func(name string) bool {
		set := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == name {
				set = true
			}
		})
		return set
	}

	if *showVersion || *showVersionLong {
		fmt.Printf("GBF-Accelerator v%s\n", config.AppVersion)
		os.Exit(0)
	}

	baseDir := config.GetBaseDir()
	if *baseDirFlag != "" {
		if abs, err := filepath.Abs(*baseDirFlag); err == nil {
			baseDir = abs
		} else {
			baseDir = *baseDirFlag
		}
	}
	actualCfgPath := *configPath
	if *configPath == "config.json" && baseDir != "." {
		actualCfgPath = filepath.Join(baseDir, "config.json")
	}

	// 1. Initialize Configuration
	cfgMgr := config.NewManager(actualCfgPath)
	cfgMgr.Update(func(c *config.Config) {
		// Command-line defaults must not overwrite values persisted in config.json.
		// Only explicitly supplied flags act as overrides.
		if flagWasSet("proxy-port") && *proxyPort > 0 {
			c.ListenPort = *proxyPort
		}
		if flagWasSet("control-port") && *controlPort > 0 {
			c.ControlPort = *controlPort
		}
		if flagWasSet("upstream-proxy") {
			c.UpstreamProxy = *upstreamProxy
			c.DirectMode = false
		}
		if flagWasSet("direct-mode") {
			c.DirectMode = *directMode
		}
		if flagWasSet("allow-lan") {
			c.AllowLAN = *allowLAN
		}
		if flagWasSet("cache-dir") && *cacheDir != "" {
			c.CacheDir = config.NormalizeCacheDir(*cacheDir)
		}
		if flagWasSet("verify-upstream-tls") {
			c.VerifyUpstreamTLS = *verifyUpstreamTLS
		}
		if flagWasSet("enable-ram-cache") {
			c.EnableRAMCache = *enableRAMCache
		}
		if flagWasSet("enable-prefetch") {
			c.EnablePrefetch = *enablePrefetch
		}
		if flagWasSet("shimakaze-mode") {
			c.ShimakazeMode = *shimakazeMode
		}
		if *managed {
			c.CleanZombies = false
			c.AutoSystemProxy = false
			c.AutoStart = false
		}
	})

	curCfg := cfgMgr.Get()

	// Configure runtime soft memory limit and GC pacing for low-latency networking
	applyRuntimeTuning := func(c *config.Config) {
		if os.Getenv("GOMEMLIMIT") == "" {
			maxMB := c.RAMCacheMaxMB
			if maxMB <= 0 {
				maxMB = 256
			}
			// Provide runtime headroom (128MB to 2048MB) above raw RAM cache budget
			headroomMB := maxMB / 8
			if headroomMB < 128 {
				headroomMB = 128
			}
			if headroomMB > 2048 {
				headroomMB = 2048
			}
			limitBytes := int64(maxMB+headroomMB) * 1024 * 1024

			// Never exceed 85% of total physical memory if detectable
			if memInfo, err := process.GetSystemMemory(); err == nil && memInfo.TotalBytes > 0 {
				maxSafe := int64(memInfo.TotalBytes * 85 / 100)
				if limitBytes > maxSafe && maxSafe > 256*1024*1024 {
					limitBytes = maxSafe
				}
			}
			debug.SetMemoryLimit(limitBytes)
		}
		if os.Getenv("GOGC") == "" {
			debug.SetGCPercent(200)
		}
	}
	applyRuntimeTuning(&curCfg)
	cfgMgr.OnUpdate(func(c *config.Config) {
		applyRuntimeTuning(c)
	})

	stats := telemetry.GlobalStats

	// 2. Clean stale zombie processes if port occupied
	if curCfg.CleanZombies {
		k1, _ := process.KillProcessOnPort(curCfg.ListenPort)
		k2, _ := process.KillProcessOnPort(curCfg.ControlPort)
		if k1 || k2 {
			stats.Log("WARN", fmt.Sprintf("端口 %d 已被占用，正在检查并清理残留实例...", curCfg.ListenPort))
		}
	}

	// 3. Ensure bundled helper files exist (proxy.pac, SwitchyOmega_GBF.bak, 使用说明.txt)
	if err := res.EnsureHelperFiles(baseDir, curCfg.ListenPort); err != nil {
		stats.Log("WARN", fmt.Sprintf("[RES] Failed to prepare helper files: %v", err))
	}

	// 4. Initialize Certificates
	certsDir := filepath.Join(baseDir, "certs")
	if baseDir == "." {
		if fi, err := os.Stat("certs"); err != nil || !fi.IsDir() {
			// check if ../certs exists
			if fi2, err2 := os.Stat("../certs"); err2 == nil && fi2.IsDir() {
				certsDir = "../certs"
			}
		}
	}
	certMgr, err := cert.NewManager(certsDir)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[-] Failed to initialize Certificate Manager: %v\n", err)
		os.Exit(1)
	}

	// 5. Initialize Cache
	cacheMgr := cache.NewManager(curCfg.CacheDir, curCfg.RAMCacheMaxMB)
	cacheMgr.SetRAMEnabled(curCfg.EnableRAMCache)
	cacheMgr.SetAutoRepair(curCfg.EnableAutoRepair)
	cfgMgr.OnUpdate(func(c *config.Config) {
		cacheMgr.SetRAMEnabled(c.EnableRAMCache)
		cacheMgr.SetAutoRepair(c.EnableAutoRepair)
	})

	if curCfg.EnableRAMWarmup {
		go func() {
			start := time.Now()
			loaded := cacheMgr.Warmup(curCfg.RAMWarmupMaxItems)
			_, bytes := cacheMgr.Stats()
			mb := float64(bytes) / (1024 * 1024)
			dur := time.Since(start).Seconds()
			stats.Log("INFO", fmt.Sprintf("[RAM-WARM] Prewarm complete: loaded %d hot assets (%.1f MB) in %.2fs", loaded, mb, dur))
		}()
	}

	// 6. Initialize Core Proxy
	proxySrv := proxy.NewProxyServer(cfgMgr, certMgr, cacheMgr, stats)
	notifier := &failoverNotifier{}
	proxySrv.SetFailoverNotifyFunc(notifier.Notify)

	if err := proxySrv.Start(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[-] Failed to start Proxy Server: %v\n", err)
		os.Exit(1)
	}
	switch curCfg.Language {
	case "en":
		stats.Log("INFO", "[READY] Proxy service successfully started! Waiting for GBF requests...")
	case "ja":
		stats.Log("INFO", "[READY] プロキシサービスが正常に起動しました！GBF からのリクエストを待機中...")
	default:
		stats.Log("INFO", "[READY] 代理服务已成功启动！等待 GBF 请求接入...")
	}

	// 7. Initialize Control Server
	ctrlSrv := control.NewControlServer(cfgMgr, certMgr, cacheMgr, proxySrv, stats)
	if *managed {
		ctrlSrv.SetManaged(true)
	}
	if err := ctrlSrv.Start(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[-] Failed to start Control Server: %v\n", err)
		proxySrv.Stop()
		os.Exit(1)
	}

	// 8. Auto mount System PAC proxy if configured
	if curCfg.AutoSystemProxy && !*managed {
		pacURL := fmt.Sprintf("http://127.0.0.1:%d/proxy.pac", curCfg.ListenPort)
		if err := sysproxy.EnablePACProxy(pacURL); err != nil {
			stats.Log("WARN", fmt.Sprintf("[SYSPROXY] Failed to set system PAC proxy: %v", err))
		} else {
			stats.Log("INFO", fmt.Sprintf("[SYSPROXY] Mounted system PAC proxy: %s", pacURL))
		}
	}
	if !*managed {
		defer sysproxy.CleanupOnExit()
	}

	if curCfg.AutoStart && !*managed {
		if err := startup.SetStartupEnabled(true); err != nil {
			stats.Log("WARN", fmt.Sprintf("[STARTUP] Failed to enable auto-start: %v", err))
		}
	}

	fmt.Printf("[+] GBF Accelerator Go Core v%s started\n", config.AppVersion)
	fmt.Printf("    Proxy listening on   : %s:%d\n", cfgMgr.GetEffectiveListenHost(), curCfg.ListenPort)
	fmt.Printf("    Control plane on     : 127.0.0.1:%d\n", curCfg.ControlPort)
	fmt.Printf("    Cache directory      : %s\n", filepath.Clean(curCfg.CacheDir))
	if curCfg.UpstreamProxy != "" {
		fmt.Printf("    Upstream proxy       : %s\n", curCfg.UpstreamProxy)
	}

	// 9. Setup Desktop Integration & System Tray
	quitChan := make(chan struct{})
	appCtrl := &appController{
		cfgMgr:   cfgMgr,
		proxySrv: proxySrv,
		quitChan: quitChan,
	}
	ctrlSrv.SetQuitFunc(appCtrl.Quit)

	if *watchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			stats.Log("INFO", "[LIFECYCLE] Parent stdin pipe closed; initiating graceful shutdown...")
			appCtrl.Quit()
		}()
	}

	var tray desktop.Tray
	if !*noGUI && !*headless && !*managed {
		tray = desktop.NewTray(appCtrl, ui.AppIconBytes)
		if err := tray.Start(); err != nil {
			fmt.Printf("[*] Desktop tray not available in current session: %v\n", err)
		} else {
			notifier.SetTray(tray)
			cfgMgr.OnUpdate(func(c *config.Config) {
				tray.Update()
			})
			defer tray.Stop()
		}
	}

	consoleURL := fmt.Sprintf("http://127.0.0.1:%d/", curCfg.ControlPort)
	if !*noGUI && !*headless && !*minimized && !*managed {
		if err := appCtrl.OpenAppWindow(consoleURL); err != nil {
			fmt.Printf("[*] Failed to open app window: %v\n", err)
		}
	} else if *openBrowser && !*managed {
		_ = appCtrl.OpenAppWindow(consoleURL)
	}

	// 10. Wait for Shutdown Signals (OS signal or Tray quit)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	desktop.WaitForShutdown(tray, sigCh, quitChan)

	fmt.Println("[*] Shutting down GBF Accelerator Go Core...")
	if !*managed {
		sysproxy.CleanupOnExit()
	}
	if tray != nil {
		tray.Stop()
	}
	ctrlSrv.Stop()
	proxySrv.Stop()
	cacheMgr.Close()
	fmt.Println("[+] Shutdown complete.")
}
