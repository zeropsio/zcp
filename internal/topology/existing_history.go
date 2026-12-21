package topology

// ExistingHistoryWay is the way on for code with a history of its own once a
// repository's main holds a commit (the birth's setups): HQ refuses that
// history on a push (unrelated_history), a repository on GitHub still takes it
// by its connection and the realignment Draft that joins both histories, and
// an address elsewhere only as a new repository named before its first build.
// Every place an agent meets the refusal or plans around it says this.
const ExistingHistoryWay = "Code with a history of its own, an existing repository, never comes in by a push of yours: HQ refuses a history that shares no commit with main (`unrelated_history`), so never push it here again, nor merge, rebase or copy it onto main. Kept on GitHub, it still comes into this same repository: ask for its connection (`zerops_origin action=\"request\" url=\"<its GitHub address>\" repo=\"<this repository>\"`); once the person keeps the code on GitHub and connects it, develop's start names the one Draft that joins both histories, which you open and they merge. Kept anywhere else, it comes in only as a new repository, its address named before that repository's first build."
