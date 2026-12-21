# Generating a local .env

- DOTENV-SETUP — action=generate-dotenv names its zerops.yaml block by setup alone: a serviceHostname is refused, naming setup, and with none a zerops.yaml of one block renders that block. Breaks: a hostname differing from its setup (appstage deploying setup prod) is taken as a setup name and refused as a missing block, or renders another service's block.
