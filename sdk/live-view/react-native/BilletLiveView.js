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

import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { WebView } from "react-native-webview";

import { isViewer, openScript, parseEvent, viewerURL } from "./protocol";

// READY_WAIT is how long the page has to say it is ready before the view ends as
// unavailable and its token is dropped, and then how long it has from the hand-off to
// say it connected or ended.
const READY_WAIT = 20000;

// monotonic is the clock both deadlines are kept on, which a device's clock corrected
// backwards never stretches.
const monotonic = () =>
  globalThis.performance && typeof globalThis.performance.now === "function" ? globalThis.performance.now() : Date.now();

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
  const connectTimer = useRef(0);
  // connectBy is when the page must have said it connected, from the hand-off: an effect
  // run again arms only what is left of it, never a fresh deadline.
  const connectBy = useRef(0);
  // readyBy is when the page must have said it is ready, from the first mount: an effect
  // run again arms only what is left of it.
  const readyBy = useRef(0);
  // SET AT THE FIRST RENDER, before the WebView exists to send anything.
  if (readyBy.current === 0) {
    readyBy.current = monotonic() + READY_WAIT;
  }
  // OVER once this component ended the view itself: the WebView goes with it, so a view
  // the application was told had ended is not still showing, or still holding input.
  const [over, setOver] = useState(false);

  const tell = useCallback((ev) => {
    if (handler.current) {
      handler.current(ev);
    }
  }, []);

  // END HERE: the one ending this component gives, once, its token and its WebView gone.
  const endHere = useCallback((why) => {
    pending.current = null;
    if (stage.current === "ended") {
      return;
    }
    stage.current = "ended";
    clearTimeout(connectTimer.current);
    setOver(true);
    tell({ type: "ended", why, code: 0 });
  }, [tell]);

  // A HAND-OFF THAT CANNOT HAPPEN ends the view as unavailable.
  const fail = useCallback(() => {
    pending.current = null;
    if (stage.current === "waiting") {
      endHere("unavailable");
    }
  }, [endHere]);

  // A WEBVIEW WHOSE PAGE DIED after the hand-off ends the view as lost; before it, as fail.
  const lost = useCallback(() => {
    if (stage.current === "waiting") {
      fail();
      return;
    }
    // A RENDERER THAT DIED after the view had ended takes its WebView with it; nothing more
    // is told.
    if (stage.current === "ended") {
      setOver(true);
      return;
    }
    endHere("lost");
  }, [fail, endHere]);

  // A SECOND DOCUMENT LOADING after the hand-off has lost the first and its token,
  // whether or not it ever says ready (one that never boots says nothing).
  const loadStarted = useCallback(() => {
    if (stage.current === "handed" || stage.current === "open") {
      endHere("lost");
    } else if (stage.current === "ended") {
      // A VIEW ALREADY ENDED, its WebView kept showing why, loses the WebView when its
      // page loads again: nothing more is told.
      setOver(true);
    }
  }, [endHere]);

  // THE READY DEADLINE, cancelled by the effect's cleanup alone: a cleanup that React
  // replays (Strict Mode) leaves the token where it is, and the effect's next run starts
  // the deadline again. The connect deadline is started at the hand-off, so a page that
  // was ready late still has its whole time to connect.
  useEffect(() => {
    const timer = setTimeout(() => {
      if (stage.current === "waiting") {
        fail();
      }
    }, Math.max(0, readyBy.current - monotonic()));
    // AN EFFECT RUN AGAIN WHILE THE TOKEN IS HANDED (a refresh in development, a hidden
    // screen shown again) arms what is left of the connect deadline, as its cleanup
    // cleared it.
    if (stage.current === "handed") {
      clearTimeout(connectTimer.current);
      connectTimer.current = setTimeout(() => {
        if (stage.current === "handed") {
          endHere("unavailable");
        }
      }, Math.max(0, connectBy.current - monotonic()));
    }
    return () => {
      clearTimeout(timer);
      clearTimeout(connectTimer.current);
    };
  }, [fail, endHere]);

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
        endHere("lost");
        return;
      }
      if (stage.current !== "waiting") {
        return;
      }
      // A READY PAST ITS DEADLINE, its timer late or not, is given nothing.
      if (monotonic() > readyBy.current) {
        fail();
        return;
      }
      const script = openScript(pending.current, viewer.current);
      if (!script || !webview.current) {
        fail();
        return;
      }
      pending.current = null;
      stage.current = "handed";
      // THE CONNECT DEADLINE: an injection that landed in a document reloaded meanwhile
      // reaches no opener, and the view then ends rather than waiting forever.
      clearTimeout(connectTimer.current);
      connectBy.current = monotonic() + READY_WAIT;
      connectTimer.current = setTimeout(() => {
        if (stage.current === "handed") {
          endHere("unavailable");
        }
      }, READY_WAIT);
      webview.current.injectJavaScript(script);
      return;
    }
    if (stage.current === "ended") {
      // A DOCUMENT GOING after the view ended takes the WebView kept to show why; nothing
      // more is told.
      if (ev.type === "ended" && ev.departed) {
        setOver(true);
      }
      return;
    }
    if (ev.type === "connected") {
      // A CONNECTION PAST ITS DEADLINE, its timer late or not, is an ending.
      if (stage.current === "handed" && monotonic() > connectBy.current) {
        endHere("unavailable");
        return;
      }
      stage.current = "open";
      clearTimeout(connectTimer.current);
    } else if (ev.type === "ended") {
      // A DOCUMENT GOING (a reload) ends the view and takes the WebView with it, so the
      // page that replaces it is never left waiting for a token.
      if (ev.departed) {
        endHere("lost");
        return;
      }
      stage.current = "ended";
      clearTimeout(connectTimer.current);
    }
    tell(ev);
  }, [tell, fail, endHere]);

  if (!url || over) {
    return null;
  }

  return (
    <WebView
      ref={webview}
      source={{ uri: url.href }}
      originWhitelist={[url.origin]}
      onShouldStartLoadWithRequest={(req) => isViewer(req.url, viewer.current)}
      onMessage={onMessage}
      onLoadStart={loadStarted}
      onError={lost}
      onHttpError={lost}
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
