// Playwright drives a billet browser session over the edge's CDP route, as an
// application would: connectOverCDP with the application's key, a page from the
// network, then a form whose field a person fills through the live view.
//
// Usage: BILLET_APPLICATION_KEY=<key> node drive.mjs <cdp_url> <expected text> <hold milliseconds>
// The key is read from the environment, never argv. It prints one line a step, as JSON,
// for TestRealFirecrackerBrowserSessionThroughTheEdge to read.
import { chromium } from "playwright-core";

const [cdpURL, expected, holdMillis] = process.argv.slice(2);
const key = process.env.BILLET_APPLICATION_KEY;
delete process.env.BILLET_APPLICATION_KEY;
const say = (step, extra = {}) => console.log(JSON.stringify({ step, ...extra }));

// A FAILURE SAYS ITS MESSAGE, bounded and without the key, and nothing else.
const fail = (err) => {
  const message = String(err?.message ?? err).split(key).join("[redacted]").slice(0, 1024);
  console.error(`drive.mjs: ${message}`);
  process.exit(1);
};
process.on("uncaughtException", fail);
process.on("unhandledRejection", fail);

const began = Date.now();
const browser = await chromium.connectOverCDP(cdpURL, { headers: { Authorization: `Bearer ${key}` }, timeout: 60000 });
say("connected", { ms: Date.now() - began, version: browser.version() });

const context = browser.contexts()[0] ?? (await browser.newContext());
const page = context.pages()[0] ?? (await context.newPage());

const loading = Date.now();
await page.goto("https://example.com/", { waitUntil: "load", timeout: 60000 });
say("loaded", { ms: Date.now() - loading, title: await page.title() });

// A FORM FILLED THROUGH THE LIVE VIEW: the field focused, then the text the viewer types
// awaited in it.
await page.setContent('<!doctype html><title>sign in</title><input id="who" autofocus>');
await page.focus("#who");
say("focused");

const typing = Date.now();
await page.waitForFunction((want) => document.querySelector("#who").value === want, expected, {
  timeout: 120000,
  polling: 100,
});
say("typed", { ms: Date.now() - typing });

// HELD while the viewer watches.
await new Promise((resolve) => setTimeout(resolve, Number(holdMillis)));
say("held", { title: await page.title() });

// THE TEST SAYS GO ON once it has counted the hold, so nothing of what follows is in it.
await new Promise((resolve, reject) => {
  process.stdin.once("data", resolve);
  process.stdin.once("end", () => reject(new Error("the test ended before it said go on")));
});

// A NEW DOCUMENT AT THE HOLD'S END, whose frame the test waits for through the same
// viewer, then a moment for it to come.
await page.goto("data:text/html,<!doctype html><title>held</title><body style=background:%23c00><h1>held</h1>", {
  waitUntil: "load",
});
say("changed");
await new Promise((resolve) => setTimeout(resolve, 30000));

// THE CONNECTION ENDS WITH THE PROCESS: close() on a browser reached over CDP may close
// Chrome itself, which the session's release does.
process.exit(0);
