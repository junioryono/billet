// The JavaScript SDK and the React Native wrapper's protocol (#1026): the token goes to
// the viewer frame once, addressed to its origin alone, only when the frame itself says
// it is ready, and to nothing else.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import vm from "node:vm";

import { isViewer, openScript, parseEvent, viewerURL } from "../react-native/protocol.js";

const SESSION = "0123456789abcdef0123456789abcdef";
const VIEWER = `https://edge.example/browser/sessions/${SESSION}/live`;
const TOKEN = "blv_" + "Q".repeat(43);

// loadSDK runs sdk.js as a page's classic script, in a world of its own with a window
// that records its message listeners.
// Script stands for HTMLScriptElement in the SDK's realm: what a page's own script
// elements are, as a clobbering element of another kind is not.
class Script {
  constructor(src) {
    this.src = src;
  }
}

// loadSDK runs sdk.js in a world of its own: script, when given, is the address of the
// script element Document's own currentScript names (none, as for a module, when not),
// and shadow, when given, is what a page's markup put under the name currentScript on
// the document itself.
function loadSDK(script, shadow) {
  const listeners = new Set();
  const timers = [];
  const win = {
    addEventListener: (type, f) => type === "message" && listeners.add(f),
    removeEventListener: (type, f) => type === "message" && listeners.delete(f),
    setTimeout: (f, ms) => timers.push({ f, ms, cleared: false }) - 1,
    clearTimeout: (id) => { if (timers[id]) timers[id].cleared = true; },
  };
  const posted = [];
  const frameWindow = { postMessage: (msg, origin) => posted.push({ msg, origin }) };
  const loadListeners = [];
  const doc = {
    defaultView: win,
    createElement: (tag) => ({ tag, style: {}, attrs: {}, setAttribute(k, v) { this.attrs[k] = v; },
      addEventListener: (type, f) => type === "load" && loadListeners.push(f),
      contentWindow: frameWindow, parentNode: null }),
  };
  const container = {
    ownerDocument: doc,
    children: [],
    appendChild(el) { this.children.push(el); el.parentNode = this; },
    removeChild(el) { this.children = this.children.filter((c) => c !== el); el.parentNode = null; },
  };
  const real = typeof script === "string" ? new Script(script) : null;
  class Document {
    get currentScript() {
      return real;
    }
  }
  const document = new Document();
  if (shadow !== undefined) {
    Object.defineProperty(document, "currentScript", { value: shadow });
  }
  const context = vm.createContext({ URL, HTMLScriptElement: Script, Document, document });
  vm.runInContext(readFileSync(new URL("../js/sdk.js", import.meta.url), "utf8"), context);
  const deliver = (ev) => [...listeners].forEach((f) => f(ev));
  // fire runs every timer not cleared, as if its time had come.
  const fire = () => timers.filter((tm) => !tm.cleared).forEach((tm) => tm.f());
  // load says the frame loaded a document.
  const load = () => loadListeners.forEach((f) => f());
  return { sdk: context.BilletLiveView, container, posted, frameWindow, deliver, listeners, timers, fire, load };
}

test("a frame that never says ready ends visibly, and its token is given to nobody", () => {
  const { sdk, container, posted, frameWindow, deliver, timers, fire } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  assert.equal(timers.length, 1);
  assert.equal(timers[0].ms, 20000);
  fire();
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "ended", why: "unavailable", code: 0 }]);
  // A READY THAT COMES LATE IS GIVEN NOTHING.
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  assert.equal(posted.length, 0);
});

// LOADED FROM AN EDGE, THE SDK HANDS A TOKEN TO THAT EDGE'S VIEWER ALONE, whatever
// viewerUrl an embedding page was given; loaded from anywhere else it pins nothing.
test("an SDK an edge served refuses another origin's viewer", () => {
  const { sdk, container } = loadSDK("https://edge.example/browser/live-view/sdk.js");
  assert.throws(() => sdk.mount(container, { viewerUrl: VIEWER.replace("edge.example", "attacker.example"),
    token: TOKEN }), /not on the billet edge this script was loaded from/);
  assert.doesNotThrow(() => sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN }));

  const copied = loadSDK("https://app.example/vendor/sdk.js");
  assert.doesNotThrow(() => copied.sdk.mount(copied.container, { viewerUrl: VIEWER, token: TOKEN }));

  // AN ELEMENT A PAGE'S MARKUP PUT UNDER THE NAME (<img name="currentScript">) NEITHER
  // SWITCHES THE PIN OFF NOR TURNS IT: the document's own script still pins the edge.
  const attacker = VIEWER.replace("edge.example", "attacker.example");
  const shadowed = loadSDK("https://edge.example/browser/live-view/sdk.js",
    new Script("https://attacker.example/browser/live-view/sdk.js"));
  assert.throws(() => shadowed.sdk.mount(shadowed.container, { viewerUrl: attacker, token: TOKEN }),
    /not on the billet edge this script was loaded from/, "a shadowed currentScript switched the pin off");
  assert.doesNotThrow(() => shadowed.sdk.mount(shadowed.container, { viewerUrl: VIEWER, token: TOKEN }),
    "a shadowed currentScript turned the pin to another origin");

  // A MODULE HAS NO SCRIPT ELEMENT: a name a page put on the document pins nothing.
  const module = loadSDK(undefined, new Script("https://attacker.example/browser/live-view/sdk.js"));
  assert.doesNotThrow(() => module.sdk.mount(module.container, { viewerUrl: VIEWER, token: TOKEN }),
    "a name on the document pinned a module to another origin");
});

