// Package model runs the model proxy and enforces session model permissions.
package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// RouteError is a typed model route refusal. Status is the HTTP status it goes out with.
type RouteError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"-"`
}

// Grant is the credentials the engine lets one model request use, as the proxy's eligibility, pin and preference headers.
type Grant struct {
	Eligible  []string
	Pinned    string
	Preferred []string
	// Context, when set, replaces the request's: cancelling it ends the proxied request. Done, when set, runs once the
	// proxied request has ended.
	Context context.Context
	Done    func()
}

// Policy chooses the credentials of one request for the model it names ("" for a request that names none), or refuses
// it. The engine decides it from the store, never from the request.
type Policy func(ctx context.Context, model string) (Grant, *RouteError)

// Static is the policy of a route whose credentials do not depend on the model: eligibleIDs, the owner's choice pinnedID
// ("" for Automatic) and the room's preferredIDs. No eligible credential refuses every request.
func Static(eligibleIDs []string, pinnedID string, preferredIDs []string) Policy {
	return func(context.Context, string) (Grant, *RouteError) {
		if len(eligibleIDs) == 0 {
			return Grant{}, &RouteError{Status: http.StatusForbidden, Code: "account_forbidden", Message: "No account is available to this room."}
		}
		return Grant{Eligible: eligibleIDs, Pinned: pinnedID, Preferred: preferredIDs}, nil
	}
}

// Handler returns a route bound to one session and its allowed models. socket is the proxy listener; clientKey never
// leaves the engine. policy picks each request's credentials. Each in-box agent or crew worker that names itself in
// WorkerHeader keeps an affinity of its own.
func Handler(socket string, clientKey, sessionID string, allowedModels []string, policy Policy, sent ...func(context.Context) error) http.Handler {
	return handler(unixClient(socket), clientKey, sessionID, allowedModels, policy, nil, sent...)
}

func unixClient(socket string) *http.Client {
	return &http.Client{Transport: idleTransport(socket, contract.ModelWireIdleTimeout), Timeout: 30 * time.Second}
}

func handler(client *http.Client, clientKey, sessionID string, allowedModels []string, policy Policy, served Served, sent ...func(context.Context) error) http.Handler {
	allowed := make(map[string]struct{}, len(allowedModels))
	for _, name := range allowedModels {
		allowed[name] = struct{}{}
	}
	allow := func(model string) bool {
		_, ok := allowed[model]
		return ok
	}
	return serve(client, clientKey, sessionID, boxRoutes, allow, policy, served, sent...)
}

// boxRoutes maps each path to its method. A box needs only what Pi sends.
var boxRoutes = map[string]string{
	"/model/v1/messages":         http.MethodPost,
	"/model/v1/chat/completions": http.MethodPost,
	"/model/v1/responses":        http.MethodPost,
}

// Served is told the proxy credential that answered a request, with the request's affinity: the session, or the session and
// its worker when the session's workers each keep their own account.
type Served func(affinity, proxyID string)

// selectedAuthHeader is the vendored proxy's answer naming the credential that served a Dyna request (DYNA.md), base64url
// encoded as the eligible IDs are. It stops here: a box never sees which account served it.
const selectedAuthHeader = "X-Dyna-Selected-Auth"

// serve applies the policy every caller shares: it checks the model in a POST, asks the engine's policy for the request's
// credentials, then replaces the caller's credentials and affinity headers with the engine's.
func serve(client *http.Client, clientKey, affinityID string, routes map[string]string, allow func(string) bool, policy Policy, served Served, sent ...func(context.Context) error) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "cliproxy"})
	// Use the wire idle timeout, not the client's management-call timeout.
	proxy.Transport = client.Transport
	proxy.FlushInterval = -1
	if affinityID != contract.LocalClient {
		proxy.ModifyResponse = func(resp *http.Response) error {
			encoded := resp.Header.Get(selectedAuthHeader)
			resp.Header.Del(selectedAuthHeader)
			resp.Header.Del(contract.ModelNotAdmittedHeader)
			resp.Header.Del(contract.ModelDeliveryHeader)
			if id, err := base64.RawURLEncoding.DecodeString(encoded); err == nil && len(id) > 0 && served != nil {
				served(resp.Request.Header.Get("X-Claude-Code-Session-Id"), string(id))
			}
			return preserveModelRetryHint(resp)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ok := routes[r.URL.Path]
		if !ok {
			refuse(w, http.StatusNotFound, "unsupported_route", "The model endpoint is not supported.")
			return
		}
		if r.Method != method {
			refuse(w, http.StatusMethodNotAllowed, "method_not_allowed", "Only "+method+" is supported.")
			return
		}
		model := ""
		if method == http.MethodPost {
			if model, ok = checkModel(w, r, allow); !ok {
				return
			}
		}
		grant, refusal := policy(r.Context(), model)
		if refusal != nil {
			refuse(w, refusal.Status, refusal.Code, refusal.Message)
			return
		}
		if grant.Done != nil {
			defer grant.Done()
		}
		if grant.Context != nil {
			r = r.WithContext(grant.Context)
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/model")
		r.URL.RawPath = ""
		query := r.URL.Query()
		for _, name := range []string{"key", "api_key", "access_token"} {
			query.Del(name)
		}
		r.URL.RawQuery = query.Encode()
		affinity := affinityID
		if worker := r.Header.Get(contract.WorkerHeader); worker != "" {
			affinity += "/" + worker
		}
		// Drop Connection before adding the policy: ReverseProxy removes headers
		// named by Connection, which otherwise lets a box strip the policy.
		// Do not forward box-controlled credentials or affinity headers.
		for _, name := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "X-Goog-Api-Key", "Api-Key", "X-Auth-Token", "X-Claude-Code-Session-Id", "Session-Id", "Session_id", "X-Session-Id", "X-Session-Affinity", "X-Client-Request-Id", "X-Dyna-Eligible-Auth", "X-Dyna-Pinned-Auth", "X-Dyna-Preferred-Auth", contract.WorkerHeader, "Connection"} {
			r.Header.Del(name)
		}
		encode := func(ids []string) string {
			encoded := make([]string, len(ids))
			for i, id := range ids {
				encoded[i] = base64.RawURLEncoding.EncodeToString([]byte(id))
			}
			return strings.Join(encoded, ",")
		}
		r.Header.Set("X-Dyna-Eligible-Auth", encode(grant.Eligible))
		if grant.Pinned != "" {
			r.Header.Set("X-Dyna-Pinned-Auth", encode([]string{grant.Pinned}))
		}
		if len(grant.Preferred) > 0 {
			r.Header.Set("X-Dyna-Preferred-Auth", encode(grant.Preferred))
		}
		r.Header.Set("Authorization", "Bearer "+clientKey)
		r.Header.Set("X-Api-Key", clientKey)
		r.Header.Set("X-Claude-Code-Session-Id", affinity)
		if len(sent) != 0 {
			// The recorder owns once-per-turn error logging. Telemetry must never
			// refuse an otherwise valid model request.
			_ = sent[0](r.Context())
		}
		proxy.ServeHTTP(w, r)
	})
}

// checkModel reads the body, refuses a request whose model the caller may not use,
// and leaves the body ready to forward. It returns the model.
func checkModel(w http.ResponseWriter, r *http.Request, allow func(string) bool) (string, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, contract.MaxModelRequestBytes+1))
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid_request", "Could not read request.")
		return "", false
	}
	if len(body) > contract.MaxModelRequestBytes {
		refuse(w, http.StatusRequestEntityTooLarge, "request_too_large", "Model request exceeds 32 MiB.")
		return "", false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		refuse(w, http.StatusBadRequest, "invalid_request", "A model is required.")
		return "", false
	}
	var model string
	seenModel := false
	valid := true
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			valid = false
			break
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			valid = false
			break
		}
		if key == "model" {
			if seenModel || json.Unmarshal(value, &model) != nil {
				valid = false
				break
			}
			seenModel = true
		}
	}
	if valid {
		_, err = decoder.Token()
		valid = err == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
	}
	if !valid || model == "" {
		refuse(w, http.StatusBadRequest, "invalid_request", "A model is required.")
		return "", false
	}
	if !allow(model) {
		refuse(w, http.StatusForbidden, "model_forbidden", "The profile does not allow this model.")
		return "", false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	return model, true
}

func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(RouteError{Code: code, Message: message})
}
