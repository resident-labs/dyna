package model

import (
	"net/http"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// Drain holds new model calls while admitted calls finish.
type Drain struct {
	mu       sync.Mutex
	draining bool
	active   int
	zero     chan struct{}
}

func NewDrain() *Drain { return &Drain{zero: make(chan struct{})} }

func (d *Drain) Wrap(next http.Handler) http.Handler {
	return d.wrap(next, false)
}

// Conversation gives a worker positive evidence that it may send an unsent
// request on the replacement link. A lost stream alone is never such evidence.
func (d *Drain) Conversation(next http.Handler) http.Handler {
	return d.wrap(next, true)
}

func (d *Drain) wrap(next http.Handler, conversation bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		if d.draining {
			d.mu.Unlock()
			if conversation {
				w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				<-r.Context().Done()
			}
			return
		}
		d.active++
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			d.active--
			if d.draining && d.active == 0 {
				close(d.zero)
			}
			d.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// Begin prevents new calls and returns a channel closed when admitted calls finish.
func (d *Drain) Begin() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.draining {
		d.draining = true
		if d.active == 0 {
			close(d.zero)
		}
	}
	return d.zero
}
