package mate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/zeropsio/zcp/internal/release"
)

const (
	// SupportedContract is the zcp<->mate contract number this build drives
	// (docs/mate-contract.md). A manifest declaring a different
	// number is refused before any download — the one case where an old zcp
	// deliberately stays on the mate it has. Contract 2 is the project key:
	// the Mate links to HQ with it instead of an enrollment.
	SupportedContract = 2

	// MinimumMateVersion is the oldest mate release this zcp still drives.
	// It moves only when a contract fact changes, never for a routine
	// release. 0.14.0 is the first release that judges a stand-up by its
	// zcp process (PID + start) instead of the heartbeat this zcp no longer
	// writes; it also keeps a link to HQ, so zcp treats a Mate as HQ's
	// whatever its link. 0.15.119 is the first release
	// that accepts the envelope's stages[] and devServers[], which zcp
	// sends in place of stageHostname/stageSetupName. 0.15.153 is the first release that draws
	// zerops_origin's ask and tells the agent how it ended: an older one
	// shows a plain call, and the agent waits on a card it never draws.
	// 0.16.0 is the first contract-2 release: it links with the project key
	// and its package declares the HQ origin. 0.16.40 still lacks Observe
	// credential delivery; 0.16.41 is required for the frame receiver and
	// file writer used by strict HQ reads. 0.16.54 is the first rev 7
	// release: it answers HQ's tokened tickets; an older Mate is refused
	// every ticket by rev 7 HQ. 0.16.154 keeps the link's Mate state in the
	// file zcp reads (docs/mate-contract.md). 0.16.195 is the first release that keeps no
	// member list: it makes no member search at Zerops and sends HQ no
	// person hint (docs/spec-mate.md §3.13), and no longer passes --refresh.
	// 0.16.533 is the first with the fenced exit and the candidate's closed
	// admission the in-place updater needs (docs/mate-contract.md, the updater seam).
	MinimumMateVersion = "0.16.533"

	// SecretAskMateVersion is the first mate release whose engine opens a
	// card for a stage or production secret (`zerops_propose_env
	// secret=true`, docs/spec-mate.md §2.11): an older Mate shows the call
	// as a plain row and nobody is asked, so zcp refuses the ask there
	// (CarriesSecretAsk). Set at mate's release.
	SecretAskMateVersion = "0.16.224"

	// CardRestartMateVersion is the first mate release whose ask card, in the
	// Mate's own project, restarts the running services that read a saved
	// value and tells the agent which: zcp tells the agent to restart nothing
	// itself only from it on (CarriesCardRestart); an older card restarts
	// nothing, so the agent restarts them. Set at mate's release.
	CardRestartMateVersion = "0.16.226"

	// BoardMateVersion is the first mate release whose engine opens a board
	// ask from `zerops_board_propose`'s answer and draws its card, whose Put
	// on board writes the task (docs/spec-mate.md §6.11): an older Mate shows
	// the call as a plain row and nobody can put the task on the board, so
	// zcp refuses the proposal there (CarriesBoard). Set at mate's release.
	BoardMateVersion = "0.16.346"

	// BoardPlanMateVersion is the first mate release whose board ask draws a
	// plan — several tasks with their needs — as one card whose Put on board
	// writes them all (docs/spec-mate.md §6.11): an older Mate draws no plan,
	// so zcp refuses one there and the agent proposes its tasks one by one
	// (CarriesBoardPlan). Set at mate's release.
	BoardPlanMateVersion = "0.16.359"

	// BoardForMateVersion is the first mate release whose board ask draws a
	// Chief's task named for another Mate (`proposed.board.for`) and puts it
	// on that Mate's application's board for it (docs/spec-mate.md §6.11): an
	// older Mate draws no such card, so zcp refuses the proposal there
	// (CarriesBoardFor). Set at mate's release.
	BoardForMateVersion = "0.16.783"

	// McpWakeMateVersion is the first mate release that wakes the
	// conversation which proposed an MCP server once the person finished its
	// card (`zerops_propose_mcp`): zcp tells the agent it is woken only from
	// it on (CarriesMcpWake); an older Mate tells the agent with the person's
	// next message, so the agent waits for it. Set at mate's release.
	McpWakeMateVersion = "0.16.664"

	// defaultManifestURL is GitHub's own "latest release" redirect for the
	// fork's stable release asset. The fork's release workflow triggers only
	// on stable v<major>.<minor>.<patch> tags, so this is the stable
	// channel — a nightly never produces a "latest release". GitHub caches
	// the redirect by its URL for about two minutes after a publish, and a read
	// accepts that delay: a query of its own on every read made each read count
	// against GitHub's anonymous limit, which the Mates share through their
	// egress IP, and it answered HTTP 429 to most of them (2026-12-11).
	defaultManifestURL = "https://github.com/zeropsio/mate/releases/latest/download/stable.json"

	// manifestURLEnvOverride lets a test or a private deploy point
	// DesiredRelease at a different manifest.
	manifestURLEnvOverride = "ZCP_MATE_MANIFEST_URL"

	// publishedReleaseURL is the latest release's release.json: what a zcp
	// release is gated on (CheckPublishedRelease).
	publishedReleaseURL = "https://github.com/zeropsio/mate/releases/latest/download/release.json"

	// manifestFetchTimeout bounds the manifest GET — one small JSON file,
	// nowhere near InstallTimeout's budget for the tarball + npm install.
	manifestFetchTimeout = 5 * time.Second

	// publishedReleaseFetchTimeout bounds the release gate's GET: GitHub's
	// first redirect to a just-published asset can take over 7 s, and a
	// release waits on this read rather than a running Mate.
	publishedReleaseFetchTimeout = 30 * time.Second

	lastReadFileName = "manifest.json"
)

