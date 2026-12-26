# Which deploy of a task counts, and what comes next

One line per sentence; its `Test*` is in `deploy_order_test.go`.

- DO-LAST — The deploy that began last decides, whichever ended last. Breaks: an old deploy that lands late covers the failure of the one after it, and the task closes.
- DO-OPEN — A deploy whose end is not known is the one the next read settles, though a refused one came after it. Breaks: the refused one stays the last word while the build that runs lands.
- DO-NEXT — The next step is about an open deploy first, then a failed one, then a missing one, then a verify, in whatever order the services are named; a service out of the task's needs comes last. Breaks: the agent deploys one service while the build it should wait for runs.
- DO-PUSHED — A service that is only pushed from is planned as the services its pushes build. Breaks: the plan asks to deploy the push's source for ever.
- DO-CANCELLED — Over a cancelled deploy the plan calls no tool: it says to ask, unless the cancel was the agent's own. Breaks: the status tells the agent to deploy again what a person just stopped.
