package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/postgresdb"
)

const authSuperadminKind = "scenery.auth.superadmin"

type authSuperadminOptions struct {
	action      string
	email       string
	reason      string
	root        string
	databaseURL string
	json        bool
}

type authSuperadminUser struct {
	UserID        string `json:"user_id"`
	Email         string `json:"email"`
	DisplayName   string `json:"display_name"`
	EmailVerified bool   `json:"email_verified"`
	Disabled      bool   `json:"disabled"`
	IsSuperadmin  bool   `json:"is_superadmin"`
}

type authSuperadminResult struct {
	cliPayloadIdentity
	Action string               `json:"action"`
	User   *authSuperadminUser  `json:"user,omitempty"`
	Users  []authSuperadminUser `json:"users,omitempty"`
}

func authCommand(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runAuthCommand(ctx, os.Stdout, args)
}

func runAuthCommand(ctx context.Context, out io.Writer, args []string) error {
	if len(args) == 0 || args[0] != "superadmin" {
		return usageErrorf("usage: scenery auth superadmin <grant|revoke|list> [email] [--reason <text>] [--app-root <path>] [--database-url <url>] [-o human|json]")
	}
	opts, err := parseAuthSuperadminArgs(args[1:])
	if err != nil {
		return err
	}
	databaseURL, err := resolveAuthDatabaseURL(ctx, opts.root, opts.databaseURL)
	if err != nil {
		return err
	}
	result, err := executeAuthSuperadmin(ctx, opts, databaseURL)
	if err != nil {
		return err
	}
	if opts.json {
		return writeCLIJSON(out, result)
	}
	return printAuthSuperadmin(out, result)
}

func parseAuthSuperadminArgs(args []string) (authSuperadminOptions, error) {
	var opts authSuperadminOptions
	flags := newCLIFlagSet("auth superadmin")
	flags.StringVar(&opts.root, "app-root", "", "")
	flags.StringVar(&opts.databaseURL, "database-url", "", "")
	flags.StringVar(&opts.reason, "reason", "", "")
	registerJSONOutput(flags, &opts.json)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return opts, err
	}
	if len(positionals) == 0 {
		return opts, usageErrorf("auth superadmin requires one of: grant, revoke, list")
	}
	opts.action = strings.TrimSpace(positionals[0])
	rest := positionals[1:]
	switch opts.action {
	case "list":
		if len(rest) > 0 {
			return opts, usageErrorf("auth superadmin list does not accept positional arguments")
		}
	case "grant", "revoke":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return opts, usageErrorf("auth superadmin %s requires exactly one <email> argument", opts.action)
		}
		opts.email = strings.ToLower(strings.TrimSpace(rest[0]))
		if !strings.Contains(opts.email, "@") || len(opts.email) > 254 {
			return opts, usageErrorf("invalid email address %q", rest[0])
		}
	default:
		return opts, usageErrorf("unknown auth superadmin action %q; expected grant, revoke, or list", opts.action)
	}
	opts.reason = strings.TrimSpace(opts.reason)
	if len(opts.reason) > 500 {
		return opts, usageErrorf("--reason must be at most 500 bytes")
	}
	return opts, nil
}

func resolveAuthDatabaseURL(ctx context.Context, rootFlag, explicitURL string) (string, error) {
	if raw := strings.TrimSpace(explicitURL); raw != "" {
		return postgresdb.ServiceURL(raw, "scenery")
	}
	env := envpolicy.Environ()
	if raw := strings.TrimSpace(lookupEnvValue(env, appDatabaseURLEnv)); raw != "" {
		return postgresdb.ServiceURL(raw, "scenery")
	}
	root, cfg, err := discoverConfiguredApp(rootFlag)
	if err != nil {
		return "", err
	}
	compiled, err := compileSQLContract(root)
	if err != nil {
		return "", err
	}
	database, err := resolveDBQueryDatabase(ctx, root, cfg, compiled.SQLRequirements)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(database.URL) != "" {
		return postgresdb.ServiceURL(database.URL, "scenery")
	}
	if len(database.Schemas) > 0 && strings.TrimSpace(database.Schemas[0].URL) != "" {
		return postgresdb.ServiceURL(database.Schemas[0].URL, "scenery")
	}
	return "", preconditionErrorf("standard auth Postgres database is unavailable; pass --database-url or start the local database")
}

