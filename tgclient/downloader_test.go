package tgclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"telecloud/config"
	"telecloud/database"

	"github.com/gotd/td/tg"
)

const testChunkSize = int64(1024 * 1024)

// newTestReader builds a reader backed by deterministic in-memory content instead
// of Telegram, and records how many fetches happen per offset. fetchDelay
// simulates network latency so that prefetches are still in flight when the
// synchronous path reaches them.
func newTestReader(t *testing.T, content []byte, depth int, fetchDelay time.Duration) (*tgFileReader, *fetchRecorder) {
	t.Helper()

	// Isolate from other tests: these are package-level singletons.
	globalChunkCache.Clear()
	globalPrefetchSem = make(chan struct{}, 32)

	// No Telegram sessions exist in tests; keep prefetch off the real bot pool.
	prev := pickDownloadAPI
	pickDownloadAPI = func() *tg.Client { return nil }
	t.Cleanup(func() { pickDownloadAPI = prev })

	msgID := int(nextTestMsgID.Add(1))
	rec := &fetchRecorder{perOffset: map[int64]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	r := &tgFileReader{
		ctx:              ctx,
		cancel:           cancel,
		size:             int64(len(content)),
		msgID:            msgID,
		prefetchChunks:   make(map[int64][]byte),
		prefetchInflight: make(map[int64]chan struct{}),
		prefetchDepth:    depth,
		lastChunkStart:   -1,
		prefetchSem:      make(chan struct{}, depth),
	}
	r.fetch = func(_ *tg.Client, offset int64, limit int64) ([]byte, error) {
		rec.record(offset)
		if fetchDelay > 0 {
			time.Sleep(fetchDelay)
		}
		end := offset + limit
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		if offset >= end {
			return nil, fmt.Errorf("offset %d out of range", offset)
		}
		return append([]byte(nil), content[offset:end]...), nil
	}

	// Registered last so it runs first: prefetch goroutines must be done before
	// the cleanups above restore the package-level hooks they read.
	t.Cleanup(r.waitForPrefetches)
	return r, rec
}

var nextTestMsgID atomic.Int64

type fetchRecorder struct {
	mu        sync.Mutex
	perOffset map[int64]int
	total     int
}

func (f *fetchRecorder) record(offset int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.perOffset[offset]++
	f.total++
}

func (f *fetchRecorder) snapshot() (map[int64]int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int64]int, len(f.perOffset))
	for k, v := range f.perOffset {
		out[k] = v
	}
	return out, f.total
}

func makeContent(n int64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// The whole point of streaming is serving correct bytes; prefetching must not
// corrupt or reorder them.
func TestReaderStreamsExactContent(t *testing.T) {
	content := makeContent(testChunkSize*5 + 12345)
	r, _ := newTestReader(t, content, 4, 0)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(content))
	}
}

// Reads after a seek must serve data from the new position, including seeks that
// land mid-chunk (the common case for HTTP Range requests).
func TestReaderSeekServesCorrectBytes(t *testing.T) {
	content := makeContent(testChunkSize*4 + 777)
	r, _ := newTestReader(t, content, 3, 0)

	for _, off := range []int64{0, 100, testChunkSize - 1, testChunkSize, testChunkSize*2 + 5000, int64(len(content)) - 10} {
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatalf("Seek(%d): %v", off, err)
		}
		buf := make([]byte, 4096)
		n, err := io.ReadFull(io.LimitReader(r, int64(len(buf))), buf)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		want := content[off:min64(off+int64(n), int64(len(content)))]
		if !bytes.Equal(buf[:n], want) {
			t.Fatalf("mismatch after seek to %d", off)
		}
	}
}

// Regression guard for the read-ahead optimization: sequential streaming must
// actually issue concurrent fetches rather than one blocking fetch per chunk.
func TestReaderPrefetchesAheadOfCursor(t *testing.T) {
	content := makeContent(testChunkSize * 10)
	r, rec := newTestReader(t, content, 4, 0)

	// Read just the first byte, then drain the in-flight prefetches.
	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}
	r.waitForPrefetches()

	offsets, _ := rec.snapshot()
	for i := int64(1); i <= 4; i++ {
		if offsets[i*testChunkSize] == 0 {
			t.Fatalf("chunk at offset %d was not prefetched; fetched offsets: %v", i*testChunkSize, offsets)
		}
	}
	if offsets[5*testChunkSize] != 0 {
		t.Fatalf("prefetched beyond the configured depth of 4")
	}
}

