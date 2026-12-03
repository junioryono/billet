// billet's live view in a React Native app (#1026, ADR-050): one browser session's view
// in a react-native-webview WebView showing the viewer page billet's edge serves. The
// page asks for its token once it has loaded; this component hands it over by calling
// the page's own function with injected script, once, and drops it. The WebView shows
// the viewer page and nothing else: every other navigation is refused, and it keeps no
// cookie, cache or storage.
//
//   import BilletLiveView from "./BilletLiveView";
//   <BilletLiveView viewerUrl={viewer_url} token={token} onEvent={(e) => ...} style={{flex: 1}} />
//
// Its peer dependencies are react and react-native-webview. onEvent receives what the
// JavaScript SDK's onEvent does: connected, input (held) and ended (why, code). The
// viewer and the token are read when the component mounts: for another session or
// token, mount another (give it a new React key), so a token never reaches a page it
// was not minted for.

import React, { useCallback, useEffect, useMemo, useRef } from "react";
import { WebView } from "react-native-webview";

import { isViewer, openScript, parseEvent, viewerURL } from "./protocol";

// READY_WAIT is how long the page has to say it is ready before the view ends as
// unavailable and its token is dropped.
const READY_WAIT = 20000;

export default function BilletLiveView({ viewerUrl, token, onEvent, style }) {
  const webview = useRef(null);
  // READ ONCE, AT MOUNT: a later viewerUrl or token is ignored, not mixed with these. The
  // token is held in one place while the hand-off WAITS; once it is handed over, or the
  // hand-off failed and the view ENDED, it is held nowhere.
  const viewer = useRef(viewerUrl);
  const pending = useRef(token);
  const stage = useRef("waiting");
  const handler = useRef(onEvent);
  handler.current = onEvent;
  const url = useMemo(() => viewerURL(viewer.current), []);

  const tell = useCallback((ev) => {
    if (handler.current) {
      handler.current(ev);
    }
  }, []);

  // A HAND-OFF THAT CANNOT HAPPEN ends the view, once, and its token goes.
  const fail = useCallback(() => {
    pending.current = null;
    if (stage.current === "waiting") {
      stage.current = "ended";
      tell({ type: "ended", why: "unavailable", code: 0 });
    }
  }, [tell]);

  // A WEBVIEW WHOSE PAGE DIED after the hand-off ends the view, once; before it, as fail.
  const lost = useCallback(() => {
    pending.current = null;
    if (stage.current === "waiting") {
      fail();
      return;
    }
    if (stage.current === "handed" || stage.current === "open") {
      stage.current = "ended";
      tell({ type: "ended", why: "lost", code: 0 });
    }
  }, [fail, tell]);

  // THE DEADLINE runs until the page says it connected or ended, not only until the token
  // is injected: an injection that landed in a document reloaded meanwhile reaches no
  // opener, and the view then ends rather than waiting forever. It is cancelled by the
  // effect's cleanup alone: a cleanup that React replays (Strict Mode) leaves the token
  // where it is, and the effect's next run starts the deadline again.
  useEffect(() => {
    const timer = setTimeout(() => {
      if (stage.current === "waiting") {
        fail();
      } else if (stage.current === "handed") {
        stage.current = "ended";
        tell({ type: "ended", why: "unavailable", code: 0 });
      }
    }, READY_WAIT);
    return () => clearTimeout(timer);
  }, [fail, tell]);

  const onMessage = useCallback((e) => {
    const { data, url: from } = e.nativeEvent;
    // A MESSAGE IS THE VIEWER'S ONLY FROM THE VIEWER'S OWN ADDRESS.
    if (!from || !isViewer(from, viewer.current)) {
      return;
    }
    const ev = parseEvent(data);
    if (!ev) {
      return;
    }
    if (ev.type === "ready") {
      // A SECOND READY is a page that reloaded after its token went: it holds none now.
      if (stage.current === "handed" || stage.current === "open") {
        stage.current = "ended";
        tell({ type: "ended", why: "lost", code: 0 });
        return;
      }
      if (stage.current !== "waiting") {
        return;
      }
      const script = openScript(pending.current, viewer.current);
      if (!script || !webview.current) {
        fail();
        return;
      }
      pending.current = null;
      stage.current = "handed";
      webview.current.injectJavaScript(script);
      return;
    }
    if (stage.current === "ended") {
      return;
    }
    if (ev.type === "connected") {
      stage.current = "open";
    } else if (ev.type === "ended") {
      stage.current = "ended";
    }
    tell(ev);
  }, [tell, fail]);

  if (!url) {
    return null;
  }

  return (
    <WebView
      ref={webview}
      source={{ uri: url.href }}
      originWhitelist={[url.origin]}
      onShouldStartLoadWithRequest={(req) => isViewer(req.url, viewer.current)}
      onMessage={onMessage}
      onError={fail}
      onHttpError={fail}
      onContentProcessDidTerminate={lost}
      onRenderProcessGone={lost}
      javaScriptEnabled
      domStorageEnabled={false}
      incognito
      cacheEnabled={false}
      sharedCookiesEnabled={false}
      thirdPartyCookiesEnabled={false}
      setSupportMultipleWindows={false}
      allowsLinkPreview={false}
      keyboardDisplayRequiresUserAction={false}
      style={style}
    />
  );
}
