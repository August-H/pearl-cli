// The Rust frontend embeds this private helper for the existing worker,
// provider integrations, and attested updater.
package main

import (
	"os"

	"github.com/August-H/pearl-cli/cli"
)

func main() {
	if len(os.Args) < 3 {
		os.Exit(2)
	}
	os.Exit(cli.RunEngine(os.Args[1], os.Args[2:]))
}
