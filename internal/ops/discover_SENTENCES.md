# Discover answers (`discover.go`)

- DI-SQL-DBNAME — A discover that lists a PostgreSQL, MariaDB or MySQL service's connectionString notes, for that service, that the string names no database and that a client needing one reads it with `/${<host>_dbName}` appended; a cache's connectionString gets no such note. Breaks: an agent wires DATABASE_URL to the bare connectionString and Django, Prisma or SQLAlchemy connects to no database.
