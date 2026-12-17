// Command toolbox-shell is the cross-snap terminal client for toolboxd.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/canonical/distrobox-snap/internal/client"
	"github.com/canonical/distrobox-snap/internal/socketpath"
)

func defaultSocketPathFor(execPath, argv0, xdgRuntimeDir string, uid int) string {
	return socketpath.Resolve(execPath, argv0, xdgRuntimeDir, uid)
}

func defaultSocketPath() string {
	execPath, _ := os.Executable()
	return defaultSocketPathFor(execPath, os.Args[0], os.Getenv("XDG_RUNTIME_DIR"), os.Getuid())
}

func main() {
	socketPath := flag.String("socket", defaultSocketPath(), "Unix socket path (default: /run/user/<uid>/snap.<slot-instance>/toolbox.sock when run from /snap/<slot-instance>/{current,<revision>}/bin/toolbox-shell, else $XDG_RUNTIME_DIR/toolbox.sock)")
	flag.Parse()
	if *socketPath == "" {
		fmt.Fprintln(os.Stderr, "toolbox-shell: no socket path: cannot derive snap slot socket and XDG_RUNTIME_DIR is unset")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "toolbox-shell: unexpected positional arguments")
		os.Exit(2)
	}
	code, err := client.Run(context.Background(), client.Config{SocketPath: *socketPath})
	if err != nil {
		fmt.Fprintf(os.Stderr, "toolbox-shell: %v\n", err)
	}
	if code < 0 || code > 255 {
		code = 255
	}
	os.Exit(code)
}
