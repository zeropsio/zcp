# Witness replay

- WR-CACHE — A mutated replay run builds into a cache of its own, removed when the run ends, and reads the shared build cache without writing it. Breaks: every replayed witness leaves its mutant's packages in the cache every later build reads (about 100 MB for one of internal/tools), and the laptop's cache grows by hundreds of GB a day.
