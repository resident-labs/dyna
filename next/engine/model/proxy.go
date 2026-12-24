package model

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

// Proxy owns the proxy listener and its private client key.
type Proxy struct {
	Listener   *net.UnixListener
	Config     string
	Socket     string
	clientKey  string
	client     *http.Client
	generation atomic.Uint64
}

// NewProxy creates a private proxy configuration in dir, with its sign-in folder at authDir. managementKey is held by the engine.
func NewProxy(dir, authDir, managementKey string) (*Proxy, error) {
	if managementKey == "" {
		return nil, fmt.Errorf("model: management key is required")
	}
	path := filepath.Join(dir, "config.yaml")
	key := storedClientKey(path)
	if key == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, err
		}
		key = hex.EncodeToString(secret[:])
	}
	managementHash, err := bcrypt.GenerateFromPassword([]byte(managementKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	// M1 file credentials are not imported; the owner reconnects accounts.
	if err := os.MkdirAll(authDir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(authDir, 0700); err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "proxy.sock")
	// store.Open holds the data folder lock. A socket here is stale, or belongs to a dying child that no client can reach once it is unlinked.
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("proxy path is not a socket: %s", socket)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	owned := true
	defer func() {
		if owned {
			_ = listener.Close()
		}
	}()
	// Codex requests get no injected image_generation tool: a session's tools are Dyna's own, and the injected tool's
	// settings can fail a turn at the model call ("Complexity 'medium' is not supported"). The Image API endpoints stay.
	cfg, err := config.ParseConfigBytes([]byte("disable-image-generation: chat\n"))
	if err != nil {
		return nil, err
	}
	cfg.AuthDir = authDir
	// Keep our catalog additions: upstream refresh replaces these catalogs wholesale
	// and can remove models released after its last update.
	cfg.Models.Catalog = "embed"
	cfg.Models.CodexCatalog = "embed"
	// A transient upstream failure is not evidence that the account is unusable.
	// Keep auth cooling and z.ai pacing, but leave a sole credential usable after a 5xx.
	// Pinned limitation (accepted): a late 5xx can clear a concurrent 401/403 cooldown; the next 401/403 sets it again.
	cfg.TransientErrorCooldownSeconds = -1
	// Only z.ai keys opt into retry rounds. Other credentials keep the default of zero.
	cfg.MaxRetryInterval = 300
	// An owner-added provider's models keep its prefix, so its name for a model never
	// routes a built-in model's requests to the owner's address.
	cfg.ForceModelPrefix = true
	cfg.APIKeys = []string{key}
	// Unix clients have no loopback IP; the private socket limits access.
	cfg.RemoteManagement.AllowRemote = true
	cfg.RemoteManagement.SecretKey = string(managementHash)
	cfg.RemoteManagement.DisableControlPanel = true
	cfg.Routing.SessionAffinity = true
	cfg.Routing.Strategy = "soonest-reset"
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	owned = false
	return &Proxy{Listener: listener, Config: path, Socket: socket, clientKey: key, client: unixClient(socket)}, nil
}

// storedClientKey returns the key of the configuration that the previous engine wrote, or nothing. The proxy derives the names
// under which it sends tools to Claude from this key. Tools come first in a request, so a new key at every start would make
// each conversation miss its whole prompt cache and pay for writing it again.
func storedClientKey(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var stored struct {
		APIKeys []string `yaml:"api-keys"`
	}
	if yaml.Unmarshal(data, &stored) != nil || len(stored.APIKeys) != 1 {
		return ""
	}
	if key, err := hex.DecodeString(stored.APIKeys[0]); err != nil || len(key) != 32 {
		return ""
	}
	return stored.APIKeys[0]
}

// Handler binds a route to a session, its permitted models and the engine's credential policy.
func (p *Proxy) Handler(sessionID string, allowedModels []string, policy Policy, served Served, sent ...func(context.Context) error) http.Handler {
	return handler(p.client, p.clientKey, sessionID, allowedModels, policy, served, sent...)
}
