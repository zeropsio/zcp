package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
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

// PersonWords is what a crew's card says of the full pool: who has the copies
// and what frees one. The agent's words (words) carry the aliases, each copy's
// activity and unsaved work, and the tools.
func (e *LeasePoolFullError) PersonWords() (message, suggestion string) {
	u := e.usage
	holders := u.personHolders()
	switch {
	case !u.listed:
		message = "No copy is free"
		if holders != "" {
			message += ". As this Mate last recorded, " + holders
			holders = ""
		}
	case u.max == 1 && u.leased == 1:
		message = "The only copy is taken"
	case u.max > 0 && u.leased == u.max:
		message = fmt.Sprintf("All %d copies are taken", u.leased)
	case u.max > 0:
		message = fmt.Sprintf("No copy is free: %d of %d are taken", u.leased, u.max)
	default:
		message = fmt.Sprintf("No copy is free: %d are taken", u.leased)
	}
	if holders != "" {
		message += ": " + holders
	}
	message += "."
	if e.cause != "" && !e.atMaximum {
		message += fmt.Sprintf(" Zerops could not add another: “%s”.", e.cause)
	}
	if e.capped {
		message += " " + e.limit.why(e.pool, u.max)
	}

	room := !e.capped && e.atMaximum && u.max > 0 && u.max < devsup.PoolContainerCeiling
	more := fmt.Sprintf("make room for more (up to %d)", devsup.PoolContainerCeiling)
	candidate, canRelease := u.safeReleaseCandidate()
	switch {
	case canRelease:
		suggestion = "Ask your Mate to give back the copy of " + u.nameWork(candidate) + ": nobody uses it and it holds nothing unsaved."
		if room {
			suggestion += " Or ask it to " + more + "."
		}
	case len(u.yours)+len(u.crew) > 0 && room:
		suggestion = "Ask your Mate to give one back, or to " + more + "."
	case len(u.yours)+len(u.crew) > 0:
		suggestion = "Ask your Mate to give one back."
	case u.otherHolders() > 0 && room:
		suggestion = "Ask whoever holds one to give it back, or ask your Mate to " + more + "."
	case u.otherHolders() > 0:
		suggestion = "Ask whoever holds one to give it back."
	case room:
		suggestion = "Ask your Mate to " + more + "."
	case len(u.stuck) > 0 && !slices.ContainsFunc(u.stuck, func(c platform.SwarmContainer) bool { return c.LockState != swarmLockDeleting }):
		suggestion = "Try again in about half a minute."
	default:
		suggestion = "Check the pool's containers in Zerops."
	}
	switch {
	case e.capped:
		suggestion += " " + e.limit.lift()
	case u.max >= devsup.PoolContainerCeiling:
		suggestion += fmt.Sprintf(" A pool holds at most %d.", devsup.PoolContainerCeiling)
	}
	return message, suggestion
}

// personHolders says who has the pool's places, "Draft #29 “Menu” has one,
// this Mate's crew two": each conversation's work by its name, the crew and
// other holders by count, then the containers no acquire takes.
func (u poolUsage) personHolders() string {
	type holder struct {
		who string
		n   int
	}
	var holders []holder
	for _, v := range u.yours {
		name := u.nameWork(v)
		if i := slices.IndexFunc(holders, func(h holder) bool { return h.who == name }); i >= 0 {
			holders[i].n++
			continue
		}
		holders = append(holders, holder{name, 1})
	}
	if len(u.crew) > 0 {
		holders = append(holders, holder{"this Mate's crew", len(u.crew)})
	}
	if others := u.otherHolders(); others > 0 {
		holders = append(holders, holder{"someone else", others})
	}
	said := make([]string, 0, len(holders)+2)
	for i, h := range holders {
		verb := " "
		if i == 0 {
			verb = " has "
		}
		said = append(said, h.who+verb+spelled(h.n))
	}
	var removing, failed int
	for _, c := range u.stuck {
		if c.LockState == swarmLockDeleting {
			removing++
		} else {
			failed++
		}
	}
	if removing > 0 {
		said = append(said, spelled(removing)+" "+plural(removing, "is", "are")+" being removed")
	}
	if failed > 0 {
		said = append(said, spelled(failed)+" failed and still "+plural(failed, "takes a place", "take places"))
	}
	return strings.Join(said, ", ")
}

