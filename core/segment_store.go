package core

import (
	"bytes"
	"context"
	"errors"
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
// oldest first, once the files the memory driver still holds for the session
// add up to more than SegmentStoreMaxBytes. The newest segment and every
// segment a caller holds are always kept.
//
// The memory driver cannot delete a file, and it evicts the oldest file of a
// directory on its own when a new name is saved there. The store therefore
// counts only files the driver still holds, and drops a file by saving an
// empty file under its name, which the driver stores in the slot the file
// already has without evicting another one. The store and the HLS segment
// handler read an empty file as not found.
type SegmentStore struct {
	*drivers.MemorySession

	// mu guards the fields below and serializes every write the store makes to
	// the driver, so no save can evict a file between a check that the driver
	// still holds it and the save that empties it.
	mu        sync.Mutex
	order     []uint64
	files     map[uint64]map[string]storedSegmentFile
	total     int
	newest    uint64
	hasNewest bool
	holds     map[uint64]int
	fetches   []*segmentFetch
}

type storedSegmentFile struct {
	uri  string
	size int
}

// segmentFetch is a hold that ends once every file in pending was read, or
// when its timer fires.
type segmentFetch struct {
	pending map[string]struct{}
	timer   *time.Timer
	release func()
}

var (
	segmentStoresMu sync.Mutex
	segmentStores   = make(map[*drivers.MemorySession]*SegmentStore)
)

// NewSegmentStore bounds sess by SegmentStoreMaxBytes when it is an in-memory
// session and returns any other session unchanged. The memory driver hands out
// the same session for the same path, and so does NewSegmentStore: every store
// of one session shares its bookkeeping.
func NewSegmentStore(sess drivers.OSSession) drivers.OSSession {
	mem, ok := sess.(*drivers.MemorySession)
	if !ok {
		return sess
	}
	segmentStoresMu.Lock()
	defer segmentStoresMu.Unlock()
	if store, ok := segmentStores[mem]; ok {
		return store
	}
	store := &SegmentStore{
		MemorySession: mem,
		files:         make(map[uint64]map[string]storedSegmentFile),
		holds:         make(map[uint64]int),
	}
	segmentStores[mem] = store
	return store
}

// ReadSegmentData returns the data of name in the memory session sess as its
// SegmentStore serves it: nil for a dropped file, and counted as a fetch by
// ReleaseSegmentAfterFetch. Sessions without a store read directly.
func ReadSegmentData(sess *drivers.MemorySession, name string) []byte {
	segmentStoresMu.Lock()
	store := segmentStores[sess]
	segmentStoresMu.Unlock()
	if store == nil {
		return sess.GetData(name)
	}
	return store.GetData(name)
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

// ReleaseSegmentAfterFetch calls release once every one of uris has been read
// from sess, or after wait, whichever comes first. A caller that answers with
// the URIs of files in sess holds their segment until the receiver downloaded
// them. For sessions that are not a SegmentStore, or without uris, it calls
// release at once.
func ReleaseSegmentAfterFetch(sess drivers.OSSession, uris []string, wait time.Duration, release func()) {
	store, ok := sess.(*SegmentStore)
	if !ok || len(uris) == 0 {
		release()
		return
	}
	f := &segmentFetch{pending: make(map[string]struct{}, len(uris)), release: release}
	for _, uri := range uris {
		f.pending[fetchKey(uri)] = struct{}{}
	}
	store.mu.Lock()
	store.fetches = append(store.fetches, f)
	f.timer = time.AfterFunc(wait, func() {
		store.mu.Lock()
		store.removeFetch(f)
		store.mu.Unlock()
		f.release()
	})
	store.mu.Unlock()
}

// fetchKey reduces an absolute URI, a /stream/ path or a session-relative name
// of a stored file to "<session>/<directory>/<file>".
func fetchKey(name string) string {
	if i := strings.Index(name, "/stream/"); i >= 0 {
		name = name[i+len("/stream/"):]
	}
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

func (s *SegmentStore) removeFetch(f *segmentFetch) {
	for i, other := range s.fetches {
		if other == f {
			s.fetches = append(s.fetches[:i], s.fetches[i+1:]...)
			return
		}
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

// GetData returns the data of a file the session holds, or nil when it holds
// none or the file was dropped.
func (s *SegmentStore) GetData(name string) []byte {
	data := s.MemorySession.GetData(name)
	if len(data) == 0 {
		return nil
	}
	s.fetched(name)
	return data
}

func (s *SegmentStore) ReadData(ctx context.Context, name string) (*drivers.FileInfoReader, error) {
	data := s.GetData(name)
	if data == nil {
		return nil, errors.New("Not found")
	}
	size := int64(len(data))
	return &drivers.FileInfoReader{
		FileInfo: drivers.FileInfo{Name: name, Size: &size},
		Body:     io.NopCloser(bytes.NewReader(data)),
	}, nil
}

// fetched ends every fetch hold whose last pending file name is.
func (s *SegmentStore) fetched(name string) {
	key := fetchKey(name)
	var done []*segmentFetch
	s.mu.Lock()
	kept := s.fetches[:0]
	for _, f := range s.fetches {
		delete(f.pending, key)
		if len(f.pending) == 0 && f.timer.Stop() {
			done = append(done, f)
			continue
		}
		kept = append(kept, f)
	}
	s.fetches = kept
	s.mu.Unlock()
	for _, f := range done {
		f.release()
	}
}

// EndSession ends the memory session and every hold waiting for a fetch.
func (s *SegmentStore) EndSession() {
	segmentStoresMu.Lock()
	if segmentStores[s.MemorySession] == s {
		delete(segmentStores, s.MemorySession)
	}
	segmentStoresMu.Unlock()
	s.mu.Lock()
	for _, f := range s.fetches {
		f.timer.Stop()
	}
	s.fetches = nil
	s.order, s.total, s.hasNewest = nil, 0, false
	s.files = make(map[uint64]map[string]storedSegmentFile)
	s.mu.Unlock()
	s.MemorySession.EndSession()
}

func (s *SegmentStore) SaveData(ctx context.Context, name string, data io.Reader, fields *drivers.FileProperties, timeout time.Duration) (string, error) {
	// The data is read before the store's lock is taken, so a slow reader does
	// not stall the session's other saves and reads.
	buf, err := io.ReadAll(data)
	if err != nil {
		return "", err
	}
	seq, isSegment := segmentSeq(name)
	if !isSegment {
		s.mu.Lock()
		defer s.mu.Unlock()
		uri, err := s.MemorySession.SaveData(ctx, name, bytes.NewReader(buf), fields, timeout)
		s.forgetEvicted()
		return uri, err
	}
	// A segment being saved is held so a concurrent trim cannot drop the file
	// between its save and its record.
	release := HoldSegment(s, seq)
	defer release()
	s.mu.Lock()
	defer s.mu.Unlock()
	uri, err := s.MemorySession.SaveData(ctx, name, bytes.NewReader(buf), fields, timeout)
	if err != nil {
		return uri, err
	}
	files, ok := s.files[seq]
	if !ok {
		files = make(map[string]storedSegmentFile)
		s.files[seq] = files
		s.order = append(s.order, seq)
	}
	s.total += len(buf) - files[name].size
	files[name] = storedSegmentFile{uri: uri, size: len(buf)}
	if !s.hasNewest || seq > s.newest {
		s.newest, s.hasNewest = seq, true
	}
	s.forgetEvicted()
	return uri, nil
}

// forgetEvicted stops counting the files the memory driver no longer holds:
// each new name saved to a directory evicts that directory's oldest file.
// Callers hold s.mu.
func (s *SegmentStore) forgetEvicted() {
	kept := s.order[:0]
	for _, seq := range s.order {
		files := s.files[seq]
		for name, f := range files {
			if s.MemorySession.GetData(f.uri) == nil {
				s.total -= f.size
				delete(files, name)
			}
		}
		if len(files) == 0 {
			delete(s.files, seq)
			continue
		}
		kept = append(kept, seq)
	}
	s.order = kept
}

// trim drops the oldest segments that are neither the newest nor held until
// the files the session holds are back within SegmentStoreMaxBytes.
func (s *SegmentStore) trim() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetEvicted()
	kept := s.order[:0]
	for _, seq := range s.order {
		if s.total <= SegmentStoreMaxBytes || seq == s.newest || s.holds[seq] > 0 {
			kept = append(kept, seq)
			continue
		}
		for name, f := range s.files[seq] {
			// Saving a name the driver holds replaces that file in its slot.
			// forgetEvicted above left only such names, and s.mu keeps any
			// other save of this store from evicting one in between.
			if s.MemorySession.GetData(f.uri) != nil {
				_, _ = s.MemorySession.SaveData(context.Background(), name, bytes.NewReader(nil), nil, 0)
			}
			s.total -= f.size
		}
		delete(s.files, seq)
	}
	s.order = kept
}
