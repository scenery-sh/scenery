package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/authbridge"
)

type UID string

type authDataContextKey struct{}

func init() {
	authbridge.Register(authbridge.Provider{
		UserID: func() (string, bool) {
			uid, ok := UserID()
			return string(uid), ok
		},
		Data: func() any {
			return Data()
		},
		CurrentData: func() (any, bool) {
			data, ok := CurrentAuthData()
			return data, ok
		},
		TenantID: tenantIDFromAuthData,
	})
	authbridge.RegisterDataCodec(authbridge.DataCodec{
		Kind: "scenery.auth.standard",
		Encode: func(data any) ([]byte, bool, error) {
			typed, ok := data.(*AuthData)
			if !ok || typed == nil {
				return nil, false, nil
			}
			raw, err := json.Marshal(typed)
			return raw, true, err
		},
		Decode: func(raw []byte) (any, error) {
			var data AuthData
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&data); err != nil {
				return nil, err
			}
			return &data, nil
		},
	})
}

func UserID() (UID, bool) {
	info, ok := currentAuth()
	if !ok || info.UID == "" {
		return "", false
	}
	return UID(info.UID), true
}

func Data() any {
	info, ok := currentAuth()
	if !ok {
		return nil
	}
	return info.Data
}

func currentAuth() (appsdk.Auth, bool) {
	host := appsdk.CurrentHost()
	if host == nil {
		return appsdk.Auth{}, false
	}
	return host.CurrentAuth()
}

func CurrentAuthData() (*AuthData, bool) {
	data, ok := Data().(*AuthData)
	return data, ok && data != nil
}

// CurrentAuditIdentity returns the authenticated request's complete,
// impersonation-aware audit identity.
func CurrentAuditIdentity(ctx context.Context) (AuditIdentity, error) {
	data, ok := currentAuthDataFromContext(ctx)
	if !ok {
		return AuditIdentity{}, unauthenticated("authentication required")
	}
	return data.AuditIdentity(), nil
}

// RequireOperator asserts that the current request carries a live superadmin
// session with active operator mode. Services use this as a defense-in-depth
// check alongside std.authorization.operator in .scn.
func RequireOperator(ctx context.Context) (*AuthData, error) {
	data, ok := currentAuthDataFromContext(ctx)
	if !ok || data == nil {
		return nil, unauthenticated("authentication required")
	}
	if !data.IsOperator() {
		return nil, permissionDenied("active operator mode is required")
	}
	return data, nil
}

// RequireOrgOwner asserts that the current request holds the live organization
// owner role in its active tenant. Services use this as a defense-in-depth
// check alongside std.authorization.org_owner in .scn.
func RequireOrgOwner(ctx context.Context) (*AuthData, error) {
	data, ok := currentAuthDataFromContext(ctx)
	if !ok || data == nil {
		return nil, unauthenticated("authentication required")
	}
	if !data.IsOrgOwner() {
		return nil, permissionDenied("organization owner role is required")
	}
	return data, nil
}

func WithContext(ctx context.Context, uid UID, data any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if host := appsdk.CurrentHost(); host != nil {
		ctx = host.WithAuth(ctx, appsdk.Auth{UID: string(uid), Data: data})
	}
	if authData, ok := data.(*AuthData); ok && authData != nil {
		ctx = context.WithValue(ctx, authDataContextKey{}, authData)
	}
	return ctx
}

func currentAuthDataFromContext(ctx context.Context) (*AuthData, bool) {
	if data, ok := CurrentAuthData(); ok {
		return data, true
	}
	if ctx == nil {
		return nil, false
	}
	data, ok := ctx.Value(authDataContextKey{}).(*AuthData)
	return data, ok && data != nil
}

func tenantIDFromAuthData(data any) (string, bool) {
	switch data := data.(type) {
	case *AuthData:
		if data == nil {
			return "", false
		}
		tenantKey := strings.TrimSpace(string(data.TenantID))
		return tenantKey, tenantKey != ""
	case AuthData:
		tenantKey := strings.TrimSpace(string(data.TenantID))
		return tenantKey, tenantKey != ""
	default:
		return "", false
	}
}
