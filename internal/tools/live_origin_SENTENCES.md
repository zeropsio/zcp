# A dev's live origin (`workflow_export_probe.go`)

- LO-NOCRED — A dev's live origin is read without its credential: an ssh address keeps its login and loses its password, any other address loses its whole userinfo. Breaks: a GIT_TOKEN someone put in the origin rides the launch gate's drift message, the export bundle's buildFromGit and the record adopt writes, to every reader of a Mate's conversation.
