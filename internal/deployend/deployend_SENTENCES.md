# How a deploy ended, and what comes next

One line per sentence; its `Test*` is in `deployend_test.go`.

- ED-WORDS — Each word has its name, its sentence and its next step, and an end saved and read again says the same. Breaks: a session read at the next call says "not known" of a deploy it saw end.
- ED-LATER — A word that a later zcp wrote reads as not known. Breaks: an older zcp takes it for a success or a failure.
- ED-READ — Each status of a version, and who failed it, is one end; a version that a newer one replaced was deployed. Breaks: the agent changes code for a failure of Zerops.
- ED-UNSEEN — A deploy that nobody saw end is open, and its next step is to read it, not to deploy. Breaks: the agent deploys again over a build that still runs.
- ED-NOTSENT — A refused configuration or key is the change's failure; a push that did not arrive is not known to be. Breaks: the agent edits code because its network failed.
- ED-SECRET — No end carries the credential of an address, or more than 300 characters of an error. Breaks: a token stands in the session and on the card.
- ED-AT — Nothing ends after it was seen. Breaks: Zerops' clock runs ahead, and a verify right after the deploy counts as older than it.
