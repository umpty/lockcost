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

```sh
lockcost
```

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