// A chunk already being prefetched must not be fetched a second time by the
// synchronous path, otherwise every chunk costs double the Telegram quota.
// The fetch delay makes the reader catch up with prefetches that are still in
// flight, which is exactly the case the in-flight dedup has to handle.
func TestReaderDoesNotFetchSameChunkTwice(t *testing.T) {
	content := makeContent(testChunkSize * 8)
	r, rec := newTestReader(t, content, 4, 20*time.Millisecond)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content mismatch")
	}
	r.waitForPrefetches()

	offsets, total := rec.snapshot()
	for off, count := range offsets {
		if count != 1 {
			t.Fatalf("chunk at offset %d fetched %d times, want exactly 1", off, count)
		}
	}
	if len(offsets) != 8 || total != 8 {
		t.Fatalf("fetched %d distinct chunks (%d total), want 8", len(offsets), total)
	}
}

// Seeking away must not leave results of superseded prefetches piling up in the
// per-reader buffer, which would grow memory without bound during heavy seeking.
func TestReaderDiscardsStalePrefetchAfterSeek(t *testing.T) {
	content := makeContent(testChunkSize * 20)
	r, _ := newTestReader(t, content, 4, 20*time.Millisecond)

	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if _, err := r.Seek(15*testChunkSize, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	r.waitForPrefetches()

	r.prefetchMu.Lock()
	buffered := len(r.prefetchChunks)
	r.prefetchMu.Unlock()
	if buffered != 0 {
		t.Fatalf("prefetch buffer holds %d stale chunks after seek, want 0", buffered)
	}
}

// The server-wide read-ahead budget is best-effort: when it is exhausted (many
// concurrent viewers) prefetching must simply stop rather than block, leak the
// per-reader slot, or serve wrong bytes.
func TestReaderStreamsCorrectlyWhenGlobalBudgetExhausted(t *testing.T) {
	content := makeContent(testChunkSize*4 + 999)
	r, rec := newTestReader(t, content, 4, 0)

	// Take the entire global budget so no prefetch can start.
	for i := 0; i < cap(globalPrefetchSem); i++ {
		globalPrefetchSem <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < cap(globalPrefetchSem); i++ {
			<-globalPrefetchSem
		}
	})

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content mismatch with prefetch disabled")
	}

	// Per-reader slots must all have been returned, not leaked by the rejected path.
	if len(r.prefetchSem) != 0 {
		t.Fatalf("leaked %d per-reader prefetch slots", len(r.prefetchSem))
	}
	_, total := rec.snapshot()
	if total != 5 {
		t.Fatalf("fetched %d chunks, want 5 (synchronous only, no prefetch)", total)
	}
}

// Closing the reader mid-stream (client aborts the request, very common with
// video players) must not leave Read blocked forever waiting on a prefetch.
func TestReaderReadUnblocksOnClose(t *testing.T) {
	content := makeContent(testChunkSize * 6)
	r, _ := newTestReader(t, content, 4, 50*time.Millisecond)

	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		// Jump to a chunk that a prefetch goroutine is still working on.
		if _, err := r.Seek(2*testChunkSize, io.SeekStart); err != nil {
			done <- err
			return
		}
		big := make([]byte, 4096)
		_, err := r.Read(big)
		done <- err
	}()

	r.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not return after Close")
	}
}

