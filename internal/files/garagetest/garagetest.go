// Package garagetest starts a throwaway, unprivileged Garage for integration tests. The binary
// comes from $GARAGE (./ci/check.sh files sets it to the pinned garage_2); without it the
// tests are skipped.
package garagetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"sacabox/internal/files/garage"
)

type Garage struct {
	Dir         string
	S3Socket    string
	AdminSocket string
	AdminToken  string
	cmd         *exec.Cmd
	log         *bytes.Buffer
}

func secret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Start runs Garage in a new temporary directory until the test ends.
func Start(t testing.TB) *Garage {
	t.Helper()
	bin := os.Getenv("GARAGE")
	if bin == "" {
		t.Skip("GARAGE is not set: run ./ci/check.sh files (or GARAGE=/path/to/garage go test ...)")
	}
	// Unix socket paths are limited to 108 bytes, so stay short whatever $TMPDIR is
	dir, err := os.MkdirTemp("/tmp", "sbg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := l.Addr().String()
	l.Close()
	g := &Garage{Dir: dir, S3Socket: filepath.Join(dir, "run/s3.sock"), AdminSocket: filepath.Join(dir, "run/admin.sock"),
		AdminToken: secret(), log: &bytes.Buffer{}}
	for _, d := range []string{"meta", "data", "run"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{"rpc-secret": secret(), "admin-token": g.AdminToken, "metrics-token": secret()}
	for name, v := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	conf := fmt.Sprintf(`metadata_dir = "%[1]s/meta"
data_dir = "%[1]s/data"
db_engine = "lmdb"
replication_factor = 1
rpc_bind_addr = "%[2]s"
rpc_public_addr = "%[2]s"
rpc_secret_file = "%[1]s/rpc-secret"

[s3_api]
s3_region = "garage"
api_bind_addr = "%[1]s/run/s3.sock"

[admin]
api_bind_addr = "%[1]s/run/admin.sock"
admin_token_file = "%[1]s/admin-token"
metrics_token_file = "%[1]s/metrics-token"
metrics_require_token = true
`, dir, rpc)
	cfg := filepath.Join(dir, "garage.toml")
	if err := os.WriteFile(cfg, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	g.cmd = exec.Command(bin, "-c", cfg, "server")
	g.cmd.Stdout, g.cmd.Stderr = g.log, g.log
	g.cmd.Env = append(os.Environ(), "RUST_LOG=garage=warn")
	if err := g.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Stop)
	a := garage.NewAdmin(g.AdminSocket, g.AdminToken)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := a.ClusterStatus(context.Background()); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("garage did not answer: %v\n%s", err, g.log)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return g
}

func (g *Garage) Stop() {
	if g.cmd != nil && g.cmd.Process != nil {
		_ = g.cmd.Process.Kill()
		_ = g.cmd.Wait()
	}
}

func (g *Garage) Log() string { return g.log.String() }
