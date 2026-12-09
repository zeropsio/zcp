# Stage deploys and the preview probe

- SL-PENDING — A stage writer waits for any live build or version deployment of that service, including one a previous writer's wait left running.
- SL-HEALTH — A preview's probe through its private hostname passes only with an HTTP 2xx or 3xx response from its readiness path. Breaks: a preview answering 404 passes its check.
- SL-VERSION — A preview's probe is unavailable when its candidate was not active throughout the request or its active version could not be read. Breaks: a check passes on another version than the one it built.
- SL-PRIVATE — A part with no HTTP port passes on its active candidate with no request. Breaks: a worker's preview fails for want of an address it never serves.
