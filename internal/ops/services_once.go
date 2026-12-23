package ops

import (
	"context"
	"slices"
	"sync"

	"github.com/zeropsio/zcp/internal/platform"
)

// ServicesOnce is client for one tool call that changes no service: the
// project's service list is read once, and every step of the call that asks
// for it again gets that read — steps asking at once wait for the one read
// under way. A read that failed is not kept. A call that creates, deletes or
// deploys a service keeps the client itself.
func ServicesOnce(client platform.Client) platform.Client {
	if client == nil {
		return nil
	}
	return &servicesOnce{Client: client, read: map[string][]platform.ServiceStack{}}
}

type servicesOnce struct {
	platform.Client

	mu   sync.Mutex
	read map[string][]platform.ServiceStack
}

// ListServicesDirect answers a copy of the list, so no step's change of its
// own list reaches another's.
func (c *servicesOnce) ListServicesDirect(ctx context.Context, projectID string) ([]platform.ServiceStack, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	services, done := c.read[projectID]
	if !done {
		var err error
		if services, err = c.Client.ListServicesDirect(ctx, projectID); err != nil {
			return nil, err
		}
		c.read[projectID] = services
	}
	return slices.Clone(services), nil
}
