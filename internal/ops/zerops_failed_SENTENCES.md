# A process Zerops itself failed

- ZF-OWN — A failed process whose error code is `internalServerError` or a 5xx is Zerops' own failure. Every other code, and every process that did not fail, is not. Breaks: a person looks for a fault in code that has none.
- ZF-TOLD — A deploy whose build Zerops itself failed ends saying that Zerops failed it, with the process. Breaks: the agent rewrites a zerops.yaml that was right.
- ZF-TOLDLATER — The failed-deploy context and the events read later name the process Zerops itself failed. Breaks: the next conversation looks for the fault in the code.
- ZF-TOLDROW — The stand-up's row of a build Zerops itself failed names Zerops and asks nobody to fix the code. Breaks: a new Mate's agent changes code that was right.
- ZF-RETRY — The stand-up makes a build Zerops itself failed again after 10 s, 1 min and 5 min, then the row fails with the last process; any other failure is not repeated. A try Zerops does not answer takes none of the three and is made again after the same three waits, counted apart; the fourth such ends the row. Breaks: a new Mate stands without its stage over an outage that lasted minutes.
- ZF-OVERTAKEN — The stand-up, in its first build as in a repeated one, keeps a version that went live since it read the service, unless that version's commit is an ancestor of its own; it asks once no other build is live and again after the upload, and its summary names, for each part, the commit that part read or built and the version kept. Breaks: an older commit replaces a newer one on a stage, or the person is told the older one was built.
- ZF-MAIN — The pass over main's previews leaves a build of main that Zerops itself failed to its next ask, which deploys main again. Breaks: main's preview stays on the older code until the next merge.
- ZF-MAINWAITS — When the wait for main's build finds that Zerops itself failed it, main still counts as not deployed. Breaks: the pass records main as shown and never builds it.
