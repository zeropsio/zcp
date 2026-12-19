# The SSHFS mount of a service or a lease (unit): `mounter.go`

Owner: `internal/platform/mounter.go` (SystemMounter). The case lives in `mounter_test.go`.

- MOUNT-KEEP — A mount that never becomes ready removes the directory it made for itself and keeps one that was there before. Breaks: an agent whose shell stands in a released lease's kept directory has every next command refused after a failed remount.
