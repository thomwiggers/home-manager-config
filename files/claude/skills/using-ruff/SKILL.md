---
name: using-ruff
description: Use when linting or formatting Python code, setting up a new Python project's tooling, fixing ruff errors/warnings, choosing rule sets, configuring pyproject.toml, or replacing flake8/black/isort/pyupgrade/pylint.
---

# Using Ruff

Lint and format are **separate subcommands** — running one doesn't run the other. Don't also run black/isort/pyupgrade alongside ruff; pick ruff for both or neither, running both fights over line endings and import order.

**Fix issues by running the tool, not by hand-editing.** When `ruff check` or `ruff format` reports a problem, run `ruff check --fix` / `ruff format` and let it rewrite the file, then read the diff. Don't manually retype the fixed line(s) — manual edits drift from ruff's actual formatting rules (quote style, trailing commas, import order) and re-trigger the same finding next run.

## Config (pyproject.toml)

```toml
[tool.ruff]
line-length = 100
target-version = "py312"

[tool.ruff.lint]
select = ["E", "F", "I", "UP", "B", "C4", "SIM"]
# E = pycodestyle, F = pyflakes, I = isort, UP = pyupgrade, B = bugbear, C4 = comprehensions, SIM = simplify

[tool.ruff.format]
quote-style = "double"
```

`select = ["ALL"]` is tempting but noisy on real codebases — start from a curated set above and widen deliberately.

## Project CLAUDE.md

If a project uses ruff (ruff config in `pyproject.toml`, a `ruff.toml`, or a pre-commit hook), make sure that project's `CLAUDE.md` also states: fix lint/format issues by running `ruff check --fix` / `ruff format`, not by hand-editing. Add it if missing — don't rely on this skill or global instructions alone to be loaded in every session.

## Pre-commit integration

```yaml
- repo: https://github.com/astral-sh/ruff-pre-commit
  rev: <latest release>  # look it up; pin the same version as uv.lock
  hooks:
    - id: ruff-check
      args: [--fix]
    - id: ruff-format
```

## Common Mistakes

- Unpinned ruff version in CI vs local dev — rule sets change between releases, causing "works on my machine" lint diffs. Pin in both `pyproject.toml`/lockfile and pre-commit `rev`.
