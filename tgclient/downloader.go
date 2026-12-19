package tgclient

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"telecloud/config"
	"telecloud/database"

	"github.com/gotd/td/tg"
	"golang.org/x/sync/singleflight"
)

// BlockCache implements a thread-safe byte-budget LRU cache for file chunks.
type BlockCache struct {
	mu        sync.Mutex
	maxBytes  int64
	currBytes int64
	ll        *list.List
	cache     map[string]*list.Element
}

type cacheEntry struct {
	key   string
	value []byte
}

func NewBlockCache(maxBytes int64) *BlockCache {
	if maxBytes <= 0 {
		maxBytes = 128 * 1024 * 1024
	}
	return &BlockCache{
		maxBytes: maxBytes,
		ll:       list.New(),
		cache:    make(map[string]*list.Element),
	}
}

func (c *BlockCache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ele, hit := c.cache[key]; hit {
		c.ll.MoveToFront(ele)
		return ele.Value.(*cacheEntry).value, true
	}
	return nil, false
}

func (c *BlockCache) Add(key string, value []byte) {
	size := int64(len(value))
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > c.maxBytes {
		return
	}
	if ele, hit := c.cache[key]; hit {
		entry := ele.Value.(*cacheEntry)
		c.currBytes += size - int64(len(entry.value))
		entry.value = value
		c.ll.MoveToFront(ele)
	} else {
		ele := c.ll.PushFront(&cacheEntry{key, value})
		c.cache[key] = ele
		c.currBytes += size
	}
	for c.currBytes > c.maxBytes && c.ll.Len() > 0 {
		c.removeOldest()
	}
}

func (c *BlockCache) removeOldest() {
	ele := c.ll.Back()
	if ele != nil {
		c.ll.Remove(ele)
		kv := ele.Value.(*cacheEntry)
		c.currBytes -= int64(len(kv.value))
		delete(c.cache, kv.key)
	}
}

func (c *BlockCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.cache = make(map[string]*list.Element)
	c.currBytes = 0
}

type locationCacheKey struct {
	api   *tg.Client
	msgID int
}

const maxPerSessionChunkFetches = 6

var (
	locationCache      = make(map[locationCacheKey]*cachedLocation)
	cacheMutex         sync.RWMutex
	globalChunkCache   = NewBlockCache(128 * 1024 * 1024) // 128 MiB byte budget
	globalChunkFlight  singleflight.Group
	locationFlight     singleflight.Group
	sessionSemMu       sync.Mutex
	perSessionChunkSem = make(map[*tg.Client]chan struct{})

	// globalPrefetchSem caps read-ahead requests across *all* concurrent streams.
	// Without it every viewer independently keeps prefetchDepth chunks in flight,
	// so a few dozen viewers would swamp the handful of Telegram sessions and
	// trigger FLOOD_WAIT. Prefetch is best-effort: once the budget is exhausted
	// the reader silently falls back to fetching on demand, which is exactly the
	// behaviour before read-ahead existed.
	globalPrefetchSem = make(chan struct{}, 32)

	// globalChunkFetchSem hard-caps actual concurrent chunk RPCs inside
	// globalChunkFlight.DoChan. Because singleflight fetches run with a detached
	// context, a caller disconnecting can release globalPrefetchSem early; this
	// semaphore ensures abandoned prefetches never exceed the Telegram RPC cap.
	globalChunkFetchSem = make(chan struct{}, 32)
)

func getSessionChunkSem(api *tg.Client) chan struct{} {
	if api == nil {
		return nil
	}
	sessionSemMu.Lock()
	defer sessionSemMu.Unlock()
	sem, ok := perSessionChunkSem[api]
	if !ok {
		sem = make(chan struct{}, maxPerSessionChunkFetches)
		perSessionChunkSem[api] = sem
	}
	return sem
}

func clearDownloaderSessionCaches() {
	cacheMutex.Lock()
	locationCache = make(map[locationCacheKey]*cachedLocation)
	cacheMutex.Unlock()

	sessionSemMu.Lock()
	perSessionChunkSem = make(map[*tg.Client]chan struct{})
	sessionSemMu.Unlock()
}

func init() {
	// Dọn dẹp location cache expired mỗi 30 phút
	go func() {
		ticker := time.NewTicker(30 * time.Minute)
		for range ticker.C {
			now := time.Now()
			cacheMutex.Lock()
			for k, v := range locationCache {
				if now.After(v.expiresAt) {
					delete(locationCache, k)
				}
			}
			cacheMutex.Unlock()
		}
	}()
}

type cachedLocation struct {
	loc       tg.InputFileLocationClass
	api       *tg.Client // Store the API client that resolved this location
	expiresAt time.Time
}

type streamTuner interface {
	SetAdaptivePrefetch(enabled bool)
	SetReadLimit(limit int64)
}

type tgFileReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	api    *tg.Client
	loc    tg.InputFileLocationClass
	size   int64
	offset int64
	msgID  int
	cfg    *config.Config

	// Current chunk (served synchronously)
	chunkData   []byte
	chunkOffset int64

	// Prefetch buffer
	prefetchChunks   map[int64][]byte        // offset → prefetched chunk data
	prefetchInflight map[int64]chan struct{} // offset → channel closed when that fetch finishes
	prefetchGen      uint64                  // bumped on Seek to discard in-flight results
	prefetchDepth    int                     // how many chunks to keep in flight ahead of the cursor
	adaptivePrefetch bool                    // ramp up prefetch depth on sequential reads
	seqChunks        int                     // consecutive sequential chunks read since open/seek
	lastChunkStart   int64                   // previous chunk start offset (-1 if none)
	readLimit        int64                   // exclusive upper bound for prefetch (0 = full file)
	prefetchMu       sync.Mutex
	prefetchSem      chan struct{} // caps concurrent prefetch goroutines for this reader
	locMu            sync.Mutex    // Protects loc and api updates during file reference refreshes

	// fetch performs the actual chunk download. Indirected so tests can run the
	// caching/prefetch logic without touching the network.
	fetch func(api *tg.Client, offset int64, limit int64) ([]byte, error)
}

func (r *tgFileReader) SetAdaptivePrefetch(enabled bool) {
	r.prefetchMu.Lock()
	r.adaptivePrefetch = enabled
	if r.lastChunkStart == 0 && r.chunkData == nil {
		r.lastChunkStart = -1
	}
	r.prefetchMu.Unlock()
}

func (r *tgFileReader) SetReadLimit(limit int64) {
	r.prefetchMu.Lock()
	r.readLimit = limit
	r.prefetchMu.Unlock()
}

func (r *tgFileReader) effectivePrefetchDepth() int {
	r.prefetchMu.Lock()
	adaptive := r.adaptivePrefetch
	seq := r.seqChunks
	depth := r.prefetchDepth
	r.prefetchMu.Unlock()

	if !adaptive {
		return depth
	}
	switch {
	case seq <= 0:
		if depth < 1 {
			return depth
		}
		return 1
	case seq == 1:
		if depth < 2 {
			return depth
		}
		return 2
	default:
		return depth
	}
}

// pickDownloadAPI selects the session used for background prefetches.
var pickDownloadAPI = GetAPI

