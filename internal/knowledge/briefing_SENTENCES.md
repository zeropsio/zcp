# The briefing for a stack (`briefing.go`, `sections.go`)

- BF-SPELLING — A type gets the same briefing with its OS and variant as without them. Breaks: `alpine/bun@1.3`, the spelling zcp teaches, gets no runtime guide, and `postgresql:single@18` no hint on choosing a database.
- BF-PHP — A PHP runtime gets the PHP recipes as hints. Breaks: an agent that deploys Laravel on `php-nginx` is never told of the Laravel recipe.
