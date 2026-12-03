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
// restarting, closed, lost, unavailable, refused) and code, the close code or 0. Nothing
// the page shows or a person types is told to it.
(function (root) {
  "use strict";

  var PREFIX = "billet.live-view.";
  var TOKEN = /^blv_[A-Za-z0-9_-]{43}$/;
  var VIEWER = /^\/browser\/sessions\/[0-9a-f]{32}\/live$/;

  function mount(container, options) {
    var opts = options || {};
    var url;
    try {
      url = new URL(opts.viewerUrl);
    } catch (e) {
      throw new Error("BilletLiveView: viewerUrl is not a URL");
    }
    if ((url.protocol !== "https:" && url.protocol !== "http:") || !VIEWER.test(url.pathname) || url.search ||
        url.hash || url.username || url.password) {
      throw new Error("BilletLiveView: viewerUrl is not a session's viewer page (viewer_url, as billet answered it)");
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
          frame.contentWindow.postMessage({ type: PREFIX + "open", token: token }, origin);
          token = null;
        }
        return;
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
      try {
        onEvent(out);
      } catch (e) {
        // The application's handler's error is its own.
      }
    }

    win.addEventListener("message", onMessage);
    container.appendChild(frame);

    return {
      frame: frame,
      destroy: function () {
        token = null;
        win.removeEventListener("message", onMessage);
        if (frame.parentNode) {
          frame.parentNode.removeChild(frame);
        }
      },
    };
  }

  root.BilletLiveView = Object.freeze({ mount: mount, version: 1 });
})(typeof globalThis !== "undefined" ? globalThis : this);
