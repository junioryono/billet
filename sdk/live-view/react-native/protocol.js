// What the React Native wrapper says to the viewer page and reads from it (#1026,
// ADR-050), apart from React so it is tested on its own: the viewer URL it may show,
// the script that hands the page its token, and the page's events.

const PREFIX = "billet.live-view.";
const TOKEN = /^blv_[A-Za-z0-9_-]{43}$/;
const VIEWER = /^\/browser\/sessions\/[0-9a-f]{32}\/live$/;

// viewerURL is viewerUrl when it is a session's viewer page (viewer_url as billet
// answered it), or null.
export function viewerURL(viewerUrl) {
  let url;
  try {
    url = new URL(viewerUrl);
  } catch {
    return null;
  }
  if ((url.protocol !== "https:" && url.protocol !== "http:") || !VIEWER.test(url.pathname) || url.search ||
      url.hash || url.username || url.password) {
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
// the page the token through the function only a top-level viewer page defines, and
// nothing else. The token is held to its own alphabet first, so it is a JSON string
// and nothing more.
export function openScript(token) {
  if (typeof token !== "string" || !TOKEN.test(token)) {
    return null;
  }
  return `(function(){if(typeof window.billetLiveViewOpen==="function"){window.billetLiveViewOpen(${JSON.stringify(token)});}})();true;`;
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
      return { type, why: typeof d.why === "string" ? d.why : "lost", code: typeof d.code === "number" ? d.code : 0 };
    default:
      return null;
  }
}
