package grpc

import (
	"testing"

	"github.com/miru-project/miru-core/ent"
	entdownload "github.com/miru-project/miru-core/ent/download"
	"github.com/miru-project/miru-core/pkg/download"
	"github.com/miru-project/miru-core/proto/generate/proto"
)

// A manga/novel download is a PAGE-LIST task: the backend counts the pages it
// has fetched (`Total: len(urls)`, `p.Progrss = i + 1`). The app reads that
// counter as pages, so the media type has to survive the round trip —
// otherwise the app cannot tell a page count from a byte count and prints
// "13 / 14 B" for a chapter.
func TestMediaTypeRoundTripKeepsPageListTypes(t *testing.T) {
	cases := []struct {
		mediaType download.MediaType
		want      proto.DownloadMediaType
	}{
		{download.Hls, proto.DownloadMediaType_hls},
		{download.Mp4, proto.DownloadMediaType_mp4},
		{download.Torrent, proto.DownloadMediaType_torrent},
		{download.Magnet, proto.DownloadMediaType_magnet},
		{download.Manga, proto.DownloadMediaType_media_type_manga},
		{download.Novel, proto.DownloadMediaType_media_type_novel},
	}

	for _, tc := range cases {
		got := mediaTypeToProto(tc.mediaType)
		if got != tc.want {
			t.Errorf("mediaTypeToProto(%q) = %v, want %v", tc.mediaType, got, tc.want)
		}

		back := mediaTypeFromProto(tc.want)
		if back != tc.mediaType {
			t.Errorf("mediaTypeFromProto(%v) = %q, want %q", tc.want, back, tc.mediaType)
		}
	}
}

// The ent schema stores the media type as a string, so a persisted manga row
// has to come back as the manga enum and not as "unspecified".
func TestToProtoDownloadKeepsPersistedPageListMediaType(t *testing.T) {
	d := &ent.Download{
		MediaType: entdownload.MediaTypeManga,
		Progress:  []int{13, 14},
	}

	got := toProtoDownload(d)

	if got.MediaType != proto.DownloadMediaType_media_type_manga {
		t.Errorf("MediaType = %v, want %v", got.MediaType, proto.DownloadMediaType_media_type_manga)
	}
	if len(got.Progress) != 2 || got.Progress[0] != 13 || got.Progress[1] != 14 {
		t.Errorf("Progress = %v, want [13 14]", got.Progress)
	}
}
