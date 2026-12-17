// Command openrpcgen writes the daemon API's schema, generated from the Go
// types in internal/api. make generate runs it.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/jwstover/tend/internal/api"
)

func main() {
	out := flag.String("o", "internal/api/openrpc.json", "file to write")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "openrpcgen:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	b, err := api.OpenRPC()
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, b, 0o644); err != nil {
		return fmt.Errorf("writing the schema: %w", err)
	}
	return nil
}
