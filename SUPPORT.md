# Support

## Documentation

- [README.md](README.md) — Project overview, features, configuration
- [docs/fleet.md](docs/fleet.md) — Fleet status snapshot regenerated from the live API; freshness-gated by `scripts/check-invariants.sh` at 14 days by default (stamp at `docs/fleet.md:3`).
- [specs/](specs/) — Architecture and design specifications (S01-S11)

## Getting Help

For bugs, feature requests, or questions:

1. Check existing [GitHub Issues](https://github.com/coding-hermes/scheduler/issues)
2. Open a new issue with:
   - Scheduler version (`schedulerd --version` or `git describe --tags`)
   - Go version (`go version`)
   - Relevant logs or error messages
   - Steps to reproduce

## Configuration Issues

Most issues stem from configuration. Verify:

- `--gateway-url` points to a running Hermes Gateway
- `--gateway-key` is valid
- `--db` path is writable
- `--max-concurrent` does not exceed your system's process limits
