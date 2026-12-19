package opamp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	opampclient "github.com/open-telemetry/opamp-go/client"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/signing"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/models"
)

// ErrRedirectRefused is returned when the server tries to redirect the agent.
// The agent only talks to the endpoint in its local config.
var ErrRedirectRefused = errors.New("opamp: the agent does not follow redirects away from its configured server")

// ComponentHealth is one entry of the health the agent reports.
type ComponentHealth struct {
	Healthy bool
	Status  string
	Error   string
}

// ClientSettings configures a Client.
type ClientSettings struct {
	// ServerURL is the pinned OpAMP endpoint (wss:// or https://).
	ServerURL string

	// AllowInsecureLocalhost permits ws:// and http:// to a loopback host.
	AllowInsecureLocalhost bool

	// TrustProvider verifies the server's message signatures. Required.
	TrustProvider signing.PayloadTrustProvider

	// TokenFunc returns the bearer token for the configured server. It is
	// called for every connection, so a refreshed session is picked up.
	TokenFunc func() (string, error)

	// InstanceUID identifies this agent install.
	InstanceUID uuid.UUID

	// Version is the agent's version, compared with the policy's minimum.
	Version string

	// Identifying and Attributes describe the agent to the server.
	Identifying map[string]string
	Attributes  map[string]string

	// ApplyPolicy applies a policy received from the server.
	ApplyPolicy func(*models.OpAMPAgentPolicy) error

	// Components, if set, adds per-component health to every report.
	Components func() map[string]ComponentHealth

	// HeartbeatInterval overrides the default 30s heartbeat.
	HeartbeatInterval time.Duration

	// TLSConfig overrides the TLS settings for the connection.
	TLSConfig *tls.Config
}

// Client is the agent side of Thand's OpAMP fleet management.
type Client struct {
	settings ClientSettings
	opamp    opampclient.OpAMPClient
	started  time.Time
	cancel   context.CancelFunc

	mu         sync.RWMutex
	policy     *models.OpAMPAgentPolicy
	policyBody []byte
}

// ValidateServerURL checks that an OpAMP endpoint is safe to send a session
// token to: TLS, or plain text only to a loopback host when allowed, and no
// credentials in the URL.
func ValidateServerURL(raw string, allowInsecureLocalhost bool) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("opamp: invalid server URL: %w", err)
	}
	if len(parsed.Hostname()) == 0 {
		return nil, errors.New("opamp: server URL has no host")
	}
	if parsed.User != nil {
		return nil, errors.New("opamp: server URL must not contain credentials")
	}

	switch strings.ToLower(parsed.Scheme) {
	case "wss", "https":
		return parsed, nil
	case "ws", "http":
		if allowInsecureLocalhost && isLoopback(parsed.Hostname()) {
			return parsed, nil
		}
		return nil, fmt.Errorf("opamp: refusing plain-text %s:// to %s; use wss:// or https://", parsed.Scheme, parsed.Hostname())
	default:
		return nil, fmt.Errorf("opamp: unsupported server URL scheme %q", parsed.Scheme)
	}
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NewClient validates the settings and builds a Client.
func NewClient(settings ClientSettings) (*Client, error) {
	if settings.TrustProvider == nil {
		return nil, errors.New("opamp: a trust anchor for the server's message signatures is required")
	}
	if settings.TokenFunc == nil {
		return nil, errors.New("opamp: a session token source is required")
	}
	if settings.ApplyPolicy == nil {
		return nil, errors.New("opamp: a policy handler is required")
	}

	parsed, err := ValidateServerURL(settings.ServerURL, settings.AllowInsecureLocalhost)
	if err != nil {
		return nil, err
	}

	logger := newLogger("opamp-client")
	var client opampclient.OpAMPClient
	switch strings.ToLower(parsed.Scheme) {
	case "ws", "wss":
		client = opampclient.NewWebSocket(logger)
	default:
		client = opampclient.NewHTTP(logger)
	}

	return &Client{settings: settings, opamp: client}, nil
}

