package ops

import (
	"context"
	"fmt"
)

// accountLimit is a pool Zerops holds below the maximum it states. Zerops
// keeps a maxContainers set above what the account allows as it was set and
// runs the service within the account's limit (an unverified account's is
// lower), so a create refused at the service's maximum while the pool lists
// fewer containers than that maximum is the account's limit, and the full
// pool's refusal is the one place the person learns of it.
type accountLimit struct {
	granted  int   // the containers the pool holds, the most the account allows it
	verified *bool // whether the account is verified; nil when unread
}

// readAccountLimit derives the account's limit from the refusal and the
// pool's own reading (u), and reads whether the project's account is
// verified; ok is false when the pool is not held below its maximum. An
// unread verification stays unread, never counted as either.
func readAccountLimit(ctx context.Context, d LeaseDeps, u poolUsage, atMaximum bool) (accountLimit, bool) {
	if !atMaximum || !u.listed || u.max <= 0 || u.held >= u.max {
		return accountLimit{}, false
	}
	l := accountLimit{granted: u.held}
	if d.Client == nil || d.ProjectID == "" {
		return l, true
	}
	project, err := d.Client.GetProject(ctx, d.ProjectID)
	if err != nil || project.ClientID == "" {
		return l, true
	}
	if verified, err := d.Client.AccountVerified(ctx, project.ClientID); err == nil {
		l.verified = &verified
	}
	return l, true
}

func (l accountLimit) unverified() bool { return l.verified != nil && !*l.verified }

// why says what holds the pool at granted containers.
func (l accountLimit) why(pool string, maximum int) string {
	if l.unverified() {
		return fmt.Sprintf("This Zerops account is not verified yet: it allows %d containers per service until a top-up, so pool %s holds %d though its maximum is %d.", l.granted, pool, l.granted, maximum)
	}
	return fmt.Sprintf("Zerops holds pool %s at %d containers though its maximum is %d: the Zerops account's own limit.", pool, l.granted, maximum)
}

// lift says what lifts the limit.
func (l accountLimit) lift() string {
	if l.unverified() {
		return "A top-up verifies the Zerops account and lifts the limit; raising the pool's maximum will not help."
	}
	return "Zerops raises the account's limit on request; raising the pool's maximum will not help."
}
