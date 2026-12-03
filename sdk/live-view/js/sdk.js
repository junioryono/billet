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
      // THE DOCUMENT'S OWN currentScript, read through Document's accessor and never the
      // name on the document, which a page's own markup can shadow (<img
      // name="currentScript">) to switch the pin off or turn it; and a script element,
      // nothing else.
      var accessor = r.Document && Object.getOwnPropertyDescriptor(r.Document.prototype, "currentScript");
      var s = accessor && typeof accessor.get === "function" && r.document ? accessor.get.call(r.document) : null;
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
    var loads = 0;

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

    // finish is an ending the SDK gives itself, once: its token, its timers, its listener
    // and its frame all go before the application is told, so a view it was told had
    // ended never connects or holds input afterwards.
    function finish(why) {
      if (ended) {
        return;
      }
      token = null;
      win.clearTimeout(readyTimer);
      win.clearTimeout(connectTimer);
      win.removeEventListener("message", onMessage);
      if (frame.parentNode) {
        frame.parentNode.removeChild(frame);
      }
      emit({ type: "ended", why: why, code: 0 });
    }

    function onMessage(ev) {
      if (ended || ev.source !== frame.contentWindow || ev.origin !== origin) {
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
              finish("unavailable");
            }
          }, waitReady);
        } else if (handed) {
          // A SECOND READY is a frame that loaded again after its token went: it holds
          // none now, and the view has ended.
          finish("lost");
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
    // A FRAME THAT LOADS A SECOND DOCUMENT has lost the first, and its token with it,
    // whether or not the second says ready: one that never boots, or that its policy
    // refuses to frame, says nothing at all.
    frame.addEventListener("load", function () {
      loads++;
      if (loads > 1) {
        finish("lost");
      }
    });
    container.appendChild(frame);

    // A FRAME THAT NEVER SAYS READY ENDS, and its token goes with it.
    readyTimer = win.setTimeout(function () {
      if (token !== null) {
        finish("unavailable");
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
