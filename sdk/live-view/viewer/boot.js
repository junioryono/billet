// The viewer page's start (#1026, ADR-050): it takes the live view's token once, from
// the one party allowed to give it, and never from its URL.
//
// Framed (billet's SDK on an application's page, one of the embed origins the edge's
// frame-ancestors names), it sends its parent a port of its own with ready, and takes
// the token only on that port (core.js's openFromPort), answering on it alone: a port
// belongs to one document, so a token sent for a document since replaced reaches
// nothing. Not framed (a mobile
// app's WebView), it defines billetLiveViewOpen, which the app calls by injecting
// script: a window that merely opened this page cannot call it, being of another origin,
// so nothing rests on what a WebView reports as a message's source. The token goes into
// the WebSocket's subprotocols and is dropped.

import { openFromPort, sessionFromPath, validToken, viewSocketURL } from "./core.js";
import { LiveView } from "./view.js";

const PREFIX = "billet.live-view.";

const framed = window.parent !== window;
let started = false;
let reply = () => {};

const view = new LiveView(document.body, (type, detail) => reply({ ...detail, type: PREFIX + type }));

function start(token) {
  if (started) {
    return;
  }
  started = true;
  const session = sessionFromPath(location.pathname);
  if (!session || !validToken(token)) {
    view.end(0);
    return;
  }
  view.open(viewSocketURL(location, session), token);
}

if (framed) {
  const channel = new MessageChannel();
  channel.port1.onmessage = (ev) => {
    const token = openFromPort(ev, started);
    if (token === null) {
      return;
    }
    reply = (msg) => channel.port1.postMessage(msg);
    start(token);
  };
  // READY SAYS NOTHING BUT THAT THE PAGE LOADED, so it may go to whoever framed it, with
  // the port only this document listens on.
  window.parent.postMessage({ type: PREFIX + "ready" }, "*", [channel.port2]);
} else {
  const native = window.ReactNativeWebView;
  if (native && typeof native.postMessage === "function") {
    reply = (msg) => native.postMessage(JSON.stringify(msg));
  }
  Object.defineProperty(window, "billetLiveViewOpen", {
    value: (token) => start(token),
    writable: false,
    configurable: false,
  });
  reply({ type: PREFIX + "ready" });
}
