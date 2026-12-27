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

The comparison is being repeated and is filled in before the first release.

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
| Start, `lockcost --version` | under 50 ms | not yet |
| One statement on a table of any size, after the server started | under 30 s | not yet |
| The scratch server | at most 2 processors and 1 GB of memory | the limits that Docker gets |

## Entry points

| Input | Defended against |
|---|---|
| Migration and schema | At most 64 MB. Split like the client of the server does. Runs only on the scratch server. A statement of a kind that is not known is not run |
| Facts | One JSON object on a line, at most 1 MB each. Cut off or foreign files are refused. Only settings from a fixed list reach the scratch server, as arguments and never through a shell |
| `--server` | An image name or an address, told apart by a pattern. A password in it is refused. A server that holds databases is refused |
| Names and texts in the output | Characters that a terminal obeys are written as their number. Values in statements that change rows are left out |
| Docker | The container is published on 127.0.0.1 only, has a random password, and ends by itself after two hours, also when lockcost was killed. The next run removes it |

## Deviations

- **Less coverage where Docker has no Linux containers.** Most of the program only works next to a server. The workers with macOS and Windows skip those tests, and their floor is 45 percent. On Linux in CI they cannot be skipped, and the floor is 90.

## Done

- For each supported version, every kind of change in `cmd/lockcost/prove_test.go` was run on a server that stands for production while others used its tables, and what stood still is what lockcost said.
- The time in production is within the range it gave, in that same test.
- What was not judged is named, and changes the exit code.
- No container is left after a run that ended, failed or was interrupted.
- Every option, exit code and JSON field is documented and tested.
