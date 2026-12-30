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
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"folder-radio/internal/config"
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
	FFmpeg                      string
	Jingle                      string
	JingleEveryN                int
	NowPlaying                  *nowplaying.Writer // optional operator-facing file
	Overlay                     *nowplaying.Writer // optional private drawtext input
	ArtistOverlay, TitleOverlay *nowplaying.Writer // optional template lines
	Resolver                    *nowplaying.Resolver
	Logger                      *slog.Logger
	Opener                      OpenerFunc
	Redact                      func(string) string // optional sanitizer for decoder diagnostics
	StateFile                   string
	FallbackFile                string
	Processing                  config.Processing
	Programming                 Programming
	Now                         func() time.Time // optional civil clock; PCM pacing uses monotonic time
	Intn                        func(int) int    // optional RNG with math/rand.Intn semantics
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
	Path                        string
	Rel                         string
	Jingle                      bool
	Title                       string
	Source                      string
	Artist                      string // normalized, hashed repeat-guard identity
	DisplayArtist, DisplayTitle string
	savedItem
}

// Playlist supplies immutable snapshots; rescans publish new snapshots without
// reaching into playback state.
type Playlist interface {
	Snapshot() []library.Track
}

// Player is safe for concurrent use: Feed/Prepare/EnterFallback run in the
// streaming goroutine while State is read by the HTTP handler.
type Player struct {
	lib      Playlist
	opts     Options
	loudness *loudnessCache

	mu                sync.Mutex
	cursor            int    // v1 index fallback if neither slot remains
	last, next        string // stable slot IDs; used to migrate a v1 checkpoint
	migrateAnchors    bool
	tracksSinceJingle int
	rotation          rotationState
	pool              trackPool // disposable index of the immutable snapshot
	previewPool       trackPool
	operatorSnapshot  []library.Track
	operatorCatalog   map[string]library.Track
	jingles           jingleState
	history           []HistoryEntry
	resume            *savedItem // staged atomically with the queue advance
	current           *item      // item visible in /status, nil during fallback
	itemCancel        context.CancelCauseFunc
	videoAttempt      uint64 // changes on every decoder attempt, even for the same file
	operatorQueue     []string

	checkpointMu sync.Mutex
	saved        []byte // last successful checkpoint payload
}

// New creates a Player.
func New(lib Playlist, opts Options) *Player {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	p := &Player{lib: lib, opts: opts}
	p.withDefaults()
	if opts.Processing.NormalizeLUFS != 0 {
		p.loudness = newLoudnessCache()
	}
	if opts.StateFile != "" {
		c, err := loadCheckpoint(opts.StateFile)
		if err == nil {
			p.cursor, p.last, p.next = c.Cursor, c.Last, c.Next
			p.tracksSinceJingle, p.resume = c.Jingles, c.Current
			p.migrateAnchors = c.Rotation.Program == "" && (c.Last != "" || c.Next != "" || c.Cursor != 0)
			p.rotation, p.jingles, p.history, p.operatorQueue = c.Rotation, c.JingleState, c.History, c.OperatorQueue
		} else if !errors.Is(err, os.ErrNotExist) {
			opts.Logger.Warn("cannot restore player checkpoint; starting fresh", "error", p.redactError(err))
		}
	}
	return p
}

// acquireNext returns the next item to play, or nil if the playlist is empty.
func (p *Player) acquireNext() *item {
	p.mu.Lock()
	defer p.mu.Unlock()

	snap := p.lib.Snapshot()
	if len(snap) == 0 {
		return nil
	}
	if p.resume != nil {
		if it := p.resumeItemLocked(snap); it != nil {
			return it
		}
		p.resume = nil
	}
	it := p.takeOperatorLocked(snap)
	if it == nil {
		now := p.opts.Now()
		mode, folders := p.programAt(now)
		pool := p.selectPoolLocked(snap, mode, folders, false)
		if len(pool.ordered) == 0 {
			return nil
		}
		it = p.nextJingleLocked(now)
		if it == nil {
			it = p.takeTrackLocked(pool, mode)
		}
	}
	if !it.Jingle && p.tracksSinceJingle < math.MaxInt {
		p.tracksSinceJingle++ // preserve the legacy selection cadence
	}
	if it.File != "" {
		saved := it.savedItem
		p.resume = &saved
	}
	return it
}

