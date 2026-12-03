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

// sdkSource is sdk.js as an edge at edge serves it, its origin written in, or the
// repository's copy without edge.
function sdkSource(edge) {
  const source = readFileSync(new URL("../js/sdk.js", import.meta.url), "utf8");
  if (edge === undefined) {
    return source;
  }
  const line = '  var EDGE = "";';
  const lines = source.split("\n");
  assert.equal(lines.filter((l) => l === line).length, 1, "the SDK holds its edge's line once");
  return lines.map((l) => (l === line ? `  var EDGE = ${JSON.stringify(edge)};` : l)).join("\n");
}

// loadSDK runs sdk.js in a world of its own, with a window that records its message
// listeners: as an edge at edge serves it, or the repository's copy without edge.
function loadSDK(edge) {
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
  vm.runInContext(sdkSource(edge), context);
  // ports are the ports each ready came with, the newest last: what the SDK sends on one is
  // posted, as "port"; what the viewer says after its ready goes on the newest.
  const ports = [];
  const newPort = () => ({ onmessage: null, closed: false, closeListener: null, close() { this.closed = true; },
    addEventListener(type, f) { if (type === "close") this.closeListener = f; },
    removeEventListener(type, f) { if (type === "close" && this.closeListener === f) this.closeListener = null; },
    postMessage(msg) { posted.push({ msg, origin: "port" }); } });
  // deliver is a message from the frame: a ready comes to the window with a port of its
  // own; anything else the viewer says comes on its port, if the SDK listens on one.
  const deliver = (ev) => {
    if (ev.data && ev.data.type === "billet.live-view.ready") {
      const port = newPort();
      ports.push(port);
      [...listeners].forEach((f) => f({ ...ev, ports: ev.ports || [port] }));
      return;
    }
    const port = ports[ports.length - 1];
    if (ev.source === frameWindow && ev.origin === "https://edge.example" && port && port.onmessage) {
      port.onmessage({ data: ev.data });
    }
  };
  // fire runs every timer not cleared, as if its time had come.
  const fire = () => timers.filter((tm) => !tm.cleared).forEach((tm) => tm.f());
  return { sdk: context.BilletLiveView, container, posted, frameWindow, deliver, listeners, timers, fire, context,
    ports };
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
  const attacker = VIEWER.replace("edge.example", "attacker.example");
  const { sdk, container } = loadSDK("https://edge.example");
  assert.throws(() => sdk.mount(container, { viewerUrl: attacker, token: TOKEN }),
    /not on the billet edge this script was loaded from/);
  assert.doesNotThrow(() => sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN }));

  // THE REPOSITORY'S COPY NAMES NO EDGE, and is held only to viewerUrl's shape.
  const copied = loadSDK();
  assert.doesNotThrow(() => copied.sdk.mount(copied.container, { viewerUrl: VIEWER, token: TOKEN }));
});

// A COPY THAT NAMES NO EDGE, LOADED AFTER THE EDGE'S OWN, LEAVES THE EDGE'S IN PLACE: what
// a page's markup loads later never takes the pin away.
test("an unpinned copy loaded later does not replace the edge's SDK", () => {
  const { context } = loadSDK("https://edge.example");
  const pinned = context.BilletLiveView;
  vm.runInContext(sdkSource(), context);
  assert.equal(context.BilletLiveView, pinned, "an unpinned copy replaced the edge's SDK");
  assert.equal(context.BilletLiveView.edge, "https://edge.example");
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

// AN ENDING THE VIEWER REPORTS (its document going says lost before it goes) KEEPS THE
// FRAME, which shows why, and lets go of the listener: nothing it says afterwards is heard.
test("an ending the viewer reports keeps its frame and lets go of its listener", () => {
  const { sdk, container, frameWindow, deliver, listeners } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.connected" } });
  deliver({ source: frameWindow, origin: "https://edge.example",
    data: { type: "billet.live-view.ended", why: "revoked", code: 4401 } });
  assert.equal(listeners.size, 0, "the listener stayed after the viewer's ending");
  assert.equal(container.children.length, 1, "the frame of a viewer-reported ending went");
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" },
    { type: "ended", why: "revoked", code: 4401 }]);
});

