package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/state"
)

// stateDDL creates the engine state on a target: applied hash per node,
// the current version, an audit log and a read-only hashes view for the
// data app. Nothing else is ever created on targets.
const stateDDL = `
CREATE SCHEMA IF NOT EXISTS ` + StateSchema + `;
CREATE TABLE IF NOT EXISTS ` + StateSchema + `.node_state (
  node_id    text PRIMARY KEY,
  hash       text NOT NULL,
  live_hash  text NOT NULL,
  version    text,
  changeset  text,
  applied_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS ` + StateSchema + `.target (
  id         boolean PRIMARY KEY DEFAULT true CHECK (id),
  version    text,
  snapshot   text,
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS ` + StateSchema + `.audit (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at            timestamptz NOT NULL DEFAULT now(),
  actor         text,
  command       text,
  version       text,
  from_snapshot text,
  to_snapshot   text,
  result        text,
  plan          text,
  nodes         jsonb
);
CREATE OR REPLACE VIEW ` + StateSchema + `.hashes AS
  SELECT node_id, hash, version, applied_at FROM ` + StateSchema + `.node_state;`

// Target is a database rizome applies to.
type Target struct {
	DB *sql.DB
}

// OpenTarget connects to a target database.
func OpenTarget(ctx context.Context, url string) (*Target, error) {
	db, err := sql.Open("pgx/v5", url)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to target: %w", err)
	}
	return &Target{DB: db}, nil
}

// Close closes the connection pool.
func (t *Target) Close() { t.DB.Close() }

