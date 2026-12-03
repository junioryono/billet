// The mirrored field's authority (#1026): only a person's tap arms it, and a page cannot
// raise a field the platform would fill after that tap has done its work.

import assert from "node:assert/strict";
import { test } from "node:test";

import { Arm, CLICK_GAP, Clicks, kindOf, mirrorFor } from "../viewer/core.js";

// A DOUBLE AND A TRIPLE CLICK ARE COUNTED, a pointer event carrying none: near in time
// and place, of one button; anything else starts again at one.
test("presses near in time and place count up to three", () => {
  const c = new Clicks();
  const d = doc;
  assert.deepEqual([c.press("left", 10, 10, 0, d), c.press("left", 12, 11, 200, d), c.press("left", 12, 11, 400, d),
    c.press("left", 12, 11, 600, d)], [1, 2, 3, 1]);
  assert.equal(c.press("left", 12, 11, 600 + CLICK_GAP + 1, d), 1, "a press past the gap counts one");
  assert.equal(c.press("right", 12, 11, 600 + CLICK_GAP + 2, d), 1, "another button counts one");
  assert.equal(c.press("right", 30, 11, 600 + CLICK_GAP + 3, d), 1, "a press far away counts one");
  assert.equal(c.press("right", 30, 30, 600 + CLICK_GAP + 4, d), 1, "a press far away in y alone counts one");
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 4, d), 2, "a press exactly the gap after counts on");
  // ANOTHER DOCUMENT, OR A RESET, STARTS AGAIN.
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 5, { page: "T1", doc: 8 }), 1,
    "the first press on the next document counts one");
  c.reset();
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 6, { page: "T1", doc: 8 }), 1,
    "a press after a reset counts one");
});

const doc = { page: "T1", doc: 7 };
const email = kindOf(mirrorFor({ tag: "input", type: "email", inputmode: "", autocomplete: "username" }));
const password = kindOf(mirrorFor({ tag: "input", type: "password", inputmode: "", autocomplete: "current-password" }));

test("no tap, no field: a page's focus alone shows nothing", () => {
  const a = new Arm(1000);
  assert.equal(a.focus(password, doc, 0), "");
  assert.equal(a.holds(doc), false);
});

test("a tap, then the page names the field: it is shown", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus("", doc, 100), "", "a waiting tap ignores a stale empty report");
  assert.equal(a.focus(email, doc, 200), "show");
  assert.equal(a.holds(doc), true);
});

test("the page's focus leaving every field ends the arm, and a password field it focuses later shows nothing", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, doc, 200), "show");
  assert.equal(a.focus("", doc, 300), "end");
  assert.equal(a.focus(password, doc, 5000), "");
  assert.equal(a.holds(doc), false);
});

test("a confirmed field's kind changing after the tap's time ends the arm", () => {
  const a = new Arm(1000);
  a.tap(doc, 10000);
  assert.equal(a.focus(email, doc, 10100), "show");
  assert.equal(a.focus(password, doc, 11500), "end");
  assert.equal(a.focus(password, doc, 11600), "");
});

test("within the tap's time a report naming the field before is replaced, and the same kind stays", () => {
  const a = new Arm(1000);
  a.tap(doc, 20000);
  assert.equal(a.focus(email, doc, 20100), "show");
  assert.equal(a.focus(password, doc, 20300), "show");
  assert.equal(a.focus(password, doc, 25000), "show");
});

test("a waiting tap no field takes ends at its time, and not before; a confirmed one never expires", () => {
  const a = new Arm(1000);
  a.tap(doc, 30000);
  assert.equal(a.expire(30500), "");
  assert.equal(a.expire(31000), "end");
  assert.equal(a.focus(password, doc, 31100), "");

  a.tap(doc, 40000);
  assert.equal(a.focus(email, doc, 40100), "show");
  assert.equal(a.expire(99999), "");
});

test("a tap on a field the page already has in focus is confirmed at once and never expires", () => {
  const a = new Arm(1000);
  // AN AUTOFOCUSED FIELD: the page sends no report for the tap, since its focus is unchanged.
  a.tap(doc, 1000, password);
  assert.equal(a.expire(3500), "");
  assert.equal(a.holds(doc), true);
  // A TAP THAT MOVES THE FOCUS to another kind is still answered within the tap's time.
  a.tap(doc, 10000, email);
  assert.equal(a.focus(password, doc, 10300), "show");
  assert.equal(a.expire(12500), "");
  // AND THE FOCUS THEN LEAVING EVERY FIELD ends it.
  assert.equal(a.focus("", doc, 13000), "end");
});

test("a waiting arm past its time is over even before its timer runs", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, doc, 60000), "end");
  assert.equal(a.holds(doc), false);
});

test("another document is never under a tap on this one", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, { page: "T1", doc: 8 }, 100), "");
  assert.equal(a.focus(email, { page: "T2", doc: 7 }, 100), "");
  assert.equal(a.holds({ page: "T1", doc: 8 }), false);
  assert.equal(a.holds(null), false);
});
