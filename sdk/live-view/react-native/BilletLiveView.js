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
  // token is held in one place, until it is handed over or the page fails to ask for it.
  const viewer = useRef(viewerUrl);
  const pending = useRef(token);
  const handler = useRef(onEvent);
  handler.current = onEvent;
  const url = useMemo(() => viewerURL(viewer.current), []);

  const tell = useCallback((ev) => {
    if (handler.current) {
      handler.current(ev);
    }
  }, []);

  // A PAGE THAT NEVER ASKS ends the view, and its token goes.
  const fail = useCallback(() => {
    if (pending.current !== null) {
      pending.current = null;
      tell({ type: "ended", why: "unavailable", code: 0 });
    }
  }, [tell]);

  useEffect(() => {
    const timer = setTimeout(fail, READY_WAIT);
    return () => {
      clearTimeout(timer);
      pending.current = null;
    };
  }, [fail]);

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
      const script = openScript(pending.current, viewer.current);
      pending.current = null;
      if (script && webview.current) {
        webview.current.injectJavaScript(script);
      }
      return;
    }
    tell(ev);
  }, [tell]);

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
