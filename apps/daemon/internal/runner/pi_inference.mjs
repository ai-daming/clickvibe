// Loaded only by the daemon's pure Pi RPC launcher. Keep the upstream CLI's
// model resolution, session and RPC behavior, replacing its retry policy at
// the provider fetch boundary and, when the daemon configured a Worker
// backup model, arming a Pi 1.7.0 virtual model that reroutes one failed
// inference from the rate-limited primary to the physical backup.
import { setTimeout as sleep } from 'node:timers/promises';
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
import { join } from 'node:path';

const [dist, ...rawArgs] = process.argv.slice(1);
const load = (path) => import(pathToFileURL(join(dist, path)).href);
const { ModelRuntime } = await load('core/model-runtime.js');
const { AgentSession } = await load('core/agent-session.js');
const { SettingsManager } = await load('core/settings-manager.js');
const { isVirtualModel } = await load('core/virtual-models.js');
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
    const message = this._lastAssistantMessage;
    // The alternate attempt continues this same turn, session and identity,
    // so a steer that arrived during the failed request stays queued, exactly
    // like the native retry this replaces. A terminal failure still ends the
    // turn and drops the queue.
    if (message?.stopReason === 'error' && fallbackActive(this, message)) {
        try {
            // Omit the failed attempt from the projected context the same way
            // the native retry does, so the continuation request rebuilds on
            // the original history and Pi accepts the continuation.
            this._omitRecoveryAttempt(message);
        } catch {
            return handlePostAgentRun.call(this);
        }
        this._lastAssistantMessage = undefined;
        this._failedResponse = message;
        return true;
    }
    if (message?.stopReason === 'error' && cv) {
        // Fixed local categories only: provider or exception text never
        // reaches this diagnostic channel.
        cvNote(`alternate not attempted: armed=${cv.armed} rateLimit=${isRateLimitCause(message.errorMessage)} virtual=${isVirtualModel(this.agent?.state?.model)}`);
    }
    if (message?.stopReason === 'error') this.clearQueue();
    // A terminal provider error ends this turn, even when a steer arrived
    // during the request. Pi would otherwise start a fresh agent loop.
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
    if (code === '1302') return ['provider rate limit (code 1302)', true, true];
    if (status === 429 || hasCode(/^(rate_limit_exceeded|rate_limit_error|too_many_requests)$/i)) {
        return ['provider rate limit', true, status === 429];
    }
    // Some providers send an uncoded limiter message with HTTP 400. Require
    // the whole diagnostic so echoed input and appended details cannot match.
    if (status === 400 && error?.code == null && error?.type == null) {
        const diagnostic = message.trim();
        if (/^(?:rate limit exceeded|too many requests|request frequency limit exceeded)(?:[,.] (?:please )?(?:retry|try again) later)?[.!]?$/i.test(diagnostic)
            || /^(?:请求过于频繁[，,]请稍后重试|您的账户已达到速率限制[，,]请您控制请求频率)[。！.!]?$/.test(diagnostic)) {
            return ['provider rate limit', true, false];
        }
    }
    if (status >= 500 && /^(?:error:\s*)?rate[ _-]?limit[.!]?\s*$|rate[ _-]?limit(?:ed|.{0,32}(?:exceed|reach|retry))|too many requests|request frequency limit/i.test(message)) {
        return ['provider rate limit', true, false];
    }
    return ['provider rejected the inference request', false];
}

