// Command mock-mcp is a small stdio MCP server for tests and examples.
//
// Add it to Trellis with:
//
//	trellis mcp add mock --command <path-to-mock-mcp>
package main

import (
	"fmt"
	"os"

	"github.com/verkstaddev/trellis/internal/mcp/mockserver"
)

func main() {
	if err := mockserver.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mock-mcp:", err)
		os.Exit(1)
	}
}
