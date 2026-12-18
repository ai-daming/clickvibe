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
