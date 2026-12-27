package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/ports"
)

// A short overload (503) is retried once before the caller sees an error.
func TestOverloadIsRetriedOnce(t *testing.T) {
	old := transientWait
	transientWait = time.Millisecond
	defer func() { transientWait = old }()
	for _, tc := range []struct{ failures, calls int }{{1, 2}, {5, 2}} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls++; calls <= tc.failures {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		}))
		got, err := New(Config{BaseURL: srv.URL, Model: "m"}).Chat(context.Background(), ports.ChatRequest{User: "x"})
		srv.Close()
		if calls != tc.calls || (err == nil) != (tc.failures == 1) || (err == nil && got != "ok") {
			t.Errorf("failures=%d: calls=%d answer=%q err=%v", tc.failures, calls, got, err)
		}
	}
}
