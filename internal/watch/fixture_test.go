package watch

import (
	"context"
	"io"
	"os"
	"time"
)

type queue struct {
	packets []Packet
	closed  chan struct{}
	frozen  bool
	drops   func()
}

func (q *queue) Peek(end time.Time) (Packet, error) {
	if len(q.packets) > 0 {
		return q.packets[0], nil
	}
	if !q.frozen {
		select {
		case <-time.After(time.Until(end)):
			return Packet{}, os.ErrDeadlineExceeded
		case <-q.closed:
		}
	} else {
		<-q.closed
	}
	return Packet{}, io.EOF
}
func (q *queue) Empty() (bool, error) { return len(q.packets) == 0, nil }
func (q *queue) Drain()               { close(q.closed) }
func (q *queue) Take() error          { q.packets = q.packets[1:]; return nil }
func (q *queue) Close() error {
	select {
	case <-q.closed:
	default:
		close(q.closed)
	}
	return nil
}
func (q *queue) Drops() (uint32, error) {
	if q.drops != nil {
		q.drops()
		return 1, nil
	}
	return 0, nil
}

type journal struct {
	data   []byte
	writes int
}

func (j *journal) Read() ([]byte, bool) { return j.data, j.data != nil }
func (j *journal) Write(b []byte) error { j.data = b; j.writes++; return nil }

type sink struct {
	empty int
	items []Item
	check func(Item)
}

func (s *sink) Ready() bool { return true }
func (s *sink) Send(b Batch, _ func(time.Time)) {
	if len(b.Items) == 0 {
		s.empty++
	}
	for _, i := range b.Items {
		s.items = append(s.items, i)
		if i.Visit != nil && s.check != nil {
			s.check(i)
		}
	}
}
func (s *sink) Close(time.Duration) {}
func opening(port uint16) Packet {
	return Packet{Bytes: packet4(5, 0, 6, tcpHeader(port, 2)), At: time.Now()}
}

func fixture(q *queue, j *journal, s *sink) *owner {
	q.closed = make(chan struct{})
	st, _, _ := Begin(Found{Socket: true, Memory: DecodeState(j.data), Now: time.Now(), Boot: "same", ContainerStart: time.Now()})
	return &owner{
		State: st, sock: q, mem: j, sender: s, now: time.Now,
		disk:   &Saver{save: func([]byte) error { return nil }},
		look:   func() ([]Conn, error) { return nil, nil },
		notify: func(string) {}, stopping: func(context.Context) bool { return false },
	}
}