// Manifest names one installable mate release, as published in the fork's
// stable.json release asset (docs/mate-contract.md, the release manifest).
type Manifest struct {
	Version     string    `json:"version"`
	Asset       string    `json:"asset"`
	URL         string    `json:"url"`
	SHA256      string    `json:"sha256"`
	Size        int64     `json:"size"`
	Contract    int       `json:"contract"`
	PublishedAt time.Time `json:"publishedAt"`
}

// ManifestURL is where DesiredRelease fetches the release manifest from.
// ZCP_MATE_MANIFEST_URL overrides it — tests and private deploys — read
// through the live env store (LiveLookup), so status, the start job and the
// keep job read one value whatever environment systemd or the server gave them.
func ManifestURL() string {
	if v := strings.TrimSpace(LiveLookup(LiveEnvStorePath)(manifestURLEnvOverride)); v != "" {
		return v
	}
	return defaultManifestURL
}

// lastReadPath is where DesiredRelease records the manifest it last read and
// validated: ~/.zcp/mate/manifest.json. Only LastReadRelease reads it.
func lastReadPath() string { return filepath.Join(Prefix(), lastReadFileName) }

// ContractMismatchError reports a manifest declaring a contract number this
// zcp build does not know — refused before any download (spec-mate.md
// §2.1c; docs/mate-contract.md).
type ContractMismatchError struct {
	Manifest  int
	Supported int
}

func (e *ContractMismatchError) Error() string {
	return fmt.Sprintf("mate release manifest declares contract %d, this zcp build supports contract %d", e.Manifest, e.Supported)
}

// VersionTooOldError reports a manifest version below MinimumMateVersion,
// the oldest release this zcp still drives.
type VersionTooOldError struct {
	Version string
	Minimum string
}

func (e *VersionTooOldError) Error() string {
	return fmt.Sprintf("mate release manifest version %s is older than the minimum this zcp drives (%s)", e.Version, e.Minimum)
}

var sha256HexPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// validateManifest checks a freshly fetched manifest before it is trusted or
// recorded (docs/mate-contract.md, the release manifest): the
// contract this build knows, a version floor, a well-formed digest, and an
// https URL. There is no deeper trust chain than this — see the spec section
// for why.
func validateManifest(m Manifest) error {
	if m.Contract != SupportedContract {
		return &ContractMismatchError{Manifest: m.Contract, Supported: SupportedContract}
	}
	cmp, err := compareSemver(m.Version, MinimumMateVersion)
	if err != nil {
		return fmt.Errorf("mate release manifest: %w", err)
	}
	if cmp < 0 {
		return &VersionTooOldError{Version: m.Version, Minimum: MinimumMateVersion}
	}
	if !sha256HexPattern.MatchString(m.SHA256) {
		return fmt.Errorf("mate release manifest: sha256 %q is not 64 hex characters", m.SHA256)
	}
	if !strings.HasPrefix(m.URL, "https://") {
		return fmt.Errorf("mate release manifest: url %q is not https", m.URL)
	}
	return nil
}

