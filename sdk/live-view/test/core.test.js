// The viewer's words, unit by unit (#1026): run by `node --test` from node_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";

import {
  KIND,
  MAX_INSERT_TEXT,
  MAX_VIEWER_FRAME,
  Mirror,
  OPEN,
  COMMIT_WAIT,
  SENTINEL,
  decodeFrame,
  decodeScreen,
  encodeFrame,
  endedWords,
  keyFromEvent,
  keyPress,
  mirrorFor,
  openFromPort,
  pinchZoom,
  pointerFrame,
  readJSON,
  sessionFromPath,
  textFrames,
  toPage,
  touchFrame,
  validToken,
  viewSocketURL,
} from "../viewer/core.js";

const meta = { page: "T1", doc: 7, width: 400, height: 800 };

function body(frame) {
  const f = decodeFrame(frame);
  assert.ok(f, "a frame the viewer made decodes");
  return { kind: f.kind, value: readJSON(f.payload) };
}

function screenPayload(metaJSON, jpeg) {
  const m = new TextEncoder().encode(metaJSON);
  const out = new Uint8Array(4 + m.length + jpeg.length);
  new DataView(out.buffer).setUint32(0, m.length, false);
  out.set(m, 4);
  out.set(jpeg, 4 + m.length);
  return out;
}

test("a frame is a kind, a big-endian length and exactly its payload", () => {
  const f = encodeFrame(KIND.text, { page: "T1", doc: 7, text: "hé" });
  assert.equal(String.fromCharCode(f[0]), "x");
  assert.equal(new DataView(f.buffer).getUint32(1, false), f.length - 5);
  assert.deepEqual(body(f).value, { page: "T1", doc: 7, text: "hé" });

  // ONE FRAME A MESSAGE: a short, long or truncated one is dropped.
  assert.equal(decodeFrame(new Uint8Array([0x66, 0, 0, 0])), null);
  const long = new Uint8Array([...f, 0]);
  assert.equal(decodeFrame(long), null);
  assert.equal(decodeFrame(f.subarray(0, f.length - 1)), null);

  // PAST THE ENGINE'S BOUND, nothing is made, since the edge and the engine drop it.
  assert.equal(encodeFrame(KIND.text, { text: "a".repeat(MAX_VIEWER_FRAME) }), null);
});

test("a screencast frame's meta names its page and document, and anything else is dropped", () => {
  const jpeg = new Uint8Array([0xff, 0xd8, 1, 2]);
  const s = decodeScreen(screenPayload(JSON.stringify({ ...meta, offset_top: 0 }), jpeg));
  assert.equal(s.meta.page, "T1");
  assert.equal(s.meta.doc, 7);
  assert.deepEqual([...s.jpeg], [...jpeg]);

  for (const bad of [
    JSON.stringify({ doc: 7, width: 1, height: 1 }),
    JSON.stringify({ page: "T1", doc: 0, width: 1, height: 1 }),
    JSON.stringify({ page: "T1", doc: 1.5, width: 1, height: 1 }),
    JSON.stringify({ page: "T1", doc: 1, width: 0, height: 1 }),
    "{not json",
  ]) {
    assert.equal(decodeScreen(screenPayload(bad, jpeg)), null, bad);
  }

  const lying = screenPayload(JSON.stringify(meta), jpeg);
  new DataView(lying.buffer).setUint32(0, lying.length, false);
  assert.equal(decodeScreen(lying), null, "a meta length past the payload");
});

test("a point on the picture is the page's point in its CSS pixels, at any zoom", () => {
  const rect = { left: 10, top: 20, width: 200, height: 400 };
  assert.deepEqual(toPage(meta, rect, 10, 20), { x: 0, y: 0 });
  assert.deepEqual(toPage(meta, rect, 110, 220), { x: 200, y: 400 });
  assert.deepEqual(toPage(meta, rect, 210, 420), { x: 400, y: 800 });

  // ZOOMED: the picture drawn twice as large maps the same point to the same place.
  const zoomed = { left: -90, top: -180, width: 400, height: 800 };
  assert.deepEqual(toPage(meta, zoomed, 110, 220), { x: 200, y: 400 });

  assert.equal(toPage(meta, rect, 9, 20), null, "left of the picture");
  // A RELEASE DRAGGED OFF THE PICTURE is taken to its nearest edge.
  assert.deepEqual(toPage(meta, rect, -500, 220, true), { x: 0, y: 400 });
  assert.deepEqual(toPage(meta, rect, 110, 9999, true), { x: 200, y: 800 });
  assert.equal(toPage(meta, rect, 10, 421), null, "below it");
  assert.equal(toPage(null, rect, 50, 50), null, "no frame yet");
});

