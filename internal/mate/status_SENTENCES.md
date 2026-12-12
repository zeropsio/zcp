# Mate status file

- MS-CHECKS — The checks section holds one entry per Draft, a new check replacing the old, every entry with a told boolean and a parts list; a write drops entries ended more than a day ago, and an unchanged check leaves the file as it is. Breaks: the relay wakes for a stale check, or an entry without told never wakes the Mate.
- MS-RUNVALUE — A stand-up or copies write preserves the runs value; an empty list remains empty, an absent key stays absent and a null commit stays null. Publishing a value equal to the stored one leaves the file as it is. Breaks: an unrelated write drops what runs, or every publish reads to the Mate as a change.
