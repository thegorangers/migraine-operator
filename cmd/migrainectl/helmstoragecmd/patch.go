package helmstoragecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func newPatchCmd() *cobra.Command {
	var namespace string
	var replaces []string
	var dryRun bool
	c := &cobra.Command{
		Use:   "patch <release>",
		Short: "Apply literal string substitutions to a release's stored manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			reps, err := parseReplacements(replaces)
			if err != nil {
				return err
			}
			kc, err := newKubeClientFn(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			target, err := hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			if err != nil {
				return mapFinderErr(err)
			}
			res := hs.Patch(ctx, kc, *target, reps, dryRun)
			if res.Err != nil {
				return exiterr.New(4, "patch: %w", res.Err)
			}
			if !res.Changed {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "skip: already matches desired state")
				return nil
			}
			if dryRun {
				_, _ = fmt.Fprint(cmd.OutOrStdout(), res.Diff)
				return nil
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "patched %s/%s\n", target.Namespace, target.SecretName)
			return nil
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (required)")
	c.Flags().StringArrayVar(&replaces, "replace", nil, "OLD=NEW literal substitution (repeatable)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print diff without writing")
	_ = c.MarkFlagRequired("namespace")
	_ = c.MarkFlagRequired("replace")
	return c
}

func mapFinderErr(err error) error {
	var nf *hs.NotFoundError
	if errorsAsImpl(err, &nf) {
		return exiterr.New(2, "%w", err)
	}
	var ad *hs.AmbiguousDeployedError
	if errorsAsImpl(err, &ad) {
		return exiterr.New(3, "%w", err)
	}
	return exiterr.New(4, "%w", err)
}
