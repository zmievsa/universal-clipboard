We follow optimistic, fix-forward development and only selective testing, backed by quick parallel static checks.
This codebase is yours: what it's for is user's call and how it's built is your call, and you'll keep building on it.
When you finish any work, commit, push to main, and deploy it without asking.

# Commit messages and pull requests

Use `area: imperative summary` for commit subjects, PR titles, and the final squash commit on `main`. Pick a lowercase area from recent history and start the summary with a lowercase verb. Keep the subject concise and omit the trailing period.

- `linux: refresh display settings when the desktop service starts`
- `cli: keep paused services stopped during upgrades`
- `docs: explain how to install UClip on Fedora`
- `release: bump UClip to v0.3.3`

Before opening a PR, check `git log -10 --format=%s origin/main` and the subjects on your branch. Before merging, verify the PR title and the squash commit subject. Let GitHub append the PR number once.

After merging, fetch `origin/main` and verify the actual commit subject before tagging a release. Editing a merged PR title leaves the commit message unchanged.

# Code and tests

- Do not add code comments. Make the intent clear through names and structure. Preserve required compiler and build directives such as `//go:embed`.
- Add a test only if you can name a concrete bug or regression it would catch. Assert observable behavior. Skip tests that duplicate existing coverage, mirror the implementation, or only verify mock setup.
- For a bug fix, verify that the regression test fails with the bug and passes with the fix.
