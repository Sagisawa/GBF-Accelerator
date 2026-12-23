package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"gbf-proxy/config"
)

func TestUpstreamProxyPreservesTLSVerification(t *testing.T) {
	exeName := "gbf-tls-test"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	bin := filepath.Join(t.TempDir(), exeName)
	buildCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(buildCtx, "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	const proxy = "http://127.0.0.1:7897"
	for _, tc := range []struct {
		name, saved, override string
		want                  bool
	}{
		{"default", "", "", true},
		{"saved_on", "true", "", true},
		{"saved_off", "false", "", false},
		{"explicit_on", "false", "true", true},
		{"explicit_off", "true", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			input := `{"direct_mode":true,"auto_system_proxy":false,"clean_zombies":false,"auto_check_update":false`
			if tc.saved != "" {
				input += `,"verify_upstream_tls":` + tc.saved
			}
			if err := os.WriteFile(path, []byte(input+"}"), 0600); err != nil {
				t.Fatal(err)
			}

			// The closed stdin lets the real CLI persist its overrides and exit cleanly.
			args := []string{"-nogui", "-watch-stdin", "-base-dir", dir, "-cache-dir", filepath.Join(dir, "cache"),
				"-proxy-port", strconv.Itoa(freeLoopbackPort(t)), "-control-port", strconv.Itoa(freeLoopbackPort(t)),
				"-upstream-proxy", proxy}
			if tc.override != "" {
				args = append(args, "-verify-upstream-tls="+tc.override)
			}
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("start: %v\n%s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got config.Config
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.DirectMode || got.UpstreamProxy != proxy || got.VerifyUpstreamTLS != tc.want {
				t.Fatalf("direct=%v upstream=%q verify=%v, want proxy with verify=%v", got.DirectMode, got.UpstreamProxy, got.VerifyUpstreamTLS, tc.want)
			}
		})
	}
}
