// The live view on a page (#1026, ADR-050): one session's screencast drawn on a canvas,
// and, for a viewer holding input, its pointer, touch, keys and text sent back. On a
// phone a tap focuses a native field mirroring the page's own (its type, inputmode and
// autocomplete), so the platform's keyboard, paste and password manager work; what is
// typed is sent with insertText and the field cleared. Two fingers zoom and pan here,
// never on the page. Nothing typed or shown is logged or stored.

import {
  KIND,
  Mirror,
  SENTINEL,
  SUBPROTOCOL,
  TOKEN_PROTOCOL,
  decodeFrame,
  decodeScreen,
  endedWords,
  keyFromEvent,
  keyPress,
  buttonName,
  mirrorFor,
  pointerFrame,
  readJSON,
  textFrames,
  toPage,
  touchFrame,
  encodeFrame,
} from "./core.js";

// How long after a tap the mirrored field waits for the page to say a field is focused
// before it lets the keyboard go: the engine reads the focus four times a second.
const FOCUS_WAIT = 900;

// The zoom a person may pinch to.
const MAX_ZOOM = 4;

// LiveView draws the view into root's elements and speaks to the view's WebSocket.
// emit tells whoever embeds the page what happened, never what was shown or typed.
export class LiveView {
  constructor(root, emit) {
    this.root = root;
    this.emit = emit;
    this.stage = root.querySelector("#stage");
    this.surface = root.querySelector("#surface");
    this.canvas = root.querySelector("#screen");
    this.ctx = this.canvas.getContext("2d");
    this.status = root.querySelector("#status");
    this.pagesSelect = root.querySelector("#pages");
    this.keyboard = root.querySelector("#keyboard");
    this.mirrorWrap = root.querySelector("#mirror");
    this.endedBox = root.querySelector("#ended");
    this.meta = null;
    this.held = false;
    this.mirror = new Mirror();
    this.field = null;
    this.focus = null;
    this.focusTimer = 0;
    this.drawing = false;
    this.pending = null;
    this.opened = false;
    this.over = false;
    this.zoom = { scale: 1, x: 0, y: 0 };
    this.gesture = null;
    this.remoteTouch = null;
    this.say("Connecting…");
  }

  // open connects with token, which is offered once in the WebSocket's subprotocols and
  // never kept: the caller's copy is its own to drop.
  open(url, token) {
    let ws;
    try {
      ws = new WebSocket(url, [SUBPROTOCOL, TOKEN_PROTOCOL + token]);
    } catch {
      this.end(0);
      return;
    }
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    ws.addEventListener("open", () => {
      this.opened = true;
      this.say("Waiting for the page…");
      this.emit("connected", {});
    });
    ws.addEventListener("message", (ev) => this.onMessage(ev.data));
    ws.addEventListener("close", (ev) => this.end(ev.code));
    this.listen();
  }

  send(frame) {
    if (frame && this.ws && this.ws.readyState === WebSocket.OPEN && this.held && !this.over) {
      this.ws.send(frame);
    }
  }

  sendAll(frames) {
    for (const f of frames || []) {
      this.send(f);
    }
  }

  say(words) {
    this.status.textContent = words;
  }

  onMessage(data) {
    if (!(data instanceof ArrayBuffer)) {
      return;
    }
    const frame = decodeFrame(data);
    if (!frame) {
      return;
    }
    switch (frame.kind) {
      case KIND.frame: {
        const screen = decodeScreen(frame.payload);
        if (screen) {
          this.draw(screen);
        }
        break;
      }
      case KIND.focus:
        this.onFocus(readJSON(frame.payload));
        break;
      case KIND.pages:
        this.onPages(readJSON(frame.payload));
        break;
      case KIND.input: {
        const v = readJSON(frame.payload);
        this.held = !!(v && v.held === true);
        this.root.classList.toggle("held", this.held);
        this.emit("input", { held: this.held });
        if (!this.held) {
          this.hideMirror();
        }
        break;
      }
      case KIND.ended:
        this.endEngine("session-ended", "The browser session has ended.");
        break;
      case KIND.refused:
        this.endEngine("refused", "Too many people are watching this session.");
        break;
    }
  }

