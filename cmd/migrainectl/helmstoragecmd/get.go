package helmstoragecmd

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

// manifestKey is both the --output selector and the key it prints under.
const manifestKey = "manifest"

func newGetCmd() *cobra.Command {
	var namespace, output string
	var revision int32
	c := &cobra.Command{
		Use:   "get <release>",
		Short: "Decode a Helm release storage Secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kc, err := newKubeClientFn(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var target *hs.Target
			if revision > 0 {
				target, err = hs.FindByRevision(ctx, kc, namespace, args[0], revision)
			} else {
				target, err = hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			}
			if err != nil {
				return mapFinderErr(err)
			}
			sec, err := kc.CoreV1().Secrets(target.Namespace).Get(ctx, target.SecretName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			raw, ok := sec.Data["release"]
			if !ok {
				return exiterr.New(4, "secret %s/%s has no release payload", target.Namespace, target.SecretName)
			}
			rel, err := hs.Decode(raw)
			if err != nil {
				return err
			}
			switch output {
			case manifestKey:
				_, _ = fmt.Fprint(cmd.OutOrStdout(), rel.Manifest)
			case "yaml":
				b, _ := yaml.Marshal(map[string]any{manifestKey: rel.Manifest})
				_, _ = cmd.OutOrStdout().Write(b)
			default: // json
				b, _ := json.MarshalIndent(map[string]any{manifestKey: rel.Manifest}, "", "  ")
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			}
			return nil
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (required)")
	c.Flags().StringVarP(&output, "output", "o", "json", "output: json|yaml|manifest")
	c.Flags().Int32Var(&revision, "revision", 0, "specific revision (default: latest deployed)")
	_ = c.MarkFlagRequired("namespace")
	return c
}
