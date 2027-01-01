---
name: finish-pr
description: Check that a cara pull request is ready, merge it, and close its ticket.
disable-model-invocation: true
---

# Finish a pull request

The PR or ticket is `$ARGUMENTS`. If none was given, use the current branch's PR.

1. **Check that it is ready.** All of these hold; otherwise stop and say which one does not:
   - Every CI check on the latest commit has finished and passed. A check that is pending, or a list that comes back empty, is not a pass.
   - The evidence `AGENTS.md` asks for is in the PR.
   - No review comment is left unanswered.
2. **Check it against today's `main`.** When `main` has moved since CI ran, merge `main` into the branch and let CI run again. Look for a migration number that `main` already uses: git reports no conflict, and the server will not start.
3. **Merge**: `gh pr merge <number> --merge --match-head-commit <sha you checked>`. If another open PR is based on this branch, change its base to `main` before deleting the branch.
4. **Watch `main`** until its CI run for the merge commit has passed. If it fails, tell the user at once.
5. **Close up.** Delete the branch. Move the ticket to Done if this was its last PR; otherwise comment on what is left.
