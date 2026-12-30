# Mate status file

- MS-RUNVALUE — A stand-up or copies write preserves the runs value; an empty list remains empty, an absent key stays absent and a null commit stays null. Publishing a value equal to the stored one, or a stand-up change that changes nothing, leaves the file as it is. Breaks: an unrelated write drops what runs, or every publish reads to the Mate as a change.
- MS-LAUNCH — A launch marks a running stand-up failed only when its recorded process is gone, is this process itself (a reload in place) or was never recorded; one that another living process runs stays running. Breaks: an ordinary zcp release tells a person that a setup still running has failed, or a stand-up that died stays running for ever.
- MS-READFAIL — If the writer cannot read an existing status file, it returns the error and preserves the file. Breaks: one failed read erases copies, runs or setup.
