package grants

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// AgentKeyRecord is one agent's enrolled attestation key.
type AgentKeyRecord struct {
	// SystemID is the agent's client identifier: its system workflow ID and
	// task queue, and the device ID a grant names.
	SystemID string `json:"system_id"`
	// PublicKey is the agent's attestation key, PEM-encoded.
	PublicKey string `json:"public_key"`
	// EnrolledBy is the authorised user whose session registered the key.
	EnrolledBy string    `json:"enrolled_by"`
	EnrolledAt time.Time `json:"enrolled_at"`
}

// AgentKeyStore keeps enrolled agent keys on the server. Implementations only
// persist records; the enrollment rules are in EnrollAgentKey.
type AgentKeyStore interface {
	// Get returns the record for systemID, or nil if there is none.
	Get(ctx context.Context, systemID string) (*AgentKeyRecord, error)
	// Put stores record, replacing any record for the same system ID.
	Put(ctx context.Context, record AgentKeyRecord) error
}

var (
	// ErrAgentKeyOwnedByAnotherUser is returned when a user tries to replace
	// a key another user enrolled for the same system ID.
	ErrAgentKeyOwnedByAnotherUser = errors.New("this agent's key was enrolled by another user")
	// ErrNoAgentKeyStore is returned when the server has nowhere to keep keys.
	ErrNoAgentKeyStore = errors.New("the server has no agent key store")
	// ErrAgentKeyStore wraps a failure to read or write the store.
	ErrAgentKeyStore = errors.New("agent key store")
)

var systemIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// NormalizeSystemID lower-cases and checks a system identifier, so it is safe
// to use as a storage key.
func NormalizeSystemID(systemID string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(systemID))
	if !systemIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid system identifier %q", systemID)
	}
	return id, nil
}

// EnrollResult says what EnrollAgentKey did.
type EnrollResult string

const (
	EnrollCreated   EnrollResult = "created"
	EnrollUnchanged EnrollResult = "unchanged"
	EnrollReplaced  EnrollResult = "replaced"
)

// EnrollAgentKey records publicKey for systemID on behalf of user.
//
// The caller must already have checked that user came from an authenticated
// session and is authorised to enroll agents; this is the only path by which
// a key is accepted. A key is bound to the system ID and the user who
// enrolled it. The same user may replace their own agent's key (for example
// after the agent's state was wiped). Any other user is refused with
// ErrAgentKeyOwnedByAnotherUser until an administrator removes the record.
func EnrollAgentKey(ctx context.Context, store AgentKeyStore, systemID, publicKey, user string, now time.Time) (EnrollResult, error) {
	if store == nil {
		return "", ErrNoAgentKeyStore
	}
	id, err := NormalizeSystemID(systemID)
	if err != nil {
		return "", err
	}
	user = strings.TrimSpace(user)
	if user == "" {
		return "", fmt.Errorf("enrolling an agent key needs an authenticated user")
	}
	key, err := ParsePublicKey(publicKey)
	if err != nil {
		return "", fmt.Errorf("agent key: %w", err)
	}
	encoded, err := EncodePublicKey(key)
	if err != nil {
		return "", err
	}

	existing, err := store.Get(ctx, id)
	if err != nil {
		return "", fmt.Errorf("%w: reading enrolled agent key: %w", ErrAgentKeyStore, err)
	}
	result := EnrollCreated
	if existing != nil {
		if !strings.EqualFold(existing.EnrolledBy, user) {
			return "", ErrAgentKeyOwnedByAnotherUser
		}
		if old, err := ParsePublicKey(existing.PublicKey); err == nil && old.Equal(key) {
			return EnrollUnchanged, nil
		}
		result = EnrollReplaced
	}

	if err := store.Put(ctx, AgentKeyRecord{
		SystemID:   id,
		PublicKey:  encoded,
		EnrolledBy: user,
		EnrolledAt: now.UTC(),
	}); err != nil {
		return "", fmt.Errorf("%w: storing enrolled agent key: %w", ErrAgentKeyStore, err)
	}
	return result, nil
}

// AgentPublicKeyFor returns the enrolled key for systemID, PEM-encoded, or ""
// when the agent has not registered one.
func (r *Runtime) AgentPublicKeyFor(ctx context.Context, systemID string) (string, error) {
	if r == nil || r.AgentKeys == nil {
		return "", nil
	}
	id, err := NormalizeSystemID(systemID)
	if err != nil {
		return "", err
	}
	record, err := r.AgentKeys.Get(ctx, id)
	if err != nil || record == nil {
		return "", err
	}
	if _, err := ParsePublicKey(record.PublicKey); err != nil {
		return "", fmt.Errorf("enrolled key for %q: %w", id, err)
	}
	return record.PublicKey, nil
}

