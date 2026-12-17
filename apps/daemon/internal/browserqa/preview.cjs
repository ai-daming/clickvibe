const fs = require("node:fs");
const path = require("node:path");
const { createRequire } = require("node:module");

// The renderer prints exactly one fixed status code on stdout: "ok" on
// success (plus the screenshot at preview.png) or a short failure code
// ("config", "version", "height", "timeout", "screenshot"). All diagnostics
// stay here and are never forwarded.
function fail(code) {
  process.stdout.write(code);
  process.exit(1);
}

// Playwright's SIGTERM listener closes its detached Chromium process group.
// This fallback exits through its exit handler if graceful closure stalls.
process.once("SIGTERM", () => {
  setTimeout(() => process.exit(130), 3000).unref();
});

(async () => {
  const input = JSON.parse(fs.readFileSync(0, "utf8"));
  const moduleDir = process.env.BROWSER_QA_PLAYWRIGHT_DIR;
  if (!moduleDir || !path.isAbsolute(moduleDir)) return fail("config");
  let requireRuntime;
  let browserPackage;
  try {
    requireRuntime = createRequire(path.join(moduleDir, "package.json"));
    browserPackage = requireRuntime("./package.json");
  } catch {
    return fail("config");
  }
  if (browserPackage.name !== "playwright" || browserPackage.version !== input.version) {
    return fail("version");
  }
  const { chromium } = requireRuntime(".");
  // The sanitized document renders as static markup only: script execution
  // stays off for the whole context, service workers are blocked, and every
  // request, loopback included, is aborted before it leaves the browser.
  const browser = await chromium.launchPersistentContext("profile", {
    headless: true,
    timeout: 15000,
    serviceWorkers: "block",
    javaScriptEnabled: false,
    viewport: { width: input.width, height: 720 },
    args: ["--no-proxy-server", "--disable-breakpad", "--disable-crash-reporter"],
  });
  try {
    await browser.route("**/*", (route) => route.abort());
    await browser.routeWebSocket("**/*", (socket) => socket.close());
    const page = browser.pages()[0] || await browser.newPage();
    page.setDefaultTimeout(5000);
    await page.setContent(input.html, { waitUntil: "load" });
    // Measure the natural document height from browser layout metrics
    // without page scripts. A document taller than the ceiling is rejected
    // outright instead of silently cropping its lower half.
    const session = await page.context().newCDPSession(page);
    const metrics = await session.send("Page.getLayoutMetrics");
    const size = metrics.cssContentSize || metrics.contentSize;
    const natural = Math.ceil(size.height || 0);
    if (natural > input.maxHeight) {
      await browser.close();
      return fail("height");
    }
    const height = Math.min(Math.max(natural, 720), input.maxHeight);
    // Capture beyond the viewport through CDP: resizing the viewport first
    // would re-resolve vh units against the new height and silently push
    // the document's tail below the fold. The clip keeps the measured
    // layout, not a re-laid-out viewport.
    const shot = await session.send("Page.captureScreenshot", {
      format: "png",
      captureBeyondViewport: true,
      clip: { x: 0, y: 0, width: input.width, height, scale: 1 },
    });
    fs.writeFileSync("preview.png", Buffer.from(shot.data, "base64"));
    process.stdout.write("ok");
  } finally {
    await browser.close();
  }
})().catch((error) => {
  const message = String((error && error.message) || "");
  if (/timed out|timeout .*exceeded/i.test(message)) return fail("timeout");
  if (/screenshot/i.test(message)) return fail("screenshot");
  fail("failed");
});
