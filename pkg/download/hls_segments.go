package download

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/grafov/m3u8"
	"github.com/miru-project/miru-core/pkg/network"
)

// The segment folder on disk is the truth about what an HLS task still
// needs: segment i is stored as "<i><ext>", so a missing, empty or non-media
// file is one gap to download again, wherever it sits in the list.

// segmentHeadSize is how much of a segment is read to judge its content.
const segmentHeadSize = 512

// checkSegmentContent rejects a body that is certainly not media: an empty
// one, or the HTML/JSON error page some CDNs send with status 200. The file
// name says nothing (sources serve TS as .jpg/.html/.js), and anything
// subtler is caught by the frontend, which opens every segment with FFmpeg.
func checkSegmentContent(head []byte) error {
	if len(head) == 0 {
		return errors.New("segment is empty")
	}
	text := bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")), " \t\r\n")
	if len(text) > 0 && (text[0] == '<' || text[0] == '{') {
		if len(text) > 60 {
			text = text[:60]
		}
		return errors.New("server sent a text page instead of video: " + strconv.Quote(string(text)))
	}
	return nil
}

// segmentFiles maps segment index to file path for every numbered file in dir.
func segmentFiles(dir string) map[int]string {
	files := make(map[int]string)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return files
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if i, err := strconv.Atoi(strings.TrimSuffix(name, filepath.Ext(name))); err == nil {
			files[i] = filepath.Join(dir, name)
		}
	}
	return files
}

func segmentFileOK(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, segmentHeadSize)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	return checkSegmentContent(head[:n]) == nil
}

// scanSegments splits the segments 0..total-1 into the good files, in order,
// and the indexes that have to be downloaded (again).
func scanSegments(dir string, total int) (names []string, missing []int) {
	files := segmentFiles(dir)
	names = make([]string, 0, total)
	for i := 0; i < total; i++ {
		if path, ok := files[i]; ok && segmentFileOK(path) {
			names = append(names, path)
		} else {
			missing = append(missing, i)
		}
	}
	return names, missing
}

// saveSegment writes a segment through a temporary name, so a killed app
// never leaves a half-written file that looks finished.
func saveSegment(path string, body []byte) error {
	partial := path + ".part"
	if err := network.SaveFile(partial, &body); err != nil {
		return err
	}
	return os.Rename(partial, path)
}

// clearSegments removes the numbered files of an earlier download that used
// the same folder; mixing two playlists would corrupt the video.
func clearSegments(dir string) {
	for _, path := range segmentFiles(dir) {
		if err := os.Remove(path); err != nil {
			log.Printf("failed to remove old segment %s: %v", path, err)
		}
	}
}

// playlistIDFile names the file that records which playlist a segment folder
// belongs to.
const playlistIDFile = "playlist.id"

// playlistID identifies the video behind a playlist. Hosts, file extensions
// and query strings are left out because sources change them on every visit
// (mirrors, disguised names, signed links); the query only counts when the
// paths alone do not tell the segments apart.
func playlistID(playListUrl string, playList *m3u8.MediaPlaylist) string {
	split := func(raw string) (string, string) {
		target, _ := network.ResolveProxyTarget(raw)
		u, err := url.Parse(target)
		if err != nil {
			return target, ""
		}
		return strings.TrimSuffix(u.Path, path.Ext(u.Path)), u.RawQuery
	}
	unique := make(map[string]bool)
	for _, s := range playList.Segments {
		segmentPath, _ := split(s.URI)
		unique[segmentPath] = true
	}
	withQuery := len(unique) < len(playList.Segments)

	hash := sha256.New()
	listPath, _ := split(playListUrl)
	fmt.Fprintln(hash, listPath)
	for _, s := range playList.Segments {
		segmentPath, query := split(s.URI)
		if !withQuery {
			query = ""
		}
		fmt.Fprintf(hash, "%s?%s %.3f\n", segmentPath, query, s.Duration)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// claimSegmentFolder prepares dir for a new download. Segments an earlier,
// interrupted download of the SAME playlist left there are kept, so starting
// again after a failure or an app restart fetches only the rest; anything
// else is removed.
func claimSegmentFolder(dir string, playListUrl string, playList *m3u8.MediaPlaylist) {
	id := []byte(playlistID(playListUrl, playList))
	file := filepath.Join(dir, playlistIDFile)
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, id) {
		return
	}
	clearSegments(dir)
	if err := network.SaveFile(file, &id); err != nil {
		log.Printf("failed to record the playlist of %s: %v", dir, err)
	}
}

func sortedSegmentNames(dir string) []string {
	files := segmentFiles(dir)
	indexes := make([]int, 0, len(files))
	for i := range files {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	names := make([]string, len(indexes))
	for n, i := range indexes {
		names[n] = files[i]
	}
	return names
}
