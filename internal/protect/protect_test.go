package protect

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSandbox(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS")
	}
	root := t.TempDir()
	t.Setenv("OPENAI_API_KEY", "private")
	cmd := exec.Command("/bin/sh", "-c", `echo ok > allowed && cat allowed && test -z "$OPENAI_API_KEY" && ! (echo denied > .env) && ! (echo denied > ../outside)`)
	cmd.Dir = root
	if err := (Policy{Enabled: true, Root: root}).Wrap(cmd); err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("%s: %v", out, err)
	}
}

func TestFilteredEnvironmentAndOutput(t *testing.T) {
	t.Setenv("TEST_PRIVATE", "hidden")
	t.Setenv("TEST_PUBLIC", "allowed")
	env := strings.Join((Policy{PassEnv: []string{"TEST_PUBLIC"}}).Environment(), "\n")
	if strings.Contains(env, "TEST_PRIVATE=") || !strings.Contains(env, "TEST_PUBLIC=allowed") {
		t.Fatal("environment filter failed")
	}
	for _, s := range []string{"API_KEY=hidden", "Authorization: Bearer hidden", "password: hidden", "sk-hiddenabcdefghijkl"} {
		if strings.Contains(Redact(s), "hidden") {
			t.Errorf("failed to mask %s", s)
		}
	}
}

func TestSandboxAccess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS")
	}
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	for _, path := range []string{outside, filepath.Join(root, ".env")} {
		if err := os.WriteFile(path, []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/cat", path)
		if err := (Policy{Enabled: true, Root: root}).Wrap(cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err == nil || strings.Contains(string(out), "private") {
			t.Fatalf("unexpected read %q: %v", out, err)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	for _, network := range []bool{false, true} {
		cmd := exec.Command("/usr/bin/nc", "-z", "-w", "1", host, port)
		if err := (Policy{Enabled: true, Root: root, Network: network}).Wrap(cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); (err == nil) != network {
			t.Fatalf("network=%v: %s %v", network, out, err)
		}
	}
}
