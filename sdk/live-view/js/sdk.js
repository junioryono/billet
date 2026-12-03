// billet's live view SDK (#1026, ADR-050): shows one browser session's live view on an
// application's own page, in a frame of the viewer page billet's edge serves, and hands
// that frame the session's live-view token. A classic script with no dependencies:
//
//   <script src="https://<edge>/browser/live-view/sdk.js"></script>
//   const view = BilletLiveView.mount(element, {viewerUrl, token, onEvent});
//
// viewerUrl and token are what POST /api/v1/browser/sessions/<id>/live-view answered the
// application's backend (viewer_url, token). The token is posted to the frame once,
// addressed to the viewer's origin alone and only after the frame said it is ready, and
// is dropped; it never goes in a URL. The page embedding the frame must be one of the
// application's embed origins, or the edge's frame-ancestors refuses it.
//
// onEvent is called with {type, ...}: "connected"; "input" with held (whether this
// viewer holds input); "ended" with why (revoked, session-ended, engine-lost,
// restarting, closed, ended, lost, unavailable, refused) and code, the close code or 0.
// A frame that has not said it is ready within readyTimeout milliseconds (default
// 20000: the page refused to be framed here, or did not load) ends as unavailable, and
// its token is dropped. Nothing the page shows or a person types is told to it.
(function (root) {
  "use strict";

  var PREFIX = "billet.live-view.";
  var TOKEN = /^blv_[A-Za-z0-9_-]{43}$/;
  var VIEWER = /^\/browser\/sessions\/[0-9a-f]{32}\/live$/;
  // LOOPBACK is a host on this machine alone, as billet's configuration takes one for
  // plain http: localhost, any 127.0.0.0/8 address, or [::1].
  var LOOPBACK = /^(localhost|127\.\d{1,3}\.\d{1,3}\.\d{1,3}|\[::1\])$/;
  // EDGE is the origin of the billet edge that served this file, written into it by the
  // edge as it serves it (the line below is replaced whole), so however the file is
  // loaded (a script element, a module, a shadow tree, a bundle of what the edge served)
  // a token is posted to that edge's viewer alone, whatever viewerUrl an embedding page
  // was given. A copy of the repository's file names none, and is held only to
  // viewerUrl's shape.
  var EDGE = "";
  var SERVED = EDGE === "" ? null : EDGE;

  // now is the clock deadlines are kept on: monotonic where the page has one.
  function now() {
    var perf = root.performance;
    return perf && typeof perf.now === "function" ? perf.now() : Date.now();
  }

  function mount(container, options) {
    var opts = options || {};
    var url;
    try {
      url = new URL(opts.viewerUrl);
    } catch (e) {
      throw new Error("BilletLiveView: viewerUrl is not a URL");
    }
    // HTTPS, OR PLAIN HTTP ON THIS MACHINE ALONE: a token is never handed to a page
    // fetched with no transport security across a network.
    var secure = url.protocol === "https:" || (url.protocol === "http:" && LOOPBACK.test(url.hostname));
    if (!secure || !VIEWER.test(url.pathname) || url.search || url.hash || url.username || url.password) {
      throw new Error("BilletLiveView: viewerUrl is not a session's viewer page (viewer_url, as billet answered it)");
    }
    if (SERVED !== null && url.origin !== SERVED) {
      throw new Error("BilletLiveView: viewerUrl is not on the billet edge this script was loaded from");
    }
    if (typeof opts.token !== "string" || !TOKEN.test(opts.token)) {
      throw new Error("BilletLiveView: token is not a live view's token (token, as billet answered it)");
    }
    if (!container || typeof container.appendChild !== "function") {
      throw new Error("BilletLiveView: mount needs an element to put the view in");
    }

    var origin = url.origin;
    var token = opts.token;
    var onEvent = typeof opts.onEvent === "function" ? opts.onEvent : function () {};
    // THE DOCUMENT'S OWN METHODS, read through Document's prototype and never by name on
    // the document, where a page's markup can put an element of its own (<iframe
    // name="defaultView">).
    var doc = container.ownerDocument;
    var proto = root.Document && root.Document.prototype;
    var frame = proto && typeof proto.createElement === "function" ? proto.createElement.call(doc, "iframe")
      : doc.createElement("iframe");
    frame.src = url.href;
    frame.title = typeof opts.title === "string" ? opts.title : "Live view of a browser session";
    frame.referrerPolicy = "no-referrer";
    frame.setAttribute("allow", "fullscreen");
    frame.style.border = "0";
    frame.style.width = "100%";
    frame.style.height = "100%";
    frame.style.display = "block";

    var view = proto && Object.getOwnPropertyDescriptor(proto, "defaultView");
    var win = view && typeof view.get === "function" ? view.get.call(doc) : doc.defaultView;
    var waitReady = typeof opts.readyTimeout === "number" && opts.readyTimeout > 0 ? opts.readyTimeout : 20000;
    var readyTimer = 0;
    var connectTimer = 0;
    var ended = false;
    var handed = false;
    var connected = false;
    // port is the viewer document's own, given with its ready: the token goes on it, and
    // everything the viewer says after comes on it, whether or not its frame is still in
    // the page.
    var port = null;
    // readyBy and connectBy are the deadlines, on a monotonic clock, checked when a message
    // comes as well as by their timers, which a busy page may run late.
    var readyBy = now() + waitReady;
    var connectBy = 0;

    function emit(out) {
      if (out.type === "ended") {
        if (ended) {
          return;
        }
        ended = true;
      }
      try {
        onEvent(out);
      } catch (e) {
        // The application's handler's error is its own.
      }
    }

    // release lets go of everything the view holds but its frame: its token, its timers and
    // its listener. Every ending does, and so does destroy.
    function release() {
      token = null;
      win.clearTimeout(readyTimer);
      win.clearTimeout(connectTimer);
      win.removeEventListener("message", onMessage);
      if (port !== null) {
        port.onmessage = null;
        if (typeof port.removeEventListener === "function") {
          port.removeEventListener("close", onPortClosed);
        }
        try {
          port.close();
        } catch (e) {
          // A port its document took with it is closed already.
        }
      }
    }

    // finish is an ending the SDK gives itself, once: what the view holds and its frame all
    // go before the application is told, so a view it was told had ended never connects
    // or holds input afterwards.
    function finish(why) {
      if (ended) {
        return;
      }
      release();
      if (frame.parentNode) {
        frame.parentNode.removeChild(frame);
      }
      emit({ type: "ended", why: why, code: 0 });
    }

    // onMessage hears the frame say it is ready: from the frame's own window, at the
    // viewer's origin, with the port of the document that says it.
    function onMessage(ev) {
      // A MESSAGE A BROWSER DELIVERED, never one a script on this page made up and dispatched.
      if (ev.isTrusted === false) {
        return;
      }
      if (ended || ev.source !== frame.contentWindow || ev.origin !== origin) {
        return;
      }
      var d = ev.data;
      if (!d || d.type !== PREFIX + "ready") {
        return;
      }
      if (token !== null) {
        var p = ev.ports && ev.ports[0];
        if (!p || typeof p.postMessage !== "function") {
          return;
        }
        // A READY PAST ITS DEADLINE, its timer late or not, is given nothing.
        if (now() > readyBy) {
          finish("unavailable");
          return;
        }
        win.clearTimeout(readyTimer);
        port = p;
        port.onmessage = onPort;
        if (typeof port.addEventListener === "function") {
          port.addEventListener("close", onPortClosed);
        }
        port.postMessage({ type: PREFIX + "open", token: token });
        token = null;
        handed = true;
        // THE CONNECT DEADLINE: a token sent to a document going away would otherwise leave
        // the view neither connected nor ended.
        connectBy = now() + waitReady;
        connectTimer = win.setTimeout(function () {
          if (!connected) {
            finish("unavailable");
          }
        }, waitReady);
      } else if (handed) {
        // A SECOND READY is a frame that loaded again after its token went: it holds none
        // now, and the view has ended.
        finish("lost");
      }
    }

    // onPort hears what the viewer says once it has its token.
    function onPort(ev) {
      var d = ev.data;
      // A VIEW ALREADY ENDED, ITS FRAME KEPT SHOWING WHY, still loses that frame when its
      // document goes, so no page that replaced it waits for a token; nothing more is told.
      if (ended) {
        if (d && d.departed === true) {
          dropFrame();
        }
        return;
      }
      if (!d || typeof d.type !== "string" || d.type.indexOf(PREFIX) !== 0) {
        return;
      }
      var type = d.type.slice(PREFIX.length);
      if (type === "connected") {
        win.clearTimeout(connectTimer);
        // A CONNECTION PAST ITS DEADLINE, its timer late or not, is an ending.
        if (!connected && now() > connectBy) {
          finish("unavailable");
          return;
        }
        connected = true;
        emit({ type: "connected" });
        return;
      }
      if (type === "input") {
        emit({ type: "input", held: d.held === true });
        return;
      }
      if (type !== "ended") {
        return;
      }
      win.clearTimeout(connectTimer);
      var why = typeof d.why === "string" ? d.why : "lost";
      // A VIEWER WHOSE DOCUMENT IS GOING (departed) leaves nothing to show: its frame goes
      // too. Any other ending (a connection lost among them) keeps the frame, which shows
      // why, and its code.
      if (d.departed === true) {
        finish("lost");
        return;
      }
      emit({ type: "ended", why: why, code: typeof d.code === "number" ? d.code : 0 });
      // ITS PORT STAYS, for its document's going alone; the rest is let go.
      token = null;
      win.clearTimeout(readyTimer);
      win.clearTimeout(connectTimer);
      win.removeEventListener("message", onMessage);
    }

    // dropFrame takes away a frame kept after its ending, and the port it was heard on.
    function dropFrame() {
      release();
      if (frame.parentNode) {
        frame.parentNode.removeChild(frame);
      }
    }

    // onPortClosed is the viewer's document gone without a word (its renderer died): where
    // a browser says so, the view has ended.
    function onPortClosed() {
      if (ended) {
        dropFrame();
        return;
      }
      finish("lost");
    }

    win.addEventListener("message", onMessage);

    // A FRAME THAT NEVER SAYS READY ENDS, and its token goes with it: armed before the frame
    // is put in, so nothing that fails after it leaves a frame no deadline ends.
    readyTimer = win.setTimeout(function () {
      if (token !== null) {
        finish("unavailable");
      }
    }, waitReady);
    container.appendChild(frame);

    return {
      frame: frame,
      destroy: function () {
        ended = true;
        release();
        if (frame.parentNode) {
          frame.parentNode.removeChild(frame);
        }
      },
    };
  }

  // A COPY THAT NAMES NO EDGE NEVER REPLACES ONE THAT DOES: a page's own script element
  // for the edge's SDK keeps its pin whatever else a page's markup loads after it.
  var installed = root.BilletLiveView;
  if (SERVED === null && installed && typeof installed.edge === "string" && installed.edge !== "") {
    return;
  }
  root.BilletLiveView = Object.freeze({ mount: mount, version: 1, edge: SERVED === null ? "" : SERVED });
})(typeof globalThis !== "undefined" ? globalThis : this);