test("pointer and touch frames name the page and document the frame showed, within the engine's bounds", () => {
  const p = body(pointerFrame(meta, "down", { x: 5, y: 6 }, { buttons: 99, shiftKey: true, ctrlKey: true },
    { button: "left", clicks: 9 }));
  assert.equal(p.kind, "p");
  assert.deepEqual(p.value, { page: "T1", doc: 7, type: "down", x: 5, y: 6, button: "left", buttons: 31, clicks: 3,
    dx: 0, dy: 0, modifiers: 10 });

  const start = body(touchFrame(meta, "start", [{ x: 1, y: 2, id: 3 }]));
  assert.deepEqual(start.value, { page: "T1", doc: 7, type: "start", points: [{ x: 1, y: 2, id: 3 }], modifiers: 0 });

  // AN END AND A CANCEL CARRY NO POINT, as the engine requires.
  assert.deepEqual(body(touchFrame(meta, "end", [{ x: 1, y: 2, id: 3 }])).value.points, []);
  assert.deepEqual(body(touchFrame(meta, "cancel", [{ x: 1, y: 2, id: 3 }])).value.points, []);

  const eleven = Array.from({ length: 11 }, (_, i) => ({ x: i, y: i, id: i }));
  assert.equal(body(touchFrame(meta, "move", eleven)).value.points.length, 10);
});

test("text is inserted in frames of at most the engine's bound, never splitting a character", () => {
  const long = "a".repeat(MAX_INSERT_TEXT - 1) + "😀" + "b".repeat(10);
  const frames = textFrames(meta, long).map((f) => body(f).value);
  // FULL FRAMES: the first holds every byte that fits before the emoji, which does not.
  assert.equal(frames.length, 2);
  assert.equal(frames[0].text, "a".repeat(MAX_INSERT_TEXT - 1));
  assert.equal(frames.map((v) => v.text).join(""), long);
  for (const v of frames) {
    assert.ok(new TextEncoder().encode(v.text).length <= MAX_INSERT_TEXT);
    assert.ok(!/[\ud800-\udbff]$/.test(v.text), "no frame ends in half a surrogate pair");
    assert.equal(v.page, "T1");
    assert.equal(v.doc, 7);
  }
  assert.deepEqual(textFrames(meta, ""), []);
});

test("a named key is pressed and let go; Enter carries its text so a form submits", () => {
  const [down, up] = keyPress(meta, "Enter").map((f) => body(f).value);
  assert.deepEqual(down, { page: "T1", doc: 7, key: "Enter", code: "Enter", key_code: 13, location: 0, modifiers: 0,
    type: "down", text: "\r" });
  assert.equal(up.type, "up");

  const [bs] = keyPress(meta, "Backspace").map((f) => body(f).value);
  assert.equal(bs.type, "raw");
  assert.equal(bs.key_code, 8);
  assert.equal(bs.text, undefined);

  assert.equal(keyPress(meta, "F13"), null);
});