// A VIEWER WHOSE DOCUMENT IS GOING says lost on its port before it goes, heard whether or
// not its frame is still in the page, and its frame goes too: nothing is left showing
// "Connecting" with no token.
test("a viewer's document going ends the view as lost and takes its frame", () => {
  const { sdk, container, frameWindow, deliver, ports, listeners } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  ports[0].onmessage({ data: { type: "billet.live-view.connected" } });
  ports[0].onmessage({ data: { type: "billet.live-view.ended", why: "lost", code: 0, departed: true } });
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" }, { type: "ended", why: "lost", code: 0 }]);
  assert.equal(container.children.length, 0, "the frame of a document that went stayed");
  assert.equal(listeners.size, 0);
  assert.ok(ports[0].closed, "the port was not closed");
});

// A CONNECTION LOST, THE DOCUMENT STILL THERE, keeps its frame showing why, and its code.
test("a connection lost keeps its frame and its code", () => {
  const { sdk, container, frameWindow, deliver, ports } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  ports[0].onmessage({ data: { type: "billet.live-view.connected" } });
  ports[0].onmessage({ data: { type: "billet.live-view.ended", why: "lost", code: 1006 } });
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" },
    { type: "ended", why: "lost", code: 1006 }]);
  assert.equal(container.children.length, 1, "the frame showing a lost connection went");

  // ITS DOCUMENT GOING LATER (a reload) takes the frame, and tells nothing more.
  ports[0].onmessage({ data: { type: "billet.live-view.ended", why: "lost", code: 0, departed: true } });
  assert.equal(container.children.length, 0, "a kept frame stayed after its document went");
  assert.equal(events.length, 2, "a second ending was told");
});

// A READY A SCRIPT ON THE PAGE MADE UP is given nothing.
test("a ready the browser did not deliver is given no token", () => {
  const { sdk, container, frameWindow, deliver, posted } = loadSDK();
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" },
    isTrusted: false });
  assert.equal(posted.length, 0);
});

// A VIEWER'S PORT CLOSED WITHOUT A WORD (its renderer died) ends the view, where a browser
// says so.
test("a viewer's port closing ends the view as lost", () => {
  const { sdk, container, frameWindow, deliver, ports } = loadSDK();
  const events = [];
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" } });
  ports[0].onmessage({ data: { type: "billet.live-view.connected" } });
  assert.equal(typeof ports[0].closeListener, "function", "nothing listens for the port's close");
  ports[0].closeListener();
  assert.deepEqual(JSON.parse(JSON.stringify(events)), [{ type: "connected" }, { type: "ended", why: "lost", code: 0 }]);
  assert.equal(container.children.length, 0);
});

// A READY WITH NO PORT IS NO VIEWER of this version: it is given nothing.
test("a ready with no port of its own is given no token", () => {
  const { sdk, container, frameWindow, deliver, posted } = loadSDK();
  sdk.mount(container, { viewerUrl: VIEWER, token: TOKEN });
  deliver({ source: frameWindow, origin: "https://edge.example", data: { type: "billet.live-view.ready" }, ports: [] });
  assert.equal(posted.length, 0);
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
    [{ msg: { type: "billet.live-view.open", token: TOKEN }, origin: "port" }]);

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
  for (const local of ["localhost:8099", "127.0.0.1", "127.0.0.2:7718", "[::1]:8080"]) {
    sdk.mount(container, { viewerUrl: `http://${local}/browser/sessions/${SESSION}/live`, token: TOKEN }).destroy();
  }
  for (const viewerUrl of ["not a url", "javascript:alert(1)", `https://edge.example/browser/sessions/${SESSION}/live?t=1`,
    `http://edge.example/browser/sessions/${SESSION}/live`, `http://10.0.0.1/browser/sessions/${SESSION}/live`,
    `http://127.0.0.1.example.com/browser/sessions/${SESSION}/live`,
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
  // A DOCUMENT GOING IS SAID AS ITSELF, so the wrapper takes its WebView away.
  assert.deepEqual(parseEvent(JSON.stringify({ type: "billet.live-view.ended", why: "lost", code: 0, departed: true })),
    { type: "ended", why: "lost", code: 0, departed: true });
  assert.equal(parseEvent(JSON.stringify({ type: "billet.live-view.open", token: TOKEN })), null);
  assert.equal(parseEvent("not json"), null);
  assert.equal(parseEvent(JSON.stringify({ type: "other" })), null);
});
