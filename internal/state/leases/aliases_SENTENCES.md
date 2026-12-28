# SSH lease aliases

The cases are in `aliases_test.go`.

- AX-WAIT — A second installer reports contention once and waits for exclusive access until the first releases the lock. Breaks: overlapping installs lose a lease alias or a busy install leaves the next lease without one.
- AX-LOCK — Installers keep the same lock file regardless of its contents and fail if a directory occupies its path. Breaks: two versions of zcp install aliases under different locks.
- AX-STAGE — The installer gets the exact SSH text in a private file beside the leases, invisible to lease listings and removed after use. Breaks: SSH reads an incomplete configuration or a refresh mistakes it for a lease.
