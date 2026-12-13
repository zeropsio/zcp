package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zeropsio/zcp/internal/trust"
)

const signedTag = "v9.500.0"

type signedRelease struct {
	root    []byte // the root envelope this zcp carries
	binary  []byte
	served  []byte // the bytes the release serves (binary unless tampered)
	noSig   bool   // the release ships no manifest
	signKey ed25519.PrivateKey
}

func signEnvelope(t *testing.T, v any, k ed25519.PrivateKey) []byte {
	t.Helper()
	b, err := trust.Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	pub := k.Public().(ed25519.PublicKey)
	out, err := json.Marshal(trust.Envelope{Signed: b, Signatures: []trust.Sig{{KeyID: trust.KeyID(pub), Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(k, b))}}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func newSignedRelease(t *testing.T) *signedRelease {
	t.Helper()
	rootPub, rootKey := newKey(t)
	zcpPub, zcpKey := newKey(t)
	root := trust.Root{Type: "root", Version: 1, Keys: map[string]string{}, Roles: map[string]trust.Role{}}
	for role, pub := range map[string]ed25519.PublicKey{trust.RoleRoot: rootPub, trust.RoleZcp: zcpPub} {
		root.Keys[trust.KeyID(pub)] = base64.StdEncoding.EncodeToString(pub)
		root.Roles[role] = trust.Role{KeyIDs: []string{trust.KeyID(pub)}, Threshold: 1}
	}
	bin := []byte("zcp 9.500.0 binary")
	return &signedRelease{root: signEnvelope(t, root, rootKey), signKey: zcpKey, binary: bin, served: bin}
}

// serve answers the release's binary and its manifest the way GitHub's download route does.
func (r *signedRelease) serve(t *testing.T) *Checker {
	t.Helper()
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	s := sha256.Sum256(r.binary)
	m := trust.Manifest{Type: "manifest", Repository: Repository, Component: trust.RoleZcp, Version: "9.500.0", Channel: "stable",
		OS: runtime.GOOS, Arch: runtime.GOARCH, Asset: asset, Size: int64(len(r.binary)), SHA256: hex.EncodeToString(s[:])}
	manifest := signEnvelope(t, m, r.signKey)
	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+signedTag+"/"+asset, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(r.served) })
	mux.HandleFunc("/download/"+signedTag+"/"+asset+ManifestSuffix, func(w http.ResponseWriter, req *http.Request) {
		if r.noSig {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(manifest)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Checker{CurrentVersion: "v9.400.0", ReleasesURL: srv.URL, HTTPClient: srv.Client()}
}

func target(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "zcp")
	if err := os.WriteFile(p, []byte("old zcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func installedAt(v string) func(string) (string, error) {
	return func(string) (string, error) { return v, nil }
}

func onlyTarget(t *testing.T, p string) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range entries {
		if e.Name() != "zcp" && e.Name() != ".zcp-update.lock" {
			t.Errorf("left %s beside the target", e.Name())
		}
	}
}

var available = &Info{Available: true, CurrentVersion: "v9.400.0", LatestVersion: signedTag}

// witness: internal/update/signed.go | 	if err := os.Rename(tmp, binaryPath); err != nil { → 	if err := error(nil); err != nil {
func TestApplySigned_SignedTake_RenamedOverTarget(t *testing.T) {
	t.Parallel()
	r := newSignedRelease(t)
	p := target(t)
	if err := r.serve(t).ApplySigned(t.Context(), available, p, r.root, installedAt("v9.400.0")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(r.binary) {
		t.Fatalf("target holds %q, want the signed release", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/signed.go | 		return trust.Manifest{}, fmt.Errorf("%w: %w", err, ErrUnsigned) → 		return trust.Manifest{}, fmt.Errorf("%w", err)
func TestApplySigned_SignedRefuse_WrongKeyLeavesTarget(t *testing.T) {
	t.Parallel()
	r := newSignedRelease(t)
	_, other := newKey(t)
	r.signKey = other
	p := target(t)
	err := r.serve(t).ApplySigned(t.Context(), available, p, r.root, installedAt("v9.400.0"))
	if !errors.Is(err, ErrUnsigned) {
		t.Fatalf("got %v, want ErrUnsigned", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q after a refusal", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/signed.go | 	case n != m.Size || hex.EncodeToString(hash.Sum(nil)) != m.SHA256: → 	case n != m.Size || hex.EncodeToString(hash.Sum(nil)) == "":
func TestApplySigned_SignedSHA_TamperedBytesRefused(t *testing.T) {
	t.Parallel()
	r := newSignedRelease(t)
	r.served = []byte("zcp 9.500.0 binarX")
	p := target(t)
	if err := r.serve(t).ApplySigned(t.Context(), available, p, r.root, installedAt("v9.400.0")); err == nil {
		t.Fatal("bytes that are not the manifest's were taken")
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/signed.go | 	if !isNewer(have, m.Version) { → 	if false {
func TestApplySigned_SignedHigher_NewerInstalledKept(t *testing.T) {
	t.Parallel()
	r := newSignedRelease(t)
	p := target(t)
	if err := r.serve(t).ApplySigned(t.Context(), available, p, r.root, installedAt("v9.600.0")); err == nil {
		t.Fatal("an update older than the installed zcp was renamed over it")
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q, want the newer installed one kept", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/signed.go | 		if errors.Is(err, ErrNoAsset) { → 		if false {
func TestApplySigned_SignedNomanifest_Unsigned(t *testing.T) {
	t.Parallel()
	r := newSignedRelease(t)
	r.noSig = true
	p := target(t)
	if err := r.serve(t).ApplySigned(t.Context(), available, p, r.root, installedAt("v9.400.0")); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("got %v, want ErrUnsigned for a release without a manifest", err)
	}
}
