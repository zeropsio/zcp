# A process Zerops itself failed

- ZF-OWN — A failed process whose error code is `internalServerError` or a 5xx is Zerops' own failure. Every other code, and every process that did not fail, is not. Breaks: a person looks for a fault in code that has none.
- ZF-TOLD — A deploy whose build Zerops itself failed ends saying that Zerops failed it, with the process. Breaks: the agent rewrites a zerops.yaml that was right.
- ZF-TOLDLATER — The failed-deploy context and the events read later name the process Zerops itself failed. Breaks: the next conversation looks for the fault in the code.
- ZF-TOLDROW — The stand-up's row of a build Zerops itself failed names Zerops and asks nobody to fix the code. Breaks: a new Mate's agent changes code that was right.
- ZF-RETRY — The stand-up makes a build Zerops itself failed again after 10 s, 1 min and 5 min, then the row fails with the last process; any other failure is not repeated. If another version went live since the failed build was submitted, that version is kept and nothing is built. Breaks: a new Mate stands without its stage over an outage that lasted seconds, or an older commit replaces a newer one.
- ZF-MAIN — The pass over main's previews leaves a build of main that Zerops itself failed to its next ask, which deploys main again. Breaks: main's preview stays on the older code until the next merge.
- ZF-MAINWAITS — When the wait for main's build finds that Zerops itself failed it, main still counts as not deployed. Breaks: the pass records main as shown and never builds it.
