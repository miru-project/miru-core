package grpc

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/pkg/download"
	errorhandle "github.com/miru-project/miru-core/pkg/errorHandle"
	"github.com/miru-project/miru-core/pkg/event"
	"github.com/miru-project/miru-core/pkg/extension/golang"
	"github.com/miru-project/miru-core/pkg/extension/js"
	"github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/torrent"
	"github.com/miru-project/miru-core/proto/generate/proto"
	"github.com/miru-project/miru-core/router/handler"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	pb "google.golang.org/protobuf/proto"
)

type MiruCoreServer struct {
	proto.UnimplementedMiruCoreServiceServer
	proto.UnimplementedAppSettingServiceServer
	proto.UnimplementedExtensionServiceServer
	proto.UnimplementedRepoServiceServer
	proto.UnimplementedDownloadServiceServer
	proto.UnimplementedDbServiceServer
	proto.UnimplementedNetworkServiceServer
	proto.UnimplementedEventServiceServer
}

var (
	helloCache      *proto.HelloMiruResponse
	helloCacheMutex sync.RWMutex
	helloCacheTime  time.Time
	helloCacheTTL   = 5 * time.Second
)

func invalidateHelloCache() {
	helloCacheMutex.Lock()
	helloCache = nil
	helloCacheMutex.Unlock()
}

func (s *MiruCoreServer) HelloMiru(ctx context.Context, req *proto.HelloMiruRequest) (*proto.HelloMiruResponse, error) {
	helloCacheMutex.RLock()
	cached := helloCache
	if cached != nil && time.Since(helloCacheTime) < helloCacheTTL {
		helloCacheMutex.RUnlock()
		b, _ := pb.Marshal(cached)
		out := &proto.HelloMiruResponse{}
		pb.Unmarshal(b, out)
		return out, nil
	}
	helloCacheMutex.RUnlock()

	res, err := handler.HelloMiru()
	if err != nil {
		return nil, err
	}

	data := res.Data.(map[string]any)
	extMeta := data["extensionMeta"].([]*js.Ext)
	downloadStatus := data["downloadStatus"].(map[int]*download.Progress)

	protoExtMeta := toProtoExtensionMeta(extMeta)

	protoDownloadStatus := make(map[int32]*proto.DownloadProgress)
	for id, p := range downloadStatus {
		protoDownloadStatus[int32(id)] = toProtoDownloadProgress(p)
	}

	history := data["history"].([]*ent.History)
	protoHistory := make([]*proto.History, len(history))
	for i, h := range history {
		protoHistory[i] = toProtoHistory(h)
	}

	torrentStats := torrent.TorrentStatus()
	resp := &proto.HelloMiruResponse{
		ExtensionMeta:  protoExtMeta,
		DownloadStatus: protoDownloadStatus,
		History:        protoHistory,
		Torrent: &proto.TorrentStats{
			TotalDown: torrentStats.ConnStats.BytesReadData.Int64(),
			TotalUp:   torrentStats.ConnStats.BytesWrittenData.Int64(),
		},
	}

	if resp.Torrent == nil {
		resp.Torrent = &proto.TorrentStats{}
	}

	helloCacheMutex.Lock()
	helloCache = resp
	helloCacheTime = time.Now()
	helloCacheMutex.Unlock()

	return resp, nil
}

