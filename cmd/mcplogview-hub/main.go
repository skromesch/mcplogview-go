// Command mcplogview-hub serves the logs of several projects to AI agents,
// with company sign-in, roles and a web UI. See docs/hub.md.
package main

import (
	"os"

	"github.com/skromesch/mcplogview-go/internal/hub/hubcli"
)

func main() {
	os.Exit(hubcli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
