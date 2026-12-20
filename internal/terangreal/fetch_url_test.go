package terangreal

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// standIn is a local server standing in for a web site, counting the
// requests that reached it.
type standIn struct {
	*httptest.Server
	hits atomic.Int64
}

func newStandIn(t *testing.T, h http.HandlerFunc) *standIn {
	t.Helper()
	s := &standIn{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *standIn) addr() netip.AddrPort {
	return s.Listener.Addr().(*net.TCPAddr).AddrPort()
}

// fetcherFor returns a fetch_url that may connect to the given stand-ins,
// which listen on loopback, and holds every other address to the real check.
func fetcherFor(maxBytes int64, allowed ...*standIn) *FetchURL {
	return &FetchURL{MaxBytes: maxBytes, allow: func(ap netip.AddrPort) error {
		for _, s := range allowed {
			if ap == s.addr() {
				return nil
			}
		}
		return checkAddr(ap)
	}}
}

func fetch(t *testing.T, f *FetchURL, url string) (string, error) {
	t.Helper()
	return f.Run(context.Background(), json.RawMessage(fmt.Sprintf(`{"url":%q}`, url)))
}

func TestFetchURLRefusesSchemesOtherThanHTTP(t *testing.T) {
	f := fetcherFor(1 << 10)
	for _, u := range []string{
		"file:///etc/passwd", "ftp://example.com/x", "data:text/plain,hi", "javascript:alert(1)",
		"gopher://example.com/", "example.com/page", "//example.com/page", "http://", "https:///path",
	} {
		t.Run(u, func(t *testing.T) {
			// The tool refuses these itself, before net/http's own errors.
			out, err := fetch(t, f, u)
			if err == nil || !strings.HasPrefix(err.Error(), "refused:") {
				t.Fatalf("out = %q, err = %v; want the tool's own refusal", out, err)
			}
		})
	}
}

func TestFetchURLRefusesARedirectToAnotherScheme(t *testing.T) {
	site := newStandIn(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	})
	_, err := fetch(t, fetcherFor(1<<10, site), site.URL)
	if err == nil || !strings.Contains(err.Error(), "only http and https") {
		t.Fatalf("err = %v, want the scheme refused", err)
	}
}

func TestFetchURLRefusesLocalAddresses(t *testing.T) {
	site := newStandIn(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("local secret")) })
	port := site.addr().Port()
	f := &FetchURL{MaxBytes: 1 << 10} // the real check, with no exception for the stand-in
	for _, u := range []string{
		site.URL,
		fmt.Sprintf("http://localhost:%d/", port),
		fmt.Sprintf("http://[::1]:%d/", port),
		fmt.Sprintf("http://0.0.0.0:%d/", port),
		fmt.Sprintf("http://[::ffff:127.0.0.1]:%d/", port),
	} {
		t.Run(u, func(t *testing.T) {
			out, err := fetch(t, f, u)
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("out = %q, err = %v; want the address refused", out, err)
			}
		})
	}
	if n := site.hits.Load(); n != 0 {
		t.Errorf("the local server was reached %d times", n)
	}
}

func TestFetchURLRefusesARedirectToALocalAddress(t *testing.T) {
	inner := newStandIn(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("local secret")) })
	for name, target := range map[string]string{
		"by address": inner.URL + "/admin",
		"by name":    fmt.Sprintf("http://localhost:%d/admin", inner.addr().Port()),
	} {
		t.Run(name, func(t *testing.T) {
			outer := newStandIn(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target, http.StatusFound)
			})
			out, err := fetch(t, fetcherFor(1<<10, outer), outer.URL)
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("out = %q, err = %v; want the redirect refused", out, err)
			}
			if outer.hits.Load() != 1 {
				t.Errorf("the page that redirected was reached %d times, want 1", outer.hits.Load())
			}
		})
	}
	if n := inner.hits.Load(); n != 0 {
		t.Errorf("the local server was reached %d times through a redirect", n)
	}
}

func TestCheckAddrRefusesLocalAndPrivateRanges(t *testing.T) {
	refused := []string{
		"127.0.0.1", "127.8.9.10", "::1", // loopback
		"10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "fc00::1", "fd12:3456::1", // private
		"169.254.169.254", "fe80::1", // link-local, cloud metadata included
		"0.0.0.0", "0.1.2.3", "::", // unspecified and "this network"
		"224.0.0.1", "239.1.2.3", "ff02::1", // multicast
		"100.64.0.1", "100.127.255.254", // shared address space
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", // IPv4 written as IPv6
		"64:ff9b::7f00:1", "64:ff9b:1::a00:1", // NAT64
		"::7f00:1", "::a00:1", // IPv4-compatible IPv6
		"fec0::1",                                   // deprecated site-local
		"255.255.255.255", "240.0.0.1", "192.0.0.8", // broadcast, reserved, protocol assignments
		"198.18.0.1", "198.19.255.254", // benchmarking, and proxy tools' stand-in answers
	}
	for _, a := range refused {
		if err := checkAddr(netip.AddrPortFrom(netip.MustParseAddr(a), 80)); err == nil {
			t.Errorf("%s was allowed", a)
		}
	}
	for _, a := range []string{"93.184.215.14", "8.8.8.8", "172.32.0.1", "100.128.0.1", "2606:4700::1111"} {
		if err := checkAddr(netip.AddrPortFrom(netip.MustParseAddr(a), 443)); err != nil {
			t.Errorf("%s was refused: %v", a, err)
		}
	}
}

