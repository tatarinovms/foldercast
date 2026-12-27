package source

import (
	"strings"
	"testing"
)

func TestEscapeFilterValue(t *testing.T) {
	// A path with all the nasty characters must be escaped at both parsing
	// levels (backslashes doubled twice).
	in := `we:ird 'd,ir [1]%x;y=z\w`
	got := EscapeFilterValue(in)
	if got == in {
		t.Fatalf("unexpected escaping: %q", got)
	}
	// ':' must survive option splitting: every ':' is preceded by at least two
	// backslashes (double escaping for both FFmpeg parsing levels).
	for i := 0; i < len(got); i++ {
		if got[i] == ':' {
			if i < 2 || got[i-1] != '\\' || got[i-2] != '\\' {
				t.Errorf("colon at %d not escaped twice: %q", i, got)
			}
		}
	}
	if got != `we\\\:ird \\\'d\\\,ir \\\[1\\\]%x\\\;y\\=z\\\\w` {
		t.Errorf("escaping changed, got %q", got)
	}
}

func TestImageVideoFilter(t *testing.T) {
	v := ImageVideo{
		Width: 1280, Height: 720, FPS: 30,
		ShowNowPlaying: true,
		NowPlayingFile: "/tmp/np.txt",
		FontFile:       "/tmp/font.ttf",
		Position:       "bottom-left",
		Margin:         40,
		FontSize:       32,
		FontColor:      "white",
	}
	f := v.Filter()
	for _, want := range []string{
		"scale=1280:720:force_original_aspect_ratio=decrease:out_range=tv",
		"pad=1280:720:(ow-iw)/2:(oh-ih)/2:color=black",
		"setsar=1",
		"fps=30",
		"format=yuv420p",
		"drawtext",
		"fontfile=/tmp/font.ttf",
		"textfile=/tmp/np.txt",
		"reload=1",
		"expansion=none",
		"fontsize=32",
		"fontcolor=white",
		"box=1",
		"boxcolor=black@0.4",
		"boxborderw=12",
		"x=40:y=h-th-40",
	} {
		if !strings.Contains(f, want) {
			t.Errorf("filter missing %q:\n%s", want, f)
		}
	}
}

func TestImageVideoNoDrawtextWhenDisabled(t *testing.T) {
	v := ImageVideo{Width: 640, Height: 360, FPS: 25, ShowNowPlaying: false, NowPlayingFile: "/tmp/np.txt", FontFile: "/tmp/f.ttf"}
	if strings.Contains(v.Filter(), "drawtext") {
		t.Errorf("drawtext present when show_now_playing=false: %s", v.Filter())
	}
	if v.DrawtextEnabled() {
		t.Error("DrawtextEnabled should be false")
	}
}

func TestImageVideoPositions(t *testing.T) {
	cases := map[string]string{
		"top-left":     "x=40:y=40",
		"top-right":    "x=w-tw-40:y=40",
		"bottom-left":  "x=40:y=h-th-40",
		"bottom-right": "x=w-tw-40:y=h-th-40",
	}
	for pos, want := range cases {
		v := ImageVideo{Width: 100, Height: 100, FPS: 10, ShowNowPlaying: true, NowPlayingFile: "/n", FontFile: "/f", Position: pos, Margin: 40, FontSize: 12, FontColor: "white"}
		if f := v.Filter(); !strings.Contains(f, want) {
			t.Errorf("%s: filter %q missing %q", pos, f, want)
		}
	}
}

func TestFallbackVideo(t *testing.T) {
	fv := FallbackVideo{Width: 1280, Height: 720, FPS: 30, FontFile: "/tmp/font.ttf"}
	if got := fv.Input(); got != "smptehdbars=size=1280x720:rate=30" {
		t.Errorf("Input = %q", got)
	}
	f := fv.Filter()
	for _, want := range []string{
		"scroll=horizontal=0.06",
		"drawtext",
		"text=NO SIGNAL",
		"text=folder-radio",
		"fontfile=/tmp/font.ttf",
		"expansion=none",
		"box=1",
		"boxcolor=black@0.55",
		"fontcolor=white",
		"x=(w-text_w)/2",
		"y=(h-text_h)/2",
	} {
		if !strings.Contains(f, want) {
			t.Errorf("fallback filter missing %q:\n%s", want, f)
		}
	}
}

func TestFallbackAudio(t *testing.T) {
	if got := FallbackAudioInput(44100); got != "sine=frequency=1000:sample_rate=44100" {
		t.Errorf("FallbackAudioInput = %q", got)
	}
	if got := FallbackAudioFilter(); got != "volume=-12dB" {
		t.Errorf("FallbackAudioFilter = %q", got)
	}
}

func TestDrawtextEscapesPathWithSpecialChars(t *testing.T) {
	d := Drawtext{
		FontFile:   `/tmp/we:ird 'd,ir/font.ttf`,
		TextFile:   `/tmp/now 'playing', [1]:x.txt`,
		Reload:     true,
		FontSize:   20,
		FontColor:  "white",
		Box:        true,
		BoxColor:   "black@0.4",
		BoxBorderW: 12,
		XExpr:      "10",
		YExpr:      "10",
	}
	s := d.String()
	// Both paths must be escaped at both parsing levels; the only unescaped
	// colons are the option separators of the drawtext filter itself.
	if !strings.Contains(s, `fontfile=/tmp/we\\\:ird \\\'d\\\,ir/font.ttf`) {
		t.Errorf("unexpected escaped fontfile in: %s", s)
	}
	if !strings.Contains(s, `textfile=/tmp/now \\\'playing\\\'\\\, \\\[1\\\]\\\:x.txt`) {
		t.Errorf("unexpected escaped textfile in: %s", s)
	}
	// Literal text with specials must be escaped too.
	d2 := Drawtext{FontFile: "/f.ttf", Text: "100%: a,b", FontSize: 10, FontColor: "white", XExpr: "0", YExpr: "0"}
	if !strings.Contains(d2.String(), "expansion=none") {
		t.Errorf("expansion=none missing: %s", d2.String())
	}
	if !strings.Contains(d2.String(), `text=100%\\\: a\\\,b`) {
		t.Errorf("literal text not escaped: %s", d2.String())
	}
}
