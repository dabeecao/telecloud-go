package tgclient

import (
	"context"
	"fmt"

	"crypto/tls"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sync"
	"time"

	"telecloud/config"
	"telecloud/database"
	"telecloud/utils"
	"telecloud/ws"

	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

var (
	UploadTasks = make(map[string]*UploadStatus)
	TaskCancels = make(map[string]context.CancelFunc)
	taskMutex   sync.Mutex

	// Limit concurrent uploads to Telegram to prevent floodwait
	uploadSemaphore         chan struct{}
	globalDownloadSemaphore chan struct{}

	// Stagger mechanism to prevent bursts
	nextUploadStart time.Time
	startMu         sync.Mutex
)

func staggerUpload(ctx context.Context, fileSize int64) {
	startMu.Lock()
	now := time.Now()
	if nextUploadStart.Before(now) {
		nextUploadStart = now
	}
	wait := nextUploadStart.Sub(now)

	staggerDur := 500 * time.Millisecond
	if fileSize > 0 && fileSize < 5*1024*1024 {
		staggerDur = 50 * time.Millisecond
	} else if fileSize > 0 && fileSize < 50*1024*1024 {
		staggerDur = 200 * time.Millisecond
	}

	nextUploadStart = nextUploadStart.Add(staggerDur)
	startMu.Unlock()

	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

var (
	remoteHTTPClient     *http.Client
	remoteHTTPClientOnce sync.Once
)

func getRemoteHTTPClient() *http.Client {
	remoteHTTPClientOnce.Do(func() {
		defaultDialer := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}

		fallbackResolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return defaultDialer.DialContext(ctx, "udp", "1.1.1.1:53")
			},
		}
		fallbackDialer := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
			Resolver:  fallbackResolver,
		}

		ssrfGuardedDial := func(d *net.Dialer, resolver *net.Resolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if ip := net.ParseIP(host); ip != nil {
					if utils.IsUnsafeIP(ip) {
						return nil, fmt.Errorf("ssrf: refusing private IP %s", ip)
					}
					return d.DialContext(ctx, network, addr)
				}
				r := net.DefaultResolver
				if resolver != nil {
					r = resolver
				}
				ips, err := r.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, ip := range ips {
					if utils.IsUnsafeIP(ip.IP) {
						return nil, fmt.Errorf("ssrf: %s resolves to %s", host, ip.IP)
					}
				}
				return d.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
			}
		}

		remoteHTTPClient = &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := ssrfGuardedDial(defaultDialer, nil)(ctx, network, addr)
					if err != nil {
						return ssrfGuardedDial(fallbackDialer, fallbackResolver)(ctx, network, addr)
					}
					return conn, nil
				},
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				MaxIdleConnsPerHost:   10,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
				ExpectContinueTimeout: 1 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		}
	})
	return remoteHTTPClient
}

func InitUploader(cfg *config.Config) {
	uploadCount := 1
	if botCount := GetBotCount(); botCount > 0 {
		uploadCount = botCount + 1
	}
	// Fewer files in flight also means fewer finished uploads parked in TempDir
	// waiting for a slot, which is what fills the disk when Telegram is slow.
	if cfg.MaxConcurrentUps > 0 && cfg.MaxConcurrentUps < uploadCount {
		uploadCount = cfg.MaxConcurrentUps
	}
	log.Printf("[Upload] Concurrency: %d file(s) in flight, %d thread(s) per part", uploadCount, cfg.UploadThreads)
	uploadSemaphore = make(chan struct{}, uploadCount)

	// Set concurrent download limit to 2 for a more comfortable experience
	globalDownloadSemaphore = make(chan struct{}, 2)
}

type UploadStatus struct {
	Status        string  `json:"status"`
	Percent       int     `json:"percent"`
	Phase         string  `json:"phase,omitempty"`
	Progress      float64 `json:"progress"`
	UploadedBytes int64   `json:"uploaded"`
	Size          int64   `json:"total"`
	Speed         int64   `json:"speed,omitempty"`
	ETA           int     `json:"eta,omitempty"`
	Filename      string  `json:"filename,omitempty"`
	Owner         string  `json:"owner,omitempty"`
	FileID        int64   `json:"file_id,omitempty"`
	Message       string  `json:"message,omitempty"`

	// Legacy support for web UI
	OldSize          int64 `json:"size,omitempty"`
	OldUploadedBytes int64 `json:"uploaded_bytes,omitempty"`

	Buffered      bool `json:"-"`
	startTime     time.Time
	lastBroadcast time.Time
}

func UpdateTask(taskID string, status string, percent int, msg string, owner string) {
	UpdateTaskWithSpeed(taskID, status, percent, msg, "", owner, 0, 0, 0)
}

func UpdateTaskWithSize(taskID string, status string, percent int, msg string, size int64, uploaded int64, owner string) {
	UpdateTaskWithSpeed(taskID, status, percent, msg, "", owner, size, uploaded, 0)
}

func UpdateTaskWithSpeed(taskID string, status string, percent int, msg string, filename string, owner string, size int64, uploaded int64, speed int64) {
	UpdateTaskWithFile(taskID, status, percent, msg, filename, owner, size, uploaded, speed)
}

func UpdateTaskWithFileID(taskID string, status string, percent int, msg string, fileID int64, filename string, owner string) {
	taskMutex.Lock()
	defer taskMutex.Unlock()
	if existing, ok := UploadTasks[taskID]; ok {
		existing.Status = status
		existing.Percent = percent
		existing.Message = msg
		existing.FileID = fileID
		if filename != "" {
			existing.Filename = filename
		}
	} else {
		UploadTasks[taskID] = &UploadStatus{
			Status:   status,
			Percent:  percent,
			Message:  msg,
			FileID:   fileID,
			Filename: filename,
			Owner:    owner,
		}
	}

	// Notify frontend about the update with throttling
	if s, ok := UploadTasks[taskID]; ok {
		isTerminal := status == "done" || status == "error" || status == "cancelled"
		if isTerminal || time.Since(s.lastBroadcast) > 500*time.Millisecond {
			s.lastBroadcast = time.Now()
			ws.BroadcastTaskUpdate(s.Owner, taskID, s.Status, s.Percent, s.Message, s.Filename, s.Size, s.UploadedBytes, s.Speed, s.ETA)
		}
	}

	// Auto-cleanup: remove task from memory once terminal
	if status == "done" || status == "error" || status == "cancelled" {
		scheduleTaskCleanup(taskID)
	}
}

// Keep this for compatibility but update internally
func UpdateTaskWithFile(taskID string, status string, percent int, msg string, filename string, owner string, size int64, uploaded int64, manualSpeed ...int64) {
	taskMutex.Lock()
	defer taskMutex.Unlock()

	var finalSpeed int64
	if len(manualSpeed) > 0 {
		finalSpeed = manualSpeed[0]
	}

	// Fix #2: single map lookup reused for both guard check and in-place update.
	existing, exists := UploadTasks[taskID]

	if exists {
		// Prevent terminal statuses (done, cancelled) from being overwritten
		// by late-arriving updates. We allow 'error' to be overwritten so that
		// manual retries from the UI can still show progress correctly.
		if (existing.Status == "done" || existing.Status == "error" || existing.Status == "cancelled") &&
			(status != "done" && status != "error" && status != "cancelled") {
			return
		}
	}

	// Resolve filename and owner (fall back to existing values).
	finalFilename := filename
	finalOwner := owner
	if exists {
		if filename == "" {
			finalFilename = existing.Filename
		}
		if owner == "" {
			finalOwner = existing.Owner
		}
	} else {
		if filename == "" {
			finalFilename = "File"
		}
	}

	// Resolve size and uploaded bytes.
	var fs, fu int64
	var st time.Time
	if exists {
		fs = size
		if size <= 0 {
			fs = existing.Size
		}
		fu = uploaded
		if uploaded <= 0 {
			fu = existing.UploadedBytes
		}
		// If task is done, ensure progress is 100%
		if status == "done" && fs > 0 {
			fu = fs
		}
		st = existing.startTime
		// Fix #3: reset the upload clock on the very first byte received so that
		// speed is not diluted by time spent waiting in the semaphore queue.
		if existing.UploadedBytes == 0 && fu > 0 {
			st = time.Now()
		}
	} else {
		fs = size
		fu = uploaded
		if status == "done" && fs > 0 {
			fu = fs
		}
		st = time.Now()
	}

	if st.IsZero() {
		st = time.Now()
	}

	var speed int64
	var eta int
	if finalSpeed > 0 {
		speed = finalSpeed
	} else {
		duration := time.Since(st).Seconds()
		if duration > 1 && fu > 0 {
			speed = int64(float64(fu) / duration)
		}
	}

	if speed > 0 && fs > fu {
		eta = int(float64(fs-fu) / float64(speed))
	}

	phase := status
	switch status {
	case "telegram":
		phase = "telegram_upload"
	case "downloading":
		phase = "remote_download"
	case "uploading_to_server":
		phase = "server_upload"
	}

	isBuffered := false
	if exists {
		if status == "downloading" {
			existing.Buffered = true
		}
		isBuffered = existing.Buffered
	} else {
		if status == "downloading" {
			isBuffered = true
		}
	}

	displayPercent := percent
	if isBuffered {
		switch status {
		case "downloading":
			displayPercent = percent / 2
		case "telegram":
			displayPercent = 50 + (percent / 2)
		case "done":
			displayPercent = 100
		}
	}

	progress := float64(displayPercent)
	if fs > 0 {
		if isBuffered {
			switch status {
			case "downloading":
				progress = (float64(fu) / float64(fs)) * 50
			case "telegram":
				progress = 50 + (float64(fu)/float64(fs))*50
			case "done":
				progress = 100
			}
		} else {
			progress = (float64(fu) / float64(fs)) * 100
		}
	}

	// Fix #2: update the existing struct in-place to avoid allocating a new
	// UploadStatus on every progress callback (~every 512 KB per upload thread).
	if exists {
		existing.Status = status
		existing.Phase = phase
		existing.Percent = displayPercent
		existing.Progress = progress
		existing.Message = msg
		existing.Filename = finalFilename
		existing.Owner = finalOwner
		if fs > 0 {
			existing.Size = fs
			existing.OldSize = fs
		}
		if fu > 0 {
			existing.UploadedBytes = fu
			existing.OldUploadedBytes = fu
		}
		existing.Speed = speed
		existing.ETA = eta
		existing.startTime = st
		// FileID is preserved implicitly (not touched).
	} else {
		existing = &UploadStatus{
			Status:           status,
			Phase:            phase,
			Percent:          displayPercent,
			Progress:         progress,
			Message:          msg,
			Filename:         finalFilename,
			Owner:            finalOwner,
			Size:             fs,
			UploadedBytes:    fu,
			OldSize:          fs,
			OldUploadedBytes: fu,
			Speed:            speed,
			ETA:              eta,
			Buffered:         isBuffered,
			startTime:        st,
		}
		UploadTasks[taskID] = existing
	}

	// Throttle WebSocket updates to once per 500ms per task, unless terminal.
	isTerminal := status == "done" || status == "error" || status == "cancelled"
	if isTerminal || time.Since(existing.lastBroadcast) > 500*time.Millisecond {
		existing.lastBroadcast = time.Now()
		ws.BroadcastTaskUpdate(finalOwner, taskID, status, displayPercent, msg, existing.Filename, fs, fu, speed, eta)
	}

	// Auto-cleanup: remove task from memory once terminal.
	if status == "done" || status == "error" || status == "cancelled" {
		scheduleTaskCleanup(taskID)
	}
}

