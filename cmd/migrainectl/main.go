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
		if x, ok := errors.AsType[*exiterr.Err](err); ok {
			os.Exit(x.Code)
		}
		os.Exit(1)
	}
}