  // draw shows the newest frame: one decode at a time, and a frame that arrives while
  // one is decoded replaces any waiting.
  draw(screen) {
    if (this.drawing) {
      this.pending = screen;
      return;
    }
    this.drawing = true;
    createImageBitmap(new Blob([screen.jpeg], { type: "image/jpeg" }))
      .then((bitmap) => {
        if (this.canvas.width !== bitmap.width || this.canvas.height !== bitmap.height) {
          this.canvas.width = bitmap.width;
          this.canvas.height = bitmap.height;
          this.fit();
        }
        this.ctx.drawImage(bitmap, 0, 0);
        bitmap.close();
        this.meta = screen.meta;
        this.root.classList.add("showing");
        this.say(this.held ? "" : "Watching");
      })
      .catch(() => {})
      .finally(() => {
        this.drawing = false;
        const next = this.pending;
        this.pending = null;
        if (next) {
          this.draw(next);
        }
      });
  }

  // fit sizes the canvas to the stage, keeping the page's proportions.
  fit() {
    const box = this.stage.getBoundingClientRect();
    if (!this.canvas.width || !box.width || !box.height) {
      return;
    }
    const scale = Math.min(box.width / this.canvas.width, box.height / this.canvas.height);
    this.canvas.style.width = `${Math.floor(this.canvas.width * scale)}px`;
    this.canvas.style.height = `${Math.floor(this.canvas.height * scale)}px`;
    this.applyZoom();
  }

  onPages(v) {
    const select = this.pagesSelect;
    select.replaceChildren();
    const pages = v && Array.isArray(v.pages) ? v.pages : [];
    for (const p of pages) {
      if (!p || typeof p.id !== "string") {
        continue;
      }
      const opt = document.createElement("option");
      opt.value = p.id;
      // THE GUEST'S TEXT, as text: never markup on this origin.
      opt.textContent = String(p.title || p.url || "Untitled page").slice(0, 200);
      opt.selected = p.watched === true;
      select.append(opt);
    }
    this.root.classList.toggle("tabs", pages.length > 1);
  }

  onFocus(v) {
    this.focus = mirrorFor(v);
    if (this.focus && this.held) {
      clearTimeout(this.focusTimer);
      this.showMirror(this.focus);
    } else if (!this.focus) {
      this.root.classList.remove("typing");
      if (this.field && document.activeElement !== this.field) {
        this.hideMirror();
      }
    }
  }

  // showMirror makes the native field match the page's focused one. It is focused only
  // in a person's own gesture (a tap, the keyboard button), which is what a phone shows
  // its keyboard for.
  showMirror(want) {
    if (this.field && this.field.dataset.element === want.element) {
      // CHANGED IN PLACE, so a field a person is typing into keeps the keyboard.
      this.shape(this.field, want);
    } else {
      this.makeField(want);
    }
    this.mirrorWrap.querySelector("label").textContent = want.label;
    this.root.classList.add("typing");
  }

  // shape gives field the page's field's type, inputmode and autocomplete.
  shape(field, want) {
    if (want.element === "input" && field.type !== want.type) {
      field.type = want.type;
    }
    if (want.inputmode) {
      field.setAttribute("inputmode", want.inputmode);
    } else {
      field.removeAttribute("inputmode");
    }
    field.setAttribute("autocomplete", want.autocomplete || "off");
  }

  makeField(want) {
    const old = this.field;
    const field = document.createElement(want.element);
    field.id = "mirror-field";
    field.dataset.element = want.element;
    this.shape(field, want);
    // NOTHING IS KEPT TO CORRECT: the field holds one character between keystrokes.
    field.setAttribute("autocapitalize", "none");
    field.setAttribute("autocorrect", "off");
    field.setAttribute("spellcheck", "false");
    field.setAttribute("enterkeyhint", want.element === "textarea" ? "enter" : "go");
    field.value = SENTINEL;
    field.addEventListener("compositionstart", () => this.mirror.compositionStart());
    field.addEventListener("compositionend", () => this.act(this.mirror.compositionEnd(field.value)));
    field.addEventListener("input", (ev) => this.act(this.mirror.input(field.value, ev.isComposing)));
    field.addEventListener("keydown", (ev) => this.mirrorKey(ev));
    field.addEventListener("focus", () => this.caretEnd());
    if (old && old.parentNode) {
      const focused = document.activeElement === old;
      old.replaceWith(field);
      if (focused) {
        field.focus({ preventScroll: true });
      }
    } else {
      this.mirrorWrap.append(field);
    }
    this.field = field;
    return field;
  }

  caretEnd() {
    const f = this.field;
    try {
      f.setSelectionRange(f.value.length, f.value.length);
    } catch {
      // A field of a type without a selection (email, number) keeps its caret.
    }
  }

  // act sends what the mirror said and clears the field.
  act(step) {
    if (!this.meta) {
      return;
    }
    if (step.backspace) {
      this.sendAll(keyPress(this.meta, "Backspace"));
    }
    if (step.send) {
      this.sendAll(textFrames(this.meta, step.send));
    }
    if (step.reset && this.field) {
      this.field.value = SENTINEL;
      this.caretEnd();
    }
  }

