package main

import (
	"context"
	"os"
	"strings"

	"scenery.sh/internal/lsp"
)

type lspOptions struct {
	AppRoot string
}

func parseLSPArgs(args []string) (lspOptions, error) {
	var opts lspOptions
	flags := newCLIFlagSet("lsp")
	flags.StringVar(&opts.AppRoot, "app-root", "", "Application root directory")
	positional, err := parseCLIFlags(flags, args)
	if err != nil {
		return opts, err
	}
	if len(positional) > 0 {
		return opts, usageErrorf("unexpected argument %q", positional[0])
	}
	opts.AppRoot = strings.TrimSpace(opts.AppRoot)
	return opts, nil
}

func lspCommand(args []string) error {
	opts, err := parseLSPArgs(args)
	if err != nil {
		return err
	}
	server := lsp.NewServer(opts.AppRoot)
	return server.Serve(context.Background(), os.Stdin, os.Stdout)
}