func StartServer() {
	// Resolve the gRPC port defensively. An empty/invalid "gRPCPort" value
	// makes strconv.Atoi return 0, and net.Listen on port 0 asks the OS for a
	// random ephemeral port (e.g. 44458) that the Flutter client can't predict.
	// Fall back to the documented default (HTTP port + 1) so both sides agree.
	grpcPort, err := strconv.Atoi(config.Global.GRPCPort)
	if err != nil || grpcPort <= 0 {
		previous := config.Global.GRPCPort
		if httpPort, e := strconv.Atoi(config.Global.Port); e == nil && httpPort > 0 {
			grpcPort = httpPort + 1
		} else {
			grpcPort = 3001
		}
		logger.Printf("invalid gRPCPort %q, defaulting to %d", previous, grpcPort)
		config.Global.GRPCPort = strconv.Itoa(grpcPort)
	}

	event.SetHelloCacheInvalidator(invalidateHelloCache)

	s := grpc.NewServer(
		grpc.ChainUnaryInterceptor(statusUnaryInterceptor),
		grpc.ChainStreamInterceptor(statusStreamInterceptor),
	)
	srv := &MiruCoreServer{}
	proto.RegisterMiruCoreServiceServer(s, srv)
	proto.RegisterAppSettingServiceServer(s, srv)
	proto.RegisterExtensionServiceServer(s, srv)
	proto.RegisterRepoServiceServer(s, srv)
	proto.RegisterDownloadServiceServer(s, srv)
	proto.RegisterDbServiceServer(s, srv)
	proto.RegisterNetworkServiceServer(s, srv)
	proto.RegisterEventServiceServer(s, srv)
	reflection.Register(s)

	// Initialize callbacks for real-time events
	download.OnStatusUpdate = func(status map[int]*download.Progress) {
		event.SendDownloadUpdate(status)
	}
	// Both runtimes must publish the SAME merged list that the initial
	// HelloMiru snapshot uses. Publishing the JS cache alone meant every
	// JS-side cache mutation — install, hot reload, lazy load on first use, or
	// even an extension merely reporting an error — pushed a JS-only snapshot,
	// and the frontend replaces its whole list on receipt. That wiped every
	// Go/Scriggo extension out of the UI until the app was restarted.
	wireExtensionUpdateCallbacks()

	// One server, every configured transport. The address selects the primary
	// endpoint (TCP, a UDS path, or "@name" for the abstract namespace); TCP on
	// the configured port ALWAYS also listens so a UDS client that fails to
	// connect — a vendor kernel without abstract sockets, a sandbox denying
	// them, a stale socket file — can fall back to localhost without a
	// restart. Serve blocks on the primary listener; the fallback runs in a
	// goroutine with the same server so either transport reaches every RPC.
	t := ResolveTransport()
	endpoint, err := t.GRPCEndpoint()
	if err != nil {
		logger.Printf("gRPC endpoint: %v — falling back to TCP", err)
		endpoint = "127.0.0.1:" + config.Global.GRPCPort
		t = Transport{kind: TransportTCP, base: "127.0.0.1"}
	}
	lis, err := t.Listen(endpoint)
	if err != nil {
		logger.Printf("failed to listen for gRPC on %s: %v", endpoint, err)
		return
	}

	if t.kind != TransportTCP {
		tcpLis, tcpErr := net.Listen("tcp", "127.0.0.1:"+config.Global.GRPCPort)
		if tcpErr != nil {
			logger.Printf("gRPC TCP fallback unavailable: %v", tcpErr)
		} else {
			go func() {
				defer errorhandle.RecoverLog("grpc.fallback-serve")
				logger.Printf("gRPC TCP fallback listening at %v", tcpLis.Addr())
				_ = s.Serve(tcpLis)
			}()
		}
	}

	logger.Printf("gRPC server listening at %s (%s)", t.String(), Name(t.kind))
	if err := s.Serve(lis); err != nil {
		errorhandle.PanicF("failed to serve gRPC: %v", err)
	}
}

// Helpers

// wireExtensionUpdateCallbacks points both runtimes' change notifications at
// the merged snapshot publisher. Extracted from StartGRPCServer (which blocks
// on Serve) so tests can exercise the real wiring instead of a copy of it.
func wireExtensionUpdateCallbacks() {
	js.OnExtensionUpdate = func([]*js.ExtApi) { publishExtensionSnapshot() }
	golang.OnExtensionUpdate = publishExtensionSnapshot
}

// publishExtensionSnapshot sends the merged Go + JS extension list to every
// event subscriber. Both runtimes' update callbacks route through here, so a
// change on one side can never publish a runtime-local list that makes the
// frontend drop the other side's extensions.
func publishExtensionSnapshot() {
	event.SendExtensionUpdate(handler.BuildExtensionMeta())
}

// toProtoExtensionMeta converts the merged Go + JS extension snapshot into its
// wire form.
//
// Both HelloMiru (the initial snapshot) and the ExtensionUpdate event publish
// through this one function. They previously each carried their own copy of
// the field mapping, which let the event path keep reading the JS-only cache
// while the snapshot had already moved to the merged list — the divergence that
// made Go extensions disappear from the UI.
func toProtoExtensionMeta(exts []*js.Ext) []*proto.ExtensionMeta {
	protoExtMeta := make([]*proto.ExtensionMeta, len(exts))
	for i, e := range exts {
		protoExtMeta[i] = &proto.ExtensionMeta{
			Name:        sanitizeUTF8(e.Name),
			Version:     sanitizeUTF8(e.Version),
			Author:      sanitizeUTF8(e.Author),
			License:     sanitizeUTF8(e.License),
			Lang:        sanitizeUTF8(e.Lang),
			Icon:        sanitizeUTF8(e.Icon),
			Package:     sanitizeUTF8(e.Pkg),
			WebSite:     sanitizeUTF8(e.Website),
			Description: sanitizeUTF8(e.Description),
			Tags:        sanitizeTags(e.Tags),
			Api:         sanitizeUTF8(e.ApiVersion),
			Error:       sanitizeUTF8(e.Error),
			Type:        sanitizeUTF8(string(e.WatchType)),
			Nsfw:        e.Nsfw,
		}
	}
	return protoExtMeta
}

