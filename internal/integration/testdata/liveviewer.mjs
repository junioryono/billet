// A person on a phone signs in to a site through billet's live view (#1026), for
// TestRealLiveViewOnAPhone: an application drives the session over the edge's CDP route
// to a sign-in form; the person, on an emulated phone, opens the application's page,
// which frames the viewer with billet's SDK; taps the email field and types, corrects a
// typo, taps the password field and pastes, and submits with Enter, all through the
// viewer's mirrored field. A page on an origin the application does not name is refused
// the frame; a page list carrying markup shows as text. Then the token is revoked, a
// second token's view ends with its session, and each end is what the SDK reports and
// what the frame shows.
//
// Usage: node liveviewer.mjs <cdp_url> <site_url> <embed_url> <viewer_url> <chrome>
// <stranger_embed_url> <hostile_title>, with BILLET_APPLICATION_KEY, BILLET_LIVE_VIEW_TOKEN
// and BILLET_LIVE_VIEW_TOKEN_2 in the environment, never argv. It prints one JSON line a
// step, never a title, an address or anything typed, and waits for "go" on stdin after
// signed-in and second-open.
import { createInterface } from "node:readline";

import { chromium, devices } from "playwright-core";

const [cdpURL, siteURL, embedURL, viewerURL, chromePath, strangerURL, hostileTitle] = process.argv.slice(2);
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
say("site");

// THE PERSON, on a phone.
const person = await chromium.launch({ executablePath: chromePath, headless: true, chromiumSandbox: false });
const phone = await person.newContext({ ...devices["Pixel 7"], ignoreHTTPSErrors: true });
const embedOrigin = new URL(embedURL).origin;
await phone.grantPermissions(["clipboard-read", "clipboard-write"], { origin: embedOrigin });

const mountOn = (on, token, readyTimeout) => on.evaluate(({ viewerUrl, token, readyTimeout }) => {
  window.__events = [];
  window.__view = window.BilletLiveView.mount(document.getElementById("view"), {
    viewerUrl, token, readyTimeout, onEvent: (e) => window.__events.push(e),
  });
}, { viewerUrl: viewerURL, token, readyTimeout });

const eventOn = (on, pred, what, timeout = 20000) => on.waitForFunction(
  (src) => (window.__events || []).some(new Function("e", `return ${src}`)), pred, { timeout, polling: 50 },
).then(() => say(what));

// A PAGE THE APPLICATION DOES NOT NAME: the browser refuses it the frame, the frame never
// says it is ready, and its token is given to nobody.
const stranger = await phone.newPage();
// THE BROWSER'S OWN REFUSAL, by its policy, and no view's WebSocket from the frame.
let refusedByPolicy = false;
let sockets = 0;
stranger.on("console", (m) => {
  if (/frame-ancestors/.test(m.text())) {
    refusedByPolicy = true;
  }
});
stranger.on("websocket", () => {
  sockets += 1;
});
await stranger.goto(strangerURL, { waitUntil: "load" });
await mountOn(stranger, tokens[1], 5000);
await eventOn(stranger, "e.type === 'ended' && e.why === 'unavailable'", "stranger-refused", 15000);
if (await stranger.evaluate(() => window.__events.some((e) => e.type === "connected"))) {
  throw new Error("a page the application does not name opened the view");
}
if (!refusedByPolicy || sockets !== 0) {
  throw new Error(`the unnamed page's frame: refused by frame-ancestors ${refusedByPolicy}, sockets ${sockets}`);
}
await stranger.close();

const page = await phone.newPage();
await page.goto(embedURL, { waitUntil: "load" });

const mount = (token) => mountOn(page, token);
const event = (pred, what, timeout) => eventOn(page, pred, what, timeout);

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
    active: document.activeElement ? (document.activeElement.id === "mirror-field" ? "mirror" : "other") : "",
    mirror: document.getElementById("mirror-field") ? document.getElementById("mirror-field").type : "none",
    status: document.getElementById("status").textContent,
    pages: document.querySelectorAll("#pages option").length,
  })).catch(() => "unreadable");
  const r = await remote.evaluate(() => ({
    // THE GUEST'S OWN IDS ARE NOT PRINTED: only which of the fixture's fields has focus.
    active: ["email", "password"].find((id) => document.activeElement === document.getElementById(id)) || "other",
    touch: navigator.maxTouchPoints, w: innerWidth, h: innerHeight,
  })).catch(() => "unreadable");
  return JSON.stringify({ viewer: v, remote: r, events: await page.evaluate(() => window.__events) });
};
await page.waitForFunction((u) => [...document.querySelectorAll("iframe")].some((f) => f.src === u), viewerURL);
let frame = viewer();
for (let i = 0; !frame && i < 100; i++) {
  await new Promise((r) => setTimeout(r, 50));
  frame = viewer();
}
await until(frame, () => document.body.classList.contains("showing"), null, "a frame shown", 30000);

