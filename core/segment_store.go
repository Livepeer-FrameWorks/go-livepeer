package core

import (
	"bytes"
	"context"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/livepeer/go-tools/drivers"
)

// SegmentStoreMaxBytes bounds the bytes of finished segments that one
// in-memory storage session keeps. The memory driver itself keeps the last
// twelve files per rendition whatever their size: for 20 s 2160p segments that
// is close to a gigabyte per stream on a gateway and per session on an
// orchestrator. A live stream's twelve segments fit well inside this bound, so
// for those the driver's own window still decides.
const SegmentStoreMaxBytes = 64 << 20

// SegmentStore is an in-memory storage session that drops whole older segments,
// oldest first, once the session holds more than SegmentStoreMaxBytes. The
// newest segment and every segment a caller holds are always kept. A dropped
// file is overwritten with no data, which the memory driver's readers treat
// as not found.
type SegmentStore struct {
	*drivers.MemorySession

	mu        sync.Mutex
	order     []uint64
	files     map[uint64]map[string]int
	total     int
	newest    uint64
	hasNewest bool
	holds     map[uint64]int
}

// NewSegmentStore bounds sess by SegmentStoreMaxBytes when it is an in-memory
// session and returns any other session unchanged.
func NewSegmentStore(sess drivers.OSSession) drivers.OSSession {
	mem, ok := sess.(*drivers.MemorySession)
	if !ok {
		return sess
	}
	return &SegmentStore{
		MemorySession: mem,
		files:         make(map[uint64]map[string]int),
		holds:         make(map[uint64]int),
	}
}

// HoldSegment keeps segment seq of sess stored until the returned function is
// called. It does nothing for sessions that are not a SegmentStore.
func HoldSegment(sess drivers.OSSession, seq uint64) (release func()) {
	store, ok := sess.(*SegmentStore)
	if !ok {
		return func() {}
	}
	store.mu.Lock()
	store.holds[seq]++
	store.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			store.mu.Lock()
			if store.holds[seq]--; store.holds[seq] <= 0 {
				delete(store.holds, seq)
			}
			store.mu.Unlock()
			store.trim()
		})
	}
}

// segmentSeq returns the sequence number of a segment file named like
// "<rendition>/<seq><ext>" or "<seq><ext>".
func segmentSeq(name string) (uint64, bool) {
	base := path.Base(name)
	base = strings.TrimSuffix(base, path.Ext(base))
	seq, err := strconv.ParseUint(base, 10, 64)
	return seq, err == nil
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func (s *SegmentStore) SaveData(ctx context.Context, name string, data io.Reader, fields *drivers.FileProperties, timeout time.Duration) (string, error) {
	seq, isSegment := segmentSeq(name)
	if !isSegment {
		return s.MemorySession.SaveData(ctx, name, data, fields, timeout)
	}
	// A segment being saved is held so a concurrent trim cannot drop the file
	// between its save and its record.
	release := HoldSegment(s, seq)
	defer release()
	cr := &countingReader{r: data}
	uri, err := s.MemorySession.SaveData(ctx, name, cr, fields, timeout)
	if err != nil {
		return uri, err
	}
	s.mu.Lock()
	files, ok := s.files[seq]
	if !ok {
		files = make(map[string]int)
		s.files[seq] = files
		s.order = append(s.order, seq)
	}
	s.total += cr.n - files[name]
	files[name] = cr.n
	if !s.hasNewest || seq > s.newest {
		s.newest, s.hasNewest = seq, true
	}
	s.mu.Unlock()
	return uri, nil
}

// trim drops the oldest segments that are neither the newest nor held until
// the session is back within SegmentStoreMaxBytes.
func (s *SegmentStore) trim() {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.order[:0]
	for _, seq := range s.order {
		if s.total <= SegmentStoreMaxBytes || seq == s.newest || s.holds[seq] > 0 {
			kept = append(kept, seq)
			continue
		}
		for name, size := range s.files[seq] {
			// The memory driver replaces a file saved under the same name.
			_, _ = s.MemorySession.SaveData(context.Background(), name, bytes.NewReader(nil), nil, 0)
			s.total -= size
		}
		delete(s.files, seq)
	}
	s.order = kept
}
