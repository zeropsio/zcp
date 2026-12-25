---
search: mate
description: A Mate's preview pane and a page's framing — why a page reads "refused to connect" there, why signing in fails there, which framing the dev and stage send, a page that forbids framing on purpose, and the stage setup for its part.
---

# Mate's preview pane

Mate shows a service's page in its preview pane, a frame on Mate's own origins, as AGENTS.md names them.

A page that sends `X-Frame-Options` (any value: it cannot name another origin) or a `Content-Security-Policy` whose `frame-ancestors` leaves those origins out reads "refused to connect" there, and a framework's security defaults often send one (`SAMEORIGIN`, `frame-ancestors 'self'`). So the dev and stage services send no `X-Frame-Options`, and their `frame-ancestors` is the app's own sources plus exactly Mate's origins — `'self'` followed by Mate's origins, as AGENTS.md names them, where the app allowed only itself — set in the app's own policy header, since a second one only narrows it. Name those origins, never a wildcard such as `https://*.zerops.app`: every app on the shared zerops.app domain matches it and could frame the page under its own UI.

**A page that forbids framing on purpose stays as it is** — `X-Frame-Options: DENY`, `frame-ancestors 'none'`, or code or a comment saying the page is never framed (a sign-in or account page): tell the person the preview pane cannot show it and why, and open it up only when they ask for exactly that.

The dev setup may carry it where the stage builds another one: production never builds the dev setup. The stage builds the setup production builds, so leave that setup as it is and give that part's stage a setup that `extends` it and changes only the framing: on a static service its `run.routing.headers` (a list is replaced whole, so repeat the headers it keeps; a value carries its own quotes: `Content-Security-Policy: "\"frame-ancestors 'self' <Mate's origins, as AGENTS.md names them>\" always"`), otherwise a `run.envVariables` value the app's header code reads (`FRAME_ANCESTORS`, the app keeping its strict headers where it is unset). Declare that value in the setup, not in the stage's own vault (`zerops_env`): the variant then says all it changes, in the commit the person reviews. Keep an existing setup's name. The variant is an edit like any other: commit it in the Draft and hand it over. A stage builds the setup zcp records for it, so once the change has merged, record the variant as that stage's with `zerops_workflow action="set-default-setup" targetService="<dev>" setup="<the dev's setup>" stageSetup="<the variant>"`: zcp keeps each stage on `main` and builds it there, and production builds the setup the variant extends. `curl -sI <the page's URL>` shows what a page sends.

## Signing in inside the pane

In the pane a browser keeps only cookies set `SameSite=None; Secure; Partitioned`. On a dev copy the preview port sets all three on every cookie the server sends, so write the app's cookies as Production needs them and change nothing for the pane. A cookie the page's own JavaScript sets, and a sign-in provider that refuses frames (Google, GitHub), work only in a new tab: tell the person.

A Preview and the stage send the app's own cookies, so there a person signs in in a new tab. When they want it in the pane, let the preview variant above carry a `run.envVariables` value on which the app's session cookie gets the three; never the setup Production builds, where `SameSite=None` lets other sites send requests with the person's session.
