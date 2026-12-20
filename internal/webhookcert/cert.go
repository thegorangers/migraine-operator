// Package webhookcert generates and persists a self-signed CA + serving cert
// pair for the controller webhook server. Extracted from cmd/main.go so that
// tests under internal/controller can re-use it without duplication.
package webhookcert

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// File names written into CertDir and expected from the webhook cert Secret.
const (
	CertFileName = "tls.crt"
	KeyFileName  = "tls.key"
	CAFileName   = "ca.crt"

	pemTypeCertificate   = "CERTIFICATE"
	pemTypeRSAPrivateKey = "RSA PRIVATE KEY"
)

// GenerateChain produces a self-signed CA and a serving cert with SAN dnsName
// (+ optional extraDNS entries). The CA includes dnsName "migraine-operator-ca"
// — required by cert-controller's validCACert check.
func GenerateChain(dnsName string, extraDNS []string) (caPEM, caKeyPEM, certPEM, keyPEM []byte, err error) {
	now := time.Now()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "migraine-operator-ca", Organization: []string{"thegorangers"}},
		// DNSNames must include the CA name: cert-controller's validCACert
		// verifies the CA cert with VerifyOptions.DNSName = CAName. Without
		// this SAN the rotator treats our bootstrap CA as invalid, generates
		// its own, and injects a CA bundle that doesn't match the serving
		// cert the webhook server already loaded — TLS verification fails.
		DNSNames:              []string{"migraine-operator-ca"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     append([]string{dnsName}, extraDNS...),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: caDER})
	caKeyPEM = pem.EncodeToMemory(&pem.Block{Type: pemTypeRSAPrivateKey, Bytes: x509.MarshalPKCS1PrivateKey(caKey)})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: srvDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: pemTypeRSAPrivateKey, Bytes: x509.MarshalPKCS1PrivateKey(srvKey)})
	return caPEM, caKeyPEM, certPEM, keyPEM, nil
}

// WriteCertFiles transactionally writes cert/key/ca PEMs to certDir as
// tls.crt, tls.key, ca.crt. Every file is staged and fsynced in certDir before
// any destination is replaced; if a rename fails partway through, the files
// already replaced are rolled back to their previous contents.
func WriteCertFiles(certDir string, cert, key, ca []byte) error {
	return writeCertFiles(certDir, cert, key, ca, nil)
}

// writeCertFiles implements WriteCertFiles. afterCommit, when non-nil, runs
// immediately after each destination rename (0-based index) so tests can
// inject a failure after the first destination change.
func writeCertFiles(certDir string, cert, key, ca []byte, afterCommit func(commitIdx int) error) error {
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return err
	}
	targets := []struct {
		name string
		data []byte
	}{
		{CAFileName, ca},
		{KeyFileName, key},
		{CertFileName, cert},
	}

	// Stage and fsync all three files before touching any destination.
	staged := make([]stagedFile, 0, len(targets))
	cleanup := func() {
		for _, sf := range staged {
			_ = os.Remove(sf.tmp)
		}
	}
	for _, target := range targets {
		tmpName, err := stageFile(certDir, target.name, target.data)
		if err != nil {
			cleanup()
			return fmt.Errorf("stage %s: %w", target.name, err)
		}
		staged = append(staged, stagedFile{name: target.name, tmp: tmpName})
	}
	defer cleanup()

	// Snapshot the previous complete set so a partial commit can be undone.
	previous := make(map[string][]byte, len(targets))
	existed := make(map[string]bool, len(targets))
	for _, target := range targets {
		dst := filepath.Join(certDir, target.name)
		data, err := os.ReadFile(dst)
		switch {
		case err == nil:
			previous[target.name] = data
			existed[target.name] = true
		case os.IsNotExist(err):
			existed[target.name] = false
		default:
			return fmt.Errorf("read previous %s: %w", target.name, err)
		}
	}

	for i, sf := range staged {
		if err := os.Rename(sf.tmp, filepath.Join(certDir, sf.name)); err != nil {
			if rbErr := rollbackFiles(certDir, staged[:i], previous, existed); rbErr != nil {
				return fmt.Errorf("replace %s: %w", sf.name, errors.Join(err, rbErr))
			}
			return fmt.Errorf("replace %s (rolled back): %w", sf.name, err)
		}
		if afterCommit != nil {
			if err := afterCommit(i); err != nil {
				return fmt.Errorf("commit certificate set at %s (rolled back): %w",
					sf.name, errors.Join(err, rollbackFiles(certDir, staged[:i+1], previous, existed)))
			}
		}
	}
	return nil
}

type stagedFile struct {
	name string
	tmp  string
}

func rollbackFiles(certDir string, committed []stagedFile, previous map[string][]byte, existed map[string]bool) error {
	var rollbackErr error
	for _, sf := range committed {
		name := sf.name
		if !existed[name] {
			if err := os.Remove(filepath.Join(certDir, name)); err != nil && !os.IsNotExist(err) {
				rollbackErr = errors.Join(rollbackErr, fmt.Errorf("remove new %s: %w", name, err))
			}
			continue
		}
		tmpName, err := stageFile(certDir, name, previous[name])
		if err != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restage previous %s: %w", name, err))
			continue
		}
		if err := os.Rename(tmpName, filepath.Join(certDir, name)); err != nil {
			_ = os.Remove(tmpName)
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restore previous %s: %w", name, err))
		}
	}
	return rollbackErr
}

func stageFile(dir, name string, data []byte) (_ string, err error) {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err = tmp.Write(data); err != nil {
		return "", err
	}
	if err = tmp.Sync(); err != nil {
		return "", err
	}
	if err = tmp.Close(); err != nil {
		return "", err
	}
	return tmpName, nil
}

// ReadValidCertFromSecret returns the serving cert, key, and CA PEMs from sec
// when they form a matching, parseable keypair for dnsName whose certificate
// is currently valid and has more than 7 days of remaining lifetime.
func ReadValidCertFromSecret(sec corev1.Secret, dnsName string) (cert, key, ca []byte, ok bool) {
	cert = sec.Data[CertFileName]
	key = sec.Data[KeyFileName]
	ca = sec.Data[CAFileName]
	if len(cert) == 0 || len(key) == 0 || len(ca) == 0 {
		return nil, nil, nil, false
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return nil, nil, nil, false
	}
	caBlock, _ := pem.Decode(ca)
	if caBlock == nil {
		return nil, nil, nil, false
	}
	if _, err := x509.ParseCertificate(caBlock.Bytes); err != nil {
		return nil, nil, nil, false
	}
	block, _ := pem.Decode(cert)
	if block == nil {
		return nil, nil, nil, false
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, nil, false
	}
	now := time.Now()
	if now.Before(parsed.NotBefore) || now.After(parsed.NotAfter.Add(-7*24*time.Hour)) {
		return nil, nil, nil, false
	}
	if slices.Contains(parsed.DNSNames, dnsName) {
		return cert, key, ca, true
	}
	return nil, nil, nil, false
}
