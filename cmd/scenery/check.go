package main

import (
	"context"
	"io"
	"os"
)

func checkCommandWithTelemetry(args []string, telemetry *cliTelemetryInvocation) error {
	return runSceneryCheck(withCheckTelemetry(context.Background(), telemetry), os.Stdout, args)
}

func runSceneryCheck(ctx context.Context, stdout io.Writer, args []string) error {
	return runContractCheckContext(ctx, stdout, args)
}
