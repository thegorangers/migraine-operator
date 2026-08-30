package helmstorage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// helmEncode reproduces what Helm writes into Secret.data.release, so fixtures
// are buildable without a real cluster.
func helmEncode(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	j, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(j); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	inner := base64.StdEncoding.EncodeToString(gz.Bytes())
	outer := base64.StdEncoding.EncodeToString([]byte(inner))
	return []byte(outer)
}

func TestDecodeEncodeRoundTrip(t *testing.T) {
	manifest := "apiVersion: migraine.thegorangers.com/v1alpha1\nkind: MigraineRelease\n"
	raw := helmEncode(t, map[string]any{
		"name":      "payments-service",
		"namespace": "payments-service",
		"version":   42,
		"manifest":  manifest,
	})

	r, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if r.Manifest != manifest {
		t.Errorf("Manifest mismatch: got %q want %q", r.Manifest, manifest)
	}

	re, err := Encode(r)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r2, err := Decode(re)
	if err != nil {
		t.Fatalf("Decode after Encode: %v", err)
	}
	if r2.Manifest != manifest {
		t.Errorf("round-trip manifest mismatch: got %q want %q", r2.Manifest, manifest)
	}
}

func TestDecodePreservesUnknownFields(t *testing.T) {
	raw := helmEncode(t, map[string]any{
		"name":     "x",
		"manifest": "m",
		"info":     map[string]any{"status": "deployed"},
		"chart":    map[string]any{"metadata": map[string]any{"name": "foo"}},
	})
	r, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	re, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := decodeRaw(re)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r2["info"]; !ok {
		t.Error("info dropped during round-trip")
	}
	if _, ok := r2["chart"]; !ok {
		t.Error("chart dropped during round-trip")
	}
}

func TestEncodeNilReleaseErrors(t *testing.T) {
	if _, err := Encode(nil); err == nil {
		t.Fatal("expected error on nil release")
	}
}

func TestDecodeMissingManifestErrors(t *testing.T) {
	raw := helmEncode(t, map[string]any{"name": "foo"}) // no manifest
	if _, err := Decode(raw); err == nil {
		t.Fatal("expected error when manifest absent")
	}
}

func TestDecodeWrongTypeManifestErrors(t *testing.T) {
	raw := helmEncode(t, map[string]any{"manifest": 42})
	if _, err := Decode(raw); err == nil {
		t.Fatal("expected error when manifest is not a string")
	}
}

func TestDecodeLargeManifest(t *testing.T) {
	// 500KB manifest — verifies gzip+base64 paths handle realistic Helm payloads.
	big := strings.Repeat("apiVersion: v1\nkind: ConfigMap\n---\n", 14000)
	raw := helmEncode(t, map[string]any{"manifest": big})
	r, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if r.Manifest != big {
		t.Errorf("large manifest mismatch: got %d bytes want %d", len(r.Manifest), len(big))
	}
}