func (r *tgFileReader) Close() error {
	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

func (r *tgFileReader) Read(p []byte) (int, error) {
	if r.offset >= r.size {
		return 0, io.EOF
	}

	const chunkSize = int64(1024 * 1024)

	// If we have no data or the current offset is outside our cached chunk, load it
	if r.chunkData == nil || r.offset < r.chunkOffset || r.offset >= r.chunkOffset+int64(len(r.chunkData)) {
		chunkStart := (r.offset / chunkSize) * chunkSize

		r.prefetchMu.Lock()
		if r.lastChunkStart >= 0 && chunkStart == r.lastChunkStart+chunkSize {
			r.seqChunks++
		} else {
			r.seqChunks = 0
		}
		r.lastChunkStart = chunkStart
		r.prefetchMu.Unlock()

		// Kick off the read-ahead window BEFORE blocking on the current chunk, so the
		// following chunks are already downloading in parallel while we wait for this one.
		r.fillPrefetchWindow(chunkStart, chunkSize)

		data, err := r.getChunk(chunkStart, chunkSize)
		if err != nil {
			return 0, err
		}
		if r.offset >= chunkStart+int64(len(data)) {
			return 0, io.ErrUnexpectedEOF
		}
		r.chunkData = data
		r.chunkOffset = chunkStart
	}

	// Copy data to caller's buffer
	inChunkOffset := r.offset - r.chunkOffset
	n := copy(p, r.chunkData[inChunkOffset:])
	r.offset += int64(n)

	// Top the window back up as prefetch goroutines complete.
	r.fillPrefetchWindow(r.chunkOffset, chunkSize)

	return n, nil
}

// getChunk returns the chunk starting at chunkStart, preferring (in order) the
// prefetch buffer, an already in-flight prefetch, the global cache, and finally a
// synchronous fetch. Waiting on an in-flight prefetch avoids issuing a duplicate
// upload.getFile for a chunk that is already being downloaded.
func (r *tgFileReader) getChunk(chunkStart int64, chunkSize int64) ([]byte, error) {
	cacheKey := fmt.Sprintf("%d_%d", r.msgID, chunkStart)

	r.prefetchMu.Lock()
	if data, ok := r.prefetchChunks[chunkStart]; ok {
		delete(r.prefetchChunks, chunkStart)
		r.prefetchMu.Unlock()
		return data, nil
	}
	done, inflight := r.prefetchInflight[chunkStart]
	r.prefetchMu.Unlock()

	if inflight {
		select {
		case <-done:
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		}
		r.prefetchMu.Lock()
		if data, ok := r.prefetchChunks[chunkStart]; ok {
			delete(r.prefetchChunks, chunkStart)
			r.prefetchMu.Unlock()
			return data, nil
		}
		r.prefetchMu.Unlock()
		// Prefetch failed or was discarded by a seek; fall through.
	}

	if data, ok := globalChunkCache.Get(cacheKey); ok {
		return data, nil
	}

	return r.fetchChunkDedup(r.api, chunkStart, chunkSize)
}

// fetchChunkDedup coalesces concurrent fetches of the same (msgID, offset) across
// all readers via globalChunkFlight so overlapping Range requests, rapid seeks, or
// shared viewers trigger only one Telegram RPC. Each caller still honors its own
// context cancellation.
func (r *tgFileReader) fetchChunkDedup(api *tg.Client, offset int64, limit int64) ([]byte, error) {
	cacheKey := fmt.Sprintf("%d_%d", r.msgID, offset)
	if data, ok := globalChunkCache.Get(cacheKey); ok {
		return data, nil
	}

	ch := globalChunkFlight.DoChan(cacheKey, func() (interface{}, error) {
		if data, ok := globalChunkCache.Get(cacheKey); ok {
			return data, nil
		}
		if sessSem := getSessionChunkSem(api); sessSem != nil {
			sessSem <- struct{}{}
			defer func() { <-sessSem }()
		}
		globalChunkFetchSem <- struct{}{}
		defer func() { <-globalChunkFetchSem }()
		if data, ok := globalChunkCache.Get(cacheKey); ok {
			return data, nil
		}
		data, err := r.fetch(api, offset, limit)
		if err != nil {
			return nil, err
		}
		globalChunkCache.Add(cacheKey, data)
		return data, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]byte), nil
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

// fillPrefetchWindow keeps up to effectivePrefetchDepth chunks after fromChunk in flight.
func (r *tgFileReader) fillPrefetchWindow(fromChunk int64, chunkSize int64) {
	depth := r.effectivePrefetchDepth()
	for i := int64(1); i <= int64(depth); i++ {
		r.triggerPrefetch(fromChunk+i*chunkSize, chunkSize)
	}
}

// triggerPrefetch launches a background goroutine to fetch one chunk using a
// different bot than the synchronous path. This spreads the Telegram rate-limit
// across sessions without overwhelming a single DC.
func (r *tgFileReader) triggerPrefetch(offset int64, limit int64) {
	r.prefetchMu.Lock()
	upperBound := r.size
	if r.readLimit > 0 && r.readLimit < upperBound {
		upperBound = r.readLimit
	}
	r.prefetchMu.Unlock()

	if offset >= upperBound {
		return
	}

	// Check if already in global chunk cache
	cacheKey := fmt.Sprintf("%d_%d", r.msgID, offset)
	if _, ok := globalChunkCache.Get(cacheKey); ok {
		return
	}

	r.prefetchMu.Lock()
	// Already prefetched or being prefetched locally
	if _, exists := r.prefetchChunks[offset]; exists {
		r.prefetchMu.Unlock()
		return
	}
	if _, running := r.prefetchInflight[offset]; running {
		r.prefetchMu.Unlock()
		return
	}
	// Non-blocking: respect the per-reader concurrency cap.
	select {
	case r.prefetchSem <- struct{}{}:
	default:
		r.prefetchMu.Unlock()
		return
	}
	// Non-blocking: respect the server-wide read-ahead budget shared by all streams.
	select {
	case globalPrefetchSem <- struct{}{}:
	default:
		<-r.prefetchSem
		r.prefetchMu.Unlock()
		return
	}
	done := make(chan struct{})
	r.prefetchInflight[offset] = done
	gen := r.prefetchGen
	r.prefetchMu.Unlock()

	go func() {
		defer func() {
			r.prefetchMu.Lock()
			if r.prefetchInflight[offset] == done {
				delete(r.prefetchInflight, offset)
			}
			r.prefetchMu.Unlock()
			close(done)
			<-globalPrefetchSem
			<-r.prefetchSem
		}()

		// Use a different bot than the one used for the synchronous path
		data, err := r.fetchChunkDedup(pickDownloadAPI(), offset, limit)
		if err != nil {
			return
		}

		r.prefetchMu.Lock()
		// Discard if the caller seeked away: the chunk stays in the global cache,
		// but the per-reader buffer must not grow with chunks nobody will read.
		if r.prefetchGen == gen {
			r.prefetchChunks[offset] = data
		}
		r.prefetchMu.Unlock()
	}()
}

func (r *tgFileReader) fetchChunk(api *tg.Client, offset int64, limit int64) ([]byte, error) {
	// Detach from caller's request context so one client disconnecting does not
	// abort a singleflight chunk shared with another active viewer.
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer fetchCancel()

	var loc tg.InputFileLocationClass
	if api == r.api {
		r.locMu.Lock()
		loc = r.loc
		r.locMu.Unlock()
	} else {
		var errLoc error
		loc, errLoc = getOrResolveLocation(fetchCtx, api, r.msgID, r.cfg, false)
		if errLoc != nil || loc == nil {
			api = r.api
			r.locMu.Lock()
			loc = r.loc
			r.locMu.Unlock()
		}
	}

	req := &tg.UploadGetFileRequest{
		Precise:  true,
		Location: loc,
		Offset:   offset,
		Limit:    int(limit),
	}

	var res tg.UploadFileClass
	var err error
	refreshed := false
	for attempt := 0; attempt < 3; attempt++ {
		res, err = api.UploadGetFile(fetchCtx, req)
		if err == nil {
			// Check for incomplete reads (less bytes than requested limit and not EOF)
			if fileObj, ok := res.(*tg.UploadFile); ok {
				if len(fileObj.Bytes) < int(limit) && offset+int64(len(fileObj.Bytes)) < r.size {
					err = fmt.Errorf("incomplete read from telegram: got %d bytes, expected %d", len(fileObj.Bytes), limit)
					// Sleep briefly and retry
					select {
					case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
						continue
					case <-fetchCtx.Done():
						return nil, fetchCtx.Err()
					}
				}
			}
			break
		}
		if fetchCtx.Err() != nil {
			return nil, fetchCtx.Err()
		}
		errStr := err.Error()

		if isFileReferenceError(err) {
			if refreshed {
				// Already refreshed once in this fetchChunk call, don't loop infinitely
				continue
			}

			if api == r.api {
				r.locMu.Lock()
				// If another thread (e.g. prefetch or main read) has already refreshed the location,
				// req.Location would be different from the updated r.loc.
				// In that case, we can just use the new r.loc and retry immediately.
				if r.loc != req.Location {
					req.Location = r.loc
					r.locMu.Unlock()
					refreshed = true
					attempt-- // Do not consume a retry attempt
					log.Printf("[downloader] Another thread refreshed location for msgID %d, retrying with new location...", r.msgID)
					continue
				}
				r.locMu.Unlock()
			}

			log.Printf("[downloader] File reference expired/invalid for msgID %d, re-resolving...", r.msgID)

			// Re-resolve specifically for this session; fallback to main Client only if bot fails,
			// and switch api so the new file_reference is always paired with its owning session.
			resolvedAPI := api
			newLoc, errResolve := getOrResolveLocation(fetchCtx, api, r.msgID, r.cfg, true)
			if errResolve != nil && Client != nil && api != Client.API() {
				mainApi := Client.API()
				if fallbackLoc, fallbackErr := getOrResolveLocation(fetchCtx, mainApi, r.msgID, r.cfg, true); fallbackErr == nil && fallbackLoc != nil {
					resolvedAPI = mainApi
					newLoc = fallbackLoc
					errResolve = nil
				}
			}

			if errResolve == nil && newLoc != nil {
				if api == r.api && resolvedAPI == r.api {
					r.locMu.Lock()
					r.loc = newLoc
					r.locMu.Unlock()
				}
				api = resolvedAPI
				req.Location = newLoc
				refreshed = true
				attempt-- // Do not consume a retry attempt
				log.Printf("[downloader] Successfully re-resolved location for msgID %d, retrying chunk download...", r.msgID)
				continue
			} else {
				log.Printf("[downloader] Failed to re-resolve location for msgID %d: %v", r.msgID, errResolve)
			}
		}

		if secs, isFlood := ParseFloodWait(err); isFlood || strings.Contains(errStr, "TIMEOUT") || strings.Contains(errStr, "RPC_CALL_FAIL") {
			waitDuration := time.Duration(attempt+1) * 2 * time.Second
			if isFlood {
				// Take this session out of the rotation so other downloads stop
				// picking it while it is rate-limited.
				MarkBotCooldown(api, secs)
				waitDuration = time.Duration(secs) * time.Second

				// Waiting out a long flood would stall the stream. Retry immediately on
				// another session using that session's own resolved file_reference.
				if next := GetAPI(); next != api {
					if nextLoc, errLoc := getOrResolveLocation(fetchCtx, next, r.msgID, r.cfg, false); errLoc == nil && nextLoc != nil {
						api = next
						req.Location = nextLoc
						refreshed = false
						waitDuration = 0
					}
				}
			}
			select {
			case <-time.After(waitDuration):
				continue
			case <-fetchCtx.Done():
				return nil, fetchCtx.Err()
			}
		}
		select {
		case <-time.After(time.Duration(attempt+1) * time.Second):
		case <-fetchCtx.Done():
			return nil, fetchCtx.Err()
		}
	}
	if err != nil {
		return nil, err
	}

	switch result := res.(type) {
	case *tg.UploadFile:
		if len(result.Bytes) == 0 && offset < r.size {
			return nil, fmt.Errorf("unexpected end of file from telegram at offset %d (expected %d)", offset, r.size)
		}
		return result.Bytes, nil
	case *tg.UploadFileCDNRedirect:
		return nil, fmt.Errorf("CDN redirect not supported")
	default:
		return nil, fmt.Errorf("unexpected type %T", res)
	}
}

func (r *tgFileReader) Seek(offset int64, whence int) (int64, error) {
	var newOffset int64
	switch whence {
	case io.SeekStart:
		newOffset = offset
	case io.SeekCurrent:
		newOffset = r.offset + offset
	case io.SeekEnd:
		newOffset = r.size + offset
	}
	if newOffset < 0 {
		newOffset = 0
	}
	if newOffset > r.size {
		newOffset = r.size
	}
	if newOffset != r.offset {
		r.offset = newOffset
		// Invalidate prefetch buffer and current chunk on seek. Bumping the generation
		// makes results of in-flight prefetches be dropped instead of piling up in the
		// buffer for a position nobody will read (they are still kept in the global cache).
		r.prefetchMu.Lock()
		r.prefetchChunks = make(map[int64][]byte)
		r.prefetchGen++
		r.seqChunks = 0
		r.lastChunkStart = -1
		r.prefetchMu.Unlock()
		r.chunkData = nil
		r.chunkOffset = 0
	}
	return r.offset, nil
}

var mediaMimeByExt = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".ogv":  "video/ogg",
	".mkv":  "video/mp4",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".m4b":  "audio/mp4",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/opus",
	".wav":  "audio/wav",
	".flac": "audio/flac",
	".pdf":  "application/pdf",
	".epub": "application/epub+zip",
	".webp": "image/webp",
	".avif": "image/avif",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
	".vtt":  "text/vtt; charset=utf-8",
	".srt":  "text/plain; charset=utf-8",
	".ass":  "text/plain; charset=utf-8",
}

// ResolveMediaMimeType determines the Content-Type to send for a stored file.
// It falls back to a comprehensive extension map so http.ServeContent never
// needs to read 512 bytes from Telegram just to sniff MIME types (important for HEAD).
func ResolveMediaMimeType(filename string, storedMime *string) string {
	lowerExt := strings.ToLower(filepath.Ext(filename))
	if lowerExt == ".mkv" {
		return "video/mp4"
	}
	if storedMime != nil && *storedMime != "" && *storedMime != "application/octet-stream" {
		return *storedMime
	}
	if m, ok := mediaMimeByExt[lowerExt]; ok {
		return m
	}
	return "application/octet-stream"
}

type headOnlySeeker struct {
	size   int64
	offset int64
}

func (h *headOnlySeeker) Read(_ []byte) (int, error) { return 0, io.EOF }

func (h *headOnlySeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = h.offset + offset
	case io.SeekEnd:
		next = h.size + offset
	default:
		return 0, fmt.Errorf("invalid whence")
	}
	if next < 0 {
		return 0, fmt.Errorf("negative position")
	}
	h.offset = next
	return h.offset, nil
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	norm := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			return true
		}
		if strings.TrimPrefix(p, "W/") == norm {
			return true
		}
	}
	return false
}

