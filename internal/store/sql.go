package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// SQL is a Store on PostgreSQL or Microsoft SQL Server.
type SQL struct {
	db        *sql.DB
	sqlserver bool
}

// Open connects using DB_DRIVER and DATABASE_URL values. "memory" keeps nothing.
func Open(ctx context.Context, driver, dsn string) (Store, error) {
	switch driver {
	case "memory":
		return NewMemory(), nil
	case "mssql":
		driver = "sqlserver"
	case "postgres", "sqlserver":
	default:
		return nil, fmt.Errorf("DB_DRIVER must be memory, postgres or sqlserver (got %q)", driver)
	}
	if dsn == "" {
		return nil, fmt.Errorf("DATABASE_URL is required for DB_DRIVER=%s", driver)
	}
	found := false
	for _, d := range sql.Drivers() {
		found = found || d == driver
	}
	if !found {
		return nil, fmt.Errorf("this program was built without %s support: build with -tags %s", driver, driver)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetConnMaxLifetime(30 * time.Minute)
	s := &SQL{db: db, sqlserver: driver == "sqlserver"}
	if err := s.setup(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", driver, err)
	}
	return s, nil
}

// The table is called returns. Versions before this one used a table called
// submissions, keyed by submission ID alone and holding per-employee bodies that
// the current rules refuse. It is left as it is and not read.
const postgresDDL = `
CREATE TABLE IF NOT EXISTS returns (
	tenant_id        TEXT        NOT NULL,
	holding_number   TEXT        NOT NULL,
	submission_id    TEXT        NOT NULL,
	run_reference    TEXT        NOT NULL,
	period           TEXT        NOT NULL,
	return_type      TEXT        NOT NULL,
	amends           TEXT        NOT NULL,
	status           TEXT        NOT NULL,
	received_at      TIMESTAMPTZ NOT NULL,
	software_used    TEXT        NOT NULL,
	software_version TEXT        NOT NULL,
	item_count       INTEGER     NOT NULL,
	warnings         TEXT        NOT NULL,
	body             JSONB       NOT NULL,
	body_hash        TEXT        NOT NULL,
	CONSTRAINT returns_key PRIMARY KEY (tenant_id, holding_number, submission_id)
);
CREATE INDEX IF NOT EXISTS returns_period ON returns (tenant_id, holding_number, period);
CREATE TABLE IF NOT EXISTS revoked_tokens (
	token_id   TEXT        PRIMARY KEY,
	expires_at TIMESTAMPTZ NOT NULL
);`

// Key columns use a binary collation so that IDs differing only in case stay apart.
const sqlserverDDL = `
IF OBJECT_ID('returns') IS NULL
CREATE TABLE returns (
	tenant_id        NVARCHAR(50)  COLLATE Latin1_General_BIN2 NOT NULL,
	holding_number   NVARCHAR(20)  COLLATE Latin1_General_BIN2 NOT NULL,
	submission_id    NVARCHAR(50)  COLLATE Latin1_General_BIN2 NOT NULL,
	run_reference    NVARCHAR(50)  COLLATE Latin1_General_BIN2 NOT NULL,
	period           NVARCHAR(8)   NOT NULL,
	return_type      NVARCHAR(10)  NOT NULL,
	amends           NVARCHAR(50)  COLLATE Latin1_General_BIN2 NOT NULL,
	status           NVARCHAR(20)  NOT NULL,
	received_at      DATETIME2     NOT NULL,
	software_used    NVARCHAR(100) NOT NULL,
	software_version NVARCHAR(100) NOT NULL,
	item_count       INT           NOT NULL,
	warnings         NVARCHAR(MAX) NOT NULL,
	body             NVARCHAR(MAX) NOT NULL,
	body_hash        NVARCHAR(64)  NOT NULL,
	CONSTRAINT returns_key PRIMARY KEY (tenant_id, holding_number, submission_id),
	INDEX returns_period (tenant_id, holding_number, period)
);
IF OBJECT_ID('revoked_tokens') IS NULL
CREATE TABLE revoked_tokens (
	token_id   NVARCHAR(200) COLLATE Latin1_General_BIN2 NOT NULL PRIMARY KEY,
	expires_at DATETIME2     NOT NULL
);`

func (s *SQL) setup(ctx context.Context) error {
	ddl := postgresDDL
	if s.sqlserver {
		ddl = sqlserverDDL
	}
	// The statements skip what exists, but two servers starting together on an
	// empty database can both find nothing there. The loser simply tries again.
	var err error
	for try := 0; try < 5; try++ {
		if _, err = s.db.ExecContext(ctx, ddl); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try+1) * 200 * time.Millisecond):
		}
	}
	if err != nil {
		return fmt.Errorf("creating tables: %w", err)
	}
	var old int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'submissions'`).Scan(&old)
	if err == nil && old > 0 {
		slog.Warn("this database has a submissions table from an earlier version: it holds per-employee data, is no longer used, and has not been changed")
	}
	return nil
}

// q turns $1-style parameters into the form SQL Server uses.
func (s *SQL) q(query string) string {
	if s.sqlserver {
		return strings.ReplaceAll(query, "$", "@p")
	}
	return query
}

const summaryCols = `submission_id, tenant_id, run_reference, period, return_type, amends, status, received_at, item_count`

func (s *SQL) Create(ctx context.Context, r *Record) (*Record, bool, error) {
	warnings, err := json.Marshal(r.Warnings)
	if err != nil {
		return nil, false, err
	}
	_, insertErr := s.db.ExecContext(ctx, s.q(`INSERT INTO returns (`+summaryCols+`, holding_number, software_used, software_version, warnings, body, body_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`),
		r.SubmissionID, r.TenantID, r.RunReference, r.Period, r.ReturnType, r.Amends, r.Status, r.ReceivedAt, r.ItemCount,
		r.HoldingNumber, r.SoftwareUsed, r.SoftwareVersion, string(warnings), string(r.Body), r.Hash)
	if insertErr == nil {
		return r, true, nil
	}
	// The primary key is what decides a race between two identical requests. If
	// the return is there now, the insert failed because of it.
	old, err := s.Get(ctx, r.key())
	if err != nil {
		return nil, false, fmt.Errorf("saving the return: %w", insertErr)
	}
	if !old.same(r) {
		return nil, false, ErrConflict
	}
	return old, false, nil
}

func (s *SQL) Get(ctx context.Context, k Key) (*Record, error) {
	var r Record
	var warnings, body string
	err := s.db.QueryRowContext(ctx, s.q(`SELECT `+summaryCols+`, holding_number, software_used, software_version, warnings, body, body_hash
		FROM returns WHERE tenant_id = $1 AND holding_number = $2 AND submission_id = $3`), k.Tenant, k.Holding, k.ID).
		Scan(&r.SubmissionID, &r.TenantID, &r.RunReference, &r.Period, &r.ReturnType, &r.Amends, &r.Status, &r.ReceivedAt, &r.ItemCount,
			&r.HoldingNumber, &r.SoftwareUsed, &r.SoftwareVersion, &warnings, &body, &r.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.ReceivedAt, r.Body = r.ReceivedAt.UTC(), json.RawMessage(body)
	return &r, json.Unmarshal([]byte(warnings), &r.Warnings)
}

func (s *SQL) List(ctx context.Context, f Filter) ([]Summary, error) {
	query := `SELECT ` + summaryCols + ` FROM returns WHERE tenant_id = $1 AND holding_number = $2`
	args := []any{f.Tenant, f.Holding}
	for _, c := range []struct{ col, val string }{{"period", f.Period}, {"run_reference", f.Run}} {
		if c.val != "" {
			args = append(args, c.val)
			query += fmt.Sprintf(" AND %s = $%d", c.col, len(args))
		}
	}
	rows, err := s.db.QueryContext(ctx, s.q(query+" ORDER BY received_at DESC"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Summary{}
	for rows.Next() {
		var x Summary
		if err := rows.Scan(&x.SubmissionID, &x.TenantID, &x.RunReference, &x.Period, &x.ReturnType, &x.Amends, &x.Status, &x.ReceivedAt, &x.ItemCount); err != nil {
			return nil, err
		}
		x.ReceivedAt = x.ReceivedAt.UTC()
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *SQL) Revoke(ctx context.Context, id string, expires time.Time) error {
	if _, err := s.db.ExecContext(ctx, s.q(`DELETE FROM revoked_tokens WHERE expires_at < $1`), time.Now().UTC()); err != nil {
		return err
	}
	_, insertErr := s.db.ExecContext(ctx, s.q(`INSERT INTO revoked_tokens (token_id, expires_at) VALUES ($1, $2)`), id, expires.UTC())
	if insertErr == nil {
		return nil
	}
	if done, err := s.IsRevoked(ctx, id); err == nil && done {
		return nil
	}
	return insertErr
}

func (s *SQL) IsRevoked(ctx context.Context, id string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM revoked_tokens WHERE token_id = $1`), id).Scan(&n)
	return n > 0, err
}

func (s *SQL) Close() error { return s.db.Close() }
