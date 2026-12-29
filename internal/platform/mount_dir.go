package platform

import (
	"io/fs"
	"os"
)

// mountDirClosed is the mode of a mount's directory: its owner root and the
// group zcpmount may write, the agent's user may not. A write made while
// nothing is mounted is refused, not lost under the next mount.
const mountDirClosed fs.FileMode = 0o575

// closeMountDirScript closes the directory $2 of the mount $1.
//
// fusermount refuses a directory its user cannot write, so the mount's own
// unit runs in the group zcpmount and nothing else does: the directory never
// opens, not even while sshfs connects. The group comes first, because a unit
// that names a missing one does not start, and the mode last, because it says
// the rest is done. ExecStopPost ends the dead mount a killed sshfs leaves,
// which every restart of the unit fails on.
//
// On a mounted directory chown fails: a mount answers nobody but the user who
// made it, root included. So the container's own /var/www keeps its owner.
const closeMountDirScript = `set -e
groupadd --system -f zcpmount
conf="/etc/systemd/system/zerops@sshfs-$1.service.d"
mkdir -p "$conf"
printf '[Service]\nSupplementaryGroups=zcpmount\nExecStopPost=-fusermount3 -uz %s\n' "$2" >"$conf/zcp-mount-dir.conf"
systemctl daemon-reload
chown root:zcpmount "$2"
chmod 0575 "$2"`

// CloseMountDir closes the directory path of hostname's mount, making it when
// it is missing. It changes nothing while path is mounted, or when mounted
// cannot say.
func CloseMountDir(hostname, path string, mounted func(string) (bool, error), run func(name string, args ...string) error) error {
	if err := ValidateMountName(hostname); err != nil {
		return err
	}
	if on, err := mounted(path); err != nil || on {
		return nil //nolint:nilerr // an unknown mount state is left alone
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() == mountDirClosed {
		return nil
	}
	return run("sudo", "sh", "-c", closeMountDirScript, "sh", hostname, path)
}
