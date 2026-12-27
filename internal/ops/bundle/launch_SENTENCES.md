# Launch import

- LN-RUNTIME-RAM — Launch imports a runtime that runs application code with at least 0.5 GB minRam when the source has no scale or has a lower minimum. Breaks: the empty production runtime is born too small to boot.
- LN-HIDDEN — A project's or a service's value that is marked sensitive or withheld from zcp is never in an exported or launched recipe, whatever class the agent gave it: a placeholder stands there and a warning says why. Breaks: a person's hidden key is readable in the recipe, or a withheld one arrives empty and nobody is told.
- LN-REVIEW — A change to a variable, its sensitivity or the runtime's scale changes the launch snapshot. Variable order and production choices leave it unchanged. Breaks: production imports different settings under the same review.
