// Package liveview is the browser side of a browser session's live view (#1026,
// ADR-050): the viewer page the edge serves (viewer/), the JavaScript SDK an
// application's page frames it with (js/sdk.js), and a React Native wrapper
// (react-native/), which is source an application copies and nothing billet serves.
// This file hands the edge what it serves, embedded in the binary; the files
// themselves are plain JavaScript with no dependencies and no build step.
package liveview

import _ "embed"

// The viewer page and what it loads.
var (
	//go:embed viewer/live.html
	Page []byte
	//go:embed viewer/live.css
	Style []byte
	//go:embed viewer/boot.js
	Boot []byte
	//go:embed viewer/view.js
	View []byte
	//go:embed viewer/core.js
	Core []byte
)

// SDK is the script an application's page loads from the edge to frame the viewer.
//
//go:embed js/sdk.js
var SDK []byte
