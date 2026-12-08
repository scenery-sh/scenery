package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"scenery.sh/errs"
	authdb "scenery.sh/internal/authdb"
)

// Service owns standard auth, sessions, organizations, invites, and impersonation.
type Service struct {
	db    *sql.DB
	query *authdb.Queries
	now   func() time.Time
}

type UserProfile struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	DisplayName   string `json:"display_name"`
	AvatarURL     string `json:"avatar_url"`
	EmailVerified bool   `json:"email_verified"`
	IsSuperadmin  bool   `json:"is_superadmin"`
}

func invalidArgument(message string) error {
	return errs.B().Code(errs.InvalidArgument).Msg(message).Err()
}

func unauthenticated(message string) error {
	if strings.TrimSpace(message) == "" {
		message = "unauthorized"
	}
	return errs.B().Code(errs.Unauthenticated).Msg(message).Err()
}

func permissionDenied(message string) error {
	if strings.TrimSpace(message) == "" {
		message = "forbidden"
	}
	return errs.B().Code(errs.PermissionDenied).Msg(message).Err()
}

func failedPrecondition(message string) error {
	return errs.B().Code(errs.FailedPrecondition).Msg(message).Err()
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

func (s *Service) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Service) beginTx(ctx context.Context) (*sql.Tx, *authdb.Queries, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	return tx, s.query.WithTx(tx), nil
}

func mapUser(row authdb.SceneryAuthUser) UserProfile {
	return UserProfile{
		ID:            uuidString(row.ID),
		Email:         strings.TrimSpace(row.PrimaryEmail),
		DisplayName:   strings.TrimSpace(row.DisplayName),
		AvatarURL:     strings.TrimSpace(row.AvatarUrl),
		EmailVerified: row.EmailVerifiedAt.Valid,
		IsSuperadmin:  row.IsSuperadmin && row.EmailVerifiedAt.Valid,
	}
}

func (s *Service) recordEvent(ctx context.Context, q authdb.Querier, eventType string, userID authdb.UUID, actorUserID authdb.UUID, tenantID authdb.UUID, sessionID authdb.UUID, metadata any) {
	id, err := newUUID()
	if err != nil {
		return
	}
	_ = q.CreateAuthEvent(ctx, authdb.CreateAuthEventParams{
		ID:          id,
		EventType:   eventType,
		UserID:      userID,
		ActorUserID: actorUserID,
		TenantID:    tenantID,
		SessionID:   sessionID,
		IpHash:      requestIPHash(),
		UserAgent:   requestUserAgent(),
		Metadata:    jsonBytes(metadata),
	})
}
