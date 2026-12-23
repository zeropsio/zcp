# The SSHFS mount of a service or a lease (unit): `mounter.go`

Owner: `internal/platform/mounter.go` (SystemMounter). The case lives in `mounter_test.go`.

- MOUNT-KEEP — A mount that never becomes ready removes the directory it made for itself and keeps one that was there before. Breaks: an agent whose shell stands in a released lease's kept directory has every next command refused after a failed remount.
- MOUNT-DIAL — A mount gives up on an address that does not answer within 5 s and takes the service's other one. Breaks: a service mounted right after its import waits half a minute on its IPv6 address and fails.
