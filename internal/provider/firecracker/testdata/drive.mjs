// Playwright drives a billet browser session over the edge's CDP route, as an
// application would: connectOverCDP with the application's key, a page from the
// network, then a form whose field a person fills through the live view.
//
// Usage: BILLET_APPLICATION_KEY=<key> node drive.mjs <cdp_url> <expected text> <hold seconds>
// The key is read from the environment, never argv. It prints one line a step, as JSON,
// for TestRealFirecrackerBrowserSessionThroughTheEdge to read.
import { chromium } from "playwright-core";

const [cdpURL, expected, holdSeconds] = process.argv.slice(2);
const key = process.env.BILLET_APPLICATION_KEY;
const say = (step, extra = {}) => console.log(JSON.stringify({ step, ...extra }));

const began = Date.now();
const browser = await chromium.connectOverCDP(cdpURL, { headers: { Authorization: `Bearer ${key}` }, timeout: 60000 });
say("connected", { ms: Date.now() - began, version: browser.version() });

const context = browser.contexts()[0] ?? (await browser.newContext());
const page = context.pages()[0] ?? (await context.newPage());

const loading = Date.now();
await page.goto("https://example.com/", { waitUntil: "load", timeout: 60000 });
say("loaded", { ms: Date.now() - loading, title: await page.title() });

// A FORM A PERSON FILLS THROUGH THE LIVE VIEW: the field focused, then the text the
// viewer types awaited in it.
await page.setContent('<!doctype html><title>sign in</title><input id="who" autofocus>');
await page.focus("#who");
say("focused");

const typing = Date.now();
await page.waitForFunction((want) => document.querySelector("#who").value === want, expected, {
  timeout: 120000,
  polling: 100,
});
say("typed", { ms: Date.now() - typing });

// HELD while the viewer watches, as a person signing in holds a session.
await new Promise((resolve) => setTimeout(resolve, Number(holdSeconds) * 1000));
say("held", { seconds: Number(holdSeconds), title: await page.title() });

// THE CONNECTION ENDS WITH THE PROCESS: close() on a browser reached over CDP may close
// Chrome itself, which the session's release does.
process.exit(0);