var smallCounts = [...]string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"}

// spelled writes a small count as a word.
func spelled(n int) string {
	if n >= 1 && n <= len(smallCounts) {
		return smallCounts[n-1]
	}
	return strconv.Itoa(n)
}

func plural(n int, one, more string) string {
	if n == 1 {
		return one
	}
	return more
}

// words is the refusal as the agent reads it: the aliases, each copy's
// activity and unsaved work, and the calls that free a place.
func (e *LeasePoolFullError) words() (message, suggestion string) {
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
	if places := u.heldPlaces(e.pool); len(places) > 0 {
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
	switch {
	case canRelease:
		name := u.nameWork(candidate)
		suggestion = fmt.Sprintf("Offer to release the copy for %s. With the person's agreement, use %s.", name, leaseReleaseCallOf(candidate.Alias, candidate.Branch))
	case u.read && len(u.yours) > 0:
		suggestion = "Tell the person what the checkout check found. Keep each copy until you can confirm its work is saved and pushed and the person agrees to release it."
	case len(u.yours) > 0:
		suggestion = "Check the work in your copies with zerops_lease action=status. Ask the person before releasing a copy."
	case len(u.crew) > 0:
		suggestion = "Tell the person the crew can return its places after finishing its work."
	case u.otherHolders() > 0:
		suggestion = "Tell the person a holder needs to free a container."
	case len(u.stuck) > 0:
		suggestion = "Check the affected containers with zerops_lease action=status and tell the person which still take a place."
	default:
		suggestion = "Use zerops_lease action=status to check who is holding containers, then tell the person a holder must free one."
	}
	if held := u.heldByIgnored(); held != "" {
		suggestion += " " + held + "."
	}
	switch {
	case e.capped:
		suggestion += " " + e.limit.lift()
	case u.max >= devsup.PoolContainerCeiling:
		suggestion += fmt.Sprintf(" Raising the pool's maximum will not help: %d is the most a pool holds.", devsup.PoolContainerCeiling)
	case e.atMaximum && u.max > 0:
		suggestion += fmt.Sprintf(" Tell the person they can also raise the pool's maximum containers in Zerops (up to %d). Each new container needs its preview port declared in the pool's run.ports first.", devsup.PoolContainerCeiling)
	}
	return message, suggestion
}

// heldByIgnored says how the agent frees the copies that files git ignores
// keep, "" where none is.
func (u poolUsage) heldByIgnored() string {
	if !slices.ContainsFunc(u.yours, func(v LeaseView) bool { return v.Unsaved != nil && v.Unsaved.Ignored > 0 }) {
		return ""
	}
	return "Look yourself at each file git ignores that keeps a copy: " + topology.IgnoredWaysOut + ". " + topology.KeepOut("<alias>") + ". A copy of a merged change that holds nothing more goes at the next acquire. " + topology.KeptBounds
}

func takenContainers(n int) string {
	if n == 1 {
		return "1 container is taken"
	}
	return fmt.Sprintf("%d containers are taken", n)
}

func (u poolUsage) heldPlaces(pool string) []string {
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
		places = append(places, leaseAlias(pool, c.Number)+" ("+state+")")
	}
	return places
}

func (u poolUsage) nameWork(v LeaseView) string {
	return cmp.Or(u.work[v.Alias], v.Branch, v.Alias)
}

// Use the last report from HQ only to name records for its own application.
// The pool observation and the release guard own reservation and work facts.
// A record HQ's read cannot name keeps its branch as its name.
func poolWorkNames(d LeaseDeps, records []leaseRecord) map[string]string {
	if d.StartSource.State == nil || len(records) == 0 {
		return nil
	}
	read := d.StartSource.State()
	app, appErr := read.App()
	out := make(map[string]string, len(records))
	for _, r := range records {
		if crew := r.crew(); crew != "" {
			out[r.alias()] = crew + "'s crew copy"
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
			out[r.alias()] = name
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
