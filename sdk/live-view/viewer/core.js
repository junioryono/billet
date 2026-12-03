// The live view's words (#1026, ADR-050): the frames the engine and a viewer exchange
// (ADR-042: a kind byte, a four-byte big-endian length and the payload), where a point
// on the screen is on the page, which field the page has in focus and how a person
// types into it, and why a view ended. Nothing here touches the page or the network,
// so every rule is a unit test; view.js is what draws and listens.
//
// Nothing a person types or a page shows is logged or kept: what is typed is sent as
// one frame and forgotten.

export const SUBPROTOCOL = "billet.live-view.v1";
export const TOKEN_PROTOCOL = "billet.token.";
export const TOKEN_PREFIX = "blv_";

// The frame kinds: from the engine, then from a viewer holding input.
export const KIND = Object.freeze({
  frame: "f",
  focus: "c",
  pages: "t",
  input: "i",
  ended: "e",
  refused: "r",
  select: "s",
  pointer: "p",
  touch: "o",
  key: "k",
  text: "x",
});

// The engine's bounds a viewer is held to: a viewer's frame, the text one insert carries,
// a key's own words, the touch points at once, and a frame's meta.
export const MAX_VIEWER_FRAME = 64 << 10;
export const MAX_INSERT_TEXT = 8192;
export const MAX_KEY_TEXT = 32;
export const MAX_TOUCH_POINTS = 10;
export const MAX_FRAME_META = 4096;

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: true });

// encodeFrame is one frame of kind carrying value as JSON, or null when it would pass
// the engine's bound, which the engine would drop.
export function encodeFrame(kind, value) {
  const body = encoder.encode(JSON.stringify(value));
  if (body.length > MAX_VIEWER_FRAME) {
    return null;
  }
  const out = new Uint8Array(5 + body.length);
  out[0] = kind.charCodeAt(0);
  new DataView(out.buffer).setUint32(1, body.length, false);
  out.set(body, 5);
  return out;
}

// decodeFrame reads one message as exactly one frame: its kind and payload, or null for
// anything else, which a viewer drops.
export function decodeFrame(message) {
  const bytes = message instanceof Uint8Array ? message : new Uint8Array(message);
  if (bytes.length < 5) {
    return null;
  }
  const length = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(1, false);
  if (length !== bytes.length - 5) {
    return null;
  }
  return { kind: String.fromCharCode(bytes[0]), payload: bytes.subarray(5) };
}

// readJSON is a payload's JSON, or null for one that is not UTF-8 JSON.
export function readJSON(payload) {
  try {
    return JSON.parse(decoder.decode(payload));
  } catch {
    return null;
  }
}

// decodeScreen splits a screencast frame's payload into its meta and its JPEG, or null.
// The meta names the page and document a person's input must name back, and the page's
// size in CSS pixels the picture maps onto.
export function decodeScreen(payload) {
  if (payload.length < 4) {
    return null;
  }
  const n = new DataView(payload.buffer, payload.byteOffset, payload.byteLength).getUint32(0, false);
  if (n > MAX_FRAME_META || 4 + n > payload.length) {
    return null;
  }
  const meta = readJSON(payload.subarray(4, 4 + n));
  if (!meta || typeof meta.page !== "string" || !Number.isSafeInteger(meta.doc) || meta.doc <= 0 ||
      !(meta.width > 0) || !(meta.height > 0)) {
    return null;
  }
  return { meta, jpeg: payload.subarray(4 + n) };
}

// toPage is where a point on the screen, in client pixels, falls on the page the frame
// shows, in the page's CSS pixels, given where the picture is drawn (rect, as
// getBoundingClientRect answers it, after any zoom); null outside it.
// With clamp, a point outside the picture is taken to its nearest edge, as a press's
// release dragged off the picture is.
export function toPage(meta, rect, clientX, clientY, clamp = false) {
  if (!meta || !(rect.width > 0) || !(rect.height > 0)) {
    return null;
  }
  let fx = (clientX - rect.left) / rect.width;
  let fy = (clientY - rect.top) / rect.height;
  if (!Number.isFinite(fx) || !Number.isFinite(fy)) {
    return null;
  }
  if (clamp) {
    fx = Math.min(1, Math.max(0, fx));
    fy = Math.min(1, Math.max(0, fy));
  } else if (!(fx >= 0 && fx <= 1 && fy >= 0 && fy <= 1)) {
    return null;
  }
  return { x: round2(fx * meta.width), y: round2(fy * meta.height) };
}

