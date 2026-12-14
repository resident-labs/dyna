package acp

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// Deliveries is what the mirror has been seen to record and how far it was read; the file only grows, so each check
// reads what was appended since the last one (as pig's does).
type Deliveries struct {
	mu   sync.Mutex
	path string
	read int64
	seen map[string]struct{}
}

// Contains reports whether the mirror records the delivery.
func (d *Deliveries) Contains(path string, id contract.DeliverySeq) (bool, error) {

	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()

	d.mu.Lock()
	defer d.mu.Unlock()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if d.path != path || info.Size() < d.read {
		d.path, d.read, d.seen = path, 0, make(map[string]struct{})
	}
	if _, err := file.Seek(d.read, io.SeekStart); err != nil {
		return false, err
	}
	reader := bufio.NewReaderSize(file, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break // a line an interrupted write left unfinished is read again once whole
		}
		if err != nil {
			return false, err
		}
		d.read += int64(len(line))
		var entry struct {
			Type    string
			Message struct{ Role, DeliveryID string }
		}
		if json.Unmarshal(line, &entry) == nil && entry.Type == "message" && entry.Message.Role == "user" && entry.Message.DeliveryID != "" {
			d.seen[entry.Message.DeliveryID] = struct{}{}
		}
	}
	_, found := d.seen[strconv.FormatInt(int64(id), 10)]
	return found, nil
}

func (d *Deliveries) Reset() { d.mu.Lock(); defer d.mu.Unlock(); d.path, d.read, d.seen = "", 0, nil }

func JoinReply(kept, text string) string {
	if kept == "" || text == "" {
		return kept + text
	}
	return kept + "\n\n" + text
}

// Recover reports the turn settled only if the mirror shows it finished: after the turn's first input, the last entry is an
// assistant message that ends the turn, with no tool call. Otherwise the runner calls Continue.
func Recover(path string, id contract.TurnID, inputs []contract.TurnInput) (contract.TurnEnded, bool, error) {
	if len(inputs) == 0 {
		return contract.TurnEnded{Turn: id}, false, errors.New("recovery needs at least one input")
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return contract.TurnEnded{Turn: id}, false, nil
	}
	if err != nil {
		return contract.TurnEnded{Turn: id}, false, err
	}
	defer file.Close()
	want := strconv.FormatInt(int64(inputs[0].Delivery), 10)
	found, kept, final, stopped := false, "", "", false
	reader := bufio.NewReaderSize(file, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // EOF; a line left unfinished by a crash is not read
		}
		var entry struct {
			Type    string
			Message struct {
				Role       string
				DeliveryID string
				StopReason string
				Detached   bool
				Content    []struct{ Type, Text string }
			}
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "message" {
			continue
		}
		m := entry.Message
		if m.Detached {
			continue // what the CLI did on its own after the turn is no part of it, whatever the turn's ending was
		}
		if m.Role == "user" && m.DeliveryID == want {
			found, kept, final, stopped = true, "", "", false
			continue
		}
		if !found {
			continue
		}
		if m.Role == "user" {
			kept, final, stopped = JoinReply(kept, final), "", false
			continue
		}
		final, stopped = "", false
		if m.Role == "assistant" && m.StopReason == "aborted" {
			stopped = true // the turn was stopped; nothing is left to continue
		} else if m.Role == "assistant" && m.StopReason == "error" {
			// A failed turn is never a finished one, whatever text came before it: the retry wake reuses the delivery ids.
		} else if m.Role == "assistant" {
			text, tool := "", false
			for _, b := range m.Content {
				tool = tool || b.Type == "toolCall"
				if b.Type == "text" {
					text = JoinReply(text, b.Text)
				}
			}
			if !tool {
				final = text
			}
		}
	}
	if found && stopped {
		return contract.TurnEnded{Turn: id, Outcome: contract.TurnStopped}, true, nil
	}
	if !found || final == "" {
		return contract.TurnEnded{Turn: id}, false, nil
	}
	final = JoinReply(kept, final)
	return contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted, Final: final, LastText: final}, true, nil
}