test("a desktop key: a character is typed as text, a shortcut is the key, and paste is the paste event's", () => {
  const typed = keyFromEvent(meta, { key: "é", code: "KeyE" }).map((f) => body(f));
  assert.deepEqual(typed.map((f) => [f.kind, f.value.text]), [["x", "é"]]);

  const selectAll = keyFromEvent(meta, { key: "a", code: "KeyA", ctrlKey: true }).map((f) => body(f).value);
  assert.deepEqual(selectAll.map((v) => [v.type, v.key_code, v.modifiers]), [["raw", 65, 2], ["up", 65, 2]]);

  assert.equal(keyFromEvent(meta, { key: "v", code: "KeyV", metaKey: true }), null, "paste is the paste event's");

  // ALTGR, as Windows reports it (Control and Alt making no letter) or by its own state,
  // types its character.
  for (const ev of [{ key: "@", code: "KeyQ", ctrlKey: true, altKey: true },
    { key: "€", code: "KeyE", ctrlKey: true, altKey: true },
    { key: "ą", code: "KeyA", ctrlKey: true, altKey: true, getModifierState: (m) => m === "AltGraph" },
    { key: "@", code: "Digit0", getModifierState: (m) => m === "AltGraph" }]) {
    const frames = keyFromEvent(meta, ev).map((f) => body(f));
    assert.deepEqual(frames.map((f) => [f.kind, f.value.text]), [["x", ev.key]], JSON.stringify(ev));
  }
  // A CONTROL-ALT SHORTCUT OF A LETTER stays a shortcut, on any layout (AZERTY's a sits
  // on KeyQ), when the browser says AltGraph is not held.
  for (const ev of [{ key: "t", code: "KeyT", ctrlKey: true, altKey: true },
    { key: "a", code: "KeyQ", ctrlKey: true, altKey: true, getModifierState: () => false }]) {
    const shortcut = keyFromEvent(meta, ev).map((f) => body(f));
    assert.deepEqual(shortcut.map((f) => [f.kind, f.value.type, f.value.modifiers]), [["k", "raw", 3], ["k", "up", 3]],
      JSON.stringify(ev));
  }
  // PASTE BY THE KEY'S PLACE: Control and the key where V is, on a Cyrillic layout too;
  // Control and Alt and V is a shortcut, sent as one.
  assert.equal(keyFromEvent(meta, { key: "м", code: "KeyV", ctrlKey: true }), null);
  // WORKMAN'S v SITS ON KeyB: still paste; and the letter on KeyV keeps its shortcut.
  assert.equal(keyFromEvent(meta, { key: "v", code: "KeyB", ctrlKey: true }), null);
  // ITS VIRTUAL KEY IS C's, down and up, as a page's shortcut reads keyCode.
  const dvorakC = keyFromEvent(meta, { key: "c", code: "KeyV", ctrlKey: true }).map((f) => body(f).value);
  assert.deepEqual(dvorakC.map((v) => [v.type, v.key, v.code, v.key_code]), [["raw", "c", "KeyV", 67],
    ["up", "c", "KeyV", 67]]);
  const ctrlAltV = keyFromEvent(meta, { key: "v", code: "KeyV", ctrlKey: true, altKey: true,
    getModifierState: () => false }).map((f) => body(f).value);
  assert.deepEqual(ctrlAltV.map((v) => [v.type, v.key_code, v.modifiers]), [["raw", 86, 3], ["up", 86, 3]]);
  // SHIFT+ENTER TYPES ITS ENTER, so a form submits.
  const [shiftEnter] = keyPress(meta, "Enter", 8).map((f) => body(f).value);
  assert.equal(shiftEnter.type, "down");
  assert.equal(shiftEnter.text, "\r");
  assert.equal(keyFromEvent(meta, { key: "Shift", code: "ShiftLeft" }), null);
  assert.equal(keyFromEvent(meta, { key: "a", isComposing: true }), null, "a composition sends nothing");
  assert.equal(body(keyFromEvent(meta, { key: "Backspace", code: "Backspace" })[0]).value.key_code, 8);
});

test("the mirrored field matches the page's field, and nothing that takes no typing", () => {
  assert.deepEqual(mirrorFor({ tag: "input", type: "password", inputmode: "", autocomplete: "current-password" }),
    { element: "input", type: "password", inputmode: "", autocomplete: "current-password",
      label: "Type the page's password" });
  assert.equal(mirrorFor({ tag: "input", type: "email", inputmode: "email", autocomplete: "username" }).type, "email");
  assert.equal(mirrorFor({ tag: "input", type: "tel", inputmode: "numeric", autocomplete: "one-time-code" }).inputmode,
    "numeric");
  assert.equal(mirrorFor({ tag: "input", type: "date" }).type, "text", "a date is typed as text");
  // A NUMBER IN A TEXT FIELD WITH A NUMBER KEYBOARD: a native number field cannot hold
  // the mirror's one character.
  assert.deepEqual(mirrorFor({ tag: "input", type: "number", inputmode: "", autocomplete: "" }),
    { element: "input", type: "text", inputmode: "decimal", autocomplete: "",
      label: "Type into the page's number field" });
  assert.equal(mirrorFor({ tag: "input", type: "number", inputmode: "numeric" }).inputmode, "numeric");
  assert.equal(mirrorFor({ tag: "textarea" }).element, "textarea");
  assert.equal(mirrorFor({ tag: "contenteditable" }).element, "textarea");
  for (const type of ["checkbox", "radio", "file", "range", "submit", "button", "color", "hidden"]) {
    assert.equal(mirrorFor({ tag: "input", type }), null, type);
  }
  assert.equal(mirrorFor({}), null, "nothing editable focused");
  assert.equal(mirrorFor(null), null);
});