function round2(v) {
  return Math.round(v * 100) / 100;
}

// The modifier bits the engine takes, as CDP's Input domain counts them.
export function modifiers(ev) {
  return (ev.altKey ? 1 : 0) | (ev.ctrlKey ? 2 : 0) | (ev.metaKey ? 4 : 0) | (ev.shiftKey ? 8 : 0);
}

// The pointer's buttons, as the engine names them.
const BUTTONS = ["left", "middle", "right", "back", "forward"];

export function buttonName(button) {
  return BUTTONS[button] || "none";
}

// pointerFrame is a mouse event on the page and document the frame showed.
export function pointerFrame(meta, type, at, ev, extra = {}) {
  return encodeFrame(KIND.pointer, {
    page: meta.page,
    doc: meta.doc,
    type,
    x: at.x,
    y: at.y,
    button: extra.button ?? "none",
    buttons: Math.max(0, Math.min(31, ev.buttons | 0)),
    clicks: Math.max(0, Math.min(3, extra.clicks | 0)),
    dx: extra.dx ?? 0,
    dy: extra.dy ?? 0,
    modifiers: modifiers(ev),
  });
}

// touchFrame is a touch on the page and document the frame showed: its points for a
// start or a move, none for an end or a cancel.
export function touchFrame(meta, type, points) {
  const ending = type === "end" || type === "cancel";
  return encodeFrame(KIND.touch, {
    page: meta.page,
    doc: meta.doc,
    type,
    points: ending ? [] : points.slice(0, MAX_TOUCH_POINTS),
    modifiers: 0,
  });
}

// textFrames is text to insert into the page's focused field, as one frame each at most
// MAX_INSERT_TEXT bytes, split on a character boundary.
export function textFrames(meta, text) {
  const out = [];
  let chunk = "";
  let bytes = 0;
  // BY CODE POINT, so no frame ends between a surrogate pair's halves, which would send
  // text that is not UTF-8.
  for (const ch of text) {
    const n = encoder.encode(ch).length;
    if (bytes + n > MAX_INSERT_TEXT) {
      out.push(encodeFrame(KIND.text, { page: meta.page, doc: meta.doc, text: chunk }));
      chunk = "";
      bytes = 0;
    }
    chunk += ch;
    bytes += n;
  }
  if (chunk !== "") {
    out.push(encodeFrame(KIND.text, { page: meta.page, doc: meta.doc, text: chunk }));
  }
  return out;
}

// The keys a viewer sends as keys rather than text: what they are to CDP. Enter carries
// its text, so a form submits as it does from a keyboard.
const KEYS = Object.freeze({
  Backspace: { code: "Backspace", keyCode: 8 },
  Tab: { code: "Tab", keyCode: 9 },
  Enter: { code: "Enter", keyCode: 13, text: "\r" },
  Escape: { code: "Escape", keyCode: 27 },
  PageUp: { code: "PageUp", keyCode: 33 },
  PageDown: { code: "PageDown", keyCode: 34 },
  End: { code: "End", keyCode: 35 },
  Home: { code: "Home", keyCode: 36 },
  ArrowLeft: { code: "ArrowLeft", keyCode: 37 },
  ArrowUp: { code: "ArrowUp", keyCode: 38 },
  ArrowRight: { code: "ArrowRight", keyCode: 39 },
  ArrowDown: { code: "ArrowDown", keyCode: 40 },
  Delete: { code: "Delete", keyCode: 46 },
});

// keyPress is a named key pressed and let go, as two frames, or null for a key the
// viewer does not send as a key.
export function keyPress(meta, key, mods = 0) {
  const k = KEYS[key];
  if (!k) {
    return null;
  }
  const base = { page: meta.page, doc: meta.doc, key, code: k.code, key_code: k.keyCode, location: 0, modifiers: mods };
  // A KEY THAT TYPES (Enter) TYPES WITH SHIFT TOO, as a form submits on Shift+Enter; with
  // any other modifier it is the key alone.
  const down = k.text && (mods & ~8) === 0 ? { ...base, type: "down", text: k.text } : { ...base, type: "raw" };
  return [encodeFrame(KIND.key, down), encodeFrame(KIND.key, { ...base, type: "up" })];
}