// Sealer encrypts and authenticates records at rest. The server's encryption
// service (models.EncryptionImpl) satisfies it.
type Sealer interface {
	Encrypt(ctx context.Context, plainText []byte) ([]byte, error)
	Decrypt(ctx context.Context, cipherText []byte) ([]byte, error)
}

// SecretBackend persists sealed records by name. The server's vault service
// (models.VaultImpl) satisfies it.
type SecretBackend interface {
	GetSecret(key string) ([]byte, error)
	StoreSecret(key string, value []byte) error
}

// ErrSecretNotFound is what a SecretBackend returns, wrapped or not, for a
// name it does not hold. Backends that cannot tell "missing" from other
// errors make Get fail closed.
var ErrSecretNotFound = errors.New("secret not found")

// SealedAgentKeyStore keeps each agent's record sealed with the server's
// encryption service, in the server's vault or, with no shared vault, in a
// directory on the server. Sealing means a record edited at rest no longer
// decrypts, so it is refused rather than trusted.
type SealedAgentKeyStore struct {
	sealer  func() Sealer
	backend SecretBackend
	// notFound reports whether a backend error means the record is absent.
	notFound func(error) bool
}

// NewSealedAgentKeyStore returns a store over backend. sealer is looked up on
// each call, so the store can be built before the encryption service starts.
func NewSealedAgentKeyStore(sealer func() Sealer, backend SecretBackend, notFound func(error) bool) *SealedAgentKeyStore {
	if notFound == nil {
		notFound = func(err error) bool { return errors.Is(err, ErrSecretNotFound) }
	}
	return &SealedAgentKeyStore{sealer: sealer, backend: backend, notFound: notFound}
}

func agentKeySecretName(systemID string) string {
	return "thand-agent-key-" + systemID
}

func (s *SealedAgentKeyStore) Get(ctx context.Context, systemID string) (*AgentKeyRecord, error) {
	sealer := s.sealer()
	if sealer == nil {
		return nil, fmt.Errorf("the encryption service is not available")
	}
	sealed, err := s.backend.GetSecret(agentKeySecretName(systemID))
	if err != nil {
		if s.notFound(err) {
			return nil, nil
		}
		return nil, err
	}
	plain, err := sealer.Decrypt(ctx, sealed)
	if err != nil {
		return nil, fmt.Errorf("enrolled key for %q does not decrypt: %w", systemID, err)
	}
	var record AgentKeyRecord
	if err := json.Unmarshal(plain, &record); err != nil {
		return nil, fmt.Errorf("enrolled key for %q: %w", systemID, err)
	}
	if record.SystemID != systemID {
		return nil, fmt.Errorf("enrolled key record for %q names %q", systemID, record.SystemID)
	}
	return &record, nil
}

func (s *SealedAgentKeyStore) Put(ctx context.Context, record AgentKeyRecord) error {
	sealer := s.sealer()
	if sealer == nil {
		return fmt.Errorf("the encryption service is not available")
	}
	plain, err := json.Marshal(record)
	if err != nil {
		return err
	}
	sealed, err := sealer.Encrypt(ctx, plain)
	if err != nil {
		return err
	}
	return s.backend.StoreSecret(agentKeySecretName(record.SystemID), sealed)
}

// DirSecretBackend is a SecretBackend that keeps one file per name in a
// directory (mode 0700, files 0600). It is the fallback when the server has no
// shared vault, and it is only shared across servers if the directory is.
type DirSecretBackend struct {
	mu  sync.Mutex
	dir string
}

func NewDirSecretBackend(dir string) *DirSecretBackend {
	return &DirSecretBackend{dir: dir}
}

func (d *DirSecretBackend) GetSecret(key string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(d.dir, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrSecretNotFound
	}
	return data, err
}

func (d *DirSecretBackend) StoreSecret(key string, value []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.dir, key+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(value); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(d.dir, key))
}

// MemoryAgentKeyStore is an in-process AgentKeyStore for tests.
type MemoryAgentKeyStore struct {
	mu      sync.Mutex
	records map[string]AgentKeyRecord
}

func NewMemoryAgentKeyStore() *MemoryAgentKeyStore {
	return &MemoryAgentKeyStore{records: map[string]AgentKeyRecord{}}
}

func (m *MemoryAgentKeyStore) Get(_ context.Context, systemID string) (*AgentKeyRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[systemID]
	if !ok {
		return nil, nil
	}
	return &record, nil
}

func (m *MemoryAgentKeyStore) Put(_ context.Context, record AgentKeyRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[record.SystemID] = record
	return nil
}

// EnrollKey is a test helper: it enrolls key directly.
func (m *MemoryAgentKeyStore) EnrollKey(systemID string, key ed25519.PublicKey, user string) error {
	encoded, err := EncodePublicKey(key)
	if err != nil {
		return err
	}
	return m.Put(context.Background(), AgentKeyRecord{SystemID: systemID, PublicKey: encoded, EnrolledBy: user})
}
