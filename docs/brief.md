# Brief

| Field | Value |
|---|---|
| Size | tool |
| Blueprint | [cli.md](https://github.com/umpty/handbook/blob/main/blueprints/cli.md) |
| Stack | go |
| Owner | ssl |

## Problem

A migration that takes milliseconds on a developer's machine can stop every write to a large table for an hour in production. Whether it does depends on the exact version of the server, on settings, on what happened to the table before, and on the size of the data. The manual has a table of operations for each version, with exceptions in the text around it, and MariaDB differs from MySQL. People guess, or find out in production.

## Users

Developers who write a migration and people who run it, on MySQL or MariaDB with InnoDB. They know what an index and a transaction are, and not which change needs which algorithm in which version. They can run a query in production, or know who can, and they do not want a new tool to connect to it.

## Prior art

dbsafe was run on MySQL 8.4.13 with 28 kinds of `ALTER TABLE`, and its answer was compared with the best algorithm and lock that the same server accepted.

| Tool | Used or read | Gets right | Gets wrong | We take |
|---|---|---|---|---|
| dbsafe 0.6.9 | Used | 25 of 28. Reads the size, the triggers and the foreign keys. Knows Aurora, Galera and group replication. Writes a delete in parts, and the statement that undoes a change | Promises `INSTANT` in the other three, where the server rebuilds the table: after a full text index was dropped, after 64 instant changes, and on a compressed table. Connects to production. No MariaDB, no MySQL 5.7, no time for the change | Reading the size, saying what replicas notice |
| Atlas, its lint | Read, its manual | Rules for changes that copy or block, in a review | Those are in the paid version. Rules, so no size, history or time | The place where it runs: before the migration, in a script |
| Skeema | Read, its manual | Adds `ALGORITHM` and `LOCK` to what it runs, so the server refuses instead of locking | You have to know which ones, and find out when it runs | The guard, with the right words filled in |
| gh-ost, pt-online-schema-change | Read, their manuals | Change a table without a lock | Slow, and not needed for most changes. They do not say which ones | Nothing, they are what to use after a bad answer |

## What makes this one worth using

It does not know rules, it asks and measures. The answer comes from a server of the same version, with the settings of production and tables in the same hidden state, that carried the statement out while others read and wrote. And it compares that with the size in production, so the answer is a time and not only a kind of lock.

## Stack

Go: it is one binary for people without a toolchain, and nearly all of its time goes to talking to a server ([stack.md](https://github.com/umpty/handbook/blob/main/stack.md)). The database driver is written in Go and needs no client library. Rust was ruled out because nothing here depends on the speed of the program itself, Python because users would need a runtime.

## Scope

- `lockcost questions` prints the SQL that asks production for its version, settings, sizes and the hidden state of its tables.
- `lockcost check` judges each statement of a migration, as text or JSON, on a scratch server that it starts in Docker or on an empty one that is named.
- The answer for each statement: who waits, for how long, which open transactions it waits for, the disk it needs, and the statement in a form that the server refuses when it cannot keep the promise.

## Non goals

- Connecting to production, or running a migration there.
- Changing a table without a lock, as gh-ost and pt-online-schema-change do.
- Style rules for SQL.
- Engines other than InnoDB, Aurora on a scratch server that is not Aurora, and Galera clusters.
- PostgreSQL.

## Updates

One command installs and updates it, with the umpty installer or Homebrew. Nothing is stored between runs, so there is nothing to migrate.

## Budgets

| Budget | Target | Measured by |
|---|---|---|
| Start, `lockcost --version` | under 50 ms | 200 runs: median 15 ms, on a Mac with a load of 55 |
| One statement on a table of any size, after the server started | under 30 s, and about 50 s more once where MySQL 9 locks up with the edits of a parent | 3 to 10 s for a new column, an index and a copy of a table with 84 million rows in production, on the same Mac. The server starts in 8 s |
| The scratch server | at most 2 processors and 1 GB of memory | the limits that Docker gets |

## Entry points

| Input | Defended against |
|---|---|
| Migration and schema | At most 64 MB. Split like the client of the server does. Runs only on the scratch server. A statement of a kind that is not known is not run |
| Facts | One JSON object on a line, at most 1 MB each. Cut off or foreign files are refused. Only settings from a fixed list reach the scratch server, as arguments and never through a shell |
| `--server` | An image name or an address, told apart by a pattern. A password in it is refused. It can be the wrong server: one that holds databases, also those the user may not see, that has replicas or is in a cluster, is refused, and so is an account that cannot see all of them. Only databases that this run made, each noted before, are ever dropped, and not when they hold anything of somebody else, also under the same name: InnoDB gives each table a number of its own. Between that look and the drop is a moment in which it would not be noticed. Accounts, settings of the server and its own databases are out of reach |
| Names and texts in the output | Characters that a terminal obeys are written as their number. Values in statements that change rows are left out |
| Docker | The container is published on 127.0.0.1 only, has a random password, and ends by itself after two hours, also when lockcost was killed. The next run removes it |

## Deviations

- **Less coverage where Docker has no Linux containers.** Most of the program only works next to a server. The workers with macOS and Windows skip those tests, and their floor is 35 percent. On Linux in CI they cannot be skipped, and the floor is 90.

## Done

- For each supported version, every kind of change in `cmd/lockcost/prove_test.go` was run on a server that stands for production. Next to it a session read each table that was there before the migration, and another one locked a row in it, inserted, updated and deleted one, and deleted a parent that others refer to. What stood still is what lockcost said. A wait counts from half a second, or from half the time of a copy when that is shorter.
- After a change that is said to be `INSTANT` nobody stood still for more than half a second, on top of what a session that uses none of the tables had to wait at that moment.
- In that same test, for each version on its own, at most 1 in 20 of the times in production is outside of the range that was given with half a second to spare, and none is more than twice as long.
- It runs for all versions on the pull request of each release, and each week.
- What was not judged is named, and changes the exit code.
- No container is left after a run that ended, failed or was interrupted.
- Every option, exit code and JSON field is documented and tested.