// Start connects to the server in the background. It returns once the
// client is set up; connection errors are retried with backoff.
func (c *Client) Start(ctx context.Context) error {
	c.started = time.Now()

	if err := c.opamp.SetAgentDescription(c.description()); err != nil {
		return fmt.Errorf("opamp: invalid agent description: %w", err)
	}

	capabilities := protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus |
		protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsEffectiveConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat |
		protobufs.AgentCapabilities_AgentCapabilities_RequiresPayloadTrustVerification
	if err := c.opamp.SetCapabilities(&capabilities); err != nil {
		return fmt.Errorf("opamp: failed to set capabilities: %w", err)
	}

	if err := c.opamp.SetHealth(c.health()); err != nil {
		return fmt.Errorf("opamp: failed to set health: %w", err)
	}

	settings := types.StartSettings{
		OpAMPServerURL:       c.settings.ServerURL,
		InstanceUid:          types.InstanceUid(c.settings.InstanceUID),
		PayloadTrustProvider: c.settings.TrustProvider,
		TLSConfig:            c.settings.TLSConfig,
		MaxMessageSize:       1 << 20,
		HeaderFunc: func(header http.Header) http.Header {
			token, err := c.settings.TokenFunc()
			if err != nil {
				logrus.WithError(err).Debugln("No session for the OpAMP server; connecting without one")
				return header
			}
			header.Set("Authorization", "Bearer "+token)
			return header
		},
		Callbacks: types.Callbacks{
			OnConnect: func(ctx context.Context) {
				logrus.Infoln("Connected to the OpAMP server")
			},
			OnConnectFailed: func(ctx context.Context, err error) {
				logrus.WithError(err).Debugln("Could not connect to the OpAMP server")
			},
			OnError: func(ctx context.Context, err *protobufs.ServerErrorResponse) {
				logrus.WithField("error", err.GetErrorMessage()).Warnln("OpAMP server reported an error")
			},
			OnMessage:          c.onMessage,
			GetEffectiveConfig: c.effectiveConfig,
			CheckRedirect: func(*http.Request, []*http.Request, []*http.Response) error {
				return ErrRedirectRefused
			},
			// Connection settings offers could move the agent to another
			// server or change its credentials. The agent doesn't advertise
			// AcceptsOpAMPConnectionSettings, and refuses them if sent anyway.
			OnOpampConnectionSettings: func(context.Context, *protobufs.OpAMPConnectionSettings) error {
				return errors.New("connection settings are pinned in the local config")
			},
		},
	}
	if c.settings.HeartbeatInterval > 0 {
		interval := c.settings.HeartbeatInterval
		settings.HeartbeatInterval = &interval
	}

	if err := c.opamp.Start(ctx, settings); err != nil {
		return err
	}

	// Health also changes without a policy update (a session expires), so
	// report it periodically. Unchanged health isn't resent by the library.
	loopCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	go c.healthLoop(loopCtx, healthRefreshInterval)

	return nil
}

// healthRefreshInterval is how often the agent re-evaluates its health.
const healthRefreshInterval = time.Minute

func (c *Client) healthLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.RefreshHealth(); err != nil {
				logrus.WithError(err).Debugln("Failed to report OpAMP health")
			}
		}
	}
}

// Stop disconnects from the server.
func (c *Client) Stop(ctx context.Context) error {
	if c.cancel != nil {
		c.cancel()
	}
	return c.opamp.Stop(ctx)
}

// Policy returns the policy last applied, or nil.
func (c *Client) Policy() *models.OpAMPAgentPolicy {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.policy
}

// RefreshHealth reports the current health to the server.
func (c *Client) RefreshHealth() error {
	return c.opamp.SetHealth(c.health())
}

func (c *Client) onMessage(ctx context.Context, msg *types.MessageData) {
	if msg.RemoteConfig != nil {
		c.applyRemoteConfig(ctx, msg.RemoteConfig)
	}
}

