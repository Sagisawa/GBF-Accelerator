package config

import (
	"fmt"
	"net"
	"runtime"
	"sync"
	"time"
)

type ProxyCandidate struct {
	URL  string `json:"url"`
	Name string `json:"name"`
}

var probePorts = []struct {
	port int
	name string
}{
	{7897, "Clash Verge (Mixed Port)"},
	{7891, "Clash Verge / Mihomo (Mixed Port)"},
	{7890, "Clash Default (HTTP)"},
	{10809, "v2rayN (HTTP)"},
	{10808, "v2rayN (SOCKS5)"},
	{8099, "岛风 GO (HTTP)"},
	// Port 8123 is standard for ACGPower on desktop (Windows/macOS).
	// Note: On Android, ACGPower does NOT listen on 8123; it binds a dynamic ephemeral port
	// (32768-60999) redirected via tun2socks, which is blocked by Android 10+ SELinux.
	{8123, "ACGPower (HTTP)"},
}

// IsPortOpen checks if a TCP port on host is open and reachable within timeout.
func IsPortOpen(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func probeUpstreamCandidate(host string, port int, name string, timeout time.Duration) (ProxyCandidate, bool) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return ProxyCandidate{}, false
	}
	defer conn.Close()

	scheme := "http"
	if port != 8099 && port != 7890 && port != 7897 && port != 7891 && port != 8123 {
		// v2rayN commonly uses either 10808 or 10809 for HTTP/SOCKS5 depending
		// on configuration; probe the already-open listener instead of dialing twice.
		_ = conn.SetDeadline(time.Now().Add(timeout))
		_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
		var buf [2]byte
		if n, err := conn.Read(buf[:]); err == nil && n == 2 && buf[0] == 0x05 && buf[1] == 0x00 {
			scheme = "socks5"
		}
	}

	return ProxyCandidate{
		URL:  fmt.Sprintf("%s://%s:%d", scheme, host, port),
		Name: name,
	}, true
}

// DetectUpstreamProxies probes every common local proxy port concurrently while
// preserving deterministic probePorts priority order in the returned slice.
func DetectUpstreamProxies() []ProxyCandidate {
	type candidateSpec struct {
		port int
		name string
	}
	candidates := make([]candidateSpec, 0, len(probePorts)+1)
	for _, p := range probePorts {
		candidates = append(candidates, candidateSpec{port: p.port, name: p.name})
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, candidateSpec{port: 6152, name: "Surge (HTTP)"})
	}

	results := make([]ProxyCandidate, len(candidates))
	reachable := make([]bool, len(candidates))

	var wg sync.WaitGroup
	wg.Add(len(candidates))
	for i, cand := range candidates {
		go func(idx int, spec candidateSpec) {
			defer wg.Done()
			if found, ok := probeUpstreamCandidate("127.0.0.1", spec.port, spec.name, 300*time.Millisecond); ok {
				results[idx] = found
				reachable[idx] = true
			}
		}(i, cand)
	}
	wg.Wait()

	var detected []ProxyCandidate
	for i, ok := range reachable {
		if ok {
			detected = append(detected, results[i])
		}
	}
	return detected
}

// AutoDetectUpstreamProxy probes common local proxy ports and returns the first active proxy URL,
// falling back to "http://127.0.0.1:7897" if none are reachable.
func AutoDetectUpstreamProxy() string {
	detected := DetectUpstreamProxies()
	if len(detected) > 0 {
		return detected[0].URL
	}
	return "http://127.0.0.1:7897"
}
