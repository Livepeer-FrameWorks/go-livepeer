package core

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/livepeer/go-tools/drivers"
	"github.com/stretchr/testify/require"
)

func newTestSegmentStore(t *testing.T, sessionID string) *SegmentStore {
	t.Helper()
	u, err := url.Parse("")
	require.NoError(t, err)
	store, ok := NewSegmentStore(drivers.NewMemoryDriver(u).NewSession(sessionID)).(*SegmentStore)
	require.True(t, ok)
	return store
}

// saveSegment stores seq's source and one rendition while the segment is held,
// as HandlePush does, and returns the release of that hold.
func saveSegment(t *testing.T, store *SegmentStore, seq uint64, data []byte) func() {
	t.Helper()
	release := HoldSegment(store, seq)
	for _, dir := range []string{"source", "P720"} {
		_, err := store.SaveData(context.Background(), fmt.Sprintf("%s/%d.ts", dir, seq), bytes.NewReader(data), nil, 0)
		require.NoError(t, err)
	}
	return release
}

// storedLen is the length of what the memory driver itself serves for a file,
// which is what the HLS segment handler reads; -1 when the driver has no entry.
func storedLen(store *SegmentStore, sessionID, dir string, seq uint64) int {
	data := store.MemorySession.GetData(fmt.Sprintf("%s/%s/%d.ts", sessionID, dir, seq))
	if data == nil {
		return -1
	}
	return len(data)
}

// The memory driver keeps twelve files per directory and evicts older ones on
// its own. A trim that has to drop many segments the driver already evicted
// must not touch the driver's remaining files: the newest segment, which is
// also held, stays stored with all its data.
func TestSegmentStore_HeldNewestSegmentSurvivesATrimOfManyEvictedSegments(t *testing.T) {
	store := newTestSegmentStore(t, "mid")
	small := bytes.Repeat([]byte{1}, 1<<20)
	big := bytes.Repeat([]byte{2}, 16<<20)
	for seq := uint64(1); seq <= 80; seq++ {
		data := small
		if seq > 70 {
			data = big
		}
		release := saveSegment(t, store, seq, data)
		for _, dir := range []string{"source", "P720"} {
			require.Equalf(t, len(data), storedLen(store, "mid", dir, seq), "held newest segment %s/%d", dir, seq)
		}
		release()
		for _, dir := range []string{"source", "P720"} {
			require.Equalf(t, len(data), storedLen(store, "mid", dir, seq), "newest segment %s/%d after its release", dir, seq)
		}
	}
}

// Segments of a live stream that stay far below the bound keep the driver's
// whole twelve-segment window per directory, also long after the stream has
// pushed more than SegmentStoreMaxBytes in total.
func TestSegmentStore_SmallSegmentsKeepTheDriversWindowPastTheBound(t *testing.T) {
	store := newTestSegmentStore(t, "mid")
	seg := bytes.Repeat([]byte{1}, 1<<20)
	const pushes = 100 // 200 MiB pushed in total
	for seq := uint64(1); seq <= pushes; seq++ {
		saveSegment(t, store, seq, seg)()
	}
	for _, dir := range []string{"source", "P720"} {
		var kept []uint64
		for seq := uint64(1); seq <= pushes; seq++ {
			if storedLen(store, "mid", dir, seq) == len(seg) {
				kept = append(kept, seq)
			}
		}
		require.Equalf(t, []uint64{89, 90, 91, 92, 93, 94, 95, 96, 97, 98, 99, 100}, kept, "segments %s keeps", dir)
	}
}

// A segment dropped to stay within the bound reads as not found through the
// store and through the driver's HLS readers, which treat no data as not
// found, while the segments kept stay readable.
func TestSegmentStore_DroppedSegmentReadsAsNotFound(t *testing.T) {
	store := newTestSegmentStore(t, "mid")
	seg := bytes.Repeat([]byte{1}, 16<<20)
	var uris []string
	for seq := uint64(1); seq <= 4; seq++ {
		release := HoldSegment(store, seq)
		uri, err := store.SaveData(context.Background(), fmt.Sprintf("source/%d.ts", seq), bytes.NewReader(seg), nil, 0)
		require.NoError(t, err)
		uris = append(uris, uri)
		_, err = store.SaveData(context.Background(), fmt.Sprintf("P720/%d.ts", seq), bytes.NewReader(seg), nil, 0)
		require.NoError(t, err)
		release()
	}
	// 4 segments of 32 MiB each: only the newest two fit within 64 MiB.
	for _, name := range []string{uris[0], "mid/source/1.ts", "mid/P720/2.ts"} {
		require.Nilf(t, store.GetData(name), "GetData(%q) of a dropped segment", name)
		_, err := store.ReadData(context.Background(), name)
		require.Errorf(t, err, "ReadData(%q) of a dropped segment", name)
	}
	for _, dir := range []string{"source", "P720"} {
		for _, seq := range []uint64{1, 2} {
			require.LessOrEqualf(t, storedLen(store, "mid", dir, seq), 0, "driver data of dropped segment %s/%d", dir, seq)
		}
		for _, seq := range []uint64{3, 4} {
			require.Equalf(t, len(seg), storedLen(store, "mid", dir, seq), "kept segment %s/%d", dir, seq)
		}
	}
	require.Len(t, store.GetData(uris[3]), len(seg))
	r, err := store.ReadData(context.Background(), uris[3])
	require.NoError(t, err)
	require.EqualValues(t, len(seg), *r.Size)
}

// A segment answered with its URIs stays stored until each of them was read
// through the HLS segment handler's path, and when nobody reads them, until
// the wait runs out.
func TestSegmentStore_FetchHoldEndsWhenAllFilesWereReadOrAfterTheWait(t *testing.T) {
	store := newTestSegmentStore(t, "mid")
	seg := bytes.Repeat([]byte{1}, 40<<20)

	save := func(seq uint64) string {
		uri, err := store.SaveData(context.Background(), fmt.Sprintf("P720/%d.ts", seq), bytes.NewReader(seg), nil, 0)
		require.NoError(t, err)
		return uri
	}
	// Segment 2 arrives first and is fetched; segment 1 is answered after it.
	uri2 := save(2)
	ReleaseSegmentAfterFetch(store, []string{uri2}, time.Hour, HoldSegment(store, 2))
	require.NotNil(t, ReadSegmentData(store.MemorySession, "mid/P720/2.ts"))
	release1 := HoldSegment(store, 1)
	uri1 := save(1)
	ReleaseSegmentAfterFetch(store, []string{uri1}, time.Hour, release1)
	require.Equal(t, len(seg), storedLen(store, "mid", "P720", 1), "segment 1 before its fetch")
	require.Len(t, ReadSegmentData(store.MemorySession, "mid/P720/1.ts"), len(seg))
	require.LessOrEqual(t, storedLen(store, "mid", "P720", 1), 0, "segment 1 after its fetch")
	require.Nil(t, ReadSegmentData(store.MemorySession, "mid/P720/1.ts"))

	// Segment 0 is answered too, but never fetched.
	release0 := HoldSegment(store, 0)
	uri0 := save(0)
	ReleaseSegmentAfterFetch(store, []string{uri0}, 50*time.Millisecond, release0)
	require.Equal(t, len(seg), storedLen(store, "mid", "P720", 0), "segment 0 within the wait")
	require.Eventually(t, func() bool { return storedLen(store, "mid", "P720", 0) <= 0 }, 5*time.Second, 10*time.Millisecond, "segment 0 after the wait")
	require.Equal(t, len(seg), storedLen(store, "mid", "P720", 2), "the newest segment")
}