func (c *Client) applyRemoteConfig(ctx context.Context, remote *protobufs.AgentRemoteConfig) {
	status := &protobufs.RemoteConfigStatus{
		LastRemoteConfigHash: remote.GetConfigHash(),
		Status:               protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED,
	}

	policy, body, err := c.decodeRemoteConfig(remote)
	if err == nil {
		err = c.settings.ApplyPolicy(policy)
	}

	if err != nil {
		logrus.WithError(err).Warnln("Rejected the policy from the OpAMP server")
		status.Status = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED
		status.ErrorMessage = err.Error()
	} else {
		c.mu.Lock()
		c.policy, c.policyBody = policy, body
		c.mu.Unlock()
		logrus.WithField("policy", string(body)).Infoln("Applied the policy from the OpAMP server")
	}

	if err := c.opamp.SetRemoteConfigStatus(status); err != nil {
		logrus.WithError(err).Errorln("Failed to report the OpAMP policy status")
	}
	if err := c.opamp.UpdateEffectiveConfig(ctx); err != nil {
		logrus.WithError(err).Errorln("Failed to report the effective OpAMP policy")
	}
	if err := c.RefreshHealth(); err != nil {
		logrus.WithError(err).Errorln("Failed to report OpAMP health")
	}
}

func (c *Client) decodeRemoteConfig(remote *protobufs.AgentRemoteConfig) (*models.OpAMPAgentPolicy, []byte, error) {
	files := remote.GetConfig().GetConfigMap()
	for name := range files {
		if name != PolicyConfigName {
			return nil, nil, fmt.Errorf("unexpected config %q; the agent only accepts %q", name, PolicyConfigName)
		}
	}

	file, ok := files[PolicyConfigName]
	if !ok {
		return &models.OpAMPAgentPolicy{}, []byte("{}"), nil
	}
	if file.GetContentType() != PolicyContentType {
		return nil, nil, fmt.Errorf("policy content type is %q, expected %q", file.GetContentType(), PolicyContentType)
	}

	policy, err := DecodePolicy(file.GetBody())
	if err != nil {
		return nil, nil, err
	}
	return policy, file.GetBody(), nil
}

func (c *Client) effectiveConfig(context.Context) (*protobufs.EffectiveConfig, error) {
	c.mu.RLock()
	body := c.policyBody
	c.mu.RUnlock()

	if body == nil {
		body = []byte("{}")
	}
	return &protobufs.EffectiveConfig{
		ConfigMap: &protobufs.AgentConfigMap{
			ConfigMap: map[string]*protobufs.AgentConfigObject{
				PolicyConfigName: {Body: body, ContentType: PolicyContentType},
			},
		},
	}, nil
}

func (c *Client) health() *protobufs.ComponentHealth {
	now := uint64(time.Now().UnixNano())
	health := &protobufs.ComponentHealth{
		Healthy:            true,
		Status:             "running",
		StartTimeUnixNano:  uint64(c.started.UnixNano()),
		StatusTimeUnixNano: now,
		ComponentHealthMap: map[string]*protobufs.ComponentHealth{},
	}

	if !MeetsMinimumVersion(c.Policy(), c.settings.Version) {
		health.Healthy = false
		health.Status = "update required"
		health.LastError = fmt.Sprintf("version %s is below the fleet minimum %s", c.settings.Version, c.Policy().MinimumVersion)
	}

	if c.settings.Components != nil {
		for name, component := range c.settings.Components() {
			health.ComponentHealthMap[name] = &protobufs.ComponentHealth{
				Healthy:            component.Healthy,
				Status:             component.Status,
				LastError:          component.Error,
				StatusTimeUnixNano: now,
			}
		}
	}

	return health
}

func (c *Client) description() *protobufs.AgentDescription {
	return &protobufs.AgentDescription{
		IdentifyingAttributes:    toKeyValues(c.settings.Identifying),
		NonIdentifyingAttributes: toKeyValues(c.settings.Attributes),
	}
}

func toKeyValues(values map[string]string) []*protobufs.KeyValue {
	result := make([]*protobufs.KeyValue, 0, len(values))
	for key, value := range values {
		result = append(result, &protobufs.KeyValue{
			Key:   key,
			Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: value}},
		})
	}
	return result
}