// DesiredRelease is the release list's one release: the fork's current stable
// release, read from ManifestURL() on every call (spec-mate.md §2.1c) rather
// than a version compiled into zcp or a copy read earlier. There is no
// fallback — an unreachable or invalid manifest is returned as an error and
// the caller decides how to degrade (MD-10).
func DesiredRelease(ctx context.Context, client *http.Client) (Manifest, error) {
	m, err := fetchManifest(ctx, client, ManifestURL(), "")
	if err == nil {
		err = validateManifest(m)
	}
	read, _ := LastReadRelease()
	if err != nil {
		err = fmt.Errorf("couldn't check: %w", err)
		read.Failure, read.FailedAt = err.Error(), time.Now().UTC()
		writeLastRead(read)
		return Manifest{}, err
	}
	writeLastRead(LastRead{Manifest: m, ReadAt: time.Now().UTC()})
	return m, nil
}

// CheckPublishedRelease gates a zcp release on the Mate already published to
// the canonical stable channel: the latest release's release.json, the file the
// release loader and HQ read (stable.json is the uncrossed updater's alone and
// is no longer published). Release authorization never uses the last read or
// the installation URL override: neither proves what new containers fetch.
// A non-empty githubToken signs the request in: anonymous github.com downloads
// from runners can connect and never answer. net/http drops the header when the
// download redirects off github.com.
func CheckPublishedRelease(ctx context.Context, client *http.Client, githubToken string) (Manifest, error) {
	raw, err := fetchBody(ctx, client, publishedReleaseURL, githubToken, publishedReleaseFetchTimeout)
	if err != nil {
		return Manifest{}, fmt.Errorf("check published Mate: %w", err)
	}
	r, err := release.Parse(raw)
	if err != nil {
		return Manifest{}, fmt.Errorf("check published Mate: %w", err)
	}
	if r.Component != "mate" {
		return Manifest{}, fmt.Errorf("check published Mate: %s names component %q, not mate", release.File, r.Component)
	}
	cmp, err := compareSemver(r.Version, MinimumMateVersion)
	if err != nil {
		return Manifest{}, fmt.Errorf("check published Mate: mate release manifest: %w", err)
	}
	if cmp < 0 {
		return Manifest{}, fmt.Errorf("check published Mate: %w", &VersionTooOldError{Version: r.Version, Minimum: MinimumMateVersion})
	}
	for _, a := range r.Assets {
		if a.OS == "linux" && a.Arch == "amd64" && a.Of == "" {
			return Manifest{Version: r.Version, Asset: a.Name, SHA256: a.SHA256, Size: a.Size}, nil
		}
	}
	return Manifest{}, fmt.Errorf("check published Mate: %s %s names no linux-amd64 asset", release.File, r.Version)
}

// fetchManifest reads the manifest from url, unvalidated; an empty githubToken
// keeps the request anonymous.
func fetchManifest(ctx context.Context, client *http.Client, url, githubToken string) (Manifest, error) {
	raw, err := fetchBody(ctx, client, url, githubToken, manifestFetchTimeout)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse mate release manifest: %w", err)
	}
	return m, nil
}

// fetchBody reads one small JSON file from url within timeout.
func fetchBody(ctx context.Context, client *http.Client, url, githubToken string, timeout time.Duration) ([]byte, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build mate manifest request: %w", err)
	}
	if githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+githubToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s did not answer: %w", req.URL.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// The host that answered, past GitHub's redirect to the asset.
		return nil, fmt.Errorf("%s answered HTTP %d", resp.Request.URL.Host, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read mate release manifest: %w", err)
	}
	return raw, nil
}

