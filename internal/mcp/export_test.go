package mcp

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrorResultForTest exposes the internal error mapping to the external
// mcp_test package, which tests the adapter through its public surface.
func ErrorResultForTest(err error) *mcp.CallToolResult { return errResult(err) }
