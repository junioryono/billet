package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/tokenbroker"
)

// NewBrokerClient is this host's connection to the deployment's token broker: the key
// that proves it, and the roots that prove the broker.
func NewBrokerClient(cfg *config.Config) (*tokenbroker.Client, error) {
	broker := cfg.Server.TokenBroker

	key, err := tokenbroker.ReadClientKey(broker.ClientKeyPath)
	if err != nil {
		return nil, err
	}

	cert, err := tokenbroker.ClientCertificate(key)
	if err != nil {
		return nil, err
	}

	roots, err := tokenbroker.LoadRoots(broker.CAFile)
	if err != nil {
		return nil, err
	}

	// PEEKED, NEVER MINTED: a first start reaches this before the ledger's open has
	// made the identity, and the identity's minting is not this code's to do.
	dir := cfg.Server.IdentityDir

	return tokenbroker.NewClient(tokenbroker.ClientOptions{
		URL: broker.URL, Certificate: cert, Roots: roots,
		Identity: func() (string, bool, error) { return state.PeekDeploymentID(dir) },
	}), nil
}

// targetTokens is where a deployment taking its tokens from a broker gets one
// target's, on the client it was handed.
func targetTokens(client *tokenbroker.Client, target config.GitHubTarget) github.TokenSource {
	return client.Tokens(GitHubTargetOf(target), target.AppID, target.InstallationID)
}

// TargetCredential is how one target authenticates to GitHub: the one choice of
// a broker's tokens, a repository target's tokens minted on the App key and
// narrowed to its repository, or an organisation target's App key (#1116). Every
// GitHub client of a target takes it from TargetCredentialOf, so the scale-set
// client, the job records, `billet check` and an application's owner proof all
// authenticate as one another.
type TargetCredential struct {
	// Key is the App key, set only for an organisation target on a deployment
	// holding its key: a client that mints with the App's own JWT takes it. Its
	// type redacts it wherever the credential is printed.
	Key github.AppKey
	// Tokens is the target's installation tokens, always set: the broker's, or
	// minted on the key and narrowed by KeyTokenScope. A client that takes Key when
	// it is set takes these otherwise.
	Tokens github.TokenSource
}

// TargetCredentialOf is target's credential under cfg: the broker's tokens when
// the deployment takes its tokens from one, and otherwise its App key's.
func TargetCredentialOf(ctx context.Context, cfg *config.Config, target config.GitHubTarget,
) (TargetCredential, error) {
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		broker, err := NewBrokerClient(cfg)
		if err != nil {
			return TargetCredential{}, fmt.Errorf("target %s: %w", target.Name, err)
		}

		return TargetCredential{Tokens: targetTokens(broker, target)}, nil
	}

	key, err := ResolveAppKey(ctx, cfg, target)
	if err != nil {
		return TargetCredential{}, fmt.Errorf("target %s: %w", target.Name, err)
	}

	tokens := github.NewAppKeyTokens(GitHubAPIBase, target.AppID, target.InstallationID, key,
		KeyTokenScope(cfg, target))

	// A REPOSITORY TARGET'S TOKENS ARE BILLET'S OWN, NARROWED TO ITS REPOSITORY: one
	// App may be installed on several of its owner's repositories, other targets'
	// among them, so a client is handed the source and never the key.
	if target.IsRepository() {
		return TargetCredential{Tokens: tokens}, nil
	}

	return TargetCredential{Key: key, Tokens: tokens}, nil
}

// Broker connection limits, generous for one host's deployments: a control plane asks
// about once an hour, per target.
const (
	brokerConnectionLimit = 4096
	brokerStopGrace       = 10 * time.Second
)

// ServeBroker runs the token broker until ctx ends: the process holding the App keys,
// and nothing else.
func ServeBroker(ctx context.Context, cfg *config.BrokerConfig, log *slog.Logger) error {
	server, err := tokenbroker.NewServer(cfg, log)
	if err != nil {
		return err
	}

	tlsConf, err := tokenbroker.ServerTLS(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return err
	}

	tlsConf.VerifyConnection = server.VerifyConnection

	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen for control planes on %s: %w", cfg.Listen, err)
	}

	// THE SAME ACCEPTOR THE NODE WIRE USES: a budget charged only after a handshake
	// succeeds, so a stranger who can open a socket cannot occupy a control plane's
	// place, and a saturated port refuses at once.
	bounded := newHandshakingListener(ctx, ln, tlsConf, brokerConnectionLimit, handshakeBounds{}, log)

	srv := &http.Server{
		Handler:           server,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    8 << 10,
	}

	served := make(chan error, 1)

	go func() { served <- srv.Serve(bounded) }()

	log.Info("serving installation tokens", "listen", ln.Addr().String(),
		"apps", len(cfg.Apps), "deployments", len(cfg.Deployments))

	select {
	case err := <-served:
		return fmt.Errorf("serve installation tokens: %w", err)
	case <-ctx.Done():
	}

	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), brokerStopGrace)
	defer cancel()

	if err := srv.Shutdown(stop); err != nil {
		return fmt.Errorf("stop serving installation tokens: %w", err)
	}

	<-served

	return nil
}
