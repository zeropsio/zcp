# The mounts of a boot (`init_sshfs.go`)

- INIT-MOUNT-SIZE — Every sshfs mount, a service's and a lease's, runs with `attr_timeout=0`. Breaks: a program that reads a file right after git changed it on the service gets the new content cut at the old size.
- INIT-MOUNT-CLOSED — A boot closes the directory of each copy, before its mount or, where it is asleep, parked or not answered for, without one. Breaks: a file saved into a copy after a restart disappears under its next mount.