// keyFromEvent is a desktop keyboard's key as the frames it becomes: a named key as a
// key; a character typed with Control or Meta (a shortcut, select-all or copy) as the
// key itself, by its code; and a plain character as text, which is what insertText
// types. null is a key nothing is sent for, and paste is the paste event's, not a key's.
export function keyFromEvent(meta, ev) {
  if (ev.isComposing) {
    return null;
  }
  const mods = modifiers(ev);
  if (KEYS[ev.key]) {
    return keyPress(meta, ev.key, mods);
  }
  if (typeof ev.key !== "string" || [...ev.key].length !== 1) {
    return null;
  }
  // ALTGR TYPES A CHARACTER: by the AltGraph state where the browser reports it, and
  // otherwise, Control and Alt together making a character that is no letter of any
  // script (@, €, {): a Control-Alt shortcut is of a letter, whatever the layout.
  const altGr = (typeof ev.getModifierState === "function" && ev.getModifierState("AltGraph")) ||
    (ev.ctrlKey && ev.altKey && !ev.metaKey && !/\p{L}/u.test(ev.key));
  if (altGr) {
    return textFrames(meta, ev.key);
  }
  if (ev.ctrlKey || ev.metaKey) {
    // PASTE IS THE PASTE EVENT'S, as the browser decides it: Control or Meta and the key
    // that types v (Dvorak's and Workman's v sit elsewhere), or the key at V's place where
    // the layout types no Latin letter there (Cyrillic); never with Alt, a shortcut.
    if (!ev.altKey && (ev.key.toLowerCase() === "v" || (ev.code === "KeyV" && !/^[a-z]$/i.test(ev.key)))) {
      return null;
    }
    // THE VIRTUAL KEY OF THE LETTER THE LAYOUT TYPES, as a page's shortcut reads keyCode
    // (Dvorak's c sits on KeyV and is c); a key that types no Latin letter goes by its place.
    const keyCode = /^[a-z]$/i.test(ev.key) ? ev.key.toUpperCase().charCodeAt(0)
      : /^Key[A-Z]$/.test(ev.code || "") ? ev.code.charCodeAt(3) : 0;
    if (keyCode === 0 || ev.key.length > MAX_KEY_TEXT) {
      return null;
    }
    const base = { page: meta.page, doc: meta.doc, key: ev.key, code: ev.code, key_code: keyCode, location: 0,
      modifiers: mods };
    return [encodeFrame(KIND.key, { ...base, type: "raw" }), encodeFrame(KIND.key, { ...base, type: "up" })];
  }
  return textFrames(meta, ev.key);
}

// The input types the mirrored field takes as they are: the rest of the page's types
// are text to type (a date typed as the page reads it), or nothing typed at all (a
// checkbox, a button, a file).
const MIRRORED_TYPES = new Set(["text", "password", "email", "tel", "url", "search"]);
const TYPED_AS_TEXT = new Set(["date", "datetime-local", "month", "time", "week"]);

// mirrorFor is the native field a viewer shows for the page's focused field (#1026):
// its element and type, inputmode and autocomplete (each already held by the engine to
// a closed vocabulary), and the words that label it; null when nothing typed is focused.
// INPUT_MODES and AUTOFILL are the inputmode values and autocomplete tokens a mirrored
// field takes, the engine's own vocabulary held again here, since the engine runs in the
// guest; webauthn is not among them, as no passkey belongs to the control plane's origin.
const INPUT_MODES = new Set(["none", "text", "decimal", "numeric", "tel", "search", "email", "url"]);
const AUTOFILL = new Set(["on", "off", "shipping", "billing", "home", "work", "mobile", "fax", "pager",
  "name", "honorific-prefix", "given-name", "additional-name", "family-name", "honorific-suffix",
  "nickname", "username", "new-password", "current-password", "one-time-code", "organization-title",
  "organization", "street-address", "address-line1", "address-line2", "address-line3",
  "address-level4", "address-level3", "address-level2", "address-level1", "country", "country-name",
  "postal-code", "cc-name", "cc-given-name", "cc-additional-name", "cc-family-name", "cc-number",
  "cc-exp", "cc-exp-month", "cc-exp-year", "cc-csc", "cc-type", "transaction-currency",
  "transaction-amount", "language", "bday", "bday-day", "bday-month", "bday-year", "sex", "url",
  "photo", "tel", "tel-country-code", "tel-national", "tel-area-code", "tel-local", "tel-local-prefix",
  "tel-local-suffix", "tel-extension", "email", "impp"]);