// writeLastRead records read for LastReadRelease, best effort: written under
// a temporary name of its own and renamed, so a reader sees the old record or
// the new one, never a part of either.
func writeLastRead(read LastRead) {
	data, err := json.Marshal(read)
	if err != nil {
		return
	}
	dir := filepath.Dir(lastReadPath())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(lastReadPath())+".*")
	if err != nil {
		return
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), lastReadPath())
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
}

// compareSemver compares full, unprefixed semantic versions, including
// prerelease precedence and build metadata. Private release manifests use the
// same ordering and minimum-version gate as stable releases.
func compareSemver(a, b string) (int, error) {
	av, err := parseSemver(a)
	if err != nil {
		return 0, fmt.Errorf("version %q: %w", a, err)
	}
	bv, err := parseSemver(b)
	if err != nil {
		return 0, fmt.Errorf("version %q: %w", b, err)
	}
	return semver.Compare(av, bv), nil
}

// CarriesSecretAsk reports whether the installed mate version (a release, or
// a dev build judged by the release it was cut from) opens a card for a
// stage or production secret. An unreadable version carries nothing.
func CarriesSecretAsk(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, SecretAskMateVersion)
}

// CarriesCardRestart reports whether the installed mate version's ask card
// restarts a saved value's readers in the Mate's own project. An unreadable
// version carries nothing.
func CarriesCardRestart(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, CardRestartMateVersion)
}

// CarriesBoard reports whether the installed mate version draws the board
// card for a proposed task. An unreadable version carries nothing.
func CarriesBoard(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, BoardMateVersion)
}

// CarriesBoardPlan reports whether the installed mate version draws a plan
// of tasks as one board card. An unreadable version carries nothing.
func CarriesBoardPlan(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, BoardPlanMateVersion)
}

// CarriesBoardFor reports whether the installed mate version draws a
// Chief's board card for another Mate. An unreadable version carries nothing.
func CarriesBoardFor(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, BoardForMateVersion)
}

// CarriesMcpWake reports whether the installed mate version wakes the
// proposing conversation once an MCP card is finished. An unreadable
// version carries nothing.
func CarriesMcpWake(installed string) bool {
	core, _, _ := strings.Cut(installed, "-")
	return carriesParts(core, McpWakeMateVersion)
}

func carriesParts(minimum, accepting string) bool {
	cmp, err := compareSemver(minimum, accepting)
	return err == nil && cmp >= 0
}

// VersionOlder reports whether installed names a strictly older release
// than latest, by semantic version precedence — what `zcp mate
// status` answers updateAvailable from. A version that fails to parse on
// either side answers false rather than guessing.
func VersionOlder(installed, latest string) bool {
	cmp, err := compareSemver(installed, latest)
	return err == nil && cmp < 0
}

func parseSemver(v string) (string, error) {
	// x/mod also accepts abbreviated vMAJOR and vMAJOR.MINOR; release
	// manifests require all three components and never a leading v.
	core, _, _ := strings.Cut(v, "-")
	core, _, _ = strings.Cut(core, "+")
	prefixed := "v" + v
	if strings.Count(core, ".") != 2 || !semver.IsValid(prefixed) {
		return "", fmt.Errorf("not a full unprefixed semantic version")
	}
	return prefixed, nil
}

// LastRead is the release list as DesiredRelease last read it: the manifest
// of its last good read and when that was, and, when the newest read failed
// after it, that failure and when.
type LastRead struct {
	Manifest
	ReadAt   time.Time `json:"readAt,omitzero"`
	Failure  string    `json:"failure,omitempty"`
	FailedAt time.Time `json:"failedAt,omitzero"`
}

// LastReadRelease is the release list DesiredRelease last read, without
// network IO; good reports a last good manifest still valid for this build
// (an earlier zcp validated it against its own floor and contract), and a
// newer failure is in Failure either way. Only `zcp mate status` answers
// from it, for a reader that must not wait on the network and for the time
// and version of the last good read (spec-mate.md §2.1c); no decision about
// which version runs reads it.
func LastReadRelease() (read LastRead, good bool) {
	data, err := os.ReadFile(lastReadPath())
	if err != nil || json.Unmarshal(data, &read) != nil {
		return LastRead{}, false
	}
	if validateManifest(read.Manifest) != nil {
		return LastRead{Failure: read.Failure, FailedAt: read.FailedAt}, false
	}
	return read, true
}
