// Package helmstorage decodes and rewrites Helm v3 release storage Secrets.
//
// Secret.data.release is base64(base64(gzip(json))). Helm reads only this
// payload at upgrade time; there is no separate checksum to maintain.
// (Verified against helm/helm pkg/storage/driver/secrets.go — re-verify on
// every Helm major bump.)
//
// The JSON is treated as a generic map so unknown Helm fields (info, chart,
// hooks, …) survive round-trip untouched; only the `manifest` field needs
// typed access.
package helmstorage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
)

type Release struct {
	Manifest string
	raw      map[string]any
}

func Decode(b []byte) (*Release, error) {
	m, err := decodeRaw(b)
	if err != nil {
		return nil, err
	}
	mf, ok := m["manifest"]
	if !ok {
		return nil, fmt.Errorf("decode: release has no manifest field")
	}
	manifest, ok := mf.(string)
	if !ok {
		return nil, fmt.Errorf("decode: release manifest field is %T, not string", mf)
	}
	return &Release{Manifest: manifest, raw: m}, nil
}

func Encode(r *Release) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("encode: nil release")
	}
	if r.raw == nil {
		r.raw = map[string]any{}
	}
	r.raw["manifest"] = r.Manifest

	j, err := json.Marshal(r.raw)
	if err != nil {
		return nil, fmt.Errorf("marshal release json: %w", err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(j); err != nil {
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	inner := base64.StdEncoding.EncodeToString(gz.Bytes())
	outer := base64.StdEncoding.EncodeToString([]byte(inner))
	return []byte(outer), nil
}

func decodeRaw(b []byte) (map[string]any, error) {
	inner, err := base64.StdEncoding.DecodeString(string(b))
	if err != nil {
		return nil, fmt.Errorf("outer base64: %w", err)
	}
	gzBytes, err := base64.StdEncoding.DecodeString(string(inner))
	if err != nil {
		return nil, fmt.Errorf("inner base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	jb, err := io.ReadAll(gz)
	if err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("gunzip: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(jb, &m); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	return m, nil
}
