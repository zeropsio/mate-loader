package watch

import (
	"bytes"

	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestSlotCuts(t *testing.T) {
	old := EncodeSlot(7, []byte("before"))
	next := EncodeSlot(8, []byte("after!"))
	if b, n, ok := NewestSlot(next, old); !ok || n != 8 || string(b) != "after!" {
		t.Error("wrong newest slot")
	}
	for i := range next {
		damaged := slices.Clone(next)
		damaged[i] ^= 255
		mixed := slices.Clone(old)
		copy(mixed, next[:i])
		for _, bad := range [][]byte{next[:i], damaged, mixed, bytes.Repeat([]byte{255}, i)} {
			if b, n, ok := NewestSlot(old, bad); !ok || n != 7 || string(b) != "before" {
				t.Fatalf("lost previous slot at byte %d", i)
			}
		}
	}
}

func tempMemory(t *testing.T) *FileMemory {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &FileMemory{File: f}
}

type cutWriter struct {
	file *os.File
	left int
}

func (w *cutWriter) WriteAt(b []byte, off int64) (int, error) {
	n, err := w.file.WriteAt(b[:min(len(b), w.left)], off)
	w.left -= n
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	return n, err
}

func TestFileCuts(t *testing.T) {
	for _, size := range []int{24, 65, 257, 17} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			m := tempMemory(t)
			var old []byte
			sizes := []int{16, 24, 64}
			if size%2 == 1 {
				sizes = append(sizes, 23)
			}
			for i, n := range sizes {
				old = bytes.Repeat([]byte{byte(i + 1)}, n)
				if err := m.Write(old); err != nil {
					t.Fatal(err)
				}
			}
			base, err := os.ReadFile(m.Name())
			if err != nil {
				t.Fatal(err)
			}
			next := bytes.Repeat([]byte{9}, size)
			for cut := 0; cut <= size+headerSize; cut++ {
				if err := os.WriteFile(m.Name(), base, 0600); err != nil {
					t.Fatal(err)
				}
				reopened := &FileMemory{File: m.File}
				reopened.Read()
				err := reopened.write(&cutWriter{m.File, cut}, next)
				again := &FileMemory{File: m.File}
				got, ok := again.Read()
				if !ok || !bytes.Equal(got, next) && (err == nil || !bytes.Equal(got, old)) {
					t.Fatalf("cut %d of size %d returned %x", cut, size, got)
				}
				if err == nil {
					return
				}
			}
			t.Fatal("write never completed")
		})
	}
}

func TestDisk(t *testing.T) {
	var disk Disk
	path := filepath.Join(t.TempDir(), "state")
	if _, status := disk.Load(path); status != None {
		t.Fatal("missing state")
	}
	for _, bad := range []string{"{", "null", "{}", `{"Container":"abcdefghijklmnopqrst","Outbox":{"Items":[null]}}`, `{"Core":{"Visits":[null]}}`} {
		if err := os.WriteFile(path, []byte(bad), 0644); err != nil {
			t.Fatal(err)
		}
		if _, status := disk.Load(path); status != Unreadable {
			t.Errorf("%q returned %v", bad, status)
		}
	}
	s := State{Container: "abcdefghijklmnopqrst", Boot: "old", Mark: visitStart, Clean: true, Origin: "origin"}
	s.Names.Compare(map[string]string{"A": "x"})
	if err := disk.Save(path, snapshot(t, s)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Error("wrong state permissions")
	}
	got, status := disk.Load(path)
	if status != Whole || got.Container != s.Container || got.Origin != s.Origin || !got.Clean || got.Names.Compare(map[string]string{"A": "x"}) {
		t.Fatal("lost saved state")
	}
}

func TestSaver(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var writes []string
	s := &Saver{save: func(b []byte) error {
		writes = append(writes, string(b))
		if len(writes) == 1 {
			close(started)
			<-release
		}
		return nil
	}}
	s.Write([]byte("first"))
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("no background write")
	}
	s.Write([]byte("second"))
	s.Write([]byte("last"))
	if s.Flush(0) {
		t.Error("flush completed while blocked")
	}
	close(release)
	if !s.Flush(time.Second) || !slices.Equal(writes, []string{"first", "last"}) {
		t.Error("expected first and last writes")
	}
}

func TestUnwritableDisk(t *testing.T) {
	m := tempMemory(t)
	var reports []error
	var disk Disk
	path := filepath.Join(m.Name(), "state")
	s := NewSaver(path, func(err error) { reports = append(reports, err) })
	for _, b := range []string{"first", "last"} {
		if err := m.Write([]byte(b)); err != nil {
			t.Fatal(err)
		}
		s.Write([]byte(b))
		if !s.Flush(time.Second) {
			t.Fatal("save stalled")
		}
	}
	if len(reports) != 1 {
		t.Errorf("got %d errors", len(reports))
	}
	if _, status := disk.Load(path); status != Unreadable {
		t.Error("unreadable directory")
	}
	if got, ok := m.Read(); !ok || string(got) != "last" {
		t.Error("memory unavailable")
	}
}

func TestCrashBeforeDiskSave(t *testing.T) {
	m := tempMemory(t)
	old := State{Container: "abcdefghijklmnopqrst", Boot: "same", Mark: visitStart}
	f := Found{Boot: old.Boot, Socket: true, Now: visitStart.Add(time.Second), Disk: old, Status: Whole}
	old.Core.Opened(visitPacket(), visitStart)
	old.Outbox.Visit(oneReport(t, &old.Core, visitStart), visitStart)
	if err := m.Write(snapshot(t, old)); err != nil {
		t.Fatal(err)
	}
	b, ok := m.Read()
	f.Memory = DecodeState(b)
	if !ok || f.Memory == nil {
		t.Fatal("lost memory")
	}
	s, gap, _ := Begin(f)
	if gap != (Missed{}) || len(s.Outbox.Items) != 2 || s.Outbox.Items[0].Visit == nil || s.Outbox.Items[1].Number != 2 {
		t.Fatal("lost packet or reused number")
	}
	if v, fresh := s.Core.Opened(visitPacket(), visitStart); fresh || v.Number != 1 || v.Times != 1 {
		t.Error("duplicate packet counted twice")
	}
}

func TestCorruptMemory(t *testing.T) {
	m := tempMemory(t)
	old := State{Container: "abcdefghijklmnopqrst", Boot: "same", Mark: visitStart}
	if err := m.Write(snapshot(t, old)); err != nil {
		t.Fatal(err)
	}
	if err := m.Truncate(1); err != nil {
		t.Fatal(err)
	}
	f := Found{Socket: true, Boot: old.Boot, Now: visitStart.Add(time.Second), Disk: old, Status: Whole}
	if b, ok := m.Read(); ok {
		f.Memory = DecodeState(b)
		t.Error("accepted a cut slot")
	}
	s, gap, _ := Begin(f)
	if s.Container != old.Container || gap.From == nil || !gap.From.Equal(old.Mark) {
		t.Error("did not resume from disk")
	}
}