func TestFetchURLStopsReadingAtTheSizeCap(t *testing.T) {
	sent := atomic.Int64{}
	site := newStandIn(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		chunk := []byte(strings.Repeat("a", 4096))
		for r.Context().Err() == nil { // endless, until the client goes away
			n, err := w.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	f := fetcherFor(10_000, site)
	f.Timeout = 10 * time.Second
	start := time.Now()
	out, err := fetch(t, f, site.URL)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("an endless response took %s", time.Since(start))
	}
	_, page, _ := strings.Cut(out, "\n\n")
	page, _, _ = strings.Cut(page, "\n[cut short")
	if len(page) != 10_000 || strings.Trim(page, "a") != "" {
		t.Errorf("read %d bytes of the page, want the cap of 10000", len(page))
	}
	if !strings.HasSuffix(out, "[cut short: only the first 10000 bytes of the page were read]") {
		t.Errorf("the result does not say it was cut: ...%q", out[max(len(out)-80, 0):])
	}
}

func TestFetchURLIsStoppedAtItsTimeLimit(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"no answer": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"stalled body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("start"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
	} {
		t.Run(name, func(t *testing.T) {
			site := newStandIn(t, h)
			f := fetcherFor(1<<10, site)
			f.Timeout = 200 * time.Millisecond
			start := time.Now()
			_, err := fetch(t, f, site.URL)
			if err == nil || !strings.Contains(err.Error(), "time limit") {
				t.Fatalf("err = %v, want the time limit reported", err)
			}
			if time.Since(start) > 3*time.Second {
				t.Errorf("stopped after %s, want about 200ms", time.Since(start))
			}
		})
	}
}

func TestFetchURLTurnsHTMLIntoText(t *testing.T) {
	site := newStandIn(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!DOCTYPE html>
<html><head><title>The  Page</title>
<style>.hidden { color: red }</style>
<script>var secret = "alert-me";</script>
<meta name="x" content="meta-content"></head>
<body><!-- a comment -->
<h1>Heading</h1>
<p>First <b>bold</b> paragraph about Tom &amp; Jerry &lt;3.</p>
<p>Second
   paragraph.</p>
<script type="text/javascript">document.write("</p>injected")</script>
<noscript>enable scripts</noscript>
<ul><li>one</li><li>two</li></ul>
<pre>  keep
    this</pre>
<svg><text>svg text</text></svg>
</body></html>`))
	})
	out, err := fetch(t, fetcherFor(1<<20, site), site.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"The Page\n", "Heading\n", "First bold paragraph about Tom & Jerry <3.", "Second paragraph.",
		"one\n", "two\n", "  keep\n    this",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{
		"color", "secret", "alert-me", "injected", "document.write", "a comment", "enable scripts",
		"svg text", "meta-content",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("%q is in the text:\n%s", unwanted, out)
		}
	}
	if strings.Contains(strings.ReplaceAll(out, "<3", ""), "<") {
		t.Errorf("markup is in the text:\n%s", out)
	}
}

func TestFetchURLReportsAResponseThatIsNotText(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01")
	for name, c := range map[string]struct {
		contentType string
		body        []byte
		want        string
	}{
		"image":           {"image/png", png, "image/png"},
		"download":        {"application/octet-stream", []byte("MZ\x90\x00\x03"), "application/octet-stream"},
		"no type, binary": {"", png, "image/png"},
		"text with NULs":  {"text/plain", []byte("abc\x00\x01\x02def"), "text/plain"},
		"binary as HTML":  {"text/html", png, "text/html"},
	} {
		t.Run(name, func(t *testing.T) {
			site := newStandIn(t, func(w http.ResponseWriter, _ *http.Request) {
				if c.contentType == "" {
					w.Header()["Content-Type"] = nil // keeps the server from setting one
				} else {
					w.Header().Set("Content-Type", c.contentType)
				}
				_, _ = w.Write(c.body)
			})
			out, err := fetch(t, fetcherFor(1<<10, site), site.URL)
			if err == nil {
				t.Fatalf("returned %q, want the response reported as not text", out)
			}
			if !strings.Contains(err.Error(), "not text") || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to say the response is %s, not text", err, c.want)
			}
		})
	}
}

func TestHTMLTextLeavesOutWhatIsNotReadableText(t *testing.T) {
	for name, c := range map[string]struct{ doc, want, unwanted string }{
		"self-closing script":  {`<p>a</p><script/>var leaked = 1;</script><p>b</p>`, "a\n\nb", "leaked"},
		"self-closing style":   {`<p>a</p><style/>.leaked{}</style><p>b</p>`, "a\n\nb", "leaked"},
		"noframes":             {`<p>a</p><noframes><script>leaked()</script></noframes>`, "a", "leaked"},
		"noembed":              {`<p>a</p><noembed><b>leaked</b></noembed>`, "a", "leaked"},
		"xmp":                  {`<p>a</p><xmp><b>leaked</b></xmp>`, "a", "leaked"},
		"plaintext":            {`<p>a</p><plaintext><b>leaked</b>`, "a", "leaked"},
		"svg title":            {`<title>Real</title><p>a</p><svg><title>Icon</title></svg>`, "Real\n\na", "Icon"},
		"title only in svg":    {`<p>a</p><svg><title>Icon</title></svg>`, "a", "Icon"},
		"unclosed svg":         {`<p>a</p><svg><path></path><p>visible</p>`, "a\n\nvisible", "<"},
		"unclosed math":        {`<math><mi>x</mi><div>visible</div>`, "visible", "x"},
		"comment and doctype":  {`<!DOCTYPE html><!-- leaked --><p>a</p>`, "a", "leaked"},
		"template":             {`<p>a</p><template><p>leaked</p></template>`, "a", "leaked"},
		"entities and nbsp":    {`<p>Tom&nbsp;&amp;&#160;Jerry &lt;3</p>`, "Tom & Jerry <3", "&amp;"},
		"textarea shows as is": {`<textarea>typed &lt;b&gt;</textarea>`, "typed <b>", "&lt;"},
	} {
		t.Run(name, func(t *testing.T) {
			got := htmlText(c.doc)
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			if strings.Contains(got, c.unwanted) {
				t.Errorf("%q is in %q", c.unwanted, got)
			}
		})
	}
}

