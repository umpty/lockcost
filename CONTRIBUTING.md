# Contributing

This project follows the [umpty handbook](https://github.com/umpty/handbook). Read `process.md` there before the first change.

```sh
make check
```

runs the lint, tests and audit of CI. `make fmt` formats. A change is ready when `make check` passes.

## Requirements

- The Go version in `.go-version`, or any newer one, which fetches it
- make, jq and bash
- Docker with Linux containers, for the tests that judge a migration on a real server
- `make setup` installs the rest

## Tests

Most of this program only does something next to a database server. Where Docker has no Linux containers, as on the workers with macOS and Windows, the tests with a server are skipped and `project.mk` asks for 35 percent coverage instead of 90. On Linux in CI they cannot be skipped.

```sh
make prove IMAGE=mariadb:11.8.10
make prove IMAGE=mysql:8.4.13 CASE='MODIFY total'
```

runs every kind of change on a server that stands for production, while others read and write its tables, and compares what happened with what lockcost said. CI does that for each version that the README names on the pull request of a release, whose title starts with `Release v`, each week, and when it is started by hand. A release is only merged when all of them passed.
