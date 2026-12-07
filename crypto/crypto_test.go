package crypto

import (
	"bytes"
	"context"
	"testing"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

func TestSealAndOpenRoundTripAndBinding(t *testing.T) {
	key := NewTestKey()
	ctx := WithTestKey(context.Background(), key, "webhooks/service/webhooks")

	plaintext := []byte("whsec_live_super_secret")
	ct, err := Seal(ctx, "webhook_secret", "endpoint:ep_123", plaintext, WithTenantID("tenant-a"))
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if bytes.Contains(ct, plaintext) {
		t.Fatal("ciphertext leaked plaintext bytes")
	}

	got, err := Open(ctx, "webhook_secret", "endpoint:ep_123", ct, WithTenantID("tenant-a"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("Open = %q, want %q", got, plaintext)
	}

	// Wrong tenant must fail.
	if _, err := Open(ctx, "webhook_secret", "endpoint:ep_123", ct, WithTenantID("tenant-b")); err == nil {
		t.Fatal("expected cross-tenant Open to fail")
	}
	// Wrong purpose must fail.
	if _, err := Open(ctx, "oauth_token", "endpoint:ep_123", ct, WithTenantID("tenant-a")); err == nil {
		t.Fatal("expected wrong purpose Open to fail")
	}
	// Wrong AAD must fail.
	if _, err := Open(ctx, "webhook_secret", "endpoint:ep_999", ct, WithTenantID("tenant-a")); err == nil {
		t.Fatal("expected wrong AAD Open to fail")
	}
	// Wrong service must fail.
	otherSvcCtx := WithTestKey(context.Background(), key, "billing/service/billing")
	if _, err := Open(otherSvcCtx, "webhook_secret", "endpoint:ep_123", ct, WithTenantID("tenant-a")); err == nil {
		t.Fatal("expected cross-service Open to fail")
	}
	// Tampered ciphertext must fail.
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := Open(ctx, "webhook_secret", "endpoint:ep_123", tampered, WithTenantID("tenant-a")); err == nil {
		t.Fatal("expected tampered ciphertext Open to fail")
	}
}

func TestKeyRotationWithTestPreviousKey(t *testing.T) {
	oldKey := NewTestKey()
	newKey := NewTestKey()

	oldCtx := WithTestKey(context.Background(), oldKey, "webhooks/service/webhooks")
	ct, err := Seal(oldCtx, "webhook_secret", "ep_1", []byte("secret-v1"), WithTenantID("tenant-a"))
	if err != nil {
		t.Fatalf("Seal with old key failed: %v", err)
	}

	rotatedCtx := WithTestPreviousKey(WithTestKey(context.Background(), newKey, "webhooks/service/webhooks"), oldKey)
	got, err := Open(rotatedCtx, "webhook_secret", "ep_1", ct, WithTenantID("tenant-a"))
	if err != nil {
		t.Fatalf("Open with rotated key ring failed: %v", err)
	}
	if string(got) != "secret-v1" {
		t.Fatalf("Open = %q, want %q", got, "secret-v1")
	}

	// Sealing under rotatedCtx uses newKey, which cannot be opened by oldCtx alone.
	ct2, err := Seal(rotatedCtx, "webhook_secret", "ep_1", []byte("secret-v2"), WithTenantID("tenant-a"))
	if err != nil {
		t.Fatalf("Seal with rotated key failed: %v", err)
	}
	if _, err := Open(oldCtx, "webhook_secret", "ep_1", ct2, WithTenantID("tenant-a")); err == nil {
		t.Fatal("expected ciphertext sealed under newKey to fail under oldKey alone")
	}
}

type mockCryptoHost struct {
	appsdk.Host
	sealFn func(ctx context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error)
	openFn func(ctx context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error)
}

func (m mockCryptoHost) SealSecret(ctx context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error) {
	return m.sealFn(ctx, purpose, aad, tenantID, plaintext)
}

func (m mockCryptoHost) OpenSecret(ctx context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error) {
	return m.openFn(ctx, purpose, aad, tenantID, ciphertext)
}

func TestSealAndOpenDelegateToAppsdkHost(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })

	var capturedPurpose, capturedAAD, capturedTenant string
	appsdk.RegisterHost(mockCryptoHost{
		sealFn: func(_ context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error) {
			capturedPurpose, capturedAAD, capturedTenant = purpose, aad, tenantID
			return append([]byte("sealed:"), plaintext...), nil
		},
		openFn: func(_ context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error) {
			return bytes.TrimPrefix(ciphertext, []byte("sealed:")), nil
		},
	})

	ct, err := Seal(context.Background(), "  webhook_secret ", "ep_1", []byte("abc"), WithTenantID(" t_1 "))
	if err != nil {
		t.Fatalf("Seal via host failed: %v", err)
	}
	if capturedPurpose != "webhook_secret" || capturedAAD != "ep_1" || capturedTenant != "t_1" {
		t.Fatalf("unexpected captured args: purpose=%q aad=%q tenant=%q", capturedPurpose, capturedAAD, capturedTenant)
	}
	// Open rejects short envelopes before calling host.
	if _, err := Open(context.Background(), "webhook_secret", "ep_1", ct); err == nil {
		t.Fatal("expected short ciphertext to be rejected")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.InvalidArgument {
		t.Fatalf("unexpected error: %v", err)
	}
}
