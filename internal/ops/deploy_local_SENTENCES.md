# A deploy from the person's machine

- DL-OWNLOGIN — A local deploy gives zcp's key to its one `zcli push` through the environment, with a data file of its own that goes away after the push. Breaks: every local deploy replaces the login and region that the person has in zcli, or puts the key into the process list.
- DL-SENT — A deploy from the person's machine never sends what zcp wrote with a key, zcp's state or `.git`, sends nothing that git ignores where git answers, and names what stayed. Breaks: the project's key lies in the service, readable by whoever reads its files.
- DL-UNREAD — A repository whose git does not answer stops the deploy before anything is sent. Breaks: files that git ignores go up without a word.
- DL-OUTPUT — A setup without `buildCommands` that deploys a file which stayed on the machine is refused by its name, and one that deploys a folder around it warns. Breaks: the build fails or the app starts without its files, and nothing says why.
- DL-INGIT — A file with the project's key that git keeps is not sent, and the answer says how to take it out of git. Breaks: the person never learns that the key is in the repository.
- DL-SAME — The files arrive with their content, mode, time and links, and the project's own folder stays as it was. Breaks: a script loses its right to run, or a deploy changes the person's files.
- DL-KEPT — A deploy that another zcp takes up names the same files that git ignores. Breaks: after a restart a failed deploy no longer says what it went without.
