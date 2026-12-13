# Who crosses to the release loader

- LCROSS-OLD — import.json carries today's last-good zcp with its digest, the Mate's last-good, the rollback marks, the dev pin and the pending requests. Breaks: a rollback mark, the pin or a request is lost across.
- LCROSS-MIDFLIGHT — a crossing while today's updater is mid-transaction is refused before anything is written. Breaks: the import names a state today's updater has not committed.
- LCROSS-CONTRACT — a committed Mate whose package.json declares no mate.contract refuses the crossing: the loader never starts such a Mate, so it would stay down after any restart. Breaks: a Mate predating the loader is handed over and stays down.
- LCROSS-SELF — a last-good zcp that is not the crossing zcp (another sha256) refuses the crossing: the loader would carry on with an imported zcp it never judged. Breaks: an older zcp is imported and its side work stops.
