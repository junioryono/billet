package guestbrowser

import (
	"errors"
	"strings"
	"testing"
)

// THE ONE HOOK ADDS, AND NEVER UNDOES WHAT THE ENGINE RESTS ON.
func TestAHookMayNotNameWhatTheEngineReserves(t *testing.T) {
	t.Parallel()

	ok := Addition{
		Args:            []string{"--user-agent=Mozilla/5.0 something", "--disable-blink-features=AutomationControlled"},
		Env:             []string{"STEALTH=1"},
		DocumentScripts: []string{"void 0"},
	}
	if err := checkAddition(ok); err != nil {
		t.Fatalf("an addition of the hook's own was refused: %v", err)
	}

	cases := map[string]Addition{
		"the sandbox off":          {Args: []string{"--no-sandbox"}},
		"a reserved switch's case": {Args: []string{"--No-Sandbox"}},
		"another profile":          {Args: []string{"--user-data-dir=/tmp/x"}},
		"another password store":   {Args: []string{"--password-store=gnome-libsecret"}},
		"CDP opened to origins":    {Args: []string{"--remote-allow-origins=*"}},
		"CDP on another address":   {Args: []string{"--remote-debugging-address=0.0.0.0"}},
		"a URL to open":            {Args: []string{"https://example.com"}},
		"an empty switch":          {Args: []string{"--"}},
		"a switch with a NUL":      {Args: []string{"--x=\x00"}},
		"the zone":                 {Env: []string{"TZ=UTC"}},
		"a preloaded library":      {Env: []string{"LD_PRELOAD=/x.so"}},
		"a locale variable":        {Env: []string{"LC_ALL=C"}},
		"a font configuration":     {Env: []string{"FONTCONFIG_FILE=/tmp/fonts.conf"}},
		"where fonts are found":    {Env: []string{"XDG_DATA_DIRS=/tmp/share"}},
		"not KEY=VALUE":            {Env: []string{"STEALTH"}},
		"an empty script":          {DocumentScripts: []string{""}},
		"a script past the bound":  {DocumentScripts: []string{strings.Repeat("x", maxAdditionScript+1)}},
		"too many switches":        {Args: strings.Split(strings.Repeat("--a,", maxAdditionArgs+1), ",")[:maxAdditionArgs+1]},
	}

	for name, a := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if err := checkAddition(a); !errors.Is(err, ErrStartFailed) {
				t.Errorf("checkAddition = %v, want ErrStartFailed", err)
			}
		})
	}
}

// EVERY SWITCH THE ENGINE ITSELF PASSES IS ONE A HOOK MAY NOT PASS AGAIN.
func TestEveryEngineSwitchIsReserved(t *testing.T) {
	t.Parallel()

	for _, id := range []Identity{validIdentity(), headless(compactIdentity())} {
		for _, arg := range id.chromeArgs("/p") {
			if err := checkAddition(Addition{Args: []string{arg}}); err == nil {
				t.Errorf("a hook may pass the engine's own %s", arg)
			}
		}

		for _, kv := range id.chromeEnv("/h", ":1", "/x") {
			if err := checkAddition(Addition{Env: []string{kv}}); err == nil {
				t.Errorf("a hook may set the engine's own %s", kv)
			}
		}
	}
}
