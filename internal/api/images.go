package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// Image limits.
const (
	maxImageBytes        = 10 << 20
	maxImageBytesPerReq  = 40 << 20
	maxImagesPerRequest  = 100
	maxImageRedirects    = 3
	defaultImageTimeout  = 15 * time.Second
	imageAcceptHeader    = "image/png,image/jpeg,image/webp,image/gif"
	imageUserAgentHeader = "sluice/1"
)

// ImageLoader fetches client images without letting them reach private
// networks: HTTPS only, every resolved address must be public unicast, the
// connection is pinned to the checked address (SNI keeps the hostname), and
// each redirect is re-validated. The zero value is ready to use.
type ImageLoader struct {
	// Resolve looks up a hostname; nil uses net.DefaultResolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// AllowAddr decides whether an address may be dialled; nil = PublicAddr.
	AllowAddr func(netip.Addr) bool
	// TLS is cloned per connection (tests set RootCAs); nil = system roots.
	TLS     *tls.Config
	Timeout time.Duration // per image; 0 = 15 s
}

func invalidImage(msg string) *core.GatewayError {
	e := core.Errf(400, "invalid_image", "%s", msg)
	e.Param = "messages"
	return e
}

// Load returns the decoded image for a data: or https: URL. Errors are
// *core.GatewayError (400 invalid_image) unless ctx itself was cancelled.
func (l *ImageLoader) Load(ctx context.Context, raw string) (*core.Image, error) {
	if strings.HasPrefix(raw, "data:") {
		return decodeDataURL(raw)
	}
	timeout := l.Timeout
	if timeout <= 0 {
		timeout = defaultImageTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	img, err := l.fetch(fetchCtx, raw)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ge *core.GatewayError
		if errors.As(err, &ge) {
			return nil, ge
		}
		return nil, invalidImage("Could not fetch the remote image. Use an inline base64 data URL instead.")
	}
	img.URL = raw
	return img, nil
}

func decodeDataURL(raw string) (*core.Image, error) {
	meta, data, ok := strings.Cut(strings.TrimPrefix(raw, "data:"), ",")
	mt, isB64 := strings.CutSuffix(meta, ";base64")
	if !ok || !isB64 {
		return nil, invalidImage("Image data URLs must be data:image/<png|jpeg|webp|gif>;base64,<data>.")
	}
	mt = normalizeImageType(mt)
	if !supportedImageType(mt) {
		return nil, invalidImage("Images must be PNG, JPEG, WebP or GIF.")
	}
	if len(data) > base64.StdEncoding.EncodedLen(maxImageBytes) {
		return nil, invalidImage("Images must be no larger than 10 MiB each.")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil {
		return nil, invalidImage("Invalid base64 image encoding.")
	}
	return checkImage(b, mt)
}

func normalizeImageType(mt string) string {
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "image/jpg" {
		return "image/jpeg"
	}
	return mt
}

func supportedImageType(mt string) bool {
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func sniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

func checkImage(b []byte, declared string) (*core.Image, error) {
	if len(b) == 0 || len(b) > maxImageBytes {
		return nil, invalidImage("Images must be nonempty and no larger than 10 MiB each.")
	}
	if got := sniffImage(b); got == "" || got != declared {
		return nil, invalidImage("Image bytes and MIME type must agree (PNG, JPEG, WebP or GIF).")
	}
	return &core.Image{MediaType: declared, Data: b}, nil
}

func (l *ImageLoader) fetch(ctx context.Context, raw string) (*core.Image, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, invalidImage("Invalid image URL.")
	}
	for hop := 0; hop <= maxImageRedirects; hop++ {
		if u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
			return nil, invalidImage("Remote images require public HTTPS URLs without credentials.")
		}
		addr, err := l.checkedAddr(ctx, u.Hostname())
		if err != nil {
			return nil, err
		}
		resp, err := l.get(ctx, u, addr)
		if err != nil {
			return nil, err
		}
		if loc := resp.Header.Get("Location"); isRedirect(resp.StatusCode) && loc != "" {
			resp.Body.Close()
			if u, err = u.Parse(loc); err != nil {
				return nil, invalidImage("Invalid image redirect.")
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.ContentLength > maxImageBytes {
			return nil, invalidImage("Remote image failed to download or exceeds 10 MiB.")
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
		if err != nil {
			return nil, err
		}
		if len(b) > maxImageBytes {
			return nil, invalidImage("Remote image exceeds 10 MiB.")
		}
		mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		return checkImage(b, normalizeImageType(mt))
	}
	return nil, invalidImage("Too many image redirects.")
}

func isRedirect(code int) bool {
	switch code {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

func (l *ImageLoader) checkedAddr(ctx context.Context, host string) (netip.Addr, error) {
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		addrs = []netip.Addr{a}
	} else {
		resolve := l.Resolve
		if resolve == nil {
			resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
			}
		}
		if addrs, err = resolve(ctx, host); err != nil {
			return netip.Addr{}, err
		}
	}
	allow := l.AllowAddr
	if allow == nil {
		allow = PublicAddr
	}
	if len(addrs) == 0 {
		return netip.Addr{}, invalidImage("Remote image host did not resolve.")
	}
	for _, a := range addrs {
		if !allow(a) {
			return netip.Addr{}, invalidImage("Remote images may not resolve to private, loopback or reserved addresses.")
		}
	}
	return addrs[0].Unmap(), nil
}

// get sends one request whose TCP connection goes to addr only. The URL's
// hostname still drives SNI and certificate verification.
func (l *ImageLoader) get(ctx context.Context, u *url.URL, addr netip.Addr) (*http.Response, error) {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	p, _ := strconv.Atoi(port)
	target := netip.AddrPortFrom(addr, uint16(p)).String()
	var tlsConf *tls.Config
	if l.TLS != nil {
		tlsConf = l.TLS.Clone()
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", target)
		},
		TLSClientConfig:     tlsConf,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
		ForceAttemptHTTP2:   true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, invalidImage("Invalid image URL.")
	}
	req.Header.Set("Accept", imageAcceptHeader)
	req.Header.Set("User-Agent", imageUserAgentHeader)
	return client.Do(req)
}

var reservedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "5f00::/16",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// globalUnicast6 is the only IPv6 space handed out for public unicast. An
// allowlist also rules out IPv4-compatible (::a.b.c.d), IPv4-translated
// (::ffff:0:a.b.c.d) and site-local (fec0::/10) forms that netip still calls
// global unicast.
var globalUnicast6 = netip.MustParsePrefix("2000::/3")

// PublicAddr reports whether a is a public unicast address. Loopback,
// private, link-local, multicast, documentation, CGNAT, NAT64/6to4/Teredo
// and other reserved ranges are rejected; IPv4-mapped IPv6 is unwrapped.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() {
		return false
	}
	if a.Is6() && !globalUnicast6.Contains(a) {
		return false
	}
	if a.Is4() && a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return false
	}
	for _, p := range reservedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
