/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

// Package v1beta1 implements validating and defaulting admission webhooks
// for the MigraineRelease v1beta1 CRD.
package v1beta1

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	migrainev1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

// +kubebuilder:webhook:path=/validate-migraine-thegorangers-com-v1beta1-migrainerelease,mutating=false,failurePolicy=fail,sideEffects=None,groups=migraine.thegorangers.com,resources=migrainereleases,verbs=create;update,versions=v1beta1,name=vmigrainerelease-v1beta1.kb.io,admissionReviewVersions=v1

// MigraineReleaseValidator implements admission validation for MigraineRelease.
//
// Rules:
//   - exactly one of spec.tag / spec.tagFrom must be set
//   - spec.source must specify exactly one of image / configMapRef
//   - spec.dsn.secretRef.name must be set
//   - spec.dsn.secretRef.name is immutable post-creation (rotation requires
//     a new MigraineRelease + delete-old to avoid migrating against a
//     surprise database)
type MigraineReleaseValidator struct{}

var _ admission.CustomValidator = (*MigraineReleaseValidator)(nil)

// SetupWebhookWithManager registers the validator with the manager's webhook
// server. Called from cmd/main.go.
func (v *MigraineReleaseValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &migrainev1beta1.MigraineRelease{}).
		WithCustomValidator(v).
		Complete()
}

func (v *MigraineReleaseValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	mr, ok := obj.(*migrainev1beta1.MigraineRelease)
	if !ok {
		return nil, fmt.Errorf("expected MigraineRelease, got %T", obj)
	}
	return nil, validateSpec(&mr.Spec)
}

func (v *MigraineReleaseValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldMR, ok := oldObj.(*migrainev1beta1.MigraineRelease)
	if !ok {
		return nil, fmt.Errorf("expected MigraineRelease (old), got %T", oldObj)
	}
	newMR, ok := newObj.(*migrainev1beta1.MigraineRelease)
	if !ok {
		return nil, fmt.Errorf("expected MigraineRelease (new), got %T", newObj)
	}
	if oldMR.Spec.DSN.SecretRef.Name != "" &&
		oldMR.Spec.DSN.SecretRef.Name != newMR.Spec.DSN.SecretRef.Name {
		return nil, errors.New("spec.dsn.secretRef.name is immutable post-creation")
	}
	return nil, validateSpec(&newMR.Spec)
}

func (v *MigraineReleaseValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func validateSpec(spec *migrainev1beta1.MigraineReleaseSpec) error {
	// source must specify exactly one of image / configMapRef
	hasImage := spec.Source.Image != ""
	hasCM := spec.Source.ConfigMapRef != nil
	switch {
	case !hasImage && !hasCM:
		return errors.New("spec.source must set either image or configMapRef")
	case hasImage && hasCM:
		return errors.New("spec.source.image and spec.source.configMapRef are mutually exclusive")
	}

	// exactly one of tag / tagFrom
	hasTag := spec.Tag != ""
	hasTagFrom := spec.TagFrom != nil
	switch {
	case !hasTag && !hasTagFrom:
		return errors.New("spec.tag or spec.tagFrom is required")
	case hasTag && hasTagFrom:
		return errors.New("spec.tag and spec.tagFrom are mutually exclusive")
	}

	if spec.DSN.SecretRef.Name == "" {
		return errors.New("spec.dsn.secretRef.name is required")
	}
	if spec.DSN.SecretRef.Key == "" {
		return errors.New("spec.dsn.secretRef.key is required")
	}
	return nil
}

// +kubebuilder:webhook:path=/mutate-migraine-thegorangers-com-v1beta1-migrainerelease,mutating=true,failurePolicy=fail,sideEffects=None,groups=migraine.thegorangers.com,resources=migrainereleases,verbs=create;update,versions=v1beta1,name=mmigrainerelease-v1beta1.kb.io,admissionReviewVersions=v1

// MigraineReleaseDefaulter applies defaults to MigraineRelease objects on
// admission. Today: fills spec.source.path with "/migrations" when source is
// an image and the path is unset. Mirrors the kubebuilder default marker so
// older API clients still get the default applied server-side.
type MigraineReleaseDefaulter struct{}

var _ admission.CustomDefaulter = (*MigraineReleaseDefaulter)(nil)

// SetupWebhookWithManager registers the defaulter with the manager's webhook
// server.
func (d *MigraineReleaseDefaulter) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &migrainev1beta1.MigraineRelease{}).
		WithCustomDefaulter(d).
		Complete()
}

func (d *MigraineReleaseDefaulter) Default(_ context.Context, obj runtime.Object) error {
	mr, ok := obj.(*migrainev1beta1.MigraineRelease)
	if !ok {
		return fmt.Errorf("expected MigraineRelease, got %T", obj)
	}
	// Default Source.Path only on image-source. Skip the defaulting if
	// ConfigMapRef is also set — the validator will reject the object as
	// mutually-exclusive, and a defaulted Path on the rejected echo would
	// be misleading during debugging.
	if mr.Spec.Source.Image != "" && mr.Spec.Source.ConfigMapRef == nil && mr.Spec.Source.Path == "" {
		mr.Spec.Source.Path = "/migrations"
	}
	return nil
}