func GetTask(taskID string) *UploadStatus {
	taskMutex.Lock()
	defer taskMutex.Unlock()
	if t, ok := UploadTasks[taskID]; ok {
		return t
	}
	return nil
}

// ResetTerminalTask drops a finished (done/error/cancelled) entry so a new run
// reusing the same task ID — the web UI derives it from file metadata — is not
// stuck behind the terminal-status guard in UpdateTaskWithFile.
func ResetTerminalTask(taskID, owner string) {
	taskMutex.Lock()
	defer taskMutex.Unlock()
	if t, ok := UploadTasks[taskID]; ok && t.Owner == owner &&
		(t.Status == "done" || t.Status == "error" || t.Status == "cancelled") {
		delete(UploadTasks, taskID)
	}
}

func CancelTask(taskID string, username string) bool {
	taskMutex.Lock()

	// Verify owner from memory
	status, ok := UploadTasks[taskID]
	if ok && status.Owner != username {
		taskMutex.Unlock()
		return false
	}

	// If not in memory, verify owner from database (for chunked uploads still in progress)
	if !ok {
		var dbOwner string
		err := database.RODB.Get(&dbOwner, "SELECT owner FROM upload_tasks WHERE id = ?", taskID)
		if err == nil && dbOwner != username {
			taskMutex.Unlock()
			return false
		}
	}

	if cancel, ok := TaskCancels[taskID]; ok {
		cancel()
		delete(TaskCancels, taskID)
	}
	taskMutex.Unlock()

	// Call UpdateTask in a separate goroutine to avoid deadlock
	go UpdateTask(taskID, "cancelled", 0, "", username)
	return true
}

type uploadProgress struct {
	taskID       string
	totalSize    int64
	previousSize int64
	owner        string
}

func (p uploadProgress) Chunk(ctx context.Context, state uploader.ProgressState) error {
	currentUploaded := p.previousSize + state.Uploaded
	percent := 0
	if p.totalSize > 0 {
		percent = int(float64(currentUploaded) / float64(p.totalSize) * 100)
	}
	UpdateTaskWithSize(p.taskID, "telegram", percent, "", p.totalSize, currentUploaded, p.owner)
	return nil
}

type parallelProgressTracker struct {
	mu           sync.Mutex
	taskID       string
	totalSize    int64
	owner        string
	partSizes    []int64
	runningTotal int64 // Fix #4: maintained incrementally to avoid O(numParts) scan per callback
}

func (t *parallelProgressTracker) UpdatePartProgress(partIndex int, uploaded int64) {
	t.mu.Lock()
	// Fix #4: compute delta and add to running total — O(1) instead of O(numParts)
	delta := uploaded - t.partSizes[partIndex]
	t.partSizes[partIndex] = uploaded
	t.runningTotal += delta
	totalUploaded := t.runningTotal
	t.mu.Unlock()

	if t.taskID == "" {
		return
	}

	percent := 0
	if t.totalSize > 0 {
		percent = int(float64(totalUploaded) / float64(t.totalSize) * 100)
	}
	if percent > 99 {
		percent = 99
	}
	UpdateTaskWithSize(t.taskID, "telegram", percent, "", t.totalSize, totalUploaded, t.owner)
}

type parallelUploadProgress struct {
	tracker   *parallelProgressTracker
	partIndex int
}

func (p parallelUploadProgress) Chunk(ctx context.Context, state uploader.ProgressState) error {
	p.tracker.UpdatePartProgress(p.partIndex, state.Uploaded)
	return nil
}

// adaptiveThreads returns the appropriate upload thread count based on part size.
func adaptiveThreads(partSize int64, cfg *config.Config) int {
	threads := cfg.UploadThreads
	if partSize <= 0 {
		return threads
	}
	if partSize < 10*1024*1024 {
		return 1
	}
	if partSize < 50*1024*1024 && threads > 4 {
		return 4
	}
	return threads
}

// scheduleTaskCleanup removes a terminal task from the in-memory map after 1 hour.
func scheduleTaskCleanup(taskID string) {
	time.AfterFunc(1*time.Hour, func() {
		taskMutex.Lock()
		delete(UploadTasks, taskID)
		taskMutex.Unlock()
	})
}

// partResult holds the outcome of uploading one file part to Telegram.
type partResult struct {
	partIndex int
	msgID     int
	err       error
	partSize  int64
}

// uploadPartsCore uploads a seekable file in parallel parts to Telegram.
// Returns ordered part results. On failure, returns partial results (so callers
// can clean up any Telegram messages that were already sent) plus a non-nil error.
func uploadPartsCore(
	ctx context.Context,
	f io.ReaderAt,
	fileSize int64,
	uniqueFilename string,
	numParts int,
	cfg *config.Config,
	tracker *parallelProgressTracker,
) ([]partResult, error) {
	maxParallelParts := 3
	if botCount := GetBotCount(); botCount > 0 {
		maxParallelParts = botCount + 1
		if maxParallelParts > 6 {
			maxParallelParts = 6 // Cap at 6 to prevent server resource exhaustion
		}
	}
	// An explicit cap wins over the bot-derived one, so a network that resets
	// concurrent high-throughput streams can be dialled down to 1.
	if cfg.MaxParallelParts > 0 && cfg.MaxParallelParts < maxParallelParts {
		maxParallelParts = cfg.MaxParallelParts
	}
	if maxParallelParts > numParts {
		maxParallelParts = numParts
	}
	partSem := make(chan struct{}, maxParallelParts)
	resultsChan := make(chan partResult, numParts)

	parallelCtx, cancelParallel := context.WithCancel(ctx)
	defer cancelParallel()

	var wg sync.WaitGroup
	for i := 0; i < numParts; i++ {
		wg.Add(1)
		go func(partIdx int) {
			defer wg.Done()

			select {
			case partSem <- struct{}{}:
				defer func() { <-partSem }()
			case <-parallelCtx.Done():
				resultsChan <- partResult{partIndex: partIdx, err: parallelCtx.Err()}
				return
			}

			start := int64(partIdx) * cfg.MaxPartSize
			end := start + cfg.MaxPartSize
			if end > fileSize {
				end = fileSize
			}
			partSize := end - start
			sectionReader := io.NewSectionReader(f, start, partSize)

			partFilename := uniqueFilename
			if numParts > 1 {
				partFilename = fmt.Sprintf("%s.part%d", uniqueFilename, partIdx+1)
			}

			var msgID int
			var uploadErr error
			for attempt := 1; attempt <= 15; attempt++ {
				if parallelCtx.Err() != nil {
					uploadErr = parallelCtx.Err()
					break
				}
				currentApi := GetAPI()

				if attempt > 1 {
					select {
					case <-parallelCtx.Done():
						uploadErr = parallelCtx.Err()
					case <-time.After(time.Duration(attempt*2) * time.Second):
					}
					if parallelCtx.Err() != nil {
						break
					}
					if _, err := sectionReader.Seek(0, io.SeekStart); err != nil {
						log.Printf("[Upload] Failed to seek section reader: %v", err)
					}
				}

				freshUp := uploader.NewUploader(currentApi).
					WithPartSize(uploader.MaximumPartSize).
					WithThreads(adaptiveThreads(partSize, cfg))
				if tracker != nil {
					freshUp = freshUp.WithProgress(
						parallelUploadProgress{tracker: tracker, partIndex: partIdx})
				}

				msgID, uploadErr = uploadFilePart(parallelCtx, currentApi, freshUp,
					sectionReader, partFilename, uniqueFilename, cfg, partSize)
				if uploadErr == nil {
					break
				}
				log.Printf("[Upload] Part %d attempt %d failed: %v", partIdx+1, attempt, uploadErr)
			}

			if uploadErr != nil {
				// Do NOT cancel parallelCtx here. Cancelling it aborted every
				// sibling part mid-flight, so a single transient network drop
				// threw away gigabytes of already-uploaded parts and the whole
				// file failed. Each part owns its own 15-attempt budget; let the
				// others finish and report failure through resultsChan instead.
				// The caller aborts the file once it sees any part error.
				log.Printf("[Upload] Part %d gave up after all attempts: %v", partIdx+1, uploadErr)
				resultsChan <- partResult{partIndex: partIdx, err: uploadErr}
				return
			}
			resultsChan <- partResult{partIndex: partIdx, msgID: msgID, partSize: partSize}
		}(i)
	}

	wg.Wait()
	close(resultsChan)

	parts := make([]partResult, numParts)
	var uploadFailed error
	for res := range resultsChan {
		if res.err != nil && uploadFailed == nil {
			uploadFailed = res.err
		}
		parts[res.partIndex] = res
	}
	return parts, uploadFailed
}

