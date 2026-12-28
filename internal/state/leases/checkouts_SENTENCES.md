# Checkouts a start gives a conversation

- CV-CHECKOUT — A start keeps its checkout in the same JSON format and leaves another writer's temporary file alone. Breaks: another start loses the record that lets an acquire find the person's files.
- CV-POOL — An acquire skips unreadable records and takes the first eligible checkout in filename order. It removes only the stale records it encounters for its own conversation and pools, by their actual filenames. Breaks: an acquire discards another pool's checkout or forgets a different repository.