test("the mirror sends what was typed and keeps nothing; a Backspace on an empty field is sent", () => {
  const m = new Mirror();
  assert.deepEqual(m.input(SENTINEL + "a", false), { send: "a", backspace: false, reset: true });
  assert.deepEqual(m.input(SENTINEL + "pasted text", false), { send: "pasted text", backspace: false, reset: true });
  // THE SENTINEL TAKEN BY A BACKSPACE IS A BACKSPACE.
  assert.deepEqual(m.input("", false), { send: null, backspace: true, reset: true });
  // A SELECTION REPLACED WHOLE still sends only what was typed.
  assert.deepEqual(m.input("xyz", false), { send: "xyz", backspace: false, reset: true });
  assert.deepEqual(m.input(SENTINEL, false), { send: null, backspace: false, reset: false });
  // A ZERO-WIDTH SPACE THE PERSON PASTED IS THEIRS: only the field's own goes.
  assert.deepEqual(m.input(SENTINEL + "pa" + SENTINEL + "ss", false), { send: "pa​ss", backspace: false,
    reset: true });
  // TYPED WITH THE CARET BEFORE THE FIELD'S OWN CHARACTER: it is at the end, and goes.
  assert.deepEqual(m.input("pasted" + SENTINEL, false), { send: "pasted", backspace: false, reset: true });
  assert.deepEqual(m.input(SENTINEL + "ends" + SENTINEL, false), { send: "ends​", backspace: false,
    reset: true });
});

test("a pinch keeps the point under the fingers' middle where it was", () => {
  const centre = { x: 200, y: 400 };
  const start = { scale: 1, x: 0, y: 0 };
  // FINGERS SPREAD ABOUT A POINT OFF THE CENTRE: that point stays under them.
  const z = pinchZoom(start, centre, { x: 100, y: 300 }, 100, { x: 100, y: 300 }, 200);
  assert.equal(z.scale, 2);
  const under = (zz, q) => ({ x: centre.x + zz.x + zz.scale * (q.x - centre.x), y: centre.y + zz.y + zz.scale * (q.y - centre.y) });
  assert.deepEqual(under(z, { x: 100, y: 300 }), { x: 100, y: 300 });
  // A PAN: the same distance, the middle moved, the picture moved with it.
  const panned = pinchZoom(z, centre, { x: 100, y: 300 }, 200, { x: 130, y: 280 }, 200);
  assert.equal(panned.scale, 2);
  assert.deepEqual({ x: panned.x - z.x, y: panned.y - z.y }, { x: 30, y: -20 });
  // HELD TO ONCE AND FOUR TIMES.
  assert.equal(pinchZoom(start, centre, centre, 100, centre, 10).scale, 1);
  assert.equal(pinchZoom(start, centre, centre, 100, centre, 1000).scale, 4);
});

test("a framed viewer takes one token, on its own port alone", () => {
  const parent = {};
  const token = "blv_" + "T".repeat(43);
  const ev = (over) => ({ source: parent, origin: "https://app.example", data: { type: OPEN, token }, ...over });
  assert.equal(openFromPort(ev({}), false), token);
  assert.equal(openFromPort(ev({}), true), null, "a second token, once one was taken");
  assert.equal(openFromPort(ev({ data: { type: "billet.live-view.other", token } }), false), null);
  assert.equal(openFromPort(ev({ data: { type: OPEN, token: token + "x" } }), false), null);
  assert.equal(openFromPort(ev({ data: "blv" }), false), null);
  assert.equal(openFromPort(null, false), null);
});

