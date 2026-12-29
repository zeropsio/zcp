# Does a place hold a value, and who fills it

One line per sentence; its `Test*` is in `held_test.go`, HD-ASK's and HD-PARTS's in `internal/hq/observation_test.go`, HD-NAMED's in `internal/tools/app_propose_test.go`.

- HD-CASES — Each answer HQ recorded reads here as HQ wrote it: held, left empty, missing and by whom, not known. Breaks: the agent asks a person for a value the recipe brings, or says that a place it never read has none.
- HD-ASK — HQ is asked about up to 100 names in one read of an environment's variables, each as the caller wrote it, and an answer that is no list fails the read. Breaks: a broken answer reads as one that holds nothing, or the agent asks about names that HQ then refuses.
- HD-PARTS — Many names are asked in as many reads as HQ takes them in, by their count and their length. Breaks: an environment with many long names is never read, and its missing values are asked of nobody.
- HD-NAMED — Each answer belongs to the service and key it names, in whatever order HQ sends them, and a name without an answer fails the read. Breaks: a value one service lacks is read as held because another service holds it, and nobody is asked for it.
- HD-LATER — A word that a later HQ wrote, or no answer, is not known. Breaks: an older zcp takes it for a missing value and asks a person.