type maxSizeReader struct {
	r       io.Reader
	maxSize int64
	read    int64
}

func (m *maxSizeReader) Read(p []byte) (n int, err error) {
	n, err = m.r.Read(p)
	m.read += int64(n)
	if m.maxSize > 0 && m.read > m.maxSize {
		return n, fmt.Errorf("file_too_large")
	}
	return n, err
}

func ProcessCompleteUpload(ctx context.Context, filePath, filename, path, mimeType, taskID string, cfg *config.Config, overwrite bool, owner string) {
	ctx, cancel := context.WithCancel(ctx)
	taskMutex.Lock()
	TaskCancels[taskID] = cancel
	taskMutex.Unlock()

	defer func() {
		taskMutex.Lock()
		delete(TaskCancels, taskID)
		taskMutex.Unlock()
		cancel()
	}()

	stat, err := os.Stat(filePath)
	var fileSize int64
	if err == nil {
		fileSize = stat.Size()
	}

	database.EnsureFoldersExist(path, owner)

	UpdateTaskWithFile(taskID, "telegram", 0, "waiting_slot", filename, owner, fileSize, 0)

	// Handle overwriting: identify old record to be replaced later
	var existingID int
	var existingThumb *string
	if overwrite {
		database.RODB.QueryRow("SELECT id, thumb_path FROM files WHERE path = ? AND filename = ? AND is_folder = FALSE AND owner = ?", path, filename, owner).Scan(&existingID, &existingThumb)
	}

	// Insert the files row BEFORE waiting for an upload slot. WebDAV/S3 clients
	// stat the object right after PUT returns; while this goroutine sits in the
	// semaphore queue (uploadCount slots, often 1) the row did not exist yet, so
	// the client got 404/500 and treated the upload as failed or corrupted.
	// Listings still hide the row until message_id is set, so nothing shows up
	// early in the UI — only direct lookups by path succeed.
	//
	// Serialize filename uniqueness check + DB insert to prevent TOCTOU
	// duplicate-filename races, especially on MySQL (no partial unique index).
	unlockInsert := database.AcquireFileInsertLock(owner, path)
	uniqueFilename := database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)

	var fileID int64
	var dbErr error
	for i := 0; i < 5; i++ {
		fileID, dbErr = database.InsertAndGetID(database.DB,
			"INSERT INTO files (filename, path, size, mime_type, is_folder, owner) VALUES (?, ?, ?, ?, FALSE, ?)",
			uniqueFilename, path, fileSize, mimeType, owner,
		)
		if dbErr == nil {
			break
		}
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
		time.Sleep(100 * time.Millisecond)
	}
	unlockInsert()

	if dbErr != nil {
		UpdateTask(taskID, "error", 0, "err_db_error: "+dbErr.Error(), owner)
		return
	}

	// Wait for a slot in the upload queue
	select {
	case uploadSemaphore <- struct{}{}:
		staggerUpload(ctx, fileSize)
		defer func() { <-uploadSemaphore }()
	case <-ctx.Done():
		// The row was inserted above; drop it so a cancelled upload does not
		// leave a phantom entry that a path lookup would still find.
		database.DB.Exec("DELETE FROM files WHERE id = ?", fileID)
		UpdateTaskWithFile(taskID, "error", 0, "upload_cancelled_waiting", filename, owner, fileSize, 0)
		return
	}

	UpdateTaskWithFile(taskID, "telegram", 0, "", filename, owner, fileSize, 0)

	numParts := int((fileSize + cfg.MaxPartSize - 1) / cfg.MaxPartSize)
	if numParts == 0 {
		numParts = 1
	}

	f, err := os.Open(filePath)
	if err != nil {
		UpdateTask(taskID, "error", 0, "err_open_file: "+err.Error(), owner)
		return
	}
	defer f.Close()

	progressTracker := &parallelProgressTracker{
		taskID:    taskID,
		totalSize: fileSize,
		owner:     owner,
		partSizes: make([]int64, numParts),
	}

	success := false
	var uploadedMsgIDs []int
	defer func() {
		if !success {
			if len(uploadedMsgIDs) > 0 {
				go DeleteMessages(context.Background(), cfg, uploadedMsgIDs)
			}
			if fileID > 0 {
				database.DB.Exec("DELETE FROM files WHERE id = ?", fileID)
			}
		}
	}()

	parts, uploadFailed := uploadPartsCore(ctx, f, fileSize, uniqueFilename, numParts, cfg, progressTracker)

	// Collect successfully uploaded message IDs for cleanup on any failure path
	for _, p := range parts {
		if p.msgID > 0 {
			uploadedMsgIDs = append(uploadedMsgIDs, p.msgID)
		}
	}

	if uploadFailed != nil {
		if ctx.Err() == nil {
			UpdateTask(taskID, "error", 0, "upload_part_failed: "+uploadFailed.Error(), owner)
		}
		return
	}

	firstMsgID := parts[0].msgID

	if numParts > 1 || (overwrite && existingID > 0) {
		tx, err := database.DB.Beginx()
		if err != nil {
			UpdateTask(taskID, "error", 0, "err_db_tx: "+err.Error(), owner)
			return
		}
		defer tx.Rollback()

		if numParts > 1 {
			for i, p := range parts {
				_, err = tx.Exec(
					"INSERT INTO file_parts (file_id, message_id, part_index, size) VALUES (?, ?, ?, ?)",
					fileID, p.msgID, i, p.partSize,
				)
				if err != nil {
					UpdateTask(taskID, "error", 0, "err_db_part_insert: "+err.Error(), owner)
					return
				}
			}
		}

		if overwrite && existingID > 0 {
			msgIDsToDelete, _ := database.GetOrphanedMessages([]int{existingID})
			tx.Exec("DELETE FROM files WHERE id = ?", existingID)
			tx.Exec("UPDATE files SET message_id = ?, filename = ? WHERE id = ?", firstMsgID, filename, fileID)

			if len(msgIDsToDelete) > 0 {
				go DeleteMessages(context.Background(), cfg, msgIDsToDelete)
			}

			if existingThumb != nil {
				var count int
				database.RODB.Get(&count, "SELECT COUNT(*) FROM files WHERE thumb_path = ?", *existingThumb)
				if count == 0 {
					os.Remove(*existingThumb)
				}
			}
			uniqueFilename = filename
		} else {
			tx.Exec("UPDATE files SET message_id = ? WHERE id = ?", firstMsgID, fileID)
		}

		if err := tx.Commit(); err != nil {
			UpdateTask(taskID, "error", 0, "err_db_commit: "+err.Error(), owner)
			return
		}
	} else {
		_, err = database.DB.Exec("UPDATE files SET message_id = ? WHERE id = ?", firstMsgID, fileID)
		if err != nil {
			UpdateTask(taskID, "error", 0, "err_db_update: "+err.Error(), owner)
			return
		}
	}

	success = true

	UpdateTaskWithFileID(taskID, "done", 100, "", fileID, uniqueFilename, owner)

	go func() {
		localThumb := utils.CreateLocalThumbnail(filePath, mimeType, cfg.FFMPEGPath)
		if localThumb != nil {
			database.DB.Exec("UPDATE files SET thumb_path = ? WHERE id = ?", *localThumb, fileID)
		}
	}()

	select {
	case <-time.After(1000 * time.Millisecond):
	case <-ctx.Done():
	}
}

