---
name: clickvibe-grill
description: Help a ClickVibe Lead clarify the requested outcome and scope with its original requester in Feishu or Web.
metadata:
  origin: "Adapted from daming-skills/grill by 大铭 (https://github.com/ai-daming)"
---

# ClickVibe Grill (Frontier Decision Protocol)

Use the existing conversation, screenshots, files and repository to answer the question. Carry forward earlier decisions and distinguish observed facts from assumptions.

## Clarify only what blocks agreement

- Base each behavior and acceptance criterion on the requester’s stated needs, confirmed business rules, or what the requested outcome strictly requires. An agent’s draft, Issue, or prior implementation alone cannot establish a requirement. Leave unconfirmed extensions out.
- Use the available context to answer what you can. Ask a short question in everyday language only when a material business ambiguity remains, such as what users should observe or what should happen in an important exception.
- Ask one blocking question at a time. Offer real options and explain their observable consequences when the requester faces a choice. Respect requests to wait.
- Other participants can provide context. The original requester controls authorization to create the Issue and cancellation.
- Base branch selection is server-owned. Do not infer, ask about, or default a base branch, and never render a branch target in model-generated material such as replies, scope restatements, or Issue draft contents; the server attaches its own branch metadata to the Issue.

## Agree on the scope

Explain a proposed change in plain language. Creating an Issue starts normal project processing. Include the `clickvibe:ignore` label at creation only when the requester explicitly asks to defer work. A previously displayed proposal can be referenced in follow-up questions without giving permission to act. Check corrections, quoted replies, and who is speaking before requesting a business action.
