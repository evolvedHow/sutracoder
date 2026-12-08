---
name: code-review
description: Review the working-tree diff (or a named file set) for correctness bugs, risky changes and missing tests. Use when the user asks for a review, a second look, or "is this ready to commit".
---
# Code review

1. Collect the change: run `git diff` (and `git diff --staged`) in the
   workspace; if the user named files or a commit range, review those instead.
2. Read enough surrounding code to understand each hunk. Do not review lines
   you have not read.
3. Look for, in this order: correctness bugs (wrong logic, off-by-one, nil or
   error paths, races), behaviour changes the author may not intend, security
   issues (injection, secrets, unchecked input), and missing or broken tests.
4. Report findings most severe first. For each: `path:line`, one sentence on
   the defect, and a concrete failure scenario. Skip style nits unless asked.
5. If nothing survives scrutiny, say so plainly. Do not edit files unless the
   user asks you to fix what you found.
