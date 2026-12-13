// Package trust reads the release signatures the loader design's C8 defines, byte for byte the
// loader's own reading: zcp verifies the loader it carries across (C10) and its standalone update (§11)
// with them.
//
// The release signatures: an offline root that names the keys of each role,
// manifests signed by a component key, and a stable index signed by the index key. HQ, a bucket and
// GitHub are carriers: nothing they say is believed without these signatures.
//
// Shape (TUF-like, minimal): root version N names keys and, per role, the key ids and threshold. Root
// N+1 is trusted only when signed by a threshold of root N's root keys and of its own. A component key
// is revoked by a root version that no longer names it. Signed bytes are canonical JSON (Go's encoding
// of the typed struct); bytes that do not re-encode to themselves are refused, so one version has one
// signed form.
package trust

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// Roles a root delegates to.
const (
	RoleRoot   = "root"
	RoleMate   = "mate"
	RoleZcp    = "zcp"
	RoleLoader = "loader"
	RoleIndex  = "index"
)

// Components are the payloads and the loader itself.
var Components = []string{RoleMate, RoleZcp, RoleLoader}

// KeyID names a public key: the first 8 bytes of its sha256, hex.
func KeyID(pub ed25519.PublicKey) string {
	s := sha256.Sum256(pub)
	return hex.EncodeToString(s[:8])
}

// Sig is one signature over an envelope's signed bytes.
type Sig struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// Envelope carries signed bytes and their signatures.
type Envelope struct {
	Signed     json.RawMessage `json:"signed"`
	Signatures []Sig           `json:"signatures"`
}

// Role is the keys a role trusts and how many must sign.
type Role struct {
	KeyIDs    []string `json:"keyids"`
	Threshold int      `json:"threshold"`
}

// Root is the offline root's statement.
type Root struct {
	Type    string            `json:"type"`
	Version int               `json:"version"`
	Keys    map[string]string `json:"keys"` // key id -> base64 public key
	Roles   map[string]Role   `json:"roles"`
}

// Manifest binds one released artifact.
type Manifest struct {
	Type       string            `json:"type"`
	Repository string            `json:"repository"`
	Component  string            `json:"component"`
	Version    string            `json:"version"`
	Channel    string            `json:"channel"` // "stable" or "dev"
	OS         string            `json:"os"`
	Arch       string            `json:"arch"`
	Asset      string            `json:"asset"`
	Size       int64             `json:"size"`
	SHA256     string            `json:"sha256"`
	Floors     map[string]string `json:"floors"`   // component -> lowest version it runs beside
	Protocol   int               `json:"protocol"` // the loader protocol this payload speaks
	Schema     int               `json:"schema"`   // the database schema generation it migrates to (mate only)
	Repair     bool              `json:"repair"`   // overrides a stored hold after 24 h detached
	// Capabilities the payload offers (zcp: what HQ negotiates on, row L2).
	Capabilities []string `json:"capabilities"`
}

// Index is the signed stable index published on GitHub.
type Index struct {
	Type       string                `json:"type"`
	Generation int64                 `json:"generation"`
	Expires    time.Time             `json:"expires"`
	Root       int                   `json:"root"` // the root version that signs its key
	Entries    map[string][]Envelope `json:"entries"`
	Withdrawn  []string              `json:"withdrawn"` // "component@version"
}

