// Package player owns the playback queue: which track or jingle comes next,
// jingle insertion every N tracks, playlist continuation across rescans and
// restarts, and PCM feeding into the FFmpeg encoder.
package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"folder-radio/internal/library"
	"folder-radio/internal/nowplaying"
	"folder-radio/internal/source"
)

// ErrPlaylistEmpty is returned by Feed when there is nothing left to play
// (empty playlist). The caller should switch the stream to fallback mode.
var ErrPlaylistEmpty = errors.New("playlist is empty")

// OpenerFunc creates a PCM stream for a track or jingle path. It is injectable
// for tests; the default uses source.OpenClip (an FFmpeg decoder process).
type OpenerFunc func(ctx context.Context, path string, jingle bool) (source.Stream, error)

// Options configures a Player.
type Options struct {
	FFmpeg       string
	Jingle       string
	JingleEveryN int
	NowPlaying   *nowplaying.Writer // nil disables any file writes
	Resolver     *nowplaying.Resolver
	Logger       *slog.Logger
	Opener       OpenerFunc
}

// State is a point-in-time snapshot of playback for /status.
type State struct {
	TrackRel        string  // relative path of the current track; empty during jingle
	Title           string  // displayed now-playing text; empty during jingle
	Source          string  // "tags" | "filename"; empty during jingle
	Jingle          bool    // true while a jingle is playing
	PositionSeconds float64 // position inside the current item
}

type item struct {
	Path   string
	Rel    string
	Jingle bool
	Title  string
	Source string
}

type currentItem struct {
	item
	startedAt time.Time
}

// Player is safe for concurrent use: Feed/Prepare/EnterFallback run in the
// streaming goroutine while State is read by the HTTP handler.
type Player struct {
	lib  *library.Library
	opts Options

	mu                sync.Mutex
	cursor            int    // next index when lastTrackPath is no longer in the playlist
	lastTrackPath     string // last started track, used to continue after rescan/restart
	tracksSinceJingle int
	resume            *item        // item interrupted by an encoder restart (replayed from the start)
	current           *currentItem // item currently being fed

	bytesWritten atomic.Int64
}

// New creates a Player.
func New(lib *library.Library, opts Options) *Player {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Player{lib: lib, opts: opts}
}

func checkUsableFile(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("is a directory")
	}
	if st.Size() <= 0 {
		return errors.New("file is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func (p *Player) jingleDueLocked() bool {
	return p.opts.JingleEveryN > 0 && p.opts.Jingle != "" && p.tracksSinceJingle >= p.opts.JingleEveryN
}

func (p *Player) nextTrackIndexLocked(snap []library.Track) int {
	if p.lastTrackPath != "" {
		for i := range snap {
			if snap[i].Path == p.lastTrackPath {
				return (i + 1) % len(snap)
			}
		}
	}
	if p.cursor < 0 {
		p.cursor = 0
	}
	return p.cursor % len(snap)
}

// acquireNext returns the next item to play, or nil if the playlist is empty.
func (p *Player) acquireNext() *item {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.resume != nil {
		it := *p.resume
		return &it
	}
	snap := p.lib.Snapshot()
	if len(snap) == 0 {
		return nil
	}
	if p.jingleDueLocked() {
		p.tracksSinceJingle = 0
		if err := checkUsableFile(p.opts.Jingle); err != nil {
			p.opts.Logger.Warn("jingle is not usable; insertion skipped", "path", p.opts.Jingle, "error", err)
		} else {
			return &item{Path: p.opts.Jingle, Jingle: true}
		}
	}

	idx := p.nextTrackIndexLocked(snap)
	t := snap[idx]
	p.cursor = (idx + 1) % len(snap)
	p.lastTrackPath = t.Path
	p.tracksSinceJingle++

	var res nowplaying.Result
	if p.opts.Resolver != nil {
		res = p.opts.Resolver.Resolve(t.Path)
	} else {
		base := filepath.Base(t.Path)
		res = nowplaying.Result{Text: strings.TrimSuffix(base, filepath.Ext(base)), Source: "filename"}
	}
	return &item{Path: t.Path, Rel: t.Rel, Title: res.Text, Source: res.Source}
}

func (p *Player) updateNowPlaying(it item) {
	if p.opts.NowPlaying == nil {
		return
	}
	text := ""
	if !it.Jingle {
		text = it.Title
	}
	if err := p.opts.NowPlaying.Set(text); err != nil {
		p.opts.Logger.Warn("cannot update now_playing file", "path", p.opts.NowPlaying.Path(), "error", err)
	}
}

func (p *Player) beginItem(it item) {
	p.mu.Lock()
	copied := it
	p.resume = &copied
	p.current = &currentItem{item: it, startedAt: time.Now()}
	p.mu.Unlock()
	p.bytesWritten.Store(0)
	p.updateNowPlaying(it)
	if it.Jingle {
		p.opts.Logger.Info("playing jingle", "path", it.Path)
	} else {
		p.opts.Logger.Info("playing track", "path", it.Path, "title", it.Title, "title_source", it.Source)
	}
}

// markDone forgets the current/resume item after it completed or was skipped.
func (p *Player) markDone() {
	p.mu.Lock()
	p.resume = nil
	p.current = nil
	p.mu.Unlock()
	p.bytesWritten.Store(0)
}

func (p *Player) open(ctx context.Context, path string, jingle bool) (source.Stream, error) {
	if p.opts.Opener != nil {
		return p.opts.Opener(ctx, path, jingle)
	}
	return source.OpenClip(ctx, p.opts.FFmpeg, path)
}

// feedChunkBytes is the PCM chunk size fed to the encoder. 8 KiB is ~46 ms of
// audio, small enough to keep the FFmpeg input buffer shallow (so the
// now-playing title change is aligned with the audio actually being encoded)
// without excessive syscalls.
const feedChunkBytes = 8192

// copyPCM copies decoded PCM to the encoder stdin, pacing writes so that no
// more than a chunk or two runs ahead of real time. Without pacing the reader
// would push the whole track into FFmpeg's internal buffers instantly and
// track changes (now-playing text, status position) would lead the actual
// stream by a second or more.
func (p *Player) copyPCM(ctx context.Context, dst io.Writer, src io.Reader, buf []byte, start time.Time, total *int64) (writeErr, readErr error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr, nil
			}
			p.bytesWritten.Add(int64(n))
			*total += int64(n)
			due := time.Duration(float64(*total) * float64(time.Second) / float64(source.BytesPerSecond))
			if wait := time.Until(start.Add(due)); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return nil, nil
			}
			return nil, rerr
		}
	}
}