export function mirrorFor(focus) {
  if (!focus || typeof focus.tag !== "string") {
    return null;
  }
  const inputmode = typeof focus.inputmode === "string" && INPUT_MODES.has(focus.inputmode) ? focus.inputmode : "";
  const autocomplete = typeof focus.autocomplete === "string" && focus.autocomplete.length <= 512
    ? focus.autocomplete.split(" ").filter((t) => AUTOFILL.has(t)).join(" ") : "";
  if (focus.tag === "textarea" || focus.tag === "contenteditable") {
    return { element: "textarea", type: "", inputmode, autocomplete, label: "Type into the page's text area" };
  }
  if (focus.tag !== "input") {
    return null;
  }
  let type = focus.type || "text";
  let mode = inputmode;
  let label = "";
  if (type === "number") {
    // A NUMBER IS TYPED IN A TEXT FIELD WITH A NUMBER KEYBOARD: a native number field
    // empties any value that is not a number, the mirror's one character among them.
    type = "text";
    mode = inputmode || "decimal";
    label = "Type into the page's number field";
  } else if (TYPED_AS_TEXT.has(type)) {
    type = "text";
  } else if (!MIRRORED_TYPES.has(type)) {
    return null;
  }
  const words = {
    password: "Type the page's password",
    email: "Type into the page's email field",
    tel: "Type into the page's phone field",
    url: "Type into the page's address field",
    search: "Type into the page's search field",
  };
  return { element: "input", type, inputmode: mode, autocomplete,
    label: label || words[type] || "Type into the page's field" };
}

// SENTINEL is what the mirrored field holds while a person is not typing: one character
// a Backspace can take, since a phone's keyboard sends nothing for a Backspace in an
// empty field.
export const SENTINEL = "​";

// CLICK_GAP and CLICK_SLOP are how near in time (milliseconds) and place (CSS pixels)
// a press must be to the last one to count as its next click.
export const CLICK_GAP = 500;
export const CLICK_SLOP = 4;

// Clicks counts a press's clicks, one to three, as a platform counts a double or triple
// click: a press of the same button on the same document near in time and place to the
// last one counts on from it, any other press counts one, and reset (a press cancelled,
// a document left, input lost) starts again. A pointer event's own detail is always 0.
export class Clicks {
  constructor() {
    this.last = null;
  }

  press(button, x, y, now, doc) {
    const l = this.last;
    const same = !!l && !!doc && l.page === doc.page && l.doc === doc.doc;
    const count = same && l.button === button && now - l.at <= CLICK_GAP &&
      Math.abs(x - l.x) <= CLICK_SLOP && Math.abs(y - l.y) <= CLICK_SLOP ? (l.count % 3) + 1 : 1;
    this.last = { button, x, y, at: now, count, page: doc ? doc.page : "", doc: doc ? doc.doc : 0 };
    return count;
  }

  reset() {
    this.last = null;
  }
}

// COMMIT_WAIT is how long after a composition's end its trailing commit is waited for,
// in milliseconds, unless the person types a key first.
export const COMMIT_WAIT = 1000;

// withoutSentinel is value without the mirrored field's own character at either end.
function withoutSentinel(value) {
  if (value.startsWith(SENTINEL)) {
    return value.slice(SENTINEL.length);
  }
  return value.endsWith(SENTINEL) ? value.slice(0, -SENTINEL.length) : value;
}

// Mirror is the mirrored field's state machine: it is given the field's value after
// each input event and whether an IME composition is under way, and says what to send
// (text, or a Backspace) and what the field holds afterwards. Nothing typed stays in it.
export class Mirror {
  constructor() {
    this.composing = false;
    this.discarding = "";
    this.commit = "";
    this.endedAt = 0;
    this.discarded = false;
  }

  // compositionStart begins a composition: nothing is sent until it ends.
  compositionStart() {
    // A NEW COMPOSITION ends any wait for the last one's commit, and forgets it.
    this.endWait();
    this.composing = true;
  }

  // discard drops the composition under way when the field it was begun for changed: its
  // updates, its end and the one input that commits it after its end send nothing.
  discard() {
    this.discarding = "composing";
  }

  // settle ends the wait for a composition's trailing commit (the person typed a key of
  // their own), so the next thing typed is theirs.
  settle() {
    if (this.discarding === "ended") {
      this.endWait();
    }
  }

  // endWait ends the wait for a commit, and forgets what it was waiting for.
  endWait() {
    this.discarding = "";
    this.commit = "";
    this.endedAt = 0;
    this.discarded = false;
  }

