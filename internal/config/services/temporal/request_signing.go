package temporal

import (
	"crypto/ed25519"
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/config/services/temporal/signedreq"
	"github.com/thand-io/agent/internal/models"
	sdkWorkflowsModel "github.com/thand-io/agent/sdk/workflows/models"
	"go.temporal.io/sdk/interceptor"
)

// requestSigning holds the interceptors built from the request_signing config.
type requestSigning struct {
	signer   *signedreq.Signer
	verifier *signedreq.Verifier
}

// SetRequestSigning configures signed Temporal requests for this process.
// keyID is used when the config doesn't name one (the client identifier);
// kind is this process's principal kind, server or agent. It must be called
// before Initialize. With the mode off (the default) it does nothing.
func (a *TemporalClient) SetRequestSigning(keyID, kind string) error {
	if a.config == nil {
		return nil
	}
	cfg := a.config.RequestSigning
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))

	switch mode {
	case "", models.TemporalRequestSigningOff:
		return nil
	case models.TemporalRequestSigningAudit, models.TemporalRequestSigningEnforce:
	default:
		return fmt.Errorf("services.temporal.request_signing.mode must be off, audit or enforce, not %q", cfg.Mode)
	}

	if len(cfg.KeyID) > 0 {
		keyID = cfg.KeyID
	}

	keys := signedreq.KeySet{}
	for i, tk := range cfg.TrustedKeys {
		if len(tk.ID) == 0 {
			return fmt.Errorf("services.temporal.request_signing.trusted_keys[%d] has no id", i)
		}
		if tk.Kind != signedreq.PrincipalServer && tk.Kind != signedreq.PrincipalAgent {
			return fmt.Errorf("services.temporal.request_signing.trusted_keys[%d] (%s): kind must be server or agent", i, tk.ID)
		}
		pub, err := signedreq.ParsePublicKey(tk.PublicKey)
		if err != nil {
			return fmt.Errorf("services.temporal.request_signing.trusted_keys[%d] (%s): %w", i, tk.ID, err)
		}
		if _, dup := keys[tk.ID]; dup {
			return fmt.Errorf("services.temporal.request_signing.trusted_keys: duplicate id %s", tk.ID)
		}
		keys[tk.ID] = signedreq.TrustedKey{Public: pub, Principal: signedreq.Principal{Kind: tk.Kind, ID: tk.ID}}
	}

	rs := &requestSigning{}

	if len(cfg.PrivateKeyFile) > 0 {
		priv, err := signedreq.LoadPrivateKeyFile(cfg.PrivateKeyFile)
		if err != nil {
			return err
		}
		pub := priv.Public().(ed25519.PublicKey)
		if existing, ok := keys[keyID]; ok && !existing.Public.Equal(pub) {
			return fmt.Errorf("services.temporal.request_signing: trusted key %s doesn't match this process's private key", keyID)
		}
		// Trust our own key, so this worker accepts what this process sends.
		keys[keyID] = signedreq.TrustedKey{Public: pub, Principal: signedreq.Principal{Kind: kind, ID: keyID}}
		rs.signer = &signedreq.Signer{KeyID: keyID, Key: priv, Namespace: a.GetNamespace()}
	} else if mode == models.TemporalRequestSigningEnforce {
		return fmt.Errorf("services.temporal.request_signing.mode is enforce but private_key_file is not set: this process's own requests would be refused")
	} else {
		logrus.Warn("Temporal request signing is in audit mode without a private_key_file: this process's requests are not signed")
	}

	rs.verifier = &signedreq.Verifier{
		Mode:    signedreq.Mode(mode),
		Keys:    keys,
		Policy:  signedreq.DefaultPolicy(sdkWorkflowsModel.TemporalEventSignalName),
		MaxSkew: cfg.MaxSkew,
		// Listeners check who sent each event; see runner.ListenTaskHandler.
		SenderSignals: []string{sdkWorkflowsModel.TemporalEventSignalName},
		Logger: func(msg string, fields map[string]any) {
			logrus.WithFields(fields).Warn(msg)
		},
	}

	logrus.WithFields(logrus.Fields{
		"mode":         mode,
		"key_id":       keyID,
		"signing":      rs.signer != nil,
		"trusted_keys": len(keys),
	}).Info("Temporal request signing configured")

	a.mu.Lock()
	a.requestSigning = rs
	a.mu.Unlock()
	return nil
}

func (rs *requestSigning) clientInterceptors() []interceptor.ClientInterceptor {
	if rs == nil || rs.signer == nil {
		return nil
	}
	return []interceptor.ClientInterceptor{rs.signer.ClientInterceptor()}
}

func (rs *requestSigning) workerInterceptors() []interceptor.WorkerInterceptor {
	if rs == nil || rs.verifier == nil {
		return nil
	}
	return []interceptor.WorkerInterceptor{rs.verifier.WorkerInterceptor()}
}
