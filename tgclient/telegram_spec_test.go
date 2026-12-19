package tgclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"telecloud/config"

	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestParseFloodWaitVariants(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantSecs int
		wantOK   bool
	}{
		{
			name:     "nil error",
			err:      nil,
			wantSecs: 0,
			wantOK:   false,
		},
		{
			name:     "real gotd FLOOD_WAIT",
			err:      tgerr.New(420, "FLOOD_WAIT_45"),
			wantSecs: 45,
			wantOK:   true,
		},
		{
			name:     "wrapped gotd FLOOD_PREMIUM_WAIT",
			err:      fmt.Errorf("upload chunk: %w", tgerr.New(420, "FLOOD_PREMIUM_WAIT_12")),
			wantSecs: 12,
			wantOK:   true,
		},
		{
			name:     "legacy string FLOOD_WAIT_45",
			err:      errors.New("rpc error code 420: FLOOD_WAIT_45"),
			wantSecs: 45,
			wantOK:   true,
		},
		{
			name:     "formatted string FLOOD_WAIT (30)",
			err:      errors.New("rpc error code 420: FLOOD_WAIT (30)"),
			wantSecs: 30,
			wantOK:   true,
		},
		{
			name:     "zero wait clamped to 1s",
			err:      tgerr.New(420, "FLOOD_WAIT_0"),
			wantSecs: 1,
			wantOK:   true,
		},
		{
			name:     "unrelated error",
			err:      errors.New("connection reset by peer"),
			wantSecs: 0,
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			secs, ok := ParseFloodWait(tc.err)
			if ok != tc.wantOK || secs != tc.wantSecs {
				t.Fatalf("ParseFloodWait(%v) = (%d, %v), want (%d, %v)", tc.err, secs, ok, tc.wantSecs, tc.wantOK)
			}
		})
	}
}

