package helmstoragecmd

import "github.com/spf13/cobra"

// commandName is the subcommand users type.
const commandName = "helm-storage"

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   commandName,
		Short: "Inspect and patch Helm v3 release storage Secrets",
		Long: `Helm stores each release's last-applied manifest in a Secret of name
sh.helm.release.v1.<release>.v<rev>. After a CRD API-group rename the stored
manifest still references the old group, breaking subsequent helm upgrades.
These subcommands let you inspect and rewrite that storage.

WARNING: --dry-run prints manifest diffs to stdout. Helm manifests can embed
Secret resources with base64 payload. Redirect to a restricted-permission
file when running against charts with sensitive Secrets.`,
	}
	// Subcommands added by Tasks 8-10.
	c.AddCommand(newGetCmd())
	c.AddCommand(newPatchCmd())
	c.AddCommand(newFixAPIVersionCmd())
	return c
}