func executeAuthSuperadmin(ctx context.Context, opts authSuperadminOptions, databaseURL string) (authSuperadminResult, error) {
	result := authSuperadminResult{
		cliPayloadIdentity: newCLIPayloadIdentity(authSuperadminKind),
		Action:             opts.action,
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	config, err := dbQueryConnConfig(databaseURL, 30*time.Second)
	if err != nil {
		return result, preconditionErrorf("cannot parse Postgres connection URL")
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return result, preconditionErrorf("cannot connect to standard auth Postgres database")
	}
	defer func() { _ = conn.Close(context.Background()) }()

	switch opts.action {
	case "list":
		rows, err := conn.Query(ctx, `
			SELECT id::text, primary_email, display_name,
			       email_verified_at IS NOT NULL, disabled_at IS NOT NULL, is_superadmin
			FROM scenery.scenery_auth_users
			WHERE is_superadmin = true
			ORDER BY lower(primary_email), id`)
		if err != nil {
			return result, fmt.Errorf("list superadmins: %w", err)
		}
		defer rows.Close()
		users := []authSuperadminUser{}
		for rows.Next() {
			var u authSuperadminUser
			if err := rows.Scan(&u.UserID, &u.Email, &u.DisplayName, &u.EmailVerified, &u.Disabled, &u.IsSuperadmin); err != nil {
				return result, fmt.Errorf("scan superadmin user: %w", err)
			}
			users = append(users, u)
		}
		if err := rows.Err(); err != nil {
			return result, fmt.Errorf("read superadmins: %w", err)
		}
		result.Users = users
		return result, nil
	case "grant", "revoke":
		tx, err := conn.Begin(ctx)
		if err != nil {
			return result, fmt.Errorf("begin superadmin transaction: %w", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()

		var u authSuperadminUser
		err = tx.QueryRow(ctx, `
			SELECT id::text, primary_email, display_name,
			       email_verified_at IS NOT NULL, disabled_at IS NOT NULL, is_superadmin
			FROM scenery.scenery_auth_users
			WHERE normalized_primary_email = $1
			FOR UPDATE`, opts.email).Scan(
			&u.UserID, &u.Email, &u.DisplayName, &u.EmailVerified, &u.Disabled, &u.IsSuperadmin,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, preconditionErrorf("user %q was not found in standard auth", opts.email)
		}
		if err != nil {
			return result, fmt.Errorf("lookup user %q: %w", opts.email, err)
		}
		grant := opts.action == "grant"
		if grant {
			if u.Disabled {
				return result, preconditionErrorf("cannot grant superadmin to disabled user %q", opts.email)
			}
			if !u.EmailVerified {
				return result, preconditionErrorf("cannot grant superadmin to unverified user %q", opts.email)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE scenery.scenery_auth_users
			SET is_superadmin = $2, updated_at = now()
			WHERE id = $1::uuid`, u.UserID, grant); err != nil {
			return result, fmt.Errorf("update superadmin flag: %w", err)
		}
		if !grant {
			if _, err := tx.Exec(ctx, `
				UPDATE scenery.scenery_auth_refresh_sessions
				SET operator_mode_until = NULL, operator_mode_reason = '', updated_at = now()
				WHERE user_id = $1::uuid AND actor_user_id IS NULL AND operator_mode_until IS NOT NULL`, u.UserID); err != nil {
				return result, fmt.Errorf("clear active operator sessions: %w", err)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE scenery.scenery_auth_refresh_sessions
				SET revoked_at = COALESCE(revoked_at, now()), revoked_reason = 'superadmin_revoked', updated_at = now()
				WHERE actor_user_id = $1::uuid AND revoked_at IS NULL`, u.UserID); err != nil {
				return result, fmt.Errorf("revoke derived impersonation sessions: %w", err)
			}
		}
		eventType := "superadmin_revoked"
		if grant {
			eventType = "superadmin_granted"
		}
		operator := osOperatorIdentity()
		meta, _ := json.Marshal(map[string]string{
			"operator": operator,
			"reason":   opts.reason,
			"source":   "cli",
		})
		if err := recordSuperadminAuditEvents(ctx, tx, eventType, u.UserID, operator, meta); err != nil {
			return result, err
		}
		if err := tx.Commit(ctx); err != nil {
			return result, fmt.Errorf("commit superadmin update: %w", err)
		}
		u.IsSuperadmin = grant
		result.User = &u
		return result, nil
	default:
		return result, usageErrorf("unsupported action %q", opts.action)
	}
}

const superadminUnifiedAuditSchemaLockKey = "scenery.audit.schema"

const superadminAuditTableSQL = `
CREATE SCHEMA IF NOT EXISTS scenery;

CREATE TABLE IF NOT EXISTS scenery.audit_events (
  id TEXT PRIMARY KEY,
  seq BIGSERIAL UNIQUE,
  tenant_id TEXT NOT NULL DEFAULT '',
  actor_id TEXT NOT NULL DEFAULT '',
  actor_type TEXT NOT NULL DEFAULT 'user',
  impersonator_id TEXT NOT NULL DEFAULT '',
  session_id TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL CHECK (category IN ('auth', 'app')),
  action TEXT NOT NULL,
  resource_type TEXT NOT NULL DEFAULT '',
  resource_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT 'success',
  service TEXT NOT NULL DEFAULT '',
  operation TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL DEFAULT '',
  trace_id TEXT NOT NULL DEFAULT '',
  client_ip TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

type superadminAuditTx interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func recordSuperadminAuditEvents(ctx context.Context, tx superadminAuditTx, eventType, targetUserID, operator string, meta []byte) error {
	var authEventID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO scenery.scenery_auth_auth_events (id, event_type, user_id, metadata)
		VALUES (gen_random_uuid(), $1, $2::uuid, $3::bytea)
		RETURNING id::text`, eventType, targetUserID, meta).Scan(&authEventID); err != nil {
		return fmt.Errorf("record superadmin audit event: %w", err)
	}
	var auditTableExists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('scenery.audit_events') IS NOT NULL`).Scan(&auditTableExists); err != nil {
		return fmt.Errorf("check unified audit table: %w", err)
	}
	if !auditTableExists {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, superadminUnifiedAuditSchemaLockKey); err != nil {
			return fmt.Errorf("lock unified audit schema: %w", err)
		}
		if _, err := tx.Exec(ctx, superadminAuditTableSQL); err != nil {
			return fmt.Errorf("ensure unified audit table: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO scenery.audit_events (
			id, tenant_id, actor_id, actor_type, category, action,
			resource_type, resource_id, outcome, service, operation, metadata
		) VALUES (
			'auth_' || $1, '', $2, 'operator', 'auth', $3,
			'auth', $4, 'success', 'scenery/auth', $3, $5::jsonb
		)
		ON CONFLICT (id) DO NOTHING`,
		authEventID, operator, eventType, targetUserID, string(meta),
	); err != nil {
		return fmt.Errorf("record unified superadmin audit event: %w", err)
	}
	return nil
}

