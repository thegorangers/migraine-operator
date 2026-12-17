package controller

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testTarEntry struct {
	name     string
	typeflag byte
	linkname string
	body     string
}

func encodeTar(t *testing.T, entries ...testTarEntry) string {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		hdr := &tar.Header{
			Name:     entry.name,
			Typeflag: entry.typeflag,
			Linkname: entry.linkname,
			Mode:     0o600,
			Size:     int64(len(entry.body)),
		}
		if entry.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if entry.body != "" {
			_, err := tw.Write([]byte(entry.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())

	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func validTestArchive(t *testing.T) string {
	t.Helper()

	return encodeTar(t,
		testTarEntry{name: ".", typeflag: tar.TypeDir},
		testTarEntry{name: "./v0.0.1", typeflag: tar.TypeDir},
		testTarEntry{name: "./v0.0.1/0001_init.down.sql", typeflag: tar.TypeReg, body: "DROP TABLE devices;"},
		testTarEntry{name: "./changelog.yml", typeflag: tar.TypeReg, body: "version: v0.0.1\n"},
	)
}

func TestArchiveValidation(t *testing.T) {
	t.Parallel()

	valid := validTestArchive(t)
	// A corrupted tar starts with a valid ustar header and then truncates the
	// archive so reading the next header fails.
	corrupted := valid[:len(valid)-40]

	cases := []struct {
		name    string
		payload string
		wantErr string
	}{
		{
			name:    "real captured catalogue",
			payload: realMigrationsPayload(t),
		},
		{
			name:    "valid minimal catalogue",
			payload: valid,
		},
		{
			name: "absolute path",
			payload: encodeTar(t, testTarEntry{
				name: "/etc/cron.d/payload", typeflag: tar.TypeReg, body: "* * * * * root id",
			}),
			wantErr: "unsafe path",
		},
		{
			name: "parent traversal",
			payload: encodeTar(t, testTarEntry{
				name: "../escape.sql", typeflag: tar.TypeReg, body: "SELECT 1;",
			}),
			wantErr: "escapes",
		},
		{
			name: "nested traversal",
			payload: encodeTar(t, testTarEntry{
				name: "v1/../../../escape.sql", typeflag: tar.TypeReg, body: "SELECT 1;",
			}),
			wantErr: "escapes",
		},
		{
			name: "backslash traversal",
			payload: encodeTar(t, testTarEntry{
				name: `..\..\escape.sql`, typeflag: tar.TypeReg, body: "SELECT 1;",
			}),
			wantErr: "unsafe path",
		},
		{
			name: "symlink",
			payload: encodeTar(t,
				testTarEntry{name: "./v1", typeflag: tar.TypeDir},
				testTarEntry{name: "./v1/0001.down.sql", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			),
			wantErr: "unsupported type",
		},
		{
			name: "hardlink",
			payload: encodeTar(t,
				testTarEntry{name: "./v1", typeflag: tar.TypeDir},
				testTarEntry{name: "./v1/0001.down.sql", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
			),
			wantErr: "unsupported type",
		},
		{
			name: "device entry",
			payload: encodeTar(t, testTarEntry{
				name: "./v1/null", typeflag: tar.TypeChar,
			}),
			wantErr: "unsupported type",
		},
		{
			name:    "invalid base64",
			payload: "!!!not-base64!!!",
			wantErr: "base64",
		},
		{
			name:    "corrupted tar",
			payload: base64.StdEncoding.EncodeToString([]byte("this is not a tar archive at all, padded to 512 bytes")),
			wantErr: "tar",
		},
		{
			name:    "truncated tar",
			payload: corrupted,
			wantErr: "tar",
		},
		{
			name:    "empty payload",
			payload: "  \n",
			wantErr: "empty",
		},
		{
			name:    "empty tar",
			payload: encodeTar(t),
			wantErr: "no entries",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateCatalogueArchive(tc.payload)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
