package plan

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/gbikhazi20/mom/internal/env"
)

func TestRuntimeSocketIsPrivateAndHasOneOwner(t *testing.T) {
	home, err := os.MkdirTemp("/private/tmp", "mom-socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	paths := env.ForHome(home)
	p := Plan{Actions: []Action{{Op: OpListenUnix, Path: paths.MCPSocket}}}
	var first, second net.Listener
	if _, err := p.Apply(paths, Runtime{Listener: &first}); err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	info, err := os.Stat(paths.MCPSocket)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket permissions: %v %v", info, err)
	}
	info, err = os.Stat(filepath.Dir(paths.MCPSocket))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("directory permissions: %v %v", info, err)
	}
	if _, err := p.Apply(paths, Runtime{Listener: &second}); err == nil {
		second.Close()
		t.Fatal("two daemons acquired the same socket")
	}
	first.Close()
	if _, err := p.Apply(paths, Runtime{Listener: &second}); err != nil {
		t.Fatal(err)
	}
	second.Close()
	if err := os.WriteFile(paths.MCPSocket, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Apply(paths, Runtime{Listener: &second}); err == nil {
		second.Close()
		t.Fatal("regular file was overwritten")
	}
	data, err := os.ReadFile(paths.MCPSocket)
	if err != nil || string(data) != "keep" {
		t.Fatal("existing file was not preserved")
	}
}
