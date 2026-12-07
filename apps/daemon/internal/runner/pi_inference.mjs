// Loaded only by the daemon's pure Pi RPC launcher. Keep the upstream CLI's
// model resolution, session and RPC behavior, replacing its retry policy at
// the provider fetch boundary.
import { setTimeout as sleep } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';
import { join } from 'node:path';

const [dist, ...args] = process.argv.slice(1);
const load = (path) => import(pathToFileURL(join(dist, path)).href);
const { ModelRuntime } = await load('core/model-runtime.js');
const { AgentSession } = await load('core/agent-session.js');
const { SettingsManager } = await load('core/settings-manager.js');
const { setupCli } = await load('cli/setup.js');
const { main } = await load('main.js');

const getRetrySettings = SettingsManager.prototype.getRetrySettings;
SettingsManager.prototype.getRetrySettings = function () {
    return { ...getRetrySettings.call(this), enabled: false };
};
// Pi can automatically compact and continue after a failed inference.
const checkCompaction = AgentSession.prototype._checkCompaction;
AgentSession.prototype._checkCompaction = function (message, ...args) {
    if (message?.stopReason === 'error') return false;
    return checkCompaction.call(this, message, ...args);
};
const handlePostAgentRun = AgentSession.prototype._handlePostAgentRun;
AgentSession.prototype._handlePostAgentRun = function () {
    // A terminal provider error ends this turn, even when a steer arrived
    // during the request. Pi would otherwise start a fresh agent loop.
    if (this._lastAssistantMessage?.stopReason === 'error') this.clearQueue();
    return handlePostAgentRun.call(this);
};
const streamSimple = ModelRuntime.prototype.streamSimple;
ModelRuntime.prototype.streamSimple = function (model, context, options) {
    return streamSimple.call(this, model, context, {
        ...options,
        maxRetries: 0,
        fetch: options?.fetch?.[managedFetch] ? options.fetch : inferenceFetch(options?.fetch ?? globalThis.fetch, options?.signal),
    });
};

const managedFetch = Symbol('managed inference fetch');
const maxAttempts = 4;
const maxErrorBytes = 16 * 1024;

async function readError(response) {
    const reader = response.body?.getReader();
    if (!reader) return '';
    const decoder = new TextDecoder();
    let text = '';
    let bytes = 0;
    try {
        while (true) {
            const { done, value } = await reader.read();
            if (done) return text + decoder.decode();
            bytes += value.length;
            if (bytes > maxErrorBytes) return '';
            text += decoder.decode(value, { stream: true });
        }
    } finally {
        await reader.cancel().catch(() => {});
    }
}

function scalarCode(value) {
    return typeof value === 'string' || typeof value === 'number' ? String(value) : '';
}

