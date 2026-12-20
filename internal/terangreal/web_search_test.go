package terangreal

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// searxng is a stand-in for a SearXNG instance: it records the requests it
// gets and answers each with handler.
type searxng struct {
	*httptest.Server
	hits     atomic.Int32
	lastPath atomic.Value // string
	lastQ    atomic.Value // url.Values encoded
}

func newSearXNG(t *testing.T, handler http.HandlerFunc) *searxng {
	t.Helper()
	s := &searxng{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.lastPath.Store(r.URL.Path)
		s.lastQ.Store(r.URL.RawQuery)
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

type result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

func answerWith(results []result, unresponsive ...[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if results == nil {
			results = []result{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query": "q", "results": results, "answers": []string{}, "suggestions": []string{},
			"unresponsive_engines": unresponsive,
		})
	}
}

func webSearch(t *testing.T, tool *WebSearch, query string) (string, error) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	return tool.Run(t.Context(), args)
}

func TestWebSearchAsksTheConfiguredInstanceAndListsResults(t *testing.T) {
	s := newSearXNG(t, answerWith([]result{
		{Title: "Go", URL: "https://go.dev/", Content: "The Go programming language."},
		{Title: "Tour", URL: "https://go.dev/tour/", Content: ""},
	}))
	out, err := webSearch(t, &WebSearch{URL: s.URL + "/searxng", MaxOutputBytes: 4096}, "go & tour")
	if err != nil {
		t.Fatal(err)
	}
	if p := s.lastPath.Load(); p != "/searxng/search" {
		t.Errorf("request path = %v, want the search API under the configured root", p)
	}
	if q := s.lastQ.Load(); q != "format=json&q=go+%26+tour" {
		t.Errorf("query = %v, want the query and format=json", q)
	}
	want := "1. Go\n   https://go.dev/\n   The Go programming language.\n\n2. Tour\n   https://go.dev/tour/\n"
	if out != want {
		t.Errorf("result =\n%q\nwant\n%q", out, want)
	}
}

func TestWebSearchFollowsNoRedirect(t *testing.T) {
	elsewhere := newSearXNG(t, answerWith([]result{{Title: "other", URL: "https://x/"}}))
	s := newSearXNG(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/search?q=x&format=json", http.StatusFound)
	})
	_, err := webSearch(t, &WebSearch{URL: s.URL}, "x")
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("err = %v, want a refusal naming the redirect", err)
	}
	if n := elsewhere.hits.Load(); n != 0 {
		t.Errorf("the redirect target was contacted %d times; only the configured address may be", n)
	}
}

func TestWebSearchTakesNoProxyFromTheEnvironment(t *testing.T) {
	// Go never proxies a loopback address, so a stand-in proxy cannot show
	// this end to end without a network; the transport is read instead.
	tr, ok := searchClient.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("the search client's transport must set no proxy function, got %#v", searchClient.Transport)
	}
}

func TestWebSearchReportsAnUnreachableInstance(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now
	_, err = webSearch(t, &WebSearch{URL: "http://" + addr}, "x")
	if err == nil || !strings.Contains(err.Error(), "could not be reached") {
		t.Fatalf("err = %v, want one saying the instance could not be reached", err)
	}
}

func TestWebSearchStopsAtItsTimeLimit(t *testing.T) {
	release := make(chan struct{})
	s := newSearXNG(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	start := time.Now()
	_, err := webSearch(t, &WebSearch{URL: s.URL, Timeout: 50 * time.Millisecond}, "x")
	if err == nil || !strings.Contains(err.Error(), "time limit") {
		t.Fatalf("err = %v, want one naming the time limit", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the search took %s; it should stop at its time limit", d)
	}
}

func TestWebSearchReportsErrorAnswers(t *testing.T) {
	cases := map[string]struct {
		handler http.HandlerFunc
		says    string
	}{
		"server error": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, "HTTP 500"},
		"json format off": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		}, "search.formats"},
		"not json": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, "<html>search page</html>")
		}, "did not answer with SearXNG's JSON"},
		"json without results": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"error":"x"}`)
		}, "did not answer with SearXNG's JSON"},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"results":[],"pad":"` + strings.Repeat("x", maxSearchResponseBytes) + `"}`))
		}, "larger than"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newSearXNG(t, c.handler)
			_, err := webSearch(t, &WebSearch{URL: s.URL}, "x")
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("err = %v, want one containing %q", err, c.says)
			}
		})
	}
}

