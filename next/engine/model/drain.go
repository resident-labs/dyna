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
		draining := d.draining
		// Include any refusal already being sent when the last admitted
		// response lands. A completed drain cannot be reopened.
		track := !draining || (conversation && d.active != 0)
		if track {
			d.active++
		}
		d.mu.Unlock()
		if track {
			// HTTP/2 sends END_STREAM *after* the handler returns. The link
			// releases the count after both return and worker consumption.
			if link, ok := w.(interface{ AfterModelDelivery(func()) }); conversation && ok {
				link.AfterModelDelivery(d.finished)
			} else {
				defer d.finished()
			}
		}
		if draining {
			if conversation {
				w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				<-r.Context().Done()
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (d *Drain) finished() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.active--
	if d.draining && d.active == 0 {
		close(d.zero)
	}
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
