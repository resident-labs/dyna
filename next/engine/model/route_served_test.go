package model

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestRouteTellsWhichCredentialServedAndHidesIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(selectedAuthHeader, base64.RawURLEncoding.EncodeToString([]byte("claude-b.json")))
	}))
	defer server.Close()
	var affinity, served string
	route := handler(&http.Client{Transport: quotaTestTransport{server.URL, http.DefaultTransport}}, "secret", "session", []string{"m"}, Static([]string{"claude-a.json", "claude-b.json"}, "", nil), func(a, id string) { affinity, served = a, id })
	request := httptest.NewRequest(http.MethodPost, "/model/v1/messages", strings.NewReader(`{"model":"m"}`))
	request.Header.Set(contract.WorkerHeader, "w1")
	response := httptest.NewRecorder()
	route.ServeHTTP(response, request)
	if response.Code != http.StatusOK || served != "claude-b.json" || affinity != "session/w1" {
		t.Fatalf("code = %d, served = %q, affinity = %q", response.Code, served, affinity)
	}
	if response.Header().Get(selectedAuthHeader) != "" {
		t.Fatal("the box saw which credential served it")
	}
}