func safeSprint(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(*string); ok {
		if s == nil {
			return ""
		}
		return *s
	}
	return fmt.Sprint(v)
}

func toProtoDownloadProgress(p *download.Progress) *proto.DownloadProgress {
	names := []string{}
	if p.Names != nil {
		names = sanitizeNames(*p.Names)
	}
	url := ""
	if len(p.URL) > 0 {
		url = p.URL[0]
	}
	return &proto.DownloadProgress{
		Progress:           int32(p.Progrss),
		Names:              names,
		Total:              int32(p.Total),
		Status:             download.StatusToProto(p.Status),
		MediaType:          mediaTypeToProto(p.MediaType),
		Category:           categoryToProto(p.Category),
		CurrentDownloading: sanitizeUTF8(p.CurrentDownloading),
		TaskId:             int32(p.TaskID),
		Title:              sanitizeUTF8(p.Title),
		Package:            sanitizeUTF8(p.Package),
		Key:                sanitizeUTF8(p.Key),
		Priority:           int32(p.Priority),
		Url:                sanitizeUTF8(url),
		Error:              sanitizeUTF8(p.Error),
		DetailUrl:          sanitizeUTF8(p.DetailUrl),
	}
}

// toProtoDownload maps a persisted download row onto its wire form.
//
// This replaces three hand-rolled copies of the same struct literal in the
// download RPCs. They had drifted: none of them carried Category, so every
// history row arrived as `unspecified` and the mobile Video/Manga/Novel tabs
// could never match a completed download; nor did they carry DetailUrl, which
// the finished-download "open source" action needs to navigate back.
func toProtoDownload(d *ent.Download) *proto.Download {
	progress := make([]int32, len(d.Progress))
	for i, v := range d.Progress {
		progress[i] = int32(v)
	}

	return &proto.Download{
		Id:        int32(d.ID),
		Url:       d.URL,
		Headers:   d.Headers,
		Package:   d.Package,
		Progress:  progress,
		Key:       d.Key,
		Title:     d.Title,
		MediaType: mediaTypeToProto(download.MediaType(d.MediaType)),
		Status:    download.StatusToProto(download.Status(d.Status)),
		SavePath:  d.SavePath,
		Date:      d.Date.Format(time.RFC3339),
		Priority:  int32(d.Priority),
		Category:  categoryToProto(download.Category(d.Category)),
		DetailUrl: d.DetailUrl,
	}
}

// categoryToProto converts the persisted content-category string (the ent enum
// value: unspecified / video / manga / novel) into the proto DownloadCategory
// enum. The enum value NAMES are identical between the ent column and the proto
// definition, so this is a direct lookup with no semantic remapping; unknown
// values fall back to unspecified.
func categoryToProto(category download.Category) proto.DownloadCategory {
	if v, ok := proto.DownloadCategory_value[string(category)]; ok {
		return proto.DownloadCategory(v)
	}
	return proto.DownloadCategory_unspecified
}

// mediaTypeToProto converts the internal download media type (in-memory value /
// the ent enum column string) into the proto DownloadMediaType enum. Similar to
// [categoryToProto], the value names are aligned (hls / mp4 / torrent / magnet /
// manga / novel), so this is a direct mapping; any unknown value falls back to
// unspecified.
//
// The page-list types (manga / novel) MUST be mapped: their progress counter
// is a PAGE count (the downloader sets `Total: len(urls)`), so the app needs
// the media type to know that "13 / 14" means pages and not bytes. Dropping
// them to unspecified left the app printing a page count as a byte figure.
func mediaTypeToProto(mt download.MediaType) proto.DownloadMediaType {
	switch mt {
	case download.Hls:
		return proto.DownloadMediaType_hls
	case download.Mp4:
		return proto.DownloadMediaType_mp4
	case download.Torrent:
		return proto.DownloadMediaType_torrent
	case download.Magnet:
		return proto.DownloadMediaType_magnet
	case download.Manga:
		return proto.DownloadMediaType_media_type_manga
	case download.Novel:
		return proto.DownloadMediaType_media_type_novel
	default:
		return proto.DownloadMediaType_media_type_unspecified
	}
}

// mediaTypeFromProto converts a proto DownloadMediaType back into the internal
// download media type. Unspecified (or unknown) values return the empty string so
// the backend falls back to inferring the type from the URL.
func mediaTypeFromProto(mt proto.DownloadMediaType) download.MediaType {
	switch mt {
	case proto.DownloadMediaType_hls:
		return download.Hls
	case proto.DownloadMediaType_mp4:
		return download.Mp4
	case proto.DownloadMediaType_torrent:
		return download.Torrent
	case proto.DownloadMediaType_magnet:
		return download.Magnet
	case proto.DownloadMediaType_media_type_manga:
		return download.MediaType("manga")
	case proto.DownloadMediaType_media_type_novel:
		return download.MediaType("novel")
	default:
		return ""
	}
}

