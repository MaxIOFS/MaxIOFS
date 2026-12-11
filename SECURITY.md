# Security Policy

## Supported versions

Security fixes go into the next release. Only the latest release gets them, so
[upgrade](https://docs.maxiofs.com/deployment/upgrades/) to it.

| Version | Security fixes |
|---------|----------------|
| [Latest release](https://github.com/MaxIOFS/MaxIOFS/releases/latest) | ✅ |
| Any earlier release | ❌ |

## Reporting a vulnerability

**Do not open a public issue.** Report it in private, in either way:

- On GitHub: **[Report a vulnerability](https://github.com/MaxIOFS/MaxIOFS/security/advisories/new)**
- By email: [support@maxiofs.com](mailto:support@maxiofs.com)

Include:

- the version (`maxiofs --version`) and how it was installed;
- the steps to reproduce it, on a test installation;
- what an attacker gains, and what account or access it takes.

Test only on an installation of your own. Do not send anybody's data or
credentials.

## What happens next

1. The report is reproduced and answered in private.
2. The fix is written, with a test that fails without it.
3. It goes out in a release, listed in the [changelog](CHANGELOG.md).
4. The advisory is published, with credit to you unless you prefer none.

Please keep the details private until the release is out.

## What is checked

- Each nightly build runs the test suites, `govulncheck`, `npm audit` and
  `gosec`. A failure publishes nothing.
- GitHub runs CodeQL, Dependabot and secret scanning on the repository.

How MaxIOFS protects data and access is in the
[security reference](https://docs.maxiofs.com/reference/security/).
