// Command toolbox-shell is the cross-snap terminal client for toolboxd.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/canonical/distrobox-snap/internal/client"
)

func defaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "toolbox.sock")
	}
	return ""
}

func main() {
	socketPath := flag.String("socket", defaultSocketPath(), "Unix socket path (default $XDG_RUNTIME_DIR/toolbox.sock)")
	flag.Parse()
	if *socketPath == "" {
		fmt.Fprintln(os.Stderr, "toolbox-shell: no socket path and XDG_RUNTIME_DIR is unset")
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
