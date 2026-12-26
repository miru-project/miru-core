package torrent

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"encoding/json"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/pkg/db"
	"github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/miru-project/miru-core/pkg/result"
	"github.com/valyala/fasthttp"
)

var (
	BTClient *torrent.Client
	Torrents = make(map[string]*torrent.Torrent)
	DataDir  string
)

func Init() {
	DataDir = config.Global.BTDataDir

	client, err := newClient(defaultListenPort)
	if err != nil {
		// Torrents are one feature of the core: report it and boot without
		// them. The core lives inside the app's process, so exiting here
		// would close the whole app.
		logger.Println("Torrent client unavailable: ", err)
		return
	}
	BTClient = client

	go syncProgress()
}

// defaultListenPort is the BitTorrent port tried first.
const defaultListenPort = 42069

var errNoClient = errors.New("torrent client is not available")

// newClient opens a client on port, or on a port the OS picks when that one
// cannot be opened. A second Miru app on the device (a debug build beside the
// release one) already holds the default port.
func newClient(port int) (*torrent.Client, error) {
	open := func(port int) (*torrent.Client, error) {
		cc := torrent.NewDefaultClientConfig()
		cc.DataDir = DataDir
		cc.NoUpload = false
		cc.ListenPort = port
		return torrent.NewClient(cc)
	}
	client, err := open(port)
	if err == nil {
		return client, nil
	}
	logger.Printf("torrent port %d unavailable, using a free one: %v", port, err)
	return open(0)
}

func syncProgress() {
	ticker := time.NewTicker(5 * time.Second)
	for range ticker.C {
		for hex, t := range Torrents {
			if t.Info() == nil {
				continue
			}
			kbReceived := int(t.BytesCompleted() / 1024)
			totalKb := int(t.Length() / 1024)

			db.UpsertDownload(&ent.Download{
				Key:      hex,
				Progress: []int{kbReceived, totalKb},
				Status:   "Downloading",
			})
		}
	}
}

func TorrentStatus() torrent.ClientStats {
	if BTClient == nil {
		return torrent.ClientStats{}
	}
	return BTClient.Stats()
}

// Handle for extension Watch
func AddMagnet(magnet string, title string, pkg string) (result.TorrentDetailResult, error) {
	t, err := FetchMagnet(magnet)
	if err != nil {
		return result.TorrentDetailResult{}, err
	}
	return addStream(t, title, pkg, magnet)
}

func FetchMagnet(magnet string) (*torrent.Torrent, error) {
	if BTClient == nil {
		return nil, errNoClient
	}
	t, err := BTClient.AddMagnet(magnet)
	if err != nil {
		return nil, err
	}
	<-t.GotInfo()
	return t, nil
}

// Handle for extension Watch
func AddTorrent(link string, title string, pkg string) (result.TorrentDetailResult, error) {
	t, err := FetchTorrent(link)
	if err != nil {
		return result.TorrentDetailResult{}, err
	}
	return addStream(t, title, pkg, link)
}

func FetchTorrent(link string) (*torrent.Torrent, error) {
	if BTClient == nil {
		return nil, errNoClient
	}
	body, err := network.Request[[]byte](link, &network.RequestOptions{}, network.ReadAll)
	if err != nil {
		return nil, err
	}

	mediaInfo, err := metainfo.Load(bytes.NewReader(body.Body))
	if err != nil {
		return nil, err
	}

	t, err := BTClient.AddTorrent(mediaInfo)
	if err != nil {
		return nil, err
	}

	return t, nil
}

func addStream(t *torrent.Torrent, title string, pkg string, url string) (result.TorrentDetailResult, error) {
	hex := t.InfoHash().HexString()
	Torrents[hex] = t
	files := []string{}

	if len(t.Info().Files) == 0 {
		files = append(files, t.Name())
	} else {
		for _, file := range t.Info().Files {
			files = append(files, file.DisplayPath(t.Info()))
		}
	}

	db.UpsertDownload(&ent.Download{
		URL:       []string{url},
		Package:   pkg,
		Key:       hex,
		Title:     title,
		MediaType: "torrent",
		Status:    "Downloading",
	})

	return result.TorrentDetailResult{
		InfoHash: hex,
		Detail:   t.Info(),
		Files:    files,
	}, nil
}

