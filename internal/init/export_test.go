// export_test.go exposes package internals to external tests (package init_test).
// This file is compiled only during testing — it does not exist in production builds.
package init

import (
	"errors"
	"os"
	"time"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
)

// Steps a test runs alone.
var (
	GenerateAgentContext = generateAgentContext
	GenerateSSHConfig    = generateSSHConfig
	GenerateAgentsShell  = generateAgentsShell
)

// Command runner overrides.

func SetCommandRunner(fn func(string, ...string) error) { commandRunner = fn }
func ResetCommandRunner()                               { commandRunner = defaultCommandRunner }

func SetCommandOutput(fn func(string, ...string) ([]byte, error)) { commandOutput = fn }
func ResetCommandOutput()                                         { commandOutput = defaultCommandOutput }

// VS Code workspace directory overrides.

func SetVSCodeWorkDir(dir string) { vsCodeWorkDir = dir }
func ResetVSCodeWorkDir()         { vsCodeWorkDir = defaultVSCodeWorkDir }

// Nginx config overrides.

// RunNginxWithRotationPath keeps tests away from the real distribution policy.
func RunNginxWithRotationPath(path string) error { return runNginx(path) }

func SetNginxOutputPath(path string) { nginxOutputPath = path }
func ResetNginxOutputPath()          { nginxOutputPath = defaultNginxOutputPath }

func SetNginxDirs(dirs []string) { nginxDirs = dirs }
func ResetNginxDirs()            { nginxDirs = append([]string{}, defaultNginxDirs...) }

func DefaultNginxDirs() []string { return append([]string{}, defaultNginxDirs...) }

// Nginx chown-target overrides — tests run as a non-root, non-zerops user, so
// they point the chown target at themselves (chown-to-self always succeeds).
func SetNginxOwner(uid, gid int) { nginxOwnerUID, nginxOwnerGID = uid, gid }
func ResetNginxOwner()           { nginxOwnerUID, nginxOwnerGID = zeropsUID, zeropsGID }

// SSHFS mount base overrides.

func SetSSHFSMountBase(dir string) { sshfsMountBase = dir }
func ResetSSHFSMountBase()         { sshfsMountBase = defaultSSHFSMountBase }

func SetSSHFSMounted(fn func(string) (bool, error)) { sshfsMounted = fn }
func ResetSSHFSMounted()                            { sshfsMounted = mountStateUnknown }

// mountStateUnknown is what a case reads that sets no mount state of its own,
// on Linux too, where the machine's own /proc/mounts would answer. A mount
// directory whose state is unknown is not closed.
func mountStateUnknown(string) (bool, error) { return false, errors.New("mount state unknown") }

func init() { sshfsMounted = mountStateUnknown }

// Lease restore overrides.

func SetLeaseStateDir(dir string) { leaseStateDir = func() string { return dir } }
func ResetLeaseStateDir()         { leaseStateDir = defaultLeaseStateDir }

func SetLeaseAliasFile(path string) { leaseAliasFile = path }
func ResetLeaseAliasFile()          { leaseAliasFile = ops.DefaultLeaseAliasFile }

func SetLeaseCheckTimeout(d time.Duration) { leaseCheckTimeout = d }
func ResetLeaseCheckTimeout()              { leaseCheckTimeout = defaultLeaseCheckTimeout }

// mate step overrides.

func SetMateUnitFilePath(path string) { mateUnitFilePath = path }
func ResetMateUnitFilePath()          { mateUnitFilePath = mate.UnitFilePath }

// SetLoaderStore points the release loader's directory at dir.
func SetLoaderStore(dir string) func() {
	prev := loaderStore
	loaderStore = func() loader.Store { return loader.Store{Dir: dir} }
	return func() { loaderStore = prev }
}

// RegisteredAdapterNames lists the container adapters `zcp init` dispatches,
// in dispatch order.
func RegisteredAdapterNames() []string {
	adapters := registeredAdapters()
	names := make([]string, 0, len(adapters))
	for _, a := range adapters {
		names = append(names, a.Name())
	}
	return names
}

// Guided skill steps alone, as they run once zcp has looked at dir.

func RemoveGuidedFiles(dir string) error { return onGuidedSkill(dir, removeGuidedSkill) }
func WriteGuidedFiles(dir string) error  { return onGuidedSkill(dir, writeGuidedSkill) }

func onGuidedSkill(dir string, do func(*os.Root, []content.GuidedSkillFile) error) error {
	files, err := content.ReadGuidedSkillTree()
	if err != nil {
		return err
	}
	skill, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer skill.Close()
	return do(skill, files)
}

func WithEditorSteps(on, off func()) Option {
	return func(o *options) { o.editorOn, o.editorOff = on, off }
}
