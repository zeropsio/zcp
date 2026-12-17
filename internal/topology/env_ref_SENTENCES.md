# References in environment variables (`env_ref.go`)

- ER-GRAMMAR — A reference is read as Zerops reads it: its name ends at `:-` or `|`, the default follows `:-`, and the modifiers come last. Breaks: `zerops_env` changes `LOG_LEVEL` and restarts no service that reads `${LOG_LEVEL:-info}`.
- ER-MODIFY — A modifier changes a value the way Zerops does, and an unknown one changes nothing. Breaks: the local `.env` has another value than the deployed service.
