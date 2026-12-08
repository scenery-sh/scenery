package main

import (
	"context"
	"io"
	"os"
)

func checkCommand(args []string) error {
	return runSceneryCheck(context.Background(), os.Stdout, args)
}

func runSceneryCheck(ctx context.Context, stdout io.Writer, args []string) error {
	return runContractCheckContext(ctx, stdout, args)
}
