# A push by git from the person's machine and the project's key

- DL-KEYINPUSH — A push by git is refused when the commits that origin does not have hold this project's key or a `.env` that zcp wrote, also when a later commit took it out. Breaks: the key is in the history of a repository that others read.
