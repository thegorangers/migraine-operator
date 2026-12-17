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

package main

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// parseWatchNamespaces parses the comma-separated --watch-namespaces flag.
// Whitespace and empty entries are ignored, duplicates are removed while
// preserving order, and an empty result means cluster-wide mode. Invalid
// Kubernetes namespace names are rejected at startup rather than surfacing
// later as informer list/watch failures.
func parseWatchNamespaces(raw string) ([]string, error) {
	var namespaces []string
	for part := range strings.SplitSeq(raw, ",") {
		ns := strings.TrimSpace(part)
		if ns == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return nil, fmt.Errorf("invalid watch namespace %q: %s", ns, strings.Join(errs, "; "))
		}
		if !slices.Contains(namespaces, ns) {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces, nil
}

// managerOptions builds the controller-runtime manager options for the given
// watch namespaces. An empty list leaves Cache.DefaultNamespaces unset, which
// keeps the default cluster-wide cache; otherwise only the listed namespaces
// are cached and watched. Cluster-scoped objects (CRDs, webhook
// configurations) continue to use controller-runtime's global cluster cache.
func managerOptions(watchNamespaces []string) ctrl.Options {
	opts := ctrl.Options{
		Scheme:           scheme,
		LeaderElectionID: "migraine-operator.gorangers.dev",
	}
	if len(watchNamespaces) > 0 {
		defaultNamespaces := make(map[string]cache.Config, len(watchNamespaces))
		for _, ns := range watchNamespaces {
			defaultNamespaces[ns] = cache.Config{}
		}
		opts.Cache = cache.Options{DefaultNamespaces: defaultNamespaces}
	}
	return opts
}
