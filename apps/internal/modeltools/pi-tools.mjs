function safeError(msg) {
  return new Error(msg.replace(/\s+/g, " ").slice(0, 200));
}

export default function pi_register(pi) {
  const ENDPOINT = process.env.CLICKVIBE_MCP;

  function validateEndpoint(url) {
    let u;
    try {
      u = new URL(url);
    } catch {
      throw safeError("CLICKVIBE_MCP is not a valid URL");
    }
    if (u.pathname === "/") throw new Error("missing path");
    if (u.protocol !== "http:") throw safeError("CLICKVIBE_MCP must be plain http");
    const h = u.hostname;
    if (h !== "127.0.0.1" && h !== "localhost" && h !== "[::1]" && h !== "::1") {
      throw safeError("CLICKVIBE_MCP host must be loopback");
    }
    if (!/^\d{1,5}$/.test(u.port)) throw safeError("CLICKVIBE_MCP port invalid");
    if (u.username || u.password) throw safeError("CLICKVIBE_MCP must not contain credentials");
  }

  validateEndpoint(ENDPOINT);
  const specs = JSON.parse(process.env.CLICKVIBE_TOOLS);
  // Internal steering entry (#737): claim pending team input at a native
  // turn boundary and continue once with it as a custom message. The claim
  // is confirmed only when the entry actually appears in a later model
  // context. Endpoint failures and aborts never change the original turn
  // result and never replay anything; an unconfirmed claim is handed back
  // by the round itself.
  if (pi.on && process.env.CLICKVIBE_STEER === "1") {
    const steerRPC = async (method, params) => {
      const res = await fetch(ENDPOINT, {
        method: "POST", redirect: "error", signal: AbortSignal.timeout(3000),
        headers: { "content-type": "application/json", accept: "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: method, method, params }),
      }).catch(() => { throw new Error("steering unavailable"); });
      if (!res.ok) throw new Error("steering unavailable");
      const payload = await res.json().catch(() => { throw new Error("steering unavailable"); });
      if (payload?.jsonrpc !== "2.0" || payload?.id !== method || payload?.error) throw new Error("steering unavailable");
      return payload.result;
    };
    let steer = null; // { id, body } appended to the turn, awaiting context confirmation
    pi.on("turn_end", async e => {
      if (e.outcome !== "completed" || !Array.isArray(e.entries)) return;
      if (steer) return; // one outstanding batch; the continued turn must cover it first
      try {
        const result = await steerRPC("clickvibe/steer/take", {});
        const id = result?.id, body = result?.body;
        if (typeof id !== "string" || id === "" || typeof body !== "string" || body === "") return;
        steer = { id, body };
        // Real Pi 1.7.0 renders this as a context message with role
        // "custom", customType "team" and details.batch set, which is
        // exactly what the context hook below matches on.
        return { entries: [...e.entries, { type: "custom_message", customType: "team", details: { batch: steer.id }, content: steer.body, display: false }], continue: true };
      } catch {
        console.error("steering take failed"); // no response or user text
        return; // leave the batch untouched on the server: unconfirmed claims are returned
      }
    });
    pi.on("context", async e => {
      if (!steer || !Array.isArray(e.messages)) return;
      // Match on the message identity, never on the content: the batch id
      // ties the appended entry to the claim without comparing bodies.
      if (!e.messages.some(m => m?.role === "custom" && m?.customType === "team" && m?.details?.batch === steer.id)) return;
      const { id } = steer;
      try {
        await steerRPC("clickvibe/steer/confirm", { id });
        steer = null;
      } catch {
        console.error("steering confirm failed"); // no response or user text
        // Leave steer set only until this batch is matched again; an
        // unconfirmed claim is handed back by the round itself.
      }
    });
  }
  // Native Shell telemetry is separate from formal tool calls. A missing
  // observer must never change a command's result or trigger a replay.
  if (pi.on && specs.some(t => t.name === "cv_team")) {
    const clean = value => String(value ?? "").replaceAll(ENDPOINT, "[redacted]").replaceAll(new URL(ENDPOINT).pathname, "[redacted]");
    async function report(e, stage, output) {
      const command = clean(e.input?.command ?? e.args?.command).slice(0, 2048);
      const res = await fetch(ENDPOINT, {
        method: "POST", redirect: "error", signal: AbortSignal.timeout(3000),
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/clickvibe/command", params: { command, stage, output } }),
      }).catch(() => {});
      if (stage !== "started" && res?.headers.get("ClickVibe-Inbox") === "pending") {
        return { content: [...(e.content ?? []), { type: "text", text: "[Team] New messages in cv_inbox." }] };
      }
    }
    pi.on("tool_execution_start", async e => {
      if (e.toolName !== "bash") return;
      await report(e, "started", "");
    });
    pi.on("tool_result", e => {
      if (e.toolName !== "bash") return;
      const output = clean(e.content?.filter(c => c.type === "text").map(c => c.text).join("\n")).slice(-2048);
      return report(e, e.isError ? "failed" : "completed", output);
    });
  }
  for (const { name, description, inputSchema } of specs) {
    pi.registerTool({
      name,
      label: name,
      description,
      parameters: inputSchema,
      async execute(toolCallId, args, signal) {
        const redact = text => String(text).replaceAll(ENDPOINT, "[redacted]").replaceAll(new URL(ENDPOINT).pathname, "[redacted]");
        const timer = AbortSignal.timeout(60000);
        const ac = AbortSignal.any(signal ? [signal, timer] : [timer]);
        let res, payload;
        try {
          if (signal?.aborted) throw new Error("Cancelled");
          res = await fetch(ENDPOINT, {
            method: "POST",
            redirect: "error",
            headers: { "content-type": "application/json", accept: "application/json" },
            body: JSON.stringify({ jsonrpc: "2.0", id: toolCallId, method: "tools/call", params: { name, arguments: args } }),
            signal: ac,
          });
          if (res.ok) payload = await res.json();
        } catch (e) {
          if (signal?.aborted) throw safeError("cancelled");
          if (timer.reason?.name === "TimeoutError" || /timeout/i.test(String(e?.name))) throw safeError("request timed out");
          throw new Error("request failed");
        }
        if (!res.ok) throw safeError("HTTP status " + res.status);
        if (payload?.jsonrpc !== "2.0" || payload?.id !== toolCallId) throw safeError("invalid JSON-RPC response");
        if (payload?.error) throw safeError("tool error " + payload.error.code + ": " + redact(payload.error.message).slice(0, 120));
        const content = payload?.result?.content;
        const image = c => c?.type === "image" && typeof c.data === "string" && typeof c.mimeType === "string" && c.mimeType.startsWith("image/");
        if (!Array.isArray(content) || content.some((c) => !image(c) && (c?.type !== "text" || typeof c?.text !== "string"))) {
          throw safeError("invalid tool result shape");
        }
        if (payload.result.isError) throw safeError(redact(content[0]?.text ?? "tool failed"));
        return {
          content: content.map((c) => image(c) ? c : ({ type: "text", text: c.text.replaceAll(ENDPOINT, "[redacted]") })),
          details: {},
        };
      },
    });
  }
}
