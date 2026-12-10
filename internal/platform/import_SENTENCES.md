# Service import request (unit)

- IM-BOUND — An import request waits ImportTimeout for the platform's answer, never the 30 s bound of every other request: Zerops answers an import only once it has written the stacks, and that answer carries the processes zcp polls. Breaks: the import is cut off at 30 s with API_TIMEOUT while the platform still creates its services, and zcp holds no process to wait on.
