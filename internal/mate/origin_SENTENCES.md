# HQ origin (loader design §4, row L1)

- ORIGIN-NAMED — an origin the environment names is the one asked, whatever the store says. Breaks: the default replaces a named origin.
- ORIGIN-PROD — a readable live environment store that names no origin means production. Breaks: zcp falls back to nothing, or to what an installed Mate declares.
- ORIGIN-UNREAD — an unreadable live environment store means asking nobody, so a key meant for another HQ never reaches production. Breaks: an unreadable store means production.
