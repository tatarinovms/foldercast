package config

import "fmt"

// VideoTemplate layers optional local assets and playback information over
// the existing single-frame video pipeline.
type VideoTemplate struct {
	Enabled         bool   `yaml:"enabled"`
	Background      string `yaml:"background"`
	Logo            string `yaml:"logo"`
	Cover           string `yaml:"cover"`
	ShowArtist      bool   `yaml:"show_artist"`
	ShowTitle       bool   `yaml:"show_title"`
	ShowProgress    bool   `yaml:"show_progress"`
	TrackCover      bool   `yaml:"track_cover"`
	ShowProgressBar bool   `yaml:"show_progress_bar"`
}

func (v VideoTemplate) PlaybackArtwork() bool {
	return v.Enabled && (v.TrackCover || v.ShowProgressBar)
}

func (v Video) PrimaryImage() string {
	if v.Template.Enabled && v.Template.Background != "" {
		return v.Template.Background
	}
	return v.Image
}

func (v *VideoTemplate) normalize() error {
	for _, field := range []struct {
		name string
		path *string
	}{
		{"background", &v.Background}, {"logo", &v.Logo}, {"cover", &v.Cover},
	} {
		var err error
		if *field.path, err = absOrEmpty(*field.path); err != nil {
			return fmt.Errorf("video.template.%s: %w", field.name, err)
		}
	}
	return nil
}
