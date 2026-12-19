# Fixtures captured from a running cluster

These are not invented shapes. They were captured from a real release running
in a real cluster, because tests built on made-up values missed defects the
cluster caught immediately — most plainly a content hash written
as bare hex, when every hash the controller actually sees carries its
algorithm (`sha256:…`) and a colon is legal in neither an object name nor a
label value.

- `migrations.tar.b64` — the payload CI puts under `migrations.tar.b64` in the
  image ConfigMap: base64 of a tar of the whole `migrations/` directory,
  version subdirectories and `changelog.yml` included.
- `hash.txt` — a `migrationsHash` as `status` records it.

Refresh them by copying from a live release rather than by editing, after
confirming the schema is non-sensitive example data (the committed fixture is
a generic `devices_inbox` table with no credentials or environment-specific
values, and is covered by the repository's Gitleaks gate).
