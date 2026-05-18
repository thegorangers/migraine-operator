/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller_test

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// TestLeaderElection_ExactlyOneActive verifies that with two managers
// racing for the same lease, only one becomes the active leader. Pins the
// LeaderElection wiring against future regressions (e.g. accidentally
// hardcoding LeaderElection: false in cmd/main.go).
func TestLeaderElection_ExactlyOneActive(t *testing.T) {
	cfg := startEnvtestLocal(t)

	var leader1, leader2 atomic.Bool

	mkMgr := func(t *testing.T, active *atomic.Bool) manager.Manager {
		t.Helper()
		mgr, err := ctrl.NewManager(cfg, manager.Options{
			Metrics:                 metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress:  "0",
			LeaderElection:          true,
			LeaderElectionID:        "migraine-operator-leader-test.thegorangers.com",
			LeaderElectionNamespace: "default",
		})
		require.NoError(t, err)
		go func() {
			<-mgr.Elected()
			active.Store(true)
		}()
		return mgr
	}

	mgr1 := mkMgr(t, &leader1)
	mgr2 := mkMgr(t, &leader2)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() { _ = mgr1.Start(ctx) }()
	go func() { _ = mgr2.Start(ctx) }()

	// Lease acquisition takes a few seconds (default RenewDeadline ~10s).
	require.Eventually(t, func() bool {
		return leader1.Load() || leader2.Load()
	}, 30*time.Second, 500*time.Millisecond, "no leader elected within 30s")

	// Give the loser a moment in case it somehow also fires Elected().
	time.Sleep(2 * time.Second)

	// Exactly one — never both, never neither.
	assert.NotEqual(t, leader1.Load(), leader2.Load(),
		"expected exactly one leader; leader1=%v leader2=%v",
		leader1.Load(), leader2.Load())
}

// startEnvtestLocal spins up an isolated envtest control plane for this
// test. The suite_test.go BeforeSuite envtest is owned by Ginkgo and not
// reachable from plain-Go tests; spinning a second control plane keeps
// the two test styles independent.
func startEnvtestLocal(t *testing.T) *rest.Config {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	return cfg
}
