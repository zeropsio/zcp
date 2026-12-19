# A tool that follows the processes Zerops started (`import.go`, `workflow_launch_production.go`)

- PF-IMPORT — An import's answer names each process zcp did not see end, by its id, action and service, and never says all completed while one was not seen to end. Breaks: the agent goes on as if the import were done while Zerops still creates its services.
- PF-LAUNCH — A production launch whose follow of the imported services' processes stops while they may still run names them in the launch's warnings and goes on; only a process seen to end FAILED fails the launch, so launched means nothing seen failed, with the warnings naming each process not seen to end. Breaks: the launch is recorded failed and its project orphaned while Zerops still creates its services.
