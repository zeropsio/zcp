# Discover answers (`discover.go`)

- DI-SQL-DBNAME — A discover that lists a PostgreSQL, MariaDB or MySQL service's connectionString notes, for that service, that the string names no database and that a client needing one reads it with `/${<host>_dbName}` appended; a cache's connectionString gets no such note. Breaks: an agent wires DATABASE_URL to the bare connectionString and Django, Prisma or SQLAlchemy connects to no database.
- DI-SVC-ONCE — The steps of a call that changes no service share one read of the project's service list, those asking at once included, each with a copy of its own; a read that failed is not kept. Breaks: a mount or a develop start waits for the same list five times, or one lost answer fails every step after it.
- DI-SVC-ONCE-MOUNT — A mount reads the project's service list once. Breaks: each of its checks waits for the list again.
