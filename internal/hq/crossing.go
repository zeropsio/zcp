package hq

import (
	"context"
	"fmt"
	"net/http"
)

// MayCross asks HQ whether this Mate's organisation may cross to the release loader (loader design
// section 10a): HQ keeps a switch per organisation, off by default. Any error is the caller's "not
// now": it stays on today's updater and asks again later. Sent once: a 503 is not waited out.
func (c Client) MayCross(ctx context.Context) (bool, error) {
	var answer struct {
		Cross bool `json:"cross"`
	}
	if err := c.Once().call.json(ctx, http.MethodGet, "/api/mate/crossing", c.authorization(), nil, &answer); err != nil {
		return false, fmt.Errorf("crossing switch: %w", err)
	}
	return answer.Cross, nil
}
