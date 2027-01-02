package network

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func seal(t *testing.T, plain []byte, key segmentKey, secret []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(secret)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	out := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, key.iv[:]).CryptBlocks(out, out)
	return out
}

// sealed is a ladder with a key per variant; low names its IV, the others
// count. Segments are of an uneven length.
type sealed struct {
	*ladder
	t       *testing.T
	method  string
	noKey   string
	keys    int
	content map[string][]byte
}

func secretOf(variant string) []byte { return []byte(fmt.Sprintf("%-16s", variant)) }

func (s *sealed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	variant, name, _ := strings.Cut(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case name == "list.m3u8":
		iv := ""
		if variant == "low" {
			iv = ",IV=0xAB"
		}
		fmt.Fprint(w, strings.Replace(vod(20, 4), "#EXTINF",
			fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-KEY:METHOD=%s,URI=\"key\"%s\n#EXTINF", s.method, iv), 1))
	case name == "key":
		s.Lock()
		s.keys++
		s.Unlock()
		if variant == s.noKey {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		w.Write(secretOf(variant))
	case strings.HasSuffix(name, ".ts"):
		rec := httptest.NewRecorder()
		s.ladder.ServeHTTP(rec, r)
		var i int
		fmt.Sscanf(name, "%d.ts", &i)
		key := segmentKey{}.numbered(uint64(7 + i))
		if variant == "low" {
			key.iv = [16]byte{15: 0xAB}
		}
		plain := append(rec.Body.Bytes(), variant+name...)
		s.Lock()
		s.content[variant+name] = plain
		s.Unlock()
		body := seal(s.t, plain, key, secretOf(variant))
		w.Header().Set("Etag", "x")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	default:
		s.ladder.ServeHTTP(w, r)
	}
}

func fetchPart(t *testing.T, address, byteRange string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", address, nil)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, body
}

// openSealed returns the playlist the player gets.
func openSealed(t *testing.T, s *sealed) string {
	t.Helper()
	autoSessions.Lock()
	autoSessions.speed = 0
	autoSessions.Unlock()
	segmentKeys.Lock()
	clear(segmentKeys.byURI)
	segmentKeys.Unlock()
	s.t, s.content = t, map[string][]byte{}
	s.head = func(_ string, i int) []byte { return tsHead(0x1b, 10+float64(i)*4) }
	s.size = map[string]int{"low": 100 << 10, "mid": 100 << 10, "high": 100 << 10}
	if s.method == "" {
		s.method = "AES-128"
	}
	upstream := httptest.NewServer(s)
	t.Cleanup(upstream.Close)
	_, master := fetchPart(t, serveProxy(t)+BuildProxyPath(upstream.URL+"/master.m3u8", nil, "")+"&__a=1", "")
	_, list := fetchPart(t, links(string(master))[0], "")
	return string(list)
}

func TestAutoMixesVariantsWithTheirOwnKeys(t *testing.T) {
	s := &sealed{ladder: &ladder{}}
	list := openSealed(t, s)
	if strings.Contains(list, "EXT-X-KEY") {
		t.Fatal("the player would decrypt again")
	}
	setRate(s.ladder, 20<<20)
	for i, address := range links(list) {
		if i == 8 {
			setRate(s.ladder, 200<<10)
		}
		res, body := fetchPart(t, address, "bytes=0-")
		asked := s.asked[len(s.asked)-1]
		variant := strings.TrimRight(asked, "0123456789")
		want := s.content[fmt.Sprintf("%s%d.ts", variant, i)]
		if res.StatusCode != 200 || !bytes.Equal(body, want) {
			t.Fatalf("segment %d of %s: %d, %d bytes for %d", i, variant, res.StatusCode, len(body), len(want))
		}
		if res.Header.Get("Etag") != "" || res.Header.Get("Content-Range") != "" {
			t.Error("headers of the encrypted file passed on")
		}
	}
	got := strings.Join(s.asked, " ")
	t.Log(got)
	if !strings.Contains(got, "mid0") || !strings.Contains(got, "high") || !strings.Contains(got, "low") {
		t.Error("does not follow the connection")
	}
	if s.keys > 3 {
		t.Errorf("%d key requests for 3 keys", s.keys)
	}
}

func TestPartOfADecryptedSegment(t *testing.T) {
	s := &sealed{ladder: &ladder{}}
	address := links(openSealed(t, s))[3]
	check := func(address string) {
		t.Helper()
		_, whole := fetchPart(t, address, "")
		n := len(whole)
		for _, c := range []struct {
			ask      string
			from, to int
		}{{"bytes=5-", 5, n}, {"bytes=17-4000", 17, 4001}, {"bytes=-9", n - 9, n}, {fmt.Sprintf("bytes=%d-%d", n-1, n+50), n - 1, n}} {
			res, body := fetchPart(t, address, c.ask)
			if want := fmt.Sprintf("bytes %d-%d/%d", c.from, c.to-1, n); res.StatusCode != 206 ||
				res.Header.Get("Content-Range") != want || !bytes.Equal(body, whole[c.from:c.to]) {
				t.Errorf("%s: %d %q, %d bytes", c.ask, res.StatusCode, res.Header.Get("Content-Range"), len(body))
			}
		}
	}
	check(address)
	// the core was restarted, or had too many sessions since
	autoSessions.Lock()
	clear(autoSessions.byID)
	autoSessions.Unlock()
	check(address)
}

func TestKeysThatStayWithThePlayer(t *testing.T) {
	for name, s := range map[string]*sealed{
		"drm":    {ladder: &ladder{}, method: "SAMPLE-AES"},
		"no key": {ladder: &ladder{}, noKey: "mid"},
	} {
		t.Run(name, func(t *testing.T) {
			list := openSealed(t, s)
			if !strings.Contains(list, "EXT-X-KEY") || strings.Contains(list, proxyKeyParam+"=") {
				t.Error("touched")
			}
			if _, adapts := autoState(); adapts {
				t.Error("said to adapt")
			}
		})
	}
	t.Run("a variant without one is left out", func(t *testing.T) {
		s := &sealed{ladder: &ladder{}, noKey: "high"}
		for i, address := range links(openSealed(t, s)) {
			if _, body := fetchPart(t, address, ""); !bytes.HasSuffix(body, []byte(fmt.Sprintf("%d.ts", i))) {
				t.Fatalf("segment %d is not decrypted", i)
			}
		}
	})
}

func TestDecryptedBodyOfAnyLength(t *testing.T) {
	block, _ := aes.NewCipher(secretOf("k"))
	for _, n := range []int{0, 1, 15, 16, 17, 16<<10 - 33, 16<<10 - 32, 16<<10 - 16, 16 << 10, 50000} {
		plain := bytes.Repeat([]byte{7}, n)
		sent := seal(t, plain, segmentKey{}, secretOf("k"))
		for _, chunk := range []int{1, 7, 1 << 20} {
			if chunk == 1 && n > 100 {
				continue
			}
			body := &decryptedBody{
				in:   bufio.NewReader(&dripping{sent, chunk}),
				mode: cipher.NewCBCDecrypter(block, make([]byte, 16)),
			}
			if got, err := io.ReadAll(body); err != nil || !bytes.Equal(got, plain) {
				t.Errorf("%d bytes in %d: got %d, %v", n, chunk, len(got), err)
			}
		}
	}
}

// dripping hands out at most n bytes at a time.
type dripping struct {
	rest []byte
	n    int
}

func (d *dripping) Read(p []byte) (int, error) {
	if len(d.rest) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), d.n)], d.rest)
	d.rest = d.rest[n:]
	return n, nil
}
