# The zcp reload under the Mate's server

- RL-SIDE — a reload ends every process the supervisor runs beside the server, with their children, and none of the server's own tree. Breaks: a reload leaves a stale build or git behind, or kills a person's agent or its tools.
- RL-ENV — the zcp that a reload execs gets the server's pid in ZCP_ADOPT and no candidate mark, so it adopts the server and starts no second one. Breaks: a reload launches a second server beside the running one, or marks an adopted zcp as a candidate's launch.
- RL-CLEAR — an adopted zcp reads ZCP_ADOPT once and clears it, and a malformed value still counts as an adoption. Breaks: a process the supervisor starts inherits the adoption, or a bad value starts a second server.
- RL-SUPERVISE — an adopted server, found by its pid, is supervised to its end, and its exit status is read the same way as for a server this zcp started. Breaks: the unit stays active over a dead server, or a crashing server reads as a clean stop.
