---
id: ext.cosmos.agents
name: CosmosAgents
description: Delegate focused tasks (code review, research, analysis) to declared expert agents powered by the Antigravity SDK, then poll for progress and results.
intent_tags:
  - "expert"
  - "delegate"
  - "agent"
  - "review"
  - "专家"
  - "委派"
  - "外援"
---

# Cosmos Agents (expert delegation)

Use these tools when a task is better handled by a narrowly-scoped expert than by you directly
(for example a read-only code review). Experts run asynchronously and cannot exceed their declared
sandbox or tool allowlist.

## Workflow

1. `ext.cosmos.agents.list` — see which experts exist (name, description, sandbox, tools).
2. `ext.cosmos.agents.run` — `{agent, prompt, workspace?}`. Returns `task_id` immediately.
3. `ext.cosmos.agents.status` — `{task_id, since_seq?}`. Poll until `state` is terminal:
   `COMPLETED`, `FAILED`, `CANCELED`, `TIMED_OUT`. Pass the previous `next_seq` as `since_seq`
   to receive only new steps. Read `result` on completion.
4. `ext.cosmos.agents.cancel` — stop a task you no longer need.

## Rules

- State `AWAITING_APPROVAL` means a human must approve the expert before it starts. Tell the user;
  **never call `approve` yourself** — it is a human-only action.
- If a tool call returns "requires human approval" or "needs calibration", report it to the user
  instead of retrying.
- Do not put secrets in prompts; step output is stored in memory for about an hour.
- `run` rejects a `workspace` outside the expert's declared scope.
