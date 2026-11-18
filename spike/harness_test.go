package spike

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// One container per Postgres major, shared by all tests. Each test gets its
// own fresh database on that container.

type pgInstance struct {
	version string
	host    string
	port    int
	c       *tcpg.PostgresContainer
}

var (
	mu        sync.Mutex
	instances = map[string]*pgInstance{}
	counter   int
)

func versions() []string {
	if v := os.Getenv("SPIKE_PG"); v != "" {
		return strings.Split(v, ",")
	}
	return []string{"14", "18"}
}

func TestMain(m *testing.M) {
	code := m.Run()
	for _, p := range instances {
		_ = testcontainers.TerminateContainer(p.c)
	}
	os.Exit(code)
}

func instance(t *testing.T, v string) *pgInstance {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if p, ok := instances[v]; ok {
		return p
	}
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "rizome-scratch:"+v,
		tcpg.WithDatabase("postgres"), tcpg.WithUsername("postgres"), tcpg.WithPassword("postgres"),
		tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start pg %s: %v", v, err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgInstance{version: v, host: host, port: int(port.Num()), c: c}
	instances[v] = p
	return p
}

func (p *pgInstance) dsn(db string) string {
	return fmt.Sprintf("postgres://postgres:postgres@%s:%d/%s?sslmode=disable", p.host, p.port, db)
}

func (p *pgInstance) open(t *testing.T, db string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("pgx", p.dsn(db))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// newDB creates an empty database and returns its name and a pool.
func (p *pgInstance) newDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	mu.Lock()
	counter++
	name := fmt.Sprintf("t%d_%d", counter, time.Now().UnixNano()%100000)
	mu.Unlock()
	root := p.open(t, "postgres")
	if _, err := root.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	return name, p.open(t, name)
}

func execSQL(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
}

func forEachPG(t *testing.T, fn func(t *testing.T, p *pgInstance)) {
	for _, v := range versions() {
		t.Run("pg"+v, func(t *testing.T) { fn(t, instance(t, v)) })
	}
}

// writeFixture writes SQL files into a temp dir and also a single
// concatenated file (pgschema wants one file, pg-schema-diff a directory).
func writeFixture(t *testing.T, files map[string]string) (dir, single string) {
	t.Helper()
	dir = t.TempDir()
	var all strings.Builder
	names := sortedKeys(files)
	for _, name := range names {
		path := filepath.Join(dir, "schema", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		all.WriteString(files[name] + "\n")
	}
	single = filepath.Join(dir, "all.sql")
	if err := os.WriteFile(single, []byte(all.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "schema"), single
}

// record saves output under out/pg<v>/<name>.txt for the report.
func record(t *testing.T, p *pgInstance, name, content string) {
	t.Helper()
	path := filepath.Join("out", "pg"+p.version, name+".txt")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s:\n%s", name, content)
}

// queryRows renders a query result as tab-separated lines.
func queryRows(t *testing.T, db *sql.DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var b strings.Builder
	b.WriteString(strings.Join(cols, "\t") + "\n")
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			parts[i] = fmt.Sprint(v)
		}
		b.WriteString(strings.Join(parts, "\t") + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
