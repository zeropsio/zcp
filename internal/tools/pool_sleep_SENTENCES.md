# Dev pools sleep and wake

The key after a sentence is its place in docs/spec-mate.md §2.8f.

- PS-TURN — A turn starts, and the Mate's pools wake, when the state file's turn runs where the one zcp read before did not, ran from another moment, or was not read yet; a turn that keeps running or has ended wakes nothing. Breaks: the agent's first lease call of every turn waits for a pool to start, or every replacement of the file restarts pools the sweep just put to sleep. (Waking)
- PS-HELD — A sweep's window holds every running pool up while a turn runs or ended within it, and otherwise only the pools a process runs on or a call used within it. Breaks: a pool sleeps under an agent working in its leases over ssh, which the balancer never sees, or one turn keeps every pool up for ever. (The sweep)
- PS-RUNS — A lease of a pool whose service is stopped runs asleep, and one whose pool a start runs on runs waking, each at the address its preview server last served, whatever its copy state; a running pool's leases run as their copy states say. Breaks: HQ's open of a Draft whose pool sleeps names no address, or one that answers 502 reads as running. (Reported)
