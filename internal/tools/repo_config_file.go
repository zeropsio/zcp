package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// namingRepoConfigFile makes a guidance tool's texts name the repo's config
// file as the latest repo read recorded it (attachPartsSignal). Guidance is
// written against one generic name, and an agent told a name its repo does not
// use renames the file. The typed output stays nil, as every tool's does
// (TestNoStructuredContentOnToolResults).
func namingRepoConfigFile[In any](engine *workflow.Engine, handler mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		result, _, err := handler(ctx, req, input)
		file := engine.RepoConfigFile()
		if result == nil || file == "" {
			return result, nil, err
		}
		for _, c := range result.Content {
			if text, ok := c.(*mcp.TextContent); ok {
				text.Text = ops.NameRepoConfigFile(text.Text, file)
			}
		}
		return result, nil, err
	}
}

// nameYamlBakedSource tags each yaml-baked env var of a discover result as
// coming from the repo's config file as the repo names it ("" leaves the
// tag as it is). Only the tag is renamed: env values are the platform's
// data and stay as read.
func nameYamlBakedSource(result *ops.DiscoverResult, file string) {
	for _, svc := range result.Services {
		for _, env := range svc.Envs {
			if env["source"] == string(ops.EnvLayerYamlBaked) {
				env["source"] = ops.NameRepoConfigFile(string(ops.EnvLayerYamlBaked), file)
			}
		}
	}
}