func ProcessRemoteUpload(ctx context.Context, url, path, taskID string, cfg *config.Config, overwrite bool, owner string) {
	filename := filepath.Base(url)
	if idx := strings.Index(filename, "?"); idx != -1 {
		filename = filename[:idx]
	}

	ctx, cancel := context.WithCancel(ctx)
	taskMutex.Lock()
	TaskCancels[taskID] = cancel
	taskMutex.Unlock()

	handedOff := false
	defer func() {
		if !handedOff {
			taskMutex.Lock()
			delete(TaskCancels, taskID)
			taskMutex.Unlock()
		}
		cancel()
	}()

	// SSRF Protection (Check before waiting in queue)
	if utils.IsPrivateIP(url) {
		UpdateTaskWithFile(taskID, "error", 0, "err_forbidden_url", filename, owner, 0, 0)
		return
	}

	UpdateTaskWithFile(taskID, "waiting_slot", 0, "waiting_slot", filename, owner, 0, 0)

	// 1. Wait for a slot in the global download queue (HTTP download limit)
	select {
	case globalDownloadSemaphore <- struct{}{}:
		defer func() { <-globalDownloadSemaphore }()
	case <-ctx.Done():
		UpdateTaskWithFile(taskID, "error", 0, "upload_cancelled_waiting", "", owner, 0, 0)
		return
	}

	database.EnsureFoldersExist(path, owner)
	UpdateTaskWithFile(taskID, "downloading", 0, "initiating_request", filename, owner, 0, 0)

	// 2. Get the file stream using pooled client
	client := getRemoteHTTPClient()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "request_creation_failed: "+err.Error(), "", owner, 0, 0)
		return
	}

	// Add User-Agent to avoid being blocked by some servers
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "connection_failed: "+err.Error(), "", owner, 0, 0)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg := "err_remote_failed"
		if resp.StatusCode == http.StatusNotFound {
			msg = "err_remote_not_found"
		} else if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			msg = "err_remote_forbidden"
		} else if resp.StatusCode >= 500 {
			msg = "err_remote_server_error"
		}
		UpdateTask(taskID, "error", 0, msg, "")
		return
	}

	size := resp.ContentLength
	// Multi-part remote upload allows any size

	// Determine filename from final URL after redirects
	filename = filepath.Base(resp.Request.URL.Path)
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if f, ok := params["filename"]; ok {
				filename = f
			}
		}
	}
	// Clean filename
	filename = filepath.Base(filename)
	if filename == "" || filename == "." || filename == "/" {
		filename = "downloaded_file"
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	rangeSupport := resp.Header.Get("Accept-Ranges") == "bytes"
	rangeNote := ""
	if !rangeSupport {
		rangeNote = " [No Resume Support]"
	}

	// Guess extension if missing
	if filepath.Ext(filename) == "" && mimeType != "application/octet-stream" {
		exts, _ := mime.ExtensionsByType(mimeType)
		if len(exts) > 0 {
			// exts[0] includes the dot, e.g., ".jpg"
			filename += exts[0]
		}
	}

	// ✅ OPTIMIZATION: Trigger automatic disk buffering for large files without HTTP Range support.
	// This prevents massive bandwidth waste and retries from downloading the entire prefix repeatedly.
	if !rangeSupport && size > 200*1024*1024 {
		tempDir := cfg.TempDir
		_ = os.MkdirAll(tempDir, os.ModePerm)
		tempFilePath := filepath.Join(tempDir, "remote_"+taskID+"_"+filename)

		out, err := os.OpenFile(tempFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			UpdateTaskWithFile(taskID, "error", 0, "err_disk_buffer_open: "+err.Error(), filename, owner, size, 0)
			return
		}

		pr := &utils.CountingReader{R: resp.Body}
		stopProgress := make(chan struct{})
		go func() {
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					percent := int((float64(pr.N) / float64(size)) * 100)
					UpdateTaskWithFile(taskID, "downloading", percent, "downloading_to_buffer", filename, owner, size, pr.N)
				case <-stopProgress:
					return
				case <-ctx.Done():
					return
				}
			}
		}()

		_, copyErr := io.Copy(out, pr)
		close(stopProgress)
		_ = out.Close()

		if copyErr != nil {
			_ = os.Remove(tempFilePath)
			if ctx.Err() != nil {
				return // cancelled by user
			}
			UpdateTaskWithFile(taskID, "error", 0, "err_disk_buffer_write: "+copyErr.Error(), filename, owner, size, 0)
			return
		}

		// Handover to ProcessCompleteUpload asynchronously
		handedOff = true
		go func() {
			defer os.Remove(tempFilePath)
			ProcessCompleteUpload(context.Background(), tempFilePath, filename, path, mimeType, taskID, cfg, overwrite, owner)
		}()
		return
	}

	UpdateTaskWithFile(taskID, "telegram", 0, "waiting_slot"+rangeNote, filename, owner, size, 0)

	// Wait for a slot in the upload queue
	select {
	case uploadSemaphore <- struct{}{}:
		staggerUpload(ctx, size)
		defer func() { <-uploadSemaphore }()
	case <-ctx.Done():
		UpdateTaskWithFile(taskID, "error", 0, "upload_cancelled_waiting", filename, owner, size, 0)
		return
	}

	UpdateTaskWithFile(taskID, "telegram", 0, rangeNote, filename, owner, size, 0)

	// Handle overwriting: identify old record to be replaced later
	var existingID int
	var existingThumb *string
	if overwrite {
		database.RODB.QueryRow("SELECT id, thumb_path FROM files WHERE path = ? AND filename = ? AND is_folder = FALSE AND owner = ?", path, filename, owner).Scan(&existingID, &existingThumb)
	}

	// Serialize filename uniqueness check + DB insert to prevent TOCTOU races.
	unlockInsert := database.AcquireFileInsertLock(owner, path)
	uniqueFilename := filename
	if !overwrite || existingID == 0 {
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
	}
	var fileID int64
	var dbErr error
	for i := 0; i < 5; i++ {
		fileID, dbErr = database.InsertAndGetID(database.DB,
			"INSERT INTO files (filename, path, size, mime_type, is_folder, owner) VALUES (?, ?, ?, ?, FALSE, ?)",
			uniqueFilename, path, size, mimeType, owner,
		)
		if dbErr == nil {
			break
		}
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
		time.Sleep(100 * time.Millisecond)
	}
	unlockInsert()

	if dbErr != nil {
		UpdateTask(taskID, "error", 0, "err_db_error: "+dbErr.Error(), "")
		return
	}

	success := false
	var uploadedMsgIDs []int
	defer func() {
		if !success {
			if len(uploadedMsgIDs) > 0 {
				go DeleteMessages(context.Background(), cfg, uploadedMsgIDs)
			}
			database.DB.Exec("DELETE FROM files WHERE id = ?", fileID)
		}
	}()

	// Allow unlimited file size for remote uploads since we split it
	var bodyReader io.ReadCloser = resp.Body
	defer func() {
		if bodyReader != nil {
			bodyReader.Close()
		}
	}()

	partIndex := 0
	totalUploaded := int64(0)
	var firstMsgID int
	var lastPartSize int64

	type remotePart struct {
		msgID    int
		partSize int64
	}
	var remoteParts []remotePart

	for {
		partLimit := cfg.MaxPartSize
		if size <= 0 && partLimit > 1 && partLimit%(512*1024) == 0 {
			partLimit = cfg.MaxPartSize - 1
		}
		partFilename := uniqueFilename
		if size > cfg.MaxPartSize || size == -1 {
			partFilename = fmt.Sprintf("%s.part%d", uniqueFilename, partIndex+1)
		}

		var msgID int
		var uploadErr error

		// Determine max attempts: reduce if no range support and deep into the file
		maxAttempts := 3
		if !rangeSupport && totalUploaded > 0 {
			maxAttempts = 2 // Only 1 retry if we have to discard data manually
		}

		// Retry loop for each part
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return // Intentionally canceled
			}

			// If this is a retry, we need to re-open the body and skip to the current offset
			if attempt > 1 {
				if bodyReader != nil {
					bodyReader.Close()
				}

				// Re-connect to source with Range header
				newReq, _ := http.NewRequestWithContext(ctx, "GET", resp.Request.URL.String(), nil)
				newReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
				newReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", totalUploaded))

				newResp, err := client.Do(newReq)
				if err != nil {
					uploadErr = err
					time.Sleep(time.Duration(attempt) * time.Second)
					continue
				}

				if newResp.StatusCode == http.StatusOK || newResp.StatusCode == http.StatusPartialContent {
					bodyReader = newResp.Body
					if newResp.StatusCode == http.StatusOK && totalUploaded > 0 {
						// Source doesn't support Range, must discard prefix manually
						io.CopyN(io.Discard, bodyReader, totalUploaded)
					}
				} else {
					newResp.Body.Close()
					uploadErr = fmt.Errorf("remote server status %d on retry", newResp.StatusCode)
					time.Sleep(time.Duration(attempt) * time.Second)
					continue
				}
			}

			// Wrap current stream part. For unknown-length streams, avoid capping at an
			// exact 512 KiB multiple so gotd/td's streamed upload finishes on a short part
			// with the real file_total_parts value.
			pr := &utils.CountingReader{R: io.LimitReader(bodyReader, partLimit)}
			currentApi := GetAPI()

			curPartSize := partLimit
			if size > 0 && size-totalUploaded < partLimit {
				curPartSize = size - totalUploaded
			}
			uploadSize := int64(-1)
			if size > 0 {
				uploadSize = curPartSize
			}

			up := uploader.NewUploader(currentApi).
				WithPartSize(uploader.MaximumPartSize).
				WithProgress(uploadProgress{taskID: taskID, totalSize: size, previousSize: totalUploaded, owner: owner}).
				WithThreads(adaptiveThreads(curPartSize, cfg))

			msgID, uploadErr = uploadFilePart(ctx, currentApi, up, pr, partFilename, uniqueFilename, cfg, uploadSize)

			if uploadErr == nil {
				// Successfully uploaded this part
				lastPartSize = pr.N
				totalUploaded += lastPartSize
				uploadedMsgIDs = append(uploadedMsgIDs, msgID)
				if partIndex == 0 {
					firstMsgID = msgID
				}

				remoteParts = append(remoteParts, remotePart{
					msgID:    msgID,
					partSize: lastPartSize,
				})
				break // Success, break retry loop
			}

			log.Printf("[RemoteUpload] Part %d attempt %d failed: %v", partIndex+1, attempt, uploadErr)
			time.Sleep(time.Duration(attempt) * time.Second)
		}

		if uploadErr != nil {
			UpdateTask(taskID, "error", 0, "upload_part_failed: "+uploadErr.Error(), "")
			return
		}

		partIndex++

		// Check if we finished
		if size > 0 && totalUploaded >= size {
			break
		}
		if size <= 0 && lastPartSize < partLimit {
			break
		}
	}

	// Finalize record: update message_id and handle name swap for overwrite
	if len(remoteParts) > 1 || (overwrite && existingID > 0) {
		tx, err := database.DB.Beginx()
		if err != nil {
			UpdateTask(taskID, "error", 0, "err_db_tx: "+err.Error(), "")
			return
		}
		defer tx.Rollback()

		if len(remoteParts) > 1 {
			for i, p := range remoteParts {
				_, err = tx.Exec(
					"INSERT INTO file_parts (file_id, message_id, part_index, size) VALUES (?, ?, ?, ?)",
					fileID, p.msgID, i, p.partSize,
				)
				if err != nil {
					UpdateTask(taskID, "error", 0, "err_db_part_insert: "+err.Error(), "")
					return
				}
			}
		}

		if overwrite && existingID > 0 {
			// Identify messages to delete from Telegram BEFORE deleting the old record
			msgIDsToDelete, _ := database.GetOrphanedMessages([]int{existingID})

			// Delete old record
			tx.Exec("DELETE FROM files WHERE id = ?", existingID)

			// Rename new record to final name
			tx.Exec("UPDATE files SET message_id = ?, size = ?, filename = ? WHERE id = ?", firstMsgID, totalUploaded, filename, fileID)

			// Clean up old messages in background
			if len(msgIDsToDelete) > 0 {
				go DeleteMessages(context.Background(), cfg, msgIDsToDelete)
			}

			// Clean up old thumbnail if not used by other files
			if existingThumb != nil {
				var count int
				database.RODB.Get(&count, "SELECT COUNT(*) FROM files WHERE thumb_path = ?", *existingThumb)
				if count == 0 {
					os.Remove(*existingThumb)
				}
			}

			uniqueFilename = filename // For task update
		} else {
			tx.Exec("UPDATE files SET message_id = ?, size = ? WHERE id = ?", firstMsgID, totalUploaded, fileID)
		}

		if err := tx.Commit(); err != nil {
			UpdateTask(taskID, "error", 0, "err_db_commit: "+err.Error(), "")
			return
		}
	} else {
		_, err := database.DB.Exec("UPDATE files SET message_id = ?, size = ? WHERE id = ?", firstMsgID, totalUploaded, fileID)
		if err != nil {
			UpdateTask(taskID, "error", 0, "err_db_update: "+err.Error(), "")
			return
		}
	}

	// Trigger background thumbnail generation for remote upload
	go func(fid int64) {
		_, _ = RegenerateFileThumbnail(context.Background(), fid, cfg)
	}(fileID)

	UpdateTaskWithFileID(taskID, "done", 100, "", fileID, uniqueFilename, owner)
	success = true
}