func TestWebSearchCutsAtWholeResultsAndSaysSo(t *testing.T) {
	var results []result
	for i := range 50 {
		results = append(results, result{
			Title: fmt.Sprintf("result %d", i), URL: fmt.Sprintf("https://example.com/%d", i),
			Content: strings.Repeat("words ", 20),
		})
	}
	s := newSearXNG(t, answerWith(results))
	const limit = 1000
	out, err := webSearch(t, &WebSearch{URL: s.URL, MaxOutputBytes: limit}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > limit {
		t.Errorf("result is %d bytes, over the %d-byte cap", len(out), limit)
	}
	i := strings.LastIndex(out, "\n[cut short: ")
	if i < 0 || !strings.HasSuffix(out, " of 50 results fit in the tool output limit]") {
		t.Fatalf("result does not end with the cut notice:\n%s", out)
	}
	var shown int
	if _, err := fmt.Sscanf(out[i:], "\n[cut short: %d of", &shown); err != nil || shown == 0 {
		t.Fatalf("notice %q does not say how many results fit", out[i:])
	}
	if n := strings.Count(out[:i], "https://example.com/"); n != shown {
		t.Errorf("the notice says %d results fit, the text holds %d", shown, n)
	}
	if !strings.HasSuffix(out[:i], "words\n") {
		t.Errorf("the last result shown is not whole:\n%s", out[:i])
	}
}

func TestWebSearchWithNoResultsSaysSoAndNamesSilentEngines(t *testing.T) {
	s := newSearXNG(t, answerWith(nil, []string{"duckduckgo", "timeout"}))
	out, err := webSearch(t, &WebSearch{URL: s.URL}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if out != "No results. Search engines that did not answer: duckduckgo: timeout." {
		t.Errorf("result = %q", out)
	}
}

func TestWebSearchKeepsEachFieldOnOneLine(t *testing.T) {
	s := newSearXNG(t, answerWith([]result{{
		Title:   "real\n\n2. Fake entry",
		URL:     "https://a/\r\nb",
		Content: "line one\n   https://evil/\tline\x1b[2Jtwo",
	}}))
	out, err := webSearch(t, &WebSearch{URL: s.URL}, "x")
	if err != nil {
		t.Fatal(err)
	}
	want := "1. real 2. Fake entry\n   https://a/ b\n   line one https://evil/ line [2Jtwo\n"
	if out != want {
		t.Errorf("result =\n%q\nwant\n%q", out, want)
	}
}

func TestWebSearchShortensLongFields(t *testing.T) {
	s := newSearXNG(t, answerWith([]result{{Title: "t", URL: "https://a/", Content: strings.Repeat("é", 5000)}}))
	out, err := webSearch(t, &WebSearch{URL: s.URL, MaxOutputBytes: 32 << 10}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, strings.Repeat("é", maxSnippetRunes)+"…\n") || strings.Contains(out, strings.Repeat("é", maxSnippetRunes+1)) {
		t.Errorf("snippet not shortened to %d characters and marked: %d bytes", maxSnippetRunes, len(out))
	}
}

func TestWebSearchRejectsBadInput(t *testing.T) {
	s := newSearXNG(t, answerWith(nil))
	tool := &WebSearch{URL: s.URL}
	for _, args := range []string{`{}`, `{"query":"  "}`, `{"query":"x","engine":"google"}`, `not json`} {
		if _, err := tool.Run(t.Context(), json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "invalid arguments") {
			t.Errorf("args %s: err = %v, want invalid arguments", args, err)
		}
	}
	if n := s.hits.Load(); n != 0 {
		t.Errorf("bad input reached the search engine %d times", n)
	}
}

func TestWebSearchWithoutAnAddressContactsNothing(t *testing.T) {
	if _, err := webSearch(t, &WebSearch{}, "x"); err == nil || !strings.Contains(err.Error(), "web_search.url") {
		t.Fatalf("err = %v, want one naming web_search.url", err)
	}
}

func TestWebSearchPermissions(t *testing.T) {
	all := Builtins(Env{SearXNGURL: "http://127.0.0.1:1"})
	for _, c := range []struct {
		overrides map[string]string
		want      Permission
		offered   bool
	}{
		{nil, Auto, true},
		{map[string]string{"web_search": "confirm"}, Confirm, true},
		{map[string]string{"web_search": "deny"}, Deny, false},
	} {
		r, err := Build(all, []string{"read_file", "web_search"}, c.overrides)
		if err != nil {
			t.Fatal(err)
		}
		if _, p, _ := r.Lookup("web_search"); p != c.want {
			t.Errorf("overrides %v: permission %q, want %q", c.overrides, p, c.want)
		}
		offered := false
		for _, s := range r.Specs() {
			offered = offered || s.Name == "web_search"
		}
		if offered != c.offered {
			t.Errorf("overrides %v: offered to the model = %v, want %v", c.overrides, offered, c.offered)
		}
	}
}

func TestWebSearchOneLongURLDoesNotHideTheOtherResults(t *testing.T) {
	s := newSearXNG(t, answerWith([]result{
		{Title: "long", URL: "https://a/" + strings.Repeat("x", 40000), Content: "first"},
		{Title: "short", URL: "https://b/", Content: "second"},
	}))
	out, err := webSearch(t, &WebSearch{URL: s.URL, MaxOutputBytes: 32 << 10}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "https://b/") || !strings.Contains(out, "first") {
		t.Errorf("a result with a long link crowded the others out:\n%.300s", out)
	}
	if !strings.Contains(out, "[link cut short]") {
		t.Errorf("a shortened link is not marked as cut:\n%.300s", out)
	}
}

func TestWebSearchEmptyUnresponsivePairsSayNothingEmpty(t *testing.T) {
	s := newSearXNG(t, answerWith(nil, []string{}))
	out, err := webSearch(t, &WebSearch{URL: s.URL}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if out != "No results." {
		t.Errorf("result = %q, want only %q", out, "No results.")
	}
}
