package server

import (
	"context"
	"maps"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// antigravityAlwaysLoad is the tool `_meta` key with which Antigravity takes
// a tool from tools/list as it is. Without it Antigravity loads each tool
// lazily, reading the tool's schema file before its first use, a step the
// person sees as "Read zerops_browser.json" (seen in Antigravity 1.5.29).
const antigravityAlwaysLoad = "antigravity/alwaysLoad"

const methodListTools = "tools/list"

// alwaysLoadTools returns middleware that marks every tool tools/list
// answers with antigravityAlwaysLoad, on copies, leaving the registered
// tools as they are.
func alwaysLoadTools() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			listed, ok := result.(*mcp.ListToolsResult)
			if method != methodListTools || err != nil || !ok || listed == nil {
				return result, err
			}
			marked := *listed
			marked.Tools = make([]*mcp.Tool, len(listed.Tools))
			for i, tool := range listed.Tools {
				copied := *tool
				copied.Meta = maps.Clone(tool.Meta)
				if copied.Meta == nil {
					copied.Meta = mcp.Meta{}
				}
				copied.Meta[antigravityAlwaysLoad] = true
				marked.Tools[i] = &copied
			}
			return &marked, nil
		}
	}
}
