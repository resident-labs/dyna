package helps

import (
	"encoding/json"
	"os"
	"time"

	log "github.com/sirupsen/logrus"
)

// Dyna: the date that a session was first seen on survives a restart. It stands in the first
// user message, so a restart on a later day would otherwise change the start of every
// conversation and lose its prompt cache.

const claudeSessionDatesFlushInterval = time.Second

type persistedClaudeSessionDate struct {
	Date      string    `json:"date"`
	ExpiresAt time.Time `json:"expires_at"`
}

// KeepClaudeSessionDates loads the unexpired session dates from the file at path and rewrites the
// file shortly after a session gets a date. The returned function saves once more and stops.
func KeepClaudeSessionDates(path string) func() {
	saved := map[string]persistedClaudeSessionDate{}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil && !os.IsNotExist(err) {
		log.Warnf("claude session dates not loaded: %v", err)
	}
	now := time.Now()
	claudeDiagnosticsState.Lock()
	for key, pin := range saved {
		if pin.Date != "" && now.Before(pin.ExpiresAt) {
			claudeDiagnosticsState.datePins[key] = claudeSessionDatePin{date: pin.Date, expiresAt: pin.ExpiresAt}
		}
	}
	claudeDiagnosticsState.Unlock()

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(claudeSessionDatesFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				// Expiry slides with every request and does not cause a save by itself, so save it here.
				saveClaudeSessionDates(path, true)
				return
			case <-ticker.C:
				saveClaudeSessionDates(path, false)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func saveClaudeSessionDates(path string, always bool) {
	claudeDiagnosticsState.Lock()
	if !always && !claudeDiagnosticsState.datePinsDirty {
		claudeDiagnosticsState.Unlock()
		return
	}
	claudeDiagnosticsState.datePinsDirty = false
	saved := make(map[string]persistedClaudeSessionDate, len(claudeDiagnosticsState.datePins))
	for key, pin := range claudeDiagnosticsState.datePins {
		saved[key] = persistedClaudeSessionDate{Date: pin.date, ExpiresAt: pin.expiresAt}
	}
	claudeDiagnosticsState.Unlock()
	data, err := json.Marshal(saved)
	if err == nil {
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		log.Warnf("claude session dates not saved: %v", err)
		claudeDiagnosticsState.Lock()
		claudeDiagnosticsState.datePinsDirty = true
		claudeDiagnosticsState.Unlock()
	}
}
