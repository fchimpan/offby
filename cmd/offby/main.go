package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/fchimpan/offby/internal/cli"
)

//offby:skip
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		code := cli.ExitCode(err)
		if code != 1 {
			fmt.Fprintf(os.Stderr, "offby: %v\n", err)
		}
		os.Exit(code)
	}
}
