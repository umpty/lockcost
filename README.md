<img src=".github/logo.svg" width="72" height="72" alt="">

# lockcost

Tells whether a migration locks a MySQL or MariaDB table, and for how long.

Not released yet.

## Install and update

Linux and macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/umpty/install/main/install.sh | sh -s -- lockcost
```

Windows:

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/umpty/install/main/install.ps1))) -Name lockcost
```

Run the same command again to update. With Homebrew: `brew install umpty/tap/lockcost` and `brew upgrade`.

## Usage

lockcost never connects to production. It prints questions that you ask there yourself, and runs the migration on a scratch server in Docker, of the same version and with rows it makes up:

```sh
lockcost questions | mysql --batch --raw --skip-column-names shop > facts.json
mysqldump --no-data --skip-lock-tables shop > schema.sql
lockcost check --facts facts.json --schema schema.sql migration.sql
```

```
MySQL 8.4.13 on mysql:8.4.13, the version of production

1  ALTER TABLE orders ADD COLUMN paid_at DATETIME  line 1
   ok         done in a moment (INSTANT)
   waits for  each open transaction that used orders
   run as     ALTER TABLE orders ADD COLUMN paid_at DATETIME, ALGORITHM=INSTANT

2  ALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL  line 2
   LOCKS      writes to orders stand still, reads go on (COPY, the table is written anew)
   time       55 s to 12 min (here 1 s for 500,812 rows, 68 MB)
   because    ALGORITHM=INSTANT is not supported. Reason: Need to rebuild the table to change column type. LOCK=NONE is not supported. Reason: COPY algorithm requires a lock
   waits for  each open transaction that used orders
   needs      10.5 GB of free disk until it is done
   note       replicas start it when it is done here, and fall behind by as long as it takes

A statement that waits keeps every later query on those tables waiting too. Give up in time: SET SESSION lock_wait_timeout = 5
A transaction was open for 2 min when production was asked
2 statements, 1 that locks for longer than 1s or fails
```

`run as` is the same statement in a form that the server refuses when it cannot do it that way.

The questions need a user with `SELECT` and `PROCESS`. They change nothing, wait at most 2 seconds for a table, and the answers hold names, sizes and settings, no rows. Without `--facts`, name the version yourself. The locks are then known, the time is not:

```sh
lockcost check --server mariadb:11.8.10 --schema schema.sql migration.sql
```

`--server mysql://user@host:port` uses an empty server of yours instead of Docker, with the password in `LOCKCOST_PASSWORD`. It refuses a server that holds databases, has replicas or belongs to a cluster. It only removes the databases that it made itself. Before it drops anything it looks whether that is still what it made, and not another table, view, trigger, routine or event, also one with the same name. If it is not, the run stops, the database stays, and the message says what to look at and how to remove it. So does the next run, also after one that was killed. A change by somebody else in the moment between its last look and the drop is not noticed. `lockcost check --help` describes every option.

The account needs these rights, and a run says at once which of them are missing:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, PROCESS, REFERENCES, INDEX, ALTER, SHOW DATABASES, EXECUTE, CREATE VIEW, SHOW VIEW, CREATE ROUTINE, ALTER ROUTINE, EVENT, TRIGGER, SUPER ON *.* TO lockcost;
GRANT SESSION_VARIABLES_ADMIN ON *.* TO lockcost;
```

The second line is for MySQL 8 and later, and MariaDB and MySQL 5.7 do not know it. `SUPER` is for triggers on a server with a binary log, `SESSION_VARIABLES_ADMIN` for the settings of its own session. `EVENT` and `SHOW DATABASES` let it see what others made, so that it keeps its hands off it. lockcost never changes a setting of the whole server on a server of yours.

### In a script

`--json` writes one document. A lock of up to `--limit`, one second by default, is no finding.

| Exit code | Meaning |
|---|---|
| 0 | Nothing locks for longer than the limit |
| 1 | A statement does, or fails |
| 2 | Wrong usage |
| 3 | Something was not judged, or the check could not finish |

### How it knows

- It asks the server, by trying each algorithm and lock from the best to the worst.
- It runs the statement on made-up rows in two sizes while other sessions read and write, and sees who stands still. Where the two differ, the worse one counts.
- It runs the statement next to open transactions and sees which ones it waits for.
- It gives the tables what their definition does not show, such as the hidden column that a dropped full text index leaves behind, after which MySQL refuses `INSTANT`.

### What to know

- Sizes come from the statistics of the server, `table_rows` and `data_length`, which it does not renew all the time. The questions also ask how large the files are. When the two do not fit, no time is given, a lock counts as longer than the limit, and the answer says to run `ANALYZE TABLE` and to ask again. Smaller errors are not noticed and end up in the time.
- The time is an estimate. The low end is the speed of your machine, the high end that of a common cloud volume, 3,000 operations and 125 MB a second, with a table that is not in memory. Other work on production makes it longer.
- Each statement is judged on the tables as the ones before it leave them. When one could not be carried out, those behind it about the same table are not judged either. After a `CALL`, `EXECUTE`, `LOCK TABLES` or a setting that is not carried out, nothing behind it is. `GET_LOCK` and `RELEASE_LOCK` do not count.
- A new table counts as unused only while no trigger, view, foreign key, routine or event connects it to one in use. It knows the routines and events that are in the schema or the migration: `mysqldump` adds routines with `--routines`. One that puts its SQL together itself can reach every table.
- The size of a table is not known any more after a trigger, a cascade or a function changed it.
- When a table that is copied has a key to a table in use, the copy can hold rows of that parent, as on MySQL 9.7 and 26.10. A write to the parent then waits, holding the child open, while the copy waits for that write at its end. The server does not see that as a deadlock: after `innodb_lock_wait_timeout`, 50 s by default, one of the two fails, and until then reads of the child stand still. lockcost says so when it sees it, with the setting of production as the longest time. When the scratch server of MySQL 9 copies a table that a foreign key ties to another, it gets at most 100,000 rows, because it needs about 2 KB of memory for each row. When it still runs out of its 1 GB, the answer says so.
- Adding a foreign key names every table up the chain that a cascade leads from.
- `waits for` names the transactions that used the table or its direct neighbours. On MySQL, a transaction that wrote a table further down the foreign keys can hold a change up too.
- Before MySQL 8, a change that adds a foreign key can fail while rows that lead to it are deleted or their keys changed, with a deadlock or with error 1025 (`Table is being used in foreign key check`). Run it when nobody does that.
- It judges the lock, not whether your rows fit. Where a value could be refused, a note says so, with a query that looks for it.
- It supports MySQL 5.7, 8.0, 8.4, 9.7 and 26.10, Percona Server 8.4 and MariaDB 10.5, 10.6, 10.11, 11.4, 11.8, 12.3 and 13.1.
- It does not judge Galera clusters and engines other than InnoDB. Aurora changes tables in its own way and needs an empty Aurora server with `--server`.
- A statement or a schema that names `mysql`, `sys` or `performance_schema` is not run. Dump only your own databases.

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
