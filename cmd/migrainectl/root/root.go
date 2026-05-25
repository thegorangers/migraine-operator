package root

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/helmstoragecmd"
)

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   "migrainectl",
		Short: "Operational CLI for migraine-operator clusters",
		Long: "migrainectl is an out-of-band administrative CLI for clusters " +
			"running migraine-operator. Today it ships a helm-storage toolkit " +
			"used to patch Helm release secrets after a CRD API-group rename.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	c.PersistentFlags().String("kubeconfig", "", "path to kubeconfig (default: $KUBECONFIG or ~/.kube/config)")
	c.PersistentFlags().String("context", "", "kubeconfig context to use")
	c.PersistentFlags().BoolP("verbose", "v", false, "verbose logging")
	c.AddCommand(helmstoragecmd.New())
	return c
}

// ContextWithSignals returns a context cancelled on SIGINT/SIGTERM.
func ContextWithSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