test("a composition sends nothing until it ends, then sends what it composed once", () => {
  const m = new Mirror();
  m.compositionStart();
  assert.deepEqual(m.input(SENTINEL + "ni", true), { send: null, backspace: false, reset: false });
  assert.deepEqual(m.input(SENTINEL + "nih", false), { send: null, backspace: false, reset: false },
    "an input event inside the composition, its isComposing unset, still waits");
  assert.deepEqual(m.compositionEnd(SENTINEL + "你好"), { send: "你好", backspace: false, reset: true });
  // THE COMMIT A BROWSER WRITES AFTER THE END (Safari's order) IS NOT SENT AGAIN.
  assert.equal(m.input(SENTINEL + "你好", false).send, null, "a composition's commit was sent twice");
  // AND AFTER IT, typing is sent again.
  assert.deepEqual(m.input(SENTINEL + "!", false), { send: "!", backspace: false, reset: true });
  // WITH NO COMMIT AFTER THE END (Chrome's order), the person's next key settles it.
  m.compositionStart();
  assert.equal(m.compositionEnd(SENTINEL + "好").send, "好");
  m.settle();
  assert.equal(m.input(SENTINEL + "?", false).send, "?", "typing after a settled composition was dropped");
  // A REPLACEMENT (an autocorrect or a suggestion taken) sends the field's text whole.
  assert.deepEqual(m.input(SENTINEL + "Hello ", false), { send: "Hello ", backspace: false, reset: true });
});

// AFTER A COMPOSITION'S END, ONLY AN EDIT REPEATING IT IS DROPPED: a suggestion taken or a
// paste with no key first is the person's; and a wait is ended by its own time alone, never
// by an earlier composition's timer.
test("only a composition's repeat is dropped after its end, and only its own wait ends it", () => {
  const m = new Mirror();
  m.compositionStart();
  assert.equal(m.compositionEnd(SENTINEL + "你好", 1000).send, "你好");
  assert.equal(m.input(SENTINEL + "pasted", false).send, "pasted", "an edit not repeating the commit was dropped");

  // A PASTE OR A DELETION (no inserted text) IS NEVER A REPEAT, and ends the wait.
  const p = new Mirror();
  p.compositionStart();
  p.compositionEnd(SENTINEL + "你好", 1000);
  assert.equal(p.repeatsCommit(null), false, "a paste after a composition was taken for its commit");
  assert.equal(p.discarding, "", "a paste did not end the wait for a commit");

  // A DISCARDED COMPOSITION'S COMMIT IS DROPPED WHATEVER IT HOLDS: its field kept none of
  // its text to compare with (Chrome's order: its inputs, then its end).
  const d = new Mirror();
  d.compositionStart();
  d.discard();
  d.input(SENTINEL + "wo", true);
  d.compositionEnd(SENTINEL, 2000);
  assert.equal(d.input(SENTINEL + "word", false).send, null, "a discarded composition's commit was sent");
  assert.equal(d.input(SENTINEL + "a", false).send, "a", "the edit after a discarded commit was dropped");

  // A PASTE OR A DELETION AFTER A DISCARDED COMPOSITION IS THE PERSON'S, on the beforeinput
  // path (no inserted text) as on the input path (a named edit).
  const e = new Mirror();
  e.compositionStart();
  e.discard();
  e.compositionEnd(SENTINEL, 2000);
  assert.equal(e.repeatsCommit(null), false, "a paste after a discarded composition was dropped on beforeinput");
  const f = new Mirror();
  f.compositionStart();
  f.discard();
  f.compositionEnd(SENTINEL, 2000);
  assert.equal(f.input(SENTINEL + "x", false, "insertFromPaste").send, "x", "a paste after a discard was dropped");

  const n = new Mirror();
  n.compositionStart();
  n.discard();
  n.compositionEnd("日本", 5000);
  n.settleAfter(5000 + COMMIT_WAIT - 1);
  assert.equal(n.discarding, "ended", "an earlier timer ended this composition's wait");
  // ITS OWN TIME ENDS IT, and what it waited for is forgotten.
  n.settleAfter(5000 + COMMIT_WAIT);
  assert.deepEqual([n.discarding, n.commit], ["", ""], "a composition's wait outlived its own time");

  // A NEW COMPOSITION FORGETS THE LAST ONE'S COMMIT.
  const g = new Mirror();
  g.compositionStart();
  g.compositionEnd(SENTINEL + "秘密", 1000);
  g.compositionStart();
  assert.deepEqual([g.discarding, g.commit], ["", ""], "a new composition kept the last one's commit");

  // A PASTE THE BROWSER NAMES IS THE PERSON'S, though its text repeats the commit.
  const q = new Mirror();
  q.compositionStart();
  q.compositionEnd(SENTINEL + "你好", 1000);
  assert.equal(q.input(SENTINEL + "你好", false, "insertFromPaste").send, "你好", "a named paste was dropped");
});

