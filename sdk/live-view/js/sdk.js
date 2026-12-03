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
  var LOOPBACK = ["localhost", "127.0.0.1", "[::1]"];
  // SERVED is the origin of the edge this script was loaded from, when a classic script
  // element loaded it from an edge's own address for it: a token is then posted to that
  // edge's viewer alone, whatever viewerUrl an embedding page was given. A module or a
  // copy has no such element, and is held only to viewerUrl's shape.
  var SERVED = servedFrom(root);

  function servedFrom(r) {
    try {
      var s = r.document && r.document.currentScript;
      // A SCRIPT ELEMENT, NOT WHATEVER document.currentScript NAMES: a page's own markup
      // can put an element of another kind under that name (<img name="currentScript">),
      // whose src would otherwise pin a token to the origin it names.
      if (typeof r.HTMLScriptElement !== "function" || !(s instanceof r.HTMLScriptElement)) {
        return null;
      }
      if (typeof s.src === "string" && s.src) {
        var u = new URL(s.src);
        if (u.pathname === "/browser/live-view/sdk.js") {
          return u.origin;
        }
      }
    } catch (e) {
      // A script with no address of its own pins nothing.
    }
    return null;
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
    var secure = url.protocol === "https:" || (url.protocol === "http:" && LOOPBACK.indexOf(url.hostname) >= 0);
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
    var frame = container.ownerDocument.createElement("iframe");
    frame.src = url.href;
    frame.title = typeof opts.title === "string" ? opts.title : "Live view of a browser session";
    frame.referrerPolicy = "no-referrer";
    frame.setAttribute("allow", "fullscreen");
    frame.style.border = "0";
    frame.style.width = "100%";
    frame.style.height = "100%";
    frame.style.display = "block";

    var win = container.ownerDocument.defaultView;
    var waitReady = typeof opts.readyTimeout === "number" && opts.readyTimeout > 0 ? opts.readyTimeout : 20000;
    var readyTimer = 0;
    var connectTimer = 0;
    var ended = false;
    var handed = false;
    var connected = false;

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

    function onMessage(ev) {
      if (ev.source !== frame.contentWindow || ev.origin !== origin) {
        return;
      }
      var d = ev.data;
      if (!d || typeof d.type !== "string" || d.type.indexOf(PREFIX) !== 0) {
        return;
      }
      var type = d.type.slice(PREFIX.length);
      if (type === "ready") {
        if (token !== null) {
          win.clearTimeout(readyTimer);
          frame.contentWindow.postMessage({ type: PREFIX + "open", token: token }, origin);
          token = null;
          handed = true;
          // THE CONNECT DEADLINE: a token posted into a document navigating away, or a
          // frame that loaded again into a page that never says ready, would otherwise
          // leave the view neither connected nor ended.
          connectTimer = win.setTimeout(function () {
            if (!connected) {
              emit({ type: "ended", why: "unavailable", code: 0 });
            }
          }, waitReady);
        } else if (handed) {
          // A SECOND READY is a frame that loaded again after its token went: it holds
          // none now, and the view has ended.
          emit({ type: "ended", why: "lost", code: 0 });
        }
        return;
      }
      if (type === "connected" || type === "ended") {
        win.clearTimeout(connectTimer);
        connected = connected || type === "connected";
      }
      var out = { type: type };
      if (type === "input") {
        out.held = d.held === true;
      } else if (type === "ended") {
        out.why = typeof d.why === "string" ? d.why : "lost";
        out.code = typeof d.code === "number" ? d.code : 0;
      } else if (type !== "connected") {
        return;
      }
      emit(out);
    }

    win.addEventListener("message", onMessage);
    container.appendChild(frame);

    // A FRAME THAT NEVER SAYS READY ENDS, visibly, and its token goes with it.
    readyTimer = win.setTimeout(function () {
      if (token !== null) {
        token = null;
        emit({ type: "ended", why: "unavailable", code: 0 });
      }
    }, waitReady);

    return {
      frame: frame,
      destroy: function () {
        token = null;
        win.clearTimeout(readyTimer);
        win.clearTimeout(connectTimer);
        win.removeEventListener("message", onMessage);
        if (frame.parentNode) {
          frame.parentNode.removeChild(frame);
        }
      },
    };
  }

  root.BilletLiveView = Object.freeze({ mount: mount, version: 1 });
})(typeof globalThis !== "undefined" ? globalThis : this);