  // settleAfter ends that wait once COMMIT_WAIT has passed since the composition ended, at
  // now: a timer armed for an earlier composition never ends a later one's.
  settleAfter(now) {
    if (this.discarding === "ended" && now - this.endedAt >= COMMIT_WAIT) {
      this.endWait();
    }
  }

  // compositionEnd ends one at now; the value is then read as any input's.
  compositionEnd(value, now = 0) {
    if (this.discarding) {
      this.composing = false;
      this.waitForCommit("", now, true);
      return { send: null, backspace: false, reset: true };
    }
    // A COMPOSITION THIS MIRROR NEVER SAW BEGIN (one begun for a field since changed) ends
    // with nothing sent, and the field reset.
    if (!this.composing) {
      return { send: null, backspace: false, reset: true };
    }
    this.composing = false;
    const step = this.input(value, false);
    // ONE SEND A COMPOSITION: the commit a browser may still write after its end (Safari's
    // order) is the same text again, and is dropped as a discarded one's is.
    this.waitForCommit(step.send || "", now, false);
    return step;
  }

  // waitForCommit drops the one edit after a composition's end that is its commit, until
  // the person's next key or COMMIT_WAIT: for a composition sent, an edit repeating what
  // it sent; for one discarded (whose text the field never kept), the first edit at all.
  waitForCommit(text, now, discarded) {
    this.discarding = "ended";
    this.commit = text;
    this.endedAt = now;
    this.discarded = discarded;
  }

  // repeatsCommit says an edit carrying text is a composition's trailing commit, which is
  // dropped; any other ends the wait for one. While a discarded composition runs, every
  // edit is its own.
  repeatsCommit(text) {
    if (this.discarding === "composing") {
      return true;
    }
    if (this.discarding === "ended") {
      // AN EDIT THAT INSERTS NO TEXT (a paste, a deletion: text null) is the person's on
      // every path, after a composition sent or discarded alike.
      const repeat = typeof text === "string" && (this.discarded || text === this.commit);
      this.endWait();
      return repeat;
    }
    return false;
  }

  // input is the field's value after an input event. While a composition runs, the
  // field keeps what the keyboard is composing and nothing is sent.
  input(value, isComposing, inputType = "") {
    // WHAT A DISCARDED COMPOSITION STILL WRITES is dropped while it runs; after a
    // composition's end, the one input repeating what it composed is dropped, and any other
    // is the person's.
    if (this.discarding === "composing" || (this.discarding === "ended" && isComposing)) {
      return { send: null, backspace: false, reset: true };
    }
    // THE FIELD HOLDING ITS OWN CHARACTER ALONE says nothing yet; the wait goes on. An edit
    // a browser names as a paste or a replacement is the person's, and ends the wait.
    if (this.discarding === "ended" && value !== SENTINEL) {
      const named = inputType !== "" && !/^insert(Text|CompositionText|FromComposition)$/.test(inputType);
      if (named) {
        this.endWait();
      } else if (this.repeatsCommit(withoutSentinel(value))) {
        return { send: null, backspace: false, reset: true };
      }
    }
    if (this.composing || isComposing) {
      return { send: null, backspace: false, reset: false };
    }
    if (value === SENTINEL) {
      return { send: null, backspace: false, reset: false };
    }
    if (value === "") {
      return { send: null, backspace: true, reset: true };
    }
    // ONLY THE FIELD'S OWN CHARACTER IS DROPPED: what was typed or pasted went in before
    // it or after it, wherever the caret was, so it is at one end; one pasted is the
    // person's.
    let text = value;
    if (text.startsWith(SENTINEL)) {
      text = text.slice(SENTINEL.length);
    } else if (text.endsWith(SENTINEL)) {
      text = text.slice(0, -SENTINEL.length);
    }
    return { send: text === "" ? null : text, backspace: false, reset: true };
  }
}

// pinchZoom is the picture's zoom during a pinch: from start, the zoom when it began,
// with the picture's untransformed centre, the fingers' middle and their distance then,
// to their middle and distance now, keeping the point that was under the middle under it.
// The picture is scaled about its centre, at least once and at most four times.
export function pinchZoom(start, centre, mid0, dist0, mid, dist) {
  const scale = Math.max(1, Math.min(4, start.scale * (dist / dist0)));
  const k = scale / start.scale;
  return {
    scale,
    x: mid.x - centre.x - k * (mid0.x - centre.x - start.x),
    y: mid.y - centre.y - k * (mid0.y - centre.y - start.y),
  };
}

