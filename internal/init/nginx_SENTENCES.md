# nginx

- NG-WSBUDGET — /mate/ws upgrades carry a budget per visitor, 2 a second with 40 at once and 40 open sockets, answered 429 past it; the visitor is the X-Real-IP the Zerops L7 writes, never the balancer's own address, and the page, its assets and readiness carry no budget.
- NG-EXTENSION — `zcp init --vscode` on a Mate installs no editor extension and does the rest of init. Breaks: a container started with the flag has a Mate without its setup.
- NG-EDITOR — A Mate serves only its own routes and returns 404 elsewhere, whatever the editor settings.
