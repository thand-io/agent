package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/open-telemetry/opamp-go/signing"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/common"
	"github.com/thand-io/agent/internal/config"
	"github.com/thand-io/agent/internal/models"
	"github.com/thand-io/agent/internal/opamp"
	"github.com/thand-io/agent/internal/sessions"
)

// opampTOFUAnchorFile is where a trust-on-first-use anchor is stored, under
// ~/.config/thand.
const opampTOFUAnchorFile = "opamp-trust-anchor.pem"

// OpAMPServerURL returns the OpAMP endpoint for the agent: opamp.endpoint if
// set, otherwise the login server from the local config with the API base
// path and /opamp. Call it at startup, before any session data can touch the
// config.
func OpAMPServerURL(cfg *config.Config) (string, error) {
	if len(cfg.OpAMP.Endpoint) > 0 {
		return cfg.OpAMP.Endpoint, nil
	}

	login, err := url.Parse(cfg.GetLoginServerUrl())
	if err != nil || len(login.Host) == 0 {
		return "", fmt.Errorf("cannot derive the OpAMP endpoint from the login server %q; set opamp.endpoint", cfg.GetLoginServerUrl())
	}

	switch strings.ToLower(login.Scheme) {
	case "https":
		login.Scheme = "wss"
	case "http":
		login.Scheme = "ws"
	}
	login.Path = strings.TrimSuffix(login.Path, "/") + cfg.GetApiBasePath() + "/opamp"
	return login.String(), nil
}

func opampTrustProvider(cfg *config.Config) (signing.PayloadTrustProvider, error) {
	if len(cfg.OpAMP.TrustAnchorFile) > 0 {
		verifier, err := signing.VerifierFromFile(cfg.OpAMP.TrustAnchorFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load opamp.trust_anchor_file: %w", err)
		}
		return signing.FixedAnchor(verifier), nil
	}

	if cfg.OpAMP.TrustOnFirstUse {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("cannot store the OpAMP trust anchor: %w", err)
		}
		path := filepath.Join(home, ".config", "thand", opampTOFUAnchorFile)
		logrus.WithField("path", path).Warnln("OpAMP trusts the first server signing anchor it sees; set opamp.trust_anchor_file to pin one")
		return signing.TOFUAnchor(signing.NewFileTOFUStore(path)), nil
	}

	return nil, errors.New("opamp is enabled but no trust anchor is set: set opamp.trust_anchor_file (or opamp.trust_on_first_use)")
}

// StartOpAMPClient connects the local agent to the server's OpAMP endpoint
// when opamp.enabled is set. It returns nil, nil when OpAMP is off.
func StartOpAMPClient(cfg *config.Config) (*opamp.Client, error) {
	if !cfg.IsAgent() || !cfg.OpAMP.Enabled {
		return nil, nil
	}

	serverURL, err := OpAMPServerURL(cfg)
	if err != nil {
		return nil, err
	}
	parsed, err := opamp.ValidateServerURL(serverURL, cfg.OpAMP.AllowInsecureLocalhost)
	if err != nil {
		return nil, err
	}

	trust, err := opampTrustProvider(cfg)
	if err != nil {
		return nil, err
	}

	// The session is looked up for the pinned host only, so the token is
	// never sent to a server that a session (or anything else) names.
	pinnedHost := parsed.Hostname()
	tokenFunc := func() (string, error) {
		loginServer, err := sessions.GetSessionManager().GetLoginServer(pinnedHost)
		if err != nil {
			return "", err
		}
		_, session, err := loginServer.GetFirstActiveSession()
		if err != nil {
			return "", err
		}
		return session.GetEncodedLocalSession(), nil
	}

	agentVersion := strings.Fields(common.GetVersion())[0]
	hostname, _ := os.Hostname()

	client, err := opamp.NewClient(opamp.ClientSettings{
		ServerURL:              serverURL,
		AllowInsecureLocalhost: cfg.OpAMP.AllowInsecureLocalhost,
		TrustProvider:          trust,
		TokenFunc:              tokenFunc,
		InstanceUID:            common.GetClientIdentifier(),
		Version:                agentVersion,
		Identifying: map[string]string{
			"service.name":        "thand-agent",
			"service.version":     agentVersion,
			"service.instance.id": common.GetClientIdentifier().String(),
		},
		Attributes: map[string]string{
			"host.name":       hostname,
			"host.arch":       runtime.GOARCH,
			"os.type":         runtime.GOOS,
			"os.version":      cfg.Environment.OperatingSystemVersion,
			"thand.mode":      string(cfg.GetMode()),
			"thand.platform":  string(cfg.Environment.Platform),
			"thand.build":     common.GetBuildIdentifier(),
			"thand.login_url": cfg.GetLoginServerUrl(),
		},
		ApplyPolicy: applyOpAMPPolicy,
		Components: func() map[string]opamp.ComponentHealth {
			return agentComponents(pinnedHost)
		},
		HeartbeatInterval: cfg.OpAMP.HeartbeatInterval,
	})
	if err != nil {
		return nil, err
	}

	if err := client.Start(context.Background()); err != nil {
		return nil, err
	}

	logrus.WithField("endpoint", serverURL).Infoln("OpAMP client started")
	return client, nil
}

// applyOpAMPPolicy applies a policy that opamp.DecodePolicy has already
// validated. It only changes in-process settings: nothing is written to the
// local config, and nothing is interpolated.
func applyOpAMPPolicy(policy *models.OpAMPAgentPolicy) error {
	if len(policy.LogLevel) > 0 {
		level, err := logrus.ParseLevel(policy.LogLevel)
		if err != nil {
			return err
		}
		logrus.SetLevel(level)
	}
	return nil
}

func agentComponents(loginHost string) map[string]opamp.ComponentHealth {
	components := map[string]opamp.ComponentHealth{}

	loginServer, err := sessions.GetSessionManager().GetLoginServer(loginHost)
	if err == nil {
		if provider, _, err := loginServer.GetFirstActiveSession(); err == nil {
			components["login_session"] = opamp.ComponentHealth{Healthy: true, Status: "active (" + provider + ")"}
		} else {
			components["login_session"] = opamp.ComponentHealth{Healthy: false, Status: "none", Error: "no active login session"}
		}
	}

	return components
}
