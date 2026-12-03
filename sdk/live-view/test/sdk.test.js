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
function loadSDK() {
  const listeners = new Set();
  const win = {
    addEventListener: (type, f) => type === "message" && listeners.add(f),
    removeEventListener: (type, f) => type === "message" && listeners.delete(f),
  };
  const posted = [];
  const frameWindow = { postMessage: (msg, origin) => posted.push({ msg, origin }) };
  const doc = {
    defaultView: win,
    createElement: (tag) => ({ tag, style: {}, attrs: {}, setAttribute(k, v) { this.attrs[k] = v; },
      contentWindow: frameWindow, parentNode: null }),
  };
  const container = {
    ownerDocument: doc,
    children: [],
    appendChild(el) { this.children.push(el); el.parentNode = this; },
    removeChild(el) { this.children = this.children.filter((c) => c !== el); el.parentNode = null; },
  };
  const context = vm.createContext({ URL });
  vm.runInContext(readFileSync(new URL("../js/sdk.js", import.meta.url), "utf8"), context);
  const deliver = (ev) => [...listeners].forEach((f) => f(ev));
  return { sdk: context.BilletLiveView, container, posted, frameWindow, deliver, listeners };
}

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

  // A SECOND READY (the frame reloaded) IS GIVEN NOTHING: the token was dropped.
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  assert.equal(posted.length, 1);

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
  for (const viewerUrl of ["not a url", "javascript:alert(1)", `https://edge.example/browser/sessions/${SESSION}/live?t=1`,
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
  const script = openScript(TOKEN);
  assert.ok(script.includes(`window.billetLiveViewOpen(${JSON.stringify(TOKEN)})`));
  assert.ok(script.endsWith("true;"), "injectJavaScript's script ends in a value");
  for (const bad of ['blv_"+alert(1)+"', "", undefined, TOKEN + "'"]) {
    assert.equal(openScript(bad), null, String(bad));
  }

  // THE SCRIPT CALLS THE FUNCTION WHEN IT IS THERE, AND NOTHING WHEN IT IS NOT.
  const got = [];
  vm.runInNewContext(script, { window: { billetLiveViewOpen: (t) => got.push(t) } });
  assert.deepEqual(got, [TOKEN]);
  vm.runInNewContext(script, { window: {} });
});

test("the React Native wrapper shows the viewer page and nothing else, and reads only the page's events", () => {
  assert.equal(viewerURL(VIEWER).origin, "https://edge.example");
  assert.equal(viewerURL(`${VIEWER}?x=1`), null);
  assert.equal(viewerURL("file:///browser/sessions/" + SESSION + "/live"), null);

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
