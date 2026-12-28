# Publishing a recipe: units

- RP-SECRET — A recipe's app source is pushed without a .env file that holds secrets, a private key, or node_modules, also when they were staged or no .gitignore names them. Breaks: the credentials a maintainer ran the app with are public on GitHub.
- RP-SECRET-GONE — A key or .env file that a recipe's app tracks is pushed as its maintainer left it: changed, deleted, or moved; a new key in place of a deleted one is left out. Breaks: an old key stays public on GitHub, and nobody hears that the push left it.
