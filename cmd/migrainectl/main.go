package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
	"github.com/thegorangers/migraine-operator/cmd/migrainectl/root"
)

func main() {
	ctx, cancel := root.ContextWithSignals()
	defer cancel()

	cmd := root.New()
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var x *exiterr.Err
		if errors.As(err, &x) {
			os.Exit(x.Code)
		}
		os.Exit(1)
	}
}
