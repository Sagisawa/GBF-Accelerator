package cert

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const LegacyLeakedCASHA1 = "51E9AA40A64FB8DC63F18F4B1A11B98D1CF8D3FF"

const installStatusCacheTTL = 2 * time.Second

// ttlProbeCache coalesces concurrent OS probes and caches the result for a short
// TTL. Invalidate bumps gen under mu so an in-flight probe that started before
// invalidation can never write back a stale pre-mutation snapshot.
type ttlProbeCache[K comparable, V any] struct {
	probeMu   sync.Mutex
	mu        sync.Mutex
	key       K
	val       V
	checkedAt time.Time
	valid     bool
	gen       uint64
}

func (c *ttlProbeCache[K, V]) Get(key K, ttl time.Duration, probe func() V) V {
	c.mu.Lock()
	if c.valid && c.key == key && time.Since(c.checkedAt) < ttl {
		val := c.val
		c.mu.Unlock()
		return val
	}
	c.mu.Unlock()

	c.probeMu.Lock()
	defer c.probeMu.Unlock()

	c.mu.Lock()
	if c.valid && c.key == key && time.Since(c.checkedAt) < ttl {
		val := c.val
		c.mu.Unlock()
		return val
	}
	gen := c.gen
	c.mu.Unlock()

	val := probe()

	c.mu.Lock()
	if c.gen == gen {
		c.key = key
		c.val = val
		c.checkedAt = time.Now()
		c.valid = true
	}
	c.mu.Unlock()
	return val
}

func (c *ttlProbeCache[K, V]) Invalidate() {
	c.mu.Lock()
	c.gen++
	c.valid = false
	var zeroK K
	var zeroV V
	c.key = zeroK
	c.val = zeroV
	c.checkedAt = time.Time{}
	c.mu.Unlock()
}

var legacyInstallCache ttlProbeCache[struct{}, bool]

// GetCAFingerprintSHA256 returns colon-separated uppercase hex SHA-256 fingerprint.
func GetCAFingerprintSHA256(certPEM []byte) string {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	hexStr := strings.ToUpper(hex.EncodeToString(sum[:]))
	var parts []string
	for i := 0; i < len(hexStr); i += 2 {
		parts = append(parts, hexStr[i:i+2])
	}
	return strings.Join(parts, ":")
}

// GetCAFingerprintSHA1 returns unseparated uppercase hex SHA-1 thumbprint.
func GetCAFingerprintSHA1(certPEM []byte) string {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return ""
	}
	sum := sha1.Sum(block.Bytes)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func (m *Manager) GetFingerprintSHA256() string {
	return GetCAFingerprintSHA256(m.GetCAPEM())
}

func (m *Manager) GetFingerprintSHA1() string {
	return GetCAFingerprintSHA1(m.GetCAPEM())
}

// InvalidateInstallCache clears any cached OS trust-store inspection result so
// the next GetInstallStatus / IsInstalled / GetInstallStore call probes fresh state.
func (m *Manager) InvalidateInstallCache() {
	if m == nil {
		return
	}
	m.installCache.Invalidate()
}

// GetInstallStatus returns whether the current Root CA is installed in the OS
// trust store and, on Windows, which hive ("HKCU" or "HKLM") holds it.
// Concurrent probes are coalesced and cached briefly to avoid thundering-herd
// OS trust-store queries during startup bursts.
func (m *Manager) GetInstallStatus() (bool, string) {
	if m == nil {
		return false, ""
	}
	sha1 := m.GetFingerprintSHA1()
	if sha1 == "" {
		return false, ""
	}
	caPath := filepath.Join(m.GetCertsDir(), "ca.crt")
	status := m.installCache.Get(
		installCacheKey{sha1: sha1, caPath: caPath},
		installStatusCacheTTL,
		func() installStatus {
			installed, store := inspectCAInstall(sha1, caPath)
			return installStatus{installed: installed, store: store}
		},
	)
	return status.installed, status.store
}

func (m *Manager) IsInstalled() bool {
	installed, _ := m.GetInstallStatus()
	return installed
}

// GetInstallStore returns which Windows Root store hive currently contains
// the CA ("HKCU" or "HKLM"). It returns "" when the CA is not detected or
// when the platform cannot distinguish the store (e.g. macOS/Linux).
func (m *Manager) GetInstallStore() string {
	_, store := m.GetInstallStatus()
	return store
}

func (m *Manager) Install(certsDir string) error {
	explicitDir := certsDir != ""
	if certsDir == "" {
		if dir := m.GetCertsDir(); dir != "" {
			certsDir = dir
		} else {
			certsDir = "certs"
		}
	}

	caPath := filepath.Join(certsDir, "ca.crt")
	caPEM := m.GetCAPEM()

	// An explicitly supplied directory must already contain a certificate;
	// never create one there implicitly.
	if explicitDir {
		if fi, err := os.Stat(caPath); err != nil || fi.Size() == 0 {
			return fmt.Errorf("ca.crt not found at %s", caPath)
		}
	}

	// Keep the on-disk CA in sync with the in-memory signing CA. Installing a
	// stale certificate would make leaf certificates unverifiable.
	if len(caPEM) > 0 {
		existing, readErr := os.ReadFile(caPath)
		if readErr != nil || !bytes.Equal(existing, caPEM) {
			if err := os.MkdirAll(certsDir, 0755); err != nil {
				return fmt.Errorf("failed to create certs dir: %w", err)
			}
			if err := os.WriteFile(caPath, caPEM, 0644); err != nil {
				return fmt.Errorf("failed to write ca.crt: %w", err)
			}
		}
	}

	if fi, err := os.Stat(caPath); err != nil || fi.Size() == 0 {
		return fmt.Errorf("ca.crt not found at %s", caPath)
	}
	absPath, err := filepath.Abs(caPath)
	if err != nil {
		absPath = caPath
	}
	err = installCA(absPath)
	m.InvalidateInstallCache()
	return err
}

func (m *Manager) Uninstall() error {
	sha1 := m.GetFingerprintSHA1()
	if sha1 == "" {
		return fmt.Errorf("no valid CA certificate loaded")
	}
	err := uninstallCA(sha1)
	m.InvalidateInstallCache()
	return err
}

func InvalidateLegacyCAInstallCache() {
	legacyInstallCache.Invalidate()
}

func CheckLegacyLeakedCAInstalled() bool {
	return legacyInstallCache.Get(struct{}{}, installStatusCacheTTL, checkLegacyLeakedCAInstalled)
}

func CleanLegacyLeakedCA() error {
	err := cleanLegacyLeakedCA()
	InvalidateLegacyCAInstallCache()
	return err
}
