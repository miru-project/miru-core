package network

import (
	"strings"
	"sync"
)

// maxStoredPlaylists bounds the store; a mirror supplies a handful of
// playlists, so this covers many recently opened videos.
const maxStoredPlaylists = 256

// playlists holds the HLS playlists supplied by extensions, keyed by absolute
// URL. The oldest are dropped first.
var playlists = struct {
	sync.Mutex
	text  map[string]string
	order []string
}{text: map[string]string{}}

// StorePlaylists makes the proxy answer requests for the given URLs with the
// given playlist text instead of fetching them. Text that is not an HLS
// playlist is ignored.
func StorePlaylists(byURL map[string]string) {
	playlists.Lock()
	defer playlists.Unlock()
	for u, text := range byURL {
		if !strings.HasPrefix(text, "#EXTM3U") {
			continue
		}
		if _, known := playlists.text[u]; !known {
			playlists.order = append(playlists.order, u)
		}
		playlists.text[u] = text
	}
	for len(playlists.order) > maxStoredPlaylists {
		delete(playlists.text, playlists.order[0])
		playlists.order = playlists.order[1:]
	}
}

func storedPlaylist(u string) (string, bool) {
	playlists.Lock()
	defer playlists.Unlock()
	text, ok := playlists.text[u]
	return text, ok
}