// Arm is the mirrored field's authority (#1026, ADR-050): a person's tap arms it for one
// page and document, WAITING until the page names the field the tap focused, then
// CONFIRMED for that field's kind (what the platform would offer to fill in it). The
// page's focus leaving every field ends a confirmed arm, and so does its focus moving to
// a field of another kind once the tap's own time has passed (a report a moment stale may
// name the field before); a waiting arm no field takes ends at its time. So a page can
// never raise a field, a password's or an address's, but under the person's own tap on
// it. Each method takes the time, so a test steers the clock.
export class Arm {
  constructor(wait) {
    this.wait = wait;
    this.state = null;
  }

  // tap arms it for doc ({page, doc}) at now. current is the kind of the field the page
  // already has in focus, or "": the page reports its focus only when it changes, so a
  // tap on a field already focused (an autofocused one, or the field tapped again) brings
  // no report, and is confirmed for that field at once; a tap that moves the focus is
  // still answered within the tap's own time.
  tap(doc, now, current = "") {
    this.state = { page: doc.page, doc: doc.doc, at: now, phase: current ? "confirmed" : "waiting", kind: current };
  }

  // holds says it is armed for doc.
  holds(doc) {
    return !!this.state && !!doc && this.state.page === doc.page && this.state.doc === doc.doc;
  }

  // focus is the page's report of the field it has in focus, by its kind ("" for none),
  // on doc at now: "show" to mirror it, "end" to end the arm, or "" for nothing.
  focus(kind, doc, now) {
    const s = this.state;
    if (!s || !this.holds(doc)) {
      return "";
    }
    // A WAITING ARM PAST ITS TIME is over, whether or not its timer has run yet.
    if (s.phase === "waiting" && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    if (kind === "") {
      if (s.phase === "confirmed") {
        this.state = null;
        return "end";
      }
      return "";
    }
    if (s.phase === "confirmed" && kind !== s.kind && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    s.phase = "confirmed";
    s.kind = kind;
    return "show";
  }

  // expire ends a waiting arm whose time has passed at now: "end", or "".
  expire(now) {
    const s = this.state;
    if (s && s.phase === "waiting" && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    return "";
  }

  end() {
    this.state = null;
  }
}

// kindOf is a mirrored field's kind: what the platform would offer to fill in it.
export function kindOf(want) {
  return want ? `${want.element}:${want.type}:${want.autocomplete}` : "";
}

// OPEN is the one message a framed viewer takes its token from.
export const OPEN = "billet.live-view.open";

// openFromPort is the token a message on the viewer's own port carries, or null: only
// the party the port was given to (whoever framed this document when it said ready) can
// send on it, and only the first token is taken.
export function openFromPort(ev, taken) {
  const d = ev && ev.data;
  if (taken || !d || d.type !== OPEN || !validToken(d.token)) {
    return null;
  }
  return d.token;
}

// How a view ended, in words a person reads, from the close the edge sent (#1022's
// codes) or none.
export function endedWords(code, opened) {
  switch (code) {
    case 4401:
      return { why: "revoked", words: "This view's access has ended." };
    case 4409:
      return { why: "session-ended", words: "The browser session has ended." };
    case 4502:
      return { why: "engine-lost", words: "The connection to the browser was lost." };
    case 1001:
      return { why: "restarting", words: "The service is restarting. Try again in a moment." };
    case 1000:
      return { why: "closed", words: "The view has closed." };
    default:
      return opened
        ? { why: "lost", words: "The connection was lost." }
        : { why: "unavailable", words: "This view could not be opened. Its link may have expired or been used up." };
  }
}

// sessionFromPath is the session a viewer page's path names, or null.
export function sessionFromPath(path) {
  const m = /^\/browser\/sessions\/([0-9a-f]{32})\/live$/.exec(path);
  return m ? m[1] : null;
}

// viewSocketURL is the session's view, a WebSocket on the page's own origin.
export function viewSocketURL(location, session) {
  const scheme = location.protocol === "https:" ? "wss:" : "ws:";
  return `${scheme}//${location.host}/api/v1/browser/sessions/${session}/view`;
}

// validToken says token is a whole live-view token: its prefix and 43 characters of
// the URL-safe alphabet, which the edge alone judges.
export function validToken(token) {
  return typeof token === "string" && /^blv_[A-Za-z0-9_-]{43}$/.test(token);
}
