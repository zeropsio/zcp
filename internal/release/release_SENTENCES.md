# release — a release's release.json (loader design C8)

- RJSON-REQUIRED — a release.json missing channel, an asset's sha256 or every asset is refused as bad-release. Breaks: a release naming no digest is taken unchecked.
- RJSON-CHECK — unknown fields are ignored, and an asset checks only bytes of its size and sha256. Breaks: a newer release.json is refused, or other bytes pass.