  // mirrorKey sends the keys a field does not type: Enter, Tab and the arrows.
  mirrorKey(ev) {
    if (ev.isComposing || !this.meta) {
      return;
    }
    if (ev.key === "Enter" && this.field.dataset.element === "input" ||
        ["Tab", "ArrowUp", "ArrowDown", "Escape"].includes(ev.key)) {
      ev.preventDefault();
      this.sendAll(keyPress(this.meta, ev.key));
    } else if (ev.key === "Enter") {
      ev.preventDefault();
      this.sendAll(textFrames(this.meta, "\n"));
    }
  }

  hideMirror() {
    this.root.classList.remove("typing");
    if (this.field && document.activeElement === this.field) {
      this.field.blur();
    }
  }

  // focusMirror is called in a person's gesture: the keyboard comes up now, and goes
  // again if the page says no field took the focus.
  focusMirror() {
    if (!this.held) {
      return;
    }
    const want = this.focus || mirrorFor({ tag: "input", type: "text" });
    const field = this.field || this.makeField(want);
    // SHOWN BEFORE IT IS FOCUSED: a hidden field takes no focus, and the page's word on
    // which field it focused comes only after the tap that must raise the keyboard.
    if (!this.focus) {
      this.mirrorWrap.querySelector("label").textContent = want.label;
    }
    this.root.classList.add("typing");
    field.focus({ preventScroll: true });
    clearTimeout(this.focusTimer);
    this.focusTimer = setTimeout(() => {
      if (!this.focus) {
        this.hideMirror();
      }
    }, FOCUS_WAIT);
  }

  listen() {
    const s = this.surface;
    s.addEventListener("pointerdown", (ev) => this.onPointer(ev, "down"));
    s.addEventListener("pointermove", (ev) => this.onPointer(ev, "move"));
    s.addEventListener("pointerup", (ev) => this.onPointer(ev, "up"));
    s.addEventListener("wheel", (ev) => this.onWheel(ev), { passive: false });
    s.addEventListener("contextmenu", (ev) => ev.preventDefault());
    s.addEventListener("touchstart", (ev) => this.onTouch(ev, "start"), { passive: false });
    s.addEventListener("touchmove", (ev) => this.onTouch(ev, "move"), { passive: false });
    s.addEventListener("touchend", (ev) => this.onTouch(ev, "end"), { passive: false });
    s.addEventListener("touchcancel", (ev) => this.onTouch(ev, "cancel"), { passive: false });
    this.root.addEventListener("keydown", (ev) => this.onKey(ev));
    this.root.addEventListener("paste", (ev) => this.onPaste(ev));
    this.keyboard.addEventListener("click", () => this.focusMirror());
    this.pagesSelect.addEventListener("change", () => {
      this.send(encodeFrame(KIND.select, { id: this.pagesSelect.value }));
    });
    window.addEventListener("resize", () => this.fit());
    if (window.visualViewport) {
      window.visualViewport.addEventListener("resize", () => this.fit());
    }
  }

  // onPointer carries a mouse or a pen; a finger is onTouch's.
  onPointer(ev, type) {
    if (ev.pointerType === "touch" || !this.meta || !this.held) {
      return;
    }
    const at = toPage(this.meta, this.canvas.getBoundingClientRect(), ev.clientX, ev.clientY);
    if (!at) {
      return;
    }
    if (type === "down") {
      this.surface.focus({ preventScroll: true });
      this.surface.setPointerCapture(ev.pointerId);
    }
    ev.preventDefault();
    const button = type === "move" ? "none" : buttonName(ev.button);
    const clicks = type === "move" ? 0 : Math.max(1, Math.min(3, ev.detail || 1));
    this.send(pointerFrame(this.meta, type, at, ev, { button, clicks }));
  }

  onWheel(ev) {
    if (!this.meta || !this.held) {
      return;
    }
    const at = toPage(this.meta, this.canvas.getBoundingClientRect(), ev.clientX, ev.clientY);
    if (!at) {
      return;
    }
    ev.preventDefault();
    const unit = ev.deltaMode === 1 ? 16 : ev.deltaMode === 2 ? 400 : 1;
    const clamp = (v) => Math.max(-10000, Math.min(10000, v * unit));
    this.send(pointerFrame(this.meta, "wheel", at, ev, { dx: clamp(ev.deltaX), dy: clamp(ev.deltaY) }));
  }

