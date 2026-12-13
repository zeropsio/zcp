# Who crosses to the release loader

- LCROSS-OLD — import.json carries today's last-good zcp with its digest, the Mate's last-good, the rollback marks, the dev pin and the pending requests. Breaks: a rollback mark, the pin or a request is lost across.
- LCROSS-MIDFLIGHT — a crossing while today's updater is mid-transaction is refused before anything is written. Breaks: the import names a state today's updater has not committed.
