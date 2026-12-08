# Mate stage (`stage.go`)

- STAGE-PLAIN — A container with ZCP_MATE_ENABLED off reads plain, whatever files an earlier Mate left. Breaks: a container whose Mate was switched off still reads as a Mate.
- STAGE-INSTALLING — A Mate whose server has not accepted commands in this start, or whose server stopped, reads installing, even where the state file an earlier start left says linked. Breaks: a restarting Mate reads as linked while nothing answers.
- STAGE-UNCLAIMED — An up Mate whose server waits for a key (`no_key`) reads unclaimed. Breaks: a pool Mate waiting for its owner reads as linking, as if HQ were failing it.
- STAGE-LINKING — An up Mate with a key whose link is not open (`starting`, `closed`, a link not yet named) reads linking. Breaks: a Mate whose key was just written reads as still waiting for its owner.
- STAGE-REFUSED — An up Mate whose key HQ refused (`key_refused`) reads refused. Breaks: a refused Mate reads as linking for ever.
- STAGE-MATE — An up Mate whose link HQ opened reads mate. Breaks: a linked Mate reads as still linking.
