package trust_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/trust"
)

type keypair struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newKey(t *testing.T) keypair {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return keypair{pub, priv}
}

func signBytes(b []byte, keys ...keypair) trust.Envelope {
	e := trust.Envelope{Signed: b}
	for _, k := range keys {
		e.Signatures = append(e.Signatures, trust.Sig{KeyID: trust.KeyID(k.pub), Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(k.priv, b))})
	}
	return e
}

func sign(t *testing.T, v any, keys ...keypair) trust.Envelope {
	t.Helper()
	b, err := trust.Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	return signBytes(b, keys...)
}

func rootFor(version int, roles map[string]keypair) trust.Root {
	r := trust.Root{Type: "root", Version: version, Keys: map[string]string{}, Roles: map[string]trust.Role{}}
	for role, k := range roles {
		r.Keys[trust.KeyID(k.pub)] = base64.StdEncoding.EncodeToString(k.pub)
		r.Roles[role] = trust.Role{KeyIDs: []string{trust.KeyID(k.pub)}, Threshold: 1}
	}
	return r
}

type fixture struct {
	rootKey, loaderKey, indexKey keypair
	root                         trust.Root
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	f := fixture{rootKey: newKey(t), loaderKey: newKey(t), indexKey: newKey(t)}
	seed, err := trust.Seed(sign(t, rootFor(1, map[string]keypair{trust.RoleRoot: f.rootKey, trust.RoleLoader: f.loaderKey, trust.RoleIndex: f.indexKey}), f.rootKey))
	if err != nil {
		t.Fatal(err)
	}
	f.root = seed
	return f
}

func manifest(channel string) trust.Manifest {
	return trust.Manifest{Type: "manifest", Repository: "zeropsio/mate-loader", Component: trust.RoleLoader, Version: "1.0.0", Channel: channel,
		OS: "linux", Arch: "amd64", Asset: "mate-loader-linux-amd64", Size: 3, SHA256: strings.Repeat("ab", 32)}
}

var expect = trust.Expect{Component: trust.RoleLoader, Repository: "zeropsio/mate-loader", OS: "linux", Arch: "amd64"}

// witness: internal/trust/trust.go | 	if len(seen) < ro.Threshold { → 	if false {
func TestVerifyManifest_TrustSig_UnnamedKeyRefused(t *testing.T) {
	f := newFixture(t)
	if _, err := f.root.VerifyManifest(sign(t, manifest("stable"), f.loaderKey), expect); err != nil {
		t.Fatalf("a manifest by the loader key: %v", err)
	}
	if _, err := f.root.VerifyManifest(sign(t, manifest("stable"), newKey(t)), expect); err == nil {
		t.Fatal("a manifest by a key the root does not name verified")
	}
}

// witness: internal/trust/trust.go | 	if !bytes.Equal(c, b) { → 	if !bytes.Equal(c, c) {
func TestVerifyManifest_TrustCanon_OtherFormRefused(t *testing.T) {
	f := newFixture(t)
	b, err := trust.Canonical(manifest("stable"))
	if err != nil {
		t.Fatal(err)
	}
	spaced := append([]byte(" "), b...)
	if _, err := f.root.VerifyManifest(signBytes(spaced, f.loaderKey), expect); err == nil {
		t.Fatal("signed bytes that are not canonical verified")
	}
}

// witness: internal/trust/trust.go | 		if !want.AllowDev { → 		if false {
func TestVerifyManifest_TrustDev_RefusedUnlessAllowed(t *testing.T) {
	f := newFixture(t)
	env := sign(t, manifest("dev"), f.loaderKey)
	if _, err := f.root.VerifyManifest(env, expect); err == nil {
		t.Fatal("a dev manifest verified as a release")
	}
	allow := expect
	allow.AllowDev = true
	if _, err := f.root.VerifyManifest(env, allow); err != nil {
		t.Fatalf("a dev manifest under AllowDev: %v", err)
	}
}

// witness: internal/trust/trust.go | 	if want.Repository != "" && m.Repository != want.Repository { → 	if false {
func TestVerifyManifest_TrustRepo_OtherRepositoryRefused(t *testing.T) {
	f := newFixture(t)
	m := manifest("stable")
	m.Repository = "someone/else"
	if _, err := f.root.VerifyManifest(sign(t, m, f.loaderKey), expect); err == nil {
		t.Fatal("another repository's manifest verified")
	}
}

// witness: internal/trust/trust.go | 		if err := cur.verifyRole(RoleRoot, e); err != nil { → 		if err := error(nil); err != nil {
func TestAdvance_TrustRotate_PreviousRootMustSign(t *testing.T) {
	f := newFixture(t)
	next := newKey(t)
	r2 := rootFor(2, map[string]keypair{trust.RoleRoot: next, trust.RoleLoader: f.loaderKey})
	if got, err := trust.Advance(f.root, []trust.Envelope{sign(t, r2, next)}); err == nil || got.Version != 1 {
		t.Fatalf("a self-signed root 2 was trusted: version %d err %v", got.Version, err)
	}
	if got, err := trust.Advance(f.root, []trust.Envelope{sign(t, r2, f.rootKey, next)}); err != nil || got.Version != 2 {
		t.Fatalf("root 2 by both roots: version %d err %v", got.Version, err)
	}
}

// witness: internal/trust/trust.go | 	if now.After(ix.Expires.Add(skew)) { → 	if false {
func TestVerifyIndex_TrustExpire_StaleRefused(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ix := trust.Index{Type: "index", Generation: 7, Expires: now.Add(-2 * time.Hour), Root: 1, Entries: map[string][]trust.Envelope{}, Withdrawn: []string{}}
	if _, err := f.root.VerifyIndex(sign(t, ix, f.indexKey), now, time.Hour); err == nil {
		t.Fatal("an index expired past the skew verified")
	}
	if _, err := f.root.VerifyIndex(sign(t, ix, f.indexKey), now, 3*time.Hour); err != nil {
		t.Fatalf("an index within the skew: %v", err)
	}
}