func newItem(path, rel string, jingle bool) *item {
	it := &item{Path: path, Rel: rel, Jingle: jingle, savedItem: savedItem{Slot: digest(path), Jingle: jingle}}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		it.File = fileID(it.Slot, st)
	}
	return it
}

func (p *Player) resumeItemLocked(snap []library.Track) *item {
	it := p.resume
	if it == nil || len(snap) == 0 {
		return nil
	}
	var candidate *item
	if it.Jingle {
		candidate = p.resumeJingleLocked(it.Slot)
	} else {
		for _, t := range snap {
			if digest(t.Path) == it.Slot {
				candidate = newItem(t.Path, t.Rel, false)
				candidate.Artist = artistID(t)
				break
			}
		}
	}
	if candidate == nil || candidate.File != it.File {
		return nil
	}
	candidate.Frames = it.Frames
	return candidate
}

func (p *Player) resolveTitle(it *item) {
	if it.Jingle {
		return
	}
	if p.opts.Resolver != nil {
		res := p.opts.Resolver.Resolve(it.Path)
		it.Title, it.Source = res.Text, res.Source
		it.DisplayArtist, it.DisplayTitle = res.Artist, res.Title
	} else {
		base := filepath.Base(it.Path)
		it.Title, it.Source = strings.TrimSuffix(base, filepath.Ext(base)), "filename"
		it.DisplayTitle = it.Title
	}
	if p.opts.Redact != nil {
		it.Title = p.opts.Redact(it.Title)
		it.DisplayArtist = p.opts.Redact(it.DisplayArtist)
		it.DisplayTitle = p.opts.Redact(it.DisplayTitle)
	}
}

func (p *Player) updateNowPlaying(it item) {
	text := ""
	if !it.Jingle {
		text = it.Title
	}
	for _, line := range []struct {
		w    *nowplaying.Writer
		text string
	}{
		{p.opts.Overlay, text}, {p.opts.NowPlaying, text},
		{p.opts.ArtistOverlay, limitTemplateLine(it.DisplayArtist)}, {p.opts.TitleOverlay, limitTemplateLine(it.DisplayTitle)},
	} {
		if err := line.w.Set(line.text); err != nil {
			p.opts.Logger.Warn("cannot update now_playing file", "path", line.w.Path(), "error", err)
		}
	}
}

func limitTemplateLine(text string) string {
	n := 0
	for offset := range text {
		if n == 96 {
			return text[:offset] + "…"
		}
		n++
	}
	return text
}

func (p *Player) beginItem(it item, announce bool, cancel ...context.CancelCauseFunc) {
	p.mu.Lock()
	p.current = &it
	p.videoAttempt++
	if len(cancel) > 0 {
		p.itemCancel = cancel[0]
	}
	p.mu.Unlock()
	if announce {
		p.announceItem(it)
	}
}

func (p *Player) announceItem(it item) {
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
	p.itemCancel = nil
	p.mu.Unlock()
}