// AN ENDING THE SDK GIVES ITSELF TAKES THE FRAME WITH IT: a view the application was told
// had ended never connects or holds input afterwards.
test("a view the SDK ended says nothing more and keeps no frame", () => {
  const { sdk, container, frameWindow, deliver, fire } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  fire();
  assert.equal(container.children.length, 0, "the frame of a view that never connected stayed");
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.connected" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.input", held: true } });
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "ended", why: "unavailable", code: 0 }]);
});

// A FRAME THAT LOADS A SECOND DOCUMENT HAS LOST THE FIRST, whether or not the second ever
// says ready (one that never boots, or that a policy refuses to frame, says nothing).
test("a second document in the frame ends the view as lost", () => {
  const { sdk, container, frameWindow, deliver, load } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  load();
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.connected" } });
  load();
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" }, { type: "ended", why: "lost", code: 0 }]);
  assert.equal(container.children.length, 0);
});

// A FRAME THAT LOADS AGAIN AFTER ITS TOKEN WENT holds none: the view has ended, once,
// and the frame is given nothing.
test("a second ready after the hand-off ends the view as lost", () => {
  const { sdk, container, posted, frameWindow, deliver } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  const ready = { source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } };
  deliver(ready);
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.connected" } });
  deliver(ready);
  deliver(ready);
  assert.equal(posted.length, 1, "the token went once");
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" }, { type: "ended", why: "lost", code: 0 }]);
});

test("a frame that says ready and connects in time is not ended by either deadline", () => {
  const { sdk, container, frameWindow, deliver, fire, timers } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e), readyTimeout: 5000 });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.connected" } });
  fire();
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" }]);
  // BOTH DEADLINES ARE THE ONE readyTimeout NAMES.
  assert.deepEqual(timers.map((tm) => tm.ms), [5000, 5000]);
});

// A TOKEN HANDED TO A FRAME THAT NEVER CONNECTS (a document navigating away, a frame
// that loaded again into a page that never says ready) ends the view, once.
test("a frame given its token that never connects ends as unavailable", () => {
  const { sdk, container, frameWindow, deliver, fire, posted } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e), readyTimeout: 5000 });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  assert.equal(posted.length, 1);
  fire();
  fire();
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "ended", why: "unavailable", code: 0 }]);
});

test("the token goes once to the frame's own origin, and only when the frame says it is ready", () => {
  const { sdk, container, posted, frameWindow, deliver } = loadSDK();
  const events = [];
  const view = sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });

  assert.equal(container.children.length, 1);
  assert.equal(view.frame.src, VIEWER);
  assert.equal(view.frame.referrerPolicy, "no-referrer");
  assert.equal(posted.length, 0, "nothing posted before the frame is ready");

  // ANOTHER WINDOW, OR THE FRAME'S WINDOW FROM ANOTHER ORIGIN, IS NOT THE FRAME.
  deliver({ source: {}, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  deliver({ source: frameWindow, origin: "https://evil.example", data: { type: "billet.live-view.ready" } });
  assert.equal(posted.length, 0);

  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  // ACROSS THE SCRIPT'S OWN REALM, compared as JSON.
  assert.deepEqual(JSON.parse(JSON.stringify(posted)),
    [{ msg: { type: "billet.live-view.open", token: TOKEN }, origin: "https://edge.example" }]);

  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.input", held: true } });
  deliver({ source: frameWindow, origin: "https://edge.example",
    data: { type: "billet.live-view.ended", why: "revoked", code: 4401, extra: "x" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.other" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: "a string" });
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "input", held: true },
    { type: "ended", why: "revoked", code: 4401 }]);
});

test("a destroyed view takes its frame and its listener, and gives its token to nobody", () => {
  const { sdk, container, posted, frameWindow, deliver, listeners } = loadSDK();
  const view = sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN });
  view.destroy();
  assert.equal(container.children.length, 0);
  assert.equal(listeners.size, 0);
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  assert.equal(posted.length, 0);
});

