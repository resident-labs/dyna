package handlers

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestDynaRequestNamesTheCredentialThatServedIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	executor := &modelExecutionCaptureExecutor{provider: "dyna-selected", execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
		return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
	}}
	manager.RegisterExecutor(executor)
	for _, id := range []string{"dyna-selected-a", "dyna-selected-b"} {
		if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "dyna-selected", Status: coreauth.StatusActive}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "dyna-selected", []*registry.ModelInfo{{ID: "dyna-selected-model"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	engine := gin.New()
	engine.Use(logging.DynaSelectedAuthMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		// A streaming handler takes its flusher before it has a context, so the header must not depend on the writer it gets later.
		flusher := c.Writer.(http.Flusher)
		ctx, cancel := handler.GetContextWithCancel(nil, c, context.Background())
		defer cancel()
		if _, problem := handler.ExecuteModel(ctx, ModelExecutionRequest{EntryProtocol: "openai", ExitProtocol: "openai", Model: "dyna-selected-model", Body: []byte(`{"model":"dyna-selected-model"}`)}); problem != nil {
			t.Error(problem)
		}
		flusher.Flush()
	})
	request := func(eligible string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if eligible != "" {
			r.Header.Set("X-Dyna-Eligible-Auth", base64.RawURLEncoding.EncodeToString([]byte(eligible)))
		}
		engine.ServeHTTP(recorder, r)
		return recorder
	}
	if got := request("dyna-selected-b").Header().Get(logging.DynaSelectedAuthHeader); got != base64.RawURLEncoding.EncodeToString([]byte("dyna-selected-b")) {
		t.Fatalf("header = %q", got)
	}
	// A request that is not the engine's is answered as upstream answers it.
	if got := request("").Header().Get(logging.DynaSelectedAuthHeader); got != "" {
		t.Fatalf("header without Dyna's eligibility = %q", got)
	}
}
