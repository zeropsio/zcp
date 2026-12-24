# Node's heap in a service

- NH-FOLLOWS — Every Node a command started in a service runs gets the service's heap and keeps its other options; a heap size the service or the command sets, the whole heap's too, stands, and an unknown RAM maximum sets none. Breaks: a build the service has RAM for dies at Node's default, or the project's own size is overruled.
- NH-DEV-SERVER — A lease's dev servers get the heap of their pool's RAM beside the NODE_OPTIONS its container has, its service's or the project's; a heap size among them stands, one zcp cannot read or that only a build sets changes nothing, and an unknown RAM maximum sets none. Breaks: a dev server started in a fresh container dies of its heap while the pool has RAM for it.
