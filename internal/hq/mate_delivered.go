package hq

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

// MateDelivery is one delivery the state file's `deliveries` carries
// (docs/mate-contract.md): its id, its type, and the value a patch of the last
// read takes from it (Delivered), the fields of its type alone set.
type MateDelivery struct {
	Delivery string `json:"delivery"`
	Type     string `json:"type"`
	// ID is a "build" delivery's Preview build.
	ID string `json:"id,omitempty"`
	// Repo and Sha are a "merged" delivery's repository and its new `main`;
	// Repo also names a "stage" delivery's.
	Repo string `json:"repo,omitempty"`
	Sha  string `json:"sha,omitempty"`
	// StageHead is the commit a "merged" or "stage" delivery names for the
	// repository's main's preview, unnamed on a merge while that preview follows main.
	StageHead StageHead `json:"stageHead,omitzero"`
}

// The delivery types a state file's `deliveries` carries.
const (
	DeliveryBuild         = "build"
	DeliveryMerged        = "merged"
	DeliveryChangeEnded   = "change-ended"
	DeliveryPreviewClosed = "preview-closed"
	DeliveryWake          = "wake"
	DeliveryStage         = "stage"
)

// Patched reports whether the read is a whole read HQ answered with
// deliveries applied after it (Delivered): a change it does not list may be
// one opened since, never one it read gone.
func (r MateRead) Patched() bool { return r.patched }

// Delivered is the read with the value of delivery d applied, as HQ's whole
// read would answer it once d happened; build is a "build" delivery's build
// as HQ answers it now, nil when HQ answered it is no build of this Mate's.
// A merge moves its repository's `main`, and its main's preview's commit where it names one; a
// stage delivery moves that commit alone (docs/spec-mate.md §2.8e); a build replaces
// its entry, which leaves the list once the build is neither queued nor
// building. ok is false when a merge, a stage or a build names a repository the read does
// not list: HQ alone holds a repository's facts (its origin, its first-version
// verdict), so a repository made since the read is learnt only by a whole read.
// ok is false for a delivery of a type zcp does not know.
// ok is false for every wake: the person's press asks the change's previews
// and branch as HQ holds them when it answers, which a patched read may hold
// stale, so a wake is worked only on a whole read asked after the file named it
// (Identity.ReadMateAfter).
// ok is false for every preview's close: the builds it ended are not in the
// delivery, and one the read still lists as queued would keep the preview.
// ok is false for every change's end: the end moves more than the change's
// state (HQ's answer for its branch, which settles its copies and refs, and
// what work can start from), and only a whole read holds all of it, so a
// patched read never answers what a whole read would answer otherwise.
// A patched read carries the wakes of the read it patched. The read's slices are copied, never
// written: a read already handed to a reader stays as it was.
func (r MateRead) Delivered(d MateDelivery, build *PreviewBuild) (patched MateRead, ok bool) {
	if r.Err() != nil {
		return r, true
	}
	listed := func(repo string) bool {
		return slices.ContainsFunc(r.state.facts.Repos, func(l MateRepo) bool { return l.Name == repo })
	}
	switch {
	case d.Type != DeliveryMerged && d.Type != DeliveryStage && d.Type != DeliveryBuild,
		(d.Type == DeliveryMerged || d.Type == DeliveryStage) && !listed(d.Repo),
		d.Type == DeliveryBuild && build != nil && slices.ContainsFunc(build.Repos, func(b BuildRepo) bool { return !listed(b.Repo) }):
		return r, false
	}
	next := r
	next.patched = true
	facts := &next.state.facts
	switch d.Type {
	case DeliveryMerged:
		facts.Repos = slices.Clone(facts.Repos)
		for i := range facts.Repos {
			if facts.Repos[i].Name == d.Repo {
				sha := d.Sha
				facts.Repos[i].MainHead = &sha
				// One naming no stageHead follows the moved main.
				facts.Repos[i].StageHead = d.StageHead
			}
		}
	case DeliveryStage:
		repos := slices.Clone(facts.Repos)
		for i := range repos {
			if repos[i].Name == d.Repo {
				repos[i].StageHead = d.StageHead
			}
		}
		facts.Repos = repos
	case DeliveryBuild:
		builds := slices.DeleteFunc(slices.Clone(facts.PreviewBuilds), func(b PreviewBuild) bool { return b.ID == d.ID })
		if build != nil && (build.State == PreviewBuildQueued || build.State == PreviewBuildBuilding) {
			builds = append(builds, *build)
		}
		facts.PreviewBuilds = builds
	}
	return next, true
}

// mateBuildPath is HQ's read of one Preview build of the Mate's.
const mateBuildPath = "/api/mate/preview-builds/"

// ReadMateBuild is the Mate's Preview build id as HQ answers it now: found
// false when HQ answers it is no build of this Mate's (404 build_not_found).
func (id Identity) ReadMateBuild(ctx context.Context, build string) (PreviewBuild, bool, error) {
	source, ok := id.State.(hqMateStateSource)
	if !ok {
		return PreviewBuild{}, false, errors.New("the Mate's builds are read only from HQ")
	}
	return source.ReadBuild(ctx, build)
}

// ReadBuild is ReadMateBuild over the source's client.
func (s hqMateStateSource) ReadBuild(ctx context.Context, build string) (PreviewBuild, bool, error) {
	if s.open != nil {
		return PreviewBuild{}, false, s.open
	}
	var answer struct {
		Build *PreviewBuild `json:"build"`
	}
	err := s.client.call.json(ctx, http.MethodGet, mateBuildPath+url.PathEscape(build), s.client.authorization(), nil, &answer)
	var refused *RefusedError
	switch {
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return PreviewBuild{}, false, nil
	case err != nil:
		return PreviewBuild{}, false, err
	case answer.Build == nil || answer.Build.ID != build:
		return PreviewBuild{}, false, fmt.Errorf("hq %s: the answer names no build %s", mateBuildPath, build)
	}
	return *answer.Build, true, nil
}
