package watch

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func openPackets() socket {
	c, err := OpenCapture()
	if err != nil {
		return nil
	}
	raw, err := c.SyscallConn()
	if err != nil || raw.Control(func(fd uintptr) { NotifyStore("packets", int(fd)) }) != nil {
		c.Close()
		return nil
	}
	return c
}

func Run(ctx context.Context, cfg Config) error {
	files := KeptFiles()
	w := &owner{cfg: cfg, now: time.Now, open: openPackets, look: Look, notify: Notify, stopping: SystemStopping}
	if fd, ok := files["packets"]; ok {
		if c, err := KeptCapture(fd); err == nil {
			w.sock = c
		} else {
			syscall.Close(fd)
		}
	}
	kept := w.sock != nil
	if !kept {
		w.sock = w.open()
	}
	var mem *FileMemory
	if fd, ok := files["state"]; ok {
		mem, _ = OpenMemory(fd)
		if mem == nil {
			syscall.Close(fd)
		}
	}
	keptMemory := mem != nil
	if mem == nil {
		var err error
		mem, err = NewMemory()
		if err != nil {
			if w.sock != nil {
				w.sock.Close()
			}
			return errors.New("cannot create watch memory")
		}
		NotifyStore("state", int(mem.Fd()))
	}
	defer mem.Close()
	w.mem = mem
	f := Found{Socket: kept}
	if !kept {
		rows, err := Look()
		f.Listened = err != nil || w.sock == nil
		for _, c := range rows {
			if c.State == Listen && Way(c.Local.Port()) != "" {
				f.Listened = true
			}
		}
	}
	Notify("READY=1")
	path := filepath.Join(cfg.Dir, "state.json")
	f.Boot = Boot()
	if b, ok := mem.Read(); ok {
		f.Memory = DecodeState(b)
	}
	if f.Memory == nil {
		f.Disk, f.Status = Disk{}.Load(path)
		f.ContainerStart = ContainerStart()
		f.TakeClean = func() bool {
			if f.Boot == "" || f.Disk.Boot == "" {
				return false
			}
			f.Disk.Clean = false
			b, err := json.Marshal(&f.Disk)
			return err == nil && (Disk{}).Save(path, b) == nil
		}
	}
	f.Now = time.Now()
	var missed Missed
	var interrupted bool
	w.State, missed, interrupted = Begin(f)
	status := "no gap"
	if missed.Unknown {
		status = "unknown gap"
	} else if missed.From != nil {
		status = "not watched since " + missed.From.UTC().Format(time.RFC3339)
	}
	log.Printf("watch: start, kept packets=%t memory=%t, %s", kept, keptMemory, status)
	if interrupted {
		log.Print("watch: not watched, packet count interrupted")
	}
	warned := false
	w.disk = NewSaver(path, func(error) {
		if !warned {
			log.Print("watch: cannot write state to disk")
			warned = true
		}
	})
	w.replaced = func() bool {
		self, err := os.Stat("/proc/self/exe")
		if err != nil {
			return false
		}
		next, err := os.Stat(cfg.LoaderLink)
		return err == nil && !os.SameFile(self, next)
	}
	env := make(chan map[string]string)
	w.env = env
	w.retry = make(chan struct{}, 1)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go environment(work, cfg.Folder, env, w.retry, WatchFolder)
	sender := NewSender(w.credentials, cfg.Client)
	w.sender, w.results, w.wake = sender, sender.Results, sender.Wake
	go sender.Warm()
	return w.run(ctx)
}
