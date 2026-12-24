# Which value is a secret when nobody says (`env_sensitive.go`)

- ES-SETTING — A variable whose name ends in a setting's word about a secret (`JWT_SECRET_EXPIRES_IN`, `CACHE_KEY_PREFIX`) is plain, unless its value may be a key; a name that may be the secret itself is sensitive. Breaks: Stage, Production and every other Mate ask a person for a value the app already has, or a secret is stored readable.