// ProcessCompleteUploadSync is the synchronous version for the Upload API.
func ProcessCompleteUploadSync(ctx context.Context, filePath, filename, path, mimeType, taskID string, cfg *config.Config, overwrite bool, owner string) (fileID int64, finalName string, err error) {
	if taskID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		taskMutex.Lock()
		TaskCancels[taskID] = cancel
		taskMutex.Unlock()
		defer func() {
			taskMutex.Lock()
			delete(TaskCancels, taskID)
			taskMutex.Unlock()
			cancel()
		}()
	}

	database.EnsureFoldersExist(path, owner)

	var syncFileSize int64
	if stat, err := os.Stat(filePath); err == nil {
		syncFileSize = stat.Size()
	}

	// Wait for a slot in the upload queue
	select {
	case uploadSemaphore <- struct{}{}:
		staggerUpload(ctx, syncFileSize)
		defer func() { <-uploadSemaphore }()
	case <-ctx.Done():
		return 0, "", fmt.Errorf("upload cancelled while waiting for queue")
	}

	// Handle overwriting: identify old record to be replaced later
	var existingID int
	var existingThumb *string
	if overwrite {
		database.RODB.QueryRow("SELECT id, thumb_path FROM files WHERE path = ? AND filename = ? AND is_folder = FALSE AND owner = ?", path, filename, owner).Scan(&existingID, &existingThumb)
	}

	// Serialize filename uniqueness check + DB insert to prevent TOCTOU races.
	unlockInsert := database.AcquireFileInsertLock(owner, path)
	uniqueFilename := filename
	if !overwrite || existingID == 0 {
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
	}

	fileInfo, _ := os.Stat(filePath)
	var fileSize int64
	if fileInfo != nil {
		fileSize = fileInfo.Size()
	}

	var dbErr error
	for i := 0; i < 5; i++ {
		fileID, dbErr = database.InsertAndGetID(database.DB,
			"INSERT INTO files (filename, path, size, mime_type, is_folder, owner) VALUES (?, ?, ?, ?, FALSE, ?)",
			uniqueFilename, path, fileSize, mimeType, owner,
		)
		if dbErr == nil {
			break
		}
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
		time.Sleep(100 * time.Millisecond)
	}
	unlockInsert()
	if dbErr != nil {
		return 0, "", fmt.Errorf("db insert: %w", dbErr)
	}

	success := false
	var uploadedMsgIDs []int
	defer func() {
		if !success {
			if len(uploadedMsgIDs) > 0 {
				go DeleteMessages(context.Background(), cfg, uploadedMsgIDs)
			}
			database.DB.Exec("DELETE FROM files WHERE id = ?", fileID)
		}
	}()

	numParts := int((fileSize + cfg.MaxPartSize - 1) / cfg.MaxPartSize)
	if numParts == 0 {
		numParts = 1
	}

	f, err := os.Open(filePath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	var progressTracker *parallelProgressTracker
	if taskID != "" {
		progressTracker = &parallelProgressTracker{
			taskID:    taskID,
			totalSize: fileSize,
			owner:     owner,
			partSizes: make([]int64, numParts),
		}
	}

	parts, uploadFailed := uploadPartsCore(ctx, f, fileSize, uniqueFilename, numParts, cfg, progressTracker)

	for _, p := range parts {
		if p.msgID > 0 {
			uploadedMsgIDs = append(uploadedMsgIDs, p.msgID)
		}
	}

	if uploadFailed != nil {
		return 0, "", fmt.Errorf("upload parallel parts: %w", uploadFailed)
	}

	firstMsgID := parts[0].msgID

	if numParts > 1 || (overwrite && existingID > 0) {
		tx, err := database.DB.Beginx()
		if err != nil {
			return 0, "", fmt.Errorf("db tx begin: %w", err)
		}
		defer tx.Rollback()

		if numParts > 1 {
			for i, p := range parts {
				_, err = tx.Exec(
					"INSERT INTO file_parts (file_id, message_id, part_index, size) VALUES (?, ?, ?, ?)",
					fileID, p.msgID, i, p.partSize,
				)
				if err != nil {
					return 0, "", fmt.Errorf("db part insert %d: %w", i+1, err)
				}
			}
		}

		if overwrite && existingID > 0 {
			msgIDsToDelete, _ := database.GetOrphanedMessages([]int{existingID})
			tx.Exec("DELETE FROM files WHERE id = ?", existingID)
			tx.Exec("UPDATE files SET message_id = ?, filename = ? WHERE id = ?", firstMsgID, filename, fileID)

			if len(msgIDsToDelete) > 0 {
				go DeleteMessages(context.Background(), cfg, msgIDsToDelete)
			}

			if existingThumb != nil {
				var count int
				database.RODB.Get(&count, "SELECT COUNT(*) FROM files WHERE thumb_path = ?", *existingThumb)
				if count == 0 {
					os.Remove(*existingThumb)
				}
			}
		} else {
			tx.Exec("UPDATE files SET message_id = ? WHERE id = ?", firstMsgID, fileID)
		}

		if err := tx.Commit(); err != nil {
			return 0, "", fmt.Errorf("db tx commit: %w", err)
		}
	} else {
		_, err = database.DB.Exec("UPDATE files SET message_id = ? WHERE id = ?", firstMsgID, fileID)
		if err != nil {
			return 0, "", fmt.Errorf("db update message_id: %w", err)
		}
	}

	success = true

	localThumb := utils.CreateLocalThumbnail(filePath, mimeType, cfg.FFMPEGPath)
	if localThumb != nil {
		database.DB.Exec("UPDATE files SET thumb_path = ? WHERE id = ?", *localThumb, fileID)
	}

	return fileID, uniqueFilename, nil
}