// waitForPrefetches blocks until every in-flight prefetch goroutine has finished.
func (r *tgFileReader) waitForPrefetches() {
	for i := 0; i < cap(r.prefetchSem); i++ {
		r.prefetchSem <- struct{}{}
	}
	for i := 0; i < cap(r.prefetchSem); i++ {
		<-r.prefetchSem
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func TestBlockCacheByteBudgetEviction(t *testing.T) {
	c := NewBlockCache(100)
	c.Add("big1", make([]byte, 60))
	c.Add("small1", make([]byte, 20))
	c.Add("small2", make([]byte, 20))
	// 60 + 20 + 20 = 100 bytes — all three fit.
	if _, ok := c.Get("big1"); !ok {
		t.Fatalf("expected big1 to stay cached within byte budget")
	}
	// Access order now: big1 (MRU), small2, small1 (LRU). Adding 30 bytes must evict small1 and small2.
	c.Add("mid", make([]byte, 30))
	if _, ok := c.Get("big1"); !ok {
		t.Fatalf("expected MRU big1 to survive eviction")
	}
	if _, ok := c.Get("small1"); ok {
		t.Fatalf("expected LRU small1 to be evicted")
	}
	if _, ok := c.Get("small2"); ok {
		t.Fatalf("expected small2 to be evicted to satisfy 100-byte budget")
	}
	if _, ok := c.Get("mid"); !ok {
		t.Fatalf("expected mid to be cached")
	}
	// Value larger than total budget must not be cached or evict existing items.
	c.Add("huge", make([]byte, 200))
	if _, ok := c.Get("huge"); ok {
		t.Fatalf("expected huge entry exceeding budget to be skipped")
	}
	if _, ok := c.Get("big1"); !ok {
		t.Fatalf("expected existing big1 to remain after oversized Add")
	}
}

func TestCrossReaderChunkSingleflight(t *testing.T) {
	globalChunkCache.Clear()
	msgID := int(nextTestMsgID.Add(1))
	payload := makeContent(testChunkSize)

	var calls atomic.Int32
	fetchFn := func(_ *tg.Client, offset int64, limit int64) ([]byte, error) {
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		return append([]byte(nil), payload...), nil
	}

	makeReader := func() *tgFileReader {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return &tgFileReader{
			ctx:              ctx,
			cancel:           cancel,
			size:             testChunkSize,
			msgID:            msgID,
			prefetchChunks:   make(map[int64][]byte),
			prefetchInflight: make(map[int64]chan struct{}),
			prefetchDepth:    0,
			lastChunkStart:   -1,
			prefetchSem:      make(chan struct{}, 1),
			fetch:            fetchFn,
		}
	}

	r1 := makeReader()
	r2 := makeReader()
	r3 := makeReader()

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, r := range []*tgFileReader{r1, r2, r3} {
		wg.Add(1)
		go func(rdr *tgFileReader) {
			defer wg.Done()
			got, err := io.ReadAll(rdr)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, payload) {
				errs <- fmt.Errorf("payload mismatch")
			}
		}(r)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reader error: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce 3 concurrent readers into 1 fetch, got %d", got)
	}
}

func TestAdaptivePrefetchAndReadLimit(t *testing.T) {
	content := makeContent(testChunkSize * 10)
	r, rec := newTestReader(t, content, 4, 0)
	r.SetAdaptivePrefetch(true)

	// Chunk 0 read should prefetch only 1 chunk ahead (depth 1).
	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("Read chunk 0: %v", err)
	}
	r.waitForPrefetches()
	offsets, _ := rec.snapshot()
	if offsets[testChunkSize] == 0 {
		t.Fatalf("expected adaptive prefetch of chunk 1 on first read")
	}
	if offsets[2*testChunkSize] != 0 {
		t.Fatalf("expected adaptive prefetch to stay at depth 1 on first read, got offsets %v", offsets)
	}

	// Finite readLimit caps prefetch strictly inside the requested byte range.
	r2, rec2 := newTestReader(t, content, 4, 0)
	r2.SetAdaptivePrefetch(true)
	r2.SetReadLimit(16384) // small Range: bytes=0-16383
	if _, err := r2.Read(buf); err != nil {
		t.Fatalf("Read limited range: %v", err)
	}
	r2.waitForPrefetches()
	offsets2, total2 := rec2.snapshot()
	if total2 != 1 || offsets2[testChunkSize] != 0 {
		t.Fatalf("expected zero prefetch beyond finite readLimit, got total=%d offsets=%v", total2, offsets2)
	}
}