// Read returns the recorded node state and current version (empty when
// rizome never applied to this database).
func (t *Target) Read(ctx context.Context) (map[string]state.NodeState, state.TargetState, error) {
	out := map[string]state.NodeState{}
	var ts state.TargetState
	var exists bool
	if err := t.DB.QueryRowContext(ctx, `SELECT to_regclass('`+StateSchema+`.node_state') IS NOT NULL AND to_regclass('`+StateSchema+`.target') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, ts, err
	}
	if !exists {
		return out, ts, nil // rizome never applied here
	}
	rows, err := t.DB.QueryContext(ctx, `SELECT node_id, hash, live_hash, coalesce(version, ''), coalesce(changeset, ''), applied_at FROM `+StateSchema+`.node_state`)
	if err != nil {
		return nil, ts, err
	}
	defer rows.Close()
	for rows.Next() {
		var n state.NodeState
		if err := rows.Scan(&n.ID, &n.Hash, &n.LiveHash, &n.Version, &n.Changeset, &n.AppliedAt); err != nil {
			return nil, ts, err
		}
		out[n.ID] = n
	}
	if err := rows.Err(); err != nil {
		return nil, ts, err
	}
	err = t.DB.QueryRowContext(ctx, `SELECT coalesce(version, ''), coalesce(snapshot, '') FROM `+StateSchema+`.target`).Scan(&ts.Version, &ts.Snapshot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, ts, err
	}
	return out, ts, nil
}

// Session is one locked connection for an apply.
type Session struct {
	Conn *sql.Conn
	db   *sql.DB
}

// lockKey identifies rizome's advisory lock.
const lockKey = "hashtext('rizome_migration')"

// Lock takes the target's advisory lock (one apply per database).
func (t *Target) Lock(ctx context.Context) (*Session, error) {
	conn, err := t.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock("+lockKey+")").Scan(&ok); err != nil {
		conn.Close()
		return nil, err
	}
	if !ok {
		conn.Close()
		return nil, errLocked
	}
	return &Session{Conn: conn, db: t.DB}, nil
}

var errLocked = errors.New("another rizome apply holds the lock on this database")

// IsLocked reports the lock error.
func IsLocked(err error) bool { return errors.Is(err, errLocked) }

// Unlock releases the lock and the connection.
func (s *Session) Unlock() {
	_, _ = s.Conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock("+lockKey+")")
	s.Conn.Close()
}

// Requirement runs a @rizome:requires query read-only; true if it returns a row.
func (t *Target) Requirement(ctx context.Context, query string) (bool, error) {
	tx, err := t.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

// Record is what an apply writes into the engine state.
type Record struct {
	Hashes    map[string]string // node -> migration hash, for every node now applied
	Removed   []string
	Version   string
	Snapshot  string
	Changeset map[string]string // node -> changeset that produced it
	Actor     string
	Command   string
	From      string
	PlanSQL   string
}

// ExecuteOptions control Execute.
type ExecuteOptions struct {
	Declared Declared
	Online   map[string]bool // online index nodes recorded after their step
}

// Execute runs the plan on the locked session: the catalog-only step and
// the state record in one transaction, then each online step on its own.
// A failed CONCURRENTLY build leaves an INVALID index, which is dropped (AP-6).
func (s *Session) Execute(ctx context.Context, p *Plan, rec Record, o ExecuteOptions) error {
	if _, err := s.Conn.ExecContext(ctx, stateDDL); err != nil {
		return fmt.Errorf("create %s: %w", StateSchema, err)
	}
	tx, err := s.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var online []Step
	for _, st := range p.Steps {
		if st.Online {
			online = append(online, st)
			continue
		}
		for _, q := range st.Statements {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w (nothing was changed: the transaction rolled back)", firstLine(q), err)
			}
		}
	}
	pending := map[string]bool{}
	for _, st := range online {
		pending[st.Node] = true
	}
	cat, err := ReadCatalogTx(ctx, tx, o.Declared)
	if err != nil {
		return err
	}
	if err := writeState(ctx, tx, cat, rec, pending); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, st := range online {
		if err := s.runOnline(ctx, st); err != nil {
			s.audit(ctx, rec, "failed: "+err.Error())
			return err
		}
		cat, err := ReadCatalog(ctx, dbOf(s), o.Declared)
		if err != nil {
			return err
		}
		if err := upsert(ctx, s.Conn, cat, rec, st.Node); err != nil {
			return err
		}
	}
	return nil
}

// dbOf returns the pool behind a session (for reads after commit).
func dbOf(s *Session) *sql.DB { return s.db }

func (s *Session) runOnline(ctx context.Context, st Step) error {
	for _, q := range st.Statements {
		if _, err := s.Conn.ExecContext(ctx, q); err != nil {
			name := strings.TrimPrefix(strings.TrimPrefix(st.Node, "index:"), DefaultSchema+".")
			var invalid bool
			_ = s.Conn.QueryRowContext(ctx, `SELECT NOT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&invalid)
			if invalid {
				_, _ = s.Conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+name)
				return fmt.Errorf("%s failed and left an INVALID index, which was dropped: %w", st.Node, err)
			}
			return fmt.Errorf("%s: %w", st.Node, err)
		}
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func writeState(ctx context.Context, tx *sql.Tx, cat *Catalog, rec Record, skip map[string]bool) error {
	for _, id := range rec.Removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+StateSchema+`.node_state WHERE node_id = $1`, id); err != nil {
			return err
		}
	}
	for _, id := range sortedKeys(rec.Hashes) {
		if skip[id] {
			continue
		}
		if err := upsert(ctx, tx, cat, rec, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.target (id, version, snapshot, updated_at) VALUES (true, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET version = $1, snapshot = $2, updated_at = now()`, nullIf(rec.Version), rec.Snapshot); err != nil {
		return err
	}
	nodes, _ := json.Marshal(rec.Hashes)
	_, err := tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.audit (actor, command, version, from_snapshot, to_snapshot, result, plan, nodes)
		VALUES ($1, $2, $3, $4, $5, 'applied', $6, $7)`, rec.Actor, rec.Command, nullIf(rec.Version), rec.From, rec.Snapshot, rec.PlanSQL, string(nodes))
	return err
}

func upsert(ctx context.Context, q execer, cat *Catalog, rec Record, id string) error {
	n := cat.Graph.Nodes[id]
	if n == nil {
		return fmt.Errorf("after apply, %s is missing from the database", id)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO `+StateSchema+`.node_state (node_id, hash, live_hash, version, changeset, applied_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (node_id) DO UPDATE SET hash = $2, live_hash = $3, version = $4, changeset = $5,
		  applied_at = CASE WHEN node_state.hash = $2 THEN node_state.applied_at ELSE now() END`,
		id, rec.Hashes[id], graph.LiveHash(n), nullIf(rec.Version), nullIf(rec.Changeset[id]))
	return err
}

func (s *Session) audit(ctx context.Context, rec Record, result string) {
	_, _ = s.Conn.ExecContext(ctx, `INSERT INTO `+StateSchema+`.audit (actor, command, version, from_snapshot, to_snapshot, result, plan)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, rec.Actor, rec.Command, nullIf(rec.Version), rec.From, rec.Snapshot, result, rec.PlanSQL)
}

func nullIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Parents maps each column, constraint, foreign key, index and trigger to its
// table, for drift on tables rizome manages.
func Parents(cat *Catalog) map[string]string {
	out := map[string]string{}
	for _, t := range cat.Tables {
		for _, col := range t.Columns {
			out[col.ID] = t.ID
		}
		for _, k := range t.Constraints {
			out[k.ID] = t.ID
		}
	}
	for id, ix := range cat.Indexes {
		out[id] = ix.Table
	}
	for id, tg := range cat.Triggers {
		out[id] = tg.Table
	}
	return out
}

// LiveHashes reads the target's catalog and returns each node's live hash.
func LiveHashes(cat *Catalog) map[string]string {
	out := map[string]string{}
	for id, n := range cat.Graph.Nodes {
		out[id] = graph.LiveHash(n)
	}
	return out
}
