---
name: start-ticket
description: Start work on a CARA Jira ticket and take it to an open pull request.
disable-model-invocation: true
---

# Start a ticket

The ticket is `$ARGUMENTS` (on `clustron.atlassian.net`). If no key was given, ask for it.

1. **Understand.** Read the ticket, the code it names, and open PRs that touch the same files. Done when you can say what happens today and what is missing.
2. **Agree.** Tell the user in a few sentences what will change, what will not, and how it will be verified. Ask only what would change the result, with a recommended answer to each question. Wait for the go-ahead.
3. **Build.** Move the ticket to In Progress and branch from an up-to-date `main`. Split work that needs more than a few hundred lines into several PRs, titled `(1/3)` and so on. Each one must leave `main` working: code that is not connected yet is fine, half a behaviour is not.
4. **Handle surprises.** A gap that makes this ticket's promise untrue is fixed here, or the ticket is changed. A separate older problem gets its own ticket.
5. **Verify.** Run the checks in `AGENTS.md`, including the row of its table that matches the change.
6. **Open the PR.** Title `[CARA-N] <type>: <what changes>`. In the body: what you ran, the result, and what you did not verify. Move the ticket to Review.
