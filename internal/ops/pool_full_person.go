package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// LeasePoolFullError carries the pool reading behind a refused acquire.
// The platform error addresses an agent; PersonWords addresses the crew editor.
type LeasePoolFullError struct {
	*platform.PlatformError
	pool      string
	usage     poolUsage
	cause     string
	atMaximum bool
	// limit is the account's own limit holding the pool below its maximum,
	// when capped (readAccountLimit).
	limit  accountLimit
	capped bool
}

func (e *LeasePoolFullError) Unwrap() error { return e.PlatformError }

// PersonWords returns the two sentences or sentence pairs the Mate joins at Apply.
func (e *LeasePoolFullError) PersonWords() (message, suggestion string) {
	return e.words(false)
}

func (e *LeasePoolFullError) words(agent bool) (message, suggestion string) {
	u := e.usage
	message = "The pool " + e.pool + " is full"
	if e.cause != "" && !e.atMaximum {
		message = "The pool " + e.pool + " has no free container"
	}
	if u.listed {
		switch {
		case u.max == 1 && u.leased == 1:
			message += ": its only container is taken"
		case u.max > 0 && u.leased == u.max:
			message += fmt.Sprintf(": all %d of its %d containers are taken", u.leased, u.max)
		case u.max > 0:
			message += fmt.Sprintf(": %s (maximum %d)", takenContainers(u.leased), u.max)
		default:
			message += ": " + takenContainers(u.leased)
		}
	}
	if places := u.personPlaces(e.pool); len(places) > 0 {
		if !u.listed {
			message += " — this Mate last recorded "
		} else {
			message += " — "
		}
		message += strings.Join(places, ", ")
	}
	message += "."
	if e.cause != "" && !e.atMaximum {
		message += fmt.Sprintf(" Zerops could not add a container: “%s”.", e.cause)
	}
	if e.capped {
		message += " " + e.limit.why(e.pool, u.max)
	}

	candidate, canRelease := u.safeReleaseCandidate()
	var agentSuggestion string
	switch {
	case canRelease:
		name := u.nameWork(candidate)
		suggestion = "You can ask your Mate to release the copy for " + name + " if you no longer need it."
		agentSuggestion = fmt.Sprintf("Offer to release the copy for %s. With the person's agreement, use %s.", name, leaseReleaseCallOf(candidate.Alias, candidate.Branch))
	case u.read && len(u.yours) > 0:
		suggestion = "Keep the work in its copy. Save and push any changes before asking your Mate to release a copy you no longer need."
		agentSuggestion = "Tell the person what the checkout check found. Keep each copy until you can confirm its work is saved and pushed and the person agrees to release it."
	case len(u.yours) > 0:
		suggestion = "Ask your Mate to check the work in a copy before requesting its release."
		agentSuggestion = "Check the work in your copies with zerops_lease action=status. Ask the person before releasing a copy."
	case len(u.crew) > 0:
		suggestion = "The crew can return its places when it has finished its work."
		agentSuggestion = "Tell the person the crew can return its places after finishing its work."
	case u.otherHolders() > 0:
		suggestion = "Ask one of the holders to free a container."
		agentSuggestion = "Tell the person a holder needs to free a container."
	case len(u.stuck) > 0:
		suggestion = "Check the affected containers in Zerops."
		agentSuggestion = "Check the affected containers with zerops_lease action=status and tell the person which still take a place."
	default:
		suggestion = "Check who holds the containers in Zerops and ask a holder to free one."
		agentSuggestion = "Use zerops_lease action=status to check who is holding containers, then tell the person a holder must free one."
	}
	if agent {
		suggestion = agentSuggestion
		if held := u.heldByIgnored(); held != "" {
			suggestion += " " + held + "."
		}
	}
	switch {
	case e.capped:
		suggestion += " " + e.limit.lift()
	case u.max >= devsup.PoolContainerCeiling:
		suggestion += fmt.Sprintf(" Raising the pool's maximum will not help: %d is the most a pool holds.", devsup.PoolContainerCeiling)
	case e.atMaximum && u.max > 0:
		if agent {
			suggestion += " Tell the person they can also"
		} else {
			suggestion += " Or"
		}
		suggestion += fmt.Sprintf(" raise the pool's maximum containers in Zerops (up to %d). Each new container needs its preview port declared in the pool's run.ports first.", devsup.PoolContainerCeiling)
	}
	return message, suggestion
}