func osOperatorIdentity() string {
	name := ""
	if current, err := user.Current(); err == nil && strings.TrimSpace(current.Username) != "" {
		name = strings.TrimSpace(current.Username)
	}
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	switch {
	case name != "" && host != "":
		return name + "@" + host
	case name != "":
		return name
	case host != "":
		return host
	default:
		return "cli"
	}
}

func printAuthSuperadmin(out io.Writer, result authSuperadminResult) error {
	switch result.Action {
	case "list":
		if len(result.Users) == 0 {
			_, err := fmt.Fprintln(out, "No superadmin users configured.")
			return err
		}
		for _, u := range result.Users {
			status := "active"
			if u.Disabled {
				status = "disabled"
			} else if !u.EmailVerified {
				status = "unverified"
			}
			if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", u.UserID, u.Email, u.DisplayName, status); err != nil {
				return err
			}
		}
		return nil
	case "grant":
		if result.User != nil {
			_, err := fmt.Fprintf(out, "Granted superadmin to %s (%s).\n", result.User.Email, result.User.UserID)
			return err
		}
	case "revoke":
		if result.User != nil {
			_, err := fmt.Fprintf(out, "Revoked superadmin from %s (%s).\n", result.User.Email, result.User.UserID)
			return err
		}
	}
	return nil
}
