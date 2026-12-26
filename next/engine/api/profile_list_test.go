package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/store"
)

type profileService struct {
	Service
	engine *engine.Service
}

func (p profileService) ProfileList(ctx context.Context, who contract.Principal, req contract.ProfileListRequest) (contract.ProfileListResponse, *contract.Error) {
	return p.engine.ProfileList(ctx, who, req)
}

func (p profileService) ProfileSet(ctx context.Context, who contract.Principal, req contract.ProfileSetRequest) (contract.ProfileSetResponse, *contract.Error) {
	return p.engine.ProfileSet(ctx, who, req)
}

func (p profileService) ProfileRemove(ctx context.Context, who contract.Principal, req contract.ProfileRemoveRequest) (contract.ProfileRemoveResponse, *contract.Error) {
	return p.engine.ProfileRemove(ctx, who, req)
}

func TestProfileListOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	data := `{"z":{"provider":"openai","model":"z-model","allowedModels":["z-model"],"thinking":"high"},"a":{"provider":"anthropic","model":"a-model","allowedModels":["a-model"],"thinking":"low"}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := New(profileService{engine: engine.New(st, nil, profiles, time.Now)}, nil)
	denied := request(a.handler(boxCaller()), "/v1/profile.list", "{}")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("session status %d", denied.Code)
	}
	got := request(a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}), "/v1/profile.list", "{}")
	var result contract.ProfileListResponse
	if got.Code != http.StatusOK {
		t.Fatalf("owner status %d: %s", got.Code, got.Body)
	}
	if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	yes := true
	want := []contract.ProfileEntry{{Profile: contract.Profile{Name: "a", Provider: contract.ModelProviderAnthropic, Model: "a-model", Images: &yes, Codemode: &yes, AllowedModels: []string{"a-model"}, Thinking: contract.ThinkingLow, Harness: contract.HarnessPig}}, {Profile: contract.Profile{Name: "z", Provider: contract.ModelProviderOpenAI, Model: "z-model", Images: &yes, Codemode: &yes, AllowedModels: []string{"z-model"}, Thinking: contract.ThinkingHigh, Harness: contract.HarnessPig}}}
	if !reflect.DeepEqual(result.Profiles, want) {
		t.Fatalf("profiles: %+v", result.Profiles)
	}
}

func TestProfileWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(`{"original":{"provider":"openai","model":"old","allowedModels":["old"],"thinking":"high"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := New(profileService{engine: engine.New(st, nil, profiles, time.Now)}, nil)
	owner := a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}})
	body := `{"profile":{"name":"new","provider":"anthropic","model":"new-model","allowedModels":["new-model"],"thinking":"low","description":"notes","taste":9,"diagnostics":8,"intelligence":7,"cost":6}}`
	if got := request(a.handler(boxCaller()), "/v1/profile.set", body); got.Code != http.StatusForbidden {
		t.Fatalf("session: %d", got.Code)
	}
	if got := request(a.handler(boxCaller()), "/v1/profile.remove", `{"name":"original"}`); got.Code != http.StatusForbidden {
		t.Fatalf("session remove: %d", got.Code)
	}
	if _, _, err := profiles.Model("original"); err != nil {
		t.Fatalf("a refused session removed the profile: %v", err)
	}
	if got := request(owner, "/v1/profile.set", body); got.Code != http.StatusOK {
		t.Fatalf("set: %d %s", got.Code, got.Body)
	}
	if got := request(owner, "/v1/profile.set", `{"profile":{"name":"original","provider":"openai","model":"old","allowedModels":["old"],"thinking":"high"}}`); got.Code != http.StatusOK {
		t.Fatalf("update: %d %s", got.Code, got.Body)
	}
	duplicate := `{"create":true,"profile":{"name":"new"}}`
	if got := request(owner, "/v1/profile.set", duplicate); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), `"profile_exists"`) {
		t.Fatalf("duplicate: %d %s", got.Code, got.Body)
	}
	model, _, err := profiles.Model("new")
	if err != nil || model.ID != "new-model" {
		t.Fatalf("live model: %+v %v", model, err)
	}
	reloaded, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	list := reloaded.List()
	if len(list) != 2 || list[0].Description != "notes" || list[0].Taste != 9 || list[0].Diagnostics != 8 || list[0].Intelligence != 7 || list[0].Cost != 6 {
		t.Fatalf("persisted: %+v", list)
	}
	if got := request(owner, "/v1/profile.set", `{"profile":{"name":"bad","taste":11}}`); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid: %d", got.Code)
	}
	reserve := coding.DefaultCompactionSettings.ReserveTokens
	for _, fields := range []string{
		`"provider":"openai","contextWindow":-1`,
		`"provider":"openai","contextWindow":1000`,
		fmt.Sprintf(`"provider":"openai","contextWindow":%d`, reserve),
		`"provider":"mistral","harness":"vibe","contextWindow":1000000`,
		`"provider":"google","harness":"agy","contextWindow":1000000`,
	} {
		profile := `"model":"m","allowedModels":["m"],"thinking":"low",` + fields
		badPath := filepath.Join(t.TempDir(), "profiles.json")
		if err := os.WriteFile(badPath, []byte(`{"bad":{`+profile+`}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.LoadProfiles(badPath); err == nil || !strings.Contains(err.Error(), "contextWindow") {
			t.Fatalf("load %s: %v", profile, err)
		}
		if got := request(owner, "/v1/profile.set", `{"profile":{"name":"bad",`+profile+`}}`); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "contextWindow") {
			t.Fatalf("set %s: %d %s", profile, got.Code, got.Body)
		}
	}
	for _, window := range []int{reserve + 1, 0} {
		body := fmt.Sprintf(`{"profile":{"name":"original","provider":"openai","model":"old","allowedModels":["old"],"thinking":"high","contextWindow":%d}}`, window)
		if got := request(owner, "/v1/profile.set", body); got.Code != http.StatusOK {
			t.Fatalf("set window: %d %s", got.Code, got.Body)
		}
		if model, _, err := profiles.Model("original"); err != nil || model.ContextWindow != window {
			t.Fatalf("window %d: %+v %v", window, model, err)
		}
	}
	if err := st.Write(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,1,1)"); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','r','s','new','closing','',0)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listed := request(owner, "/v1/profile.list", "{}")
	var listedProfiles contract.ProfileListResponse
	if err := json.Unmarshal(listed.Body.Bytes(), &listedProfiles); err != nil {
		t.Fatal(err)
	}
	if len(listedProfiles.Profiles) != 2 || listedProfiles.Profiles[0].InUse != 1 || listedProfiles.Profiles[1].InUse != 0 {
		t.Fatalf("usage: %+v", listedProfiles.Profiles)
	}
	if got := request(owner, "/v1/profile.remove", `{"name":"new"}`); got.Code != http.StatusConflict {
		t.Fatalf("in-use: %d %s", got.Code, got.Body)
	}
	if err := st.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE sessions SET closed_at=1 WHERE id='s'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := request(owner, "/v1/profile.remove", `{"name":"new"}`); got.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", got.Code, got.Body)
	}
	if _, _, err := profiles.Model("new"); err == nil {
		t.Fatal("removed profile remains live")
	}
	if got := request(owner, "/v1/profile.remove", `{"name":"original"}`); got.Code != http.StatusBadRequest {
		t.Fatalf("last profile: %d", got.Code)
	}
}

func TestProfileListRoundTripsIntoSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	stored := `{"a":{"description":"d","taste":3,"diagnostics":4,"intelligence":5,"cost":6,"provider":"openai","model":"m","images":false,"allowedModels":["m","n"],"thinking":"high","contextWindow":1000000,"compactTokens":9,"maxConcurrent":2},"b":{"provider":"anthropic","model":"b","allowedModels":["b"],"thinking":"low"}}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := New(profileService{engine: engine.New(st, nil, profiles, time.Now)}, nil)
	owner := a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}})
	listed := func() contract.ProfileListResponse {
		got := request(owner, "/v1/profile.list", "{}")
		var result contract.ProfileListResponse
		if got.Code != http.StatusOK {
			t.Fatalf("list: %d %s", got.Code, got.Body)
		}
		if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := listed()
	if before.Profiles[0].Profile.ContextWindow != 1_000_000 || before.Profiles[1].Profile.ContextWindow != 0 {
		t.Fatalf("context windows: %+v", before.Profiles)
	}
	if before.Profiles[0].Profile.Images == nil || *before.Profiles[0].Profile.Images {
		t.Fatalf("images false is not listed: %+v", before.Profiles[0].Profile)
	}
	if before.Profiles[1].Profile.Images == nil || !*before.Profiles[1].Profile.Images {
		t.Fatalf("images true is not listed: %+v", before.Profiles[1].Profile)
	}
	for _, entry := range before.Profiles {
		body, err := json.Marshal(contract.ProfileSetRequest{Profile: entry.Profile})
		if err != nil {
			t.Fatal(err)
		}
		if got := request(owner, "/v1/profile.set", string(body)); got.Code != http.StatusOK {
			t.Fatalf("set %s from the list: %d %s", entry.Profile.Name, got.Code, got.Body)
		}
	}
	if after := listed(); !reflect.DeepEqual(after, before) {
		t.Fatalf("the round trip changed profiles:\nbefore %+v\nafter  %+v", before, after)
	}
	// Setting images true must stick after a text-only profile was listed and set back.
	again, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.List(); !reflect.DeepEqual(got, []contract.Profile{before.Profiles[0].Profile, before.Profiles[1].Profile}) {
		t.Fatalf("stored: %+v", got)
	}
}

func TestProfileSetNamesTheUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(`{"a":{"provider":"openai","model":"m","allowedModels":["m"],"thinking":"high"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := New(profileService{engine: engine.New(st, nil, profiles, time.Now)}, nil)
	owner := a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}})
	got := request(owner, "/v1/profile.set", `{"profile":{"name":"a","inUse":1,"provider":"openai","model":"m","allowedModels":["m"],"thinking":"high"}}`)
	if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `unknown field \"inUse\"`) {
		t.Fatalf("nested: %d %s", got.Code, got.Body)
	}
	got = request(owner, "/v1/profile.remove", `{"name":"a","to":"b"}`)
	if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `unknown field \"to\"`) {
		t.Fatalf("top level: %d %s", got.Code, got.Body)
	}
	if got := request(owner, "/v1/profile.remove", `{`); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "invalid request") {
		t.Fatalf("malformed: %d %s", got.Code, got.Body)
	}
}
