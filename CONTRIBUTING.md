# Contributing to Holt

Guidelines for contributing code and documentation to `0ttr-hq/holt`. These follow the shared [0ttr Contribution Guidelines](https://github.com/0ttr-hq/.github/blob/main/CONTRIBUTING.md) and are a living document that will evolve over time.

## Filing issues

Open an issue for bugs, unclear documentation, or focused feature requests. Include reproduction steps, expected vs. actual behavior, and your Go, Python, or OS version where relevant.

For security vulnerabilities, email [hello@0ttr.com](mailto:hello@0ttr.com) instead of opening a public issue (see the [Security Policy](https://github.com/0ttr-hq/.github/blob/main/SECURITY.md)).

## Pull requests and quality bar

Contributions are licensed under Holt's [MIT License](LICENSE). No Contributor License Agreement (CLA) is required.

**What makes a good PR:**

- Focuses on one clear bug fix, feature, or doc improvement.
- Passes all local checks before review.
- Explains what changed, why it changed, and which checks you ran.
- Keeps Holt's zero-CGo, single-binary design intact (`CGO_ENABLED=0`).

**What gets closed or rejected:**

- Internal planning docs, competitive or business strategy memos, private operational notes, or scratch files.
- Unverified AI-generated dumps or sweeping unrelated formatting changes.
- Private hostnames, internal chat URLs, personal paths, or secrets in docs, examples, or test fixtures.
- Unannounced breaking changes to the HTTP API, MCP tools, or SQLite schema. Open an issue first for larger changes.

## Code style and checks

Run these checks before opening a PR:

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test -v ./...
```

If you touch `lora/`, also run:

```bash
python3 -m unittest discover -s lora -v
```

Prefer the Go standard library and avoid adding CGo or unnecessary external dependencies. Add tests for new behavior or bug fixes.

## Documentation standards

Public docs in this repository should help users build, configure, run, integrate, and troubleshoot Holt.

- Keep examples and test fixtures generic (use placeholders such as `127.0.0.1`, `myproject`, or `example.com`).
- Keep internal roadmaps, strategy notes, private infrastructure configs, and internal PR workflow notes out of this repo.
- Follow the 0ttr voice: result first, short sentences, concrete commands, and the Oxford comma. No em-dashes, no emoji, and no hype or buzzwords.

## Naming conventions

- **Product:** `Holt` in prose, `holt` for the CLI, binary, and Go package. Never write `HOLT` in body text, `holt.ai`, or `HoltAI`.
- **Studio:** `0ttr` (lowercase with a leading digit zero, even at the start of a sentence). Never write `Ottr` or `0TTR`.
- **Full reference:** `Holt by 0ttr` and `0ttr-hq/holt`.
- **Public separation:** Never include internal company names, private codenames, or private infrastructure references in public files, commits, or PR descriptions.

## Code of conduct

This repository follows the [0ttr Code of Conduct](https://github.com/0ttr-hq/.github/blob/main/CODE_OF_CONDUCT.md). Be respectful, direct, and constructive.