// parseSingleFiniteRangeEnd parses single-range headers with a finite upper bound
// (bytes=A-B or bytes=-N) so Telegram prefetching never reads past what the client asked for.
func parseSingleFiniteRangeEnd(rangeHeader string, fileSize int64) (int64, bool) {
	if fileSize <= 0 || rangeHeader == "" {
		return 0, false
	}
	s := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(strings.ToLower(s), "bytes=") {
		return 0, false
	}
	spec := strings.TrimSpace(s[len("bytes="):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, false
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, false
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])
	if startStr == "" {
		// Suffix range: bytes=-N -> reads up to EOF.
		if endStr == "" {
			return 0, false
		}
		if _, err := strconv.ParseInt(endStr, 10, 64); err != nil {
			return 0, false
		}
		return fileSize, true
	}
	if endStr == "" {
		// Open-ended range: bytes=A-
		return 0, false
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < 0 {
		return 0, false
	}
	limit := end + 1
	if limit > fileSize {
		limit = fileSize
	}
	return limit, true
}

func ServeTelegramFile(c *http.Request, w http.ResponseWriter, file database.File, cfg *config.Config) error {
	ctx := c.Context()

	// Allow browser/player to seek and cache the stream
	var msgID int
	if file.MessageID != nil {
		msgID = *file.MessageID
	}
	etag := fmt.Sprintf(`"tc-%d-%d-%d"`, file.ID, msgID, file.Size)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Accel-Buffering", "no")

	// Set Content-Type if not already set (always set so http.ServeContent never sniffs via Read)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", ResolveMediaMimeType(file.Filename, file.MimeType))
	}

	// Set Content-Disposition only if not already set (e.g., by router for attachment)
	if w.Header().Get("Content-Disposition") == "" {
		// Use proper RFC 6266 encoding for filename to support non-ASCII characters and quotes
		// filename*=UTF-8''... is the standard for modern browsers
		encodedName := url.PathEscape(file.Filename)
		// We still provide the quoted filename for legacy browsers
		safeName := strings.ReplaceAll(file.Filename, `"`, `\"`)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"; filename*=UTF-8''%s`, safeName, encodedName))
	}

	// Fast path 1: HEAD requests need metadata headers only — zero DB/Telegram I/O.
	if c.Method == http.MethodHead {
		http.ServeContent(w, c, file.Filename, file.CreatedAt, &headOnlySeeker{size: file.Size})
		return nil
	}

	// Fast path 2: If-None-Match 304 — zero DB/Telegram I/O.
	if etagMatches(c.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	reader, err := GetTelegramFileReader(ctx, file, cfg)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Del("ETag")
		return err
	}

	if tuner, ok := reader.(streamTuner); ok {
		tuner.SetAdaptivePrefetch(true)
		if end, ok := parseSingleFiniteRangeEnd(c.Header.Get("Range"), file.Size); ok {
			tuner.SetReadLimit(end)
		}
	}

	defer reader.Close()
	http.ServeContent(w, c, file.Filename, file.CreatedAt, reader)
	return nil
}

