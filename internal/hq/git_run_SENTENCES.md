# HQ git (`git_run.go`, `git_stall.go`)

- GS-IDLE — A git zcp runs against HQ that moves no byte for GitStallSeconds ends, with one line saying git stalled and for how long; one that moves runs as long as it moves. Breaks: a dead connection holds the agent's `zcp hq git` call with nothing said, or ends it in curl's words only.
- GS-WORDS — The stall is read from git's stderr whichever way its writes split curl's words, and every byte still passes through. Breaks: a stall split across two writes is not named, or the watch eats part of git's own message.
