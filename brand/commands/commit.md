---
description: draft a commit message for the staged changes
---
Read the staged changes with `git diff --staged` (fall back to `git diff` if
nothing is staged) and draft a commit message: a summary line of at most 72
characters in the imperative mood, a blank line, then a short body explaining
what changed and why. Show the message; do not run `git commit` unless asked.

$ARGUMENTS
