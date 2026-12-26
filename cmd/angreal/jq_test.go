package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/config"
)

func TestJQReadsAFileOverMaxReadBytesUnderTheDefaultSettings(t *testing.T) {
	limits := config.Defaults().Limits
	big := "[" + strings.Repeat("0,", 499_999) + "0]"
	if int64(len(big)) <= limits.MaxReadBytes {
		t.Fatalf("the file is %d bytes, not over the default max_read_bytes %d", len(big), limits.MaxReadBytes)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.json"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"listed-model"}]}`)
			return
		}
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"c1","function":{"name":"jq_read","arguments":"{\"path\":\"big.json\",\"filter\":\"length\"}"}},`+
				`{"index":1,"id":"c2","function":{"name":"jq_read","arguments":"{\"path\":\"big.json\",\"filter\":\".\"}"}}]}}]}`+"\n\n")
		} else {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"done"}}]}`+"\n\n")
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	_, state := sessionIn(t, srv.URL+"/v1", "", "look")
	files, err := filepath.Glob(filepath.Join(state, "angreal", "transcripts", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts = %v (%v), want one", files, err)
	}
	var results []string
	for _, e := range jsonLines(t, files[0]) {
		if e["type"] == "message" && e["role"] == "tool" {
			content, _ := e["content"].(string)
			results = append(results, content)
		}
	}
	if len(results) != 2 {
		t.Fatalf("%d tool results, want 2: %.500q", len(results), results)
	}
	if strings.TrimSpace(results[0]) != "500000" {
		t.Errorf("length = %.500q, want 500000", results[0])
	}
	whole := results[1]
	notice := whole[strings.LastIndexByte(whole, '\n')+1:]
	if !strings.HasPrefix(whole, "[0,0,") || !strings.Contains(notice, "cut short") {
		t.Errorf("the whole file = %.100q ... %.200q, want its start and a notice that it was cut short", whole, notice)
	}
	if len(whole) > limits.MaxToolOutputBytes {
		t.Errorf("the whole file came back as %d bytes, over the output cap %d", len(whole), limits.MaxToolOutputBytes)
	}
}
