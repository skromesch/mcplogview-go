// Package hubcli is the command line of mcplogview-hub: the server, the import
// of an existing mcplogview config, and the health check of the container.
package hubcli

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/skromesch/mcplogview-go/internal/buildinfo"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

const usage = `mcplogview-hub - logs of several projects for AI agents, with sign-in, roles and a web UI

Usage:
  mcplogview-hub serve             run the hub; its settings are HUB_* environment variables
  mcplogview-hub import --group G --id P [--name N] [--key FILE]... [--secret FILE]...
                        [--known-hosts FILE] [--skip-disallowed] DIR
                                   make the new project P of the group G from the folder DIR
                                   of an mcplogview.json
  mcplogview-hub health            ask the hub on this machine whether it is up (exit code 0 or 1)
  mcplogview-hub version

import works on the data folder of the hub (HUB_DATA, default /data), also while the hub runs.
It never changes DIR. The whole import is checked first; if anything is wrong, nothing is imported.
  --group G           an existing group
  --id P              the id of the new project: a-z, 0-9 and -
  --name N            the name people see (default: the id)
  --key FILE          a private ssh key without a passphrase; repeat it for more keys. A source or
                      plugin gets the key whose file name is that of its identityFile
  --secret FILE       the token or the PEM certificate for a plugin that reads a web API; repeat it
                      for more. A plugin gets the one whose file name is that of its tokenFile or
                      caFile. A token can also be set later on the web
  --known-hosts FILE  the trusted host keys
  --skip-disallowed   leave out, and list, the sources and plugins that the hub does not allow

All settings: https://github.com/skromesch/mcplogview-go/blob/main/docs/hub.md
`

// Run executes the command line and returns the exit code of the process: 0,
// 1 for a failure and 2 for a wrong command line.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	restrictNewFiles()
	switch cmd, rest := args[0], args[1:]; cmd {
	case "serve":
		return runServe(rest, stderr)
	case "import":
		return runImport(rest, stdout, stderr)
	case "health":
		return runHealth(rest, stderr)
	case "version", "-version", "--version":
		fmt.Fprintf(stdout, "mcplogview-hub %s\n", buildinfo.String())
		return 0
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "mcplogview-hub: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

// parse reads the flags of a command that takes n other arguments. ok is false
// when the command must end with the code.
func parse(fs *flag.FlagSet, args []string, n int, stderr io.Writer) (code int, ok bool) {
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0, false
	} else if err != nil {
		return 2, false
	}
	if fs.NArg() != n {
		fmt.Fprintf(stderr, "mcplogview-hub %s: %d arguments after the options, want %d\n\n%s", fs.Name(), fs.NArg(), n, usage)
		return 2, false
	}
	return 0, true
}

func fail(stderr io.Writer, err error) int {
	fmt.Fprintln(stderr, "mcplogview-hub:", lang.Pick(lang.English, err.Error()))
	return 1
}