function inferenceFetch(fetch, turnSignal) {
    const armed = cv?.armed === true;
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
            const [cause, retry, strict] = classify(response.status, body);
            const status = response.status;
            // Armed routes never replay the same model: the first definite
            // HTTP 429 or structured 1302 that passes the classifier guards
            // ends the attempt with the switch marker so the route can fail
            // the inference over once, while broader legacy limiter matches
            // end it without retries or a switch. Unarmed sessions keep the
            // bounded same-model retry ladder.
            if (!retry || attempt === maxAttempts || armed) {
                const suffix = !armed && retry ? ` after ${attempt} attempts` : '';
                // Preserve the HTTP status for SDK classification and keep
                // arbitrary upstream bodies and headers out of Pi diagnostics.
                // The marker field lets the fallback gate recognize this
                // exact managed-fetch verdict after SDK rewrapping; it is
                // emitted only for a strict armed verdict, so the legacy
                // single-model diagnostic is unchanged.
                const error = { message: `HTTP ${status} ${cause}${suffix}` };
                if (armed && strict) error.code = 'clickvibe_rate_limited';
                return new Response(JSON.stringify({ error }), {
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

// ---------------------------------------------------------------------------
// Worker backup route
// ---------------------------------------------------------------------------

const cooldownCeilingMs = 24 * 60 * 60 * 1000;
const cooldownMaxEntries = 32;
const cooldownMaxScanEntries = 256;
const maxCauseChars = 200;

function boundedCause(value) {
    return String(value ?? '').replace(/[\p{C}\p{Zs}]+/gu, ' ').trim().slice(0, maxCauseChars);
}

// The daemon's launcher arguments carry the optional backup configuration;
// they are stripped before the upstream CLI sees them.
const cvOption = (name) => {
    const arg = rawArgs.find((candidate) => candidate.startsWith(name + '='));
    return arg ? arg.slice(name.length + 1) : '';
};
const fallbackRef = boundedCause(cvOption('--cv-fallback'));
const cooldownPath = cvOption('--cv-cooldown');
// The daemon passes its own cooldown TTL; a bounded positive override keeps
// the shim's in-process entries consistent with the daemon-owned file.
const requestedTtlMs = Number(cvOption('--cv-cooldown-ttl'));
const cooldownTtlMs = Number.isFinite(requestedTtlMs) && requestedTtlMs > 0
    ? Math.min(Math.floor(requestedTtlMs), cooldownCeilingMs)
    : 10 * 60 * 1000;

function splitModelRef(ref) {
    const cut = ref.indexOf('/');
    if (cut <= 0 || cut === ref.length - 1) return undefined;
    return { ref, provider: ref.slice(0, cut), id: ref.slice(cut + 1) };
}
const fallbackModel = splitModelRef(fallbackRef);

function modelArg(args) {
    const index = args.indexOf('--model');
    if (index < 0 || index + 1 >= args.length) return undefined;
    return { index, model: splitModelRef(args[index + 1]) };
}
const primaryModel = modelArg(rawArgs.filter((arg) => !arg.startsWith('--cv-')))?.model;

// The backup route needs a concrete provider-qualified primary and backup.
const cv = fallbackModel && primaryModel && fallbackModel.ref !== primaryModel.ref ? {
    provider: 'clickvibe',
    primary: primaryModel,
    fallback: fallbackModel,
    cooldownPath,
    memory: new Map(),
    turn: undefined,
    armed: false,
    notes: new Set(),
    // Rate-limit evidence accumulated across one retry chain, bounded by the
    // two actual routes; reset at each new non-retry inference.
    attempts: null,
} : undefined;

if (cv) {
    const createModelRuntime = ModelRuntime.create;
    let registered = false;
    ModelRuntime.create = async function (options) {
        const runtime = await createModelRuntime.call(this, options);
        if (!registered) {
            registered = true;
            cvRegister(runtime);
        }
        return runtime;
    };
}

function cvNote(message) {
    const line = boundedCause(message);
    if (!line || cv.notes.has(line)) return;
    cv.notes.add(line);
    process.stderr.write(`clickvibe-pi-fallback: ${line}\n`);
}

// Register the session route even when the backup is unusable: the launcher
// already rewrote --model to the virtual reference, so a registered
// primary-only route keeps the configured physical primary serving with the
// legacy single-model behavior (no marker, no switch) instead of failing
// every request on an unregistered selection. Arming only decides whether
// the backup may serve a failed inference.
function cvRegister(runtime) {
    if (!runtime.getPhysicalModel(cv.fallback.provider, cv.fallback.id)) {
        cvNote(`backup ${cv.fallback.ref} is not a physical Pi catalog model; single-model behavior retained`);
    } else if (!runtime.hasConfiguredAuth(cv.fallback.provider)) {
        cvNote(`backup ${cv.fallback.ref} has no configured credentials; single-model behavior retained`);
    }
    try {
        runtime.registerVirtualModel({
            provider: cv.provider,
            id: cv.primary.id,
            name: `ClickVibe ${cv.primary.id}`,
            route: (request) => cvRoute(runtime, request),
        });
        cv.armed = runtime.getPhysicalModel(cv.fallback.provider, cv.fallback.id) !== undefined
            && runtime.hasConfiguredAuth(cv.fallback.provider);
        if (cv.armed) cvNote(`backup route ${cv.fallback.ref} armed for ${cv.primary.ref}`);
    } catch {
        cvNote('backup route registration rejected');
    }
}

// Only the managed fetch classifier's rate-limit verdicts may switch
// routes. The synthetic error body carries an explicit marker that survives
// the SDK's error rewrapping, so neither provider text nor composed terminal
// diagnostics can trigger a switch.
function isRateLimitCause(message) {
    return typeof message === 'string' && message.includes('"code":"clickvibe_rate_limited"');
}

// Strip the SDK wrapping and the marker, keeping the bounded classifier
// verdict for composed terminal diagnostics and cooldown evidence.
function rateLimitCauseOf(message) {
    const match = String(message ?? '').match(/HTTP \d{3} [^"]*provider rate limit[^"]*/);
    return boundedCause(match ? match[0] : message);
}

function readCooldownFile() {
    if (!cv.cooldownPath) return new Map();
    try {
        const parsed = JSON.parse(readFileSync(cv.cooldownPath, 'utf8'));
        const entries = parsed && typeof parsed.entries === 'object' && parsed.entries ? parsed.entries : {};
        const map = new Map();
        const now = Date.now();
        let scanned = 0;
        for (const [ref, entry] of Object.entries(entries)) {
            // Expired entries are dropped before any cap, and the scan itself
            // stays bounded against oversized files.
            if (map.size >= cooldownMaxEntries || scanned >= cooldownMaxScanEntries) break;
            scanned++;
            if (typeof ref !== 'string' || !splitModelRef(ref) || /[\p{C}\p{Zs}]/u.test(ref)) continue;
            if (!entry || typeof entry.until !== 'number' || !Number.isFinite(entry.until) || entry.until <= now) continue;
            map.set(ref, {
                until: Math.min(Math.floor(entry.until), now + cooldownCeilingMs),
                cause: boundedCause(entry.cause),
            });
        }
        return map;
    } catch {
        return new Map();
    }
}

function cooledCause(ref) {
    const now = Date.now();
    let entry = cv.memory.get(ref);
    for (const [fileRef, fileEntry] of readCooldownFile()) {
        if (fileRef === ref && (!entry || fileEntry.until > entry.until)) entry = fileEntry;
    }
    return entry && entry.until > now ? entry : undefined;
}

// Record one confirmed rate limit and report it to the daemon, which owns the
// shared expiry for every opted-in Pi Worker of this daemon. Only the clean
// classifier verdict is stored, never SDK wrapping or route markers.
function cool(ref, cause) {
    const entry = { until: Date.now() + cooldownTtlMs, cause: rateLimitCauseOf(cause) };
    const existing = cv.memory.get(ref);
    if (!existing || existing.until < entry.until) cv.memory.set(ref, entry);
    process.stderr.write(`clickvibe-pi-cooldown: ${ref} ${entry.cause}\n`);
}

const pick = (which, request) => ({
    model: which === 'fallback'
        ? { provider: cv.fallback.provider, id: cv.fallback.id }
        : { provider: cv.primary.provider, id: cv.primary.id },
    thinkingLevel: request.thinkingLevel,
    state: { route: which },
});

function bothLimitedDiag(limitRef, limitCause, otherRef, otherCause, otherCooled) {
    // Both rate-limit causes only when there is evidence for both; a live
    // cooldown on the other route is reported as its own bounded cause.
    const parts = [`rate limit on ${limitRef}: ${limitCause}`];
    if (otherCause) parts.push(`${otherRef}: ${otherCause}`);
    else if (otherCooled) parts.push(`${otherRef} cooling: ${otherCooled.cause}`);
    else parts.push(`${otherRef} unavailable`);
    return boundedCause(parts.join('; '));
}
function coolingDiag(currentModel, currentCooled, other, otherCooled, otherTried, otherCause) {
    const parts = [`${currentModel.ref} cooling: ${currentCooled.cause}`];
    if (otherCooled) parts.push(`${other.ref} cooling: ${otherCooled.cause}`);
    else if (otherCause) parts.push(`${other.ref}: ${otherCause}`);
    else parts.push(`${other.ref} unavailable`);
    return boundedCause(parts.join('; '));
}
function cvRoute(runtime, request) {
    const modelOf = (which) => (which === 'fallback' ? cv.fallback : cv.primary);
    const reason = request.reason;
    // Later new turns prefer the recovered primary; a turn keeps the model
    // that answered its first request through tool follow-ups while that
    // model can still run.
    if (reason === 'user') {
        cv.turn = undefined;
        cv.attempts = null;
    }
    // Attempts accumulate across consecutive retry routes: every failed
    // response is a fresh object, so the chain is bounded by resetting at
    // each new non-retry inference, never by failed-message identity.
    let attempts = cv.attempts;
    if (reason === 'retry' && request.failed) {
        if (!attempts) attempts = cv.attempts = new Map();
    } else {
        cv.attempts = null;
        attempts = null;
    }
    if (reason !== 'retry') {
        const which = reason === 'continuation' && cv.turn ? cv.turn : 'primary';
        const current = modelOf(which);
        const other = which === 'fallback' ? cv.primary : cv.fallback;
        const currentCooled = cv.armed ? cooledCause(current.ref) : undefined;
        if (!currentCooled) return pick(which, request);
        const otherCooled = cooledCause(other.ref);
        const otherTried = attempts ? attempts.has(other.ref) : false;
        if (cv.armed && !otherCooled && !otherTried) {
            cv.turn = which === 'fallback' ? 'primary' : 'fallback';
            cvNote(`model ${current.ref} is cooling; continuing on ${modelOf(cv.turn).ref}`);
            return pick(cv.turn, request);
        }
        throw new Error(coolingDiag(current, currentCooled, other, otherCooled, otherTried, otherTried ? attempts?.get(other.ref) : undefined));
    }
    // The failed inference carries a classifier-confirmed strict rate limit
    // on the physical model Pi reports for it.
    const failed = request.failed.model;
    const current = splitModelRef(`${failed.provider}/${failed.id}`);
    const other = current.ref === cv.fallback.ref ? cv.primary : cv.fallback;
    const cause = rateLimitCauseOf(request.failed.message?.errorMessage);
    attempts.set(current.ref, cause);
    // The shared cooldown is marked immediately on the confirmed verdict.
    cool(current.ref, cause);
    const otherCooled = cooledCause(other.ref);
    const otherTried = attempts.has(other.ref);
    const otherCause = attempts.get(other.ref);
    if (!cv.armed || otherTried || otherCooled || !runtime.hasConfiguredAuth(other.provider)) {
        throw new Error(bothLimitedDiag(current.ref, cause, other.ref, otherCause, otherCooled));
    }
    cv.turn = other === cv.fallback ? 'fallback' : 'primary';
    cvNote(`routing to ${other.ref} after ${current.ref} rate limit`);
    return pick(cv.turn, request);
}

// fallbackActive gates the single alternate attempt: the failed inference is
// a classifier-confirmed rate limit and this session routes through the
// armed virtual model. The route itself re-checks cooldowns and declines by
// rejecting the request, which ends the run with both bounded causes.
function fallbackActive(session, message) {
    return cv?.armed && !session._agentRunAbortRequested
        && isRateLimitCause(message.errorMessage)
        && isVirtualModel(session.agent?.state?.model);
}

setupCli();
await main(argsForMain());

function argsForMain() {
    if (!cv) return rawArgs;
    const args = rawArgs.filter((arg) => !arg.startsWith('--cv-'));
    const index = args.indexOf('--model');
    if (index >= 0 && index + 1 < args.length && splitModelRef(args[index + 1])?.ref === cv.primary.ref) {
        // The session selection stays stable across resumes: it names the
        // virtual route, whose responses carry the physical models.
        args[index + 1] = `${cv.provider}/${cv.primary.id}`;
    }
    return args;
}
