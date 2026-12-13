# Who crosses to the release loader

- LCROSS-TODAY — a zcp built without the loader's files keeps today's updater and says nothing. Breaks: a zcp without assets tries to cross or warns every run.
- LCROSS-HANDOFF — a zcp carrying a loader that verifies hands the crossing to its transient unit and does not run today's updater. Breaks: today's updater runs in the same run that crosses.
- LCROSS-FALLBACK — a crossing that fails, or carried files that do not verify, leave today's updater running this round. Breaks: a failed crossing leaves the container with no updater run.
- LCROSS-OLD — import.json carries today's last-good zcp with its digest, the Mate's last-good, the rollback marks, the dev pin and the pending requests. Breaks: a rollback mark, the pin or a request is lost across.
- LCROSS-MIDFLIGHT — a crossing while today's updater is mid-transaction is refused before anything is written. Breaks: the import names a state today's updater has not committed.
- LCROSS-SWITCH — the crossing waits for HQ's switch for the organisation: off keeps today's updater quietly; no answer or an error keeps it and says why; only an answer of true hands off. Breaks: a Mate crosses before its organisation's stage, or an unreachable HQ crosses it.
