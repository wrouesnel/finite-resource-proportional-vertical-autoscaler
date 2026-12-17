package main

import (
	"context"
	"os"

	"github.com/wrouesnel/ctxstdio"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/entrypoints/frpva"
)

// exit ends the process. A test replaces it to run main without ending the test.
//
//nolint:gochecknoglobals
var exit = os.Exit

func main() {
	// The real entry point is in the entrypoint package, which allows for efficient test integration.
	// Do not add more code to this file.
	exit(frpva.Entrypoint(ctxstdio.Set(context.Background(), os.Stdout, os.Stderr, os.Stdin), os.Args[1:]))
}
