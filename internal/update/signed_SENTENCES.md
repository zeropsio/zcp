# signed — a standalone zcp's signed update (design section 11, C1)

- SIGNED-TAKE — a release whose manifest for this platform verifies under the carried root, with bytes of its size and sha256, is renamed over the target, leaving no temp file. Breaks: a valid release is not taken.
- SIGNED-REFUSE — a manifest signed by a key the root does not name is refused as unsigned; the target is untouched. Breaks: an offer under the wrong key replaces zcp.
- SIGNED-SHA — bytes that are not the manifest's size and sha256 are refused; the target is untouched and the temp file removed. Breaks: tampered bytes replace zcp.
- SIGNED-HIGHER — under the lock the installed version is read again; a target already at or above the release is left as it is. Breaks: two updates finishing in reverse order leave the older.
- SIGNED-NOMANIFEST — a release that ships no manifest for this platform is unsigned for this zcp. Breaks: an unsigned release is taken, or the refusal reads as a network failure.
