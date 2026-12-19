# Witness replay

- WR-CACHE — A mutated replay run builds into a cache of its own, removed when the run ends, and reads the shared build cache without writing it. Breaks: every replayed witness leaves its mutant's packages in the cache every later build reads (about 100 MB for one of internal/tools), and the laptop's cache grows by hundreds of GB a day.
- WR-HUNG — A mutated run whose test binary outlives its bound ends itself there and its case is not witnessed, since a hang is no assertion, named as a hang past the bound. Breaks: a mutant that loops runs for go test's ten minutes and then reads as a mutation that does not fail the case.
- WR-BOUND — A mutated run's bound is five times its package's unmutated run plus ten seconds. Breaks: a slow mutant that still finishes is cut short, or a looping one runs on long after its unmutated run's time.
- WR-SCAN — A Go owner outside the replayed case's package is rewritten on disk for the mutated run and restored after it; one in the case's package goes through -overlay. Breaks: a repository scan reads the owner from disk, never sees the overlay, and its witness reads as a mutation that does not fail the case.
