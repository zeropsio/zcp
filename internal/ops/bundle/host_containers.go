package bundle

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// boundProductionContainers raises a utility's maximum of one container to
// production's floor, as a part's is: one in a Mate says nothing of how
// production runs.
func boundProductionContainers(entry map[string]any) {
	if most, ok := entry["maxContainers"].(int); ok && most == 1 {
		entry["maxContainers"] = runtimeProductionMinContainers
	}
}

// LiveMaxContainers is the most containers host runs in the Mate's project,
// where host is a pair's stage or a utility. Any other host, and a scale
// nobody read, is 0.
func LiveMaxContainers(inputs GroupRecipeInputs, host string) int {
	for _, r := range inputs.Runtimes {
		for _, stage := range r.Stages {
			if stage.Hostname == host && stage.Scaling != nil {
				return stage.Scaling.MaxContainers
			}
		}
	}
	for _, u := range inputs.Utilities {
		if u.Hostname == host && u.Scaling != nil {
			return u.Scaling.MaxContainers
		}
	}
	return 0
}

var containerCountLine = regexp.MustCompile(`^(\s*)(minContainers|maxContainers):(\s*)([0-9]+)(.*)$`)

// containerCount is the line and the value of key in host's entry, line -1
// when the entry does not write it.
func containerCount(lines []string, host, key string) (line, value int) {
	start, end := hostEntryRange(lines, host)
	for i := max(start, 0) + 1; i < end; i++ {
		if m := containerCountLine.FindStringSubmatch(lines[i]); m != nil && m[2] == key && len(m[1]) == indentOf(lines[start])+2 {
			value, _ = strconv.Atoi(m[4])
			return i, value
		}
	}
	return -1, 0
}

// SpliceHostMaxContainers returns mainBody with host's maxContainers as
// composedBody writes it, and what that changes. The minimum is the person's
// answer to who production is for, so main's stays, and the maximum is never
// below it.
func SpliceHostMaxContainers(mainBody, composedBody, host string) (string, []ScalingChange) {
	lines := strings.Split(mainBody, "\n")
	start, end := hostEntryRange(lines, host)
	composed, most := containerCount(strings.Split(composedBody, "\n"), host, "maxContainers")
	if start < 0 || composed < 0 {
		return mainBody, nil
	}
	leastLine, least := containerCount(lines, host, "minContainers")
	line, now := containerCount(lines, host, "maxContainers")
	if most = max(most, least); most == now {
		return mainBody, nil
	}
	change := ScalingChange{Key: "maxContainers", To: strconv.Itoa(most)}
	if line >= 0 {
		change.From = strconv.Itoa(now)
		lines[line] = containerCountLine.ReplaceAllString(lines[line], "${1}${2}:${3}"+change.To+"${5}")
		return strings.Join(lines, "\n"), []ScalingChange{change}
	}
	// Where the composer writes it: after the minimum, else before the
	// verticalAutoscaling block, else right after the hostname.
	at := start + 1
	if block, _ := scalingBlockRange(lines, start, end); block >= 0 {
		at = block
	}
	if leastLine >= 0 {
		at = leastLine + 1
	}
	lines = slices.Insert(lines, at, strings.Repeat(" ", indentOf(lines[start])+2)+"maxContainers: "+change.To)
	return strings.Join(lines, "\n"), []ScalingChange{change}
}