function classify(status, body) {
    let error;
    let message = body;
    try {
        const parsed = JSON.parse(body);
        error = parsed?.error ?? parsed;
        message = typeof error?.message === 'string' ? error.message : '';
    } catch {}
    const code = scalarCode(error?.code);
    const type = scalarCode(error?.type);
    const hasCode = (pattern) => pattern.test(code) || pattern.test(type);
    // Render only local diagnostic text. Provider fields can contain credentials.
    if (hasCode(/^invalid_stop_sequence$/i)
        || /^\s*(?:error:\s*)?(?:invalid stop sequence\b|(?:the )?(?:requested )?stop sequence is invalid\b)/i.test(message)) {
        return ['invalid_stop_sequence: requested stop sequence is invalid', false];
    }
    if ([401, 403].includes(status) || ['401', '403'].includes(scalarCode(error?.status)) || hasCode(/^(401|403|invalid_api_key|authentication_error|permission_denied)$/i)
        || /unauthori[sz]ed|forbidden|authentication fail|(?:invalid|incorrect) api key|invalid access token/i.test(message)) {
        return ['authentication or permission denied', false];
    }
    if (status === 404 || hasCode(/^(404|model_not_found|invalid_model)$/i)
        || /model.{0,80}(not found|does not exist|doesn't exist|unavailable|not supported)/i.test(message)) {
        return ['model unavailable', false];
    }
    if (hasCode(/^(context_length_exceeded|context_window_exceeded|prompt_too_long)$/i)
        || /context (length|window).{0,80}(exceed|overflow|too (large|long))|maximum context|context overflow|too many tokens|prompt is too long/i.test(message)) {
        return ['context window exceeded', false];
    }
    if (hasCode(/^(1308|insufficient_quota|quota_exceeded|billing_error|billing_hard_limit_reached|billing_not_active)$/i)
        || /insufficient quota|quota (?:exceeded|exhausted)|billing/i.test(message)) {
        return ['provider quota or billing limit', false];
    }
    if (hasCode(/^(invalid_parameter|invalid_request_parameter|unsupported_parameter|unknown_parameter)$/i)
        || /^\s*(?:error:\s*)?(?:(?:invalid|unsupported|unknown) (?:request )?parameter\b|(?:the )?(?:request )?parameter\b[^\r\n]{0,80}\bis invalid\b)/i.test(message)) {
        return ['invalid inference parameter', false];
    }
    if (code === '1302') return ['provider rate limit (code 1302)', true];
    if (status === 429 || hasCode(/^(rate_limit_exceeded|rate_limit_error|too_many_requests)$/i)) {
        return ['provider rate limit', true];
    }
    // Some providers send an uncoded limiter message with HTTP 400. Require
    // the whole diagnostic so echoed input and appended details cannot match.
    if (status === 400 && error?.code == null && error?.type == null) {
        const diagnostic = message.trim();
        if (/^(?:rate limit exceeded|too many requests|request frequency limit exceeded)(?:[,.] (?:please )?(?:retry|try again) later)?[.!]?$/i.test(diagnostic)
            || /^(?:请求过于频繁[，,]请稍后重试|您的账户已达到速率限制[，,]请您控制请求频率)[。！.!]?$/.test(diagnostic)) {
            return ['provider rate limit', true];
        }
    }
    if (status >= 500 && /^(?:error:\s*)?rate[ _-]?limit[.!]?\s*$|rate[ _-]?limit(?:ed|.{0,32}(?:exceed|reach|retry))|too many requests|request frequency limit/i.test(message)) {
        return ['provider rate limit', true];
    }
    return ['provider rejected the inference request', false];
}

function inferenceFetch(fetch, turnSignal) {
    const wrapped = async (input, init) => {
        // Provider fetch options can also be used for auxiliary reads. Only
        // retry inference POSTs with a body the SDK has already materialized.
        const replayable = init?.method?.toUpperCase() === 'POST'
            && (typeof init.body === 'string' || init.body instanceof Uint8Array);
        const signals = [turnSignal, init?.signal].filter(Boolean);
        const signal = signals.length > 0 ? AbortSignal.any(signals) : undefined;
        for (let attempt = 1; ; attempt++) {
            signal?.throwIfAborted();
            const response = await fetch(input, { ...init, signal });
            if (response.ok || !replayable) return response;
            let body = '';
            if ([401, 403, 404].includes(response.status)) {
                void response.body?.cancel().catch(() => {});
            } else {
                try {
                    body = await readError(response);
                } catch {
                    signal?.throwIfAborted();
                }
            }
            const [cause, retry] = classify(response.status, body);
            const status = response.status;
            if (!retry || attempt === maxAttempts) {
                const suffix = retry ? ` after ${attempt} attempts` : '';
                // Preserve the HTTP status for SDK classification and keep
                // arbitrary upstream bodies and headers out of Pi diagnostics.
                return new Response(JSON.stringify({ error: { message: `HTTP ${status} ${cause}${suffix}` } }), {
                    status,
                    headers: { 'content-type': 'application/json' },
                });
            }
            const ceiling = 500 * 2 ** (attempt - 1);
            const delay = Math.floor(ceiling / 2 + Math.random() * ceiling / 2);
            process.stderr.write(`clickvibe-pi-wait: ${cause}, attempt ${attempt + 1}/${maxAttempts} in ${delay}ms\n`);
            await sleep(delay, undefined, { signal });
        }
    };
    wrapped[managedFetch] = true;
    return wrapped;
}

setupCli();
await main(args);
