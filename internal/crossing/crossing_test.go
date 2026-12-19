package crossing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/release"
	"github.com/zeropsio/zcp/internal/testexec"
)

func entry(asset string, body []byte) release.Asset {
	s := sha256.Sum256(body)
	return release.Asset{Name: asset, OS: "linux", Arch: "amd64", Size: int64(len(body)), SHA256: hex.EncodeToString(s[:])}
}

// carriedAssets are the bootstrap, the loader and the release.json naming both.
func carriedAssets(t *testing.T) Assets {
	t.Helper()
	boot, ldr := []byte("#!boot"), []byte("loader binary")
	meta, err := json.Marshal(release.Release{Schema: 1, Repository: "zeropsio/mate-loader", Component: "loader", Version: "1.0.0", Channel: "stable",
		Assets: []release.Asset{entry(BootAsset, boot), entry(LoaderAsset, ldr)}})
	if err != nil {
		t.Fatal(err)
	}
	return Assets{Boot: boot, Loader: ldr, Release: meta, Repository: "zeropsio/mate-loader"}
}

type world struct {
	host      Host
	cmds      []string
	fail      string // a command prefix that fails
	noFold    bool   // the loader's first run does not fold import.json
	noServe   bool   // the loader's server never serves (its first start fails)
	busy      error  // today's Mate's drain answer: nil is idle
	todayDown bool   // today's server is not running
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{}
	base := t.TempDir()
	w.host = Host{
		Store: loader.Store{Dir: filepath.Join(base, "loader")}, UnitDir: filepath.Join(base, "units"), StageDir: filepath.Join(base, "stage"),
		Home: filepath.Join(base, "home"), ZCPLink: "/usr/local/bin/zcp",
		Run: func(_ context.Context, name string, args ...string) error {
			c := strings.TrimSpace(filepath.Base(name) + " " + strings.Join(args, " "))
			w.cmds = append(w.cmds, c)
			if w.fail != "" && strings.HasPrefix(c, w.fail) {
				return errors.New("failed")
			}
			if c == "systemctl is-active --quiet "+TodayServer && w.todayDown {
				return errors.New("inactive")
			}
			if strings.HasPrefix(c, "mate-boot install") && !w.noFold {
				w.fold(t) // mate-boot install wakes the loader, whose first run folds the import
			}
			return nil
		},
		Log:        func(string) {},
		ImportWait: 50 * time.Millisecond,
		ServeWait:  50 * time.Millisecond,
		Drain: func(context.Context) error {
			w.cmds = append(w.cmds, "drain")
			return w.busy
		},
		Undrain: func(context.Context) error {
			w.cmds = append(w.cmds, "undrain")
			return nil
		},
	}
	if err := os.MkdirAll(w.host.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

// state is state.json as the loader's first run leaves it: serving, unless its server never started.
func (w *world) state() []byte {
	if w.noServe {
		return []byte(`{"schema":1,"serving":null}`)
	}
	return []byte(`{"schema":1,"serving":"0.16.616"}`)
}

// fold is the loader's first run: state.json written, import.json folded and deleted.
func (w *world) fold(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(w.host.Store.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.host.Store.StatePath(), w.state(), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(w.host.Store.ImportPath())
}

func index(cmds []string, prefix string) int {
	return slices.IndexFunc(cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func noOld() (Old, error) { return Old{MateVersion: "0.16.700", MatePath: "/m"}, nil }

// witness: internal/crossing/crossing.go | 		if err := entry.Check(f.body); err != nil { → 		if err := entry.Check(f.body); false && err != nil {
func TestCross_CrossVerify_RefusesBeforeAnyEffect(t *testing.T) {
	w := newWorld(t)
	a := carriedAssets(t)
	a.Loader = []byte("another loader binary")
	err := Cross(context.Background(), w.host, a, noOld)
	if err == nil || len(w.cmds) != 0 {
		t.Fatalf("err %v cmds %v, want a refusal and no command", err, w.cmds)
	}
	if _, statErr := os.Stat(w.host.StageDir); statErr == nil {
		t.Fatal("files were staged from assets that do not verify")
	}
}

// witness: internal/crossing/crossing.go | if err := h.retire(ctx); err != nil { → if err := error(nil); err != nil {
func TestCross_CrossOrder_QuiesceImportInstallRetireWake(t *testing.T) {
	w := newWorld(t)
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	stop, install, mask := index(w.cmds, "systemctl stop zcp-update.timer"), index(w.cmds, "mate-boot install --from "+w.host.StageDir), index(w.cmds, "systemctl mask")
	if stop < 0 || install < stop || mask < install || w.cmds[len(w.cmds)-1] != "systemctl start --no-block "+loader.WakeUnit {
		t.Fatalf("commands %v, want today's timer stopped, then mate-boot install, then the masks, the wake last", w.cmds)
	}
	if !slices.Contains(w.cmds, "systemctl mask zcp-update.timer") {
		t.Fatalf("commands %v, want today's timer masked", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 		return fmt.Errorf("cross: mate-boot install: %w", err) → 		return nil
func TestCross_CrossBootfail_TodaysUpdaterRunsAgain(t *testing.T) {
	w := newWorld(t)
	w.fail = "mate-boot install"
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err == nil {
		t.Fatal("a failed mate-boot install crossed")
	}
	if index(w.cmds, "systemctl disable") >= 0 || index(w.cmds, "systemctl mask") >= 0 {
		t.Fatalf("commands %v: today's units were retired after a failed install", w.cmds)
	}
	if !slices.Contains(w.cmds, "systemctl start zcp-update.timer") || !slices.Contains(w.cmds, "undrain") {
		t.Fatalf("commands %v, want today's timer started again and today's server reopened", w.cmds)
	}
	if _, err := os.Stat(w.host.Store.ImportPath()); err == nil {
		t.Fatal("import.json kept after a failed install: the next crossing would import a stale state")
	}
}

// witness: internal/crossing/crossing.go | 			h.resume(ctx) → 			_ = ctx
func TestCross_CrossQuiesce_RefusedImportResumesToday(t *testing.T) {
	w := newWorld(t)
	refused := func() (Old, error) { return Old{}, errors.New("today's updater is mid-transaction") }
	if err := Cross(context.Background(), w.host, carriedAssets(t), refused); err == nil {
		t.Fatal("a refused import crossed")
	}
	want := []string{"systemctl stop zcp-update.timer", "systemctl stop zcp-mate-fuse.timer", "systemctl start zcp-update.timer", "systemctl start zcp-mate-fuse.timer"}
	if !slices.Equal(w.cmds, want) {
		t.Fatalf("commands %v, want %v (stopped while the stores are read, started again, nothing installed)", w.cmds, want)
	}
}

// witness: internal/crossing/crossing.go | 			return fmt.Errorf("cross: the loader has not folded import.json within %s; today's server starts again: run zcp cross-loader again (journalctl -u %s)", wait, loader.WakeUnit) → 			return nil
func TestCross_CrossFold_ServerBootableUntilImported(t *testing.T) {
	w := newWorld(t)
	w.noFold = true
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err == nil || !strings.Contains(err.Error(), "has not folded import.json") {
		t.Fatalf("got %v, want the crossing to stop on the import the loader never folded", err)
	}
	if index(w.cmds, "systemctl disable") >= 0 || index(w.cmds, "systemctl mask") >= 0 {
		t.Fatalf("commands %v: today's units retired before the loader folded the import", w.cmds)
	}
	w.fold(t)
	w.cmds = nil
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatalf("the next call, once folded: %v", err)
	}
	if !slices.Contains(w.cmds, "systemctl mask zerops@mate.service") {
		t.Fatalf("commands %v, want the resumed crossing to retire today's server", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 	if err := h.Drain(ctx); err != nil { → 	if err := error(nil); err != nil {
func TestCross_CrossDrain_DrainedBeforeInstallRetiredOnceServing(t *testing.T) {
	w := newWorld(t)
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	drain, install, mask := index(w.cmds, "drain"), index(w.cmds, "mate-boot install"), index(w.cmds, "systemctl mask "+TodayServer)
	if drain < 0 || install < drain || mask < install || index(w.cmds, "systemctl stop "+TodayServer) >= 0 || slices.Contains(w.cmds, "undrain") {
		t.Fatalf("commands %v, want today's server drained, the loader installed, then the server retired once the loader's serves", w.cmds)
	}
	w = newWorld(t)
	w.busy = errors.New("busy: a turn runs")
	err := Cross(context.Background(), w.host, carriedAssets(t), noOld)
	if err == nil || !strings.Contains(err.Error(), "busy: a turn runs") {
		t.Fatalf("err %v, want the busy refusal", err)
	}
	for _, never := range []string{"systemctl stop " + TodayServer, "mate-boot install", "systemctl mask", "systemctl disable"} {
		if index(w.cmds, never) >= 0 {
			t.Fatalf("commands %v: a busy Mate's crossing ran %q", w.cmds, never)
		}
	}
	if _, err := os.Stat(w.host.Store.ImportPath()); err == nil || !slices.Contains(w.cmds, "systemctl start zcp-update.timer") {
		t.Fatalf("commands %v: a busy refusal left import.json or today's timers stopped", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 	if h.Run(ctx, "systemctl", "is-active", "--quiet", TodayServer) != nil { → 	if false && h.Run(ctx, "systemctl", "is-active", "--quiet", TodayServer) != nil {
func TestCross_CrossServerDown_NoDrain(t *testing.T) {
	w := newWorld(t)
	w.todayDown = true
	w.busy = errors.New("busy: would be asked")
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.cmds, "drain") || slices.Contains(w.cmds, "systemctl stop "+TodayServer) {
		t.Fatalf("commands %v: a server that does not run was drained or stopped", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 		if u == TodayServer { → 		if u == "" {
func TestCross_CrossServer_MaskedNotStopped(t *testing.T) {
	w := newWorld(t)
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"systemctl disable zerops@mate.service", "systemctl mask zerops@mate.service", "systemctl disable --now zcp-update.timer", "systemctl disable --now zcp-update.service"} {
		if !slices.Contains(w.cmds, want) {
			t.Errorf("commands lack %q", want)
		}
	}
	if slices.Contains(w.cmds, "systemctl disable --now zerops@mate.service") {
		t.Errorf("commands %v stop today's server", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 			if err := os.Remove(path); err != nil { → 			if err := error(nil); err != nil {
func TestCross_CrossMask_RegularFileRemovedFirst(t *testing.T) {
	w := newWorld(t)
	unit := filepath.Join(w.host.UnitDir, "zcp-update.timer")
	if err := os.WriteFile(unit, []byte("[Timer]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(unit); err == nil {
		t.Fatal("the regular unit file is still there when its name is masked")
	}
}

// witness: internal/crossing/crossing.go | 	if _, err := os.Stat(path); err == nil { → 	if _, err := os.Stat(path); err == nil && false {
func TestCross_CrossImport_CarriesAndKeeps(t *testing.T) {
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	in := BuildImport(Old{
		MateVersion: "0.16.700", MatePath: "/home/zerops/.zcp/mate/versions/0.16.700",
		ZCPVersion: "9.427.0", ZCPPath: "/home/zerops/.zcp/zcp/versions/9.427.0/zcp", ZCPSHA256: "ab",
		FailedZCP: "9.428.0", FailedAt: at, PinReason: "testing", PinUntil: at.Add(time.Hour),
	})
	if in.Committed["zcp"].Path != "/home/zerops/.zcp/zcp/versions/9.427.0/zcp" || in.Committed["mate"].Version != "0.16.700" {
		t.Errorf("committed %+v", in.Committed)
	}
	if len(in.Failed) != 1 || in.Failed[0] != (ImportedFailure{Component: "zcp", Version: "9.428.0", Class: "bad-artifact", Why: "rolled back by zcp's in-place updater", At: "2026-12-12T10:00:00Z"}) {
		t.Errorf("failed %+v", in.Failed)
	}
	if in.Pin == nil || in.Pin.Until != "2026-12-12T11:00:00Z" || len(in.Requests) != 0 {
		t.Errorf("pin %+v requests %+v", in.Pin, in.Requests)
	}

	w := newWorld(t)
	w.noFold = true
	_ = Cross(context.Background(), w.host, carriedAssets(t), noOld)
	first, err := os.ReadFile(w.host.Store.ImportPath())
	if err != nil {
		t.Fatal(err)
	}
	second := func() (Old, error) { return Old{MateVersion: "0.16.999"}, nil }
	_ = Cross(context.Background(), w.host, carriedAssets(t), second)
	if again, _ := os.ReadFile(w.host.Store.ImportPath()); string(again) != string(first) {
		t.Fatalf("a second call rewrote import.json: %s", again)
	}
}

// witness: internal/crossing/crossing.go | 	crossed := h.Store.Crossed() → 	crossed := false
func TestCross_CrossDone_InstallAgainNoImport(t *testing.T) {
	w := newWorld(t)
	w.todayDown = true // a crossed container's today's server is stopped and masked
	if err := os.MkdirAll(w.host.Store.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.host.Store.StatePath(), []byte(`{"schema":1,"serving":"0.16.616"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	if index(w.cmds, "mate-boot install --from ") < 0 || slices.Contains(w.cmds, "drain") {
		t.Errorf("commands %v, want mate-boot install again (it restores a missing loader/good)", w.cmds)
	}
	if _, err := os.Stat(w.host.Store.ImportPath()); err == nil || slices.Contains(w.cmds, "systemctl stop zcp-update.timer") {
		t.Errorf("commands %v: a crossed container was quiesced or imported again", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 	if len(a.Boot) == 0 || len(a.Loader) == 0 || len(a.Release) == 0 { → 	if false {
func TestVerify_CrossNoassets_ErrNoAssets(t *testing.T) {
	if err := (Assets{}).Verify(); !errors.Is(err, ErrNoAssets) {
		t.Fatalf("got %v, want ErrNoAssets", err)
	}
}

// witness: internal/crossing/crossing.go | var OldZCPPaths = []string{".local/bin/zcp"} → var OldZCPPaths = []string{".local/bin/zcp", ".zcp/zcp/last-good"}
func TestCross_CrossRelink_LocalBinOnlyLastGoodKept(t *testing.T) {
	w := newWorld(t)
	home := w.host.Home
	for _, d := range []string{".local/bin", ".zcp/zcp/versions/9.427.0"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := testexec.WriteFile(filepath.Join(home, ".local/bin/zcp"), []byte("old zcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("versions/9.427.0", filepath.Join(home, ".zcp/zcp/last-good")); err != nil {
		t.Fatal(err)
	}
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(filepath.Join(home, ".local/bin/zcp")); err != nil || to != "/usr/local/bin/zcp" {
		t.Errorf(".local/bin/zcp points at %q (%v), want /usr/local/bin/zcp", to, err)
	}
	if to, err := os.Readlink(filepath.Join(home, ".zcp/zcp/last-good")); err != nil || to != "versions/9.427.0" {
		t.Errorf("last-good points at %q (%v), want its version directory kept (last-good/zcp must still resolve)", to, err)
	}
}

// witness: internal/crossing/crossing.go | 		failedAt = o.Now → 		failedAt = time.Time{}
func TestBuildImport_CrossImportTime_UndatedMarkTakesNow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 10, 13, 21, 0, time.UTC)
	in := BuildImport(Old{FailedMate: "0.16.541", FailedZCP: "v9.363.0", Now: now})
	if len(in.Failed) != 2 {
		t.Fatalf("failed %+v", in.Failed)
	}
	for _, f := range in.Failed {
		if _, err := time.Parse(time.RFC3339, f.At); err != nil || f.At != "2026-12-13T10:13:21Z" {
			t.Errorf("%s %s at %q, want the read time as RFC3339 (%v)", f.Component, f.Version, f.At, err)
		}
	}
}

// witness: internal/crossing/crossing.go | 		return ErrNotCrossed → 		return nil
func TestReinstall_CrossReinstall_InstallAndWakeOnly(t *testing.T) {
	w := newWorld(t)
	if err := Reinstall(context.Background(), w.host, carriedAssets(t)); !errors.Is(err, ErrNotCrossed) || len(w.cmds) != 0 {
		t.Fatalf("uncrossed: err %v cmds %v, want ErrNotCrossed and no command", err, w.cmds)
	}
	if err := os.MkdirAll(w.host.Store.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.host.Store.StatePath(), []byte(`{"schema":1,"serving":"0.16.616"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Reinstall(context.Background(), w.host, carriedAssets(t)); err != nil {
		t.Fatal(err)
	}
	want := []string{"mate-boot install --from " + w.host.StageDir, "systemctl start --no-block " + loader.WakeUnit}
	if !slices.Equal(w.cmds, want) {
		t.Fatalf("commands %v, want %v", w.cmds, want)
	}
	if _, err := os.Stat(w.host.Store.ImportPath()); err == nil {
		t.Error("a reinstall wrote import.json")
	}
	for _, f := range []string{BootFile, LoaderFile, ReleaseFile} {
		if _, err := os.Stat(filepath.Join(w.host.StageDir, f)); err != nil {
			t.Errorf("staged %s: %v", f, err)
		}
	}
}

// witness: internal/crossing/crossing.go | 		in.Committed[loader.ComponentZCP] = ImportedVersion{Version: loader.BareVersion(o.ZCPVersion), SHA256: o.ZCPSHA256, Path: o.ZCPPath} → 		in.Committed[loader.ComponentZCP] = ImportedVersion{Version: o.ZCPVersion, SHA256: o.ZCPSHA256, Path: o.ZCPPath}
func TestBuildImport_CrossBare_TagsLoseTheirV(t *testing.T) {
	t.Parallel()
	in := BuildImport(Old{ZCPVersion: "v9.427.0", ZCPPath: "/home/zerops/.zcp/zcp/versions/v9.427.0/zcp", FailedZCP: "v9.428.0", Now: time.Now()})
	if in.Committed["zcp"].Version != "9.427.0" || in.Committed["zcp"].Path != "/home/zerops/.zcp/zcp/versions/v9.427.0/zcp" {
		t.Errorf("committed %+v, want the bare version and the path as it is", in.Committed["zcp"])
	}
	if len(in.Failed) != 1 || in.Failed[0].Version != "9.428.0" {
		t.Errorf("failed %+v, want the bare version the loader keys its marks by", in.Failed)
	}
}

// witness: internal/crossing/crossing.go | 			return fmt.Errorf("crossing failed: the loader's server has not served within %s (a hang); the Mate serves nothing until it is fixed forward (journalctl -u mate-server@a -u %s)", wait, loader.WakeUnit) → 			return nil
func TestCross_CrossHang_StartHangReportsFailed(t *testing.T) {
	w := newWorld(t)
	w.noServe = true
	w.fail = "systemctl is-failed" // no slot failed: the start hangs
	err := Cross(context.Background(), w.host, carriedAssets(t), noOld)
	if err == nil || !strings.Contains(err.Error(), "crossing failed") || !strings.Contains(err.Error(), "a hang") {
		t.Fatalf("err %v, want a crossing failed at the hang bound", err)
	}
	if index(w.cmds, "systemctl mask") >= 0 || index(w.cmds, "systemctl start zerops@mate") >= 0 {
		t.Fatalf("commands %v: a failed crossing retires nothing and rolls nothing back", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 			return fmt.Errorf("crossing failed: the loader's server failed its first start; the Mate serves nothing until it is fixed forward (journalctl -u mate-server@a -u %s)", loader.WakeUnit) → 			_ = 0
func TestCross_CrossServe_FailedStartReportsFailed(t *testing.T) {
	w := newWorld(t)
	w.noServe = true
	err := Cross(context.Background(), w.host, carriedAssets(t), noOld)
	if err == nil || !strings.Contains(err.Error(), "crossing failed") || !strings.Contains(err.Error(), "failed its first start") {
		t.Fatalf("err %v, want a crossing failed at once on the loader's failed first start", err)
	}
	if index(w.cmds, "systemctl mask") >= 0 || index(w.cmds, "systemctl start zerops@mate") >= 0 || index(w.cmds, "systemctl disable --now mate-") >= 0 {
		t.Fatalf("commands %v: a failed crossing retires nothing and rolls nothing back", w.cmds)
	}
	if index(w.cmds, "journalctl --no-pager -n 12 -u mate-server@a.service") < 0 {
		t.Fatalf("commands %v: the loader's journal lines not shown with the failure", w.cmds)
	}
	if !slices.Contains(w.cmds, "undrain") {
		t.Fatalf("commands %v: today's server, which stays, was not reopened after its drain", w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 		if err := os.Chmod(path, info.Mode().Perm()|0o111); err != nil { → 		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
func TestExecBins_CrossBins_NpmBinExecutable(t *testing.T) {
	t.Parallel()
	for _, bin := range []string{`{"mate":"bin/mate"}`, `"./bin/mate"`, `{"mate":"./dist/bin.mjs"}`} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"zerops-mate","bin":`+bin+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bin", "mate"), []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ExecBins(dir); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, "bin", "mate"))
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("bin %s: mode %v (%v), want 0755 as npm's install leaves it", bin, info.Mode().Perm(), err)
		}
	}
	if err := ExecBins(t.TempDir()); err != nil {
		t.Errorf("a directory without package.json: %v", err)
	}
}

// witness: internal/crossing/crossing.go | 		if err := ExecBins(pkg); err != nil { → 		if err := ExecBins(pkg + "-none"); err != nil {
func TestCross_CrossRerunBins_StoredBinExecutable(t *testing.T) {
	w := newWorld(t)
	bin := filepath.Join(w.host.Store.Dir, "versions", "mate", "0.16.617", "package", "bin", "mate")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// a failed crossing moved state.json aside: the rerun imports again, the stored copy stays
	if err := Cross(context.Background(), w.host, carriedAssets(t), noOld); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(bin); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the loader's stored bin/mate: %v (%v), want 0755 after a crossing run again", info.Mode().Perm(), err)
	}
}
