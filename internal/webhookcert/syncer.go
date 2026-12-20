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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultSyncInterval is the fallback poll period when Syncer.Interval is zero.
const DefaultSyncInterval = 5 * time.Second

// Syncer copies the current webhook serving certificate from a single named
// Secret into CertDir on every manager replica and publishes it into Store.
// Only the leader rotates the Secret (via cert-controller's rotator); every
// replica, including non-leaders, runs Syncer so the webhook server's
// GetCertificate swaps to the rotated keypair without a pod restart.
//
// Syncer reads through a direct client rather than the manager cache: in
// namespaced mode the operator namespace is not necessarily in the watched
// namespaces, and polling one named Secret avoids a cluster-wide Secret
// informer. Read or validation failures never modify the last valid files on
// disk.
type Syncer struct {
	Client    client.Reader
	SecretKey types.NamespacedName
	DNSName   string
	CertDir   string
	// Store, when non-nil, receives the validated keypair after the CertDir
	// update commits so TLS handshakes switch to the new generation atomically.
	Store *Store
	// Interval is the poll period. Values <= 0 use DefaultSyncInterval.
	Interval time.Duration

	mu         sync.Mutex
	writeFiles func(dir string, cert, key, ca []byte) error
}

// NeedLeaderElection returns false so Syncer runs on both leaders and
// non-leaders.
func (s *Syncer) NeedLeaderElection() bool {
	return false
}

// Start performs an immediate sync and then polls the Secret until ctx is
// cancelled. Transient errors are logged and retried on the next tick so a
// non-leader replica keeps serving its last valid certificate.
func (s *Syncer) Start(ctx context.Context) error {
	if s.Client == nil || s.SecretKey.Namespace == "" || s.SecretKey.Name == "" || s.CertDir == "" {
		return errors.New("syncer requires Client, SecretKey, and CertDir")
	}
	interval := s.Interval
	if interval <= 0 {
		interval = DefaultSyncInterval
	}
	logger := log.FromContext(ctx).WithValues("secret", s.SecretKey.String(), "certDir", s.CertDir)
	if err := s.SyncOnce(ctx); err != nil {
		logger.Error(err, "Initial webhook certificate sync failed; keeping existing files")
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.SyncOnce(ctx); err != nil {
				logger.Error(err, "Webhook certificate sync failed; keeping existing files")
			}
		}
	}
}

// SyncOnce reads the named Secret and, if it holds a valid serving chain for
// s.DNSName, atomically replaces tls.crt, tls.key, and ca.crt in s.CertDir.
// Unchanged chains are left untouched to avoid spurious fsnotify reloads.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var sec corev1.Secret
	if err := s.Client.Get(ctx, s.SecretKey, &sec); err != nil {
		return fmt.Errorf("get webhook cert Secret: %w", err)
	}
	certPEM, keyPEM, caPEM, ok := ReadValidCertFromSecret(sec, s.DNSName)
	if !ok {
		return fmt.Errorf("secret %s does not hold a valid webhook cert for %q", s.SecretKey, s.DNSName)
	}
	if !filesMatch(s.CertDir, certPEM, keyPEM, caPEM) {
		write := s.writeFiles
		if write == nil {
			write = WriteCertFiles
		}
		if err := write(s.CertDir, certPEM, keyPEM, caPEM); err != nil {
			return err
		}
	}
	if s.Store != nil {
		if err := s.Store.Set(certPEM, keyPEM); err != nil {
			return err
		}
	}
	return nil
}

func filesMatch(dir string, cert, key, ca []byte) bool {
	for _, f := range []struct {
		name string
		want []byte
	}{
		{CertFileName, cert},
		{KeyFileName, key},
		{CAFileName, ca},
	} {
		got, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil || !bytes.Equal(got, f.want) {
			return false
		}
	}
	return true
}
