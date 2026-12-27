# The release's move at a Mate's start (`mate_start_migrate.go`)

- MS-POOLBEARERS — At zcp's start in a Mate each pool of the project whose bearer reference zcp's service lacks gets it, once; a service that is no pool gets none, and a later start writes nothing. Breaks: a pool made before this release, or another way than zcp's import, is refused to every reader of its bearer.
- MS-FREERAM — At zcp's start in a Mate zcp's own service is brought to 1 GB / 10 % minimum free RAM once: a write, or a service already there, sets the marker in zcp's state dir and no later start reads or writes again; a failure on every attempt leaves the marker unset, so the next start tries again. Breaks: a Mate keeps zcp@1's 2 GB reserve, or a reserve its person chose later is overwritten at each start.