func GetTelegramFileReader(ctx context.Context, file database.File, cfg *config.Config) (io.ReadSeekCloser, error) {
	// Check if this file has multiple parts
	parts, err := database.GetFileParts(file.ID)
	if err == nil && len(parts) > 1 {
		ctx, cancel := context.WithCancel(ctx)
		return &multiPartReader{
			ctx:    ctx,
			cancel: cancel,
			parts:  parts,
			size:   file.Size,
			cfg:    cfg,
		}, nil
	}

	// Single part (or legacy file)
	if file.MessageID == nil {
		return nil, fmt.Errorf("file has no message ID")
	}
	return getSinglePartReader(ctx, *file.MessageID, file.Size, cfg)
}

func resolveMediaLocation(ctx context.Context, targetApi *tg.Client, msgID int, cfg *config.Config) (tg.InputFileLocationClass, error) {
	peer, err := resolveLogGroup(ctx, targetApi, cfg.LogGroupID)
	if err != nil {
		return nil, err
	}

	var msgs tg.MessageClassArray
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		res, err := targetApi.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{
				ChannelID:  channel.ChannelID,
				AccessHash: channel.AccessHash,
			},
			ID: []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
		})
		if err != nil {
			return nil, err
		}
		switch m := res.(type) {
		case *tg.MessagesMessages:
			msgs = m.Messages
		case *tg.MessagesMessagesSlice:
			msgs = m.Messages
		case *tg.MessagesChannelMessages:
			msgs = m.Messages
		}
	} else {
		res, err := targetApi.MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}})
		if err != nil {
			return nil, err
		}
		switch m := res.(type) {
		case *tg.MessagesMessages:
			msgs = m.Messages
		case *tg.MessagesMessagesSlice:
			msgs = m.Messages
		case *tg.MessagesChannelMessages:
			msgs = m.Messages
		}
	}

	if len(msgs) == 0 {
		return nil, fmt.Errorf("message not found")
	}

	msg, ok := msgs[0].(*tg.Message)
	if !ok || msg.Media == nil {
		return nil, fmt.Errorf("message has no media")
	}

	if docMedia, ok := msg.Media.(*tg.MessageMediaDocument); ok {
		doc, ok := docMedia.Document.(*tg.Document)
		if !ok {
			return nil, fmt.Errorf("document is empty")
		}
		return doc.AsInputDocumentFileLocation(), nil
	}

	if photoMedia, ok := msg.Media.(*tg.MessageMediaPhoto); ok {
		photo, ok := photoMedia.Photo.(*tg.Photo)
		if !ok {
			return nil, fmt.Errorf("photo is empty")
		}
		// Find the best photo size available (largest w/h/size)
		var bestSizeClass tg.PhotoSizeClass
		var maxArea int
		for _, sz := range photo.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
				}
			case *tg.PhotoSizeProgressive:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
				}
			case *tg.PhotoCachedSize:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
				}
			}
		}

		if bestSizeClass == nil && len(photo.Sizes) > 0 {
			bestSizeClass = photo.Sizes[len(photo.Sizes)-1]
		}

		if bestSizeClass == nil {
			return nil, fmt.Errorf("no valid photo sizes found")
		}

		return &tg.InputPhotoFileLocation{
			ID:            photo.ID,
			AccessHash:    photo.AccessHash,
			FileReference: photo.FileReference,
			ThumbSize:     bestSizeClass.GetType(),
		}, nil
	}

	return nil, fmt.Errorf("media type not supported for download: %T", msg.Media)
}

