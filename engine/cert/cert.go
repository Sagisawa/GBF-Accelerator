package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type installCacheKey struct {
	sha1   string
	caPath string
}

type installStatus struct {
	installed bool
	store     string
}

type Manager struct {
	mu            sync.RWMutex
	caCert        *x509.Certificate
	caKey         *rsa.PrivateKey
	caPEM         []byte
	serverKey     *ecdsa.PrivateKey
	certCache     map[string]*tls.Certificate
	baseTLSConfig *tls.Config
	certsDir      string
	installCache  ttlProbeCache[installCacheKey, installStatus]
}


func NewManager(certsDir string) (*Manager, error) {
	if certsDir == "" {
		certsDir = "certs"
	}
	if err := os.MkdirAll(certsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create certs dir: %w", err)
	}
	if err := protectPrivateKeyDirectory(certsDir); err != nil {
		return nil, err
	}

	caCertPath := filepath.Join(certsDir, "ca.crt")
	caKeyPath := filepath.Join(certsDir, "ca.key")

	var caCert *x509.Certificate
	var caKey *rsa.PrivateKey
	var caPEM []byte

	// Check if existing CA exists
	if certBytes, err := os.ReadFile(caCertPath); err == nil {
		if keyBytes, err := os.ReadFile(caKeyPath); err == nil {
			parsedCert, parsedKey, err := parseCA(certBytes, keyBytes)
			if err == nil {
				caCert = parsedCert
				caKey = parsedKey
				caPEM = certBytes
			}
		}
	}

	// If no valid CA loaded, generate a new one
	if caCert == nil || caKey == nil {
		var err error
		caCert, caKey, caPEM, err = generateCA(caCertPath, caKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to generate Root CA: %w", err)
		}
	}

	// Generate a reusable ECDSA P-256 server private key for fast leaf cert signing and handshakes
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate server key: %w", err)
	}

	m := &Manager{
		caCert:    caCert,
		caKey:     caKey,
		caPEM:     caPEM,
		serverKey: serverKey,
		certCache: make(map[string]*tls.Certificate),
		certsDir:  certsDir,
	}
	m.initBaseTLSConfigLocked()
	return m, nil
}

func parseCA(certPEM, keyPEM []byte) (*x509.Certificate, *rsa.PrivateKey, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, nil, fmt.Errorf("failed to decode ca cert PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}

	kBlock, _ := pem.Decode(keyPEM)
	if kBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode ca key PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(kBlock.Bytes)
	if err != nil {
		// Try PKCS8
		k8, err2 := x509.ParsePKCS8PrivateKey(kBlock.Bytes)
		if err2 != nil {
			return nil, nil, fmt.Errorf("parse key failed: pkcs1=%v, pkcs8=%v", err, err2)
		}
		rsaKey, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return nil, nil, fmt.Errorf("not an RSA private key")
		}
		key = rsaKey
	}
	certPub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || !certPub.Equal(&key.PublicKey) {
		return nil, nil, fmt.Errorf("CA certificate public key does not match private key")
	}
	return cert, key, nil
}

func generateCA(certPath, keyPath string) (*x509.Certificate, *rsa.PrivateKey, []byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, err
	}

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, nil, err
	}

	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"GBF Local Accelerator"},
			CommonName:   "GBF Local Accelerator Root CA",
		},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	writeTemp := func(target string, data []byte, mode os.FileMode) (string, error) {
		f, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".tmp.*")
		if err != nil {
			return "", err
		}
		tmpPath := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return "", err
		}
		if err := f.Chmod(mode); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", err
		}
		return tmpPath, nil
	}

	tmpCert, err := writeTemp(certPath, certPEM, 0644)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to stage CA certificate for %s: %w", certPath, err)
	}
	defer func() {
		if tmpCert != "" {
			_ = os.Remove(tmpCert)
		}
	}()
	tmpKey, err := writeTemp(keyPath, keyPEM, 0600)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to stage CA private key for %s: %w", keyPath, err)
	}
	defer func() {
		if tmpKey != "" {
			_ = os.Remove(tmpKey)
		}
	}()
	if err := protectPrivateKeyFile(tmpKey); err != nil {
		return nil, nil, nil, err
	}
	if err := os.Rename(tmpKey, keyPath); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to write CA private key to %s: %w", keyPath, err)
	}
	tmpKey = ""
	if err := os.Rename(tmpCert, certPath); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to write CA certificate to %s: %w", certPath, err)
	}
	tmpCert = ""

	parsedCert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, nil, nil, err
	}
	return parsedCert, key, certPEM, nil
}

