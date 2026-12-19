package opamp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	opampserver "github.com/open-telemetry/opamp-go/server"
	"github.com/open-telemetry/opamp-go/server/types"
	"github.com/open-telemetry/opamp-go/signing"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/models"
)

type ownerKey struct{}

// WithOwner returns a context carrying the authenticated user that an OpAMP
// connection belongs to. The HTTP layer sets it after checking the session;
// the OpAMP server refuses connections without one.
func WithOwner(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, ownerKey{}, owner)
}

// OwnerFromContext returns the owner set by WithOwner.
func OwnerFromContext(ctx context.Context) string {
	owner, _ := ctx.Value(ownerKey{}).(string)
	return owner
}

// ServerSettings configures a Server.
type ServerSettings struct {
	// Signer signs every message sent to agents. Agents in this design
	// require attestation, so a server without a signer can't manage them.
	Signer signing.Signer

	// Policy is pushed to every agent as its remote config.
	Policy *models.OpAMPAgentPolicy

	// PingInterval is the WebSocket keep-alive interval. Zero means 30s.
	PingInterval time.Duration
}

// Server is the server side of Thand's OpAMP fleet management.
type Server struct {
	fleet  *Fleet
	opamp  opampserver.OpAMPServer
	signer signing.Signer

	mu          sync.RWMutex
	policyBody  []byte
	policyHash  []byte
	connections map[types.Connection][]byte
}

// NewServer validates the settings and builds a Server. Call Attach to get
// the HTTP handler.
func NewServer(settings ServerSettings) (*Server, error) {
	if settings.Signer == nil {
		return nil, errors.New("opamp: a message signer is required")
	}

	body, hash, err := EncodePolicy(settings.Policy)
	if err != nil {
		return nil, err
	}

	return &Server{
		fleet:       NewFleet(),
		opamp:       opampserver.New(newLogger("opamp-server")),
		signer:      settings.Signer,
		policyBody:  body,
		policyHash:  hash,
		connections: make(map[types.Connection][]byte),
	}, nil
}

// Fleet returns the agent registry.
func (s *Server) Fleet() *Fleet {
	return s.fleet
}

// Attach returns the HTTP handler for the OpAMP endpoint and the ConnContext
// that the embedding http.Server must use for the plain-HTTP transport.
func (s *Server) Attach(settings ServerSettings) (http.HandlerFunc, opampserver.ConnContext, error) {
	pingInterval := settings.PingInterval
	if pingInterval <= 0 {
		pingInterval = 30 * time.Second
	}

	handler, connContext, err := s.opamp.Attach(opampserver.Settings{
		Callbacks: types.Callbacks{
			OnConnecting: s.onConnecting,
		},
		PayloadSigner:         s.signer,
		MaxMessageSize:        1 << 20,
		WebSocketPingInterval: pingInterval,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("opamp: failed to attach server: %w", err)
	}
	return http.HandlerFunc(handler), connContext, nil
}

// Stop closes every agent connection.
func (s *Server) Stop(ctx context.Context) error {
	return s.opamp.Stop(ctx)
}

// SetPolicy replaces the policy and pushes it to connected WebSocket agents.
// Agents on the HTTP transport pick it up on their next poll.
func (s *Server) SetPolicy(ctx context.Context, policy *models.OpAMPAgentPolicy) error {
	body, hash, err := EncodePolicy(policy)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.policyBody, s.policyHash = body, hash
	connections := make(map[types.Connection][]byte, len(s.connections))
	for conn, uid := range s.connections {
		connections[conn] = uid
	}
	s.mu.Unlock()

	for conn, uid := range connections {
		if len(uid) == 0 || !s.fleet.NeedsPolicy(uid, hash) {
			continue
		}
		message := &protobufs.ServerToAgent{InstanceUid: uid, RemoteConfig: s.remoteConfig()}
		if err := conn.Send(ctx, message); err != nil {
			logrus.WithError(err).WithField("instance_uid", instanceKey(uid)).
				Debugln("Could not push OpAMP policy; the agent gets it on its next message")
		}
	}
	return nil
}

func (s *Server) remoteConfig() *protobufs.AgentRemoteConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &protobufs.AgentRemoteConfig{
		Config: &protobufs.AgentConfigMap{
			ConfigMap: map[string]*protobufs.AgentConfigObject{
				PolicyConfigName: {
					Body:        s.policyBody,
					ContentType: PolicyContentType,
				},
			},
		},
		ConfigHash: s.policyHash,
	}
}

func (s *Server) currentPolicyHash() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policyHash
}

func (s *Server) onConnecting(request *http.Request) types.ConnectionResponse {
	owner := OwnerFromContext(request.Context())
	if len(owner) == 0 {
		return types.ConnectionResponse{Accept: false, HTTPStatusCode: http.StatusUnauthorized}
	}

	remoteAddr := request.RemoteAddr
	transport := TransportHTTP
	if strings.EqualFold(request.Header.Get("Upgrade"), "websocket") {
		transport = TransportWebSocket
	}

	callbacks := types.ConnectionCallbacks{
		OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
			return s.onMessage(conn, owner, remoteAddr, transport, message)
		},
	}
	// A plain-HTTP connection closes after every poll, so only a closed
	// WebSocket means the agent went away. HTTP agents go stale instead.
	if transport == TransportWebSocket {
		callbacks.OnConnectionClose = s.onConnectionClose
	} else {
		callbacks.OnConnectionClose = s.forgetConnection
	}

	return types.ConnectionResponse{Accept: true, ConnectionCallbacks: callbacks}
}

func (s *Server) onMessage(conn types.Connection, owner, remoteAddr, transport string, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
	uid := message.GetInstanceUid()
	response := &protobufs.ServerToAgent{InstanceUid: uid}

	if len(uid) != 16 {
		response.ErrorResponse = &protobufs.ServerErrorResponse{
			Type:         protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest,
			ErrorMessage: "instance_uid must be 16 bytes",
		}
		return response
	}

	record, err := s.fleet.Observe(owner, remoteAddr, transport, message)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"instance_uid": instanceKey(uid),
			"owner":        owner,
		}).Warnln("Rejected OpAMP message")
		response.ErrorResponse = &protobufs.ServerErrorResponse{
			Type:         protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest,
			ErrorMessage: err.Error(),
		}
		return response
	}

	s.mu.Lock()
	s.connections[conn] = uid
	s.mu.Unlock()

	if message.GetAgentDisconnect() != nil {
		s.fleet.Disconnected(uid)
		return response
	}

	// An agent we know nothing about (first contact, or the server
	// restarted) is asked to send its full state.
	if record.Identifying == nil || record.capabilities == 0 {
		response.Flags = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
	}

	if s.fleet.NeedsPolicy(uid, s.currentPolicyHash()) {
		response.RemoteConfig = s.remoteConfig()
	}

	return response
}

func (s *Server) forgetConnection(conn types.Connection) {
	s.mu.Lock()
	delete(s.connections, conn)
	s.mu.Unlock()
}

func (s *Server) onConnectionClose(conn types.Connection) {
	s.mu.Lock()
	uid, ok := s.connections[conn]
	delete(s.connections, conn)
	s.mu.Unlock()

	if ok && len(uid) > 0 {
		s.fleet.Disconnected(uid)
	}
}
