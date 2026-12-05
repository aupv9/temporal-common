// Package codec encrypts Temporal payloads before they leave the process, so
// workflow and activity inputs, results, signals, memos and (through the
// failure converter) error messages are stored encrypted in Temporal history.
//
// Wire it through temporalcommon.Config.Encryption; use NewCodecHTTPHandler to
// run a codec server so the Temporal UI/CLI can display decrypted payloads.
package codec

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"sync"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

const (
	// MetadataEncoding is the payload "encoding" metadata value of encrypted payloads.
	MetadataEncoding = "binary/encrypted"

	// MetadataKeyID is the payload metadata key holding the ID of the key that
	// encrypted it, so payloads written before a key rotation still decrypt.
	MetadataKeyID = "encryption-key-id"

	metadataEncodingKey = "encoding"
	keySize             = 32 // AES-256
)

// KeyProvider supplies AES-256 keys by ID. Encryption always uses the current
// key; decryption looks up whichever key encrypted the payload, so rotating
// keys means: add the new key, make it current, keep old keys until no
// workflow history still references them.
//
// Implementations must be safe for concurrent use. Back them with a KMS or
// secret manager in production; never hard-code keys.
type KeyProvider interface {
	// CurrentKeyID returns the ID of the key new payloads are encrypted with.
	CurrentKeyID() string

	// Key returns the 32-byte key for id, or an error if id is unknown.
	Key(id string) ([]byte, error)
}

// StaticKeyProvider is a KeyProvider over a fixed set of keys, e.g. loaded
// from a secret manager at startup.
type StaticKeyProvider struct {
	current string
	keys    map[string][]byte
}

// NewStaticKeyProvider returns a provider that encrypts with keys[currentKeyID]
// and decrypts with any key in keys. Every key must be 32 bytes (AES-256).
// The map and keys are copied.
func NewStaticKeyProvider(currentKeyID string, keys map[string][]byte) (*StaticKeyProvider, error) {
	if currentKeyID == "" {
		return nil, errors.New("codec: current key ID is required")
	}
	if _, ok := keys[currentKeyID]; !ok {
		return nil, fmt.Errorf("codec: current key %q is not in keys", currentKeyID)
	}
	copied := make(map[string][]byte, len(keys))
	for id, k := range keys {
		if len(k) != keySize {
			return nil, fmt.Errorf("codec: key %q must be %d bytes (AES-256), got %d", id, keySize, len(k))
		}
		copied[id] = append([]byte(nil), k...)
	}
	return &StaticKeyProvider{current: currentKeyID, keys: copied}, nil
}

// CurrentKeyID implements KeyProvider.
func (p *StaticKeyProvider) CurrentKeyID() string { return p.current }

// Key implements KeyProvider.
func (p *StaticKeyProvider) Key(id string) ([]byte, error) {
	k, ok := p.keys[id]
	if !ok {
		return nil, fmt.Errorf("codec: unknown encryption key %q", id)
	}
	return k, nil
}

// NewEncryptionCodec returns a PayloadCodec that encrypts each payload
// (data and metadata) with AES-256-GCM under the provider's current key and a
// random nonce. The key ID is stored in the payload metadata and
// authenticated, so swapping it makes decryption fail.
//
// Decode passes through payloads that are not encrypted, so existing
// unencrypted histories keep working after encryption is turned on. It fails
// on an unknown key ID or a tampered payload instead of returning garbage.
func NewEncryptionCodec(keys KeyProvider) converter.PayloadCodec {
	return &encryptionCodec{keys: keys}
}

type encryptionCodec struct {
	keys  KeyProvider
	aeads sync.Map // key ID → cipher.AEAD
}

func (c *encryptionCodec) aead(id string) (cipher.AEAD, error) {
	if a, ok := c.aeads.Load(id); ok {
		return a.(cipher.AEAD), nil
	}
	key, err := c.keys.Key(id)
	if err != nil {
		return nil, err
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("codec: key %q must be %d bytes (AES-256), got %d", id, keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("codec: key %q: %w", id, err)
	}
	a, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("codec: key %q: %w", id, err)
	}
	c.aeads.Store(id, a)
	return a, nil
}

// Encode implements converter.PayloadCodec.
func (c *encryptionCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	id := c.keys.CurrentKeyID()
	a, err := c.aead(id)
	if err != nil {
		return nil, err
	}
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		plain, err := proto.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("codec: marshal payload: %w", err)
		}
		nonce := make([]byte, a.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return nil, fmt.Errorf("codec: generate nonce: %w", err)
		}
		out[i] = &commonpb.Payload{
			Metadata: map[string][]byte{
				metadataEncodingKey: []byte(MetadataEncoding),
				MetadataKeyID:       []byte(id),
			},
			Data: a.Seal(nonce, nonce, plain, []byte(id)),
		}
	}
	return out, nil
}

// Decode implements converter.PayloadCodec.
func (c *encryptionCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if string(p.GetMetadata()[metadataEncodingKey]) != MetadataEncoding {
			out[i] = p // not encrypted (written before encryption was enabled)
			continue
		}
		id := string(p.GetMetadata()[MetadataKeyID])
		a, err := c.aead(id)
		if err != nil {
			return nil, err
		}
		data := p.GetData()
		if len(data) < a.NonceSize()+a.Overhead() {
			return nil, errors.New("codec: encrypted payload is truncated")
		}
		nonce, sealed := data[:a.NonceSize()], data[a.NonceSize():]
		plain, err := a.Open(nil, nonce, sealed, []byte(id))
		if err != nil {
			return nil, fmt.Errorf("codec: cannot decrypt payload with key %q (wrong key or tampered data)", id)
		}
		decoded := &commonpb.Payload{}
		if err := proto.Unmarshal(plain, decoded); err != nil {
			return nil, fmt.Errorf("codec: unmarshal decrypted payload: %w", err)
		}
		out[i] = decoded
	}
	return out, nil
}

// NewDataConverter wraps the SDK's default data converter with the encryption codec.
func NewDataConverter(keys KeyProvider) converter.DataConverter {
	return converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), NewEncryptionCodec(keys))
}

// NewCodecHTTPHandler serves the Temporal codec-server protocol (POST /encode
// and /decode) so the Temporal UI and CLI can show decrypted payloads.
//
// It decrypts anything it is sent: put it behind authentication and TLS, and
// expose it only to the people allowed to read workflow data. When the
// Temporal Web UI calls it from the browser, also configure CORS for the UI
// origin in front of this handler.
func NewCodecHTTPHandler(codecs ...converter.PayloadCodec) http.Handler {
	return converter.NewPayloadCodecHTTPHandler(codecs...)
}