func TestServeTelegramFileHeadAndNotModifiedSkipTelegram(t *testing.T) {
	orig := getSinglePartReader
	var calls atomic.Int32
	getSinglePartReader = func(_ context.Context, _ int, _ int64, _ *config.Config) (io.ReadSeekCloser, error) {
		calls.Add(1)
		return nil, fmt.Errorf("should not hit Telegram")
	}
	t.Cleanup(func() { getSinglePartReader = orig })

	msgID := 42
	file := database.File{
		ID:        99,
		Filename:  "clip.m4a",
		Size:      102400,
		MessageID: &msgID,
		CreatedAt: time.Unix(1700000000, 0).UTC(),
	}

	// HEAD with nil MimeType must still resolve audio/mp4 and never call Telegram.
	headReq := httptest.NewRequest(http.MethodHead, "/api/files/99/stream", nil)
	headRec := httptest.NewRecorder()
	if err := ServeTelegramFile(headReq, headRec, file, nil); err != nil {
		t.Fatalf("HEAD ServeTelegramFile error: %v", err)
	}
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headRec.Code)
	}
	if got := headRec.Header().Get("Content-Type"); got != "audio/mp4" {
		t.Fatalf("HEAD Content-Type = %q, want audio/mp4", got)
	}
	if got := headRec.Header().Get("Content-Length"); got != "102400" {
		t.Fatalf("HEAD Content-Length = %q, want 102400", got)
	}

	// Conditional GET matching ETag must return 304 without calling Telegram.
	etag := headRec.Header().Get("ETag")
	getReq := httptest.NewRequest(http.MethodGet, "/api/files/99/stream", nil)
	getReq.Header.Set("If-None-Match", etag)
	getRec := httptest.NewRecorder()
	if err := ServeTelegramFile(getReq, getRec, file, nil); err != nil {
		t.Fatalf("304 ServeTelegramFile error: %v", err)
	}
	if getRec.Code != http.StatusNotModified {
		t.Fatalf("GET If-None-Match status = %d, want 304", getRec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 Telegram reader calls for HEAD and 304, got %d", calls.Load())
	}

	// Also confirm MKV override when MimeType is nil.
	mkvFile := file
	mkvFile.Filename = "movie.mkv"
	if got := ResolveMediaMimeType(mkvFile.Filename, nil); got != "video/mp4" {
		t.Fatalf("ResolveMediaMimeType(movie.mkv, nil) = %q, want video/mp4", got)
	}

	// Verify parseSingleFiniteRangeEnd helper.
	if end, ok := parseSingleFiniteRangeEnd("bytes=0-1", 1000); !ok || end != 2 {
		t.Fatalf("parseSingleFiniteRangeEnd(bytes=0-1) = (%d, %v), want (2, true)", end, ok)
	}
	if end, ok := parseSingleFiniteRangeEnd("bytes=500-", 1000); ok || end != 0 {
		t.Fatalf("parseSingleFiniteRangeEnd(bytes=500-) = (%d, %v), want (0, false)", end, ok)
	}
	if end, ok := parseSingleFiniteRangeEnd("bytes=-256", 1000); !ok || end != 1000 {
		t.Fatalf("parseSingleFiniteRangeEnd(bytes=-256) = (%d, %v), want (1000, true)", end, ok)
	}
}

