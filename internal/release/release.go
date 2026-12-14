// Package release reads a release's release.json (loader design C8): the plain metadata each
// release of zcp, the Mate and the loader publishes beside its assets. It is integrity, not trust:
// the file comes over TLS from the same release as the bytes it names, and nothing in it is signed.
package release

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// File is the asset name every release publishes its metadata under.
const File = "release.json"

// ErrBad is a release.json that misses a required field: the release is refused as bad-release.
var ErrBad = errors.New("bad-release")

// Asset is one published file of a release.
type Asset struct {
	Name   string `json:"name"`
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Encoding and Of make a packed asset: Of's bytes compressed by Encoding (EncodingZstd), listed
	// after Of (the loader's release.Asset; mate-release lists <asset>.zst so).
	Encoding string `json:"encoding,omitempty"`
	Of       string `json:"of,omitempty"`
}

// EncodingZstd is a packed asset compressed by zstd with a window of at most 128 MiB (zstd --long=27).
const EncodingZstd = "zstd"

// Release is the part of release.json zcp reads; unknown fields are ignored (forward compatible).
type Release struct {
	Schema       int      `json:"schema"`
	Repository   string   `json:"repository"`
	Component    string   `json:"component"`
	Version      string   `json:"version"`
	Channel      string   `json:"channel"`
	Assets       []Asset  `json:"assets"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Parse reads release.json; a missing required field (repository, component, version, channel,
// assets each with name, size and sha256) is ErrBad.
func Parse(raw []byte) (Release, error) {
	var r Release
	if err := json.Unmarshal(raw, &r); err != nil {
		return Release{}, fmt.Errorf("%s: %w: %w", File, err, ErrBad)
	}
	missing := func(what string) (Release, error) {
		return Release{}, fmt.Errorf("%s names no %s: %w", File, what, ErrBad)
	}
	switch {
	case r.Repository == "":
		return missing("repository")
	case r.Component == "":
		return missing("component")
	case r.Version == "":
		return missing("version")
	case r.Channel == "":
		return missing("channel")
	case len(r.Assets) == 0:
		return missing("assets")
	}
	for _, a := range r.Assets {
		if sum, err := hex.DecodeString(a.SHA256); a.Name == "" || a.Size <= 0 || err != nil || len(sum) != sha256.Size {
			return missing(fmt.Sprintf("name, size and sha256 for asset %q", a.Name))
		}
	}
	return r, nil
}

// Asset is the entry naming file name.
func (r Release) Asset(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return Asset{}, false
}

// Packed is the zstd-packed form of asset name, when the release lists one.
func (r Release) Packed(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if a.Of == name && a.Encoding == EncodingZstd {
			return a, true
		}
	}
	return Asset{}, false
}

// Check says whether body has the asset's size and sha256.
func (a Asset) Check(body []byte) error {
	s := sha256.Sum256(body)
	if got := hex.EncodeToString(s[:]); int64(len(body)) != a.Size || got != a.SHA256 {
		return fmt.Errorf("%s: sha256 %s size %d, %s names %s size %d", a.Name, got, len(body), File, a.SHA256, a.Size)
	}
	return nil
}
