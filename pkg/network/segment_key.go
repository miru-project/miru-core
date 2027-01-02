package network

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/valyala/fasthttp"
)

// proxyKeyParam is the key of a segment the proxy has to decrypt: its playlist
// was passed on without the key, so that variants with other keys can be mixed.
const proxyKeyParam = "__k"

// segmentKey is what EXT-X-KEY says of an AES-128 segment. No uri: not encrypted.
type segmentKey struct {
	uri string
	iv  [aes.BlockSize]byte
}

func (k segmentKey) param() string {
	if k.uri == "" {
		return ""
	}
	return "&" + proxyKeyParam + "=" + base64.RawURLEncoding.EncodeToString(append(k.iv[:], k.uri...))
}

func readKeyParam(ctx *fasthttp.RequestCtx) segmentKey {
	raw, err := base64.RawURLEncoding.DecodeString(string(ctx.QueryArgs().Peek(proxyKeyParam)))
	if err != nil || len(raw) <= aes.BlockSize {
		return segmentKey{}
	}
	return segmentKey{uri: string(raw[aes.BlockSize:]), iv: [aes.BlockSize]byte(raw)}
}

var (
	keyURIAttr    = regexp.MustCompile(`[:,]URI="([^"]*)"`)
	keyIVAttr     = regexp.MustCompile(`[:,]IV=0[xX]([0-9a-fA-F]{1,32})`)
	keyFormatAttr = regexp.MustCompile(`[:,]KEYFORMAT="([^"]*)"`)
	keyMethodAttr = regexp.MustCompile(`[:,]METHOD=([^,]*)`)
)

// parseKey reads an EXT-X-KEY line. implicitIV: the IV is the number of the
// segment. Not ok for DRM and for keys that are not behind a link.
func parseKey(line string, base *url.URL) (key segmentKey, implicitIV, ok bool) {
	attr := func(re *regexp.Regexp) string {
		if m := re.FindStringSubmatch(line); m != nil {
			return strings.TrimSpace(m[1])
		}
		return ""
	}
	switch attr(keyMethodAttr) {
	case "NONE":
		return key, false, true
	case "AES-128":
	default:
		return key, false, false
	}
	if format := attr(keyFormatAttr); format != "" && format != "identity" {
		return key, false, false
	}
	ref, err := url.Parse(attr(keyURIAttr))
	if err != nil || ref.String() == "" {
		return key, false, false
	}
	address := base.ResolveReference(ref)
	if address.Scheme != "http" && address.Scheme != "https" {
		return key, false, false
	}
	key.uri = address.String()
	iv := attr(keyIVAttr)
	if iv == "" {
		return key, true, !strings.Contains(line, ",IV=")
	}
	decoded, err := hex.DecodeString(strings.Repeat("0", 2*aes.BlockSize-len(iv)) + iv)
	copy(key.iv[:], decoded)
	return key, false, err == nil
}

// numbered has the number of the segment as its IV.
func (k segmentKey) numbered(sequence uint64) segmentKey {
	k.iv = [aes.BlockSize]byte{}
	binary.BigEndian.PutUint64(k.iv[8:], sequence)
	return k
}

// Keys by address, so that not every segment asks for its own.
var segmentKeys = struct {
	sync.Mutex
	byURI map[string][]byte
}{byURI: map[string][]byte{}}

type opener func(address string) (*http.Response, error)

func loadKey(uri string, open opener) ([]byte, error) {
	segmentKeys.Lock()
	key := segmentKeys.byURI[uri]
	segmentKeys.Unlock()
	if key != nil {
		return key, nil
	}
	res, err := open(uri)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("key: HTTP status %d", res.StatusCode)
	}
	res.Body = io.NopCloser(io.LimitReader(res.Body, 4<<10))
	if key, err = readDecompressed(res); err != nil {
		return nil, err
	}
	if len(key) != aes.BlockSize {
		return nil, fmt.Errorf("key of %d bytes", len(key))
	}
	segmentKeys.Lock()
	defer segmentKeys.Unlock()
	if len(segmentKeys.byURI) >= 256 {
		clear(segmentKeys.byURI)
	}
	segmentKeys.byURI[uri] = key
	return key, nil
}

