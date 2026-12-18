//go:build e2e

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

package e2e

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCatalogueUnit_BuildArchiveAndHashes(t *testing.T) {
	revisions := []fixtureRevision{
		{
			Name:       "0001_create_widgets",
			VersionDir: "v1.0.0",
			UpSQL:      "CREATE TABLE widgets (id int);\n",
			DownSQL:    "DROP TABLE widgets;\n",
		},
		{
			Name:       "0002_create_gadgets",
			VersionDir: "v1.1.0",
			UpSQL:      "CREATE TABLE gadgets (id int);\n",
			DownSQL:    "-- intentional comment-only down\n",
		},
	}
	archive, err := buildCatalogueArchive("v1.1.0", revisions)
	require.NoError(t, err)

	// Same logical catalogue must produce byte-identical tar archives so the
	// operator's content hash is stable across repeated builds.
	again, err := buildCatalogueArchive("v1.1.0", revisions)
	require.NoError(t, err)
	require.Equal(t, archive, again)

	raw, err := base64.StdEncoding.DecodeString(archive)
	require.NoError(t, err)
	files := untarAll(t, raw)
	require.Contains(t, files, "changelog.yml")
	require.Contains(t, files, "v1.0.0/0001_create_widgets.up.sql")
	require.Contains(t, files, "v1.0.0/0001_create_widgets.down.sql")
	require.Contains(t, files, "v1.1.0/0002_create_gadgets.down.sql")
	require.Equal(t, "CREATE TABLE widgets (id int);\n", files["v1.0.0/0001_create_widgets.up.sql"])

	changelog := files["changelog.yml"]
	require.Contains(t, changelog, "version: v1.1.0")
	require.Contains(t, changelog, "name: 0001_create_widgets")
	require.Contains(t, changelog, "up: "+calcH2([]byte("CREATE TABLE widgets (id int);\n")))
	require.Contains(t, changelog, "down: "+calcH2([]byte("-- intentional comment-only down\n")))

	pruned, err := buildCatalogueArchive("v1.2.0", []fixtureRevision{revisions[0], {
		Name: "0003_create_sprockets", VersionDir: "v1.2.0",
		UpSQL: "CREATE TABLE sprockets (id int);\n", OmitDown: true,
	}})
	require.NoError(t, err)
	prunedRaw, err := base64.StdEncoding.DecodeString(pruned)
	require.NoError(t, err)
	prunedFiles := untarAll(t, prunedRaw)
	require.NotContains(t, prunedFiles, "v1.2.0/0003_create_sprockets.down.sql")
	_, sprocketEntry, _ := strings.Cut(prunedFiles["changelog.yml"], "  - name: 0003_create_sprockets\n")
	require.NotContains(t, sprocketEntry, "down:")

	// An invalid revision (missing version directory) must be rejected.
	_, err = buildCatalogueArchive("v1.1.0", []fixtureRevision{{Name: "0001_bad", UpSQL: "SELECT 1;"}})
	require.Error(t, err)
}

func TestCatalogueUnit_RollbackSourceAssertionIsStrict(t *testing.T) {
	logs := "time=2026-12-17T10:00:00Z level=INFO " +
		"msg=\"Rolling back migrations newer than target tag\" tag=v1.0.0 count=1\n" +
		"time=2026-12-17T10:00:01Z level=INFO " +
		"msg=\"Executing rollback migration\" name=0002_create_gadgets source=history\n" +
		"time=2026-12-17T10:00:02Z level=INFO " +
		"msg=\"Migration rolled back successfully\" name=0002_create_gadgets\n"

	require.NoError(t, assertRollbackSource(logs, "0002_create_gadgets", "history"))
	require.Error(t, assertRollbackSource(logs, "0002_create_gadgets", "snapshot"),
		"history rollback must fail if the log actually fell back to snapshot")
	require.Error(t, assertRollbackSource(logs, "0001_create_widgets", "history"),
		"missing rollback log entry must fail")

	fallback := "level=INFO msg=\"Executing rollback migration\" name=0002_create_gadgets source=snapshot\n"
	require.NoError(t, assertRollbackSource(fallback, "0002_create_gadgets", "snapshot"))
	require.Error(t, assertRollbackSource(fallback, "0002_create_gadgets", "history"))
	require.Error(t, assertRollbackSource(fallback, "0002_create_gadgets", ""), "empty expected source must fail")
}

func TestCatalogueUnit_ActiveRevisionFiltering(t *testing.T) {
	deleted := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	rows := []Revision{
		{ID: "1", Tag: "v1.0.0", Name: "0001_create_widgets"},
		{ID: "2", Tag: "v1.1.0", Name: "0002_create_gadgets", DeletedAt: &deleted},
	}
	active := activeRevisions(rows)
	require.Len(t, active, 1)
	require.Equal(t, "0001_create_widgets", active[0].Name)
	require.Equal(t, []string{"0001_create_widgets"}, activeRevisionNames(rows))
}

func TestCatalogueUnit_PostNoOpStateCheckDetectsMutation(t *testing.T) {
	deleted := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	wantTables := []string{"widgets"}
	wantRevisions := map[string]string{"0001_create_widgets": "v1.0.0"}
	intact := []Revision{{ID: "1", Tag: "v1.0.0", Name: "0001_create_widgets"}}

	require.NoError(t, checkAppliedPostgresState(
		map[string]bool{"widgets": true}, intact, wantTables, wantRevisions))

	t.Run("TableDroppedDuringNoOp", func(t *testing.T) {
		require.Error(t, checkAppliedPostgresState(map[string]bool{}, intact, wantTables, wantRevisions))
	})
	t.Run("RevisionSoftDeletedDuringNoOp", func(t *testing.T) {
		rows := []Revision{{ID: "1", Tag: "v1.0.0", Name: "0001_create_widgets", DeletedAt: &deleted}}
		require.Error(t, checkAppliedPostgresState(map[string]bool{"widgets": true}, rows, wantTables, wantRevisions))
	})
	t.Run("UnexpectedRevisionAppliedDuringNoOp", func(t *testing.T) {
		rows := append(append([]Revision(nil), intact...),
			Revision{ID: "2", Tag: "v1.1.0", Name: "0002_create_gadgets"})
		require.Error(t, checkAppliedPostgresState(map[string]bool{"widgets": true}, rows, wantTables, wantRevisions))
	})
	t.Run("RevisionTagRewrittenDuringNoOp", func(t *testing.T) {
		rows := []Revision{{ID: "1", Tag: "v1.1.0", Name: "0001_create_widgets"}}
		require.Error(t, checkAppliedPostgresState(map[string]bool{"widgets": true}, rows, wantTables, wantRevisions))
	})
}

func untarAll(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	out := make(map[string]string)
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			out[hdr.Name] = string(data)
		}
	}
	return out
}
