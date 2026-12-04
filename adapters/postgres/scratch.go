package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed" // scratch Dockerfile
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
)

//go:embed scratch.Dockerfile
var scratchDockerfile []byte

// Scratch is a throwaway local Postgres server. Every build gets its own
// database on it, dropped afterwards.
type Scratch struct {
	URL   string // admin URL, database "postgres"
	Major int
}

// LocalURL refuses URLs that point anywhere but this machine: scratch
// databases are created and dropped freely, so a remote server is never OK.
func LocalURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("bad database URL: %w", err)
	}
	host := u.Hostname()
	if host == "" || host == "localhost" || strings.HasPrefix(host, "/") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("scratch server %q is not local; rizome only creates scratch databases on localhost", host)
}

// OpenScratch uses an existing local server.
func OpenScratch(ctx context.Context, adminURL string) (*Scratch, error) {
	if err := LocalURL(adminURL); err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx/v5", adminURL)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	major, err := ServerMajor(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("scratch server: %w", err)
	}
	return &Scratch{URL: adminURL, Major: major}, nil
}

// StartScratch starts (or reuses) the docker container rizome-scratch-<major>
// from image, building the image from the embedded Dockerfile if missing.
// The container keeps running between commands so checks stay fast; remove
// it with `rizome scratch stop`.
func StartScratch(ctx context.Context, image string, major int) (*Scratch, error) {
	name := fmt.Sprintf("rizome-scratch-%d", major)
	if image == "" {
		image = fmt.Sprintf("rizome-scratch:%d", major)
	}
	if out, err := docker(ctx, nil, "inspect", "-f", "{{.State.Running}}", name); err != nil || strings.TrimSpace(out) != "true" {
		_, _ = docker(ctx, nil, "rm", "-f", name)
		if _, err := docker(ctx, nil, "image", "inspect", image); err != nil {
			if _, err := docker(ctx, scratchDockerfile, "build", "-t", image, "--build-arg", fmt.Sprintf("PG=%d", major), "-"); err != nil {
				return nil, fmt.Errorf("build scratch image %s: %w", image, err)
			}
		}
		if _, err := docker(ctx, nil, "run", "-d", "--name", name, "-e", "POSTGRES_PASSWORD=rizome",
			"-p", "127.0.0.1::5432", image); err != nil {
			return nil, fmt.Errorf("start scratch container: %w", err)
		}
	}
	var addr string
	if os.Getenv("RIZOME_SCRATCH_NETWORK") == "container" {
		// rizome itself runs in a container (the rizome image sets this):
		// the published port is on the host's loopback, out of reach, so
		// connect to the scratch container on the bridge network instead.
		out, err := docker(ctx, nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", name)
		if err != nil {
			return nil, err
		}
		addr = strings.Fields(out + " 127.0.0.1")[0] + ":5432"
	} else {
		out, err := docker(ctx, nil, "port", name, "5432/tcp")
		if err != nil {
			return nil, err
		}
		addr = strings.TrimSpace(strings.Split(out, "\n")[0])
	}
	s := &Scratch{URL: "postgres://postgres:rizome@" + addr + "/postgres?sslmode=disable", Major: major}
	deadline := time.Now().Add(60 * time.Second)
	for {
		db, err := sql.Open("pgx/v5", s.URL)
		if err == nil {
			err = db.PingContext(ctx)
			db.Close()
		}
		if err == nil {
			return s, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("scratch container did not become ready: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// StopScratch removes the scratch container for major.
func StopScratch(ctx context.Context, major int) error {
	_, err := docker(ctx, nil, "rm", "-f", fmt.Sprintf("rizome-scratch-%d", major))
	return err
}

func docker(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// TempDB is one private database on the scratch server.
type TempDB struct {
	Name string
	URL  string
	DB   *sql.DB
	s    *Scratch
}

// Create makes an empty database.
func (s *Scratch) Create(ctx context.Context) (*TempDB, error) {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "rizome_" + hex.EncodeToString(b)
	admin, err := sql.Open("pgx/v5", s.URL)
	if err != nil {
		return nil, err
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		return nil, fmt.Errorf("create scratch database: %w", err)
	}
	u, _ := url.Parse(s.URL)
	u.Path = "/" + name
	db, err := sql.Open("pgx/v5", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return &TempDB{Name: name, URL: u.String(), DB: db, s: s}, nil
}

// Drop removes the database.
func (t *TempDB) Drop() {
	t.DB.Close()
	admin, err := sql.Open("pgx/v5", t.s.URL)
	if err != nil {
		return
	}
	defer admin.Close()
	_, _ = admin.Exec("DROP DATABASE IF EXISTS " + t.Name + " WITH (FORCE)")
}

// ServerMajor returns the server's major version (14..18).
func ServerMajor(ctx context.Context, db *sql.DB) (int, error) {
	var v int
	if err := db.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		return 0, err
	}
	return v / 10000, nil
}
