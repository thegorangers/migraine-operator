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

// WriteCertFiles writes cert/key/ca PEMs to certDir as tls.crt, tls.key, ca.crt.
// Each file is staged in a temporary file inside certDir and atomically
// renamed into place so concurrent readers (controller-runtime's certwatcher)
// never observe partially written PEM data.
func WriteCertFiles(certDir string, cert, key, ca []byte) error {
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{CertFileName, cert},
		{KeyFileName, key},
		{CAFileName, ca},
	} {
		if err := writeFileAtomic(certDir, f.name, f.data); err != nil {
			return fmt.Errorf("write %s: %w", f.name, err)
		}
	}
	return nil
}

func writeFileAtomic(dir, name string, data []byte) (err error) {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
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