func getOrResolveLocation(ctx context.Context, api *tg.Client, msgID int, cfg *config.Config, forceRefresh bool) (tg.InputFileLocationClass, error) {
	k := locationCacheKey{api: api, msgID: msgID}
	if !forceRefresh {
		cacheMutex.RLock()
		cached, ok := locationCache[k]
		cacheMutex.RUnlock()
		if ok && time.Now().Before(cached.expiresAt) {
			return cached.loc, nil
		}
	} else {
		cacheMutex.Lock()
		delete(locationCache, k)
		cacheMutex.Unlock()

		loc, err := resolveMediaLocation(ctx, api, msgID, cfg)
		if err != nil {
			return nil, err
		}
		cacheMutex.Lock()
		locationCache[k] = &cachedLocation{
			loc:       loc,
			api:       api,
			expiresAt: time.Now().Add(1 * time.Hour),
		}
		cacheMutex.Unlock()
		return loc, nil
	}

	flightKey := fmt.Sprintf("%p_%d", api, msgID)
	ch := locationFlight.DoChan(flightKey, func() (interface{}, error) {
		cacheMutex.RLock()
		if cached, ok := locationCache[k]; ok && time.Now().Before(cached.expiresAt) {
			cacheMutex.RUnlock()
			return cached, nil
		}
		cacheMutex.RUnlock()

		resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer resolveCancel()

		loc, err := resolveMediaLocation(resolveCtx, api, msgID, cfg)
		if err != nil {
			return nil, err
		}

		entry := &cachedLocation{
			loc:       loc,
			api:       api,
			expiresAt: time.Now().Add(1 * time.Hour),
		}
		cacheMutex.Lock()
		locationCache[k] = entry
		cacheMutex.Unlock()
		return entry, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*cachedLocation).loc, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var getSinglePartReader = func(ctx context.Context, msgID int, size int64, cfg *config.Config) (io.ReadSeekCloser, error) {
	ctx, cancel := context.WithCancel(ctx)

	api := GetAPI()
	loc, err := getOrResolveLocation(ctx, api, msgID, cfg, false)

	// Fallback to main client if the selected bot failed to resolve the message/media
	if err != nil && ctx.Err() == nil && Client != nil && api != Client.API() {
		mainApi := Client.API()
		if locRetry, errRetry := getOrResolveLocation(ctx, mainApi, msgID, cfg, false); errRetry == nil && locRetry != nil {
			api = mainApi
			loc = locRetry
			err = nil
		}
	}

	if err != nil {
		cancel()
		return nil, err
	}

	return newTGFileReader(ctx, cancel, api, loc, size, msgID, cfg), nil
}

func newTGFileReader(ctx context.Context, cancel context.CancelFunc, api *tg.Client, loc tg.InputFileLocationClass, size int64, msgID int, cfg *config.Config) *tgFileReader {
	depth := 4
	if cfg != nil && cfg.DownloadPrefetch > 0 {
		depth = cfg.DownloadPrefetch
	}
	r := &tgFileReader{
		ctx:              ctx,
		cancel:           cancel,
		api:              api,
		loc:              loc,
		size:             size,
		msgID:            msgID,
		cfg:              cfg,
		prefetchChunks:   make(map[int64][]byte),
		prefetchInflight: make(map[int64]chan struct{}),
		prefetchDepth:    depth,
		lastChunkStart:   -1,
		prefetchSem:      make(chan struct{}, depth),
	}
	r.fetch = r.fetchChunk
	return r
}

type multiPartReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	parts  []database.FilePart
	size   int64
	offset int64
	cfg    *config.Config

	adaptivePrefetch bool
	readLimit        int64

	currentReader        io.ReadSeekCloser
	currentIndex         int
	currentPartRemaining int64 // bytes left in current part before EOF

	// Pre-initialized next part reader (avoids gap between parts)
	mu              sync.Mutex
	nextReader      io.ReadSeekCloser
	nextPartIndex   int
	nextInitialized bool
}

func (r *multiPartReader) SetAdaptivePrefetch(enabled bool) {
	r.mu.Lock()
	r.adaptivePrefetch = enabled
	cur := r.currentReader
	r.mu.Unlock()
	if tuner, ok := cur.(streamTuner); ok {
		tuner.SetAdaptivePrefetch(enabled)
	}
}

func (r *multiPartReader) SetReadLimit(limit int64) {
	r.mu.Lock()
	r.readLimit = limit
	r.mu.Unlock()
}

func (r *multiPartReader) tuneChildReader(reader io.ReadSeekCloser, partStart int64, partSize int64) {
	tuner, ok := reader.(streamTuner)
	if !ok {
		return
	}
	r.mu.Lock()
	adaptive := r.adaptivePrefetch
	limit := r.readLimit
	r.mu.Unlock()
	tuner.SetAdaptivePrefetch(adaptive)
	if limit > 0 {
		rel := limit - partStart
		if rel > 0 && rel < partSize {
			tuner.SetReadLimit(rel)
		}
	}
}

func (r *multiPartReader) Close() error {
	if r.currentReader != nil {
		r.currentReader.Close()
	}

	r.mu.Lock()
	if r.nextReader != nil {
		r.nextReader.Close()
		r.nextReader = nil
	}
	r.nextPartIndex = -1
	r.nextInitialized = true // Prevent spawning any new prefetching
	r.mu.Unlock()

	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

func (r *multiPartReader) Read(p []byte) (int, error) {
	if r.offset >= r.size {
		return 0, io.EOF
	}

	for {
		if r.currentReader == nil {
			// Use pre-initialized nextReader if available and matches
			r.mu.Lock()
			nextReader := r.nextReader
			nextPartIdx := r.nextPartIndex
			r.nextReader = nil
			r.nextInitialized = false
			r.mu.Unlock()

			if nextReader != nil && nextPartIdx == r.currentIndex {
				r.currentReader = nextReader
				r.currentPartRemaining = r.parts[r.currentIndex].Size
			} else {
				if nextReader != nil {
					nextReader.Close()
				}

				// Find which part contains the current offset
				var partStart int64
				found := false
				for i, part := range r.parts {
					if r.offset < partStart+part.Size {
						r.currentIndex = i
						reader, err := getSinglePartReader(r.ctx, part.MessageID, part.Size, r.cfg)
						if err != nil {
							return 0, err
						}
						r.tuneChildReader(reader, partStart, part.Size)
						relOffset := r.offset - partStart
						if relOffset > 0 {
							if _, err = reader.Seek(relOffset, io.SeekStart); err != nil {
								return 0, err
							}
						}
						r.currentReader = reader
						r.currentPartRemaining = part.Size - relOffset
						found = true
						break
					}
					partStart += part.Size
				}
				if !found {
					return 0, io.EOF
				}
			}
		}

		n, err := r.currentReader.Read(p)
		if n > 0 {
			r.offset += int64(n)
			r.currentPartRemaining -= int64(n)

			// Pre-initialize next part reader when approaching end of current part.
			// This eliminates the gap between parts by resolving the next message
			// location and prefetching its first chunk while we still have data to serve.
			const prefetchThreshold = int64(2 * 1024 * 1024) // 2MB
			nextIdx := r.currentIndex + 1

			r.mu.Lock()
			nextPartStart := int64(0)
			if nextIdx < len(r.parts) {
				for j := 0; j < nextIdx; j++ {
					nextPartStart += r.parts[j].Size
				}
			}
			withinReadLimit := !(r.readLimit > 0 && r.readLimit <= nextPartStart)
			shouldPrefetch := !r.nextInitialized && r.currentPartRemaining <= prefetchThreshold && nextIdx < len(r.parts) && withinReadLimit
			if shouldPrefetch {
				r.nextInitialized = true
				r.nextPartIndex = nextIdx
				nextPart := r.parts[nextIdx]
				r.mu.Unlock()

				go func() {
					reader, err := getSinglePartReader(r.ctx, nextPart.MessageID, nextPart.Size, r.cfg)

					r.mu.Lock()
					defer r.mu.Unlock()

					// Check if reader has been closed/cancelled in the meantime
					if r.ctx.Err() != nil {
						if err == nil && reader != nil {
							reader.Close()
						}
						return
					}

					// Check if the user has seeked away to a different part index
					if r.nextPartIndex != nextIdx {
						if err == nil && reader != nil {
							reader.Close()
						}
						return
					}

					if err == nil {
						if tuner, ok := reader.(streamTuner); ok {
							tuner.SetAdaptivePrefetch(r.adaptivePrefetch)
							if r.readLimit > 0 {
								rel := r.readLimit - nextPartStart
								if rel > 0 && rel < nextPart.Size {
									tuner.SetReadLimit(rel)
								}
							}
						}
						if tr, ok := reader.(*tgFileReader); ok {
							tr.triggerPrefetch(0, 1024*1024)
						}
						r.nextReader = reader
					} else {
						// Allow retry on error
						r.nextInitialized = false
					}
				}()
			} else {
				r.mu.Unlock()
			}

			return n, nil
		}
		if err == io.EOF {
			r.currentReader.Close()
			r.currentReader = nil
			r.currentIndex++
			r.currentPartRemaining = 0
			if r.currentIndex >= len(r.parts) {
				return 0, io.EOF
			}
			continue
		}
		return n, err
	}
}

func (r *multiPartReader) Seek(offset int64, whence int) (int64, error) {
	var newOffset int64
	switch whence {
	case io.SeekStart:
		newOffset = offset
	case io.SeekCurrent:
		newOffset = r.offset + offset
	case io.SeekEnd:
		newOffset = r.size + offset
	}

	if newOffset < 0 {
		newOffset = 0
	}
	if newOffset > r.size {
		newOffset = r.size
	}

	if newOffset != r.offset {
		r.offset = newOffset
		if r.currentReader != nil {
			r.currentReader.Close()
			r.currentReader = nil
		}

		r.mu.Lock()
		if r.nextReader != nil {
			r.nextReader.Close()
			r.nextReader = nil
		}
		// Reset state so prefetching can trigger for the new part
		r.nextPartIndex = -1
		r.nextInitialized = false
		r.mu.Unlock()
	}
	return r.offset, nil
}
