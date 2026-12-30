# The editor unit

- EO-DROPIN — A Mate installs a no-op drop-in and reloads systemd before stopping a running editor. It still stops the editor if installation fails.
- EO-RESTORE — With Mate off, the editor regains its unit when zcp removes its drop-in and any link to /dev/null.
