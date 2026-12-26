package ops

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// A setup's containers note is one comment line right above the setup in
// zerops.yaml, saying in how many containers the part may run: "several", or
// "one, because …" with what people would notice of two. It is the one source
// of the count (docs/spec-mate.md §2.8e The containers note);
// testdata/setup_containers.json is how it is read.

// ContainersNote is what a zerops.yaml says of a setup's containers.
type ContainersNote struct {
	// Said is whether the setup carries a note.
	Said bool
	// One is whether the note says one container, because of Why.
	One bool
	Why string
}

var (
	containersNoteLine = regexp.MustCompile(`(?i)^\s*#\s*containers:\s*(several\b.*|one\b(?:\s+container\b)?)\s*(|[,.:;(–—-].*|because\b.*)$`)
	becauseWord        = regexp.MustCompile(`(?i)^because\b[\s,:]*`)
	setupItemLine      = regexp.MustCompile(`^(\s*)-\s+setup:\s*["']?([^"'\s#]+)["']?\s*(?:#.*)?$`)
	extendsLine        = regexp.MustCompile(`^\s+extends:\s*(.*)$`)
	listItemLine       = regexp.MustCompile(`^\s*-\s+["']?([^"'\s:#]+)["']?\s*(?:#.*)?$`)
)

// SetupContainers is the containers note of setup in body, a zerops.yaml: the
// nearest one in the comment block above its item. A setup without one takes
// the note of the setup it extends, the last of several.
func SetupContainers(body, setup string) ContainersNote {
	return setupContainers(strings.Split(body, "\n"), setup, nil)
}

func setupContainers(lines []string, setup string, passed []string) ContainersNote {
	at := slices.IndexFunc(lines, func(line string) bool {
		m := setupItemLine.FindStringSubmatch(line)
		return m != nil && m[2] == setup
	})
	if at < 0 || slices.Contains(passed, setup) {
		return ContainersNote{}
	}
	for up := at - 1; up >= 0; up-- {
		text := strings.TrimSpace(lines[up])
		if text != "" && !strings.HasPrefix(text, "#") {
			break
		}
		if m := containersNoteLine.FindStringSubmatch(lines[up]); m != nil {
			if !strings.EqualFold(m[1][:3], "one") {
				return ContainersNote{Said: true}
			}
			return ContainersNote{Said: true, One: true, Why: noteReason(m[2], lines[up+1:at])}
		}
	}
	bases := extendedSetups(lines[at+1:])
	for _, base := range slices.Backward(bases) {
		if note := setupContainers(lines, base, append(passed, setup)); note.Said {
			return note
		}
	}
	return ContainersNote{}
}

// noteReason is the reason a note's line gives after its value. One that ends
// no sentence there goes on in the comment lines below it.
func noteReason(rest string, below []string) string {
	why := becauseWord.ReplaceAllString(strings.TrimLeft(rest, " \t,.:;–—-"), "")
	why = strings.TrimSpace(why)
	for _, line := range below {
		text := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		if why == "" || text == "" || strings.ContainsAny(why[len(why)-1:], ".!?") {
			break
		}
		why += " " + text
	}
	return why
}

// extendedSetups are the setups the item whose lines follow extends, one name
// or a list of them.
func extendedSetups(below []string) []string {
	var names []string
	for i, line := range below {
		if setupItemLine.MatchString(line) {
			return nil
		}
		m := extendsLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value, _, _ := strings.Cut(" "+m[1], " #")
		for name := range strings.SplitSeq(strings.Trim(strings.TrimSpace(value), "[]"), ",") {
			names = append(names, name)
		}
		if strings.TrimSpace(value) == "" {
			for _, item := range below[i+1:] {
				if text := strings.TrimSpace(item); text == "" || strings.HasPrefix(text, "#") {
					continue
				}
				n := listItemLine.FindStringSubmatch(item)
				if n == nil {
					break
				}
				names = append(names, n[1])
			}
		}
		for i, name := range names {
			names[i] = strings.Trim(name, " \t\r\"'")
		}
		return names
	}
	return nil
}

// PreviewContainers is how many containers a change's Preview of setup runs
// in: two for a part that runs in several, one for any other.
func PreviewContainers(body, setup string) int {
	if note := SetupContainers(body, setup); note.Said && !note.One {
		return 2
	}
	return 1
}

// holdNotedContainers gives service, about to be built from req, the
// containers its setup's note in body says: a change's Preview exactly its
// number, a main's preview one where the note says one. A count Zerops does
// not take is logged and the build goes on; the next build sets it.
func holdNotedContainers(ctx context.Context, client platform.Client, req CommitDeployRequest, body string) {
	want := PreviewContainers(body, req.Setup)
	if !req.Preview && !SetupContainers(body, req.Setup).One {
		return
	}
	if err := setContainers(ctx, client, req.ServiceID, want); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: set %s to %d containers: %v\n", req.Hostname, want, err)
	}
}

// setContainers holds a service at count containers, nothing sent when it is
// there already, and waits for the change. A pool is never held: its
// containers are its leases.
func setContainers(ctx context.Context, client platform.Client, serviceID string, count int) error {
	// The memory floor may have just been set, and the write replaces the
	// whole autoscaling, so it is filled from a fresh read.
	service, err := client.GetService(ctx, serviceID)
	if err != nil {
		return fmt.Errorf("read its containers: %w", err)
	}
	if topology.IsPoolType(service.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
		return nil
	}
	want := int32(count)
	if scale := effectiveAutoscaling(service); scale != nil && scale.HorizontalMinCount == want && scale.HorizontalMaxCount == want {
		return nil
	}
	params := platform.AutoscalingParams{ServiceMode: service.Mode, HorizontalMinCount: &want, HorizontalMaxCount: &want}
	fillOmittedAutoscaling(&params, service.CustomAutoscaling, false, false)
	process, err := client.SetAutoscaling(ctx, service.ID, params)
	if err != nil {
		return fmt.Errorf("scale: %w", err)
	}
	return waitMemoryScale(ctx, client, process)
}
