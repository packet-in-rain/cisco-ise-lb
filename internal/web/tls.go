package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"iselb/internal/config"
)

// EnsureTLSConfig loads configured cert/key or auto-generates a 10-year ECDSA P-256 self-signed certificate.
func EnsureTLSConfig(cfg *config.Config) (*tls.Config, error) {
	if cfg.Admin.TLSCertFile != "" && cfg.Admin.TLSKeyFile != "" {
		if fileExists(cfg.Admin.TLSCertFile) && fileExists(cfg.Admin.TLSKeyFile) {
			cert, err := tls.LoadX509KeyPair(cfg.Admin.TLSCertFile, cfg.Admin.TLSKeyFile)
			if err != nil {
				return nil, fmt.Errorf("load TLS cert/key: %w", err)
			}
			return &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{cert},
			}, nil
		}
	}

	// Check auto-cert directory if configured and verify SAN covers current VIP & LocalIP.
	var autoCertPath, autoKeyPath string
	if cfg.Admin.TLSAutoDir != "" {
		autoCertPath = filepath.Join(cfg.Admin.TLSAutoDir, "iselb.crt")
		autoKeyPath = filepath.Join(cfg.Admin.TLSAutoDir, "iselb.key")
		if fileExists(autoCertPath) && fileExists(autoKeyPath) {
			if cert, err := tls.LoadX509KeyPair(autoCertPath, autoKeyPath); err == nil && certCoversIPs(cert, cfg.Node.VIP, cfg.Node.LocalIP) {
				return &tls.Config{
					MinVersion:   tls.VersionTLS12,
					Certificates: []tls.Certificate{cert},
				}, nil
			}
		}
	}

	certPEM, keyPEM, err := generateSelfSignedCert(cfg)
	if err != nil {
		return nil, err
	}

	// Best-effort persistence so browser trust doesn't reset across restarts.
	if autoCertPath != "" && autoKeyPath != "" {
		if err := os.MkdirAll(cfg.Admin.TLSAutoDir, 0o700); err == nil {
			_ = os.WriteFile(autoCertPath, certPEM, 0o644)
			_ = os.WriteFile(autoKeyPath, keyPEM, 0o600)
		}
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse generated TLS cert: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, nil
}

func generateSelfSignedCert(cfg *config.Config) ([]byte, []byte, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate ECDSA key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, err
	}

	ips := []net.IP{net.ParseIP("127.0.0.1")}
	for _, s := range []string{cfg.Node.LocalIP, cfg.Node.VIP} {
		if ip := net.ParseIP(s); ip != nil {
			ips = append(ips, ip)
		}
	}

	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "iselb-" + cfg.Node.ID,
			Organization: []string{"Cisco ISE Custom Load Balancer"},
		},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost", cfg.Node.ID},
		IPAddresses:           ips,
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal EC key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

func certCoversIPs(cert tls.Certificate, requiredIPs ...string) bool {
	if len(cert.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return false
	}
	for _, raw := range requiredIPs {
		ip := net.ParseIP(raw)
		if ip == nil {
			continue
		}
		found := false
		for _, sanIP := range leaf.IPAddresses {
			if sanIP.Equal(ip) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