func DeleteTorrent(infoHash string, forceDeleteFiles bool) error {
	t, ok := Torrents[infoHash]
	if !ok {
		return fmt.Errorf("torrent not found")
	}
	t.Drop()

	deleteFiles := forceDeleteFiles
	if !deleteFiles {
		// Check if it's in the download library
		_, err := db.GetDownloadByKey(infoHash)
		if err != nil {
			// Not in library, safe to delete cache
			deleteFiles = true
		}
	}

	if deleteFiles {
		// Auto delete cache file
		if err := os.RemoveAll(path.Join(DataDir, t.Name()+".part")); err != nil {
			return err
		}
	}

	delete(Torrents, infoHash)
	logger.Println("Torrent deleted: " + infoHash)
	return nil
}

func GetTorrentData(c *fasthttp.RequestCtx) {
	infoHash := c.UserValue("infoHash").(string)
	v := c.UserValue("path")
	filePath := ""
	if v != nil {
		filePath = v.(string)
	}
	t, ok := Torrents[infoHash]
	if !ok {
		c.SetStatusCode(http.StatusNotFound)
		c.SetBodyString("torrent not found")
		return
	}
	if filePath == "" {
		files := []string{}
		if len(t.Info().Files) == 0 {
			files = append(files, t.Name())
		} else {
			for _, file := range t.Info().Files {
				files = append(files, file.DisplayPath(t.Info()))
			}
		}

		res, _ := json.Marshal(result.TorrentDetailResult{
			InfoHash: infoHash,
			Detail:   t.Info(),
			Files:    files,
		})
		c.SetContentType("application/json")
		c.SetBody(res)
		return
	}
	files := t.Files()
	unescape, err := url.PathUnescape(filePath)
	logger.Println(unescape)
	if err != nil {
		logger.Println(err.Error())
	}
	// 获取文件后缀
	fileExtension := path.Ext(unescape)
	if len(files) == 0 && unescape == t.Name() {
		serverTorrentData(c, fileExtension, t.NewReader(), t.Length())
		return
	}
	for _, file := range files {
		if file.DisplayPath() == unescape {
			serverTorrentData(c, fileExtension, file.NewReader(), file.Length())
			return
		}
	}
	c.SetStatusCode(http.StatusNotFound)
	c.SetBodyString("file not found")
}

func serverTorrentData(c *fasthttp.RequestCtx, fileExtension string, reader torrent.Reader, fileSize int64) {
	// 获取文件后缀
	mime, ok := isMedia(fileExtension)
	logger.Println(mime, fileExtension)
	if !ok {
		c.Response.Header.Set("Content-Type", "application/octet-stream")
		c.SetBodyStream(reader, int(fileSize))
		return
	}

	c.SetContentType(mime)
	reader.SetResponsive()
	rangeHeader := string(c.Request.Header.Peek("Range"))
	if rangeHeader != "" {
		ranges := strings.Split(rangeHeader, "=")[1]
		rangeParts := strings.Split(ranges, "-")
		start, _ := strconv.ParseInt(rangeParts[0], 10, 64)
		end := fileSize - 1
		if rangeParts[1] != "" {
			end, _ = strconv.ParseInt(rangeParts[1], 10, 64)
		}

		c.SetStatusCode(http.StatusPartialContent)
		c.Response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		c.Response.Header.Set("Accept-Ranges", "bytes")
		c.Response.Header.Set("Content-Length", strconv.FormatInt(end-start+1, 10))

		logger.Printf("bytes %d-%d/%d", start, end, fileSize)

		_, err := reader.Seek(start, 0)
		if err != nil {
			c.SetStatusCode(http.StatusInternalServerError)
			c.SetBodyString("Internal server error")
			return
		}
		c.SetBodyStream(reader, int(end-start+1))
		return
	}

	c.SetBodyStream(reader, int(fileSize))
}
