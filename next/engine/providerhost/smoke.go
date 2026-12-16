package providerhost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

type smokeMode uint8

const (
	noSmoke smokeMode = iota
	workerSmoke
	proofSmoke
)

// Only the synthetic proof run may report where an identity check failed.
// Keep the loss classification without advising a real activation change.
type smokeLoss string

func (e smokeLoss) Error() string { return "provider proof: " + string(e) }
func (e smokeLoss) Unwrap() error { return ErrRuntimeLost }

func (mode smokeMode) loss(stage string) error {
	if mode == proofSmoke {
		return smokeLoss(stage)
	}
	return ErrRuntimeLost
}

// Supply all four read-only destinations expected by the real collector.
// Only the smoke adapter runs. Its inert program is this same executable,
// and both the account marker and the directory without a socket are empty.
func (s *Supervisor) addProofFixtures(binds map[string]string) error {
	dir := s.Layout.Data
	if strings.Contains(dir, ":") {
		return errors.New("invalid fixture mount directory")
	}
	marker := filepath.Join(dir, "empty-marker")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		return err
	}
	exit := filepath.Join(dir, "empty-exit")
	if err := os.Mkdir(exit, 0700); err != nil {
		return err
	}
	binds[box.AgyBinary] = s.Binary
	binds[provider.TokenPath] = marker
	binds[provider.EgressDir] = exit
	return nil
}

// Smoke exercises the installed binary and local Podman, without an engine,
// a real provider, any credentials or workspace. It cannot name another
// activation: the fixture's random name and boot directory belong to this run.
func Smoke(ctx context.Context, out io.Writer, scenario string) (result error) {
	proof := scenario == "proof"
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	// /tmp may itself be a tmpfs. Exercise the production disk requirement.
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(cache, "dyna-provider-smoke-")
	if err != nil {
		return err
	}
	s := Supervisor{Layout: box.Layout{Data: dir, HostData: dir}, Binary: binary}
	a := private.Activation{Provider: contract.AccountProvider("smoke-" + rand.Text()), Account: "fixture", Generation: 1}
	defer func() {
		if err := s.Stop(context.WithoutCancel(ctx), a); err != nil {
			result = errors.Join(result, fmt.Errorf("smoke cleanup %s: %w", name(a), err))
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, errors.New("could not remove provider smoke directory"))
		}
	}()
	mode := workerSmoke
	if proof {
		mode = proofSmoke
	}
	start := time.Now()
	if err := s.start(ctx, a, mode, nil); err != nil {
		return err
	}
	if proof {
		fmt.Fprintln(out, "Idle provider ownership verified across readiness probe")
	}
	fmt.Fprintf(out, "Provider ready in %s\n", time.Since(start))
	attach := func(gen string, resume bool) (string, error) {
		work, stop := context.WithCancel(ctx)
		defer stop()
		identity := make(chan string, 1)
		serve := s.Serve
		if resume {
			serve = s.Resume
		}
		err := serve(work, a, "session", gen, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, err := io.ReadAll(io.LimitReader(r.Body, 128))
			if err != nil || len(id) == 0 || r.ProtoMajor != 2 || r.URL.Path != "/fixture" {
				http.Error(w, "invalid probe", http.StatusBadRequest)
				return
			}
			identity <- string(id)
			stop()
		}))
		if !errors.Is(err, context.Canceled) {
			return "", err
		}
		select {
		case id := <-identity:
			return id, nil
		default:
			return "", err
		}
	}
	start = time.Now()
	first, err := attach("first", false)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Cold worker in %s\n", time.Since(start))
	start = time.Now()
	again, err := attach("first", true)
	if err != nil {
		return err
	}
	if again != first {
		return errors.New("worker lost across reconnect")
	}
	fmt.Fprintf(out, "Same worker reconnected in %s\n", time.Since(start))
	if scenario == "refresh" {
		owner := private.RefreshOwner{Session: "session", Generation: "first", Harness: contract.HarnessPig, Provider: contract.ModelProviderOpenAI, Model: "fixture"}
		workers, err := s.CheckRefresh(ctx, a, []private.RefreshWorker{{RefreshOwner: owner}})
		if err != nil {
			return err
		}
		if len(workers) != 1 {
			return errors.New("missing synthetic native state")
		}
		if err := s.StopForRefresh(ctx, a, workers); err != nil {
			return err
		}
		source := a
		a.Generation++
		if err := s.startRefresh(ctx, source, a, workers, workerSmoke); err != nil {
			return err
		}
		if err := s.FinishRefresh(ctx, source); err != nil {
			return err
		}
		restored, err := attach("first", true)
		if err != nil {
			return err
		}
		if restored != first {
			return errors.New("worker lost its native state across refresh")
		}
		fmt.Fprintln(out, "Same native file and HOME resumed in a new provider runtime")
	}
	if err := s.Retire(ctx, a, "session", "first"); err != nil {
		return err
	}
	if err := s.Resume(ctx, a, "session", "first", http.NotFoundHandler()); !errors.Is(err, ErrConversationLost) {
		return fmt.Errorf("unexpected retired worker result: %v", err)
	}
	second, err := attach("second", false)
	if err != nil {
		return err
	}
	if second == first {
		return errors.New("reused worker across generation change")
	}
	fmt.Fprintln(out, "Retired worker rejected; fresh worker confirmed")
	return nil
}
