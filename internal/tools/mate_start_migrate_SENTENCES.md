# The release's move at a Mate's start (`mate_start_migrate.go`)

- MS-POOLBEARERS — At zcp's start in a Mate each pool of the project whose bearer reference zcp's service lacks gets it, once; a service that is no pool gets none, and a later start writes nothing. Breaks: a pool made before this release, or another way than zcp's import, is refused to every reader of its bearer.
