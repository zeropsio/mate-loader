package watch

import (
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
)

type State struct {
	Waiting     []computer               `json:",omitempty"`
	Proved      map[netip.Addr]time.Time `json:",omitempty"`
	Container   string
	Mark        time.Time
	Boot        string
	Clean       bool
	Reading     *time.Time
	LastReading time.Time
	Origin      string
	Core        Core
	Outbox      Outbox
	Names       Names
}

type Memory interface {
	Write(state []byte) error
	Read() ([]byte, bool)
}

const headerSize = 20

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func checksum(slot []byte) uint32 {
	return crc32.Update(crc32.Checksum(slot[:16], castagnoli), castagnoli, slot[headerSize:])
}

func EncodeSlot(order uint64, state []byte) []byte {
	slot := make([]byte, headerSize+len(state))
	binary.LittleEndian.PutUint64(slot, uint64(len(state)))
	binary.LittleEndian.PutUint64(slot[8:], order)
	copy(slot[headerSize:], state)
	binary.LittleEndian.PutUint32(slot[16:], checksum(slot))
	return slot
}

func NewestSlot(slots ...[]byte) (state []byte, order uint64, ok bool) {
	for _, slot := range slots {
		if len(slot) < headerSize ||
			binary.LittleEndian.Uint64(slot) != uint64(len(slot)-headerSize) ||
			binary.LittleEndian.Uint32(slot[16:]) != checksum(slot) {
			continue
		}
		if n := binary.LittleEndian.Uint64(slot[8:]); !ok || n > order {
			state, order, ok = slot[headerSize:], n, true
		}
	}
	return
}

type FileMemory struct {
	*os.File
	order uint64
}

// Each power of two has a separate pair of payloads. The two headers stay
// at the front, so a larger write never moves the last complete slot.
func payloadOffset(index, size int64) int64 {
	capacity := int64(32)
	for capacity < size {
		capacity *= 2
	}
	return (2 + index) * capacity
}

func (m *FileMemory) Read() ([]byte, bool) {
	info, err := m.Stat()
	if err != nil {
		return nil, false
	}
	var slots [2][]byte
	for i := range slots {
		var header [headerSize]byte
		if _, err := m.ReadAt(header[:], int64(i*headerSize)); err != nil {
			continue
		}
		size := binary.LittleEndian.Uint64(header[:])
		if size > uint64(info.Size()/2) {
			continue
		}
		off := payloadOffset(int64(i), int64(size))
		if off < 0 || int64(size) > info.Size()-off {
			continue
		}
		b, err := io.ReadAll(io.NewSectionReader(m.File, off, int64(size)))
		if err == nil {
			slots[i] = append(header[:], b...)
		}
	}
	state, n, ok := NewestSlot(slots[:]...)
	m.order = n
	return state, ok
}

func (m *FileMemory) Write(state []byte) error { return m.write(m.File, state) }

func (m *FileMemory) write(w io.WriterAt, state []byte) error {
	if m.order == 0 {
		m.Read()
	}
	n := m.order + 1
	i := int64(n % 2)
	slot := EncodeSlot(n, state)
	if _, err := w.WriteAt(slot[headerSize:], payloadOffset(i, int64(len(state)))); err != nil {
		return err
	}
	if _, err := w.WriteAt(slot[:headerSize], i*headerSize); err != nil {
		return err
	}
	m.order = n
	return nil
}

type DiskStatus int

const (
	None DiskStatus = iota
	Whole
	Unreadable
)

type Disk struct{}

var containerPattern = regexp.MustCompile("^[a-z0-9]{20}$")

func (Disk) Load(path string) (State, DiskStatus) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return State{}, None
	}
	if err == nil {
		if s := DecodeState(b); s != nil {
			return *s, Whole
		}
	}
	return State{}, Unreadable
}

func DecodeState(b []byte) (state *State) {
	// Core rebuilds its indexes while decoding. A null visit or connection
	// can interrupt that work before the decoder returns an error.
	defer func() {
		if recover() != nil {
			state = nil
		}
	}()
	var s State
	if json.Unmarshal(b, &s) != nil || !containerPattern.MatchString(s.Container) || slices.Contains(s.Outbox.Items, nil) {
		return nil
	}
	return &s
}

func (Disk) Save(path string, state []byte) error {
	return record.WriteAtomic(path, state, 0600)
}

type Saver struct {
	save      func([]byte) error
	report    func(error)
	mu        sync.Mutex
	pending   []byte
	done      chan struct{}
	lastError string
}

func NewSaver(path string, report func(error)) *Saver {
	return &Saver{save: func(b []byte) error { return (Disk{}).Save(path, b) }, report: report}
}

// Write takes ownership of the encoded state. Only the worker waits for disk.
func (s *Saver) Write(state []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		s.pending = state
		return
	}
	s.done = make(chan struct{})
	go s.run(state)
}

func (s *Saver) run(state []byte) {
	for {
		err := s.save(state)
		if err == nil {
			s.lastError = ""
		} else if msg := err.Error(); msg != s.lastError {
			s.lastError = msg
			if s.report != nil {
				s.report(err)
			}
		}
		s.mu.Lock()
		state, s.pending = s.pending, nil
		if state == nil {
			close(s.done)
			s.done = nil
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

func (s *Saver) Flush(timeout time.Duration) bool {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
