package source

import (
	"fmt"
	"strconv"
	"strings"
)

// FallbackToneHz is the frequency of the fallback test tone.
const FallbackToneHz = 1000

// ServiceName is shown in the fallback screen.
const ServiceName = "folder-radio"

// EscapeFilterValue escapes an arbitrary string so it can be used as a value
// of an FFmpeg filter option inside a filtergraph (-vf/-filter_complex).
//
// FFmpeg parses filtergraphs twice: first the option value, then the whole
// filtergraph. Special characters (backslash, quotes, colon, comma, semicolon,
// brackets and '=') are escaped at the first level and the result is escaped
// again for the second level.
func EscapeFilterValue(v string) string {
	level1 := strings.NewReplacer(
		`\`, `\\`,
		`'`, `\'`,
		`:`, `\:`,
		`,`, `\,`,
		`;`, `\;`,
		`[`, `\[`,
		`]`, `\]`,
		`=`, `\=`,
	).Replace(v)
	return strings.NewReplacer(
		`\`, `\\`,
		`'`, `\'`,
		`:`, `\:`,
		`,`, `\,`,
		`;`, `\;`,
		`[`, `\[`,
		`]`, `\]`,
	).Replace(level1)
}

// Drawtext builds one FFmpeg drawtext filter. Text is taken either from a file
// (textfile + optional reload=1) or from a literal string. expansion=none is
// always set so '%' and '%{...}' in track titles are rendered literally.
type Drawtext struct {
	FontFile     string
	TextFile     string
	Text         string
	Reload       bool
	FontSize     int
	FontColor    string
	Box          bool
	BoxColor     string
	BoxBorderW   int
	XExpr, YExpr string
}

// String returns the drawtext filter description safe for a filtergraph.
func (d Drawtext) String() string {
	parts := []string{"fontfile=" + EscapeFilterValue(d.FontFile)}
	if d.TextFile != "" {
		parts = append(parts, "textfile="+EscapeFilterValue(d.TextFile))
		if d.Reload {
			parts = append(parts, "reload=1")
		}
	} else {
		parts = append(parts, "text="+EscapeFilterValue(d.Text))
	}
	parts = append(parts, "expansion=none")
	parts = append(parts, "fontsize="+strconv.Itoa(d.FontSize))
	parts = append(parts, "fontcolor="+EscapeFilterValue(d.FontColor))
	if d.Box {
		parts = append(parts, "box=1",
			"boxcolor="+EscapeFilterValue(d.BoxColor),
			"boxborderw="+strconv.Itoa(d.BoxBorderW))
	}
	parts = append(parts, "x="+d.XExpr, "y="+d.YExpr)
	return "drawtext=" + strings.Join(parts, ":")
}

// ImageVideo describes the normal-mode video source: a static image looped
// forever, scaled/padded to the target frame and optionally overlaid with the
// now-playing text read from a file.
type ImageVideo struct {
	Width, Height, FPS int
	ShowNowPlaying     bool
	NowPlayingFile     string
	FontFile           string
	Position           string
	Margin             int
	FontSize           int
	FontColor          string
	Template           TemplateText
}

// TemplateText holds private, atomically replaced text files. Values are
// never interpolated into the graph itself.
type TemplateText struct {
	Artist, Title, Progress string
	ProgressBar             bool
}

// DrawtextEnabled reports whether the now-playing drawtext filter is included.
func (v ImageVideo) DrawtextEnabled() bool {
	return v.ShowNowPlaying && v.NowPlayingFile != "" && v.FontFile != ""
}

