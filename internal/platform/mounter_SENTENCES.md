# The SSHFS mount of a service or a lease (unit): `mounter.go`

Owner: `internal/platform/mounter.go` (SystemMounter). The case lives in `mounter_test.go`.

- MOUNT-KEEP — A mount that never becomes ready removes the directory it made for a service, and keeps one that was there before and a copy's. Breaks: an agent whose shell stands in a released lease's kept directory has every next command refused after a failed remount, or a file written to a copy not mounted lies unseen on the Mate's disk.
- MOUNT-CLOSED — A directory refuses the agent's writes once its mount is gone, and one still mounted is left as it is. Breaks: a file saved into a copy not mounted disappears under the next mount.
- MOUNT-NEVER-OPEN — A mount's directory is closed before its unit is made, only that unit may write it, and the unit clears a dead mount when it stops. Breaks: a file saved while sshfs reconnects is lost, or a copy whose sshfs was killed never comes back.
- MOUNT-NO-UNIT — A removed unit that systemd still has loaded is no unit. Breaks: a copy left unmounted by a cut sleep can neither be mounted back nor parked.
- MOUNT-DIAL — A mount gives up on an address that does not answer within 5 s and takes the service's other one. Breaks: a service mounted right after its import waits half a minute on its IPv6 address and fails.