func TestGlobalChunkFetchCapDuringAbandonedPrefetches(t *testing.T) {
	globalChunkCache.Clear()
	prev := pickDownloadAPI
	pickDownloadAPI = func() *tg.Client { return nil }
	t.Cleanup(func() { pickDownloadAPI = prev })

	var inflight atomic.Int32
	var maxInflight atomic.Int32
	release := make(chan struct{})
	var allDone sync.WaitGroup

	total := 40
	waveSize := 20
	allDone.Add(total)
	spawnWave := func() []*tgFileReader {
		wave := make([]*tgFileReader, 0, waveSize)
		for i := 0; i < waveSize; i++ {
			msgID := int(nextTestMsgID.Add(1))
			ctx, cancel := context.WithCancel(context.Background())
			r := &tgFileReader{
				ctx:              ctx,
				cancel:           cancel,
				size:             testChunkSize * 2,
				msgID:            msgID,
				prefetchChunks:   make(map[int64][]byte),
				prefetchInflight: make(map[int64]chan struct{}),
				prefetchDepth:    1,
				lastChunkStart:   -1,
				prefetchSem:      make(chan struct{}, 1),
				fetch: func(_ *tg.Client, _ int64, _ int64) ([]byte, error) {
					defer allDone.Done()
					cur := inflight.Add(1)
					for {
						prevMax := maxInflight.Load()
						if cur <= prevMax || maxInflight.CompareAndSwap(prevMax, cur) {
							break
						}
					}
					<-release
					inflight.Add(-1)
					return []byte{1, 2, 3}, nil
				},
			}
			wave = append(wave, r)
			r.triggerPrefetch(0, testChunkSize)
		}
		return wave
	}

	// Wave 1: 20 prefetches enter fetch and block on release, then callers cancel
	// so all 20 globalPrefetchSem slots are returned while RPCs are still active.
	wave1 := spawnWave()
	time.Sleep(20 * time.Millisecond)
	for _, r := range wave1 {
		r.Close()
		r.waitForPrefetches()
	}

	// Wave 2: 20 more prefetches pass globalPrefetchSem while Wave 1's RPCs are
	// still running. globalChunkFetchSem must cap total concurrent RPCs at 32.
	wave2 := spawnWave()
	time.Sleep(40 * time.Millisecond)

	gotDuringOverlap := maxInflight.Load()
	close(release)
	allDone.Wait()
	for _, r := range wave2 {
		r.Close()
		r.waitForPrefetches()
	}

	if gotDuringOverlap > int32(cap(globalChunkFetchSem)) {
		t.Fatalf("concurrent chunk fetches reached %d, exceeded cap %d", gotDuringOverlap, cap(globalChunkFetchSem))
	}
	if gotDuringOverlap == 0 {
		t.Fatalf("expected fetches to execute")
	}
}

func TestMultiPartReaderRespectsFiniteReadLimit(t *testing.T) {
	globalChunkCache.Clear()
	orig := getSinglePartReader
	t.Cleanup(func() { getSinglePartReader = orig })

	partSize := testChunkSize * 2 // 2 MiB per part (inside prefetchThreshold)
	part0Content := makeContent(partSize)
	var part1Opened atomic.Int32
	var part0FetchOffsets []int64
	var mu sync.Mutex

	getSinglePartReader = func(ctx context.Context, msgID int, size int64, _ *config.Config) (io.ReadSeekCloser, error) {
		if msgID == 2002 {
			part1Opened.Add(1)
			return nil, fmt.Errorf("part 1 must not be opened when readLimit ends inside part 0")
		}
		c, cancel := context.WithCancel(ctx)
		r := &tgFileReader{
			ctx:              c,
			cancel:           cancel,
			size:             size,
			msgID:            msgID,
			prefetchChunks:   make(map[int64][]byte),
			prefetchInflight: make(map[int64]chan struct{}),
			prefetchDepth:    4,
			lastChunkStart:   -1,
			prefetchSem:      make(chan struct{}, 4),
			fetch: func(_ *tg.Client, offset int64, limit int64) ([]byte, error) {
				mu.Lock()
				part0FetchOffsets = append(part0FetchOffsets, offset)
				mu.Unlock()
				end := min64(offset+limit, int64(len(part0Content)))
				return append([]byte(nil), part0Content[offset:end]...), nil
			},
		}
		return r, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mp := &multiPartReader{
		ctx:    ctx,
		cancel: cancel,
		parts: []database.FilePart{
			{MessageID: 2001, Size: partSize},
			{MessageID: 2002, Size: partSize},
		},
		size: partSize * 2,
	}
	mp.SetAdaptivePrefetch(true)
	mp.SetReadLimit(16384) // strictly inside part 0, far before part 1

	buf := make([]byte, 4096)
	if _, err := mp.Read(buf); err != nil {
		t.Fatalf("mp.Read: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	if got := part1Opened.Load(); got != 0 {
		t.Fatalf("expected part 1 not to be opened/prefetched, opened %d times", got)
	}
	mu.Lock()
	offsets := append([]int64(nil), part0FetchOffsets...)
	mu.Unlock()
	for _, off := range offsets {
		if off > 0 {
			t.Fatalf("expected zero prefetch past readLimit 16384, fetched offset %d", off)
		}
	}
}
