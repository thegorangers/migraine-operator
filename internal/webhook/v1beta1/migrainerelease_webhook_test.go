/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package v1beta1_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1beta1api "github.com/thegorangers/migraine-operator/api/v1beta1"
	webhook "github.com/thegorangers/migraine-operator/internal/webhook/v1beta1"
)

func TestValidate_RejectsBothImageAndConfigMap(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag: "v1",
			Source: v1beta1api.SourceSpec{
				Image:        "ghcr.io/foo:v1",
				ConfigMapRef: &v1beta1api.ConfigMapRef{Name: "src"},
			},
			DSN: v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestValidate_RequiresSource(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag: "v1",
			DSN: v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source")
}

func TestValidate_RequiresTagOrTagFrom(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tag")
}

func TestValidate_RejectsBothTagAndTagFrom(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag: "v1",
			TagFrom: &v1beta1api.TagFrom{
				ConfigMapKeyRef: v1beta1api.ConfigMapKeyRef{Name: "cm", Key: "tag"},
			},
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestValidate_RequiresDSNSecretRef(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dsn")
}

func TestValidate_AcceptsValid(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateCreate(context.Background(), mr)
	require.NoError(t, err)
}

func TestDefault_FillsSourcePath(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			// Path empty
		},
	}
	require.NoError(t, (&webhook.MigraineReleaseDefaulter{}).Default(context.Background(), mr))
	assert.Equal(t, "/migrations", mr.Spec.Source.Path)
}

func TestDefault_LeavesExistingPathAlone(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Source: v1beta1api.SourceSpec{Image: "foo:v1", Path: "/custom"},
		},
	}
	require.NoError(t, (&webhook.MigraineReleaseDefaulter{}).Default(context.Background(), mr))
	assert.Equal(t, "/custom", mr.Spec.Source.Path)
}

func TestDefault_LeavesConfigMapSourceAlone(t *testing.T) {
	mr := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Source: v1beta1api.SourceSpec{
				ConfigMapRef: &v1beta1api.ConfigMapRef{Name: "src"},
			},
		},
	}
	require.NoError(t, (&webhook.MigraineReleaseDefaulter{}).Default(context.Background(), mr))
	assert.Equal(t, "", mr.Spec.Source.Path, "path default only applies to image source")
}

func TestValidate_ImmutableDSNSecretName(t *testing.T) {
	old := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "old-secret", Key: "dsn"}},
		},
	}
	newer := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "new-secret", Key: "dsn"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateUpdate(context.Background(), old, newer)
	require.Error(t, err, "DSN secret name should be immutable post-creation")
	assert.Contains(t, err.Error(), "immutable")
}

func TestValidate_AllowsDSNKeyChange(t *testing.T) {
	// Only the secret NAME is immutable; rotating the key inside the same
	// secret is allowed (e.g. switching from "dsn" to "dsn-v2" during a
	// credential rotation window).
	old := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}
	newer := &v1beta1api.MigraineRelease{
		Spec: v1beta1api.MigraineReleaseSpec{
			Tag:    "v1",
			Source: v1beta1api.SourceSpec{Image: "foo:v1"},
			DSN:    v1beta1api.DSNSpec{SecretRef: v1beta1api.SecretKeyRef{Name: "db", Key: "dsn-v2"}},
		},
	}
	_, err := (&webhook.MigraineReleaseValidator{}).ValidateUpdate(context.Background(), old, newer)
	require.NoError(t, err)
}
