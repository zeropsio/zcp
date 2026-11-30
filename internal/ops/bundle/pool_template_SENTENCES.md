# Pool template, import half (`pool_template.go`)

- PT-STANZA-SSH — A part's dev pool is imported with its sshIsolation admitting the zcp service (`vpn service@<zcp>`) among its service variables, so zcp reaches a lease's containers over SSH.
- PT-STANZA-RAM — A part's dev pool is imported with at least 0.5 GB `minRam`, with no scale to carry or a lower one; a higher one is carried as it is. Breaks: a newborn container is killed for memory and the pool is left failed.
