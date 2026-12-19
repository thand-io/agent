package temporal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/sirupsen/logrus"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

const (
	// PayloadSigningEncoding marks a payload wrapped and signed by
	// PayloadSigningCodec. The wrapped payload is stored, proto-encoded, in Data.
	PayloadSigningEncoding = "binary/thand-signed"

	payloadSignatureMetadataKey = "thand-signature"
	payloadKeyIDMetadataKey     = "thand-key-id"

	// payloadSigningKeyContext separates this key from any other use of the
	// server secret (cookies, session codes).
	payloadSigningKeyContext = "thand-temporal-payload-signing-v1"
)

// PayloadSigningCodec signs every Temporal payload this process writes and
// verifies every payload it reads. Workflow inputs, signals, activity and child
// workflow arguments all pass through it.
//
// Holding the Temporal namespace credentials is therefore not enough to drive
// a workflow: a payload written by any client without the server secret is
// rejected when the worker decodes it, so it cannot start an elevation, resume
// one with altered state, send an approval event or call a provider's
// authorize-role workflow directly.
type PayloadSigningCodec struct {
	key           []byte
	keyID         string
	allowUnsigned bool
}

var _ converter.PayloadCodec = (*PayloadSigningCodec)(nil)

// NewPayloadSigningCodec derives the signing key from the server secret.
// allowUnsigned lets payloads without a signature through, with a warning. It
// exists only to drain workflows started before signing was enabled and must
// not be left on.
func NewPayloadSigningCodec(secret string, allowUnsigned bool) (*PayloadSigningCodec, error) {
	if len(secret) == 0 {
		return nil, fmt.Errorf("temporal payload signing requires a server secret")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payloadSigningKeyContext))
	key := mac.Sum(nil)

	keyHash := sha256.Sum256(key)

	return &PayloadSigningCodec{
		key:           key,
		keyID:         hex.EncodeToString(keyHash[:4]),
		allowUnsigned: allowUnsigned,
	}, nil
}

func (c *PayloadSigningCodec) sign(data []byte) []byte {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(PayloadSigningEncoding))
	mac.Write([]byte{0})
	mac.Write(data)
	return mac.Sum(nil)
}

// Encode wraps each payload and attaches an HMAC-SHA256 signature over it.
func (c *PayloadSigningCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))

	for i, p := range payloads {
		data, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal temporal payload for signing: %w", err)
		}

		result[i] = &commonpb.Payload{
			Metadata: map[string][]byte{
				converter.MetadataEncoding:  []byte(PayloadSigningEncoding),
				payloadSignatureMetadataKey: c.sign(data),
				payloadKeyIDMetadataKey:     []byte(c.keyID),
			},
			Data: data,
		}
	}

	return result, nil
}

// Decode verifies and unwraps each payload. A payload that is unsigned, or
// whose signature does not match, is an error.
func (c *PayloadSigningCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))

	for i, p := range payloads {
		if string(p.GetMetadata()[converter.MetadataEncoding]) != PayloadSigningEncoding {
			if c.allowUnsigned {
				logrus.Warn("Accepting unsigned Temporal payload because allow_unsigned_payloads is enabled")
				result[i] = p
				continue
			}
			return nil, fmt.Errorf("rejected unsigned temporal payload: payloads must be signed with the server secret")
		}

		signature := p.GetMetadata()[payloadSignatureMetadataKey]
		if len(signature) == 0 || !hmac.Equal(signature, c.sign(p.GetData())) {
			return nil, fmt.Errorf("rejected temporal payload: signature does not match (key id %q, expected %q)",
				string(p.GetMetadata()[payloadKeyIDMetadataKey]), c.keyID)
		}

		inner := &commonpb.Payload{}
		if err := proto.Unmarshal(p.GetData(), inner); err != nil {
			return nil, fmt.Errorf("failed to unmarshal signed temporal payload: %w", err)
		}

		result[i] = inner
	}

	return result, nil
}
