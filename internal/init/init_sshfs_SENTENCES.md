# The mounts of a boot (`init_sshfs.go`)

- INIT-MOUNT-SIZE — Every sshfs mount, a service's and a lease's, runs with `attr_timeout=0`. Breaks: a program that reads a file right after git changed it on the service gets the new content cut at the old size.
