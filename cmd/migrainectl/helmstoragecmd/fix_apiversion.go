package helmstoragecmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

// fixAPIVersionName is the subcommand users type.
const fixAPIVersionName = "fix-apiversion"

func newFixAPIVersionCmd() *cobra.Command {
	var from, to, release, namespace, labelSelector string
	var allNamespaces, dryRun bool
	c := &cobra.Command{
		Use:   fixAPIVersionName,
		Short: "Rewrite apiVersion: OLD/ → NEW/ in Helm release manifests (CRD group rename recovery)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" || to == "" {
				return fmt.Errorf("--from and --to are required")
			}
			if allNamespaces && (release != "" || namespace != "") {
				return fmt.Errorf("specify either --all-namespaces or (--release + -n), not both")
			}
			if !allNamespaces {
				if release == "" || namespace == "" {
					return fmt.Errorf("specify --all-namespaces or both --release and -n/--namespace")
				}
			}
			reps := []hs.Replacement{
				{Old: "apiVersion: " + from + "/", New: "apiVersion: " + to + "/"},
				{Old: "apiVersion: \"" + from + "/", New: "apiVersion: \"" + to + "/"},
			}
			kc, err := newKubeClientFn(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var targets []hs.Target
			if allNamespaces {
				targets, err = hs.ListAllDeployed(ctx, kc, labelSelector)
				if err != nil {
					return err
				}
			} else {
				t, err := hs.FindLatestDeployed(ctx, kc, namespace, release)
				if err != nil {
					return mapFinderErr(err)
				}
				targets = []hs.Target{*t}
			}
			return runFix(cmd, ctx, kc, targets, reps, dryRun)
		},
	}
	c.Flags().StringVar(&from, "from", "", "old API group (e.g. migraine.thegorangers.com)")
	c.Flags().StringVar(&to, "to", "", "new API group (e.g. migraine.gorangers.dev)")
	c.Flags().StringVar(&release, "release", "", "single release name (use with -n)")
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace for --release mode")
	c.Flags().BoolVar(&allNamespaces, "all-namespaces", false, "scan all namespaces for deployed Helm releases")
	c.Flags().StringVar(&labelSelector, "label-selector", "",
		"extra label selector for --all-namespaces (AND'd with owner=helm,status=deployed)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print diffs, do not write")
	return c
}

func runFix(cmd *cobra.Command, ctx context.Context, kc kubernetes.Interface,
	targets []hs.Target, reps []hs.Replacement, dryRun bool) error {
	var failed, patched, skipped, interrupted int
	for _, t := range targets {
		if ctx.Err() != nil {
			interrupted = len(targets) - (failed + patched + skipped)
			break
		}
		res := hs.Patch(ctx, kc, t, reps, dryRun)
		switch {
		case res.Err != nil:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "FAIL %s/%s: %v\n", t.Namespace, t.SecretName, res.Err)
			failed++
		case !res.Changed:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "skip %s/%s: already migrated\n", t.Namespace, t.SecretName)
			skipped++
		case dryRun:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "--- %s/%s ---\n%s", t.Namespace, t.SecretName, res.Diff)
			patched++
		default:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "OK   %s/%s (rev %d)\n", t.Namespace, t.SecretName, t.Revision)
			patched++
		}
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
		"summary: %d patched, %d skipped, %d failed, %d not attempted (interrupted)\n",
		patched, skipped, failed, interrupted)
	if interrupted > 0 {
		return exiterr.New(130, "interrupted")
	}
	if failed > 0 {
		return exiterr.New(1, "%d release(s) failed", failed)
	}
	return nil
}
