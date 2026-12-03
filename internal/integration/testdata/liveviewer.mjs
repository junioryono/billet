// A person on a phone signs in to a site through billet's live view (#1026), for
// TestRealLiveViewOnAPhone: an application drives the session over the edge's CDP route
// to a sign-in form; the person, on an emulated phone, opens the application's page,
// which frames the viewer with billet's SDK; taps the email field and types, corrects a
// typo, taps the password field and pastes, and submits with Enter, all through the
// viewer's mirrored field. Then the token is revoked, a second token's view ends with
// its session, and each end is what the SDK reports.
//
// Usage: node liveviewer.mjs <cdp_url> <site_url> <embed_url> <viewer_url> <chrome>, with
// BILLET_APPLICATION_KEY, BILLET_LIVE_VIEW_TOKEN and BILLET_LIVE_VIEW_TOKEN_2 in the
// environment, never argv. It prints one JSON line a step and waits for "go" on stdin
// after signed-in and second-open.
import { createInterface } from "node:readline";

import { chromium, devices } from "playwright-core";

const [cdpURL, siteURL, embedURL, viewerURL, chromePath] = process.argv.slice(2);
const key = process.env.BILLET_APPLICATION_KEY;
const tokens = [process.env.BILLET_LIVE_VIEW_TOKEN, process.env.BILLET_LIVE_VIEW_TOKEN_2];
for (const name of ["BILLET_APPLICATION_KEY", "BILLET_LIVE_VIEW_TOKEN", "BILLET_LIVE_VIEW_TOKEN_2"]) {
  delete process.env[name];
}

const say = (step, detail = "") => console.log(JSON.stringify({ step, detail: String(detail) }));
const fail = (err) => {
  let message = String(err?.stack ?? err?.message ?? err);
  for (const secret of [key, ...tokens]) {
    message = message.split(secret).join("[redacted]");
  }
  console.error(`liveviewer.mjs: ${message.slice(0, 4096)}`);
  process.exit(1);
};
process.on("uncaughtException", fail);
process.on("unhandledRejection", fail);

const lines = createInterface({ input: process.stdin })[Symbol.asyncIterator]();
const goOn = async () => {
  const { value, done } = await lines.next();
  if (done || value.trim() !== "go") {
    throw new Error("the test ended before it said go on");
  }
};

const PASSWORD = "correct horse battery staple";

// THE APPLICATION: its session's page is the sign-in form.
const app = await chromium.connectOverCDP(cdpURL, { headers: { Authorization: `Bearer ${key}` }, timeout: 60000 });
const remote = (app.contexts()[0] ?? (await app.newContext())).pages()[0] ??
  (await (app.contexts()[0] ?? (await app.newContext())).newPage());
await remote.goto(siteURL, { waitUntil: "load", timeout: 60000 });
say("site", await remote.title());

// THE PERSON, on a phone.
const person = await chromium.launch({ executablePath: chromePath, headless: true, chromiumSandbox: false });
const phone = await person.newContext({ ...devices["Pixel 7"], ignoreHTTPSErrors: true });
const embedOrigin = new URL(embedURL).origin;
await phone.grantPermissions(["clipboard-read", "clipboard-write"], { origin: embedOrigin });
const page = await phone.newPage();
await page.goto(embedURL, { waitUntil: "load" });

const mount = (token) => page.evaluate(({ viewerUrl, token }) => {
  window.__events = [];
  window.__view = window.BilletLiveView.mount(document.getElementById("view"), {
    viewerUrl, token, onEvent: (e) => window.__events.push(e),
  });
}, { viewerUrl: viewerURL, token });

const event = (pred, what, timeout = 20000) => page.waitForFunction(
  (src) => (window.__events || []).some(new Function("e", `return ${src}`)), pred, { timeout, polling: 50 },
).then(() => say(what));

await mount(tokens[0]);
say("framed");
await event("e.type === 'connected'", "connected");
await event("e.type === 'input' && e.held === true", "held");

// until polls fn in frame f with arg until it answers true: the viewer's policy refuses
// eval, which Playwright's own polling inside a page uses, so the poll is out here.
const until = async (f, fn, arg, what, timeout = 20000) => {
  const by = Date.now() + timeout;
  while (!(await f.evaluate(fn, arg))) {
    if (Date.now() > by) {
      throw new Error(`timed out waiting for ${what}: ${await diagnose()}`);
    }
    await new Promise((r) => setTimeout(r, 50));
  }
};

const viewer = () => page.frames().find((f) => f.url() === viewerURL);

