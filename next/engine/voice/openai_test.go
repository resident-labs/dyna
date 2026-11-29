package voice

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDialProxyRefusals(t *testing.T) {
	for _, test := range []struct {
		status     int
		body, want string
	}{
		{429, `{"error":{"code":"dyna_quota_spent","reset_seconds":3600}}`, "Your ChatGPT account has reached its usage limit. Try again after "},
		{429, `{"error":{"code":"dyna_quota_spent"}}`, "Your ChatGPT account has reached its usage limit. Try again later."},
		{401, ``, "Reconnect your ChatGPT account and try again."},
		{403, ``, "Reconnect your ChatGPT account and try again."},
	} {
		socket := t.TempDir() + "/proxy.sock"
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(test.status)
			w.Write([]byte(test.body))
		}))
		server.Listener = listener
		server.Start()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err = DialProxy(ctx, socket, "key", []string{"auth"})
		cancel()
		server.Close()
		var failure callFailure
		if !errors.As(err, &failure) || !strings.HasPrefix(string(failure), test.want) {
			t.Fatalf("%d: got %v, want %q", test.status, err, test.want)
		}
		if test.status == 429 && test.body != `{"error":{"code":"dyna_quota_spent"}}` && !strings.HasSuffix(string(failure), " UTC.") {
			t.Fatalf("reset time missing: %v", failure)
		}
	}
}