// Feed streams raw PCM (s16le 44.1 kHz stereo) to w continuously until ctx is
// cancelled, the playlist becomes empty (ErrPlaylistEmpty) or writing to w
// fails (encoder dead). On encoder failure the current item is remembered and
// replayed from its beginning by the next Feed call.
func (p *Player) Feed(ctx context.Context, w io.Writer) error {
	buf := make([]byte, feedChunkBytes)
	start := time.Now()
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		it := p.acquireNext()
		if it == nil {
			return ErrPlaylistEmpty
		}
		p.beginItem(*it)

		stream, err := p.open(ctx, it.Path, it.Jingle)
		if err != nil {
			p.opts.Logger.Warn("cannot open audio source; skipping", "path", it.Path, "jingle", it.Jingle, "error", err)
			p.markDone()
			continue
		}

		writeErr, readErr := p.copyPCM(ctx, w, stream, buf, start, &total)
		canceled := ctx.Err() != nil
		var waitErr error
		if writeErr == nil && readErr == nil && !canceled {
			// Pure EOF: let the decoder exit on its own so its exit status is
			// preserved, then release resources.
			waitErr = stream.Wait()
			_ = stream.Close()
		} else {
			_ = stream.Close()
			waitErr = stream.Wait()
		}

		if canceled {
			// Keep resume set: the next session replays this item.
			return ctx.Err()
		}
		if writeErr != nil {
			// Encoder died/stalled: keep resume set for the restart.
			return fmt.Errorf("write PCM to encoder: %w", writeErr)
		}
		if readErr != nil || waitErr != nil {
			err := readErr
			if err == nil {
				err = waitErr
			}
			written := p.bytesWritten.Load()
			what := "track"
			if it.Jingle {
				what = "jingle"
			}
			p.opts.Logger.Warn("audio source failed", "path", it.Path, "source", what, "bytes", written, "error", err)
			if written == 0 {
				// Unplayable file: skip it and move to the next item.
				p.markDone()
				continue
			}
		}
		p.markDone()
	}
}

// Invalidate drops cached tag lookups for the given paths (new or modified
// files reported by a rescan) so their now-playing text is refreshed.
func (p *Player) Invalidate(paths []string) {
	if p.opts.Resolver == nil {
		return
	}
	for _, path := range paths {
		p.opts.Resolver.Forget(path)
	}
}

// PrepareNowPlaying writes the now-playing text of the item that will be
// resumed before FFmpeg starts, or clears the file if nothing is resumed, so
// the restored title is in place before the first frame is encoded.
func (p *Player) PrepareNowPlaying() {
	if p.opts.NowPlaying == nil {
		return
	}
	p.mu.Lock()
	text := ""
	if p.resume != nil && !p.resume.Jingle {
		text = p.resume.Title
	}
	p.mu.Unlock()
	if err := p.opts.NowPlaying.Set(text); err != nil {
		p.opts.Logger.Warn("cannot update now_playing file", "path", p.opts.NowPlaying.Path(), "error", err)
	}
}

// EnterFallback clears current-item state when the service switches to
// fallback mode.
func (p *Player) EnterFallback() {
	p.mu.Lock()
	p.resume = nil
	p.current = nil
	p.tracksSinceJingle = 0
	p.mu.Unlock()
	p.bytesWritten.Store(0)
}

// State returns a snapshot for /status.
func (p *Player) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return State{}
	}
	cur := *p.current
	st := State{
		TrackRel:        cur.Rel,
		Title:           cur.Title,
		Source:          cur.Source,
		Jingle:          cur.Jingle,
		PositionSeconds: float64(p.bytesWritten.Load()) / float64(source.BytesPerSecond),
	}
	if cur.Jingle {
		st.TrackRel = ""
		st.Title = ""
		st.Source = ""
	}
	return st
}