// Filter returns the -vf filtergraph for the image source.
func (v ImageVideo) Filter() string {
	filters := []string{
		// out_range=tv converts full-range JPEG (yuvj420p) sources to standard
		// limited-range yuv420p, as required for RTMP/H.264 delivery.
		fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:out_range=tv", v.Width, v.Height),
		fmt.Sprintf("pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black", v.Width, v.Height),
		"setsar=1",
		fmt.Sprintf("fps=%d", v.FPS),
		"format=yuv420p",
	}
	barGap := 0
	if v.Template.ProgressBar {
		barGap = max(2, v.Height/30) + max(1, min(v.Width, v.Height)/20)
	}
	if v.DrawtextEnabled() && v.Template.Artist == "" && v.Template.Title == "" {
		x, y := positionExpr(v.Position, v.Margin)
		if barGap > 0 && strings.HasPrefix(y, "h-th-") {
			y += "-" + strconv.Itoa(barGap+12)
		}
		filters = append(filters, Drawtext{
			FontFile:   v.FontFile,
			TextFile:   v.NowPlayingFile,
			Reload:     true,
			FontSize:   v.FontSize,
			FontColor:  v.FontColor,
			Box:        true,
			BoxColor:   "black@0.4",
			BoxBorderW: 12,
			XExpr:      x,
			YExpr:      y,
		}.String())
	}
	if v.FontFile != "" {
		margin := max(1, min(v.Width, v.Height)/20)
		font := max(1, min(v.FontSize, v.Height/10))
		line := func(file string, x, y string) {
			if file != "" {
				filters = append(filters, Drawtext{
					FontFile: v.FontFile, TextFile: file, Reload: true, FontSize: font,
					FontColor: v.FontColor, Box: true, BoxColor: "black@0.55",
					BoxBorderW: max(1, font/6), XExpr: x, YExpr: y,
				}.String())
			}
		}
		titleY := fmt.Sprintf("h-%d", font+margin+barGap)
		artistY := titleY
		if v.Template.Title != "" {
			artistY = fmt.Sprintf("h-%d", 2*font+2*margin+barGap)
		}
		line(v.Template.Artist, strconv.Itoa(margin), artistY)
		line(v.Template.Title, strconv.Itoa(margin), titleY)
		line(v.Template.Progress, "(w-tw)/2", strconv.Itoa(margin))
	}
	return strings.Join(filters, ",")
}

func positionExpr(pos string, margin int) (x, y string) {
	m := strconv.Itoa(margin)
	switch pos {
	case "top-left":
		return m, m
	case "top-right":
		return "w-tw-" + m, m
	case "bottom-right":
		return "w-tw-" + m, "h-th-" + m
	default: // bottom-left
		return m, "h-th-" + m
	}
}

// FallbackVideo describes the fallback-mode video source: SMPTE color bars with
// a visible animation (horizontal scroll), a "NO SIGNAL" label and the service
// name.
type FallbackVideo struct {
	Width, Height, FPS int
	FontFile           string
}

// Input returns the lavfi input description (the -i argument).
func (f FallbackVideo) Input() string {
	return fmt.Sprintf("smptehdbars=size=%dx%d:rate=%d", f.Width, f.Height, f.FPS)
}

// Filter returns the -vf filtergraph for the fallback source.
func (f FallbackVideo) Filter() string {
	big := f.Height / 10
	if big < 16 {
		big = 16
	}
	small := f.Height / 27
	if small < 12 {
		small = 12
	}
	margin := f.Height / 20
	if margin < 8 {
		margin = 8
	}
	return strings.Join([]string{
		// Scrolling the bars produces a clearly visible animation without any
		// per-pixel expression evaluation (cheap on weak SBCs).
		"scroll=horizontal=0.06",
		Drawtext{
			FontFile:   f.FontFile,
			Text:       "NO SIGNAL",
			FontSize:   big,
			FontColor:  "white",
			Box:        true,
			BoxColor:   "black@0.55",
			BoxBorderW: big / 4,
			XExpr:      "(w-text_w)/2",
			YExpr:      "(h-text_h)/2",
		}.String(),
		Drawtext{
			FontFile:  f.FontFile,
			Text:      ServiceName,
			FontSize:  small,
			FontColor: "white",
			XExpr:     "(w-text_w)/2",
			YExpr:     fmt.Sprintf("h-th-%d", margin),
		}.String(),
	}, ",")
}

// FallbackAudioInput returns the lavfi sine input description for fallback mode.
func FallbackAudioInput(sampleRate int) string {
	return fmt.Sprintf("sine=frequency=%d:sample_rate=%d", FallbackToneHz, sampleRate)
}

// FallbackAudioFilter returns the audio filter for the fallback tone (-12 dB).
func FallbackAudioFilter() string {
	return "volume=-12dB"
}
