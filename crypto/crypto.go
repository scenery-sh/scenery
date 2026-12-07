// Package crypto provides authenticated application-secret sealing backed by
// the Scenery Host. Sealing keys live exclusively in the Host process; workers
// request Seal and Open operations scoped to their service, tenant, purpose,
// and optional additional authenticated data (AAD).
package crypto

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"strings"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

const (
	envelopeVersion  byte = 1
	keyIDBytes            = 4
	nonceBytes            = 12
	minEnvelopeBytes      = 1 + keyIDBytes + nonceBytes + 16
	maxPlaintextSize      = 64 << 10
)

type options struct {
	tenantID string
}

// Option configures a Seal or Open call.
type Option func(*options)

// WithTenantID binds a Seal or Open operation to an explicit tenant ID.
// Use this in background workers, durable jobs, or schedules that run without
// an authenticated user session. When a request already carries an
// authenticated tenant principal, the Host rejects attempts to override it with
// a different tenant ID.
func WithTenantID(tenantID string) Option {
	return func(o *options) {
		o.tenantID = strings.TrimSpace(tenantID)
	}
}

// Seal encrypts plaintext using the Host-managed symmetric sealing key.
// The resulting versioned ciphertext envelope is cryptographically bound to
// the calling service, effective tenant, purpose, and aad.
func Seal(ctx context.Context, purpose, aad string, plaintext []byte, opts ...Option) ([]byte, error) {
	if err := validateInputs(purpose, aad); err != nil {
		return nil, err
	}
	if len(plaintext) > maxPlaintextSize {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("plaintext exceeds maximum size of 64 KiB").Err()
	}
	var cfg options
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if ring, ok := testKeysFromContext(ctx); ok {
		return ring.seal(cfg.tenantID, purpose, aad, plaintext)
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return nil, errs.B().Code(errs.Unavailable).Msg("crypto capability requires the scenery runtime").Err()
	}
	return host.SealSecret(ctx, strings.TrimSpace(purpose), aad, cfg.tenantID, plaintext)
}

// Open authenticates and decrypts ciphertext previously produced by Seal under
// the same service, effective tenant, purpose, and aad.
func Open(ctx context.Context, purpose, aad string, ciphertext []byte, opts ...Option) ([]byte, error) {
	if err := validateInputs(purpose, aad); err != nil {
		return nil, err
	}
	if len(ciphertext) < minEnvelopeBytes {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("ciphertext authentication failed").Err()
	}
	var cfg options
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if ring, ok := testKeysFromContext(ctx); ok {
		return ring.open(cfg.tenantID, purpose, aad, ciphertext)
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return nil, errs.B().Code(errs.Unavailable).Msg("crypto capability requires the scenery runtime").Err()
	}
	return host.OpenSecret(ctx, strings.TrimSpace(purpose), aad, cfg.tenantID, ciphertext)
}

func validateInputs(purpose, aad string) error {
	trimmed := strings.TrimSpace(purpose)
	if trimmed == "" || len(trimmed) > 128 {
		return errs.B().Code(errs.InvalidArgument).Msg("crypto purpose must be 1 to 128 characters").Err()
	}
	for _, r := range trimmed {
		if r < 0x20 || r > 0x7e {
			return errs.B().Code(errs.InvalidArgument).Msg("crypto purpose must contain printable ASCII characters").Err()
		}
	}
	if len(aad) > 1024 || strings.IndexByte(aad, 0) >= 0 {
		return errs.B().Code(errs.InvalidArgument).Msg("crypto aad must be at most 1024 bytes without NUL bytes").Err()
	}
	return nil
}

type testKeyRingKey struct{}

type testKeyRing struct {
	service  string
	primary  []byte
	previous []byte
}

// NewTestKey generates a random 32-byte AES-256 key for use with WithTestKey
// in unit tests that run outside the Scenery Host.
func NewTestKey() []byte {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		panic("crypto: generate test key: " + err.Error())
	}
	return key
}

