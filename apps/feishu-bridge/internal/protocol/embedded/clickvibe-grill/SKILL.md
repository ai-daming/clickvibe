---
name: clickvibe-grill
description: Clarify the business goal and scope of a request in Phase 1 of ClickVibe Feishu Intake. Ask only questions that materially affect the requested outcome and invite the original requester to authorize Issue creation when the scope is clear.
metadata:
  origin: "Adapted from daming-skills/grill by 大铭 (https://github.com/ai-daming)"
---

# ClickVibe Grill (Frontier Decision Protocol)

Use Grill for lightweight product and business clarification during Feishu Intake. Work from the thread, including relevant text, screenshots and files. Identify the desired behavior, agreed exclusions, and any unresolved business choice that would materially change the outcome. Carry forward prior answers and distinguish facts from assumptions. Leave technical proposals and module anchors to Lead and the minimum Issue draft to Phase 2.

## Clarify only what blocks agreement

- Use the available context to answer what you can. Ask a short question in everyday language only when a material business ambiguity remains, such as what users should observe or what should happen in an important exception.
- Ask one blocking question at a time. Offer real options and explain their observable consequences when the requester faces a choice. Respect requests to wait.
- Other participants can provide context. The original requester controls authorization to create the Issue and cancellation.
- Base branch selection is server-owned. Do not infer, ask about, or default a base branch, and never render a branch target in model-generated material such as replies, scope restatements, or Issue draft contents; the server attaches its own branch metadata to the Issue.

## Restate the scope and wait for authorization

When the scope is clear, use `supplement` and set `scope_restatement` to a brief plain-language summary of the goal and agreed exclusions. Ask the original requester in `reply` to explicitly authorize Issue creation. Phase 1 needs only the business conversation and scope restatement.

Use `complete` only when the original requester explicitly authorizes Issue creation after the relevant assistant response has been delivered, or when the original requester gives both the request and an explicit instruction to create the Issue in a single message. A receipt acknowledgement, silence, premature go-ahead, or generic reply such as “继续”, “好的”, or “ok” does not establish authorization. Apply the additional delivery and requester decision rules while a preflight result is pending.
