package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestManagedFlagControlPlaneSemantics(t *testing.T) {
	tmpDir := t.TempDir()
	exeName := "gbf-engine-managed-test"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	binPath := filepath.Join(tmpDir, exeName)

	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	proxyPort := freeLoopbackPort(t)
	controlPort := freeLoopbackPort(t)
	baseDir := filepath.Join(tmpDir, "data")
	cacheDir := filepath.Join(tmpDir, "cache")
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		t.Fatalf("mkdir baseDir failed: %v", err)
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatalf("mkdir cacheDir failed: %v", err)
	}
	// Seed config with conflicting flags enabled to confirm -managed clears them on startup.
	cfgContent := fmt.Sprintf(
		`{"clean_zombies":true,"auto_system_proxy":true,"auto_start":true,"enable_ram_warmup":false,"enable_prefetch":false,"direct_mode":true,"cache_dir":%q}`,
		cacheDir,
	)
	if err := os.WriteFile(filepath.Join(baseDir, "config.json"), []byte(cfgContent), 0644); err != nil {
		t.Fatalf("write config.json failed: %v", err)
	}

	cmd := exec.Command(
		binPath,
		"-nogui",
		"-watch-stdin",
		"-managed",
		"-base-dir", baseDir,
		"-cache-dir", cacheDir,
		"-proxy-port", fmt.Sprintf("%d", proxyPort),
		"-control-port", fmt.Sprintf("%d", controlPort),
	)
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe failed: %v", err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start engine binary: %v", err)
	}
	defer func() {
		_ = stdinPipe.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", controlPort)
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	var statusBody map[string]interface{}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/api/status")
		if err == nil {
			if resp.StatusCode == http.StatusOK {
				_ = json.NewDecoder(resp.Body).Decode(&statusBody)
				_ = resp.Body.Close()
				break
			}
			_ = resp.Body.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	if statusBody == nil {
		t.Fatalf("engine control server did not become ready at %s\noutput:\n%s", baseURL, outBuf.String())
	}
	if statusBody["managed"] != true {
		t.Fatalf("expected managed=true in /api/status, got %+v", statusBody["managed"])
	}

	// Verify /api/health reports CA_MANAGED_PINNED ok
	hResp, err := client.Get(baseURL + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health failed: %v", err)
	}
	defer hResp.Body.Close()
	var healthBody struct {
		CoreHealth struct {
			RootCA struct {
				Status string `json:"status"`
				Code   string `json:"code"`
			} `json:"root_ca"`
		} `json:"core_health"`
	}
	if err := json.NewDecoder(hResp.Body).Decode(&healthBody); err != nil {
		t.Fatalf("decode /api/health failed: %v", err)
	}
	if healthBody.CoreHealth.RootCA.Status != "ok" || healthBody.CoreHealth.RootCA.Code != "CA_MANAGED_PINNED" {
		t.Fatalf("expected root_ca ok/CA_MANAGED_PINNED, got %+v", healthBody.CoreHealth.RootCA)
	}

	// Verify /api/proxy/stop is rejected in managed mode
	stopResp, err := client.Post(baseURL+"/api/proxy/stop", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/proxy/stop failed: %v", err)
	}
	_ = stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for /api/proxy/stop in managed mode, got %d", stopResp.StatusCode)
	}

	// Clean exit via stdin EOF
	_ = stdinPipe.Close()
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			t.Fatalf("expected clean exit after stdin close, got: %v\noutput:\n%s", waitErr, outBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("managed engine did not exit within 5s after stdin closed")
	}
}