func TestFetchURLDecodesTheDeclaredCharacterSet(t *testing.T) {
	site := newStandIn(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cyrillic":
			w.Header().Set("Content-Type", "text/plain; charset=windows-1251")
			_, _ = w.Write([]byte("\xcf\xf0\xe8\xe2\xe5\xf2"))
		case "/latin1-meta":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><meta charset="iso-8859-1"></head><body><p>caf` + "\xe9" + `</p></body></html>`))
		case "/utf16":
			w.Header().Set("Content-Type", "text/plain; charset=utf-16le")
			_, _ = w.Write([]byte("h\x00i\x00"))
		}
	})
	f := fetcherFor(1<<10, site)
	for path, want := range map[string]string{"/cyrillic": "Привет", "/latin1-meta": "café", "/utf16": "hi"} {
		out, err := fetch(t, f, site.URL+path)
		if err != nil || !strings.HasSuffix(out, "\n\n"+want) {
			t.Errorf("%s: out = %q, err = %v; want it to end in %q", path, out, err, want)
		}
	}
}

func TestFetchURLReturnsTextAndTheFinalAddress(t *testing.T) {
	site := newStandIn(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			http.Redirect(w, r, "/new", http.StatusMovedPermanently)
		case "/new":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("plain text, ünïcode"))
		case "/data":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"a": 1}`))
		default:
			http.NotFound(w, r)
		}
	})
	f := fetcherFor(1<<10, site)
	out, err := fetch(t, f, site.URL+"/old")
	if err != nil {
		t.Fatal(err)
	}
	if want := "URL: " + site.URL + "/new\n\nplain text, ünïcode"; out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
	if out, err := fetch(t, f, site.URL+"/data"); err != nil || !strings.HasSuffix(out, `{"a": 1}`) {
		t.Errorf("json: out = %q, err = %v", out, err)
	}
	if _, err := fetch(t, f, site.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a 404 page: err = %v, want the status reported", err)
	}
}

func TestFetchURLRejectsBadArguments(t *testing.T) {
	f := fetcherFor(1 << 10)
	for _, raw := range []string{`{}`, `{"url":""}`, `{"url":"https://example.com","x":1}`, `[]`, `{"url":"http://exa mple.com/"}`} {
		if _, err := f.Run(context.Background(), json.RawMessage(raw)); err == nil {
			t.Errorf("%s was accepted", raw)
		}
	}
}

func TestFetchURLPermissionIsConfigurable(t *testing.T) {
	all := Builtins(Env{MaxFetchBytes: 1})
	r, err := Build(all, []string{"fetch_url"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, p, _ := r.Lookup("fetch_url"); p != Auto {
		t.Errorf("default permission = %q, want auto", p)
	}
	for perm, offered := range map[string]bool{"auto": true, "confirm": true, "deny": false} {
		r, err := Build(all, []string{"fetch_url"}, map[string]string{"fetch_url": perm})
		if err != nil {
			t.Fatal(err)
		}
		if _, p, _ := r.Lookup("fetch_url"); string(p) != perm {
			t.Errorf("override %q not applied: %q", perm, p)
		}
		if got := len(r.Specs()) == 1; got != offered {
			t.Errorf("with %q, offered to the model = %v, want %v", perm, got, offered)
		}
	}
}