test("mount refuses what is not a viewer page or a token", () => {
  const { sdk, container } = loadSDK();
  // PLAIN HTTP ONLY ON THIS MACHINE.
  for (const local of ["localhost:8099", "127.0.0.1", "[::1]:8080"]) {
    sdk.mount(container, { viewerUrl: `http://${local}/browser/sessions/${SESSION}/live`, token: TOKEN }).destroy();
  }
  for (const viewerUrl of ["not a url", "javascript:alert(1)", `https://edge.example/browser/sessions/${SESSION}/live?t=1`,
    `http://edge.example/browser/sessions/${SESSION}/live`, `http://10.0.0.1/browser/sessions/${SESSION}/live`,
    `https://edge.example/browser/sessions/${SESSION}/live#${TOKEN}`, "https://edge.example/elsewhere",
    `https://u:p@edge.example/browser/sessions/${SESSION}/live`]) {
    assert.throws(() => sdk.mount(container, { viewerUrl, token: TOKEN }), /viewerUrl/, viewerUrl);
  }
  for (const token of [undefined, "", "bak_" + "Q".repeat(43), TOKEN + "x"]) {
    assert.throws(() => sdk.mount(container, { viewerUrl: VIEWER, token }), /token/, String(token));
  }
  assert.equal(container.children.length, 0);
});

test("the React Native wrapper hands the token only through the page's own function, as a JSON string", () => {
  const script = openScript(TOKEN, VIEWER);
  assert.ok(script.includes(`window.billetLiveViewOpen(${JSON.stringify(TOKEN)})`));
  assert.ok(script.endsWith("true;"), "injectJavaScript's script ends in a value");
  for (const bad of ['blv_"+alert(1)+"', "", undefined, TOKEN + "'"]) {
    assert.equal(openScript(bad, VIEWER), null, String(bad));
  }
  assert.equal(openScript(TOKEN, "https://edge.example/elsewhere"), null, "no viewer, no script");

  // THE SCRIPT CALLS THE FUNCTION ONLY IN THE VIEWER'S OWN TOP-LEVEL DOCUMENT.
  const run = (location, top, fn) => {
    const window = { billetLiveViewOpen: fn };
    window.top = top === undefined ? window : top;
    vm.runInNewContext(script, { window, location });
  };
  const viewerAt = { origin: "https://edge.example", pathname: `/browser/sessions/${SESSION}/live` };
  const got = [];
  run(viewerAt, undefined, (t) => got.push(t));
  assert.deepEqual(got, [TOKEN]);
  run({ origin: "https://evil.example", pathname: viewerAt.pathname }, undefined, (t) => got.push(t));
  run({ origin: viewerAt.origin, pathname: "/elsewhere" }, undefined, (t) => got.push(t));
  run(viewerAt, {}, (t) => got.push(t));
  assert.deepEqual(got, [TOKEN], "another document, or a framed one, is given nothing");
  run(viewerAt, undefined, undefined);
});

test("the React Native wrapper shows the viewer page and nothing else, and reads only the page's events", () => {
  assert.equal(viewerURL(VIEWER).origin, "https://edge.example");
  assert.equal(viewerURL(`${VIEWER}?x=1`), null);
  assert.equal(viewerURL("file:///browser/sessions/" + SESSION + "/live"), null);
  assert.equal(viewerURL(`http://edge.example/browser/sessions/${SESSION}/live`), null, "plain HTTP across a network");
  assert.equal(viewerURL(`http://localhost:8099/browser/sessions/${SESSION}/live`).origin, "http://localhost:8099");

  assert.ok(isViewer(VIEWER, VIEWER));
  assert.ok(!isViewer("https://evil.example/browser/sessions/" + SESSION + "/live", VIEWER));
  assert.ok(!isViewer(`https://edge.example/browser/sessions/${"1".repeat(32)}/live`, VIEWER));
  assert.ok(!isViewer(`${VIEWER}?next=1`, VIEWER));

  assert.deepEqual(parseEvent(JSON.stringify({ type: "billet.live-view.ready" })), { type: "ready" });
  assert.deepEqual(parseEvent(JSON.stringify({ type: "billet.live-view.input", held: "yes" })),
    { type: "input", held: false });
  assert.deepEqual(parseEvent(JSON.stringify({ type: "billet.live-view.ended", why: "session-ended", code: 4409 })),
    { type: "ended", why: "session-ended", code: 4409 });
  assert.equal(parseEvent(JSON.stringify({ type: "billet.live-view.open", token: TOKEN })), null);
  assert.equal(parseEvent("not json"), null);
  assert.equal(parseEvent(JSON.stringify({ type: "other" })), null);
});