func deleteMessagesWithClient(ctx context.Context, api *tg.Client, logGroupID string, msgIDs []int) error {
	peer, err := resolveLogGroup(ctx, api, logGroupID)
	if err != nil {
		return err
	}

	const batchSize = 100
	for i := 0; i < len(msgIDs); i += batchSize {
		end := i + batchSize
		if end > len(msgIDs) {
			end = len(msgIDs)
		}
		batch := msgIDs[i:end]

		switch p := peer.(type) {
		case *tg.InputPeerChannel:
			_, err = api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: p.ChannelID, AccessHash: p.AccessHash},
				ID:      batch,
			})
		case *tg.InputPeerChat:
			_, err = api.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
				Revoke: true,
				ID:     batch,
			})
		default:
			_, err = api.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
				Revoke: true,
				ID:     batch,
			})
		}

		if err != nil {
			return err
		}
	}
	return nil
}

func DeleteMessages(ctx context.Context, cfg *config.Config, msgIDs []int) error {
	if len(msgIDs) == 0 {
		return nil
	}

	// 1. Try deleting using the main user account client
	if Client != nil {
		if err := deleteMessagesWithClient(ctx, Client.API(), cfg.LogGroupID, msgIDs); err == nil {
			return nil
		}
	}

	// 2. Fallback to using the bots in the bot pool (since user client might not have permissions to delete bot messages)
	BotPoolMu.RLock()
	var botClients []*tg.Client
	for _, bot := range BotPool {
		if bot.Client != nil && !bot.Deleted {
			botClients = append(botClients, bot.Client.API())
		}
	}
	BotPoolMu.RUnlock()

	var lastErr error
	for _, botAPI := range botClients {
		if err := deleteMessagesWithClient(ctx, botAPI, cfg.LogGroupID, msgIDs); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}

	if lastErr != nil {
		return fmt.Errorf("failed to delete messages with all clients: %w", lastErr)
	}
	return nil
}
func GetActiveTasks(username string) map[string]*UploadStatus {
	taskMutex.Lock()
	defer taskMutex.Unlock()

	tasks := make(map[string]*UploadStatus)
	for id, status := range UploadTasks {
		if status.Owner == username {
			tasks[id] = status
		}
	}
	return tasks
}

func uploadFilePart(ctx context.Context, api *tg.Client, up *uploader.Uploader, r io.Reader, filename, caption string, cfg *config.Config, size int64) (int, error) {
	u := uploader.NewUpload(filename, r, size)
	file, err := up.Upload(ctx, u)
	if err != nil {
		if secs, ok := ParseFloodWait(err); ok {
			MarkBotCooldown(api, secs)
		}
		return 0, err
	}

	sender := message.NewSender(api)
	peer, err := resolveLogGroup(ctx, api, cfg.LogGroupID)
	if err != nil {
		return 0, err
	}

	displayInfo := caption
	if displayInfo == "" {
		displayInfo = filename
	}

	finalCaption := buildTelegramFileCaption(displayInfo)

	docBuilder := message.UploadedDocument(file, html.String(nil, finalCaption)).
		Filename(filename).
		MIME("application/octet-stream")

	res, err := sender.To(peer).Media(ctx, docBuilder)
	if err != nil {
		if secs, ok := ParseFloodWait(err); ok {
			MarkBotCooldown(api, secs)
		}
		return 0, err
	}

	msgID := extractSentMessageID(res)
	if msgID <= 0 {
		return 0, fmt.Errorf("could not get message ID")
	}
	return msgID, nil
}

func ProcessRemoteUploadSync(ctx context.Context, url, path, taskID string, cfg *config.Config, overwrite bool, owner string) (int64, string, error) {
	if taskID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		taskMutex.Lock()
		TaskCancels[taskID] = cancel
		taskMutex.Unlock()
		defer func() {
			taskMutex.Lock()
			delete(TaskCancels, taskID)
			taskMutex.Unlock()
			cancel()
		}()
	}

	filename := filepath.Base(url)
	if idx := strings.Index(filename, "?"); idx != -1 {
		filename = filename[:idx]
	}

	UpdateTaskWithFile(taskID, "waiting_slot", 0, "waiting_slot", filename, owner, 0, 0)

	// 1. Wait for a slot in the remote upload queue (HTTP download limit)
	select {
	case globalDownloadSemaphore <- struct{}{}:
		defer func() { <-globalDownloadSemaphore }()
	case <-ctx.Done():
		return 0, "", fmt.Errorf("cancelled while waiting for remote slot")
	}

	client := getRemoteHTTPClient()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("remote server returned status %d", resp.StatusCode)
	}

	size := resp.ContentLength
	filename = filepath.Base(resp.Request.URL.Path)
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if f, ok := params["filename"]; ok {
				filename = f
			}
		}
	}
	filename = filepath.Base(filename)
	if filename == "" || filename == "." || filename == "/" {
		filename = "downloaded_file"
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	rangeSupport := resp.Header.Get("Accept-Ranges") == "bytes"
	rangeNote := ""
	if !rangeSupport {
		rangeNote = " [No Resume Support]"
	}

	if filepath.Ext(filename) == "" && mimeType != "application/octet-stream" {
		exts, _ := mime.ExtensionsByType(mimeType)
		if len(exts) > 0 {
			filename += exts[0]
		}
	}

	database.EnsureFoldersExist(path, owner)
	if taskID != "" {
		UpdateTask(taskID, "telegram", 0, "waiting_slot"+rangeNote, "")
	}

	// Wait for a slot in the upload queue
	select {
	case uploadSemaphore <- struct{}{}:
		staggerUpload(ctx, size)
		defer func() { <-uploadSemaphore }()
	case <-ctx.Done():
		return 0, "", fmt.Errorf("cancelled while waiting for upload slot")
	}

	// Handle overwriting: identify old record to be replaced later
	var existingID int
	var existingThumb *string
	if overwrite {
		database.RODB.QueryRow("SELECT id, thumb_path FROM files WHERE path = ? AND filename = ? AND is_folder = FALSE AND owner = ?", path, filename, owner).Scan(&existingID, &existingThumb)
	}

	// Serialize filename uniqueness check + DB insert to prevent TOCTOU races.
	unlockInsert := database.AcquireFileInsertLock(owner, path)
	uniqueFilename := filename
	if !overwrite || existingID == 0 {
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
	}

	var fileID int64
	var dbErr error
	for i := 0; i < 5; i++ {
		fileID, dbErr = database.InsertAndGetID(database.DB,
			"INSERT INTO files (filename, path, size, mime_type, is_folder, owner) VALUES (?, ?, ?, ?, FALSE, ?)",
			uniqueFilename, path, size, mimeType, owner,
		)
		if dbErr == nil {
			break
		}
		uniqueFilename = database.GetUniqueFilename(database.RODB, path, filename, false, 0, owner)
		time.Sleep(100 * time.Millisecond)
	}
	unlockInsert()

	if dbErr != nil {
		return 0, "", dbErr
	}

	success := false
	var uploadedMsgIDs []int
	defer func() {
		if !success {
			if len(uploadedMsgIDs) > 0 {
				go DeleteMessages(context.Background(), cfg, uploadedMsgIDs)
			}
			database.DB.Exec("DELETE FROM files WHERE id = ?", fileID)
		}
	}()

	var bodyReader io.ReadCloser = resp.Body
	defer func() {
		if bodyReader != nil {
			bodyReader.Close()
		}
	}()

	partIndex := 0
	totalUploaded := int64(0)
	var firstMsgID int
	var lastPartSize int64

	type remotePart struct {
		msgID    int
		partSize int64
	}
	var remoteParts []remotePart

	for {
		partLimit := cfg.MaxPartSize
		if size <= 0 && partLimit > 1 && partLimit%(512*1024) == 0 {
			partLimit = cfg.MaxPartSize - 1
		}
		partFilename := uniqueFilename
		if size > cfg.MaxPartSize || size == -1 {
			partFilename = fmt.Sprintf("%s.part%d", uniqueFilename, partIndex+1)
		}

		UpdateTask(taskID, "telegram", 0, fmt.Sprintf("uploading_part_%d", partIndex+1), "")

		var msgID int
		var uploadErr error

		// Determine max attempts: reduce if no range support and deep into the file
		maxAttempts := 3
		if !rangeSupport && totalUploaded > 0 {
			maxAttempts = 2
		}

		// Retry loop for each part
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}

			if attempt > 1 {
				if bodyReader != nil {
					bodyReader.Close()
				}

				// Re-connect to source with Range header
				newReq, _ := http.NewRequestWithContext(ctx, "GET", resp.Request.URL.String(), nil)
				newReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
				newReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", totalUploaded))

				newResp, err := client.Do(newReq)
				if err != nil {
					uploadErr = err
					time.Sleep(time.Duration(attempt) * time.Second)
					continue
				}

				if newResp.StatusCode == http.StatusOK || newResp.StatusCode == http.StatusPartialContent {
					bodyReader = newResp.Body
					if newResp.StatusCode == http.StatusOK && totalUploaded > 0 {
						// Source doesn't support Range, must discard prefix manually
						io.CopyN(io.Discard, bodyReader, totalUploaded)
					}
				} else {
					newResp.Body.Close()
					uploadErr = fmt.Errorf("remote server status %d on retry", newResp.StatusCode)
					time.Sleep(time.Duration(attempt) * time.Second)
					continue
				}
			}

			// Wrap current stream part. For unknown-length streams, avoid capping at an
			// exact 512 KiB multiple so gotd/td's streamed upload finishes on a short part
			// with the real file_total_parts value.
			pr := &utils.CountingReader{R: io.LimitReader(bodyReader, partLimit)}
			currentApi := GetAPI()

			curPartSize := partLimit
			if size > 0 && size-totalUploaded < partLimit {
				curPartSize = size - totalUploaded
			}
			uploadSize := int64(-1)
			if size > 0 {
				uploadSize = curPartSize
			}

			up := uploader.NewUploader(currentApi).
				WithPartSize(uploader.MaximumPartSize).
				WithProgress(uploadProgress{taskID: taskID, totalSize: size, previousSize: totalUploaded, owner: owner}).
				WithThreads(adaptiveThreads(curPartSize, cfg))

			msgID, uploadErr = uploadFilePart(ctx, currentApi, up, pr, partFilename, uniqueFilename, cfg, uploadSize)

			if uploadErr == nil {
				// Successfully uploaded this part
				lastPartSize = pr.N
				totalUploaded += lastPartSize
				uploadedMsgIDs = append(uploadedMsgIDs, msgID)
				if partIndex == 0 {
					firstMsgID = msgID
				}

				remoteParts = append(remoteParts, remotePart{
					msgID:    msgID,
					partSize: lastPartSize,
				})
				break // Success, break retry loop
			}

			log.Printf("[RemoteUploadSync] Part %d attempt %d failed: %v", partIndex+1, attempt, uploadErr)
			time.Sleep(time.Duration(attempt) * time.Second)
		}

		if uploadErr != nil {
			return 0, "", fmt.Errorf("upload_part_failed: %w", uploadErr)
		}

		partIndex++

		// Check if we finished
		if size > 0 && totalUploaded >= size {
			break
		}
		if size <= 0 && lastPartSize < partLimit {
			break
		}
	}

	// Finalize record: update message_id and handle name swap for overwrite
	if len(remoteParts) > 1 || (overwrite && existingID > 0) {
		tx, err := database.DB.Beginx()
		if err != nil {
			return 0, "", fmt.Errorf("db tx begin: %w", err)
		}
		defer tx.Rollback()

		if len(remoteParts) > 1 {
			for i, p := range remoteParts {
				_, err = tx.Exec(
					"INSERT INTO file_parts (file_id, message_id, part_index, size) VALUES (?, ?, ?, ?)",
					fileID, p.msgID, i, p.partSize,
				)
				if err != nil {
					return 0, "", fmt.Errorf("db part insert %d: %w", i+1, err)
				}
			}
		}

		if overwrite && existingID > 0 {
			// Identify messages to delete from Telegram BEFORE deleting the old record
			msgIDsToDelete, _ := database.GetOrphanedMessages([]int{existingID})

			// Delete old record
			tx.Exec("DELETE FROM files WHERE id = ?", existingID)

			// Rename new record to final name
			tx.Exec("UPDATE files SET message_id = ?, size = ?, filename = ? WHERE id = ?", firstMsgID, totalUploaded, filename, fileID)

			// Clean up old messages in background
			if len(msgIDsToDelete) > 0 {
				go DeleteMessages(context.Background(), cfg, msgIDsToDelete)
			}
		} else {
			tx.Exec("UPDATE files SET message_id = ?, size = ? WHERE id = ?", firstMsgID, totalUploaded, fileID)
		}

		if err := tx.Commit(); err != nil {
			return 0, "", fmt.Errorf("db tx commit: %w", err)
		}
	} else {
		_, err := database.DB.Exec("UPDATE files SET message_id = ?, size = ? WHERE id = ?", firstMsgID, totalUploaded, fileID)
		if err != nil {
			return 0, "", fmt.Errorf("db update message_id: %w", err)
		}
	}

	success = true
	return fileID, uniqueFilename, nil
}