// diagnose is what the viewer and the remote page hold, for a step that timed out: never
// a field's value.
const diagnose = async () => {
  const v = await viewer()?.evaluate(() => ({
    body: document.body.className,
    active: document.activeElement ? `${document.activeElement.tagName}#${document.activeElement.id}` : "",
    mirror: document.getElementById("mirror-field") ? document.getElementById("mirror-field").type : "none",
    status: document.getElementById("status").textContent,
    pages: [...document.querySelectorAll("#pages option")].map((o) => o.textContent),
  })).catch((e) => String(e));
  const r = await remote.evaluate(() => ({
    active: document.activeElement ? `${document.activeElement.tagName}#${document.activeElement.id}` : "",
    touch: navigator.maxTouchPoints, w: innerWidth, h: innerHeight,
  })).catch((e) => String(e));
  return JSON.stringify({ viewer: v, remote: r, events: await page.evaluate(() => window.__events) });
};
await page.waitForFunction((u) => [...document.querySelectorAll("iframe")].some((f) => f.src === u), viewerURL);
let frame = viewer();
for (let i = 0; !frame && i < 100; i++) {
  await new Promise((r) => setTimeout(r, 50));
  frame = viewer();
}
await until(frame, () => document.body.classList.contains("showing"), null, "a frame shown", 30000);

// tap taps where the remote page's element sel is, as the person sees it on the phone.
const tap = async (sel) => {
  const at = await remote.$eval(sel, (el) => {
    const r = el.getBoundingClientRect();
    return { x: r.x + r.width / 2, y: r.y + r.height / 2, w: innerWidth, h: innerHeight };
  });
  const box = await page.$eval("iframe", (el) => {
    const r = el.getBoundingClientRect();
    return { x: r.x, y: r.y };
  });
  const canvas = await frame.$eval("#screen", (el) => {
    const r = el.getBoundingClientRect();
    return { x: r.x, y: r.y, w: r.width, h: r.height };
  });
  await page.touchscreen.tap(box.x + canvas.x + (at.x / at.w) * canvas.w, box.y + canvas.y + (at.y / at.h) * canvas.h);
};

const remoteValue = (sel, want) => remote.waitForFunction(
  ({ sel, want }) => document.querySelector(sel).value === want, { sel, want }, { timeout: 20000, polling: 100 },
);

const mirrorFocused = (type) => until(frame,
  (type) => !!document.activeElement && document.activeElement.id === "mirror-field" && document.activeElement.type === type,
  type, `the mirrored ${type} field focused`);

// THE EMAIL: a tap, the keyboard, a typo corrected with Backspace.
await tap("#email");
await mirrorFocused("email");
const shown = await frame.$eval("#mirror-field", (el) => ({ autocomplete: el.getAttribute("autocomplete") }));
if (shown.autocomplete !== "username") {
  throw new Error(`the mirrored email field's autocomplete is ${shown.autocomplete}`);
}
await page.keyboard.type("person@example.comx", { delay: 20 });
await page.keyboard.press("Backspace");
await remoteValue("#email", "person@example.com");
say("email");

// THE PASSWORD: a tap, then a paste from the clipboard.
await tap("#password");
await mirrorFocused("password");
const pw = await frame.$eval("#mirror-field", (el) => el.getAttribute("autocomplete"));
if (pw !== "current-password") {
  throw new Error(`the mirrored password field's autocomplete is ${pw}`);
}
await page.evaluate((t) => navigator.clipboard.writeText(t), PASSWORD);
await frame.focus("#mirror-field");
await page.keyboard.press("ControlOrMeta+V");
await remoteValue("#password", PASSWORD);
// NOTHING KEPT in the mirrored field once sent.
const kept = await frame.$eval("#mirror-field", (el) => el.value.replace(/​/g, ""));
if (kept !== "") {
  throw new Error(`the mirrored field kept ${kept.length} characters`);
}
say("password");

// THE GUEST'S TEXT IS TEXT: the page list (the page's address, until the engine learns a
// title) made no element on the viewer's origin, and the remote page's markup in its title
// ran nothing here.
await remote.evaluate(() => { document.title = "Changed <img src=x onerror=parent.__pwned=1>"; });
await new Promise((r) => setTimeout(r, 1000));
const titled = await frame.evaluate(() => ({
  option: [...document.querySelectorAll("#pages option")].map((o) => o.textContent).join("|"),
  images: document.querySelectorAll("img").length,
}));
const pwned = await page.evaluate(() => window.__pwned === 1);
if (titled.option === "" || titled.images !== 0 || pwned) {
  throw new Error(`the viewer's page list is ${JSON.stringify(titled)}, pwned ${pwned}`);
}
say("titled", titled.option);

// ENTER SUBMITS.
await page.keyboard.press("Enter");
await remote.waitForFunction(() => document.title === "Signed in", null, { timeout: 20000, polling: 100 });
say("submitted");

// THE TOKEN REVOKED: the SDK is told, with its code.
say("signed-in");
await goOn();
let asked = Date.now();
await event("e.type === 'ended' && e.why === 'revoked' && e.code === 4401", "revoked");
say("revoked-in", `${Date.now() - asked} ms`);

// A SECOND TOKEN'S VIEW, ENDED WITH ITS SESSION.
await page.evaluate(() => window.__view.destroy());
await mount(tokens[1]);
await event("e.type === 'connected'", "connected again");
say("second-open");
await goOn();
asked = Date.now();
await event("e.type === 'ended' && e.why === 'session-ended' && e.code === 4409", "session-ended");
say("session-ended-in", `${Date.now() - asked} ms`);

process.exit(0);