// WHAT THE ENGINE SAYS OF A FIELD IS HELD AGAIN TO THE VIEWER'S OWN VOCABULARY: the engine
// runs in the guest.
test("a field's inputmode and autocomplete are held to the viewer's own words", () => {
  const f = mirrorFor({ tag: "input", type: "text", inputmode: "x-evil", autocomplete: "webauthn username <b>" });
  assert.equal(f.inputmode, "");
  assert.equal(f.autocomplete, "username");
  assert.equal(mirrorFor({ tag: "input", type: "tel", inputmode: "tel", autocomplete: "shipping tel" }).autocomplete,
    "shipping tel");
});

test("a view's end is said in a person's words, by its close code", () => {
  assert.equal(endedWords(4401, true).why, "revoked");
  assert.equal(endedWords(4409, true).why, "session-ended");
  assert.equal(endedWords(4502, true).why, "engine-lost");
  assert.equal(endedWords(1001, true).why, "restarting");
  assert.equal(endedWords(1000, true).why, "closed");
  assert.equal(endedWords(1006, true).why, "lost");
  assert.equal(endedWords(1006, false).why, "unavailable", "a refusal before the upgrade is a view never opened");
  for (const code of [4401, 4409, 4502, 1001, 1000, 1006]) {
    assert.ok(endedWords(code, true).words.length > 0);
  }
});

test("the page's path names its session, and the view is a WebSocket on its own origin", () => {
  const id = "0123456789abcdef0123456789abcdef";
  assert.equal(sessionFromPath(`/browser/sessions/${id}/live`), id);
  for (const p of [`/browser/sessions/${id}/live/`, `/browser/sessions/${id.toUpperCase()}/live`,
    `/browser/sessions/${id}x/live`, "/browser/sessions//live"]) {
    assert.equal(sessionFromPath(p), null, p);
  }
  assert.equal(viewSocketURL({ protocol: "https:", host: "edge.example" }, id),
    `wss://edge.example/api/v1/browser/sessions/${id}/view`);
  assert.equal(viewSocketURL({ protocol: "http:", host: "localhost:8080" }, id),
    `ws://localhost:8080/api/v1/browser/sessions/${id}/view`);
});

test("a token is a whole live view's token, or the page asks the edge nothing", () => {
  assert.ok(validToken("blv_" + "A".repeat(43)));
  assert.ok(!validToken("blv_" + "A".repeat(42)));
  assert.ok(!validToken("bak_" + "A".repeat(43)));
  assert.ok(!validToken("blv_" + "A".repeat(42) + ","));
  assert.ok(!validToken(undefined));
});

// A COMPOSITION THIS MIRROR NEVER SAW BEGIN (one begun for a field since changed) ENDS
// WITH NOTHING SENT, and the field reset; one it saw begin is sent once at its end.
test("a composition the mirror never saw begin is dropped at its end", () => {
  const fresh = new Mirror();
  assert.deepEqual(fresh.input("日本", true), { send: null, backspace: false, reset: false });
  assert.deepEqual(fresh.compositionEnd("日本"), { send: null, backspace: false, reset: true });

  const seen = new Mirror();
  seen.compositionStart();
  assert.equal(seen.compositionEnd("日本").send, "日本");
});

// A COMPOSITION DISCARDED WHEN ITS FIELD CHANGED sends nothing of itself: not its updates,
// its end, nor the input that commits it after its end (Safari's order); the next input is
// the person's again, and so is anything after a settle (Chrome's order, no commit after).
test("a discarded composition sends nothing of itself, to its commit", () => {
  const safari = new Mirror();
  safari.compositionStart();
  safari.discard();
  assert.equal(safari.input("日", true).send, null, "an update of the discarded composition was sent");
  assert.equal(safari.compositionEnd("日本").send, null, "the discarded composition's end was sent");
  assert.equal(safari.input("日本", false).send, null, "the discarded composition's commit was sent");
  assert.equal(safari.input(SENTINEL + "a", false).send, "a", "the next thing typed was dropped");

  const chrome = new Mirror();
  chrome.compositionStart();
  chrome.discard();
  assert.equal(chrome.compositionEnd("日本").send, null);
  chrome.settle();
  assert.equal(chrome.input(SENTINEL + "a", false).send, "a", "typing after a settled discard was dropped");
});
