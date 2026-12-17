# A deploy from the person's machine

- DL-OWNLOGIN — A local deploy gives zcp's key to its one `zcli push` through the environment, with a data file of its own that goes away after the push. Breaks: every local deploy replaces the login and region that the person has in zcli, or puts the key into the process list.
