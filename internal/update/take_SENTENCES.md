# take — a standalone zcp's update (design section 11)

- TAKE-CHECKED — a release whose bytes are its release.json's size and sha256 is renamed over the target, leaving no temp file. Breaks: a valid release is not taken.
- TAKE-PACKED — a release that lists the binary's zstd form (encoding zstd, of the binary) is taken from it: decoded, checked against the plain asset's size and sha256 and renamed over the target; the plain asset is not downloaded. Breaks: every update downloads four times the bytes.
- TAKE-PACKED-FALLBACK — a packed asset that does not decode to the plain asset's size and sha256 is dropped and the plain asset downloaded and taken. Breaks: a bad .zst stops every standalone update, or other bytes replace zcp.
- TAKE-SHA — bytes that are not release.json's size and sha256 are refused; the target is untouched and the temp file removed. Breaks: other bytes replace zcp.
- TAKE-HIGHER — under the lock the installed version is read again; a target already at or above the release is left as it is. Breaks: two updates finishing in reverse order leave the older.
- TAKE-NOMETA — a release that publishes no release.json (before C8) is taken as before, its download bounded. Breaks: every older release stops updating.
- TAKE-STABLE — a release.json naming a channel other than stable refuses the update as bad-release. Breaks: a dev build replaces a standalone zcp.