  // onTouch sends one finger to the page as touches; a second finger takes the gesture
  // here, as a zoom and a pan of the picture, and cancels the page's touch.
  onTouch(ev, type) {
    ev.preventDefault();
    const touches = [...ev.touches];
    if (touches.length >= 2 || this.gesture) {
      if (this.remoteTouch && this.meta) {
        this.send(touchFrame(this.meta, "cancel", []));
        this.remoteTouch = null;
      }
      this.localGesture(touches);
      return;
    }
    if (!this.meta || !this.held) {
      return;
    }
    const rect = this.canvas.getBoundingClientRect();
    if (type === "start" || type === "move") {
      const points = [];
      for (const t of touches) {
        const at = toPage(this.meta, rect, t.clientX, t.clientY);
        if (at) {
          points.push({ x: at.x, y: at.y, id: t.identifier & 0xfffff });
        }
      }
      if (points.length === 0) {
        return;
      }
      if (type === "start") {
        this.remoteTouch = { at: Date.now(), x: touches[0].clientX, y: touches[0].clientY };
      }
      this.send(touchFrame(this.meta, type, points));
      return;
    }
    if (this.remoteTouch) {
      const tap = this.remoteTouch;
      this.remoteTouch = null;
      this.send(touchFrame(this.meta, type, []));
      const t = ev.changedTouches[0];
      // A TAP IS A PERSON'S GESTURE: the keyboard comes up in it, or never.
      if (type === "end" && t && Date.now() - tap.at < 600 && Math.hypot(t.clientX - tap.x, t.clientY - tap.y) < 12) {
        this.focusMirror();
      }
    }
  }

  localGesture(touches) {
    if (touches.length < 2) {
      this.gesture = touches.length === 0 ? null : this.gesture;
      return;
    }
    const [a, b] = touches;
    const mid = { x: (a.clientX + b.clientX) / 2, y: (a.clientY + b.clientY) / 2 };
    const dist = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1;
    if (!this.gesture) {
      this.gesture = { dist, mid, start: { ...this.zoom } };
      return;
    }
    const g = this.gesture;
    const scale = Math.max(1, Math.min(MAX_ZOOM, g.start.scale * (dist / g.dist)));
    this.zoom = { scale, x: g.start.x + (mid.x - g.mid.x), y: g.start.y + (mid.y - g.mid.y) };
    this.applyZoom();
  }

  // applyZoom moves the picture, held so it never leaves the stage; at a scale of one it
  // sits where it was fitted.
  applyZoom() {
    const z = this.zoom;
    if (z.scale <= 1) {
      z.scale = 1;
      z.x = 0;
      z.y = 0;
    }
    const w = this.canvas.clientWidth;
    const h = this.canvas.clientHeight;
    const maxX = (w * (z.scale - 1)) / 2;
    const maxY = (h * (z.scale - 1)) / 2;
    z.x = Math.max(-maxX, Math.min(maxX, z.x));
    z.y = Math.max(-maxY, Math.min(maxY, z.y));
    this.surface.style.transform = `translate(${z.x}px, ${z.y}px) scale(${z.scale})`;
  }

  // onKey is a desktop keyboard on the picture; the mirrored field handles its own.
  onKey(ev) {
    if (!this.meta || !this.held || ev.target === this.field || ev.target === this.pagesSelect) {
      return;
    }
    const frames = keyFromEvent(this.meta, ev);
    if (frames) {
      ev.preventDefault();
      this.sendAll(frames);
    }
  }

  // onPaste types what was pasted, as text; the mirrored field's paste is its input's.
  onPaste(ev) {
    if (!this.meta || !this.held || ev.target === this.field) {
      return;
    }
    const text = ev.clipboardData ? ev.clipboardData.getData("text/plain") : "";
    ev.preventDefault();
    if (text) {
      this.sendAll(textFrames(this.meta, text));
    }
  }

  endEngine(why, words) {
    this.finish(why, words, 0);
  }

  end(code) {
    const { why, words } = endedWords(code, this.opened);
    this.finish(why, words, code);
  }

  // finish shows why the view ended, once, and tells the embedder: the first reason
  // stands, so the close that follows an engine's own end does not replace it.
  finish(why, words, code) {
    if (this.over) {
      return;
    }
    this.over = true;
    this.held = false;
    this.hideMirror();
    this.root.classList.remove("held", "typing");
    this.root.classList.add("over");
    this.endedBox.querySelector("p").textContent = words;
    this.say("");
    this.emit("ended", { why, code });
    if (this.ws && this.ws.readyState <= WebSocket.OPEN) {
      try {
        this.ws.close(1000);
      } catch {
        // Closed already.
      }
    }
  }
}
