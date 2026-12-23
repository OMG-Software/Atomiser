package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/security"
)

func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "atomiser.db")
	t.Setenv("DATABASE_PATH", path)
	t.Setenv("UPLOAD_DIR", filepath.Join(dir, "uploads"))
	return path
}

func TestBootstrapCreatesOneConfigurator(t *testing.T) {
	path := setup(t)
	t.Setenv("ATOMISER_BOOTSTRAP_PASSWORD", "ChosenPass12345")
	args := []string{"bootstrap", "--email", " First@Example.com ", "--name", "First"}
	if err := run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"bootstrap", "--email", "second@example.com", "--name", "Second"}); err == nil {
		t.Error("a second Configurator was allowed")
	}

	conn, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var email, hash, role string
	var bootstrap, count int
	if err := conn.QueryRow("SELECT email, password_hash, role, is_bootstrap, (SELECT COUNT(*) FROM users) FROM users").
		Scan(&email, &hash, &role, &bootstrap, &count); err != nil {
		t.Fatal(err)
	}
	if email != "first@example.com" || role != "configurator" || bootstrap != 1 || count != 1 {
		t.Errorf("got %s %s %d (%d users)", email, role, bootstrap, count)
	}
	if !security.VerifyPassword(t.Context(), "ChosenPass12345", hash) {
		t.Error("the chosen password does not work")
	}
}

func TestBootstrapRejectsBadInput(t *testing.T) {
	setup(t)
	if err := run(t.Context(), []string{"bootstrap", "--name", "x"}); err == nil {
		t.Error("missing email accepted")
	}
	t.Setenv("ATOMISER_BOOTSTRAP_PASSWORD", "weak")
	if err := run(t.Context(), []string{"bootstrap", "--email", "a@b.c", "--name", "x"}); err == nil {
		t.Error("weak password accepted")
	}
}

func TestUnknownCommandTouchesNothing(t *testing.T) {
	path := setup(t)
	if err := run(t.Context(), []string{"nonsense"}); err == nil || !strings.Contains(err.Error(), "Usage") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the database was created")
	}
}

func TestListenOnSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sock")
	cfg := &config.Config{ListenSocket: path}
	// A listener closed without unlinking leaves the file a crash would.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()

	l, err := listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o666 {
		t.Errorf("socket mode %v, %v", info.Mode(), err)
	}

	file := filepath.Join(t.TempDir(), "precious.txt")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(&config.Config{ListenSocket: file}); err == nil {
		t.Error("replaced a regular file with a socket")
	}
}
