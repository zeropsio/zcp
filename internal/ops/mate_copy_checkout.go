package ops

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// copyLinksMax is the largest file of pages a copy's checkout read carries;
// a larger one is read as unread, so its pages are unknown.
const copyLinksMax = 64 << 10

// ReadCopyCheckout reads a copy's checkout at root in one ssh call: its
// commit, branch and worktree with every changed file, and its file of
// pages as the worktree holds it (docs/spec-mate.md §1.0a). The pages' part
// never fails the read: a file it could not read whole is LinksUnread.
func ReadCopyCheckout(ctx context.Context, ssh SSHDeployer, alias, root string, at time.Time) (mate.CopyCheckout, string, error) {
	file := shellQuote(strings.TrimRight(root, "/") + "/.zcp/links.jsonl")
	script := editHeadScript(root, leaseGitRead+shellQuote(root)+gitChangedFiles) + " && { if [ -f " + file + " ]; then " +
		"zcp_links_size=$(wc -c < " + file + ") && printf 'links-size:%s\\n' \"$zcp_links_size\" && " +
		"if [ \"$zcp_links_size\" -le " + strconv.Itoa(copyLinksMax) + " ]; then base64 -w0 < " + file + " && printf '\\n'; fi; " +
		"else printf 'links-none\\n'; fi || printf 'links-unread\\n'; }"
	out, err := ssh.ExecSSH(ctx, alias, script)
	if err != nil {
		return mate.CopyCheckout{}, "", fmt.Errorf("read checkout: %w", err)
	}
	return parseCopyCheckout(string(out), at)
}

// parseCopyCheckout reads ReadCopyCheckout's answer: the three lines of the
// head, then the file of pages's.
func parseCopyCheckout(out string, at time.Time) (mate.CopyCheckout, string, error) {
	// One trailing newline ends the answer: an emptied file's body is an
	// empty line of its own.
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) < 3 {
		return mate.CopyCheckout{}, "", errInvalidEditHead
	}
	head, branch, dirty, err := parseEditHead(lines[:3])
	if err != nil {
		return mate.CopyCheckout{}, "", err
	}
	checkout := mate.CopyCheckout{Commit: head, Dirty: dirty, ReadAt: at.UTC().Format(time.RFC3339Nano)}
	rest := lines[3:]
	switch {
	case len(rest) == 1 && rest[0] == "links-none":
	case len(rest) >= 1 && strings.HasPrefix(rest[0], "links-size:"):
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(rest[0], "links-size:")))
		if err != nil || size > copyLinksMax || len(rest) != 2 {
			checkout.LinksUnread = true
			break
		}
		body, err := base64.StdEncoding.DecodeString(rest[1])
		if err != nil || len(body) != size {
			checkout.LinksUnread = true
			break
		}
		text := string(body)
		checkout.Links = &text
	default:
		checkout.LinksUnread = true
	}
	return checkout, branch, nil
}

// ObserveMateLeaseCheckout reads lease alias's checkout and keeps it on its
// copy in the status file while the record names the acquisition the read
// began under. A host with no lease record is not a lease: false.
// The checkout read is returned when it was read, kept or not.
func ObserveMateLeaseCheckout(ctx context.Context, ssh SSHDeployer, stateDir, statusPath, alias string) (bool, *mate.CopyCheckout, error) {
	if platform.ValidateLeaseAlias(alias) != nil {
		return false, nil, nil //nolint:nilerr // a host named no lease alias is a dev service: no failure
	}
	rec, ok, err := readLeaseRecord(stateDir, alias)
	if err != nil {
		return true, nil, fmt.Errorf("observe checkout: %w", err)
	}
	if !ok {
		return false, nil, nil
	}
	checkout, err := observeLeaseCheckout(ctx, ssh, stateDir, statusPath, rec)
	return true, checkout, err
}

func observeLeaseCheckout(ctx context.Context, ssh SSHDeployer, stateDir, statusPath string, rec leases.Record) (*mate.CopyCheckout, error) {
	checkout, _, err := ReadCopyCheckout(ctx, ssh, rec.Alias(), LeaseWorkDir, time.Now())
	if err != nil {
		return nil, fmt.Errorf("observe checkout: %w", err)
	}
	held, err := holdLeaseRecord(stateDir, rec.Alias())
	if err != nil {
		return &checkout, fmt.Errorf("lock lease observation: %w", err)
	}
	defer held.Release()
	now, ok, err := sayUnreadLease(held.Read())
	if err != nil {
		return &checkout, fmt.Errorf("read lease observation: %w", err)
	}
	if !ok || now.AcquiredAt != rec.AcquiredAt || now.Branch != rec.Branch {
		return &checkout, nil
	}
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		if s.Copies == nil {
			return
		}
		for i := range s.Copies.Leases {
			v := &s.Copies.Leases[i]
			if v.Alias == rec.Alias() && v.AcquiredAt == rec.AcquiredAt && v.Branch == rec.Branch && NewerCheckout(v.Checkout, checkout) {
				v.Checkout = &checkout
				return
			}
		}
	}); err != nil {
		return &checkout, fmt.Errorf("store checkout: %w", err)
	}
	return &checkout, nil
}

// NewerCheckout is whether read was taken after the checkout stored.
func NewerCheckout(stored *mate.CopyCheckout, read mate.CopyCheckout) bool {
	return stored == nil || parseCopyTime(read.ReadAt).After(parseCopyTime(stored.ReadAt))
}
