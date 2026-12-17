package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/ops"
)

// whereNoticesFile holds the keys of the dev-server notices a turn's where
// has said, so each is said once (ops.DevServerNotices).
const whereNoticesFile = "dev-server-notices.json"

// whereNoticesShown bounds the notice lines one answer carries; the rest wait
// for the next turn.
const whereNoticesShown = 3

// whereNoticesKept is how long a said key is kept: past it the event is too
// old to be said again (ops.DevServerNoticeAge).
const whereNoticesKept = 2 * ops.DevServerNoticeAge

// notices are the unseen events of the servers of this conversation's leases
// and of the dev services no lease stands for, one line each, marked said in
// the state dir as they are returned. A seen file that cannot be written
// says nothing, so no notice repeats every turn.
func (g *whereGatherer) notices() []string {
	if g.deps.StateDir == "" {
		return nil
	}
	origins := content.MateFrameOrigins(g.rt)
	var found []ops.DevServerNotice
	for _, c := range g.facts().Copies {
		if c.Lease && !slices.Contains(g.aliases, c.Name) {
			continue
		}
		if read, ok := g.servers[c.Name]; ok {
			found = append(found, ops.DevServerNotices(c.Name, read, origins, g.now)...)
		}
	}
	return sayOnce(g.deps.StateDir, found, g.now)
}

// sayOnce is found's lines not yet said, at most whereNoticesShown, marked
// said in stateDir's seen file; none when that file cannot be written.
func sayOnce(stateDir string, found []ops.DevServerNotice, now time.Time) []string {
	if len(found) == 0 {
		return nil
	}
	path := filepath.Join(stateDir, whereNoticesFile)
	seen := map[string]time.Time{}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &seen)
	}
	for key, at := range seen {
		if now.Sub(at) > whereNoticesKept {
			delete(seen, key)
		}
	}
	var lines []string
	for _, n := range found {
		if _, said := seen[n.Key]; said || len(lines) == whereNoticesShown {
			continue
		}
		seen[n.Key] = now
		lines = append(lines, n.Line)
	}
	if len(lines) == 0 {
		return nil
	}
	raw, err := json.Marshal(seen)
	if err != nil {
		return nil
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) != nil || os.Rename(tmp, path) != nil {
		return nil
	}
	return lines
}