func ParseTelegramLink(link string) (username string, channelID int64, msgID int, err error) {
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "tg://") {
		link = "https://" + link
	}

	u, err := url.Parse(link)
	if err != nil {
		return "", 0, 0, err
	}

	if u.Scheme == "tg" {
		switch u.Host {
		case "resolve":
			username = u.Query().Get("domain")
			postStr := u.Query().Get("post")
			msgID, _ = strconv.Atoi(postStr)
			if username != "" && msgID > 0 {
				return username, 0, msgID, nil
			}
		case "privatepost":
			channelStr := u.Query().Get("channel")
			postStr := u.Query().Get("post")
			channelID, _ = strconv.ParseInt(channelStr, 10, 64)
			msgID, _ = strconv.Atoi(postStr)
			if channelID > 0 && msgID > 0 {
				return "", channelID, msgID, nil
			}
		}
		return "", 0, 0, fmt.Errorf("unsupported tg link scheme")
	}

	host := strings.ToLower(u.Host)
	if host != "t.me" && host != "telegram.me" && host != "telegram.dog" {
		return "", 0, 0, fmt.Errorf("unsupported telegram host")
	}

	pathStr := strings.TrimPrefix(u.Path, "/")
	parts := strings.Split(pathStr, "/")
	if len(parts) >= 3 && parts[0] == "c" {
		channelID, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return "", 0, 0, fmt.Errorf("invalid channel ID in path: %w", err)
		}
		msgID, err = strconv.Atoi(parts[2])
		if err != nil {
			return "", 0, 0, fmt.Errorf("invalid message ID in path: %w", err)
		}
		return "", channelID, msgID, nil
	}

	if len(parts) >= 2 {
		username = parts[0]
		msgID, err = strconv.Atoi(parts[1])
		if err != nil {
			return "", 0, 0, fmt.Errorf("invalid message ID in path: %w", err)
		}
		return username, 0, msgID, nil
	}

	return "", 0, 0, fmt.Errorf("unrecognized telegram link format")
}

func ResolveTelegramPeer(ctx context.Context, api *tg.Client, username string, channelID int64) (tg.InputPeerClass, error) {
	if username != "" {
		res, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
		if err != nil {
			return nil, fmt.Errorf("resolve username failed: %w", err)
		}

		switch p := res.Peer.(type) {
		case *tg.PeerChannel:
			var accessHash int64
			for _, chat := range res.Chats {
				if ch, ok := chat.(*tg.Channel); ok && ch.ID == p.ChannelID {
					accessHash = ch.AccessHash
					break
				}
			}
			return &tg.InputPeerChannel{ChannelID: p.ChannelID, AccessHash: accessHash}, nil
		case *tg.PeerChat:
			return &tg.InputPeerChat{ChatID: p.ChatID}, nil
		case *tg.PeerUser:
			var accessHash int64
			for _, u := range res.Users {
				if usr, ok := u.(*tg.User); ok && usr.ID == p.UserID {
					accessHash = usr.AccessHash
					break
				}
			}
			return &tg.InputPeerUser{UserID: p.UserID, AccessHash: accessHash}, nil
		default:
			return nil, fmt.Errorf("unsupported peer type in resolved username")
		}
	}

	// For private channel: channelID
	// Try obtaining the channel access hash via ChannelsGetChannels, then fallback
	// to messages.getDialogs (userbots require a real access_hash for channels).
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: channelID},
	})
	if err == nil {
		chats := res.GetChats()
		if len(chats) > 0 {
			if c, ok := chats[0].(*tg.Channel); ok && c.AccessHash != 0 {
				return &tg.InputPeerChannel{
					ChannelID:  c.ID,
					AccessHash: c.AccessHash,
				}, nil
			}
		}
	}

	if dialogPeer, errDialog := resolvePeerFromDialogs(ctx, api, channelID, 0); errDialog == nil {
		return dialogPeer, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get channel failed (must be a member of the private channel/group): %w", err)
	}

	return nil, fmt.Errorf("private channel ID %d not found in userbot session chats", channelID)
}

func FetchTelegramMessage(ctx context.Context, api *tg.Client, peer tg.InputPeerClass, msgID int) (*tg.Message, error) {
	var msgs tg.MessageClassArray
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{
				ChannelID:  channel.ChannelID,
				AccessHash: channel.AccessHash,
			},
			ID: []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
		})
		if err != nil {
			return nil, fmt.Errorf("channels.getMessages failed: %w", err)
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
		res, err := api.MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}})
		if err != nil {
			return nil, fmt.Errorf("messages.getMessages failed: %w", err)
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
	if !ok {
		return nil, fmt.Errorf("message is empty or service message")
	}

	return msg, nil
}

type TelegramMediaInfo struct {
	Location tg.InputFileLocationClass
	Filename string
	Size     int64
	MimeType string
}