// openDecrypted opens the segment at address and answers byteRange of what is
// in it. open fetches without a range: a place in the encrypted file says
// nothing about one in the other.
func openDecrypted(address string, key segmentKey, byteRange string, open opener) (*http.Response, error) {
	secret, err := loadKey(key.uri, open)
	if err != nil {
		return nil, err
	}
	res, err := open(address)
	if err != nil || res.StatusCode >= 300 {
		return res, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		res.Body.Close()
		return nil, err
	}
	// The header still says how much was sent.
	res.ContentLength = -1
	for _, name := range []string{"Content-Range", "Accept-Ranges", "Etag", "Content-Md5"} {
		res.Header.Del(name)
	}
	res.Body = &decryptedBody{
		Closer: res.Body,
		in:     bufio.NewReaderSize(res.Body, 32<<10),
		mode:   cipher.NewCBCDecrypter(block, key.iv[:]),
	}
	if wholeRange(byteRange) {
		return res, nil
	}
	return cutRange(res, byteRange)
}

func wholeRange(byteRange string) bool { return byteRange == "" || byteRange == "bytes=0-" }

// cutRange answers byteRange, for which all of the segment has to be there.
func cutRange(res *http.Response, byteRange string) (*http.Response, error) {
	all, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	from, to, ok := parseRange(byteRange, len(all))
	if !ok {
		from, to = 0, len(all)
	} else {
		res.StatusCode = http.StatusPartialContent
		res.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(all)))
	}
	res.ContentLength = int64(to - from)
	res.Body = io.NopCloser(bytes.NewReader(all[from:to]))
	return res, nil
}

// parseRange reads one range of a body of size bytes; to is past its end.
func parseRange(byteRange string, size int) (from, to int, ok bool) {
	first, last, found := strings.Cut(strings.TrimPrefix(byteRange, "bytes="), "-")
	if !found {
		return 0, 0, false
	}
	to = size
	if first == "" { // the last n bytes
		n, err := strconv.Atoi(last)
		return max(size-n, 0), size, err == nil && n > 0 && size > 0
	}
	from, err := strconv.Atoi(first)
	if err != nil || from < 0 || from >= size {
		return 0, 0, false
	}
	if last != "" {
		n, err := strconv.Atoi(last)
		if err != nil || n < from {
			return 0, 0, false
		}
		to = min(n+1, size)
	}
	return from, to, true
}

// decryptedBody decrypts as it is read. It is always one block behind: only
// the end tells which bytes are padding.
type decryptedBody struct {
	io.Closer
	in    *bufio.Reader
	mode  cipher.BlockMode
	ready []byte // decrypted, to hand out
	held  []byte // the last block
	err   error
	buf   [16 << 10]byte
}

func (b *decryptedBody) Read(p []byte) (int, error) {
	for len(b.ready) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		b.fill()
	}
	n := copy(p, b.ready)
	b.ready = b.ready[n:]
	return n, nil
}

func (b *decryptedBody) fill() {
	// held stays in front of what comes next
	n := copy(b.buf[:], b.held)
	got, err := b.in.Read(b.buf[n : len(b.buf)-aes.BlockSize])
	if rest := got % aes.BlockSize; rest != 0 && err == nil {
		var more int
		more, err = io.ReadFull(b.in, b.buf[n+got:n+got+aes.BlockSize-rest])
		got += more
	}
	got -= got % aes.BlockSize
	b.mode.CryptBlocks(b.buf[n:n+got], b.buf[n:n+got])
	plain := b.buf[:n+got]
	switch {
	case err == nil:
		keep := len(plain) - aes.BlockSize
		b.held = append(b.held[:0], plain[max(keep, 0):]...)
		b.ready = plain[:max(keep, 0)]
	case errors.Is(err, io.EOF):
		b.ready, b.held, b.err = withoutPadding(plain), nil, io.EOF
	default: // cut short: an error, never a shorter segment
		b.ready, b.held, b.err = plain, nil, err
	}
}

// withoutPadding leaves what is not padded as it is: some servers do not.
func withoutPadding(plain []byte) []byte {
	if len(plain) == 0 {
		return plain
	}
	n := int(plain[len(plain)-1])
	if n == 0 || n > aes.BlockSize || n > len(plain) {
		return plain
	}
	for _, b := range plain[len(plain)-n:] {
		if int(b) != n {
			return plain
		}
	}
	return plain[:len(plain)-n]
}

// withoutKeys takes the keys out of a playlist whose segments come decrypted.
func withoutKeys(playlist string) string {
	var out strings.Builder
	for line := range strings.Lines(playlist) {
		if !strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-KEY") {
			out.WriteString(line)
		}
	}
	return out.String()
}
