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

import React, { useCallback, useMemo, useRef } from "react";
import { WebView } from "react-native-webview";

import { isViewer, openScript, parseEvent, viewerURL } from "./protocol";

export default function BilletLiveView({ viewerUrl, token, onEvent, style }) {
  const webview = useRef(null);
  // READ ONCE, AT MOUNT: a later viewerUrl or token is ignored, not mixed with these.
  const mounted = useRef({ viewerUrl, token });
  const pending = useRef(mounted.current.token);
  const handler = useRef(onEvent);
  handler.current = onEvent;
  const url = useMemo(() => viewerURL(mounted.current.viewerUrl), []);

  const onMessage = useCallback((e) => {
    const { data, url: from } = e.nativeEvent;
    // A MESSAGE IS THE VIEWER'S ONLY FROM THE VIEWER'S OWN ADDRESS.
    if (!from || !isViewer(from, mounted.current.viewerUrl)) {
      return;
    }
    const ev = parseEvent(data);
    if (!ev) {
      return;
    }
    if (ev.type === "ready") {
      const script = openScript(pending.current, mounted.current.viewerUrl);
      pending.current = null;
      if (script && webview.current) {
        webview.current.injectJavaScript(script);
      }
      return;
    }
    if (handler.current) {
      handler.current(ev);
    }
  }, []);

  if (!url) {
    return null;
  }

  return (
    <WebView
      ref={webview}
      source={{ uri: url.href }}
      originWhitelist={[url.origin]}
      onShouldStartLoadWithRequest={(req) => isViewer(req.url, mounted.current.viewerUrl)}
      onMessage={onMessage}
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