func ExtractTelegramMediaInfo(msg *tg.Message) (*TelegramMediaInfo, error) {
	if msg.Media == nil {
		return nil, fmt.Errorf("message has no media")
	}

	switch m := msg.Media.(type) {
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return nil, fmt.Errorf("document media is empty")
		}

		filename := "file"
		for _, attr := range doc.Attributes {
			if fAttr, ok := attr.(*tg.DocumentAttributeFilename); ok {
				filename = fAttr.FileName
				break
			}
		}

		mimeType := doc.MimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		return &TelegramMediaInfo{
			Location: doc.AsInputDocumentFileLocation(),
			Filename: filename,
			Size:     doc.Size,
			MimeType: mimeType,
		}, nil

	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return nil, fmt.Errorf("photo media is empty")
		}

		// Find the best photo size available (largest w/h/size)
		var bestSizeClass tg.PhotoSizeClass
		var maxArea int
		var bestSize int64
		for _, sz := range photo.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
					bestSize = int64(s.Size)
				}
			case *tg.PhotoSizeProgressive:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
					if len(s.Sizes) > 0 {
						bestSize = int64(s.Sizes[len(s.Sizes)-1])
					} else {
						// Estimate size from dimensions: ~3 bytes/pixel for JPEG is a
						// reasonable upper bound. Using 0 would break progress bars;
						// using 1 causes division artifacts.
						bestSize = int64(s.W) * int64(s.H) * 3
						if bestSize <= 0 {
							bestSize = 512 * 1024 // fallback 512 KB
						}
					}
				}
			case *tg.PhotoCachedSize:
				area := s.W * s.H
				if area > maxArea {
					maxArea = area
					bestSizeClass = sz
					bestSize = int64(len(s.Bytes))
				}
			}
		}

		if bestSizeClass == nil && len(photo.Sizes) > 0 {
			bestSizeClass = photo.Sizes[len(photo.Sizes)-1]
		}

		if bestSizeClass == nil {
			return nil, fmt.Errorf("no valid photo sizes found")
		}

		// Extract InputPhotoFileLocation from the best size class
		var fileLocation tg.InputFileLocationClass
		switch s := bestSizeClass.(type) {
		case *tg.PhotoSize:
			fileLocation = &tg.InputPhotoFileLocation{
				ID:            photo.ID,
				AccessHash:    photo.AccessHash,
				FileReference: photo.FileReference,
				ThumbSize:     s.Type,
			}
		case *tg.PhotoSizeProgressive:
			fileLocation = &tg.InputPhotoFileLocation{
				ID:            photo.ID,
				AccessHash:    photo.AccessHash,
				FileReference: photo.FileReference,
				ThumbSize:     s.Type,
			}
		case *tg.PhotoCachedSize:
			fileLocation = &tg.InputPhotoFileLocation{
				ID:            photo.ID,
				AccessHash:    photo.AccessHash,
				FileReference: photo.FileReference,
				ThumbSize:     s.Type,
			}
		}

		if fileLocation == nil {
			return nil, fmt.Errorf("failed to determine photo file location")
		}

		ts := time.Unix(int64(photo.Date), 0).UTC().Format("20060102_150405")
		filename := "photo_" + ts + ".jpg"

		return &TelegramMediaInfo{
			Location: fileLocation,
			Filename: filename,
			Size:     bestSize,
			MimeType: "image/jpeg",
		}, nil

	default:
		return nil, fmt.Errorf("unsupported media type")
	}
}

func downloadTelegramFileToFile(ctx context.Context, api *tg.Client, loc tg.InputFileLocationClass, fileSize int64, tempFile *os.File, refreshLoc func(context.Context) (tg.InputFileLocationClass, error), updateProgress func(downloaded int64, statusMsg string)) error {
	const chunkSize = int64(1024 * 1024) // 1 MB chunks
	var offset int64 = 0

	for offset < fileSize {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Always request exactly chunkSize (1 MB) to satisfy Telegram's requirement that
		// the limit must be a multiple of 4 KB. Telegram will naturally truncate the
		// response bytes to the remaining file size if we request beyond the end of the file.
		limit := chunkSize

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
			if updateProgress != nil {
				if attempt > 0 {
					updateProgress(offset, fmt.Sprintf("retry_attempt|attempt=%d,total=3", attempt+1))
				} else {
					updateProgress(offset, "downloading_to_buffer")
				}
			}

			// Wrap request with a 30-second timeout to prevent indefinite hanging on network loss
			chunkCtx, chunkCancel := context.WithTimeout(ctx, 30*time.Second)
			res, err = api.UploadGetFile(chunkCtx, req)
			chunkCancel()

			if err == nil {
				break
			}

			if isFileReferenceError(err) && refreshLoc != nil && !refreshed {
				if newLoc, rErr := refreshLoc(ctx); rErr == nil && newLoc != nil {
					loc = newLoc
					req.Location = newLoc
					refreshed = true
					attempt-- // Do not consume a retry attempt
					continue
				}
			}

			// Extract wait time from FLOOD_WAIT / FLOOD_PREMIUM_WAIT
			if waitSec, ok := ParseFloodWait(err); ok {
				MarkBotCooldown(api, waitSec)
				if updateProgress != nil {
					updateProgress(offset, fmt.Sprintf("flood_wait_retry_in|seconds=%d", waitSec))
				}

				select {
				case <-time.After(time.Duration(waitSec) * time.Second):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}

			select {
			case <-time.After(time.Duration(attempt+1) * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil {
			return fmt.Errorf("telegram_get_file_failed: %w", err)
		}

		var bytes []byte
		switch f := res.(type) {
		case *tg.UploadFile:
			bytes = f.Bytes
		default:
			return fmt.Errorf("unexpected upload file class type")
		}

		if len(bytes) == 0 {
			break
		}

		_, err = tempFile.Write(bytes)
		if err != nil {
			return fmt.Errorf("failed to write chunk to file: %w", err)
		}

		offset += int64(len(bytes))
		if updateProgress != nil {
			prog := offset
			if prog > fileSize {
				prog = fileSize
			}
			updateProgress(prog, "downloading_to_buffer")
		}
	}

	return nil
}

func ProcessTelegramLinkUpload(ctx context.Context, tgLink, path, taskID string, cfg *config.Config, overwrite bool, owner string) {
	// 1. Initial updates
	UpdateTaskWithFile(taskID, "waiting_slot", 0, "waiting_slot", "Telegram file", owner, 0, 0)

	ctx, cancel := context.WithCancel(ctx)
	taskMutex.Lock()
	TaskCancels[taskID] = cancel
	taskMutex.Unlock()

	handedOff := false
	defer func() {
		if !handedOff {
			taskMutex.Lock()
			delete(TaskCancels, taskID)
			taskMutex.Unlock()
		}
		cancel()
	}()

	// 2. Parse Telegram Link
	username, channelID, msgID, err := ParseTelegramLink(tgLink)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_invalid_telegram_link: "+err.Error(), "Telegram file", owner, 0, 0)
		return
	}

	// 3. Wait for download slot (reusing globalDownloadSemaphore)
	select {
	case globalDownloadSemaphore <- struct{}{}:
		defer func() { <-globalDownloadSemaphore }()
	case <-ctx.Done():
		UpdateTaskWithFile(taskID, "error", 0, "upload_cancelled_waiting", "Telegram file", owner, 0, 0)
		return
	}

	UpdateTaskWithFile(taskID, "downloading", 0, "initiating_request", "Telegram file", owner, 0, 0)

	// 4. Resolve Peer and fetch Message using Userbot API (Client)
	if Client == nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_userbot_not_initialized", "Telegram file", owner, 0, 0)
		return
	}
	api := Client.API()

	peer, err := ResolveTelegramPeer(ctx, api, username, channelID)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_resolve_peer_failed: "+err.Error(), "Telegram file", owner, 0, 0)
		return
	}

	msg, err := FetchTelegramMessage(ctx, api, peer, msgID)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_fetch_message_failed: "+err.Error(), "Telegram file", owner, 0, 0)
		return
	}

	mediaInfo, err := ExtractTelegramMediaInfo(msg)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_extract_media_failed: "+err.Error(), "Telegram file", owner, 0, 0)
		return
	}

	filename := mediaInfo.Filename
	size := mediaInfo.Size
	mimeType := mediaInfo.MimeType
	loc := mediaInfo.Location

	// 4b. Check disk space before downloading to temp (same pattern as torrent.go)
	tempDir := cfg.TempDir
	_ = os.MkdirAll(tempDir, os.ModePerm)
	if size > 1024*1024 {
		_, free, diskErr := utils.GetDiskSpace(tempDir)
		if diskErr == nil && uint64(size) > free {
			UpdateTaskWithFile(taskID, "error", 0, "err_insufficient_storage", filename, owner, size, 0)
			return
		}
	}

	UpdateTaskWithFile(taskID, "downloading", 0, "downloading_to_buffer", filename, owner, size, 0)

	// 5. Create temp file
	tempFilePath := filepath.Join(tempDir, "tglink_"+taskID+"_"+filename)

	out, err := os.OpenFile(tempFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		UpdateTaskWithFile(taskID, "error", 0, "err_disk_buffer_open: "+err.Error(), filename, owner, size, 0)
		return
	}

	// 6. Download to temp file
	refreshLoc := func(rctx context.Context) (tg.InputFileLocationClass, error) {
		refreshedMsg, err := FetchTelegramMessage(rctx, api, peer, msgID)
		if err != nil {
			return nil, err
		}
		info, err := ExtractTelegramMediaInfo(refreshedMsg)
		if err != nil {
			return nil, err
		}
		return info.Location, nil
	}
	downloadErr := downloadTelegramFileToFile(ctx, api, loc, size, out, refreshLoc, func(downloaded int64, statusMsg string) {
		percent := int((float64(downloaded) / float64(size)) * 100)
		if percent > 100 {
			percent = 100
		}
		UpdateTaskWithFile(taskID, "downloading", percent, statusMsg, filename, owner, size, downloaded)
	})
	_ = out.Close()

	if downloadErr != nil {
		_ = os.Remove(tempFilePath)
		if ctx.Err() != nil {
			return // cancelled by user
		}
		UpdateTaskWithFile(taskID, "error", 0, "err_download_failed: "+downloadErr.Error(), filename, owner, size, 0)
		return
	}

	// 7. Handover to ProcessCompleteUpload asynchronously
	handedOff = true
	go func() {
		defer os.Remove(tempFilePath)
		ProcessCompleteUpload(context.Background(), tempFilePath, filename, path, mimeType, taskID, cfg, overwrite, owner)
	}()
}
