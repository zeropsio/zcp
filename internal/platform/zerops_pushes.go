package platform

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform/watch"
)

// Pushes implements Client: the project's streams (watch.ProjectStreams) of
// the org the client works in, under the client's key.
func (z *ZeropsClient) Pushes(ctx context.Context) (<-chan struct{}, error) {
	orgID, err := z.OrgID(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the organization of the pushes: %w", err)
	}
	return z.pushesOf(ctx, orgID), nil
}

func (z *ZeropsClient) pushesOf(ctx context.Context, clientID string) <-chan struct{} {
	return watch.ProjectPushes(z.apiHost, z.key, clientID)(ctx)
}

// Pushes implements ProjectAdminClient: the streams of the org the launch
// key was resolved to, which hold the production project's.
func (p *projectAdminClient) Pushes(ctx context.Context) (<-chan struct{}, error) {
	return p.zerops.pushesOf(ctx, p.clientID), nil
}
