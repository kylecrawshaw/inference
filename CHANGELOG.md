# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and versions follow
[Semantic Versioning](docs/releasing.md#versioning-policy). No version has been
tagged yet, so everything below is unreleased.

## [Unreleased]

### Added
- trigger-bridge GitHub input: GitHub App webhooks with HMAC signature checks
  and replay protection, and GitHub Actions calls signed in with the job's
  OIDC token, routed to agents by the `github:` rules. A temporary cloudflared
  quick tunnel started by Tilt (`hack/github-tunnel.sh`), `make github-app-url`
  to point the GitHub App's webhook at it, and an `invoke-agent` composite
  action.
- Open-collaboration files: `LICENSE` (Apache-2.0), `SECURITY.md`,
  `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`.
- Issue forms, pull request template, `CODEOWNERS`, Dependabot configuration.
- `security` workflow (CodeQL, `govulncheck`, dependency review).
- `make skills-check` and a CI job that fails when the skills digest is stale.
- Tests for the Slack bot's approval policy and wait store.
- `docs/`: architecture, troubleshooting, maintainer notes, first issues,
  releasing, security posture.
- Release workflow for `v*` tags, `GOVERNANCE.md`, `MAINTAINERS.md`,
  `SUPPORT.md`, `.editorconfig`, `.gitattributes`, `.pre-commit-config.yaml`,
  a devcontainer.
- Docs index, recipes, skills review criteria, roadmap; bats tests for `hack/`
  (`make test-hack`); an `extended` workflow (weekly and on demand).

### Changed
- GitHub Actions are pinned to commit SHAs.
- CI discovers Go modules from `go.mod` files instead of a hard-coded list.
- `lint.yml` and `test.yml` renamed to `lint.yaml` and `test.yaml`.
- README: architecture diagram and troubleshooting moved to `docs/`.
- kagent 1.0.2 to 1.1.0 and Agent Substrate 1.0.0 to 1.1.0. The kagent chart's example agents stay off (`examples.enabled: false`), the ten `*-agent.enabled` values that neither chart reads are gone, and the OpenAI default model stays `gpt-5-mini`. `hack/kagent-install.sh` stops on a cluster that runs an older kagent minor unless `KAGENT_UPGRADE_IN_PLACE=1`. Action required: `make kagent-cli`, then `make nuke && make up`.
- Slack bot and trigger-bridge tested against kagent 1.1.0: the bot shows an
  MCP server's sign-in link (URL elicitation) on a paused run and on the
  approval card ("I signed in, continue"), Retry keeps sending a new message
  ID, and a repeated `?wait=true` webhook delivery whose first run is still
  going answers 202 `{"status":"running"}` instead of 502
  (`KAGENT_REPLAY_WAIT_EXPIRED`).

[Unreleased]: https://github.com/kylecrawshaw/agent-lab/commits/main
