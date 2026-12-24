package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShareRouteLeavesTheMountsPathOnSSHEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "route-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	listen, meta, bulk := filepath.Join(dir, "share.sock"), filepath.Join(dir, "master"), filepath.Join(dir, "get")
	for _, path := range []string{meta, bulk} {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	in, stdin := io.Pipe()
	defer stdin.Close()
	defer in.Close()
	stdout, out := io.Pipe()
	defer stdout.Close()
	cmd := shareCommand()
	cmd.SetArgs([]string{"route", "--listen", listen, "--metadata", meta, "--bulk", bulk})
	cmd.SetIn(in)
	cmd.SetOut(out)
	done := make(chan error, 1)
	go func() { err := cmd.ExecuteContext(ctx); out.CloseWithError(err); done <- err }()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("ready %q: %v", line, err)
	}
	if _, err := os.Lstat(listen); err != nil {
		t.Fatalf("not published at ready: %v", err)
	}
	stdin.Close()
	if err := <-done; err != nil || ctx.Err() != nil {
		t.Fatalf("exit: %v, ctx: %v", err, ctx.Err())
	}
	if _, err := os.Lstat(listen); !os.IsNotExist(err) {
		t.Fatalf("still at the mount's path after EOF: %v", err)
	}
}
