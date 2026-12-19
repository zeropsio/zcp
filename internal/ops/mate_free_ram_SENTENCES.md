# A Mate's own minimum free RAM (`mate_free_ram.go`)

- MF-BLOCK — The write that brings zcp's own service to 1 GB / 10 % minimum free RAM sends every value the service holds of its own as it is and changes only those two, raising a minRam under 2 GB to 2 unless the maxRam is lower; a service already at 1 GB / 10 % gets no write. Breaks: a Mate loses its CPU, RAM, disk or container bounds to Zerops' defaults (a partial body clears the rest), or keeps a floor that lets memory.high fall with the grant.
