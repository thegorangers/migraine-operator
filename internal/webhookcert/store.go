/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhookcert

import (
	"crypto/tls"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
)

// Store publishes the active webhook serving certificate as a single atomic
// snapshot. TLS handshakes always receive one complete certificate+key pair
// from a single rotation, never a mix of two generations.
type Store struct {
	current atomic.Pointer[tls.Certificate]
}

// ConfigureTLS installs Store.GetCertificate on cfg. Pass it in
// webhook.Options.TLSOpts so controller-runtime serves from the coherent
// snapshot instead of its two-file certwatcher.
func (s *Store) ConfigureTLS(cfg *tls.Config) {
	cfg.GetCertificate = s.GetCertificate
}

// GetCertificate returns the latest published certificate for TLS handshakes.
func (s *Store) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	pair := s.current.Load()
	if pair == nil {
		return nil, errors.New("webhook certificate is not loaded yet")
	}
	return pair, nil
}

// Set parses certPEM and keyPEM and atomically publishes the pair.
func (s *Store) Set(certPEM, keyPEM []byte) error {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("parse webhook keypair: %w", err)
	}
	s.current.Store(&pair)
	return nil
}

// LoadFromDir loads tls.crt and tls.key from certDir into the snapshot.
func (s *Store) LoadFromDir(certDir string) error {
	pair, err := tls.LoadX509KeyPair(filepath.Join(certDir, CertFileName), filepath.Join(certDir, KeyFileName))
	if err != nil {
		return fmt.Errorf("load webhook keypair from %s: %w", certDir, err)
	}
	s.current.Store(&pair)
	return nil
}
