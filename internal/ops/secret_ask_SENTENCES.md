# A secret asked for stage or production

- SA-HELD — A secret the environment holds, the project's, or for a service its own or a Shared one it reads too, its case aside, is asked of nobody and the answer says so, one that stands there empty is asked for; names zcp could not read are asked for. Breaks: a person answers the card and replaces an encryption key in use, or an app waits for a secret nobody was asked for.
- SA-LEFTEMPTY — A secret a person said stays empty is asked of nobody, and the agent hears that it has no value there and that the code must work without one. Breaks: the agent takes an empty value for one that is set and builds on it.
- SA-WITHDRAWN — A secret of stage or production its person refused in the chat is withdrawn by the environment, vault and key its request named, and the request's own answer tells the agent to do so. Breaks: the card goes on calling the person for a value they already refused.
- SA-EMPTYPLAIN — An empty value zcp sets is stored plain whatever its name, but for a pool's or a Box's own credential. Breaks: a hidden empty variable reads as a given one and the person is never asked for its value.
