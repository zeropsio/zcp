# A database's scaling profile through a scale (`manage.go`)

- SP-KEEP — A scale of a service sends its scaling profile and the profile's overrides back with the values the call changes; a service without a profile sends none. Breaks: a Mate raises the memory of a production PostgreSQL or Valkey, and Zerops clears its profile, so the database falls to its type's default settings.
