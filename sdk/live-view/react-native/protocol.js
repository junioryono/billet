// What the React Native wrapper says to the viewer page and reads from it (#1026,
// ADR-050), apart from React so it is tested on its own: the viewer URL it may show,
// the script that hands the page its token, and the page's events.

const PREFIX = "billet.live-view.";
const TOKEN = /^blv_[A-Za-z0-9_-]{43}$/;
const VIEWER = /^\/browser\/sessions\/[0-9a-f]{32}\/live$/;
// LOOPBACK is a host on this machine alone, as billet's configuration takes one for plain
// http: localhost, any 127.0.0.0/8 address, or [::1].
const LOOPBACK = /^(localhost|127\.\d{1,3}\.\d{1,3}\.\d{1,3}|\[::1\])$/;

// viewerURL is viewerUrl when it is a session's viewer page (viewer_url as billet
// answered it), or null.
export function viewerURL(viewerUrl) {
  let url;
  try {
    url = new URL(viewerUrl);
  } catch {
    return null;
  }
  // HTTPS, OR PLAIN HTTP ON THIS MACHINE ALONE.
  const secure = url.protocol === "https:" || (url.protocol === "http:" && LOOPBACK.test(url.hostname));
  if (!secure || !VIEWER.test(url.pathname) || url.search || url.hash || url.username || url.password) {
    return null;
  }
  return url;
}

// isViewer says a navigation or a message is of the viewer page itself: the WebView
// shows nothing else.
export function isViewer(candidate, viewerUrl) {
  const want = viewerURL(viewerUrl);
  if (!want) {
    return false;
  }
  try {
    const got = new URL(candidate);
    return got.origin === want.origin && got.pathname === want.pathname && !got.search;
  } catch {
    return false;
  }
}

// openScript is the script the wrapper injects once the page said it is ready: it hands
// the page the token through the function only a top-level viewer page defines, and only
// when the document it runs in is that viewer page, at viewerUrl's origin and path; an
// injection that lands in any other document gives it nothing. The token is held to its
// own alphabet first, so it is a JSON string and nothing more.
export function openScript(token, viewerUrl) {
  const url = viewerURL(viewerUrl);
  if (typeof token !== "string" || !TOKEN.test(token) || !url) {
    return null;
  }
  const where = JSON.stringify(url.origin + url.pathname);
  return `(function(){if(window.top===window&&location.origin+location.pathname===${where}&&` +
    `typeof window.billetLiveViewOpen==="function"){window.billetLiveViewOpen(${JSON.stringify(token)});}})();true;`;
}

// parseEvent is one of the page's messages as an event: {type, ...} without the
// prefix, or null for anything else. The page sends ready, connected, input and ended.
export function parseEvent(data) {
  let d;
  try {
    d = JSON.parse(data);
  } catch {
    return null;
  }
  if (!d || typeof d.type !== "string" || !d.type.startsWith(PREFIX)) {
    return null;
  }
  const type = d.type.slice(PREFIX.length);
  switch (type) {
    case "ready":
    case "connected":
      return { type };
    case "input":
      return { type, held: d.held === true };
    case "ended":
      return d.departed === true
        ? { type, why: typeof d.why === "string" ? d.why : "lost", code: typeof d.code === "number" ? d.code : 0,
          departed: true }
        : { type, why: typeof d.why === "string" ? d.why : "lost", code: typeof d.code === "number" ? d.code : 0 };
    default:
      return null;
  }
}