// heldByIgnored says how the agent frees the copies that files git ignores
// keep, "" where none is.
func (u poolUsage) heldByIgnored() string {
	if !slices.ContainsFunc(u.yours, func(v LeaseView) bool { return v.Unsaved != nil && v.Unsaved.Ignored > 0 }) {
		return ""
	}
	return "Look yourself at each file git ignores that keeps a copy: " + topology.IgnoredWaysOut + ". " + topology.KeepOut("<alias>") + ". A copy of a merged change that holds nothing more goes at the next acquire"
}

func takenContainers(n int) string {
	if n == 1 {
		return "1 container is taken"
	}
	return fmt.Sprintf("%d containers are taken", n)
}

func (u poolUsage) personPlaces(pool string) []string {
	var places []string
	conversations := make([]string, 0, len(u.yours))
	for _, v := range u.yours {
		name := u.nameWork(v)
		if u.read {
			name += " (" + personActivity(v, u.now) + ")"
		}
		if v.Unverified {
			name += " (last recorded)"
		}
		conversations = append(conversations, name)
	}
	if len(conversations) > 0 {
		places = append(places, joinAnd(conversations)+" by this Mate's conversations")
	}
	if len(u.crew) > 0 {
		crew := " by this Mate's crew"
		if len(conversations) > 0 {
			crew = " by its crew"
		}
		names := make([]string, 0, len(u.crew))
		for _, v := range u.crew {
			name := u.nameWork(v)
			if v.Unverified {
				name += " (last recorded)"
			}
			names = append(names, name)
		}
		places = append(places, joinAnd(names)+crew)
	}
	if others := u.otherHolders(); others > 0 {
		places = append(places, fmt.Sprintf("%d by someone else", others))
	}
	for _, c := range u.stuck {
		state := "failed: it still takes a place"
		if c.LockState == swarmLockDeleting {
			state = "being removed: try again in about half a minute"
		}
		places = append(places, leases.Alias(pool, c.Number)+" ("+state+")")
	}
	return places
}

func (u poolUsage) nameWork(v LeaseView) string {
	return cmp.Or(u.work[v.Alias], v.Branch, v.Alias)
}

// Use the last report from HQ only to name records for its own application.
// The pool observation and the release guard own reservation and work facts.
// A record HQ's read cannot name keeps its branch as its name.
func poolWorkNames(d LeaseDeps, records []leases.Record) map[string]string {
	if d.StartSource.State == nil || len(records) == 0 {
		return nil
	}
	read := d.StartSource.State()
	app, appErr := read.App()
	out := make(map[string]string, len(records))
	for _, r := range records {
		if crew := r.Crew(); crew != "" {
			out[r.Alias()] = crew + "'s crew copy"
			continue
		}
		if r.HQ == nil || appErr != nil || app == nil || *app != r.HQ.AppID {
			continue
		}
		if change, err := read.ChangeOn(r.HQ.Repo, r.Branch); err == nil && change != nil {
			kind := "Change"
			if change.State == hq.ChangeOpen && change.Standing.Draft != nil {
				kind = "Draft"
			}
			name := fmt.Sprintf("%s #%d", kind, change.Number)
			if change.Title != "" {
				name += " “" + change.Title + "”"
			}
			out[r.Alias()] = name
		}
	}
	return out
}

func personActivity(v LeaseView, now time.Time) string {
	l := livenessOf(v)
	var when string
	switch {
	case l.last.IsZero():
		when = "activity unknown"
	case l.inUse:
		when = "in use now"
	case !l.previewSeen:
		when = "last checkout change " + agoText(now.Sub(l.last)) + " ago, preview activity unknown"
	default:
		when = "idle " + agoText(now.Sub(l.last))
	}
	if v.Unsaved == nil {
		return when + ", unsaved work unknown"
	}
	var counts []string
	if n := v.Unsaved.ChangedFiles(); n > 0 {
		counts = append(counts, countedWork(n, "uncommitted or untracked file"))
	}
	if n := v.Unsaved.Commits(); n > 0 {
		counts = append(counts, countedWork(n, "unpushed commit"))
	}
	return when + ", " + briefUnsaved(joinAnd(counts), v.Unsaved)
}

func countedWork(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}
