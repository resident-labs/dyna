package websearch

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/outside"
	"github.com/resident-labs/dyna/engine/store"
)

// Search serves the engine's search requests and remembers recent provider failures by room.
type Search struct {
	store       *store.Store
	now         func() time.Time
	proxyClient func([]string) *http.Client
	cachedUsage func(contract.AccountID) (contract.AccountUsage, bool)
	braveURL    string

	mu       sync.Mutex
	failures map[string]time.Time
}

// New creates one search service per engine. Without a proxy client, only saved keys are used.
func New(st *store.Store, now func() time.Time, proxyClient func([]string) *http.Client, cachedUsage func(contract.AccountID) (contract.AccountUsage, bool)) *Search {
	return &Search{store: st, now: now, proxyClient: proxyClient, cachedUsage: cachedUsage, failures: make(map[string]time.Time)}
}

func searchKeyProvider(provider contract.WebSearchProvider) bool {
	switch provider {
	case "muse", "brave", "exa", "tavily":
		return true
	}
	return false
}

func (s *Search) WebsearchSetKey(ctx context.Context, caller contract.Principal, req contract.WebsearchSetKeyRequest) (contract.WebsearchSetKeyResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.WebsearchSetKeyResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "owner access required"}
	}
	if !searchKeyProvider(req.Provider) || strings.TrimSpace(req.Key) == "" || len(req.Key) > 4096 {
		return contract.WebsearchSetKeyResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "provider and key are required"}
	}
	if err := s.store.SetSearchKey(ctx, string(req.Provider), req.Key); err != nil {
		return contract.WebsearchSetKeyResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "could not save search key"}
	}
	return contract.WebsearchSetKeyResponse{}, nil
}

func (s *Search) WebsearchRemoveKey(ctx context.Context, caller contract.Principal, req contract.WebsearchRemoveKeyRequest) (contract.WebsearchRemoveKeyResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.WebsearchRemoveKeyResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "owner access required"}
	}
	if !searchKeyProvider(req.Provider) {
		return contract.WebsearchRemoveKeyResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid search provider"}
	}
	if err := s.store.RemoveSearchKey(ctx, string(req.Provider)); err != nil {
		return contract.WebsearchRemoveKeyResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "could not remove search key"}
	}
	return contract.WebsearchRemoveKeyResponse{}, nil
}

func (s *Search) WebSearch(ctx context.Context, caller contract.Principal, req contract.WebSearchRequest) (contract.WebSearchResponse, *contract.Error) {
	if strings.TrimSpace(req.Query) == "" || req.Limit < 0 || req.Limit > MaxLimit {
		return contract.WebSearchResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "query is required and limit must be between 1 and 10"}
	}
	key := func(provider string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			value, err := s.store.SearchKey(ctx, provider)
			if errors.Is(err, store.ErrNotFound) {
				return "", ErrNotSignedIn
			}
			return value, err
		}
	}
	// A bounded deadline also protects calls that arrive without one.
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out := contract.WebSearchResponse{Results: []contract.WebSearchResult{}, Attempts: []contract.WebSearchAttempt{}}
	candidates := make([]searchCandidate, 0, 9)
	roomID := contract.RoomID("")
	if caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return out, &contract.Error{Code: contract.ErrForbidden, Message: "search caller unavailable"}
		}
		roomID = session.Room
	}
	if s.proxyClient != nil {
		accounts, err := s.store.Accounts(ctx)
		if err != nil {
			return out, &contract.Error{Code: contract.ErrUnavailable, Message: "search accounts unavailable"}
		}
		eligible, err := s.store.EligibleAccountProxyIDs(ctx, roomID)
		if err != nil {
			return out, &contract.Error{Code: contract.ErrUnavailable, Message: "search accounts unavailable"}
		}
		specs := []struct {
			name     contract.WebSearchProvider
			provider contract.AccountProvider
		}{
			{"chatgpt", contract.ProviderOpenAI}, {"claude", contract.ProviderAnthropic}, {"kimi", contract.ProviderKimi}, {"zai", contract.ProviderZAI}, {"xai", contract.ProviderXAI},
		}
		for _, spec := range specs {
			ids, headroom, reason := searchAccounts(accounts, eligible, spec.provider, s.cachedUsage)
			if reason != "" {
				out.Attempts = append(out.Attempts, contract.WebSearchAttempt{Provider: spec.name, Reason: reason})
				continue
			}
			client := s.proxyClient(ids)
			var provider Provider
			switch spec.name {
			case "chatgpt":
				provider = ChatGPT{BaseURL: "http://cliproxy/v1", Client: client}
			case "claude":
				provider = Claude{BaseURL: "http://cliproxy/v1", Client: client}
			case "xai":
				provider = XAI{BaseURL: "http://cliproxy/v1", Client: client}
			case "kimi", "zai":
				provider = ProxySearch{Provider: string(spec.name), Client: client}
			}
			candidates = append(candidates, searchCandidate{provider: provider, headroom: headroom})
		}
		slices.SortStableFunc(candidates, func(a, b searchCandidate) int {
			if a.headroom > b.headroom {
				return -1
			}
			if a.headroom < b.headroom {
				return 1
			}
			return 0
		})
	}
	for _, provider := range []Provider{Muse{Key: key("muse")}, Brave{BaseURL: s.braveURL, Key: key("brave")}, Exa{Key: key("exa")}, Tavily{Key: key("tavily")}} {
		candidates = append(candidates, searchCandidate{provider: provider})
	}
	out.Attempts = s.orderSearchCandidates(roomID, candidates, out.Attempts)
	for _, candidate := range candidates {
		results, err := Attempt(ctx, candidate.provider, Query{Text: req.Query, Limit: req.Limit})
		if err == nil {
			out.Provider = contract.WebSearchProvider(candidate.provider.Name())
			for _, r := range results {
				// A result's title and snippet are the page's text; the domain names who wrote it.
				domain := ""
				if u, err := url.Parse(r.URL); err == nil {
					domain = u.Hostname()
				}
				origin := outside.Web(domain)
				out.Results = append(out.Results, contract.WebSearchResult{Title: outside.Wrap(origin, r.Title), URL: r.URL, Snippet: outside.Wrap(origin, r.Snippet), Provider: contract.WebSearchProvider(r.Provider)})
			}
			return out, nil
		}
		if ctx.Err() != nil {
			return out, &contract.Error{Code: contract.ErrUnavailable, Message: "search deadline reached"}
		}
		reason := contract.WebSearchFailed
		message := SafeMessage(err)
		if errors.Is(err, ErrNotSignedIn) {
			reason, message = contract.WebSearchNotSignedIn, ""
		} else if AuthFailure(err) {
			reason = contract.WebSearchNotSignedIn
		} else {
			s.mu.Lock()
			if len(s.failures) >= 256 {
				clear(s.failures)
			}
			s.failures[string(roomID)+"/"+candidate.provider.Name()] = s.now().Add(5 * time.Minute)
			s.mu.Unlock()
		}
		out.Attempts = append(out.Attempts, contract.WebSearchAttempt{Provider: contract.WebSearchProvider(candidate.provider.Name()), Reason: reason, Message: message})
	}
	return out, nil
}
