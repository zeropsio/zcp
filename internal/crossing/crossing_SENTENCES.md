# The crossing to the release loader

- CROSS-VERIFY — carried files that do not match their signed manifests, or manifests the carried root does not sign, are refused before anything is written or run. Breaks: a binary whose digest differs is installed.
- CROSS-ORDER — mate-boot install runs before any of today's units is touched, and the loader is woken last. Breaks: today's units are retired before the loader's are enabled.
- CROSS-BOOTFAIL — a mate-boot install that fails leaves today's units untouched, so today's updater keeps the container. Breaks: the retirement runs after a failed install.
- CROSS-SERVER — today's server unit is disabled and masked but never stopped; today's updater and keep job are stopped as they are disabled. Breaks: zerops@mate is stopped by the crossing, or the old timer keeps running.
- CROSS-MASK — a regular unit file in the unit directory is removed before its name is masked. Breaks: mask runs over a regular file and fails.
- CROSS-IMPORT — today's committed versions, rollback marks, dev pin and pending requests reach import.json, and an import.json already there is kept. Breaks: a rollback mark is lost, or a second call rewrites the import with new request ids.
- CROSS-DONE — a container whose state.json exists is never imported again, and cross-loader runs the idempotent mate-boot install on it again, so a store whose loader/good went missing gets one back. Breaks: a crossed container gets a stale import.json, or a lost loader/good stays lost.
- CROSS-NOASSETS — a zcp built without the files to cross with refuses with ErrNoAssets. Breaks: an empty asset set passes verification.
- CROSS-RELINK — after the units are retired, each of ~/.local/bin/zcp, ~/.zcp/zcp/last-good and ~/.zcp/zcp/current that exists points at /usr/local/bin/zcp; an absent one stays absent. Breaks: a shell's PATH picks an old zcp after the crossing.
- CROSS-IMPORT-TIME — every time in import.json is RFC3339: a rollback mark today's updater kept without its time is dated by when the crossing read the stores. Breaks: an empty "at" the loader cannot parse, so it keeps the import unfolded and commits nothing.
