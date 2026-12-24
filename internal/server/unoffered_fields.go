package server

import (
	"context"
	"maps"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// leaveOutFields returns middleware that leaves the named input fields of
// each tool out of what tools/list answers, on copies. The registered tools
// still accept them.
func leaveOutFields(unoffered map[string][]string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			listed, ok := result.(*mcp.ListToolsResult)
			if len(unoffered) == 0 || method != methodListTools || err != nil || !ok || listed == nil {
				return result, err
			}
			offered := *listed
			offered.Tools = slices.Clone(listed.Tools)
			for i, tool := range offered.Tools {
				schema, ok := tool.InputSchema.(*jsonschema.Schema)
				if fields := unoffered[tool.Name]; ok && len(fields) > 0 {
					copied := *tool
					copied.InputSchema = withoutProperties(schema, fields)
					offered.Tools[i] = &copied
				}
			}
			return &offered, nil
		}
	}
}

func withoutProperties(schema *jsonschema.Schema, fields []string) *jsonschema.Schema {
	copied := *schema
	copied.Properties = maps.Clone(schema.Properties)
	for _, field := range fields {
		delete(copied.Properties, field)
	}
	copied.PropertyOrder = slices.DeleteFunc(slices.Clone(schema.PropertyOrder), func(key string) bool {
		return slices.Contains(fields, key)
	})
	return &copied
}
