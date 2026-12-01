package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
)

// How a node keeps its relay channel (#511): dialled again at once after a drop, then
// further apart while dials keep failing, and back to at once after one that held.
const (
	channelRedialFirst = time.Second
	channelRedialMost  = 30 * time.Second
	// channelSteady is how long a channel has to have held for its drop to be taken as
	// ordinary rather than as one more failure.
	channelSteady = time.Minute
	// channelDialTimeout bounds a dial, from the request to the controller's 101.
	channelDialTimeout = 30 * time.Second
)

// StreamOpener is a Compute that can reach what a relay stream's open names: a job's
// terminal, a workspace's terminal, a workspace's preview port. A *mux.Refusal is sent
// to the plane as it is; any other error says nothing more than that it failed.
type StreamOpener interface {
	OpenStream(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error)
}

// DialChannel dials a relay channel of class to the controller this node is registered
// with. THE NODE'S OWN OUTBOUND CONNECTION, on its identity and its incarnation, so
// nothing on this host listens for it. The connection is the caller's once it answers.
func (c *Client) DialChannel(ctx context.Context, class nodeapi.ChannelClass) (io.ReadWriteCloser, error) {
	path := c.nodePath("/channels/" + url.PathEscape(string(class)))

	at, _ := c.currentTarget()

	// THE UPGRADE IS BOUNDED, the channel it becomes is not: a controller that took the
	// request and never answered would otherwise hold this node's terminals and previews
	// for the life of its registration. Cancelling after the answer no longer reaches the
	// connection, which net/http gives its caller.
	dialCtx, cancel := context.WithTimeout(ctx, channelDialTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dialCtx, http.MethodPost, at.base+path, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("nodeclient: build %s: %w", path, err)
	}

	req.Header.Set(nodeapi.HeaderIncarnation, c.incarnation)
	req.Header.Set(nodeapi.HeaderChannelDial, strconv.FormatUint(c.dials.Add(1), 10))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", nodeapi.ChannelProtocol)

	// NEVER FOLLOWED ANYWHERE ELSE: whoever holds the channel opens streams on this node.
	client := *at.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// THE UPGRADE IS BOUNDED BY dialCtx ALONE: a client Timeout wraps the answer's body in
	// one that cannot be written to, and the channel is that body.
	client.Timeout = 0

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nodeclient: dial a relay channel: %w", err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()

		return nil, fmt.Errorf("nodeclient: the control plane refused a relay channel: %s", resp.Status)
	}

	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()

		return nil, errors.New("nodeclient: an upgraded connection cannot be written to")
	}

	return conn, nil
}

// keepChannel holds this node's relay channel of class until ctx ends, dialling it again
// whenever it drops: every stream the plane opens on it is answered by opener and joined
// to what it reached. Nothing a stream carries is read here, and every stream ends with
// ctx.
func keepChannel(ctx context.Context, c *Client, class nodeapi.ChannelClass, opener StreamOpener, log *slog.Logger,
	opts mux.Options,
) {
	log = log.With("channel", string(class))

	handler := func(ctx context.Context, raw []byte) (io.ReadWriteCloser, error) {
		var open nodeapi.StreamOpen

		// LENIENT, as a command is decoded: a field a newer plane adds is ignored, and a
		// kind this node does not know is refused by its code.
		if err := json.Unmarshal(raw, &open); err != nil {
			return nil, &mux.Refusal{Code: nodeapi.StreamUnavailable, Reason: "this node could not read the open"}
		}

		return opener.OpenStream(ctx, open)
	}

	wait := channelRedialFirst

	for ctx.Err() == nil {
		began := time.Now()

		conn, err := c.DialChannel(ctx, class)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			log.Warn("could not dial the relay channel; terminals and previews on this node wait for it",
				"error", err, "again_in", wait)
		} else {
			// THE SESSION ENDS WITH ctx, and every stream on it.
			session := mux.Accept(ctx, conn, opts, handler)
			session.Wait()

			if ctx.Err() != nil {
				return
			}

			if time.Since(began) >= channelSteady {
				wait = channelRedialFirst
			}

			log.Info("the relay channel closed; dialling it again", "error", session.Err(), "again_in", wait)
		}

		again := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			again.Stop()

			return
		case <-again.C:
		}

		wait = min(wait*2, channelRedialMost)
	}
}
