# Mate status file

- MS-RUNVALUE — A stand-up or copies write preserves the runs value; an empty list remains empty, an absent key stays absent and a null commit stays null. Publishing a value equal to the stored one, or a stand-up change that changes nothing, leaves the file as it is. Breaks: an unrelated write drops what runs, or every publish reads to the Mate as a change.