func TestIsFileReferenceError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"expired", tgerr.New(400, "FILE_REFERENCE_EXPIRED"), true},
		{"invalid", tgerr.New(400, "FILE_REFERENCE_INVALID"), true},
		{"empty", tgerr.New(400, "FILE_REFERENCE_EMPTY"), true},
		{"wrapped invalid", fmt.Errorf("fetch: %w", tgerr.New(400, "FILE_REFERENCE_INVALID")), true},
		{"legacy fileref invalid", errors.New("FILEREF_INVALID"), true},
		{"other error", tgerr.New(400, "OFFSET_INVALID"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFileReferenceError(tc.err); got != tc.want {
				t.Fatalf("isFileReferenceError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestExtractBotMediaPhotoSizes(t *testing.T) {
	t.Run("progressive photo uses last element size", func(t *testing.T) {
		msg := &tg.Message{
			Media: &tg.MessageMediaPhoto{
				Photo: &tg.Photo{
					ID:   10,
					Date: 1700000000,
					Sizes: []tg.PhotoSizeClass{
						&tg.PhotoSize{Type: "m", W: 320, H: 240, Size: 12000},
						&tg.PhotoSizeProgressive{Type: "w", W: 2560, H: 1920, Sizes: []int{50000, 120000, 345678}},
					},
				},
			},
		}
		info, ok := extractBotMedia(msg)
		if !ok {
			t.Fatal("expected extractBotMedia to succeed")
		}
		if info.size != 345678 {
			t.Fatalf("size = %d, want 345678", info.size)
		}
	})

	t.Run("cached photo uses len(Bytes)", func(t *testing.T) {
		raw := make([]byte, 4321)
		msg := &tg.Message{
			Media: &tg.MessageMediaPhoto{
				Photo: &tg.Photo{
					ID:   11,
					Date: 1700000000,
					Sizes: []tg.PhotoSizeClass{
						&tg.PhotoCachedSize{Type: "x", W: 800, H: 600, Bytes: raw},
					},
				},
			},
		}
		info, ok := extractBotMedia(msg)
		if !ok {
			t.Fatal("expected extractBotMedia to succeed")
		}
		if info.size != int64(len(raw)) {
			t.Fatalf("size = %d, want %d", info.size, len(raw))
		}
	})
}

func TestRecalculateMaxPartSize(t *testing.T) {
	const mib = int64(1024 * 1024)
	cfg := &config.Config{IsPremium: true}

	recalculateMaxPartSize(cfg, 0)
	if cfg.MaxPartSize != 3900*mib {
		t.Fatalf("premium without bots: got %d, want %d", cfg.MaxPartSize, 3900*mib)
	}

	recalculateMaxPartSize(cfg, 2)
	if cfg.MaxPartSize != 500*mib {
		t.Fatalf("premium with bots: got %d, want %d", cfg.MaxPartSize, 500*mib)
	}

	cfg.IsPremium = false
	recalculateMaxPartSize(cfg, 0)
	if cfg.MaxPartSize != 1900*mib {
		t.Fatalf("non-premium without bots: got %d, want %d", cfg.MaxPartSize, 1900*mib)
	}

	recalculateMaxPartSize(nil, 1) // must not panic
}

func TestBuildTelegramFileCaptionEscapesAndCaps(t *testing.T) {
	rawName := `<script>&"quotes"` + strings.Repeat("a", 1500) + ".mkv"
	caption := buildTelegramFileCaption(rawName)

	var eb entity.Builder
	if err := styling.Perform(&eb, html.String(nil, caption)); err != nil {
		t.Fatalf("html.String failed to parse caption: %v", err)
	}
	plain, _ := eb.Complete()

	if !strings.Contains(plain, `<script>&"quotes"`) {
		t.Fatalf("plain caption missing literal special chars: %q", plain[:minInt(len(plain), 120)])
	}
	if n := utf8.RuneCountInString(plain); n > 1024 {
		t.Fatalf("plain caption length = %d runes, exceeds 1024 limit", n)
	}
}

func TestExtractSentMessageID(t *testing.T) {
	tests := []struct {
		name string
		upd  tg.UpdatesClass
		want int
	}{
		{
			name: "Updates with UpdateNewMessage",
			upd: &tg.Updates{Updates: []tg.UpdateClass{
				&tg.UpdateNewMessage{Message: &tg.Message{ID: 101}},
			}},
			want: 101,
		},
		{
			name: "UpdatesCombined with UpdateNewChannelMessage",
			upd: &tg.UpdatesCombined{Updates: []tg.UpdateClass{
				&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 202}},
			}},
			want: 202,
		},
		{
			name: "UpdateShortSentMessage",
			upd:  &tg.UpdateShortSentMessage{ID: 303},
			want: 303,
		},
		{
			name: "Updates with UpdateMessageID fallback",
			upd: &tg.Updates{Updates: []tg.UpdateClass{
				&tg.UpdateMessageID{ID: 404, RandomID: 99},
			}},
			want: 404,
		},
		{
			name: "nil updates",
			upd:  nil,
			want: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractSentMessageID(tc.upd); got != tc.want {
				t.Fatalf("extractSentMessageID = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestPerSessionChunkFetchCap(t *testing.T) {
	globalChunkCache.Clear()
	clearDownloaderSessionCaches()
	t.Cleanup(clearDownloaderSessionCaches)

	api1 := new(tg.Client)
	api2 := new(tg.Client)

	var (
		inflight1, max1 atomic.Int32
		inflight2, max2 atomic.Int32
		inflightTotal   atomic.Int32
		maxTotal        atomic.Int32
	)
	release := make(chan struct{})
	var wg sync.WaitGroup

	updateMax := func(m *atomic.Int32, cur int32) {
		for {
			prev := m.Load()
			if cur <= prev || m.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	spawn := func(api *tg.Client, count int, ownInflight, ownMax *atomic.Int32) {
		for i := 0; i < count; i++ {
			msgID := int(nextTestMsgID.Add(1))
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			r := &tgFileReader{
				ctx:              ctx,
				cancel:           cancel,
				api:              api,
				size:             testChunkSize,
				msgID:            msgID,
				prefetchChunks:   make(map[int64][]byte),
				prefetchInflight: make(map[int64]chan struct{}),
				prefetchDepth:    0,
				lastChunkStart:   -1,
				prefetchSem:      make(chan struct{}, 1),
				fetch: func(_ *tg.Client, _ int64, _ int64) ([]byte, error) {
					c1 := ownInflight.Add(1)
					updateMax(ownMax, c1)
					ct := inflightTotal.Add(1)
					updateMax(&maxTotal, ct)
					<-release
					ownInflight.Add(-1)
					inflightTotal.Add(-1)
					return []byte{1}, nil
				},
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = r.fetchChunkDedup(api, 0, testChunkSize)
			}()
		}
	}

	spawn(api1, 10, &inflight1, &max1)
	spawn(api2, 10, &inflight2, &max2)

	// Wait until both sessions hit their cap (6 + 6 = 12).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if inflight1.Load() == maxPerSessionChunkFetches && inflight2.Load() == maxPerSessionChunkFetches {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if max1.Load() > maxPerSessionChunkFetches {
		t.Fatalf("api1 concurrent fetches = %d, exceeded cap %d", max1.Load(), maxPerSessionChunkFetches)
	}
	if max2.Load() > maxPerSessionChunkFetches {
		t.Fatalf("api2 concurrent fetches = %d, exceeded cap %d", max2.Load(), maxPerSessionChunkFetches)
	}
	if maxTotal.Load() <= maxPerSessionChunkFetches {
		t.Fatalf("expected two sessions to run concurrently (> %d), got maxTotal=%d", maxPerSessionChunkFetches, maxTotal.Load())
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestMarkBotCooldownNilClientSafe(t *testing.T) {
	prevClient := Client
	Client = nil
	t.Cleanup(func() { Client = prevClient })
	MarkBotCooldown(nil, 10) // must not panic
}
