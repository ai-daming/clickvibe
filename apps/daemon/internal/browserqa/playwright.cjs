const fs = require("node:fs");
const path = require("node:path");
const { createRequire } = require("node:module");

const result = {
  assertions: [],
  console_errors: [],
  page_errors: [],
  network_errors: [],
};

function clip(value) {
  return String(value).slice(0, 450);
}

function add(items, value) {
  if (items.length < 30) items.push(value);
}

function evidenceURL(raw) {
  const url = new URL(raw);
  return clip(url.origin + url.pathname);
}

function local(raw) {
  const url = new URL(raw);
  return (url.protocol === "http:" || url.protocol === "https:") &&
    (url.hostname === "localhost" || url.hostname === "[::1]" ||
      /^127\.(?:\d{1,3}\.){2}\d{1,3}$/.test(url.hostname));
}

async function step(page, test) {
  const target = page.locator(test.selector);
  if (test.action === "click") {
    await target.click();
  } else if (test.action === "expect_text") {
    const parts = test.text.trim().split(/\s+/).map((part) => {
      return part.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    });
    const text = new RegExp("^\\s*" + parts.join("\\s+") + "\\s*$");
    await target.filter({ hasText: text }).waitFor({ state: "visible" });
  } else {
    await target.waitFor({ state: "visible" });
  }
}

// Playwright's SIGTERM listener closes its detached Chromium process group.
// This fallback exits through its exit handler if graceful closure stalls.
let interrupted = false;
process.once("SIGTERM", () => {
  interrupted = true;
  setTimeout(() => process.exit(130), 3000).unref();
});

async function main() {
  const input = JSON.parse(fs.readFileSync(0, "utf8"));
  const moduleDir = process.env.BROWSER_QA_PLAYWRIGHT_DIR;
  if (!moduleDir || !path.isAbsolute(moduleDir)) {
    throw new Error("Set BROWSER_QA_PLAYWRIGHT_DIR to the installed node_modules/playwright directory");
  }
  const requireRuntime = createRequire(path.join(moduleDir, "package.json"));
  const browserPackage = requireRuntime("./package.json");
  if (browserPackage.name !== "playwright" || browserPackage.version !== input.version) {
    throw new Error("Browser QA requires playwright version " + input.version);
  }
  const { chromium } = requireRuntime(".");
  // Keep a known profile path inside this run and use Playwright's native
  // browser launcher, which manages its own detached Chromium group.
  const browser = await chromium.launchPersistentContext("profile", {
    headless: true,
    timeout: 15000,
    serviceWorkers: "block",
    args: ["--no-proxy-server", "--disable-breakpad", "--disable-crash-reporter"],
  });
  let recording = true;
  try {
    await browser.route("**/*", (route) => {
      return local(route.request().url()) ? route.continue() : route.abort();
    });
    await browser.routeWebSocket("**/*", (socket) => {
      const httpURL = socket.url().replace(/^ws/, "http");
      if (local(httpURL)) socket.connectToServer();
      else socket.close();
    });
    const page = browser.pages()[0] || await browser.newPage();
    page.setDefaultTimeout(5000);
    page.on("console", (message) => {
      if (recording && message.type() === "error") add(result.console_errors, clip(message.text()));
    });
    page.on("pageerror", (error) => {
      if (recording) add(result.page_errors, clip(error.message));
    });
    page.on("response", (response) => {
      if (recording && response.status() >= 400) {
        add(result.network_errors, { url: evidenceURL(response.url()), status: response.status() });
      }
    });
    page.on("requestfailed", (request) => {
      if (!recording) return;
      const message = request.failure()?.errorText || "request failed";
      const status = request.existingResponse()?.status();
      // Chromium can mark a completed no-content response as aborted.
      // Keep aborted requests without a confirmed no-content status.
      if (message === "net::ERR_ABORTED" && (status === 204 || status === 205)) return;
      add(result.network_errors, {
        url: evidenceURL(request.url()),
        message: clip(message),
      });
    });
    try {
      await page.goto(input.url, { waitUntil: "load" });
      for (const [index, test] of input.steps.entries()) {
        const record = { step: index + 1, action: test.action, passed: false };
        result.assertions.push(record);
        try {
          await step(page, test);
          record.passed = true;
        } catch (error) {
          record.message = clip(error.message);
          result.failure = "Browser QA step " + record.step + " (" + test.action + ") failed";
          break;
        }
      }
    } catch (error) {
      result.failure = clip(error.message);
    } finally {
      if (!interrupted) {
        try {
          await page.screenshot({ path: "screenshot.png", timeout: 3000 });
        } catch (error) {
          if (!result.failure) result.failure = "capture Browser QA screenshot: " + clip(error.message);
        }
      }
    }
  } finally {
    recording = false;
    await browser.close();
  }
}

main().catch((error) => {
  if (!result.failure) result.failure = clip(error.message);
}).finally(() => {
  process.stdout.write(JSON.stringify(result));
});
