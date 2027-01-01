---
name: create-ticket
description: Write a Jira ticket in the CARA project that someone else, or another agent, can pick up without asking questions.
---

# Create a CARA ticket

Jira site `clustron.atlassian.net`, project `CARA`. Use Task by default, Bug for a defect, Story only for work that needs subtasks. Leave assignee, sprint and priority empty.

## Answer these first

1. **What else on the board touches the same interface?** Search for tickets that change how things are addressed, authenticated or scheduled, or how a Project changes phase. If two tickets share a question that neither answers, get it decided first, not by whichever is coded first. *CARA-71 stored the leader's URL and CARA-74 moved the server onto the overlay; neither said which address the URL was. Both would have passed every test and failed at the first failover.*
2. **What does a user write in a manifest to reach this?** "Nothing, it is internal" is a fine answer. Then name the ticket that owns the user-facing side, if there should be one.
3. **What triggers it, and which flow works once it is done?** Read the code the ticket will touch; a ticket cut from a design document alone describes the goal, not the distance to it. If nothing triggers it yet, say so and name the ticket that will. *CARA-84 added a gate that accepted only a kind of evidence that no agent produced yet.*

## Template

In English. Title: imperative, at most 80 characters.

```markdown
## Type
feat | fix | refactor | test | docs | chore

## Context
Why this is needed, what happens today, links.

## Scope
What to change and where. What is not included.

## Acceptance criteria
- [ ] One checkable condition per line, with the level that proves it: unit, integration, e2e or VM

## Technical notes
Constraints, edge cases, `path/to/file.go` references.

## Verification
The exact commands to run.
```

## After creating it

Read the stored description back. Jira's conversion from Markdown drops tables and lists nested under a checkbox, and cuts bold text at a code span, without reporting an error.
