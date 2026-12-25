// Command goctx runs the Go context-mode core as a minimal MCP stdio server.
// It is used for parity checks against the official JS server and for manual
// inspection; inside PiG the extension is built from the root package.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/linuxwff789/context-mode-go/internal/core"
)

func main() {
	mcpMode := flag.Bool("mcp", true, "serve MCP on stdio (default)")
	version := flag.Bool("version", false, "print version and exit")
	agent := flag.String("agent", "pi", "agent id recorded in events")
	session := flag.String("session", "mcp", "session id")
	cwd := flag.String("cwd", "", "working directory (default: current directory)")
	flag.Parse()
	if *version {
		fmt.Println(core.Version)
		return
	}
	_ = mcpMode
	c := &core.Core{}
	if err := c.ServeMCP(os.Stdin, os.Stdout, *cwd, *agent, *session); err != nil {
		fmt.Fprintln(os.Stderr, "goctx:", err)
		os.Exit(1)
	}
}
