# Mate status file

- MS-RUNS — A stand-up write preserves the version-run snapshot with its states and phases. An explicitly empty array remains empty and an absent key stays absent. Breaks: a stand-up update leaves Sites with stale runs or drops a run that still holds places.
- MS-PREVIEW — A stand-up, copies or runs write preserves the Preview set; an empty array remains empty and an absent key stays absent; null ids are written as null. Publishing a set equal to the stored one leaves the file as it is. Breaks: an unrelated write drops what the stages run, or every observation reads as a change.
