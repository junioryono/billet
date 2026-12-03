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
// JavaScript SDK's onEvent does: connected, input (held) and ended (why, code).

import React, { useCallback, useMemo, useRef } from "react";
import { WebView } from "react-native-webview";

import { isViewer, openScript, parseEvent, viewerURL } from "./protocol";

export default function BilletLiveView({ viewerUrl, token, onEvent, style }) {
  const webview = useRef(null);
  const pending = useRef(token);
  const url = useMemo(() => viewerURL(viewerUrl), [viewerUrl]);

  const onMessage = useCallback(
    (e) => {
      const { data, url: from } = e.nativeEvent;
      if (from && !isViewer(from, viewerUrl)) {
        return;
      }
      const ev = parseEvent(data);
      if (!ev) {
        return;
      }
      if (ev.type === "ready") {
        const script = openScript(pending.current);
        pending.current = null;
        if (script && webview.current) {
          webview.current.injectJavaScript(script);
        }
        return;
      }
      if (onEvent) {
        onEvent(ev);
      }
    },
    [viewerUrl, onEvent],
  );

  if (!url) {
    return null;
  }

  return (
    <WebView
      ref={webview}
      source={{ uri: url.href }}
      originWhitelist={[url.origin]}
      onShouldStartLoadWithRequest={(req) => isViewer(req.url, viewerUrl)}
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
