# Publishing a recipe: units

- RP-SECRET — A recipe's app source is pushed without a .env file that holds secrets and without node_modules, also when they were staged or no .gitignore names them. Breaks: the credentials a maintainer ran the app with are public on GitHub.