func (p *Player) open(ctx context.Context, it *item) (source.Stream, float64, error) {
	if p.opts.Opener != nil {
		s, err := p.opts.Opener(ctx, it.Path, it.Jingle)
		if err == nil && it.Frames > 0 {
			_, err = io.CopyN(io.Discard, s, it.Frames*source.BytesPerFrame)
			if err != nil {
				_ = s.Close()
				_ = s.Wait()
			}
		}
		return s, 0, err
	}
	f, err := source.OpenLocalMedia(it.Path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || it.File != fileID(it.Slot, st) {
		return nil, 0, errors.New("audio file changed before decoding")
	}
	stream, err := source.OpenPCM(ctx, p.opts.FFmpeg, f, it.Frames, false)
	var gainDB float64
	if err == nil && p.loudness != nil {
		gainDB = p.loudness.gainDB(it, p.opts.Processing.NormalizeLUFS)
	}
	return stream, gainDB, err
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
func (p *Player) copyPCM(ctx context.Context, dst io.Writer, src io.Reader, buf []byte, pace *pacer, firstWrite func(), available func() bool, effects *pcmEffects) (frames int64, writeErr, readErr error) {
	for {
		if err := ctx.Err(); err != nil {
			return frames, nil, err
		}
		if available != nil && !available() {
			return frames, nil, errPaused
		}
		var n int
		var rerr error
		if effects == nil {
			n, rerr = readPCM(src, buf)
		} else {
			n, rerr = effects.read(src, buf)
		}
		// Don't flush read-ahead or count it as played on interruption.
		if err := ctx.Err(); err != nil {
			return frames, nil, err
		}
		if available != nil && !available() {
			return frames, nil, errPaused
		}
		if n > 0 {
			wrote, werr := writePCM(dst, buf[:n])
			written := int64(wrote / source.BytesPerFrame)
			frames += written
			p.mu.Lock()
			if written > 0 && p.current.Frames == 0 && !p.current.Jingle {
				p.history = appendHistory(p.history, HistoryEntry{Track: p.current.Slot, Artist: p.current.Artist, At: p.opts.Now().UTC()})
			}
			p.current.Frames += written
			if p.resume != nil {
				if p.current.Frames > maxPositionFrames {
					p.resume = nil // keep queue anchors rather than seek to a stale position
				} else {
					p.resume.Frames = p.current.Frames
				}
			}
			p.mu.Unlock()
			if werr != nil {
				return frames, werr, nil
			}
			if firstWrite != nil {
				firstWrite()
				firstWrite = nil
			}
			if err := pace.wait(ctx, n); err != nil {
				return frames, nil, err
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return frames, nil, nil
			}
			return frames, nil, rerr
		}
	}
}

func readPCM(r io.Reader, buf []byte) (int, error) {
	n, err := io.ReadFull(r, buf)
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	return n - n%source.BytesPerFrame, err
}

func writePCM(w io.Writer, pcm []byte) (int, error) {
	n, err := w.Write(pcm)
	if n != len(pcm) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}

// Feed streams playlist PCM until cancellation, an empty library, or an
// encoder write error. Interrupted items resume at their last written frame.
func (p *Player) Feed(ctx context.Context, w io.Writer) error {
	return p.feed(ctx, w, nil, nil)
}

// FeedContinuous keeps PCM flowing with a looped local clip or silence when
// playlist playback is not possible. available can temporarily pause the
// playlist (e.g. unavailable artwork); it is checked between PCM chunks.
func (p *Player) FeedContinuous(ctx context.Context, w io.Writer, available func() bool, onFallback func(bool)) error {
	if onFallback == nil {
		onFallback = func(bool) {}
	}
	return p.feed(ctx, w, available, onFallback)
}

var errPaused = errors.New("playlist paused")

type pacer struct {
	start time.Time
	total int64
}

func (p *pacer) wait(ctx context.Context, n int) error {
	p.total += int64(n)
	due := time.Duration(float64(p.total) * float64(time.Second) / float64(source.BytesPerSecond))
	wait := time.Until(p.start.Add(due))
	if wait <= 0 {
		// Don't accumulate an unbounded catch-up burst after a blocked write
		// or slow source open. Keep the same PCM format and byte timeline.
		p.start, p.total = time.Now(), 0
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *Player) feed(ctx context.Context, w io.Writer, available func() bool, onFallback func(bool)) error {
	buf := make([]byte, feedChunkBytes)
	var silence [feedChunkBytes]byte
	pace := pacer{start: time.Now()}
	fallback, reported := false, false
	var clip fallbackClip
	defer clip.stop()
	var failed int
	var retryAt time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var it *item
		if (available == nil || available()) && !time.Now().Before(retryAt) {
			it = p.acquireNext()
		}
		if it == nil {
			if onFallback == nil {
				return ErrPlaylistEmpty
			}
			if !fallback {
				p.EnterFallback()
				fallback, reported = true, true
				onFallback(true)
				clip.start(ctx, p)
			}
			pcm := silence[:]
			select {
			case chunk := <-clip.chunks:
				pcm = chunk
			default:
			}
			if _, err := writePCM(w, pcm); err != nil {
				return fmt.Errorf("write fallback PCM to encoder: %w", err)
			}
			if err := pace.wait(ctx, len(pcm)); err != nil {
				return err
			}
			continue
		}
		p.resolveTitle(it)
		itemCtx, cancelItem := context.WithCancelCause(ctx)
		p.beginItem(*it, !fallback, cancelItem)

		stream, gainDB, err := p.open(itemCtx, it)
		if err != nil {
			cause := p.finishAttempt(itemCtx, cancelItem)
			if cause == errOperatorSkip {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.opts.Logger.Warn("cannot open audio source; skipping", "path", it.Path, "jingle", it.Jingle, "error", p.redactError(err))
			p.markDone()
			failed, retryAt = p.recordFailure(failed, onFallback != nil)
			continue
		}
		var firstWrite func()
		if onFallback != nil && (fallback || !reported) {
			firstWrite = func() {
				clip.stop()
				if fallback {
					p.announceItem(*it)
				}
				fallback, reported = false, true
				onFallback(false)
			}
		}
		effects := newPCMEffects(p.opts.Processing, gainDB)
		frames, writeErr, readErr := p.copyPCM(itemCtx, w, stream, buf, &pace, firstWrite, available, effects)
		canceled := itemCtx.Err() != nil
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

		cause := p.finishAttempt(itemCtx, cancelItem)
		if ctx.Err() != nil {
			// Keep the item and its last fully written frame unless explicitly skipped.
			return ctx.Err()
		}
		if writeErr != nil {
			// Encoder died/stalled: keep resume set for the restart.
			return fmt.Errorf("write PCM to encoder: %w", writeErr)
		}
		if cause == errOperatorSkip {
			continue
		}
		if errors.Is(readErr, errPaused) {
			if fallback {
				p.EnterFallback()
			}
			continue // retain queue position while artwork is unavailable
		}
		if readErr != nil || waitErr != nil {
			err := readErr
			if err == nil {
				err = waitErr
			}
			what := "track"
			if it.Jingle {
				what = "jingle"
			}
			p.opts.Logger.Warn("audio source failed", "path", it.Path, "source", what, "frames", frames, "error", p.redactError(err))
		}
		if frames == 0 && it.Frames == 0 {
			failed, retryAt = p.recordFailure(failed, onFallback != nil)
		} else {
			failed = 0
		}
		p.markDone()
	}
}

func (p *Player) recordFailure(failed int, continuous bool) (int, time.Time) {
	if continuous && failed+1 >= max(1, len(p.pool.ordered)) {
		// Even with a nonempty snapshot all decoders can fail (e.g. a
		// removed mount or no ffprobe). Pace retries with fallback PCM.
		return 0, time.Now().Add(time.Second)
	}
	return failed + 1, time.Time{}
}

func (p *Player) redactError(err error) string {
	if p.opts.Redact != nil {
		return p.opts.Redact(err.Error())
	}
	return err.Error()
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
	if p.opts.NowPlaying == nil && p.opts.Overlay == nil && p.opts.ArtistOverlay == nil && p.opts.TitleOverlay == nil {
		return
	}
	p.mu.Lock()
	it := p.resumeItemLocked(p.lib.Snapshot())
	p.mu.Unlock()
	if it == nil {
		it = &item{}
	} else {
		p.resolveTitle(it)
	}
	p.updateNowPlaying(*it)
}

// EnterFallback clears visible state but keeps the interrupted item and queue.
// Only the playback owner calls this, never the status or checkpoint workers.
func (p *Player) EnterFallback() {
	p.mu.Lock()
	p.current = nil
	p.itemCancel = nil
	p.mu.Unlock()
	p.updateNowPlaying(item{})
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
		PositionSeconds: float64(cur.Frames) / source.SampleRate,
	}
	if cur.Jingle {
		st.TrackRel = ""
		st.Title = ""
		st.Source = ""
	}
	return st
}
