# Release signatures (C8), zcp's reading

- TRUST-SIG — a manifest counts only signatures by keys the root names for its role, up to the role's threshold. Breaks: a manifest signed by an unnamed key is accepted.
- TRUST-CANON — signed bytes that are not their canonical encoding are refused even under a valid signature. Breaks: two signed forms of one version are both accepted.
- TRUST-DEV — a dev-channel manifest is refused unless the caller allows dev. Breaks: a dev build verifies as a release.
- TRUST-REPO — a manifest naming another repository than the caller expects is refused. Breaks: another repository's signed artifact is accepted.
- TRUST-ROTATE — root N+1 is trusted only when root N's root keys sign it too. Breaks: a self-signed next root replaces the trusted one.
- TRUST-EXPIRE — an index past its expiry plus the allowed skew is refused. Breaks: a stale index is replayed.