// A PICTURE, NOT A BLANK: the canvas holds the page's pixels, more than one colour of them.
await until(frame, () => {
  const c = document.getElementById("screen");
  if (!c.width || !c.height) {
    return false;
  }
  const d = c.getContext("2d").getImageData(0, 0, c.width, c.height).data;
  const seen = new Set();
  for (let i = 0; i < d.length && seen.size < 3; i += 4 * 97) {
    seen.add((d[i] << 16) | (d[i + 1] << 8) | d[i + 2]);
  }
  return seen.size >= 2;
}, null, "the page's picture drawn");
say("drawn");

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
).catch(async (err) => {
  const lengths = await remote.evaluate((sel) => document.querySelector(sel).value.length, sel).catch(() => -1);
  const field = await frame.evaluate(() => {
    const f = document.getElementById("mirror-field");
    return f ? { type: f.type, length: f.value.length, active: document.activeElement === f } : null;
  }).catch((e) => String(e));
  throw new Error(`${err.message}; the remote field holds ${lengths} characters (want ${want.length}); mirror ` +
    `${JSON.stringify(field)}; ${await diagnose()}`);
});

const mirrorFocused = (type) => until(frame,
  (type) => !!document.activeElement && document.activeElement.id === "mirror-field" && document.activeElement.type === type,
  type, `the mirrored ${type} field focused`);

// A FIELD THE PAGE FOCUSED ON ITS OWN RAISES NOTHING: the remote page's script focuses
// its password field with no tap on the phone, and after longer than a tap's wait (and
// many of the engine's looks at the focus) the viewer shows no field and holds no focus.
await remote.focus("#password");
if (!(await remote.evaluate(() => document.activeElement === document.getElementById("password")))) {
  throw new Error(`the remote page did not focus its password field: ${await diagnose()}`);
}
await new Promise((r) => setTimeout(r, 4000));
const raised = await frame.evaluate(() => {
  const f = document.getElementById("mirror-field");
  // SHOWN is the viewer's typing state, or the field laid out (an offsetParent, which a
  // field inside a container not displayed has none of).
  return { shown: !!document.querySelector(".typing") || (!!f && f.offsetParent !== null), type: f ? f.type : "",
    focused: !!f && document.activeElement === f };
});
if (raised.shown || raised.focused) {
  throw new Error(`a field the page focused on its own was raised: ${JSON.stringify(raised)}`);
}
say("unasked");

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

// THE GUEST'S TEXT IS TEXT: a page titled with markup, which the test put in the engine's
// stream, is listed as exactly that text, made no element on the viewer's origin, and ran
// nothing there.
await until(frame, (want) => [...document.querySelectorAll("#pages option")].some((o) => o.textContent === want),
  hostileTitle, "the page list carrying the title");
const titled = await frame.evaluate(() => ({
  images: document.querySelectorAll("img").length,
  children: [...document.querySelectorAll("#pages option")].some((o) => o.children.length > 0),
  pwned: window.__pwned === 1,
}));
if (titled.images !== 0 || titled.children || titled.pwned) {
  throw new Error(`the viewer rendered the page's title as markup: ${JSON.stringify(titled)}`);
}
say("titled");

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

// THE END IS SEEN, not only told: the frame shows why.
const endShown = (f, words) => until(f, (words) => {
  const box = document.getElementById("ended");
  return getComputedStyle(box).display !== "none" && box.textContent.includes(words);
}, words, `the view's end shown (${words})`);
await endShown(frame, "access has ended");

// A SECOND TOKEN'S VIEW, ENDED WITH ITS SESSION.
await page.evaluate(() => window.__view.destroy());
await mount(tokens[1]);
await event("e.type === 'connected'", "connected again");
say("second-open");
await goOn();
asked = Date.now();
await event("e.type === 'ended' && e.why === 'session-ended' && e.code === 4409", "session-ended");
say("session-ended-in", `${Date.now() - asked} ms`);
await endShown(viewer(), "browser session has ended");

process.exit(0);
