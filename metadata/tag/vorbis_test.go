package tag

import "testing"

func TestVorbisAlbumArtistAliases(t *testing.T) {
	cases := []struct {
		name string
		c    map[string]string
		want string
	}{
		{"canonical", map[string]string{"albumartist": "Various Artists"}, "Various Artists"},
		{"spaced", map[string]string{"album artist": "VA"}, "VA"},
		{"underscored", map[string]string{"album_artist": "VA"}, "VA"},
		{"precedence", map[string]string{"album artist": "VA", "albumartist": "Various Artists"}, "Various Artists"},
		{"missing", map[string]string{"artist": "Someone"}, ""},
	}
	for _, tc := range cases {
		m := &metadataVorbis{c: tc.c}
		if got := m.AlbumArtist(); got != tc.want {
			t.Errorf("%s: AlbumArtist() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