func (m *Manager) GetCAPEM() []byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.caPEM
}

func (m *Manager) GetCertsDir() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.certsDir
}

// RegenerateCA forces regeneration of ca.crt and ca.key, resets internal state and invalidates cached leaf certs.
func (m *Manager) RegenerateCA() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	certsDir := m.certsDir
	if certsDir == "" {
		certsDir = "certs"
	}
	if err := os.MkdirAll(certsDir, 0755); err != nil {
		return fmt.Errorf("failed to create certs dir: %w", err)
	}
	if err := protectPrivateKeyDirectory(certsDir); err != nil {
		return err
	}

	caCertPath := filepath.Join(certsDir, "ca.crt")
	caKeyPath := filepath.Join(certsDir, "ca.key")

	caCert, caKey, caPEM, err := generateCA(caCertPath, caKeyPath)
	if err != nil {
		return fmt.Errorf("failed to regenerate Root CA: %w", err)
	}

	m.caCert = caCert
	m.caKey = caKey
	m.caPEM = caPEM
	m.certCache = make(map[string]*tls.Certificate)
	m.initBaseTLSConfigLocked()
	m.InvalidateInstallCache()
	return nil
}

func (m *Manager) GetOrCreateCert(host string) (*tls.Certificate, error) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	m.mu.RLock()
	if cert, ok := m.certCache[host]; ok {
		m.mu.RUnlock()
		return cert, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()

	// Double check
	if cert, ok := m.certCache[host]; ok {
		return cert, nil
	}

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, err
	}

	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   host,
			Organization: []string{"GBF Local Accelerator"},
		},
		NotBefore:   time.Now().Add(-24 * time.Hour),
		NotAfter:    time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, m.caCert, &m.serverKey.PublicKey, m.caKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign server cert: %w", err)
	}

	tlsCert := &tls.Certificate{
		Certificate: [][]byte{certDER, m.caCert.Raw},
		PrivateKey:  m.serverKey,
	}

	const maxCertCacheSize = 512
	if len(m.certCache) >= maxCertCacheSize {
		for k := range m.certCache {
			delete(m.certCache, k)
			break
		}
	}

	m.certCache[host] = tlsCert
	return tlsCert, nil
}

func (m *Manager) initBaseTLSConfigLocked() {
	var ticketKey [32]byte
	_, _ = rand.Read(ticketKey[:])
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			host := hello.ServerName
			if host == "" {
				host = "game.granbluefantasy.jp"
			}
			return m.GetOrCreateCert(host)
		},
	}
	cfg.SetSessionTicketKeys([][32]byte{ticketKey})
	m.baseTLSConfig = cfg
}

// GetTLSConfig returns the shared immutable MITM TLS configuration so all
// accepted CONNECT tunnels share session ticket keys for TLS resumption and
// advertise HTTP/2 ("h2") alongside HTTP/1.1 via ALPN without per-CONNECT clones.
// Callers must treat the returned *tls.Config as read-only.
func (m *Manager) GetTLSConfig() *tls.Config {
	m.mu.RLock()
	base := m.baseTLSConfig
	m.mu.RUnlock()
	if base != nil {
		return base
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseTLSConfig == nil {
		m.initBaseTLSConfigLocked()
	}
	return m.baseTLSConfig
}

// PrewarmHotDomains pre-signs leaf certificates for frequently accessed GBF hosts
// in the background to eliminate RSA-2048 CA signing latency on first page load.
func (m *Manager) PrewarmHotDomains(hosts []string) {
	if m == nil {
		return
	}
	for _, host := range hosts {
		if host == "" {
			continue
		}
		_, _ = m.GetOrCreateCert(host)
	}
}
