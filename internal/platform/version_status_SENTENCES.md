# App-version status (unit)

- VS-WORDS — An app version's status reads as one word of the Zerops list (zerops-go AppVersionStatusEnum), with CANCELLED spelled CANCELED as a process's is, or as unknown carrying the word it got; an unknown word matches no word. Breaks: a word of the list reads as unknown and a wait for its build runs to its bound.
- VS-ANSWERS — Each word gives every reader one answer: the version runs, failed in the build, prepare or init phase, was cancelled, or is still on its way. A configuration Zerops refused failed in the build phase. BACKUP is none of these. Breaks: a deploy waits 15 minutes for a build whose setup row already says it failed.
- VS-UNKNOWN — A word outside the list has not ended and is not on its way. Breaks: a wait takes a new Zerops word for an end, or a reader promises a build that may be over.
- VS-WIRE — A version's status crosses JSON as the word zcp read, known or not, and reads back to the same status. Breaks: an answer to the agent carries an empty or invented status for a word zcp does not know.
