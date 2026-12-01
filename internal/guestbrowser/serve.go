package guestbrowser

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
)

// Listeners are the four ports' listeners.
type Listeners struct {
	Control, CDP, View, Input net.Listener
}

// serveAll serves b's control on ls.Control, its DevTools endpoint on ls.CDP, and its
// live view on ls.View without input and on ls.Input with it, until ctx ends or one of
// them fails; then it ends any browser through end. Each server closes its own
// connections when it stops, so none waits on a client.
func serveAll(ctx context.Context, b Browsers, dt devtools, live func() *hub, ls Listeners, log *slog.Logger,
	end func(context.Context),
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 4)

	var wg sync.WaitGroup

	run := func(f func() error) {
		wg.Go(func() {
			err := f()
			if err != nil {
				cancel()
			}

			errs <- err
		})
	}

	run(func() error { return ServeControl(ctx, ls.Control, b, log) })
	run(func() error { return serveCDP(ctx, ls.CDP, dt, log) })
	run(func() error { return serveLive(ctx, ls.View, live, false, log) })
	run(func() error { return serveLive(ctx, ls.Input, live, true, log) })

	wg.Wait()
	close(errs)
	end(context.WithoutCancel(ctx))

	var first error

	for err := range errs {
		if err != nil && first == nil {
			first = err
		}
	}

	if first != nil {
		return fmt.Errorf("guestbrowser: a listener failed: %w", first)
	}

	return nil
}
