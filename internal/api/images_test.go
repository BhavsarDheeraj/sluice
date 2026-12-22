package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// pngB64 is a 1x1 PNG.
const pngB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

var pngBytes, _ = base64.StdEncoding.DecodeString(pngB64)

func TestPublicAddr(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"8.8.8.8", true}, {"1.1.1.1", true}, {"2606:4700:4700::1111", true},
		{"127.0.0.1", false}, {"10.0.0.1", false}, {"172.16.5.4", false}, {"192.168.1.1", false},
		{"169.254.169.254", false}, {"100.64.0.1", false}, {"0.0.0.0", false}, {"255.255.255.255", false},
		{"224.0.0.1", false}, {"192.0.2.1", false}, {"198.18.0.1", false},
		{"::1", false}, {"::", false}, {"::ffff:127.0.0.1", false}, {"::ffff:8.8.8.8", true}, {"fc00::1", false},
		{"fe80::1", false}, {"2001:db8::1", false}, {"64:ff9b::7f00:1", false}, {"2002:7f00:1::", false}, {"ff02::1", false},
		{"::127.0.0.1", false}, {"::10.0.0.1", false}, {"::169.254.169.254", false}, {"::8.8.8.8", false},
		{"::ffff:0:a00:1", false}, {"fec0::1", false}, {"4000::1", false}, {"2a00:1450:4001::200e", true},
	} {
		if got := PublicAddr(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("PublicAddr(%s) = %v", tc.addr, got)
		}
	}
}

func TestLoadDataURL(t *testing.T) {
	l := &ImageLoader{}
	img, err := l.Load(t.Context(), "data:image/png;base64,"+pngB64)
	if err != nil || img.MediaType != "image/png" || !bytes.Equal(img.Data, pngBytes) || img.URL != "" {
		t.Fatalf("img %+v err %v", img, err)
	}
	if img, err := l.Load(t.Context(), "data:image/jpg;base64,/9j/4AAQ"); err != nil || img.MediaType != "image/jpeg" {
		t.Errorf("jpg alias: %+v %v", img, err)
	}
	for _, bad := range []string{
		"data:image/jpeg;base64," + pngB64,    // type mismatch
		"data:image/png;base64,@@@=",          // bad base64
		"data:image/png;base64," + pngB64[:7], // not padded
		"data:image/png," + pngB64,            // not base64
		"data:image/svg+xml;base64,PHN2Zz4=",  // unsupported
		"data:image/png;base64,",              // empty
		"data:image/png;base64," + strings.Repeat("A", base64.StdEncoding.EncodedLen(maxImageBytes)+4),
	} {
		if _, err := l.Load(t.Context(), bad); !isInvalidImage(err) {
			t.Errorf("%.40q: err = %v", bad, err)
		}
	}
}

func isInvalidImage(err error) bool {
	var ge *core.GatewayError
	return errors.As(err, &ge) && ge.Code == "invalid_image" && ge.Status == 400
}

// tlsImageServer serves h over TLS; the loader resolves every host to the
// server's loopback address and trusts its certificate.
func tlsImageServer(t *testing.T, h http.HandlerFunc) (*ImageLoader, string, *[]string) {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	port := ts.Listener.Addr().(*net.TCPAddr).Port
	var resolved []string
	l := &ImageLoader{
		TLS: &tls.Config{RootCAs: pool},
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			resolved = append(resolved, host)
			if host == "internal.example.com" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.7")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		AllowAddr: func(a netip.Addr) bool { return a.IsLoopback() },
		Timeout:   2 * time.Second,
	}
	return l, "https://example.com:" + strconv.Itoa(port), &resolved
}

func TestLoadRemote(t *testing.T) {
	hops := 0
	l, base, resolved := tlsImageServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.png":
			w.Header().Set("Content-Type", "image/png; charset=binary")
			w.Write(pngBytes)
		case "/wrong-type":
			w.Header().Set("Content-Type", "image/gif")
			w.Write(pngBytes)
		case "/big":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBytes)
			w.Write(make([]byte, maxImageBytes))
		case "/hop":
			hops++
			http.Redirect(w, r, "/a.png", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/to-internal":
			http.Redirect(w, r, "https://internal.example.com/a.png", http.StatusFound)
		case "/to-http":
			http.Redirect(w, r, "http://example.com/a.png", http.StatusFound)
		case "/slow":
			time.Sleep(3 * time.Second)
		default:
			http.NotFound(w, r)
		}
	})
	img, err := l.Load(t.Context(), base+"/a.png")
	if err != nil || img.MediaType != "image/png" || img.URL != base+"/a.png" {
		t.Fatalf("img %+v err %v", img, err)
	}
	if (*resolved)[0] != "example.com" {
		t.Errorf("resolved %v", *resolved)
	}
	if img, err := l.Load(t.Context(), base+"/hop"); err != nil || hops != 1 || img.MediaType != "image/png" {
		t.Errorf("redirect: %v %v", img, err)
	}
	for _, path := range []string{"/wrong-type", "/big", "/loop", "/to-internal", "/to-http", "/missing", "/slow"} {
		if _, err := l.Load(t.Context(), base+path); !isInvalidImage(err) {
			t.Errorf("%s: err = %v", path, err)
		}
	}
	if !strings.Contains(strings.Join(*resolved, ","), "internal.example.com") {
		t.Error("redirect target was not re-resolved")
	}
	for _, bad := range []string{"http://example.com/a.png", "https://user:pw@example.com/a.png", "ftp://example.com/a.png", "https:///x"} {
		if _, err := l.Load(t.Context(), bad); !isInvalidImage(err) {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
	// Literal private IPs are refused by the default policy without dialling.
	if _, err := (&ImageLoader{}).Load(t.Context(), "https://127.0.0.1/internal"); !isInvalidImage(err) {
		t.Errorf("loopback literal: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Load(ctx, base+"/a.png"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx: %v", err)
	}
}
