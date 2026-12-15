package platform

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform/watch"
)

// Pushes implements Client: the project's streams (watch.ProjectStreams) of
// the org the client works in, under the client's key.
func (z *ZeropsClient) Pushes(ctx context.Context) (<-chan struct{}, error) {
	if _, err := z.OrgID(ctx); err != nil {
		return nil, fmt.Errorf("read the organization of the pushes: %w", err)
	}
	return watch.ProjectPushes(z.apiHost, z.key, z.CurrentOrg, watch.WaitFallback)(ctx), nil
}

// CurrentOrg is the org owning the client's project read now, the client
// bound to it, so a project that moved to another org (a pool item claimed by
// its owner) is followed in the org that owns it, by the pushes and by every
// clientId-filtered read after them; a client bound to no project answers its
// org (OrgID). A read Zerops refuses is watch.Refused.
func (z *ZeropsClient) CurrentOrg(ctx context.Context) (string, error) {
	z.mu.Lock()
	projectID := z.projectID
	z.mu.Unlock()
	if projectID == "" {
		return z.OrgID(ctx)
	}
	project, err := z.GetProject(ctx, projectID)
	if err != nil {
		return "", refusedRead(err)
	}
	z.BindProject(projectID, project.ClientID)
	return project.ClientID, nil
}

// ProjectOrg is watch.OrgOf of projectID read under the key that key answers at
// each read: a keeper that outlives a key's replacement or its project's
// move to another org subscribes in the org the project is in now.
func ProjectOrg(apiHost string, key func() string, projectID string) watch.OrgOf {
	return func(ctx context.Context) (string, error) {
		z, err := NewKeyedZeropsClient(key, apiHost)
		if err != nil {
			return "", err
		}
		project, err := z.GetProject(ctx, projectID)
		if err != nil {
			return "", refusedRead(err)
		}
		return project.ClientID, nil
	}
}

// refusedRead is err as watch.Refused when Zerops refused the read (a revoked
// key, a project gone): asking again in seconds only repeats the answer.
func refusedRead(err error) error {
	var pe *PlatformError
	if errors.As(err, &pe) && pe.APICode != "" && !IsTransient(err) {
		return watch.Refused(err)
	}
	return err
}

// Pushes implements ProjectAdminClient: the streams of the org the launch
// key was resolved to, which hold the production project's.
func (p *projectAdminClient) Pushes(ctx context.Context) (<-chan struct{}, error) {
	return watch.ProjectPushes(p.zerops.apiHost, p.zerops.key, watch.FixedOrg(p.clientID), watch.WaitFallback)(ctx), nil
}
