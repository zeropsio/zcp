// Package hq is zcp's side of HQ: the project's Mate API and git, and the
// profile's Observe reads
// (docs/spec-mate.md §3.3, §3.6). Observe presents its narrow child credential
// alongside the current native project key as parent proof.
package hq

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/httpc"
)

const (
	// EnvOrigin names HQ's origin, the setting the Mate's server reads under
	// the same name (spec-mate §3.5): nothing discovers HQ, and development
	// points a container at another through the launch environment.
	EnvOrigin = "T3CODE_ZEROPS_HQ_ORIGIN"
	// ProductionOrigin is HQ's origin when the live environment store reads
	// and names none (spec-mate §3.5): the same default the Mate's server holds.
	ProductionOrigin = "https://mate-hq.zerops.io"
	// EnvKey is the project's key: Zerops' own integration token on the zcp
	// service, a sensitive service variable (spec-mate §3.3).
	EnvKey = "ZCP_API_KEY"
	// EnvProjectID is the Zerops project this container belongs to.
	EnvProjectID = "projectId"
	// EnvOrganisation is the Zerops organisation the container's project is
	// in now, as the platform's env store names it.
	EnvOrganisation = "ZEROPS_ClientId"
	// MatePoolOrganisation is Zerops' organisation holding the Mate pool's
	// unclaimed items: a claim moves the project out of it into the
	// claimer's organisation, under the same project id, and gives it its
	// owner's key (spec-mate §3.3).
	MatePoolOrganisation = "2DPFW9LDTre1FaUJDBA9fg"
)

// ErrNoIdentity is a container with nothing to present to HQ: no key, no
// project or no origin to present them to.
var ErrNoIdentity = errors.New("this container cannot address its HQ")

// Identity is what a Mate presents to HQ and where: its project's key (never
// printed, never in a URL, a log line or a file), the project the key
// names, and HQ's origin.
type Identity struct {
	Origin    string
	Key       string
	ProjectID string
	// OrgID is the Zerops organisation (clientId) that owns the project: the
	// first path segment of every repository address in HQ (RepoURLAt). It is
	// not in the environment, so IdentityFrom leaves it empty and the caller
	// that resolved the project sets it; nothing else needs it, so check()
	// does not.
	OrgID string
	// State is the Mate's state, asked of HQ at each read.
	State MateStateSource
	// pooled is an unclaimed Mate pool item: its key, the pool
	// organisation's, is never presented to HQ, so Key is empty.
	pooled bool
}

// IdentityFrom reads the identity from getenv — in a container the live env
// store, so a regenerated key is the one presented — with HQ's origin from
// declared when getenv names none.
// An unclaimed Mate pool item, whose store names the Mate pool's
// organisation, presents no key: its key is the pool organisation's, which
// HQ refuses as no Mate's, so the item asks HQ nothing until its claim.
func IdentityFrom(getenv func(string) string, declared func() string) Identity {
	id := Identity{
		Origin:    strings.TrimRight(strings.TrimSpace(getenv(EnvOrigin)), "/"),
		Key:       strings.TrimSpace(getenv(EnvKey)),
		ProjectID: strings.TrimSpace(getenv(EnvProjectID)),
		pooled:    strings.TrimSpace(getenv(EnvOrganisation)) == MatePoolOrganisation,
	}
	if id.pooled {
		id.Key = ""
	}
	if id.Origin == "" {
		id.Origin = strings.TrimRight(strings.TrimSpace(declared()), "/")
	}
	id.State = NewHQMateStateSource(httpc.ByContext(), id, MateStatePath())
	return id
}

// check says what the identity lacks, or nil.
func (id Identity) check() error {
	switch {
	case id.pooled:
		return fmt.Errorf("%w: an unclaimed Mate pool item asks HQ nothing until its claim gives it its owner's key", ErrNoIdentity)
	case id.Key == "":
		return fmt.Errorf("%w: %s is not in its environment", ErrNoIdentity, EnvKey)
	case id.ProjectID == "":
		return fmt.Errorf("%w: %s is not in its environment", ErrNoIdentity, EnvProjectID)
	case id.Origin == "":
		return fmt.Errorf("%w: no HQ: %s is unset and the installed Mate declares none", ErrNoIdentity, EnvOrigin)
	}
	return nil
}

// Fingerprint names the identity's key and HQ without carrying the key: what
// a failed read is remembered against, so a changed key, project or HQ is a
// new input.
func (id Identity) Fingerprint() string {
	sum := sha256.Sum256([]byte(strings.Join([]string{id.Origin, id.ProjectID, id.Key}, "\x00")))
	return hex.EncodeToString(sum[:])
}
