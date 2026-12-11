# Witness replay

- WR-CACHE — A mutated replay run builds into a cache of its own, removed when the run ends, and reads the shared build cache without writing it. Breaks: every replayed witness leaves its mutant's packages in the cache every later build reads (about 100 MB for one of internal/tools), and the laptop's cache grows by hundreds of GB a day.
- WR-HUNG — A mutated run whose test binary outlives its bound ends itself there and counts as hung, which witnesses its case (the case did not pass under the mutation), printed as replayed red, hung past the bound. Breaks: a mutant that loops runs for go test's ten minutes and then reads as not witnessed, since the timed-out binary reports no failed test.
- WR-BOUND — A mutated run's bound is five times its package's unmutated run plus ten seconds. Breaks: a slow mutant that still finishes is cut short, or a looping one runs on long after its unmutated run's time.
