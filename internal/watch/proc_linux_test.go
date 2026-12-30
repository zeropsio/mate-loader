package watch

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLook(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rows, err := Look()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Local.String() == c.LocalAddr().String() && row.Remote.String() == c.RemoteAddr().String() && row.State == Established && row.Inode != 0 {
			owned, known := NginxOwns(row.Inode)
			if owned {
				t.Fatal("nginx owns the test socket")
			}
			if !known {
				t.Skip("need permission to read process descriptors")
			}
			return
		}
	}
	t.Fatal("missing test connection")
}

func TestContainerStart(t *testing.T) {
	stat := "1 (a ) b) S " + strings.Repeat("0 ", 18) + "123 0"
	got, ok := startTime(stat, "cpu 1 2\nbtime 100\nprocesses 1")
	if !ok || !got.Equal(time.Unix(101, 230000000)) {
		t.Errorf("start %v, known %v", got, ok)
	}
	if _, ok := startTime("1 (init) S", "btime 100"); ok {
		t.Error("accepted a short stat")
	}
}

func TestBoot(t *testing.T) {
	before := time.Now()
	if Boot() == "" || ContainerStart().After(before) {
		t.Error("missing boot id or process start")
	}
}

func TestSystemStopping(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, script := range []string{"echo stopping; exit 1", "echo running", "exec /bin/sleep 3"} {
		if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if got := SystemStopping(context.Background()); got != (script == "echo stopping; exit 1") || time.Since(start) > 2*time.Second {
			t.Errorf("%q returned %v after %v", script, got, time.Since(start))
		}
	}
}

func TestNginxOwns(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "1")
	if err := os.Mkdir(pid, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pid+"/comm", []byte("nginx\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pid+"/fd", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if owned, known := nginxOwns(dir, 42); owned || known {
		t.Error("unreadable descriptors gave a verdict")
	}
	if err := os.MkdirAll(dir+"/2/fd", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/2/comm", []byte("nginx\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[42]", dir+"/2/fd/3"); err != nil {
		t.Fatal(err)
	}
	if owned, known := nginxOwns(dir, 42); !owned || !known {
		t.Error("missed the owner")
	}
}

func TestLookTables(t *testing.T) {
	dir := t.TempDir()
	write := func(name, line string) {
		t.Helper()
		if err := os.WriteFile(dir+"/"+name, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("tcp", "0: 0100007F:0016 0100007F:0100 01 0 0 0 0 0 1\n")
	if rows, err := look(dir); err != nil || len(rows) != 1 {
		t.Fatalf("IPv4 alone gave %v, %v", rows, err)
	}
	write("tcp6", "0: 00000000000000000000000001000000:0016 00000000000000000000000001000000:0100 01 0 0 0 0 0 2\n")
	if rows, err := look(dir); err != nil || len(rows) != 2 || rows[1].Inode != 2 {
		t.Fatalf("both tables gave %v, %v", rows, err)
	}
}
