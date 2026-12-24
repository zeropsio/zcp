# The capture window (`manager.go`)

- CP-BOOT — A capture whose daemon went with its container's last run is turned off at the next start, and Claude's own settings come back; a running capture stays, and where none was turned on nothing is created. Breaks: after a restart every request of Claude goes to a port nobody listens on, and no agent works until somebody runs `zcp capture off`.