// Canonical encodes v the one way its signature covers.
func Canonical(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("canonical: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// decodeCanonical decodes signed bytes strictly and refuses bytes that are not their canonical form.
func decodeCanonical(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("signed bytes unreadable: %w", err)
	}
	c, err := Canonical(v)
	if err != nil {
		return err
	}
	if !bytes.Equal(c, b) {
		return errors.New("signed bytes are not canonical")
	}
	return nil
}

// verifyRole counts distinct valid signatures by the role's keys against its threshold.
func (r Root) verifyRole(role string, e Envelope) error {
	ro, ok := r.Roles[role]
	if !ok || ro.Threshold < 1 {
		return fmt.Errorf("root %d names no role %q", r.Version, role)
	}
	allowed := map[string]bool{}
	for _, id := range ro.KeyIDs {
		allowed[id] = true
	}
	seen := map[string]bool{}
	for _, s := range e.Signatures {
		if !allowed[s.KeyID] || seen[s.KeyID] {
			continue
		}
		pubB, err := base64.StdEncoding.DecodeString(r.Keys[s.KeyID])
		if err != nil || len(pubB) != ed25519.PublicKeySize {
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(s.Sig)
		if err != nil {
			continue
		}
		if ed25519.Verify(ed25519.PublicKey(pubB), e.Signed, sig) {
			seen[s.KeyID] = true
		}
	}
	if len(seen) < ro.Threshold {
		return fmt.Errorf("%s signature refused: %d of %d valid", role, len(seen), ro.Threshold)
	}
	return nil
}

// ParseRoot reads a root envelope without trusting it (the trusted first root is compiled in or seeded).
func ParseRoot(e Envelope) (Root, error) {
	var r Root
	if err := decodeCanonical(e.Signed, &r); err != nil {
		return Root{}, fmt.Errorf("root: %w", err)
	}
	if r.Type != "root" || r.Version < 1 {
		return Root{}, errors.New("root: not a root statement")
	}
	return r, nil
}

// Seed accepts a self-signed first root: only for the seed the recipe or binary carries.
func Seed(e Envelope) (Root, error) {
	r, err := ParseRoot(e)
	if err != nil {
		return Root{}, err
	}
	if err := r.verifyRole(RoleRoot, e); err != nil {
		return Root{}, fmt.Errorf("root %d: %w", r.Version, err)
	}
	return r, nil
}

// Advance walks root rotations: each next version signed by the previous root's root keys and its own.
func Advance(cur Root, chain []Envelope) (Root, error) {
	sort.SliceStable(chain, func(i, j int) bool {
		a, _ := ParseRoot(chain[i])
		b, _ := ParseRoot(chain[j])
		return a.Version < b.Version
	})
	for _, e := range chain {
		next, err := ParseRoot(e)
		if err != nil {
			return cur, err
		}
		if next.Version <= cur.Version {
			continue
		}
		if next.Version != cur.Version+1 {
			return cur, fmt.Errorf("root %d missing before %d", cur.Version+1, next.Version)
		}
		if err := cur.verifyRole(RoleRoot, e); err != nil {
			return cur, fmt.Errorf("root %d by root %d: %w", next.Version, cur.Version, err)
		}
		if err := next.verifyRole(RoleRoot, e); err != nil {
			return cur, fmt.Errorf("root %d by itself: %w", next.Version, err)
		}
		cur = next
	}
	return cur, nil
}

// Expect is what the verifier wants of a manifest beyond its signature.
type Expect struct {
	Component  string
	Repository string
	OS, Arch   string
	AllowDev   bool // only under an active dev pin, never against production
}

// VerifyManifest checks the signature by the component's role and the manifest's own claims.
func (r Root) VerifyManifest(e Envelope, want Expect) (Manifest, error) {
	var m Manifest
	if err := decodeCanonical(e.Signed, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if m.Type != "manifest" {
		return Manifest{}, errors.New("manifest: not a manifest")
	}
	if m.Component != want.Component {
		return Manifest{}, fmt.Errorf("manifest is for %q, not %q", m.Component, want.Component)
	}
	if err := r.verifyRole(m.Component, e); err != nil {
		return Manifest{}, fmt.Errorf("%s %s: %w", m.Component, m.Version, err)
	}
	if want.Repository != "" && m.Repository != want.Repository {
		return Manifest{}, fmt.Errorf("%s %s: repository %q, want %q", m.Component, m.Version, m.Repository, want.Repository)
	}
	if want.OS != "" && (m.OS != want.OS || m.Arch != want.Arch) {
		return Manifest{}, fmt.Errorf("%s %s: built for %s/%s", m.Component, m.Version, m.OS, m.Arch)
	}
	switch m.Channel {
	case "stable":
	case "dev":
		if !want.AllowDev {
			return Manifest{}, fmt.Errorf("%s %s: dev channel refused", m.Component, m.Version)
		}
	default:
		return Manifest{}, fmt.Errorf("%s %s: channel %q refused", m.Component, m.Version, m.Channel)
	}
	if m.Size <= 0 || len(m.SHA256) != 64 {
		return Manifest{}, fmt.Errorf("%s %s: size or sha256 missing", m.Component, m.Version)
	}
	if _, err := hex.DecodeString(m.SHA256); err != nil {
		return Manifest{}, fmt.Errorf("%s %s: sha256 not hex", m.Component, m.Version)
	}
	return m, nil
}

// VerifyIndex checks the index signature and expiry (with skew allowed) and returns it.
func (r Root) VerifyIndex(e Envelope, now time.Time, skew time.Duration) (Index, error) {
	var ix Index
	if err := decodeCanonical(e.Signed, &ix); err != nil {
		return Index{}, fmt.Errorf("index: %w", err)
	}
	if ix.Type != "index" {
		return Index{}, errors.New("index: not an index")
	}
	if err := r.verifyRole(RoleIndex, e); err != nil {
		return Index{}, fmt.Errorf("index: %w", err)
	}
	if now.After(ix.Expires.Add(skew)) {
		return Index{}, fmt.Errorf("index generation %d expired %s", ix.Generation, ix.Expires.Format(time.RFC3339))
	}
	return ix, nil
}

// IsWithdrawn reports whether the index withdrew component@version.
func (ix Index) IsWithdrawn(component, v string) bool {
	return slices.Contains(ix.Withdrawn, component+"@"+v)
}
