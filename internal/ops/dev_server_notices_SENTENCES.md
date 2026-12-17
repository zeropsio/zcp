# Dev server notices (`dev_server_notices.go`)

- DN-EXIT — A server that ended unexpectedly in the last 24 h is one line: its exit code or signal, when, whether the supervisor started it again, starts it once more or leaves it down, and the logs call; a server the agent stopped is no notice. Breaks: a dev server killed while the agent works shows the person a fallback page and the agent nothing.
- DN-KILLED — A server the out-of-memory killer killed says so in its exit line. Breaks: a memory kill reads as a bug in the app.
- DN-MEMORY — The service's out-of-memory restart of its servers is one line for the service, naming the servers and the earliest start after it. Breaks: an oom-kill on every cold start reads as a slow or broken app.
- DN-FRAMING — A preview whose latest HTML answer limits framing so that one of Mate's frame origins is left out is one line: the header as the page sends it and the preview-pane playbook. Breaks: the person sees "refused to connect" and the agent hears nothing.
- DN-ORIGINS — A frame-ancestors directive decides alone when sent and must match each Mate origin (`*`, a scheme source, or a host source with an optional scheme, a leading `*.` and a port; `'self'` never); otherwise X-Frame-Options DENY or SAMEORIGIN refuses. Breaks: a notice for a page Mate frames, or none for one it cannot.
