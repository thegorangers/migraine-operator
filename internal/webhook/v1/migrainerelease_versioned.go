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

package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/conversion"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	v1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	v1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

const (
	mutateMigraineReleasePath   = "/mutate-migraine-gorangers-dev-v1-migrainerelease"
	validateMigraineReleasePath = "/validate-migraine-gorangers-dev-v1-migrainerelease"
)

// registerVersionedAdmissionWebhooks serves every served MigraineRelease
// version (v1, v1alpha1, v1beta1) on the v1 webhook paths. When the validating
// or mutating rule lists the spoke versions, the API server sends the object
// in the version the client requested rather than pre-converting it to the v1
// storage hub; controller-runtime's typed decoder then rejects a v1alpha1 or
// v1beta1 payload with "unable to decode ... into *v1.MigraineRelease".
//
// Decoding into the requested spoke, converting through the v1 hub, and
// converting the defaulted object back before computing the JSON patch keeps
// admission identical across all served versions. Registering these paths
// before the builder runs makes the builder skip its single-version handlers
// while still registering the /convert endpoint.
func registerVersionedAdmissionWebhooks(mgr ctrl.Manager) {
	scheme := mgr.GetScheme()
	defaulter := &MigraineReleaseCustomDefaulter{}
	validator := &MigraineReleaseCustomValidator{}

	mgr.GetWebhookServer().Register(mutateMigraineReleasePath, &admission.Webhook{
		Handler: admission.HandlerFunc(func(ctx context.Context, req admission.Request) admission.Response {
			return handleVersionedDefault(ctx, scheme, defaulter, req)
		}),
	})
	mgr.GetWebhookServer().Register(validateMigraineReleasePath, &admission.Webhook{
		Handler: admission.HandlerFunc(func(ctx context.Context, req admission.Request) admission.Response {
			return handleVersionedValidate(ctx, scheme, validator, req)
		}),
	})
}

func decodeServedHub(scheme *runtime.Scheme, raw []byte) (*migrainev1.MigraineRelease, schema.GroupVersionKind, error) {
	obj, gvkPtr, err := serializer.NewCodecFactory(scheme).UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return nil, schema.GroupVersionKind{}, err
	}
	gvk := *gvkPtr
	hub := &migrainev1.MigraineRelease{}
	switch o := obj.(type) {
	case *migrainev1.MigraineRelease:
		hub = o.DeepCopy()
	case conversion.Convertible:
		if err := o.ConvertTo(hub); err != nil {
			return nil, schema.GroupVersionKind{}, fmt.Errorf("convert %s to v1 hub: %w", gvk.String(), err)
		}
	default:
		return nil, schema.GroupVersionKind{}, fmt.Errorf("unexpected object type %T for MigraineRelease webhook", obj)
	}
	return hub, gvk, nil
}

func encodeHubForVersion(hub *migrainev1.MigraineRelease, gvk schema.GroupVersionKind) ([]byte, error) {
	var out runtime.Object = hub
	if gvk.Version != migrainev1.GroupVersion.Version {
		spoke, err := newSpokeForVersion(gvk.Version)
		if err != nil {
			return nil, err
		}
		if err := spoke.ConvertFrom(hub); err != nil {
			return nil, fmt.Errorf("convert v1 hub to %s: %w", gvk.String(), err)
		}
		out = spoke
	}
	return json.Marshal(out)
}

func newSpokeForVersion(version string) (conversion.Convertible, error) {
	switch version {
	case "v1alpha1":
		return &v1alpha1.MigraineRelease{}, nil
	case "v1beta1":
		return &v1beta1.MigraineRelease{}, nil
	default:
		return nil, fmt.Errorf("unsupported MigraineRelease version %q", version)
	}
}

func handleVersionedDefault(
	ctx context.Context, scheme *runtime.Scheme, defaulter *MigraineReleaseCustomDefaulter, req admission.Request,
) admission.Response {
	if req.Operation == admissionv1.Delete {
		return admission.Allowed("")
	}
	hub, gvk, err := decodeServedHub(scheme, req.Object.Raw)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	before := hub.DeepCopy()
	if err := defaulter.Default(ctx, hub); err != nil {
		return admission.Denied(err.Error())
	}
	if equality.Semantic.DeepEqual(before.Spec, hub.Spec) {
		return admission.Allowed("")
	}
	marshalled, err := encodeHubForVersion(hub, gvk)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshalled)
}

func handleVersionedValidate(
	ctx context.Context, scheme *runtime.Scheme, validator *MigraineReleaseCustomValidator, req admission.Request,
) admission.Response {
	hub, _, err := decodeServedHub(scheme, req.Object.Raw)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	switch req.Operation {
	case admissionv1.Delete:
		_, err = validator.ValidateDelete(ctx, hub)
	case admissionv1.Update:
		var oldHub *migrainev1.MigraineRelease
		oldHub, _, err = decodeServedHub(scheme, req.OldObject.Raw)
		if err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		_, err = validator.ValidateUpdate(ctx, oldHub, hub)
	default:
		_, err = validator.ValidateCreate(ctx, hub)
	}
	if err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}