// WithTestKey attaches an in-process 32-byte sealing key to ctx so unit tests
// can exercise Seal and Open with the exact same envelope format and AAD
// binding without starting a Scenery Host.
func WithTestKey(ctx context.Context, key []byte, service ...string) context.Context {
	svc := "test/service/default"
	if len(service) > 0 && strings.TrimSpace(service[0]) != "" {
		svc = strings.TrimSpace(service[0])
	}
	ring := testKeyRing{
		service: svc,
		primary: append([]byte(nil), key...),
	}
	if existing, ok := testKeysFromContext(ctx); ok && len(existing.previous) > 0 {
		ring.previous = existing.previous
	}
	return context.WithValue(ctx, testKeyRingKey{}, ring)
}

// WithTestPreviousKey attaches a secondary 32-byte decryption key to ctx for
// testing zero-downtime key rotation alongside WithTestKey.
func WithTestPreviousKey(ctx context.Context, previous []byte) context.Context {
	ring, _ := testKeysFromContext(ctx)
	if ring.service == "" {
		ring.service = "test/service/default"
	}
	ring.previous = append([]byte(nil), previous...)
	return context.WithValue(ctx, testKeyRingKey{}, ring)
}

func testKeysFromContext(ctx context.Context) (testKeyRing, bool) {
	if ctx == nil {
		return testKeyRing{}, false
	}
	ring, ok := ctx.Value(testKeyRingKey{}).(testKeyRing)
	return ring, ok
}

func (r testKeyRing) seal(tenantID, purpose, aad string, plaintext []byte) ([]byte, error) {
	if len(r.primary) != 32 {
		return nil, errs.B().Code(errs.Unavailable).Msg("crypto test key must be 32 bytes").Err()
	}
	block, err := aes.NewCipher(r.primary)
	if err != nil {
		return nil, errs.B().Code(errs.Internal).Msg("initialize test cipher").Err()
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errs.B().Code(errs.Internal).Msg("initialize test gcm").Err()
	}
	nonce := make([]byte, nonceBytes)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, errs.B().Code(errs.Internal).Msg("generate nonce").Err()
	}
	keyID := keyFingerprint(r.primary)
	boundAAD := buildCanonicalAAD(r.service, tenantID, strings.TrimSpace(purpose), aad)
	sealed := gcm.Seal(nil, nonce, plaintext, boundAAD)
	out := make([]byte, 0, 1+keyIDBytes+nonceBytes+len(sealed))
	out = append(out, envelopeVersion)
	out = append(out, keyID[:]...)
	out = append(out, nonce...)
	out = append(out, sealed...)
	return out, nil
}

func (r testKeyRing) open(tenantID, purpose, aad string, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < minEnvelopeBytes || ciphertext[0] != envelopeVersion {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("ciphertext authentication failed").Err()
	}
	keyID := ciphertext[1 : 1+keyIDBytes]
	nonce := ciphertext[1+keyIDBytes : 1+keyIDBytes+nonceBytes]
	body := ciphertext[1+keyIDBytes+nonceBytes:]
	boundAAD := buildCanonicalAAD(r.service, tenantID, strings.TrimSpace(purpose), aad)
	for _, candidate := range [][]byte{r.primary, r.previous} {
		if len(candidate) != 32 {
			continue
		}
		fp := keyFingerprint(candidate)
		if !bytes.Equal(fp[:], keyID) {
			continue
		}
		block, err := aes.NewCipher(candidate)
		if err != nil {
			continue
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			continue
		}
		plain, err := gcm.Open(nil, nonce, body, boundAAD)
		if err == nil {
			return plain, nil
		}
	}
	return nil, errs.B().Code(errs.InvalidArgument).Msg("ciphertext authentication failed").Err()
}

func keyFingerprint(rawKey []byte) [keyIDBytes]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("scenery-crypto-key-id:"))
	_, _ = h.Write(rawKey)
	sum := h.Sum(nil)
	var id [keyIDBytes]byte
	copy(id[:], sum[:keyIDBytes])
	return id
}

func buildCanonicalAAD(service, tenantID, purpose, aad string) []byte {
	parts := []string{service, tenantID, purpose, aad}
	size := len("scenery-crypto-v1")
	for _, p := range parts {
		size += 4 + len(p)
	}
	out := make([]byte, 0, size)
	out = append(out, "scenery-crypto-v1"...)
	var lenBuf [4]byte
	for _, p := range parts {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(p)))
		out = append(out, lenBuf[:]...)
		out = append(out, p...)
	}
	return out
}