func toProtoFavorite(f *ent.Favorite) *proto.Favorite {
	if f == nil {
		return &proto.Favorite{}
	}
	return &proto.Favorite{
		Id:      int32(f.ID),
		Package: f.Package,
		Url:     f.URL,
		Type:    f.Type,
		Title:   f.Title,
		Cover: func() string {
			if f.Cover != nil {
				return *f.Cover
			}
			return ""
		}(),
		Date: f.Date.Format(time.RFC3339),
	}
}

func toProtoFavoriteGroup(g *ent.FavoriteGroup) *proto.FavoriteGroup {
	if g == nil {
		return &proto.FavoriteGroup{}
	}
	favs := []*proto.Favorite{}
	for _, f := range g.Edges.Favorites {
		if f != nil {
			favs = append(favs, toProtoFavorite(f))
		}
	}

	return &proto.FavoriteGroup{
		Id:        int32(g.ID),
		Name:      g.Name,
		Date:      g.Date.Format(time.RFC3339),
		Favorites: favs,
	}
}

func toProtoHistory(h *ent.History) *proto.History {
	if h == nil {
		return &proto.History{}
	}
	return &proto.History{
		Id:        int32(h.ID),
		Package:   h.Package,
		Url:       h.URL,
		DetailUrl: h.DetailUrl,
		Cover: func() string {
			if h.Cover != nil {
				return *h.Cover
			}
			return ""
		}(),
		Type:           h.Type,
		EpisodeGroupId: int32(h.EpisodeGroupID),
		EpisodeId:      int32(h.EpisodeID),
		Title:          h.Title,
		EpisodeTitle:   h.EpisodeTitle,
		Progress:       int32(h.Progress),
		TotalProgress:  int32(h.TotalProgress),
		Date:           h.Date.Format(time.RFC3339),
	}
}

func toProtoTracker(t *ent.Tracker) *proto.Tracker {
	if t == nil {
		return &proto.Tracker{}
	}
	tracker := &proto.Tracker{
		Id:        int32(t.ID),
		TrackerId: t.TrackerID,
		Provider:  toProtoProvider(t.Provider),
		Status:    t.Status,
		Lists:     t.Lists,
		Progress:  int32(t.Progress),
	}
	if t.TotalProgress != nil {
		totalProgress := int32(*t.TotalProgress)
		tracker.TotalProgress = &totalProgress
	}
	if t.ScoreExact != nil {
		tracker.Score = t.ScoreExact
	} else if t.Score != nil {
		score := float64(*t.Score)
		tracker.Score = &score
	}
	if t.StartDate != nil {
		tracker.StartDate = t.StartDate
	}
	if t.FinishDate != nil {
		tracker.FinishDate = t.FinishDate
	}
	return tracker
}

func toProtoDetail(d *ent.Detail) *proto.Detail {
	if d == nil {
		return &proto.Detail{}
	}
	var trackers []*proto.Tracker
	if d.Edges.Trackers != nil {
		for _, t := range d.Edges.Trackers {
			trackers = append(trackers, toProtoTracker(t))
		}
	}
	return &proto.Detail{
		Id:         int32(d.ID),
		Title:      d.Title,
		Cover:      d.Cover,
		Desc:       d.Desc,
		DetailUrl:  d.DetailUrl,
		Package:    d.Package,
		Downloaded: d.Downloaded,
		Episodes:   d.Episodes,
		Headers:    d.Headers,
		TrackIds:   d.TrackIds,
		Trackers:   trackers,
		Tags:       d.Tags,
	}
}

func toProtoTrack(t *ent.Track) *proto.Track {
	if t == nil {
		return &proto.Track{}
	}
	return &proto.Track{
		Id:         int32(t.ID),
		TrackingId: t.TrackingID,
		Data:       t.Data,
		MediaType:  t.MediaType,
		Provider:   string(t.Provider),
	}
}

func fromProtoHistory(h *proto.History) *ent.History {
	if h == nil {
		return nil
	}
	date, _ := time.Parse(time.RFC3339, h.Date)
	if h.Date == "" {
		date = time.Now()
	}
	return &ent.History{
		ID:             int(h.Id),
		Package:        h.Package,
		URL:            h.Url,
		DetailUrl:      h.DetailUrl,
		Cover:          &h.Cover,
		Type:           h.Type,
		EpisodeGroupID: int(h.EpisodeGroupId),
		EpisodeID:      int(h.EpisodeId),
		Title:          h.Title,
		EpisodeTitle:   h.EpisodeTitle,
		Progress:       int(h.Progress),
		TotalProgress:  int(h.TotalProgress),
		Date:           date,
	}
}
