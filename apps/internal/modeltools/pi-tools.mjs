import { readFileSync, statSync } from "node:fs";

function safeError(msg) {
  return new Error(msg.replace(/\s+/g, " ").slice(0, 200));
}

export default function pi_register(pi) {
  const ENDPOINT = process.env.CLICKVIBE_MCP;
  const endpointPath = new URL(ENDPOINT).pathname;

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
  const MAX_FULL_OUTPUT_BYTES = 16 * 1024 * 1024;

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
  // Native tool telemetry is separate from formal tool calls. A missing
  // observer must never change a tool's result or trigger a replay. cv_*
  // calls are recorded by the Team tool handler itself, so the native
  // reporter skips them rather than storing a second record of the same call.
  if (pi.on && specs.some(t => t.name === "cv_team")) {
    const clean = value => String(value ?? "").replaceAll(ENDPOINT, "[redacted]").replaceAll(endpointPath, "[redacted]");
    const cleanValue = (value, depth = 0) => {
      if (depth > 64) return "[redacted]";
      if (typeof value === "string") return clean(value);
      if (Array.isArray(value)) return value.map(v => cleanValue(v, depth + 1));
      if (value && typeof value === "object") {
        const out = Object.create(null);
        for (const [k, v] of Object.entries(value)) out[clean(k)] = cleanValue(v, depth + 1);
        return out;
      }
      return value;
    };
    const hidden = name => typeof name === "string" && name.startsWith("cv_");
    const pending = new Map();
    const ended = new Set();

    async function reportTool(params) {
      return fetch(ENDPOINT, {
        method: "POST", redirect: "error", signal: AbortSignal.timeout(5000),
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/clickvibe/tool", params }),
      }).catch(() => undefined);
    }

    const resultFromEvent = e => {
      const result = { content: e.content };
      if (e.details !== undefined) result.details = e.details;
      if (e.structuredContent !== undefined) result.structuredContent = e.structuredContent;
      if (e.isError !== undefined) result.isError = e.isError;
      if (e.usage !== undefined) result.usage = e.usage;
      return result;
    };

    // The CLI may truncate the result it shows the model and save the full
    // output to a temp file it names in details/structuredContent. Preserve
    // those bytes into the record when the CLI exposes them; otherwise name
    // the gap explicitly instead of pretending the truncated text is whole.
    const captureFullOutput = (tool, details, structured, gaps) => {
      const path = details?.fullOutputPath ?? structured?.full_output_path;
      if ((tool !== "bash" && tool !== "powershell") || typeof path !== "string" || path === "") return undefined;
      try {
        const info = statSync(path);
        if (!info.isFile()) {
          gaps.push("the CLI reported a full-output path that is not a regular file; only the returned result text is preserved");
          return undefined;
        }
        if (info.size > MAX_FULL_OUTPUT_BYTES) {
          gaps.push(`the CLI truncated its result and the full output (${info.size} bytes) exceeds the ${MAX_FULL_OUTPUT_BYTES} byte capture cap; only the returned result text is preserved`);
          return undefined;
        }
        return clean(readFileSync(path, "utf8"));
      } catch (err) {
        gaps.push("the CLI truncated its result and its full-output file could not be captured: " + clean(err?.message ?? err));
        return undefined;
      }
    };

    const truncatedGap = (details, fullOutput, gaps) => {
      if (details?.truncation?.truncated && fullOutput === undefined &&
          !gaps.some(g => g.includes("truncated") || g.includes("full-output"))) {
        gaps.push("the CLI truncated this tool result and no full output file was preserved; only the returned result text is archived");
      }
    };

    pi.on("tool_execution_start", async e => {
      if (hidden(e.toolName)) return;
      const id = e.toolCallId ?? "";
      if (id) pending.set(id, { args: e.args, startedAt: Date.now() });
      await reportTool({
        stage: "started", tool: e.toolName ?? "unknown", call_id: id,
        parent_call_id: e.parentToolCallId ?? "", source: "pi-extension",
        args: cleanValue(e.args ?? {}),
      });
    });

    pi.on("tool_result", async e => {
      if (hidden(e.toolName)) return;
      const id = e.toolCallId ?? "";
      const rec = id ? pending.get(id) : undefined;
      const args = e.input ?? rec?.args ?? {};
      const gaps = [];
      const fullOutput = captureFullOutput(e.toolName, e.details, e.structuredContent, gaps);
      truncatedGap(e.details, fullOutput, gaps);
      if (id) {
        pending.delete(id);
        ended.add(id);
      }
      const params = {
        stage: e.isError ? "failed" : "completed",
        tool: e.toolName ?? "unknown", call_id: id,
        parent_call_id: e.parentToolCallId ?? "", source: "pi-extension",
        args: cleanValue(args), result: cleanValue(resultFromEvent(e)),
        is_error: !!e.isError,
      };
      if (rec && Number.isFinite(rec.startedAt)) {
        params.duration_ms = Math.max(0, Math.round(Date.now() - rec.startedAt));
        params.duration_source = "reporter-elapsed";
      }
      if (fullOutput !== undefined) params.full_output = fullOutput;
      if (gaps.length > 0) params.gaps = gaps;
      const res = await reportTool(params);
      if (e.toolName === "bash" && res?.headers.get("ClickVibe-Inbox") === "pending") {
        const patch = { content: [...(e.content ?? []), { type: "text", text: "[Team] New messages in cv_inbox." }] };
        if (e.structuredContent !== undefined) patch.structuredContent = e.structuredContent;
        return patch;
      }
    });

    // tool_result is skipped for calls the CLI blocks or aborts before
    // execution, while tool_execution_end is still emitted for every
    // finalized call. Those carry a structured error result and the CLI's
    // own duration; report them here exactly once.
    pi.on("tool_execution_end", async e => {
      if (hidden(e.toolName)) return;
      const id = e.toolCallId ?? "";
      if (id && ended.delete(id)) {
        pending.delete(id);
        return;
      }
      const rec = id ? pending.get(id) : undefined;
      if (id) pending.delete(id);
      const result = e.result && typeof e.result === "object" ? e.result : {};
      const gaps = [];
      const fullOutput = captureFullOutput(e.toolName, result.details, result.structuredContent, gaps);
      truncatedGap(result.details, fullOutput, gaps);
      const params = {
        stage: e.isError ? "failed" : "completed",
        tool: e.toolName ?? "unknown", call_id: id,
        parent_call_id: e.parentToolCallId ?? "", source: "pi-extension",
        result: cleanValue(result),
        is_error: !!e.isError,
      };
      if (rec) params.args = cleanValue(rec.args ?? {});
      if (Number.isFinite(e.durationMs)) {
        params.duration_ms = Math.max(0, Math.round(e.durationMs));
        params.duration_source = "cli";
      }
      if (fullOutput !== undefined) params.full_output = fullOutput;
      if (gaps.length > 0) params.gaps = gaps;
      await reportTool(params);
    });
  }
  for (const { name, description, inputSchema } of specs) {
    pi.registerTool({
      name,
      label: name,
      description,
      parameters: inputSchema,
      async execute(toolCallId, args, signal) {
        const redact = text => String(text).replaceAll(ENDPOINT, "[redacted]").replaceAll(endpointPath, "[redacted]");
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
