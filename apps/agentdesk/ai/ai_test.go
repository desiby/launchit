package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// fakeAPI records the request and answers with a fixed text block.
func fakeAPI(t *testing.T, answer string, got *map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, got)
		(*got)["_beta"] = r.Header.Get("anthropic-beta")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": DefaultModel,
			"content":     []map[string]any{{"type": "text", "text": answer}},
			"stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	}))
}

func TestPitchRequest(t *testing.T) {
	var got map[string]any
	srv := fakeAPI(t, "Hi Sarah, ...", &got)
	defer srv.Close()
	c := newClient(DefaultModel, option.WithAPIKey("test"), option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
	text, err := c.Pitch(context.Background(), "Player: X")
	if err != nil || text != "Hi Sarah, ..." {
		t.Fatalf("pitch = %q, %v", text, err)
	}
	if got["model"] != DefaultModel || got["fallbacks"] != "default" {
		t.Fatalf("request missing model/fallbacks: %v", got)
	}
	if !strings.Contains(got["_beta"].(string), "server-side-fallback") {
		t.Fatalf("missing fallback beta header: %v", got["_beta"])
	}
	if oc, _ := got["output_config"].(map[string]any); oc["effort"] != "low" {
		t.Fatalf("effort: %v", got["output_config"])
	}
}

func TestExtractSignals(t *testing.T) {
	var got map[string]any
	srv := fakeAPI(t, `{"signals":[{"club":"Rivergate FC","kind":"injury","position":"CB","summary":"CB out for months"}]}`, &got)
	defer srv.Close()
	c := newClient(DefaultModel, option.WithAPIKey("test"), option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
	sigs, err := c.ExtractSignals(context.Background(), "news", []string{"Rivergate FC"})
	if err != nil || len(sigs) != 1 || sigs[0].Position != "CB" {
		t.Fatalf("signals = %+v, %v", sigs, err)
	}
	oc, _ := got["output_config"].(map[string]any)
	if f, _ := oc["format"].(map[string]any); f["type"] != "json_schema" || f["schema"] == nil {
		t.Fatalf("structured output format not sent: %v", oc)
	}
}

func TestDisabled(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	c := New()
	if c.Enabled() {
		t.Fatal("should be disabled")
	}
	if _, err := c.Brief(context.Background(), "x"); err != ErrDisabled {
		t.Fatalf("err = %v", err)
	}
}
